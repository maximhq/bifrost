package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// validMetadataKeyRegex allows alphanumeric, hyphens, underscores, and dots in metadata keys.
var validMetadataKeyRegex = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// isValidMetadataKey validates a metadata key to prevent SQL injection.
func isValidMetadataKey(key string) bool {
	return key != "" && len(key) <= 256 && validMetadataKeyRegex.MatchString(key)
}

const (
	bulkUpdateCostChunkSize = 500
	sessionLogPageLimit     = 50
)

const (
	// defaultMaxQueryLimit is a safety cap for unbounded queries (FindAll, FindAllDistinct).
	defaultMaxQueryLimit = 10000
	// defaultMaxSearchLimit is the maximum number of rows returned by SearchLogs / SearchMCPToolLogs.
	defaultMaxSearchLimit = 1000
	// defaultMaxRankingsLimit caps the number of groups returned by the ranking
	// queries (model, user, dimension) when the caller does not ask for a
	// different cap via SearchFilters.RankingLimit.
	defaultMaxRankingsLimit = 100
	// defaultFilterDataCutoffDays limits GetDistinct* filter-data queries to recent data.
	defaultFilterDataCutoffDays = 30
)

// DefaultRankingLimit is the number of groups a ranking returns when the caller names no limit,
// for a caller that ranks with no limit and cuts the result itself.
const DefaultRankingLimit = defaultMaxRankingsLimit

var terminalLogStatuses = []string{"success", "error", "cancelled"}

// maxRankingPairFilter is the most (model, provider) pairs a previous-period
// ranking query filters on term by term; beyond it the query reads every
// pair, well inside SQLite's 1,000-deep expression limit.
const maxRankingPairFilter = 200

// applyRankingLimit caps a ranking query at the caller-requested number of rows,
// falling back to defaultMaxRankingsLimit. The query is left unbounded when the
// caller explicitly asked for every ranked entity (RankingLimit <= 0), which is
// what the dashboard export does.
func applyRankingLimit(q *gorm.DB, filters SearchFilters) *gorm.DB {
	if limit := filters.EffectiveRankingLimit(defaultMaxRankingsLimit); limit > 0 {
		return q.Limit(limit)
	}
	return q
}

// modelGroupColumns returns the SELECT columns and GROUP BY list for a model
// ranking or histogram query. A ModelGroupByModel row carries its key as
// model_key (ClickHouse rejects `expr AS model` as a cyclic alias) and, with
// withProviders, the comma-joined providers as provider_list.
func modelGroupColumns(dialect string, groupBy ModelGroupBy, withProviders bool) (selectCols, groupCols string) {
	if groupBy != ModelGroupByModel {
		if withProviders {
			return "model, provider", "model, provider"
		}
		return "model", "model"
	}
	selectCols = modelGroupKeyExpr + " AS model_key"
	if withProviders {
		selectCols += ", " + providerListExpr(dialect) + " AS provider_list"
	}
	return selectCols, "model_key"
}

// addCanonicalModelName records name for key, skipping empty names and keys that already are the name.
func addCanonicalModelName(names map[string]string, key string, name sql.NullString) map[string]string {
	if name.String == "" || name.String == key {
		return names
	}
	if names == nil {
		names = make(map[string]string)
	}
	names[key] = name.String
	return names
}

// providerListExpr aggregates the distinct providers of a group into one comma-joined string.
func providerListExpr(dialect string) string {
	switch dialect {
	case "postgres":
		return "STRING_AGG(DISTINCT provider, ',')"
	case "clickhouse":
		return "arrayStringConcat(groupUniqArray(provider), ',')"
	default:
		return "GROUP_CONCAT(DISTINCT provider)"
	}
}

// splitProviderList turns a provider_list value into a sorted slice.
func splitProviderList(list string) []string {
	if list == "" {
		return nil
	}
	providers := strings.Split(list, ",")
	sort.Strings(providers)
	return providers
}

// nonTerminalLogStatuses are the in-flight statuses structurally absent from
// mv_logs_hourly (its DDL filters to terminalLogStatuses). Matview-backed
// counts add these back from the raw table so totals match the row list and
// the raw aggregate paths, which do not exclude in-flight rows.
var nonTerminalLogStatuses = []string{"processing"}

// RDBLogStore represents a log store that uses a SQLite database.
type RDBLogStore struct {
	db            *gorm.DB
	logger        schemas.Logger
	matViewsReady atomic.Bool
	// matViewHourGrid caches whether mv_logs_hourly hours start on whole UTC hours: 0 unknown, 1 yes, 2 no.
	matViewHourGrid atomic.Int32
	// matViewMaintenanceDisabled records that matview_refresh_interval resolved
	// to disabled, so the self-heal path must not recreate the views either.
	matViewMaintenanceDisabled bool
	// Self-heal state for the matview read path (see matviewheal.go).
	matViewHealInFlight    atomic.Bool
	matViewHealLastAttempt atomic.Int64 // unix nanos of the last repair attempt
	// matViewRefreshTimeout bounds a self-heal refresh the same way a periodic
	// tick is bounded. Zero means unbounded (maintenance not configured).
	matViewRefreshTimeout time.Duration
	// The ClickHouse snowflake clock offset, sampled once (see clickHouseSnowflakeOffset).
	snowflakeOffsetMu    sync.Mutex
	snowflakeOffset      int64
	snowflakeOffsetKnown bool
	// Lazily built shared probe behind MigrationInProgress (see maintenancegate.go).
	migrationProbeOnce sync.Once
	migrationProbeInst *migrationLockProbe
	// matViewLimits are the session bounds every matview create/refresh applies.
	matViewLimits matViewSessionLimits
	// matViewTempLimitWarned backs matViewLimits.deniedWarned.
	matViewTempLimitWarned atomic.Bool
	// matViewClientCheckWarned backs matViewLimits.clientCheckWarned.
	matViewClientCheckWarned atomic.Bool
	// Matview maintenance lifecycle (see goMaintenance). Close cancels
	// maintenanceCtx so an in-flight REFRESH is cancelled on the server instead
	// of outliving this process. Nil on stores built without newPostgresLogStore.
	maintenanceMu     sync.Mutex
	maintenanceCtx    context.Context
	maintenanceCancel context.CancelFunc
	maintenanceClosed bool
	maintenanceWG     sync.WaitGroup
}

// ScopedDB returns the underlying DB bound to ctx with any QueryScope
// on ctx pre-applied. Use this in read paths that should respect
// caller-driven row visibility; use s.db.WithContext(ctx) for writes
// and internal lookups that must bypass scoping.
func (s *RDBLogStore) ScopedDB(ctx context.Context) *gorm.DB {
	db := s.db.WithContext(ctx)
	if scope := queryscope.FromContext(ctx); scope != nil {
		db = scope(db)
	}
	return db
}

// multiValueDimensionFilterSQL builds a Postgres predicate matching logs by a
// dimension that is single-valued on the scalar column (the primary, set by the
// VK path / pre-migration rows) and multi-valued on the JSON-array column (the
// full set, set by the enterprise user/AP path). It ORs the scalar `IN` (btree
// index) with array containment per id (partial jsonb_path_ops GIN index). The
// `IS NOT NULL AND IS JSON ARRAY` guard matches the partial index predicate so
// the planner uses the GIN. The scalar matches only on rows with no valid array,
// the rows teamOrBUFanoutFrom falls back to it on. Returns the parenthesised
// SQL and its args.
func multiValueDimensionFilterSQL(scalarCol, arrayCol string, ids []string) (string, []interface{}) {
	arrConds := make([]string, len(ids))
	args := []interface{}{ids}
	for i, id := range ids {
		arrConds[i] = arrayCol + "::jsonb @> ?::jsonb"
		frag, _ := sonic.Marshal([]string{id})
		args = append(args, string(frag))
	}
	sql := fmt.Sprintf("((%[1]s IN ? AND (%[2]s IS NULL OR %[2]s IS NOT JSON ARRAY)) OR (%[2]s IS NOT NULL AND %[2]s IS JSON ARRAY AND (%[3]s)))",
		scalarCol, arrayCol, strings.Join(arrConds, " OR "))
	return sql, args
}

// splitUnassignedID removes UnassignedDimensionID from ids and reports whether
// it was there. The rollup dimensions (team, customer, business unit, user,
// virtual key, project) accept it as a filter value meaning "no owner on this
// dimension", the rows the rankings put in the Unassigned bucket.
func splitUnassignedID(ids []string) ([]string, bool) {
	if !slices.Contains(ids, unassignedDimensionID) {
		return ids, false
	}
	rest := make([]string, 0, len(ids)-1)
	for _, id := range ids {
		if id != unassignedDimensionID {
			rest = append(rest, id)
		}
	}
	return rest, true
}

// emptyColumnSQL matches a NULL or empty id column.
func emptyColumnSQL(col string) string {
	return fmt.Sprintf("(%[1]s IS NULL OR %[1]s = '')", col)
}

// scalarDimensionFilterSQL matches rows whose single-owner dimension column
// (user, virtual key, project) is one of ids. UnassignedDimensionID in ids
// also matches rows with the column NULL or empty, the rows bucketedIDExpr
// ranks as Unassigned. col is an internal constant.
func scalarDimensionFilterSQL(col string, ids []string) (string, []interface{}) {
	rest, unassigned := splitUnassignedID(ids)
	switch {
	case !unassigned:
		return col + " IN ?", []interface{}{ids}
	case len(rest) == 0:
		return emptyColumnSQL(col), nil
	}
	return fmt.Sprintf("(%s IN ? OR %s)", col, emptyColumnSQL(col)), []interface{}{rest}
}

// sqliteEntityIDsArrayExpr reads entity_ids as a JSON array, [] when it holds none. The guard picks
// what json_each reads, as in dimensionMembershipFilterSQL.
const sqliteEntityIDsArrayExpr = "CASE WHEN entity_ids IS NOT NULL AND json_valid(entity_ids) AND json_type(entity_ids) = 'array' THEN entity_ids ELSE '[]' END"

// entityIDsFilterSQL matches rows attributed to every one of keys ("<entity_type>:<id>"). Teams,
// customers and business units are matched on their own columns, which rows written before entity_ids
// existed carry too; every other type is matched in entity_ids.
func entityIDsFilterSQL(dialect string, keys []string) (string, []interface{}) {
	var conds []string
	var args []interface{}
	var rest []string
	for _, key := range keys {
		entityType, id, _ := strings.Cut(key, ":")
		columns, ok := builtinEntityColumns[entityType]
		if !ok || id == "" {
			rest = append(rest, key)
			continue
		}
		sql, sqlArgs := dimensionMembershipFilterSQL(dialect, columns.scalar, columns.array, []string{id})
		conds = append(conds, sql)
		args = append(args, sqlArgs...)
	}
	if len(rest) > 0 {
		sql, sqlArgs := entityIDsColumnFilterSQL(dialect, rest)
		conds = append(conds, sql)
		args = append(args, sqlArgs...)
	}
	if len(conds) == 1 {
		return conds[0], args
	}
	return "(" + strings.Join(conds, " AND ") + ")", args
}

// entityIDsColumnFilterSQL matches rows whose entity_ids holds every one of keys. Postgres uses one containment test guarded like the other array filters, so the
// partial GIN index applies; SQLite and ClickHouse read the JSON text with their own functions.
func entityIDsColumnFilterSQL(dialect string, keys []string) (string, []interface{}) {
	switch dialect {
	case "postgres":
		frag, _ := sonic.Marshal(keys)
		return "(entity_ids IS NOT NULL AND entity_ids IS JSON ARRAY AND entity_ids::jsonb @> ?::jsonb)", []interface{}{string(frag)}
	case "clickhouse":
		// One placeholder per key: GORM wraps a bound slice after "[" in parentheses.
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
		args := make([]interface{}, len(keys))
		for i, key := range keys {
			args[i] = key
		}
		return fmt.Sprintf("hasAll(%s, [%s])", chEntityIDsArrayExpr, placeholders), args
	case "sqlite":
		conds := make([]string, len(keys))
		args := make([]interface{}, len(keys))
		for i, key := range keys {
			conds[i] = "EXISTS (SELECT 1 FROM json_each(" + sqliteEntityIDsArrayExpr + ") WHERE value = ?)"
			args[i] = key
		}
		return "(" + strings.Join(conds, " AND ") + ")", args
	}
	conds := make([]string, len(keys))
	args := make([]interface{}, len(keys))
	for i, key := range keys {
		frag, _ := sonic.Marshal(key)
		conds[i] = "entity_ids LIKE ?"
		args[i] = "%" + string(frag) + "%"
	}
	return "(" + strings.Join(conds, " AND ") + ")", args
}

// dimensionMembershipFilterSQL matches logs whose team, customer or business
// unit is one of ids, on the scalar column or in the JSON-array column, in the
// dialect's own terms. It mirrors dimensionFanoutFrom: every backend whose
// rankings fan out over the array column filters on it too, so a ranking row
// and the logs it links to always agree. The scalar column matches only where
// the fan-out falls back to it, on a row with no valid array: a row carrying
// both is ranked under its array ids alone. Malformed or non-array JSON counts
// as no array, as it does in the fan-out. A dialect with no fan-out filters on
// the scalar column alone, matching its rankings.
//
// UnassignedDimensionID in ids also matches the rows the rankings put in the
// Unassigned bucket: no valid array and a NULL or empty scalar column.
func dimensionMembershipFilterSQL(dialect, scalarCol, arrayCol string, ids []string) (string, []interface{}) {
	rest, unassigned := splitUnassignedID(ids)
	if !unassigned {
		return dimensionMembershipIDsFilterSQL(dialect, scalarCol, arrayCol, ids)
	}
	unassignedSQL := unassignedMembershipFilterSQL(dialect, scalarCol, arrayCol)
	if len(rest) == 0 {
		return unassignedSQL, nil
	}
	sql, args := dimensionMembershipIDsFilterSQL(dialect, scalarCol, arrayCol, rest)
	return "(" + sql + " OR " + unassignedSQL + ")", args
}

// unassignedMembershipFilterSQL matches rows with no owner on a team, customer
// or business unit dimension: the JSON-array column holds no valid array (the
// same test dimensionMembershipIDsFilterSQL uses) and the scalar column is
// NULL or empty. A dialect with no fan-out tests the scalar column alone.
func unassignedMembershipFilterSQL(dialect, scalarCol, arrayCol string) string {
	var isArray string
	switch dialect {
	case "postgres":
		isArray = fmt.Sprintf("%[1]s IS NOT NULL AND %[1]s IS JSON ARRAY", arrayCol)
	case "clickhouse":
		isArray = fmt.Sprintf("isValidJSON(ifNull(%[1]s, '')) AND JSONType(ifNull(%[1]s, '')) = 'Array'", arrayCol)
	case "sqlite":
		isArray = fmt.Sprintf("%[1]s IS NOT NULL AND json_valid(%[1]s) AND json_type(%[1]s) = 'array'", arrayCol)
	default:
		return emptyColumnSQL(scalarCol)
	}
	return fmt.Sprintf("(%s AND NOT (%s))", emptyColumnSQL(scalarCol), isArray)
}

// dimensionMembershipIDsFilterSQL is dimensionMembershipFilterSQL for real
// entity ids only.
func dimensionMembershipIDsFilterSQL(dialect, scalarCol, arrayCol string, ids []string) (string, []interface{}) {
	switch dialect {
	case "postgres":
		return multiValueDimensionFilterSQL(scalarCol, arrayCol, ids)
	case "clickhouse":
		// One placeholder per id. GORM expands a bound slice to a bare list only
		// right after "(": after "[" it wraps it in parentheses, so [?] became
		// [('a','b')], an array holding one tuple, which ClickHouse rejects.
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]interface{}, 0, len(ids)+1)
		args = append(args, ids)
		for _, id := range ids {
			args = append(args, id)
		}
		isArray := fmt.Sprintf("isValidJSON(ifNull(%[1]s, '')) AND JSONType(ifNull(%[1]s, '')) = 'Array'", arrayCol)
		return fmt.Sprintf("((%[1]s IN ? AND NOT (%[3]s)) OR hasAny(JSONExtract(ifNull(%[2]s, ''), 'Array(String)'), [%[4]s]))", scalarCol, arrayCol, isArray, placeholders), args
	case "sqlite":
		// json_each over the raw column errors on malformed JSON, and SQLite
		// does not promise to short-circuit a guard written beside it, so the
		// guard picks what json_each reads instead.
		isArray := fmt.Sprintf("%[1]s IS NOT NULL AND json_valid(%[1]s) AND json_type(%[1]s) = 'array'", arrayCol)
		return fmt.Sprintf("((%[1]s IN ? AND NOT (%[3]s)) OR EXISTS (SELECT 1 FROM json_each(CASE WHEN %[3]s THEN %[2]s ELSE '[]' END) WHERE value IN ?))", scalarCol, arrayCol, isArray), []interface{}{ids, ids}
	}
	return scalarCol + " IN ?", []interface{}{ids}
}

// teamOrBUFanoutFrom is the Postgres implementation behind dimensionFanoutFrom
// (dialectsql.go): a FROM subquery (aliased AS logs) that fans each log row out
// to one row per associated team / business unit / customer, exposing derived
// `dim_id` and `dim_name` columns alongside all original log columns (l.*) so
// DAC scope and filters still resolve. Rows with the JSON-array column set are
// unnested (id+name aligned by ordinality); rows without it (pre-upgrade or
// VK-team logs) fall back to the scalar id/name — so historical logs keep
// contributing. The two branches are mutually exclusive, so no row is counted
// twice for the same dimension value. Returns ("", false) for non-fan-out
// dimensions. idCol is the scalar id column ("team_id" / "business_unit_id"),
// which both the ranking and histogram dimensions resolve to. No bind args: all
// identifiers are internal constants.
//
// The emitted text is pinned: the filter matviews are built from it
// (multiValueFilterMatViewBody), and repairMatViewShapes treats a changed body
// as drift and drops the views on boot. Change it only when a rebuild is
// intended.
func teamOrBUFanoutFrom(idCol string) (string, bool) {
	arrIDs, arrNames, scalarName, ok := fanoutDimensionColumns(idCol)
	if !ok {
		return "", false
	}
	return fmt.Sprintf(`(
	SELECT l.*, fan.dim_id AS dim_id, fan.dim_name AS dim_name
	FROM logs l
	CROSS JOIN LATERAL (
		SELECT t.value AS dim_id, COALESCE(n.value, '') AS dim_name
		FROM jsonb_array_elements_text(l.%[1]s::jsonb) WITH ORDINALITY AS t(value, ord)
		LEFT JOIN jsonb_array_elements_text(l.%[2]s::jsonb) WITH ORDINALITY AS n(value, ord) ON n.ord = t.ord
		WHERE l.%[1]s IS NOT NULL AND l.%[1]s IS JSON ARRAY
		UNION ALL
		SELECT l.%[3]s, COALESCE(l.%[4]s, '')
		WHERE l.%[1]s IS NULL OR l.%[1]s IS NOT JSON ARRAY
	) AS fan
) AS logs`, arrIDs, arrNames, idCol, scalarName), true
}

// Rollup dimensions (team / business unit / customer / user / virtual key)
// group owner-less traffic under a synthetic "Unassigned" entry rather than
// dropping it, so the rollup still reconciles to total spend.
//
// How a request is attributed depends on whether the dimension has a
// multi-value column. Team / business unit / customer do: the enterprise
// user/AP path is the only writer that knows a request's full hierarchy, and it
// records it in the JSON-array columns (team_ids, customer_ids, ...) while
// leaving the scalar column NULL. The aggregate readers therefore fan those
// rows out to every id they carry (dimensionFanoutFrom), falling back to the
// scalar column for rows that have no array — otherwise all enterprise traffic
// collapses into "Unassigned". A request touching N teams is credited in full
// to each, so the per-dimension breakdown is NOT additive: it answers "what did
// this team consume", not "how does org spend divide". DimensionRankingResult
// reports TotalActualRequests alongside TotalAttributedRequests so the UI can
// show both. User and virtual key have no array column and stay single-owner.
//
// Rows the caller may read but whose id on the dimension it may not be shown
// (see applyDimensionCeiling) collapse into a second synthetic "Other" entry,
// so the rollup reconciles to the caller's totals without naming the entity.
const (
	unassignedDimensionID   = "unassigned"
	unassignedDimensionName = "Unassigned"
	otherDimensionID        = "other"
	otherDimensionName      = "Other"
)

// UnassignedDimensionID is the id of the synthetic Unassigned ranking bucket,
// so callers that decorate rankings can tell it apart from a real entity.
const UnassignedDimensionID = unassignedDimensionID

// OtherDimensionID is the id of the synthetic Other ranking bucket that holds
// the caller's rows whose entity it may not be shown.
const OtherDimensionID = otherDimensionID

// isBucketedDimension reports whether a scalar id column is a rollup dimension
// that uses the Unassigned bucket: rows with no owner collapse into a synthetic
// "Unassigned" entry instead of being dropped, so the rollup reconciles to
// total spend. idCol is an internal constant.
func isBucketedDimension(idCol string) bool {
	switch idCol {
	case "team_id", "business_unit_id", "customer_id", "user_id", "virtual_key_id", "project_id":
		return true
	}
	return false
}

// bucketedIDExpr maps the scalar dimension id to itself, or to the synthetic
// unassigned id when NULL/empty, so unattributed traffic collapses into one
// bucket. COALESCE + NULLIF are standard SQL (dialect-agnostic). idCol is an
// internal constant, so the interpolation carries no user input.
func bucketedIDExpr(idCol string) string {
	return fmt.Sprintf("COALESCE(NULLIF(%s, ''), '%s')", idCol, unassignedDimensionID)
}

// ModelRouterOrRuleID and ModelRouterOrRuleName read a log's router: the model router that took
// it, or for a row with no router (written before model routers replaced routing rules, or by a
// node still on that release) its routing rule, whose id the router it became kept or lists in
// its meta. The model router filter list and ranking read them as their id and name columns.
const (
	ModelRouterOrRuleID   = "CASE WHEN COALESCE(model_router_id, '') = '' THEN routing_rule_id ELSE model_router_id END"
	ModelRouterOrRuleName = "CASE WHEN COALESCE(model_router_id, '') = '' THEN routing_rule_name ELSE model_router_name END"
)

// noModelRouter holds for a row no model router took: one from before model routers replaced
// routing rules, or from a node still on that release.
const noModelRouter = "(model_router_id IS NULL OR model_router_id = '')"

// modelRouterOrRulePresent and modelRouterOrRuleNamed hold for the rows whose ModelRouterOrRuleID
// is set, and whose ModelRouterOrRuleName is too. They select the same rows as those CASE
// expressions compared with the empty string, but on the columns themselves, which the planner
// has statistics for and an index on either can serve.
const (
	modelRouterOrRulePresent = "(model_router_id <> '' OR routing_rule_id <> '')"
	modelRouterOrRuleNamed   = "((model_router_id <> '' AND model_router_name <> '') OR (" + noModelRouter + " AND routing_rule_id <> '' AND routing_rule_name <> ''))"
)

// idPresent is the condition for a row whose idCol is set: modelRouterOrRulePresent for the model
// router dimension, whose id is an expression, else the column compared with NULL and the empty
// string.
func idPresent(idCol string) string {
	if idCol == ModelRouterOrRuleID {
		return modelRouterOrRulePresent
	}
	return fmt.Sprintf("%s IS NOT NULL AND %s != ''", idCol, idCol)
}

// applyModelRouterFilter narrows q to the rows of the model routers and routing rules f names. A
// router's rows are the rows it took and, from before model routers, the rows with no router whose
// routing rule is one the caller names for it (its own id, or one in its meta). The logs table and
// mv_logs_hourly carry both columns, so both read through this one predicate. "No router" is
// written on the column itself (noModelRouter), which the planner has statistics for. searchLogs
// reads the logs table without the rules' half when none of their rows falls in its window
// (routerFilterForRawReads).
func applyModelRouterFilter(q *gorm.DB, f SearchFilters) *gorm.DB {
	switch {
	case len(f.ModelRouterIDs) > 0 && len(f.RoutingRuleIDs) > 0:
		return q.Where("(model_router_id IN ? OR ("+noModelRouter+" AND routing_rule_id IN ?))", f.ModelRouterIDs, f.RoutingRuleIDs)
	case len(f.ModelRouterIDs) > 0:
		return q.Where("model_router_id IN ?", f.ModelRouterIDs)
	case len(f.RoutingRuleIDs) > 0:
		return q.Where(noModelRouter+" AND routing_rule_id IN ?", f.RoutingRuleIDs)
	}
	return q
}

// routerFilterForRawReads drops the routing rules from a model router filter when none of their
// rows falls in the window. The filter's OR across model_router_id and routing_rule_id stops the
// list from reading either index newest-first; without the rules it reads idx_logs_model_router_ts
// like any other filter. Otherwise, including when the probe fails, filters are returned as given.
//
// The probe leaves out every other condition, so finding no row proves the rules match none. Its
// ORDER BY keeps the planner on idx_logs_routing_rule_ts instead of a table scan. A request ID
// lookup ignores the window and ClickHouse has no index on routing_rule_id, so both skip it.
func (s *RDBLogStore) routerFilterForRawReads(ctx context.Context, filters SearchFilters) SearchFilters {
	if len(filters.ModelRouterIDs) == 0 || len(filters.RoutingRuleIDs) == 0 || filters.RequestID != "" {
		return filters
	}
	dialect := s.db.Dialector.Name()
	if dialect != "postgres" && dialect != "sqlite" {
		return filters
	}
	probe := s.db.WithContext(ctx).Model(&Log{}).Select("1").Where("routing_rule_id IN ?", filters.RoutingRuleIDs)
	if filters.StartTime != nil {
		placeholder, arg := timestampBound(dialect, *filters.StartTime, lowerTimeBound)
		probe = probe.Where("timestamp >= "+placeholder, arg)
	}
	if filters.EndTime != nil {
		placeholder, arg := timestampBound(dialect, *filters.EndTime, upperTimeBound)
		probe = probe.Where("timestamp <= "+placeholder, arg)
	}
	var found []int
	if err := probe.Order("routing_rule_id DESC, timestamp DESC").Limit(1).Find(&found).Error; err != nil || len(found) > 0 {
		return filters
	}
	filters.RoutingRuleIDs = nil
	return filters
}

// dimensionReadSource describes how the aggregate dimension readers (rankings +
// the cost / token / latency histograms) must read the logs table for one
// dimension: which relation to select from, which expression yields the
// dimension id, and which column holds its display name.
type dimensionReadSource struct {
	// FromSQL is the fan-out subquery to read from, or "" to read the logs
	// table directly.
	FromSQL string
	// IDExpr is the expression to group and order on.
	IDExpr string
	// NameCol holds the display name, or "" when the dimension has none.
	NameCol string
	// Bucketed reports that owner-less rows collapse into unassignedDimensionID.
	Bucketed bool
	// FannedOut reports that FromSQL emits one row per (request, dimension
	// value) pair, so attributed requests may exceed actual requests.
	FannedOut bool
}

// dimensionReadSourceFor resolves how to read a dimension. Team / customer /
// business unit fan out to every id in their JSON-array column when the dialect
// supports it, falling back to the scalar column for rows without an array;
// user / virtual key have no array column and keep single-owner scalar
// attribution with an Unassigned bucket; every other dimension (provider, app,
// user agent) reads its scalar column with no bucket. idCol / nameCol come from
// DimensionColumnDef or histogramDimensionColumn and are internal constants.
func (s *RDBLogStore) dimensionReadSourceFor(idCol, nameCol string) dimensionReadSource {
	src := dimensionReadSource{NameCol: nameCol, Bucketed: isBucketedDimension(idCol)}
	if !src.Bucketed {
		src.IDExpr = idCol
		return src
	}
	if from, ok := dimensionFanoutFrom(s.db.Dialector.Name(), idCol); ok {
		src.FromSQL = from
		src.FannedOut = true
		src.IDExpr = bucketedIDExpr("dim_id")
		if nameCol != "" {
			src.NameCol = "dim_name"
		}
		return src
	}
	src.IDExpr = bucketedIDExpr(idCol)
	return src
}

// base starts a query against the resolved relation. db must already be
// ScopedDB(ctx) when row visibility matters — the fan-out subquery re-exposes
// every log column via l.*, so scope and filter predicates resolve against the
// source row exactly as they do on the base table.
//
// The subquery already carries its own `AS logs` alias (the filter matviews are
// built from that same text), so it is passed as a bind expression rather than
// wrapped again: inlining it into Table() would also make GORM's leftmost-match
// table regexp latch onto the "AS dim_id" inside the SQL. The statement table is
// set explicitly because that regexp cannot see through the bind — it must stay
// "logs", which is the alias applyRootsOnlyFilter correlates against.
func (src dimensionReadSource) base(db *gorm.DB) *gorm.DB {
	if src.FromSQL == "" {
		return db.Model(&Log{})
	}
	tx := db.Table("?", gorm.Expr(src.FromSQL))
	tx.Statement.Table = "logs"
	return tx
}

func (s *RDBLogStore) applyAgentContextFilter(baseQuery *gorm.DB, agentNames []string, startTime, endTime *time.Time) *gorm.DB {
	if len(agentNames) == 0 {
		return baseQuery
	}

	contexts := s.ScopedDB(baseQuery.Statement.Context).
		Model(&AgentLog{}).
		Distinct("context_id").
		Where("agent_name IN ?", agentNames).
		Where("context_id IS NOT NULL AND context_id <> ''")
	if startTime != nil {
		placeholder, arg := timestampBound(s.db.Dialector.Name(), *startTime, lowerTimeBound)
		contexts = contexts.Where("timestamp >= "+placeholder, arg)
	}
	if endTime != nil {
		placeholder, arg := timestampBound(s.db.Dialector.Name(), *endTime, upperTimeBound)
		contexts = contexts.Where("timestamp <= "+placeholder, arg)
	}
	return baseQuery.Where("session_id IN (?)", contexts)
}

// applyTopicFilter narrows a logs query to the requests Warp filed under any
// of the topics or themes, by id.
//
// A request's topic lives in warp_topic_assignments, not on the log row, so
// the filter is a membership test against that table. An id names a topic,
// the topics merged into it, or the topics of a theme. A merged topic's
// requests were never refiled (see MaintainTopics in framework/warp), and
// upkeep keeps every merged topic pointing at a live survivor and carrying
// its survivor's theme, so one level of merged_into and one of parent_id is
// the whole tree. The id list is bound three times, which at the 50 ids a
// request may name is well inside any backend's parameter limit.
//
// Only topics still in use are followed through merged_into and parent_id. A
// topic a later run retired keeps the theme and survivor it pointed at -
// retiring changes only its status - but its requests are no longer theirs,
// and Warp's own counts leave them out. Merged topics are followed: their
// requests count under the survivor. A retired topic named directly still
// matches through topic_id.
//
// Not scoped on its own: the assignment rows are only a key into the logs
// table, and the caller's access scope applies to the log rows that come
// back.
func applyTopicFilter(baseQuery *gorm.DB, topicIDs []string) *gorm.DB {
	return baseQuery.Where(
		"id IN (SELECT log_id FROM warp_topic_assignments WHERE topic_id IN ? OR topic_id IN (SELECT id FROM warp_topics WHERE (merged_into IN ? OR parent_id IN ?) AND status <> ?))",
		topicIDs, topicIDs, topicIDs, WarpTopicStatusRetired,
	)
}

