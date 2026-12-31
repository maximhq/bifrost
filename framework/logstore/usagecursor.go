package logstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

// UsageRow is what one log row adds to the counters it names, with the table's usage rules already applied
// (see usageSources and usageSourceRow): cost goes to the budgets, tokens to the token windows of the rate
// limits, requests to their request windows. CachedReads is the part of Tokens the provider served from its
// prompt cache, which a counter with ExcludeCachedReads leaves out. A row still processing carries nothing
// yet; it is read again by id, and by then its usage is final.
//
// Number and End are set only where the read selects them, on ClickHouse, and are 0 elsewhere. Number is the
// row's inc_number, and End is when its request ended, its timestamp plus its latency, in milliseconds of the
// snowflake clock (a number shifted right by 22, see clickHouseUsageRow); SweepLate compares it with a cut. A
// row with no latency ended at its timestamp: an aggregate job row is stamped when the job settled, and the
// logging plugin leaves the latency unset only when it was under a millisecond.
type UsageRow struct {
	Table        string
	ID           string
	Timestamp    time.Time
	Processing   bool
	Cost         float64
	Tokens       int64
	CachedReads  int64
	Requests     int64
	BudgetIDs    []string
	RateLimitIDs []string
	Number       int64 // insert-order number
	End          int64 // request end time, in snowflake milliseconds
}

// UsageRowKey is a row's place in the order the unnumbered rows are read in: by timestamp, then id, which is
// the ClickHouse sort key and follows the PostgreSQL timestamp index. The zero key comes before every row.
type UsageRowKey struct {
	Timestamp time.Time
	ID        string
}

// UsageCutReader is implemented by stores that can follow the usage logs by insert order. The cursor's
// owner holds a cut per table: it reads the rows above the previous cut up to a new one, in chunks, and
// reads the rows still processing again by id.
type UsageCutReader interface {
	// CheckUsageIndexes returns ErrUsageIndexNotReady when a range read would scan a whole table, because an
	// index on inc_number is missing or still being built. The sync does not start until it returns nil.
	CheckUsageIndexes(ctx context.Context) error
	// GetUsageCut takes a cut and notes the writers to wait for.
	GetUsageCut(ctx context.Context) (*UsageCut, error)
	// WaitUsageCut returns once every writer noted by GetUsageCut has finished, or ctx ends.
	WaitUsageCut(ctx context.Context, cut *UsageCut) error
	// ReadUsageRows reads the rows of table numbered above after, up to a chunk of at most UsageChunkSpan
	// numbers and never past upTo, that carry budget or rate limit ids and are not older than since (the
	// zero time reads all). It returns the number the read reached: the caller continues from there until it
	// equals upTo. A chunk with no rows may reach past its span, to just below the next number in use, so a
	// gap in the numbers costs one read. Only the columns the usage rules need are read.
	ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) (rows []UsageRow, reached int64, err error)
	// ReadUnnumberedUsageRows reads the rows with no insert-order number, which a migration left on the rows
	// written before the column existed. They are older than any cut, so they are read once, at the start, by
	// timestamp range and never by a scan for the missing number. A table can hold millions of them, so one
	// read returns at most UsageChunkSpan rows that come after the key after, in key order (see UsageRowKey).
	// Fewer rows than that means the read reached the last of them.
	ReadUnnumberedUsageRows(ctx context.Context, table string, since time.Time, after UsageRowKey) ([]UsageRow, error)
	// ReadUsageRowsByID reads the rows with the given ids, which were processing when they were first read.
	ReadUsageRowsByID(ctx context.Context, table string, ids []string) ([]UsageRow, error)
	// CountUsageRows counts the rows of table the reads return, those that carry budget or rate limit ids and,
	// on logs, the processing ones too, that are not older than since (the zero time counts all). It is a total
	// to show progress against, taken once before a read starts, so rows logged after it are not in it.
	CountUsageRows(ctx context.Context, table string, since time.Time) (int64, error)
}

