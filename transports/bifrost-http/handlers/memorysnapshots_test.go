package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// fakeMemoryStore holds snapshots in a slice and answers the store's reads from it, without
// thinning, so a test controls exactly which rows a route sees.
type fakeMemoryStore struct {
	rows []logstore.MemorySnapshot
}

// InsertMemorySnapshot appends a snapshot.
func (f *fakeMemoryStore) InsertMemorySnapshot(_ context.Context, s *logstore.MemorySnapshot) error {
	f.rows = append(f.rows, *s)
	return nil
}

// ListMemorySnapshotNodes reports every node with a snapshot in the window, from its rows.
func (f *fakeMemoryStore) ListMemorySnapshotNodes(_ context.Context, start, end time.Time) ([]logstore.MemorySnapshotNode, error) {
	byNode := map[string]*logstore.MemorySnapshotNode{}
	var order []string
	for _, r := range f.rows {
		if r.ObservedAt.Before(start) || r.ObservedAt.After(end) {
			continue
		}
		n, ok := byNode[r.NodeID]
		if !ok {
			n = &logstore.MemorySnapshotNode{NodeID: r.NodeID, FirstSeenAt: r.ObservedAt}
			byNode[r.NodeID] = n
			order = append(order, r.NodeID)
		}
		if !r.ObservedAt.Before(n.LastSeenAt) {
			n.LastSeenAt, n.LastIntervalSeconds, n.LastRSSBytes, n.LastDataBytes = r.ObservedAt, r.IntervalSeconds, r.RSSBytes, r.DataBytes
			n.LastMemoryLimitBytes = r.MemoryLimitBytes
		}
	}
	out := make([]logstore.MemorySnapshotNode, 0, len(order))
	for _, id := range order {
		out = append(out, *byNode[id])
	}
	return out, nil
}

// LatestMemorySnapshot returns the node's newest row at or before at.
func (f *fakeMemoryStore) LatestMemorySnapshot(_ context.Context, nodeID string, at time.Time) (*logstore.MemorySnapshot, error) {
	var best *logstore.MemorySnapshot
	for i := range f.rows {
		r := &f.rows[i]
		if r.NodeID == nodeID && !r.ObservedAt.After(at) && (best == nil || r.ObservedAt.After(best.ObservedAt)) {
			best = r
		}
	}
	return best, nil
}

