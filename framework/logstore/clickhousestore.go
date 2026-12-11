package logstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// ClickHouseLogStore is a LogStore backed by ClickHouse. It embeds *RDBLogStore
// to reuse the (dialect-aware) analytics/read path and overrides only the
// methods ClickHouse cannot satisfy through plain GORM:
//
//   - inserts that relied on ON CONFLICT DO NOTHING (ClickHouse has no upsert;
//     idempotency comes from ReplacingMergeTree dedup + the connection-level
//     `final = 1` setting, so a plain INSERT is correct),
//   - row updates (ClickHouse has no cheap UPDATE; we read-modify-write and
//     re-insert, letting the `ver` DEFAULT now64() column make the newest
//     insert win on merge - see clickhousemigrate.go),
//   - every delete. The GORM ClickHouse driver rewrites Delete() into
//     `ALTER TABLE ... DELETE`, a heavyweight mutation that rewrites every
//     column of every part holding a matching row and leaves the old copy on
//     disk for old_parts_lifetime (#7098). All deletes here go through
//     chLightweightDelete, a raw `DELETE FROM ... WHERE` that only writes the
//     _row_exists mask. Never call GORM Delete() on this store.
//
// Table TTL (logs_store.retention_days) is the primary retention mechanism and
// is reconciled on every startup (clickhouseReconcileTTL); the LogsCleaner
// sweep is a single lightweight delete per run.
type ClickHouseLogStore struct {
	*RDBLogStore
	// cluster is the optional ON CLUSTER name (empty = single-node). Retained
	// for future cluster-aware DDL.
	cluster string
	// rmwLocks serializes read-modify-write cycles per row key within this
	// process. Because updates re-insert the whole row, two concurrent updaters
	// of the same id (e.g. the completion writer setting status/cost while a
	// reconcile patches the output) would otherwise both read the same base
	// row and the higher `ver` would silently drop the other's patch. The
	// has_object flip is a mutation, not a re-insert, and takes no lock (see
	// MarkHasObject). Cross-pod races are not covered, but a given request id
	// is only mutated by the pod that processed it.
	rmwLocks [chRMWShards]sync.Mutex
	// warpQuorumMu is this process's half of warpQuorumWrite.
	warpQuorumMu sync.Mutex
	// locker serializes Warp history and user agent mapping writes across
	// instances; rmwLocks only covers this process. Nil means single-instance
	// behaviour. Set once at startup, before any such write, so it is read
	// without synchronization.
	locker                 DistributedLocker
	idLookupIgnoredIndexes string                  // non-id skip indexes on the id-read tables; see idLookupContext
	idLookupSkipIndexes    bool                    // false when that list could not be read, so id reads never use skip indexes under FINAL
	rmwBudgetRefused       atomic.Bool             // the server's settings constraints refused max_execution_time; see rmwRead
	markMonthly            [len(chMarkTables)]bool // the table is partitioned by toYYYYMM(timestamp), read at startup; see markPartition
	retentionCutoffs       sync.Map                // table -> cutoff of its last retention delete; see chRetentionDelete
}

// warpHistoryLockKey is the shared lock for one owner's Warp history. Hashed
// because owner ids carry opaque JWT subjects of any length, and the lock table
// caps keys at 255 characters.
func warpHistoryLockKey(ownerID string) string {
	sum := sha256.Sum256([]byte(ownerID))
	return "warp_history:" + hex.EncodeToString(sum[:])
}

// userAgentMappingLockKey is the shared lock for one user agent mapping, hashed
// because the id comes from the request path and the lock table caps keys at
// 255 characters.
func userAgentMappingLockKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "user_agent_mapping:" + hex.EncodeToString(sum[:])
}

// SetDistributedLocker gives the Warp history and user agent mapping writes a
// lock every instance sharing this ClickHouse honours.
func (s *ClickHouseLogStore) SetDistributedLocker(locker DistributedLocker) {
	s.locker = locker
}

// lockShared takes the shared lock for key, or does nothing without a locker.
// The returned context is cancelled if the lock is lost mid-write.
func (s *ClickHouseLogStore) lockShared(ctx context.Context, key string) (context.Context, func(), error) {
	if s.locker == nil {
		return ctx, func() {}, nil
	}
	return s.locker.Acquire(ctx, key)
}

// lockWarpOwner takes the owner's shared Warp history lock, or does nothing
// without a locker. Per owner rather than per thread: every Warp write but the
// age sweep already carries the owner, and the prune touches up to a batch of
// threads that one lock covers where a lock per thread would not. It is always
// taken before rmwLocks, so the two cannot deadlock against each other.
//
// The returned context is the one to write on: it is cancelled if the lock is
// lost mid-write, so the write stops rather than finishing unprotected.
func (s *ClickHouseLogStore) lockWarpOwner(ctx context.Context, ownerID string) (context.Context, func(), error) {
	held, release, err := s.lockShared(ctx, warpHistoryLockKey(ownerID))
	if err != nil {
		return nil, nil, fmt.Errorf("acquire warp history lock: %w", err)
	}
	return held, release, nil
}

// chRMWShards is the number of RMW lock shards; keys are hashed onto them.
const chRMWShards = 128

// chRMWBatchChunk bounds how many rows a single batch insert locks at once.
// A batch is written under lockRMWBatch across two network round trips (the
// existence filter, then the insert). With the default MaxBatchSize of 1000
// against 128 shards, one unchunked batch locks effectively every shard, so it
// behaves as a global lock and stalls every concurrent Update — the object-storage
// upload workers and deferred-usage updaters in particular. Chunking keeps the
// held-shard set small enough that those callers interleave.
const chRMWBatchChunk = 128

