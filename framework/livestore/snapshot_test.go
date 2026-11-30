package livestore

import (
	"context"
	"crypto/md5"
	"fmt"
	"strings"
	"testing"
	"time"
)

// bigSet is an interned value large enough that counting it on every record would show.
type bigSet struct {
	Tag  string
	Body string
}

// holder is a record that holds a large interned part and a small string of its own.
type holder struct {
	ID   string
	Name string
	Set  *bigSet
}

// snapshotByName returns the stats Snapshot reports, keyed by name.
func snapshotByName(t *testing.T, s *Store) map[string]StructureStats {
	t.Helper()
	out := map[string]StructureStats{}
	for _, st := range s.Snapshot(0) {
		if _, dup := out[st.Name]; dup {
			t.Fatalf("structure %q reported twice", st.Name)
		}
		out[st.Name] = st
	}
	return out
}

// newSnapshotStore returns a loaded store with a collection of n holders sharing one large interned
// set, a unique index and a negative-lookup table on the collection.
func newSnapshotStore(t *testing.T, n int) (*Store, *Collection[holder]) {
	t.Helper()
	s := newStore()
	t.Cleanup(s.Close)
	sets, err := s.RegisterInterned(Kind("big_set"), func(b *bigSet) Hash { return md5.Sum([]byte(b.Tag)) })
	if err != nil {
		t.Fatal(err)
	}
	load := emptyLoader[holder]()
	load.ID = func(h *holder) string { return h.ID }
	holders, err := s.Register(Kind("holder"), nil, load,
		UniqueIndex("name", func(h *holder) string { return h.Name }),
		Interns(sets, func(h *holder) **bigSet { return &h.Set }),
		WithNegativeTTL[holder](time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	recs := make([]Record, 0, n)
	for i := range n {
		recs = append(recs, Rec(holders, &holder{
			ID:   fmt.Sprintf("h%05d", i),
			Name: fmt.Sprintf("name-%05d", i),
			Set:  &bigSet{Tag: "shared", Body: strings.Repeat("x", 64<<10)},
		}))
	}
	if err := s.LoadRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	return s, holders
}

// TestSnapshotCountsEveryStructureOnce checks that Snapshot reports a collection, an interned pool,
// a table, a view and a cache with the entries each holds, a cache's two tables as one row, a
// collection's negative-lookup table under the collection, and a table marked HoldsHandles with its
// count but no size.
func TestSnapshotCountsEveryStructureOnce(t *testing.T) {
	ctx := context.Background()
	s, holders := newSnapshotStore(t, 300)
	if _, ok, _ := holders.Load(ctx, "missing"); ok {
		t.Fatal("a missing holder must not load")
	}

	usage, err := s.NewTable[string, int64](ctx, "usage", WithTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		usage.Put(fmt.Sprintf("k%d", i), int64(i))
	}
	programs, err := s.NewTable[string, func()](ctx, "programs", HoldsHandles())
	if err != nil {
		t.Fatal(err)
	}
	programs.Put("p", func() {})
	view := newTable[string, []string](internalPrefix+"derived", tableOptions{})
	if err := s.addTable(view.Name(), view, ""); err != nil {
		t.Fatal(err)
	}
	view.Put("a", []string{"x", "y"})
	cache, err := s.NewCache[string](ctx, "tokens")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		key := fmt.Sprintf("t%d", i)
		if _, err := cache.Fill(ctx, key, func() (string, string, error) { return "value-" + key, "row-" + key, nil }); err != nil {
			t.Fatal(err)
		}
	}

	got := snapshotByName(t, s)
	want := []struct {
		name      string
		kind      StructureKind
		entries   int
		estimated bool
	}{
		{"holder", StructureCollection, 300, true},
		{"big_set", StructureInterned, 1, true},
		{"usage", StructureTable, 1000, true},
		{"programs", StructureTable, 1, false},
		{"derived", StructureView, 1, true},
		{"tokens", StructureCache, 5, true},
	}
	for _, w := range want {
		st, ok := got[w.name]
		if !ok {
			t.Fatalf("no row for %q in %v", w.name, got)
		}
		if st.Kind != w.kind || st.Entries != w.entries || st.SizeEstimated != w.estimated {
			t.Fatalf("%s: got kind %s, %d entries, estimated %v; want %s, %d, %v", w.name, st.Kind, st.Entries, st.SizeEstimated, w.kind, w.entries, w.estimated)
		}
		if w.estimated && st.Bytes <= 0 {
			t.Fatalf("%s: estimated size %d, want above zero", w.name, st.Bytes)
		}
		if !w.estimated && st.Bytes != 0 {
			t.Fatalf("%s: size %d for a structure that is not estimated", w.name, st.Bytes)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: a cache's tables and a negative table must not report on their own: %v", len(got), len(want), got)
	}
}

// TestSnapshotCountsAnInternedPartInItsPoolOnly checks that a record's interned part is counted once,
// in the pool's row, and not again on every record that holds it.
func TestSnapshotCountsAnInternedPartInItsPoolOnly(t *testing.T) {
	s, _ := newSnapshotStore(t, 300)
	got := snapshotByName(t, s)
	pool, holders := got["big_set"], got["holder"]
	if pool.Bytes < 64<<10 {
		t.Fatalf("pool: %d bytes, want at least the 64 KiB body", pool.Bytes)
	}
	if holders.Bytes >= 300*(64<<10)/10 {
		t.Fatalf("holders: %d bytes; the shared 64 KiB body must not be counted per record", holders.Bytes)
	}
}

// TestSnapshotLeavesOutADroppedTable checks that a dropped table is no longer reported.
func TestSnapshotLeavesOutADroppedTable(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	t.Cleanup(s.Close)
	tbl, err := s.NewTable[string, string](ctx, "gone")
	if err != nil {
		t.Fatal(err)
	}
	tbl.Put("a", "b")
	if err := s.DropTable(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, ok := snapshotByName(t, s)["gone"]; ok {
		t.Fatal("a dropped table must not be reported")
	}
}

// TestSnapshotSizeGrowsWithEntries checks that the estimate tracks how much a structure holds: ten
// times the entries of the same shape read about ten times the memory.
func TestSnapshotSizeGrowsWithEntries(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	t.Cleanup(s.Close)
	small, err := s.NewTable[string, string](ctx, "small")
	if err != nil {
		t.Fatal(err)
	}
	large, err := s.NewTable[string, string](ctx, "large")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("v", 200)
	for i := range 1000 {
		small.Put(fmt.Sprintf("k%06d", i), body+fmt.Sprint(i))
	}
	for i := range 10000 {
		large.Put(fmt.Sprintf("k%06d", i), body+fmt.Sprint(i))
	}
	got := snapshotByName(t, s)
	ratio := float64(got["large"].Bytes) / float64(got["small"].Bytes)
	if ratio < 7 || ratio > 13 {
		t.Fatalf("large/small = %.1f (%d / %d bytes), want about 10", ratio, got["large"].Bytes, got["small"].Bytes)
	}
}

// benchProvider is a nested part of benchRecord, shaped like a key's provider config.
type benchProvider struct {
	Name   string
	Weight float64
	Models []string
}

// benchRecord is shaped like a configuration record (scalars, strings, a slice of nested structs
// and a small map), so the size walk visits about as many values per entry as it does on a real
// record.
type benchRecord struct {
	ID          string
	Name        string
	Description string
	Budget      int64
	Tags        []string
	Providers   []benchProvider
	Meta        map[string]string
}

// newBenchRecord returns record i, with strings of its own so no two records share memory.
func newBenchRecord(i int) *benchRecord {
	return &benchRecord{
		ID:          fmt.Sprintf("rec-%08d", i),
		Name:        fmt.Sprintf("name-%08d", i),
		Description: fmt.Sprintf("record %d of the snapshot benchmark", i),
		Budget:      int64(i),
		Tags:        []string{fmt.Sprintf("team-%d", i%97), fmt.Sprintf("env-%d", i%3)},
		Providers: []benchProvider{
			{Name: "openai", Weight: 0.7, Models: []string{fmt.Sprintf("gpt-%d", i%5), "gpt-mini", "gpt-nano"}},
			{Name: "anthropic", Weight: 0.3, Models: []string{fmt.Sprintf("claude-%d", i%7), "claude-small"}},
		},
		Meta: map[string]string{"owner": fmt.Sprintf("user-%d", i), "region": "us-east-1"},
	}
}

// newSnapshotBench returns a loaded store holding the given records in a collection with a unique
// index, and n entries in a table of counters, the shape of a large deployment's biggest
// structures.
func newSnapshotBench(b *testing.B, recs []*benchRecord, n int) *Store {
	b.Helper()
	ctx := context.Background()
	s := newStore()
	b.Cleanup(s.Close)
	load := emptyLoader[benchRecord]()
	load.ID = func(r *benchRecord) string { return r.ID }
	records, err := s.Register(Kind("bench_record"), nil, load, UniqueIndex("name", func(r *benchRecord) string { return r.Name }))
	if err != nil {
		b.Fatal(err)
	}
	loaded := make([]Record, len(recs))
	for i, r := range recs {
		loaded[i] = Rec(records, r)
	}
	if err := s.LoadRecords(ctx, loaded); err != nil {
		b.Fatal(err)
	}
	usage, err := s.NewTable[string, int64](ctx, "bench_usage")
	if err != nil {
		b.Fatal(err)
	}
	for i := range n {
		usage.Put(fmt.Sprintf("usage-%08d", i), int64(i))
	}
	return s
}

// BenchmarkSnapshot measures one Snapshot of a store whose collection and table each hold n
// entries. Snapshot samples a fixed number of entries per structure, so its time and memory stay
// flat as n grows. "records past the walk bounds" holds records that reach far more than the walk
// visits, so it measures the most one structure can cost.
func BenchmarkSnapshot(b *testing.B) {
	for _, n := range []int{1_000, 100_000, 1_000_000} {
		b.Run(fmt.Sprintf("entries=%d", n), func(b *testing.B) {
			recs := make([]*benchRecord, n)
			for i := range recs {
				recs[i] = newBenchRecord(i)
			}
			s := newSnapshotBench(b, recs, n)
			b.ReportAllocs()
			for b.Loop() {
				s.Snapshot(0)
			}
		})
	}
	b.Run("records past the walk bounds", func(b *testing.B) {
		// Every record reaches the same large graph: a 20,000-element slice and map, and 100
		// providers of 100 models each. The walk forgets what it saw between entries, so each
		// sampled entry walks the graph until maxWalkNodes stops it, the most one entry can cost.
		const width = 20_000
		tags := make([]string, width)
		meta := make(map[string]string, width)
		for i := range tags {
			tags[i] = fmt.Sprintf("key-%05d", i)
			meta[tags[i]] = tags[i]
		}
		providers := make([]benchProvider, 100)
		for i := range providers {
			models := make([]string, 100)
			for j := range models {
				models[j] = fmt.Sprintf("model-%d-%d", i, j)
			}
			providers[i] = benchProvider{Name: fmt.Sprintf("provider-%d", i), Models: models}
		}
		recs := make([]*benchRecord, 100_000)
		for i := range recs {
			r := newBenchRecord(i)
			r.Tags, r.Meta, r.Providers = tags, meta, providers
			recs[i] = r
		}
		s := newSnapshotBench(b, recs, 0)
		b.ReportAllocs()
		for b.Loop() {
			s.Snapshot(0)
		}
	})
}