// UsageChunkSpan is how many insert-order numbers one ReadUsageRows covers. Gaps in the numbering make a
// chunk smaller, never larger, so it bounds the rows one read holds in memory. It is a variable so a test
// can force several chunks from few rows.
var UsageChunkSpan int64 = 20000

// usageByIDChunk bounds the ids of one lookup of rows by id.
const usageByIDChunk = 500

// UsageTables lists the log tables the usage rules read.
func UsageTables() []string {
	tables := make([]string, len(usageSources))
	for i, source := range usageSources {
		tables[i] = source.table
	}
	return tables
}

// usageSourceOf returns the usage rules of a table.
func usageSourceOf(table string) (usageSource, error) {
	for _, source := range usageSources {
		if source.table == table {
			return source, nil
		}
	}
	return usageSource{}, fmt.Errorf("%s is not a table the usage sync reads", table)
}

// usageRecord is one row as the database returns it for the usage rules. IncNumber and EndMillis are selected
// only by the ClickHouse reads: IncNumber lets a read continue from the last row of a full chunk, and EndMillis
// is the timestamp plus the latency, taken as 0 when unset, in unix milliseconds.
type usageRecord struct {
	ID               string
	Timestamp        time.Time
	Status           string
	Cost             float64
	TotalTokens      int64
	CachedReadTokens int64
	BudgetIDs        string
	RateLimitIDs     string
	IsRequest        int
	SkipRequests     int
	SkipTokens       int
	CacheHit         int
	IncNumber        int64 // inc_number
	EndMillis        int64 // timestamp plus latency, in unix milliseconds
}

// clickHouseUsageExtra is the ClickHouse usage reads' select list after usageSelect: the columns of
// usageRecord only they read.
const clickHouseUsageExtra = "inc_number, toUnixTimestamp64Milli(timestamp) + ifNull(toInt64(latency), 0) AS end_millis"

// usageSelect is the select list for a source: the columns of usageRecord and nothing else, so a chunk never
// pulls the request and response bodies. The marker checks run in the database for the same reason.
func (s *RDBLogStore) usageSelect(source usageSource) string {
	tokens, cachedReads := "0", "0"
	if source.hasTokens {
		tokens, cachedReads = "COALESCE(total_tokens, 0)", "COALESCE(cached_read_tokens, 0)"
	}
	skipRequests, skipTokens, cacheHit := "0", "0", "0"
	if source.hasTokens {
		cacheHit = cacheHitSet(s.db.Dialector.Name())
	}
	if source.markers {
		skipRequests = metadataMarkerSet(s.db.Dialector.Name(), MetadataSkipRequests)
		skipTokens = metadataMarkerSet(s.db.Dialector.Name(), MetadataSkipTokens)
	}
	return fmt.Sprintf("id, timestamp, status, COALESCE(cost, 0) AS cost, %s AS total_tokens, %s AS cached_read_tokens, COALESCE(budget_ids, '') AS budget_ids, COALESCE(rate_limit_ids, '') AS rate_limit_ids, CASE WHEN %s = '%s' THEN 1 ELSE 0 END AS is_request, %s AS skip_requests, %s AS skip_tokens, %s AS cache_hit",
		tokens, cachedReads, source.requestColumn, source.requestValue, skipRequests, skipTokens, cacheHit)
}