// applyFilters applies search filters to a GORM query. Callers are
// responsible for starting from ScopedDB(ctx) when row visibility
// should be respected; this helper only adds the per-call filter
// predicates.
func (s *RDBLogStore) applyFilters(baseQuery *gorm.DB, filters SearchFilters) *gorm.DB {
	if filters.RealtimeInputItemID != "" {
		switch s.db.Dialector.Name() {
		case "postgres":
			fragment, _ := sonic.Marshal(map[string]any{"realtime_input_items": []map[string]string{{"id": filters.RealtimeInputItemID}}})
			baseQuery = baseQuery.Where("metadata IS JSON OBJECT AND metadata::jsonb @> ?::jsonb", string(fragment))
		case "clickhouse":
			baseQuery = baseQuery.Where("isValidJSON(metadata) AND arrayExists(item -> JSONExtractString(item, 'id') = ?, JSONExtractArrayRaw(ifNull(metadata, '{}'), 'realtime_input_items'))", filters.RealtimeInputItemID)
		default:
			baseQuery = baseQuery.Where("json_valid(metadata) AND EXISTS (SELECT 1 FROM json_each(metadata, '$.realtime_input_items') AS realtime_item WHERE json_extract(realtime_item.value, '$.id') = ?)", filters.RealtimeInputItemID)
		}
	}
	if len(filters.Providers) > 0 {
		baseQuery = baseQuery.Where("provider IN ?", filters.Providers)
	}
	if len(filters.Models) > 0 {
		// Match either the wire model or the canonical model name so that
		// filtering by a canonical model (e.g. gpt-4o-mini) also surfaces
		// requests routed through an alias whose wire model differs. Parens
		// keep the OR grouped when GORM ANDs this with the other predicates.
		baseQuery = baseQuery.Where("(model IN ? OR canonical_model_name IN ?)", filters.Models, filters.Models)
	}
	if len(filters.Aliases) > 0 {
		baseQuery = baseQuery.Where("alias IN ?", filters.Aliases)
	}
	if len(filters.Status) > 0 {
		baseQuery = baseQuery.Where("status IN ?", filters.Status)
	}
	if len(filters.StopReasons) > 0 {
		baseQuery = baseQuery.Where("stop_reason IN ?", filters.StopReasons)
	}
	if len(filters.ComplexityTiers) > 0 {
		baseQuery = baseQuery.Where("complexity_tier IN ?", filters.ComplexityTiers)
	}
	if len(filters.ComplexityMechanisms) > 0 {
		baseQuery = baseQuery.Where("complexity_mechanism IN ?", filters.ComplexityMechanisms)
	}
	baseQuery = applyModelRouterFilter(baseQuery, filters)
	if len(filters.AgentNames) > 0 {
		baseQuery = s.applyAgentContextFilter(baseQuery, filters.AgentNames, filters.StartTime, filters.EndTime)
	}
	if filters.SessionID != "" {
		baseQuery = baseQuery.Where("session_id = ?", filters.SessionID)
	}
	if filters.AgentCorrelationID != "" {
		baseQuery = baseQuery.Where("agent_correlation_id = ?", filters.AgentCorrelationID)
	}
	if len(filters.Objects) > 0 {
		baseQuery = applyObjectsFilter(baseQuery, filters.Objects)
	}
	if filters.ParentRequestID != "" {
		// A row is never its own child: parent_request_id is client-settable, and
		// a self-referencing row already lists as a root (see applyRootsOnlyFilter),
		// so without this it would also appear inside its own expansion.
		baseQuery = baseQuery.Where("parent_request_id = ? AND id <> parent_request_id", filters.ParentRequestID)
		if filters.FallbackHopsOnly {
			baseQuery = baseQuery.Where("fallback_index > 0")
		}
	} else if filters.RootsOnly && filters.RequestID == "" {
		// An explicit ID lookup targets exactly one row; collapsing it as a
		// non-root would hide the very row that was pasted.
		baseQuery = s.applyRootsOnlyFilter(baseQuery, filters)
	}
	if filters.SessionGroupingActive() {
		baseQuery = s.applySessionRootFilter(baseQuery, filters)
	}
	if len(filters.SelectedKeyIDs) > 0 {
		baseQuery = baseQuery.Where("selected_key_id IN ?", filters.SelectedKeyIDs)
	}
	if len(filters.VirtualKeyIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("virtual_key_id", filters.VirtualKeyIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.TeamIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "team_id", "team_ids", filters.TeamIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.CustomerIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "customer_id", "customer_ids", filters.CustomerIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.UserIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("user_id", filters.UserIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	// Scalar, unlike the team, customer and business-unit dimensions: a request is scoped to at most
	// one project, so there is no array column to OR against.
	if len(filters.ProjectIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("project_id", filters.ProjectIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.TopicIDs) > 0 {
		baseQuery = applyTopicFilter(baseQuery, filters.TopicIDs)
	}
	if len(filters.BusinessUnitIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "business_unit_id", "business_unit_ids", filters.BusinessUnitIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.EntityIDs) > 0 {
		sql, args := entityIDsFilterSQL(s.db.Dialector.Name(), filters.EntityIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.UserAgents) > 0 {
		baseQuery = baseQuery.Where("user_agent IN ?", filters.UserAgents)
	}
	if len(filters.Apps) > 0 {
		baseQuery = baseQuery.Where("app IN ?", filters.Apps)
	}
	if len(filters.RoutingEngineUsed) > 0 {
		// Find logs whose routing_engines_used (comma-separated) contains ANY of the specified engines
		baseQuery = applyCommaListOverlapFilter(baseQuery, s.db.Dialector.Name(), "routing_engines_used", filters.RoutingEngineUsed)
	}
	if len(filters.ToolCallNames) > 0 {
		// Find logs whose response called ANY of the specified function names
		baseQuery = applyCommaListOverlapFilter(baseQuery, s.db.Dialector.Name(), "tool_call_names", filters.ToolCallNames)
	}
	if filters.RequestID != "" {
		// The log primary key is the request ID, so this is an exact PK lookup. A
		// unique ID must not be hidden by the selected window, so the time-range
		// clauses are skipped for it.
		baseQuery = baseQuery.Where("id = ?", filters.RequestID)
	} else {
		if filters.StartTime != nil {
			placeholder, arg := timestampBound(s.db.Dialector.Name(), *filters.StartTime, lowerTimeBound)
			baseQuery = baseQuery.Where("timestamp >= "+placeholder, arg)
		}
		if filters.EndTime != nil {
			placeholder, arg := timestampBound(s.db.Dialector.Name(), *filters.EndTime, upperTimeBound)
			baseQuery = baseQuery.Where("timestamp <= "+placeholder, arg)
		}
	}
	if filters.MinLatency != nil {
		baseQuery = baseQuery.Where("latency >= ?", *filters.MinLatency)
	}
	if filters.MaxLatency != nil {
		baseQuery = baseQuery.Where("latency <= ?", *filters.MaxLatency)
	}
	if filters.MinTokens != nil {
		baseQuery = baseQuery.Where("total_tokens >= ?", *filters.MinTokens)
	}
	if filters.MaxTokens != nil {
		baseQuery = baseQuery.Where("total_tokens <= ?", *filters.MaxTokens)
	}
	if filters.MinCost != nil {
		baseQuery = baseQuery.Where("cost >= ?", *filters.MinCost)
	}
	if filters.MaxCost != nil {
		baseQuery = baseQuery.Where("cost <= ?", *filters.MaxCost)
	}
	if filters.MissingCostOnly {
		// cost is null and status is not error
		baseQuery = baseQuery.Where(
			"(cost IS NULL OR cost <= 0) AND status NOT IN ('error') AND COALESCE(batch_debug, '') NOT LIKE ?",
			"%\"echo\":true%")
	}
	if filters.SafeguardClassifierOnly {
		if expr, ok := jsonTopLevelNumberExpr(s.db.Dialector.Name(), "safeguards", "stage"); ok {
			baseQuery = baseQuery.Where(expr+" IN ?", []string{"1", "2"})
		}
	}
	if len(filters.CacheHitTypes) > 0 {
		// Only keep allowed values to avoid passing arbitrary input into the JSON path expression.
		valid := make([]string, 0, len(filters.CacheHitTypes))
		for _, t := range filters.CacheHitTypes {
			if t == "direct" || t == "semantic" {
				valid = append(valid, t)
			}
		}
		if len(valid) > 0 {
			switch s.db.Dialector.Name() {
			case "postgres":
				// Match the same loose-JSON guard used by aggregateCacheHits so the regex extract is safe.
				baseQuery = baseQuery.Where(
					cacheDebugJSONGuard+" AND "+cacheDebugHitTypeExpr+" IN ?",
					valid,
				)
			case "clickhouse":
				baseQuery = baseQuery.Where(
					"cache_debug IS NOT NULL AND cache_debug != '' AND isValidJSON(cache_debug) AND JSONExtractString(cache_debug, 'hit_type') IN ?",
					valid,
				)
			default:
				baseQuery = baseQuery.Where(
					"cache_debug IS NOT NULL AND cache_debug != '' AND json_valid(cache_debug) AND json_extract(cache_debug, '$.hit_type') IN ?",
					valid,
				)
			}
		}
	}
	// Filtered with the same expression the error_type and error_code rankings
	// group by, so a ranking row and the rows behind it can never disagree about
	// what a request's error type is. The values are bound, not spliced; only the
	// constant column and key names reach the SQL text.
	for _, errorFilter := range []struct {
		field  string
		values []string
	}{{"type", filters.ErrorTypes}, {"code", filters.ErrorCodes}} {
		if len(errorFilter.values) == 0 {
			continue
		}
		if expr, ok := jsonObjectFieldExpr(s.db.Dialector.Name(), "error_details", "error", errorFilter.field); ok {
			baseQuery = baseQuery.Where(expr+" IN ?", errorFilter.values)
		}
	}
	if len(filters.StatusCodes) > 0 {
		if expr, ok := jsonTopLevelNumberExpr(s.db.Dialector.Name(), "error_details", "status_code"); ok {
			codes := make([]string, len(filters.StatusCodes))
			for i, code := range filters.StatusCodes {
				codes[i] = strconv.Itoa(code)
			}
			baseQuery = baseQuery.Where(expr+" IN ?", codes)
		}
	}
	if len(filters.GuardrailOutcomes) > 0 {
		baseQuery = s.applyGuardrailOutcomeFilter(baseQuery, filters.GuardrailOutcomes)
	}
	if len(filters.GuardrailActions) > 0 || len(filters.GuardrailRuleIDs) > 0 || len(filters.GuardrailProfileIDs) > 0 || len(filters.GuardrailPhases) > 0 {
		baseQuery = s.applyGuardrailMatchFilter(baseQuery, filters)
	}
	if filters.ContentSearch != "" {
		dialect := s.db.Dialector.Name()
		if dialect == "postgres" {
			// Must match the idx_logs_content_summary_fts expression exactly (incl. the
			// left() cap) so the planner uses the GIN expression index.
			baseQuery = baseQuery.Where(fmt.Sprintf("to_tsvector('simple', left(content_summary, %d)) @@ plainto_tsquery('simple', ?)", ftsInputCharLimit), filters.ContentSearch)
		} else {
			baseQuery = baseQuery.Where("content_summary LIKE ?", "%"+filters.ContentSearch+"%")
		}
	}
	if len(filters.MetadataFilters) > 0 {
		dialect := s.db.Dialector.Name()
		// Values for one key are alternatives (OR); separate keys must all match (AND). Invalid keys
		// are dropped before anything is added, so a filter that ends up empty adds no guard either.
		var metadataConds []string
		var metadataArgs [][]interface{}
		for key, values := range filters.MetadataFilters {
			if !isValidMetadataKey(key) || len(values) == 0 {
				continue
			}
			if len(values) > MaxMetadataFilterValuesPerKey {
				values = values[:MaxMetadataFilterValuesPerKey]
			}
			conds := make([]string, 0, len(values))
			args := make([]interface{}, 0, len(values)*4)
			for _, value := range values {
				cond, condArgs := metadataValueCondition(dialect, key, value)
				conds = append(conds, cond)
				args = append(args, condArgs...)
			}
			metadataConds = append(metadataConds, "("+strings.Join(conds, " OR ")+")")
			metadataArgs = append(metadataArgs, args)
		}
		if len(metadataConds) > 0 {
			// Guard must match the partial-index predicate so the planner uses the GIN index.
			// SQLite does not support IS JSON OBJECT, so fall back to the equivalent json_type check.
			switch dialect {
			case "postgres":
				baseQuery = baseQuery.Where("metadata IS NOT NULL AND metadata IS JSON OBJECT")
			case "clickhouse":
				baseQuery = baseQuery.Where("metadata IS NOT NULL AND isValidJSON(metadata)")
			default:
				baseQuery = baseQuery.Where("metadata IS NOT NULL AND json_valid(metadata) AND json_type(metadata) = 'object'")
			}
			for i, cond := range metadataConds {
				baseQuery = baseQuery.Where(cond, metadataArgs[i]...)
			}
		}
	}
	return baseQuery
}

// metadataValueCondition is the SQL predicate (with its args) matching rows whose metadata holds
// value under key. key must already have passed isValidMetadataKey.
func metadataValueCondition(dialect, key, value string) (string, []interface{}) {
	switch dialect {
	case "postgres":
		// Use @> containment operator to leverage GIN index on metadata::jsonb.
		// Caller metadata comes from HTTP headers and is stored as JSON strings, so
		// match as a string to avoid a type mismatch with jsonb. "true" and "false"
		// also match the JSON booleans that Bifrost itself writes (usage_not_charged).
		stringFragment := fmt.Sprintf(`{%q: %q}`, key, value)
		if isMetadataBoolValue(value) {
			return "(metadata::jsonb @> ?::jsonb OR metadata::jsonb @> ?::jsonb)",
				[]interface{}{stringFragment, fmt.Sprintf(`{%q: %s}`, key, value)}
		}
		return "metadata::jsonb @> ?::jsonb", []interface{}{stringFragment}
	case "clickhouse":
		// Match as strings via JSONExtractString (see postgres note). JSONExtractString
		// returns "" for a JSON boolean, so "true" and "false" also check the raw value.
		if isMetadataBoolValue(value) {
			return "(JSONExtractString(metadata, ?) = ? OR JSONExtractRaw(metadata, ?) = ?)",
				[]interface{}{key, value, key, value}
		}
		return "JSONExtractString(metadata, ?) = ?", []interface{}{key, value}
	default:
		// SQLite: quote the member name so dots/hyphens stay part of the key
		path := `$."` + key + `"`
		if isMetadataBoolValue(value) {
			// json_extract returns 1 for a JSON true, so the boolean is matched by
			// json_type; the string form by json_extract, which returns it as text.
			return "(json_type(metadata, ?) = ? OR json_extract(metadata, ?) = ?)",
				[]interface{}{path, value, path, value}
		}
		// Numeric and string values: compare both as-is and as text
		return "(json_extract(metadata, ?) = ? OR CAST(json_extract(metadata, ?) AS TEXT) = ?)", []interface{}{path, value, path, value}
	}
}

// applyGuardrailOutcomeFilter keeps rows a guardrail blocked or flagged. Only
// known outcomes reach the SQL; an unsupported dialect or an all-unknown list
// matches nothing rather than silently returning every log.
func (s *RDBLogStore) applyGuardrailOutcomeFilter(baseQuery *gorm.DB, outcomes []string) *gorm.DB {
	dialect := s.db.Dialector.Name()
	clauses := make([]string, 0, 3)
	args := make([]any, 0, 1)
	if slices.Contains(outcomes, GuardrailOutcomeBlocked) {
		if expr, ok := jsonObjectFieldExpr(dialect, "error_details", "error", "type"); ok {
			clauses = append(clauses, expr+" = ?")
			args = append(args, guardrailInterventionErrorType)
		}
		if expr, ok := jsonArrayNotEmptyExpr(dialect, "guardrail_debug", "interventions"); ok {
			clauses = append(clauses, expr)
		}
	}
	if slices.Contains(outcomes, GuardrailOutcomeDetected) {
		if expr, ok := jsonArrayNotEmptyExpr(dialect, "guardrail_debug", "detections"); ok {
			clauses = append(clauses, expr)
		}
	}
	if len(clauses) == 0 {
		return baseQuery.Where("1 = 0")
	}
	return baseQuery.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

// Guardrail match actions accepted by SearchFilters.GuardrailActions: what a
// guardrail did for one recorded match, as the logs UI labels it.
const (
	GuardrailMatchActionBlocked   = "blocked"
	GuardrailMatchActionRedacted  = "redacted"
	GuardrailMatchActionDetected  = "detected"
	GuardrailMatchActionMonitored = "monitored"
)

// applyGuardrailMatchFilter keeps rows with one recorded guardrail match that
// meets every set guardrail match filter. An intervention is a block; a
// detection is labelled by its action unless it was not enforced, which makes
// it monitored, matching how the logs UI labels each match. A block logged
// before interventions were recorded names no rule, profile or phase, so it is
// matched by its error type only when none of those is asked for. Unknown
// actions are dropped, and a list of only unknown ones matches nothing rather
// than every log.
func (s *RDBLogStore) applyGuardrailMatchFilter(baseQuery *gorm.DB, filters SearchFilters) *gorm.DB {
	dialect := s.db.Dialector.Name()
	elem, ok := newJSONArrayElementSQL(dialect)
	if !ok {
		return baseQuery.Where("1 = 0")
	}
	actions := filters.GuardrailActions
	if len(actions) == 0 {
		actions = []string{GuardrailMatchActionBlocked, GuardrailMatchActionRedacted, GuardrailMatchActionDetected, GuardrailMatchActionMonitored}
	}

	// The rule, profile and phase conditions apply to the same match as the action.
	var shared []string
	var sharedArgs []any
	if len(filters.GuardrailRuleIDs) > 0 {
		shared = append(shared, elem.num("rule_id")+" IN ?")
		sharedArgs = append(sharedArgs, filters.GuardrailRuleIDs)
	}
	if len(filters.GuardrailProfileIDs) > 0 {
		shared = append(shared, elem.num("profile_id")+" IN ?")
		sharedArgs = append(sharedArgs, filters.GuardrailProfileIDs)
	}
	if len(filters.GuardrailPhases) > 0 {
		shared = append(shared, elem.str("phase")+" IN ?")
		sharedArgs = append(sharedArgs, filters.GuardrailPhases)
	}

	enforced := elem.boolean("enforced") + " <> 'false'"
	detectionAction := "COALESCE(" + elem.str("action") + ", '')"
	var detectionConds []string
	for _, action := range actions {
		switch action {
		case GuardrailMatchActionBlocked:
			detectionConds = append(detectionConds, "("+detectionAction+" = 'block' AND "+enforced+")")
		case GuardrailMatchActionRedacted:
			detectionConds = append(detectionConds, "("+detectionAction+" IN ('redact', 'transform') AND "+enforced+")")
		case GuardrailMatchActionDetected:
			detectionConds = append(detectionConds, "("+detectionAction+" NOT IN ('block', 'redact', 'transform') AND "+enforced+")")
		case GuardrailMatchActionMonitored:
			detectionConds = append(detectionConds, "("+elem.boolean("enforced")+" = 'false')")
		}
	}

	var clauses []string
	var args []any
	if slices.Contains(actions, GuardrailMatchActionBlocked) {
		if len(shared) == 0 {
			if expr, ok := jsonArrayNotEmptyExpr(dialect, "guardrail_debug", "interventions"); ok {
				clauses = append(clauses, expr)
			}
			if expr, ok := jsonObjectFieldExpr(dialect, "error_details", "error", "type"); ok {
				clauses = append(clauses, expr+" = ?")
				args = append(args, guardrailInterventionErrorType)
			}
		} else {
			clauses = append(clauses, elem.exists("guardrail_debug", "interventions", strings.Join(shared, " AND ")))
			args = append(args, sharedArgs...)
		}
	}
	if len(detectionConds) > 0 {
		cond := "(" + strings.Join(detectionConds, " OR ") + ")"
		if len(shared) > 0 {
			cond += " AND " + strings.Join(shared, " AND ")
		}
		clauses = append(clauses, elem.exists("guardrail_debug", "detections", cond))
		args = append(args, sharedArgs...)
	}
	if len(clauses) == 0 {
		return baseQuery.Where("1 = 0")
	}
	return baseQuery.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

// applyRootsOnlyFilter hides rows that nest under another row already present in
// this same result set, so each fallback chain lists as its root request.
//
// The parent set is the *filtered, scoped* population, not the whole table: a
// row is only hidden when the row it points at would itself be listed. This is
// what keeps a chain from vanishing when a filter matches only part of it —
// with `status=success` over a chain whose root errored and whose retry
// succeeded, the root fails the filter, so the retry is not hidden and lists as
// its own root instead of disappearing. It also means the subquery inherits the
// caller's QueryScope and time window: a child whose parent is invisible to
// this caller, or falls outside the range, is promoted rather than dropped.
//
// Rows whose parent_request_id is a client/provider session string (baggage,
// realtime `sess_…`) match no log id and stay top-level, as do self-referencing
// rows — parent_request_id is client-settable, and a row that points at itself
// would otherwise be unreachable from any view.
func (s *RDBLogStore) applyRootsOnlyFilter(baseQuery *gorm.DB, filters SearchFilters) *gorm.DB {
	ctx := baseQuery.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cond, sub := s.chainRootCondition(ctx, filters, "logs")
	return baseQuery.Where(cond, sub)
}

// applySessionRootFilter collapses each session to a single listed row, so a
// long conversation takes one line in the table instead of one per turn.
//
// The row kept is the session's earliest row that is itself a chain root,
// ordered by (timestamp, id) so a tie between rows written in the same instant
// resolves the same way on every backend. Requiring the peer to be a chain root
// matters: a fallback attempt inside the session is already hidden by
// RootsOnly, and if it were allowed to suppress its peers the session's real
// root would be hidden too and the whole session would vanish from the list.
//
// Like applyRootsOnlyFilter, the peer set is the *filtered, scoped* population,
// so a session whose first turn falls outside the current filters promotes the
// earliest surviving turn instead of disappearing. Rows with no session_id are
// untouched, and the NULL check short-circuits ahead of the anti-join.
func (s *RDBLogStore) applySessionRootFilter(baseQuery *gorm.DB, filters SearchFilters) *gorm.DB {
	ctx := baseQuery.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}

	// Same filters, minus the ones describing this query's shape. Clearing
	// GroupSessions stops the recursion the way clearing RootsOnly does.
	// An empty session_id is no session, the same as NULL: attachSessionAggregates
	// already skips it, so collapsing such rows together would fold several
	// sessionless requests onto one row carrying no rollup.
	peerFilters := filters
	peerFilters.RootsOnly = false
	peerFilters.GroupSessions = false
	peerFilters.ParentRequestID = ""

	if s.db.Dialector.Name() == "clickhouse" {
		// No correlated subqueries: pick each session's root once per query with
		// argMin over the same (timestamp, id) ordering, bounded by the inherited
		// filters. Nesting the chain-root test here is the uncorrelated NOT IN
		// form, which ClickHouse handles.
		chainRoot, parents := s.chainRootCondition(ctx, peerFilters, "logs")
		roots := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), peerFilters).
			Where("session_id IS NOT NULL AND session_id <> ''").
			Where(chainRoot, parents).
			Select("argMin(id, (timestamp, id)) AS id").
			Group("session_id")
		return baseQuery.Where("(session_id IS NULL OR session_id = '' OR id IN (?))", roots)
	}

	// Correlated anti-join elsewhere: "no earlier chain root shares my session".
	// The comparison is spelled out rather than written as a row value so it
	// plans against (session_id, timestamp) and runs on older SQLite.
	chainRoot, parents := s.chainRootCondition(ctx, peerFilters, "sess")
	peers := s.applyFilters(s.scopedLogsDB(ctx).Table("logs AS sess").Select("1"), peerFilters).
		Where("sess.session_id = logs.session_id").
		Where("(sess.timestamp < logs.timestamp OR (sess.timestamp = logs.timestamp AND sess.id < logs.id))").
		Where(chainRoot, parents)
	return baseQuery.Where("(logs.session_id IS NULL OR logs.session_id = '' OR NOT EXISTS (?))", peers)
}

// chainRootCondition builds the "this row is the root of its fallback chain"
// predicate for a row source aliased as `alias`, returning the SQL and the
// subquery it interpolates. It is written against an alias rather than bare
// column names so the same test can run on the outer query and nested inside
// another correlated subquery (session grouping picks the earliest row that is
// itself a chain root).
func (s *RDBLogStore) chainRootCondition(ctx context.Context, filters SearchFilters, alias string) (string, *gorm.DB) {
	// Same filters, minus the two that describe *this* query's shape rather than
	// which rows are listable. Clearing RootsOnly also stops the recursion.
	parentFilters := filters
	parentFilters.RootsOnly = false
	parentFilters.GroupSessions = false
	parentFilters.ParentRequestID = ""

	if s.db.Dialector.Name() == "clickhouse" {
		// ClickHouse has no correlated subqueries, so the parent id set is built
		// once per query. The inherited filters (crucially the time window) bound
		// it — an unfiltered `SELECT id FROM logs` would materialize every id in
		// the table on every page load.
		parents := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}).Select("id"), parentFilters)
		return fmt.Sprintf("(%[1]s.parent_request_id IS NULL OR %[1]s.parent_request_id = %[1]s.id OR %[1]s.parent_request_id NOT IN (?))", alias), parents
	}

	// Correlated form elsewhere: the PK lookup on the parent alias keeps this an
	// index probe per candidate row rather than a materialized anti-join.
	// Unqualified columns in the filter predicates bind to the inner scope, and
	// the parent alias is derived from the outer one so two nested uses of this
	// predicate never collide.
	parentAlias := "parent_" + alias
	parents := s.applyFilters(s.scopedLogsDB(ctx).Table("logs AS "+parentAlias).Select("1"), parentFilters).
		Where(parentAlias + ".id = " + alias + ".parent_request_id")
	return fmt.Sprintf("(%[1]s.parent_request_id IS NULL OR %[1]s.parent_request_id = %[1]s.id OR NOT EXISTS (?))", alias), parents
}

// Create inserts a new log entry into the database.
func (s *RDBLogStore) Create(ctx context.Context, entry *Log) error {
	if entry == nil {
		return fmt.Errorf("log entry is nil")
	}
	db := s.db.WithContext(ctx)
	return db.Create(entry).Error
}

// CreateIfNotExists inserts a new log entry only if it doesn't already exist.
// Uses ON CONFLICT DO NOTHING to handle duplicate key errors gracefully.
func (s *RDBLogStore) CreateIfNotExists(ctx context.Context, entry *Log) error {
	if entry == nil {
		return fmt.Errorf("log entry is nil")
	}
	db := s.db.WithContext(ctx)
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).Create(entry).Error
}

// maxInsertBindParams caps the bind parameters of one multi-row INSERT. SQLite
// allows 32,766 per statement and Postgres 65,535 (the Bind message counts them in
// an Int16), so the lower limit, minus headroom, keeps both dialects safe.
const maxInsertBindParams = 30000

// insertBatchSize returns how many rows of model fit in one multi-row INSERT under
// maxInsertBindParams, and the column count it used. A `logs` row binds about 117
// columns, so the writer's 1000-row batch would otherwise bind about 117k parameters
// and be rejected by both Postgres and SQLite.
func insertBatchSize(db *gorm.DB, model any) (int, int) {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil || len(stmt.Schema.DBNames) == 0 {
		return 100, 0
	}
	columns := len(stmt.Schema.DBNames)
	return max(1, maxInsertBindParams/columns), columns
}

// BatchCreateIfNotExists inserts multiple log entries in a single transaction.
// Uses ON CONFLICT DO NOTHING for idempotency. Entries are written in chunks
// sized by insertBatchSize so no single INSERT exceeds the parameter limit.
func (s *RDBLogStore) BatchCreateIfNotExists(ctx context.Context, entries []*Log) error {
	if len(entries) == 0 {
		return nil
	}
	db := s.db.WithContext(ctx)
	batchSize, _ := insertBatchSize(s.db, &Log{})
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).CreateInBatches(&entries, batchSize).Error
}

// Ping checks if the database is reachable.
func (s *RDBLogStore) Ping(ctx context.Context) error {
	return s.db.WithContext(ctx).Exec("SELECT 1").Error
}

