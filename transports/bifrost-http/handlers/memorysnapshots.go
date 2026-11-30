package handlers

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

const (
	// memorySeriesDefaultPoints is how many points a series answers with when the caller asks for
	// none; memorySeriesMaxPoints is the most it answers with.
	memorySeriesDefaultPoints = 160
	memorySeriesMaxPoints     = 500
	// memoryRunningIntervals is how many of its own intervals a node counts as running after its
	// newest snapshot, as adaptive routing counts a node running after its newest heartbeat.
	memoryRunningIntervals = 3
	// memoryProcessMaxNodes bounds how many nodes one process read covers.
	memoryProcessMaxNodes = 10
	// memoryRowOverheadBytes approximates a snapshot row's columns and index entries apart from its
	// structures, for the storage estimate.
	memoryRowOverheadBytes = 256
)

// MemorySnapshotsHandler serves the In-Memory Data page: the snapshots each node saves to the logs
// store, read back by node, time and structure. Every route reads the logs store; without one they
// answer 503.
type MemorySnapshotsHandler struct {
	store  logstore.MemorySnapshotStore
	config *lib.Config
}

// NewMemorySnapshotsHandler returns the handler. store is nil when no logs store is configured.
func NewMemorySnapshotsHandler(store logstore.MemorySnapshotStore, config *lib.Config) (*MemorySnapshotsHandler, error) {
	if config == nil {
		return nil, errors.New("memory snapshots handler: config is required")
	}
	return &MemorySnapshotsHandler{store: store, config: config}, nil
}

// RegisterRoutes registers the in-memory data routes.
func (h *MemorySnapshotsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/cluster/memory", lib.ChainMiddlewares(h.getLatest, middlewares...))
	r.GET("/api/cluster/memory/nodes", lib.ChainMiddlewares(h.getNodes, middlewares...))
	r.GET("/api/cluster/memory/snapshot", lib.ChainMiddlewares(h.getSnapshot, middlewares...))
	r.GET("/api/cluster/memory/series", lib.ChainMiddlewares(h.getSeries, middlewares...))
	r.GET("/api/cluster/memory/process", lib.ChainMiddlewares(h.getProcess, middlewares...))
	r.GET("/api/cluster/memory/structure", lib.ChainMiddlewares(h.getStructure, middlewares...))
	r.GET("/api/cluster/memory/storage", lib.ChainMiddlewares(h.getStorage, middlewares...))
}

// memoryStructureJSON is one structure of a snapshot.
type memoryStructureJSON struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Entries       int64  `json:"entries"`
	Bytes         int64  `json:"bytes"`
	SizeEstimated bool   `json:"size_estimated"`
}

// memoryProcessJSON is the process's memory when a snapshot was taken.
type memoryProcessJSON struct {
	RSSBytes          int64  `json:"rss_bytes"`
	HeapInuseBytes    int64  `json:"heap_inuse_bytes"`
	MemoryLimitBytes  int64  `json:"memory_limit_bytes"`
	MemoryLimitSource string `json:"memory_limit_source"`
}

// memorySnapshotJSON is one snapshot as the page reads it.
type memorySnapshotJSON struct {
	NodeID          string                `json:"node_id"`
	ObservedAt      time.Time             `json:"observed_at"`
	IntervalSeconds int                   `json:"interval_seconds"`
	Process         memoryProcessJSON     `json:"process"`
	DataBytes       int64                 `json:"data_bytes"`
	Entries         int64                 `json:"entries"`
	Structures      []memoryStructureJSON `json:"structures"`
}

// memoryNodeJSON is one node with a snapshot in a window. RSSBytes, DataBytes and
// MemoryLimitBytes are from its newest snapshot there.
type memoryNodeJSON struct {
	NodeID           string    `json:"node_id"`
	FirstSeenAt      time.Time `json:"first_seen_at"`
	LastSeenAt       time.Time `json:"last_seen_at"`
	RunningUntil     time.Time `json:"running_until"`
	Running          bool      `json:"running"`
	RSSBytes         int64     `json:"rss_bytes"`
	DataBytes        int64     `json:"data_bytes"`
	MemoryLimitBytes int64     `json:"memory_limit_bytes"`
}

// memorySettingsJSON is how snapshots are taken and kept, as the page shows it.
type memorySettingsJSON struct {
	Recording       bool `json:"recording"`
	IntervalSeconds int  `json:"interval_seconds"`
	RetentionDays   int  `json:"retention_days"`
}

// available answers 503 and reports false when there is no logs store to read.
func (h *MemorySnapshotsHandler) available(ctx *fasthttp.RequestCtx) bool {
	if h.store == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "in-memory data needs a logs store, and none is configured")
		return false
	}
	return true
}

