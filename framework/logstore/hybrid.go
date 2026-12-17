package logstore

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

const (
	defaultUploadWorkers   = 10
	defaultUploadQueueSize = 5000
	// MaxContentSummaryBytes caps the content_summary column, on write and in
	// the list query; a summary that long may have been cut mid-message.
	MaxContentSummaryBytes     = 2048
	defaultMaxUploadQueueBytes = 1 << 30 // 1 GiB
	// has_object flips are batched when the inner store implements
	// hasObjectMarker; markWorkerOptions describes each limit.
	// markMutationInterval paces each table's has_object statements: one scoped
	// to a monthly partition takes well under a second on a replicated table
	// with a few hundred parts, three pods at once included.
	markMutationInterval  = 5 * time.Second
	markStatementCap      = chMarkStatementCap
	markStatementMaxBytes = chMarkStatementMaxBytes
	markBufferCap         = 50_000
	markBackoffMin        = 10 * time.Second
	markBackoffMax        = 5 * time.Minute
	markCloseBudget       = 30 * time.Second
	markStatementTimeout  = 30 * time.Second
)

// hasObjectMarker is implemented by inner stores that set has_object on many
// rows at once (ClickHouse, where a per-row update is a full-row re-insert).
type hasObjectMarker interface {
	MarkHasObject(ctx context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error)
}

// The hybrid store finds the batched path with a type assertion, so a
// signature drift would silently fall back to per-row flips.
var _ hasObjectMarker = (*ClickHouseLogStore)(nil)

// hasObjectMark is one pending has_object flip: the object at key is written.
type hasObjectMark struct {
	kind      uploadKind
	logID     string
	timestamp time.Time
	key       string
}

// markWorkerOptions are the limits of the has_object mark worker.
type markWorkerOptions struct {
	interval     time.Duration    // time between passes; each pass sends at most one statement per table
	statementCap int              // most marks in one statement
	maxBytes     int              // most rendered SQL bytes in one statement (chMarkHeaderBytes plus markSQLBytes)
	bufferCap    int              // most marks held, pending plus in flight
	backoffMin   time.Duration    // first pause of a table after a failed statement
	backoffMax   time.Duration    // longest pause of a table
	closeBudget  time.Duration    // longest Close spends on the final pass
	now          func() time.Time // clock of the backoff
	tick         <-chan time.Time // wakes the worker; nil means a ticker at markWakePeriod(interval)
	afterPass    func()           // called after each worker pass and its tick drain; nil in production
}

// defaultMarkWorkerOptions returns the production limits of the mark worker.
func defaultMarkWorkerOptions() markWorkerOptions {
	return markWorkerOptions{
		interval:     markMutationInterval,
		statementCap: markStatementCap,
		maxBytes:     markStatementMaxBytes,
		bufferCap:    markBufferCap,
		backoffMin:   markBackoffMin,
		backoffMax:   markBackoffMax,
		closeBudget:  markCloseBudget,
		now:          time.Now,
	}
}

// markTables are the tables the mark worker flips has_object on, in pass order.
var markTables = [...]string{"logs", "mcp_tool_logs", "agent_logs", "relay_logs"}

// markBuffer holds the has_object flips the mark worker has not finished,
// per table, and each table's backoff.
type markBuffer struct {
	mu      sync.Mutex
	pending [len(markTables)][]hasObjectMark
	held    int                  // pending plus in flight
	heldBy  [len(markTables)]int // held, per table; each table may hold at most half of bufferCap
	closed  bool
	backoff [len(markTables)]time.Duration // current pause after the last failure; 0 after a success
	retryAt [len(markTables)]time.Time     // the table gets no statement before this
	started [len(markTables)]time.Time     // start of the table's last statement
	refused int                            // marks refused at admission since the last pass
}

type uploadKind uint8

const (
	uploadKindLog uploadKind = iota
	uploadKindMCP
	uploadKindAgent
	// uploadKindLogMerge overlays the payload onto the object the row already
	// has (BatchUpdate's reconcile of a late completion) instead of replacing it.
	uploadKindLogMerge
	uploadKindRelay
	// uploadKindRelayMerge overlays the bodies a reconcile carries onto the relay row's object at
	// worker time, after the insert's own upload, so a reconcile that lands before that upload has
	// run never replaces the full request body with the row's preview.
	uploadKindRelayMerge
)

// uploadWork represents an async S3 upload job.
type uploadWork struct {
	logID      string
	timestamp  time.Time
	key        string
	kind       uploadKind
	status     string
	payload    []byte // JSON-encoded payload
	tags       map[string]string
	staleKey   string        // object this upload replaces; deleted once the Put succeeds when it is local
	source     *objectTarget // store holding the row's current object, read by merges and holding staleKey; nil means local
	sourceKey  string        // the current object's key in source, when it differs from key
	routeRow   *Log          // the log's DB row, for object storage routes (see HybridLogStore.routeRow)
	routeBytes int64         // payload columns routeRow keeps in memory; charged to pendingBytes with the payload
	mirrorOnly bool          // only copy the merged object to routes; the primary object is left as is
	fill       bool          // payload of an insert the DB ignored: it only fills in what the stored object lacks
	mirrored   bool          // the copy was handed to the routes, which count it from there on
}

// objectTarget is one configured bucket and how keys in it are built.
type objectTarget struct {
	id                 string
	objects            objectstore.ObjectStore
	prefix             string
	objectExt          string // suffix of new object keys; selects json or parquet encoding
	parquetCompression string // parquet page codec, used when objectExt is parquetObjectExt
	singleFormat       bool   // the backend can only hold json objects, so the other format is never probed or deleted
}

// HybridLogStore wraps an existing LogStore and offloads large payload
// fields to object storage while keeping a lightweight index in the DB.
//
// Method routing:
//   - Delegated directly (40+ methods): all analytics, search, histogram, ranking,
//     distinct, MCP, async job methods
//   - Intercepted: Create, CreateIfNotExists, BatchCreateIfNotExists, FindByID,
//     Update, DeleteLog, DeleteLogs, DeleteLogsBatch, Close
type HybridLogStore struct {
	inner LogStore
	// objectTarget is the local store: every upload goes here.
	objectTarget
	// peers are other nodes' stores, read and deleted from by a row's object_store_id, never written to.
	peers          map[string]*objectTarget
	logger         schemas.Logger
	uploadQueues   []chan *uploadWork // one per worker, sharded by log id so a row's uploads run in enqueue order
	wg             sync.WaitGroup
	closed         atomic.Bool
	droppedUploads atomic.Int64
	pendingBytes   atomic.Int64
	// excludedPayloadFields is the set of payload field names (DB column names) that must NOT be offloaded to object storage and must remain in the DB.
	excludedPayloadFields map[string]struct{}
	// excludedRequestTypes is the set of log object types that are never offloaded; their rows stay complete in the DB.
	excludedRequestTypes map[string]struct{}
	// offloadErrorRawBodies: error_details is DB-resident only through databaseResidentPayloadFields, so its raw bodies are offloaded.
	offloadErrorRawBodies bool
	marker                hasObjectMarker    // nil: each upload worker flips has_object itself, one row at a time
	marks                 markBuffer         // flips waiting for markWorker; unused when marker is nil
	markOpts              markWorkerOptions  // limits of markWorker
	markStop              chan struct{}      // closed by Close to stop markWorker
	markCancel            context.CancelFunc // cancels markWorker's statements when Close runs out of time
	markWG                sync.WaitGroup
	markHeaders           [len(markTables)]int // statement header bound per table; see markHeaderBytes
	markHeadersOnce       sync.Once
	mirror                *objectMirror // copies logs matching an object storage route; nil without routes

	// unconfirmed holds the ids of route-matching logs from batch inserts
	// that failed; see noteUnconfirmedInserts.
	unconfirmedMu sync.Mutex
	unconfirmed   map[string]struct{}
}

type scopedDBLogStore interface {
	ScopedDB(context.Context) *gorm.DB
}

// databaseResidentPayloadFields stay in the database whatever the configured
// exclusions say. error_details backs the error_type, error_code and
// status_code rankings and filters, which query the column directly, so
// offloading it left every error breakdown empty. It is not request content,
// except for the provider raw bodies it can carry, which
// moveErrorRawBodiesToObject sends to object storage. Content-hidden rows
// still offload it with everything else.
//
// guardrail_debug backs the guardrail outcome filter (the Guardrails incidents
// list) the same way. It holds sanitized rule metadata - rule, guardrail,
// phase, reason, policy categories - and never matched request text.
//
// This applies to logs written from this change on. Rows written before it
// hold error_details only in their object, so they stay out of the error
// breakdowns: restoring them means one object read per failed log, with no
// bound on the count, and is not done automatically.
var databaseResidentPayloadFields = []string{"error_details", "guardrail_debug"}

// newHybridLogStore creates a HybridLogStore wrapping the given inner store.
// excludeFields lists payload field DB column names that should be kept in the
// database rather than offloaded to object storage, on top of
// databaseResidentPayloadFields. Pass nil to offload every other payload field. excludeRequestTypes lists log
// object types whose rows are written to the DB unchanged and never uploaded.
func newHybridLogStore(inner LogStore, objects objectstore.ObjectStore, prefix string, logger schemas.Logger, excludeFields []string, excludeRequestTypes []string) *HybridLogStore {
	return newHybridLogStoreWith(inner, objects, prefix, logger, excludeFields, excludeRequestTypes, defaultMarkWorkerOptions())
}

// newHybridLogStoreWithMarkOptions creates a HybridLogStore that offloads every
// payload field, with the given mark worker limits.
func newHybridLogStoreWithMarkOptions(inner LogStore, objects objectstore.ObjectStore, prefix string, logger schemas.Logger, opts markWorkerOptions) *HybridLogStore {
	return newHybridLogStoreWith(inner, objects, prefix, logger, nil, nil, opts)
}

// newHybridLogStoreWith is newHybridLogStore with the mark worker limits given.
func newHybridLogStoreWith(inner LogStore, objects objectstore.ObjectStore, prefix string, logger schemas.Logger, excludeFields []string, excludeRequestTypes []string, opts markWorkerOptions) *HybridLogStore {
	excluded := make(map[string]struct{}, len(excludeFields)+len(databaseResidentPayloadFields))
	for _, f := range databaseResidentPayloadFields {
		excluded[f] = struct{}{}
	}
	offloadErrorRawBodies := true
	for _, f := range excludeFields {
		excluded[f] = struct{}{}
		if f == "error_details" {
			offloadErrorRawBodies = false
		}
	}
	excludedTypes := make(map[string]struct{}, len(excludeRequestTypes))
	for _, t := range excludeRequestTypes {
		if t = strings.TrimSpace(t); t != "" {
			excludedTypes[t] = struct{}{}
		}
	}
	h := &HybridLogStore{
		inner:                 inner,
		objectTarget:          objectTarget{objects: objects, prefix: prefix, objectExt: jsonObjectExt},
		logger:                logger,
		uploadQueues:          make([]chan *uploadWork, defaultUploadWorkers),
		excludedPayloadFields: excluded,
		excludedRequestTypes:  excludedTypes,
		offloadErrorRawBodies: offloadErrorRawBodies,
	}
	// Start upload workers, one per queue shard. Uploads for one log id always
	// land on the same shard (see uploadShard), so an insert's upload and a
	// later reconcile's merge upload for that row cannot race on the object key.
	for i := range h.uploadQueues {
		h.uploadQueues[i] = make(chan *uploadWork, defaultUploadQueueSize/defaultUploadWorkers)
		h.wg.Add(1)
		go h.uploadWorker(h.uploadQueues[i])
	}
	if marker, ok := inner.(hasObjectMarker); ok {
		h.marker = marker
		h.markOpts = opts
		h.markStop = make(chan struct{})
		tick := opts.tick
		var ticker *time.Ticker
		if tick == nil {
			ticker = newMarkTicker(markWakePeriod(opts.interval))
			tick = ticker.C
		}
		ctx, cancel := context.WithCancel(context.Background())
		h.markCancel = cancel
		h.markWG.Add(1)
		go h.markWorker(ctx, tick, ticker)
	}
	return h
}

// uploadWorker processes async S3 upload jobs from one queue shard, in order.
func (h *HybridLogStore) uploadWorker(queue chan *uploadWork) {
	defer h.wg.Done()
	for work := range queue {
		h.processUpload(work)
	}
}

// resolveMergeSource points a queued merge at the store that holds the row's object now, and reports
// whether the merge can run. The update that queued it read the row earlier, and the row can have moved
// since: an earlier merge on this shard may have moved it here from a peer, whose copy then lacks that
// merge's fields, or another region may have moved it to its own bucket, whose newer object is the one
// to read. The row is re-read at worker time, whatever store the merge was queued with, so the decision
// does not depend on when the update ran or how long the merge waited. A merge whose row cannot be read
// is not uploaded: the queued source may be stale, and a stale copy would move the row away from its
// current object. A row now held by a store this node has no config for is not merged for the same reason.
func (h *HybridLogStore) resolveMergeSource(ctx context.Context, work *uploadWork) bool {
	if work.kind != uploadKindLogMerge && work.kind != uploadKindRelayMerge {
		return true
	}
	var store *objectTarget
	var sourceKey string
	var storeID *string
	var err error
	ctx = withLogTimestamp(ctx, work.timestamp) // bounds the ClickHouse lookup to the row's partition
	switch work.kind {
	case uploadKindLogMerge:
		var row *Log
		if row, err = h.inner.FindByID(ctx, work.logID); err == nil {
			storeID = row.ObjectStoreID
			if store = h.rowStore(row.HasObject, row.ObjectStoreID); store != nil {
				sourceKey = store.logKey(row.Timestamp, row.ID)
			}
		}
	case uploadKindRelayMerge:
		var row *RelayLog
		if row, err = h.inner.FindRelayLog(ctx, work.logID); err == nil {
			storeID = row.ObjectStoreID
			if store = h.rowStore(row.HasObject, row.ObjectStoreID); store != nil {
				sourceKey = relayObjectKey(store, row)
				// A merge queued while the row was unmarked carries the payload_reference of that time as its
				// destination, which can be the peer's key or the key of an object an earlier merge has since
				// replaced. The merged object goes where the row points now: its current key for a local owner,
				// a local key for a move, as the update path puts it.
				work.key = sourceKey
				if h.remoteSource(store) != nil {
					work.key = h.relayLogKey(row.Timestamp, row.ID)
				}
			}
		}
	}
	if err != nil {
		// A row deleted while its merge waited in the queue uploads nothing.
		if !errors.Is(err, ErrNotFound) {
			h.logger.Warn("objectstore: failed to read the current store of log %s before its merge: %v; the queued merge is not uploaded", work.logID, err)
			h.dropUpload(work)
		}
		return false
	}
	if store == nil {
		h.logger.Warn("%v; the queued merge is not uploaded", unknownStoreError(storeID, work.logID))
		h.dropUpload(work)
		return false
	}
	if h.remoteSource(store) == nil {
		work.source, work.sourceKey = nil, ""
		return true
	}
	work.source, work.sourceKey = store, sourceKey
	return true
}

// uploadShard picks the queue for a log id. The same id always maps to the
// same shard, which is what orders a row's uploads.
func (h *HybridLogStore) uploadShard(logID string) chan *uploadWork {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(logID))
	return h.uploadQueues[int(hash.Sum32()%uint32(len(h.uploadQueues)))]
}

// queuedUploads reports how many uploads are waiting across all shards.
func (h *HybridLogStore) queuedUploads() int {
	n := 0
	for _, q := range h.uploadQueues {
		n += len(q)
	}
	return n
}