// Update updates a log entry in the database.
func (s *RDBLogStore) Update(ctx context.Context, id string, entry any) error {
	serializedEntry, err := serializeLogUpdateEntry(entry)
	if err != nil {
		return err
	}

	tx := s.db.WithContext(ctx).Model(&Log{}).Where("id = ?", id).Updates(serializedEntry)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// BatchUpdate applies partial updates to multiple existing log rows in a single
// transaction. Each entry must carry an ID; only its non-zero fields are written
// (GORM Updates semantics), so output columns can be reconciled onto an existing
// row while its input columns are left intact.
//
// Unlike the single-row Update, a row that does not match is silently skipped
// rather than returning ErrNotFound: this is a best-effort batch reconciliation
// (e.g. evicted-pending recovery), and the absence of a row is not a failure of
// the whole batch. Callers that enqueue a partial-row insert before the matching
// update rely on insert-before-update ordering so the row is present by the time
// the update runs.
func (s *RDBLogStore) BatchUpdate(ctx context.Context, entries []*Log) error {
	if len(entries) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, entry := range entries {
			if entry == nil || entry.ID == "" {
				continue
			}
			serialized, err := serializeLogUpdateEntry(entry)
			if err != nil {
				return err
			}
			// content_summary is omitted: SerializeFields regenerates it from the
			// entry's own payload, and an output-only entry would otherwise replace
			// the input summary already on the row.
			if err := tx.Model(&Log{}).Where("id = ?", entry.ID).Omit("content_summary").Updates(serialized).Error; err != nil {
				return err
			}
			if entry.RealtimeInputCorrection != nil {
				if err := tx.Model(&Log{}).Where("id = ?", entry.ID).UpdateColumn("content_summary", entry.RealtimeInputCorrection.Summary).Error; err != nil {
					return err
				}
			}
			// Updates skips zero values, so a final "visible" (false) decision
			// would never clear a hidden flag saved earlier; write it explicitly.
			if err := tx.Model(&Log{}).Where("id = ?", entry.ID).UpdateColumn("content_hidden", entry.ContentHidden).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// BulkUpdateCost updates log costs in bulk, using a PostgreSQL-specific batched
// VALUES update when available and per-row updates for other dialects.
func (s *RDBLogStore) BulkUpdateCost(ctx context.Context, updates map[string]CostUpdate) error {
	if len(updates) == 0 {
		return nil
	}

	if s.db.Dialector.Name() == "postgres" {
		return s.bulkUpdateCostPostgres(ctx, updates)
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for id, u := range updates {
			if err := tx.Model(&Log{}).Where("id = ?", id).Updates(map[string]interface{}{
				"cost":            u.Total,
				"input_cost":      u.Input,
				"output_cost":     u.Output,
				"additional_cost": u.Additional,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// GetNodeUsageAfter returns per-budget cost and per-rate-limit request/token usage
// for a specific cluster node after a stable cursor. The first scan uses the
// timestamp/log-id lower bound for the ghost's detection point. Once DB-assigned
// inc_number values are observed, subsequent scans use inc_number so rows flushed
// late by the async log writer are not skipped. Actual-reset windows filter each
// resource and dimension before aggregation; excluded rows still advance the cursor.
// A rate limit windows.ExcludeCachedReadTokens names takes each row's total minus
// its cached read tokens, never below zero; the cached read column is selected only
// when that set is non-empty.
func (s *RDBLogStore) GetNodeUsageAfter(ctx context.Context, nodeID string, cursor NodeUsageCursor, windows NodeUsageWindows) (*NodeUsageAggregate, error) {
	type logRow struct {
		ID           string    `gorm:"column:id"`
		Timestamp    time.Time `gorm:"column:timestamp"`
		IncNumber    *int64    `gorm:"column:inc_number"`
		Cost         float64   `gorm:"column:cost"`
		TotalTokens  int64     `gorm:"column:total_tokens"`
		BudgetIDs    *string   `gorm:"column:budget_ids"`
		RateLimitIDs *string   `gorm:"column:rate_limit_ids"`
	}
	// cachedReadLogRow is a logRow with its cached read tokens, scanned only when
	// some rate limit leaves cached reads out.
	type cachedReadLogRow struct {
		ID           string    `gorm:"column:id"`
		Timestamp    time.Time `gorm:"column:timestamp"`
		IncNumber    *int64    `gorm:"column:inc_number"`
		Cost         float64   `gorm:"column:cost"`
		TotalTokens  int64     `gorm:"column:total_tokens"`
		CachedReads  int64     `gorm:"column:cached_read_tokens"`
		BudgetIDs    *string   `gorm:"column:budget_ids"`
		RateLimitIDs *string   `gorm:"column:rate_limit_ids"`
	}

	query := s.db.WithContext(ctx).Model(&Log{}).
		Where("cluster_node_id = ?", nodeID).
		Where("status = ?", "success")
	orderBy := "timestamp ASC, id ASC"
	clickhouse := s.db.Dialector.Name() == "clickhouse"
	if clickhouse {
		// inc_number on ClickHouse is a snowflake taken when the insert block is built, so a row with a lower
		// number can become visible after one with a higher number, on another replica most of all. Rows
		// numbered within the last ClickHouseLateWindow, widened by ClickHouseMaxClockSkew like the late sweep
		// (see lateSpan), are left for a later scan, so the cursor does not pass a row that is still being
		// inserted. The scan runs in the background, so the wait costs nothing.
		// A row with no number (written before the column existed) is old, so it is never held back.
		// The cutoff is read once: generateSnowflakeID in the WHERE clause gives every row its own value, so a
		// row could be held back while a later-numbered one is returned and moves the cursor past it.
		var now int64
		if err := s.db.WithContext(ctx).Raw("SELECT toInt64(generateSnowflakeID())").Scan(&now).Error; err != nil {
			return nil, fmt.Errorf("failed to read the ClickHouse snowflake clock: %w", err)
		}
		query = query.Where("(ifNull(inc_number, -1) = -1 OR inc_number <= ?)", now-lateSpan())
	}
	if cursor.IncNumber != nil {
		query = query.Where("inc_number > ?", *cursor.IncNumber)
		orderBy = "inc_number ASC"
	} else if clickhouse {
		// The GORM ClickHouse driver truncates time.Time args to whole seconds
		// (toDateTime('...')), which would rewind the cursor to the start of its
		// second and re-aggregate rows already counted on the previous scan.
		// Bind epoch millis instead; DateTime64(3) storage makes this exact.
		tsMs := cursor.Timestamp.UnixMilli()
		if cursor.LogID != "" {
			query = query.Where("timestamp > fromUnixTimestamp64Milli(?) OR (timestamp = fromUnixTimestamp64Milli(?) AND id > ?)", tsMs, tsMs, cursor.LogID)
		} else {
			query = query.Where("timestamp > fromUnixTimestamp64Milli(?)", tsMs)
		}
	} else if cursor.LogID != "" {
		query = query.Where("timestamp > ? OR (timestamp = ? AND id > ?)", cursor.Timestamp, cursor.Timestamp, cursor.LogID)
	} else {
		query = query.Where("timestamp > ?", cursor.Timestamp)
	}

	budgetCosts := make(map[string]float64)
	rateLimitRequests := make(map[string]int64)
	rateLimitTokens := make(map[string]int64)
	maxCursor := cursor // preserve incoming cursor so zero rows don't rewind

	// addRow advances the cursor past row and adds it to the budgets and rate limits it
	// names; cachedRead is the row's cached read count, read only for the rate limits
	// that leave cached reads out.
	addRow := func(row *logRow, cachedRead int64) {
		if row.Timestamp.After(maxCursor.Timestamp) || (row.Timestamp.Equal(maxCursor.Timestamp) && row.ID > maxCursor.LogID) {
			maxCursor.Timestamp = row.Timestamp
			maxCursor.LogID = row.ID
		}
		if row.IncNumber != nil && (maxCursor.IncNumber == nil || *row.IncNumber > *maxCursor.IncNumber) {
			incNumber := *row.IncNumber
			maxCursor.IncNumber = &incNumber
		}

		// Attribute cost to each budget that governed this request.
		if row.BudgetIDs != nil && *row.BudgetIDs != "" {
			var budgetIDs []string
			if err := sonic.Unmarshal([]byte(*row.BudgetIDs), &budgetIDs); err != nil {
				s.logger.Warn(fmt.Sprintf("logstore: skipping malformed budget_ids JSON in node usage aggregate: %s", err))
			} else {
				// Deduplicate IDs so a row with ["b1","b1"] doesn't double-count cost.
				seen := make(map[string]struct{}, len(budgetIDs))
				for _, id := range budgetIDs {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						if cutoff := windows.Budgets[id]; cutoff == 0 || row.Timestamp.UnixNano() >= cutoff {
							budgetCosts[id] += row.Cost
						}
					}
				}
			}
		}

		// Attribute request count and tokens to each rate limit that governed this request.
		if row.RateLimitIDs != nil && *row.RateLimitIDs != "" {
			var rateLimitIDs []string
			if err := sonic.Unmarshal([]byte(*row.RateLimitIDs), &rateLimitIDs); err != nil {
				s.logger.Warn(fmt.Sprintf("logstore: skipping malformed rate_limit_ids JSON in node usage aggregate: %s", err))
			} else {
				// Deduplicate IDs so a row with ["r1","r1"] doesn't double-count.
				seen := make(map[string]struct{}, len(rateLimitIDs))
				for _, id := range rateLimitIDs {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						if cutoff := windows.Requests[id]; cutoff == 0 || row.Timestamp.UnixNano() >= cutoff {
							rateLimitRequests[id]++
						}
						if cutoff := windows.Tokens[id]; cutoff == 0 || row.Timestamp.UnixNano() >= cutoff {
							if windows.ExcludeCachedReadTokens[id] {
								rateLimitTokens[id] += max(row.TotalTokens-max(cachedRead, 0), 0)
							} else {
								rateLimitTokens[id] += row.TotalTokens
							}
						}
					}
				}
			}
		}
	}

	// The cached read column is scanned only when some rate limit leaves cached
	// reads out, so a scan with none reads and allocates what it did without it.
	// Either way each scanned row is added once, with no second copy of the result.
	rowCount := 0
	if len(windows.ExcludeCachedReadTokens) > 0 {
		var withReads []cachedReadLogRow
		if err := query.
			Select("id, timestamp, inc_number, COALESCE(cost, 0) as cost, COALESCE(total_tokens, 0) as total_tokens, COALESCE(cached_read_tokens, 0) as cached_read_tokens, budget_ids, rate_limit_ids").
			Order(orderBy).
			Find(&withReads).Error; err != nil {
			return nil, fmt.Errorf("failed to get node usage aggregate: %w", err)
		}
		for i := range withReads {
			r := &withReads[i]
			row := logRow{ID: r.ID, Timestamp: r.Timestamp, IncNumber: r.IncNumber, Cost: r.Cost, TotalTokens: r.TotalTokens, BudgetIDs: r.BudgetIDs, RateLimitIDs: r.RateLimitIDs}
			addRow(&row, r.CachedReads)
		}
		rowCount = len(withReads)
	} else {
		var rows []logRow
		if err := query.
			Select("id, timestamp, inc_number, COALESCE(cost, 0) as cost, COALESCE(total_tokens, 0) as total_tokens, budget_ids, rate_limit_ids").
			Order(orderBy).
			Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("failed to get node usage aggregate: %w", err)
		}
		for i := range rows {
			addRow(&rows[i], 0)
		}
		rowCount = len(rows)
	}

	return &NodeUsageAggregate{
		BudgetCosts:       budgetCosts,
		RateLimitRequests: rateLimitRequests,
		RateLimitTokens:   rateLimitTokens,
		RowCount:          rowCount,
		MaxTimestamp:      maxCursor.Timestamp,
		MaxLogID:          maxCursor.LogID,
		NextCursor:        maxCursor,
	}, nil
}

// serializeLogUpdateEntry serializes parsed Log fields before passing the
// update payload to GORM. Non-Log payloads are returned unchanged.
func serializeLogUpdateEntry(entry any) (any, error) {
	switch v := entry.(type) {
	case *Log:
		if err := v.SerializeFields(); err != nil {
			return nil, err
		}
		return v, nil
	case Log:
		copyEntry := v
		if err := copyEntry.SerializeFields(); err != nil {
			return nil, err
		}
		return copyEntry, nil
	default:
		return entry, nil
	}
}

// buildBulkUpdateCostPostgresSQL builds a deterministic UPDATE ... FROM
// (VALUES ...) statement and argument list for a chunk of PostgreSQL log cost
// updates.
func buildBulkUpdateCostPostgresSQL(ids []string, updates map[string]CostUpdate) (string, []interface{}) {
	var sqlBuilder strings.Builder
	const colsPerRow = 5
	args := make([]interface{}, 0, len(ids)*colsPerRow)

	// Reprice the total and the per-category split together so the denormalized
	// columns stay reconciled to the cost column.
	sqlBuilder.WriteString("UPDATE logs SET cost = v.cost, input_cost = v.input_cost, output_cost = v.output_cost, additional_cost = v.additional_cost FROM (VALUES ")
	for i, id := range ids {
		if i > 0 {
			sqlBuilder.WriteString(",")
		}
		argOffset := i * colsPerRow
		sqlBuilder.WriteString("($")
		sqlBuilder.WriteString(strconv.Itoa(argOffset + 1))
		sqlBuilder.WriteString("::text,$")
		sqlBuilder.WriteString(strconv.Itoa(argOffset + 2))
		sqlBuilder.WriteString("::float8,$")
		sqlBuilder.WriteString(strconv.Itoa(argOffset + 3))
		sqlBuilder.WriteString("::float8,$")
		sqlBuilder.WriteString(strconv.Itoa(argOffset + 4))
		sqlBuilder.WriteString("::float8,$")
		sqlBuilder.WriteString(strconv.Itoa(argOffset + 5))
		sqlBuilder.WriteString("::float8)")
		u := updates[id]
		args = append(args, id, u.Total, u.Input, u.Output, u.Additional)
	}
	sqlBuilder.WriteString(") AS v(id, cost, input_cost, output_cost, additional_cost) WHERE logs.id = v.id")

	return sqlBuilder.String(), args
}

// bulkUpdateCostPostgres applies chunked PostgreSQL bulk cost updates to avoid
// issuing one UPDATE per log row.
func (s *RDBLogStore) bulkUpdateCostPostgres(ctx context.Context, updates map[string]CostUpdate) error {
	ids := make([]string, 0, len(updates))
	for id := range updates {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(ids); start += bulkUpdateCostChunkSize {
			end := min(start+bulkUpdateCostChunkSize, len(ids))
			query, args := buildBulkUpdateCostPostgresSQL(ids[start:end], updates)
			if err := tx.Exec(query, args...).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// SearchLogs searches for logs in the database without calculating statistics.
func (s *RDBLogStore) SearchLogs(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error) {
	return s.searchLogs(ctx, filters, pagination, s.listSelectColumns())
}

// SearchLogsForBilling searches with the billing projection.
//
// With pagination.OmitBillingPayloads the modality payload columns come back
// NULL, so a large page holds only scalar pricing inputs; the caller re-reads
// each row for which BillingPayloadRequired is true before pricing it.
func (s *RDBLogStore) SearchLogsForBilling(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error) {
	columns := s.billingSelectColumns()
	if pagination.OmitBillingPayloads {
		columns = billingScalarSelectColumns()
	}
	result, err := s.searchLogs(ctx, filters, pagination, columns)
	if err != nil || result == nil {
		return result, err
	}
	for i := range result.Logs {
		stripNonBillingPayloadBytes(&result.Logs[i])
	}
	return result, nil
}

// HydrateBillingChunk is a no-op for a pure RDB store: nothing is offloaded, so every
// pricing input is already in the row. The hybrid store overrides this to fetch.
func (s *RDBLogStore) HydrateBillingChunk(_ context.Context, _ []*Log) (BillingHydrationResult, error) {
	return BillingHydrationResult{}, nil
}

// BulkBackfillBillingPayloads writes recovered token_usage / cache_debug back into their
// rows so later recomputes need no object fetch.
//
// Only ever called with rows whose payload was actually fetched, which in a pure RDB
// store is never — this exists for the hybrid store layered on top, which delegates here.
func (s *RDBLogStore) BulkBackfillBillingPayloads(ctx context.Context, updates map[string]BillingPayloadBackfill) error {
	if len(updates) == 0 {
		return nil
	}

	// ClickHouse has no row UPDATE; mutations are async and expensive, which is why
	// BulkUpdateCost re-inserts the whole row there instead. Re-inserting just to
	// populate a cache of something object storage already holds is not worth that
	// cost, so ClickHouse deployments keep fetching. Skipped rather than errored
	// because the backfill is an optimisation, not part of the job's output.
	if s.db.Dialector.Name() == "clickhouse" {
		return nil
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for id, backfill := range updates {
			// Both written unconditionally, including an empty cache_debug: the gate
			// infers "already backfilled" from token_usage being present on an
			// offloaded row, so an empty cache_debug beside it correctly reads as
			// "the object held none" rather than "not yet recovered".
			columns := map[string]any{
				"token_usage": backfill.TokenUsage,
				"cache_debug": backfill.CacheDebug,
			}
			if err := tx.Model(&Log{}).Where("id = ?", id).Updates(columns).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// stripNonBillingPayloadBytes releases bytes that a modality payload carries but
// pricing never reads.
//
// Today that is generated image data. computeImageCost needs the image *count* plus
// size and quality — extractCostInput passes len(Data) to populateOutputImageCount and
// never touches the images themselves — while ImageData.B64JSON holds full base64
// bytes, megabytes per image. A recompute holds a whole batch at once, so keeping them
// is a straight path to an OOM on an image-generation window.
//
// The serialized column is cleared too: it has already been parsed, and the row is
// never re-deserialized or written back.
func stripNonBillingPayloadBytes(l *Log) {
	if l == nil || l.ImageGenerationOutputParsed == nil {
		return
	}
	for i := range l.ImageGenerationOutputParsed.Data {
		l.ImageGenerationOutputParsed.Data[i].B64JSON = ""
		l.ImageGenerationOutputParsed.Data[i].URL = ""
		l.ImageGenerationOutputParsed.Data[i].RevisedPrompt = ""
	}
	l.ImageGenerationOutput = ""
}

// logsOrderClause is the ORDER BY searchLogs applies for a sort field and
// direction. The cost and latency DESC clauses are matched by the
// idx_logs_*_desc_nulls_last performance indexes on Postgres; change them
// together or the sort falls back to a full scan.
func logsOrderClause(sortBy, order string) string {
	direction := "DESC"
	if order == "asc" {
		direction = "ASC"
	}

	switch sortBy {
	case "timestamp":
		// id breaks ties. Timestamps collide readily under load, and callers that
		// page by (timestamp, offset) - Warp's backfill cursor among them - skip or
		// repeat rows whenever equal-timestamp rows come back in a different order
		// between calls. The session query in searchLogs already orders this way.
		return "timestamp " + direction + ", id " + direction
	// cost and latency are NULL on requests that never produced them - a
	// failure has no cost - and a missing value is not the largest or the
	// smallest one. Postgres sorts NULLs first under DESC and SQLite under
	// ASC, so without NULLS LAST "most expensive" led with failed requests.
	case "latency":
		return "latency " + direction + " NULLS LAST, id " + direction
	case "tokens":
		return "total_tokens " + direction + ", id " + direction
	case "cost":
		return "cost " + direction + " NULLS LAST, id " + direction
	case "fallback_index":
		return "fallback_index " + direction + ", id " + direction
	default:
		return "timestamp " + direction + ", id " + direction
	}
}

// searchLogs runs scoped log searches with the requested projection. The reads of the logs table
// take filters through routerFilterForRawReads; the matview count reads them as given.
func (s *RDBLogStore) searchLogs(ctx context.Context, filters SearchFilters, pagination PaginationOptions, selectColumns string) (*SearchResult, error) {
	// Build order clause up front (needed by the data goroutine).
	orderClause := logsOrderClause(pagination.SortBy, pagination.Order)

	limit := pagination.Limit
	if limit <= 0 || limit > defaultMaxSearchLimit {
		limit = defaultMaxSearchLimit
	}
	pagination.Limit = limit
	rawFilters := s.routerFilterForRawReads(ctx, filters)

	// Run COUNT and data fetch concurrently — the COUNT on large tables is the
	// bottleneck, so overlapping it with the (fast) data query halves wall time.
	// Each goroutine builds its own *gorm.DB because Count() mutates the session.
	var totalCount int64
	var logs []Log

	g, gCtx := errgroup.WithContext(ctx)

	if !pagination.SkipCount {
		g.Go(func() error {
			// Pagination total count uses the same time-window hybrid as
			// /api/logs/stats: short windows go raw so the count stays consistent
			// with the (always-raw) row list rendered alongside it. Long windows
			// keep the matview win because raw COUNT over multi-day ranges is the
			// expensive path.
			if s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) {
				c, err := s.getCountFromMatView(gCtx, filters)
				if !s.fallBackToRaw(err) {
					totalCount = c
					return err
				}
			}
			countQuery := s.scopedLogsDB(gCtx).Model(&Log{})
			countQuery = s.applyFilters(countQuery, rawFilters)
			return countQuery.Count(&totalCount).Error
		})
	}

	g.Go(func() error {
		dataQuery := s.scopedLogsDB(gCtx).Model(&Log{})
		dataQuery = s.applyFilters(dataQuery, rawFilters)
		dataQuery = applyKeysetCursor(dataQuery, s.db.Dialector.Name(), pagination)
		dataQuery = dataQuery.Order(orderClause).Select(selectColumns).Limit(limit)
		if pagination.Offset > 0 {
			dataQuery = dataQuery.Offset(pagination.Offset)
		}
		err := dataQuery.Find(&logs).Error
		if err != nil && errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}

	if filters.RootsOnly {
		if err := s.attachChildAggregates(ctx, logs, rawFilters); err != nil {
			return nil, err
		}
	}
	if filters.SessionGroupingActive() {
		if err := s.attachSessionAggregates(ctx, logs, rawFilters); err != nil {
			return nil, err
		}
	}

	hasLogs := len(logs) > 0
	if !hasLogs {
		var err error
		hasLogs, err = s.HasLogs(ctx)
		if err != nil {
			return nil, err
		}
	}

	pagination.TotalCount = totalCount
	return &SearchResult{
		Logs:       logs,
		Pagination: pagination,
		Stats: SearchStats{
			TotalRequests: totalCount,
		},
		HasLogs: hasLogs,
	}, nil
}

// applyKeysetCursor restricts query to rows strictly after the pagination
// cursor in (timestamp, id) order. It applies only when SortBy is timestamp
// (or the default) and both cursor fields are set. The direction follows
// pagination.Order, the same rule logsOrderClause applies to the ORDER BY. The
// timestamp goes through timestampBound: bound at whole seconds on ClickHouse,
// "= ?" never matched the cursor row and "> ?" re-read its second, so ascending
// pages repeated forever.
func applyKeysetCursor(query *gorm.DB, dialect string, pagination PaginationOptions) *gorm.DB {
	if pagination.AfterTimestamp == nil || pagination.AfterID == "" {
		return query
	}
	if pagination.SortBy != "" && pagination.SortBy != "timestamp" {
		return query
	}
	placeholder, ts := timestampBound(dialect, *pagination.AfterTimestamp, cursorTimeBound)
	if pagination.Order != "asc" {
		return query.Where("(timestamp < "+placeholder+" OR (timestamp = "+placeholder+" AND id < ?))", ts, ts, pagination.AfterID)
	}
	return query.Where("(timestamp > "+placeholder+" OR (timestamp = "+placeholder+" AND id > ?))", ts, ts, pagination.AfterID)
}

// attachChildAggregates populates ChildCount/ChildrenCost/ChildrenTokens on the
// given page of logs with one grouped query over the page's IDs. The index on
// parent_request_id keeps this cheap (bounded by the page size), and the
// rolled-up cost/tokens let the UI summarize a collapsed fallback chain.
//
// The same filters that produced the page are applied to the children, so a
// collapsed chain summarizes exactly the rows that expanding it lists (the
// expand call re-queries with these filters plus parent_request_id). A root
// whose children all fail the filters reports ChildCount 0 and offers nothing
// to expand.
func (s *RDBLogStore) attachChildAggregates(ctx context.Context, logs []Log, filters SearchFilters) error {
	return s.attachChildAggregatesWhere(ctx, logs, filters, nil)
}

// attachChildAggregatesWhere is attachChildAggregates with an extra predicate
// (nil for none) that narrows which child rows the rollup reads.
func (s *RDBLogStore) attachChildAggregatesWhere(ctx context.Context, logs []Log, filters SearchFilters, narrow func(*gorm.DB) *gorm.DB) error {
	if len(logs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(logs))
	for _, log := range logs {
		ids = append(ids, log.ID)
	}

	var aggs []struct {
		ParentRequestID string  `gorm:"column:parent_request_id"`
		ChildCount      int64   `gorm:"column:child_count"`
		ChildrenCost    float64 `gorm:"column:children_cost"`
		ChildrenTokens  int64   `gorm:"column:children_tokens"`
	}
	// Clear the two filters that describe the shape of the roots query rather
	// than which rows are listable; the rest carry over verbatim. Clearing
	// RootsOnly also keeps the parent-existence subquery out of this query — a
	// child is counted against its own parent, not re-tested for one.
	childFilters := filters
	childFilters.RootsOnly = false
	childFilters.GroupSessions = false
	childFilters.ParentRequestID = ""
	// A session scopes the listed turns, not their children: internal calls carry no session id.
	childFilters.SessionID = ""

	query := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), childFilters)
	if narrow != nil {
		query = narrow(query)
	}
	err := query.
		Select("parent_request_id, COUNT(*) AS child_count, COALESCE(SUM(cost), 0) AS children_cost, COALESCE(SUM(total_tokens), 0) AS children_tokens").
		Where("parent_request_id IN ? AND id <> parent_request_id", ids).
		Group("parent_request_id").
		Scan(&aggs).Error
	if err != nil {
		return fmt.Errorf("failed to aggregate child logs: %w", err)
	}
	if len(aggs) == 0 {
		return nil
	}

	byParent := make(map[string]int, len(aggs))
	for i, agg := range aggs {
		byParent[agg.ParentRequestID] = i
	}
	for i := range logs {
		if aggIdx, ok := byParent[logs[i].ID]; ok {
			logs[i].ChildCount = aggs[aggIdx].ChildCount
			logs[i].ChildrenCost = aggs[aggIdx].ChildrenCost
			logs[i].ChildrenTokens = aggs[aggIdx].ChildrenTokens
		}
	}
	return nil
}

// attachSessionAggregates populates the session rollup on a page of collapsed
// session roots with one grouped query over the sessions present on the page.
//
// The same filters that produced the page are applied here, so the rollup
// always describes exactly the rows that expanding the session lists. The count
// covers every row in the session, including fallback attempts nested a level
// deeper, which is why a session's total can exceed the number of rows the
// first expansion shows. A session with a single matching row gets nothing:
// there is no group, so the row renders like any other.
func (s *RDBLogStore) attachSessionAggregates(ctx context.Context, logs []Log, filters SearchFilters) error {
	sessionIDs := make([]string, 0, len(logs))
	seen := make(map[string]struct{}, len(logs))
	for _, log := range logs {
		if log.SessionID == nil || *log.SessionID == "" {
			continue
		}
		if _, ok := seen[*log.SessionID]; ok {
			continue
		}
		seen[*log.SessionID] = struct{}{}
		sessionIDs = append(sessionIDs, *log.SessionID)
	}
	if len(sessionIDs) == 0 {
		return nil
	}

	var aggs []struct {
		SessionID   string  `gorm:"column:session_id"`
		RowCount    int64   `gorm:"column:row_count"`
		TotalCost   float64 `gorm:"column:total_cost"`
		TotalTokens int64   `gorm:"column:total_tokens"`
	}
	// Clear the filters that describe the shape of the roots query rather than
	// which rows are listable; SessionID goes too, since the IN list below is
	// what scopes this query.
	sessionFilters := filters
	sessionFilters.RootsOnly = false
	sessionFilters.GroupSessions = false
	sessionFilters.ParentRequestID = ""
	sessionFilters.SessionID = ""

	err := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), sessionFilters).
		Select("session_id, COUNT(*) AS row_count, COALESCE(SUM(cost), 0) AS total_cost, COALESCE(SUM(total_tokens), 0) AS total_tokens").
		Where("session_id IN ?", sessionIDs).
		Group("session_id").
		Scan(&aggs).Error
	if err != nil {
		return fmt.Errorf("failed to aggregate session logs: %w", err)
	}
	if len(aggs) == 0 {
		return nil
	}

	bySession := make(map[string]int, len(aggs))
	var rolled []string // Only sessions with more than one row show totals.
	for i, agg := range aggs {
		bySession[agg.SessionID] = i
		if agg.RowCount > 1 {
			rolled = append(rolled, agg.SessionID)
		}
	}
	if len(rolled) == 0 {
		return nil
	}
	var extras []struct {
		SessionID   string  `gorm:"column:session_id"`
		TotalCost   float64 `gorm:"column:total_cost"`
		TotalTokens int64   `gorm:"column:total_tokens"`
	}
	// Filtered like the turns counted above, which also bounds the scan by the page's time range.
	turns := func(columns string) *gorm.DB {
		return s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), sessionFilters).Select(columns).Where("session_id IN ?", rolled)
	}
	byTurn := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), sessionFilters).
		Select("parent_request_id, COALESCE(SUM(cost), 0) AS total_cost, COALESCE(SUM(total_tokens), 0) AS total_tokens").
		Where("(session_id IS NULL OR session_id = '') AND parent_request_id IN (?)", turns("id")).
		Group("parent_request_id")
	err = s.db.WithContext(ctx).Table("(?) AS c", byTurn).
		Select("t.session_id, SUM(c.total_cost) AS total_cost, SUM(c.total_tokens) AS total_tokens").
		Joins("JOIN (?) AS t ON t.id = c.parent_request_id", turns("id, session_id")).
		Group("t.session_id").
		Scan(&extras).Error
	if err != nil {
		return fmt.Errorf("failed to aggregate session child logs: %w", err)
	}
	for _, extra := range extras {
		if i, ok := bySession[extra.SessionID]; ok {
			aggs[i].TotalCost += extra.TotalCost
			aggs[i].TotalTokens += extra.TotalTokens
		}
	}
	for i := range logs {
		if logs[i].SessionID == nil {
			continue
		}
		aggIdx, ok := bySession[*logs[i].SessionID]
		if !ok || aggs[aggIdx].RowCount <= 1 {
			continue
		}
		logs[i].SessionChildCount = aggs[aggIdx].RowCount - 1
		logs[i].SessionTotalCost = aggs[aggIdx].TotalCost
		logs[i].SessionTotalTokens = aggs[aggIdx].TotalTokens
	}
	return nil
}

// GetSessionLogs returns paginated logs for a single parent_request_id session.
func (s *RDBLogStore) GetSessionLogs(ctx context.Context, sessionID string, pagination PaginationOptions) (*SessionDetailResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("sessionID cannot be empty")
	}

	limit := pagination.Limit
	if limit <= 0 || limit > sessionLogPageLimit {
		limit = sessionLogPageLimit
	}
	pagination.Limit = limit
	if pagination.Offset < 0 {
		pagination.Offset = 0
	}

	pagination.SortBy = "timestamp"
	orderDir := "ASC"
	if pagination.Order == "desc" {
		orderDir = "DESC"
	}
	orderClause := "timestamp " + orderDir + ", id " + orderDir

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{}).Where("parent_request_id = ?", sessionID)

	var (
		totalCount int64
		logs       []Log
	)

	g, gCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return s.scopedLogsDB(gCtx).Model(&Log{}).Where("parent_request_id = ?", sessionID).Count(&totalCount).Error
	})

	g.Go(func() error {
		dataQuery := baseQuery.Session(&gorm.Session{}).
			WithContext(gCtx).
			Order(orderClause).
			Select(s.listSelectColumns()).
			Limit(limit)
		if pagination.Offset > 0 {
			dataQuery = dataQuery.Offset(pagination.Offset)
		}
		err := dataQuery.Find(&logs).Error
		if err != nil && errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}

	pagination.TotalCount = totalCount
	returnedCount := len(logs)
	return &SessionDetailResult{
		SessionID:     sessionID,
		Logs:          logs,
		Pagination:    pagination,
		Count:         totalCount,
		ReturnedCount: returnedCount,
		HasMore:       int64(pagination.Offset+returnedCount) < totalCount,
	}, nil
}

// GetSessionSummary returns aggregate totals for a single parent_request_id session.
func (s *RDBLogStore) GetSessionSummary(ctx context.Context, sessionID string) (*SessionSummaryResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("sessionID cannot be empty")
	}

	var (
		count       int64
		totalCost   float64
		totalTokens int64
		startedAt   string
		latestAt    string
		startedRaw  any
		latestRaw   any
	)

	// Single aggregate select keeps Count/SUM/MIN/MAX consistent against the same row snapshot
	// and halves the round trips compared to running Count and the aggregate row in parallel.
	row := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("parent_request_id = ?", sessionID).
		Select("COUNT(*) AS count, COALESCE(SUM(cost), 0) AS total_cost, COALESCE(SUM(total_tokens), 0) AS total_tokens, MIN(timestamp) AS started_at, MAX(timestamp) AS latest_at").
		Row()

	if err := row.Scan(&count, &totalCost, &totalTokens, &startedRaw, &latestRaw); err != nil {
		return nil, err
	}

	startedAt = normalizeAggregateTimestamp(startedRaw)
	latestAt = normalizeAggregateTimestamp(latestRaw)

	durationMs := int64(0)
	if startedAt != "" && latestAt != "" {
		if startedTime, err := time.Parse(time.RFC3339Nano, startedAt); err == nil {
			if latestTime, err := time.Parse(time.RFC3339Nano, latestAt); err == nil {
				durationMs = latestTime.Sub(startedTime).Milliseconds()
				if durationMs < 0 {
					durationMs = 0
				}
			}
		}
	}

	return &SessionSummaryResult{
		SessionID:   sessionID,
		Count:       count,
		TotalCost:   totalCost,
		TotalTokens: totalTokens,
		StartedAt:   startedAt,
		LatestAt:    latestAt,
		DurationMs:  durationMs,
	}, nil
}

// normalizeAggregateTimestamp normalizes driver-specific timestamp values for aggregate responses.
func normalizeAggregateTimestamp(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case []byte:
		return normalizeAggregateTimestamp(string(v))
	case string:
		raw := strings.TrimSpace(v)
		if raw == "" {
			return ""
		}
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
		}
		for _, layout := range layouts {
			if parsed, err := time.Parse(layout, raw); err == nil {
				return parsed.UTC().Format(time.RFC3339Nano)
			}
		}
		return raw
	default:
		return fmt.Sprint(v)
	}
}

// listSelectColumns returns a SELECT clause for list queries that omits large
// output/detail TEXT columns and uses SQL JSON functions to extract only the
// last element from input_history and responses_input_history arrays.
//
// Realtime turn rows are kept intact because the logs table renders them as a
// combined Tool/User/Assistant summary and needs the full turn context.
//
// Columns only the log detail sheet reads are left out: alias_model_family,
// server_side_fallback_model, served_model, routing_engines_used,
// complexity_mechanism, video_generation_input and cache_debug. The sheet waits for
// GET /api/logs/{id}, which selects every column, before it renders, so
// carrying them on every list row only grows the response. Each backs an
// omitempty field, so a list row leaves the key out rather than reporting a
// zero value. TestListProjectionLeavesOutDetailOnlyColumns pins the set.
func (s *RDBLogStore) listSelectColumns() string {
	baseCols := strings.Join([]string{
		// alias and complexity_tier stay: Warp's log search tool reports them.
		"id", "parent_request_id", "timestamp", "object_type", "is_passthrough", "provider", "model", "alias",
		"canonical_model_name",
		"number_of_retries", "fallback_index",
		// selected_key_name stays: the handler attaches selected_key to a row
		// only when both the id and the name are present.
		"selected_key_id", "selected_key_name",
		"virtual_key_id", "virtual_key_name",
		// routing_rule_id and routing_rule_name name the router of a row from before routers.
		"tool_call_names", "model_router_id", "model_router_name", "routing_rule_id", "routing_rule_name",
		"complexity_tier", "session_id", "agent_correlation_id",
		"user_id", "user_name", "user_email", "team_id", "team_name", "customer_id", "customer_name",
		"business_unit_id", "business_unit_name",
		"team_ids", "team_names", "customer_ids", "customer_names", "business_unit_ids", "business_unit_names",
		"entity_ids",
		"project_id", "project_name",
		"user_agent", "app", "client_ip",
		"speech_input", "transcription_input", "image_generation_input",
		// error_details is intentionally excluded from the list select: for status=error
		// rows it can carry the provider's full (unbounded) error payload, and 25+ such
		// rows can push the /api/logs response past Cloud Run's 32MB body limit (500s).
		// The full error is still served by the detail endpoint (GetLog / GET /api/logs/{id}).
		// Only guardrail blocks, whose errors are bounded, are listed (see below).
		"latency", "upstream_latency", "overhead_latency", "token_usage", "cost", "status", "stream", "stop_reason",
		fmt.Sprintf("substr(content_summary, 1, %d) AS content_summary", MaxContentSummaryBytes),
		"metadata", "safeguards",
		"batch_debug",
		// video_debug tells a settled video's aggregate cost row apart from the
		// submission it settles; without it the list shows the same video twice.
		// Not added to billingScalarColumns: video reprices through the generic
		// object_type path, so pricing never reads this.
		"video_debug",
		"is_large_payload_request", "is_large_payload_response",
		"prompt_tokens", "completion_tokens", "total_tokens",
		"cached_read_tokens",
		// content_hidden also gates Warp: its backfill and log search skip a
		// hidden row before fetching it in full.
		"has_object", "content_hidden", "object_store_id",
		"service_tier", "speed", "inference_geo",
		// created_at is not omitempty, so a missing column would serialize as
		// the zero time instead of being left out.
		"created_at",
		// guardrail_debug holds only sanitized rule metadata (never matched
		// text), so it stays small; the Guardrail Incidents view reads the
		// rule, guardrail, phase and action of each row from it.
		"guardrail_debug",
	}, ", ")

	// A guardrail block's error_details is the short message the guardrails
	// plugin writes, unlike a provider error, so it is safe to list. It lets a
	// block logged before interventions were recorded still name its reason.
	guardrailErrorExpr := "NULL AS error_details"
	if typeExpr, ok := jsonObjectFieldExpr(s.db.Dialector.Name(), "error_details", "error", "type"); ok {
		guardrailErrorExpr = fmt.Sprintf("CASE WHEN %s = '%s' THEN error_details ELSE NULL END AS error_details",
			typeExpr, guardrailInterventionErrorType)
	}
	baseCols += ", " + guardrailErrorExpr

	var inputHistoryExpr, responsesInputExpr, outputMessageExpr string
	switch s.db.Dialector.Name() {
	case "postgres":
		// Postgres jsonb rejects malformed JSON (22P02), \u0000 escapes
		// (22P05), and unpaired UTF-16 surrogates (22P05). A single bad row
		// would otherwise abort the whole list query. bifrost_safe_jsonb
		// wraps the cast in an EXCEPTION block and returns the raw TEXT on
		// any parse failure; see migrationAddSafeJsonbFunction.
		inputHistoryExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN input_history
			ELSE bifrost_safe_jsonb(input_history)
			END AS input_history`
		responsesInputExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN responses_input_history
			ELSE bifrost_safe_jsonb(responses_input_history)
			END AS responses_input_history`
		outputMessageExpr = `CASE WHEN object_type = 'realtime.turn' THEN output_message ELSE NULL END AS output_message`
	case "clickhouse":
		// ClickHouse: extract the last message from JSON array histories while
		// keeping realtime turns and non-array or invalid payloads untouched.
		inputHistoryExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN input_history
			WHEN isValidJSON(input_history) AND JSONType(input_history) = 'Array' AND JSONLength(input_history) > 0
			THEN concat('[', JSONExtractRaw(input_history, -1), ']')
			ELSE input_history END AS input_history`
		responsesInputExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN responses_input_history
			WHEN isValidJSON(responses_input_history) AND JSONType(responses_input_history) = 'Array' AND JSONLength(responses_input_history) > 0
			THEN concat('[', JSONExtractRaw(responses_input_history, -1), ']')
			ELSE responses_input_history END AS responses_input_history`
		outputMessageExpr = `CASE WHEN object_type = 'realtime.turn' THEN output_message ELSE NULL END AS output_message`
	default: // sqlite
		inputHistoryExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN input_history
			WHEN input_history IS NOT NULL AND input_history != '' AND input_history != '[]'
			     AND json_valid(input_history) = 1
			     AND json_type(input_history) = 'array'
			     AND json_array_length(input_history) > 0
			THEN json_array(json_extract(input_history, '$[' || (json_array_length(input_history) - 1) || ']'))
			ELSE input_history END AS input_history`
		responsesInputExpr = `CASE
			WHEN object_type = 'realtime.turn' THEN responses_input_history
			WHEN responses_input_history IS NOT NULL AND responses_input_history != '' AND responses_input_history != '[]'
			     AND json_valid(responses_input_history) = 1
			     AND json_type(responses_input_history) = 'array'
			     AND json_array_length(responses_input_history) > 0
			THEN json_array(json_extract(responses_input_history, '$[' || (json_array_length(responses_input_history) - 1) || ']'))
			ELSE responses_input_history END AS responses_input_history`
		outputMessageExpr = `CASE WHEN object_type = 'realtime.turn' THEN output_message ELSE NULL END AS output_message`
	}

	return baseCols + ", " + inputHistoryExpr + ", " + responsesInputExpr + ", " + outputMessageExpr
}

// billingPayloadColumns are the payload columns cost recomputation reads to recover a
// billing dimension that BifrostLLMUsage cannot express: audio duration and the
// audio/text token split, TTS input character counts, output image counts with size
// and quality, video duration, and OCR pages processed. Without them those request
// types are priced off aggregate token counts alone, which is wrong for every one.
//
// Each is keyed to the object_type values that actually bill on it, so a chat row
// never drags an unrelated payload into memory — see billingSelectColumns.
var billingPayloadColumns = map[string][]string{
	"speech_output":        {"speech", "speech_stream"},
	"transcription_output": {"transcription", "transcription_stream"},
	"image_generation_output": {
		"image_generation", "image_generation_stream",
		"image_edit", "image_edit_stream",
		"image_variation",
	},
	"video_generation_output": {"video_generation", "video_remix"},
	"ocr_output":              {"ocr"},
}

// billingScalarColumns is every non-payload column cost recomputation reads, and
// nothing else. Traced from calculateCostForLog, calculateBatchAggregateCost,
// pricingScopesForLog, servedTierFromLog, isKnownZeroCostLog, and the recalc
// job's cursor bookkeeping.
//
// Deliberately NOT built on listSelectColumns: that projection serves /api/logs and
// carries message previews, content summaries, metadata and every denormalized
// governance name — none of which pricing looks at. A recompute holds a whole batch in
// memory at once, so every column it does not need is pure ballast.
var billingScalarColumns = []string{
	// Identity and the object-storage key.
	"id", "timestamp", "object_type",
	// Pricing lookup: provider, the wire/alias/canonical model triplet, the
	// server-side fallback model that resolvePricing ranks first.
	"provider", "model", "alias", "canonical_model_name", "server_side_fallback_model", "served_model",
	// Override scopes.
	"selected_key_id", "virtual_key_id", "user_id",
	// Usage, and the denormalized fallback used when token_usage was offloaded.
	"token_usage", "prompt_tokens", "completion_tokens", "total_tokens", "cached_read_tokens",
	// Semantic-cache billing.
	"cache_debug",
	// Per-model usage for a batch aggregate row (object_type=batch_results) whose
	// own Model is "mixed" and token_usage is one blended total — without this,
	// calculateBatchAggregateCost has nothing to reprice a mixed-model batch from.
	"batch_debug",
	// Whether the payload was offloaded, and whether it can ever be fetched back.
	"has_object", "content_hidden", "object_store_id",
	// Served tier: scales every token rate.
	"service_tier", "speed", "inference_geo",
}

// billingSelectColumns returns the SELECT clause for cost recomputation.
//
// The modality payload columns are wrapped in a CASE on object_type so each row pulls
// only the payload its own request type bills on. This matters most for
// image_generation_output, which serializes ImageData.B64JSON — full base64 image bytes,
// megabytes per image. Selecting it unconditionally would pull that for every row in
// the batch including plain chat rows, and pricing only ever reads len(Data).
// The same CASE pattern guards output_message in listSelectColumns for realtime turns.
func (s *RDBLogStore) billingSelectColumns() string {
	cols := make([]string, 0, len(billingScalarColumns)+len(billingPayloadColumns))
	cols = append(cols, billingScalarColumns...)

	// Sorted so the generated SQL is stable across calls (map iteration is not).
	payloadCols := make([]string, 0, len(billingPayloadColumns))
	for col := range billingPayloadColumns {
		payloadCols = append(payloadCols, col)
	}
	sort.Strings(payloadCols)

	for _, col := range payloadCols {
		objectTypes := billingPayloadColumns[col]
		quoted := make([]string, 0, len(objectTypes))
		for _, t := range objectTypes {
			quoted = append(quoted, "'"+t+"'")
		}
		cols = append(cols, fmt.Sprintf(
			"CASE WHEN object_type IN (%s) THEN %s ELSE NULL END AS %s",
			strings.Join(quoted, ", "), col, col,
		))
	}
	return strings.Join(cols, ", ")
}

// billingScalarSelectColumns returns the billing projection with every modality
// payload column replaced by NULL, for pages that must not materialize payloads.
func billingScalarSelectColumns() string {
	cols := make([]string, 0, len(billingScalarColumns)+len(billingPayloadColumns))
	cols = append(cols, billingScalarColumns...)
	payloadCols := make([]string, 0, len(billingPayloadColumns))
	for col := range billingPayloadColumns {
		payloadCols = append(payloadCols, col)
	}
	sort.Strings(payloadCols)
	for _, col := range payloadCols {
		cols = append(cols, "NULL AS "+col)
	}
	return strings.Join(cols, ", ")
}

// BillingPayloadRequired reports whether a log of this object type is priced
// from a modality payload column (audio, image, video, OCR output). Such a row
// read with PaginationOptions.OmitBillingPayloads must be re-read with the full
// billing projection before it is priced.
// applyObjectsFilter narrows to the requested request types. A passthrough row is stored under its
// inferred type and tagged is_passthrough, so the passthrough types also match on the tag:
// passthrough matches every passthrough call (streamed or not, and rows written as
// passthrough_stream before the tag existed), while passthrough_stream on its own matches only the
// streamed ones.
func applyObjectsFilter(q *gorm.DB, objects []string) *gorm.DB {
	switch {
	case slices.Contains(objects, "passthrough"):
		return q.Where("(object_type IN ? OR object_type = ? OR is_passthrough = ?)", objects, "passthrough_stream", true)
	case slices.Contains(objects, "passthrough_stream"):
		return q.Where("(object_type IN ? OR (is_passthrough = ? AND stream = ?))", objects, true, true)
	}
	return q.Where("object_type IN ?", objects)
}

func BillingPayloadRequired(objectType string) bool {
	return billingPayloadColumnFor(objectType) != ""
}

// billingPayloadColumnFor returns the payload column an object_type bills on, or ""
// when the request type prices purely off token counts. Used both to gate the
// projection and to decide whether a row still needs an object fetch.
func billingPayloadColumnFor(objectType string) string {
	for col, objectTypes := range billingPayloadColumns {
		for _, t := range objectTypes {
			if t == objectType {
				return col
			}
		}
	}
	return ""
}

// GetStats calculates statistics for logs matching the given filters.
func (s *RDBLogStore) GetStats(ctx context.Context, filters SearchFilters) (*SearchStats, error) {
	// Stats has a stricter matview gate than other paths: short windows go to
	// the raw table even if matview-eligible, so /api/logs/stats stays
	// consistent with the real-time /api/logs row list. See
	// canUseMatViewForFreshAggregate.
	if s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) {
		if stats, err := s.getStatsFromMatView(ctx, filters); !s.fallBackToRaw(err) {
			return stats, err
		}
	}
	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)

	// Get total count (includes processing status)
	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, err
	}

	stats := &SearchStats{
		TotalRequests: totalCount,
	}

	if totalCount > 0 {
		// Single query for all terminal-request stats: counts, latency, tokens, cost
		var result struct {
			CompletedCount   sql.NullInt64   `gorm:"column:completed_count"`
			SuccessCount     sql.NullInt64   `gorm:"column:success_count"`
			AvgLatency       sql.NullFloat64 `gorm:"column:avg_latency"`
			TotalTokens      sql.NullInt64   `gorm:"column:total_tokens"`
			PromptTokens     sql.NullInt64   `gorm:"column:prompt_tokens"`
			CompletionTokens sql.NullInt64   `gorm:"column:completion_tokens"`
			TotalCost        sql.NullFloat64 `gorm:"column:total_cost"`
		}

		statsQuery := s.scopedLogsDB(ctx).Model(&Log{})
		statsQuery = s.applyFilters(statsQuery, filters)
		statsQuery = statsQuery.Where("status IN ?", terminalLogStatuses)

		if err := statsQuery.Select(`
			COUNT(*) as completed_count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success_count,
			AVG(latency) as avg_latency,
			SUM(total_tokens) as total_tokens,
			SUM(prompt_tokens) as prompt_tokens,
			SUM(completion_tokens) as completion_tokens,
			SUM(cost) as total_cost
		`).Scan(&result).Error; err != nil {
			return nil, err
		}

		completedCount := result.CompletedCount.Int64
		stats.CacheHitRateTotalRequests = &completedCount
		if completedCount > 0 {
			stats.SuccessRate = float64(result.SuccessCount.Int64) / float64(completedCount) * 100
			if result.AvgLatency.Valid {
				stats.AverageLatency = result.AvgLatency.Float64
			}
			if result.TotalTokens.Valid {
				stats.TotalTokens = result.TotalTokens.Int64
			}
			if result.PromptTokens.Valid {
				stats.PromptTokens = result.PromptTokens.Int64
			}
			if result.CompletionTokens.Valid {
				stats.CompletionTokens = result.CompletionTokens.Int64
			}
			if result.TotalCost.Valid {
				stats.TotalCost = result.TotalCost.Float64
			}
		}

		// User-facing success rate: count each fallback chain as one user request.
		// A chain is identified by the original request (fallback_index=0); any successful
		// attempt (original or fallback) makes the whole chain a success.
		// When scoped to a specific parent request, root rows are excluded by definition
		// (they have parent_request_id = NULL), so fall back to the per-attempt success rate.
		if filters.ParentRequestID != "" {
			stats.UserFacingSuccessRate = stats.SuccessRate
		} else {
			var userFacingResult struct {
				TotalUserRequests      sql.NullInt64 `gorm:"column:total_user_requests"`
				SuccessfulUserRequests sql.NullInt64 `gorm:"column:successful_user_requests"`
			}
			userFacingQuery := s.scopedLogsDB(ctx).Model(&Log{})
			userFacingQuery = s.applyFilters(userFacingQuery, filters)
			// Scope to root rows only so denominator and numerator are drawn from the same population.
			// A chain is successful if the root itself succeeded or any of its fallbacks succeeded.
			userFacingQuery = userFacingQuery.Where("fallback_index = ?", 0).Where("status IN ?", terminalLogStatuses)
			// Use a LEFT JOIN instead of a correlated EXISTS subquery: the inner set is computed
			// once and hash-joined, reducing complexity from O(N×M) to O(N+M).
			// The inner subquery is bounded by the same time window as the outer query for
			// performance — an unbounded scan of the full logs table is too expensive.
			// Known tradeoff: fallbacks that complete outside the time window boundary will be
			// missed, slightly under-counting success at the edges.
			innerJoin := `LEFT JOIN (
				SELECT DISTINCT parent_request_id
				FROM logs
				WHERE status = 'success' AND parent_request_id IS NOT NULL`
			var innerArgs []interface{}
			if hidden := HiddenRequestTypesFromContext(ctx); len(hidden) > 0 {
				innerJoin += " AND object_type NOT IN ?"
				innerArgs = append(innerArgs, hidden)
			}
			if filters.StartTime != nil {
				innerJoin += " AND timestamp >= ?"
				innerArgs = append(innerArgs, *filters.StartTime)
			}
			if filters.EndTime != nil {
				innerJoin += " AND timestamp <= ?"
				innerArgs = append(innerArgs, *filters.EndTime)
			}
			innerJoin += `) fallback_success ON fallback_success.parent_request_id = logs.id`
			userFacingQuery = userFacingQuery.Joins(innerJoin, innerArgs...)
			if err := userFacingQuery.Select(`
				COUNT(DISTINCT logs.id) as total_user_requests,
				COUNT(DISTINCT CASE
					WHEN logs.status = 'success' OR fallback_success.parent_request_id IS NOT NULL THEN logs.id
					ELSE NULL
				END) as successful_user_requests
			`).Scan(&userFacingResult).Error; err != nil {
				return nil, err
			}
			stats.UserFacingTotalRequests = userFacingResult.TotalUserRequests.Int64
			if userFacingResult.TotalUserRequests.Int64 > 0 {
				stats.UserFacingSuccessRate = float64(userFacingResult.SuccessfulUserRequests.Int64) / float64(userFacingResult.TotalUserRequests.Int64) * 100
			}
		}
	}

	// Count cache hits by hit_type from cache_debug JSON
	cacheBase := s.scopedLogsDB(ctx).Model(&Log{}).Where("status IN ?", terminalLogStatuses)
	direct, semantic, err := s.aggregateCacheHits(ctx, cacheBase, filters)
	if err != nil {
		s.logger.Warn(fmt.Sprintf("logstore: failed to aggregate cache-hit stats, skipping: %s", err))
	} else if direct != nil || semantic != nil {
		stats.DirectCacheHits = direct
		stats.SemanticCacheHits = semantic
	}

	return stats, nil
}

// aggregateCacheHits counts direct and semantic cache hits from the cache_debug JSON column.
// It applies the given base query (already scoped to the right table) plus filters.
func (s *RDBLogStore) aggregateCacheHits(ctx context.Context, base *gorm.DB, filters SearchFilters) (*int64, *int64, error) {
	var result struct {
		DirectHits   sql.NullInt64 `gorm:"column:direct_hits"`
		SemanticHits sql.NullInt64 `gorm:"column:semantic_hits"`
	}
	q := s.applyFilters(base, filters)
	switch s.db.Dialector.Name() {
	case "postgres":
		q = q.Where(cacheDebugJSONGuard)
		if err := q.Select(
			`SUM(CASE WHEN ` + cacheDebugHitTypeExpr + ` = 'direct'   THEN 1 ELSE 0 END) AS direct_hits, ` +
				`SUM(CASE WHEN ` + cacheDebugHitTypeExpr + ` = 'semantic' THEN 1 ELSE 0 END) AS semantic_hits`,
		).Scan(&result).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to aggregate cache-hit stats: %w", err)
		}
	case "clickhouse":
		q = q.Where("cache_debug IS NOT NULL AND cache_debug != '' AND isValidJSON(cache_debug)")
		if err := q.Select(
			`SUM(CASE WHEN JSONExtractString(cache_debug, 'hit_type') = 'direct'   THEN 1 ELSE 0 END) AS direct_hits, ` +
				`SUM(CASE WHEN JSONExtractString(cache_debug, 'hit_type') = 'semantic' THEN 1 ELSE 0 END) AS semantic_hits`,
		).Scan(&result).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to aggregate cache-hit stats: %w", err)
		}
	default:
		q = q.Where("cache_debug IS NOT NULL AND cache_debug != '' AND json_valid(cache_debug)")
		if err := q.Select(
			`SUM(CASE WHEN json_extract(cache_debug, '$.hit_type') = 'direct'   THEN 1 ELSE 0 END) AS direct_hits, ` +
				`SUM(CASE WHEN json_extract(cache_debug, '$.hit_type') = 'semantic' THEN 1 ELSE 0 END) AS semantic_hits`,
		).Scan(&result).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to aggregate cache-hit stats: %w", err)
		}
	}
	if !result.DirectHits.Valid && !result.SemanticHits.Valid {
		return nil, nil, nil
	}
	direct := result.DirectHits.Int64
	semantic := result.SemanticHits.Int64
	return &direct, &semantic, nil
}

// GetHistogram returns time-bucketed request counts for the given filters.
func (s *RDBLogStore) GetHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*HistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600 // Default to 1 hour
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) && bucketSizeSeconds%3600 == 0 {
		if res, err := s.getHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	// Determine database type for SQL syntax
	dialect := s.db.Dialector.Name()

	// Build query with filters
	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)

	// Query for histogram buckets - use int64 for bucket timestamp to avoid parsing issues
	var results []struct {
		BucketTimestamp int64 `gorm:"column:bucket_timestamp"`
		Total           int64 `gorm:"column:total"`
		Success         int64 `gorm:"column:success"`
		Error           int64 `gorm:"column:error_count"`
		Cancelled       int64 `gorm:"column:cancelled_count"`
	}

	// Build select clause with database-specific unix timestamp calculation
	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COUNT(*) as total,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count,
      		SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get histogram: %w", err)
	}

	// Create a map of bucket timestamp -> result for quick lookup
	resultMap := make(map[int64]struct {
		Total     int64
		Success   int64
		Error     int64
		Cancelled int64
	})
	for _, r := range results {
		resultMap[r.BucketTimestamp] = struct {
			Total     int64
			Success   int64
			Error     int64
			Cancelled int64
		}{
			Total:     r.Total,
			Success:   r.Success,
			Error:     r.Error,
			Cancelled: r.Cancelled,
		}
	}

	// Generate all bucket timestamps for the time range
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, just return what we have from the query
	if len(allTimestamps) == 0 {
		buckets := make([]HistogramBucket, len(results))
		for i, r := range results {
			buckets[i] = HistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				Count:     r.Total,
				Success:   r.Success,
				Error:     r.Error,
				Cancelled: r.Cancelled,
			}
		}
		return &HistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
		}, nil
	}

	// Fill in all buckets, using zeros for missing timestamps
	buckets := make([]HistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if data, exists := resultMap[ts]; exists {
			buckets[i] = HistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				Count:     data.Total,
				Success:   data.Success,
				Error:     data.Error,
				Cancelled: data.Cancelled,
			}
		} else {
			buckets[i] = HistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				Count:     0,
				Success:   0,
				Error:     0,
			}
		}
	}

	return &HistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
	}, nil
}

// GetTokenHistogram returns time-bucketed token usage for the given filters.
func (s *RDBLogStore) GetTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*TokenHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600 // Default to 1 hour
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getTokenHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	// Only count terminal requests for token stats
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)

	var results []struct {
		BucketTimestamp  int64 `gorm:"column:bucket_timestamp"`
		PromptTokens     int64 `gorm:"column:prompt_tokens"`
		CompletionTokens int64 `gorm:"column:completion_tokens"`
		TotalTokens      int64 `gorm:"column:total_tokens"`
		CachedReadTokens int64 `gorm:"column:cached_read_tokens"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COALESCE(SUM(prompt_tokens), 0) as prompt_tokens,
			COALESCE(SUM(completion_tokens), 0) as completion_tokens,
			COALESCE(SUM(total_tokens), 0) as total_tokens,
			COALESCE(SUM(cached_read_tokens), 0) as cached_read_tokens
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get token histogram: %w", err)
	}

	// Create a map of bucket timestamp -> result for quick lookup
	resultMap := make(map[int64]struct {
		PromptTokens     int64
		CompletionTokens int64
		TotalTokens      int64
		CachedReadTokens int64
	})
	for _, r := range results {
		resultMap[r.BucketTimestamp] = struct {
			PromptTokens     int64
			CompletionTokens int64
			TotalTokens      int64
			CachedReadTokens int64
		}{
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
			TotalTokens:      r.TotalTokens,
			CachedReadTokens: r.CachedReadTokens,
		}
	}

	// Generate all bucket timestamps for the time range
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, just return what we have from the query
	if len(allTimestamps) == 0 {
		buckets := make([]TokenHistogramBucket, len(results))
		for i, r := range results {
			buckets[i] = TokenHistogramBucket{
				Timestamp:        time.Unix(r.BucketTimestamp, 0).UTC(),
				PromptTokens:     r.PromptTokens,
				CompletionTokens: r.CompletionTokens,
				TotalTokens:      r.TotalTokens,
				CachedReadTokens: r.CachedReadTokens,
			}
		}
		return &TokenHistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
		}, nil
	}

	// Fill in all buckets, using zeros for missing timestamps
	buckets := make([]TokenHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if data, exists := resultMap[ts]; exists {
			buckets[i] = TokenHistogramBucket{
				Timestamp:        time.Unix(ts, 0).UTC(),
				PromptTokens:     data.PromptTokens,
				CompletionTokens: data.CompletionTokens,
				TotalTokens:      data.TotalTokens,
				CachedReadTokens: data.CachedReadTokens,
			}
		} else {
			buckets[i] = TokenHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
			}
		}
	}

	return &TokenHistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
	}, nil
}