// settings returns the snapshot settings for a response.
func (h *MemorySnapshotsHandler) settings() memorySettingsJSON {
	s := h.config.MemorySnapshotSettings()
	return memorySettingsJSON{Recording: s.Enabled, IntervalSeconds: int(s.Interval / time.Second), RetentionDays: s.RetentionDays}
}

// getLatest handles GET /api/cluster/memory?at=<unix seconds>: the newest snapshot of every node
// running at at (now when omitted), with the snapshot settings.
func (h *MemorySnapshotsHandler) getLatest(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	at, ok := unixParam(ctx, "at", time.Now())
	if !ok {
		return
	}
	nodes, err := h.nodes(ctx, at.Add(-time.Duration(h.config.MemorySnapshotSettings().RetentionDays)*24*time.Hour), at)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the snapshot nodes: "+err.Error())
		return
	}
	out := make([]memorySnapshotJSON, 0, len(nodes))
	for _, n := range nodes {
		if !n.Running {
			continue
		}
		snap, err := h.store.LatestMemorySnapshot(ctx, n.NodeID, at)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to read a snapshot: "+err.Error())
			return
		}
		if snap == nil {
			continue
		}
		row, err := snapshotJSON(snap)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, row)
	}
	SendJSON(ctx, map[string]any{"settings": h.settings(), "nodes": out})
}

// getNodes handles GET /api/cluster/memory/nodes?start_time&end_time: the nodes with a snapshot in
// the window, running ones first by ID, then stopped ones, the most recently stopped first.
func (h *MemorySnapshotsHandler) getNodes(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	start, end, ok := windowParams(ctx)
	if !ok {
		return
	}
	nodes, err := h.nodes(ctx, start, end)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the snapshot nodes: "+err.Error())
		return
	}
	SendJSON(ctx, map[string]any{"nodes": nodes})
}

// nodes lists the nodes with a snapshot in [start, end], each running until its newest snapshot
// plus memoryRunningIntervals of the interval that snapshot was taken at, measured against end.
func (h *MemorySnapshotsHandler) nodes(ctx *fasthttp.RequestCtx, start, end time.Time) ([]memoryNodeJSON, error) {
	listed, err := h.store.ListMemorySnapshotNodes(ctx, start, end)
	if err != nil {
		return nil, err
	}
	out := make([]memoryNodeJSON, 0, len(listed))
	for _, n := range listed {
		interval := time.Duration(n.LastIntervalSeconds) * time.Second
		until := n.LastSeenAt.Add(memoryRunningIntervals * interval)
		out = append(out, memoryNodeJSON{
			NodeID: n.NodeID, FirstSeenAt: n.FirstSeenAt, LastSeenAt: n.LastSeenAt,
			RunningUntil: until, Running: !until.Before(end), RSSBytes: n.LastRSSBytes, DataBytes: n.LastDataBytes,
			MemoryLimitBytes: n.LastMemoryLimitBytes,
		})
	}
	sortMemoryNodes(out)
	return out, nil
}

// sortMemoryNodes puts running nodes first by ID, then stopped nodes, the most recently seen first.
func sortMemoryNodes(nodes []memoryNodeJSON) {
	slices.SortStableFunc(nodes, func(a, b memoryNodeJSON) int {
		if a.Running != b.Running {
			if a.Running {
				return -1
			}
			return 1
		}
		if !a.Running {
			if c := b.LastSeenAt.Compare(a.LastSeenAt); c != 0 {
				return c
			}
		}
		return strings.Compare(a.NodeID, b.NodeID)
	})
}

// getSnapshot handles GET /api/cluster/memory/snapshot?node_id&at: one node's newest snapshot at or
// before at, or 404 when it has none.
func (h *MemorySnapshotsHandler) getSnapshot(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	at, ok := unixParam(ctx, "at", time.Now())
	if !ok {
		return
	}
	snap, err := h.store.LatestMemorySnapshot(ctx, string(ctx.QueryArgs().Peek("node_id")), at)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the snapshot: "+err.Error())
		return
	}
	if snap == nil {
		SendError(ctx, fasthttp.StatusNotFound, "no snapshot of this node at or before that time")
		return
	}
	row, err := snapshotJSON(snap)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	SendJSON(ctx, row)
}

// memoryStructureSeriesJSON is one structure's figures at each point of a series; a structure a
// snapshot did not report reads 0 there.
type memoryStructureSeriesJSON struct {
	Bytes   []int64 `json:"bytes"`
	Entries []int64 `json:"entries"`
}

