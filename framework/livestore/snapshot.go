package livestore

import (
	"reflect"
	"slices"
	"strings"
	"unsafe"
)

// DefaultSnapshotSample is how many entries Snapshot samples per structure to estimate its size
// when the caller passes zero or less.
const DefaultSnapshotSample = 256

// maxWalkNodes bounds how many values the size walk visits for one sampled entry, so an entry
// reaching a large shared graph costs a bounded walk; what lies past the bound is not counted.
const maxWalkNodes = 4096

// maxWalkElems bounds how many elements of one slice, array or map the walk visits; the rest are
// counted at the average of the ones visited.
const maxWalkElems = 64

// StructureKind names what kind of structure a StructureStats describes.
type StructureKind string

// The kinds of structure Snapshot reports.
const (
	StructureCollection StructureKind = "collection" // every row of a config kind
	StructureInterned   StructureKind = "interned"   // values shared by the records holding them
	StructureView       StructureKind = "view"       // a table the store derives from collections
	StructureTable      StructureKind = "table"      // state a component writes
	StructureCache      StructureKind = "cache"      // values fetched on demand
)

// StructureStats is one structure in a Snapshot: how many entries it holds and an estimate of the
// memory they take.
type StructureStats struct {
	// Name is the collection's or pool's kind, the table's name, or the cache's name, without the
	// store's internal: prefix.
	Name string
	Kind StructureKind
	// Entries counts every entry held, expired ones the sweep has not removed yet included, since
	// they still take memory. A collection's negative-lookup entries are not counted, only their
	// memory.
	Entries int
	// Bytes is the estimated memory: the maps that hold the entries, sized from their lengths,
	// plus what the sampled entries reach, scaled to the whole. A collection includes its indexes
	// and negative-lookup table; a cache includes its index. Values an interned pool holds are
	// counted in the pool's row, not in the records holding them. 0 when SizeEstimated is false.
	Bytes int64
	// SizeEstimated is false for tables marked HoldsHandles, whose values are live handles such as
	// compiled programs that a walk cannot size.
	SizeEstimated bool
}

// Snapshot reports what the store holds, one entry per collection, interned pool, table and cache,
// in that order and by name within each. Counts are map lengths read under each shard's read
// lock, so no entry is visited to count it. Sizes are estimated from up to sample entries per
// structure (DefaultSnapshotSample when sample is zero or less), copied under the read lock and
// walked after it is released. The walk takes no lock on what it reads: it relies on the store's
// rule that a record or table value is never changed once published, the maps, slices and
// structs it reaches included. A component that changed a published value in place, such as
// writing to a map inside a record, would race with this walk, and ranging over that map could
// crash the process; a write replaces the value whole instead. Its cost is bounded by sample,
// whatever the store holds.
func (s *Store) Snapshot(sample int) []StructureStats {
	if sample <= 0 {
		sample = DefaultSnapshotSample
	}
	s.mu.Lock()
	kinds := make([]kindHandle, 0, len(s.kinds))
	for _, k := range sortedKeys(s.kinds) {
		kinds = append(kinds, s.kinds[k])
	}
	pools := make([]internedHandle, 0, len(s.interned))
	for _, k := range sortedKeys(s.interned) {
		pools = append(pools, s.interned[k])
	}
	s.mu.Unlock()

	s.tablesMu.RLock()
	tables := make(map[string]tableHandle, len(s.tables))
	for name, t := range s.tables {
		tables[name] = t
	}
	caches := make([]string, 0, len(s.caches))
	for _, c := range s.caches {
		caches = append(caches, c.cacheName())
	}
	s.tablesMu.RUnlock()
	slices.Sort(caches)

	z := newSizer(pools)
	out := make([]StructureStats, 0, len(kinds)+len(pools)+len(tables))
	for _, k := range kinds {
		out = append(out, k.stats(z, sample))
	}
	for _, p := range pools {
		out = append(out, p.stats(z, sample))
	}

	folded := make(map[string]bool, 2*len(caches))
	cacheRows := make([]StructureStats, 0, len(caches))
	for _, name := range caches {
		entries, ok := tables[internalPrefix+name]
		if !ok {
			continue
		}
		st := entries.stats(z, sample)
		if index, ok := tables[internalPrefix+name+"_index"]; ok {
			st.Bytes += index.stats(z, sample).Bytes
		}
		folded[internalPrefix+name], folded[internalPrefix+name+"_index"] = true, true
		st.Name, st.Kind = name, StructureCache
		cacheRows = append(cacheRows, st)
	}

	for _, name := range sortedKeys(tables) {
		if folded[name] || strings.HasPrefix(name, internalPrefix+"negative_") {
			continue // a cache's tables report as the cache; a negative table as its collection
		}
		st := tables[name].stats(z, sample)
		st.Name, st.Kind = name, StructureTable
		if strings.HasPrefix(name, internalPrefix) {
			st.Name, st.Kind = strings.TrimPrefix(name, internalPrefix), StructureView
		}
		out = append(out, st)
	}
	return append(out, cacheRows...)
}