// processUpload uploads a single payload to object storage.
// This is fire-and-forget by design: on Put failure the upload is dropped and
// counted in droppedUploads. The DB row retains has_object=false, so FindByID
// falls back to whatever data the DB holds. Retries are intentionally omitted
// to keep S3 latency from cascading into the write path.
func (h *HybridLogStore) processUpload(work *uploadWork) {
	payloadSize := int64(len(work.payload)) + work.routeBytes
	defer h.pendingBytes.Add(-payloadSize)

	defer func() {
		if r := recover(); r != nil {
			h.logger.Error("objectstore: panic in upload worker (recovered): %v", r)
			h.dropUpload(work)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch work.kind {
	case uploadKindMCP:
		current, err := h.inner.FindMCPToolLog(ctx, work.logID)
		if err != nil {
			h.logger.Warn("objectstore: failed to check MCP tool log %s before upload: %v", work.logID, err)
			h.dropUpload(work)
			return
		}
		if work.status != "" && current.Status != work.status {
			return
		}
	case uploadKindAgent:
		current, err := h.inner.FindAgentLog(ctx, work.logID)
		if err != nil {
			h.logger.Warn("objectstore: failed to check A2A log %s before upload: %v", work.logID, err)
			h.dropUpload(work)
			return
		}
		if work.status != "" && current.Status != work.status {
			return
		}
		// An update moved the row to a newer object while this upload waited, so
		// this payload is no longer the row's and is not written.
		if agentLogSuperseded(current, work.key) {
			return
		}
	case uploadKindRelay:
		// A row deleted while its upload waited in the queue uploads nothing; a merge reads the row in resolveMergeSource.
		if _, err := h.inner.FindRelayLog(ctx, work.logID); err != nil {
			if !errors.Is(err, ErrNotFound) {
				h.logger.Warn("objectstore: failed to check relay log %s before upload: %v", work.logID, err)
				h.dropUpload(work)
			}
			return
		}
	}

	if !h.resolveMergeSource(ctx, work) {
		return
	}
	realtimeCorrection := work.kind == uploadKindLogMerge && gjson.GetBytes(work.payload, realtimeInputCorrectionField).Exists()
	if work.kind == uploadKindLogMerge {
		merged, ok := h.mergeIntoStoredObject(ctx, work)
		if !ok {
			return
		}
		work.payload = merged
	}
	if work.kind == uploadKindRelayMerge {
		merged, ok := h.mergeIntoStoredRelayObject(ctx, work)
		if !ok {
			return
		}
		work.payload = merged
	}
	if work.mirrorOnly {
		h.mirrorUpload(work)
		return
	}
	if work.fill && !h.fillStoredObject(ctx, work) {
		return
	}

	if err := h.putPayload(ctx, work.key, work.payload, work.tags); err != nil {
		h.logger.Warn("objectstore: failed to upload log %s: %v", work.logID, err)
		h.dropUpload(work)
		return
	}
	if realtimeCorrection {
		var corrected Log
		if err := MergePayloadFromJSON(&corrected, work.payload); err == nil && corrected.InputHistory != "" {
			_ = corrected.DeserializeFields()
			summary := corrected.BuildContentSummary()
			if err := h.inner.Update(withLogTimestamp(ctx, work.timestamp), work.logID, map[string]any{"content_summary": summary}); err != nil {
				h.logger.Warn("objectstore: failed to refresh realtime input summary for log %s: %v", work.logID, err)
			} else if work.routeRow != nil {
				// The route copy below carries the summary the row now holds.
				work.routeRow.ContentSummary = summary
			}
		}
	}
	// The new object carries everything the other-format copy held, so drop
	// that copy: a later switch back must not find it first and serve or merge
	// stale content.
	// A copy in another store is left to that bucket's lifecycle rule: another region can move the row back and
	// rewrite the same key at any time, and no read here can rule that out before a delete lands. A move still
	// drops the local other-format copy, which an earlier move away and a format switch can have left behind.
	replaced := work.staleKey
	if work.source != nil {
		replaced = h.alternateKey(work.key)
	}
	if replaced != "" {
		if err := h.objects.Delete(ctx, replaced); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			h.logger.Warn("objectstore: failed to delete replaced object %s for log %s: %v", replaced, work.logID, err)
		}
	}
	h.mirrorUpload(work)

	// Mark the DB row as having an object. A batching store takes the flip off
	// this worker without waiting: when the mark buffer is full the flip is
	// dropped and counted, so a worker never holds its payload for the marker.
	// A row moving here from another store flips here too: a relay row's payload_reference changes with the flip,
	// which the batched marker does not write.
	relayMove := work.kind == uploadKindRelayMerge && work.source != nil
	if h.marker != nil && work.source == nil {
		h.enqueueMark(hasObjectMark{kind: work.kind, logID: work.logID, timestamp: work.timestamp, key: work.key})
		return
	}
	// Otherwise flip it here, with a fresh context so that a slow Put doesn't
	// starve the DB update of its deadline. Retry up to 3 times with
	// exponential backoff to avoid orphaning the uploaded object.
	for attempt := 0; attempt < 3; attempt++ {
		dbCtx, dbCancel := context.WithTimeout(withLogTimestamp(context.Background(), work.timestamp), 10*time.Second)
		var err error
		switch work.kind {
		case uploadKindMCP:
			err = h.inner.UpdateMCPToolLog(dbCtx, work.logID, h.localStoreFlip(map[string]any{"has_object": true}))
		case uploadKindAgent:
			// Same check as before the Put: an update that moved the row to a
			// newer object since then must not have its flag set by this one.
			var current *AgentLog
			if current, err = h.inner.FindAgentLog(dbCtx, work.logID); err == nil {
				if agentLogSuperseded(current, work.key) {
					dbCancel()
					h.deleteObject(work.key, work.logID)
					return
				}
				err = h.inner.UpdateAgentLog(dbCtx, work.logID, h.localStoreFlip(map[string]any{"has_object": true}))
			}
		case uploadKindRelay, uploadKindRelayMerge:
			flip := h.localStoreFlip(map[string]any{"has_object": true})
			if relayMove {
				flip["payload_reference"] = work.key
			}
			err = h.inner.UpdateRelayLog(dbCtx, work.logID, flip)
		default:
			err = h.inner.Update(dbCtx, work.logID, h.localStoreFlip(map[string]any{"has_object": true}))
		}
		dbCancel()
		if err == nil {
			return
		}
		if (work.kind == uploadKindRelay || work.kind == uploadKindRelayMerge) && errors.Is(err, ErrNotFound) {
			// The row was deleted while its body was uploading, and DeleteRelayLogs found no
			// object to remove yet, so remove it here instead of leaving it orphaned.
			if delErr := h.objects.Delete(ctx, work.key); delErr != nil {
				h.logger.Warn("objectstore: failed to delete object %s of deleted relay log %s: %v", work.key, work.logID, delErr)
			}
			return
		}
		h.logger.Warn("objectstore: failed to set has_object for log %s (attempt %d/3): %v", work.logID, attempt+1, err)
		if attempt < 2 {
			time.Sleep(time.Duration(1<<attempt) * time.Second) // 1s, 2s backoff
		}
	}
	h.logger.Error("objectstore: failed to set has_object for log %s after 3 attempts; payload orphaned in object store", work.logID)
	h.dropUpload(work)
}

// defaultLogTimestamp sets a zero timestamp to the current time in UTC, as the
// database hooks do for the copies they insert, before the hybrid copies an
// entry, builds its object key and queues its upload. The key and the
// has_object mark then carry the timestamp the row is stored with; a mark with
// a zero timestamp matches nothing. A supplied timestamp is left unchanged.
func defaultLogTimestamp(ts *time.Time) {
	if ts.IsZero() {
		*ts = time.Now().UTC()
	}
}

// markTable is the table whose has_object column an upload of kind sets.
func markTable(kind uploadKind) string {
	return markTables[markTableIndex(kind)]
}

// markTableIndex is the index in markTables of the table an upload of kind flips.
func markTableIndex(kind uploadKind) int {
	switch kind {
	case uploadKindMCP:
		return 1
	case uploadKindAgent:
		return 2
	case uploadKindRelay, uploadKindRelayMerge:
		return 3
	default:
		return 0
	}
}

// markHeaderBytes returns chMarkHeaderBytes for table i and this store's id,
// computed for every table on first use (the id is set once, before any upload)
// and cached.
func (h *HybridLogStore) markHeaderBytes(i int) int {
	h.markHeadersOnce.Do(func() {
		for j, table := range markTables {
			h.markHeaders[j] = chMarkHeaderBytes(table, h.id)
		}
	})
	return h.markHeaders[i]
}

// markSQLBytes is the upper bound the store counts for one mark's tuple in a
// has_object statement (chMarkTupleBytes): its id, its key where the statement
// matches on it (agent_logs), escaped, and the fixed rest of its tuple.
// O(len(id)+len(key)).
func markSQLBytes(m hasObjectMark) int {
	return chMarkTupleBytes(m.logID, m.key, m.kind == uploadKindAgent)
}

// enqueueMark hands a flip to the mark worker without blocking. It reports
// false, and counts the flip as a dropped upload, when the buffer already holds
// opts.bufferCap flips (in flight included), its table already holds half of
// them (so a table in backoff cannot starve the others), Close has stopped
// admission, or the flip alone would render a statement longer than
// opts.maxBytes. The object stays written with the row's flag false. A full or
// closed buffer refuses at once; otherwise admission costs O(len(id)+len(key))
// to bound the flip's SQL plus an amortized O(1) append.
func (h *HybridLogStore) enqueueMark(m hasObjectMark) bool {
	b, i := &h.marks, markTableIndex(m.kind)
	b.mu.Lock()
	ok := !b.closed && b.held < h.markOpts.bufferCap && b.heldBy[i] < max(h.markOpts.bufferCap/2, 1) &&
		h.markHeaderBytes(i)+markSQLBytes(m) <= h.markOpts.maxBytes
	if ok {
		b.pending[i] = append(b.pending[i], m)
		b.held, b.heldBy[i] = b.held+1, b.heldBy[i]+1
	} else {
		b.refused++
	}
	b.mu.Unlock()
	if !ok {
		h.dropMarks(1)
	}
	return ok
}

// pendingMarks returns the flips held by the mark worker, pending plus in flight.
func (h *HybridLogStore) pendingMarks() int {
	h.marks.mu.Lock()
	defer h.marks.mu.Unlock()
	return h.marks.held
}

// dropMarks counts n flips that were not applied as dropped uploads. The
// objects and their route copies are written; only the rows' has_object flag
// is lost.
func (h *HybridLogStore) dropMarks(n int) {
	h.droppedUploads.Add(int64(n))
}

// newMarkTicker builds the mark worker's ticker; a test replaces it to see the
// period asked for.
var newMarkTicker = time.NewTicker

// markWakePeriod is how often the mark worker wakes: a tenth of the interval,
// between 100ms and 1s. The worker wakes more often than the interval so a
// table starts again close to one interval after its own last start; the
// per-table check in takeMarkBatch does the pacing.
func markWakePeriod(interval time.Duration) time.Duration {
	return min(max(interval/10, 100*time.Millisecond), time.Second)
}

// markWorker runs one markPass per tick until Close stops it. A tick that
// arrives while a pass runs is discarded. A table never starts twice within an
// interval, whatever the ticks: takeMarkBatch refuses it.
func (h *HybridLogStore) markWorker(ctx context.Context, tick <-chan time.Time, ticker *time.Ticker) {
	defer h.markWG.Done()
	if ticker != nil {
		defer ticker.Stop()
	}
	for {
		select {
		case <-h.markStop:
			return
		case <-tick:
		}
		h.markPass(ctx)
		select {
		case <-tick:
		default:
		}
		if h.markOpts.afterPass != nil {
			h.markOpts.afterPass()
		}
	}
}

// markPass sends at most one statement per table that has pending flips, is
// not backing off, and started no statement in the last opts.interval, one
// table after another. The cadence is measured from each table's own last
// start, so a slow statement on one table cannot let the next table start
// twice within an interval; a statement that took longer than the interval
// paces the table's next one from its end instead (sendMarks). A statement takes the oldest flips, up to
// opts.statementCap of them and opts.maxBytes of estimated SQL (at least one);
// the rest wait for a later pass. It stops early once ctx is done.
// O(flips sent).
func (h *HybridLogStore) markPass(ctx context.Context) {
	h.runMarkPass(ctx, false)
}

// runMarkPass is markPass. The final pass at Close sets final, which ignores
// the cadence (backoff still applies): it is the last chance to send the
// flips left. Each pass first logs, once, how many marks admission refused
// since the previous pass.
func (h *HybridLogStore) runMarkPass(ctx context.Context, final bool) {
	h.marks.mu.Lock()
	refused := h.marks.refused
	h.marks.refused = 0
	h.marks.mu.Unlock()
	if refused > 0 {
		h.logger.Warn("objectstore: %d marks were dropped since the last pass (the has_object buffer was full, or a mark was too large for one statement); their rows keep has_object false", refused)
	}
	for i := range markTables {
		if ctx.Err() != nil {
			return
		}
		if batch := h.takeMarkBatch(i, final); len(batch) > 0 {
			h.sendMarks(ctx, i, batch)
		}
	}
}

// takeMarkBatch removes the next statement's flips for table i from the
// buffer and records the statement's start, or returns nil when the table has
// none, is backing off, or (unless final) started a statement less than
// opts.interval ago. The flips stay counted in held until sendMarks releases
// them.
func (h *HybridLogStore) takeMarkBatch(i int, final bool) []hasObjectMark {
	b := &h.marks
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := b.pending[i]
	now := h.markOpts.now()
	if len(pending) == 0 || now.Before(b.retryAt[i]) || (!final && now.Before(b.started[i].Add(h.markOpts.interval))) {
		return nil
	}
	b.started[i] = now
	n, size := 0, h.markHeaderBytes(i)
	for n < len(pending) && n < h.markOpts.statementCap {
		next := markSQLBytes(pending[n])
		if n > 0 && size+next > h.markOpts.maxBytes {
			break
		}
		size += next
		n++
	}
	batch := append([]hasObjectMark(nil), pending[:n]...)
	clear(pending[:n])
	if n == len(pending) {
		b.pending[i] = nil
	} else {
		b.pending[i] = pending[n:]
	}
	return batch
}

// sendMarks sends one has_object statement for table i, once. A failed
// statement is logged once and its flips are counted as dropped, never
// retried, and the table backs off: no statement for opts.backoffMin, doubling
// after each further failure up to opts.backoffMax, reset by a success. Other
// tables are not delayed. A statement abandoned at its timeout may have been
// submitted, so its outcome is unknown: the server may still apply it, and the
// count can overstate the loss. The backoff bounds the rate at which mutations are
// submitted, not how many the server has still to finish. A flip the store reports as missing or superseded
// leaves its object in place: a lagging replica can report a row that exists
// as missing, and an orphaned object is left to the bucket's lifecycle rule.
// A statement that returns more than opts.interval after it started moves the
// table's last start to its return, so the next one starts one interval after
// the slow one finished.
func (h *HybridLogStore) sendMarks(ctx context.Context, i int, batch []hasObjectMark) {
	rows := make([]HasObjectMark, len(batch))
	for j, m := range batch {
		rows[j] = HasObjectMark{ID: m.logID, Timestamp: m.timestamp, Key: m.key, StoreID: h.id}
	}
	stmtCtx, cancel := context.WithTimeout(ctx, markStatementTimeout)
	result, err := h.marker.MarkHasObject(stmtCtx, markTables[i], rows)
	cancel()
	b := &h.marks
	b.mu.Lock()
	b.held, b.heldBy[i] = b.held-len(batch), b.heldBy[i]-len(batch)
	if now := h.markOpts.now(); now.Sub(b.started[i]) > h.markOpts.interval {
		b.started[i] = now // a statement slower than the interval paces the next one from its end
	}
	if err != nil {
		b.backoff[i] = min(max(2*b.backoff[i], h.markOpts.backoffMin), h.markOpts.backoffMax)
		b.retryAt[i] = h.markOpts.now().Add(b.backoff[i])
	} else {
		b.backoff[i], b.retryAt[i] = 0, time.Time{}
	}
	b.mu.Unlock()
	if err == nil && result.Skipped > 0 {
		h.dropMarks(result.Skipped)
	}
	if err != nil {
		switch {
		case isClickHouseAccessDenied(err):
			// The store logged this refusal as an error with what to grant.
		case errors.Is(err, context.DeadlineExceeded):
			h.logger.Warn("objectstore: has_object statement for %d %s rows timed out; it may have been submitted and its outcome is unknown, not retried", len(batch), markTables[i])
		default:
			h.logger.Warn("objectstore: failed to set has_object for %d %s rows, not retried: %v", len(batch), markTables[i], err)
		}
		h.dropMarks(len(batch))
	}
}

// closeMarks stops the mark worker once the upload workers have exited: it
// stops admission, waits for a running pass, then makes one final pass under
// one budget, the earlier of ctx's deadline and opts.closeBudget. A pass still
// running when the budget ends has its statement cancelled. Tables backing off
// are skipped, and every flip left is counted as dropped and released.
func (h *HybridLogStore) closeMarks(ctx context.Context) {
	h.marks.mu.Lock()
	h.marks.closed = true
	h.marks.mu.Unlock()
	budget, cancel := context.WithTimeout(ctx, h.markOpts.closeBudget)
	defer cancel()
	close(h.markStop)
	done := make(chan struct{})
	go func() {
		h.markWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-budget.Done():
		h.markCancel()
		<-done
	}
	h.markCancel()
	h.runMarkPass(budget, true)
	b := &h.marks
	b.mu.Lock()
	left := 0
	for i := range b.pending {
		left += len(b.pending[i])
		b.pending[i], b.heldBy[i] = nil, 0
	}
	b.held -= left
	b.mu.Unlock()
	if left > 0 {
		h.logger.Error("objectstore: shutdown left %d has_object flips unapplied; their objects stay without the flag", left)
		h.dropMarks(left)
	}
}

// deleteObject removes a local object no row references any more, in both
// formats. logID only labels the warning.
func (h *HybridLogStore) deleteObject(key, logID string) {
	h.objectTarget.deleteObject(h.logger, key, logID)
}

// deleteObject removes an object in this store, in both formats.
func (t *objectTarget) deleteObject(logger schemas.Logger, key, logID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := t.objects.DeleteBatch(ctx, t.withAlternateKeys(key)); err != nil {
		logger.Warn("objectstore: failed to delete unreferenced object %s (log %q): %v", key, logID, err)
	}
}

// storeFor returns the store a row's object_store_id names: the local one for nil, "" or the local id, a peer
// for a peer id, and nil for an id this node has no config for.
func (h *HybridLogStore) storeFor(id *string) *objectTarget {
	if id == nil || *id == "" || *id == h.id {
		return &h.objectTarget
	}
	return h.peers[*id]
}

// rowStore is the store a row's object is in. A row without has_object can only have an object pending or
// orphaned in the local store, so its object_store_id is not consulted.
func (h *HybridLogStore) rowStore(hasObject bool, id *string) *objectTarget {
	if !hasObject {
		return &h.objectTarget
	}
	return h.storeFor(id)
}

// sourceKeyOf is the key of work's current object in its source store.
func sourceKeyOf(work *uploadWork) string {
	if work.sourceKey != "" {
		return work.sourceKey
	}
	return work.key
}

// sourceOf is the store holding work's current object.
func (h *HybridLogStore) sourceOf(work *uploadWork) *objectTarget {
	if work.source != nil {
		return work.source
	}
	return &h.objectTarget
}

// remoteSource returns t when it is a peer store, so an upload that moves a row's object to the local store
// reads from it and deletes its copy there. It returns nil for the local store.
func (h *HybridLogStore) remoteSource(t *objectTarget) *objectTarget {
	if t == nil || t == &h.objectTarget {
		return nil
	}
	return t
}

// localStoreFlip is the column update recording that a row's object is in the local store.
func (h *HybridLogStore) localStoreFlip(updates map[string]any) map[string]any {
	if h.id != "" {
		updates["object_store_id"] = h.id
	}
	return updates
}

// unknownStoreError reports a row whose object_store_id has no store configured on this node.
func unknownStoreError(id *string, logID string) error {
	return fmt.Errorf("objectstore: log %s is stored in object store %q, which is not configured on this node (add it to object_storage_peers)", logID, *id)
}

// objectKeysByStore collects object keys to delete, grouped by the store holding them.
type objectKeysByStore map[*objectTarget][]string

// add queues key, and its other-format key, in the store id names. An unknown store is skipped with a warning.
func (h *HybridLogStore) addKeys(keys objectKeysByStore, id *string, logID string, key func(*objectTarget) string) {
	t := h.storeFor(id)
	if t == nil {
		h.logger.Warn("%v; its object is left in place", unknownStoreError(id, logID))
		return
	}
	keys[t] = append(keys[t], t.withAlternateKeys(key(t))...)
}

// deleteKeys batch-deletes the collected keys, one call per store.
func (h *HybridLogStore) deleteKeys(ctx context.Context, keys objectKeysByStore, what string) {
	for t, batch := range keys {
		if len(batch) == 0 {
			continue
		}
		if err := t.objects.DeleteBatch(ctx, batch); err != nil {
			h.logger.Warn("objectstore: failed to batch delete %d %s objects: %v", len(batch), what, err)
		}
	}
}

// agentLogSuperseded reports whether row now references an object other than
// key. Rows written before payload_reference existed reference nothing.
func agentLogSuperseded(row *AgentLog, key string) bool {
	return row != nil && row.PayloadReference != nil && *row.PayloadReference != "" && key != "" && *row.PayloadReference != key
}

// routeMatchedFields are the payload fields route matching reads. They are
// DB-resident, so the row holds their current value; only a content-hidden
// row lacks them, and then they are read from the uploaded object instead.
var routeMatchedFields = []string{"guardrail_debug", "error_details"}

// jsonField and mapField read one payload field for routeCandidate, from an
// encoded payload and from one not yet encoded.
func jsonField(payload []byte) func(string) string {
	return func(field string) string { return gjson.GetBytes(payload, field).String() }
}

func mapField(payload map[string]string) func(string) string {
	return func(field string) string { return payload[field] }
}

// routeCandidate returns the log routes are matched against: the row, with
// the guardrail and error metadata the payload holds where the row lacks them
// (see routeMatchedFields). payloadField may be nil when there is no payload.
func (h *HybridLogStore) routeCandidate(row *Log, payloadField func(string) string) Log {
	candidate := *row
	if payloadField == nil {
		return candidate
	}
	rowErrorDetails := candidate.ErrorDetails
	for _, field := range routeMatchedFields {
		value := payloadField(field)
		if value == "" {
			continue
		}
		switch field {
		case "guardrail_debug":
			if candidate.GuardrailDebug == "" && candidate.GuardrailDebugParsed == nil {
				candidate.GuardrailDebug = value
			}
		case "error_details":
			if candidate.ErrorDetails == "" && candidate.ErrorDetailsParsed == nil {
				candidate.ErrorDetails = value
			} else if h.offloadErrorRawBodies && rowErrorDetails != "" && withoutErrorRawBodies(value) == withoutErrorRawBodies(rowErrorDetails) {
				candidate.ErrorDetails, candidate.ErrorDetailsParsed = value, nil
			}
		}
	}
	return candidate
}

// dropUpload counts an upload that is discarded or fails, and with it the
// copy it carried for the routes, unless that copy was already handed over.
func (h *HybridLogStore) dropUpload(work *uploadWork) {
	if work.mirrored {
		h.dropLogUpload(nil, nil)
		return
	}
	h.dropLogUpload(work.routeRow, jsonField(work.payload))
}

// dropLogUpload counts a dropped upload and the route copy lost with it. Every
// place that gives up on an upload counts it here, so a route's dropped count
// covers the copies that never reached its queue. row is nil when no copy
// rode on the upload.
func (h *HybridLogStore) dropLogUpload(row *Log, payloadField func(string) string) {
	h.droppedUploads.Add(1)
	h.dropRouteCopy(row, payloadField)
}

// dropRouteCopy counts a copy of row that will not be made against each route
// it matches, matched the way mirrorUpload matches.
func (h *HybridLogStore) dropRouteCopy(row *Log, payloadField func(string) string) {
	if h.mirror == nil || row == nil {
		return
	}
	candidate := h.routeCandidate(row, payloadField)
	for _, route := range h.mirror.matching(&candidate) {
		route.dropped.Add(1)
	}
}

// mirrorUpload hands a successfully uploaded LLM log to the object storage
// routes it matches. The uploaded object holds the offloaded fields and the
// DB row the rest, so the copy is the two combined: every field the log has,
// whatever the exclusion lists keep in the DB. A merge upload carries the
// whole merged object, so a log that only matches after its completion
// arrives still gets a complete copy, which replaces any earlier one.
//
// The row's guardrail_debug and error_details win over the object's: a merged
// object can still hold an error an update has since replaced in the DB. The
// object's error_details is kept only when it is the row's error with the raw
// bodies the row was stripped of. A store that keeps error_details whole in
// the row strips nothing, so there the row's error is always the copy's.
func (h *HybridLogStore) mirrorUpload(work *uploadWork) {
	if h.mirror == nil || work.routeRow == nil {
		return
	}
	// From here the copy is the routes' to write or to count as dropped.
	work.mirrored = true
	candidate := h.routeCandidate(work.routeRow, jsonField(work.payload))
	routes := h.mirror.matching(&candidate)
	if len(routes) == 0 {
		return
	}
	var object map[string]string
	if err := sonic.Unmarshal(work.payload, &object); err != nil {
		h.logger.Warn("objectstore mirror: failed to decode payload for log %s: %v", work.logID, err)
		for _, route := range routes {
			route.dropped.Add(1)
		}
		return
	}
	full := ExtractPayload(&candidate)
	matched := make(map[string]string, len(routeMatchedFields))
	for _, field := range routeMatchedFields {
		matched[field] = full[field]
	}
	// The object restores offloaded content. Fields the row also holds (status,
	// provider, model, keys) stay the row's: the object only has them as of its
	// last Put, and an update that offloads nothing new does not rewrite it.
	for k, v := range object {
		if v == "" {
			continue
		}
		// A field excluded from offload lives in the row: an object written
		// before the exclusion can still hold an older value.
		if _, excluded := h.excludedPayloadFields[k]; excluded && full[k] != "" {
			continue
		}
		if _, content := payloadFieldSet[k]; content || full[k] == "" {
			full[k] = v
		}
	}
	for field, v := range matched {
		if v != "" {
			full[field] = v
		}
	}
	delete(full, realtimeInputCorrectionField)
	h.mirror.enqueue(routes, &candidate, full)
}

// mirrorDBRow hands a row whose DB write is the complete log, because its
// request type is excluded from offload or nothing in it was offloadable, to
// the routes it matches. The row alone is the copy.
func (h *HybridLogStore) mirrorDBRow(row *Log) {
	routes := h.mirror.matching(row)
	if len(routes) == 0 {
		return
	}
	full := *row
	if err := full.SerializeFields(); err != nil {
		h.logger.Warn("objectstore mirror: failed to serialize log %s: %v", row.ID, err)
		for _, route := range routes {
			route.dropped.Add(1)
		}
		return
	}
	h.mirror.enqueue(routes, &full, ExtractPayload(&full))
}

// existingRouteMatches finds which of the entries that match a route already
// have a row. An IfNotExists insert ignores those entries, and an ignored
// insert supplies no content: it is not copied, since the stale incoming log
// would replace the copy of the saved one, and its payload only fills in a
// stored object (see enqueueFillUpload). The result holds one key per such
// entry. It queries the DB only when routes are configured and some entry
// matches one. A row inserted between this check and the insert is still
// copied.
//
// One kind of existing row is copied all the same: a row saved by an insert
// that then failed (see noteUnconfirmedInserts). That insert copied nothing,
// so its retry is the row's first copy. The copy is built from the saved row,
// which is the value under the entry's key; other keys hold nil.
//
// A nil result means nothing is known: no route matched, or the lookup
// failed. Every entry is then copied, as before the check.
func (h *HybridLogStore) existingRouteMatches(ctx context.Context, entries []*Log) map[string]*Log {
	if h.mirror == nil {
		return nil
	}
	var ids []string
	for _, entry := range entries {
		if entry != nil && len(h.mirror.matching(entry)) > 0 {
			ids = append(ids, entry.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// FindAll returns at most defaultMaxQueryLimit rows, so look up that many
	// ids at a time.
	existing := make(map[string]*Log)
	for start := 0; start < len(ids); start += defaultMaxQueryLimit {
		rows, err := h.inner.FindAll(ctx, map[string]any{"id": ids[start:min(start+defaultMaxQueryLimit, len(ids))]}, "id")
		if err != nil {
			h.logger.Warn("objectstore mirror: failed to check for existing logs before insert: %v", err)
			return nil
		}
		for _, row := range rows {
			existing[row.ID] = nil
		}
	}
	// Each id is looked up here once per insert attempt, which settles it:
	// whether this attempt saves the row or finds it saved, it is copied now.
	var recovered []string
	h.unconfirmedMu.Lock()
	for _, id := range ids {
		if _, unconfirmed := h.unconfirmed[id]; !unconfirmed {
			continue
		}
		if _, saved := existing[id]; saved {
			recovered = append(recovered, id)
		} else {
			delete(h.unconfirmed, id)
		}
	}
	h.unconfirmedMu.Unlock()
	for _, id := range recovered {
		row, err := h.inner.FindByID(ctx, id)
		if err != nil {
			// The id stays unconfirmed for a later attempt.
			h.logger.Warn("objectstore mirror: failed to read log %s, saved by an insert that failed, for its copy: %v", id, err)
			continue
		}
		existing[id] = row
		h.unconfirmedMu.Lock()
		delete(h.unconfirmed, id)
		h.unconfirmedMu.Unlock()
	}
	return existing
}

// maxUnconfirmedInserts bounds the ids remembered from failed batch inserts.
// Past it the set is dropped: retries of those ids are then treated as
// ordinary ignored inserts, as before the set existed.
const maxUnconfirmedInserts = 100_000

// noteUnconfirmedInserts records the route-matching entries of an insert
// that failed, except those that had a row before it. A store that inserts a
// batch in chunks can have saved some of them before the failure. No copy was
// queued for them, and their retry will find the row already there;
// existingRouteMatches lets that retry be copied. A retry that fails records
// its entry again, so the next retry still is. existing is that insert's
// lookup: when it is nil, which entries had a row is not known, and none is
// recorded.
func (h *HybridLogStore) noteUnconfirmedInserts(entries []*Log, existing map[string]*Log) {
	if h.mirror == nil || existing == nil {
		return
	}
	h.unconfirmedMu.Lock()
	defer h.unconfirmedMu.Unlock()
	for _, entry := range entries {
		// A row under the key is one an earlier failed insert saved: still unconfirmed.
		if saved, existed := existing[entry.ID]; (existed && saved == nil) || len(h.mirror.matching(entry)) == 0 {
			continue
		}
		if len(h.unconfirmed) >= maxUnconfirmedInserts {
			h.unconfirmed = nil
		}
		if h.unconfirmed == nil {
			h.unconfirmed = make(map[string]struct{})
		}
		h.unconfirmed[entry.ID] = struct{}{}
	}
}

// isPayloadEmpty returns true when the payload carries no offloadable content.
// Only the large TEXT payload fields count: metadata like provider, model,
// status and timestamp is populated on every entry (see ExtractPayload), so
// checking the whole map would never report empty and would defeat the skip
// for initial "processing" rows that have no input/output data yet. Skipping
// uploads for empty payloads avoids wasted S3 PUTs.
func isPayloadEmpty(payload map[string]string) bool {
	for _, f := range payloadFields {
		if payload[f] != "" {
			return false
		}
	}
	return true
}

// mergeIntoStoredObject prepares a merge upload: the row's object is read and
// the work's non-empty payload fields are laid over it, so the result carries
// everything the object held plus the late fields. It runs on the row's upload
// shard, after any earlier upload for the same id, which is what lets a
// reconcile queued before the insert's upload finished still see the full
// input. The object store is always consulted, never the row's has_object flag:
// a Put can succeed while every has_object update fails, leaving an object the
// flag does not admit to. A definite not-found means there is nothing to
// preserve and the payload is uploaded as is; any other read or decode failure
// drops the upload and counts it, because a payload rebuilt without the stored
// content must never replace an object that may exist (for a hidden row that
// object is the only copy of the input).
func (h *HybridLogStore) mergeIntoStoredObject(ctx context.Context, work *uploadWork) ([]byte, bool) {
	existing, foundKey, err := h.sourceOf(work).getPayload(ctx, sourceKeyOf(work))
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			if work.source != nil {
				// The row names a peer that does not hold its object (a wrong prefix, a copy expired early). Merging
				// the late fields alone would move the row here with its input gone for good; the row keeps naming
				// the peer so a corrected peer config restores the read.
				h.logger.Warn("objectstore: log %s names store %q but its object %s is not there; the queued merge is not uploaded", work.logID, work.source.id, sourceKeyOf(work))
				h.dropUpload(work)
				return nil, false
			}
			if gjson.GetBytes(work.payload, realtimeInputCorrectionField).Exists() {
				h.logger.Warn("objectstore: cannot correct realtime input for missing object %s", work.logID)
				h.dropUpload(work)
				return nil, false
			}
			return work.payload, true
		}
		h.logger.Warn("objectstore: failed to fetch payload for log %s before merge upload, leaving the stored object untouched: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	var base, overlay map[string]string
	if err := sonic.Unmarshal(existing, &base); err != nil {
		h.logger.Warn("objectstore: failed to decode payload for log %s before merge upload, leaving the stored object untouched: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	if err := sonic.Unmarshal(work.payload, &overlay); err != nil {
		h.logger.Warn("objectstore: failed to decode merge payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	if base == nil {
		base = make(map[string]string, len(overlay))
	}
	if foundKey != work.key || work.source != nil {
		// The stored copy is in the other format or another store; the merged object replaces it.
		work.staleKey = foundKey
	}
	if err := mergeRealtimeInputCorrection(base, overlay); err != nil {
		h.logger.Warn("objectstore: cannot merge realtime input correction for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	for k, v := range overlay {
		if v != "" {
			base[k] = v
		}
	}
	merged, err := sonic.Marshal(base)
	if err != nil {
		h.logger.Warn("objectstore: failed to encode merged payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	return merged, true
}

// mergeIntoStoredRelayObject lays a relay reconcile's bodies over the row's stored object, read
// at worker time so it runs after the insert's upload on the same shard. A missing object means
// the row never offloaded a body; the reconcile's bodies then form the whole object. Any other
// read or decode failure drops the upload, since a document rebuilt without the stored request
// body must never replace an object that may exist.
func (h *HybridLogStore) mergeIntoStoredRelayObject(ctx context.Context, work *uploadWork) ([]byte, bool) {
	var overlay relayMergePayloadV1
	if err := sonic.Unmarshal(work.payload, &overlay); err != nil {
		h.logger.Warn("objectstore: failed to decode relay merge payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	base := &RelayLog{}
	existing, foundKey, err := h.sourceOf(work).getPayload(ctx, sourceKeyOf(work))
	switch {
	case err == nil:
		if err := MergeRelayLogPayloadFromJSON(base, existing); err != nil {
			h.logger.Warn("objectstore: failed to decode relay log %s before merge upload, leaving the stored object untouched: %v", work.logID, err)
			h.dropUpload(work)
			return nil, false
		}
		if foundKey != work.key || work.source != nil {
			work.staleKey = foundKey
		}
	case errors.Is(err, objectstore.ErrNotFound):
		if work.source != nil {
			// Same as the chat merge: a peer that lacks the object must not be replaced by the late bodies alone.
			h.logger.Warn("objectstore: relay log %s names store %q but its object %s is not there; the queued merge is not uploaded", work.logID, work.source.id, sourceKeyOf(work))
			h.dropUpload(work)
			return nil, false
		}
	default:
		h.logger.Warn("objectstore: failed to fetch relay log %s before merge upload, leaving the stored object untouched: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	if overlay.SetRequestBody {
		base.RequestBody = overlay.RequestBody
	}
	if overlay.SetResponseBody {
		base.ResponseBody = overlay.ResponseBody
	}
	if overlay.Path != nil {
		base.RetainedPath = overlay.Path
	}
	if overlay.ErrorDetails != nil {
		base.RetainedErrorDetails = overlay.ErrorDetails
	}
	merged, err := MarshalRelayLogPayload(base)
	if err != nil {
		h.logger.Warn("objectstore: failed to encode merged relay payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return nil, false
	}
	return merged, true
}

// setObjectFormat selects how new payload objects are encoded. "parquet"
// writes single-row parquet files under .parquet keys with the given page
// codec; anything else keeps JSON under .json.gz keys. Objects already in the
// bucket stay readable either way (see getPayload).
func (h *objectTarget) setObjectFormat(format, compression string) {
	if format == objectstore.FormatParquet {
		h.objectExt = parquetObjectExt
		h.parquetCompression = compression
		return
	}
	h.objectExt = jsonObjectExt
	h.parquetCompression = ""
}

func (h *objectTarget) logKey(timestamp time.Time, logID string) string {
	return objectKey(h.prefix, "logs", timestamp, logID, h.objectExt)
}

func (h *objectTarget) mcpToolKey(timestamp time.Time, logID string) string {
	return objectKey(h.prefix, "mcp-logs", timestamp, logID, h.objectExt)
}

func (h *objectTarget) agentLogKey(timestamp time.Time, logID string) string {
	return objectKey(h.prefix, "agent-logs", timestamp, logID, h.objectExt)
}

// agentLogRevisionKey is a fresh object key for an updated A2A payload, in the
// same hour directory as agentLogKey. The row's payload_reference names it, so
// an object at this key only ever holds the one version written there.
func (h *objectTarget) agentLogRevisionKey(timestamp time.Time, logID string) string {
	return objectKey(h.prefix, "agent-logs", timestamp, logID+".r"+strconv.FormatInt(time.Now().UnixNano(), 36), h.objectExt)
}

func (h *objectTarget) relayLogKey(timestamp time.Time, logID string) string {
	return objectKey(h.prefix, "relay-logs", timestamp, logID, h.objectExt)
}

// alternateKey returns the same object path in the other format (.parquet
// for a .json.gz key and the reverse), or "" when the store only ever holds
// JSON. A row's object stays under the key it was written with when
// object_storage.format changes, so reads, merges and deletes also look there.
func (h *objectTarget) alternateKey(key string) string {
	if h.singleFormat {
		return ""
	}
	if base, ok := strings.CutSuffix(key, parquetObjectExt); ok {
		return base + jsonObjectExt
	}
	if base, ok := strings.CutSuffix(key, jsonObjectExt); ok {
		return base + parquetObjectExt
	}
	return ""
}

// withAlternateKeys returns key plus its other-format key, if any, so
// deletes also remove objects written before a format switch.
func (h *objectTarget) withAlternateKeys(key string) []string {
	if alt := h.alternateKey(key); alt != "" {
		return []string{key, alt}
	}
	return []string{key}
}

// getPayload reads the object at key and returns it as JSON, along with the
// key it was found under. A key with no object falls back to its other-format
// key, and parquet bodies are decoded, so callers always receive the JSON the
// payload was built from. The second lookup only happens on a not-found.
func (h *objectTarget) getPayload(ctx context.Context, key string) ([]byte, string, error) {
	found := key
	data, err := h.objects.Get(ctx, key)
	if err != nil && errors.Is(err, objectstore.ErrNotFound) {
		if alt := h.alternateKey(key); alt != "" {
			found = alt
			data, err = h.objects.Get(ctx, alt)
		}
	}
	if err != nil {
		return nil, "", err
	}
	if objectstore.IsParquet(data) {
		decoded, err := objectstore.DecodeParquetToJSONObject(data)
		return decoded, found, err
	}
	return data, found, nil
}

// putPayload writes a JSON payload to this target's object store in the
// encoding its key names.
func (h *objectTarget) putPayload(ctx context.Context, key string, payload []byte, tags map[string]string) error {
	return putEncodedPayload(ctx, h.objects, key, payload, h.parquetCompression, tags)
}

// putEncodedPayload writes a JSON payload to store in the encoding its key
// names: parquet keys get a parquet body compressed with parquetCompression
// (and no outer gzip, since parquet compresses its pages), every other key
// gets the JSON as is.
func putEncodedPayload(ctx context.Context, store objectstore.ObjectStore, key string, payload []byte, parquetCompression string, tags map[string]string) error {
	if !strings.HasSuffix(key, parquetObjectExt) {
		return store.Put(ctx, key, payload, tags)
	}
	encoded, err := objectstore.EncodeJSONObjectToParquet(payload, parquetCompression)
	if err != nil {
		return err
	}
	return objectstore.PutWith(ctx, store, key, encoded, tags, objectstore.PutOptions{
		ContentType:     objectstore.ContentTypeParquet,
		SkipCompression: true,
	})
}

// enqueueUpload pushes an upload job onto the queue. If the queue is full,
// the job is dropped to prevent S3 slowness from cascading. dbEntry is the row
// as written to the DB, which routes match against once the upload succeeds,
// and entry the complete log; with nothing to offload, entry is copied to
// the routes it matches directly. A nil dbEntry copies the log to no route.
func (h *HybridLogStore) enqueueUpload(logID string, timestamp time.Time, payload map[string]string, tags map[string]string, dbEntry, entry *Log) {
	if h.closed.Load() {
		h.dropRouteCopy(dbEntry, mapField(payload))
		return
	}
	if isPayloadEmpty(payload) {
		if h.mirror != nil && dbEntry != nil {
			h.mirrorDBRow(entry)
		}
		return
	}
	// Recover from send-on-closed-channel panic: Close() may interleave
	// between the closed check above and the channel send below.
	// Same pattern as plugins/logging/writer.go enqueueLogEntry.
	defer func() {
		if r := recover(); r != nil {
			h.dropLogUpload(dbEntry, mapField(payload))
		}
	}()
	data, err := sonic.Marshal(payload)
	if err != nil {
		h.logger.Warn("objectstore: failed to marshal payload for log %s: %v", logID, err)
		h.dropLogUpload(dbEntry, mapField(payload))
		return
	}
	h.submitUpload(&uploadWork{logID: logID, timestamp: timestamp, key: h.logKey(timestamp, logID), kind: uploadKindLog, payload: data, tags: tags, routeRow: h.routeRow(dbEntry)})
}

// routeRow returns row when routes are configured, so uploads only hold a
// reference to the row when a route may need it. Its DB-resident columns
// complete the uploaded payload into the copy a matching route receives.
func (h *HybridLogStore) routeRow(row *Log) *Log {
	if h.mirror == nil {
		return nil
	}
	return row
}

// enqueueFillUpload queues the payload of an insert the DB ignored because
// the log already has a row. Such an insert supplies no content: the worker
// writes the payload only where the stored object lacks a field, or when
// there is no object, and never over what is stored. saved is nil for an
// ordinary repeat, which is copied to no route. For a row an insert that
// failed had saved, it is that row, and the copy is the row with the object.
func (h *HybridLogStore) enqueueFillUpload(logID string, timestamp time.Time, payload map[string]string, tags map[string]string, saved *Log) {
	if h.closed.Load() {
		h.dropRouteCopy(saved, mapField(payload))
		return
	}
	if isPayloadEmpty(payload) {
		if h.mirror != nil && saved != nil {
			h.mirrorDBRow(saved)
		}
		return
	}
	data, err := sonic.Marshal(payload)
	if err != nil {
		h.logger.Warn("objectstore: failed to marshal payload for log %s: %v", logID, err)
		h.dropLogUpload(saved, mapField(payload))
		return
	}
	h.submitUpload(&uploadWork{logID: logID, timestamp: timestamp, key: h.logKey(timestamp, logID), kind: uploadKindLog, payload: data, tags: tags, routeRow: h.routeRow(saved), fill: true})
}

// fillStoredObject prepares a fill upload (see enqueueFillUpload). It reports
// whether a Put is still due, with work.payload set to the object to write.
// When the stored object already holds every field, nothing is written and
// the stored object is what the routes are handed.
func (h *HybridLogStore) fillStoredObject(ctx context.Context, work *uploadWork) bool {
	stored, foundKey, err := h.objectTarget.getPayload(ctx, work.key)
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			return true
		}
		h.logger.Warn("objectstore: failed to fetch payload for log %s before a repeated insert's upload, leaving the stored object untouched: %v", work.logID, err)
		h.dropUpload(work)
		return false
	}
	var object, incoming map[string]string
	if err := sonic.Unmarshal(stored, &object); err != nil {
		h.logger.Warn("objectstore: failed to decode payload for log %s before a repeated insert's upload, leaving the stored object untouched: %v", work.logID, err)
		h.dropUpload(work)
		return false
	}
	if err := sonic.Unmarshal(work.payload, &incoming); err != nil {
		h.logger.Warn("objectstore: failed to decode a repeated insert's payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return false
	}
	if object == nil {
		object = make(map[string]string, len(incoming))
	}
	filled := false
	for k, v := range incoming {
		if v != "" && object[k] == "" {
			object[k] = v
			filled = true
		}
	}
	if !filled {
		work.payload = stored
		h.mirrorUpload(work)
		return false
	}
	merged, err := sonic.Marshal(object)
	if err != nil {
		h.logger.Warn("objectstore: failed to marshal the filled payload for log %s: %v", work.logID, err)
		h.dropUpload(work)
		return false
	}
	if foundKey != work.key {
		// The stored copy is in the other format; the filled object replaces it.
		work.staleKey = foundKey
	}
	work.payload = merged
	return true
}

// enqueueRawUpload submits a pre-serialized payload to the upload queue.
// Drops the upload (and increments droppedUploads) when the store is closed,
// the data is empty, the in-flight byte budget would be exceeded, or the queue
// is full. Used by both regular log uploads (via enqueueUpload) and MCP tool
// log uploads, which already hold raw JSON bytes.
func (h *HybridLogStore) enqueueRawUpload(logID string, timestamp time.Time, key string, kind uploadKind, status string, data []byte, tags map[string]string) {
	h.enqueueReplacingUpload(logID, timestamp, key, "", nil, "", kind, status, data, tags)
}

// enqueueReplacingUpload is enqueueRawUpload for a rewrite of an object stored
// in source (nil for local) under sourceKey ("" for key): a merge reads it from
// there. staleKey, the copy the rewrite replaces, is deleted once the new object is
// written when it is local; a copy in another store is left to that bucket's lifecycle rule.
func (h *HybridLogStore) enqueueReplacingUpload(logID string, timestamp time.Time, key, staleKey string, source *objectTarget, sourceKey string, kind uploadKind, status string, data []byte, tags map[string]string) {
	h.submitUpload(&uploadWork{
		logID:     logID,
		timestamp: timestamp,
		key:       key,
		kind:      kind,
		status:    status,
		payload:   data,
		tags:      tags,
		staleKey:  staleKey,
		source:    h.remoteSource(source),
		sourceKey: sourceKey,
	})
}

// submitUpload queues work on its log's shard, dropping it (and counting the
// drop) when the store is closed, the payload is empty, the in-flight byte
// budget would be exceeded or the shard is full.
func (h *HybridLogStore) submitUpload(work *uploadWork) {
	logID, data := work.logID, work.payload
	if len(data) == 0 {
		return
	}
	if h.closed.Load() {
		// Nothing is uploaded after Close, and that is not counted as a dropped
		// upload; the copy the routes would have got still is.
		h.dropRouteCopy(work.routeRow, jsonField(data))
		return
	}
	defer func() {
		if r := recover(); r != nil {
			h.dropUpload(work)
		}
	}()
	// The row kept for routes stays in memory as long as the payload does.
	work.routeBytes = payloadTextBytes(work.routeRow)
	size := int64(len(data)) + work.routeBytes
	if h.pendingBytes.Load()+size > defaultMaxUploadQueueBytes {
		h.dropUpload(work)
		h.logger.Warn("objectstore: upload queue memory limit reached, dropping upload for log %s", logID)
		return
	}
	select {
	case h.uploadShard(logID) <- work:
		h.pendingBytes.Add(size)
	default:
		h.dropUpload(work)
		h.logger.Warn("objectstore: upload queue full, dropping upload for log %s", logID)
	}
}

// --- Intercepted methods ---

// prepareDBEntry builds the lightweight DB entry by extracting the content
// summary, trimming input history to the last user message, and clearing
// payload fields that will be offloaded to object storage. Fields in the
// excluded set are kept intact in the DB row. Pricing metadata is always kept
// DB-resident regardless of hybrid configuration or content visibility.
// Must be called after SerializeFields() populates the Parsed fields.
func prepareDBEntry(dbEntry *Log, excluded map[string]struct{}) {
	tokenUsage := dbEntry.TokenUsage
	cacheMetadata := dbEntry.CacheDebug
	tokenUsageParsed := dbEntry.TokenUsageParsed
	cacheDebugParsed := dbEntry.CacheDebugParsed
	restorePricingMetadata := func() {
		dbEntry.TokenUsage = tokenUsage
		dbEntry.CacheDebug = cacheMetadata
		dbEntry.TokenUsageParsed = tokenUsageParsed
		dbEntry.CacheDebugParsed = cacheDebugParsed
	}

	// Hidden entries keep no request/response content in the DB row: no summary,
	// last-user-message preview, or exclusion-list carve-outs. Pricing metadata is
	// not content and remains in the log store.
	if dbEntry.ContentHidden {
		ClearPayload(dbEntry)
		restorePricingMetadata()
		dbEntry.ContentSummary = ""
		return
	}

	idx := findLastUserMessageIndex(dbEntry.InputHistoryParsed)

	// Content summary: text of the last user message. When there is none, or it
	// has no text, BuildInputContentSummary falls back to the latest tool result
	// or tool call, then to non-chat inputs (speech, image, etc.). The reset
	// matters: SerializeFields already filled ContentSummary with the full-text
	// search summary, which must not leak into the row.
	dbEntry.ContentSummary = ""
	if idx >= 0 {
		dbEntry.ContentSummary = extractChatMessageText(&dbEntry.InputHistoryParsed[idx])
	}
	if dbEntry.ContentSummary == "" {
		dbEntry.ContentSummary = dbEntry.BuildInputContentSummary()
	}
	// Bound content summary to prevent large prompts from bloating the DB row.
	dbEntry.ContentSummary = truncateTag(dbEntry.ContentSummary, MaxContentSummaryBytes)

	// Serialize last user message before ClearPayload zeros everything.
	// Attachment payloads (base64 images/files/audio, media URLs) are replaced
	// with a placeholder so they never bloat the DB row; the full message stays
	// in object storage and is merged back on read.
	var lastUserMessage string
	if idx >= 0 {
		stripped := stripChatMessageAttachments(&dbEntry.InputHistoryParsed[idx])
		lastUserMessage, _ = sonic.MarshalString([]schemas.ChatMessage{stripped})
	}

	// Responses API requests carry their history in responses_input_history
	// rather than input_history. Preserve the last user message there too, so
	// the log list can render a preview instead of "-" once the full history is
	// offloaded to object storage. Only needed when there is no chat input
	// history (a request is either chat- or responses-shaped, never both).
	var lastUserResponsesMessage string
	if idx < 0 {
		if responsesIdx := findLastUserResponsesMessageIndex(dbEntry.ResponsesInputHistoryParsed); responsesIdx >= 0 {
			stripped := stripResponsesMessageAttachments(&dbEntry.ResponsesInputHistoryParsed[responsesIdx])
			lastUserResponsesMessage, _ = sonic.MarshalString([]schemas.ResponsesMessage{stripped})
		}
	}

	ClearPayloadFiltered(dbEntry, excluded)
	restorePricingMetadata()

	if _, hasInputHistoryExclusion := excluded["input_history"]; !hasInputHistoryExclusion {
		dbEntry.InputHistory = sanitizeJSONForJSONB(lastUserMessage)
	}
	if _, hasResponsesInputHistoryExclusion := excluded["responses_input_history"]; !hasResponsesInputHistoryExclusion {
		dbEntry.ResponsesInputHistory = sanitizeJSONForJSONB(lastUserResponsesMessage)
	}
}

// Create writes a lightweight DB row (with payload fields stripped per
// excludedPayloadFields) and asynchronously offloads the full payload to
// object storage. The caller's entry is preserved on DB failure by writing to
// a shallow copy; on success, only ContentSummary is propagated back so the
// caller can observe what was persisted.
// extractUploadPayload returns the payload map to offload for entry. Hidden
// entries always upload the complete payload: the exclusion list exists to
// keep fields DB-resident, and hidden rows must not retain content in the DB.
func (h *HybridLogStore) extractUploadPayload(entry *Log) map[string]string {
	if entry.ContentHidden {
		return ExtractPayload(entry)
	}
	return ExtractPayloadFiltered(entry, h.excludedPayloadFields)
}

// errorRawBodyPaths are the error_details paths holding provider raw bodies,
// present only when content logging and raw storage are both on.
var errorRawBodyPaths = []string{"extra_fields.raw_request", "extra_fields.raw_response"}

// withoutErrorRawBodies returns errorDetails without its provider raw bodies,
// or unchanged when they cannot be removed.
func withoutErrorRawBodies(errorDetails string) string {
	stripped := errorDetails
	for _, path := range errorRawBodyPaths {
		if !gjson.Get(stripped, path).Exists() {
			continue
		}
		next, err := sjson.Delete(stripped, path)
		if err != nil {
			return errorDetails
		}
		stripped = next
	}
	return stripped
}

// moveErrorRawBodiesToObject keeps error_details in the DB row without the
// provider raw bodies it carries, and puts the whole value in the upload
// payload instead, which FindByID merges back over the row's copy. Without it,
// keeping error_details DB-resident would keep raw bodies in the database even
// though raw_request and raw_response are offloaded. An operator who lists
// error_details in object_storage_exclude_fields keeps it whole in the DB.
// Content-hidden rows already offload error_details in full.
func (h *HybridLogStore) moveErrorRawBodiesToObject(dbEntry *Log, payload map[string]string) {
	if !h.offloadErrorRawBodies || dbEntry.ContentHidden || dbEntry.ErrorDetails == "" {
		return
	}
	stripped := withoutErrorRawBodies(dbEntry.ErrorDetails)
	if stripped == dbEntry.ErrorDetails {
		return
	}
	payload["error_details"] = dbEntry.ErrorDetails
	dbEntry.ErrorDetails = stripped
	// SerializeFields on the write path would re-serialize a parsed copy over it.
	dbEntry.ErrorDetailsParsed = nil
}

// skipsOffload reports whether entry's request type is excluded from object
// storage. Excluded entries are written to the inner store unchanged, which
// builds their content summary on write. Hidden entries are always offloaded:
// their content may only live in object storage, never in the DB row.
func (h *HybridLogStore) skipsOffload(entry *Log) bool {
	if entry.ContentHidden {
		return false
	}
	if _, ok := h.excludedRequestTypes[entry.Object]; ok {
		return true
	}
	// A passthrough row stored under its inferred type still honours an exclusion of passthrough.
	_, ok := h.excludedRequestTypes[entry.PassthroughObjectType()]
	return ok
}

func (h *HybridLogStore) Create(ctx context.Context, entry *Log) error {
	if entry != nil {
		defaultLogTimestamp(&entry.Timestamp)
	}
	if h.skipsOffload(entry) {
		if err := h.inner.Create(ctx, entry); err != nil {
			return err
		}
		h.mirrorDBRow(entry)
		return nil
	}
	if err := entry.SerializeFields(); err != nil {
		return fmt.Errorf("logstore: serialize before extract: %w", err)
	}
	payload := h.extractUploadPayload(entry)
	tags := BuildTags(entry)
	// Work on a shallow copy so the caller's entry is preserved on DB failure.
	dbEntry := *entry
	prepareDBEntry(&dbEntry, h.excludedPayloadFields)
	h.moveErrorRawBodiesToObject(&dbEntry, payload)
	if err := h.inner.Create(ctx, &dbEntry); err != nil {
		return err
	}
	entry.ContentSummary = dbEntry.ContentSummary
	h.enqueueUpload(entry.ID, entry.Timestamp, payload, tags, &dbEntry, entry)
	return nil
}

// CreateIfNotExists writes the lightweight DB row only when no row with the
// same ID exists, then offloads the full payload to object storage on insert.
// Same payload-stripping and shallow-copy semantics as Create.
func (h *HybridLogStore) CreateIfNotExists(ctx context.Context, entry *Log) error {
	if entry != nil {
		defaultLogTimestamp(&entry.Timestamp)
	}
	if h.skipsOffload(entry) {
		existing := h.existingRouteMatches(ctx, []*Log{entry})
		if err := h.inner.CreateIfNotExists(ctx, entry); err != nil {
			// The lookup above settled this id; a failed insert leaves it unsettled.
			h.noteUnconfirmedInserts([]*Log{entry}, existing)
			return err
		}
		h.mirrorInsertedDBRow(entry, existing)
		return nil
	}
	if err := entry.SerializeFields(); err != nil {
		return fmt.Errorf("logstore: serialize before extract: %w", err)
	}
	payload := h.extractUploadPayload(entry)
	tags := BuildTags(entry)
	// Work on a shallow copy so the caller's entry is preserved on DB failure.
	dbEntry := *entry
	prepareDBEntry(&dbEntry, h.excludedPayloadFields)
	h.moveErrorRawBodiesToObject(&dbEntry, payload)
	existing := h.existingRouteMatches(ctx, []*Log{entry})
	if err := h.inner.CreateIfNotExists(ctx, &dbEntry); err != nil {
		// The lookup above settled this id; a failed insert leaves it unsettled.
		h.noteUnconfirmedInserts([]*Log{entry}, existing)
		return err
	}
	entry.ContentSummary = dbEntry.ContentSummary
	if saved, ignored := existing[entry.ID]; ignored {
		h.enqueueFillUpload(entry.ID, entry.Timestamp, payload, tags, saved)
		return nil
	}
	h.enqueueUpload(entry.ID, entry.Timestamp, payload, tags, &dbEntry, entry)
	return nil
}

// BatchCreateIfNotExists inserts many lightweight DB rows in a single inner
// call, then enqueues one object-storage upload per inserted entry. Nil
// entries are skipped. On DB failure no uploads are enqueued.
func (h *HybridLogStore) BatchCreateIfNotExists(ctx context.Context, entries []*Log) error {
	for _, entry := range entries {
		if entry != nil {
			defaultLogTimestamp(&entry.Timestamp)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	type pendingUpload struct {
		logID     string
		timestamp time.Time
		payload   map[string]string
		tags      map[string]string
		dbEntry   *Log
		entry     *Log
		index     int // the entry's place in origEntries
	}
	var uploads []pendingUpload
	var dbOnly []int // places in origEntries of excluded rows, written whole to the DB; mirrored directly

	dbEntries := make([]*Log, 0, len(entries))
	origEntries := make([]*Log, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if h.skipsOffload(entry) {
			dbOnly = append(dbOnly, len(origEntries))
			dbEntries = append(dbEntries, entry)
			origEntries = append(origEntries, entry)
			continue
		}
		if err := entry.SerializeFields(); err != nil {
			return fmt.Errorf("logstore: serialize before extract: %w", err)
		}
		payload := h.extractUploadPayload(entry)
		tags := BuildTags(entry)
		// Work on a shallow copy so the caller's entries are preserved on DB failure.
		dbEntry := *entry
		prepareDBEntry(&dbEntry, h.excludedPayloadFields)
		h.moveErrorRawBodiesToObject(&dbEntry, payload)
		uploads = append(uploads, pendingUpload{
			logID:     entry.ID,
			timestamp: entry.Timestamp,
			payload:   payload,
			tags:      tags,
			dbEntry:   &dbEntry,
			entry:     entry,
			index:     len(origEntries),
		})
		dbEntries = append(dbEntries, &dbEntry)
		origEntries = append(origEntries, entry)
	}

	if len(dbEntries) == 0 {
		return nil
	}
	existing := h.existingRouteMatches(ctx, origEntries)
	if err := h.inner.BatchCreateIfNotExists(ctx, dbEntries); err != nil {
		h.noteUnconfirmedInserts(origEntries, existing)
		return err
	}

	for i, entry := range origEntries {
		entry.ContentSummary = dbEntries[i].ContentSummary
	}

	// An id repeated in the batch is inserted once: only its first entry, in
	// batch order, is copied. The two loops below do not follow that order, so
	// the first entry is picked here, by its place: one entry can be in the
	// batch twice.
	first := make(map[string]int, len(origEntries))
	for i, entry := range origEntries {
		if _, seen := first[entry.ID]; !seen {
			first[entry.ID] = i
		}
	}
	for _, u := range uploads {
		kept := first[u.logID]
		// The store kept an earlier entry that lives whole in the DB row. This
		// one was ignored: uploaded, it would become that row's object, and a
		// later update would read it back as the row's content.
		if kept != u.index && h.skipsOffload(origEntries[kept]) {
			continue
		}
		if saved, ignored := existing[u.logID]; ignored {
			// The saved row is copied once, by the id's first entry.
			if kept != u.index {
				saved = nil
			}
			h.enqueueFillUpload(u.logID, u.timestamp, u.payload, u.tags, saved)
			continue
		}
		if kept != u.index {
			u.dbEntry = nil
		}
		h.enqueueUpload(u.logID, u.timestamp, u.payload, u.tags, u.dbEntry, u.entry)
	}
	for _, i := range dbOnly {
		if entry := origEntries[i]; first[entry.ID] == i {
			h.mirrorInsertedDBRow(entry, existing)
		}
	}
	return nil
}

// mirrorInsertedDBRow copies an excluded row after its IfNotExists insert.
// existing is that insert's lookup (see existingRouteMatches): an entry the
// DB ignored is not copied, except that a row an insert that failed had
// saved is copied as saved.
func (h *HybridLogStore) mirrorInsertedDBRow(entry *Log, existing map[string]*Log) {
	saved, ignored := existing[entry.ID]
	switch {
	case !ignored:
		h.mirrorDBRow(entry)
	case saved != nil:
		h.mirrorDBRow(saved)
	}
}

// FindByID loads a log row from the DB and hydrates its payload fields from
// object storage when HasObject is true. Object-store fetch failures are
// logged but not returned, so the caller still receives the DB row.
func (h *HybridLogStore) FindByID(ctx context.Context, id string) (*Log, error) {
	log, err := h.inner.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	h.hydrateLog(ctx, log)
	return log, nil
}

// hydrateLog fetches the offloaded payload from object storage and merges it
// back into the Log struct. It is a no-op when HasObject is false.
//
// When requestedFields is non-empty, only the payload fields present in that
// projection are kept after merge — unrequested payload fields are cleared to
// honour projection semantics and avoid pulling large blobs unnecessarily.
func (h *HybridLogStore) hydrateLog(ctx context.Context, log *Log, requestedFields ...string) {
	// ContentHidden is the read-side enforcement for hidden logs: the payload
	// stays in object storage and is never fetched back into the serving path.
	if log == nil || !log.HasObject || log.ContentHidden {
		return
	}
	store := h.storeFor(log.ObjectStoreID)
	if store == nil {
		h.logger.Warn("%v", unknownStoreError(log.ObjectStoreID, log.ID))
		return
	}
	data, _, err := store.getPayload(ctx, store.logKey(log.Timestamp, log.ID))
	if err != nil {
		h.logger.Warn("objectstore: failed to fetch payload for log %s: %v", log.ID, err)
		return // Graceful degradation
	}
	if mergeErr := MergePayloadFromJSON(log, data); mergeErr != nil {
		h.logger.Warn("objectstore: failed to merge payload for log %s: %v", log.ID, mergeErr)
		return
	}
	pruneUnrequestedPayloadFields(log, requestedFields)
}

// hydrateMCPToolLog fetches the offloaded payload from object storage and
// merges it into the MCPToolLog. It is a no-op when log is nil or HasObject
// is false. Errors from the underlying object-store fetch are returned to the
// caller (unlike hydrateLog, MCP tool log payloads are not optional).
func (h *HybridLogStore) hydrateMCPToolLog(ctx context.Context, log *MCPToolLog) error {
	if log == nil || !log.HasObject {
		return nil
	}
	return h.hydrateMCPToolLogFromObject(ctx, log)
}

// hydrateMCPToolLogFromObject unconditionally fetches the payload from object
// storage (skipping the HasObject check) and merges it into the log. Used on
// the update path where the payload must be loaded even when has_object has
// not yet been set on the DB row.
func (h *HybridLogStore) hydrateMCPToolLogFromObject(ctx context.Context, log *MCPToolLog) error {
	_, _, err := h.hydrateMCPToolLogFromObjectKey(ctx, log)
	return err
}

// hydrateMCPToolLogFromObjectKey is hydrateMCPToolLogFromObject that also
// returns the key the payload was read from and the store holding it ("" and
// nil when log is nil).
func (h *HybridLogStore) hydrateMCPToolLogFromObjectKey(ctx context.Context, log *MCPToolLog) (string, *objectTarget, error) {
	if log == nil {
		return "", nil, nil
	}
	store := h.rowStore(log.HasObject, log.ObjectStoreID)
	if store == nil {
		return "", nil, unknownStoreError(log.ObjectStoreID, log.ID)
	}
	data, found, err := store.getPayload(ctx, store.mcpToolKey(log.Timestamp, log.ID))
	if err != nil {
		return "", nil, fmt.Errorf("objectstore: fetch MCP tool log payload for %s: %w", log.ID, err)
	}
	if mergeErr := MergeMCPToolLogPayloadFromJSON(log, data); mergeErr != nil {
		return "", nil, fmt.Errorf("objectstore: merge MCP tool log payload for %s: %w", log.ID, mergeErr)
	}
	return found, store, nil
}

// Update passes the update through to the inner store for index/scalar field
// updates. Payload-field changes are not re-offloaded here; the logging
// plugin owns that path and calls processUpload directly when it needs to.
func (h *HybridLogStore) Update(ctx context.Context, id string, entry any) error {
	// Pass through to inner store for index field updates.
	// Payload fields in the update map are handled separately by the logging plugin.
	return h.inner.Update(ctx, id, entry)
}

// DeleteLog removes a single log row from the DB and deletes its payload from
// object storage (addLogKeys). Object-store
// delete failures are logged but do not fail the operation, since the DB row
// (the source of truth for visibility) is already gone.
func (h *HybridLogStore) DeleteLog(ctx context.Context, id string) error {
	log, findErr := h.inner.FindByID(ctx, id)
	if findErr != nil && !errors.Is(findErr, ErrNotFound) {
		return findErr
	}
	// A partial delete still removed the row, so its payload goes too.
	err := h.inner.DeleteLog(ctx, id)
	if err != nil && !errors.Is(err, ErrPartialLogDelete) {
		return err
	}
	if log != nil {
		keys := objectKeysByStore{}
		h.addLogKeys(keys, log)
		h.deleteKeys(ctx, keys, "log")
	}
	return err
}

// addLogKeys adds the keys of log's payload object: in the store its row
// names when has_object is set, and otherwise, for a row that is offloaded,
// in the local store its upload writes to, since the object can be written
// before the flag is set or with a flag update that failed. Deleting a key
// with no object is harmless.
func (h *HybridLogStore) addLogKeys(keys objectKeysByStore, log *Log) {
	if !log.HasObject && h.skipsOffload(log) {
		return
	}
	h.addKeys(keys, flaggedStoreID(log.HasObject, log.ObjectStoreID), log.ID, func(t *objectTarget) string { return t.logKey(log.Timestamp, log.ID) })
}

// flaggedStoreID is the store a delete removes a row's object from: the one
// the row names once has_object is set, otherwise the local store its upload
// writes to (rowStore), since the object can be written before the flag is
// set or with a flag update that failed. Deleting a key with no object is
// harmless.
func flaggedStoreID(hasObject bool, id *string) *string {
	if hasObject {
		return id
	}
	return nil
}

// DeleteLogs removes many log rows from the DB and batches a single
// DeleteBatch call against object storage for their payloads (addLogKeys). Keys are collected before the DB delete so we can still identify
// object-store entries to clean up.
func (h *HybridLogStore) DeleteLogs(ctx context.Context, ids []string) error {
	// Collect keys for S3 deletion before removing from DB.
	keys := objectKeysByStore{}
	for _, id := range ids {
		log, findErr := h.inner.FindByID(ctx, id)
		if findErr != nil && !errors.Is(findErr, ErrNotFound) {
			return findErr
		}
		if log != nil {
			h.addLogKeys(keys, log)
		}
	}
	// A partial delete still removed the rows, so their payloads go too.
	err := h.inner.DeleteLogs(ctx, ids)
	if err != nil && !errors.Is(err, ErrPartialLogDelete) {
		return err
	}
	h.deleteKeys(ctx, keys, "log")
	return err
}

// DeleteLogsBatch deletes old DB rows older than cutoff in batches of
// batchSize. Object-store entries are intentionally NOT deleted here: the
// expectation is that the bucket has a lifecycle policy configured to expire
// objects on the same schedule, which is far cheaper than per-row DELETEs.
func (h *HybridLogStore) DeleteLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	// Delegate to inner — S3 objects will be cleaned up by lifecycle policies.
	return h.inner.DeleteLogsBatch(ctx, cutoff, batchSize)
}

// RetentionInterval forwards to the inner store.
func (h *HybridLogStore) RetentionInterval() time.Duration {
	return h.inner.RetentionInterval()
}

// DeleteMCPToolLogsBatch deletes old MCP tool log rows in batches. Like
// DeleteLogsBatch, object-store entries are left to the bucket lifecycle policy.
func (h *HybridLogStore) DeleteMCPToolLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	return h.inner.DeleteMCPToolLogsBatch(ctx, cutoff, batchSize)
}

// Close shuts the store down cleanly: marks the store closed (so further
// enqueues are dropped), closes the upload queue, waits for workers to drain
// any in-flight uploads, then closes the object store and the inner store.
// If ctx is cancelled before workers drain, the cancellation is logged but
// Close still waits for workers to exit to avoid closing dependencies
// mid-flight.
func (h *HybridLogStore) Close(ctx context.Context) error {
	h.closed.Store(true)
	for _, q := range h.uploadQueues {
		close(q)
	}
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		h.logger.Warn("objectstore: shutdown cancelled before upload queue drained: %v", ctx.Err())
		// Still wait for workers to finish so we don't close dependencies mid-flight.
		<-done
	}
	// The upload workers were the only senders, so the mark worker can stop now.
	if h.markStop != nil {
		h.closeMarks(ctx)
	}
	// The upload workers hand copies to the mirror, so it drains after them.
	h.mirror.close(ctx)
	if err := h.objects.Close(); err != nil {
		h.logger.Warn("objectstore: error closing object store: %v", err)
	}
	for id, peer := range h.peers {
		if err := peer.objects.Close(); err != nil {
			h.logger.Warn("objectstore: error closing peer object store %s: %v", id, err)
		}
	}
	return h.inner.Close(ctx)
}

// ObjectStorageRouteStats returns each object storage route's written and
// dropped copy counts, or nil when no routes are configured.
func (h *HybridLogStore) ObjectStorageRouteStats() []ObjectStorageRouteStats {
	return h.mirror.stats()
}

// DroppedUploads returns the number of S3 uploads that were dropped.
func (h *HybridLogStore) DroppedUploads() int64 {
	return h.droppedUploads.Load()
}

// --- Delegated methods (pass through to inner store unchanged) ---

// ScopedDB exposes the underlying RDB query surface when hybrid mode wraps a
// Postgres/SQLite logstore. Enterprise logstore extensions use this for their
// own logstore-owned tables, such as alert history.
func (h *HybridLogStore) ScopedDB(ctx context.Context) *gorm.DB {
	if scoped, ok := h.inner.(scopedDBLogStore); ok {
		return scoped.ScopedDB(ctx)
	}
	return nil
}

// Ping delegates to the inner store's health check.
func (h *HybridLogStore) Ping(ctx context.Context) error {
	return h.inner.Ping(ctx)
}

// FindFirst returns the first log matching query. When the projection asks
// for payload-bearing fields (or the projection is empty, implying full
// hydration), the result is hydrated from object storage; otherwise the DB
// row is returned as-is.
func (h *HybridLogStore) FindFirst(ctx context.Context, query any, fields ...string) (*Log, error) {
	needsHydration := len(fields) == 0 || fieldsNeedHydration(fields)
	if needsHydration && len(fields) > 0 {
		fields = ensureHydrationFields(fields)
	}
	log, err := h.inner.FindFirst(ctx, query, fields...)
	if err != nil {
		return nil, err
	}
	if needsHydration {
		h.hydrateLog(ctx, log, fields...)
	}
	return log, nil
}

// FindAll returns all logs matching query. Each result is hydrated from
// object storage when the projection requires payload fields. Per-row
// hydration failures are logged inside hydrateLog and do not fail the call.
func (h *HybridLogStore) FindAll(ctx context.Context, query any, fields ...string) ([]*Log, error) {
	needsHydration := len(fields) == 0 || fieldsNeedHydration(fields)
	if needsHydration && len(fields) > 0 {
		fields = ensureHydrationFields(fields)
	}
	logs, err := h.inner.FindAll(ctx, query, fields...)
	if err != nil {
		return nil, err
	}
	if needsHydration {
		for _, log := range logs {
			h.hydrateLog(ctx, log, fields...)
		}
	}
	return logs, nil
}

// FindAllDistinct delegates to the inner store. No hydration is performed:
// distinct queries operate purely on DB-resident columns and never need the
// offloaded payload.
func (h *HybridLogStore) FindAllDistinct(ctx context.Context, query any, fields ...string) ([]*Log, error) {
	return h.inner.FindAllDistinct(ctx, query, fields...)
}

// HasLogs delegates to the inner store and reports whether any log rows
// exist. The object store is not consulted.
func (h *HybridLogStore) HasLogs(ctx context.Context) (bool, error) {
	return h.inner.HasLogs(ctx)
}

// SearchLogs delegates to the inner store. Search operates on indexed DB
// columns (including ContentSummary); payloads are not hydrated here.
func (h *HybridLogStore) SearchLogs(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error) {
	return h.inner.SearchLogs(ctx, filters, pagination)
}

// SearchLogsForBilling delegates to the inner store. Hydration is deliberately NOT
// done here — see HydrateBillingChunk.
func (h *HybridLogStore) SearchLogsForBilling(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error) {
	return h.inner.SearchLogsForBilling(ctx, filters, pagination)
}

// HydrateBillingChunk restores offloaded pricing inputs for a small slice of rows.
//
// This exists because of a real mis-billing bug: a row whose token_usage was offloaded
// comes back with a stub rebuilt from denormalized columns, and because PromptTokens is
// inclusive of the cache buckets, pricing that stub charges every cache-read token at
// the full input rate — inflating a cache-heavy request several fold.
//
// Two deliberate properties:
//
// SEQUENTIAL — one object in flight at a time. A parallel fan-out multiplies peak
// memory by its width, since each in-flight fetch holds the whole object as a []byte
// plus the map[string]string that MergePayloadFromJSON unmarshals it into, and objects
// can carry full message histories and raw request/response bodies. This runs inside a
// checkpointed background job, so predictability beats throughput. Combined with the
// caller paging and chunking at BillingHydrationChunkSize, a recompute worker's
// payload memory is bounded by a handful of rows no matter how large the window.
//
// SKIPS ROWS THAT DO NOT NEED IT — a row already carrying its pricing inputs costs no
// I/O at all. See billingRowNeedsHydration.
func (h *HybridLogStore) HydrateBillingChunk(ctx context.Context, logs []*Log) (BillingHydrationResult, error) {
	var result BillingHydrationResult
	for _, log := range logs {
		if log == nil || !log.HasObject {
			// Never offloaded: the row already carries its own payload.
			continue
		}
		if !billingRowNeedsHydration(log, h.excludedPayloadFields) {
			continue
		}
		// Checked per row rather than relying on Get to notice: on shutdown or job
		// cancellation this should stop fetching immediately, not walk the rest of
		// the chunk collecting context errors.
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if hydrateErr := h.hydrateLogForBilling(ctx, log); hydrateErr != nil {
			h.logger.Warn("objectstore: cannot hydrate pricing inputs for log %s: %v", log.ID, hydrateErr)
			result.Unpriceable = append(result.Unpriceable, log.ID)
			continue
		}
		result.Hydrated = append(result.Hydrated, log.ID)
	}
	return result, nil
}

// billingRowNeedsHydration reports whether an offloaded row is actually missing
// something pricing reads. Fetching a whole object to recover fields the row already
// has is pure waste — and because the store exposes only whole-key Get, one wasted
// fetch downloads the entire payload, message histories included.
//
// excluded is the store's object_storage_exclude_fields set, and it is what makes the
// check precise. An empty column on its own is ambiguous: it can mean "offloaded" or
// "never written". A row with no semantic cache has an empty cache_debug forever, so
// treating empty as "go fetch" would fetch nearly every row and would keep fetching
// the same row after a successful hydration recovered nothing. Consulting the
// exclusion set resolves that: if a column is configured DB-resident, empty means
// genuinely empty and there is nothing in the object to recover.
//
// The fields considered:
//
//   - token_usage: the field whose absence caused the overbill.
//   - cache_debug: absent means a semantic-cache hit could be priced at full LLM cost
//     instead of $0, so it is fetched unless configured resident.
//   - the modality payload: only the column this row's own request type bills on. A
//     chat row is not missing anything by having no speech_output.
func billingRowNeedsHydration(l *Log, excluded map[string]struct{}) bool {
	// Already fetched in this pass: whatever the object held is now on the row, and the
	// fields it did not hold will never appear no matter how often we ask.
	if l.billingPayloadsHydrated {
		return false
	}
	// Content-hidden rows are eligible for billing-only hydration even though ordinary
	// serving reads never hydrate them — but eligible is not the same as force-fetched.
	// They get their own branch rather than falling through because they are written with
	// ClearPayload, which ignores the DB-resident exclusion list entirely, so `excluded`
	// vouches for nothing on them and the checks below would misread it in both
	// directions: it would wave through an emptied-but-"resident" modality column, and it
	// would defeat the backfilled inference for a deployment that keeps token_usage
	// resident, refetching such a row on every pass to recover nothing.
	//
	// A stronger signal replaces it. prepareDBEntry restores token_usage and cache_debug
	// together on every hidden row, so a present token_usage means this row was written
	// after that change and its empty cache_debug is genuinely empty. A blank one is a
	// legacy hidden row whose pricing inputs live only in the retained object.
	if l.ContentHidden {
		if l.TokenUsage == "" {
			return true
		}
		// Modality payloads are cleared unconditionally here and are never backfilled,
		// so an empty column means the object holds the only copy.
		if col := billingPayloadColumnFor(l.Object); col != "" {
			return billingPayloadColumnValue(l, col) == ""
		}
		return false
	}

	resident := func(column string) bool {
		_, ok := excluded[column]
		return ok
	}

	// A previous recompute already fetched this row and wrote the small pricing inputs
	// back (see BulkBackfillBillingPayloads). That state is detectable without a marker
	// column: offloading blanks token_usage, so a has_object row that nonetheless has
	// one can only have been backfilled. The exception is a deployment that configured
	// token_usage to stay resident — there its presence is just config and says nothing
	// about whether anything else was recovered.
	//
	// This matters because writing an empty cache_debug back cannot speak for itself:
	// most rows have no semantic cache, so without this inference the gate would keep
	// refetching them forever and the backfill would buy nothing.
	backfilled := l.TokenUsage != "" && !resident("token_usage")

	vouched := func(column, value string) bool {
		return value != "" || resident(column) || backfilled
	}

	if !vouched("token_usage", l.TokenUsage) || !vouched("cache_debug", l.CacheDebug) {
		return true
	}
	if col := billingPayloadColumnFor(l.Object); col != "" {
		// Modality payloads are never backfilled — they are precisely what offloading
		// exists to keep out of the database — so only the exclusion set can vouch for
		// an empty column here, never a prior backfill.
		return billingPayloadColumnValue(l, col) == "" && !resident(col)
	}
	return false
}

// BulkBackfillBillingPayloads delegates to the inner store.
//
// Safe to write these columns even though the offload path blanked them: Update is a
// plain pass-through here (it does not re-run prepareDBEntry), so nothing re-strips
// them. The object keeps its own copy, so this is a cache, not a move.
func (h *HybridLogStore) BulkBackfillBillingPayloads(ctx context.Context, updates map[string]BillingPayloadBackfill) error {
	return h.inner.BulkBackfillBillingPayloads(ctx, updates)
}

// billingPayloadColumnValue reads the serialized value of one modality payload column.
func billingPayloadColumnValue(l *Log, column string) string {
	switch column {
	case "speech_output":
		return l.SpeechOutput
	case "transcription_output":
		return l.TranscriptionOutput
	case "image_generation_output":
		return l.ImageGenerationOutput
	case "video_generation_output":
		return l.VideoGenerationOutput
	case "ocr_output":
		return l.OCROutput
	default:
		return ""
	}
}

// hydrateLogForBilling fetches the offloaded payload and merges back only the
// fields pricing reads, then re-deserializes so the virtual structs match.
//
// Unlike hydrateLog it returns the error instead of degrading gracefully. Silent
// degradation is right for a rendering path — a missing message preview is
// cosmetic — but here it would leave the lossy usage stub in place and bill it,
// which is exactly the failure this method exists to prevent.
func (h *HybridLogStore) hydrateLogForBilling(ctx context.Context, log *Log) error {
	// Only the payload this row's own request type bills on is kept; the rest are
	// pruned after merge so an unrelated blob never lingers in memory.
	fields := []string{"token_usage", "cache_debug"}
	if col := billingPayloadColumnFor(log.Object); col != "" {
		fields = append(fields, col)
	}

	store := h.storeFor(log.ObjectStoreID)
	if store == nil {
		return unknownStoreError(log.ObjectStoreID, log.ID)
	}
	data, _, err := store.getPayload(ctx, store.logKey(log.Timestamp, log.ID))
	if err != nil {
		return fmt.Errorf("fetch payload: %w", err)
	}
	if err := MergePayloadFromJSON(log, data); err != nil {
		return fmt.Errorf("merge payload: %w", err)
	}
	pruneUnrequestedPayloadFields(log, fields)
	// MergePayloadFromJSON writes the serialized columns only. Re-deserialize so
	// TokenUsageParsed reflects the hydrated payload rather than the stub AfterFind
	// built while token_usage was still blank.
	if err := log.DeserializeFields(); err != nil {
		return fmt.Errorf("deserialize hydrated payload: %w", err)
	}
	// Recorded before the usage check below: the object was read, so re-asking would
	// return the same thing. Only a fetch that never happened should be retried.
	log.billingPayloadsHydrated = true
	// Drop the generated-image bytes the hydrated payload carries but pricing never
	// reads; it only needs the image count.
	stripNonBillingPayloadBytes(log)
	// Only token-billed rows need token_usage. A speech/ocr/video/image row prices off
	// the modality payload recovered above — input chars, pages processed, seconds,
	// image count — and computeOCRCost takes no usage argument at all. Rejecting those
	// here would report Unpriceable, which claims the inputs are unrecoverable, when
	// hydration in fact recovered everything pricing reads.
	if log.TokenUsage == "" && billingPayloadColumnFor(log.Object) == "" {
		// The object exists but carries no usage. Nothing to price from, and the
		// stub is still in place — report rather than let the caller bill it.
		return fmt.Errorf("hydrated payload has no token_usage")
	}
	return nil
}

// GetSessionLogs delegates to the inner store and returns the paginated logs
// belonging to the given session.
func (h *HybridLogStore) GetSessionLogs(ctx context.Context, sessionID string, pagination PaginationOptions) (*SessionDetailResult, error) {
	return h.inner.GetSessionLogs(ctx, sessionID, pagination)
}

// GetSessionSummary delegates to the inner store and returns an aggregated
// summary for the given session.
func (h *HybridLogStore) GetSessionSummary(ctx context.Context, sessionID string) (*SessionSummaryResult, error) {
	return h.inner.GetSessionSummary(ctx, sessionID)
}

// GetStats delegates to the inner store and returns aggregate statistics for
// the matching log rows.
func (h *HybridLogStore) GetStats(ctx context.Context, filters SearchFilters) (*SearchStats, error) {
	return h.inner.GetStats(ctx, filters)
}

// GetHistogram delegates to the inner store and returns a request-count
// histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*HistogramResult, error) {
	return h.inner.GetHistogram(ctx, filters, bucketSizeSeconds)
}

// GetTokenHistogram delegates to the inner store and returns a token-usage
// histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*TokenHistogramResult, error) {
	return h.inner.GetTokenHistogram(ctx, filters, bucketSizeSeconds)
}

// GetCostHistogram delegates to the inner store and returns a cost histogram
// bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*CostHistogramResult, error) {
	return h.inner.GetCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetModelHistogram delegates to the inner store and returns a per-model
// request histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetModelHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ModelHistogramResult, error) {
	return h.inner.GetModelHistogram(ctx, filters, bucketSizeSeconds)
}

// GetLatencyHistogram delegates to the inner store and returns a latency
// histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	return h.inner.GetLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderCostHistogram delegates to the inner store and returns a
// per-provider cost histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetProviderCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderCostHistogramResult, error) {
	return h.inner.GetProviderCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderTokenHistogram delegates to the inner store and returns a
// per-provider token histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetProviderTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderTokenHistogramResult, error) {
	return h.inner.GetProviderTokenHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderLatencyHistogram delegates to the inner store and returns a
// per-provider latency histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetProviderLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	return h.inner.GetProviderLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetThroughputHistogram delegates to the inner store and returns a
// token-generation throughput (tokens/sec) histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ThroughputHistogramResult, error) {
	return h.inner.GetThroughputHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderThroughputHistogram delegates to the inner store and returns a
// per-provider throughput (tokens/sec) histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetProviderThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderThroughputHistogramResult, error) {
	return h.inner.GetProviderThroughputHistogram(ctx, filters, bucketSizeSeconds)
}

// GetModelRankings delegates to the inner store and returns ranked usage
// aggregates per model for the matching log rows.
func (h *HybridLogStore) GetModelRankings(ctx context.Context, filters SearchFilters) (*ModelRankingResult, error) {
	return h.inner.GetModelRankings(ctx, filters)
}

// GetUserRankings delegates to the inner store and returns ranked usage
// aggregates per user for the matching log rows.
func (h *HybridLogStore) GetUserRankings(ctx context.Context, filters SearchFilters) (*UserRankingResult, error) {
	return h.inner.GetUserRankings(ctx, filters)
}

// GetUserSpend delegates to the inner store and returns each user's total cost in
// the filter window.
func (h *HybridLogStore) GetUserSpend(ctx context.Context, filters SearchFilters) ([]UserSpendEntry, error) {
	return h.inner.GetUserSpend(ctx, filters)
}

func (h *HybridLogStore) GetDimensionRankings(ctx context.Context, filters SearchFilters, dimension RankingDimension) (*DimensionRankingResult, error) {
	return h.inner.GetDimensionRankings(ctx, filters, dimension)
}

// GetDimensionUsage delegates to the inner store and returns each entity's usage
// on a rollup dimension in one read.
func (h *HybridLogStore) GetDimensionUsage(ctx context.Context, filters SearchFilters, dimension RankingDimension, compare bool) ([]DimensionUsageEntry, error) {
	return h.inner.GetDimensionUsage(ctx, filters, dimension, compare)
}

// GetDimensionModelUsage delegates to the inner store and returns usage per
// (entity, model, provider) on a rollup dimension in one read.
func (h *HybridLogStore) GetDimensionModelUsage(ctx context.Context, filters SearchFilters, dimension RankingDimension) ([]DimensionModelUsageEntry, error) {
	return h.inner.GetDimensionModelUsage(ctx, filters, dimension)
}

// GetDimensionCostHistogram delegates to the inner store and returns a cost
// histogram bucketed by bucketSizeSeconds and grouped by the given dimension.
func (h *HybridLogStore) GetDimensionCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionCostHistogramResult, error) {
	return h.inner.GetDimensionCostHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// GetDimensionTokenHistogram delegates to the inner store and returns a token
// histogram bucketed by bucketSizeSeconds and grouped by the given dimension.
func (h *HybridLogStore) GetDimensionTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionTokenHistogramResult, error) {
	return h.inner.GetDimensionTokenHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// GetDimensionLatencyHistogram delegates to the inner store and returns a
// latency histogram bucketed by bucketSizeSeconds and grouped by the given
// dimension.
func (h *HybridLogStore) GetDimensionLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionLatencyHistogramResult, error) {
	return h.inner.GetDimensionLatencyHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// BatchUpdate reconciles output fields onto existing rows the same way an
// insert would have placed them: the DB row gets the scalar columns, and the
// payload goes to object storage. The current row is read once per id (the
// update carries no timestamp, which the object key needs), every entry for
// that id is applied to the DB in batch order, and their non-empty payload
// fields are folded, in that same order, into ONE merge upload that the upload
// worker lays over the row's stored object (see mergeIntoStoredObject). The DB
// row stays content-free. Hidden rows are handled identically, which is what
// keeps a retained response from being lost: the hidden DB row must never hold
// content, so the object is the only place the late output can go. Rows whose
// request type is excluded from offloading pass through unchanged, and rows
// that do not exist are skipped, as in the inner store.
func (h *HybridLogStore) BatchUpdate(ctx context.Context, entries []*Log) error {
	type pendingUpload struct {
		logID     string
		timestamp time.Time
		payload   map[string]string
		tagRow    *Log          // the saved row with every entry's non-zero fields applied, in batch order
		source    *objectTarget // store holding the row's object; nil when this node has no config for it
		hidden    bool          // the visibility the batch leaves in the database: its last entry's
	}
	uploadsByID := make(map[string]*pendingUpload)
	var uploadOrder []string
	// Excluded rows, as the batch leaves them, for the routes to match; only
	// built when routes are configured.
	dbOnlyByID := make(map[string]*Log)
	var dbOnlyOrder []string
	// Which history and error columns the batch set for an id, for its route copy.
	historySet := make(map[string]suppliedHistory)
	rowsByID := make(map[string]*Log)
	dbEntries := make([]*Log, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || entry.ID == "" {
			continue
		}
		row, seen := rowsByID[entry.ID]
		if !seen {
			var err error
			row, err = h.inner.FindByID(ctx, entry.ID)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					rowsByID[entry.ID] = nil
					continue
				}
				return err
			}
			rowsByID[entry.ID] = row
		}
		if row == nil {
			continue
		}
		// The entry carries the request's final visibility decision, which may
		// clear a hidden flag the row was saved with before that decision existed.
		hidden := entry.ContentHidden
		if _, excluded := h.excludedRequestTypes[row.Object]; excluded && !hidden {
			dbEntries = append(dbEntries, entry)
			// A copy job reads the primary store on the upload queue ordinary
			// offloads share, so none is built for a type no route can match.
			if h.mirror.mayMatchType(row.Object) {
				merged := dbOnlyByID[entry.ID]
				if merged == nil {
					// Start from the row as the batch has left it so far: a hidden
					// update earlier in the batch is already applied to its tag row.
					base := row
					if pending := uploadsByID[entry.ID]; pending != nil {
						base = pending.tagRow
					}
					// The row was read with its columns parsed; drop them so an
					// update that sets only a serialized column is not reverted when
					// the copy is serialized.
					copied := *base
					clearParsedForCopy(&copied)
					merged = &copied
					dbOnlyByID[entry.ID] = merged
					dbOnlyOrder = append(dbOnlyOrder, entry.ID)
				}
				update := *entry
				if err := update.SerializeFields(); err != nil {
					h.logger.Warn("objectstore mirror: failed to serialize update for log %s: %v", entry.ID, err)
				}
				historySet[entry.ID] = historySet[entry.ID].with(&update)
				// Serialized columns are the only source from here on: a parsed
				// value kept on the merged row would be serialized over a later
				// update that sets only the column.
				clearParsedForCopy(&update)
				overlayUpdateOnCopy(merged, &update)
				merged.ContentHidden = false
			}
			continue
		}
		if err := entry.SerializeFields(); err != nil {
			return fmt.Errorf("logstore: serialize before update: %w", err)
		}
		if h.mirror != nil {
			historySet[entry.ID] = historySet[entry.ID].with(entry)
		}
		// Shallow copies so the caller's entry is preserved on DB failure.
		payloadEntry := *entry
		// The update carries no timestamp; without the row's, the payload would
		// carry the zero time and the merge would overwrite the stored one.
		payloadEntry.Timestamp = row.Timestamp
		payloadEntry.ContentHidden = hidden
		dbEntry := *entry
		dbEntry.ContentHidden = hidden
		prepareDBEntry(&dbEntry, h.excludedPayloadFields)

		upload := uploadsByID[entry.ID]
		if upload == nil {
			tagRow := *row
			// Serialized columns are the only source on this copy: route matching
			// prefers a parsed field, and an update can set just the column.
			clearParsedPayload(&tagRow)
			upload = &pendingUpload{logID: row.ID, timestamp: row.Timestamp, payload: make(map[string]string), tagRow: &tagRow, source: h.rowStore(row.HasObject, row.ObjectStoreID)}
			uploadsByID[entry.ID] = upload
			uploadOrder = append(uploadOrder, entry.ID)
		}
		// Later entries for the same id override earlier ones field by field,
		// matching the order the DB applies them.
		for k, v := range h.extractUploadPayload(&payloadEntry) {
			if v != "" {
				upload.payload[k] = v
			}
		}
		h.moveErrorRawBodiesToObject(&dbEntry, upload.payload)
		if entry.RealtimeInputCorrection != nil {
			var corrections []*RealtimeInputCorrection
			if prior := upload.payload[realtimeInputCorrectionField]; prior != "" {
				if err := sonic.UnmarshalString(prior, &corrections); err != nil {
					return err
				}
			}
			corrections = append(corrections, entry.RealtimeInputCorrection)
			encoded, err := sonic.MarshalString(corrections)
			if err != nil {
				return err
			}
			upload.payload[realtimeInputCorrectionField] = encoded
		}
		// Tags describe the row as the batch leaves it: the selected key, virtual
		// key, routing rule and stream flag only arrive with the completion.
		summary := upload.tagRow.ContentSummary
		overlayNonZeroFields(upload.tagRow, entry)
		clearParsedPayload(upload.tagRow)
		// Two columns do not follow "non-zero wins" in the database update.
		// content_summary is left out of it, so the summary SerializeFields
		// built from this entry alone is not the row's; only a realtime
		// correction replaces it. content_hidden is always written, false too.
		upload.tagRow.ContentSummary = summary
		if entry.RealtimeInputCorrection != nil {
			upload.tagRow.ContentSummary = entry.RealtimeInputCorrection.Summary
		}
		upload.hidden = hidden
		// An excluded row with a visible update in this batch has one row for its
		// route copy: every entry is applied to it in batch order, this one too.
		if merged := dbOnlyByID[entry.ID]; merged != nil {
			overlayUpdateOnCopy(merged, entry)
			clearParsedForCopy(merged)
			merged.ContentHidden = hidden
		}
		dbEntries = append(dbEntries, &dbEntry)
	}
	if len(dbEntries) == 0 {
		return nil
	}
	if err := h.inner.BatchUpdate(ctx, dbEntries); err != nil {
		return err
	}
	for _, id := range uploadOrder {
		u := uploadsByID[id]
		// An excluded row with a visible update gets its one copy from the merged
		// row, queued after this upload; the upload itself copies nothing.
		_, copiedLater := dbOnlyByID[id]
		// Nothing new to offload, but the update can still make the log match a
		// route: copy the stored object merged with the row, without a Put.
		mirrorOnly := false
		if isPayloadEmpty(u.payload) {
			if copiedLater || h.mirror == nil || (!u.tagRow.ContentHidden && len(h.mirror.matching(u.tagRow)) == 0) {
				continue
			}
			mirrorOnly = true
		}
		routeRow := h.routeRow(u.tagRow)
		if copiedLater {
			routeRow = nil
		}
		data, err := sonic.Marshal(u.payload)
		if err != nil {
			h.logger.Warn("objectstore: failed to marshal merge payload for log %s: %v", u.logID, err)
			h.dropLogUpload(routeRow, mapField(u.payload))
			continue
		}
		if u.source == nil {
			// Merging without the stored object would replace its input with the late fields alone.
			h.logger.Warn("%v; late payload fields are not uploaded", unknownStoreError(u.tagRow.ObjectStoreID, u.logID))
			h.dropLogUpload(routeRow, jsonField(data))
			continue
		}
		// The route copy states the visibility the database now holds. tagRow
		// keeps the flag the row was saved with: above, it decides whether
		// matching needs the stored object.
		if routeRow != nil {
			visible := *u.tagRow
			visible.ContentHidden = u.hidden
			routeRow = &visible
		}
		h.submitUpload(&uploadWork{
			logID:      u.logID,
			timestamp:  u.timestamp,
			key:        h.logKey(u.timestamp, u.logID),
			source:     h.remoteSource(u.source),
			sourceKey:  u.source.logKey(u.timestamp, u.logID),
			kind:       uploadKindLogMerge,
			payload:    data,
			tags:       BuildTags(u.tagRow),
			routeRow:   routeRow,
			mirrorOnly: mirrorOnly,
		})
	}
	// Every excluded row's copy goes through its id's upload shard, after the
	// uploads above and after any still queued from an earlier call, and reads
	// the stored object there. Whether the row has content in an object is not
	// decided from the row read above: an upload can finish, and its has_object
	// flip can land, at any point after that read. A row with no object is
	// copied as it is.
	for _, id := range dbOnlyOrder {
		h.mirrorDBRowWithObject(dbOnlyByID[id], historySet[id])
	}
	return nil
}

// mirrorDBRowWithObject hands an updated excluded row to the routes. Part of
// its content may be in a stored object: the row was saved hidden, so
// offloaded, before an update made it visible. The row's fields are laid over
// the stored object, if there is one, and the result is copied; the object
// itself is not rewritten. set names the history columns the batch wrote. A
// copy that cannot be built is counted in droppedUploads.
func (h *HybridLogStore) mirrorDBRowWithObject(row *Log, set suppliedHistory) {
	full := *row
	if err := full.SerializeFields(); err != nil {
		h.logger.Warn("objectstore mirror: failed to serialize log %s: %v", row.ID, err)
		h.dropLogUpload(row, nil)
		return
	}
	// SerializeFields writes these four columns from their source even when
	// the source is empty, which blanks them. The row here holds its columns
	// with their sources cleared (see clearParsedForCopy), so a column whose
	// source is empty keeps the row's value.
	if len(full.AttemptTrailParsed) == 0 {
		full.AttemptTrail = row.AttemptTrail
	}
	if len(full.OverheadBreakdownParsed) == 0 {
		full.OverheadBreakdown = row.OverheadBreakdown
	}
	if len(full.RoutingEnginesUsed) == 0 {
		full.RoutingEnginesUsedStr = row.RoutingEnginesUsedStr
	}
	if len(full.ToolCallNames) == 0 {
		full.ToolCallNamesStr = row.ToolCallNamesStr
	}
	payload := ExtractPayload(&full)
	// A row offloaded before its request type was excluded keeps only the last
	// user message; its object holds the full history. The row's history is
	// laid over the object only when this batch set it, even to the value the
	// row already held. The row's has_object flag is not consulted: an object
	// can exist though every flip failed. With no object at all, the copy takes
	// the history from routeRow instead.
	if !set.input {
		delete(payload, "input_history")
	}
	if !set.responsesInput {
		delete(payload, "responses_input_history")
	}
	// Such a row's error lost its raw bodies to the object. An error this
	// batch did not set reaches the copy through routeRow, where mirrorUpload
	// restores those bodies when the object still holds the same error; laid
	// over the object here, the row's stripped error would replace them first.
	// An error the batch set is laid over the object, bodies and all: the same
	// error can arrive again with a new body.
	if !set.errorDetails {
		delete(payload, "error_details")
	}
	for k, v := range payload {
		if v == "" {
			delete(payload, k)
		}
	}
	data, err := sonic.Marshal(payload)
	if err != nil {
		h.logger.Warn("objectstore mirror: failed to marshal payload for log %s: %v", row.ID, err)
		h.dropLogUpload(&full, mapField(payload))
		return
	}
	h.submitUpload(&uploadWork{
		logID:      full.ID,
		timestamp:  full.Timestamp,
		key:        h.logKey(full.Timestamp, full.ID),
		kind:       uploadKindLogMerge,
		payload:    data,
		tags:       BuildTags(&full),
		routeRow:   &full,
		mirrorOnly: true,
	})
}

// suppliedHistory records which of the serialized columns that a stored
// object can also hold a batch set for a row: the two histories and the error.
type suppliedHistory struct {
	input, responsesInput, errorDetails bool
}

// with adds the columns update sets. update must be serialized.
func (s suppliedHistory) with(update *Log) suppliedHistory {
	s.input = s.input || update.InputHistory != ""
	s.responsesInput = s.responsesInput || update.ResponsesInputHistory != ""
	s.errorDetails = s.errorDetails || update.ErrorDetails != ""
	return s
}

// clearParsedForCopy clears every parsed field SerializeFields would write
// over its column, so a row copy built for routes takes its serialized
// columns as the only source. clearParsedPayload covers the payload fields;
// the rest are columns that stay in the row, which it leaves in place.
func clearParsedForCopy(l *Log) {
	clearParsedPayload(l)
	l.MetadataParsed = nil
	l.AttemptTrailParsed = nil
	l.OverheadBreakdownParsed = nil
	l.BatchDebugParsed = nil
	l.VideoDebugParsed = nil
	l.SafeguardsParsed = nil
	l.BudgetIDsParsed = nil
	l.RateLimitIDsParsed = nil
	l.TeamIDsParsed, l.TeamNamesParsed = nil, nil
	l.CustomerIDsParsed, l.CustomerNamesParsed = nil, nil
	l.BusinessUnitIDsParsed, l.BusinessUnitNamesParsed = nil, nil
}

// overlayUpdateOnCopy applies a serialized update to the row copy built for
// routes, as the database update applies it to the row: non-zero fields win,
// except content_summary. The update leaves that column out, so the summary
// SerializeFields built from the update alone is not the row's; only a
// realtime correction replaces it.
func overlayUpdateOnCopy(row, update *Log) {
	summary := row.ContentSummary
	overlayNonZeroFields(row, update)
	row.ContentSummary = summary
	if update.RealtimeInputCorrection != nil {
		row.ContentSummary = update.RealtimeInputCorrection.Summary
	}
}

// overlayNonZeroFields copies every non-zero field of src onto dst, the same
// semantics the DB update applies (GORM Updates with a struct), so a row
// assembled this way matches what the update leaves in the database.
func overlayNonZeroFields(dst, src *Log) {
	d := reflect.ValueOf(dst).Elem()
	s := reflect.ValueOf(src).Elem()
	for i := 0; i < s.NumField(); i++ {
		field := s.Field(i)
		if field.IsZero() || !d.Field(i).CanSet() {
			continue
		}
		d.Field(i).Set(field)
	}
}

// BulkUpdateCost delegates to the inner store and updates the cost columns
// (total + input/output/additional split) for each (logID -> CostUpdate) pair
// in a single round trip.
func (h *HybridLogStore) BulkUpdateCost(ctx context.Context, updates map[string]CostUpdate) error {
	return h.inner.BulkUpdateCost(ctx, updates)
}

// GetNodeUsageAfter delegates to the inner store and returns usage
// aggregates for the given node since cursor, used by the cluster gossip
// path to ship incremental usage to peers.
func (h *HybridLogStore) GetNodeUsageAfter(ctx context.Context, nodeID string, cursor NodeUsageCursor, windows NodeUsageWindows) (*NodeUsageAggregate, error) {
	return h.inner.GetNodeUsageAfter(ctx, nodeID, cursor, windows)
}

// Flush delegates to the inner store and forces any buffered DB writes since
// the given timestamp to be persisted. Object-store uploads are independently
// queued and not affected.
func (h *HybridLogStore) Flush(ctx context.Context, since time.Time) error {
	return h.inner.Flush(ctx, since)
}

// IsLogEntryPresent delegates to the inner store and reports whether a log
// row with the given ID exists.
func (h *HybridLogStore) IsLogEntryPresent(ctx context.Context, id string) (bool, error) {
	return h.inner.IsLogEntryPresent(ctx, id)
}

// GetDistinctAliases delegates to the inner store and returns distinct alias
// values matching query, capped at limit.
func (h *HybridLogStore) GetDistinctAliases(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctAliases(ctx, limit, query)
}

// GetDistinctModels delegates to the inner store and returns distinct model
// values matching query, capped at limit.
func (h *HybridLogStore) GetDistinctModels(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctModels(ctx, limit, query)
}

// GetDistinctKeyPairs delegates to the inner store and returns distinct
// (idCol, nameCol) pairs matching query, capped at limit. Used to populate
// id/name filters in the UI for virtual keys, providers, etc.
func (h *HybridLogStore) GetDistinctKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error) {
	return h.inner.GetDistinctKeyPairs(ctx, idCol, nameCol, limit, query)
}

// GetDistinctRoutingEngines delegates to the inner store and returns
// distinct routing-engine values matching query, capped at limit.
func (h *HybridLogStore) GetDistinctRoutingEngines(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctRoutingEngines(ctx, limit, query)
}

// GetDistinctToolCallNames delegates to the inner store. tool_call_names is
// not a payload field, so the inner row carries it even when content is offloaded.
func (h *HybridLogStore) GetDistinctToolCallNames(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctToolCallNames(ctx, limit, query)
}

// GetDistinctStopReasons delegates to the inner store and returns distinct
// stop-reason values matching query, capped at limit.
func (h *HybridLogStore) GetDistinctStopReasons(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctStopReasons(ctx, limit, query)
}

// GetDistinctUserAgents delegates to the inner store and returns distinct
// raw User-Agent strings for the logs "App" filter, capped at limit.
func (h *HybridLogStore) GetDistinctUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctUserAgents(ctx, limit, query)
}

// GetDistinctApps delegates to the inner store and returns distinct backend-
// detected app labels from recent logs.
func (h *HybridLogStore) GetDistinctApps(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetDistinctApps(ctx, limit, query)
}

func (h *HybridLogStore) CreateUserAgentMapping(ctx context.Context, mapping *UserAgentMapping) error {
	return h.inner.CreateUserAgentMapping(ctx, mapping)
}

func (h *HybridLogStore) UpdateUserAgentMapping(ctx context.Context, id string, mapping *UserAgentMapping) error {
	return h.inner.UpdateUserAgentMapping(ctx, id, mapping)
}

func (h *HybridLogStore) DeleteUserAgentMapping(ctx context.Context, id string) error {
	return h.inner.DeleteUserAgentMapping(ctx, id)
}

func (h *HybridLogStore) ListUserAgentMappings(ctx context.Context, activeOnly bool) ([]UserAgentMapping, error) {
	return h.inner.ListUserAgentMappings(ctx, activeOnly)
}

// GetDistinctMetadataKeys delegates to the inner store and returns distinct
// metadata keys (and their distinct values) matching query, capped at limit.
func (h *HybridLogStore) GetDistinctMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error) {
	return h.inner.GetDistinctMetadataKeys(ctx, limit, query)
}

// MCP Tool Log analytics methods are delegated directly. Detail/write paths
// below offload full MCP log objects while keeping DB rows lightweight.

// GetMCPHistogram delegates to the inner store and returns an MCP tool-call
// count histogram bucketed by bucketSizeSeconds.
func (h *HybridLogStore) GetMCPHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPHistogramResult, error) {
	return h.inner.GetMCPHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPLatencyHistogram delegates to the inner store.
func (h *HybridLogStore) GetMCPLatencyHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	return h.inner.GetMCPLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPCostHistogram returns the cost histogram for MCP tool logs.
func (h *HybridLogStore) GetMCPCostHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPCostHistogramResult, error) {
	return h.inner.GetMCPCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPTopTools returns the top tools used in MCP tool logs.
func (h *HybridLogStore) GetMCPTopTools(ctx context.Context, filters MCPToolLogSearchFilters, limit int) (*MCPTopToolsResult, error) {
	return h.inner.GetMCPTopTools(ctx, filters, limit)
}

// GetMCPToolCountsByDimension delegates to the inner store and returns each
// entity's distinct tool count.
func (h *HybridLogStore) GetMCPToolCountsByDimension(ctx context.Context, filters MCPToolLogSearchFilters, dimension RankingDimension) (map[string]int, error) {
	return h.inner.GetMCPToolCountsByDimension(ctx, filters, dimension)
}

// applyMCPToolLogUpdate applies the updates from an entry to the target MCPToolLog entry.
func applyMCPToolLogUpdate(target *MCPToolLog, entry any) error {
	switch v := entry.(type) {
	case map[string]interface{}:
		return applyMCPToolLogUpdateMap(target, v)
	case *MCPToolLog:
		if v == nil {
			return nil
		}
		update := *v
		if err := update.SerializeFields(); err != nil {
			return err
		}
		return applyMCPToolLogUpdateStruct(target, &update)
	case MCPToolLog:
		update := v
		if err := update.SerializeFields(); err != nil {
			return err
		}
		return applyMCPToolLogUpdateStruct(target, &update)
	default:
		return nil
	}
}

// applyMCPToolLogUpdateMap applies the updates from a map to the target MCPToolLog entry.
func applyMCPToolLogUpdateMap(target *MCPToolLog, updates map[string]interface{}) error {
	for key, value := range updates {
		switch key {
		case "request_id":
			if v, ok := value.(string); ok {
				target.RequestID = v
			}
		case "llm_request_id":
			if v, ok := value.(string); ok {
				target.LLMRequestID = &v
			}
		case "tool_name":
			if v, ok := value.(string); ok {
				target.ToolName = v
			}
		case "server_label":
			if v, ok := value.(string); ok {
				target.ServerLabel = v
			}
		case "virtual_key_id":
			if v, ok := value.(string); ok {
				target.VirtualKeyID = &v
			}
		case "virtual_key_name":
			if v, ok := value.(string); ok {
				target.VirtualKeyName = &v
			}
		case "arguments":
			if v, ok := value.(string); ok {
				target.Arguments = v
				target.ArgumentsParsed = nil
			}
		case "result":
			if v, ok := value.(string); ok {
				target.Result = v
				target.ResultParsed = nil
			}
		case "error_details":
			if v, ok := value.(string); ok {
				target.ErrorDetails = v
				target.ErrorDetailsParsed = nil
			}
		case "metadata":
			if v, ok := value.(string); ok {
				target.Metadata = v
				target.MetadataParsed = nil
			}
		case "redaction_mapping":
			if v, ok := value.(string); ok {
				target.RedactionMapping = v
			}
		case "latency":
			if v, ok := numericToFloat64(value); ok {
				target.Latency = &v
			}
		case "cost":
			if v, ok := numericToFloat64(value); ok {
				target.Cost = &v
			}
		case "status":
			if v, ok := value.(string); ok {
				target.Status = v
			}
		case "app", "team_id", "team_name", "customer_id", "customer_name", "user_id", "user_name",
			"business_unit_id", "business_unit_name", "project_id", "project_name":
			if v, ok := stringUpdate(value); ok {
				*mcpToolLogAttributionColumn(target, key) = v
			}
		}
	}
	return target.DeserializeFields()
}

// mcpToolLogAttributionColumn returns the nullable attribution column an update names; the caller has
// matched the name already.
func mcpToolLogAttributionColumn(target *MCPToolLog, column string) **string {
	switch column {
	case "app":
		return &target.App
	case "team_id":
		return &target.TeamID
	case "team_name":
		return &target.TeamName
	case "customer_id":
		return &target.CustomerID
	case "customer_name":
		return &target.CustomerName
	case "user_id":
		return &target.UserID
	case "user_name":
		return &target.UserName
	case "business_unit_id":
		return &target.BusinessUnitID
	case "business_unit_name":
		return &target.BusinessUnitName
	case "project_id":
		return &target.ProjectID
	default:
		return &target.ProjectName
	}
}

// mcpToolLogAttributionUpdates lists the attribution columns a struct update sets, with their values.
func mcpToolLogAttributionUpdates(update *MCPToolLog) map[string]*string {
	out := map[string]*string{}
	for column, v := range map[string]*string{
		"app": update.App, "team_id": update.TeamID, "team_name": update.TeamName,
		"customer_id": update.CustomerID, "customer_name": update.CustomerName,
		"user_id": update.UserID, "user_name": update.UserName,
		"business_unit_id": update.BusinessUnitID, "business_unit_name": update.BusinessUnitName,
		"project_id": update.ProjectID, "project_name": update.ProjectName,
	} {
		if v != nil {
			out[column] = v
		}
	}
	return out
}

// applyMCPToolLogUpdateStruct applies the updates from a MCPToolLog struct to the target MCPToolLog entry.
func applyMCPToolLogUpdateStruct(target *MCPToolLog, update *MCPToolLog) error {
	if update.RequestID != "" {
		target.RequestID = update.RequestID
	}
	if update.LLMRequestID != nil {
		target.LLMRequestID = update.LLMRequestID
	}
	if !update.Timestamp.IsZero() {
		target.Timestamp = update.Timestamp
	}
	if update.ToolName != "" {
		target.ToolName = update.ToolName
	}
	if update.ServerLabel != "" {
		target.ServerLabel = update.ServerLabel
	}
	if update.VirtualKeyID != nil {
		target.VirtualKeyID = update.VirtualKeyID
	}
	if update.VirtualKeyName != nil {
		target.VirtualKeyName = update.VirtualKeyName
	}
	for column, v := range mcpToolLogAttributionUpdates(update) {
		*mcpToolLogAttributionColumn(target, column) = v
	}
	if update.Arguments != "" {
		target.Arguments = update.Arguments
		target.ArgumentsParsed = nil
	}
	if update.Result != "" {
		target.Result = update.Result
		target.ResultParsed = nil
	}
	if update.ErrorDetails != "" {
		target.ErrorDetails = update.ErrorDetails
		target.ErrorDetailsParsed = nil
	}
	if update.Latency != nil {
		target.Latency = update.Latency
	}
	if update.Cost != nil {
		target.Cost = update.Cost
	}
	if update.Status != "" {
		target.Status = update.Status
	}
	if update.Metadata != "" {
		target.Metadata = update.Metadata
		target.MetadataParsed = nil
	}
	if update.RedactionMapping != "" {
		target.RedactionMapping = update.RedactionMapping
	}
	if !update.CreatedAt.IsZero() {
		target.CreatedAt = update.CreatedAt
	}
	return target.DeserializeFields()
}

// prepareMCPToolLogDBUpdates prepares a map of DB updates from a MCPToolLog entry.
func prepareMCPToolLogDBUpdates(entry any) (map[string]any, error) {
	switch v := entry.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for key, value := range v {
			switch key {
			case "has_object":
				continue
			case "result", "error_details":
				out[key] = ""
			case "arguments":
				if s, ok := value.(string); ok {
					out[key] = marshalMCPPreviewString(truncateRunes(s, maxMCPToolInputPreviewRunes))
				}
			default:
				out[key] = value
			}
		}
		return out, nil
	case *MCPToolLog:
		if v == nil {
			return nil, nil
		}
		return prepareMCPToolLogDBUpdatesFromStruct(*v)
	case MCPToolLog:
		return prepareMCPToolLogDBUpdatesFromStruct(v)
	default:
		return nil, nil
	}
}

// prepareMCPToolLogDBUpdatesFromStruct prepares a map of DB updates from a MCPToolLog struct.
func prepareMCPToolLogDBUpdatesFromStruct(update MCPToolLog) (map[string]any, error) {
	if err := update.SerializeFields(); err != nil {
		return nil, err
	}
	PrepareMCPToolDBEntry(&update)
	out := make(map[string]any)
	if update.RequestID != "" {
		out["request_id"] = update.RequestID
	}
	if update.LLMRequestID != nil {
		out["llm_request_id"] = *update.LLMRequestID
	}
	if !update.Timestamp.IsZero() {
		out["timestamp"] = update.Timestamp
	}
	if update.ToolName != "" {
		out["tool_name"] = update.ToolName
	}
	if update.ServerLabel != "" {
		out["server_label"] = update.ServerLabel
	}
	if update.VirtualKeyID != nil {
		out["virtual_key_id"] = *update.VirtualKeyID
	}
	if update.VirtualKeyName != nil {
		out["virtual_key_name"] = *update.VirtualKeyName
	}
	for column, v := range mcpToolLogAttributionUpdates(&update) {
		out[column] = *v
	}
	if update.Arguments != "" {
		out["arguments"] = update.Arguments
	}
	if update.Latency != nil {
		out["latency"] = *update.Latency
	}
	if update.Cost != nil {
		out["cost"] = *update.Cost
	}
	if update.Status != "" {
		out["status"] = update.Status
	}
	if update.Metadata != "" {
		out["metadata"] = update.Metadata
	}
	if update.RedactionMapping != "" {
		out["redaction_mapping"] = update.RedactionMapping
	}
	if !update.CreatedAt.IsZero() {
		out["created_at"] = update.CreatedAt
	}
	return out, nil
}

// numericToFloat64 converts a numeric value to a float64, returning the value and a success flag.
func numericToFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	default:
		return 0, false
	}
}