// getSeries handles GET /api/cluster/memory/series?node_id&start_time&end_time&max_points: one
// node's process figures and every structure's bytes and entries at up to max_points points, the
// newest snapshot in each equal part of the window.
func (h *MemorySnapshotsHandler) getSeries(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	start, end, ok := windowParams(ctx)
	if !ok {
		return
	}
	points, ok := pointsParam(ctx)
	if !ok {
		return
	}
	rows, err := h.store.MemorySnapshotSeries(ctx, string(ctx.QueryArgs().Peek("node_id")), start, end, points, true)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the series: "+err.Error())
		return
	}
	n := len(rows)
	t := make([]int64, n)
	rss, data, limit := make([]int64, n), make([]int64, n), make([]int64, n)
	structures := map[string]*memoryStructureSeriesJSON{}
	for i, row := range rows {
		t[i], rss[i], data[i], limit[i] = row.ObservedAt.Unix(), row.RSSBytes, row.DataBytes, row.MemoryLimitBytes
		decoded, err := logstore.DecodeMemoryStructures(row.Structures)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to read a snapshot's structures: "+err.Error())
			return
		}
		for _, st := range decoded {
			series, ok := structures[st.Name]
			if !ok {
				series = &memoryStructureSeriesJSON{Bytes: make([]int64, n), Entries: make([]int64, n)}
				structures[st.Name] = series
			}
			series.Bytes[i], series.Entries[i] = st.Bytes, st.Entries
		}
	}
	SendJSON(ctx, map[string]any{
		"start_time": start.Unix(), "end_time": end.Unix(), "node_id": string(ctx.QueryArgs().Peek("node_id")),
		"points":     map[string]any{"t": t, "rss_bytes": rss, "data_bytes": data, "memory_limit_bytes": limit},
		"structures": structures,
	})
}

// memoryProcessSeriesJSON is one node's process figures over a window.
type memoryProcessSeriesJSON struct {
	NodeID    string  `json:"node_id"`
	T         []int64 `json:"t"`
	RSSBytes  []int64 `json:"rss_bytes"`
	DataBytes []int64 `json:"data_bytes"`
}

// getProcess handles GET /api/cluster/memory/process?node_ids=a,b&start_time&end_time&max_points:
// the process figures of up to memoryProcessMaxNodes nodes, read without their structures.
func (h *MemorySnapshotsHandler) getProcess(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	start, end, ok := windowParams(ctx)
	if !ok {
		return
	}
	points, ok := pointsParam(ctx)
	if !ok {
		return
	}
	ids := strings.Split(string(ctx.QueryArgs().Peek("node_ids")), ",")
	if len(ids) > memoryProcessMaxNodes {
		SendError(ctx, fasthttp.StatusBadRequest, "node_ids names more than "+strconv.Itoa(memoryProcessMaxNodes)+" nodes")
		return
	}
	out := make([]memoryProcessSeriesJSON, 0, len(ids))
	for _, id := range ids {
		rows, err := h.store.MemorySnapshotSeries(ctx, id, start, end, points, false)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the series: "+err.Error())
			return
		}
		series := memoryProcessSeriesJSON{NodeID: id, T: make([]int64, len(rows)), RSSBytes: make([]int64, len(rows)), DataBytes: make([]int64, len(rows))}
		for i, row := range rows {
			series.T[i], series.RSSBytes[i], series.DataBytes[i] = row.ObservedAt.Unix(), row.RSSBytes, row.DataBytes
		}
		out = append(out, series)
	}
	SendJSON(ctx, map[string]any{"start_time": start.Unix(), "end_time": end.Unix(), "nodes": out})
}

// memoryStructureNodeJSON is one structure's figures on one node over a window.
type memoryStructureNodeJSON struct {
	NodeID  string  `json:"node_id"`
	Running bool    `json:"running"`
	T       []int64 `json:"t"`
	Entries []int64 `json:"entries"`
	Bytes   []int64 `json:"bytes"`
}

// getStructure handles GET /api/cluster/memory/structure?name&start_time&end_time&max_points: one
// structure's entries and bytes on every node with a snapshot in the window.
func (h *MemorySnapshotsHandler) getStructure(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	name := string(ctx.QueryArgs().Peek("name"))
	if name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	start, end, ok := windowParams(ctx)
	if !ok {
		return
	}
	points, ok := pointsParam(ctx)
	if !ok {
		return
	}
	nodes, err := h.nodes(ctx, start, end)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the snapshot nodes: "+err.Error())
		return
	}
	out := make([]memoryStructureNodeJSON, 0, len(nodes))
	for _, n := range nodes {
		rows, err := h.store.MemorySnapshotSeries(ctx, n.NodeID, start, end, points, true)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the series: "+err.Error())
			return
		}
		series := memoryStructureNodeJSON{NodeID: n.NodeID, Running: n.Running}
		for _, row := range rows {
			decoded, err := logstore.DecodeMemoryStructures(row.Structures)
			if err != nil {
				SendError(ctx, fasthttp.StatusInternalServerError, "failed to read a snapshot's structures: "+err.Error())
				return
			}
			for _, st := range decoded {
				if st.Name == name {
					series.T = append(series.T, row.ObservedAt.Unix())
					series.Entries = append(series.Entries, st.Entries)
					series.Bytes = append(series.Bytes, st.Bytes)
					break
				}
			}
		}
		out = append(out, series)
	}
	SendJSON(ctx, map[string]any{"start_time": start.Unix(), "end_time": end.Unix(), "name": name, "series": out})
}