// sortedKeys returns m's keys in order.
func sortedKeys[K ~string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// stats counts the collection's records and estimates their memory, with its indexes and
// negative-lookup table.
func (c *Collection[T]) stats(z *sizer, sample int) StructureStats {
	// The sample is one budget for the whole collection, spread over the shards: each shard gives
	// up to per records while the budget lasts, and every shard is still counted.
	per, budget := max(1, sample/mapShards), sample
	picks := make([]*T, 0, min(sample, mapShards))
	n := 0
	var structural int64
	for i := range c.records.shards {
		sh := &c.records.shards[i]
		sh.mu.RLock()
		n += len(sh.m)
		structural += mapBytes(len(sh.m), stringHeader, pointerSize)
		taken := 0
		for _, rec := range sh.m {
			if taken == per || budget == 0 {
				break
			}
			picks = append(picks, rec)
			taken++
			budget--
		}
		sh.mu.RUnlock()
	}
	slotSize := reflect.TypeFor[keySlot[T]]().Size()
	for _, ix := range c.indexes {
		structural += ix.data.mapBytes(stringHeader, slotSize) + sharedKeyBytes(ix.data, sample)
	}
	if c.negative != nil {
		structural += c.negative.stats(z, sample).Bytes
	}
	var walked int64
	for _, rec := range picks {
		walked += z.pointee(reflect.ValueOf(rec))
	}
	return StructureStats{Name: string(c.kind), Kind: StructureCollection, Entries: n, Bytes: structural + scale(walked, len(picks), n), SizeEstimated: true}
}

// mapBytes sizes every shard's map from its length.
func (sm *shardedMap[V]) mapBytes(keySize, valSize uintptr) int64 {
	var total int64
	for i := range sm.shards {
		sh := &sm.shards[i]
		sh.mu.RLock()
		total += mapBytes(len(sh.m), keySize, valSize)
		sh.mu.RUnlock()
	}
	return total
}

// sharedKeyBytes estimates the maps an index keeps for keys several records share: it samples up to
// sample keys, spread over the shards as records are, adds the map of each sampled key that holds
// more than one record, and scales that to every key, so its cost is bounded by sample too.
func sharedKeyBytes[T any](data *shardedMap[keySlot[T]], sample int) int64 {
	per, budget := max(1, sample/mapShards), sample
	keys, sampled := 0, 0
	var held int64
	for i := range data.shards {
		sh := &data.shards[i]
		sh.mu.RLock()
		keys += len(sh.m)
		taken := 0
		for _, slot := range sh.m {
			if taken == per || budget == 0 {
				break
			}
			if slot.many != nil {
				held += mapBytes(len(slot.many), stringHeader, pointerSize)
			}
			sampled++
			taken++
			budget--
		}
		sh.mu.RUnlock()
	}
	return scale(held, sampled, keys)
}

// stats counts the table's entries and estimates their memory. A table marked HoldsHandles
// reports its count only.
func (t *Table[K, V]) stats(z *sizer, sample int) StructureStats {
	// The sample is one budget for the whole table, as for a collection; a table marked
	// HoldsHandles is never walked, so it takes no sample.
	per, budget := max(1, sample/tableShards), sample
	if t.opts.handles {
		budget = 0
	}
	keySize, valSize := reflect.TypeFor[K]().Size(), reflect.TypeFor[V]().Size()
	entrySize := reflect.TypeFor[tableEntry[V]]().Size()
	keys := make([]K, 0, min(budget, tableShards))
	vals := make([]V, 0, cap(keys))
	n := 0
	var structural int64
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.RLock()
		n += len(sh.plain) + len(sh.m)
		if sh.plain != nil {
			structural += mapBytes(len(sh.plain), keySize, valSize)
		}
		if sh.m != nil {
			structural += mapBytes(len(sh.m), keySize, entrySize)
		}
		if sh.labeled != nil && !t.opts.handles {
			structural += labelIndexBytes(sh.labeled, keySize, per)
		}
		taken := 0
		for k, v := range sh.plain {
			if taken == per || budget == 0 {
				break
			}
			keys, vals = append(keys, k), append(vals, v)
			taken++
			budget--
		}
		for k, e := range sh.m {
			if taken == per || budget == 0 {
				break
			}
			keys, vals = append(keys, k), append(vals, e.v)
			taken++
			budget--
		}
		sh.mu.RUnlock()
	}
	if t.opts.handles {
		return StructureStats{Name: t.name, Entries: n}
	}
	var walked int64
	for i := range keys {
		walked += z.indirect(reflect.ValueOf(&keys[i]).Elem()) + z.indirect(reflect.ValueOf(&vals[i]).Elem())
	}
	return StructureStats{Name: t.name, Entries: n, Bytes: structural + scale(walked, len(keys), n), SizeEstimated: true}
}