// metadataMarkerSet is the SQL that is 1 when a row's metadata has the marker key at its top level with the
// JSON value true, and 0 otherwise, the way DeserializeFields reads it: a key of that name inside a nested
// object or array is caller metadata. Metadata that is not a JSON object reads as 0 and never fails the read.
// ClickHouse reads it with JSONExtractBool, which returns 0 for text that is not JSON. On PostgreSQL and SQLite
// the column is text; the LIKE skips parsing on the rows that never name the key, which is nearly all of them,
// and the JSON is parsed only when it is valid.
//
// PostgreSQL's json operators reject the escape \u0000 and lone surrogate escapes even in text IS JSON
// accepts. The writer sanitizes them away now (see SerializeFields), but a row written before that can hold
// one in a caller's value. So the parse runs on a copy with every such escape, and every surrogate escape,
// replaced by \u0020, which changes only string contents and never a key or a top-level true. A backslash
// before it that is itself escaped makes the match plain text, and the replacement keeps that text valid too.
// pg_input_is_valid still guards the parse, so text it rejects for any other reason reads as 0.
func metadataMarkerSet(dialect, key string) string {
	return jsonFlagSet(dialect, "metadata", key)
}

// cacheHitSet is the SQL that is 1 when a row's cache_debug is a JSON object whose own cache_hit is true,
// which is how the semantic cache marks a request it answered, and 0 otherwise, a miss and unreadable text
// included. It reads the column the way metadataMarkerSet reads metadata.
func cacheHitSet(dialect string) string {
	return jsonFlagSet(dialect, "cache_debug", "cache_hit")
}

// tokensUnlessCacheHit is the SQL for a token column of a log row, read as 0 when the row's cache_debug says the
// gateway cache answered it (see cacheHitSet).
func tokensUnlessCacheHit(dialect, column string) string {
	return "CASE WHEN " + cacheHitSet(dialect) + " = 1 THEN 0 ELSE COALESCE(" + column + ", 0) END"
}

// jsonFlagSet is the SQL that is 1 when the column holds a JSON object with the key at its top level set to
// the JSON value true. See metadataMarkerSet for how each dialect reads it.
func jsonFlagSet(dialect, column, key string) string {
	switch dialect {
	case "clickhouse":
		return "JSONExtractBool(COALESCE(" + column + ", ''), '" + key + "')"
	case "postgres":
		return "CASE WHEN COALESCE(" + column + ", '') LIKE '%\"" + key + "\"%' AND " + column + " IS JSON OBJECT " +
			"THEN (SELECT CASE WHEN pg_input_is_valid(m, 'jsonb') THEN CASE WHEN (m::json -> '" + key + "')::text = 'true' THEN 1 ELSE 0 END ELSE 0 END " +
			"FROM (SELECT regexp_replace(" + column + `, '\\u(0000|[dD][89a-fA-F][0-9a-fA-F]{2})', '\\u0020', 'g') AS m) AS jsonb_safe) ELSE 0 END`
	default:
		return "CASE WHEN COALESCE(" + column + ", '') LIKE '%\"" + key + "\"%' AND json_valid(" + column + ") " +
			"THEN CASE WHEN json_type(" + column + ", '$." + key + "') = 'true' THEN 1 ELSE 0 END ELSE 0 END"
	}
}

// usageAttributed is the row condition for rows that name at least one counter.
const usageAttributed = "(COALESCE(budget_ids, '') NOT IN ('', '[]') OR COALESCE(rate_limit_ids, '') NOT IN ('', '[]'))"

// usageRowCondition is the row condition of a source's reads: the rows that name a counter, and, where the
// source says so, every row still processing. The logging plugin writes a request idle past its pending TTL
// as a processing row before governance has set its ids, and the request later completes that row in place,
// below a cut the cursor has passed. A read that returns it while processing sets it aside (see
// UsageTotals.add), so settling reads it again by id once it is final, ids and all.
func usageRowCondition(source usageSource) string {
	if !source.processingUnattributed {
		return usageAttributed
	}
	return "(" + usageAttributed + " OR status = '" + processingStatus + "')"
}