// MemorySnapshotSeries returns the node's rows in the window, oldest first.
func (f *fakeMemoryStore) MemorySnapshotSeries(_ context.Context, nodeID string, start, end time.Time, _ int, withStructures bool) ([]logstore.MemorySnapshot, error) {
	var out []logstore.MemorySnapshot
	for _, r := range f.rows {
		if r.NodeID == nodeID && !r.ObservedAt.Before(start) && !r.ObservedAt.After(end) {
			if !withStructures {
				r.Structures = ""
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// DeleteMemorySnapshotsBatch deletes nothing.
func (f *fakeMemoryStore) DeleteMemorySnapshotsBatch(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// MemorySnapshotRowCount counts the rows.
func (f *fakeMemoryStore) MemorySnapshotRowCount(context.Context) (int64, error) {
	return int64(len(f.rows)), nil
}

// ReconcileMemorySnapshotTTL does nothing.
func (f *fakeMemoryStore) ReconcileMemorySnapshotTTL(context.Context, int) error { return nil }

// memoryRow builds a snapshot of node at t with the given structures (name to entries; bytes are
// ten times the entries).
func memoryRow(t *testing.T, node string, at time.Time, structures map[string]int64) logstore.MemorySnapshot {
	t.Helper()
	list := make([]logstore.MemoryStructure, 0, len(structures))
	var entries, data int64
	for name, n := range structures {
		list = append(list, logstore.MemoryStructure{Name: name, Kind: "collection", Entries: n, Bytes: 10 * n, SizeEstimated: true})
		entries += n
		data += 10 * n
	}
	encoded, err := logstore.EncodeMemoryStructures(list)
	require.NoError(t, err)
	return logstore.MemorySnapshot{ID: fmt.Sprintf("%s-%d", node, at.Unix()), NodeID: node, ObservedAt: at, IntervalSeconds: 300, RSSBytes: 1000, DataBytes: data, Entries: entries, Structures: encoded}
}

// getMemory calls a route and decodes its JSON body into out, returning the status code.
func getMemory(t *testing.T, h *MemorySnapshotsHandler, handle func(*fasthttp.RequestCtx), uri string, out any) int {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(uri)
	handle(ctx)
	if out != nil && ctx.Response.StatusCode() == fasthttp.StatusOK {
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), out), string(ctx.Response.Body()))
	}
	return ctx.Response.StatusCode()
}

// newMemoryHandler returns a handler over store with default snapshot settings.
func newMemoryHandler(t *testing.T, store logstore.MemorySnapshotStore) *MemorySnapshotsHandler {
	t.Helper()
	h, err := NewMemorySnapshotsHandler(store, &lib.Config{ClientConfig: &configstore.ClientConfig{}})
	require.NoError(t, err)
	return h
}

// TestMemoryNodesCountANodeRunningForThreeIntervalsAfterItsNewestSnapshot checks the running rule
// adaptive routing uses: a node runs until its newest snapshot plus three of its intervals,
// measured against the window's end, and running nodes come first.
func TestMemoryNodesCountANodeRunningForThreeIntervalsAfterItsNewestSnapshot(t *testing.T) {
	end := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	store := &fakeMemoryStore{rows: []logstore.MemorySnapshot{
		memoryRow(t, "b", end.Add(-10*time.Minute), map[string]int64{"virtual_key": 1}),
		memoryRow(t, "a", end.Add(-20*time.Minute), map[string]int64{"virtual_key": 1}),
	}}
	store.rows[0].MemoryLimitBytes, store.rows[1].MemoryLimitBytes = 8<<30, 4<<30
	h := newMemoryHandler(t, store)
	var got struct {
		Nodes []memoryNodeJSON `json:"nodes"`
	}
	uri := fmt.Sprintf("/api/cluster/memory/nodes?start_time=%d&end_time=%d", end.Add(-time.Hour).Unix(), end.Unix())
	require.Equal(t, fasthttp.StatusOK, getMemory(t, h, h.getNodes, uri, &got))
	require.Len(t, got.Nodes, 2)
	assert.Equal(t, "b", got.Nodes[0].NodeID, "a running node comes first")
	assert.True(t, got.Nodes[0].Running, "10 minutes after a 5-minute snapshot is within three intervals")
	assert.False(t, got.Nodes[1].Running, "20 minutes is past three intervals")
	assert.True(t, got.Nodes[1].RunningUntil.Equal(end.Add(-5*time.Minute)))
	assert.Equal(t, int64(8<<30), got.Nodes[0].MemoryLimitBytes, "each node carries its own memory limit")
	assert.Equal(t, int64(4<<30), got.Nodes[1].MemoryLimitBytes)
}

// TestMemoryLatestReturnsOnlyRunningNodes checks that the latest snapshots leave out a node that has
// stopped, and carry the snapshot settings.
func TestMemoryLatestReturnsOnlyRunningNodes(t *testing.T) {
	at := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	store := &fakeMemoryStore{rows: []logstore.MemorySnapshot{
		memoryRow(t, "a", at.Add(-time.Minute), map[string]int64{"virtual_key": 3}),
		memoryRow(t, "old", at.Add(-2*time.Hour), map[string]int64{"virtual_key": 2}),
	}}
	h := newMemoryHandler(t, store)
	var got struct {
		Settings memorySettingsJSON   `json:"settings"`
		Nodes    []memorySnapshotJSON `json:"nodes"`
	}
	require.Equal(t, fasthttp.StatusOK, getMemory(t, h, h.getLatest, fmt.Sprintf("/api/cluster/memory?at=%d", at.Unix()), &got))
	require.Len(t, got.Nodes, 1)
	assert.Equal(t, "a", got.Nodes[0].NodeID)
	assert.Equal(t, int64(3), got.Nodes[0].Structures[0].Entries)
	assert.Equal(t, memorySettingsJSON{Recording: true, IntervalSeconds: 300, RetentionDays: 7}, got.Settings)
}

// TestMemorySeriesAlignsStructuresWithThePoints checks that every structure has a value at every
// point, 0 where a snapshot did not report it.
func TestMemorySeriesAlignsStructuresWithThePoints(t *testing.T) {
	end := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	store := &fakeMemoryStore{rows: []logstore.MemorySnapshot{
		memoryRow(t, "", end.Add(-10*time.Minute), map[string]int64{"virtual_key": 1}),
		memoryRow(t, "", end.Add(-5*time.Minute), map[string]int64{"virtual_key": 2, "usage": 7}),
	}}
	h := newMemoryHandler(t, store)
	var got struct {
		Points struct {
			T []int64 `json:"t"`
		} `json:"points"`
		Structures map[string]memoryStructureSeriesJSON `json:"structures"`
	}
	uri := fmt.Sprintf("/api/cluster/memory/series?start_time=%d&end_time=%d", end.Add(-time.Hour).Unix(), end.Unix())
	require.Equal(t, fasthttp.StatusOK, getMemory(t, h, h.getSeries, uri, &got))
	require.Len(t, got.Points.T, 2)
	assert.Equal(t, []int64{1, 2}, got.Structures["virtual_key"].Entries)
	assert.Equal(t, []int64{0, 7}, got.Structures["usage"].Entries)
	assert.Equal(t, []int64{0, 70}, got.Structures["usage"].Bytes)
}

// TestMemoryStructureReadsOneStructureOnEveryNode checks that the structure route returns the named
// structure's figures per node and nothing of the others.
func TestMemoryStructureReadsOneStructureOnEveryNode(t *testing.T) {
	end := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	store := &fakeMemoryStore{rows: []logstore.MemorySnapshot{
		memoryRow(t, "a", end.Add(-5*time.Minute), map[string]int64{"virtual_key": 4, "usage": 9}),
		memoryRow(t, "b", end.Add(-5*time.Minute), map[string]int64{"virtual_key": 5}),
	}}
	h := newMemoryHandler(t, store)
	var got struct {
		Series []memoryStructureNodeJSON `json:"series"`
	}
	uri := fmt.Sprintf("/api/cluster/memory/structure?name=virtual_key&start_time=%d&end_time=%d", end.Add(-time.Hour).Unix(), end.Unix())
	require.Equal(t, fasthttp.StatusOK, getMemory(t, h, h.getStructure, uri, &got))
	require.Len(t, got.Series, 2)
	assert.Equal(t, []int64{4}, got.Series[0].Entries)
	assert.Equal(t, []int64{5}, got.Series[1].Entries)
}

// TestMemoryRoutesNeedALogsStoreAndAWindow checks that every route answers 503 without a logs store
// and that a missing or reversed window is refused.
func TestMemoryRoutesNeedALogsStoreAndAWindow(t *testing.T) {
	none := newMemoryHandler(t, nil)
	for _, handle := range []func(*fasthttp.RequestCtx){none.getLatest, none.getNodes, none.getSnapshot, none.getSeries, none.getProcess, none.getStructure, none.getStorage} {
		assert.Equal(t, fasthttp.StatusServiceUnavailable, getMemory(t, none, handle, "/api/cluster/memory", nil))
	}
	h := newMemoryHandler(t, &fakeMemoryStore{})
	assert.Equal(t, fasthttp.StatusBadRequest, getMemory(t, h, h.getSeries, "/api/cluster/memory/series", nil))
	assert.Equal(t, fasthttp.StatusBadRequest, getMemory(t, h, h.getSeries, "/api/cluster/memory/series?start_time=20&end_time=10", nil))
	assert.Equal(t, fasthttp.StatusBadRequest, getMemory(t, h, h.getSeries, "/api/cluster/memory/series?start_time=10&end_time=20&max_points=0", nil))
	assert.Equal(t, fasthttp.StatusNotFound, getMemory(t, h, h.getSnapshot, "/api/cluster/memory/snapshot?at=10", nil))
}