// throughputObjectTypes are the inference request types counted in tokens/sec; list_models polls and other zero-output calls would only dilute it.
var throughputObjectTypes = []string{
	string(schemas.TextCompletionRequest),
	string(schemas.TextCompletionStreamRequest),
	string(schemas.ChatCompletionRequest),
	string(schemas.ChatCompletionStreamRequest),
	string(schemas.ResponsesRequest),
	string(schemas.ResponsesStreamRequest),
	string(schemas.WebSocketResponsesRequest),
}

// throughputObjectTypesSQL is throughputObjectTypes as a SQL IN list for CASE expressions.
var throughputObjectTypesSQL = "'" + strings.Join(throughputObjectTypes, "', '") + "'"

// tokensPerSecond computes aggregate token-generation throughput for a bucket:
// total completion tokens divided by total latency in seconds. latencyMs is the
// sum of per-request latencies (milliseconds). Returns 0 when latency is absent.
func tokensPerSecond(completionTokens int64, latencyMs float64) float64 {
	if latencyMs <= 0 {
		return 0
	}
	return float64(completionTokens) / (latencyMs / 1000.0)
}

// GetThroughputHistogram returns time-bucketed token-generation throughput
// (tokens/sec) for the given filters. TokensPerSecond is the aggregate rate for
// each bucket: SUM(completion_tokens) / (SUM(latency_ms)/1000), computed over
// successful inference rows (throughputObjectTypes) that recorded a latency > 0.
func (s *RDBLogStore) GetThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ThroughputHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600 // Default to 1 hour
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getThroughputHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	// Only successful requests contribute to throughput: failed/cancelled rows
	// spend latency but produce no (or partial) completion tokens, which would
	// inflate the denominator and understate the true generation rate. This
	// intersects with any caller-supplied status filter rather than overriding it,
	// so throughput honors the same status filter as the sibling histograms; a
	// filter that excludes success (e.g. status=error) correctly yields empty
	// throughput, since there is no successful-generation throughput in that set.
	baseQuery = baseQuery.Where("status = ?", "success")
	// Only rows with a measured latency contribute to throughput.
	baseQuery = baseQuery.Where("latency > 0")
	baseQuery = baseQuery.Where("object_type IN ?", throughputObjectTypes)

	var results []struct {
		BucketTimestamp  int64   `gorm:"column:bucket_timestamp"`
		CompletionTokens int64   `gorm:"column:completion_tokens"`
		SumLatency       float64 `gorm:"column:sum_latency"`
		TotalRequests    int64   `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COALESCE(SUM(completion_tokens), 0) as completion_tokens,
			COALESCE(SUM(latency), 0) as sum_latency,
			COUNT(*) as total_requests
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get throughput histogram: %w", err)
	}

	type agg struct {
		completionTokens int64
		sumLatency       float64
		totalRequests    int64
	}
	resultMap := make(map[int64]agg, len(results))
	for _, r := range results {
		resultMap[r.BucketTimestamp] = agg{r.CompletionTokens, r.SumLatency, r.TotalRequests}
	}

	buildBucket := func(ts int64, a agg) ThroughputHistogramBucket {
		return ThroughputHistogramBucket{
			Timestamp:             time.Unix(ts, 0).UTC(),
			TokensPerSecond:       tokensPerSecond(a.completionTokens, a.sumLatency),
			TotalCompletionTokens: a.completionTokens,
			TotalRequests:         a.totalRequests,
		}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	if len(allTimestamps) == 0 {
		buckets := make([]ThroughputHistogramBucket, len(results))
		for i, r := range results {
			buckets[i] = buildBucket(r.BucketTimestamp, agg{r.CompletionTokens, r.SumLatency, r.TotalRequests})
		}
		return &ThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}

	buckets := make([]ThroughputHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if a, ok := resultMap[ts]; ok {
			buckets[i] = buildBucket(ts, a)
		} else {
			buckets[i] = ThroughputHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		}
	}
	return &ThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// GetProviderThroughputHistogram returns time-bucketed tokens/sec with a
// per-provider breakdown for the given filters. See GetThroughputHistogram for
// the throughput definition.
func (s *RDBLogStore) GetProviderThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderThroughputHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getProviderThroughputHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	// Successful requests only — see GetThroughputHistogram.
	baseQuery = baseQuery.Where("status = ?", "success")
	baseQuery = baseQuery.Where("latency > 0")
	baseQuery = baseQuery.Where("object_type IN ?", throughputObjectTypes)

	var results []struct {
		BucketTimestamp  int64   `gorm:"column:bucket_timestamp"`
		Provider         string  `gorm:"column:provider"`
		CompletionTokens int64   `gorm:"column:completion_tokens"`
		SumLatency       float64 `gorm:"column:sum_latency"`
		TotalRequests    int64   `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			provider,
			COALESCE(SUM(completion_tokens), 0) as completion_tokens,
			COALESCE(SUM(latency), 0) as sum_latency,
			COUNT(*) as total_requests
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider throughput histogram: %w", err)
	}

	bucketMap := make(map[int64]*ProviderThroughputHistogramBucket)
	providersSet := make(map[string]bool)
	for _, r := range results {
		providersSet[r.Provider] = true
		stats := ProviderThroughputStats{
			TokensPerSecond:       tokensPerSecond(r.CompletionTokens, r.SumLatency),
			TotalCompletionTokens: r.CompletionTokens,
			TotalRequests:         r.TotalRequests,
		}
		if bucket, exists := bucketMap[r.BucketTimestamp]; exists {
			bucket.ByProvider[r.Provider] = stats
		} else {
			bucketMap[r.BucketTimestamp] = &ProviderThroughputHistogramBucket{
				Timestamp:  time.Unix(r.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderThroughputStats{r.Provider: stats},
			}
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}
	sort.Strings(providers)

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	if len(allTimestamps) == 0 {
		buckets := make([]ProviderThroughputHistogramBucket, 0, len(bucketMap))
		for _, bucket := range bucketMap {
			buckets = append(buckets, *bucket)
		}
		sort.Slice(buckets, func(i, j int) bool {
			return buckets[i].Timestamp.Before(buckets[j].Timestamp)
		})
		return &ProviderThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
	}

	buckets := make([]ProviderThroughputHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := bucketMap[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = ProviderThroughputHistogramBucket{
				Timestamp:  time.Unix(ts, 0).UTC(),
				ByProvider: make(map[string]ProviderThroughputStats),
			}
		}
	}

	return &ProviderThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
}

// GetCostHistogram returns time-bucketed cost data with model breakdown for the given filters.
func (s *RDBLogStore) GetCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*CostHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600 // Default to 1 hour
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getCostHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	// Only count terminal requests with cost
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = baseQuery.Where("cost IS NOT NULL AND cost > 0")

	// Query grouped by bucket and model
	var results []struct {
		BucketTimestamp int64          `gorm:"column:bucket_timestamp"`
		Model           string         `gorm:"column:model"`
		CanonicalName   sql.NullString `gorm:"column:canonical_name"`
		TotalCost       float64        `gorm:"column:total_cost"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			model,
			MAX(NULLIF(canonical_model_name, '')) as canonical_name,
			COALESCE(SUM(cost), 0) as total_cost
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, model").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get cost histogram: %w", err)
	}

	// Aggregate results into buckets with model breakdown
	bucketMap := make(map[int64]*CostHistogramBucket)
	modelsSet := make(map[string]bool)
	var canonicalNames map[string]string

	for _, r := range results {
		modelsSet[r.Model] = true
		canonicalNames = addCanonicalModelName(canonicalNames, r.Model, r.CanonicalName)
		if bucket, exists := bucketMap[r.BucketTimestamp]; exists {
			bucket.TotalCost += r.TotalCost
			bucket.ByModel[r.Model] = r.TotalCost
		} else {
			bucketMap[r.BucketTimestamp] = &CostHistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				TotalCost: r.TotalCost,
				ByModel:   map[string]float64{r.Model: r.TotalCost},
			}
		}
	}

	// Extract unique models
	models := make([]string, 0, len(modelsSet))
	for model := range modelsSet {
		models = append(models, model)
	}

	// Generate all bucket timestamps for the time range
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, just return what we have from the query
	if len(allTimestamps) == 0 {
		// Convert map to sorted slice
		buckets := make([]CostHistogramBucket, 0, len(bucketMap))
		for _, bucket := range bucketMap {
			buckets = append(buckets, *bucket)
		}

		// Sort by timestamp
		sort.Slice(buckets, func(i, j int) bool {
			return buckets[i].Timestamp.Before(buckets[j].Timestamp)
		})

		return &CostHistogramResult{
			Buckets:             buckets,
			BucketSizeSeconds:   bucketSizeSeconds,
			Models:              models,
			CanonicalModelNames: canonicalNames,
		}, nil
	}

	// Fill in all buckets, using zeros for missing timestamps
	buckets := make([]CostHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := bucketMap[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = CostHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				TotalCost: 0,
				ByModel:   make(map[string]float64),
			}
		}
	}

	return &CostHistogramResult{
		Buckets:             buckets,
		BucketSizeSeconds:   bucketSizeSeconds,
		Models:              models,
		CanonicalModelNames: canonicalNames,
	}, nil
}

// GetModelHistogram returns time-bucketed model usage with success/error breakdown for the given filters.
func (s *RDBLogStore) GetModelHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ModelHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600 // Default to 1 hour
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getModelHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = baseQuery.Where("model IS NOT NULL AND model != ''")

	// Query grouped by bucket and model with status counts
	var results []struct {
		BucketTimestamp int64          `gorm:"column:bucket_timestamp"`
		Model           string         `gorm:"column:model"`
		ModelKey        string         `gorm:"column:model_key"`
		CanonicalName   sql.NullString `gorm:"column:canonical_name"`
		Total           int64          `gorm:"column:total"`
		Success         int64          `gorm:"column:success"`
		Error           int64          `gorm:"column:error_count"`
		Cancelled       int64          `gorm:"column:cancelled_count"`
	}

	groupSelect, groupCols := modelGroupColumns(dialect, filters.ModelGroupBy, false)
	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			%s,
			MAX(NULLIF(canonical_model_name, '')) as canonical_name,
			COUNT(*) as total,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count,
      		SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"), groupSelect)

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, " + groupCols).
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get model histogram: %w", err)
	}

	// Aggregate results into buckets with model breakdown
	bucketMap := make(map[int64]*ModelHistogramBucket)
	modelsSet := make(map[string]bool)
	var canonicalNames map[string]string

	for _, r := range results {
		if filters.ModelGroupBy == ModelGroupByModel {
			r.Model = r.ModelKey
		}
		modelsSet[r.Model] = true
		canonicalNames = addCanonicalModelName(canonicalNames, r.Model, r.CanonicalName)
		stats := ModelUsageStats{
			Total:     r.Total,
			Success:   r.Success,
			Error:     r.Error,
			Cancelled: r.Cancelled,
		}
		if bucket, exists := bucketMap[r.BucketTimestamp]; exists {
			bucket.ByModel[r.Model] = stats
		} else {
			bucketMap[r.BucketTimestamp] = &ModelHistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				ByModel:   map[string]ModelUsageStats{r.Model: stats},
			}
		}
	}

	// Extract unique models
	models := make([]string, 0, len(modelsSet))
	for model := range modelsSet {
		models = append(models, model)
	}

	// Generate all bucket timestamps for the time range
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, just return what we have from the query
	if len(allTimestamps) == 0 {
		// Convert map to sorted slice
		buckets := make([]ModelHistogramBucket, 0, len(bucketMap))
		for _, bucket := range bucketMap {
			buckets = append(buckets, *bucket)
		}

		// Sort by timestamp
		sort.Slice(buckets, func(i, j int) bool {
			return buckets[i].Timestamp.Before(buckets[j].Timestamp)
		})

		return &ModelHistogramResult{
			Buckets:             buckets,
			BucketSizeSeconds:   bucketSizeSeconds,
			Models:              models,
			CanonicalModelNames: canonicalNames,
		}, nil
	}

	// Fill in all buckets, using empty maps for missing timestamps
	buckets := make([]ModelHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := bucketMap[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = ModelHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				ByModel:   make(map[string]ModelUsageStats),
			}
		}
	}

	return &ModelHistogramResult{
		Buckets:             buckets,
		BucketSizeSeconds:   bucketSizeSeconds,
		Models:              models,
		CanonicalModelNames: canonicalNames,
	}, nil
}

// computePercentile computes the p-th percentile (0–1) from a pre-sorted float64 slice using linear interpolation.
func computePercentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p * float64(len(sorted)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	if lower == upper {
		return sorted[lower]
	}
	frac := rank - float64(lower)
	return sorted[lower]*(1-frac) + sorted[upper]*frac
}

// GetLatencyHistogram returns time-bucketed latency percentiles (avg, p90, p95, p99) for the given filters.
// PostgreSQL uses database-level percentile_cont aggregation (returns 1 row per bucket).
// MySQL and SQLite fall back to Go-based percentile computation (loads individual latency values).
func (s *RDBLogStore) GetLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getLatencyHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = baseQuery.Where("latency IS NOT NULL")

	switch dialect {
	case "sqlite":
		return s.getLatencyHistogramSQLite(ctx, baseQuery, filters, bucketSizeSeconds)
	case "mysql":
		return s.getLatencyHistogramMySQL(ctx, baseQuery, filters, bucketSizeSeconds)
	case "clickhouse":
		return s.getLatencyHistogramClickHouse(ctx, baseQuery, filters, bucketSizeSeconds)
	default:
		return s.getLatencyHistogramPercentileCont(ctx, baseQuery, filters, bucketSizeSeconds)
	}
}

// getLatencyHistogramClickHouse computes latency percentiles with ClickHouse's
// quantile() aggregate (ClickHouse does not support percentile_cont ... WITHIN
// GROUP). Shape mirrors getLatencyHistogramPercentileCont.
func (s *RDBLogStore) getLatencyHistogramClickHouse(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		AvgLatency      sql.NullFloat64 `gorm:"column:avg_latency"`
		P90Latency      sql.NullFloat64 `gorm:"column:p90_latency"`
		P95Latency      sql.NullFloat64 `gorm:"column:p95_latency"`
		P99Latency      sql.NullFloat64 `gorm:"column:p99_latency"`
		AvgOverhead     sql.NullFloat64 `gorm:"column:avg_overhead"`
		P90Overhead     sql.NullFloat64 `gorm:"column:p90_overhead"`
		P95Overhead     sql.NullFloat64 `gorm:"column:p95_overhead"`
		P99Overhead     sql.NullFloat64 `gorm:"column:p99_overhead"`
		TotalRequests   int64           `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
		%s as bucket_timestamp,
		AVG(latency) as avg_latency,
		quantile(0.90)(latency) as p90_latency,
		quantile(0.95)(latency) as p95_latency,
		quantile(0.99)(latency) as p99_latency,
		AVG(overhead_latency) as avg_overhead,
		quantile(0.90)(overhead_latency) as p90_overhead,
		quantile(0.95)(overhead_latency) as p95_overhead,
		quantile(0.99)(overhead_latency) as p99_overhead,
		COUNT(*) as total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("clickhouse", "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get latency histogram: %w", err)
	}

	computedBuckets := make(map[int64]LatencyHistogramBucket, len(results))
	var orderedKeys []int64
	for _, r := range results {
		orderedKeys = append(orderedKeys, r.BucketTimestamp)
		computedBuckets[r.BucketTimestamp] = LatencyHistogramBucket{
			Timestamp:     time.Unix(r.BucketTimestamp, 0).UTC(),
			AvgLatency:    r.AvgLatency.Float64,
			P90Latency:    r.P90Latency.Float64,
			P95Latency:    r.P95Latency.Float64,
			P99Latency:    r.P99Latency.Float64,
			AvgOverhead:   r.AvgOverhead.Float64,
			P90Overhead:   r.P90Overhead.Float64,
			P95Overhead:   r.P95Overhead.Float64,
			P99Overhead:   r.P99Overhead.Float64,
			TotalRequests: r.TotalRequests,
		}
	}

	return s.buildLatencyHistogramResult(ctx, computedBuckets, orderedKeys, filters, bucketSizeSeconds)
}

