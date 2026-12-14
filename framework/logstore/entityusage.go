package logstore

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// entityTypePattern is what an entity type slug may contain. The type is written into the fan-out
// SQL as a literal prefix, so anything outside it is refused rather than escaped.
var entityTypePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// entityUsageMaxPrefilterIDs bounds the entity_ids containment prefilter; past it the fan-out's own
// type match does the narrowing.
const entityUsageMaxPrefilterIDs = 200

// entityFanoutFrom returns a FROM subquery, aliased as table, that fans each row of table out to
// one row per entity_ids entry of entityType, exposing the record id as dim_id beside every original
// column. Rows with no such record yield no row. Only the four log tables and validated type slugs
// reach the SQL text.
func entityFanoutFrom(dialect, table, entityType string) (string, error) {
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
// containment the entity_ids GIN index serves, so a read over a few records skips the rest of the
// window before fanning out. Elsewhere the fan-out's own match is cheap enough and nothing is added.
func entityAnyFilterSQL(dialect, entityType string, ids []string) (string, []interface{}, bool) {
	if dialect != "postgres" || len(ids) == 0 || len(ids) > entityUsageMaxPrefilterIDs {
		return "", nil, false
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
		filters: filters,
		ownIDs:  ids,
	}, nil
}

// GetEntityUsage returns requests, tokens and cost per record of entityType, grouped over the
// entity_ids each LLM log carries, with an optional trend like GetDimensionUsage. Empty ids reads
// every record of the type. It prices any entity type, including ones with no column of their own.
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
// the filter window, grouped over the entity_ids each MCP tool log carries.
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
// it, case-insensitively. Each row's entity_ids array is split in Go, as tool_call_names is.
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
	return splitEntityIDValues(rawValues, query, limit), nil
}

// splitEntityIDValues flattens entity_ids JSON arrays into a sorted, deduplicated, capped list. The
// SQL LIKE ran against the whole array, so each key is re-checked against query; malformed rows are
// skipped.
func splitEntityIDValues(rawValues []string, query string, limit int) []string {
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
			seen[key] = struct{}{}
		}
	}
	values := sortedStringKeys(seen)
	if limit > 0 && len(values) > limit {
		values = values[:limit]
	}
	return values
}
