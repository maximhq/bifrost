package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/procstats"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// fakeSnapshotStore records the snapshots written to it.
type fakeSnapshotStore struct {
	logstore.MemorySnapshotStore
	mu   sync.Mutex
	rows []*logstore.MemorySnapshot
}

// InsertMemorySnapshot records one snapshot.
func (f *fakeSnapshotStore) InsertMemorySnapshot(_ context.Context, row *logstore.MemorySnapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, row)
	return nil
}

// written returns the snapshots recorded so far.
func (f *fakeSnapshotStore) written() []*logstore.MemorySnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*logstore.MemorySnapshot(nil), f.rows...)
}

// TestNextMemorySnapshotMarkIsAWallClockMultiple checks that every node computes the same marks:
// the first multiple of the interval after now, whatever second now falls on.
func TestNextMemorySnapshotMarkIsAWallClockMultiple(t *testing.T) {
	base := time.Date(2026, 12, 1, 14, 40, 0, 0, time.UTC)
	for _, c := range []struct {
		now      time.Time
		interval time.Duration
		want     time.Time
	}{
		{base.Add(17 * time.Second), 5 * time.Minute, base.Add(5 * time.Minute)},
		{base, 5 * time.Minute, base.Add(5 * time.Minute)},
		{base.Add(4*time.Minute + 59*time.Second), 5 * time.Minute, base.Add(5 * time.Minute)},
		{base.Add(30 * time.Second), time.Minute, base.Add(time.Minute)},
		{base.Add(10 * time.Minute), time.Hour, time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)},
	} {
		if got := nextMemorySnapshotMark(c.now, c.interval); !got.Equal(c.want) {
			t.Fatalf("next mark after %s every %s: got %s, want %s", c.now.Format(time.TimeOnly), c.interval, got.Format(time.TimeOnly), c.want.Format(time.TimeOnly))
		}
	}
}

// TestBuildMemorySnapshotTotalsTheStructures checks that a row carries every structure, the totals
// of their entries and estimated bytes, the process figures and the interval it was taken at.
func TestBuildMemorySnapshotTotalsTheStructures(t *testing.T) {
	at := time.Date(2026, 12, 1, 14, 45, 0, 0, time.UTC)
	stats := []livestore.StructureStats{
		{Name: "virtual_key", Kind: livestore.StructureCollection, Entries: 10, Bytes: 1000, SizeEstimated: true},
		{Name: "routing_rule_programs", Kind: livestore.StructureTable, Entries: 3},
	}
	mem := procstats.Memory{RSSBytes: 4000, HeapInuseBytes: 3000, LimitBytes: 8000, LimitSource: procstats.LimitSourceCgroupV2}
	row, err := buildMemorySnapshot(stats, mem, "", at, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if row.Entries != 13 || row.DataBytes != 1000 || row.RSSBytes != 4000 || row.MemoryLimitBytes != 8000 || row.IntervalSeconds != 300 || !row.ObservedAt.Equal(at) || row.NodeID != "" {
		t.Fatalf("row %+v", row)
	}
	structures, err := logstore.DecodeMemoryStructures(row.Structures)
	if err != nil {
		t.Fatal(err)
	}
	if len(structures) != 2 || structures[0].Name != "virtual_key" || structures[1].SizeEstimated {
		t.Fatalf("structures %+v", structures)
	}
}

// TestMemorySnapshotWorkerWritesOnlyWhileRecording checks that the worker writes a snapshot at
// start while recording is on, and none while it is off.
func TestMemorySnapshotWorkerWritesOnlyWhileRecording(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		logs := &fakeSnapshotStore{}
		w := &memorySnapshots{
			store: livestoretest.New(t),
			settings: func() lib.MemorySnapshotSettings {
				return lib.MemorySnapshotSettings{Enabled: enabled, Interval: time.Hour, RetentionDays: 7}
			},
			logs:   logs,
			logger: noopTestLogger{},
			now:    time.Now,
			poll:   memorySnapshotSettingsPoll,
			stop:   make(chan struct{}),
		}
		w.done.Add(1)
		go w.run()
		deadline := time.Now().Add(5 * time.Second)
		for enabled && len(logs.written()) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		close(w.stop)
		w.done.Wait()
		got := logs.written()
		if enabled && (len(got) != 1 || got[0].Structures == "" || got[0].RSSBytes <= 0) {
			t.Fatalf("recording on: got %d rows %+v, want one snapshot", len(got), got)
		}
		if !enabled && len(got) != 0 {
			t.Fatalf("recording off: got %d rows, want none", len(got))
		}
	}
}

// TestMemorySnapshotWorkerAppliesASavedIntervalWithoutWaitingOutTheOldOne checks that a running
// worker reads the settings again within its poll, so an interval saved while it waits on an
// hour-long mark takes snapshots on the new interval right away.
func TestMemorySnapshotWorkerAppliesASavedIntervalWithoutWaitingOutTheOldOne(t *testing.T) {
	var mu sync.Mutex
	current := lib.MemorySnapshotSettings{Enabled: true, Interval: time.Hour, RetentionDays: 7}
	logs := &fakeSnapshotStore{}
	w := &memorySnapshots{
		store: livestoretest.New(t),
		settings: func() lib.MemorySnapshotSettings {
			mu.Lock()
			defer mu.Unlock()
			return current
		},
		logs:   logs,
		logger: noopTestLogger{},
		now:    time.Now,
		poll:   20 * time.Millisecond,
		stop:   make(chan struct{}),
	}
	w.done.Add(1)
	go w.run()
	waitForRows := func(n int) []*logstore.MemorySnapshot {
		deadline := time.Now().Add(5 * time.Second)
		for len(logs.written()) < n && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		return logs.written()
	}
	if got := waitForRows(1); len(got) != 1 {
		t.Fatalf("got %d rows, want the boot snapshot", len(got))
	}
	mu.Lock()
	current.Interval = time.Second
	mu.Unlock()
	got := waitForRows(2)
	close(w.stop)
	w.done.Wait()
	if len(got) < 2 {
		t.Fatal("no snapshot on the saved one-second interval; the worker is still waiting out the hour")
	}
	if got[1].IntervalSeconds != 1 {
		t.Fatalf("second snapshot interval %d s, want 1", got[1].IntervalSeconds)
	}
}