// getLatencyHistogramPercentileCont uses database-level percentile_cont for PostgreSQL.
// Returns 1 aggregated row per bucket instead of loading all individual latency values.
func (s *RDBLogStore) getLatencyHistogramPercentileCont(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		AvgLatency      sql.NullFloat64 `gorm:"column:avg_latency"`
		P90Latency      sql.NullFloat64 `gorm:"column:p90_latency"`
		P95Latency      sql.NullFloat64 `gorm:"column:p95_latency"`
		P99Latency      sql.NullFloat64 `gorm:"column:p99_latency"`
		AvgOverhead     sql.NullFloat64 `gorm:"column:avg_overhead"`
		P90Overhead     sql.NullFloat64 `gorm:"column:p90_overhead"`
		P95Overhead     sql.NullFloat64 `gorm:"column:p95_overhead"`
		P99Overhead     sql.NullFloat64 `gorm:"column:p99_overhead"`
		TotalRequests   int64           `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
		%s as bucket_timestamp,
		AVG(latency) as avg_latency,
		percentile_cont(0.90) WITHIN GROUP (ORDER BY latency) as p90_latency,
		percentile_cont(0.95) WITHIN GROUP (ORDER BY latency) as p95_latency,
		percentile_cont(0.99) WITHIN GROUP (ORDER BY latency) as p99_latency,
		AVG(overhead_latency) as avg_overhead,
		percentile_cont(0.90) WITHIN GROUP (ORDER BY overhead_latency) as p90_overhead,
		percentile_cont(0.95) WITHIN GROUP (ORDER BY overhead_latency) as p95_overhead,
		percentile_cont(0.99) WITHIN GROUP (ORDER BY overhead_latency) as p99_overhead,
		COUNT(*) as total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get latency histogram: %w", err)
	}

	computedBuckets := make(map[int64]LatencyHistogramBucket, len(results))
	var orderedKeys []int64
	for _, r := range results {
		orderedKeys = append(orderedKeys, r.BucketTimestamp)
		computedBuckets[r.BucketTimestamp] = LatencyHistogramBucket{
			Timestamp:     time.Unix(r.BucketTimestamp, 0).UTC(),
			AvgLatency:    r.AvgLatency.Float64,
			P90Latency:    r.P90Latency.Float64,
			P95Latency:    r.P95Latency.Float64,
			P99Latency:    r.P99Latency.Float64,
			AvgOverhead:   r.AvgOverhead.Float64,
			P90Overhead:   r.P90Overhead.Float64,
			P95Overhead:   r.P95Overhead.Float64,
			P99Overhead:   r.P99Overhead.Float64,
			TotalRequests: r.TotalRequests,
		}
	}

	return s.buildLatencyHistogramResult(ctx, computedBuckets, orderedKeys, filters, bucketSizeSeconds)
}

// getLatencyHistogramSQLite uses Go-based percentile computation for SQLite
// which lacks percentile_cont.
func (s *RDBLogStore) getLatencyHistogramSQLite(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		Latency         float64         `gorm:"column:latency"`
		Overhead        sql.NullFloat64 `gorm:"column:overhead_latency"`
	}

	selectClause := fmt.Sprintf(
		`%s as bucket_timestamp, latency, overhead_latency`,
		newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("sqlite", "timestamp"),
	)

	if err := baseQuery.
		Select(selectClause).
		Order("bucket_timestamp ASC, latency ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get latency histogram: %w", err)
	}

	bucketMap := make(map[int64]*latencyHistogramBucketData)
	var orderedKeys []int64

	for _, r := range results {
		bd, exists := bucketMap[r.BucketTimestamp]
		if !exists {
			bd = &latencyHistogramBucketData{}
			bucketMap[r.BucketTimestamp] = bd
			orderedKeys = append(orderedKeys, r.BucketTimestamp)
		}
		bd.latencies = append(bd.latencies, r.Latency)
		if r.Overhead.Valid {
			bd.overheads = append(bd.overheads, r.Overhead.Float64)
		}
	}

	computedBuckets := make(map[int64]LatencyHistogramBucket, len(bucketMap))
	for ts, bd := range bucketMap {
		computedBuckets[ts] = bd.toBucket(ts)
	}

	return s.buildLatencyHistogramResult(ctx, computedBuckets, orderedKeys, filters, bucketSizeSeconds)
}

// latencyHistogramBucketData accumulates per-bucket latency and overhead values
// for the Go-based percentile paths (SQLite, MySQL). Latencies arrive sorted from
// the query; overheads arrive in latency order, so toBucket sorts them.
type latencyHistogramBucketData struct {
	latencies []float64
	overheads []float64
}

// toBucket converts accumulated latency values into the response bucket.
func (bd *latencyHistogramBucketData) toBucket(ts int64) LatencyHistogramBucket {
	b := LatencyHistogramBucket{
		Timestamp:     time.Unix(ts, 0).UTC(),
		AvgLatency:    average(bd.latencies),
		P90Latency:    computePercentile(bd.latencies, 0.90),
		P95Latency:    computePercentile(bd.latencies, 0.95),
		P99Latency:    computePercentile(bd.latencies, 0.99),
		TotalRequests: int64(len(bd.latencies)),
	}
	if len(bd.overheads) > 0 {
		sort.Float64s(bd.overheads)
		b.AvgOverhead = average(bd.overheads)
		b.P90Overhead = computePercentile(bd.overheads, 0.90)
		b.P95Overhead = computePercentile(bd.overheads, 0.95)
		b.P99Overhead = computePercentile(bd.overheads, 0.99)
	}
	return b
}

// average returns the arithmetic mean, or 0 for an empty slice.
func average(vs []float64) float64 {
	if len(vs) == 0 {
		return 0
	}
	var sum float64
	for _, v := range vs {
		sum += v
	}
	return sum / float64(len(vs))
}

// getLatencyHistogramMySQL uses Go-based percentile computation for MySQL
// which lacks percentile_cont.
func (s *RDBLogStore) getLatencyHistogramMySQL(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		Latency         float64         `gorm:"column:latency"`
		Overhead        sql.NullFloat64 `gorm:"column:overhead_latency"`
	}

	selectClause := fmt.Sprintf(
		`%s as bucket_timestamp, latency, overhead_latency`,
		newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("mysql", "timestamp"),
	)

	if err := baseQuery.
		Select(selectClause).
		Order("bucket_timestamp ASC, latency ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get latency histogram: %w", err)
	}

	bucketMap := make(map[int64]*latencyHistogramBucketData)
	var orderedKeys []int64

	for _, r := range results {
		bd, exists := bucketMap[r.BucketTimestamp]
		if !exists {
			bd = &latencyHistogramBucketData{}
			bucketMap[r.BucketTimestamp] = bd
			orderedKeys = append(orderedKeys, r.BucketTimestamp)
		}
		bd.latencies = append(bd.latencies, r.Latency)
		if r.Overhead.Valid {
			bd.overheads = append(bd.overheads, r.Overhead.Float64)
		}
	}

	computedBuckets := make(map[int64]LatencyHistogramBucket, len(bucketMap))
	for ts, bd := range bucketMap {
		computedBuckets[ts] = bd.toBucket(ts)
	}

	return s.buildLatencyHistogramResult(ctx, computedBuckets, orderedKeys, filters, bucketSizeSeconds)
}

// buildLatencyHistogramResult fills in bucket timestamps for the time range and returns the result.
func (s *RDBLogStore) buildLatencyHistogramResult(ctx context.Context, computedBuckets map[int64]LatencyHistogramBucket, orderedKeys []int64, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]LatencyHistogramBucket, 0, len(computedBuckets))
		for _, ts := range orderedKeys {
			buckets = append(buckets, computedBuckets[ts])
		}
		return &LatencyHistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
		}, nil
	}

	buckets := make([]LatencyHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := computedBuckets[ts]; exists {
			buckets[i] = bucket
		} else {
			buckets[i] = LatencyHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
			}
		}
	}

	return &LatencyHistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
	}, nil
}

// GetModelRankings returns models ranked by usage with trend comparison to the previous period.
// Uses the same fresh-aggregate matview gate as GetStats: short windows go to
// the raw table because mv_logs_hourly rounds the window out to full hour
// buckets, which visibly inflates rankings against the raw-path stats and
// cost-histogram totals shown on the same dashboard.
func (s *RDBLogStore) GetModelRankings(ctx context.Context, filters SearchFilters) (*ModelRankingResult, error) {
	if s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) {
		if res, err := s.getModelRankingsFromMatView(ctx, filters); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	byModel := filters.ModelGroupBy == ModelGroupByModel
	groupSelect, groupCols := modelGroupColumns(s.db.Dialector.Name(), filters.ModelGroupBy, true)
	orderCols := "total_requests DESC, model ASC, provider ASC"
	if byModel {
		orderCols = "total_requests DESC, model_key ASC"
	}
	selectClause := groupSelect + `,
		COUNT(*) as total_requests,
		SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success_count,
		SUM(total_tokens) as total_tokens,
		COALESCE(SUM(cost), 0) as total_cost,
		AVG(latency) as avg_latency,
		COALESCE(SUM(CASE WHEN status = 'success' AND latency > 0 AND object_type IN (` + throughputObjectTypesSQL + `) THEN completion_tokens ELSE 0 END), 0) as tp_completion_tokens,
		COALESCE(SUM(CASE WHEN status = 'success' AND latency > 0 AND object_type IN (` + throughputObjectTypesSQL + `) THEN latency ELSE 0 END), 0) as tp_latency_ms
	`
	// Only the current-period query scans canonical_name and the per-category cost
	// split; keeping them out of the shared clause spares the previous-period
	// query aggregates it discards (trend compares totals only).
	currentSelectClause := "MAX(NULLIF(canonical_model_name, '')) as canonical_name," + selectClause + `,
		COALESCE(SUM(input_cost), 0) as total_input_cost,
		COALESCE(SUM(output_cost), 0) as total_output_cost,
		COALESCE(SUM(additional_cost), 0) as total_additional_cost`

	// Query current period
	currentQuery := s.scopedLogsDB(ctx).Model(&Log{})
	currentQuery = s.applyFilters(currentQuery, filters)
	currentQuery = currentQuery.Where("status IN ?", terminalLogStatuses)
	currentQuery = currentQuery.Where("model IS NOT NULL AND model != ''")

	var currentResults []struct {
		Model              string          `gorm:"column:model"`
		ModelKey           string          `gorm:"column:model_key"`
		ProviderList       string          `gorm:"column:provider_list"`
		CanonicalName      sql.NullString  `gorm:"column:canonical_name"`
		Provider           string          `gorm:"column:provider"`
		TotalRequests      int64           `gorm:"column:total_requests"`
		SuccessCount       int64           `gorm:"column:success_count"`
		TotalTokens        sql.NullInt64   `gorm:"column:total_tokens"`
		TotalCost          sql.NullFloat64 `gorm:"column:total_cost"`
		InputCost          sql.NullFloat64 `gorm:"column:total_input_cost"`
		OutputCost         sql.NullFloat64 `gorm:"column:total_output_cost"`
		AdditionalCost     sql.NullFloat64 `gorm:"column:total_additional_cost"`
		AvgLatency         sql.NullFloat64 `gorm:"column:avg_latency"`
		TPCompletionTokens int64           `gorm:"column:tp_completion_tokens"`
		TPLatencyMs        float64         `gorm:"column:tp_latency_ms"`
	}

	if err := applyRankingLimit(currentQuery.
		Select(currentSelectClause).
		Group(groupCols).
		Order(orderCols), filters).
		Find(&currentResults).Error; err != nil {
		return nil, fmt.Errorf("failed to get model rankings: %w", err)
	}
	if byModel {
		for i := range currentResults {
			currentResults[i].Model = currentResults[i].ModelKey
		}
	}

	// Query previous period for trend comparison
	type modelProviderKey struct {
		provider string
		model    string
	}
	prevMap := make(map[modelProviderKey]ModelRankingEntry)
	if filters.StartTime != nil && filters.EndTime != nil {
		duration := filters.EndTime.Sub(*filters.StartTime)
		prevStart := filters.StartTime.Add(-duration)
		prevEnd := filters.StartTime.Add(-time.Nanosecond)

		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd

		prevQuery := s.scopedLogsDB(ctx).Model(&Log{})
		prevQuery = s.applyFilters(prevQuery, prevFilters)
		prevQuery = prevQuery.Where("status IN ?", terminalLogStatuses)
		prevQuery = prevQuery.Where("model IS NOT NULL AND model != ''")

		// Only fetch previous-period data for (model, provider) pairs that
		// appear in the current ranking so trend computation is accurate even
		// when the previous period has more groups than the limit. Each pair is
		// one OR term, and SQLite rejects an expression deeper than 1,000, so
		// past maxRankingPairFilter pairs the filter is dropped: previous rows
		// are matched to current ones by pair below, so extra rows are ignored.
		if byModel && len(currentResults) > 0 {
			keys := make([]string, len(currentResults))
			for i, r := range currentResults {
				keys[i] = r.Model
			}
			// One bind for the whole list: in export mode (no ranking limit)
			// the list can exceed the per-statement parameter limit.
			inClause, inArg := queryscope.InStrings(prevQuery, modelGroupKeyExpr, keys)
			prevQuery = prevQuery.Where(inClause, inArg)
		} else if len(currentResults) > 0 && len(currentResults) <= maxRankingPairFilter {
			pairConditions := make([]string, len(currentResults))
			pairArgs := make([]interface{}, 0, len(currentResults)*2)
			for i, r := range currentResults {
				pairConditions[i] = "(model = ? AND provider = ?)"
				pairArgs = append(pairArgs, r.Model, r.Provider)
			}
			prevQuery = prevQuery.Where(strings.Join(pairConditions, " OR "), pairArgs...)
		}

		var prevResults []struct {
			Model              string          `gorm:"column:model"`
			ModelKey           string          `gorm:"column:model_key"`
			Provider           string          `gorm:"column:provider"`
			TotalRequests      int64           `gorm:"column:total_requests"`
			SuccessCount       int64           `gorm:"column:success_count"`
			TotalTokens        sql.NullInt64   `gorm:"column:total_tokens"`
			TotalCost          sql.NullFloat64 `gorm:"column:total_cost"`
			AvgLatency         sql.NullFloat64 `gorm:"column:avg_latency"`
			TPCompletionTokens int64           `gorm:"column:tp_completion_tokens"`
			TPLatencyMs        float64         `gorm:"column:tp_latency_ms"`
		}

		if err := prevQuery.
			Select(selectClause).
			Group(groupCols).
			Find(&prevResults).Error; err != nil {
			return nil, fmt.Errorf("failed to get previous period model rankings: %w", err)
		}

		for _, r := range prevResults {
			if byModel {
				r.Model = r.ModelKey
			}
			key := modelProviderKey{provider: r.Provider, model: r.Model}
			prevMap[key] = ModelRankingEntry{
				Model:         r.Model,
				Provider:      r.Provider,
				TotalRequests: r.TotalRequests,
				TotalTokens:   r.TotalTokens.Int64,
				TotalCost:     r.TotalCost.Float64,
				AvgLatency:    r.AvgLatency.Float64,
				Throughput:    tokensPerSecond(r.TPCompletionTokens, r.TPLatencyMs),
			}
		}
	}

	// Build results with trends
	rankings := make([]ModelRankingWithTrend, len(currentResults))
	for i, r := range currentResults {
		entry := ModelRankingEntry{
			Model:          r.Model,
			Provider:       r.Provider,
			Providers:      splitProviderList(r.ProviderList),
			TotalRequests:  r.TotalRequests,
			SuccessCount:   r.SuccessCount,
			TotalTokens:    r.TotalTokens.Int64,
			TotalCost:      r.TotalCost.Float64,
			InputCost:      r.InputCost.Float64,
			OutputCost:     r.OutputCost.Float64,
			AdditionalCost: r.AdditionalCost.Float64,
			AvgLatency:     r.AvgLatency.Float64,
			Throughput:     tokensPerSecond(r.TPCompletionTokens, r.TPLatencyMs),
		}
		if r.CanonicalName.Valid {
			entry.CanonicalModelName = &r.CanonicalName.String
		}
		if r.TotalRequests > 0 {
			entry.SuccessRate = float64(r.SuccessCount) / float64(r.TotalRequests) * 100
		}

		var trend ModelRankingTrend
		key := modelProviderKey{provider: r.Provider, model: r.Model}
		if prev, ok := prevMap[key]; ok && prev.TotalRequests > 0 {
			trend.HasPreviousPeriod = true
			trend.RequestsTrend = pctChange(float64(prev.TotalRequests), float64(r.TotalRequests))
			trend.TokensTrend = metricTrend(float64(prev.TotalTokens), float64(r.TotalTokens.Int64))
			trend.CostTrend = metricTrend(prev.TotalCost, r.TotalCost.Float64)
			if prev.AvgLatency > 0 {
				trend.LatencyTrend = pctChange(prev.AvgLatency, r.AvgLatency.Float64)
			}
			if prev.Throughput > 0 {
				trend.ThroughputTrend = pctChange(prev.Throughput, entry.Throughput)
			}
		}

		rankings[i] = ModelRankingWithTrend{
			ModelRankingEntry: entry,
			Trend:             trend,
		}
	}

	return &ModelRankingResult{Rankings: rankings}, nil
}

// GetUserRankings returns users ranked by usage with trend comparison to the previous period.
// Uses the same fresh-aggregate matview gate as GetStats: short windows go to
// the raw table because mv_logs_hourly rounds the window out to full hour
// buckets, which visibly inflates rankings against the raw-path stats and
// cost-histogram totals shown on the same dashboard.
func (s *RDBLogStore) GetUserRankings(ctx context.Context, filters SearchFilters) (*UserRankingResult, error) {
	if s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) {
		if res, err := s.getUserRankingsFromMatView(ctx, filters); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	selectClause := `
		user_id,
		COUNT(*) as total_requests,
		SUM(total_tokens) as total_tokens,
		COALESCE(SUM(cost), 0) as total_cost
	`

	// Query current period
	currentQuery := s.scopedLogsDB(ctx).Model(&Log{})
	currentQuery = s.applyFilters(currentQuery, filters)
	currentQuery = currentQuery.Where("status IN ?", terminalLogStatuses)
	currentQuery = currentQuery.Where("user_id IS NOT NULL AND user_id != ''")
	// The People tab groups by user_id, so it needs the same ceiling as the
	// user ranking dimension: a caller may hold a row without being allowed to
	// see whose it is.
	currentQuery = applyDimensionCeiling(ctx, currentQuery, dimensionReadSource{}, "user_id")

	var currentResults []struct {
		UserID        string          `gorm:"column:user_id"`
		TotalRequests int64           `gorm:"column:total_requests"`
		TotalTokens   sql.NullInt64   `gorm:"column:total_tokens"`
		TotalCost     sql.NullFloat64 `gorm:"column:total_cost"`
	}

	if err := applyRankingLimit(currentQuery.
		Select(selectClause).
		Group("user_id").
		Order("total_requests DESC, user_id ASC"), filters).
		Find(&currentResults).Error; err != nil {
		return nil, fmt.Errorf("failed to get user rankings: %w", err)
	}

	// Query previous period for trend comparison
	prevMap := make(map[string]UserRankingEntry)
	if filters.StartTime != nil && filters.EndTime != nil {
		duration := filters.EndTime.Sub(*filters.StartTime)
		prevStart := filters.StartTime.Add(-duration)
		prevEnd := filters.StartTime.Add(-time.Nanosecond)

		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd

		prevQuery := s.scopedLogsDB(ctx).Model(&Log{})
		prevQuery = s.applyFilters(prevQuery, prevFilters)
		prevQuery = prevQuery.Where("status IN ?", terminalLogStatuses)
		prevQuery = prevQuery.Where("user_id IS NOT NULL AND user_id != ''")

		if len(currentResults) > 0 {
			userIDs := make([]string, len(currentResults))
			for i, r := range currentResults {
				userIDs[i] = r.UserID
			}
			// One bind for the whole list: in export mode (no ranking limit)
			// the list can exceed the per-statement parameter limit.
			inClause, inArg := queryscope.InStrings(prevQuery, "user_id", userIDs)
			prevQuery = prevQuery.Where(inClause, inArg)
		}

		var prevResults []struct {
			UserID        string          `gorm:"column:user_id"`
			TotalRequests int64           `gorm:"column:total_requests"`
			TotalTokens   sql.NullInt64   `gorm:"column:total_tokens"`
			TotalCost     sql.NullFloat64 `gorm:"column:total_cost"`
		}

		if err := prevQuery.
			Select(selectClause).
			Group("user_id").
			Find(&prevResults).Error; err != nil {
			return nil, fmt.Errorf("failed to get previous period user rankings: %w", err)
		}

		for _, r := range prevResults {
			prevMap[r.UserID] = UserRankingEntry{
				UserID:        r.UserID,
				TotalRequests: r.TotalRequests,
				TotalTokens:   r.TotalTokens.Int64,
				TotalCost:     r.TotalCost.Float64,
			}
		}
	}

	// Build results with trends
	rankings := make([]UserRankingWithTrend, len(currentResults))
	for i, r := range currentResults {
		entry := UserRankingEntry{
			UserID:        r.UserID,
			TotalRequests: r.TotalRequests,
			TotalTokens:   r.TotalTokens.Int64,
			TotalCost:     r.TotalCost.Float64,
		}

		var trend UserRankingTrend
		if prev, ok := prevMap[r.UserID]; ok && prev.TotalRequests > 0 {
			trend.HasPreviousPeriod = true
			trend.RequestsTrend = pctChange(float64(prev.TotalRequests), float64(r.TotalRequests))
			trend.TokensTrend = metricTrend(float64(prev.TotalTokens), float64(r.TotalTokens.Int64))
			trend.CostTrend = metricTrend(prev.TotalCost, r.TotalCost.Float64)
		}

		rankings[i] = UserRankingWithTrend{
			UserRankingEntry: entry,
			Trend:            trend,
		}
	}

	return &UserRankingResult{Rankings: rankings}, nil
}

// GetUserSpend returns each user's total cost inside the filter window. Unlike
// GetUserRankings it reads no previous period, sends no user id list and sorts
// nothing, so its cost does not grow with the number of users. Postgres windows of a
// day or more read whole hours from the hourly matview and the partial boundary hours
// from the raw table, so the totals stay exactly inside the window; everything else
// reads the raw logs table with the same status and user filters as GetUserRankings.
func (s *RDBLogStore) GetUserSpend(ctx context.Context, filters SearchFilters) ([]UserSpendEntry, error) {
	if s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) &&
		!isDegenerateHybridWindow(filters.StartTime, filters.EndTime) {
		entries, err := s.getUserSpendHybrid(ctx, filters)
		if !s.fallBackToRaw(err) {
			return entries, err
		}
	}
	totals := map[string]float64{}
	if err := s.addRawUserSpend(ctx, filters, totals, ""); err != nil {
		return nil, err
	}
	return userSpendEntries(totals), nil
}

// getUserSpendHybrid sums whole hours inside the window from mv_logs_hourly and adds
// the raw rows of the partial boundary hours, the same split GetStats uses.
func (s *RDBLogStore) getUserSpendHybrid(ctx context.Context, filters SearchFilters) ([]UserSpendEntry, error) {
	dimFilters := filters
	dimFilters.StartTime, dimFilters.EndTime = nil, nil

	var rows []struct {
		UserID    string          `gorm:"column:user_id"`
		TotalCost sql.NullFloat64 `gorm:"column:total_cost"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, dimFilters)
	q = applyInteriorBucketWindow(q, filters.StartTime, filters.EndTime)
	q = q.Where("user_id != ''")
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, "user_id")
	if err := q.Select("user_id, SUM(total_cost) AS total_cost").Group("user_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	totals := make(map[string]float64, len(rows))
	for _, r := range rows {
		totals[r.UserID] += r.TotalCost.Float64
	}

	if sliverSQL, sliverArgs := boundarySliverWhere(filters.StartTime, filters.EndTime); sliverSQL != "" {
		if err := s.addRawUserSpend(ctx, dimFilters, totals, sliverSQL, sliverArgs...); err != nil {
			return nil, err
		}
	}
	return userSpendEntries(totals), nil
}

// addRawUserSpend adds each user's raw-table cost matching filters, plus an optional
// extra time predicate, into totals.
func (s *RDBLogStore) addRawUserSpend(ctx context.Context, filters SearchFilters, totals map[string]float64, extraWhere string, extraArgs ...any) error {
	var rows []struct {
		UserID    string          `gorm:"column:user_id"`
		TotalCost sql.NullFloat64 `gorm:"column:total_cost"`
	}
	q := s.scopedLogsDB(ctx).Model(&Log{})
	q = s.applyFilters(q, filters)
	if extraWhere != "" {
		q = q.Where(extraWhere, extraArgs...)
	}
	q = q.Where("status IN ?", terminalLogStatuses)
	q = q.Where("user_id IS NOT NULL AND user_id != ''")
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, "user_id")
	if err := q.Select("user_id, COALESCE(SUM(cost), 0) AS total_cost").Group("user_id").Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to get user spend: %w", err)
	}
	for _, r := range rows {
		totals[r.UserID] += r.TotalCost.Float64
	}
	return nil
}

// userSpendEntries converts per-user totals into UserSpendEntry values.
func userSpendEntries(totals map[string]float64) []UserSpendEntry {
	out := make([]UserSpendEntry, 0, len(totals))
	for userID, cost := range totals {
		out = append(out, UserSpendEntry{UserID: userID, TotalCost: cost})
	}
	return out
}

// GetDimensionRankings returns entities ranked by usage with trend comparison, grouped by the given dimension.
func (s *RDBLogStore) GetDimensionRankings(ctx context.Context, filters SearchFilters, dimension RankingDimension) (*DimensionRankingResult, error) {
	// "entity:<type>" ranks one entity type's records; the built-in types keep their column path.
	if entityType, ok := EntityTypeOfRankingDimension(dimension); ok {
		if builtin, isBuiltin := builtinEntityRankingDimensions[entityType]; isBuiltin {
			return s.GetDimensionRankings(ctx, filters, builtin)
		}
		return s.getEntityRankings(ctx, filters, dimension, entityType)
	}
	// error_type / error_code / fail_reason / guardrail_rule / guardrail_action
	// have no real column behind them (see jsonfielddimensions.go) and diverge
	// enough from the rollup dimensions below - no matview path, no Unassigned
	// bucket - to warrant their own function rather than a parameter threaded
	// through this one.
	if _, isJSONField := jsonFieldDimensions[dimension]; isJSONField {
		return s.GetJSONFieldDimensionRankings(ctx, filters, dimension)
	}
	if _, isCommaList := commaListDimensions[dimension]; isCommaList {
		return s.GetCommaListDimensionRankings(ctx, filters, dimension)
	}

	idCol, nameCol, ok := DimensionColumnDef(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid ranking dimension: %s", dimension)
	}

	// Team / customer / business unit fan out to every id on the row (the
	// enterprise user/AP path records the full hierarchy in the JSON-array
	// columns and leaves the scalar NULL); user / virtual key stay single-owner.
	// Owner-less rows bucket under a synthetic "Unassigned" entry either way.
	src := s.dimensionReadSourceFor(idCol, nameCol)
	groupExpr := src.IDExpr

	// Fresh-aggregate gate (not bare canUseMatView): short windows go to the
	// raw table because mv_logs_hourly rounds the window out to full hour
	// buckets, which visibly inflates rankings against the raw-path stats and
	// cost-histogram totals shown on the same dashboard. Bucketed dimensions
	// always use the raw path — the matview reader has neither an Unassigned
	// bucket nor the array columns the fan-out needs.
	if !src.Bucketed && !dimensionColumns[dimension].RawOnly && s.db.Dialector.Name() == "postgres" && s.canServeFreshAggregate(ctx, filters) {
		if res, err := s.getDimensionRankingsFromMatView(ctx, filters, dimension); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	var nameExpr string
	if src.NameCol != "" {
		nameExpr = fmt.Sprintf("MAX(%s) as name", src.NameCol)
	} else {
		nameExpr = "'' as name"
	}

	selectClause := fmt.Sprintf(`
		%s as id,
		%s,
		COUNT(*) as total_requests,
		SUM(total_tokens) as total_tokens,
		COALESCE(SUM(cost), 0) as total_cost
	`, groupExpr, nameExpr)

	currentQuery := src.base(s.scopedLogsDB(ctx))
	currentQuery = s.applyFilters(currentQuery, filters)
	currentQuery = currentQuery.Where("status IN ?", terminalLogStatuses)
	currentQuery = applyDimensionCeiling(ctx, currentQuery, src, idCol)
	if !src.Bucketed {
		currentQuery = currentQuery.Where(idPresent(idCol))
	}

	var currentResults []dimensionRankingRow

	if err := applyRankingLimit(currentQuery.
		Select(selectClause).
		Group(groupExpr).
		// Tiebreak on the group expression itself, not the `id` alias:
		// ClickHouse resolves a bare `id` in ORDER BY to the base table's
		// column (not in GROUP BY -> error 215), while Postgres/SQLite
		// resolve the alias. The expression works on all three.
		Order("total_requests DESC, "+groupExpr+" ASC"), filters).
		Find(&currentResults).Error; err != nil {
		return nil, fmt.Errorf("failed to get dimension rankings for %s: %w", dimension, err)
	}

	var hidden dimensionTotals
	var hasHidden bool
	if src.Bucketed {
		var err error
		if hidden, hasHidden, err = s.hiddenDimensionTotals(ctx, src, idCol, filters); err != nil {
			return nil, fmt.Errorf("failed to get hidden dimension totals for %s: %w", dimension, err)
		}
	}

	if len(currentResults) == 0 && !hasHidden {
		return &DimensionRankingResult{
			Rankings:  []DimensionRankingWithTrend{},
			Dimension: dimension,
		}, nil
	}

	// Actual is the real request count over the window (including the Unassigned
	// bucket) so the UI reconciles to org-wide traffic; it must be counted on the
	// raw table, never the fan-out relation, or a multi-team request would be
	// counted once per team. Attributed counts the (request, dimension value)
	// pairs the rankings are built from, so for a fanned-out dimension it equals
	// the sum of every ranking row and can exceed actual. Single-owner dimensions
	// have nothing to fan out, so the two are equal and one count suffices.
	var requestCounts struct {
		ActualRequests     int64 `gorm:"column:actual_requests"`
		AttributedRequests int64 `gorm:"column:attributed_requests"`
	}
	if src.Bucketed {
		countQuery := s.scopedLogsDB(ctx).Model(&Log{})
		countQuery = s.applyFilters(countQuery, filters)
		countQuery = countQuery.Where("status IN ?", terminalLogStatuses)
		var total int64
		if err := countQuery.Count(&total).Error; err != nil {
			return nil, fmt.Errorf("failed to get dimension ranking totals for %s: %w", dimension, err)
		}
		requestCounts.ActualRequests = total
		requestCounts.AttributedRequests = total

		if src.FannedOut {
			// No ceiling: the attributions the caller may not be shown are in the
			// Other row, so this still equals the sum of every ranking row.
			attributedQuery := src.base(s.scopedLogsDB(ctx))
			attributedQuery = s.applyFilters(attributedQuery, filters)
			attributedQuery = attributedQuery.Where("status IN ?", terminalLogStatuses)
			var attributed int64
			if err := attributedQuery.Count(&attributed).Error; err != nil {
				return nil, fmt.Errorf("failed to get attributed dimension ranking totals for %s: %w", dimension, err)
			}
			requestCounts.AttributedRequests = attributed
		}
	}

	groups := routerGroupsFor(ctx, dimension)
	prevMap := make(map[string]DimensionRankingEntry)
	if filters.StartTime != nil && filters.EndTime != nil {
		duration := filters.EndTime.Sub(*filters.StartTime)
		prevStart := filters.StartTime.Add(-duration)
		prevEnd := filters.StartTime.Add(-time.Nanosecond)

		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd

		// Same relation as the current period: comparing a fanned-out current
		// period against a scalar previous period would show a fake spike on
		// every entity that only appears in the array columns.
		prevQuery := src.base(s.scopedLogsDB(ctx))
		prevQuery = s.applyFilters(prevQuery, prevFilters)
		prevQuery = prevQuery.Where("status IN ?", terminalLogStatuses)
		if !src.Bucketed {
			prevQuery = prevQuery.Where(idPresent(idCol))
		}

		if len(currentResults) > 0 {
			ids := make([]string, len(currentResults))
			for i, r := range currentResults {
				ids[i] = r.ID
			}
			if len(groups) > 0 {
				ids = groups.previousIDs(ids)
				// The additional rule IDs must obey the same visibility ceiling.
				prevQuery = applyDimensionCeiling(ctx, prevQuery, src, idCol)
			}
			// One bind for the whole list: in export mode (no ranking limit)
			// the list can exceed the per-statement parameter limit.
			inClause, inArg := queryscope.InStrings(prevQuery, groupExpr, ids)
			prevQuery = prevQuery.Where(inClause, inArg)
		}

		var prevResults []struct {
			ID            string          `gorm:"column:id"`
			TotalRequests int64           `gorm:"column:total_requests"`
			TotalTokens   sql.NullInt64   `gorm:"column:total_tokens"`
			TotalCost     sql.NullFloat64 `gorm:"column:total_cost"`
		}

		prevSelect := fmt.Sprintf(`
			%s as id,
			COUNT(*) as total_requests,
			SUM(total_tokens) as total_tokens,
			COALESCE(SUM(cost), 0) as total_cost
		`, groupExpr)

		// With no visible row there are no ids to narrow this to, and only Other's
		// previous total (read below) is needed.
		if len(currentResults) > 0 {
			if err := prevQuery.
				Select(prevSelect).
				Group(groupExpr).
				Find(&prevResults).Error; err != nil {
				return nil, fmt.Errorf("failed to get previous period dimension rankings: %w", err)
			}
		}

		for _, r := range prevResults {
			prevMap[r.ID] = DimensionRankingEntry{
				ID:            r.ID,
				TotalRequests: r.TotalRequests,
				TotalTokens:   r.TotalTokens.Int64,
				TotalCost:     r.TotalCost.Float64,
			}
		}

		if hasHidden {
			prevHidden, ok, err := s.hiddenDimensionTotals(ctx, src, idCol, prevFilters)
			if err != nil {
				return nil, fmt.Errorf("failed to get previous period hidden dimension totals for %s: %w", dimension, err)
			}
			if ok {
				prevMap[otherDimensionID] = DimensionRankingEntry{
					ID:            otherDimensionID,
					TotalRequests: prevHidden.TotalRequests,
					TotalTokens:   prevHidden.TotalTokens.Int64,
					TotalCost:     prevHidden.TotalCost.Float64,
				}
			}
		}
	}

	if hasHidden {
		currentResults = append(currentResults, dimensionRankingRow{
			ID:            otherDimensionID,
			Name:          otherDimensionName,
			TotalRequests: hidden.TotalRequests,
			TotalTokens:   hidden.TotalTokens,
			TotalCost:     hidden.TotalCost,
		})
		sort.SliceStable(currentResults, func(i, j int) bool {
			return currentResults[i].TotalRequests > currentResults[j].TotalRequests
		})
		// Other competes for the top-N like any row, so the limit still holds.
		if limit := filters.EffectiveRankingLimit(defaultMaxRankingsLimit); limit > 0 && len(currentResults) > limit {
			currentResults = currentResults[:limit]
		}
	}

	rankings := make([]DimensionRankingWithTrend, len(currentResults))
	for i, r := range currentResults {
		name := r.Name
		// Owner-less rows collapse into the synthetic unassigned bucket, whose
		// scalar name column is empty; give it a stable display label.
		if src.Bucketed && r.ID == unassignedDimensionID {
			name = unassignedDimensionName
		}
		entry := DimensionRankingEntry{
			ID:            r.ID,
			Name:          name,
			TotalRequests: r.TotalRequests,
			TotalTokens:   r.TotalTokens.Int64,
			TotalCost:     r.TotalCost.Float64,
		}

		var trend DimensionRankingTrend
		if prev, exists := prevMap[r.ID]; exists && prev.TotalRequests > 0 && groups[r.ID].ids == nil {
			trend.HasPreviousPeriod = true
			trend.RequestsTrend = pctChange(float64(prev.TotalRequests), float64(r.TotalRequests))
			trend.TokensTrend = metricTrend(float64(prev.TotalTokens), float64(r.TotalTokens.Int64))
			trend.CostTrend = metricTrend(prev.TotalCost, r.TotalCost.Float64)
		}

		rankings[i] = DimensionRankingWithTrend{
			DimensionRankingEntry: entry,
			Trend:                 trend,
		}
	}

	if len(groups) > 0 {
		rankings = groups.merge(rankings, func(id string) DimensionRankingEntry { return prevMap[id] })
	}
	return &DimensionRankingResult{
		Rankings:                rankings,
		Dimension:               dimension,
		TotalActualRequests:     requestCounts.ActualRequests,
		TotalAttributedRequests: requestCounts.AttributedRequests,
	}, nil
}

// pctChange computes the percentage change from old to new.
func pctChange(old, new float64) float64 {
	if old == 0 {
		return 0
	}
	return (new - old) / old * 100
}

// metricTrend is pctChange for a metric that can sit at zero while the row still
// has request history - a period of cache hits or free models costs nothing. A
// zero baseline moving to a nonzero value has no percentage change, so it is
// reported as nil (null on the wire) rather than the 0% that reads as
// "unchanged". Zero to zero is a genuine 0%.
func metricTrend(old, new float64) *float64 {
	if old == 0 && new != 0 {
		return nil
	}
	change := pctChange(old, new)
	return &change
}

// GetProviderCostHistogram returns time-bucketed cost data with provider breakdown for the given filters.
func (s *RDBLogStore) GetProviderCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderCostHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getProviderCostHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = baseQuery.Where("cost IS NOT NULL AND cost > 0")

	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Provider        string  `gorm:"column:provider"`
		TotalCost       float64 `gorm:"column:total_cost"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			provider,
			COALESCE(SUM(cost), 0) as total_cost
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider cost histogram: %w", err)
	}

	bucketMap := make(map[int64]*ProviderCostHistogramBucket)
	providersSet := make(map[string]bool)

	for _, r := range results {
		providersSet[r.Provider] = true
		if bucket, exists := bucketMap[r.BucketTimestamp]; exists {
			bucket.TotalCost += r.TotalCost
			bucket.ByProvider[r.Provider] = r.TotalCost
		} else {
			bucketMap[r.BucketTimestamp] = &ProviderCostHistogramBucket{
				Timestamp:  time.Unix(r.BucketTimestamp, 0).UTC(),
				TotalCost:  r.TotalCost,
				ByProvider: map[string]float64{r.Provider: r.TotalCost},
			}
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]ProviderCostHistogramBucket, 0, len(bucketMap))
		for _, bucket := range bucketMap {
			buckets = append(buckets, *bucket)
		}
		sort.Slice(buckets, func(i, j int) bool {
			return buckets[i].Timestamp.Before(buckets[j].Timestamp)
		})
		return &ProviderCostHistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
			Providers:         providers,
		}, nil
	}

	buckets := make([]ProviderCostHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := bucketMap[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = ProviderCostHistogramBucket{
				Timestamp:  time.Unix(ts, 0).UTC(),
				TotalCost:  0,
				ByProvider: make(map[string]float64),
			}
		}
	}

	return &ProviderCostHistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
		Providers:         providers,
	}, nil
}

// GetProviderTokenHistogram returns time-bucketed token usage with provider breakdown for the given filters.
func (s *RDBLogStore) GetProviderTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderTokenHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getProviderTokenHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)

	var results []struct {
		BucketTimestamp  int64  `gorm:"column:bucket_timestamp"`
		Provider         string `gorm:"column:provider"`
		PromptTokens     int64  `gorm:"column:prompt_tokens"`
		CompletionTokens int64  `gorm:"column:completion_tokens"`
		TotalTokens      int64  `gorm:"column:total_tokens"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			provider,
			COALESCE(SUM(prompt_tokens), 0) as prompt_tokens,
			COALESCE(SUM(completion_tokens), 0) as completion_tokens,
			COALESCE(SUM(total_tokens), 0) as total_tokens
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider token histogram: %w", err)
	}

	bucketMap := make(map[int64]*ProviderTokenHistogramBucket)
	providersSet := make(map[string]bool)

	for _, r := range results {
		providersSet[r.Provider] = true
		if bucket, exists := bucketMap[r.BucketTimestamp]; exists {
			bucket.ByProvider[r.Provider] = ProviderTokenStats{
				PromptTokens:     r.PromptTokens,
				CompletionTokens: r.CompletionTokens,
				TotalTokens:      r.TotalTokens,
			}
		} else {
			bucketMap[r.BucketTimestamp] = &ProviderTokenHistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderTokenStats{
					r.Provider: {
						PromptTokens:     r.PromptTokens,
						CompletionTokens: r.CompletionTokens,
						TotalTokens:      r.TotalTokens,
					},
				},
			}
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]ProviderTokenHistogramBucket, 0, len(bucketMap))
		for _, bucket := range bucketMap {
			buckets = append(buckets, *bucket)
		}
		sort.Slice(buckets, func(i, j int) bool {
			return buckets[i].Timestamp.Before(buckets[j].Timestamp)
		})
		return &ProviderTokenHistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
			Providers:         providers,
		}, nil
	}

	buckets := make([]ProviderTokenHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := bucketMap[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = ProviderTokenHistogramBucket{
				Timestamp:  time.Unix(ts, 0).UTC(),
				ByProvider: make(map[string]ProviderTokenStats),
			}
		}
	}

	return &ProviderTokenHistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
		Providers:         providers,
	}, nil
}

// GetProviderLatencyHistogram returns time-bucketed latency percentiles with provider breakdown for the given filters.
// PostgreSQL uses database-level percentile_cont aggregation.
// MySQL and SQLite fall back to Go-based percentile computation.
func (s *RDBLogStore) GetProviderLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getProviderLatencyHistogramFromMatView(ctx, filters, bucketSizeSeconds); !s.fallBackToRaw(err) {
			return res, err
		}
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.scopedLogsDB(ctx).Model(&Log{})
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = baseQuery.Where("latency IS NOT NULL")

	switch dialect {
	case "sqlite":
		return s.getProviderLatencyHistogramSQLite(ctx, baseQuery, filters, bucketSizeSeconds)
	case "mysql":
		return s.getProviderLatencyHistogramMySQL(ctx, baseQuery, filters, bucketSizeSeconds)
	case "clickhouse":
		return s.getProviderLatencyHistogramClickHouse(ctx, baseQuery, filters, bucketSizeSeconds)
	default:
		return s.getProviderLatencyHistogramPercentileCont(ctx, baseQuery, filters, bucketSizeSeconds)
	}
}

// getProviderLatencyHistogramClickHouse computes per-provider latency
// percentiles with ClickHouse's quantile() aggregate. Shape mirrors
// getProviderLatencyHistogramPercentileCont.
func (s *RDBLogStore) getProviderLatencyHistogramClickHouse(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		Provider        string          `gorm:"column:provider"`
		AvgLatency      sql.NullFloat64 `gorm:"column:avg_latency"`
		P90Latency      sql.NullFloat64 `gorm:"column:p90_latency"`
		P95Latency      sql.NullFloat64 `gorm:"column:p95_latency"`
		P99Latency      sql.NullFloat64 `gorm:"column:p99_latency"`
		TotalRequests   int64           `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
		%s as bucket_timestamp,
		provider,
		AVG(latency) as avg_latency,
		quantile(0.90)(latency) as p90_latency,
		quantile(0.95)(latency) as p95_latency,
		quantile(0.99)(latency) as p99_latency,
		COUNT(*) as total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("clickhouse", "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC, provider ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider latency histogram: %w", err)
	}

	providersSet := make(map[string]bool)
	computedBuckets := make(map[int64]*ProviderLatencyHistogramBucket)
	var orderedBuckets []int64
	seenBuckets := make(map[int64]bool)

	for _, r := range results {
		providersSet[r.Provider] = true
		if !seenBuckets[r.BucketTimestamp] {
			seenBuckets[r.BucketTimestamp] = true
			orderedBuckets = append(orderedBuckets, r.BucketTimestamp)
		}
		stats := ProviderLatencyStats{
			AvgLatency:    r.AvgLatency.Float64,
			P90Latency:    r.P90Latency.Float64,
			P95Latency:    r.P95Latency.Float64,
			P99Latency:    r.P99Latency.Float64,
			TotalRequests: r.TotalRequests,
		}
		if bucket, exists := computedBuckets[r.BucketTimestamp]; exists {
			bucket.ByProvider[r.Provider] = stats
		} else {
			computedBuckets[r.BucketTimestamp] = &ProviderLatencyHistogramBucket{
				Timestamp:  time.Unix(r.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderLatencyStats{r.Provider: stats},
			}
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	return s.buildProviderLatencyHistogramResult(ctx, computedBuckets, orderedBuckets, providers, filters, bucketSizeSeconds)
}

// getProviderLatencyHistogramPercentileCont uses database-level percentile_cont for PostgreSQL.
// Returns 1 aggregated row per (bucket, provider) instead of loading all individual latency values.
func (s *RDBLogStore) getProviderLatencyHistogramPercentileCont(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64           `gorm:"column:bucket_timestamp"`
		Provider        string          `gorm:"column:provider"`
		AvgLatency      sql.NullFloat64 `gorm:"column:avg_latency"`
		P90Latency      sql.NullFloat64 `gorm:"column:p90_latency"`
		P95Latency      sql.NullFloat64 `gorm:"column:p95_latency"`
		P99Latency      sql.NullFloat64 `gorm:"column:p99_latency"`
		TotalRequests   int64           `gorm:"column:total_requests"`
	}

	selectClause := fmt.Sprintf(`
		%s as bucket_timestamp,
		provider,
		AVG(latency) as avg_latency,
		percentile_cont(0.90) WITHIN GROUP (ORDER BY latency) as p90_latency,
		percentile_cont(0.95) WITHIN GROUP (ORDER BY latency) as p95_latency,
		percentile_cont(0.99) WITHIN GROUP (ORDER BY latency) as p99_latency,
		COUNT(*) as total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC, provider ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider latency histogram: %w", err)
	}

	providersSet := make(map[string]bool)
	computedBuckets := make(map[int64]*ProviderLatencyHistogramBucket)
	var orderedBuckets []int64
	seenBuckets := make(map[int64]bool)

	for _, r := range results {
		providersSet[r.Provider] = true
		if !seenBuckets[r.BucketTimestamp] {
			seenBuckets[r.BucketTimestamp] = true
			orderedBuckets = append(orderedBuckets, r.BucketTimestamp)
		}
		stats := ProviderLatencyStats{
			AvgLatency:    r.AvgLatency.Float64,
			P90Latency:    r.P90Latency.Float64,
			P95Latency:    r.P95Latency.Float64,
			P99Latency:    r.P99Latency.Float64,
			TotalRequests: r.TotalRequests,
		}
		if bucket, exists := computedBuckets[r.BucketTimestamp]; exists {
			bucket.ByProvider[r.Provider] = stats
		} else {
			computedBuckets[r.BucketTimestamp] = &ProviderLatencyHistogramBucket{
				Timestamp:  time.Unix(r.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderLatencyStats{r.Provider: stats},
			}
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	return s.buildProviderLatencyHistogramResult(ctx, computedBuckets, orderedBuckets, providers, filters, bucketSizeSeconds)
}

// getProviderLatencyHistogramSQLite uses Go-based percentile computation for SQLite
// which lacks percentile_cont.
func (s *RDBLogStore) getProviderLatencyHistogramSQLite(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Provider        string  `gorm:"column:provider"`
		Latency         float64 `gorm:"column:latency"`
	}

	selectClause := fmt.Sprintf(
		`%s as bucket_timestamp, provider, latency`,
		newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("sqlite", "timestamp"),
	)

	if err := baseQuery.
		Select(selectClause).
		Order("bucket_timestamp ASC, provider ASC, latency ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider latency histogram: %w", err)
	}

	type providerBucketKey struct {
		BucketTimestamp int64
		Provider        string
	}
	latencyMap := make(map[providerBucketKey][]float64)
	providersSet := make(map[string]bool)
	var orderedBuckets []int64
	seenBuckets := make(map[int64]bool)

	for _, r := range results {
		providersSet[r.Provider] = true
		key := providerBucketKey{BucketTimestamp: r.BucketTimestamp, Provider: r.Provider}
		latencyMap[key] = append(latencyMap[key], r.Latency)
		if !seenBuckets[r.BucketTimestamp] {
			seenBuckets[r.BucketTimestamp] = true
			orderedBuckets = append(orderedBuckets, r.BucketTimestamp)
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	computedBuckets := make(map[int64]*ProviderLatencyHistogramBucket)
	for key, latencies := range latencyMap {
		var sum float64
		for _, v := range latencies {
			sum += v
		}
		stats := ProviderLatencyStats{
			AvgLatency:    sum / float64(len(latencies)),
			P90Latency:    computePercentile(latencies, 0.90),
			P95Latency:    computePercentile(latencies, 0.95),
			P99Latency:    computePercentile(latencies, 0.99),
			TotalRequests: int64(len(latencies)),
		}
		if bucket, exists := computedBuckets[key.BucketTimestamp]; exists {
			bucket.ByProvider[key.Provider] = stats
		} else {
			computedBuckets[key.BucketTimestamp] = &ProviderLatencyHistogramBucket{
				Timestamp:  time.Unix(key.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderLatencyStats{key.Provider: stats},
			}
		}
	}

	return s.buildProviderLatencyHistogramResult(ctx, computedBuckets, orderedBuckets, providers, filters, bucketSizeSeconds)
}

// getProviderLatencyHistogramMySQL uses Go-based percentile computation for MySQL
// which lacks percentile_cont.
func (s *RDBLogStore) getProviderLatencyHistogramMySQL(ctx context.Context, baseQuery *gorm.DB, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Provider        string  `gorm:"column:provider"`
		Latency         float64 `gorm:"column:latency"`
	}

	selectClause := fmt.Sprintf(
		`%s as bucket_timestamp, provider, latency`,
		newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("mysql", "timestamp"),
	)

	if err := baseQuery.
		Select(selectClause).
		Order("bucket_timestamp ASC, provider ASC, latency ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get provider latency histogram: %w", err)
	}

	type bucketProviderKey struct {
		BucketTimestamp int64
		Provider        string
	}
	latencyMap := make(map[bucketProviderKey][]float64)
	providersSet := make(map[string]bool)
	var orderedBuckets []int64
	seenBuckets := make(map[int64]bool)

	for _, r := range results {
		key := bucketProviderKey{r.BucketTimestamp, r.Provider}
		latencyMap[key] = append(latencyMap[key], r.Latency)
		providersSet[r.Provider] = true
		if !seenBuckets[r.BucketTimestamp] {
			seenBuckets[r.BucketTimestamp] = true
			orderedBuckets = append(orderedBuckets, r.BucketTimestamp)
		}
	}

	providers := make([]string, 0, len(providersSet))
	for provider := range providersSet {
		providers = append(providers, provider)
	}

	computedBuckets := make(map[int64]*ProviderLatencyHistogramBucket)
	for key, latencies := range latencyMap {
		var sum float64
		for _, v := range latencies {
			sum += v
		}
		stats := ProviderLatencyStats{
			AvgLatency:    sum / float64(len(latencies)),
			P90Latency:    computePercentile(latencies, 0.90),
			P95Latency:    computePercentile(latencies, 0.95),
			P99Latency:    computePercentile(latencies, 0.99),
			TotalRequests: int64(len(latencies)),
		}
		if bucket, exists := computedBuckets[key.BucketTimestamp]; exists {
			bucket.ByProvider[key.Provider] = stats
		} else {
			computedBuckets[key.BucketTimestamp] = &ProviderLatencyHistogramBucket{
				Timestamp:  time.Unix(key.BucketTimestamp, 0).UTC(),
				ByProvider: map[string]ProviderLatencyStats{key.Provider: stats},
			}
		}
	}

	return s.buildProviderLatencyHistogramResult(ctx, computedBuckets, orderedBuckets, providers, filters, bucketSizeSeconds)
}

// buildProviderLatencyHistogramResult fills in bucket timestamps and returns the result.
func (s *RDBLogStore) buildProviderLatencyHistogramResult(ctx context.Context, computedBuckets map[int64]*ProviderLatencyHistogramBucket, orderedBuckets []int64, providers []string, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]ProviderLatencyHistogramBucket, 0, len(computedBuckets))
		for _, ts := range orderedBuckets {
			if bucket, exists := computedBuckets[ts]; exists {
				buckets = append(buckets, *bucket)
			}
		}
		return &ProviderLatencyHistogramResult{
			Buckets:           buckets,
			BucketSizeSeconds: bucketSizeSeconds,
			Providers:         providers,
		}, nil
	}

	buckets := make([]ProviderLatencyHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, exists := computedBuckets[ts]; exists {
			buckets[i] = *bucket
		} else {
			buckets[i] = ProviderLatencyHistogramBucket{
				Timestamp:  time.Unix(ts, 0).UTC(),
				ByProvider: make(map[string]ProviderLatencyStats),
			}
		}
	}

	return &ProviderLatencyHistogramResult{
		Buckets:           buckets,
		BucketSizeSeconds: bucketSizeSeconds,
		Providers:         providers,
	}, nil
}