// marshalMCPPreviewString marshals a string into a JSON string for use as an MCP preview field.
func marshalMCPPreviewString(s string) string {
	data, err := sonic.Marshal(s)
	if err != nil {
		return ""
	}
	return string(data)
}

// CreateMCPToolLog creates a new MCP tool log in the DB and enqueues it for offload to object storage.
func (h *HybridLogStore) CreateMCPToolLog(ctx context.Context, entry *MCPToolLog) error {
	if entry != nil {
		defaultLogTimestamp(&entry.Timestamp)
	}
	payload, err := MarshalMCPToolLogPayload(entry)
	if err != nil {
		return fmt.Errorf("logstore: serialize MCP tool log before offload: %w", err)
	}
	tags := BuildMCPToolTags(entry)

	dbEntry := *entry
	PrepareMCPToolDBEntry(&dbEntry)
	if err := h.inner.CreateMCPToolLog(ctx, &dbEntry); err != nil {
		return err
	}
	h.enqueueRawUpload(entry.ID, entry.Timestamp, h.mcpToolKey(entry.Timestamp, entry.ID), uploadKindMCP, entry.Status, payload, tags)
	return nil
}

// BatchCreateMCPToolLogsIfNotExists creates MCP tool logs in the DB and enqueues them for offload to object storage, if they do not already exist.
func (h *HybridLogStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*MCPToolLog) error {
	for _, entry := range entries {
		if entry != nil {
			defaultLogTimestamp(&entry.Timestamp)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	type pendingUpload struct {
		logID     string
		timestamp time.Time
		status    string
		payload   []byte
		tags      map[string]string
	}
	var uploads []pendingUpload

	dbEntries := make([]*MCPToolLog, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		payload, err := MarshalMCPToolLogPayload(entry)
		if err != nil {
			return fmt.Errorf("logstore: serialize MCP tool log before offload: %w", err)
		}
		dbEntry := *entry
		PrepareMCPToolDBEntry(&dbEntry)
		dbEntries = append(dbEntries, &dbEntry)
		uploads = append(uploads, pendingUpload{
			logID:     entry.ID,
			timestamp: entry.Timestamp,
			status:    entry.Status,
			payload:   payload,
			tags:      BuildMCPToolTags(entry),
		})
	}

	if len(dbEntries) == 0 {
		return nil
	}
	if err := h.inner.BatchCreateMCPToolLogsIfNotExists(ctx, dbEntries); err != nil {
		return err
	}

	for _, u := range uploads {
		h.enqueueRawUpload(u.logID, u.timestamp, h.mcpToolKey(u.timestamp, u.logID), uploadKindMCP, u.status, u.payload, u.tags)
	}
	return nil
}

// FindMCPToolLog finds an MCP tool log by its ID and hydrates it with any associated object storage data.
func (h *HybridLogStore) FindMCPToolLog(ctx context.Context, id string) (*MCPToolLog, error) {
	log, err := h.inner.FindMCPToolLog(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := h.hydrateMCPToolLog(ctx, log); err != nil {
		h.logger.Warn("%v", err)
	}
	return log, nil
}

// UpdateMCPToolLog updates an existing MCP tool log with the given ID using the provided entry data.
func (h *HybridLogStore) UpdateMCPToolLog(ctx context.Context, id string, entry any) error {
	current, err := h.inner.FindMCPToolLog(ctx, id)
	if err != nil {
		return err
	}
	foundKey, source, err := h.hydrateMCPToolLogFromObjectKey(ctx, current)
	if err != nil {
		return err
	}
	if err := applyMCPToolLogUpdate(current, entry); err != nil {
		return err
	}

	dbUpdates, err := prepareMCPToolLogDBUpdates(entry)
	if err != nil {
		return err
	}
	if len(dbUpdates) > 0 {
		if err := h.inner.UpdateMCPToolLog(ctx, id, dbUpdates); err != nil {
			return err
		}
	}

	payload, err := MarshalMCPToolLogPayload(current)
	if err != nil {
		return fmt.Errorf("logstore: serialize MCP tool log update before offload: %w", err)
	}
	key := h.mcpToolKey(current.Timestamp, current.ID)
	staleKey := ""
	if foundKey != key || h.remoteSource(source) != nil {
		staleKey = foundKey
	}
	h.enqueueReplacingUpload(current.ID, current.Timestamp, key, staleKey, source, "", uploadKindMCP, current.Status, payload, BuildMCPToolTags(current))
	return nil
}

func (h *HybridLogStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*AgentLog) ([]string, error) {
	for _, entry := range entries {
		if entry != nil {
			defaultLogTimestamp(&entry.Timestamp)
		}
	}
	type pendingUpload struct {
		id        string
		timestamp time.Time
		status    string
		key       string
		payload   []byte
		tags      map[string]string
	}
	dbEntries := make([]*AgentLog, 0, len(entries))
	uploads := make([]pendingUpload, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if _, ok := seen[entry.ID]; ok {
			continue
		}
		seen[entry.ID] = struct{}{}
		dbEntry := *entry
		if AgentLogHasPayload(entry) {
			key := h.agentLogKey(entry.Timestamp, entry.ID)
			payload, err := MarshalAgentLogPayload(entry)
			if err != nil {
				return nil, fmt.Errorf("logstore: serialize A2A log before offload: %w", err)
			}
			PrepareAgentLogDBEntry(&dbEntry, key)
			uploads = append(uploads, pendingUpload{
				id: entry.ID, timestamp: entry.Timestamp, status: entry.Status,
				key: key, payload: payload, tags: BuildAgentLogTags(entry),
			})
		}
		dbEntries = append(dbEntries, &dbEntry)
	}
	if len(dbEntries) == 0 {
		return nil, nil
	}
	insertedIDs, err := h.inner.BatchCreateAgentLogsIfNotExists(ctx, dbEntries)
	if err != nil {
		return nil, err
	}
	inserted := make(map[string]struct{}, len(insertedIDs))
	for _, id := range insertedIDs {
		inserted[id] = struct{}{}
	}
	for _, upload := range uploads {
		if _, ok := inserted[upload.id]; !ok {
			continue
		}
		h.enqueueRawUpload(upload.id, upload.timestamp, upload.key, uploadKindAgent, upload.status, upload.payload, upload.tags)
	}
	return insertedIDs, nil
}

func (h *HybridLogStore) ReconcileAgentCorrelation(ctx context.Context, entries []*AgentLog) error {
	return h.inner.ReconcileAgentCorrelation(ctx, entries)
}

func (h *HybridLogStore) FindAgentLog(ctx context.Context, id string) (*AgentLog, error) {
	entry, err := h.inner.FindAgentLog(ctx, id)
	if err != nil {
		return nil, err
	}
	h.hydrateAgentLog(ctx, entry)
	return entry, nil
}

func (h *HybridLogStore) FindAgentLogsForDeletion(ctx context.Context, ids []string) ([]*AgentLog, error) {
	return h.inner.FindAgentLogsForDeletion(ctx, ids)
}

func (h *HybridLogStore) ListAgentLogHistory(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogHistoryResult, error) {
	return h.inner.ListAgentLogHistory(ctx, filter, pagination)
}

// ListAgentLogOperations hydrates payload objects for the bounded operation page.
func (h *HybridLogStore) ListAgentLogOperations(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogOperationResult, error) {
	result, err := h.inner.ListAgentLogOperations(ctx, filter, pagination)
	if err != nil {
		return nil, err
	}
	for i := range result.Logs {
		h.hydrateAgentLogDetail(ctx, &result.Logs[i].AgentLogDetail)
		for j := range result.Logs[i].Events {
			h.hydrateAgentLogDetail(ctx, &result.Logs[i].Events[j])
		}
	}
	return result, nil
}

// FindAgentLogOperation hydrates the request and correlated event payload objects.
func (h *HybridLogStore) FindAgentLogOperation(ctx context.Context, id string) (*AgentLogOperation, error) {
	operation, err := h.inner.FindAgentLogOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	h.hydrateAgentLogDetail(ctx, &operation.AgentLogDetail)
	for i := range operation.Events {
		h.hydrateAgentLogDetail(ctx, &operation.Events[i])
	}
	return operation, nil
}

// hydrateAgentLogDetail hydrates one public detail through the existing Agent log object path.
func (h *HybridLogStore) hydrateAgentLogDetail(ctx context.Context, detail *AgentLogDetail) {
	if !detail.hasObject || detail.contentHidden {
		return
	}
	entry := &AgentLog{ID: detail.ID, Timestamp: detail.Timestamp, HasObject: detail.hasObject, ContentHidden: detail.contentHidden, PayloadReference: detail.payloadReference, ObjectStoreID: detail.objectStoreID}
	h.hydrateAgentLog(ctx, entry)
	detail.RawRequest, detail.RawResponse = entry.RawRequest, entry.RawResponse
	detail.RequestBody = entry.RequestBody
	detail.ResponseBody = entry.ResponseBody
	detail.EventBody = entry.EventBody
}

func (h *HybridLogStore) hydrateAgentLog(ctx context.Context, entry *AgentLog) {
	if entry == nil || !entry.HasObject || entry.ContentHidden {
		return
	}
	store := h.storeFor(entry.ObjectStoreID)
	if store == nil {
		h.logger.Warn("%v", unknownStoreError(entry.ObjectStoreID, entry.ID))
		return
	}
	data, _, err := store.getPayload(ctx, agentObjectKey(store, entry))
	if err != nil {
		h.logger.Warn("objectstore: failed to hydrate A2A log %s: %v", entry.ID, err)
		return
	}
	if err := MergeAgentLogPayloadFromJSON(entry, data); err != nil {
		h.logger.Warn("objectstore: failed to merge A2A log %s: %v", entry.ID, err)
	}
}

func (h *HybridLogStore) GetAgentLogStats(ctx context.Context, filter AgentLogHistoryFilter) (*AgentLogStats, error) {
	return h.inner.GetAgentLogStats(ctx, filter)
}

// GetAgentTopAgents delegates to the database store; the ranking uses only
// database-resident columns.
func (h *HybridLogStore) GetAgentTopAgents(ctx context.Context, filter AgentLogHistoryFilter, limit int) (*AgentTopAgentsResult, error) {
	return h.inner.GetAgentTopAgents(ctx, filter, limit)
}

func (h *HybridLogStore) GetAgentFilterData(ctx context.Context, dimensions []string, limit int, query string) (*AgentFilterData, error) {
	return h.inner.GetAgentFilterData(ctx, dimensions, limit, query)
}

func (h *HybridLogStore) GetAgentHistogram(ctx context.Context, filter AgentLogHistoryFilter, bucketSizeSeconds int64) (*AgentHistogramResult, error) {
	return h.inner.GetAgentHistogram(ctx, filter, bucketSizeSeconds)
}

// agentObjectKey is the key of entry's object in store: the reference the row holds, else the default key.
func agentObjectKey(store *objectTarget, entry *AgentLog) string {
	if entry.PayloadReference != nil && *entry.PayloadReference != "" {
		return *entry.PayloadReference
	}
	return store.agentLogKey(entry.Timestamp, entry.ID)
}

func (h *HybridLogStore) hydrateAgentLogFromObject(ctx context.Context, entry *AgentLog) error {
	if entry == nil {
		return nil
	}
	store := h.rowStore(entry.HasObject, entry.ObjectStoreID)
	if store == nil {
		return unknownStoreError(entry.ObjectStoreID, entry.ID)
	}
	data, _, err := store.getPayload(ctx, agentObjectKey(store, entry))
	if err != nil {
		return fmt.Errorf("objectstore: fetch Agent log payload for %s: %w", entry.ID, err)
	}
	if err := MergeAgentLogPayloadFromJSON(entry, data); err != nil {
		return fmt.Errorf("objectstore: merge Agent log payload for %s: %w", entry.ID, err)
	}
	return nil
}

func applyAgentLogBodyUpdate(entry *AgentLog, field string, value any) error {
	var body *string
	switch value := value.(type) {
	case nil:
	case string:
		body = &value
	case *string:
		body = value
	default:
		return fmt.Errorf("logstore: unsupported %s update type %T", field, value)
	}
	switch field {
	case "request_body":
		entry.RequestBody = body
	case "response_body":
		entry.ResponseBody = body
	case "event_body":
		entry.EventBody = body
	case "raw_request":
		entry.RawRequest = body
	case "raw_response":
		entry.RawResponse = body
	}
	return nil
}

func (h *HybridLogStore) UpdateAgentLog(ctx context.Context, id string, entry any) error {
	updates, ok := entry.(map[string]interface{})
	if !ok {
		return h.inner.UpdateAgentLog(ctx, id, entry)
	}
	payloadUpdate := false
	for _, field := range []string{"request_body", "response_body", "event_body", "raw_request", "raw_response"} {
		if _, ok := updates[field]; ok {
			payloadUpdate = true
			break
		}
	}
	if !payloadUpdate {
		return h.inner.UpdateAgentLog(ctx, id, entry)
	}

	current, err := h.inner.FindAgentLog(ctx, id)
	if err != nil {
		return err
	}
	// The payload written below carries every body, so the ones this update does
	// not touch must come from the object, not the row's previews. Each update
	// writes a new object, so the object the row references holds exactly the
	// version the row describes, and only if that version's upload succeeded:
	// with has_object still false it can be there with its flip queued, or
	// missing because the upload failed or has not run, in which case the row
	// is all there is.
	if current.HasObject {
		if err := h.hydrateAgentLogFromObject(ctx, current); err != nil {
			return err
		}
	} else if current.PayloadReference != nil && *current.PayloadReference != "" {
		if err := h.hydrateAgentLogFromObject(ctx, current); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			return err
		}
	}

	dbUpdates := make(map[string]interface{}, len(updates)+1)
	for field, value := range updates {
		switch field {
		case "request_body", "response_body", "event_body", "raw_request", "raw_response":
			if err := applyAgentLogBodyUpdate(current, field, value); err != nil {
				return err
			}
		default:
			dbUpdates[field] = value
		}
	}
	applyAgentTagUpdates(current, dbUpdates)
	previousStore := h.rowStore(current.HasObject, current.ObjectStoreID)
	key := h.agentLogRevisionKey(current.Timestamp, current.ID)
	payload, err := MarshalAgentLogPayload(current)
	if err != nil {
		return fmt.Errorf("logstore: serialize Agent log update before offload: %w", err)
	}
	dbEntry := *current
	PrepareAgentLogDBEntry(&dbEntry, key)
	dbUpdates["request_body"] = dbEntry.RequestBody
	dbUpdates["response_body"] = dbEntry.ResponseBody
	dbUpdates["event_body"] = dbEntry.EventBody
	dbUpdates["raw_request"] = dbEntry.RawRequest
	dbUpdates["raw_response"] = dbEntry.RawResponse
	dbUpdates["payload_reference"] = dbEntry.PayloadReference
	dbUpdates["has_object"] = false
	dbUpdates["object_store_id"] = nil // the new revision is uploaded locally; its flip records this store
	if err := h.inner.UpdateAgentLog(ctx, id, dbUpdates); err != nil {
		return err
	}
	// The row now references key, so the previous object is unreferenced. A
	// queued upload or flip for it sees the new reference and stands down.
	if previousStore != nil {
		previousStore.deleteObject(h.logger, agentObjectKey(previousStore, current), current.ID)
	}
	h.enqueueRawUpload(current.ID, current.Timestamp, key, uploadKindAgent, current.Status, payload, BuildAgentLogTags(current))
	return nil
}

func (h *HybridLogStore) FlushAgentLogs(ctx context.Context, since time.Time) error {
	// Time-based row cleanup intentionally leaves objects to the bucket lifecycle
	// policy, which must expire the A2A prefix on the same retention schedule.
	return h.inner.FlushAgentLogs(ctx, since)
}

// DeleteAgentLogs deletes the identified Agent log rows, correlated stream-event
// rows, and every offloaded object belonging to those rows.
func (h *HybridLogStore) DeleteAgentLogs(ctx context.Context, ids []string) error {
	entries, err := h.inner.FindAgentLogsForDeletion(ctx, ids)
	if err != nil {
		return err
	}
	keys := objectKeysByStore{}
	for _, entry := range entries {
		h.addKeys(keys, flaggedStoreID(entry.HasObject, entry.ObjectStoreID), entry.ID, func(t *objectTarget) string { return agentObjectKey(t, entry) })
	}
	if err := h.inner.DeleteAgentLogs(ctx, ids); err != nil {
		return err
	}
	h.deleteKeys(ctx, keys, "A2A log")
	return nil
}

// SearchMCPToolLogs searches for MCP tool logs that match the given filters and returns the results.
func (h *HybridLogStore) SearchMCPToolLogs(ctx context.Context, filters MCPToolLogSearchFilters, pagination PaginationOptions) (*MCPToolLogSearchResult, error) {
	return h.inner.SearchMCPToolLogs(ctx, filters, pagination)
}

// GetMCPToolLogStats returns statistics about MCP tool logs that match the given filters.
func (h *HybridLogStore) GetMCPToolLogStats(ctx context.Context, filters MCPToolLogSearchFilters) (*MCPToolLogStats, error) {
	return h.inner.GetMCPToolLogStats(ctx, filters)
}

// HasMCPToolLogs returns whether there are any MCP tool logs in the store.
func (h *HybridLogStore) HasMCPToolLogs(ctx context.Context) (bool, error) {
	return h.inner.HasMCPToolLogs(ctx)
}

// DeleteMCPToolLogs deletes MCP tool logs with the given IDs, including any associated object storage objects.
func (h *HybridLogStore) DeleteMCPToolLogs(ctx context.Context, ids []string) error {
	keys := objectKeysByStore{}
	for _, id := range ids {
		log, findErr := h.inner.FindMCPToolLog(ctx, id)
		if findErr != nil && !errors.Is(findErr, ErrNotFound) {
			return findErr
		}
		if log != nil {
			h.addKeys(keys, flaggedStoreID(log.HasObject, log.ObjectStoreID), log.ID, func(t *objectTarget) string { return t.mcpToolKey(log.Timestamp, log.ID) })
		}
	}
	if err := h.inner.DeleteMCPToolLogs(ctx, ids); err != nil {
		return err
	}
	h.deleteKeys(ctx, keys, "MCP tool log")
	return nil
}

// FlushMCPToolLogs flushes MCP tool logs that are older than the given time.
func (h *HybridLogStore) FlushMCPToolLogs(ctx context.Context, since time.Time) error {
	return h.inner.FlushMCPToolLogs(ctx, since)
}

// GetAvailableToolNames returns a list of tool names that match the given query.
func (h *HybridLogStore) GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetAvailableToolNames(ctx, limit, query)
}

// GetAvailableMCPUserAgents returns distinct raw User-Agent strings from MCP tool logs.
func (h *HybridLogStore) GetAvailableMCPUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetAvailableMCPUserAgents(ctx, limit, query)
}