// forEachRMWChunk applies fn to successive slices of at most chRMWBatchChunk
// entries, stopping at the first error.
func forEachRMWChunk[T any](entries []T, fn func([]T) error) error {
	for start := 0; start < len(entries); start += chRMWBatchChunk {
		end := min(start+chRMWBatchChunk, len(entries))
		if err := fn(entries[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func chRMWShard(table, id string) int {
	h := fnv.New32a()
	h.Write([]byte(table))
	h.Write([]byte{0})
	h.Write([]byte(id))
	return int(h.Sum32() % chRMWShards)
}

// lockRMW locks the shard for a single row key and returns the unlock func.
func (s *ClickHouseLogStore) lockRMW(table, id string) func() {
	mu := &s.rmwLocks[chRMWShard(table, id)]
	mu.Lock()
	return mu.Unlock
}

// lockRMWBatch locks the distinct shards covering a set of row keys in
// ascending shard order (so concurrent batch lockers cannot deadlock) and
// returns the unlock func.
func (s *ClickHouseLogStore) lockRMWBatch(table string, ids []string) func() {
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		seen[chRMWShard(table, id)] = struct{}{}
	}
	shards := make([]int, 0, len(seen))
	for sh := range seen {
		shards = append(shards, sh)
	}
	sort.Ints(shards)
	for _, sh := range shards {
		s.rmwLocks[sh].Lock()
	}
	return func() {
		for i := len(shards) - 1; i >= 0; i-- {
			s.rmwLocks[shards[i]].Unlock()
		}
	}
}

// chSchemaCache is a shared GORM schema parse cache reused across RMW calls.
var chSchemaCache sync.Map

func chParseSchema(db *gorm.DB, model interface{}) (*schema.Schema, error) {
	return schema.Parse(model, &chSchemaCache, db.NamingStrategy)
}

// chImmutableColumns are the ReplacingMergeTree dedup key columns (the tables'
// ORDER BY is `(timestamp, id)` / `id` - see clickhousemigrate.go). Updates must
// never rewrite them: a reinserted row with a different key value would be a
// new logical row instead of replacing the old one, so the helpers below skip
// them the same way a SQL UPDATE never rewrites its WHERE key.
var chImmutableColumns = map[string]struct{}{
	"id":         {},
	"timestamp":  {},
	"inc_number": {}, // DB-assigned monotonic insert-order number; must survive re-inserts
}

// chApplyUpdateMap applies a column->value map onto a struct pointer using the
// GORM schema field setters (which handle pointer / typed conversions).
// Dedup key columns are skipped.
func chApplyUpdateMap(ctx context.Context, st *schema.Schema, dest reflect.Value, updates map[string]interface{}) error {
	for col, val := range updates {
		if _, immutable := chImmutableColumns[col]; immutable {
			continue
		}
		f, ok := st.FieldsByDBName[col]
		if !ok {
			continue
		}
		if err := f.Set(ctx, dest, val); err != nil {
			return fmt.Errorf("clickhouse: set column %s: %w", col, err)
		}
	}
	return nil
}

// chApplyStructUpdate overlays the non-zero fields of src onto dest, mirroring
// GORM's Updates(struct) semantics (zero-valued fields are not written).
// Dedup key columns are skipped.
func chApplyStructUpdate(ctx context.Context, st *schema.Schema, dest, src reflect.Value) error {
	for _, f := range st.Fields {
		if f.DBName == "" {
			continue
		}
		if _, immutable := chImmutableColumns[f.DBName]; immutable {
			continue
		}
		val, isZero := f.ValueOf(ctx, src)
		if isZero {
			continue
		}
		if err := f.Set(ctx, dest, val); err != nil {
			return fmt.Errorf("clickhouse: set column %s: %w", f.DBName, err)
		}
	}
	return nil
}

// chReinsert re-inserts a (possibly patched) row with hooks skipped so the
// BeforeCreate serialization does not clobber already-serialized base columns.
// The omitted `ver` column defaults to now64(), so this insert supersedes the
// prior version on the next ReplacingMergeTree merge (and immediately under
// `final = 1` reads).
func (s *ClickHouseLogStore) chReinsert(ctx context.Context, v interface{}) error {
	return s.db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true}).Create(v).Error
}

// --- Inserts (existence check first; RMT dedup is last-write-wins) ---

// ReplacingMergeTree keeps the row with the HIGHEST `ver`, so a duplicate
// INSERT would *replace* the existing row instead of being a no-op like the
// SQL stores' ON CONFLICT DO NOTHING. That inverts CreateIfNotExists
// semantics: a retried "processing" insert arriving after the completion
// update (and after the hybrid store's has_object flip) would resurrect the
// stale row and silently drop status/cost/has_object. The methods below
// therefore check existence under the RMW shard locks and insert only rows
// whose id is not already present.

// chFilterMissing returns the entries whose id is not present in table,
// skipping nil entries and duplicate ids within the batch (first occurrence
// wins, matching ON CONFLICT DO NOTHING). Must be called under the RMW locks
// covering ids so a concurrent Update re-insert cannot interleave.
//
// When every entry carries a non-zero timestamp, the lookup is bounded to the
// batch's [min, max] timestamp range so it prunes granules via the
// (timestamp, id) primary key instead of scanning the id column. This is safe
// because retried creates reuse the original entry (same timestamp), and the
// tables' dedup key is (timestamp, id) anyway - a same-id row at a different
// timestamp would be a distinct logical row regardless of this check.
//
// The window is per-call, so it cannot see a row an earlier chunk of the same
// logical batch inserted at a different timestamp. Chunked callers therefore
// carry their own batch-wide seen-id set and never hand the same id to two
// calls; this function's duplicate skipping only covers one call's entries.
func chFilterMissing[T any](ctx context.Context, s *ClickHouseLogStore, table string, entries []*T, idOf func(*T) string, tsOf func(*T) time.Time) ([]*T, error) {
	ids := make([]string, 0, len(entries))
	var minTS, maxTS time.Time
	boundable := true
	for _, e := range entries {
		if e == nil {
			continue
		}
		ids = append(ids, idOf(e))
		ts := tsOf(e)
		if ts.IsZero() {
			boundable = false
			continue
		}
		if minTS.IsZero() || ts.Before(minTS) {
			minTS = ts
		}
		if maxTS.IsZero() || ts.After(maxTS) {
			maxTS = ts
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var existing []string
	if err := s.rmwRead(ctx, false, func(readCtx context.Context) error {
		q := s.db.WithContext(readCtx).Table(table).Where("id IN ?", ids)
		if boundable {
			// Bind epoch millis, not time.Time: the GORM ClickHouse driver formats
			// time args as toDateTime('...') at SECONDS precision, silently dropping
			// the sub-second part - a BETWEEN on the raw values would miss every row
			// whose DateTime64(3) timestamp has a non-zero millisecond component.
			q = q.Where("timestamp BETWEEN fromUnixTimestamp64Milli(?) AND fromUnixTimestamp64Milli(?)", minTS.UnixMilli(), maxTS.UnixMilli())
		}
		existing = existing[:0]
		return q.Pluck("id", &existing).Error
	}); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(existing))
	for _, id := range existing {
		seen[id] = struct{}{}
	}
	missing := make([]*T, 0, len(entries))
	for _, e := range entries {
		if e == nil {
			continue
		}
		id := idOf(e)
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		missing = append(missing, e)
	}
	return missing, nil
}

// CreateIfNotExists inserts a log entry only when no row with the same id
// exists (see the semantics note above).
func (s *ClickHouseLogStore) CreateIfNotExists(ctx context.Context, entry *Log) error {
	if entry == nil {
		return fmt.Errorf("log entry is nil")
	}
	defer s.lockRMW("logs", entry.ID)()
	missing, err := chFilterMissing(ctx, s, "logs", []*Log{entry}, func(l *Log) string { return l.ID }, func(l *Log) time.Time { return l.Timestamp })
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	// Omit inc_number so ClickHouse's DEFAULT generateSnowflakeID() fires.
	return s.db.WithContext(ctx).Omit("inc_number").Create(entry).Error
}

// BatchCreateIfNotExists inserts the log entries whose ids are not already
// present. See CreateIfNotExists.
func (s *ClickHouseLogStore) BatchCreateIfNotExists(ctx context.Context, entries []*Log) error {
	if len(entries) == 0 {
		return nil
	}
	// Batch-wide, not chunk-local: chFilterMissing bounds its existence probe to
	// the chunk's timestamp window, so a repeat id carrying a different timestamp
	// in a later chunk would miss the row an earlier chunk inserted. Dedup on id
	// alone across the whole batch to match the SQL stores' ON CONFLICT (id) DO
	// NOTHING and keep the result independent of where chunk boundaries fall.
	seen := make(map[string]struct{}, len(entries))
	return forEachRMWChunk(entries, func(chunk []*Log) error {
		fresh := make([]*Log, 0, len(chunk))
		ids := make([]string, 0, len(chunk))
		for _, e := range chunk {
			if e == nil {
				continue
			}
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			fresh = append(fresh, e)
			ids = append(ids, e.ID)
		}
		if len(fresh) == 0 {
			return nil
		}
		defer s.lockRMWBatch("logs", ids)()
		missing, err := chFilterMissing(ctx, s, "logs", fresh, func(l *Log) string { return l.ID }, func(l *Log) time.Time { return l.Timestamp })
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		// Omit inc_number so ClickHouse's DEFAULT generateSnowflakeID() fires.
		return s.db.WithContext(ctx).Omit("inc_number").Create(&missing).Error
	})
}

// BatchCreateAgentLogsIfNotExists inserts Agent records whose IDs are absent and returns the inserted IDs.
func (s *ClickHouseLogStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*AgentLog) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(entries))
	inserted := make([]string, 0, len(entries))
	err := forEachRMWChunk(entries, func(chunk []*AgentLog) error {
		fresh := make([]*AgentLog, 0, len(chunk))
		ids := make([]string, 0, len(chunk))
		for _, entry := range chunk {
			if entry == nil {
				continue
			}
			if _, ok := seen[entry.ID]; ok {
				continue
			}
			seen[entry.ID] = struct{}{}
			fresh = append(fresh, entry)
			ids = append(ids, entry.ID)
		}
		if len(fresh) == 0 {
			return nil
		}
		defer s.lockRMWBatch("agent_logs", ids)()
		missing, err := chFilterMissing(ctx, s, "agent_logs", fresh, func(l *AgentLog) string { return l.ID }, func(l *AgentLog) time.Time { return l.Timestamp })
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		if err := s.db.WithContext(ctx).Create(&missing).Error; err != nil {
			return err
		}
		for _, entry := range missing {
			inserted = append(inserted, entry.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// ReconcileAgentCorrelation uses ClickHouse's existing read-modify-reinsert update
// model. Reinserted rows keep their immutable key and receive a newer version.
func (s *ClickHouseLogStore) ReconcileAgentCorrelation(ctx context.Context, entries []*AgentLog) error {
	// Correlation scans must not load payload columns. A stream can have many
	// large event bodies, while only rows missing identifiers need rewriting.
	const correlationColumns = "id, timestamp, task_id, context_id"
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

	for key := range requestKeys {
		var rows []AgentLog
		if err := s.db.WithContext(ctx).Select(correlationColumns).Where("agent_name = ? AND request_id = ?", key.agent, key.id).Order("timestamp, id").Find(&rows).Error; err != nil {
			return err
		}
		ids := make([]string, 0, len(rows))
		complete := true
		for i := range rows {
			ids = append(ids, rows[i].ID)
			if rows[i].TaskID == nil || *rows[i].TaskID == "" || rows[i].ContextID == nil || *rows[i].ContextID == "" {
				complete = false
			}
			if rows[i].TaskID != nil && *rows[i].TaskID != "" {
				taskKeys[correlationKey{agent: key.agent, id: *rows[i].TaskID}] = struct{}{}
			}
		}
		if complete {
			continue
		}
		unlock := s.lockRMWBatch("agent_logs", ids)
		if err := s.db.WithContext(ctx).Select(correlationColumns).Where("agent_name = ? AND request_id = ?", key.agent, key.id).Order("timestamp, id").Find(&rows).Error; err != nil {
			unlock()
			return err
		}
		var taskID, contextID *string
		for i := range rows {
			if taskID == nil && rows[i].TaskID != nil && *rows[i].TaskID != "" {
				taskID = rows[i].TaskID
			}
			if contextID == nil && rows[i].ContextID != nil && *rows[i].ContextID != "" {
				contextID = rows[i].ContextID
			}
		}
		for i := range rows {
			changed := false
			if (rows[i].TaskID == nil || *rows[i].TaskID == "") && taskID != nil {
				rows[i].TaskID = taskID
				changed = true
			}
			if (rows[i].ContextID == nil || *rows[i].ContextID == "") && contextID != nil {
				rows[i].ContextID = contextID
				changed = true
			}
			if changed {
				// Reinsert the current full row, not the metadata projection, so
				// serialized content and concurrent object-storage updates survive.
				var full AgentLog
				if err := s.db.WithContext(ctx).Where("id = ? AND timestamp = fromUnixTimestamp64Milli(?)", rows[i].ID, rows[i].Timestamp.UnixMilli()).First(&full).Error; err != nil {
					unlock()
					return err
				}
				changed = false
				if (full.TaskID == nil || *full.TaskID == "") && rows[i].TaskID != nil && *rows[i].TaskID != "" {
					full.TaskID = rows[i].TaskID
					changed = true
				}
				if (full.ContextID == nil || *full.ContextID == "") && rows[i].ContextID != nil && *rows[i].ContextID != "" {
					full.ContextID = rows[i].ContextID
					changed = true
				}
				if changed {
					if err := s.chReinsert(ctx, &full); err != nil {
						unlock()
						return err
					}
				}
			}
			if rows[i].TaskID != nil && *rows[i].TaskID != "" {
				taskKeys[correlationKey{agent: key.agent, id: *rows[i].TaskID}] = struct{}{}
			}
		}
		unlock()
	}

	for key := range taskKeys {
		var rows []AgentLog
		if err := s.db.WithContext(ctx).Select(correlationColumns).Where("agent_name = ? AND task_id = ?", key.agent, key.id).Find(&rows).Error; err != nil {
			return err
		}
		ids := make([]string, 0, len(rows))
		complete := true
		for i := range rows {
			ids = append(ids, rows[i].ID)
			if rows[i].ContextID == nil || *rows[i].ContextID == "" {
				complete = false
			}
		}
		if complete {
			continue
		}
		unlock := s.lockRMWBatch("agent_logs", ids)
		if err := s.db.WithContext(ctx).Select(correlationColumns).Where("agent_name = ? AND task_id = ?", key.agent, key.id).Find(&rows).Error; err != nil {
			unlock()
			return err
		}
		var contextID *string
		for i := range rows {
			if rows[i].ContextID != nil && *rows[i].ContextID != "" {
				contextID = rows[i].ContextID
				break
			}
		}
		if contextID != nil {
			for i := range rows {
				if rows[i].ContextID == nil || *rows[i].ContextID == "" {
					var full AgentLog
					if err := s.db.WithContext(ctx).Where("id = ? AND timestamp = fromUnixTimestamp64Milli(?)", rows[i].ID, rows[i].Timestamp.UnixMilli()).First(&full).Error; err != nil {
						unlock()
						return err
					}
					if full.ContextID != nil && *full.ContextID != "" {
						continue
					}
					full.ContextID = contextID
					if err := s.chReinsert(ctx, &full); err != nil {
						unlock()
						return err
					}
				}
			}
		}
		unlock()
	}
	return nil
}

// BatchCreateMCPToolLogsIfNotExists inserts the MCP tool log entries whose
// ids are not already present. See CreateIfNotExists.
func (s *ClickHouseLogStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*MCPToolLog) error {
	if len(entries) == 0 {
		return nil
	}
	// Batch-wide dedup for the same reason as BatchCreateIfNotExists above.
	seen := make(map[string]struct{}, len(entries))
	return forEachRMWChunk(entries, func(chunk []*MCPToolLog) error {
		fresh := make([]*MCPToolLog, 0, len(chunk))
		ids := make([]string, 0, len(chunk))
		for _, e := range chunk {
			if e == nil {
				continue
			}
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			fresh = append(fresh, e)
			ids = append(ids, e.ID)
		}
		if len(fresh) == 0 {
			return nil
		}
		defer s.lockRMWBatch("mcp_tool_logs", ids)()
		missing, err := chFilterMissing(ctx, s, "mcp_tool_logs", fresh, func(l *MCPToolLog) string { return l.ID }, func(l *MCPToolLog) time.Time { return l.Timestamp })
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		// Omit inc_number so ClickHouse's DEFAULT generateSnowflakeID() fires.
		return s.db.WithContext(ctx).Omit("inc_number").Create(&missing).Error
	})
}

// --- Point lookups by id ---

// chLogTimestampWindow is how far either side of a FindByID timestamp hint the
// lookup searches. The hint is a JSON round trip of the row's DateTime64(3), so
// it is normally exact; the slack absorbs a client that rounded it to seconds.
const chLogTimestampWindow = time.Second

// chIDLookupTables are the tables whose rows are read back by id under FINAL.
var chIDLookupTables = []string{"logs", "agent_logs", "relay_logs", "mcp_tool_logs"}

// chMutableSkipIndexes lists, as an ignore_data_skipping_indices value, every
// skip index on chIDLookupTables except those on id. Names that do not exist on
// the queried table are ignored by ClickHouse, so one list serves all of them.
func chMutableSkipIndexes(ctx context.Context, db *gorm.DB) (string, error) {
	var names []string
	if err := db.WithContext(ctx).
		Raw("SELECT DISTINCT name FROM system.data_skipping_indices WHERE database = currentDatabase() AND table IN ? AND expr != 'id' ORDER BY name", chIDLookupTables).
		Scan(&names).Error; err != nil {
		return "", fmt.Errorf("clickhouse: read skip indexes: %w", err)
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "`" + chEscapeIdentifier(n) + "`"
	}
	return strings.Join(quoted, ","), nil
}

// idLookupContext lets a read whose selective predicate is the row id use the
// id bloom filters under the connection-level FINAL. Before 25.x ClickHouse
// ignores skip indexes under FINAL, because an index on a mutable column can
// prune the granule holding a row's newest version while keeping an older one.
// id is in every versioned table's dedup key and never rewritten
// (chImmutableColumns), so all versions of a row match its id together. Every
// other index stays off: the access scope and hidden-type predicates on these
// reads filter on columns an update can change (user_id, team_id, ...).
//
// When ctx has a deadline, the read also carries max_execution_time: the time
// left, rounded up, between 1s and chRMWReadBudget (the driver does not derive
// it from the deadline), with timeout_overflow_mode=throw so a read that hits
// it fails rather than returning partial rows, unless the server's settings
// profile refused those settings before (rmwRead). Without a deadline it
// carries none.
//
// WithSettings replaces any settings already on ctx rather than merging them,
// so a read that also needs a time budget builds both together (see
// rmwReadContext).
func (s *ClickHouseLogStore) idLookupContext(ctx context.Context) context.Context {
	return chWithSettings(ctx, s.idLookupReadSettings(ctx))
}

// idRead runs one id read under idLookupContext, built when the read starts
// so its budget is the time left then. A read that carries a budget and is
// refused for a settings constraint (code 452) runs once more with the
// skip-index settings alone, and the refusal is remembered as for
// read-modify-write reads (noteBudgetRefusal).
func (s *ClickHouseLogStore) idRead(ctx context.Context, read func(context.Context) error) error {
	settings := s.idLookupReadSettings(ctx)
	attempted, _ := settings["max_execution_time"].(int)
	err := read(chWithSettings(ctx, settings))
	if attempted == 0 || !isClickHouseSettingConstraint(err) {
		return err
	}
	err = read(chWithSettings(ctx, s.idLookupSettings()))
	s.noteBudgetRefusal(err, attempted)
	return err
}

// chWithSettings returns ctx carrying settings, or ctx itself when there are none.
func chWithSettings(ctx context.Context, settings clickhouse.Settings) context.Context {
	if len(settings) == 0 {
		return ctx
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(settings))
}

// idLookupReadSettings returns the settings idLookupContext puts on ctx.
func (s *ClickHouseLogStore) idLookupReadSettings(ctx context.Context) clickhouse.Settings {
	settings := s.idLookupSettings()
	if deadline, ok := ctx.Deadline(); ok && !s.rmwBudgetRefused.Load() {
		if settings == nil {
			settings = clickhouse.Settings{}
		}
		settings["max_execution_time"] = chBudgetSeconds(time.Until(deadline), chRMWReadBudget)
		settings["timeout_overflow_mode"] = "throw"
	}
	return settings
}

// idLookupSettings returns a fresh copy of the skip-index settings an id read
// uses under FINAL, or nil when the store could not read its skip-index list.
func (s *ClickHouseLogStore) idLookupSettings() clickhouse.Settings {
	if !s.idLookupSkipIndexes {
		return nil
	}
	settings := clickhouse.Settings{"use_skip_indexes_if_final": 1}
	if s.idLookupIgnoredIndexes != "" {
		settings["ignore_data_skipping_indices"] = s.idLookupIgnoredIndexes
	}
	return settings
}

// chRMWReadBudget is the max_execution_time sent with one read of a
// read-modify-write cycle. ClickHouse checks it at processing points, so a read
// can run somewhat past it inside one processing step; it is the server
// setting, not a hard bound on how long the caller waits.
const chRMWReadBudget = 30 * time.Second

// chBudgetSeconds returns the max_execution_time, in whole seconds, for a read
// with left time remaining on its caller's deadline: left capped at budget
// first (so a distant deadline cannot overflow the rounding), then rounded up
// to whole seconds and never below 1.
func chBudgetSeconds(left, budget time.Duration) int {
	left = min(left, budget)
	return max(int((left+time.Second-1)/time.Second), 1)
}

// chCodeSettingConstraintViolation is the ClickHouse exception code for a
// setting a settings profile constraint does not allow.
const chCodeSettingConstraintViolation = 452

// rmwRead runs one read of a read-modify-write cycle under the context
// rmwReadContext builds for it, so each read gets its own budget from the time
// left when it starts. When the server refuses that read for a settings
// constraint (code 452), the read runs once more without the budget and its
// own result is returned. Only when that read completed (a result, or no row
// found) does the store log one Error naming the limit it attempted and send no
// budget on later reads; a read refused with 452 too (a constraint on another
// setting), cancelled, timed out or cut by a connection error proves nothing
// and changes nothing.
func (s *ClickHouseLogStore) rmwRead(ctx context.Context, skipIndexes bool, read func(context.Context) error) error {
	readCtx, attempted, err := s.rmwReadContext(ctx, skipIndexes)
	if err != nil {
		return err
	}
	err = read(readCtx)
	if attempted == 0 || !isClickHouseSettingConstraint(err) {
		return err
	}
	readCtx, _, err = chRMWReadContext(ctx, s.rmwSkipIndexSettings(skipIndexes), 0)
	if err != nil {
		return err
	}
	err = read(readCtx)
	s.noteBudgetRefusal(err, attempted)
	return err
}

// noteBudgetRefusal remembers that the server refused a budget of attempted
// seconds when err, the result of the read sent without it, shows that read
// completed (a result or no row found), and logs that once. Any other error
// proves nothing and changes nothing.
func (s *ClickHouseLogStore) noteBudgetRefusal(err error, attempted int) {
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return
	}
	if s.rmwBudgetRefused.CompareAndSwap(false, true) && s.logger != nil {
		s.logger.Error(fmt.Sprintf("logstore: the ClickHouse settings profile does not allow max_execution_time=%d with timeout_overflow_mode=throw, so reads run without a server-side time limit; allow both in the profile's constraints and restart Bifrost to restore the limit", attempted))
	}
}

// isClickHouseSettingConstraint reports whether err carries ClickHouse code
// 452, a setting a settings profile constraint does not allow.
func isClickHouseSettingConstraint(err error) bool {
	var exc *clickhouse.Exception
	return errors.As(err, &exc) && exc.Code == chCodeSettingConstraintViolation
}

// rmwReadContext builds the context of one read of a read-modify-write cycle:
// the id skip-index settings when skipIndexes is set, plus the time budget of
// chRMWReadContext unless the server refused it before. attempted is the
// max_execution_time it set, 0 when none.
func (s *ClickHouseLogStore) rmwReadContext(ctx context.Context, skipIndexes bool) (readCtx context.Context, attempted int, err error) {
	budget := chRMWReadBudget
	if s.rmwBudgetRefused.Load() {
		budget = 0
	}
	return chRMWReadContext(ctx, s.rmwSkipIndexSettings(skipIndexes), budget)
}

// rmwSkipIndexSettings returns the id skip-index settings when skipIndexes is
// set, else nil.
func (s *ClickHouseLogStore) rmwSkipIndexSettings(skipIndexes bool) clickhouse.Settings {
	if !skipIndexes {
		return nil
	}
	return s.idLookupSettings()
}

// chRMWReadContext returns ctx carrying settings plus, when budget is
// positive, max_execution_time: the smaller of budget and the time left on
// ctx's deadline, rounded up to whole seconds and never below 1. The reads of
// a read-modify-write cycle run on writer goroutines whose contexts often
// carry no deadline, and the driver does not turn a deadline into a server
// setting, so without this a slow or lagging server would hold the read, and
// the RMW locks around it, for as long as the socket allows. The server
// stops the query at its next check once the budget is spent (it checks at
// processing points, so the read can run somewhat past it), with an error even
// when a profile sets timeout_overflow_mode to break (the budget sets it to throw):
// partial rows would read as missing ids or skipped updates. An already finished ctx
// returns its error and no query is sent. settings is not modified. seconds
// is the max_execution_time set, 0 when none.
func chRMWReadContext(ctx context.Context, settings clickhouse.Settings, budget time.Duration) (readCtx context.Context, seconds int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	merged := make(clickhouse.Settings, len(settings)+1)
	for k, v := range settings {
		merged[k] = v
	}
	if budget > 0 {
		left := budget
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		seconds = chBudgetSeconds(left, budget)
		merged["max_execution_time"] = seconds
		merged["timeout_overflow_mode"] = "throw" // a profile's "break" would return partial rows without an error
	}
	if len(merged) == 0 {
		return ctx, 0, nil
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(merged)), seconds, nil
}

// FindByID overrides the RDB lookup. A bare `WHERE id = ?` cannot use the
// monthly partitions or the (timestamp, id) sort key, so without help
// ClickHouse reads every granule of logs under FINAL. A timestamp hint on ctx
// (LogTimestampContextKey) bounds the lookup to the granules around it; with no
// hint, or one that matches nothing, the id bloom filter does the pruning.
func (s *ClickHouseLogStore) FindByID(ctx context.Context, id string) (*Log, error) {
	var log Log
	if ts, ok := logTimestampFromContext(ctx); ok {
		err := s.idRead(ctx, func(readCtx context.Context) error {
			return s.scopedLogsDB(readCtx).
				Where("id = ?", id).
				// Epoch millis, not time.Time: the driver binds time args at second precision (see chFilterMissing).
				Where("timestamp BETWEEN fromUnixTimestamp64Milli(?) AND fromUnixTimestamp64Milli(?)",
					ts.Add(-chLogTimestampWindow).UnixMilli(), ts.Add(chLogTimestampWindow).UnixMilli()).
				First(&log).Error
		})
		if err == nil {
			return s.withChildAggregates(ctx, log), nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	if err := s.idRead(ctx, func(readCtx context.Context) error {
		return s.scopedLogsDB(readCtx).Where("id = ?", id).First(&log).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.withChildAggregates(ctx, log), nil
}

// chChildCandidateLimit caps how many child rows withChildAggregates binds
// back into its FINAL rollup; a parent with more (a long realtime session)
// gets the unbounded rollup instead.
const chChildCandidateLimit = 10000

// withChildAggregates bounds the RDB child rollup. `parent_request_id IN ?`
// cannot use the sort key, and its bloom filter is unsafe under FINAL because
// the column can change between versions, so on 24.x the rollup read all of
// logs. Without FINAL that index can only over-match: every version that ever
// named this parent, including each child's newest, is found. Those rows' ids
// and timestamp range then bound the FINAL rollup, which still filters on
// parent_request_id after dedup; id and timestamp are immutable, so pruning on
// them cannot hide a newest version.
func (s *ClickHouseLogStore) withChildAggregates(ctx context.Context, log Log) *Log {
	var candidates []struct {
		ID        string
		Timestamp time.Time
	}
	noFinal := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"final": 0}))
	if err := s.db.WithContext(noFinal).Model(&Log{}).
		Select("id, timestamp").
		Where("parent_request_id = ? AND id <> parent_request_id", log.ID).
		Limit(chChildCandidateLimit + 1).
		Scan(&candidates).Error; err != nil {
		s.logger.Warn(fmt.Sprintf("logstore: child aggregates unavailable for log %s, returning it without them: %s", log.ID, err))
		return &log
	}
	if len(candidates) == 0 {
		return &log
	}
	if len(candidates) > chChildCandidateLimit {
		return s.RDBLogStore.withChildAggregates(ctx, log)
	}
	ids := make([]string, 0, len(candidates))
	lo, hi := candidates[0].Timestamp, candidates[0].Timestamp
	for _, c := range candidates {
		ids = append(ids, c.ID)
		if c.Timestamp.Before(lo) {
			lo = c.Timestamp
		}
		if c.Timestamp.After(hi) {
			hi = c.Timestamp
		}
	}
	narrow := func(db *gorm.DB) *gorm.DB {
		return db.Where("id IN ?", ids).
			Where("timestamp BETWEEN fromUnixTimestamp64Milli(?) AND fromUnixTimestamp64Milli(?)", lo.UnixMilli(), hi.UnixMilli())
	}
	rows := []Log{log}
	if err := s.idRead(ctx, func(readCtx context.Context) error {
		return s.attachChildAggregatesWhere(readCtx, rows, SearchFilters{}, narrow)
	}); err != nil {
		s.logger.Warn(fmt.Sprintf("logstore: child aggregates unavailable for log %s, returning it without them: %s", log.ID, err))
		return &log
	}
	return &rows[0]
}

// --- Updates (read-modify-write + re-insert) ---

// chFindForUpdate loads the row an RMW update patches. logs, mcp_tool_logs,
// agent_logs and relay_logs all sort by (timestamp, id), so a bare id read
// prunes only through the id bloom filter, and only where FINAL honours skip
// indexes; otherwise it reads every granule of the table. A timestamp hint on
// ctx (LogTimestampContextKey) bounds the read to the partition and granules
// around the row, the same way FindByID does. With no hint, or one that
// matches nothing, it falls back to the id alone.
func (s *ClickHouseLogStore) chFindForUpdate(ctx context.Context, dst any, id string) error {
	if ts, ok := logTimestampFromContext(ctx); ok {
		err := s.rmwRead(ctx, true, func(readCtx context.Context) error {
			return s.db.WithContext(readCtx).
				Where("id = ?", id).
				// Epoch millis, not time.Time: the driver binds time args at second precision (see chFilterMissing).
				Where("timestamp BETWEEN fromUnixTimestamp64Milli(?) AND fromUnixTimestamp64Milli(?)",
					ts.Add(-chLogTimestampWindow).UnixMilli(), ts.Add(chLogTimestampWindow).UnixMilli()).
				First(dst).Error
		})
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if err := s.rmwRead(ctx, true, func(readCtx context.Context) error {
		return s.db.WithContext(readCtx).Where("id = ?", id).First(dst).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// Update applies an update (a column->value map, or a *Log/Log whose non-zero
// fields are written) to the log row by re-inserting a patched copy.
func (s *ClickHouseLogStore) Update(ctx context.Context, id string, entry any) error {
	st, err := chParseSchema(s.db, &Log{})
	if err != nil {
		return err
	}
	defer s.lockRMW("logs", id)()
	var existing Log
	if err := s.chFindForUpdate(ctx, &existing, id); err != nil {
		return err
	}
	dest := reflect.ValueOf(&existing).Elem()
	switch v := entry.(type) {
	case map[string]interface{}:
		if err := chApplyUpdateMap(ctx, st, dest, v); err != nil {
			return err
		}
	case *Log:
		if v == nil {
			return fmt.Errorf("clickhouse: nil *Log update")
		}
		if err := v.SerializeFields(); err != nil {
			return err
		}
		if err := chApplyStructUpdate(ctx, st, dest, reflect.ValueOf(v).Elem()); err != nil {
			return err
		}
	case Log:
		if err := v.SerializeFields(); err != nil {
			return err
		}
		if err := chApplyStructUpdate(ctx, st, dest, reflect.ValueOf(&v).Elem()); err != nil {
			return err
		}
	default:
		return fmt.Errorf("clickhouse: unsupported Update entry type %T", entry)
	}
	return s.chReinsert(ctx, &existing)
}

// HasObjectMark names a row whose payload object has been written.
type HasObjectMark struct {
	ID        string
	Timestamp time.Time // the row's timestamp; zero when unknown
	Key       string    // the object written; checked against the row's payload_reference where the table has one
	StoreID   string    // object store the key was written to; "" leaves object_store_id unset
}

// HasObjectMarkResult reports the marks MarkHasObject did not apply. The
// ClickHouse store does not read the rows it flags, so it leaves Missing and
// Superseded empty and reports in Skipped the marks it could not send.
type HasObjectMarkResult struct {
	Missing    []string // ids with no row
	Superseded []string // keys of marks whose row now references a different object
	Skipped    int      // marks not sent: no timestamp, an agent mark without a key, or too large for one statement
}

// Limits of one has_object statement. Rows are matched by
// (toUnixTimestamp64Milli(timestamp), id) against literal tuples, which the
// server parses as one constant set, so the statement's AST does not grow with
// its tuples and max_ast_elements does not bind. What binds is the statement
// text: on a replicated table it is stored in a Keeper node (1 MB by default),
// so a statement never renders longer than chMarkStatementMaxBytes, counted
// with chMarkHeaderBytes and chMarkTupleBytes.
const (
	chMarkStatementCap      = 4096
	chMarkStatementMaxBytes = 256 << 10
	chMarkTimeout           = 30 * time.Second // the longest one MarkHasObject call runs
	chCodeAccessDenied      = 497
	// chMarkTupleOverhead bounds a tuple's text besides its quoted values:
	// brackets, separators, quotes and a millisecond value of at most 20 characters.
	chMarkTupleOverhead = 32
	// chMarkInt64Width bounds the rendered width of one bound int64.
	chMarkInt64Width = 20
)

// chMarkTupleBytes returns an upper bound on the rendered bytes one mark adds
// to a has_object statement: its id, and its key when the statement matches on
// it, each as the driver escapes it, plus chMarkTupleOverhead. O(len(id)+len(key)).
func chMarkTupleBytes(id, key string, matchKey bool) int {
	n := chMarkTupleOverhead + chEscapedLen(id)
	if matchKey {
		n += chEscapedLen(key)
	}
	return n
}

// chMarkHeaderBytes returns an upper bound on the rendered bytes of a
// has_object statement on table besides its tuples, with storeID bound twice.
// O(len(storeID)).
func chMarkHeaderBytes(table, storeID string) int {
	header, _ := chMarkStatementHeader(table, storeID != "", table == "agent_logs", chMarkLargestPartition)
	n := len(header) - strings.Count(header, "?") + len(")")
	if storeID != "" {
		n += 2 * (chEscapedLen(storeID) + 2)
	}
	return n + 2*chMarkInt64Width
}

// chEscapedLen is the length of s once the driver quotes it as a string
// literal without its quotes: backslash, quote and NUL each take one more byte.
func chEscapedLen(s string) int {
	return len(s) + strings.Count(s, `\`) + strings.Count(s, "'") + strings.Count(s, "\x00")
}

// chMarkTables are the tables MarkHasObject accepts.
var chMarkTables = [...]string{"logs", "mcp_tool_logs", "agent_logs", "relay_logs"}

// chMarkLargestPartition is the widest partition value chMarkHeaderBytes counts.
const chMarkLargestPartition = 999999

// chMarkStatementHeader returns the text of a has_object statement on table
// up to its first tuple, and the tuple's placeholder text. table comes from
// MarkHasObject's fixed list. A nonzero partition (a yyyymm value the caller
// computed) scopes the statement with IN PARTITION, which accepts a literal
// only. The statement binds, in order: the store id twice (when withStore),
// the lowest and highest timestamp millis of its marks, then each tuple's values.
func chMarkStatementHeader(table string, withStore, matchKey bool, partition int) (header, tuple string) {
	var q strings.Builder
	q.WriteString("ALTER TABLE `" + table + "` UPDATE has_object = 1")
	if withStore {
		q.WriteString(", object_store_id = ?")
	}
	if partition != 0 {
		q.WriteString(" IN PARTITION " + strconv.Itoa(partition))
	}
	if withStore {
		q.WriteString(" WHERE (has_object = 0 OR ifNull(object_store_id, '') != ?)")
	} else {
		q.WriteString(" WHERE has_object = 0")
	}
	q.WriteString(" AND timestamp >= fromUnixTimestamp64Milli(?) AND timestamp <= fromUnixTimestamp64Milli(?)")
	if matchKey {
		q.WriteString(" AND (toUnixTimestamp64Milli(timestamp), id, payload_reference) IN (")
		return q.String(), "(?, ?, ?)"
	}
	q.WriteString(" AND (toUnixTimestamp64Milli(timestamp), id) IN (")
	return q.String(), "(?, ?)"
}

// MarkHasObject sets has_object on many rows of one offloaded table, and
// object_store_id to each mark's StoreID when it has one. It sends one
// ALTER TABLE ... UPDATE per store id (split further at chMarkStatementCap
// marks or chMarkStatementMaxBytes of rendered SQL) and reads nothing: a row
// is matched by its exact (timestamp, id), and on agent_logs also by the mark's
// key, so a mark for an object the row no longer references matches nothing.
// The statement also bounds timestamp by its marks' lowest and highest
// millisecond, and names their month with IN PARTITION when markPartition can,
// so a replicated table mutates that month's parts only.
// A row already flagged with the same store id (or with none asked) is left as
// it is; one flagged with another store id is rewritten. Marks with a zero
// timestamp, agent marks without a key, and a mark too large for a statement
// on its own are not sent, never applied by id alone, and are counted in the
// result's Skipped. A mark whose row is absent is not an error.
//
// The update is a mutation, not a read-modify-write re-insert, so it is not
// serialized with rmwLocks: a re-insert from an older read that lands while
// the mutation runs can write the flag back to false. Each statement is sent
// once, on a connection checked out for it, so database/sql cannot send it
// again after a broken connection; a mutation the server accepted stays queued
// there. The DSN's mutations_sync=1 makes it wait for the local replica. The
// whole call runs at most chMarkTimeout, less when ctx ends sooner, and sends
// no further statement once that time is up. A refused ALTER (code 497) is
// logged here as an error, once per statement.
func (s *ClickHouseLogStore) MarkHasObject(ctx context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	var matchKey bool
	switch table {
	case "logs", "mcp_tool_logs", "relay_logs":
	case "agent_logs":
		matchKey = true
	default:
		return HasObjectMarkResult{}, fmt.Errorf("clickhouse: MarkHasObject: unsupported table %q", table)
	}
	ctx, cancel := context.WithTimeout(ctx, chMarkTimeout)
	defer cancel()
	var result HasObjectMarkResult
	var errs []error
	// expired returns the result so far and ctx's error once; nothing more is sent.
	expired := func() (HasObjectMarkResult, error) {
		if len(errs) == 0 || !errors.Is(errs[len(errs)-1], ctx.Err()) {
			errs = append(errs, fmt.Errorf("clickhouse: set has_object on %s rows: %w", table, ctx.Err()))
		}
		return result, errors.Join(errs...)
	}
	if ctx.Err() != nil {
		return expired()
	}
	for _, group := range chGroupMarksByStore(marks) {
		header := chMarkHeaderBytes(table, group[0].StoreID)
		var batch []HasObjectMark
		size := header
		for _, m := range group {
			if ctx.Err() != nil {
				return expired()
			}
			next := chMarkTupleBytes(m.ID, m.Key, matchKey)
			if m.Timestamp.IsZero() || (matchKey && m.Key == "") || header+next > chMarkStatementMaxBytes {
				result.Skipped++
				continue
			}
			if len(batch) == chMarkStatementCap || size+next > chMarkStatementMaxBytes {
				if err := s.chExecMark(ctx, table, matchKey, batch); err != nil {
					errs = append(errs, err)
				}
				if ctx.Err() != nil {
					return expired()
				}
				batch, size = nil, header
			}
			batch = append(batch, m)
			size += next
		}
		if len(batch) > 0 {
			if err := s.chExecMark(ctx, table, matchKey, batch); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if result.Skipped > 0 && s.logger != nil {
		s.logger.Warn(fmt.Sprintf("logstore: skipped %d %s has_object marks without a timestamp or key, or too large for one statement; they cannot be applied exactly", result.Skipped, table))
	}
	return result, errors.Join(errs...)
}

// chGroupMarksByStore splits marks by StoreID, keeping each group in mark
// order and the groups in order of first appearance. O(marks x store ids); a
// hybrid store marks with one store id.
func chGroupMarksByStore(marks []HasObjectMark) [][]HasObjectMark {
	var groups [][]HasObjectMark
	for _, m := range marks {
		i := slices.IndexFunc(groups, func(g []HasObjectMark) bool { return g[0].StoreID == m.StoreID })
		if i < 0 {
			groups = append(groups, nil)
			i = len(groups) - 1
		}
		groups[i] = append(groups[i], m)
	}
	return groups
}

// chExecMark sends one has_object mutation for marks, which share a StoreID,
// on a connection checked out for it. table comes from MarkHasObject's fixed
// list; every value is a bound parameter.
func (s *ClickHouseLogStore) chExecMark(ctx context.Context, table string, matchKey bool, marks []HasObjectMark) error {
	storeID := marks[0].StoreID
	lo, hi := marks[0].Timestamp.UnixMilli(), marks[0].Timestamp.UnixMilli()
	for _, m := range marks[1:] {
		lo, hi = min(lo, m.Timestamp.UnixMilli()), max(hi, m.Timestamp.UnixMilli())
	}
	header, tuple := chMarkStatementHeader(table, storeID != "", matchKey, s.markPartition(table, lo, hi))
	args := make([]any, 0, 4+3*len(marks))
	if storeID != "" {
		args = append(args, storeID, storeID)
	}
	args = append(args, lo, hi)
	var q strings.Builder
	q.WriteString(header)
	for i, m := range marks {
		if i > 0 {
			q.WriteString(", ")
		}
		q.WriteString(tuple)
		args = append(args, m.Timestamp.UnixMilli(), m.ID)
		if matchKey {
			args = append(args, m.Key)
		}
	}
	q.WriteString(")")
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, q.String(), args...); err != nil {
		if isClickHouseAccessDenied(err) && s.logger != nil {
			s.logger.Error(fmt.Sprintf("logstore: ClickHouse refused ALTER on %s (code %d) for %d has_object marks; grant ALTER UPDATE on that table to the Bifrost user, or offloaded payloads are not read back", table, chCodeAccessDenied, len(marks)))
		}
		return fmt.Errorf("clickhouse: set has_object on %d %s rows: %w", len(marks), table, err)
	}
	return nil
}

// markPartition returns the yyyymm partition every row between lo and hi
// (epoch millis) is in, or 0 to send the statement unscoped. On a replicated
// table a mutation takes its partitions only from IN PARTITION, so without
// it every part of the table is mutated; with it, only that month's. It
// scopes only a table whose partition key was toYYYYMM(timestamp) at startup
// (chMonthlyMarkTables) and only when lo-14h and hi+14h are in the same UTC
// month: the column has no time zone, so the server's zone sets the
// partition, and no zone is more than 14 hours from UTC.
func (s *ClickHouseLogStore) markPartition(table string, lo, hi int64) int {
	if i := slices.Index(chMarkTables[:], table); i < 0 || !s.markMonthly[i] {
		return 0
	}
	return chMarkMonth(lo, hi)
}

// chMonthlyMarkTables reports, for each of chMarkTables, whether its
// partition key is toYYYYMM(timestamp).
func chMonthlyMarkTables(ctx context.Context, db *gorm.DB) ([len(chMarkTables)]bool, error) {
	var monthly [len(chMarkTables)]bool
	var rows []struct {
		Name         string `gorm:"column:name"`
		PartitionKey string `gorm:"column:partition_key"`
	}
	if err := db.WithContext(ctx).Raw("SELECT name, partition_key FROM system.tables WHERE database = currentDatabase() AND name IN ?", chMarkTables[:]).Scan(&rows).Error; err != nil {
		return monthly, fmt.Errorf("clickhouse: read partition keys: %w", err)
	}
	for _, r := range rows {
		if i := slices.Index(chMarkTables[:], r.Name); i >= 0 {
			monthly[i] = r.PartitionKey == "toYYYYMM(timestamp)"
		}
	}
	return monthly, nil
}

// chMarkMonth returns the yyyymm of the UTC month holding both lo-14h and
// hi+14h (epoch millis), or 0 when they are in different months.
func chMarkMonth(lo, hi int64) int {
	first := time.UnixMilli(lo).Add(-14 * time.Hour).UTC()
	last := time.UnixMilli(hi).Add(14 * time.Hour).UTC()
	if first.Year() != last.Year() || first.Month() != last.Month() {
		return 0
	}
	return first.Year()*100 + int(first.Month())
}

// isClickHouseAccessDenied reports whether err carries ClickHouse code 497.
func isClickHouseAccessDenied(err error) bool {
	var exc *clickhouse.Exception
	return errors.As(err, &exc) && exc.Code == chCodeAccessDenied
}

// BulkUpdateCost backfills costs by reading each chunk of rows, patching cost,
// and re-inserting. Reading the full row is required because the re-insert must
// reproduce every column (the ReplacingMergeTree dedup key includes timestamp).
func (s *ClickHouseLogStore) BulkUpdateCost(ctx context.Context, updates map[string]CostUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(updates))
	for id := range updates {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += bulkUpdateCostChunkSize {
		end := start + bulkUpdateCostChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		if err := func() error {
			defer s.lockRMWBatch("logs", chunk)()
			var rows []*Log
			if err := s.rmwRead(ctx, true, func(readCtx context.Context) error {
				rows = rows[:0]
				return s.db.WithContext(readCtx).Where("id IN ?", chunk).Find(&rows).Error
			}); err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			for _, r := range rows {
				u := updates[r.ID]
				cost := u.Total
				r.Cost = &cost
				r.InputCost = u.Input
				r.OutputCost = u.Output
				r.AdditionalCost = u.Additional
			}
			return s.chReinsert(ctx, &rows)
		}(); err != nil {
			return err
		}
	}
	return nil
}

// BatchUpdate overlays each entry's non-zero fields onto its existing row via
// read-modify-write and re-insert, one chunk at a time under the RMW locks.
// It overrides the embedded RDB implementation, whose GORM UPDATE would be a
// heavyweight mutation here and would bypass rmwLocks. Several entries for one
// id are applied in batch order, as the RDB store applies them. Missing ids are
// skipped, matching the RDB semantics. content_summary is left as the row has
// it: the entry's own serialization would regenerate it from output only.
func (s *ClickHouseLogStore) BatchUpdate(ctx context.Context, entries []*Log) error {
	byID := make(map[string][]*Log, len(entries))
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || entry.ID == "" {
			continue
		}
		if _, seen := byID[entry.ID]; !seen {
			ids = append(ids, entry.ID)
		}
		byID[entry.ID] = append(byID[entry.ID], entry)
	}
	if len(ids) == 0 {
		return nil
	}
	st, err := chParseSchema(s.db, &Log{})
	if err != nil {
		return err
	}
	return forEachRMWChunk(ids, func(chunk []string) error {
		defer s.lockRMWBatch("logs", chunk)()
		var rows []*Log
		if err := s.rmwRead(ctx, true, func(readCtx context.Context) error {
			rows = rows[:0]
			return s.db.WithContext(readCtx).Where("id IN ?", chunk).Find(&rows).Error
		}); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, r := range rows {
			for _, src := range byID[r.ID] {
				if err := src.SerializeFields(); err != nil {
					return err
				}
				src.ContentSummary = ""
				if err := chApplyStructUpdate(ctx, st, reflect.ValueOf(r).Elem(), reflect.ValueOf(src).Elem()); err != nil {
					return err
				}
				// The overlay skips zero values; the final visibility is always written.
				r.ContentHidden = src.ContentHidden
				if src.RealtimeInputCorrection != nil {
					r.ContentSummary = src.RealtimeInputCorrection.Summary
				}
			}
		}
		return s.chReinsert(ctx, &rows)
	})
}

// UpdateAgentLog applies an update to an Agent log row via read-modify-write.
func (s *ClickHouseLogStore) UpdateAgentLog(ctx context.Context, id string, entry any) error {
	st, err := chParseSchema(s.db, &AgentLog{})
	if err != nil {
		return err
	}
	defer s.lockRMW("agent_logs", id)()
	var existing AgentLog
	if err := s.chFindForUpdate(ctx, &existing, id); err != nil {
		return err
	}
	dest := reflect.ValueOf(&existing).Elem()
	switch value := entry.(type) {
	case map[string]interface{}:
		if err := chApplyUpdateMap(ctx, st, dest, value); err != nil {
			return err
		}
	default:
		return fmt.Errorf("clickhouse: unsupported UpdateAgentLog entry type %T", entry)
	}
	return s.chReinsert(ctx, &existing)
}

// UpdateRelayLog applies an update to a Relay Logs row via read-modify-write.
func (s *ClickHouseLogStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	_, _, updates = takeRelayRetainedUpdates(updates)
	st, err := chParseSchema(s.db, &RelayLog{})
	if err != nil {
		return err
	}
	defer s.lockRMW("relay_logs", id)()
	var existing RelayLog
	if err := s.chFindForUpdate(ctx, &existing, id); err != nil {
		return err
	}
	if err := chApplyUpdateMap(ctx, st, reflect.ValueOf(&existing).Elem(), updates); err != nil {
		return err
	}
	return s.chReinsert(ctx, &existing)
}

// UpdateMCPToolLog applies an update to an MCP tool log row via read-modify-write.
func (s *ClickHouseLogStore) UpdateMCPToolLog(ctx context.Context, id string, entry any) error {
	st, err := chParseSchema(s.db, &MCPToolLog{})
	if err != nil {
		return err
	}
	defer s.lockRMW("mcp_tool_logs", id)()
	var existing MCPToolLog
	if err := s.chFindForUpdate(ctx, &existing, id); err != nil {
		return err
	}
	dest := reflect.ValueOf(&existing).Elem()
	switch v := entry.(type) {
	case map[string]interface{}:
		if err := chApplyUpdateMap(ctx, st, dest, v); err != nil {
			return err
		}
	case *MCPToolLog:
		if v == nil {
			return fmt.Errorf("clickhouse: nil *MCPToolLog update")
		}
		if err := v.SerializeFields(); err != nil {
			return err
		}
		if err := chApplyStructUpdate(ctx, st, dest, reflect.ValueOf(v).Elem()); err != nil {
			return err
		}
	case MCPToolLog:
		if err := v.SerializeFields(); err != nil {
			return err
		}
		if err := chApplyStructUpdate(ctx, st, dest, reflect.ValueOf(&v).Elem()); err != nil {
			return err
		}
	default:
		return fmt.Errorf("clickhouse: unsupported UpdateMCPToolLog entry type %T", entry)
	}
	return s.chReinsert(ctx, &existing)
}

// chLightweightDelete issues a ClickHouse lightweight DELETE through raw Exec,
// bypassing the GORM driver's rewrite of Delete() into a heavyweight
// `ALTER TABLE ... DELETE`. ClickHouse records it as
// `UPDATE _row_exists = 0 WHERE ...`: on wide parts only the _row_exists mask
// is written and every other column file is hardlinked, so one call costs a
// mask per affected part instead of a full part rewrite per call (#7098).
// lightweight_deletes_sync = 1 waits for the current replica only, matching
// the mutations_sync=1 the DSN sets for the remaining heavyweight mutations
// (the default 2 would block on every replica of a cluster). Requires
// ClickHouse 24.4+, where the setting was introduced.
//
// The driver never reports rows affected for mutations, so callers that need
// a count select it first (chDeleteWhere).
func (s *ClickHouseLogStore) chLightweightDelete(ctx context.Context, table, where string, args ...any) error {
	return s.db.WithContext(ctx).Exec(s.chLightweightDeleteStmt(table, where), args...).Error
}

// chLightweightDeleteStmt is the DELETE chLightweightDelete runs. On a cluster a
// delete from the Warp history tables waits for every replica
// (lightweight_deletes_sync = 2), not just the current one: the claim's
// sequentially consistent reads wait for quorum inserts but not for deletes, so
// a Confirm answered by a replica the delete had not reached would still see the
// thread, claim the card and re-insert the message after the owner's lock was
// released. Every Warp history delete runs under that lock, so the wait ends
// before any claim can read.
func (s *ClickHouseLogStore) chLightweightDeleteStmt(table, where string) string {
	sync := 1
	if s.cluster != "" && (table == "warp_messages" || table == "warp_conversations") {
		sync = 2
	}
	return fmt.Sprintf("DELETE FROM `%s` WHERE %s SETTINGS lightweight_deletes_sync = %d", chEscapeIdentifier(table), where, sync)
}

// chCountWhere counts the logical rows matching where. The DSN-level final=1
// collapses ReplacingMergeTree versions, so the count matches what the SQL
// stores report for the same predicate (see the delete_logs_batch parity test).
func (s *ClickHouseLogStore) chCountWhere(ctx context.Context, table, where string, args ...any) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).
		Raw(fmt.Sprintf("SELECT count() FROM `%s` WHERE %s", chEscapeIdentifier(table), where), args...).
		Scan(&count).Error
	return count, err
}

// chExistsWhere reports whether any current row matches where. It runs under
// the connection-level final=1 so a superseded ReplacingMergeTree version (a
// log created as processing and later re-inserted as success) does not match;
// otherwise the minute sweep would issue a mutation on every run until the old
// version merged away, which on a large part can take hours. LIMIT 1 stops at
// the first hit.
func (s *ClickHouseLogStore) chExistsWhere(ctx context.Context, table, where string, args ...any) (bool, error) {
	var hits []uint8
	err := s.db.WithContext(ctx).
		Raw(fmt.Sprintf("SELECT 1 FROM `%s` WHERE %s LIMIT 1", chEscapeIdentifier(table), where), args...).
		Scan(&hits).Error
	return len(hits) > 0, err
}

// chDeleteWhere counts the rows matching where and, when there are any,
// removes them with a single lightweight delete. It returns the count so the
// cleaners can log and pace on an accurate number; when nothing matches no
// mutation is issued at all.
func (s *ClickHouseLogStore) chDeleteWhere(ctx context.Context, table, where string, args ...any) (int64, error) {
	count, err := s.chCountWhere(ctx, table, where, args...)
	if err != nil || count == 0 {
		return 0, err
	}
	if err := s.chLightweightDelete(ctx, table, where, args...); err != nil {
		return 0, err
	}
	return count, nil
}

// chFlushProcessing removes rows still marked processing that were created
// before since. It probes first so the once-a-minute sweep from the logging
// plugin issues no mutation on an idle table (the issue counted ~1,440
// heavyweight mutations per table per day from this path alone).
func (s *ClickHouseLogStore) chFlushProcessing(ctx context.Context, table string, since time.Time) error {
	const where = "status = 'processing' AND created_at < ?"
	exists, err := s.chExistsWhere(ctx, table, where, since)
	if err != nil || !exists {
		return err
	}
	return s.chLightweightDelete(ctx, table, where, since)
}

// UpdateUserAgentMapping re-inserts a patched copy of the mapping, since
// ReplacingMergeTree has no in-place UPDATE. The shared lock keeps a delete on
// another instance from landing between the read and the re-insert, which
// would bring the deleted mapping back.
func (s *ClickHouseLogStore) UpdateUserAgentMapping(ctx context.Context, id string, mapping *UserAgentMapping) error {
	ctx, release, err := s.lockShared(ctx, userAgentMappingLockKey(id))
	if err != nil {
		return fmt.Errorf("failed to acquire user agent mapping lock: %w", err)
	}
	defer release()
	defer s.lockRMW("user_agent_mappings", id)()
	var existing UserAgentMapping
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return gorm.ErrRecordNotFound
		}
		return fmt.Errorf("failed to update user agent mapping: %w", err)
	}
	existing.Pattern = mapping.Pattern
	existing.MatchType = mapping.MatchType
	existing.App = mapping.App
	existing.Logo = mapping.Logo
	existing.LogoMime = mapping.LogoMime
	existing.IsActive = mapping.IsActive
	existing.UpdatedAt = time.Now().UTC()
	if err := s.chReinsert(ctx, &existing); err != nil {
		return fmt.Errorf("failed to update user agent mapping: %w", err)
	}
	return nil
}

// DeleteUserAgentMapping deletes a mapping with a lightweight delete. Mutations
// never report rows affected, so existence is checked first.
func (s *ClickHouseLogStore) DeleteUserAgentMapping(ctx context.Context, id string) error {
	ctx, release, err := s.lockShared(ctx, userAgentMappingLockKey(id))
	if err != nil {
		return fmt.Errorf("failed to acquire user agent mapping lock: %w", err)
	}
	defer release()
	defer s.lockRMW("user_agent_mappings", id)()
	exists, err := s.chExistsWhere(ctx, "user_agent_mappings", "id = ?", id)
	if err != nil {
		return fmt.Errorf("failed to delete user agent mapping: %w", err)
	}
	if !exists {
		return gorm.ErrRecordNotFound
	}
	if err := s.chLightweightDelete(ctx, "user_agent_mappings", "id = ?", id); err != nil {
		return fmt.Errorf("failed to delete user agent mapping: %w", err)
	}
	return nil
}

// DeleteLogsBatch deletes every log older than cutoff with one lightweight
// delete per call. batchSize is ignored: a ClickHouse mutation costs the same
// per affected part whether it matches 100 rows or all of them, so batching
// by id would rewrite the same part once per batch (#7098). The returned
// count is selected before the delete because mutations never report rows
// affected. The LogsCleaner loop stops on a count above batchSize; otherwise
// it calls again, and chRetentionDelete answers that call with 0.
func (s *ClickHouseLogStore) DeleteLogsBatch(ctx context.Context, cutoff time.Time, _ int) (int64, error) {
	return s.chRetentionDelete(ctx, "logs", "created_at", cutoff)
}

// chRetentionDelete runs one retention delete per table and cutoff. The
// cleaner keeps calling until a batch deletes nothing, but one lightweight
// delete already removes every row before cutoff. lightweight_deletes_sync = 1
// only waits for the replica that ran it, so on a cluster a repeat count could
// reach a replica that has not applied it yet and issue the same mutation
// again. A pass uses one cutoff per table, so a repeat call for the cutoff
// already deleted returns 0 without a query. retentionCutoffs holds one
// time.Time per retention table.
func (s *ClickHouseLogStore) chRetentionDelete(ctx context.Context, table, column string, cutoff time.Time) (int64, error) {
	if last, ok := s.retentionCutoffs.Load(table); ok && last.(time.Time).Equal(cutoff) {
		return 0, nil
	}
	deleted, err := s.chDeleteWhere(ctx, table, column+" < ?", cutoff)
	if err != nil {
		return 0, err
	}
	s.retentionCutoffs.Store(table, cutoff)
	return deleted, nil
}

// DeleteLog deletes a log entry by id with a lightweight delete, and with it
// what Warp's topic tables hold about it. There is no transaction to undo the
// log delete with, so a topic cleanup failure after it is ErrPartialLogDelete.
func (s *ClickHouseLogStore) DeleteLog(ctx context.Context, id string) error {
	if err := s.chLightweightDelete(ctx, "logs", "id = ?", id); err != nil {
		return err
	}
	if err := s.deleteWarpTopicRowsForLogs(ctx, []string{id}); err != nil {
		return fmt.Errorf("%w: %w", ErrPartialLogDelete, err)
	}
	return nil
}

// DeleteLogs deletes multiple log entries by id with one lightweight delete,
// and with them what Warp's topic tables hold about them. See DeleteLog for
// ErrPartialLogDelete.
func (s *ClickHouseLogStore) DeleteLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.chLightweightDelete(ctx, "logs", "id IN ?", ids); err != nil {
		return err
	}
	if err := s.deleteWarpTopicRowsForLogs(ctx, ids); err != nil {
		return fmt.Errorf("%w: %w", ErrPartialLogDelete, err)
	}
	return nil
}

// deleteWarpTopicRowsForLogs is the lightweight-delete form of the RDB
// stores' package-level function of the same name.
func (s *ClickHouseLogStore) deleteWarpTopicRowsForLogs(ctx context.Context, ids []string) error {
	for chunk := range slices.Chunk(ids, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "warp_topic_assignments", "log_id IN ?", chunk); err != nil {
			return err
		}
		if err := s.chLightweightDelete(ctx, "warp_topic_unmatched", "log_id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// DeleteMCPToolLogs deletes multiple MCP tool log entries by id with one
// lightweight delete.
func (s *ClickHouseLogStore) DeleteMCPToolLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.chLightweightDelete(ctx, "mcp_tool_logs", "id IN ?", ids)
}

func (s *ClickHouseLogStore) FindAgentLogsForDeletion(ctx context.Context, ids []string) ([]*AgentLog, error) {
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

// DeleteAgentLogs deletes the identified Agent log rows together with every row
// sharing their request IDs, mirroring the SQL stores so a deleted operation's
// correlated stream events do not survive as orphans.
func (s *ClickHouseLogStore) DeleteAgentLogs(ctx context.Context, ids []string) error {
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
	return s.chLightweightDelete(ctx, "agent_logs", "id IN ?", entryIDs)
}

// Flush removes stale processing log rows. Overridden so the minute sweep is
// a probe plus at most one lightweight delete. The error text matches the
// SQL stores so the logging plugin's warnings are unchanged.
func (s *ClickHouseLogStore) Flush(ctx context.Context, since time.Time) error {
	if err := s.chFlushProcessing(ctx, "logs", since); err != nil {
		return fmt.Errorf("failed to cleanup old processing logs: %w", err)
	}
	return nil
}

// FlushMCPToolLogs removes stale processing MCP tool log rows. See Flush.
func (s *ClickHouseLogStore) FlushMCPToolLogs(ctx context.Context, since time.Time) error {
	if err := s.chFlushProcessing(ctx, "mcp_tool_logs", since); err != nil {
		return fmt.Errorf("failed to cleanup old processing MCP tool logs: %w", err)
	}
	return nil
}

// FlushAgentLogs removes stale processing A2A log rows. See Flush.
func (s *ClickHouseLogStore) FlushAgentLogs(ctx context.Context, since time.Time) error {
	if err := s.chFlushProcessing(ctx, "agent_logs", since); err != nil {
		return fmt.Errorf("failed to cleanup old processing A2A logs: %w", err)
	}
	return nil
}

// FlushRelayLogs removes stale processing relay log rows. See Flush.
func (s *ClickHouseLogStore) FlushRelayLogs(ctx context.Context, since time.Time) error {
	if err := s.chFlushProcessing(ctx, "relay_logs", since); err != nil {
		return fmt.Errorf("failed to cleanup old processing relay logs: %w", err)
	}
	return nil
}

// DeleteExpiredAsyncJobs deletes async jobs whose expiry has passed with one
// lightweight delete; the count is selected first because mutations never
// report rows affected.
func (s *ClickHouseLogStore) DeleteExpiredAsyncJobs(ctx context.Context) (int64, error) {
	return s.chDeleteWhere(ctx, "async_jobs", "expires_at IS NOT NULL AND expires_at < ?", time.Now().UTC())
}

// DeleteStaleAsyncJobs deletes processing jobs created before staleSince.
// See DeleteExpiredAsyncJobs.
func (s *ClickHouseLogStore) DeleteStaleAsyncJobs(ctx context.Context, staleSince time.Time) (int64, error) {
	return s.chDeleteWhere(ctx, "async_jobs", "status = 'processing' AND created_at < ?", staleSince)
}

// DeleteExpiredWebhookDeliveries deletes webhook delivery history whose
// expiry has passed. See DeleteExpiredAsyncJobs.
func (s *ClickHouseLogStore) DeleteExpiredWebhookDeliveries(ctx context.Context) (int64, error) {
	return s.chDeleteWhere(ctx, "webhook_deliveries", "expires_at IS NOT NULL AND expires_at < ?", time.Now().UTC())
}

// UpdateAsyncJob applies a column->value map to an async job row via
// read-modify-write.
func (s *ClickHouseLogStore) UpdateAsyncJob(ctx context.Context, id string, updates map[string]interface{}) error {
	st, err := chParseSchema(s.db, &AsyncJob{})
	if err != nil {
		return err
	}
	defer s.lockRMW("async_jobs", id)()
	var existing AsyncJob
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	dest := reflect.ValueOf(&existing).Elem()
	if err := chApplyUpdateMap(ctx, st, dest, updates); err != nil {
		return err
	}
	return s.chReinsert(ctx, &existing)
}

// --- Warp conversations ---
//
// The SQL implementations in warpconversations.go wrap every write in a
// transaction. ClickHouse has none, and it has no cheap UPDATE or DELETE
// either, so each write path is re-expressed here: the timestamp bump becomes a
// read-modify-write re-insert under the row's RMW shard lock, and every delete
// becomes a lightweight delete. The ordering rules are the same ones the SQL
// versions document, and the reason is unchanged - only the primitives differ.
//
// The reads (ListWarpConversations, CountWarpMessages, GetWarpConversation) and
// CreateWarpConversation are inherited as-is: plain SELECTs and a plain INSERT
// both work here, and an id collision on create is not a case this store has to
// absorb, because the id is generated server-side per thread.

// AppendWarpMessages adds turns and bumps the thread's updated time.
//
// Messages are written before the bump, which is the safe half to lose: a
// thread carrying its new messages under a stale timestamp sorts low in the
// history but is intact, while a bumped thread with no messages would advertise
// a turn that was never saved. The SQL store gets both or neither; here the
// choice has to be made explicitly.
func (s *ClickHouseLogStore) AppendWarpMessages(ctx context.Context, ownerID, conversationID string, messages []WarpMessage) error {
	if len(messages) == 0 {
		return nil
	}
	// The whole read-modify-write is held: two appends to one thread would
	// otherwise read the same base row and the later re-insert would drop the
	// earlier one's timestamp. The messages themselves never collide - Position
	// is scoped to the append that wrote it.
	//
	// rmwLocks is per-process. Two Bifrost instances sharing one ClickHouse
	// cluster are serialized by the owner's distributed lock instead, since
	// ClickHouse offers neither transactions nor a conditional insert. Without a
	// locker the re-check below is the only guard; see the comment there for
	// what it does not fix on its own.
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return err
	}
	defer release()
	defer s.lockRMW("warp_conversations", conversationID)()

	var existing WarpConversation
	if err := s.db.WithContext(ctx).
		Where("id = ? AND owner_id = ?", conversationID, ownerID).
		First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrWarpConversationNotFound
		}
		return err
	}
	for i := range messages {
		messages[i].ConversationID = conversationID
		messages[i].Position = i
	}
	if err := s.warpQuorumWrite(ctx, func(ctx context.Context) error {
		return s.db.WithContext(ctx).Create(&messages).Error
	}); err != nil {
		return err
	}
	// Re-read before the re-insert, because the thread may have been deleted by
	// another instance while these messages were being written. Without this the
	// re-insert lands with a higher ver than anything the delete left behind, and
	// ReplacingMergeTree resurrects a conversation somebody asked to be rid of.
	//
	// What this fixes: the transcript no longer outlives the delete. The messages
	// just written are removed and the caller is told the thread is gone, so the
	// content someone deleted does not sit in warp_messages unreachable.
	//
	// What it does not fix on its own: a delete committing between this check
	// and the re-insert still resurrects the row, because a lightweight delete
	// writes a row mask, not a versioned row, and loses to a later insert. The
	// owner's distributed lock closes that across instances - every Warp delete
	// takes it too - so this re-check only matters when no locker is configured.
	stillThere, err := s.chExistsWhere(ctx, "warp_conversations", "id = ? AND owner_id = ?", conversationID, ownerID)
	if err != nil {
		return err
	}
	if !stillThere {
		if cleanupErr := s.chLightweightDelete(ctx, "warp_messages", "conversation_id = ?", conversationID); cleanupErr != nil {
			return fmt.Errorf("warp conversation %s was deleted mid-append and its messages could not be removed: %w", conversationID, cleanupErr)
		}
		return ErrWarpConversationNotFound
	}
	// Nil the association before re-inserting: chReinsert goes through Create,
	// and a populated Messages slice would have GORM write the whole transcript
	// back as well.
	existing.Messages = nil
	// Monotonic against what this instance read, matching the SQL store. This is
	// a partial guard here and deliberately labelled as one: the table is a
	// ReplacingMergeTree keyed on ver, which defaults to now64(), so the newest
	// reinsert wins regardless of updated_at. Two instances that both read T0 and
	// reinsert T2 then T1 still leave T1 effective - the clamp only ever sees the
	// stale T0 it read. Closing that needs a conditional or explicitly versioned
	// write that keeps the greatest updated_at at commit time, which ClickHouse
	// cannot express through this path; see the note in AppendWarpMessages.
	stamp := messages[len(messages)-1].CreatedAt
	if existing.UpdatedAt.After(stamp) {
		stamp = existing.UpdatedAt
	}
	existing.UpdatedAt = stamp
	return s.warpQuorumWrite(ctx, func(ctx context.Context) error { return s.chReinsert(ctx, &existing) })
}

// DeleteWarpConversation removes a thread and its messages.
//
// Messages go first here, the opposite of the bulk sweeps below, because there
// is no staleness predicate that could spare the thread: it is going either
// way, so the risk to avoid is the transcript outliving it. Orphaned messages
// are unreachable copies of the exact content somebody asked to be rid of.
func (s *ClickHouseLogStore) DeleteWarpConversation(ctx context.Context, ownerID, id string) error {
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return err
	}
	defer release()
	defer s.lockRMW("warp_conversations", id)()
	exists, err := s.chExistsWhere(ctx, "warp_conversations", "id = ? AND owner_id = ?", id, ownerID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrWarpConversationNotFound
	}
	if err := s.chLightweightDelete(ctx, "warp_messages", "conversation_id = ?", id); err != nil {
		return err
	}
	return s.chLightweightDelete(ctx, "warp_conversations", "id = ? AND owner_id = ?", id, ownerID)
}

// warpReplicaContext makes a Warp write or read consistent across the replicas
// of a cluster (no-op single-node). Replication is asynchronous, so without it
// a second Confirm answered by a replica the first claim's re-insert has not
// reached yet would read the card as unclaimed and claim it again; the owner's
// distributed lock orders the two claims but cannot make that read current.
// Writes wait for a quorum of replicas, sequentially (insert_quorum = 'auto',
// insert_quorum_parallel = 0), and reads only answer once their replica holds
// every quorum insert (select_sequential_consistency = 1), the pairing
// ClickHouse documents for ReplicatedMergeTree. The cost: with a majority of
// replicas down, Warp history writes fail rather than land on one replica.
//
// WithSettings replaces any settings already on ctx, so it is built per call.
func (s *ClickHouseLogStore) warpReplicaContext(ctx context.Context, write bool) context.Context {
	if s.cluster == "" {
		return ctx
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(warpReplicaSettings(write)))
}

// warpReplicaSettings are the settings warpReplicaContext applies.
func warpReplicaSettings(write bool) clickhouse.Settings {
	if write {
		return clickhouse.Settings{"insert_quorum": "auto", "insert_quorum_parallel": 0}
	}
	return clickhouse.Settings{"select_sequential_consistency": 1}
}

// warpQuorumWriteLockKey is the shared lock every Warp quorum insert takes.
const warpQuorumWriteLockKey = "warp_quorum_write"

// warpQuorumWrite runs one Warp insert with the replica quorum settings. With
// insert_quorum_parallel = 0 a replicated table accepts one quorum insert at a
// time and refuses the next with UNSATISFIED_QUORUM_FOR_PREVIOUS_WRITE until the
// previous one has reached its quorum. The owner lock only orders one owner's
// writes, so on a cluster every quorum insert also takes this one lock, here and
// on every instance sharing the locker; the claim reads keep their sequential
// consistency, which parallel quorum inserts would not give. It is taken last,
// inside the owner and RMW locks, so it cannot deadlock against them.
func (s *ClickHouseLogStore) warpQuorumWrite(ctx context.Context, write func(context.Context) error) error {
	if s.cluster == "" {
		return write(ctx)
	}
	s.warpQuorumMu.Lock()
	defer s.warpQuorumMu.Unlock()
	held, release, err := s.lockShared(ctx, warpQuorumWriteLockKey)
	if err != nil {
		return fmt.Errorf("acquire warp quorum write lock: %w", err)
	}
	defer release()
	return write(s.warpReplicaContext(held, true))
}

// SwapWarpQuestion replaces one message's stored question only if it still
// holds expected and is still the thread's newest message. ClickHouse has no
// conditional UPDATE, so the checks and the re-insert run under the owner's
// distributed lock, which every Warp write to the thread takes, including
// AppendWarpMessages, and this process's RMW lock.
//
// On a cluster the reads and the re-insert are made consistent across replicas
// (warpReplicaContext), since the lock orders claims but does not make a
// replica's read current.
//
// Without a distributed locker the swap is refused (ErrWarpClaimNeedsSharedLock):
// the RMW lock is per-process, so two replicas sharing this ClickHouse could
// both claim one card and run the confirmed change twice.
func (s *ClickHouseLogStore) SwapWarpQuestion(ctx context.Context, ownerID, conversationID, messageID, expected, replacement string) (bool, error) {
	if s.locker == nil {
		return false, ErrWarpClaimNeedsSharedLock
	}
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return false, err
	}
	defer release()
	defer s.lockRMW("warp_messages", messageID)()
	// On a cluster the reads see every quorum insert, the claim before this one
	// included, whichever replica answers (see warpReplicaContext).
	readCtx := s.warpReplicaContext(ctx, false)
	owned, err := s.chExistsWhere(readCtx, "warp_conversations", "id = ? AND owner_id = ?", conversationID, ownerID)
	if err != nil || !owned {
		return false, err
	}
	newest, err := newestWarpMessageID(s.db.WithContext(readCtx), conversationID)
	if err != nil || newest != messageID {
		return false, err
	}
	var message WarpMessage
	if err := s.db.WithContext(readCtx).Where("conversation_id = ? AND id = ?", conversationID, messageID).First(&message).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if message.QuestionJSON != expected {
		return false, nil
	}
	message.QuestionJSON = replacement
	if err := s.warpQuorumWrite(ctx, func(ctx context.Context) error { return s.chReinsert(ctx, &message) }); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteWarpConversationIfEmpty removes a thread only if it has no messages.
//
// Held under the same locks AppendWarpMessages holds for its whole write - the
// owner's distributed lock and this process's RMW lock - so an append on any
// instance either finishes first and the check sees its messages, or starts
// after and finds the thread gone. Without a locker only the RMW lock applies:
// an append on another instance that loses the race sees the thread missing on
// its re-check, removes its own messages and returns
// ErrWarpConversationNotFound.
func (s *ClickHouseLogStore) DeleteWarpConversationIfEmpty(ctx context.Context, ownerID, id string) (bool, error) {
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return false, err
	}
	defer release()
	defer s.lockRMW("warp_conversations", id)()
	exists, err := s.chExistsWhere(ctx, "warp_conversations", "id = ? AND owner_id = ?", id, ownerID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, ErrWarpConversationNotFound
	}
	hasMessages, err := s.chExistsWhere(ctx, "warp_messages", "conversation_id = ?", id)
	if err != nil || hasMessages {
		return false, err
	}
	if err := s.chLightweightDelete(ctx, "warp_conversations", "id = ? AND owner_id = ?", id, ownerID); err != nil {
		return false, err
	}
	return true, nil
}

// PruneWarpConversations drops an owner's oldest threads beyond keep.
func (s *ClickHouseLogStore) PruneWarpConversations(ctx context.Context, ownerID string, keep int) (int64, error) {
	if keep <= 0 {
		return 0, fmt.Errorf("keep must be positive")
	}
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return 0, err
	}
	defer release()
	var stale []WarpConversation
	if err := s.db.WithContext(ctx).
		Where("owner_id = ?", ownerID).
		Order("updated_at DESC").
		Offset(keep).
		Limit(1000).
		Find(&stale).Error; err != nil {
		return 0, err
	}
	if len(stale) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(stale))
	newest := stale[0].UpdatedAt
	for _, conversation := range stale {
		ids = append(ids, conversation.ID)
		if conversation.UpdatedAt.After(newest) {
			newest = conversation.UpdatedAt
		}
	}
	defer s.lockRMWBatch("warp_conversations", ids)()
	deleted, err := s.chDeleteWhere(ctx, "warp_conversations",
		"id IN ? AND owner_id = ? AND updated_at <= ?", ids, ownerID, newest)
	if err != nil {
		return 0, err
	}
	return deleted, s.deleteStrandedWarpMessages(ctx, ids)
}

// DeleteWarpConversationsOlderThan drops threads last touched before the cutoff,
// across all owners, and returns how many it removed.
//
// One bounded batch per call, like the SQL implementation, so a caller clearing
// a backlog loops until a call returns zero. See the SQL implementation for why
// this runs off Warp's own retention setting rather than the table TTL every
// other table here uses.
func (s *ClickHouseLogStore) DeleteWarpConversationsOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	var stale []WarpConversation
	if err := s.db.WithContext(ctx).
		Where("updated_at < ?", cutoff).
		Limit(1000).
		Find(&stale).Error; err != nil {
		return 0, err
	}
	if len(stale) == 0 {
		return 0, nil
	}
	// Grouped by owner, because that is what the shared lock is keyed on: each
	// owner's threads are deleted under that owner's lock, so an append on
	// another instance reviving one of them cannot interleave with the delete.
	// The updated_at predicate still re-asserts staleness under the lock.
	byOwner := map[string][]string{}
	for _, conversation := range stale {
		byOwner[conversation.OwnerID] = append(byOwner[conversation.OwnerID], conversation.ID)
	}
	owners := make([]string, 0, len(byOwner))
	for owner := range byOwner {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	var total int64
	for _, owner := range owners {
		deleted, err := s.deleteStaleWarpConversationsForOwner(ctx, owner, byOwner[owner], cutoff)
		total += deleted
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *ClickHouseLogStore) deleteStaleWarpConversationsForOwner(ctx context.Context, ownerID string, ids []string, cutoff time.Time) (int64, error) {
	ctx, release, err := s.lockWarpOwner(ctx, ownerID)
	if err != nil {
		return 0, err
	}
	defer release()
	defer s.lockRMWBatch("warp_conversations", ids)()
	deleted, err := s.chDeleteWhere(ctx, "warp_conversations", "id IN ? AND owner_id = ? AND updated_at < ?", ids, ownerID, cutoff)
	if err != nil {
		return 0, err
	}
	return deleted, s.deleteStrandedWarpMessages(ctx, ids)
}

// deleteStrandedWarpMessages is the ClickHouse form of the helper of the same
// name in warpconversations.go: the bulk deletes re-assert staleness, so only
// the threads that actually went lose their transcripts.
func (s *ClickHouseLogStore) deleteStrandedWarpMessages(ctx context.Context, ids []string) error {
	var survivors []string
	if err := s.db.WithContext(ctx).
		Model(&WarpConversation{}).
		Where("id IN ?", ids).
		Pluck("id", &survivors).Error; err != nil {
		return err
	}
	removed := warpThreadsRemoved(ids, survivors)
	if len(removed) == 0 {
		return nil
	}
	return s.chLightweightDelete(ctx, "warp_messages", "conversation_id IN ?", removed)
}

// --- Warp topics ---
//
// The reads are inherited: plain SELECTs that the connection-level final = 1
// collapses to each row's newest version. The writes are overridden because
// the SQL forms upsert with ON CONFLICT, which ClickHouse does not have. Here
// a plain insert is the upsert: each table is ordered by its identity, so
// ReplacingMergeTree keeps only the newest row written for it. The deletes are
// overridden for the same reason every delete in this file is.

// chWarpTopicDeleteChunk bounds the ids one delete names, which bounds the
// statement's text below max_query_size (256 KiB by default).
const chWarpTopicDeleteChunk = 1000

// UpsertWarpTopics writes topics whole, replacing any row with the same ID.
func (s *ClickHouseLogStore) UpsertWarpTopics(ctx context.Context, topics []WarpTopic) error {
	if len(topics) == 0 {
		return nil
	}
	if err := prepareWarpTopics(topics, time.Now().UTC()); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Create(&topics).Error
}

// UpsertWarpTopicAssignments writes one row per request. A request written
// again replaces its earlier row because (timestamp, log_id) is unchanged.
func (s *ClickHouseLogStore) UpsertWarpTopicAssignments(ctx context.Context, assignments []WarpTopicAssignment) error {
	if len(assignments) == 0 {
		return nil
	}
	if err := prepareWarpTopicAssignments(assignments, time.Now().UTC()); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Create(&assignments).Error
}

// DeleteWarpTopicAssignments removes the given requests' assignments with
// lightweight deletes.
func (s *ClickHouseLogStore) DeleteWarpTopicAssignments(ctx context.Context, logIDs []string) error {
	for chunk := range slices.Chunk(logIDs, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "warp_topic_assignments", "log_id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// DeleteWarpTopicAssignmentsUnmatchedSince removes the rows filed under no
// topic at or after since, with one lightweight delete.
func (s *ClickHouseLogStore) DeleteWarpTopicAssignmentsUnmatchedSince(ctx context.Context, since time.Time) error {
	placeholder, arg := warpTopicTimeArg(s.db, since)
	return s.chLightweightDelete(ctx, "warp_topic_assignments", "topic_id = ? AND assigned_at >= "+placeholder, "", arg)
}

// DeleteWarpTopicAssignmentsBatch deletes every assignment whose log was
// created before cutoff with one lightweight delete; see DeleteLogsBatch for
// why batchSize is ignored.
func (s *ClickHouseLogStore) DeleteWarpTopicAssignmentsBatch(ctx context.Context, cutoff time.Time, _ int) (int64, error) {
	return s.chRetentionDelete(ctx, "warp_topic_assignments", "created_at", cutoff)
}

// AddWarpTopicUnmatched puts requests in the unmatched pool.
func (s *ClickHouseLogStore) AddWarpTopicUnmatched(ctx context.Context, rows []WarpTopicUnmatched) error {
	if len(rows) == 0 {
		return nil
	}
	if err := prepareWarpTopicUnmatched(rows); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Create(&rows).Error
}

// DeleteWarpTopicUnmatched removes requests from the pool.
func (s *ClickHouseLogStore) DeleteWarpTopicUnmatched(ctx context.Context, logIDs []string) error {
	for chunk := range slices.Chunk(logIDs, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "warp_topic_unmatched", "log_id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// AddWarpVectorDeletes records deleted logs whose vector delete failed. A log
// recorded twice is one row once the table merges, and listed twice until
// then, which costs a retry one more vector delete.
func (s *ClickHouseLogStore) AddWarpVectorDeletes(ctx context.Context, rows []WarpVectorDelete) error {
	if len(rows) == 0 {
		return nil
	}
	if err := prepareWarpVectorDeletes(rows, time.Now()); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Create(&rows).Error
}

// DeleteWarpVectorDeletes removes the rows of logs whose vector is gone.
func (s *ClickHouseLogStore) DeleteWarpVectorDeletes(ctx context.Context, logIDs []string) error {
	for chunk := range slices.Chunk(logIDs, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "warp_vector_deletes", "log_id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// PruneWarpTopicUnmatched bounds the pool by age and by count, with one
// lightweight delete for both.
func (s *ClickHouseLogStore) PruneWarpTopicUnmatched(ctx context.Context, olderThan time.Time, keep int) (int64, error) {
	where, args, err := warpTopicUnmatchedPruneWhere(ctx, s.db, olderThan, keep)
	if err != nil || where == "" {
		return 0, err
	}
	return s.chDeleteWhere(ctx, "warp_topic_unmatched", where, args...)
}

// DeleteWarpTopicUnmatchedExcept drops the pool rows of every other embedding
// model with one lightweight delete.
func (s *ClickHouseLogStore) DeleteWarpTopicUnmatchedExcept(ctx context.Context, embeddingSignature string) (int64, error) {
	return s.chDeleteWhere(ctx, "warp_topic_unmatched", "embedding_signature <> ?", embeddingSignature)
}

// DeleteWarpTopics removes topic and theme rows with lightweight deletes.
func (s *ClickHouseLogStore) DeleteWarpTopics(ctx context.Context, ids []string) error {
	for chunk := range slices.Chunk(ids, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "warp_topics", "id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// DeleteWarpTopicUnmatchedBatch deletes every pool row whose log was created
// before cutoff with one lightweight delete.
func (s *ClickHouseLogStore) DeleteWarpTopicUnmatchedBatch(ctx context.Context, cutoff time.Time, _ int) (int64, error) {
	return s.chRetentionDelete(ctx, "warp_topic_unmatched", "created_at", cutoff)
}

// BatchCreateRelayLogsIfNotExists inserts Relay Logs rows whose IDs are absent and
// returns the inserted IDs; ClickHouse has no ON CONFLICT, so absent IDs are found first.
func (s *ClickHouseLogStore) BatchCreateRelayLogsIfNotExists(ctx context.Context, entries []*RelayLog) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(entries))
	inserted := make([]string, 0, len(entries))
	err := forEachRMWChunk(entries, func(chunk []*RelayLog) error {
		fresh := make([]*RelayLog, 0, len(chunk))
		ids := make([]string, 0, len(chunk))
		for _, entry := range chunk {
			if entry == nil {
				continue
			}
			if _, ok := seen[entry.ID]; ok {
				continue
			}
			seen[entry.ID] = struct{}{}
			fresh = append(fresh, entry)
			ids = append(ids, entry.ID)
		}
		if len(fresh) == 0 {
			return nil
		}
		defer s.lockRMWBatch("relay_logs", ids)()
		missing, err := chFilterMissing(ctx, s, "relay_logs", fresh, func(l *RelayLog) string { return l.ID }, func(l *RelayLog) time.Time { return l.Timestamp })
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		if err := s.db.WithContext(ctx).Create(&missing).Error; err != nil {
			return err
		}
		for _, entry := range missing {
			inserted = append(inserted, entry.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// DeleteRelayLogsBatch removes Relay Logs rows older than cutoff, as DeleteLogsBatch does for the
// request logs, so the retention cleaner prunes relay rows on ClickHouse too.
func (s *ClickHouseLogStore) DeleteRelayLogsBatch(ctx context.Context, cutoff time.Time, _ int) (int64, error) {
	return s.chRetentionDelete(ctx, "relay_logs", "timestamp", cutoff)
}

// DeleteRelayLogs deletes the identified rows with a lightweight delete.
func (s *ClickHouseLogStore) DeleteRelayLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Raw SQL would skip the caller's scope, so the rows they may see are selected first, as
	// DeleteAgentLogs does, and only those are deleted.
	var entryIDs []string
	if err := s.ScopedDB(ctx).Model(&RelayLog{}).Where("id IN ? OR parent_log_id IN ?", ids, ids).Pluck("id", &entryIDs).Error; err != nil {
		return err
	}
	if len(entryIDs) == 0 {
		return nil
	}
	return s.chLightweightDelete(ctx, "relay_logs", "id IN ?", entryIDs)
}

// --- Complexity phrase suggestions ---
//
// As with Warp's topics, the reads are inherited and the writes and deletes
// are overridden: a plain insert is the upsert, because each table is ordered
// by its identity and ReplacingMergeTree keeps the newest row written for it.

// UpsertComplexitySuggestions writes suggestions whole, replacing any row with
// the same ID.
func (s *ClickHouseLogStore) UpsertComplexitySuggestions(ctx context.Context, suggestions []ComplexitySuggestion) error {
	if len(suggestions) == 0 {
		return nil
	}
	if err := prepareComplexitySuggestions(suggestions, time.Now().UTC()); err != nil {
		return err
	}
	return chCreateInChunks(ctx, s, suggestions)
}

// chCreateInChunks inserts rows complexitySuggestionWriteBatch at a time, as
// the RDB store does, so one call never builds a single statement for all of
// them. It stops at the first failed chunk; the chunks before it stay
// written, which a retry of the whole call overwrites as the newest version.
func chCreateInChunks[T any](ctx context.Context, s *ClickHouseLogStore, rows []T) error {
	for chunk := range slices.Chunk(rows, complexitySuggestionWriteBatch) {
		if err := s.db.WithContext(ctx).Create(&chunk).Error; err != nil {
			return err
		}
	}
	return nil
}

// complexitySuggestionLockKey is the shared lock for one suggestion's status.
func complexitySuggestionLockKey(id string) string {
	return "model_routing_suggestion:" + id
}

// ReconcileComplexitySuggestions writes a run's outcome. New rows are
// inserted; an existing row is read, checked and written back whole under the
// suggestion's lock, as a status change is, only while it is still at the
// status the run read it at.
func (s *ClickHouseLogStore) ReconcileComplexitySuggestions(ctx context.Context, writes []ComplexitySuggestionWrite) ([]string, error) {
	inserts, updates, err := splitComplexitySuggestionWrites(writes)
	if err != nil {
		return nil, err
	}
	var skipped []string
	for _, w := range updates {
		written, err := s.writeComplexitySuggestionFrom(ctx, w)
		if err != nil {
			return skipped, err
		}
		if !written {
			skipped = append(skipped, w.Suggestion.ID)
		}
	}
	if len(inserts) > 0 {
		if err := chCreateInChunks(ctx, s, inserts); err != nil {
			return skipped, err
		}
	}
	return skipped, nil
}

func (s *ClickHouseLogStore) writeComplexitySuggestionFrom(ctx context.Context, w ComplexitySuggestionWrite) (bool, error) {
	held, release, err := s.lockShared(ctx, complexitySuggestionLockKey(w.Suggestion.ID))
	if err != nil {
		return false, fmt.Errorf("acquire suggestion lock: %w", err)
	}
	defer release()
	unlock := s.lockRMW("model_routing_suggestions", w.Suggestion.ID)
	defer unlock()
	rows, err := s.ListComplexitySuggestions(held, ComplexitySuggestionFilter{IDs: []string{w.Suggestion.ID}, OmitCentroids: true})
	if err != nil {
		return false, err
	}
	if len(rows) == 0 || rows[0].Status != w.From {
		return false, nil
	}
	written := []ComplexitySuggestion{w.Suggestion}
	if err := s.db.WithContext(held).Create(&written).Error; err != nil {
		return false, err
	}
	return true, nil
}

// UpdateComplexitySuggestionStatus moves a suggestion between statuses.
// ClickHouse has no conditional update, so the row is read, checked and
// written back whole under the suggestion's lock: the shared one when a
// locker is set, so decisions on any instance are serialized, and this
// process's row lock. Of two decisions read from the same status only the
// first lands. A run's writes to existing rows take the same lock (see
// ReconcileComplexitySuggestions), so a decision and a run never both land on
// the status they read.
func (s *ClickHouseLogStore) UpdateComplexitySuggestionStatus(ctx context.Context, id, from, to string, resolvedAt *time.Time) (bool, error) {
	held, release, err := s.lockShared(ctx, complexitySuggestionLockKey(id))
	if err != nil {
		return false, fmt.Errorf("acquire suggestion lock: %w", err)
	}
	defer release()
	unlock := s.lockRMW("model_routing_suggestions", id)
	defer unlock()
	rows, err := s.ListComplexitySuggestions(held, ComplexitySuggestionFilter{IDs: []string{id}})
	if err != nil {
		return false, err
	}
	if len(rows) == 0 || rows[0].Status != from {
		return false, nil
	}
	row := rows[0]
	row.Status, row.ResolvedAt = to, resolvedAt
	written := []ComplexitySuggestion{row}
	if err := prepareComplexitySuggestions(written, time.Now().UTC()); err != nil {
		return false, err
	}
	if err := s.db.WithContext(held).Create(&written).Error; err != nil {
		return false, err
	}
	return true, nil
}

// DeleteComplexitySuggestions removes suggestions outright.
func (s *ClickHouseLogStore) DeleteComplexitySuggestions(ctx context.Context, ids []string) error {
	for chunk := range slices.Chunk(ids, chWarpTopicDeleteChunk) {
		if err := s.chLightweightDelete(ctx, "model_routing_suggestions", "id IN ?", chunk); err != nil {
			return err
		}
	}
	return nil
}

// complexitySuggestionRunLockKey is the shared lock for one run's row.
func complexitySuggestionRunLockKey(id string) string {
	return "model_routing_suggestion_run:" + id
}

// UpsertComplexitySuggestionRun writes a run whole, replacing any row with the
// same ID. It takes the run's locks, as UpdateComplexitySuggestionRunStatus
// does, so a conditional status change is never interleaved with a write of
// the same run.
func (s *ClickHouseLogStore) UpsertComplexitySuggestionRun(ctx context.Context, run *ComplexitySuggestionRun) error {
	held, release, err := s.lockShared(ctx, complexitySuggestionRunLockKey(run.ID))
	if err != nil {
		return fmt.Errorf("acquire suggestion run lock: %w", err)
	}
	defer release()
	unlock := s.lockRMW("model_routing_suggestion_runs", run.ID)
	defer unlock()
	if err := prepareComplexitySuggestionRun(run, time.Now().UTC()); err != nil {
		return err
	}
	return s.db.WithContext(held).Create(run).Error
}

// UpdateComplexitySuggestionRunStatus ends a run. ClickHouse has no
// conditional update, so the row is read, checked and written back whole
// under the run's locks: the shared one when a locker is set, so it is
// serialized with every instance's writes of the run, and this process's row
// lock. Every write of a run takes the same locks, so an outcome the run
// wrote first is never overwritten.
func (s *ClickHouseLogStore) UpdateComplexitySuggestionRunStatus(ctx context.Context, id string, from []string, to string, finishedAt *time.Time) (bool, error) {
	if len(from) == 0 {
		return false, nil
	}
	held, release, err := s.lockShared(ctx, complexitySuggestionRunLockKey(id))
	if err != nil {
		return false, fmt.Errorf("acquire suggestion run lock: %w", err)
	}
	defer release()
	unlock := s.lockRMW("model_routing_suggestion_runs", id)
	defer unlock()
	runs, err := s.ListComplexitySuggestionRuns(held, ComplexitySuggestionRunFilter{IDs: []string{id}}, 1)
	if err != nil {
		return false, err
	}
	if len(runs) == 0 || !slices.Contains(from, runs[0].Status) {
		return false, nil
	}
	run := runs[0]
	run.Status, run.Stage, run.FinishedAt = to, "", finishedAt
	if err := prepareComplexitySuggestionRun(&run, time.Now().UTC()); err != nil {
		return false, err
	}
	if err := s.db.WithContext(held).Create(&run).Error; err != nil {
		return false, err
	}
	return true, nil
}

// InsertComplexitySuggestionRun writes a run unless one with its ID exists.
// ClickHouse has no insert-if-absent, so the run is looked up and written
// under its lock: the shared one when a locker is set, so registrations on
// any instance are serialized, and this process's row lock.
func (s *ClickHouseLogStore) InsertComplexitySuggestionRun(ctx context.Context, run *ComplexitySuggestionRun) (bool, error) {
	if err := prepareComplexitySuggestionRun(run, time.Now().UTC()); err != nil {
		return false, err
	}
	held, release, err := s.lockShared(ctx, complexitySuggestionRunLockKey(run.ID))
	if err != nil {
		return false, fmt.Errorf("acquire suggestion run lock: %w", err)
	}
	defer release()
	unlock := s.lockRMW("model_routing_suggestion_runs", run.ID)
	defer unlock()
	existing, err := s.ListComplexitySuggestionRuns(held, ComplexitySuggestionRunFilter{IDs: []string{run.ID}}, 1)
	if err != nil {
		return false, err
	}
	if len(existing) > 0 {
		return false, nil
	}
	if err := s.db.WithContext(held).Create(run).Error; err != nil {
		return false, err
	}
	return true, nil
}

// PruneComplexitySuggestionRuns keeps one router's newest keep runs, with
// one lightweight delete.
func (s *ClickHouseLogStore) PruneComplexitySuggestionRuns(ctx context.Context, routerID string, keep int) (int64, error) {
	if keep <= 0 {
		return 0, fmt.Errorf("keep must be positive")
	}
	where, args, err := complexitySuggestionRunPruneWhere(ctx, s.db, routerID, keep)
	if err != nil || where == "" {
		return 0, err
	}
	return s.chDeleteWhere(ctx, "model_routing_suggestion_runs", where, args...)
}

// DeleteComplexityRouterSuggestions removes a router's suggestions and runs,
// with one lightweight delete each. There is no transaction to undo the first
// with, so a failure on the second leaves the runs, which a retry removes.
func (s *ClickHouseLogStore) DeleteComplexityRouterSuggestions(ctx context.Context, routerID string) error {
	if routerID == "" {
		return fmt.Errorf("router id is required")
	}
	if err := s.chLightweightDelete(ctx, "model_routing_suggestions", "router_id = ?", routerID); err != nil {
		return err
	}
	return s.chLightweightDelete(ctx, "model_routing_suggestion_runs", "router_id = ?", routerID)
}

// AddComplexityVectorDeletes records deleted logs whose captured vector delete
// failed. A (log, namespace) recorded twice is one row once the table
// merges.
func (s *ClickHouseLogStore) AddComplexityVectorDeletes(ctx context.Context, rows []ComplexityVectorDelete) error {
	if len(rows) == 0 {
		return nil
	}
	if err := prepareComplexityVectorDeletes(rows, time.Now()); err != nil {
		return err
	}
	return chCreateInChunks(ctx, s, rows)
}

// DeleteComplexityVectorDeletes removes exactly the given (log, namespace)
// rows.
func (s *ClickHouseLogStore) DeleteComplexityVectorDeletes(ctx context.Context, rows []ComplexityVectorDelete) error {
	for chunk := range slices.Chunk(rows, chWarpTopicDeleteChunk) {
		where, args := complexityVectorDeleteWhere(chunk)
		if err := s.chLightweightDelete(ctx, "model_routing_vector_deletes", where, args...); err != nil {
			return err
		}
	}
	return nil
}