// ---------------------------------------------------------------------------
// Generic dimension histogram methods
// ---------------------------------------------------------------------------

// GetDimensionCostHistogram returns time-bucketed cost data grouped by the specified dimension.
// Uses the mv_logs_hourly materialized view on PostgreSQL when eligible; falls back to raw queries otherwise.
func (s *RDBLogStore) GetDimensionCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionCostHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	dialect := s.db.Dialector.Name()
	// Rollup dimensions bucket owner-less traffic as "unassigned"; team /
	// customer / business unit additionally fan out to every id the row carries.
	// Both force the raw path — the matview reader has neither the unassigned
	// bucket nor the array columns.
	src := s.dimensionReadSourceFor(dimCol, "")
	dimValueExpr := src.IDExpr
	groupCol := dimValueExpr
	if !src.Bucketed {
		dimValueExpr = fmt.Sprintf("COALESCE(%s, '')", dimCol)
		groupCol = dimCol
	}
	if !src.Bucketed && dialect == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getDimensionCostHistogramFromMatView(ctx, filters, bucketSizeSeconds, dimension); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	baseQuery := src.base(s.scopedLogsDB(ctx))
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = applyDimensionCeiling(ctx, baseQuery, src, dimCol)
	baseQuery = baseQuery.Where("cost IS NOT NULL AND cost > 0")

	bucketExpr := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp")

	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		DimValue        string  `gorm:"column:dim_value"`
		Cost            float64 `gorm:"column:cost"`
	}
	if err := baseQuery.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		SUM(cost) AS cost
	`, bucketExpr, dimValueExpr)).
		Group(fmt.Sprintf("bucket_timestamp, %s", groupCol)).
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

	dimValues := sortedStringKeys(dimSet)
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, build buckets directly from query results
	if len(allTimestamps) == 0 {
		keys := make([]int64, 0, len(grouped))
		for ts := range grouped {
			keys = append(keys, ts)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		buckets := make([]DimensionCostHistogramBucket, 0, len(keys))
		for _, ts := range keys {
			a := grouped[ts]
			buckets = append(buckets, DimensionCostHistogramBucket{
				Timestamp:   time.Unix(ts, 0).UTC(),
				TotalCost:   a.totalCost,
				ByDimension: a.byDimension,
			})
		}
		return &DimensionCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
	}

	buckets := make([]DimensionCostHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := DimensionCostHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]float64)}
		if a, ok := grouped[ts]; ok {
			b.TotalCost = a.totalCost
			b.ByDimension = a.byDimension
		}
		buckets = append(buckets, b)
	}

	return &DimensionCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// GetDimensionTokenHistogram returns time-bucketed token usage grouped by the specified dimension.
// Uses the mv_logs_hourly materialized view on PostgreSQL when eligible; falls back to raw queries otherwise.
func (s *RDBLogStore) GetDimensionTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionTokenHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	dialect := s.db.Dialector.Name()
	// Rollup dimensions bucket owner-less traffic as "unassigned"; team /
	// customer / business unit additionally fan out to every id the row carries.
	// Both force the raw path — the matview reader has neither the unassigned
	// bucket nor the array columns.
	src := s.dimensionReadSourceFor(dimCol, "")
	dimValueExpr := src.IDExpr
	groupCol := dimValueExpr
	if !src.Bucketed {
		dimValueExpr = fmt.Sprintf("COALESCE(%s, '')", dimCol)
		groupCol = dimCol
	}
	if !src.Bucketed && dialect == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getDimensionTokenHistogramFromMatView(ctx, filters, bucketSizeSeconds, dimension); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	baseQuery := src.base(s.scopedLogsDB(ctx))
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = applyDimensionCeiling(ctx, baseQuery, src, dimCol)

	bucketExpr := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp")

	var results []struct {
		BucketTimestamp  int64  `gorm:"column:bucket_timestamp"`
		DimValue         string `gorm:"column:dim_value"`
		PromptTokens     int64  `gorm:"column:prompt_tokens"`
		CompletionTokens int64  `gorm:"column:completion_tokens"`
		TotalTokens      int64  `gorm:"column:total_tkns"`
	}
	if err := baseQuery.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
		COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(total_tokens), 0) AS total_tkns
	`, bucketExpr, dimValueExpr)).
		Group(fmt.Sprintf("bucket_timestamp, %s", groupCol)).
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

	dimValues := sortedStringKeys(dimSet)
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, build buckets directly from query results
	if len(allTimestamps) == 0 {
		keys := make([]int64, 0, len(grouped))
		for ts := range grouped {
			keys = append(keys, ts)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		buckets := make([]DimensionTokenHistogramBucket, 0, len(keys))
		for _, ts := range keys {
			a := grouped[ts]
			b := DimensionTokenHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]DimensionTokenStats)}
			for dim, da := range a.byDimension {
				b.ByDimension[dim] = DimensionTokenStats{
					PromptTokens:     da.prompt,
					CompletionTokens: da.completion,
					TotalTokens:      da.total,
				}
			}
			buckets = append(buckets, b)
		}
		return &DimensionTokenHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
	}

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

	return &DimensionTokenHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// GetDimensionLatencyHistogram returns time-bucketed latency percentiles grouped by the specified dimension.
// Uses the mv_logs_hourly materialized view on PostgreSQL when eligible; falls back to raw queries otherwise.
// The fallback path computes AVG latency only (no percentiles) since percentile_cont is Postgres-specific.
func (s *RDBLogStore) GetDimensionLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionLatencyHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	// Rollup dimensions bucket owner-less traffic as "unassigned"; team /
	// customer / business unit additionally fan out to every id the row carries.
	// Both force the raw path — the matview reader has neither the unassigned
	// bucket nor the array columns.
	src := s.dimensionReadSourceFor(dimCol, "")
	dimValueExpr := src.IDExpr
	groupCol := dimValueExpr
	if !src.Bucketed {
		dimValueExpr = fmt.Sprintf("COALESCE(%s, '')", dimCol)
		groupCol = dimCol
	}
	if !src.Bucketed && s.db.Dialector.Name() == "postgres" && s.canUseMatViewHistogram(ctx, filters, bucketSizeSeconds) {
		if res, err := s.getDimensionLatencyHistogramFromMatView(ctx, filters, bucketSizeSeconds, dimension); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	dialect := s.db.Dialector.Name()
	baseQuery := src.base(s.scopedLogsDB(ctx))
	baseQuery = s.applyFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)
	baseQuery = applyDimensionCeiling(ctx, baseQuery, src, dimCol)
	baseQuery = baseQuery.Where("latency IS NOT NULL")

	bucketExpr := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp")

	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		DimValue        string  `gorm:"column:dim_value"`
		AvgLatency      float64 `gorm:"column:avg_lat"`
		TotalRequests   int64   `gorm:"column:total_requests"`
	}
	if err := baseQuery.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		COALESCE(AVG(latency), 0) AS avg_lat,
		COUNT(*) AS total_requests
	`, bucketExpr, dimValueExpr)).
		Group(fmt.Sprintf("bucket_timestamp, %s", groupCol)).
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
			TotalRequests: r.TotalRequests,
		}
		dimSet[r.DimValue] = struct{}{}
	}

	dimValues := sortedStringKeys(dimSet)
	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	// If no time range specified, build buckets directly from query results
	if len(allTimestamps) == 0 {
		keys := make([]int64, 0, len(grouped))
		for ts := range grouped {
			keys = append(keys, ts)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		buckets := make([]DimensionLatencyHistogramBucket, 0, len(keys))
		for _, ts := range keys {
			a := grouped[ts]
			buckets = append(buckets, DimensionLatencyHistogramBucket{
				Timestamp:   time.Unix(ts, 0).UTC(),
				ByDimension: a.byDimension,
			})
		}
		return &DimensionLatencyHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
	}

	buckets := make([]DimensionLatencyHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := DimensionLatencyHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]DimensionLatencyStats)}
		if a, ok := grouped[ts]; ok {
			b.ByDimension = a.byDimension
		}
		buckets = append(buckets, b)
	}

	return &DimensionLatencyHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// HasLogs checks if there are any logs in the database.
func (s *RDBLogStore) HasLogs(ctx context.Context) (bool, error) {
	var log Log
	err := s.scopedLogsDB(ctx).Select("id").Limit(1).Take(&log).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FindByID gets a log entry from the database by its ID. When ctx carries a
// QueryScope (for example, Enterprise DAC), ScopedDB applies it so out-of-scope
// IDs return ErrNotFound. Contexts without a QueryScope stay unscoped as before.
func (s *RDBLogStore) FindByID(ctx context.Context, id string) (*Log, error) {
	var log Log
	if err := s.scopedLogsDB(ctx).Where("id = ?", id).First(&log).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.withChildAggregates(ctx, log), nil
}

// withChildAggregates returns a single row found by id with its child rollup
// attached. The list rolls a row's children up into ChildrenCost, and a request
// whose cost was settled onto a child row has none of its own — so without this
// the detail view of a video generation or a batch shows no cost at all while
// the list beside it shows one. No filters here: a single row is addressed by
// id, so the rollup covers every child rather than only those in some window.
func (s *RDBLogStore) withChildAggregates(ctx context.Context, log Log) *Log {
	rows := []Log{log}
	if err := s.attachChildAggregates(ctx, rows, SearchFilters{}); err != nil {
		s.logger.Warn(fmt.Sprintf("logstore: child aggregates unavailable for log %s, returning it without them: %s", log.ID, err))
		return &log
	}
	return &rows[0]
}

// IsLogEntryPresent checks if a log entry is present in the database.
// Here we dont load entire log entry in memory - just check if it exists.
func (s *RDBLogStore) IsLogEntryPresent(ctx context.Context, id string) (bool, error) {
	var log Log
	err := s.db.WithContext(ctx).Select("id").Where("id = ?", id).First(&log).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FindFirst gets a log entry from the database.
func (s *RDBLogStore) FindFirst(ctx context.Context, query any, fields ...string) (*Log, error) {
	var log Log
	if err := s.db.WithContext(ctx).Select(fields).Where(query).First(&log).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &log, nil
}

// Flush deletes old log entries from the database.
func (s *RDBLogStore) Flush(ctx context.Context, since time.Time) error {
	result := s.db.WithContext(ctx).Where("status = ? AND created_at < ?", "processing", since).Delete(&Log{})
	if result.Error != nil {
		return fmt.Errorf("failed to cleanup old processing logs: %w", result.Error)
	}
	return nil
}

// applyLikeFilter adds a case-insensitive substring match on column. Postgres
// gets ILIKE; every other dialect lowers both sides, since SQLite LIKE is only
// case-insensitive for ASCII and ClickHouse LIKE is fully case-sensitive.
// ClickHouse's lower() folds ASCII only, so it gets lowerUTF8 to match the
// Unicode-aware strings.ToLower applied to the needle.
func (s *RDBLogStore) applyLikeFilter(q *gorm.DB, column, search string) *gorm.DB {
	lower := "LOWER"
	switch s.db.Dialector.Name() {
	case "postgres":
		return q.Where(fmt.Sprintf("%s ILIKE ?", column), "%"+search+"%")
	case "clickhouse":
		lower = "lowerUTF8"
	}
	return q.Where(fmt.Sprintf("%s(%s) LIKE ?", lower, column), "%"+strings.ToLower(search)+"%")
}

// GetDistinctModels returns all unique non-empty model values using SELECT DISTINCT.
// Scoped to recent data to avoid full table scans.
func (s *RDBLogStore) GetDistinctModels(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		if res, err := s.getDistinctModelsFromMatView(ctx, limit, query); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var models []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("model IS NOT NULL AND model != '' AND timestamp >= ?", cutoff).
		Distinct("model")
	if query != "" {
		q = s.applyLikeFilter(q, "model", query)
	}
	if err := q.Order("model ASC").Limit(limit).Pluck("model", &models).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct models: %w", err)
	}
	return models, nil
}

// GetDistinctAliases returns all unique non-empty alias values using SELECT DISTINCT.
// Scoped to recent data to avoid full table scans. Matview path is
// DAC-aware (see GetDistinctModels).
// Scoped to recent data to avoid full table scans.
func (s *RDBLogStore) GetDistinctAliases(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		if res, err := s.getDistinctAliasesFromMatView(ctx, limit, query); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var aliases []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("alias IS NOT NULL AND alias != '' AND timestamp >= ?", cutoff).
		Distinct("alias")
	if query != "" {
		q = s.applyLikeFilter(q, "alias", query)
	}
	if err := q.Limit(limit).Pluck("alias", &aliases).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct aliases: %w", err)
	}
	return aliases, nil
}

// allowedKeyPairColumns is a whitelist of column names that can be used in GetDistinctKeyPairs
// to prevent SQL injection from interpolated column names.
var allowedKeyPairColumns = map[string]struct{}{
	"selected_key_id":    {},
	"selected_key_name":  {},
	"virtual_key_id":     {},
	"virtual_key_name":   {},
	"team_id":            {},
	"team_name":          {},
	"customer_id":        {},
	"customer_name":      {},
	"user_id":            {},
	"user_name":          {},
	"business_unit_id":   {},
	"business_unit_name": {},
	"project_id":         {},
	"project_name":       {},

	ModelRouterOrRuleID:   {},
	ModelRouterOrRuleName: {},
}

// GetDistinctKeyPairs returns unique non-empty ID-Name pairs for the given columns using SELECT DISTINCT.
// idCol and nameCol must be valid column names (e.g., "selected_key_id", "selected_key_name").
//
// Matview path is DAC-aware: each per-dimension matview carries every
// visibility column a scope can predicate on (see scopeProjection), so a
// QueryScope on ctx applies on the matview directly. Until matViewsReady
// the raw-table fallback (also ScopedDB-aware) serves requests.
func (s *RDBLogStore) GetDistinctKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error) {
	if s.canUseFilterMatView(ctx) {
		results, served, err := s.getDistinctKeyPairsFromMatView(ctx, idCol, nameCol, limit, query)
		if served && !s.fallBackToRaw(err) {
			return results, err
		}
	}
	if _, ok := allowedKeyPairColumns[idCol]; !ok {
		return nil, fmt.Errorf("invalid id column: %s", idCol)
	}
	if _, ok := allowedKeyPairColumns[nameCol]; !ok {
		return nil, fmt.Errorf("invalid name column: %s", nameCol)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var results []KeyPairResult
	named := fmt.Sprintf("%s IS NOT NULL AND %s != '' AND %s IS NOT NULL AND %s != ''", idCol, idCol, nameCol, nameCol)
	if idCol == ModelRouterOrRuleID {
		named = modelRouterOrRuleNamed
	}
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Select(fmt.Sprintf("DISTINCT %s as id, %s as name", idCol, nameCol)).
		Where(named+" AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, nameCol, query)
	}
	// A filter dropdown is a list of organisation names with no log row shown
	// beside it, so it discloses the org chart directly. The row scope alone
	// does not bound it: one visible row carrying two customers offers both.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, idCol)
	if err := q.Order("name ASC").Limit(limit).Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct key pairs (%s, %s): %w", idCol, nameCol, err)
	}
	return results, nil
}

// GetDistinctRoutingEngines returns all unique routing engine values from the comma-separated column.
// Scoped to recent data to avoid full table scans. Matview path is
// DAC-aware (see GetDistinctModels).
// Scoped to recent data to avoid full table scans.
func (s *RDBLogStore) GetDistinctRoutingEngines(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		if res, err := s.getDistinctRoutingEnginesFromMatView(ctx, limit, query); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var rawValues []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("routing_engines_used IS NOT NULL AND routing_engines_used != '' AND timestamp >= ?", cutoff).
		Distinct("routing_engines_used")
	if query != "" {
		q = s.applyLikeFilter(q, "routing_engines_used", query)
	}
	if err := q.Pluck("routing_engines_used", &rawValues).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct routing engines: %w", err)
	}
	// Each row may contain comma-separated values; deduplicate across all rows
	uniqueEngines := make(map[string]struct{})
	for _, raw := range rawValues {
		for _, engine := range strings.Split(raw, ",") {
			engine = strings.TrimSpace(engine)
			if engine != "" {
				uniqueEngines[engine] = struct{}{}
			}
		}
	}
	engines := make([]string, 0, len(uniqueEngines))
	for engine := range uniqueEngines {
		engines = append(engines, engine)
	}
	sort.Strings(engines)
	if len(engines) > limit {
		engines = engines[:limit]
	}
	return engines, nil
}

// GetDistinctToolCallNames returns the distinct function names recorded in
// tool_call_names, split out of the comma-separated column and deduplicated in
// Go. Matview path is DAC-aware (see GetDistinctModels); falls back to a
// recency-scoped raw-table scan.
func (s *RDBLogStore) GetDistinctToolCallNames(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		if res, err := s.getDistinctToolCallNamesFromMatView(ctx, limit, query); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var rawValues []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("tool_call_names IS NOT NULL AND tool_call_names != '' AND timestamp >= ?", cutoff).
		Distinct("tool_call_names")
	if query != "" {
		q = s.applyLikeFilter(q, "tool_call_names", query)
	}
	if err := q.Pluck("tool_call_names", &rawValues).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct tool call names: %w", err)
	}
	return splitCommaListValues(rawValues, query, limit), nil
}

// splitCommaListValues flattens comma-separated column values into a sorted,
// deduplicated, capped list. The SQL LIKE ran against the whole joined string,
// so each split value is re-checked against query to drop sibling names that
// only matched because they shared a row.
func splitCommaListValues(rawValues []string, query string, limit int) []string {
	needle := strings.ToLower(strings.TrimSpace(query))
	seen := make(map[string]struct{})
	for _, raw := range rawValues {
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(v), needle) {
				continue
			}
			seen[v] = struct{}{}
		}
	}
	values := sortedStringKeys(seen)
	if limit > 0 && len(values) > limit {
		values = values[:limit]
	}
	return values
}

// GetDistinctStopReasons returns all unique non-empty stop_reason values using SELECT DISTINCT.
// Scoped to recent data to avoid full table scans. Matview path is
// DAC-aware (see GetDistinctModels).
// Scoped to recent data to avoid full table scans.
func (s *RDBLogStore) GetDistinctStopReasons(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		if res, err := s.getDistinctStopReasonsFromMatView(ctx, limit, query); !s.fallBackToRaw(err) {
			return res, err
		}
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var stopReasons []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("stop_reason IS NOT NULL AND stop_reason != '' AND timestamp >= ?", cutoff).
		Distinct("stop_reason")
	if query != "" {
		q = s.applyLikeFilter(q, "stop_reason", query)
	}
	if err := q.Order("stop_reason ASC").Limit(limit).Pluck("stop_reason", &stopReasons).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct stop reasons: %w", err)
	}
	return stopReasons, nil
}

// GetDistinctUserAgents returns all unique non-empty user_agent values using SELECT DISTINCT.
// The UI maps each raw User-Agent to a client app. Matview path is DAC-aware
// (see GetDistinctModels); falls back to a recency-scoped raw-table scan.
func (s *RDBLogStore) GetDistinctUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		return s.getDistinctUserAgentsFromMatView(ctx, limit, query)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var userAgents []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("user_agent IS NOT NULL AND user_agent != '' AND timestamp >= ?", cutoff).
		Distinct("user_agent")
	if query != "" {
		q = s.applyLikeFilter(q, "user_agent", query)
	}
	if err := q.Order("user_agent ASC").Limit(limit).Pluck("user_agent", &userAgents).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct user agents: %w", err)
	}
	return userAgents, nil
}

// GetDistinctApps returns all unique non-empty backend-detected app labels.
func (s *RDBLogStore) GetDistinctApps(ctx context.Context, limit int, query string) ([]string, error) {
	if s.canUseFilterMatView(ctx) {
		return s.getDistinctAppsFromMatView(ctx, limit, query)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var apps []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("app IS NOT NULL AND app != '' AND timestamp >= ?", cutoff).
		Distinct("app")
	if query != "" {
		q = s.applyLikeFilter(q, "app", query)
	}
	if err := q.Order("app ASC").Limit(limit).Pluck("app", &apps).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct apps: %w", err)
	}
	return apps, nil
}

// CreateUserAgentMapping persists a custom User-Agent to app mapping.
func (s *RDBLogStore) CreateUserAgentMapping(ctx context.Context, mapping *UserAgentMapping) error {
	if err := s.db.WithContext(ctx).Create(mapping).Error; err != nil {
		return fmt.Errorf("failed to create user agent mapping: %w", err)
	}
	return nil
}

// UpdateUserAgentMapping updates an existing custom User-Agent mapping by ID.
func (s *RDBLogStore) UpdateUserAgentMapping(ctx context.Context, id string, mapping *UserAgentMapping) error {
	result := s.db.WithContext(ctx).Model(&UserAgentMapping{}).Where("id = ?", id).Updates(map[string]interface{}{
		"pattern":    mapping.Pattern,
		"match_type": mapping.MatchType,
		"app":        mapping.App,
		"logo":       mapping.Logo,
		"logo_mime":  mapping.LogoMime,
		"is_active":  mapping.IsActive,
	})
	if result.Error != nil {
		return fmt.Errorf("failed to update user agent mapping: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// DeleteUserAgentMapping removes a custom User-Agent mapping by ID.
func (s *RDBLogStore) DeleteUserAgentMapping(ctx context.Context, id string) error {
	result := s.db.WithContext(ctx).Delete(&UserAgentMapping{}, "id = ?", id)
	if result.Error != nil {
		return fmt.Errorf("failed to delete user agent mapping: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// ListUserAgentMappings returns custom User-Agent mappings ordered by creation time.
func (s *RDBLogStore) ListUserAgentMappings(ctx context.Context, activeOnly bool) ([]UserAgentMapping, error) {
	var mappings []UserAgentMapping
	q := s.db.WithContext(ctx).Model(&UserAgentMapping{})
	if activeOnly {
		q = q.Where("is_active = ?", true)
	}
	if err := q.Order("created_at ASC").Find(&mappings).Error; err != nil {
		return nil, fmt.Errorf("failed to list user agent mappings: %w", err)
	}
	return mappings, nil
}

// isMetadataBoolValue reports whether a metadata filter value is one of the JSON boolean
// literals. Such values match both the JSON boolean and the string a header would carry.
func isMetadataBoolValue(value string) bool {
	return value == "true" || value == "false"
}

// metadataSystemKeys are metadata keys added by the system that should be excluded from filter data.
var metadataSystemKeys = map[string]struct{}{
	"isAsyncRequest":     {},
	MetadataSkipRequests: {},
	MetadataSkipTokens:   {},
}

// isMetadataSystemKey reports whether a metadata key is the system's rather than the caller's, and
// so stays out of the filter data. Every key under schemas.LoadBalancerMetadataPrefix is: it is
// the router's own record of an attempt, not caller metadata.
func isMetadataSystemKey(key string) bool {
	_, isSystem := metadataSystemKeys[key]
	return isSystem || strings.HasPrefix(key, schemas.LoadBalancerMetadataPrefix)
}

const (
	// maxMetadataRows is the maximum number of recent rows to scan for metadata keys.
	maxMetadataRows = 1000
	// maxMetadataValuesPerKey caps the number of distinct values collected per metadata key.
	maxMetadataValuesPerKey = 100
)

// GetDistinctMetadataKeys returns unique metadata keys and their distinct values from recent logs.
// It scans a bounded number of recent rows to avoid memory bloat on large tables.
func (s *RDBLogStore) GetDistinctMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var metadataStrings []string
	// Guard must match the partial-index predicate so the planner uses the GIN index.
	var metadataGuard string
	switch s.db.Dialector.Name() {
	case "postgres":
		metadataGuard = "metadata IS NOT NULL AND metadata IS JSON OBJECT AND metadata != '{}' AND timestamp >= ?"
	case "clickhouse":
		metadataGuard = "metadata IS NOT NULL AND isValidJSON(metadata) AND metadata != '{}' AND timestamp >= ?"
	default:
		metadataGuard = "metadata IS NOT NULL AND json_valid(metadata) AND json_type(metadata) = 'object' AND metadata != '{}' AND timestamp >= ?"
	}
	err := s.scopedLogsDB(ctx).Model(&Log{}).
		Where(metadataGuard, cutoff).
		Order("timestamp DESC").
		Limit(maxMetadataRows).
		Pluck("metadata", &metadataStrings).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get metadata: %w", err)
	}

	// Collect unique key-value pairs with bounded sizes
	keyValues := make(map[string]map[string]struct{})
	for _, raw := range metadataStrings {
		var parsed map[string]interface{}
		if err := sonic.UnmarshalString(raw, &parsed); err != nil {
			continue
		}
		for key, val := range parsed {
			if isMetadataSystemKey(key) {
				continue
			}
			if !isValidMetadataKey(key) {
				continue
			}
			if _, ok := keyValues[key]; !ok {
				keyValues[key] = make(map[string]struct{})
			}
			if len(keyValues[key]) >= maxMetadataValuesPerKey {
				continue
			}
			var strVal string
			switch v := val.(type) {
			case string:
				strVal = v
			case float64:
				strVal = fmt.Sprint(v)
			case bool:
				strVal = fmt.Sprint(v)
			default:
				continue
			}
			if strVal != "" {
				keyValues[key][strVal] = struct{}{}
			}
		}
	}

	// Apply search filter on both key names and values
	if query != "" {
		lowerQ := strings.ToLower(query)
		filtered := make(map[string]map[string]struct{})
		for key, vals := range keyValues {
			if strings.Contains(strings.ToLower(key), lowerQ) {
				filtered[key] = vals
			} else {
				matchedVals := make(map[string]struct{})
				for v := range vals {
					if strings.Contains(strings.ToLower(v), lowerQ) {
						matchedVals[v] = struct{}{}
					}
				}
				if len(matchedVals) > 0 {
					filtered[key] = matchedVals
				}
			}
		}
		keyValues = filtered
	}

	result := make(map[string][]string, len(keyValues))
	keys := make([]string, 0, len(keyValues))
	for key := range keyValues {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	for _, key := range keys {
		vals := keyValues[key]
		values := make([]string, 0, len(vals))
		for v := range vals {
			values = append(values, v)
		}
		sort.Strings(values)
		result[key] = values
	}
	return result, nil
}

// FindAll finds all log entries from the database.
func (s *RDBLogStore) FindAll(ctx context.Context, query any, fields ...string) ([]*Log, error) {
	var logs []*Log
	if err := s.db.WithContext(ctx).Select(fields).Where(query).Limit(defaultMaxQueryLimit).Find(&logs).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return []*Log{}, nil
		}
		return nil, err
	}
	return logs, nil
}

// allowedDistinctLogColumns is an allowlist of column names that can be passed to
// FindAllDistinct. GORM's Distinct() does not parameterize column identifiers,
// so we validate against this set to prevent SQL injection.
var allowedDistinctLogColumns = map[string]struct{}{
	"id": {}, "parent_request_id": {}, "timestamp": {}, "object_type": {},
	"provider": {}, "model": {}, "number_of_retries": {}, "fallback_index": {},
	"selected_key_id": {}, "selected_key_name": {},
	"virtual_key_id": {}, "virtual_key_name": {},
	"routing_engines_used": {}, "routing_rule_id": {}, "routing_rule_name": {}, "model_router_id": {}, "model_router_name": {},
	"status": {}, "stream": {},
}

// FindAllDistinct finds all distinct log entries for the given fields.
// Uses SQL DISTINCT to return only unique combinations, avoiding loading
// all rows when only unique values are needed (e.g., for filter dropdowns).
func (s *RDBLogStore) FindAllDistinct(ctx context.Context, query any, fields ...string) ([]*Log, error) {
	var logs []*Log
	db := s.db.WithContext(ctx).Where(query)
	if len(fields) > 0 {
		for _, f := range fields {
			if _, ok := allowedDistinctLogColumns[f]; !ok {
				return nil, fmt.Errorf("invalid distinct field: %s", f)
			}
		}
		args := make([]interface{}, len(fields))
		for i, f := range fields {
			args[i] = f
		}
		db = db.Distinct(args...)
	}
	if err := db.Limit(defaultMaxQueryLimit).Find(&logs).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return []*Log{}, nil
		}
		return nil, err
	}
	return logs, nil
}

// DeleteLogsBatch deletes up to batchSize logs whose created_at is older than
// cutoff, oldest first, in one statement. The cutoff column is created_at, the
// same retention semantics as before; ordering by it lets each batch walk
// idx_logs_created_at from its low end instead of scanning for matches.
func (s *RDBLogStore) DeleteLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error) {
	return s.deleteExpiredBatch(ctx, "logs", "created_at", cutoff, batchSize)
}

// DeleteMCPToolLogsBatch deletes up to batchSize MCP tool logs whose timestamp
// is older than cutoff, oldest first, in one statement through the timestamp
// index (idx_mcp_logs_timestamp on Postgres). Before this, mcp_tool_logs had
// no time-based retention at all.
//
// ClickHouse is not handled here: the embedded RDB statement shape is not valid
// there, so the call is a no-op until ClickHouseLogStore overrides it with a
// lightweight delete (the same shape as its DeleteLogsBatch).
func (s *RDBLogStore) DeleteMCPToolLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error) {
	if s.db.Dialector.Name() == "clickhouse" {
		return 0, nil
	}
	return s.deleteExpiredBatch(ctx, "mcp_tool_logs", "timestamp", cutoff, batchSize)
}

// deleteExpiredBatch deletes the oldest batchSize rows of table whose column is
// before cutoff. table and column are internal constants, never user input.
//
// Postgres and SQLite delete by primary key from an ordered, limited subquery
// on the indexed column. MySQL rejects LIMIT inside an IN subquery, so it uses
// its single-table DELETE ... ORDER BY ... LIMIT form instead.
func (s *RDBLogStore) deleteExpiredBatch(ctx context.Context, table, column string, cutoff time.Time, batchSize int) (int64, error) {
	return s.deleteExpiredBatchByKey(ctx, table, "id", column, cutoff, batchSize)
}

// deleteExpiredBatchByKey is deleteExpiredBatch for a table whose primary key
// is not named id. key, like table and column, is an internal constant.
func (s *RDBLogStore) deleteExpiredBatchByKey(ctx context.Context, table, key, column string, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		return 0, nil
	}
	var stmt string
	switch s.db.Dialector.Name() {
	case "mysql":
		stmt = fmt.Sprintf("DELETE FROM %s WHERE %s < ? ORDER BY %s LIMIT ?", table, column, column)
	case "postgres":
		return s.deleteExpiredBatchPostgres(ctx, table, key, column, cutoff, batchSize)
	default:
		stmt = fmt.Sprintf("DELETE FROM %s WHERE %s IN (SELECT %s FROM %s WHERE %s < ? ORDER BY %s LIMIT ?)", table, key, key, table, column, column)
	}
	result := s.db.WithContext(ctx).Exec(stmt, cutoff, batchSize)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// retentionAdvisoryLockKeys gives each retention table its own lock, so replicas can drain different tables at once.
// 1000040-1000049 is reserved for retention: enterprise holds 1000031 and 1000032, so keep this block separate.
var retentionAdvisoryLockKeys = map[string]int64{
	"logs":                   1000040,
	"mcp_tool_logs":          1000041,
	"relay_logs":             1000042,
	"warp_topic_assignments": 1000043,
	"warp_topic_unmatched":   1000044,
}

// retentionAdvisoryLockKeyOther covers any retention table missing from retentionAdvisoryLockKeys.
const retentionAdvisoryLockKeyOther int64 = 1000049

// deleteExpiredBatchPostgres deletes one batch under the table's xact advisory lock (PgBouncer-safe), or returns ErrRetentionBusy.
func (s *RDBLogStore) deleteExpiredBatchPostgres(ctx context.Context, table, key, column string, cutoff time.Time, batchSize int) (int64, error) {
	lockKey, ok := retentionAdvisoryLockKeys[table]
	if !ok {
		lockKey = retentionAdvisoryLockKeyOther
	}
	// ARRAY(...) runs the locking subquery once, as an InitPlan. As "key IN (subquery)" the planner picks a nested-loop
	// semi join that rescans it, and SKIP LOCKED then hands each rescan the next unlocked rows: one statement deleted
	// 9999 rows for a LIMIT of 5000, and drainExpired read the oversized count as ClickHouse's whole-range delete and
	// stopped with expired rows left.
	stmt := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY(ARRAY(SELECT %s FROM %s WHERE %s < ? ORDER BY %s LIMIT ? FOR UPDATE SKIP LOCKED))", table, key, key, table, column, column)
	var deleted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acquired bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", lockKey).Row().Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return ErrRetentionBusy
		}
		if err := raiseRetentionStatementTimeout(tx); err != nil {
			return err
		}
		result := tx.Exec(stmt, cutoff, batchSize)
		if result.Error != nil {
			return result.Error
		}
		deleted = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// retentionStatementTimeout is the statement_timeout floor for one retention batch: wide rows carry megabytes of TOAST each.
const retentionStatementTimeout = "10min"

// raiseRetentionStatementTimeout lifts a shorter statement_timeout for the rest of tx and leaves 0 (no limit) or a longer one alone.
func raiseRetentionStatementTimeout(tx *gorm.DB) error {
	return tx.Exec(`SELECT set_config('statement_timeout', ?, true)
		WHERE current_setting('statement_timeout')::interval > interval '0'
		AND current_setting('statement_timeout')::interval < ?::interval`, retentionStatementTimeout, retentionStatementTimeout).Error
}

// matViewCancelAfter is how long PauseMatViews lets a running refresh pass finish before it cancels it.
const matViewCancelAfter = 5 * time.Second

// PauseMatViews stops every replica from starting a materialized-view refresh pass until the returned
// function is called, and cancels a pass that is already running after a few seconds. A cancelled
// REFRESH ... CONCURRENTLY rolls back and the view keeps its previous contents. When the pause did cancel a
// pass, the release starts one refresh in the background, since the next scheduled one may be hours away;
// when it cancelled nothing, release only lifts the pause. It never fails the caller: when the pause cannot
// be taken it logs and returns a function that does nothing. Stores without materialized views pause
// nothing.
func (s *RDBLogStore) PauseMatViews(ctx context.Context) (release func()) {
	var cancelled atomic.Bool
	unpause := PauseMatViewsForMigrations(ctx, s.db, s.logger, MatViewPauseOptions{CancelAfter: matViewCancelAfter, OnCancel: func() { cancelled.Store(true) }})
	return func() {
		unpause()
		if cancelled.Load() {
			s.refreshMatViewsOnce()
		}
	}
}

// matViewRekickGap is how recently a view must have been refreshed, by any replica, for refreshMatViewsOnce
// to leave it alone. A pass that was cancelled did not record its view, so that view is refreshed.
const matViewRekickGap = time.Minute

// refreshMatViewsOnce runs one refresh pass in the background, bounded like a scheduled one.
func (s *RDBLogStore) refreshMatViewsOnce() {
	if s.matViewMaintenanceDisabled {
		return
	}
	s.goMaintenance(func() {
		ctx, cancel := s.maintenanceContext(), context.CancelFunc(func() {})
		if s.matViewRefreshTimeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, s.matViewRefreshTimeout)
		}
		defer cancel()
		if err := refreshMatViewsLimited(ctx, s.db, matViewRekickGap, s.matViewLimits); err != nil && s.logger != nil {
			s.logger.Warn(fmt.Sprintf("logstore: refreshing the materialized views after a pause cancelled a pass failed: %s", err))
		}
	})
}

// RetentionInterval is hourly on Postgres, where the advisory lock makes idle replicas' ticks one cheap probe.
func (s *RDBLogStore) RetentionInterval() time.Duration {
	if s.db.Dialector.Name() == "postgres" {
		return postgresCleanupInterval
	}
	return cleanupInterval
}

// matViewShutdownWait bounds how long Close waits for cancelled matview
// maintenance to wind down (cancel request, advisory unlock, session restore)
// before it closes the pool anyway.
const matViewShutdownWait = 15 * time.Second

// maintenanceContext returns the context matview maintenance runs on: the
// store's own, cancelled by Close, or Background for a store built without one.
func (s *RDBLogStore) maintenanceContext() context.Context {
	if s.maintenanceCtx == nil {
		return context.Background()
	}
	return s.maintenanceCtx
}

// goMaintenance runs fn in a goroutine that Close waits for. It returns false
// without running fn once Close has started, so no maintenance starts on a
// store that is shutting down.
func (s *RDBLogStore) goMaintenance(fn func()) bool {
	s.maintenanceMu.Lock()
	if s.maintenanceClosed {
		s.maintenanceMu.Unlock()
		return false
	}
	s.maintenanceWG.Add(1)
	s.maintenanceMu.Unlock()
	go func() {
		defer s.maintenanceWG.Done()
		fn()
	}()
	return true
}

// stopMaintenance cancels matview maintenance and waits up to
// matViewShutdownWait for it to exit. Cancelling makes the driver send the
// server a cancel request for a running REFRESH, so the statement and its
// advisory lock end with this process rather than running on for hours.
func (s *RDBLogStore) stopMaintenance() {
	s.maintenanceMu.Lock()
	s.maintenanceClosed = true
	if s.maintenanceCancel != nil {
		s.maintenanceCancel()
	}
	s.maintenanceMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.maintenanceWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(matViewShutdownWait):
		if s.logger != nil {
			s.logger.Warn(fmt.Sprintf("logstore: matview maintenance did not stop within %s; closing the pool anyway", matViewShutdownWait))
		}
	}
}

// ReclaimSpace returns pages freed by retention deletes to the OS on SQLite
// databases created with auto_vacuum=incremental, maxPages at a time so
// writers can interleave. It is a no-op on other engines and on SQLite files
// still in the default auto_vacuum=NONE mode (those need a one-off VACUUM).
func (s *RDBLogStore) ReclaimSpace(ctx context.Context, maxPages int) (int64, error) {
	if s.db.Dialector.Name() != "sqlite" || maxPages < 1 {
		return 0, nil
	}
	db := s.db.WithContext(ctx)
	var mode int
	if err := db.Raw("PRAGMA auto_vacuum").Scan(&mode).Error; err != nil {
		return 0, err
	}
	if mode != 2 { // 2 = INCREMENTAL
		return 0, nil
	}
	// With nothing on the freelist incremental_vacuum still wants the write
	// lock, so an empty pass would wait on a writer for the whole busy timeout.
	var free int64
	if err := db.Raw("PRAGMA freelist_count").Scan(&free).Error; err != nil || free == 0 {
		return 0, err
	}
	var released int64
	for ctx.Err() == nil {
		// incremental_vacuum frees one page per row it returns, so the rows
		// must be read to the end (or only the first page is released), and
		// their count, not the freelist, says how many pages this step freed.
		// A step counts only when the statement finished cleanly.
		rows, err := db.Raw(fmt.Sprintf("PRAGMA incremental_vacuum(%d)", maxPages)).Rows()
		if err != nil {
			return released, err
		}
		var step int64
		for rows.Next() {
			step++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return released, err
		}
		if err := rows.Close(); err != nil {
			return released, err
		}
		released += step
		if step < int64(maxPages) { // freelist exhausted
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return released, err
	}
	// In WAL mode the released pages sit in the WAL until a checkpoint copies
	// them back and truncates the main file, which would otherwise wait for the
	// WAL to pass _wal_autocheckpoint. PASSIVE never waits for readers or
	// writers; if one blocks it, the next write's auto-checkpoint finishes.
	if released > 0 {
		if err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error; err != nil {
			return released, err
		}
	}
	return released, nil
}

// Close stops matview maintenance and closes the log store.
func (s *RDBLogStore) Close(ctx context.Context) error {
	s.stopMaintenance()
	sqlDB, err := s.db.WithContext(ctx).DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// DeleteLog deletes a log entry from the database by its ID, and with it
// what Warp's topic tables hold about it, in one transaction.
func (s *RDBLogStore) DeleteLog(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", id).Delete(&Log{}).Error; err != nil {
			return err
		}
		return deleteWarpTopicRowsForLogs(tx, []string{id})
	})
}

// deleteLogsChunkSize bounds one DELETE in DeleteLogs so a large id list of wide rows stays inside statement_timeout.
const deleteLogsChunkSize = 100

// DeleteLogs deletes multiple log entries from the database by their IDs, and
// with them what Warp's topic tables hold about them, in one transaction.
func (s *RDBLogStore) DeleteLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for chunk := range slices.Chunk(ids, deleteLogsChunkSize) {
			if err := tx.Where("id IN ?", chunk).Delete(&Log{}).Error; err != nil {
				return err
			}
		}
		return deleteWarpTopicRowsForLogs(tx, ids)
	})
}

// ============================================================================
// MCP Tool Log Methods
// ============================================================================

// applyMCPFilters applies search filters to a GORM query for MCP tool logs
func (s *RDBLogStore) applyMCPFilters(baseQuery *gorm.DB, filters MCPToolLogSearchFilters) *gorm.DB {
	if len(filters.UserIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("user_id", filters.UserIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	// A call settled under several teams, customers or business units carries them in the JSON-array
	// columns, often with the scalar left empty, so it matches on any of them, as on logs (applyFilters).
	if len(filters.TeamIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "team_id", "team_ids", filters.TeamIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.CustomerIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "customer_id", "customer_ids", filters.CustomerIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.BusinessUnitIDs) > 0 {
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), "business_unit_id", "business_unit_ids", filters.BusinessUnitIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.EntityIDs) > 0 {
		sql, args := entityIDsFilterSQL(s.db.Dialector.Name(), filters.EntityIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.ProjectIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("project_id", filters.ProjectIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.DeviceIDs) > 0 {
		baseQuery = baseQuery.Where("device_id IN ?", filters.DeviceIDs)
	}

	if len(filters.ToolNames) > 0 {
		baseQuery = baseQuery.Where("tool_name IN ?", filters.ToolNames)
	}
	if len(filters.ServerLabels) > 0 {
		baseQuery = baseQuery.Where("server_label IN ?", filters.ServerLabels)
	}
	if len(filters.Status) > 0 {
		baseQuery = baseQuery.Where("status IN ?", filters.Status)
	}
	if len(filters.VirtualKeyIDs) > 0 {
		sql, args := scalarDimensionFilterSQL("virtual_key_id", filters.VirtualKeyIDs)
		baseQuery = baseQuery.Where(sql, args...)
	}
	if len(filters.LLMRequestIDs) > 0 {
		baseQuery = baseQuery.Where("llm_request_id IN ?", filters.LLMRequestIDs)
	}
	if len(filters.AgentNames) > 0 {
		baseQuery = s.applyAgentContextFilter(baseQuery, filters.AgentNames, filters.StartTime, filters.EndTime)
	}
	if filters.SessionID != "" {
		baseQuery = baseQuery.Where("session_id = ?", filters.SessionID)
	}
	if filters.AgentCorrelationID != "" {
		baseQuery = baseQuery.Where("agent_correlation_id = ?", filters.AgentCorrelationID)
	}
	if filters.RoundTripID != "" {
		baseQuery = baseQuery.Where("round_trip_id = ?", filters.RoundTripID)
	}
	if len(filters.UserAgents) > 0 {
		baseQuery = baseQuery.Where("user_agent IN ?", filters.UserAgents)
	}
	if len(filters.Apps) > 0 {
		baseQuery = baseQuery.Where("app IN ?", filters.Apps)
	}
	if filters.StartTime != nil {
		baseQuery = baseQuery.Where("timestamp >= ?", *filters.StartTime)
	}
	if filters.EndTime != nil {
		baseQuery = baseQuery.Where("timestamp <= ?", *filters.EndTime)
	}
	if filters.MinLatency != nil {
		baseQuery = baseQuery.Where("latency >= ?", *filters.MinLatency)
	}
	if filters.MaxLatency != nil {
		baseQuery = baseQuery.Where("latency <= ?", *filters.MaxLatency)
	}
	if filters.ContentSearch != "" {
		// Search in both arguments and result fields
		dialect := s.db.Dialector.Name()
		if dialect == "postgres" {
			// Must match idx_mcp_logs_arguments_fts / idx_mcp_logs_result_fts expressions
			// exactly (incl. the left() cap) so the planner uses the GIN expression indexes.
			baseQuery = baseQuery.Where(
				fmt.Sprintf("(to_tsvector('simple', left(arguments, %d)) @@ plainto_tsquery('simple', ?) OR to_tsvector('simple', left(result, %d)) @@ plainto_tsquery('simple', ?))", ftsInputCharLimit, ftsInputCharLimit),
				filters.ContentSearch, filters.ContentSearch,
			)
		} else {
			search := "%" + filters.ContentSearch + "%"
			baseQuery = baseQuery.Where("(arguments LIKE ? OR result LIKE ?)", search, search)
		}
	}
	return baseQuery
}

// BatchCreateAgentLogsIfNotExists inserts A2A records idempotently and returns the inserted IDs.
func (s *RDBLogStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*AgentLog) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	inserted := make([]string, 0, len(entries))
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			result := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).Create(entry)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				inserted = append(inserted, entry.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// ReconcileAgentCorrelation fills missing correlation values from persisted A2A
// rows. Request-scoped facts are applied first, then context IDs are propagated
// across rows for the same task. Both updates are fill-only.
func (s *RDBLogStore) ReconcileAgentCorrelation(ctx context.Context, entries []*AgentLog) error {
	type correlationKey struct {
		agent string
		id    string
	}
	requestKeys := make(map[correlationKey]struct{})
	taskKeys := make(map[correlationKey]struct{})
	for _, entry := range entries {
		if entry == nil || entry.AgentName == "" {
			continue
		}
		if entry.RequestID != "" {
			requestKeys[correlationKey{agent: entry.AgentName, id: entry.RequestID}] = struct{}{}
		}
		if entry.TaskID != nil && *entry.TaskID != "" {
			taskKeys[correlationKey{agent: entry.AgentName, id: *entry.TaskID}] = struct{}{}
		}
	}

	db := s.db.WithContext(ctx)
	for key := range requestKeys {
		for _, column := range []string{"task_id", "context_id"} {
			query := fmt.Sprintf(`UPDATE agent_logs AS target