// GetAvailableMCPApps delegates to the inner store and returns distinct backend-
// detected app labels from MCP tool logs.
func (h *HybridLogStore) GetAvailableMCPApps(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetAvailableMCPApps(ctx, limit, query)
}

// GetAvailableServerLabels returns a list of server labels that match the given query.
func (h *HybridLogStore) GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error) {
	return h.inner.GetAvailableServerLabels(ctx, limit, query)
}

// GetAvailableMCPVirtualKeys returns a list of MCP tool log virtual keys that match the given query.
func (h *HybridLogStore) GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]MCPToolLog, error) {
	return h.inner.GetAvailableMCPVirtualKeys(ctx, limit, query)
}

// GetDistinctMCPKeyPairs delegates to the inner store.
func (h *HybridLogStore) GetDistinctMCPKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error) {
	return h.inner.GetDistinctMCPKeyPairs(ctx, idCol, nameCol, limit, query)
}

// Async Job methods — delegated directly.

// CreateAsyncJob creates a new async job.
func (h *HybridLogStore) CreateAsyncJob(ctx context.Context, job *AsyncJob) error {
	return h.inner.CreateAsyncJob(ctx, job)
}

// FindAsyncJobByID finds an async job by its ID.
func (h *HybridLogStore) FindAsyncJobByID(ctx context.Context, id string) (*AsyncJob, error) {
	return h.inner.FindAsyncJobByID(ctx, id)
}

