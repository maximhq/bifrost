package livestore

import (
	"context"
	"crypto/md5"
	"fmt"
	"math"
	"net/url"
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
	cache, err := s.NewCache[string, string](ctx, "tokens", func(key string) string { return key },
		func(_ context.Context, key string) (string, string, error) { return "value-" + key, "row-" + key, nil })
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if _, err := cache.Get(ctx, fmt.Sprintf("t%d", i)); err != nil {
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

// linked is a record whose URL a pool shares. url.URL comes from another package, so the size walk
// reaches the pool check for it instead of skipping it as one of this package's types.
type linked struct {
	ID  string
	URL *url.URL
}

// TestSnapshotCountsAnInternedPartInItsPoolOnly checks that a part a pool shares is counted once,
// in the pool's row, and not again on every record that holds it.
func TestSnapshotCountsAnInternedPartInItsPoolOnly(t *testing.T) {
	s := newStore()
	t.Cleanup(s.Close)
	urls, err := s.RegisterInterned(Kind("shared_url"), func(u *url.URL) Hash { return md5.Sum([]byte(u.String())) })
	if err != nil {
		t.Fatal(err)
	}
	load := emptyLoader[linked]()
	load.ID = func(l *linked) string { return l.ID }
	links, err := s.Register(Kind("linked"), nil, load, Interns(urls, func(l *linked) **url.URL { return &l.URL }))
	if err != nil {
		t.Fatal(err)
	}
	path := "/" + strings.Repeat("x", 64<<10)
	recs := make([]Record, 0, 300)
	for i := range 300 {
		recs = append(recs, Rec(links, &linked{ID: fmt.Sprintf("l%05d", i), URL: &url.URL{Scheme: "https", Host: "example.com", Path: path}}))
	}
	if err := s.LoadRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	got := snapshotByName(t, s)
	pool, records := got["shared_url"], got["linked"]
	if pool.Bytes < 64<<10 {
		t.Fatalf("pool: %d bytes, want at least the 64 KiB path", pool.Bytes)
	}
	if records.Bytes >= 300*(64<<10)/10 {
		t.Fatalf("records: %d bytes; the shared 64 KiB path must not be counted per record", records.Bytes)
	}
}

// TestSnapshotCountsACollectionsNegativeLookups checks that the lookups a collection remembers as
// missing are counted in the collection's row.
func TestSnapshotCountsACollectionsNegativeLookups(t *testing.T) {
	s, holders := newSnapshotStore(t, 10)
	before := snapshotByName(t, s)["holder"].Bytes
	for i := range 1000 {
		holders.negative.Put(fmt.Sprintf("missing-%04d", i), struct{}{})
	}
	after := snapshotByName(t, s)["holder"].Bytes
	if after-before < 16_000 {
		t.Fatalf("1000 remembered misses add %d bytes, want at least their 16-byte keys", after-before)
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

// TestSnapshotCountsALabeledTablesLabelIndex checks that a table's estimate includes its label
// index: two tables hold the same entries and differ only by their labels, and the labeled one
// reports the same count and at least the label strings' memory more.
func TestSnapshotCountsALabeledTablesLabelIndex(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	t.Cleanup(s.Close)
	plain, err := s.NewTable[string, string](ctx, "plain")
	if err != nil {
		t.Fatal(err)
	}
	labeled, err := s.NewTable[string, string](ctx, "labeled", WithLabels(func(k, _ string) []string {
		return []string{"caller=" + k, "client=" + k[:2]}
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		key := fmt.Sprintf("k%06d", i)
		plain.Put(key, "v")
		labeled.Put(key, "v")
	}
	got := snapshotByName(t, s)
	if got["labeled"].Entries != got["plain"].Entries {
		t.Fatalf("labeled table reports %d entries, want %d: labels add none", got["labeled"].Entries, got["plain"].Entries)
	}
	// Each entry has a label of its own, so the index holds at least those 1000 strings.
	atLeast := int64(1000) * int64(stringHeader+uintptr(len("caller=k000000")))
	if extra := got["labeled"].Bytes - got["plain"].Bytes; extra < atLeast {
		t.Fatalf("labeled table reports %d bytes more than plain, want at least %d: the label index is not counted", extra, atLeast)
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

// TestScaleKeepsAnEstimateWhoseProductWouldOverflow checks that scaling a sampled sum to the whole
// structure gives the right total when the sum times the entry count exceeds int64, as long as the
// total itself fits.
func TestScaleKeepsAnEstimateWhoseProductWouldOverflow(t *testing.T) {
	if got, want := scale(1<<40, 1<<20, 1<<30), int64(1)<<50; got != want {
		t.Fatalf("scale(2^40, 2^20, 2^30) = %d, want %d", got, want)
	}
	if got, want := scale(1000, 3, 7), int64(2333); got != want {
		t.Fatalf("scale(1000, 3, 7) = %d, want %d", got, want)
	}
}

// TestSnapshotWalksNoMoreEntriesThanItsSample checks that a small sample bounds the walk for the
// whole structure, not per shard: a sample of one walks one record of a collection and one entry
// (its key and value) of a table, however many shards hold entries.
func TestSnapshotWalksNoMoreEntriesThanItsSample(t *testing.T) {
	ctx := context.Background()
	s, holders := newSnapshotStore(t, 600)
	usage, err := s.NewTable[string, int64](ctx, "usage")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		usage.Put(fmt.Sprintf("k%d", i), int64(i))
	}
	z := newSizer(nil)
	if st := holders.stats(z, 1); st.Entries != 600 {
		t.Fatalf("collection: %d entries, want 600", st.Entries)
	}
	if z.walks > 1 {
		t.Fatalf("collection: walked %d records for a sample of one", z.walks)
	}
	z = newSizer(nil)
	if st := usage.stats(z, 1); st.Entries != 600 {
		t.Fatalf("table: %d entries, want 600", st.Entries)
	}
	if z.walks > 2 {
		t.Fatalf("table: started %d walks for a sample of one entry (its key and value)", z.walks)
	}
}

// TestSnapshotTakesAnySampleSize checks that a sample far larger than the store, up to the largest
// int, reports every structure instead of sizing its buffers from the sample.
func TestSnapshotTakesAnySampleSize(t *testing.T) {
	ctx := context.Background()
	s, _ := newSnapshotStore(t, 3)
	if _, err := s.NewTable[string, string](ctx, "empty"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Snapshot(math.MaxInt) panicked: %v", r)
		}
	}()
	got := map[string]StructureStats{}
	for _, st := range s.Snapshot(math.MaxInt) {
		got[st.Name] = st
	}
	if got["empty"].Entries != 0 || got["holder"].Entries != 3 {
		t.Fatalf("got %+v", got)
	}
}

// tagged is a record a multi-key index files under its tag.
type tagged struct {
	ID  string
	Tag string
}

// taggedCollectionBytes returns the estimated bytes of a collection of n tagged records sharing one
// tag, filed under a MultiIndex on the tag when indexed is set.
func taggedCollectionBytes(t *testing.T, n int, indexed bool) int64 {
	t.Helper()
	s := newStore()
	t.Cleanup(s.Close)
	load := emptyLoader[tagged]()
	load.ID = func(r *tagged) string { return r.ID }
	var opts []Option[tagged]
	if indexed {
		opts = append(opts, MultiIndex("tag", func(r *tagged) []string { return []string{r.Tag} }))
	}
	records, err := s.Register(Kind("tagged"), nil, load, opts...)
	if err != nil {
		t.Fatal(err)
	}
	recs := make([]Record, 0, n)
	for i := range n {
		recs = append(recs, Rec(records, &tagged{ID: fmt.Sprintf("r%05d", i), Tag: "shared"}))
	}
	if err := s.LoadRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	return snapshotByName(t, s)["tagged"].Bytes
}

// TestSnapshotCountsTheRecordsSharingAnIndexKey checks that an index key held by many records counts
// the map that holds them, not only the index's own map of keys.
func TestSnapshotCountsTheRecordsSharingAnIndexKey(t *testing.T) {
	const n = 2000
	plain, indexed := taggedCollectionBytes(t, n, false), taggedCollectionBytes(t, n, true)
	if want := mapBytes(n, stringHeader, pointerSize); indexed-plain < want {
		t.Fatalf("index adds %d bytes, want at least the %d-byte map of the %d records sharing its key", indexed-plain, want, n)
	}
}

// TestMapBytesStoresALargeKeyOrValueOutOfLine checks that a key or value over 128 bytes is priced as
// Go stores it: a pointer in the map's slot and an allocation of its own per entry.
func TestMapBytesStoresALargeKeyOrValueOutOfLine(t *testing.T) {
	want := mapHeader + classSize(8+mapGroup*(16+pointerSize)) + classSize(1024)
	if got := mapBytes(1, 16, 1024); got != want {
		t.Fatalf("one entry with a 1 KiB value: %d bytes, want %d", got, want)
	}
	if got, small := mapBytes(1, 16, 8), mapHeader+classSize(8+mapGroup*24); got != small {
		t.Fatalf("one entry with an 8-byte value: %d bytes, want %d", got, small)
	}
}

// headed is a value holding a pointer to the first element of its own slice.
type headed struct {
	Head  *string
	Items []string
}

// TestSnapshotWalksASliceAPointerIntoItAlreadyReached checks that reaching a slice's first element
// through a pointer does not hide the slice itself: the slice's backing array and the strings it
// holds are still counted.
func TestSnapshotWalksASliceAPointerIntoItAlreadyReached(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	t.Cleanup(s.Close)
	// Stored by value: a pointer to one of this package's types is not walked, so a *headed would
	// hide the fields under test.
	tbl, err := s.NewTable[string, headed](ctx, "headed")
	if err != nil {
		t.Fatal(err)
	}
	items := []string{"a", strings.Repeat("x", 64<<10)}
	tbl.Put("k", headed{Head: &items[0], Items: items})
	if got := snapshotByName(t, s)["headed"].Bytes; got < 64<<10 {
		t.Fatalf("headed: %d bytes, want at least the 64 KiB string the slice holds", got)
	}
}