SET %s = (
	SELECT source.%s FROM agent_logs AS source
	WHERE source.agent_name = target.agent_name
		AND source.request_id = target.request_id
		AND source.%s IS NOT NULL AND source.%s <> ''
	ORDER BY source.timestamp, source.id
	LIMIT 1
)
WHERE target.agent_name = ? AND target.request_id = ?
	AND (target.%s IS NULL OR target.%s = '')
	AND EXISTS (
		SELECT 1 FROM agent_logs AS source
		WHERE source.agent_name = target.agent_name
			AND source.request_id = target.request_id
			AND source.%s IS NOT NULL AND source.%s <> ''
	)`, column, column, column, column, column, column, column, column)
			if err := db.Exec(query, key.agent, key.id).Error; err != nil {
				return err
			}
		}

		var taskIDs []string
		if err := db.Model(&AgentLog{}).
			Where("agent_name = ? AND request_id = ? AND task_id IS NOT NULL AND task_id <> ''", key.agent, key.id).
			Distinct().Pluck("task_id", &taskIDs).Error; err != nil {
			return err
		}
		for _, taskID := range taskIDs {
			taskKeys[correlationKey{agent: key.agent, id: taskID}] = struct{}{}
		}
	}

	for key := range taskKeys {
		query := `UPDATE agent_logs AS target
SET context_id = (
	SELECT source.context_id FROM agent_logs AS source
	WHERE source.agent_name = target.agent_name
		AND source.task_id = target.task_id
		AND source.context_id IS NOT NULL AND source.context_id <> ''
	ORDER BY source.timestamp, source.id
	LIMIT 1
)
WHERE target.agent_name = ? AND target.task_id = ?
	AND (target.context_id IS NULL OR target.context_id = '')
	AND EXISTS (
		SELECT 1 FROM agent_logs AS source
		WHERE source.agent_name = target.agent_name
			AND source.task_id = target.task_id
			AND source.context_id IS NOT NULL AND source.context_id <> ''
	)`
		if err := db.Exec(query, key.agent, key.id).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *RDBLogStore) FindAgentLog(ctx context.Context, id string) (*AgentLog, error) {
	var entry AgentLog
	if err := s.ScopedDB(ctx).Where("id = ?", id).First(&entry).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &entry, nil
}

func (s *RDBLogStore) ListAgentLogHistory(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogHistoryResult, error) {
	if pagination.Limit <= 0 || pagination.Limit > AgentLogHistoryMaxLimit {
		return nil, fmt.Errorf("logstore: Agent history limit must be between 1 and %d", AgentLogHistoryMaxLimit)
	}
	if pagination.Offset < 0 {
		return nil, fmt.Errorf("logstore: Agent history offset must be non-negative")
	}

	if filter.SessionGroupingActive() {
		filter.RecordKind = []string{"request"}
	}
	query := s.applyAgentHistoryFilters(s.ScopedDB(ctx).Model(&AgentLog{}), filter)
	if filter.SessionGroupingActive() {
		query = s.applyAgentSessionRootFilter(query, filter)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, err
	}
	pagination.TotalCount = total
	rows := []AgentLogSummary{}
	// Only timestamp and latency are sortable; id breaks ties so paging is stable.
	direction := "DESC"
	if pagination.Order == "asc" {
		direction = "ASC"
	}
	orderClause := "timestamp " + direction + ", id " + direction
	if pagination.SortBy == "latency" {
		orderClause = "latency " + direction + " NULLS LAST, id " + direction
	}
	inputPreview := fmt.Sprintf("substr(request_body, 1, %d) AS input", maxA2APayloadPreviewRunes)
	if err := query.Select("id", "timestamp", "record_kind", "operation", "status", "agent_name", "user_id", "user_name", "virtual_key_id", "virtual_key_name", "team_id", "team_name", "team_ids", "team_names", "customer_id", "customer_name", "customer_ids", "customer_names", "business_unit_id", "business_unit_name", "business_unit_ids", "business_unit_names", "entity_ids", "project_id", "project_name", "budget_ids", "rate_limit_ids", "request_id", "trace_id", "task_id", "context_id", "message_id", "request_message_id", "response_message_id", "artifact_id", "push_config_id", "caller_correlation_id", "delivery_id", "attempt_id", "event_sequence", "event_type", "task_state", "downstream_transport", "upstream_transport", "latency", "upstream_latency", "overhead_latency", "overhead_breakdown", "content_type", inputPreview).Order(orderClause).Offset(pagination.Offset).Limit(pagination.Limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		deserializeAgentSummaryGovernance(&rows[i])
	}
	if filter.SessionGroupingActive() {
		if err := s.attachAgentSessionCounts(ctx, rows, filter); err != nil {
			return nil, err
		}
	}
	return &AgentLogHistoryResult{Logs: rows, Pagination: pagination}, nil
}

// applyAgentSessionRootFilter keeps the earliest matching row per context before
// pagination. The peer population has the same filters and access scope as the
// outer query. Missing context IDs remain independent rows.
func (s *RDBLogStore) applyAgentSessionRootFilter(query *gorm.DB, filter AgentLogHistoryFilter) *gorm.DB {
	peers := s.applyAgentHistoryFilters(s.ScopedDB(query.Statement.Context).Model(&AgentLog{}), filter).
		Where("context_id IS NOT NULL AND context_id <> ''")
	var roots *gorm.DB
	if s.db.Dialector.Name() == "clickhouse" {
		roots = peers.Select("argMin(id, (timestamp, id)) AS id").Group("context_id")
	} else {
		ranked := peers.Select("id, ROW_NUMBER() OVER (PARTITION BY context_id ORDER BY timestamp ASC, id ASC) AS session_rank")
		roots = s.db.Table("(?) AS agent_session_roots", ranked).Select("id").Where("session_rank = 1")
	}
	return query.Where("(context_id IS NULL OR context_id = '' OR id IN (?))", roots)
}

// attachAgentSessionCounts attaches the number of other matching operations to
// each listed context root, without loading payloads or counting stream events.
func (s *RDBLogStore) attachAgentSessionCounts(ctx context.Context, rows []AgentLogSummary, filter AgentLogHistoryFilter) error {
	contextIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ContextID != nil && *row.ContextID != "" {
			contextIDs = append(contextIDs, *row.ContextID)
		}
	}
	if len(contextIDs) == 0 {
		return nil
	}
	var counts []struct {
		ContextID string
		Count     int64
	}
	query := s.applyAgentHistoryFilters(s.ScopedDB(ctx).Model(&AgentLog{}), filter)
	if err := query.Where("context_id IN ?", contextIDs).Select("context_id, COUNT(*) AS count").Group("context_id").Scan(&counts).Error; err != nil {
		return err
	}
	byContext := make(map[string]int64, len(counts))
	for _, count := range counts {
		byContext[count.ContextID] = count.Count - 1
	}
	for i := range rows {
		if rows[i].ContextID != nil {
			rows[i].SessionChildCount = byContext[*rows[i].ContextID]
		}
	}
	return nil
}

// ListAgentLogOperations returns a bounded page of request rows with correlated events.
func (s *RDBLogStore) ListAgentLogOperations(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogOperationResult, error) {
	filter.RecordKind = []string{"request"}
	history, err := s.ListAgentLogHistory(ctx, filter, pagination)
	if err != nil {
		return nil, err
	}
	if len(history.Logs) == 0 {
		return &AgentLogOperationResult{Logs: []AgentLogOperation{}, Pagination: history.Pagination}, nil
	}

	requestIDs := make([]string, 0, len(history.Logs))
	for _, row := range history.Logs {
		requestIDs = append(requestIDs, row.RequestID)
	}
	var rows []AgentLog
	if err := s.ScopedDB(ctx).
		Where("request_id IN ?", requestIDs).
		Order("timestamp ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return buildAgentLogOperations(history.Logs, rows, history.Pagination), nil
}

// FindAgentLogOperation returns the request operation containing the identified row.
func (s *RDBLogStore) FindAgentLogOperation(ctx context.Context, id string) (*AgentLogOperation, error) {
	entry, err := s.FindAgentLog(ctx, id)
	if err != nil {
		return nil, err
	}
	var rows []AgentLog
	if err := s.ScopedDB(ctx).
		Where("request_id = ?", entry.RequestID).
		Order("timestamp ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].RecordKind == "request" {
			operation := newAgentLogOperation(&rows[i], rows)
			return &operation, nil
		}
	}
	return nil, ErrNotFound
}

// buildAgentLogOperations preserves page order while grouping scoped event rows under requests.
func buildAgentLogOperations(summaries []AgentLogSummary, rows []AgentLog, pagination PaginationOptions) *AgentLogOperationResult {
	rowsByRequestID := make(map[string][]AgentLog, len(summaries))
	requestsByID := make(map[string]*AgentLog, len(summaries))
	for i := range rows {
		row := &rows[i]
		rowsByRequestID[row.RequestID] = append(rowsByRequestID[row.RequestID], *row)
		if row.RecordKind == "request" {
			requestsByID[row.ID] = row
		}
	}
	operations := make([]AgentLogOperation, 0, len(summaries))
	for _, summary := range summaries {
		request := requestsByID[summary.ID]
		if request == nil {
			continue
		}
		operation := newAgentLogOperation(request, rowsByRequestID[summary.RequestID])
		operation.SessionChildCount = summary.SessionChildCount
		operations = append(operations, operation)
	}
	return &AgentLogOperationResult{Logs: operations, Pagination: pagination}
}

// newAgentLogOperation converts one request and its event rows to the public contract.
func newAgentLogOperation(request *AgentLog, rows []AgentLog) AgentLogOperation {
	operation := AgentLogOperation{AgentLogDetail: NewAgentLogDetail(request), Events: []AgentLogDetail{}}
	for i := range rows {
		if rows[i].RecordKind == "event" {
			operation.Events = append(operation.Events, NewAgentLogDetail(&rows[i]))
		}
	}
	return operation
}

func deserializeAgentSummaryGovernance(row *AgentLogSummary) {
	entry := &AgentLog{
		TeamIDs: row.TeamIDsStored, TeamNames: row.TeamNamesStored,
		CustomerIDs: row.CustomerIDsStored, CustomerNames: row.CustomerNamesStored,
		BusinessUnitIDs: row.BusinessUnitIDsStored, BusinessUnitNames: row.BusinessUnitNamesStored,
		EntityIDs: row.EntityIDsStored,
		BudgetIDs: row.BudgetIDsStored, RateLimitIDs: row.RateLimitIDsStored,
	}
	if row.OverheadBreakdownStored != nil {
		entry.OverheadBreakdown = *row.OverheadBreakdownStored
	}
	_ = entry.DeserializeFields()
	row.TeamIDs, row.TeamNames = entry.TeamIDsParsed, entry.TeamNamesParsed
	row.CustomerIDs, row.CustomerNames = entry.CustomerIDsParsed, entry.CustomerNamesParsed
	row.BusinessUnitIDs, row.BusinessUnitNames = entry.BusinessUnitIDsParsed, entry.BusinessUnitNamesParsed
	row.EntityIDs = entry.EntityIDsParsed
	row.BudgetIDs, row.RateLimitIDs = entry.BudgetIDsParsed, entry.RateLimitIDsParsed
	row.OverheadBreakdown = entry.OverheadBreakdownParsed
}

// agentSearchColumns are the DB-resident metadata columns the free-text A2A
// search matches. Protocol bodies are excluded on purpose: the hybrid store
// offloads them to object storage, where SQL cannot reach them.
var agentSearchColumns = []string{"id", "agent_name", "operation", "task_id", "context_id", "request_id", "trace_id", "message_id", "request_message_id", "response_message_id", "artifact_id", "error_details"}

func (s *RDBLogStore) agentSearchPredicate(search string) (string, []any) {
	operand, needle := "LOWER(%s) LIKE ?", "%"+strings.ToLower(search)+"%"
	switch s.db.Dialector.Name() {
	case "postgres":
		operand, needle = "%s ILIKE ?", "%"+search+"%"
	case "clickhouse":
		operand = "lowerUTF8(%s) LIKE ?"
	}
	clauses := make([]string, 0, len(agentSearchColumns))
	args := make([]any, 0, len(agentSearchColumns))
	for _, column := range agentSearchColumns {
		clauses = append(clauses, fmt.Sprintf(operand, column))
		args = append(args, needle)
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args
}

// applyAgentHistoryFilters applies every A2A history filter to a query. Shared by
// the list, stats and histogram queries so each of them narrows identically.
func (s *RDBLogStore) applyAgentHistoryFilters(query *gorm.DB, filter AgentLogHistoryFilter) *gorm.DB {
	var windowedRequestIDs *gorm.DB
	if slices.Contains(filter.RecordKind, "request") && (filter.StartTime != nil || filter.EndTime != nil) {
		windowedRequestIDs = s.ScopedDB(query.Statement.Context).
			Model(&AgentLog{}).
			Select("request_id").
			Where("record_kind IN ?", filter.RecordKind)
		if filter.StartTime != nil {
			windowedRequestIDs = windowedRequestIDs.Where("timestamp >= ?", *filter.StartTime)
		}
		if filter.EndTime != nil {
			windowedRequestIDs = windowedRequestIDs.Where("timestamp <= ?", *filter.EndTime)
		}
	}
	for column, value := range map[string]string{
		"request_id": filter.RequestID, "trace_id": filter.TraceID,
		"task_id": filter.TaskID, "context_id": filter.ContextID, "push_config_id": filter.PushConfigID,
		"delivery_id": filter.DeliveryID, "attempt_id": filter.AttemptID,
		"caller_correlation_id": filter.CallerCorrelationID,
	} {
		if value != "" {
			query = query.Where(column+" = ?", value)
		}
	}
	// Multi-value filters match any of their values; an empty slice is no filter.
	for column, values := range map[string][]string{
		"agent_name": filter.AgentName, "operation": filter.Operation,
		"user_id": filter.UserID, "virtual_key_id": filter.VirtualKeyID, "project_id": filter.ProjectID,
		"event_type": filter.EventType, "status": filter.Status, "record_kind": filter.RecordKind,
	} {
		if column == "event_type" && slices.Contains(filter.RecordKind, "request") {
			// Request rows carry no event type. Match it on correlated child events
			// and return their parent operation, within the same DAC scope.
			if len(values) > 0 {
				matchingEvents := s.ScopedDB(query.Statement.Context).
					Model(&AgentLog{}).
					Select("request_id").
					Where("record_kind = ? AND event_type IN ?", "event", values)
				if windowedRequestIDs != nil {
					matchingEvents = matchingEvents.Where("request_id IN (?)", windowedRequestIDs)
				}
				if slices.Contains(filter.RecordKind, "event") {
					// Event rows must match the type themselves; other rows inherit the
					// match from their operation's child events.
					query = query.Where("((record_kind <> ? AND request_id IN (?)) OR (record_kind = ? AND event_type IN ?))", "event", matchingEvents, "event", values)
				} else {
					query = query.Where("request_id IN (?)", matchingEvents)
				}
			}
			continue
		}
		if len(values) > 0 {
			query = query.Where(column+" IN ?", values)
		}
	}
	if len(filter.TaskState) > 0 {
		if slices.Contains(filter.RecordKind, "request") {
			// The operation list contains request rows, while task state changes live
			// on correlated event rows. Rank only state-bearing events so artifact or
			// message events after a status update do not hide the latest task state.
			stateEvents := s.ScopedDB(query.Statement.Context).
				Model(&AgentLog{}).
				Select("request_id, task_state, ROW_NUMBER() OVER (PARTITION BY request_id ORDER BY event_sequence DESC, timestamp DESC, id DESC) AS state_rank").
				Where("record_kind = ? AND task_state IS NOT NULL", "event")
			if windowedRequestIDs != nil {
				stateEvents = stateEvents.Where("request_id IN (?)", windowedRequestIDs)
			}
			matchingRequestIDs := s.db.Table("(?) AS latest_task_states", stateEvents).
				Select("request_id").
				Where("state_rank = 1 AND task_state IN ?", filter.TaskState)
			query = query.Where("request_id IN (?)", matchingRequestIDs)
		} else {
			query = query.Where("task_state IN ?", filter.TaskState)
		}
	}
	for _, dimension := range []struct {
		scalar string
		array  string
		values []string
	}{
		{scalar: "team_id", array: "team_ids", values: filter.TeamID},
		{scalar: "customer_id", array: "customer_ids", values: filter.CustomerID},
		{scalar: "business_unit_id", array: "business_unit_ids", values: filter.BusinessUnitID},
	} {
		if len(dimension.values) == 0 {
			continue
		}
		sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), dimension.scalar, dimension.array, dimension.values)
		query = query.Where(sql, args...)
	}
	if len(filter.EntityIDs) > 0 {
		sql, args := entityIDsFilterSQL(s.db.Dialector.Name(), filter.EntityIDs)
		query = query.Where(sql, args...)
	}
	if filter.StartTime != nil {
		query = query.Where("timestamp >= ?", *filter.StartTime)
	}
	if filter.EndTime != nil {
		query = query.Where("timestamp <= ?", *filter.EndTime)
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		predicate, args := s.agentSearchPredicate(search)
		if slices.Contains(filter.RecordKind, "request") {
			// Search child events too, but return their parent operation. Applying
			// ScopedDB to the subquery preserves the same DAC boundary as the list.
			matchingRequestIDs := s.ScopedDB(query.Statement.Context).
				Model(&AgentLog{}).
				Select("request_id").
				Where(predicate, args...)
			if windowedRequestIDs != nil {
				matchingRequestIDs = matchingRequestIDs.Where("request_id IN (?)", windowedRequestIDs)
			}
			query = query.Where(predicate+" OR request_id IN (?)", append(args, matchingRequestIDs)...)
		} else {
			query = query.Where(predicate, args...)
		}
	}
	return query
}

func (s *RDBLogStore) GetAgentFilterData(ctx context.Context, dimensions []string, limit int, search string) (*AgentFilterData, error) {
	result := &AgentFilterData{}
	wanted := make(map[string]struct{}, len(dimensions))
	for _, dimension := range dimensions {
		wanted[dimension] = struct{}{}
	}
	if len(wanted) == 0 {
		for _, dimension := range []string{"users", "virtual_keys", "teams", "customers", "business_units", "projects"} {
			wanted[dimension] = struct{}{}
		}
	}
	query := strings.ToLower(strings.TrimSpace(search))
	load := func(idColumn, nameColumn string) ([]AgentFilterKeyPair, error) {
		rows := []AgentFilterKeyPair{}
		queryID, queryName := idColumn, nameColumn
		q := s.ScopedDB(ctx).Model(&AgentLog{})
		var src dimensionReadSource
		if from, ok := agentDimensionFanoutFrom(s.db.Dialector.Name(), idColumn); ok {
			q = s.ScopedDB(ctx).Table("?", gorm.Expr(from))
			q.Statement.Table = "logs"
			queryID, queryName = "dim_id", "dim_name"
			src.FannedOut = true
			q = q.Where("record_kind = ?", "request")
		}
		q = q.Select("DISTINCT " + queryID + " AS id, " + queryName + " AS name").
			Where(queryID + " IS NOT NULL AND " + queryID + " != '' AND " + queryName + " IS NOT NULL AND " + queryName + " != ''")
		// Same bound as the LLM log dropdowns: a row the caller may read can still
		// carry an organisation it may not be shown the name of.
		q = applyDimensionCeiling(ctx, q, src, idColumn)
		if query != "" {
			if s.db.Dialector.Name() == "postgres" {
				q = q.Where(queryName+" ILIKE ?", "%"+search+"%")
			} else if s.db.Dialector.Name() == "clickhouse" {
				q = q.Where("lowerUTF8("+queryName+") LIKE ?", "%"+query+"%")
			} else {
				q = q.Where("LOWER("+queryName+") LIKE ?", "%"+query+"%")
			}
		}
		if err := q.Order("name ASC").Limit(limit).Scan(&rows).Error; err != nil {
			return nil, err
		}
		return rows, nil
	}
	for dimension, columns := range map[string][2]string{
		"users": {"user_id", "user_name"}, "virtual_keys": {"virtual_key_id", "virtual_key_name"},
		"teams": {"team_id", "team_name"}, "customers": {"customer_id", "customer_name"},
		"business_units": {"business_unit_id", "business_unit_name"}, "projects": {"project_id", "project_name"},
	} {
		if _, ok := wanted[dimension]; !ok {
			continue
		}
		pairs, err := load(columns[0], columns[1])
		if err != nil {
			return nil, fmt.Errorf("failed to get Agent %s filter data: %w", dimension, err)
		}
		switch dimension {
		case "users":
			result.Users = pairs
		case "virtual_keys":
			result.VirtualKeys = pairs
		case "teams":
			result.Teams = pairs
		case "customers":
			result.Customers = pairs
		case "business_units":
			result.BusinessUnits = pairs
		case "projects":
			result.Projects = pairs
		}
	}
	return result, nil
}

// GetAgentLogStats aggregates the A2A history rows matching filter. Success rate
// is measured over terminal entries only, so in-flight rows do not depress it.
func (s *RDBLogStore) GetAgentLogStats(ctx context.Context, filter AgentLogHistoryFilter) (*AgentLogStats, error) {
	query := s.applyAgentHistoryFilters(s.ScopedDB(ctx).Model(&AgentLog{}), filter)

	var row struct {
		TotalEntries   int64   `gorm:"column:total_entries"`
		SuccessCount   int64   `gorm:"column:success_count"`
		ErrorCount     int64   `gorm:"column:error_count"`
		AverageLatency float64 `gorm:"column:average_latency"`
	}
	if err := query.Select(`
			COUNT(*) as total_entries,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success_count,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count,
			COALESCE(AVG(latency), 0) as average_latency
		`).Scan(&row).Error; err != nil {
		return nil, fmt.Errorf("failed to get Agent history stats: %w", err)
	}

	stats := &AgentLogStats{
		TotalEntries:   row.TotalEntries,
		SuccessCount:   row.SuccessCount,
		ErrorCount:     row.ErrorCount,
		AverageLatency: row.AverageLatency,
	}
	if terminal := row.SuccessCount + row.ErrorCount; terminal > 0 {
		stats.SuccessRate = float64(row.SuccessCount) / float64(terminal) * 100
	}
	return stats, nil
}

// GetAgentTopAgents ranks Agents by operation count for the given filter. Only
// request rows are counted, so an operation's stream events do not inflate its
// Agent's total. The request-row restriction is part of the filter, like the
// operation list, so task-state and search filters that match child events
// still select their parent operation.
func (s *RDBLogStore) GetAgentTopAgents(ctx context.Context, filter AgentLogHistoryFilter, limit int) (*AgentTopAgentsResult, error) {
	if limit <= 0 {
		limit = 10
	}
	filter.RecordKind = []string{"request"}
	query := s.applyAgentHistoryFilters(s.ScopedDB(ctx).Model(&AgentLog{}), filter)

	var results []struct {
		AgentName      string  `gorm:"column:agent_name"`
		Count          int64   `gorm:"column:count"`
		ErrorCount     int64   `gorm:"column:error_count"`
		AverageLatency float64 `gorm:"column:average_latency"`
	}
	if err := query.
		Select("agent_name, COUNT(*) as count, SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count, COALESCE(AVG(latency), 0) as average_latency").
		Group("agent_name").
		Order("count DESC, agent_name ASC").
		Limit(limit).
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get Agent top agents: %w", err)
	}

	agents := make([]AgentTopAgentResult, len(results))
	for i, r := range results {
		agents[i] = AgentTopAgentResult{AgentName: r.AgentName, Count: r.Count, ErrorCount: r.ErrorCount, AverageLatency: r.AverageLatency}
	}
	return &AgentTopAgentsResult{Agents: agents}, nil
}

// GetAgentHistogram returns time-bucketed A2A volume for the given filter, split
// into success and error so the chart can stack them.
func (s *RDBLogStore) GetAgentHistogram(ctx context.Context, filter AgentLogHistoryFilter, bucketSizeSeconds int64) (*AgentHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	query := s.applyAgentHistoryFilters(s.ScopedDB(ctx).Model(&AgentLog{}), filter)

	var results []struct {
		BucketTimestamp int64 `gorm:"column:bucket_timestamp"`
		Count           int64 `gorm:"column:count"`
		Success         int64 `gorm:"column:success"`
		Error           int64 `gorm:"column:error"`
	}
	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COUNT(*) as count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error
		`, newBucketGrid(ctx, filter.StartTime, filter.EndTime, bucketSizeSeconds).expr(s.db.Dialector.Name(), "timestamp"))
	if err := query.Select(selectClause).Group("bucket_timestamp").Order("bucket_timestamp ASC").Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get Agent histogram: %w", err)
	}

	byTimestamp := make(map[int64]AgentHistogramBucket, len(results))
	for _, r := range results {
		byTimestamp[r.BucketTimestamp] = AgentHistogramBucket{
			Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
			Count:     r.Count,
			Success:   r.Success,
			Error:     r.Error,
		}
	}

	// Without a time range (an identifier-only timeline search) there is no
	// window to fill, so the populated buckets are returned as they are.
	allTimestamps := newBucketGrid(ctx, filter.StartTime, filter.EndTime, bucketSizeSeconds).timestamps(filter.StartTime, filter.EndTime)
	if len(allTimestamps) == 0 {
		buckets := make([]AgentHistogramBucket, 0, len(results))
		for _, r := range results {
			buckets = append(buckets, byTimestamp[r.BucketTimestamp])
		}
		return &AgentHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}

	buckets := make([]AgentHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if bucket, ok := byTimestamp[ts]; ok {
			buckets[i] = bucket
			continue
		}
		buckets[i] = AgentHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
	}
	return &AgentHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