// UpdateAsyncJob updates an async job with the given ID using the provided updates.
func (h *HybridLogStore) UpdateAsyncJob(ctx context.Context, id string, updates map[string]interface{}) error {
	return h.inner.UpdateAsyncJob(ctx, id, updates)
}

// DeleteExpiredAsyncJobs deletes async jobs that have not been updated since the given time.
func (h *HybridLogStore) DeleteExpiredAsyncJobs(ctx context.Context) (int64, error) {
	return h.inner.DeleteExpiredAsyncJobs(ctx)
}

// DeleteStaleAsyncJobs deletes async jobs that have not been updated since the given time.
func (h *HybridLogStore) DeleteStaleAsyncJobs(ctx context.Context, staleSince time.Time) (int64, error) {
	return h.inner.DeleteStaleAsyncJobs(ctx, staleSince)
}

// Webhook Delivery methods — delegated directly; delivery history rows are
// metadata-only and never carry offloadable payloads.

// CreateWebhookDelivery appends one webhook delivery attempt record.
func (h *HybridLogStore) CreateWebhookDelivery(ctx context.Context, delivery *WebhookDelivery) error {
	return h.inner.CreateWebhookDelivery(ctx, delivery)
}

// FindWebhookDeliveryByID retrieves a webhook delivery attempt by its ID.
func (h *HybridLogStore) FindWebhookDeliveryByID(ctx context.Context, id string) (*WebhookDelivery, error) {
	return h.inner.FindWebhookDeliveryByID(ctx, id)
}