// labelIndexBytes estimates the memory of one shard's label index: its map of labels, and each
// label's string and the set of keys filed under it, measured on up to sample labels and scaled to
// the rest, so its cost stays within the snapshot's sample however many labels the shard holds. A
// key's string data is the entry's, so each set counts only its slots. The caller holds the shard's
// lock.
func labelIndexBytes[K comparable](labeled map[string]map[K]struct{}, keySize uintptr, sample int) int64 {
	var walked int64
	taken := 0
	for label, keys := range labeled {
		if taken == sample {
			break
		}
		walked += classSize(uintptr(len(label))) + mapBytes(len(keys), keySize, 0)
		taken++
	}
	return mapBytes(len(labeled), stringHeader, pointerSize) + scale(walked, taken, len(labeled))
}

// stats counts the pool's shared copies and estimates their memory.
func (in *Interned[T]) stats(z *sizer, sample int) StructureStats {
	in.mu.RLock()
	n := len(in.vals)
	structural := mapBytes(n, unsafe.Sizeof(Hash{}), pointerSize) + int64(n)*classSize(reflect.TypeFor[internedEntry[T]]().Size())
	picks := make([]*T, 0, min(sample, n))
	for _, e := range in.vals {
		if len(picks) == sample {
			break
		}
		picks = append(picks, e.v)
	}
	in.mu.RUnlock()
	var walked int64
	for _, v := range picks {
		walked += z.pointee(reflect.ValueOf(v))
	}
	return StructureStats{Name: string(in.kind), Kind: StructureInterned, Entries: n, Bytes: structural + scale(walked, len(picks), n), SizeEstimated: true}
}

// valueType is the pointer type the pool's copies have, which the size walk matches pointers
// against.
func (in *Interned[T]) valueType() reflect.Type { return reflect.TypeFor[*T]() }

// holds reports whether p is the pool's shared copy of its value, so the size walk leaves it to
// the pool's own row.
func (in *Interned[T]) holds(p unsafe.Pointer) bool {
	h := in.hash((*T)(p))
	in.mu.RLock()
	defer in.mu.RUnlock()
	e, ok := in.vals[h]
	return ok && unsafe.Pointer(e.v) == p
}

// scale estimates the total of n entries from the sum walked over the sampled ones. It divides
// before it multiplies, so a total that fits in int64 is right even when walked times n would not:
// the remainder term stays small because the remainder is below the sample count.
func scale(walked int64, sampled, n int) int64 {
	if sampled == 0 {
		return 0
	}
	s, count := int64(sampled), int64(n)
	return walked/s*count + walked%s*count/s
}