// ReadUsageRows implements UsageCutReader.
func (s *RDBLogStore) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	source, err := usageSourceOf(table)
	if err != nil {
		return nil, 0, err
	}
	if s.db.Dialector.Name() == "clickhouse" {
		return s.readClickHouseUsageRows(ctx, source, after, upTo, since)
	}
	if upTo <= after {
		return nil, upTo, nil
	}
	// The span is capped before it is added, so a cursor near the top of bigint cannot wrap.
	reached := after + min(UsageChunkSpan, upTo-after)
	column, err := s.insertOrderColumn()
	if err != nil {
		return nil, 0, err
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s > ? AND %s <= ? AND %s", s.usageSelect(source), table, column, column, usageRowCondition(source))
	args := []any{after, reached}
	query, args = s.sinceCondition(query, args, since)
	rows, err := s.scanUsageRows(ctx, source, query+" ORDER BY "+column, args)
	if err != nil || len(rows) > 0 || reached >= upTo {
		return rows, reached, err
	}
	// An empty chunk may open a gap in the numbers, such as a sequence moved forward by hand or a restore
	// leaves, or a run of rows the read skips, such as the ones older than since on a first catch-up. One
	// query finds the next row the read would return, under the same conditions, so either costs one query,
	// not one per UsageChunkSpan numbers.
	probe := fmt.Sprintf("SELECT min(%s) FROM %s WHERE %s > ? AND %s <= ? AND %s", column, table, column, column, usageRowCondition(source))
	probeArgs := []any{reached, upTo}
	probe, probeArgs = s.sinceCondition(probe, probeArgs, since)
	var next sql.NullInt64
	if err := s.db.WithContext(ctx).Raw(probe, probeArgs...).Row().Scan(&next); err != nil {
		return nil, 0, fmt.Errorf("failed to find the next %s row: %w", table, err)
	}
	if !next.Valid {
		return nil, upTo, nil
	}
	return nil, next.Int64 - 1, nil
}

