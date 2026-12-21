package logstore

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// entityTypePattern is what an entity type slug may contain. The type is written into the fan-out
// SQL as a literal prefix, so anything outside it is refused rather than escaped.
var entityTypePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// entityUsageMaxPrefilterIDs bounds the entity_ids containment prefilter; past it the fan-out's own
// type match does the narrowing.
const entityUsageMaxPrefilterIDs = 200

// builtinEntityColumns are the scalar and JSON-array id columns of the entity types every log table
// keeps columns for. Reads of those types go through them, since rows written before entity_ids
// existed carry nothing else.
var builtinEntityColumns = map[string]struct{ scalar, array string }{
	schemas.EntityTypeTeam:         {"team_id", "team_ids"},
	schemas.EntityTypeCustomer:     {"customer_id", "customer_ids"},
	schemas.EntityTypeBusinessUnit: {"business_unit_id", "business_unit_ids"},
}

// entityCeilingKey is the dimension name a caller's dimension scope bounds an entity type's records
// by: the type's own id column, or "entity:<type>" for a type without one.
func entityCeilingKey(entityType string) string {
	if columns, ok := builtinEntityColumns[entityType]; ok {
		return columns.scalar
	}
	return string(EntityRankingDimension(entityType))
}

// builtinEntityFanoutFrom is entityFanoutFrom for a type with columns of its own: the fan-out its
// rankings read, over table. A row with no record yields one row with an empty dim_id, which callers
// leave out.
func builtinEntityFanoutFrom(dialect, table, idCol string) (string, bool) {
	from, ok := "", false
	if dialect == "postgres" {
		from, ok = postgresUsageFanoutFrom(idCol)
	} else {
		from, ok = dimensionFanoutFrom(dialect, idCol)
	}
	if !ok {
		return "", false
	}
	from = strings.ReplaceAll(from, "FROM logs", "FROM "+table)
	return strings.TrimSuffix(from, ") AS logs") + ") AS " + table, true
}

// entityFanoutFrom returns a FROM subquery, aliased as table, that fans each row of table out to
// one row per record of entityType, exposing the record id as dim_id beside every original
// column. Records come from the type's own columns when it has them, else from entity_ids. Only the
// four log tables and validated type slugs reach the SQL text.
func entityFanoutFrom(dialect, table, entityType string) (string, error) {
	if columns, ok := builtinEntityColumns[entityType]; ok {
		if from, ok := builtinEntityFanoutFrom(dialect, table, columns.scalar); ok {
			return from, nil
		}
		return "", fmt.Errorf("entity usage is not supported on %s", dialect)
	}
	if !entityTypePattern.MatchString(entityType) {
		return "", fmt.Errorf("invalid entity type %q", entityType)
	}
	prefix := entityType + ":"
	idStart := len(prefix) + 1
	switch dialect {
	case "postgres":
		return fmt.Sprintf(`(
	SELECT l.*, substr(fan.v, %[3]d) AS dim_id
	FROM %[1]s l
	CROSS JOIN LATERAL jsonb_array_elements_text(
		CASE WHEN l.entity_ids IS JSON ARRAY THEN l.entity_ids::jsonb ELSE '[]'::jsonb END
	) AS fan(v)
	WHERE substr(fan.v, 1, %[4]d) = '%[2]s'
) AS %[1]s`, table, prefix, idStart, len(prefix)), nil
	case "sqlite":
		return fmt.Sprintf(`(
	SELECT l.*, substr(t.value, %[3]d) AS dim_id
	FROM %[1]s l
	JOIN json_each(CASE WHEN l.entity_ids IS NOT NULL AND json_valid(l.entity_ids) AND json_type(l.entity_ids) = 'array' THEN l.entity_ids ELSE '[]' END) t
	WHERE substr(t.value, 1, %[4]d) = '%[2]s'
) AS %[1]s`, table, prefix, idStart, len(prefix)), nil
	case "clickhouse":
		return fmt.Sprintf(`(
	SELECT l.*, substring(fan, %[3]d) AS dim_id
	FROM %[1]s AS l
	ARRAY JOIN JSONExtract(ifNull(l.entity_ids, ''), 'Array(String)') AS fan
	WHERE startsWith(fan, '%[2]s')
) AS %[1]s`, table, prefix, idStart), nil
	}
	return "", fmt.Errorf("entity usage is not supported on %s", dialect)
}

