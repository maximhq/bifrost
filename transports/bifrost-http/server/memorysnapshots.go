package server

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/procstats"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// memorySnapshotWriteTimeout bounds one snapshot's write to the logs store, so a slow database
// cannot hold the worker past its next tick.
const memorySnapshotWriteTimeout = 30 * time.Second

// memorySnapshotSettingsPoll is the longest the worker waits before reading the settings again, so
// a saved interval or switch reaches a running worker within it, on this node and on every peer
// that reloaded the settings, rather than after the interval it was waiting out.
const memorySnapshotSettingsPoll = 10 * time.Second

// memorySnapshots is the worker that saves in-memory data snapshots: one right after it starts,
// then one on every wall-clock mark of the snapshot interval, written to the logs store while
// recording is on. It keeps no snapshot of its own; the In-Memory Data page reads the logs store.
// It writes one snapshot at a time: a write that outlasts the interval makes the worker skip the
// marks it missed rather than queue them.
type memorySnapshots struct {
	store    *livestore.Store
	settings func() lib.MemorySnapshotSettings
	logs     logstore.MemorySnapshotStore
	nodeID   string
	logger   schemas.Logger
	now      func() time.Time
	// poll is how long the worker waits at most before reading the settings again.
	poll time.Duration

	stop chan struct{}
	done sync.WaitGroup
}

// StartMemorySnapshots starts the in-memory data snapshot worker for this process, under nodeID
// (empty where nodes are not tracked). It does nothing without a logs store, since nothing would
// read the snapshots, and nothing when it is already running. Shutdown stops it.
func (s *BifrostHTTPServer) StartMemorySnapshots(nodeID string) {
	if s.Config == nil || s.Config.LogsStore == nil || s.Config.LiveStore == nil || s.memorySnapshots != nil {
		return
	}
	w := &memorySnapshots{
		store:    s.Config.LiveStore,
		settings: s.Config.MemorySnapshotSettings,
		logs:     s.Config.LogsStore,
		nodeID:   nodeID,
		logger:   logger,
		now:      time.Now,
		poll:     memorySnapshotSettingsPoll,
		stop:     make(chan struct{}),
	}
	s.memorySnapshots = w
	w.done.Add(1)
	go w.run()
}

// stopMemorySnapshots stops the worker and waits for a write in flight to finish.
func (s *BifrostHTTPServer) stopMemorySnapshots() {
	if s.memorySnapshots == nil {
		return
	}
	close(s.memorySnapshots.stop)
	s.memorySnapshots.done.Wait()
	s.memorySnapshots = nil
}

// run takes the boot snapshot, then one on each mark of the interval. It reads the settings at
// least every poll: a saved interval moves the next mark onto the new interval's marks at once,
// and a saved switch applies from the next mark, without waiting out the old interval.
func (w *memorySnapshots) run() {
	defer w.done.Done()
	current := w.settings()
	if current.Enabled {
		w.take(w.now(), current.Interval)
	}
	interval := current.Interval
	mark := nextMemorySnapshotMark(w.now(), interval)
	for {
		timer := time.NewTimer(min(mark.Sub(w.now()), w.poll))
		select {
		case <-w.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		current = w.settings()
		now := w.now()
		if current.Interval != interval {
			interval = current.Interval
			mark = nextMemorySnapshotMark(now, interval)
			continue
		}
		if now.Before(mark) {
			continue
		}
		if current.Enabled {
			w.take(mark, interval)
		}
		mark = nextMemorySnapshotMark(w.now(), interval)
	}
}

// nextMemorySnapshotMark returns the first wall-clock multiple of interval after now. Every node
// computes the same marks, so their snapshots of one mark are taken at the same moment and their
// config counts compare.
func nextMemorySnapshotMark(now time.Time, interval time.Duration) time.Time {
	return now.Truncate(interval).Add(interval)
}

// take snapshots the live store and the process's memory and writes one row for observedAt.
func (w *memorySnapshots) take(observedAt time.Time, interval time.Duration) {
	row, err := buildMemorySnapshot(w.store.Snapshot(0), procstats.ReadMemory("/"), w.nodeID, observedAt, interval)
	if err != nil {
		w.logger.Error("failed to build the in-memory data snapshot: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), memorySnapshotWriteTimeout)
	defer cancel()
	if err := w.logs.InsertMemorySnapshot(ctx, row); err != nil {
		w.logger.Error("failed to write the in-memory data snapshot: %v", err)
	}
}

// buildMemorySnapshot turns the store's structures and the process reading into one row, with the
// totals of entries and estimated bytes.
func buildMemorySnapshot(stats []livestore.StructureStats, mem procstats.Memory, nodeID string, observedAt time.Time, interval time.Duration) (*logstore.MemorySnapshot, error) {
	structures := make([]logstore.MemoryStructure, 0, len(stats))
	var entries, data int64
	for _, st := range stats {
		structures = append(structures, logstore.MemoryStructure{Name: st.Name, Kind: string(st.Kind), Entries: int64(st.Entries), Bytes: st.Bytes, SizeEstimated: st.SizeEstimated})
		entries += int64(st.Entries)
		data += st.Bytes
	}
	encoded, err := logstore.EncodeMemoryStructures(structures)
	if err != nil {
		return nil, err
	}
	return &logstore.MemorySnapshot{
		ID:                uuid.NewString(),
		NodeID:            nodeID,
		ObservedAt:        observedAt.UTC(),
		IntervalSeconds:   int(interval / time.Second),
		RSSBytes:          mem.RSSBytes,
		HeapInuseBytes:    mem.HeapInuseBytes,
		MemoryLimitBytes:  mem.LimitBytes,
		MemoryLimitSource: mem.LimitSource,
		DataBytes:         data,
		Entries:           entries,
		Structures:        encoded,
	}, nil
}