// ReadUnnumberedUsageRows implements UsageCutReader. SQLite numbers every row by its rowid, so it has none.
// Each read is one page of the (timestamp, id) order, which keeps the read bounded by the timestamp index or
// sort key however many rows there are.
//
// On PostgreSQL the rows with no number are the ones written before the column existed: every insert after
// the migration takes a number from the column default, an older gateway's included. A table whose default
// went missing also gets rows with no number, and they are read here the same way, so the repairs of
// ErrUsageSequenceMissing and ErrUsageSequenceNotDefault leave them as they are. They sort together under NULL
// in the btree on (inc_number, timestamp, id), so each page is one walk of that part of the index from the
// key after, however many numbered rows the table holds. A row comparison, not the expanded condition, lets
// PostgreSQL start the walk at the key.
//
// Known gap: an update re-inserts a ClickHouse row, and the insert writes inc_number only when it is set (the
// column is `default:(-);<-:create`), so updating a row from before the column existed gives it a new number.
// A sync whose windows reach back to that row and that already read it here then counts it again at that
// number.
func (s *RDBLogStore) ReadUnnumberedUsageRows(ctx context.Context, table string, since time.Time, after UsageRowKey) ([]UsageRow, error) {
	source, err := usageSourceOf(table)
	if err != nil {
		return nil, err
	}
	switch s.db.Dialector.Name() {
	case "clickhouse":
		// The rows written before inc_number was added read as NULL (see clickhouseAddIncNumber). The scan is
		// bounded by the timestamp sort key, from since. A bare IS NULL is not used: ClickHouse rewrites it to
		// the column's null map, which a part written before the column existed fills as not null, so those
		// rows would match neither IS NULL nor a number range. ifNull evaluates the column itself. The pages move
		// a key forward, which is safe because CheckUsageIndexes holds the sync until every such row is
		// readable (see clickHouseUnnumberedSettled).
		query := fmt.Sprintf("SELECT %s FROM %s WHERE ifNull(inc_number, -1) = -1 AND %s", s.usageSelect(source), table, usageRowCondition(source))
		query, args := s.sinceCondition(query, nil, since)
		query, args = s.afterKeyCondition(query, args, after)
		return s.scanUsageRows(ctx, source, query+fmt.Sprintf(" ORDER BY timestamp, id LIMIT %d", UsageChunkSpan), args)
	case "postgres":
	default:
		return nil, nil
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE inc_number IS NULL AND %s", s.usageSelect(source), table, usageRowCondition(source))
	query, args := s.sinceCondition(query, nil, since)
	if after != (UsageRowKey{}) {
		query, args = query+" AND (timestamp, id) > (?, ?)", append(args, after.Timestamp, after.ID)
	}
	return s.scanUsageRows(ctx, source, query+fmt.Sprintf(" ORDER BY timestamp, id LIMIT %d", UsageChunkSpan), args)
}

// afterKeyCondition keeps the ClickHouse rows that come after the key in (timestamp, id) order. The zero key
// keeps all. The bound is written out rather than as a row comparison, so the timestamp sort key bounds it.
// The driver binds a time.Time as whole seconds, so the key goes as epoch nanoseconds, which hold any precision
// the column has.
func (s *RDBLogStore) afterKeyCondition(query string, args []any, after UsageRowKey) (string, []any) {
	if after == (UsageRowKey{}) {
		return query, args
	}
	nanos := after.Timestamp.UnixNano()
	return query + " AND (timestamp > fromUnixTimestamp64Nano(?) OR (timestamp = fromUnixTimestamp64Nano(?) AND id > ?))",
		append(args, nanos, nanos, after.ID)
}

// ReadUsageRowsByID implements UsageCutReader.
func (s *RDBLogStore) ReadUsageRowsByID(ctx context.Context, table string, ids []string) ([]UsageRow, error) {
	source, err := usageSourceOf(table)
	if err != nil {
		return nil, err
	}
	clickhouse := s.db.Dialector.Name() == "clickhouse"
	var offset int64
	if clickhouse {
		// The version is read too, so a row that settles final after its counter was retired can be put on the
		// right side of the counter's cut (see UsageTotals.settleProcessing).
		if offset, err = s.clickHouseSnowflakeOffset(ctx); err != nil {
			return nil, err
		}
	}
	var out []UsageRow
	for start := 0; start < len(ids); start += usageByIDChunk {
		chunk := ids[start:min(start+usageByIDChunk, len(ids))]
		if !clickhouse {
			rows, err := s.scanUsageRows(ctx, source, fmt.Sprintf("SELECT %s FROM %s WHERE id IN ?", s.usageSelect(source), table), []any{chunk})
			if err != nil {
				return nil, err
			}
			out = append(out, rows...)
			continue
		}
		var records []usageRecord
		query := fmt.Sprintf("SELECT %s, %s FROM %s WHERE id IN ?", s.usageSelect(source), clickHouseUsageExtra, table)
		if err := s.db.WithContext(ctx).Raw(query, chunk).Scan(&records).Error; err != nil {
			return nil, fmt.Errorf("failed to read %s usage rows: %w", source.table, err)
		}
		for _, record := range records {
			out = append(out, clickHouseUsageRow(source, record, offset))
		}
	}
	return out, nil
}

// CountUsageRows implements UsageCutReader. It counts the rows the reads return, processing rows with no ids
// included (see usageRowCondition), so a progress total matches Rows. The count is bounded by the timestamp,
// which is the sort key on ClickHouse and indexed on PostgreSQL, so it reads only the range the usage read
// itself covers.
func (s *RDBLogStore) CountUsageRows(ctx context.Context, table string, since time.Time) (int64, error) {
	source, err := usageSourceOf(table)
	if err != nil {
		return 0, err
	}
	query, args := s.sinceCondition(fmt.Sprintf("SELECT count(*) FROM %s WHERE %s", source.table, usageRowCondition(source)), nil, since)
	var count int64
	if err := s.db.WithContext(ctx).Raw(query, args...).Scan(&count).Error; err != nil {
		return 0, fmt.Errorf("failed to count %s usage rows: %w", source.table, err)
	}
	return count, nil
}

// clickHouseSkew bounds how far the clocks of the gateways that stamp timestamp and the ClickHouse server
// that stamps inc_number may differ.
const clickHouseSkew = time.Minute

// ClickHouseChunkWindow is how much insert time one ClickHouse usage query covers first, as a span of
// snowflake numbers. inc_number is not in the sort key, so a query is bounded by a number span, which the
// minmax index on inc_number turns into the few granules written in that span. Without the bound every chunk
// would scan the whole table. A read that finds few rows doubles the span for its next query, up to
// clickHouseMaxChunkWindow, so quiet hours cost a few queries rather than one per minute.
var ClickHouseChunkWindow = time.Minute

// clickHouseMaxChunkWindow caps the span one query covers.
const clickHouseMaxChunkWindow = 6 * time.Hour

// readClickHouseUsageRows is ReadUsageRows on ClickHouse. Snowflake numbers are not dense, so a read covers at
// most ClickHouseChunkWindow of insert time, and at most UsageChunkSpan rows of it in number order, continuing
// from the last row of a full chunk. It starts no lower than the number of since, less clickHouseSkew: a row
// is inserted after its timestamp, so a row of the window has a higher number. The timestamp bounds, the sort
// key, prune the partitions and granules outside the read.
func (s *RDBLogStore) readClickHouseUsageRows(ctx context.Context, source usageSource, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	offset, err := s.clickHouseSnowflakeOffset(ctx)
	if err != nil {
		return nil, 0, err
	}
	if !since.IsZero() {
		after = max(after, clickHouseSinceFloor(since, offset))
	} else if after == 0 {
		// No window start: begin below the lowest number, not at the snowflake epoch. A table with no
		// numbered row has nothing to read up to the cut, so the read ends there instead of walking every
		// window from the epoch.
		var lowest int64
		if err := s.db.WithContext(ctx).Raw(fmt.Sprintf("SELECT ifNull(min(inc_number), 0) FROM %s", source.table)).Scan(&lowest).Error; err != nil {
			return nil, 0, fmt.Errorf("failed to find the first %s row: %w", source.table, err)
		}
		if lowest == 0 {
			return nil, upTo, nil
		}
		after = lowest - 1
	}
	if upTo <= after {
		return nil, upTo, nil
	}
	var rows []UsageRow
	window := ClickHouseChunkWindow
	for {
		end := min(upTo, after+window.Milliseconds()<<22)
		limit := UsageChunkSpan - int64(len(rows))
		query := fmt.Sprintf("SELECT %s, %s FROM %s WHERE inc_number > ? AND inc_number <= ? AND %s AND timestamp <= fromUnixTimestamp64Milli(?)",
			s.usageSelect(source), clickHouseUsageExtra, source.table, usageRowCondition(source))
		args := []any{after, end, end>>22 - offset + clickHouseSkew.Milliseconds()}
		query, args = s.sinceCondition(query, args, since)
		// The store's connection reads with FINAL, which ignores skip indexes unless told otherwise. Using
		// the index is safe here: a re-insert keeps inc_number, so every version of a row lies in the same
		// number range and FINAL still sees them all.
		query += fmt.Sprintf(" ORDER BY inc_number LIMIT %d SETTINGS use_skip_indexes_if_final = 1", limit)
		var records []usageRecord
		if err := s.db.WithContext(ctx).Raw(query, args...).Scan(&records).Error; err != nil {
			return nil, 0, fmt.Errorf("failed to read %s usage rows: %w", source.table, err)
		}
		if int64(len(records)) == limit {
			// Two replicas can give rows the same number, and the next read starts above the number this one
			// reached. So a full chunk leaves out the rows of its last number and reaches just below it, and
			// the next read takes them together. A chunk that would be left empty keeps them.
			last := records[len(records)-1].IncNumber
			reached := last
			if records[0].IncNumber != last || len(rows) > 0 {
				for records[len(records)-1].IncNumber == last {
					records = records[:len(records)-1]
					if len(records) == 0 {
						break
					}
				}
				reached = last - 1
			}
			for _, record := range records {
				rows = append(rows, clickHouseUsageRow(source, record, offset))
			}
			return rows, reached, nil
		}
		for _, record := range records {
			rows = append(rows, clickHouseUsageRow(source, record, offset))
		}
		// The span is read whole. Stop at the cut, or once the chunk holds a fair share of rows; otherwise
		// read on with a wider span.
		if end == upTo || (len(rows) > 0 && int64(len(rows)) >= UsageChunkSpan/4) {
			return rows, end, nil
		}
		after = end
		window = min(2*window, clickHouseMaxChunkWindow)
	}
}

// clickHouseSnowflakeOffsetSamples is how many times clickHouseSnowflakeOffset samples the clock.
const clickHouseSnowflakeOffsetSamples = 3

// clickHouseSnowflakeOffset returns what turns unix milliseconds into snowflake milliseconds on the server's
// clock, whatever epoch the server's version uses. The generator runs ahead of the clock by one millisecond for
// every 4096 ids it makes in one, so a single sample during a burst of inserts carries that lead. The offset is
// the smallest of a few samples, taken once and kept for the store's life: every read converts versions and end
// times on the same basis, so whether a row falls before or after a saved cut never changes between reads.
func (s *RDBLogStore) clickHouseSnowflakeOffset(ctx context.Context) (int64, error) {
	s.snowflakeOffsetMu.Lock()
	defer s.snowflakeOffsetMu.Unlock()
	if s.snowflakeOffsetKnown {
		return s.snowflakeOffset, nil
	}
	var offset int64
	for i := range clickHouseSnowflakeOffsetSamples {
		var clock struct {
			Snowflake int64
			Millis    int64
		}
		if err := s.db.WithContext(ctx).Raw("SELECT toInt64(generateSnowflakeID()) AS snowflake, toUnixTimestamp64Milli(now64(3)) AS millis").Scan(&clock).Error; err != nil {
			return 0, fmt.Errorf("failed to read the ClickHouse clock: %w", err)
		}
		if sample := clock.Snowflake>>22 - clock.Millis; i == 0 || sample < offset {
			offset = sample
		}
	}
	s.snowflakeOffset, s.snowflakeOffsetKnown = offset, true
	return offset, nil
}

// clickHouseSinceFloor is the exclusive floor of a read of the rows timestamped from since: just below the
// first number of the millisecond clickHouseSkew before since, on the snowflake clock that offset gives, so
// every row numbered in that millisecond is above it, whatever its low 22 bits.
func clickHouseSinceFloor(since time.Time, offset int64) int64 {
	return (since.Add(-clickHouseSkew).UnixMilli()+offset)<<22 - 1
}

// clickHouseUsageRow is usageSourceRow for a row of the ClickHouse read, with its end time moved
// onto the snowflake clock by offset, as readClickHouseUsageRows finds it.
func clickHouseUsageRow(source usageSource, record usageRecord, offset int64) UsageRow {
	row := usageSourceRow(source, record)
	row.End = record.EndMillis + offset
	return row
}

// insertOrderColumn is the column that numbers rows in insert order: inc_number on PostgreSQL, the rowid on SQLite.
func (s *RDBLogStore) insertOrderColumn() (string, error) {
	switch s.db.Dialector.Name() {
	case "postgres":
		return "inc_number", nil
	case "sqlite":
		return "rowid", nil
	}
	return "", ErrUsageCutUnsupported
}

// sinceCondition adds the timestamp bound on PostgreSQL and ClickHouse, where it spares the rows of windows that began later.
// SQLite keeps timestamps as text in whatever offset the writer had, so the caller's per-counter check alone is exact there.
func (s *RDBLogStore) sinceCondition(query string, args []any, since time.Time) (string, []any) {
	if since.IsZero() {
		return query, args
	}
	switch s.db.Dialector.Name() {
	case "postgres":
		return query + " AND timestamp >= ?", append(args, since)
	case "clickhouse":
		// The ClickHouse driver binds a time.Time as whole seconds, so the bound goes as epoch milliseconds.
		return query + " AND timestamp >= fromUnixTimestamp64Milli(?)", append(args, since.UnixMilli())
	}
	return query, args
}

// scanUsageRows runs a usage query and applies the table's usage rules to each row.
func (s *RDBLogStore) scanUsageRows(ctx context.Context, source usageSource, query string, args []any) ([]UsageRow, error) {
	var records []usageRecord
	if err := s.db.WithContext(ctx).Raw(query, args...).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("failed to read %s usage rows: %w", source.table, err)
	}
	rows := make([]UsageRow, len(records))
	for i, record := range records {
		rows[i] = usageSourceRow(source, record)
	}
	return rows, nil
}