// SearchWebhookDeliveries returns one page of matching delivery history.
func (h *HybridLogStore) SearchWebhookDeliveries(ctx context.Context, filters *WebhookDeliverySearchFilters, pagination PaginationOptions) (*WebhookDeliverySearchResult, error) {
	return h.inner.SearchWebhookDeliveries(ctx, filters, pagination)
}

// DeleteExpiredWebhookDeliveries deletes delivery history whose expiry has passed.
func (h *HybridLogStore) DeleteExpiredWebhookDeliveries(ctx context.Context) (int64, error) {
	return h.inner.DeleteExpiredWebhookDeliveries(ctx)
}

// Warp conversation methods - delegated directly. Transcripts are stored whole
// in the database and never offloaded: they are small, they are read as a unit
// when a thread is reopened, and an object-store round trip per message would
// make opening a saved chat slower than having asked the question again.

// ListWarpConversations returns an owner's threads, most recent first.
func (h *HybridLogStore) ListWarpConversations(ctx context.Context, ownerID string, limit int) ([]WarpConversation, error) {
	return h.inner.ListWarpConversations(ctx, ownerID, limit)
}

// GetWarpConversation returns one thread with its messages in order.
func (h *HybridLogStore) GetWarpConversation(ctx context.Context, ownerID, id string) (*WarpConversation, error) {
	return h.inner.GetWarpConversation(ctx, ownerID, id)
}