// getStorage handles GET /api/cluster/memory/storage: how many snapshot rows the logs store holds,
// an estimate of one row's size from the newest snapshot, how many nodes saved one in the last day,
// and the database kind, for the Settings page's storage estimate.
func (h *MemorySnapshotsHandler) getStorage(ctx *fasthttp.RequestCtx) {
	if !h.available(ctx) {
		return
	}
	rows, err := h.store.MemorySnapshotRowCount(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to count the snapshots: "+err.Error())
		return
	}
	perRow := int64(0)
	nodes, err := h.store.ListMemorySnapshotNodes(ctx, time.Now().Add(-24*time.Hour), time.Now())
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the snapshot nodes: "+err.Error())
		return
	}
	if len(nodes) > 0 {
		snap, err := h.store.LatestMemorySnapshot(ctx, nodes[0].NodeID, time.Now())
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to read a snapshot: "+err.Error())
			return
		}
		if snap != nil {
			perRow = int64(len(snap.Structures)) + memoryRowOverheadBytes
		}
	}
	kind := ""
	if h.config.LogsStoreConfig != nil {
		kind = string(h.config.LogsStoreConfig.Type)
	}
	SendJSON(ctx, map[string]any{"rows": rows, "bytes_per_row_estimate": perRow, "store_kind": kind, "nodes": len(nodes)})
}

// snapshotJSON turns a stored snapshot into its response, decoding its structures.
func snapshotJSON(s *logstore.MemorySnapshot) (memorySnapshotJSON, error) {
	decoded, err := logstore.DecodeMemoryStructures(s.Structures)
	if err != nil {
		return memorySnapshotJSON{}, errors.New("failed to read a snapshot's structures: " + err.Error())
	}
	structures := make([]memoryStructureJSON, len(decoded))
	for i, st := range decoded {
		structures[i] = memoryStructureJSON{Name: st.Name, Kind: st.Kind, Entries: st.Entries, Bytes: st.Bytes, SizeEstimated: st.SizeEstimated}
	}
	return memorySnapshotJSON{
		NodeID: s.NodeID, ObservedAt: s.ObservedAt, IntervalSeconds: s.IntervalSeconds,
		Process:   memoryProcessJSON{RSSBytes: s.RSSBytes, HeapInuseBytes: s.HeapInuseBytes, MemoryLimitBytes: s.MemoryLimitBytes, MemoryLimitSource: s.MemoryLimitSource},
		DataBytes: s.DataBytes, Entries: s.Entries, Structures: structures,
	}, nil
}

// unixParam reads a Unix-seconds query parameter, def when it is absent; it answers 400 and
// reports false when it is not a number.
func unixParam(ctx *fasthttp.RequestCtx, name string, def time.Time) (time.Time, bool) {
	raw := string(ctx.QueryArgs().Peek(name))
	if raw == "" {
		return def, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, name+" must be Unix seconds")
		return time.Time{}, false
	}
	return time.Unix(v, 0).UTC(), true
}

// windowParams reads start_time and end_time, both required, answering 400 when either is missing,
// not a number, or out of order.
func windowParams(ctx *fasthttp.RequestCtx) (time.Time, time.Time, bool) {
	if len(ctx.QueryArgs().Peek("start_time")) == 0 || len(ctx.QueryArgs().Peek("end_time")) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "start_time and end_time are required")
		return time.Time{}, time.Time{}, false
	}
	start, ok := unixParam(ctx, "start_time", time.Time{})
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	end, ok := unixParam(ctx, "end_time", time.Time{})
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if end.Before(start) {
		SendError(ctx, fasthttp.StatusBadRequest, "end_time is before start_time")
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}

// pointsParam reads max_points, memorySeriesDefaultPoints when absent, answering 400 when it is not
// between 1 and memorySeriesMaxPoints.
func pointsParam(ctx *fasthttp.RequestCtx) (int, bool) {
	raw := string(ctx.QueryArgs().Peek("max_points"))
	if raw == "" {
		return memorySeriesDefaultPoints, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 || v > memorySeriesMaxPoints {
		SendError(ctx, fasthttp.StatusBadRequest, "max_points must be between 1 and "+strconv.Itoa(memorySeriesMaxPoints))
		return 0, false
	}
	return v, true
}
