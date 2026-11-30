package logstore

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// memory_snapshots holds one row per in-memory snapshot a node takes: how
// many entries each structure it keeps in memory holds and an estimate of
// their size, next to the process's own memory at that moment. A node writes
// one row per interval. Rows expire on their own retention, not the request
// logs': LogsCleaner drains them past CleanerConfig.MemorySnapshotRetentionDays,
// and on ClickHouse the table TTL carries the same retention once
// ReconcileMemorySnapshotTTL has set it.

// memorySnapshotLoadBatch bounds the IDs one MemorySnapshotSeries load binds.
const memorySnapshotLoadBatch = 1000

// memoryStructureFields is how many fields EncodeMemoryStructures writes per
// structure: name, kind, entries, bytes and the size-estimated flag.
const memoryStructureFields = 5

// MemorySnapshot is one in-memory snapshot a node took.
type MemorySnapshot struct {
	ID string `gorm:"type:varchar(36);primaryKey" json:"id"`
	// NodeID names the node that took the snapshot; empty on a gateway that
	// runs as a single node.
	NodeID string `gorm:"type:varchar(255);not null;index:idx_memory_snapshots_node_observed_at,priority:1" json:"node_id"`
	// ObservedAt is the interval mark the snapshot was taken at.
	ObservedAt time.Time `gorm:"not null;index:idx_memory_snapshots_node_observed_at,priority:2" json:"observed_at"`
	// CreatedAt is when the row was written; retention expires rows on it.
	CreatedAt time.Time `gorm:"not null;index:idx_memory_snapshots_created_at" json:"created_at"`
	// IntervalSeconds is the snapshot interval the node ran at, so a reader
	// knows how long the snapshot stands for.
	IntervalSeconds int `gorm:"not null" json:"interval_seconds"`
	// RSSBytes, HeapInuseBytes and MemoryLimitBytes are the process's resident
	// memory, its Go heap in use, and the memory limit it runs under, which
	// MemoryLimitSource says where it was read from.
	RSSBytes          int64  `gorm:"column:rss_bytes;not null" json:"rss_bytes"`
	HeapInuseBytes    int64  `gorm:"not null" json:"heap_inuse_bytes"`
	MemoryLimitBytes  int64  `gorm:"not null" json:"memory_limit_bytes"`
	MemoryLimitSource string `gorm:"type:varchar(16);not null" json:"memory_limit_source"`
	// DataBytes and Entries add up every structure's estimated size and
	// entries.
	DataBytes int64 `gorm:"not null" json:"data_bytes"`
	Entries   int64 `gorm:"not null" json:"entries"`
	// Structures is every structure's entries and size, encoded by
	// EncodeMemoryStructures. Empty when a read left it out.
	Structures string `gorm:"type:text" json:"-"`
}

// TableName sets the table name for the memory snapshot model.
func (MemorySnapshot) TableName() string { return "memory_snapshots" }

// MemoryStructure is one structure in a memory snapshot: how many entries it
// holds and the estimated memory they take.
type MemoryStructure struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Entries int64  `json:"entries"`
	Bytes   int64  `json:"bytes"`
	// SizeEstimated is false for a structure whose size could not be
	// estimated; its Bytes is then 0.
	SizeEstimated bool `json:"size_estimated"`
}

// EncodeMemoryStructures writes structures as a JSON array of
// [name, kind, entries, bytes, estimated] arrays, estimated being 1 or 0: a
// snapshot repeats the same few field names for every structure, so arrays
// keep the row small.
func EncodeMemoryStructures(structures []MemoryStructure) (string, error) {
	rows := make([][memoryStructureFields]any, len(structures))
	for i, s := range structures {
		estimated := 0
		if s.SizeEstimated {
			estimated = 1
		}
		rows[i] = [memoryStructureFields]any{s.Name, s.Kind, s.Entries, s.Bytes, estimated}
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return "", fmt.Errorf("encode memory structures: %w", err)
	}
	return string(encoded), nil
}