const (
	pointerSize  = unsafe.Sizeof(uintptr(0))
	stringHeader = unsafe.Sizeof("")
	mapHeader    = 48 // a map's header, allocated with the map
	mapGroup     = 8  // slots per group in Go's swiss-table maps
)

// maxInlineMapPart is the largest key or value Go stores in a map's slot; a larger one is stored
// out of line, as a pointer in the slot and an allocation of its own per entry.
const maxInlineMapPart = 128

// mapBytes estimates the memory of a map with n entries of the given key and value sizes, laid out
// as Go's swiss-table maps are: groups of eight slots behind a control word, grown to keep the
// load at seven eighths, with small maps in a single group, and a key or value over
// maxInlineMapPart bytes held out of line.
func mapBytes(n int, keySize, valSize uintptr) int64 {
	var outOfLine int64
	if keySize > maxInlineMapPart {
		outOfLine += int64(n) * classSize(keySize)
		keySize = pointerSize
	}
	if valSize > maxInlineMapPart {
		outOfLine += int64(n) * classSize(valSize)
		valSize = pointerSize
	}
	slot := int64(keySize + valSize)
	if n == 0 {
		return mapHeader
	}
	if n <= mapGroup {
		return mapHeader + classSize(uintptr(8+mapGroup*slot)) + outOfLine
	}
	slots := int64(mapGroup)
	for slots*7/8 < int64(n) {
		slots *= 2
	}
	return mapHeader + (slots/mapGroup)*(8+mapGroup*slot) + outOfLine
}

// sizeClasses are the Go allocator's size classes up to 32 KiB; an allocation takes the smallest
// class that fits it, and a larger one whole pages.
var sizeClasses = [...]uintptr{
	8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208, 224, 240, 256, 288, 320, 352,
	384, 416, 448, 480, 512, 576, 640, 704, 768, 896, 1024, 1152, 1280, 1408, 1536, 1792, 2048,
	2304, 2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144, 6528, 6784, 6912, 8192, 9472, 9728,
	10240, 10880, 12288, 13568, 14336, 16384, 18432, 19072, 20480, 21760, 24576, 27264, 28672, 32768,
}

// classSize returns the memory an allocation of n bytes takes.
func classSize(n uintptr) int64 {
	if n == 0 {
		return 0
	}
	if n > sizeClasses[len(sizeClasses)-1] {
		const page = 8192
		return int64((n + page - 1) / page * page)
	}
	i, _ := slices.BinarySearch(sizeClasses[:], n)
	return int64(sizeClasses[i])
}

// sizer walks sampled entries to estimate the heap memory they reach. A pointer to one of an
// interned pool's shared copies is not followed, since the pool's row counts it; nor is a pointer
// into this package, such as a back-pointer to the store.
type sizer struct {
	pools map[reflect.Type][]internedHandle
	seen  map[visit]struct{}
	nodes int
	// walks counts the walks started, one per sampled entry or, for a table, per sampled key and
	// value, so tests can check that a snapshot stays within its sample.
	walks int
}

// newSizer returns a sizer that leaves the pools' copies to their rows.
func newSizer(pools []internedHandle) *sizer {
	z := &sizer{pools: make(map[reflect.Type][]internedHandle, len(pools))}
	for _, p := range pools {
		z.pools[p.valueType()] = append(z.pools[p.valueType()], p)
	}
	return z
}

// livestorePkg is this package's import path, for telling the store's own types apart.
var livestorePkg = reflect.TypeFor[Store]().PkgPath()

// pointee estimates the memory of one entry held as a pointer: its allocation and what it reaches.
// It is the start of a walk, so it follows the pointer even when a pool holds it.
func (z *sizer) pointee(p reflect.Value) int64 {
	if p.IsNil() {
		return 0
	}
	z.reset()
	z.seen[visit{p.Pointer(), viewPointer}] = struct{}{}
	return classSize(p.Type().Elem().Size()) + z.walk(p.Elem())
}

// indirect estimates the heap memory v reaches, without v's own inline bytes, as the start of a
// walk.
func (z *sizer) indirect(v reflect.Value) int64 {
	z.reset()
	return z.walk(v)
}