// CreateWarpConversation starts a thread.
func (h *HybridLogStore) CreateWarpConversation(ctx context.Context, conversation *WarpConversation) error {
	return h.inner.CreateWarpConversation(ctx, conversation)
}

// AppendWarpMessages adds turns to a thread and bumps its updated time.
func (h *HybridLogStore) AppendWarpMessages(ctx context.Context, ownerID, conversationID string, messages []WarpMessage) error {
	return h.inner.AppendWarpMessages(ctx, ownerID, conversationID, messages)
}

// DeleteWarpConversation removes a thread and its messages.
func (h *HybridLogStore) DeleteWarpConversation(ctx context.Context, ownerID, id string) error {
	return h.inner.DeleteWarpConversation(ctx, ownerID, id)
}

// SetDistributedLocker hands the locker to the inner store when it has use for
// one (ClickHouse); the SQL stores serialize with row locks instead.
func (h *HybridLogStore) SetDistributedLocker(locker DistributedLocker) {
	if lockable, ok := h.inner.(interface{ SetDistributedLocker(DistributedLocker) }); ok {
		lockable.SetDistributedLocker(locker)
	}
}

// SwapWarpQuestion replaces one message's stored question only if it still holds expected.
func (h *HybridLogStore) SwapWarpQuestion(ctx context.Context, ownerID, conversationID, messageID, expected, replacement string) (bool, error) {
	return h.inner.SwapWarpQuestion(ctx, ownerID, conversationID, messageID, expected, replacement)
}

// DeleteWarpConversationIfEmpty removes a thread only if it has no messages.
func (h *HybridLogStore) DeleteWarpConversationIfEmpty(ctx context.Context, ownerID, id string) (bool, error) {
	return h.inner.DeleteWarpConversationIfEmpty(ctx, ownerID, id)
}

// PruneWarpConversations drops an owner's oldest threads beyond keep.
func (h *HybridLogStore) PruneWarpConversations(ctx context.Context, ownerID string, keep int) (int64, error) {
	return h.inner.PruneWarpConversations(ctx, ownerID, keep)
}

// DeleteWarpConversationsOlderThan drops threads last touched before the cutoff,
// across all owners, one bounded batch per call - callers loop until a call
// returns zero.
func (h *HybridLogStore) DeleteWarpConversationsOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	return h.inner.DeleteWarpConversationsOlderThan(ctx, cutoff)
}

// CountWarpMessages returns message counts for the given threads in one query.
func (h *HybridLogStore) CountWarpMessages(ctx context.Context, conversationIDs []string) (map[string]int, error) {
	return h.inner.CountWarpMessages(ctx, conversationIDs)
}

// SumWarpMessageUsage returns each thread's total tokens and cost in one query.
func (h *HybridLogStore) SumWarpMessageUsage(ctx context.Context, conversationIDs []string) (map[string]WarpUsageTotals, error) {
	return h.inner.SumWarpMessageUsage(ctx, conversationIDs)
}

// Warp topic methods - delegated directly. Topics, assignments and the
// unmatched pool are small rows with no payload to offload, and the log
// columns ListLogsForWarpTopics reads are the ones that stay in the database.

// UpsertWarpTopics writes topics whole.
func (h *HybridLogStore) UpsertWarpTopics(ctx context.Context, topics []WarpTopic) error {
	return h.inner.UpsertWarpTopics(ctx, topics)
}

// ListWarpTopics returns the selected topics, oldest first.
func (h *HybridLogStore) ListWarpTopics(ctx context.Context, filter WarpTopicFilter) ([]WarpTopic, error) {
	return h.inner.ListWarpTopics(ctx, filter)
}

// UpsertWarpTopicAssignments writes one row per request.
func (h *HybridLogStore) UpsertWarpTopicAssignments(ctx context.Context, assignments []WarpTopicAssignment) error {
	return h.inner.UpsertWarpTopicAssignments(ctx, assignments)
}

// DeleteWarpTopicAssignmentsUnmatchedSince removes the rows filed under no
// topic at or after since.
func (h *HybridLogStore) DeleteWarpTopicAssignmentsUnmatchedSince(ctx context.Context, since time.Time) error {
	return h.inner.DeleteWarpTopicAssignmentsUnmatchedSince(ctx, since)
}

// DeleteWarpTopicAssignments removes the given requests' assignments.
func (h *HybridLogStore) DeleteWarpTopicAssignments(ctx context.Context, logIDs []string) error {
	return h.inner.DeleteWarpTopicAssignments(ctx, logIDs)
}

// SummarizeWarpTopicAssignments adds up the selected assignments per topic.
func (h *HybridLogStore) SummarizeWarpTopicAssignments(ctx context.Context, filter WarpTopicAssignmentFilter) ([]WarpTopicUsage, error) {
	return h.inner.SummarizeWarpTopicAssignments(ctx, filter)
}

// ListWarpTopicAssignments returns the selected assignments newest first.
func (h *HybridLogStore) ListWarpTopicAssignments(ctx context.Context, filter WarpTopicAssignmentFilter, limit int) ([]WarpTopicAssignment, error) {
	return h.inner.ListWarpTopicAssignments(ctx, filter, limit)
}

// BucketWarpTopicAssignments adds up the selected assignments per topic and
// per bucket.
func (h *HybridLogStore) BucketWarpTopicAssignments(ctx context.Context, filter WarpTopicAssignmentFilter, bucketSizeSeconds int64) ([]WarpTopicBucket, error) {
	return h.inner.BucketWarpTopicAssignments(ctx, filter, bucketSizeSeconds)
}

// DeleteWarpTopicAssignmentsBatch deletes expired assignments in batches.
func (h *HybridLogStore) DeleteWarpTopicAssignmentsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	return h.inner.DeleteWarpTopicAssignmentsBatch(ctx, cutoff, batchSize)
}

// AddWarpTopicUnmatched puts requests in the unmatched pool.
func (h *HybridLogStore) AddWarpTopicUnmatched(ctx context.Context, rows []WarpTopicUnmatched) error {
	return h.inner.AddWarpTopicUnmatched(ctx, rows)
}

// ListWarpTopicUnmatched returns the pool for one embedding model.
func (h *HybridLogStore) ListWarpTopicUnmatched(ctx context.Context, embeddingSignature string, limit int) ([]WarpTopicUnmatched, error) {
	return h.inner.ListWarpTopicUnmatched(ctx, embeddingSignature, limit)
}

// CountWarpTopicUnmatched reports the pool's size for one embedding model.
func (h *HybridLogStore) CountWarpTopicUnmatched(ctx context.Context, embeddingSignature string) (int64, error) {
	return h.inner.CountWarpTopicUnmatched(ctx, embeddingSignature)
}

// DeleteWarpTopicUnmatched removes requests from the pool.
func (h *HybridLogStore) DeleteWarpTopicUnmatched(ctx context.Context, logIDs []string) error {
	return h.inner.DeleteWarpTopicUnmatched(ctx, logIDs)
}

// AddWarpVectorDeletes records deleted logs whose vector delete failed.
func (h *HybridLogStore) AddWarpVectorDeletes(ctx context.Context, rows []WarpVectorDelete) error {
	return h.inner.AddWarpVectorDeletes(ctx, rows)
}

// ListWarpVectorDeletes returns up to limit pending vector deletes.
func (h *HybridLogStore) ListWarpVectorDeletes(ctx context.Context, limit int) ([]WarpVectorDelete, error) {
	return h.inner.ListWarpVectorDeletes(ctx, limit)
}