// usageSourceRow applies the usage rules of a source to one row. They follow what governance charges
// (tracker.go UpdateUsage, fed by the post hooks of plugins/governance), per source:
//   - logs: cost and tokens are charged for a request that succeeded and for a failed or cancelled one the
//     provider still billed, and the logging plugin writes that billed cost and those tokens on the row, so
//     every row counts, whatever its status. A request counts for success only. A row marked
//     MetadataSkipRequests (an interaction settlement) counts no request, and a row marked MetadataSkipTokens
//     (a read of a stored run) counts no tokens. A row the gateway cache answered (cache_debug.cache_hit)
//     counts a request and its cost but no tokens: its usage is replayed, and no provider ran. A rate limit
//     that leaves prompt cache reads out is charged a row's tokens less its cached reads, so both are read
//     (see UsageRow.valueFor).
//   - mcp_tool_logs: a tool call is counted and costed on success only. A failed call is charged nothing,
//     and its row carries no cost.
//   - relay_logs: every reply counts one request, success or not, and carries its cost. Governance records
//     the ids only for a reply, so a row with ids is a counted reply. A job settlement row adds cost and no
//     request. No tokens.
//
// Known gaps, where a row cannot say what governance did: a fallback chain charges each attempt but logs
// one row, and a live session counts its first unit only and logs one row. Rows written before the markers
// existed carry none, so a sync whose windows reach back before the upgrade counts each job settlement from
// then as a request, and each stored-run read from then for its tokens. A change to what governance
// charges needs the same change here.
func usageSourceRow(source usageSource, record usageRecord) UsageRow {
	row := UsageRow{
		Table:        source.table,
		ID:           record.ID,
		Timestamp:    record.Timestamp,
		Processing:   record.Status == processingStatus,
		Number:       record.IncNumber,
		BudgetIDs:    distinctIDs(record.BudgetIDs),
		RateLimitIDs: distinctIDs(record.RateLimitIDs),
	}
	if row.Processing {
		return row
	}
	row.Cost = record.Cost
	if source.hasTokens && record.SkipTokens == 0 && record.CacheHit == 0 {
		row.Tokens, row.CachedReads = record.TotalTokens, record.CachedReadTokens
	}
	if record.IsRequest == 1 && record.SkipRequests == 0 {
		row.Requests = 1
	}
	return row
}

// valueFor is what the row adds to a counter of a kind. A token counter that leaves cached reads out gets the
// row's tokens less its cached reads, never below zero, the way governance charges a request.
func (r *UsageRow) valueFor(kind UsageKind, excludeCachedReads bool) float64 {
	switch kind {
	case UsageBudget:
		return r.Cost
	case UsageRateLimitTokens:
		if excludeCachedReads && r.CachedReads > 0 {
			return float64(max(r.Tokens-r.CachedReads, 0))
		}
		return float64(r.Tokens)
	}
	return float64(r.Requests)
}

// distinctIDs parses a JSON list of ids and drops repeats, so a row naming one counter twice counts once.
func distinctIDs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var ids []string
	if err := sonic.UnmarshalString(raw, &ids); err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if _, dup := seen[id]; dup || id == "" {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