// DecodeMemoryStructures reads what EncodeMemoryStructures wrote. Each field
// is decoded into its own type, so entries and bytes keep their full int64
// precision. Fields after the fifth are ignored, so rows written with more
// fields still read. An empty string decodes to nil.
func DecodeMemoryStructures(encoded string) ([]MemoryStructure, error) {
	if encoded == "" {
		return nil, nil
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal([]byte(encoded), &rows); err != nil {
		return nil, fmt.Errorf("decode memory structures: %w", err)
	}
	structures := make([]MemoryStructure, len(rows))
	for i, row := range rows {
		if len(row) < memoryStructureFields {
			return nil, fmt.Errorf("decode memory structures: structure %d has %d fields, want %d", i, len(row), memoryStructureFields)
		}
		s := &structures[i]
		var estimated int
		for j, dst := range []any{&s.Name, &s.Kind, &s.Entries, &s.Bytes, &estimated} {
			if err := json.Unmarshal(row[j], dst); err != nil {
				return nil, fmt.Errorf("decode memory structures: structure %d field %d: %w", i, j, err)
			}
		}
		s.SizeEstimated = estimated != 0
	}
	return structures, nil
}

// MemorySnapshotNode is one node with at least one snapshot in a window: when
// its first and newest snapshot there were taken, and what the newest one
// recorded, its memory limit included, since nodes can run under different
// limits.
type MemorySnapshotNode struct {
	NodeID               string    `json:"node_id"`
	FirstSeenAt          time.Time `json:"first_seen_at"`
	LastSeenAt           time.Time `json:"last_seen_at"`
	LastIntervalSeconds  int       `json:"last_interval_seconds"`
	LastRSSBytes         int64     `json:"last_rss_bytes"`
	LastDataBytes        int64     `json:"last_data_bytes"`
	LastMemoryLimitBytes int64     `json:"last_memory_limit_bytes"`
}

// MemorySnapshotStore is the in-memory snapshot surface. It is embedded in
// LogStore for the reason WarpTopicStore is: a store that forgot a method
// should fail the build.
type MemorySnapshotStore interface {
	// InsertMemorySnapshot writes one snapshot. An empty ID gets a new one,
	// and a zero ObservedAt or CreatedAt is the time of the write.
	InsertMemorySnapshot(ctx context.Context, snapshot *MemorySnapshot) error
	// ListMemorySnapshotNodes returns every node with a snapshot observed in
	// [start, end], by node ID, each with its first and newest observed time
	// there and what its newest snapshot there recorded.
	ListMemorySnapshotNodes(ctx context.Context, start, end time.Time) ([]MemorySnapshotNode, error)
	// LatestMemorySnapshot returns the node's newest snapshot observed at or
	// before at, structures included, or nil when there is none.
	LatestMemorySnapshot(ctx context.Context, nodeID string, at time.Time) (*MemorySnapshot, error)
	// MemorySnapshotSeries returns the node's snapshots observed in
	// [start, end], oldest first. When there are more than maxPoints, the
	// window is split into maxPoints equal buckets and the newest snapshot in
	// each is kept. Structures are read only when withStructures is set.
	MemorySnapshotSeries(ctx context.Context, nodeID string, start, end time.Time, maxPoints int, withStructures bool) ([]MemorySnapshot, error)
	// DeleteMemorySnapshotsBatch deletes snapshots written before cutoff for
	// the retention cleaner (see LogsCleaner): at most batchSize, oldest
	// first, on SQLite and Postgres; every one in one delete on ClickHouse.
	DeleteMemorySnapshotsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
	// MemorySnapshotRowCount returns how many snapshots are stored.
	MemorySnapshotRowCount(ctx context.Context) (int64, error)
	// ReconcileMemorySnapshotTTL sets the table TTL on ClickHouse to the
	// write time plus retentionDays days; values below 1 leave the TTL as it
	// is. SQLite and Postgres have no table TTL and return nil.
	ReconcileMemorySnapshotTTL(ctx context.Context, retentionDays int) error
}

// memorySnapshotMark is the part of a snapshot MemorySnapshotSeries reads to
// pick the rows it keeps.
type memorySnapshotMark struct {
	ID         string
	ObservedAt time.Time
}

// prepareMemorySnapshot fills a snapshot's ID and times for a write. Both
// times are kept in UTC at millisecond precision: SQLite compares them as
// text in UTC, and ClickHouse stores milliseconds, so every backend matches
// the same rows for the same bounds.
func prepareMemorySnapshot(snapshot *MemorySnapshot, now time.Time) error {
	if snapshot == nil {
		return fmt.Errorf("memory snapshot is nil")
	}
	if snapshot.ID == "" {
		snapshot.ID = uuid.NewString()
	}
	if snapshot.CreatedAt.IsZero() {
		snapshot.CreatedAt = now
	}
	if snapshot.ObservedAt.IsZero() {
		snapshot.ObservedAt = snapshot.CreatedAt
	}
	snapshot.CreatedAt = snapshot.CreatedAt.UTC().Truncate(time.Millisecond)
	snapshot.ObservedAt = snapshot.ObservedAt.UTC().Truncate(time.Millisecond)
	return nil
}

// normalizeMemorySnapshotTimes puts the times read back in UTC, whatever zone
// the driver returned them in.
func normalizeMemorySnapshotTimes(snapshot *MemorySnapshot) {
	snapshot.ObservedAt = snapshot.ObservedAt.UTC()
	snapshot.CreatedAt = snapshot.CreatedAt.UTC()
}

// thinMemorySnapshotMarks keeps at most maxPoints of marks, which are in
// (observed_at, id) order and observed in [start, end]: all of them when they
// fit, otherwise the newest in each of maxPoints equal buckets of the window.
func thinMemorySnapshotMarks(marks []memorySnapshotMark, start, end time.Time, maxPoints int) []memorySnapshotMark {
	if len(marks) <= maxPoints {
		return marks
	}
	window := end.Sub(start)
	kept := make([]memorySnapshotMark, 0, maxPoints)
	lastBucket := -1
	for _, mark := range marks {
		bucket := 0
		if window > 0 {
			// Float division: offset times maxPoints overflows int64 nanoseconds
			// on a window of weeks.
			bucket = int(float64(mark.ObservedAt.Sub(start)) / float64(window) * float64(maxPoints))
		}
		bucket = min(max(bucket, 0), maxPoints-1)
		if bucket == lastBucket {
			kept[len(kept)-1] = mark
			continue
		}
		kept = append(kept, mark)
		lastBucket = bucket
	}
	return kept
}

// memorySnapshotRange selects one node's snapshots observed in [start, end],
// through the (node_id, observed_at) index.
func (s *RDBLogStore) memorySnapshotRange(ctx context.Context, nodeID string, start, end time.Time) *gorm.DB {
	startPlaceholder, startArg := warpTopicTimeArg(s.db, start)
	endPlaceholder, endArg := warpTopicTimeArg(s.db, end)
	return s.db.WithContext(ctx).Model(&MemorySnapshot{}).
		Where("node_id = ? AND observed_at >= "+startPlaceholder+" AND observed_at <= "+endPlaceholder, nodeID, startArg, endArg)
}

// InsertMemorySnapshot writes one snapshot. A plain insert serves every
// backend: each snapshot has its own ID and is never rewritten.
func (s *RDBLogStore) InsertMemorySnapshot(ctx context.Context, snapshot *MemorySnapshot) error {
	if err := prepareMemorySnapshot(snapshot, time.Now()); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Create(snapshot).Error
}

// ListMemorySnapshotNodes lists the nodes with a snapshot in the window, then
// reads each node's first and newest snapshot there through the
// (node_id, observed_at) index. Two ordered single-row reads per node keep
// the SQL the same on every backend, with no aggregate over time columns,
// which SQLite returns as text.
func (s *RDBLogStore) ListMemorySnapshotNodes(ctx context.Context, start, end time.Time) ([]MemorySnapshotNode, error) {
	if end.Before(start) {
		return []MemorySnapshotNode{}, nil
	}
	startPlaceholder, startArg := warpTopicTimeArg(s.db, start)
	endPlaceholder, endArg := warpTopicTimeArg(s.db, end)
	var nodeIDs []string
	if err := s.db.WithContext(ctx).Model(&MemorySnapshot{}).
		Where("observed_at >= "+startPlaceholder+" AND observed_at <= "+endPlaceholder, startArg, endArg).
		Distinct("node_id").Order("node_id ASC").
		Pluck("node_id", &nodeIDs).Error; err != nil {
		return nil, err
	}
	nodes := make([]MemorySnapshotNode, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		var first, newest []MemorySnapshot
		if err := s.memorySnapshotRange(ctx, nodeID, start, end).
			Select("observed_at").
			Order("observed_at ASC, id ASC").Limit(1).
			Find(&first).Error; err != nil {
			return nil, err
		}
		if err := s.memorySnapshotRange(ctx, nodeID, start, end).
			Select("observed_at", "interval_seconds", "rss_bytes", "data_bytes", "memory_limit_bytes").
			Order("observed_at DESC, id DESC").Limit(1).
			Find(&newest).Error; err != nil {
			return nil, err
		}
		// A retention delete between the reads can empty a node's window.
		if len(first) == 0 || len(newest) == 0 {
			continue
		}
		nodes = append(nodes, MemorySnapshotNode{
			NodeID:               nodeID,
			FirstSeenAt:          first[0].ObservedAt.UTC(),
			LastSeenAt:           newest[0].ObservedAt.UTC(),
			LastIntervalSeconds:  newest[0].IntervalSeconds,
			LastRSSBytes:         newest[0].RSSBytes,
			LastDataBytes:        newest[0].DataBytes,
			LastMemoryLimitBytes: newest[0].MemoryLimitBytes,
		})
	}
	return nodes, nil
}

// LatestMemorySnapshot reads the node's newest snapshot at or before at with
// one ordered single-row read through the (node_id, observed_at) index.
func (s *RDBLogStore) LatestMemorySnapshot(ctx context.Context, nodeID string, at time.Time) (*MemorySnapshot, error) {
	placeholder, arg := warpTopicTimeArg(s.db, at)
	var rows []MemorySnapshot
	if err := s.db.WithContext(ctx).Model(&MemorySnapshot{}).
		Where("node_id = ? AND observed_at <= "+placeholder, nodeID, arg).
		Order("observed_at DESC, id DESC").Limit(1).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	normalizeMemorySnapshotTimes(&rows[0])
	return &rows[0], nil
}

// MemorySnapshotSeries reads the window's IDs and observed times through the
// (node_id, observed_at) index, keeps the rows thinMemorySnapshotMarks picks,
// and loads only those, a batch of IDs at a time. The structures column, the
// widest one, is read only when withStructures is set. Every step is plain
// SQL that SQLite, Postgres and ClickHouse all run; nothing aggregates JSON.
func (s *RDBLogStore) MemorySnapshotSeries(ctx context.Context, nodeID string, start, end time.Time, maxPoints int, withStructures bool) ([]MemorySnapshot, error) {
	if maxPoints < 1 {
		return nil, fmt.Errorf("maxPoints must be positive")
	}
	if end.Before(start) {
		return []MemorySnapshot{}, nil
	}
	var marks []memorySnapshotMark
	if err := s.memorySnapshotRange(ctx, nodeID, start, end).
		Select("id", "observed_at").
		Order("observed_at ASC, id ASC").
		Find(&marks).Error; err != nil {
		return nil, err
	}
	kept := thinMemorySnapshotMarks(marks, start, end, maxPoints)
	series := make([]MemorySnapshot, 0, len(kept))
	for chunk := range slices.Chunk(kept, memorySnapshotLoadBatch) {
		ids := make([]string, len(chunk))
		for i, mark := range chunk {
			ids[i] = mark.ID
		}
		// The chunk's own time span narrows the read to its rows' key range,
		// which ClickHouse's primary key needs to prune by.
		query := s.memorySnapshotRange(ctx, nodeID, chunk[0].ObservedAt, chunk[len(chunk)-1].ObservedAt).Where("id IN ?", ids)
		if !withStructures {
			query = query.Omit("structures")
		}
		var rows []MemorySnapshot
		if err := query.Find(&rows).Error; err != nil {
			return nil, err
		}
		series = append(series, rows...)
	}
	for i := range series {
		normalizeMemorySnapshotTimes(&series[i])
	}
	slices.SortFunc(series, func(a, b MemorySnapshot) int {
		if c := a.ObservedAt.Compare(b.ObservedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return series, nil
}

// DeleteMemorySnapshotsBatch deletes up to batchSize snapshots written before
// cutoff, oldest first, through the created_at index. On Postgres the batch
// runs under the shared retention lock (retentionAdvisoryLockKeyOther): the
// table holds one row per node per interval, too few to need its own lock or
// the autovacuum tuning the large retention tables get.
func (s *RDBLogStore) DeleteMemorySnapshotsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	return s.deleteExpiredBatch(ctx, "memory_snapshots", "created_at", cutoff, batchSize)
}

// MemorySnapshotRowCount counts the stored snapshots.
func (s *RDBLogStore) MemorySnapshotRowCount(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&MemorySnapshot{}).Count(&count).Error
	return count, err
}

// ReconcileMemorySnapshotTTL returns nil: SQLite and Postgres have no table
// TTL, so the retention cleaner alone expires snapshots there.
func (s *RDBLogStore) ReconcileMemorySnapshotTTL(context.Context, int) error {
	return nil
}