// DeleteWarpVectorDeletes removes the rows of logs whose vector is gone.
func (h *HybridLogStore) DeleteWarpVectorDeletes(ctx context.Context, logIDs []string) error {
	return h.inner.DeleteWarpVectorDeletes(ctx, logIDs)
}

// PruneWarpTopicUnmatched bounds the pool by age and by count.
func (h *HybridLogStore) PruneWarpTopicUnmatched(ctx context.Context, olderThan time.Time, keep int) (int64, error) {
	return h.inner.PruneWarpTopicUnmatched(ctx, olderThan, keep)
}

// DeleteWarpTopicUnmatchedBatch deletes expired pool rows in batches.
func (h *HybridLogStore) DeleteWarpTopicUnmatchedBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	return h.inner.DeleteWarpTopicUnmatchedBatch(ctx, cutoff, batchSize)
}

// DeleteWarpTopicUnmatchedExcept drops the pool rows of every other embedding
// model.
func (h *HybridLogStore) DeleteWarpTopicUnmatchedExcept(ctx context.Context, embeddingSignature string) (int64, error) {
	return h.inner.DeleteWarpTopicUnmatchedExcept(ctx, embeddingSignature)
}

// DeleteWarpTopics removes topic and theme rows outright.
func (h *HybridLogStore) DeleteWarpTopics(ctx context.Context, ids []string) error {
	return h.inner.DeleteWarpTopics(ctx, ids)
}

// ListLogsForWarpTopics returns the assignment columns of the given logs.
func (h *HybridLogStore) ListLogsForWarpTopics(ctx context.Context, logIDs []string, from, to time.Time) ([]WarpTopicAssignment, error) {
	return h.inner.ListLogsForWarpTopics(ctx, logIDs, from, to)
}

// Relay Logs offload their bodies as Agent logs do: the database row keeps a preview and a
// reference, the object holds the full bodies, and FindRelayLog reads them back for the detail
// sheet. Lists, stats and charts read the database alone. The operator's exclusions apply as they
// do to LLM rows: object_storage_exclude_request_types naming "relay" keeps every relay row whole
// in the database, and object_storage_exclude_fields naming request_body or response_body keeps
// that body resident while the other is offloaded.

// skipsRelayOffload reports whether relay rows stay whole in the database. Hidden content is
// always offloaded: it may only live in object storage, never in the row.
func (h *HybridLogStore) skipsRelayOffload(hidden bool) bool {
	if hidden {
		return false
	}
	_, excluded := h.excludedRequestTypes[RelayLogObjectType]
	return excluded
}

// prepareRelayDBEntry cuts a relay row to its database form and restores any body the operator
// keeps resident, unless the content is hidden.
func (h *HybridLogStore) prepareRelayDBEntry(dbEntry, full *RelayLog, key string) {
	PrepareRelayLogDBEntry(dbEntry, key)
	if dbEntry.ContentHidden {
		return
	}
	if _, resident := h.excludedPayloadFields["request_body"]; resident {
		dbEntry.RequestBody = full.RequestBody
	}
	if _, resident := h.excludedPayloadFields["response_body"]; resident {
		dbEntry.ResponseBody = full.ResponseBody
	}
}

// applyRelayTagUpdates lays an update's tag-readable columns over row, so the object's tags describe the row
// as the update leaves it. A string column changes only to a non-empty value; a nullable one takes what the
// update writes, nil included.
func applyRelayTagUpdates(row *RelayLog, updates map[string]any) {
	for column, v := range updates {
		var nullable **string
		var required *string
		switch column {
		case "status":
			required = &row.Status
		case "model":
			required = &row.Model
		case "kind":
			required = &row.Kind
		case "method":
			required = &row.Method
		case "relay_name":
			required = &row.RelayName
		case "app":
			nullable = &row.App
		case "virtual_key_id":
			nullable = &row.VirtualKeyID
		case "virtual_key_name":
			nullable = &row.VirtualKeyName
		case "team_id":
			nullable = &row.TeamID
		case "team_name":
			nullable = &row.TeamName
		case "customer_id":
			nullable = &row.CustomerID
		case "customer_name":
			nullable = &row.CustomerName
		case "user_id":
			nullable = &row.UserID
		case "user_name":
			nullable = &row.UserName
		case "business_unit_id":
			nullable = &row.BusinessUnitID
		case "business_unit_name":
			nullable = &row.BusinessUnitName
		case "project_id":
			nullable = &row.ProjectID
		case "project_name":
			nullable = &row.ProjectName
		default:
			continue
		}
		str, ok := stringUpdate(v)
		switch {
		case !ok:
		case nullable != nil:
			*nullable = str
		case str == nil:
			*required = "" // ClickHouse stores a nil required column as "", so the tag row must match it
		default:
			*required = *str // the database write stores "" too, so the tag row must match it
		}
	}
}

// applyAgentTagUpdates copies the tag-readable columns an update writes onto row, so the tags built from it
// match the saved row: a nullable column takes the value as given, a required one takes any non-nil string.
func applyAgentTagUpdates(row *AgentLog, updates map[string]any) {
	for column, v := range updates {
		var nullable **string
		var required *string
		switch column {
		case "status":
			required = &row.Status
		case "agent_name":
			required = &row.AgentName
		case "operation":
			required = &row.Operation
		case "record_kind":
			required = &row.RecordKind
		case "virtual_key_id":
			nullable = &row.VirtualKeyID
		case "virtual_key_name":
			nullable = &row.VirtualKeyName
		case "team_id":
			nullable = &row.TeamID
		case "team_name":
			nullable = &row.TeamName
		case "customer_id":
			nullable = &row.CustomerID
		case "customer_name":
			nullable = &row.CustomerName
		case "user_id":
			nullable = &row.UserID
		case "user_name":
			nullable = &row.UserName
		case "business_unit_id":
			nullable = &row.BusinessUnitID
		case "business_unit_name":
			nullable = &row.BusinessUnitName
		case "project_id":
			nullable = &row.ProjectID
		case "project_name":
			nullable = &row.ProjectName
		default:
			continue
		}
		str, ok := stringUpdate(v)
		switch {
		case !ok:
		case nullable != nil:
			*nullable = str
		case str == nil:
			*required = "" // ClickHouse stores a nil required column as ""; RDB rejects the write before any upload
		default:
			*required = *str
		}
	}
}

// stringUpdate reads a string column's value from an update map, which carries it as string, *string or nil.
func stringUpdate(v any) (*string, bool) {
	switch t := v.(type) {
	case nil:
		return nil, true
	case string:
		return &t, true
	case *string:
		return t, true
	default:
		return nil, false
	}
}

// BatchCreateRelayLogsIfNotExists inserts the rows with their bodies cut to a preview and
// uploads the full bodies of the rows it inserted, so a duplicate never overwrites an object.
func (h *HybridLogStore) BatchCreateRelayLogsIfNotExists(ctx context.Context, entries []*RelayLog) ([]string, error) {
	for _, entry := range entries {
		if entry != nil {
			defaultLogTimestamp(&entry.Timestamp)
		}
	}
	type pendingUpload struct {
		id        string
		timestamp time.Time
		key       string
		payload   []byte
		tags      map[string]string
	}
	dbEntries := make([]*RelayLog, 0, len(entries))
	uploads := make([]pendingUpload, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if _, ok := seen[entry.ID]; ok {
			continue
		}
		seen[entry.ID] = struct{}{}
		dbEntry := *entry
		if RelayLogHasPayload(entry) && !h.skipsRelayOffload(entry.ContentHidden) {
			key := h.relayLogKey(entry.Timestamp, entry.ID)
			payload, err := MarshalRelayLogPayload(entry)
			if err != nil {
				return nil, fmt.Errorf("logstore: serialize relay log before offload: %w", err)
			}
			h.prepareRelayDBEntry(&dbEntry, entry, key)
			uploads = append(uploads, pendingUpload{
				id: entry.ID, timestamp: entry.Timestamp,
				key: key, payload: payload, tags: BuildRelayLogTags(entry),
			})
		}
		dbEntries = append(dbEntries, &dbEntry)
	}
	if len(dbEntries) == 0 {
		return nil, nil
	}
	insertedIDs, err := h.inner.BatchCreateRelayLogsIfNotExists(ctx, dbEntries)
	if err != nil {
		return nil, err
	}
	inserted := make(map[string]struct{}, len(insertedIDs))
	for _, id := range insertedIDs {
		inserted[id] = struct{}{}
	}
	for _, upload := range uploads {
		if _, ok := inserted[upload.id]; !ok {
			continue
		}
		h.enqueueRawUpload(upload.id, upload.timestamp, upload.key, uploadKindRelay, "", upload.payload, upload.tags)
	}
	return insertedIDs, nil
}

func (h *HybridLogStore) FindRelayLog(ctx context.Context, id string) (*RelayLog, error) {
	entry, err := h.inner.FindRelayLog(ctx, id)
	if err != nil {
		return nil, err
	}
	h.hydrateRelayLog(ctx, entry)
	return entry, nil
}

// hydrateRelayLog replaces the row's body previews with the full bodies from its object. A row
// whose content is hidden keeps nothing to show, and a failed read leaves the previews.
func (h *HybridLogStore) hydrateRelayLog(ctx context.Context, entry *RelayLog) {
	if entry == nil || !entry.HasObject || entry.ContentHidden {
		return
	}
	store := h.storeFor(entry.ObjectStoreID)
	if store == nil {
		h.logger.Warn("%v", unknownStoreError(entry.ObjectStoreID, entry.ID))
		return
	}
	data, _, err := store.getPayload(ctx, relayObjectKey(store, entry))
	if err != nil {
		h.logger.Warn("objectstore: failed to hydrate relay log %s: %v", entry.ID, err)
		return
	}
	if err := MergeRelayLogPayloadFromJSON(entry, data); err != nil {
		h.logger.Warn("objectstore: failed to merge relay log %s: %v", entry.ID, err)
	}
}

// relayObjectKey is the key of entry's object in store: the reference the row holds, else the default key.
func relayObjectKey(store *objectTarget, entry *RelayLog) string {
	if entry.PayloadReference != nil && *entry.PayloadReference != "" {
		return *entry.PayloadReference
	}
	return store.relayLogKey(entry.Timestamp, entry.ID)
}

func (h *HybridLogStore) FindRelayLogsForDeletion(ctx context.Context, ids []string) ([]*RelayLog, error) {
	return h.inner.FindRelayLogsForDeletion(ctx, ids)
}

// UpdateRelayLog applies column updates to a relay row. An update that carries a body (a row
// persisted as processing at eviction being reconciled with its reply) cuts the database columns
// to previews and queues a merge upload that lays the bodies over the row's object at worker time,
// as BatchUpdate does for an LLM row. The object is never read here: the insert's own upload may
// still be queued, and reading the row's preview back as the body would lose the full request.
func (h *HybridLogStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	retainedPath, retainedErr, updates := takeRelayRetainedUpdates(updates)
	retained := retainedPath != nil || retainedErr != nil
	// A hidden row's error is content too: it goes to the object, as on insert.
	hiddenError, _ := updates["error_details"].(string)
	if hiddenUpdate, _ := updates["content_hidden"].(bool); hiddenUpdate && hiddenError != "" {
		retained = true
	}
	requestBody, hasRequest := relayBodyUpdate(updates, "request_body")
	responseBody, hasResponse := relayBodyUpdate(updates, "response_body")
	if !hasRequest && !hasResponse && !retained {
		return h.inner.UpdateRelayLog(ctx, id, updates)
	}
	row, err := h.inner.FindRelayLog(ctx, id)
	if err != nil {
		return err
	}
	hidden := row.ContentHidden
	if v, ok := updates["content_hidden"].(bool); ok {
		hidden = v
	}
	if h.skipsRelayOffload(hidden) {
		return h.inner.UpdateRelayLog(ctx, id, updates)
	}
	merge := relayMergePayloadV1{SchemaVersion: relayObjectSchemaVersion, RequestBody: requestBody, SetRequestBody: hasRequest, ResponseBody: responseBody, SetResponseBody: hasResponse}
	if hidden {
		// Hidden content is kept in the object alone, as an insert keeps it (MarshalRelayLogPayload):
		// the full error retained with its raw payloads, else the sanitized one, and the database
		// row keeps no error.
		if retainedErr == nil && hiddenError != "" {
			var sanitized schemas.BifrostError
			if err := sonic.UnmarshalString(hiddenError, &sanitized); err == nil {
				retainedErr = &sanitized
			}
		}
		merge.Path, merge.ErrorDetails = retainedPath, retainedErr
		retained = retainedPath != nil || retainedErr != nil
		if _, has := updates["error_details"]; has {
			cleared := make(map[string]any, len(updates))
			maps.Copy(cleared, updates)
			cleared["error_details"] = ""
			updates = cleared
		}
	} else {
		retained = false
	}
	if !hasRequest && responseBody == nil && !retained && (row.RequestBody == nil && !row.HasObject && row.PayloadReference == nil) {
		// Nothing to hold in an object: the row had no body and the update clears the reply.
		return h.inner.UpdateRelayLog(ctx, id, updates)
	}
	source := h.rowStore(row.HasObject, row.ObjectStoreID)
	key := relayObjectKey(&h.objectTarget, row)
	if h.remoteSource(source) != nil {
		key = h.relayLogKey(row.Timestamp, row.ID) // the reference names the peer's key; the merged object goes under a local one
	}
	payload, err := sonic.Marshal(merge)
	if err != nil {
		return fmt.Errorf("logstore: serialize relay log update before offload: %w", err)
	}
	// The database keeps previews of the bodies the update carries; a body it does not carry is
	// left as the row has it.
	preview := RelayLog{RequestBody: requestBody, ResponseBody: responseBody, ContentHidden: hidden}
	h.prepareRelayDBEntry(&preview, &RelayLog{RequestBody: requestBody, ResponseBody: responseBody}, key)
	dbUpdates := make(map[string]any, len(updates)+1)
	for k, v := range updates {
		dbUpdates[k] = v
	}
	if hasRequest {
		dbUpdates["request_body"] = preview.RequestBody
	}
	if hasResponse {
		dbUpdates["response_body"] = preview.ResponseBody
	}
	if h.remoteSource(source) == nil {
		dbUpdates["payload_reference"] = key // a row moving from another store keeps its reference until the flip
	}
	if err := h.inner.UpdateRelayLog(ctx, id, dbUpdates); err != nil {
		return err
	}
	tagRow := *row
	tagRow.ContentHidden = hidden
	applyRelayTagUpdates(&tagRow, updates)
	if source == nil {
		// Merging without the stored object would replace the full request body with the update's bodies alone.
		h.logger.Warn("%v; the update's bodies are not uploaded", unknownStoreError(row.ObjectStoreID, row.ID))
		h.droppedUploads.Add(1)
		return nil
	}
	h.enqueueReplacingUpload(row.ID, row.Timestamp, key, "", source, relayObjectKey(source, row), uploadKindRelayMerge, "", payload, BuildRelayLogTags(&tagRow))
	return nil
}

// relayBodyUpdate reads a body column out of an update map: present or not, and its value when
// present (nil clears it).
func relayBodyUpdate(updates map[string]any, column string) (*string, bool) {
	v, ok := updates[column]
	if !ok {
		return nil, false
	}
	switch body := v.(type) {
	case nil:
		return nil, true
	case *string:
		return body, true
	case string:
		return &body, true
	}
	return nil, false
}

func (h *HybridLogStore) FlushRelayLogs(ctx context.Context, since time.Time) error {
	// Time-based row cleanup leaves objects to the bucket lifecycle policy, as FlushAgentLogs does.
	return h.inner.FlushRelayLogs(ctx, since)
}

func (h *HybridLogStore) SearchRelayLogs(ctx context.Context, filters RelayLogFilters, pagination PaginationOptions) (*RelayLogSearchResult, error) {
	return h.inner.SearchRelayLogs(ctx, filters, pagination)
}

func (h *HybridLogStore) GetRelayLogStats(ctx context.Context, filters RelayLogFilters) (*RelayLogStats, error) {
	return h.inner.GetRelayLogStats(ctx, filters)
}

func (h *HybridLogStore) GetRelayHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*RelayHistogramResult, error) {
	return h.inner.GetRelayHistogram(ctx, filters, bucketSizeSeconds)
}

func (h *HybridLogStore) GetRelayLatencyHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	return h.inner.GetRelayLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

func (h *HybridLogStore) GetRelayTopEndpoints(ctx context.Context, filters RelayLogFilters, limit int) (*RelayTopResults, error) {
	return h.inner.GetRelayTopEndpoints(ctx, filters, limit)
}

func (h *HybridLogStore) GetRelayFilterData(ctx context.Context, dimensions []string, limit int, search string) (*RelayFilterData, error) {
	return h.inner.GetRelayFilterData(ctx, dimensions, limit, search)
}

func (h *HybridLogStore) HasRelayLogs(ctx context.Context) (bool, error) {
	return h.inner.HasRelayLogs(ctx)
}

// DeleteRelayLogs deletes the identified rows, the job rows that settle them, and every
// offloaded object belonging to those rows.
func (h *HybridLogStore) DeleteRelayLogs(ctx context.Context, ids []string) error {
	entries, err := h.inner.FindRelayLogsForDeletion(ctx, ids)
	if err != nil {
		return err
	}
	keys := objectKeysByStore{}
	for _, entry := range entries {
		if entry.HasObject || !h.skipsRelayOffload(entry.ContentHidden) {
			h.addKeys(keys, flaggedStoreID(entry.HasObject, entry.ObjectStoreID), entry.ID, func(t *objectTarget) string { return relayObjectKey(t, entry) })
		}
	}
	if err := h.inner.DeleteRelayLogs(ctx, ids); err != nil {
		return err
	}
	h.deleteKeys(ctx, keys, "relay log")
	return nil
}

func (h *HybridLogStore) DeleteRelayLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	return h.inner.DeleteRelayLogsBatch(ctx, cutoff, batchSize)
}

// ReclaimSpace delegates to the inner store when it can release freed pages.
func (h *HybridLogStore) ReclaimSpace(ctx context.Context, maxPages int) (int64, error) {
	if reclaimer, ok := h.inner.(SpaceReclaimer); ok {
		return reclaimer.ReclaimSpace(ctx, maxPages)
	}
	return 0, nil
}

// Complexity suggestion methods - delegated directly. Suggestions, runs and
// pending vector deletes hold no payloads, so they stay in the database.

// UpsertComplexitySuggestions writes suggestions whole.
func (h *HybridLogStore) UpsertComplexitySuggestions(ctx context.Context, suggestions []ComplexitySuggestion) error {
	return h.inner.UpsertComplexitySuggestions(ctx, suggestions)
}

// ReconcileComplexitySuggestions writes a run's outcome without overwriting a
// decision made since the run read the rows.
func (h *HybridLogStore) ReconcileComplexitySuggestions(ctx context.Context, writes []ComplexitySuggestionWrite) ([]string, error) {
	return h.inner.ReconcileComplexitySuggestions(ctx, writes)
}

// ListComplexitySuggestions returns the selected suggestions.
func (h *HybridLogStore) ListComplexitySuggestions(ctx context.Context, filter ComplexitySuggestionFilter) ([]ComplexitySuggestion, error) {
	return h.inner.ListComplexitySuggestions(ctx, filter)
}

// CountComplexitySuggestionsByStatus counts suggestions per status.
func (h *HybridLogStore) CountComplexitySuggestionsByStatus(ctx context.Context, filter ComplexitySuggestionFilter) (map[string]int, error) {
	return h.inner.CountComplexitySuggestionsByStatus(ctx, filter)
}

// UpdateComplexitySuggestionStatus moves a suggestion between statuses.
func (h *HybridLogStore) UpdateComplexitySuggestionStatus(ctx context.Context, id, from, to string, resolvedAt *time.Time) (bool, error) {
	return h.inner.UpdateComplexitySuggestionStatus(ctx, id, from, to, resolvedAt)
}

// DeleteComplexitySuggestions removes suggestions outright.
func (h *HybridLogStore) DeleteComplexitySuggestions(ctx context.Context, ids []string) error {
	return h.inner.DeleteComplexitySuggestions(ctx, ids)
}

// UpsertComplexitySuggestionRun writes a run whole.
func (h *HybridLogStore) UpsertComplexitySuggestionRun(ctx context.Context, run *ComplexitySuggestionRun) error {
	return h.inner.UpsertComplexitySuggestionRun(ctx, run)
}

// InsertComplexitySuggestionRun writes a run unless one with its ID exists.
func (h *HybridLogStore) InsertComplexitySuggestionRun(ctx context.Context, run *ComplexitySuggestionRun) (bool, error) {
	return h.inner.InsertComplexitySuggestionRun(ctx, run)
}

// ListComplexitySuggestionRuns returns up to limit of the selected runs,
// newest first.
func (h *HybridLogStore) ListComplexitySuggestionRuns(ctx context.Context, filter ComplexitySuggestionRunFilter, limit int) ([]ComplexitySuggestionRun, error) {
	return h.inner.ListComplexitySuggestionRuns(ctx, filter, limit)
}

// UpdateComplexitySuggestionRunStatus ends a run, only from the given statuses.
func (h *HybridLogStore) UpdateComplexitySuggestionRunStatus(ctx context.Context, id string, from []string, to string, finishedAt *time.Time) (bool, error) {
	return h.inner.UpdateComplexitySuggestionRunStatus(ctx, id, from, to, finishedAt)
}

// PruneComplexitySuggestionRuns keeps one router's newest keep runs.
func (h *HybridLogStore) PruneComplexitySuggestionRuns(ctx context.Context, routerID string, keep int) (int64, error) {
	return h.inner.PruneComplexitySuggestionRuns(ctx, routerID, keep)
}

// DeleteComplexityRouterSuggestions removes a router's suggestions and runs.
func (h *HybridLogStore) DeleteComplexityRouterSuggestions(ctx context.Context, routerID string) error {
	return h.inner.DeleteComplexityRouterSuggestions(ctx, routerID)
}

// AddComplexityVectorDeletes records deleted logs whose captured vector delete
// failed.
func (h *HybridLogStore) AddComplexityVectorDeletes(ctx context.Context, rows []ComplexityVectorDelete) error {
	return h.inner.AddComplexityVectorDeletes(ctx, rows)
}

// ListComplexityVectorDeletes returns up to limit pending vector deletes.
func (h *HybridLogStore) ListComplexityVectorDeletes(ctx context.Context, limit int) ([]ComplexityVectorDelete, error) {
	return h.inner.ListComplexityVectorDeletes(ctx, limit)
}

// DeleteComplexityVectorDeletes removes exactly the given (log, namespace)
// rows.
func (h *HybridLogStore) DeleteComplexityVectorDeletes(ctx context.Context, rows []ComplexityVectorDelete) error {
	return h.inner.DeleteComplexityVectorDeletes(ctx, rows)
}

// ListComplexityReplayUsage reads the usage of the given logs.
func (h *HybridLogStore) ListComplexityReplayUsage(ctx context.Context, logIDs []string) ([]ComplexityReplayUsage, error) {
	return h.inner.ListComplexityReplayUsage(ctx, logIDs)
}

// EachComplexityRouterLog pages the requests a model router took; IDs and
// timestamps live in the index store.
func (h *HybridLogStore) EachComplexityRouterLog(ctx context.Context, routerID string, from, to time.Time, fn func([]ComplexityRouterLog) error) error {
	return h.inner.EachComplexityRouterLog(ctx, routerID, from, to, fn)
}