// entityAnyFilterSQL matches rows carrying any of the given records. On Postgres each test is a
// containment the array column's GIN index serves, so a read over a few records skips the rest of the
// window before fanning out. Elsewhere the fan-out's own match is cheap enough and nothing is added.
func entityAnyFilterSQL(dialect, entityType string, ids []string) (string, []interface{}, bool) {
	if dialect != "postgres" || len(ids) == 0 || len(ids) > entityUsageMaxPrefilterIDs {
		return "", nil, false
	}
	if columns, ok := builtinEntityColumns[entityType]; ok {
		sql, args := multiValueDimensionFilterSQL(columns.scalar, columns.array, ids)
		return sql, args, true
	}
	conds := make([]string, len(ids))
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		frag, _ := sonic.Marshal([]string{EntityID(entityType, id)})
		conds[i] = "entity_ids::jsonb @> ?::jsonb"
		args[i] = string(frag)
	}
	return "(entity_ids IS NOT NULL AND entity_ids IS JSON ARRAY AND (" + strings.Join(conds, " OR ") + "))", args, true
}

// EntityIDsAnyFilterSQL matches rows attributed to at least one of keys ("<entity_type>:<id>") in
// entity_ids, for row scopes that grant whole sets of records. It reads entity_ids alone, so a scope
// built on it needs WithRawLogReads.
func EntityIDsAnyFilterSQL(db *gorm.DB, keys []string) (string, []interface{}) {
	if len(keys) == 0 {
		return "1 = 0", nil
	}
	switch db.Dialector.Name() {
	case "postgres":
		// Each key as its own one-element JSON array: containment is what the GIN index serves, and the
		// whole set travels as one parameter.
		fragments := make([]string, len(keys))
		for i, key := range keys {
			fragment, _ := sonic.Marshal([]string{key})
			fragments[i] = string(fragment)
		}
		_, arg := queryscope.InSet(db, fragments)
		return "(entity_ids IS NOT NULL AND entity_ids IS JSON ARRAY AND entity_ids::jsonb @> ANY(?::text[]::jsonb[]))", []interface{}{arg}
	case "clickhouse":
		// One placeholder per key, as in entityIDsFilterSQL.
		args := make([]interface{}, len(keys))
		for i, key := range keys {
			args[i] = key
		}
		return fmt.Sprintf("hasAny(%s, [%s])", chEntityIDsArrayExpr, strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")), args
	case "sqlite":
		rhs, arg := queryscope.InSet(db, keys)
		return "EXISTS (SELECT 1 FROM json_each(" + sqliteEntityIDsArrayExpr + ") WHERE value " + rhs + ")", []interface{}{arg}
	}
	return "1 = 0", nil
}

// entityUsageRead resolves the logs relation the entity usage readers group over: one row per
// (request, record of entityType), narrowed to ids when given.
func (s *RDBLogStore) entityUsageRead(entityType string, ids []string, filters SearchFilters) (usageRead, error) {
	from, err := entityFanoutFrom(s.db.Dialector.Name(), "logs", entityType)
	if err != nil {
		return usageRead{}, err
	}
	return usageRead{
		src:     dimensionReadSource{FromSQL: from, IDExpr: "dim_id", FannedOut: true},
		idCol:   "dim_id",
		ceiling: entityCeilingKey(entityType),
		filters: filters,
		ownIDs:  ids,
	}, nil
}

// GetEntityUsage returns requests, tokens and cost per record of entityType, grouped over the
// records each LLM log carries, with an optional trend like GetDimensionUsage. Empty ids reads
// every record of the type the caller may be shown. It prices any entity type, including ones with no
// column of their own.
func (s *RDBLogStore) GetEntityUsage(ctx context.Context, filters SearchFilters, entityType string, ids []string, compare bool) ([]DimensionUsageEntry, error) {
	entries, err := s.usageEntries(ctx, filters, compare, func(window SearchFilters) (usageRead, error) {
		read, err := s.entityUsageRead(entityType, ids, window)
		if err != nil {
			return read, err
		}
		if sql, args, ok := entityAnyFilterSQL(s.db.Dialector.Name(), entityType, ids); ok {
			// Applied as a filter so it lands on the fanned rows like every other predicate.
			read.prefilter = &usagePrefilter{sql: sql, args: args}
		}
		return read, nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get entity usage for %s: %w", entityType, err)
	}
	return entries, nil
}

// GetEntityModelUsage returns requests and cost per (record, model, provider) for records of
// entityType, read like GetEntityUsage.
func (s *RDBLogStore) GetEntityModelUsage(ctx context.Context, filters SearchFilters, entityType string, ids []string) ([]DimensionModelUsageEntry, error) {
	read, err := s.entityUsageRead(entityType, ids, filters)
	if err != nil {
		return nil, err
	}
	if sql, args, ok := entityAnyFilterSQL(s.db.Dialector.Name(), entityType, ids); ok {
		read.prefilter = &usagePrefilter{sql: sql, args: args}
	}
	entries, err := s.modelUsageEntries(ctx, read)
	if err != nil {
		return nil, fmt.Errorf("failed to get entity model usage for %s: %w", entityType, err)
	}
	return entries, nil
}

// GetMCPToolCountsByEntity returns how many distinct tools each record of entityType called inside
// the filter window, grouped over the records each MCP tool log carries and the caller may be shown.
func (s *RDBLogStore) GetMCPToolCountsByEntity(ctx context.Context, filters MCPToolLogSearchFilters, entityType string, ids []string) (map[string]int, error) {
	from, err := entityFanoutFrom(s.db.Dialector.Name(), "mcp_tool_logs", entityType)
	if err != nil {
		return nil, err
	}
	q := s.ScopedDB(ctx).Table("?", gorm.Expr(from))
	q.Statement.Table = "mcp_tool_logs"
	q = s.applyMCPFilters(q, filters)
	q = q.Where("status IN ?", []string{"success", "error"})
	q = q.Where("dim_id IS NOT NULL AND dim_id != ''")
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{FannedOut: true}, entityCeilingKey(entityType))
	if len(ids) > 0 {
		inClause, inArg := queryscope.InStrings(q, "dim_id", ids)
		q = q.Where(inClause, inArg)
		if sql, args, ok := entityAnyFilterSQL(s.db.Dialector.Name(), entityType, ids); ok {
			q = q.Where(sql, args...)
		}
	}
	var rows []struct {
		ID        string `gorm:"column:id"`
		ToolCount int64  `gorm:"column:tool_count"`
	}
	if err := q.Select("dim_id AS id, COUNT(DISTINCT tool_name) AS tool_count").Group("dim_id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to get mcp tool counts for %s: %w", entityType, err)
	}
	counts := make(map[string]int, len(rows))
	for _, r := range rows {
		counts[r.ID] = int(r.ToolCount)
	}
	return counts, nil
}