// reset starts a new walk: it forgets what the last walk saw but keeps the set's memory, so one
// snapshot's walks share a set instead of each growing its own.
func (z *sizer) reset() {
	z.walks++
	z.nodes = 0
	if z.seen == nil {
		z.seen = make(map[visit]struct{}, 64)
		return
	}
	clear(z.seen)
}

// walk returns the heap memory v reaches beyond its own inline bytes, counting each allocation
// once per walk and stopping once the walk has visited maxWalkNodes values.
func (z *sizer) walk(v reflect.Value) int64 {
	if z.nodes >= maxWalkNodes {
		return 0
	}
	z.nodes++
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || v.Type().Elem().PkgPath() == livestorePkg || z.pooled(v) || !z.first(v.Pointer(), viewPointer) {
			return 0
		}
		return classSize(v.Type().Elem().Size()) + z.walk(v.Elem())
	case reflect.String:
		if v.Len() == 0 || !z.first(uintptr(unsafe.Pointer(unsafe.StringData(v.String()))), viewString) {
			return 0
		}
		return classSize(uintptr(v.Len()))
	case reflect.Slice:
		if v.IsNil() || v.Cap() == 0 || !z.first(v.Pointer(), viewSlice) {
			return 0
		}
		return classSize(uintptr(v.Cap())*v.Type().Elem().Size()) + z.elems(v.Len(), v.Index)
	case reflect.Array:
		return z.elems(v.Len(), v.Index)
	case reflect.Map:
		// Ranging over a map no lock guards is safe only because published values never change
		// (see Snapshot); a map written while this loop runs is a fatal concurrent access.
		if v.IsNil() || !z.first(v.Pointer(), viewMap) {
			return 0
		}
		total := mapBytes(v.Len(), v.Type().Key().Size(), v.Type().Elem().Size())
		var walked int64
		seen := 0
		for it := v.MapRange(); it.Next() && seen < maxWalkElems; seen++ {
			walked += z.walk(it.Key()) + z.walk(it.Value())
		}
		return total + scale(walked, seen, v.Len())
	case reflect.Interface:
		if v.IsNil() {
			return 0
		}
		e := v.Elem()
		switch e.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Chan, reflect.Func, reflect.UnsafePointer:
			return z.walk(e)
		}
		return classSize(e.Type().Size()) + z.walk(e)
	case reflect.Struct:
		if pkg := v.Type().PkgPath(); pkg == "sync" || pkg == "sync/atomic" {
			return 0 // locks and atomics are read by others while the walk runs
		}
		var total int64
		for i := range v.NumField() {
			total += z.walk(v.Field(i))
		}
		return total
	}
	return 0
}

// elems walks up to maxWalkElems of n elements and counts the rest at their average.
func (z *sizer) elems(n int, at func(int) reflect.Value) int64 {
	if n == 0 {
		return 0
	}
	k := min(n, maxWalkElems)
	var walked int64
	for i := range k {
		walked += z.walk(at(i))
	}
	return scale(walked, k, n)
}

// first marks an allocation seen through a view and reports whether this walk had not seen it
// that way before.
func (z *sizer) first(p uintptr, view visitView) bool {
	key := visit{p, view}
	if _, ok := z.seen[key]; ok {
		return false
	}
	z.seen[key] = struct{}{}
	return true
}

// visitView is how the walk reached an address: a pointer to one value, a slice's backing array, a
// string's bytes or a map. A pointer to a slice's first element shares the slice's address, so the
// walk keys what it has seen by address and view, and reaching one does not hide the other.
type visitView uint8

// The views the walk reaches an allocation through.
const (
	viewPointer visitView = iota
	viewSlice
	viewString
	viewMap
)

// visit is one allocation the walk reached, through one view.
type visit struct {
	addr uintptr
	view visitView
}

// pooled reports whether pointer v is a shared copy an interned pool holds.
func (z *sizer) pooled(v reflect.Value) bool {
	for _, p := range z.pools[v.Type()] {
		if p.holds(v.UnsafePointer()) {
			return true
		}
	}
	return false
}