func (s *RDBLogStore) UpdateAgentLog(ctx context.Context, id string, entry any) error {
	var updates any
	switch value := entry.(type) {
	case map[string]interface{}:
		updates = value
	default:
		return fmt.Errorf("logstore: unsupported UpdateAgentLog entry type %T", entry)
	}
	result := s.db.WithContext(ctx).Model(&AgentLog{}).Where("id = ?", id).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *RDBLogStore) FlushAgentLogs(ctx context.Context, since time.Time) error {
	if err := s.db.WithContext(ctx).Where("status = ? AND created_at < ?", "processing", since).Delete(&AgentLog{}).Error; err != nil {
		return fmt.Errorf("failed to cleanup old processing A2A logs: %w", err)
	}
	return nil
}

func (s *RDBLogStore) FindAgentLogsForDeletion(ctx context.Context, ids []string) ([]*AgentLog, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var requestIDs []string
	if err := s.ScopedDB(ctx).Model(&AgentLog{}).Distinct().Where("id IN ?", ids).Pluck("request_id", &requestIDs).Error; err != nil {
		return nil, err
	}
	query := s.ScopedDB(ctx).Where("id IN ?", ids)
	if len(requestIDs) > 0 {
		query = s.ScopedDB(ctx).Where("id IN ? OR request_id IN ?", ids, requestIDs)
	}
	var entries []*AgentLog
	if err := query.Find(&entries).Error; err != nil {
		return nil, err
	}
	return entries, nil
}

// DeleteAgentLogs deletes the identified A2A log rows together with every row
// sharing their request IDs, so a deleted operation's correlated stream events
// do not survive as orphans invisible to the request-only main list.
func (s *RDBLogStore) DeleteAgentLogs(ctx context.Context, ids []string) error {
	entries, err := s.FindAgentLogsForDeletion(ctx, ids)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	entryIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		entryIDs = append(entryIDs, entry.ID)
	}
	return s.db.WithContext(ctx).Where("id IN ?", entryIDs).Delete(&AgentLog{}).Error
}

// CreateMCPToolLog inserts a new MCP tool log entry into the database.
func (s *RDBLogStore) CreateMCPToolLog(ctx context.Context, entry *MCPToolLog) error {
	db := s.db.WithContext(ctx)
	return db.Create(entry).Error
}

// BatchCreateMCPToolLogsIfNotExists inserts multiple MCP tool log entries in a single transaction.
// Uses ON CONFLICT DO NOTHING for idempotency. Entries are written in chunks sized by
// insertBatchSize so no single INSERT exceeds the parameter limit.
func (s *RDBLogStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*MCPToolLog) error {
	if len(entries) == 0 {
		return nil
	}
	batchSize, _ := insertBatchSize(s.db, &MCPToolLog{})
	db := s.db.WithContext(ctx)
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).CreateInBatches(&entries, batchSize).Error
}

// FindMCPToolLog retrieves a single MCP tool log entry by its ID. When ctx
// carries a QueryScope, ScopedDB applies it so out-of-scope IDs return
// ErrNotFound. Contexts without a QueryScope stay unscoped as before.
func (s *RDBLogStore) FindMCPToolLog(ctx context.Context, id string) (*MCPToolLog, error) {
	var log MCPToolLog
	if err := s.ScopedDB(ctx).Where("id = ?", id).First(&log).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &log, nil
}

// UpdateMCPToolLog updates an MCP tool log entry in the database.
func (s *RDBLogStore) UpdateMCPToolLog(ctx context.Context, id string, entry any) error {
	serializedEntry, err := serializeMCPToolLogUpdateEntry(entry)
	if err != nil {
		return err
	}

	tx := s.db.WithContext(ctx).Model(&MCPToolLog{}).Where("id = ?", id).Updates(serializedEntry)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// serializeMCPToolLogUpdateEntry serializes parsed MCP tool log fields before
// passing the update payload to GORM. Non-MCPToolLog payloads are returned unchanged.
func serializeMCPToolLogUpdateEntry(entry any) (any, error) {
	switch v := entry.(type) {
	case *MCPToolLog:
		if err := v.SerializeFields(); err != nil {
			return nil, err
		}
		return v, nil
	case MCPToolLog:
		copyEntry := v
		if err := copyEntry.SerializeFields(); err != nil {
			return nil, err
		}
		return copyEntry, nil
	default:
		return entry, nil
	}
}

// SearchMCPToolLogs searches for MCP tool logs in the database.
func (s *RDBLogStore) SearchMCPToolLogs(ctx context.Context, filters MCPToolLogSearchFilters, pagination PaginationOptions) (*MCPToolLogSearchResult, error) {
	var err error
	baseQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})

	// Apply filters
	baseQuery = s.applyMCPFilters(baseQuery, filters)

	// Get total count for pagination
	var totalCount int64
	if !pagination.SkipCount {
		if err = baseQuery.Session(&gorm.Session{}).Count(&totalCount).Error; err != nil {
			return nil, err
		}
	}

	// Build order clause
	direction := "DESC"
	if pagination.Order == "asc" {
		direction = "ASC"
	}

	var orderClause string
	switch pagination.SortBy {
	case "timestamp":
		orderClause = "timestamp " + direction
	// NULLS LAST for the same reason as searchLogs: a tool call with no
	// latency or cost recorded is not the extreme of either.
	case "latency":
		orderClause = "latency " + direction + " NULLS LAST"
	case "cost":
		orderClause = "cost " + direction + " NULLS LAST"
	default:
		orderClause = "timestamp " + direction
	}

	// Execute main query with sorting and pagination
	var logs []MCPToolLog
	mainQuery := baseQuery.Order(orderClause)

	limit := pagination.Limit
	if limit <= 0 || limit > defaultMaxSearchLimit {
		limit = defaultMaxSearchLimit
	}
	pagination.Limit = limit
	mainQuery = mainQuery.Limit(limit)
	if pagination.Offset > 0 {
		mainQuery = mainQuery.Offset(pagination.Offset)
	}

	if err = mainQuery.Find(&logs).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			pagination.TotalCount = totalCount
			return &MCPToolLogSearchResult{
				Logs:       logs,
				Pagination: pagination,
			}, nil
		}
		return nil, err
	}

	// Populate virtual key objects for logs that have virtual key information
	for i := range logs {
		if logs[i].VirtualKeyID != nil && logs[i].VirtualKeyName != nil {
			logs[i].VirtualKey = &tables.TableVirtualKey{
				ID:   *logs[i].VirtualKeyID,
				Name: *logs[i].VirtualKeyName,
			}
		}
	}

	hasLogs := len(logs) > 0
	if !hasLogs {
		hasLogs, err = s.HasMCPToolLogs(ctx)
		if err != nil {
			return nil, err
		}
	}

	pagination.TotalCount = totalCount
	return &MCPToolLogSearchResult{
		Logs:       logs,
		Pagination: pagination,
		HasLogs:    hasLogs,
	}, nil
}

// GetMCPToolLogStats calculates statistics for MCP tool logs matching the given filters.
func (s *RDBLogStore) GetMCPToolLogStats(ctx context.Context, filters MCPToolLogSearchFilters) (*MCPToolLogStats, error) {
	baseQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})
	baseQuery = s.applyMCPFilters(baseQuery, filters)

	// Get total count (includes processing status)
	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, err
	}

	stats := &MCPToolLogStats{
		TotalExecutions: totalCount,
	}

	if totalCount > 0 {
		// Single query for all completed-execution stats
		var result struct {
			CompletedCount sql.NullInt64   `gorm:"column:completed_count"`
			SuccessCount   sql.NullInt64   `gorm:"column:success_count"`
			ErrorCount     sql.NullInt64   `gorm:"column:error_count"`
			CancelledCount sql.NullInt64   `gorm:"column:cancelled_count"`
			AvgLatency     sql.NullFloat64 `gorm:"column:avg_latency"`
			TotalCost      sql.NullFloat64 `gorm:"column:total_cost"`
		}

		// A cancelled call is a finished call, as on the LLM and Relay logs stats: it counts against
		// the success rate and toward the average latency and the cost.
		statsQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})
		statsQuery = s.applyMCPFilters(statsQuery, filters)
		statsQuery = statsQuery.Where("status IN ?", terminalLogStatuses)

		if err := statsQuery.Select(`
			COUNT(*) as completed_count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success_count,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count,
			SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count,
			AVG(latency) as avg_latency,
			SUM(cost) as total_cost
		`).Scan(&result).Error; err != nil {
			return nil, err
		}

		stats.SuccessCount = result.SuccessCount.Int64
		stats.ErrorCount = result.ErrorCount.Int64
		stats.CancelledCount = result.CancelledCount.Int64
		completedCount := result.CompletedCount.Int64
		if completedCount > 0 {
			stats.SuccessRate = float64(result.SuccessCount.Int64) / float64(completedCount) * 100
			if result.AvgLatency.Valid {
				stats.AverageLatency = result.AvgLatency.Float64
			}
			if result.TotalCost.Valid {
				stats.TotalCost = result.TotalCost.Float64
			}
		}
	}

	return stats, nil
}

// HasMCPToolLogs checks if there are any MCP tool logs in the database.
func (s *RDBLogStore) HasMCPToolLogs(ctx context.Context) (bool, error) {
	var log MCPToolLog
	err := s.db.WithContext(ctx).Select("id").Limit(1).Take(&log).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DeleteMCPToolLogs deletes multiple MCP tool log entries from the database by their IDs.
func (s *RDBLogStore) DeleteMCPToolLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.db.WithContext(ctx).Where("id IN ?", ids).Delete(&MCPToolLog{}).Error; err != nil {
		return err
	}
	return nil
}

// FlushMCPToolLogs deletes old processing MCP tool log entries from the database.
func (s *RDBLogStore) FlushMCPToolLogs(ctx context.Context, since time.Time) error {
	result := s.db.WithContext(ctx).Where("status = ? AND created_at < ?", "processing", since).Delete(&MCPToolLog{})
	if result.Error != nil {
		return fmt.Errorf("failed to cleanup old processing MCP tool logs: %w", result.Error)
	}
	return nil
}

// GetAvailableToolNames returns all unique tool names from the MCP tool logs.
// Scoped to recent data to avoid full table scans.
func (s *RDBLogStore) GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var toolNames []string
	q := s.ScopedDB(ctx).Model(&MCPToolLog{}).
		Where("tool_name IS NOT NULL AND tool_name != '' AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, "tool_name", query)
	}
	result := q.Distinct("tool_name").Limit(limit).Pluck("tool_name", &toolNames)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get available tool names: %w", result.Error)
	}
	return toolNames, nil
}

// GetAvailableServerLabels lists MCP server labels matching the filter search.
func (s *RDBLogStore) GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var serverLabels []string
	q := s.ScopedDB(ctx).Model(&MCPToolLog{}).
		Where("server_label IS NOT NULL AND server_label != '' AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, "server_label", query)
	}
	result := q.Distinct("server_label").Limit(limit).Pluck("server_label", &serverLabels)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get available server labels: %w", result.Error)
	}
	return serverLabels, nil
}

// GetAvailableMCPUserAgents returns unique non-empty user_agent values from MCP tool logs.
// The UI maps each raw User-Agent to a client app for the MCP logs "App" filter.
func (s *RDBLogStore) GetAvailableMCPUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var userAgents []string
	q := s.ScopedDB(ctx).Model(&MCPToolLog{}).
		Where("user_agent IS NOT NULL AND user_agent != '' AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, "user_agent", query)
	}
	result := q.Distinct("user_agent").Order("user_agent ASC").Limit(limit).Pluck("user_agent", &userAgents)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get available MCP user agents: %w", result.Error)
	}
	return userAgents, nil
}

// GetAvailableMCPApps returns unique non-empty backend-detected app labels from MCP tool logs.
func (s *RDBLogStore) GetAvailableMCPApps(ctx context.Context, limit int, query string) ([]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var apps []string
	q := s.ScopedDB(ctx).Model(&MCPToolLog{}).
		Where("app IS NOT NULL AND app != '' AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, "app", query)
	}
	result := q.Distinct("app").Order("app ASC").Limit(limit).Pluck("app", &apps)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get available MCP apps: %w", result.Error)
	}
	return apps, nil
}

// GetAvailableMCPVirtualKeys lists virtual keys represented in visible MCP logs.
func (s *RDBLogStore) GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]MCPToolLog, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var logs []MCPToolLog
	q := s.ScopedDB(ctx).
		Model(&MCPToolLog{}).
		Select("DISTINCT virtual_key_id, virtual_key_name").
		Where("virtual_key_id IS NOT NULL AND virtual_key_id != '' AND virtual_key_name IS NOT NULL AND virtual_key_name != '' AND timestamp >= ?", cutoff)
	if query != "" {
		q = s.applyLikeFilter(q, "virtual_key_name", query)
	}
	result := q.Limit(limit).Find(&logs)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get available virtual keys from MCP logs: %w", result.Error)
	}
	return logs, nil
}

// GetDistinctMCPKeyPairs lists one MCP tool log dimension's id/name pairs for the filter sidebar,
// built like the Relay Logs options (GetRelayFilterData): teams, customers and business units fan out
// over their JSON-array columns, each id is listed once under one of its names, an id with no name is
// still listed, and the dimension ceiling bounds the list. Rows older than the filter-data window,
// which every other MCP filter dimension reads, are left out.
func (s *RDBLogStore) GetDistinctMCPKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error) {
	if _, ok := allowedKeyPairColumns[idCol]; !ok {
		return nil, fmt.Errorf("invalid id column: %s", idCol)
	}
	if _, ok := allowedKeyPairColumns[nameCol]; !ok {
		return nil, fmt.Errorf("invalid name column: %s", nameCol)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	queryID, queryName := idCol, nameCol
	q := s.ScopedDB(ctx).Model(&MCPToolLog{})
	var src dimensionReadSource
	if from, ok := mcpDimensionFanoutFrom(s.db.Dialector.Name(), idCol); ok {
		q = s.ScopedDB(ctx).Table("?", gorm.Expr(from))
		q.Statement.Table = "logs"
		queryID, queryName = "dim_id", "dim_name"
		src.FannedOut = true
	}
	q = q.Select(queryID+" AS id, MAX("+queryName+") AS name").
		Where(queryID+" IS NOT NULL AND "+queryID+" <> '' AND timestamp >= ?", cutoff)
	q = applyDimensionCeiling(ctx, q, src, idCol)
	if query != "" {
		// Backslash is the default LIKE escape on Postgres, MySQL and ClickHouse, and ClickHouse rejects an
		// ESCAPE clause; only SQLite needs it declared, as in applyRelayLogFilters' search.
		switch s.db.Dialector.Name() {
		case "postgres":
			q = q.Where(queryName+" ILIKE ?", "%"+escapeLike(query)+"%")
		case "clickhouse":
			q = q.Where("lowerUTF8("+queryName+") LIKE ?", "%"+strings.ToLower(escapeLike(query))+"%")
		case "sqlite":
			q = q.Where("LOWER("+queryName+") LIKE ? ESCAPE '\\'", "%"+strings.ToLower(escapeLike(query))+"%")
		default:
			q = q.Where("LOWER("+queryName+") LIKE ?", "%"+strings.ToLower(escapeLike(query))+"%")
		}
	}
	results := []KeyPairResult{}
	if err := q.Group(queryID).Order("name").Limit(limit).Scan(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct MCP key pairs (%s, %s): %w", idCol, nameCol, err)
	}
	return results, nil
}

// GetMCPHistogram returns time-bucketed MCP tool call volume for the given filters.
func (s *RDBLogStore) GetMCPHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})
	baseQuery = s.applyMCPFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", terminalLogStatuses)

	var results []struct {
		BucketTimestamp int64 `gorm:"column:bucket_timestamp"`
		Count           int64 `gorm:"column:count"`
		Success         int64 `gorm:"column:success"`
		Error           int64 `gorm:"column:error"`
		Cancelled       int64 `gorm:"column:cancelled"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COUNT(*) as count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error,
			SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get mcp histogram: %w", err)
	}

	resultMap := make(map[int64]struct {
		Count     int64
		Success   int64
		Error     int64
		Cancelled int64
	})
	for _, r := range results {
		resultMap[r.BucketTimestamp] = struct {
			Count     int64
			Success   int64
			Error     int64
			Cancelled int64
		}{Count: r.Count, Success: r.Success, Error: r.Error, Cancelled: r.Cancelled}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]MCPHistogramBucket, len(results))
		for i, r := range results {
			buckets[i] = MCPHistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				Count:     r.Count,
				Success:   r.Success,
				Error:     r.Error,
				Cancelled: r.Cancelled,
			}
		}
		return &MCPHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}

	buckets := make([]MCPHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if data, exists := resultMap[ts]; exists {
			buckets[i] = MCPHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				Count:     data.Count,
				Success:   data.Success,
				Error:     data.Error,
				Cancelled: data.Cancelled,
			}
		} else {
			buckets[i] = MCPHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		}
	}

	return &MCPHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// GetMCPLatencyHistogram returns per-bucket average and p90/p95/p99 latency of finished MCP tool calls,
// the shape GetLatencyHistogram and GetRelayLatencyHistogram return. MCP tool calls record no Bifrost
// overhead, so the overhead percentiles are always zero.
func (s *RDBLogStore) GetMCPLatencyHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	dialect := s.db.Dialector.Name()
	// The dialect queries shared with the LLM and Relay histograms read overhead_latency, which
	// mcp_tool_logs does not have, so they read a derived table that supplies it as a typed NULL.
	nullOverhead := "NULL"
	switch dialect {
	case "postgres":
		nullOverhead = "CAST(NULL AS DOUBLE PRECISION)"
	case "clickhouse":
		nullOverhead = "CAST(NULL AS Nullable(Float64))"
	}
	timed := s.applyMCPFilters(s.ScopedDB(ctx).Model(&MCPToolLog{}), filters).
		Where("status IN ?", terminalLogStatuses).
		Where("latency IS NOT NULL").
		Select("timestamp, latency, " + nullOverhead + " AS overhead_latency")
	query := s.db.WithContext(ctx).Table("(?) AS mcp_latency", timed)
	// The dialect queries read only the window from the LLM filters, to lay out empty buckets.
	window := SearchFilters{StartTime: filters.StartTime, EndTime: filters.EndTime}
	switch dialect {
	case "sqlite":
		return s.getLatencyHistogramSQLite(ctx, query, window, bucketSizeSeconds)
	case "mysql":
		return s.getLatencyHistogramMySQL(ctx, query, window, bucketSizeSeconds)
	case "clickhouse":
		return s.getLatencyHistogramClickHouse(ctx, query, window, bucketSizeSeconds)
	default:
		return s.getLatencyHistogramPercentileCont(ctx, query, window, bucketSizeSeconds)
	}
}

// GetMCPCostHistogram returns time-bucketed MCP cost data for the given filters.
func (s *RDBLogStore) GetMCPCostHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPCostHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}

	dialect := s.db.Dialector.Name()

	baseQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})
	baseQuery = s.applyMCPFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", []string{"success", "error"})

	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		TotalCost       float64 `gorm:"column:total_cost"`
	}

	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COALESCE(SUM(cost), 0) as total_cost
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(dialect, "timestamp"))

	if err := baseQuery.
		Select(selectClause).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get mcp cost histogram: %w", err)
	}

	resultMap := make(map[int64]float64)
	for _, r := range results {
		resultMap[r.BucketTimestamp] = r.TotalCost
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)

	if len(allTimestamps) == 0 {
		buckets := make([]MCPCostHistogramBucket, len(results))
		for i, r := range results {
			buckets[i] = MCPCostHistogramBucket{
				Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(),
				TotalCost: r.TotalCost,
			}
		}
		return &MCPCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}

	buckets := make([]MCPCostHistogramBucket, len(allTimestamps))
	for i, ts := range allTimestamps {
		if cost, exists := resultMap[ts]; exists {
			buckets[i] = MCPCostHistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				TotalCost: cost,
			}
		} else {
			buckets[i] = MCPCostHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		}
	}

	return &MCPCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// GetMCPTopTools returns the top N MCP tools by call count for the given filters.
func (s *RDBLogStore) GetMCPTopTools(ctx context.Context, filters MCPToolLogSearchFilters, limit int) (*MCPTopToolsResult, error) {
	if limit <= 0 {
		limit = 10
	}

	baseQuery := s.ScopedDB(ctx).Model(&MCPToolLog{})
	baseQuery = s.applyMCPFilters(baseQuery, filters)
	baseQuery = baseQuery.Where("status IN ?", []string{"success", "error"})

	var results []struct {
		ToolName string  `gorm:"column:tool_name"`
		Count    int64   `gorm:"column:count"`
		Cost     float64 `gorm:"column:cost"`
	}

	if err := baseQuery.
		Select("tool_name, COUNT(*) as count, COALESCE(SUM(cost), 0) as cost").
		Group("tool_name").
		Order("count DESC").
		Limit(limit).
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get mcp top tools: %w", err)
	}

	tools := make([]MCPTopToolResult, len(results))
	for i, r := range results {
		tools[i] = MCPTopToolResult{
			ToolName: r.ToolName,
			Count:    r.Count,
			Cost:     r.Cost,
		}
	}

	return &MCPTopToolsResult{Tools: tools}, nil
}

// CreateAsyncJob creates a new async job record in the database.
func (s *RDBLogStore) CreateAsyncJob(ctx context.Context, job *AsyncJob) error {
	return s.db.WithContext(ctx).Create(job).Error
}

// FindAsyncJobByID retrieves an async job by its ID.
func (s *RDBLogStore) FindAsyncJobByID(ctx context.Context, id string) (*AsyncJob, error) {
	var job AsyncJob
	result := s.db.WithContext(ctx).Where("id = ? AND (expires_at IS NULL OR expires_at > ?)", id, time.Now().UTC()).First(&job)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, result.Error
	}
	return &job, nil
}

// UpdateAsyncJob updates an async job record with the provided fields.
func (s *RDBLogStore) UpdateAsyncJob(ctx context.Context, id string, updates map[string]interface{}) error {
	return s.db.WithContext(ctx).Model(&AsyncJob{}).Where("id = ?", id).Updates(updates).Error
}

// DeleteExpiredAsyncJobs deletes async jobs whose expires_at has passed.
// Only deletes jobs that have a non-null expires_at (i.e., completed or failed jobs).
// Deletes in batches to avoid long-running transactions that hold row locks.
func (s *RDBLogStore) DeleteExpiredAsyncJobs(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	const batchLimit = 100
	var totalDeleted int64
	for {
		result := s.db.WithContext(ctx).
			Where("id IN (?)",
				s.db.Model(&AsyncJob{}).Select("id").
					Where("expires_at IS NOT NULL AND expires_at < ?", now).
					Limit(batchLimit),
			).Delete(&AsyncJob{})
		if result.Error != nil {
			return totalDeleted, result.Error
		}
		totalDeleted += result.RowsAffected
		if result.RowsAffected < batchLimit {
			break
		}
	}
	return totalDeleted, nil
}

// DeleteStaleAsyncJobs deletes async jobs stuck in "processing" status since before the given time.
// This handles edge cases like marshal failures or server crashes that leave jobs permanently stuck.
func (s *RDBLogStore) DeleteStaleAsyncJobs(ctx context.Context, staleSince time.Time) (int64, error) {
	result := s.db.WithContext(ctx).
		Where("status = ? AND created_at < ?", "processing", staleSince).
		Delete(&AsyncJob{})
	return result.RowsAffected, result.Error
}

// CreateWebhookDelivery appends one webhook delivery attempt record. The
// history table is insert-only: rows are never updated after creation.
func (s *RDBLogStore) CreateWebhookDelivery(ctx context.Context, delivery *WebhookDelivery) error {
	return s.db.WithContext(ctx).Create(delivery).Error
}

// FindWebhookDeliveryByID retrieves a webhook delivery attempt by its ID.
func (s *RDBLogStore) FindWebhookDeliveryByID(ctx context.Context, id string) (*WebhookDelivery, error) {
	var delivery WebhookDelivery
	result := s.db.WithContext(ctx).Where("id = ?", id).First(&delivery)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, result.Error
	}
	return &delivery, nil
}

// webhookDeliveryStatusClassClause returns the SQL predicate for one response
// status class, or an empty string when the class is unrecognized.
func webhookDeliveryStatusClassClause(class string) string {
	switch class {
	case WebhookDeliveryStatusClass2xx:
		return "(status_code >= 200 AND status_code < 300)"
	case WebhookDeliveryStatusClass4xx:
		return "(status_code >= 400 AND status_code < 500)"
	case WebhookDeliveryStatusClass5xx:
		return "(status_code >= 500 AND status_code < 600)"
	case WebhookDeliveryStatusClassNone:
		// No response ever arrived (network error): the attempt has no status code.
		return "(status_code = 0)"
	default:
		return ""
	}
}

// applyWebhookDeliveryFilters narrows a webhook_deliveries query to the rows
// matching filters. A nil or zero-valued filter set is a no-op.
func applyWebhookDeliveryFilters(query *gorm.DB, filters *WebhookDeliverySearchFilters) *gorm.DB {
	if filters == nil {
		return query
	}
	if len(filters.EndpointIDs) > 0 {
		query = query.Where("endpoint_id IN ?", filters.EndpointIDs)
	}
	if len(filters.Events) > 0 {
		query = query.Where("event IN ?", filters.Events)
	}
	if len(filters.Outcomes) > 0 {
		query = query.Where("outcome IN ?", filters.Outcomes)
	}
	if len(filters.StatusClass) > 0 {
		// Classes are alternatives, so they OR together into a single clause
		// rather than AND-ing each into the query.
		clauses := make([]string, 0, len(filters.StatusClass))
		for _, class := range filters.StatusClass {
			if clause := webhookDeliveryStatusClassClause(class); clause != "" {
				clauses = append(clauses, clause)
			}
		}
		if len(clauses) > 0 {
			query = query.Where(strings.Join(clauses, " OR "))
		}
	}
	if filters.RequestID != "" {
		query = query.Where("request_id = ?", filters.RequestID)
	}
	if filters.DeliveryID != "" {
		query = query.Where("webhook_id = ?", filters.DeliveryID)
	}
	if filters.StartTime != nil {
		query = query.Where("created_at >= ?", *filters.StartTime)
	}
	if filters.EndTime != nil {
		query = query.Where("created_at <= ?", *filters.EndTime)
	}
	return query
}

// SearchWebhookDeliveries returns one page of matching delivery history.
// Pagination is by delivery group (webhook_id), not by individual attempt: a
// page holds every attempt of the webhook_ids it covers, so a delivery run
// never straddles a page boundary and the caller can group attempts into runs
// without losing any. Groups are ordered by their most recent attempt, and
// attempts within the page are returned newest first.
//
// Filters select delivery groups, not attempts: a group is on the page if ANY
// of its attempts matches. The attempts themselves are then fetched unfiltered,
// so a run selected by, say, outcome=exhausted still reports its full attempt
// sequence rather than only the exhausted tail.
func (s *RDBLogStore) SearchWebhookDeliveries(ctx context.Context, filters *WebhookDeliverySearchFilters, pagination PaginationOptions) (*WebhookDeliverySearchResult, error) {
	limit := pagination.Limit
	if limit <= 0 || limit > defaultMaxSearchLimit {
		limit = defaultMaxSearchLimit
	}
	// Total counts delivery groups, so the pager reflects the rows the caller
	// renders rather than raw attempts.
	var total int64
	countQuery := applyWebhookDeliveryFilters(s.db.WithContext(ctx).Model(&WebhookDelivery{}), filters)
	if err := countQuery.Distinct("webhook_id").Count(&total).Error; err != nil {
		return nil, err
	}
	// Select the page of webhook_ids, most-recently-active first.
	webhookIDs := []string{}
	pageQuery := applyWebhookDeliveryFilters(s.db.WithContext(ctx).Model(&WebhookDelivery{}), filters).
		Group("webhook_id").
		Order("MAX(created_at) DESC, webhook_id DESC").
		Limit(limit)
	if pagination.Offset > 0 {
		pageQuery = pageQuery.Offset(pagination.Offset)
	}
	if err := pageQuery.Pluck("webhook_id", &webhookIDs).Error; err != nil {
		return nil, err
	}
	// Fetch every attempt of the selected groups so no run is split. Deliberately
	// unfiltered — see the doc comment.
	deliveries := []WebhookDelivery{}
	if len(webhookIDs) > 0 {
		if err := s.db.WithContext(ctx).
			Where("webhook_id IN ?", webhookIDs).
			Order("created_at DESC, id DESC").
			Find(&deliveries).Error; err != nil {
			return nil, err
		}
	}
	result := &WebhookDeliverySearchResult{
		Deliveries: deliveries,
		Pagination: pagination,
	}
	result.Pagination.Limit = limit
	result.Pagination.TotalCount = total
	return result, nil
}

// DeleteExpiredWebhookDeliveries deletes delivery history whose expires_at has passed.
// Rows with a null expires_at are kept.
// Deletes in batches to avoid long-running transactions that hold row locks.
func (s *RDBLogStore) DeleteExpiredWebhookDeliveries(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	const batchLimit = 100
	var totalDeleted int64
	for {
		result := s.db.WithContext(ctx).
			Where("id IN (?)",
				s.db.Model(&WebhookDelivery{}).Select("id").
					Where("expires_at IS NOT NULL AND expires_at < ?", now).
					Limit(batchLimit),
			).Delete(&WebhookDelivery{})
		if result.Error != nil {
			return totalDeleted, result.Error
		}
		totalDeleted += result.RowsAffected
		if result.RowsAffected < batchLimit {
			break
		}
	}
	return totalDeleted, nil
}

// applyDimensionCeiling bounds the values a grouped organisation column may
// take to the ones the caller is allowed to be shown.
//
// This is deliberately separate from ScopedDB. ScopedDB decides which rows the
// caller receives; this decides which ids those rows are allowed to put on a
// chart. The two coincide only when every row carries exactly one organisation
// per dimension, and the enterprise governance plugin records the sender's
// whole hierarchy, so a single request from someone in two teams under
// different customers carries both customers. Such a row is legitimately
// visible to a teammate and still must not name the second customer.
//
// The column depends on how the read resolved: a fanned-out read exposes each
// of the row's ids as dim_id, while a single-owner read groups the scalar
// column directly. Passing the wrong one is a SQL error rather than a silent
// hole, which is the failure mode to prefer.
//
// GetDimensionRankings adds the dropped rows back as one Other row (see
// applyDimensionCeilingComplement), so its totals still reconcile.
//
// Rows with no id on this dimension are always kept. They aggregate into the
// synthetic Unassigned bucket, which names no organisation and therefore
// discloses nothing — dropping them would understate the caller's own totals
// and make the rollup stop reconciling.
func applyDimensionCeiling(ctx context.Context, q *gorm.DB, src dimensionReadSource, idCol string) *gorm.DB {
	scope := queryscope.DimensionFromContext(ctx)
	if scope == nil {
		return q
	}
	allowed, bounded := scope(idCol)
	if !bounded {
		return q
	}
	col := idCol
	if src.FannedOut {
		col = "dim_id"
	}
	unowned := fmt.Sprintf("%s IS NULL OR %s = ''", col, col)
	if len(allowed) == 0 {
		return q.Where(unowned)
	}
	// One bind for the whole list: a widened caller's member set can exceed the
	// per-statement parameter limit as an "IN ?" list.
	rhs, arg := queryscope.InSet(q, allowed)
	return q.Where(fmt.Sprintf("%s %s OR %s", col, rhs, unowned), arg)
}

// dimensionRankingRow is one grouped row of a dimension ranking query.
type dimensionRankingRow struct {
	ID            string          `gorm:"column:id"`
	Name          string          `gorm:"column:name"`
	TotalRequests int64           `gorm:"column:total_requests"`
	TotalTokens   sql.NullInt64   `gorm:"column:total_tokens"`
	TotalCost     sql.NullFloat64 `gorm:"column:total_cost"`
}

// dimensionTotals is one aggregate over a set of log rows.
type dimensionTotals struct {
	TotalRequests int64           `gorm:"column:total_requests"`
	TotalTokens   sql.NullInt64   `gorm:"column:total_tokens"`
	TotalCost     sql.NullFloat64 `gorm:"column:total_cost"`
}

// hiddenDimensionTotals sums the caller's rows in the window whose id on this
// dimension it may not be shown, which become the Other ranking row. idCol is
// the dimension the ceiling is looked up by. ok is false when nothing is hidden.
func (s *RDBLogStore) hiddenDimensionTotals(ctx context.Context, src dimensionReadSource, idCol string, filters SearchFilters) (dimensionTotals, bool, error) {
	var totals dimensionTotals
	q := src.base(s.scopedLogsDB(ctx))
	q = s.applyFilters(q, filters)
	q = q.Where("status IN ?", terminalLogStatuses)
	q, bounded := applyDimensionCeilingComplement(ctx, q, src, idCol)
	if !bounded {
		return totals, false, nil
	}
	if err := q.Select("COUNT(*) as total_requests, SUM(total_tokens) as total_tokens, COALESCE(SUM(cost), 0) as total_cost").
		Scan(&totals).Error; err != nil {
		return totals, false, err
	}
	return totals, totals.TotalRequests > 0, nil
}

// applyDimensionCeilingComplement keeps exactly the rows applyDimensionCeiling
// drops: an id on this dimension the caller may not be shown. bounded is false
// when ctx sets no ceiling for idCol, since nothing is hidden then.
func applyDimensionCeilingComplement(ctx context.Context, q *gorm.DB, src dimensionReadSource, idCol string) (*gorm.DB, bool) {
	scope := queryscope.DimensionFromContext(ctx)
	if scope == nil {
		return q, false
	}
	allowed, bounded := scope(idCol)
	if !bounded {
		return q, false
	}
	col := idCol
	if src.FannedOut {
		col = "dim_id"
	}
	q = q.Where(fmt.Sprintf("%s IS NOT NULL AND %s != ''", col, col))
	if len(allowed) == 0 {
		return q, true
	}
	notIn, arg := queryscope.NotInStrings(q, col, allowed)
	return q.Where(notIn, arg), true
}

// applyCommaListOverlapFilter matches rows whose comma-separated column
// contains ANY of values. On Postgres it uses the array overlap operator so the
// GIN index on string_to_array(column, ',') is usable; elsewhere it falls back to
// delimiter-aware LIKE matching.
func applyCommaListOverlapFilter(baseQuery *gorm.DB, dialect string, column string, values []string) *gorm.DB {
	var cleaned []string
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			cleaned = append(cleaned, v)
		}
	}
	if len(cleaned) == 0 {
		return baseQuery
	}
	switch dialect {
	case "postgres":
		placeholders := make([]string, len(cleaned))
		args := make([]interface{}, len(cleaned))
		for i, v := range cleaned {
			placeholders[i] = "?"
			args[i] = v
		}
		return baseQuery.Where(
			"string_to_array("+column+", ',') && ARRAY["+strings.Join(placeholders, ",")+"]::text[]",
			args...,
		)
	default:
		// Delimiter-aware LIKE. Values are matched literally: "_" and "%" are
		// LIKE wildcards, so an unescaped get_weather would also match
		// get-weather. SQLite needs the escape character declared; ClickHouse
		// and MySQL treat backslash as the escape by default and reject an
		// ESCAPE clause.
		var concatExpr, escapeClause string
		if dialect == "sqlite" {
			concatExpr = "',' || " + column + " || ','"
			escapeClause = ` ESCAPE '\'`
		} else {
			concatExpr = "CONCAT(',', " + column + ", ',')"
		}
		conditions := make([]string, 0, len(cleaned))
		args := make([]interface{}, 0, len(cleaned))
		for _, v := range cleaned {
			conditions = append(conditions, concatExpr+" LIKE ?"+escapeClause)
			args = append(args, "%,"+escapeLikeLiteral(v)+",%")
		}
		return baseQuery.Where(strings.Join(conditions, " OR "), args...)
	}
}

// escapeLikeLiteral escapes the LIKE metacharacters in v (backslash first) so
// it matches only itself inside a LIKE pattern using backslash as the escape.
func escapeLikeLiteral(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "%", `\%`)
	v = strings.ReplaceAll(v, "_", `\_`)
	return v
}