// GetDistinctEntityIDs returns the distinct records logs from the filter-data window are attributed
// to, as "<entity_type>:<id>", sorted and capped at limit. query keeps the records whose key contains
// it, case-insensitively. A row can be visible through one record while carrying others, so each type
// lists only the records the caller may be shown. Each row's entity_ids array is split in Go, as
// tool_call_names is.
func (s *RDBLogStore) GetDistinctEntityIDs(ctx context.Context, limit int, query string) ([]string, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	var rawValues []string
	q := s.scopedLogsDB(ctx).Model(&Log{}).
		Where("entity_ids IS NOT NULL AND entity_ids != '' AND timestamp >= ?", cutoff).
		Distinct("entity_ids")
	if query != "" {
		q = s.applyLikeFilter(q, "entity_ids", query)
	}
	if err := q.Pluck("entity_ids", &rawValues).Error; err != nil {
		return nil, fmt.Errorf("failed to get distinct entity ids: %w", err)
	}
	return splitEntityIDValues(rawValues, query, limit, entityKeysAllowed(ctx)), nil
}

// entityKeysAllowed returns the test for a "<entity_type>:<id>" key the caller may be shown under the
// dimension scope on ctx, or nil when every key may be. Each type's scope is read once.
func entityKeysAllowed(ctx context.Context) func(key string) bool {
	scope := queryscope.DimensionFromContext(ctx)
	if scope == nil {
		return nil
	}
	// A nil set means the type is unbounded.
	byType := map[string]map[string]struct{}{}
	return func(key string) bool {
		entityType, id, ok := strings.Cut(key, ":")
		if !ok {
			return false
		}
		set, seen := byType[entityType]
		if !seen {
			if allowed, bounded := scope(entityCeilingKey(entityType)); bounded {
				set = make(map[string]struct{}, len(allowed))
				for _, v := range allowed {
					set[v] = struct{}{}
				}
			}
			byType[entityType] = set
		}
		if set == nil {
			return true
		}
		_, ok = set[id]
		return ok
	}
}

// splitEntityIDValues flattens entity_ids JSON arrays into a sorted, deduplicated, capped list. The
// SQL LIKE ran against the whole array, so each key is re-checked against query; malformed rows and,
// when allowed is set, the keys it refuses are skipped.
func splitEntityIDValues(rawValues []string, query string, limit int, allowed func(key string) bool) []string {
	needle := strings.ToLower(strings.TrimSpace(query))
	seen := make(map[string]struct{})
	for _, raw := range rawValues {
		var keys []string
		if err := sonic.UnmarshalString(raw, &keys); err != nil {
			continue
		}
		for _, key := range keys {
			if key == "" || (needle != "" && !strings.Contains(strings.ToLower(key), needle)) {
				continue
			}
			if allowed != nil && !allowed(key) {
				continue
			}
			seen[key] = struct{}{}
		}
	}
	values := sortedStringKeys(seen)
	if limit > 0 && len(values) > limit {
		values = values[:limit]
	}
	return values
}
