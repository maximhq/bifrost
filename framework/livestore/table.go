package livestore

import (
	"context"
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// tableShards is how many locks a table's entries are spread over.
const tableShards = 64

// TableOption configures a table at creation: WithTTL, WithGeneration, HoldsHandles,
// WithWriteTimes, KeyedBy, Interns and WithLabels make one.
type TableOption interface{ applyTable(*tableOptions) }

// tableOptionFunc is a TableOption that sets fields of a table's options.
type tableOptionFunc func(*tableOptions)

// applyTable sets the option on o.
func (f tableOptionFunc) applyTable(o *tableOptions) { f(o) }

// tableOptions collects a table's options.
type tableOptions struct {
	ttl        time.Duration
	gen        func() uint64
	writeTimes bool
	handles    bool
	keyed      bool          // KeyedBy was given
	keyedBy    Kind          // the kind whose IDs key the table, when keyed
	interns    []tableBinder // the Interns declarations, bound to the value type at creation
	labels     any           // the WithLabels function, bound to the key and value types at creation
}

// WithTTL gives every entry Put stores an expiry of ttl. Expired entries read as missing and
// are swept in the background.
func WithTTL(ttl time.Duration) TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.ttl = ttl })
}

// WithGeneration makes the table a memo: an entry stored under an older generation than gen
// returns now reads as missing.
func WithGeneration(gen func() uint64) TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.gen = gen })
}

// HoldsHandles marks a table whose values hold live handles, such as compiled programs or
// clients, rather than plain data. It changes nothing in memory; a backing that stores tables
// outside the heap keeps these in memory, since a handle cannot be encoded.
func HoldsHandles() TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.handles = true })
}

// WithWriteTimes makes every entry keep the Unix nanosecond time it was written, which
// PutIfNewer and DeleteIfNewer compare against and the set observer receives. A table that keeps
// write times cannot also be a memo.
func WithWriteTimes() TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.writeTimes = true })
}

// KeyedBy makes the table hold state per entity of kind: its keys are IDs of that kind, so they
// must be strings, and removing an entity removes its entry. Its values are usually pointers that
// are never changed once stored, with a new pointer for every write, so CompareAndSwap can tell
// whether anyone wrote since a read.
func KeyedBy(kind Kind) TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.keyed, o.keyedBy = true, kind })
}

// Table is a map a component owns and writes itself: state tied to an entity, derived views,
// runtime status. It has no loader, so a miss means nothing was written yet, and v1 never evicts
// from it for size. Put replaces a value whole; a value is never changed after Put. A table
// starts empty, so it may be created after LoadAll, from a plugin's Init.
//
// OnSet and OnDelete install observers of the table's own writes. Each observer is read without a
// lock on every write, so a table nobody observes pays one nil check per write for them.
type Table[K comparable, V any] struct {
	name     string
	seed     maphash.Seed
	opts     tableOptions
	shards   [tableShards]tableShard[K, V]
	onSet    atomic.Pointer[func(k K, v V, writtenAt, expiresAt int64)] // the observer OnSet installs
	onDelete atomic.Pointer[func(k K, deletedAt int64)]                 // the observer OnDelete installs
	interns  []tableIntern[V]                                           // the Interns declarations, fixed before the table is shared
	labels   func(K, V) []string                                        // the WithLabels function; nil when the table files no labels
}

// tableShard is one lock and its part of the table. An entry that neither expires nor carries a
// stamp is kept in plain as its value alone, so a table whose entries never expire pays nothing
// per entry for either; every other entry is in m. A key is in at most one of the two, and
// each map is made by the first write that needs it. In a table created WithLabels, labeled lists the
// shard's keys under each label of their entries.
type tableShard[K comparable, V any] struct {
	mu      sync.RWMutex
	plain   map[K]V
	m       map[K]tableEntry[V]
	labeled map[string]map[K]struct{}
}

// get returns the entry under k from whichever map holds it. The caller holds mu.
func (sh *tableShard[K, V]) get(k K) (tableEntry[V], bool) {
	if v, ok := sh.plain[k]; ok {
		return tableEntry[V]{v: v}, true
	}
	e, ok := sh.m[k]
	return e, ok
}

// set stores e under k, in plain when it neither expires nor carries a stamp and in m otherwise,
// and takes k out of the other map. The caller holds mu.
func (sh *tableShard[K, V]) set(k K, e tableEntry[V]) {
	if e.expires == 0 && e.stamp == 0 {
		if sh.plain == nil {
			sh.plain = make(map[K]V)
		}
		sh.plain[k] = e.v
		delete(sh.m, k)
		return
	}
	if sh.m == nil {
		sh.m = make(map[K]tableEntry[V])
	}
	sh.m[k] = e
	delete(sh.plain, k)
}

// del removes k and reports whether either map held it. The caller holds mu.
func (sh *tableShard[K, V]) del(k K) bool {
	_, inPlain := sh.plain[k]
	_, inM := sh.m[k]
	delete(sh.plain, k)
	delete(sh.m, k)
	return inPlain || inM
}

// tableEntry is one value with its expiry (zero for none) and its stamp: the generation it was
// stored under in a memo, or the Unix nanosecond time it was written in a table that keeps write
// times. A table is never both, so one field serves both and entries stay small.
type tableEntry[V any] struct {
	v       V
	expires int64
	stamp   uint64
}

// NewTable creates a table under name. It fails when the name is empty, already registered or in
// the store's reserved internal: range, when the table would keep write times and be a memo, or
// when it is KeyedBy an empty or unknown kind or its keys are not strings, and with
// ErrInSubscriber when ctx is a subscriber's. A KeyedBy with no kind is refused rather than made a
// plain table, whose entries no removal would clear.
func (s *Store) NewTable[K comparable, V any](ctx context.Context, name string, opts ...TableOption) (*Table[K, V], error) {
	if err := inSubscriber(ctx); err != nil {
		return nil, err
	}
	if err := publicTableName(name); err != nil {
		return nil, err
	}
	o := collectTableOptions(opts)
	if o.writeTimes && o.gen != nil {
		return nil, fmt.Errorf("livestore: table %q cannot keep write times and be a memo", name)
	}
	if o.keyed {
		if o.keyedBy == "" {
			return nil, fmt.Errorf("livestore: table %q is keyed by no kind", name)
		}
		if _, ok := any(*new(K)).(string); !ok {
			return nil, fmt.Errorf("livestore: table %q is keyed by %s IDs, so its keys must be strings", name, o.keyedBy)
		}
	}
	interns, err := bindInterns[V](name, o.interns)
	if err != nil {
		return nil, err
	}
	labels, err := bindLabels[K, V](name, o.labels)
	if err != nil {
		return nil, err
	}
	t := newTable[K, V](name, o)
	t.interns = interns
	t.labels = labels
	if err := s.addTable(name, t, o.keyedBy); err != nil {
		return nil, err
	}
	return t, nil
}

// collectTableOptions applies opts.
func collectTableOptions(opts []TableOption) tableOptions {
	var o tableOptions
	for _, opt := range opts {
		opt.applyTable(&o)
	}
	return o
}

// newTable builds an empty table named name that no store tracks yet.
func newTable[K comparable, V any](name string, o tableOptions) *Table[K, V] {
	t := &Table[K, V]{name: name, seed: maphash.MakeSeed(), opts: o}
	return t
}

// KeepsWriteTimes reports whether the table was created WithWriteTimes.
func (t *Table[K, V]) KeepsWriteTimes() bool { return t.opts.writeTimes }

// Name is the name the table was registered under, which DropTable takes.
func (t *Table[K, V]) Name() string { return t.name }

// shard returns the shard that holds k.
func (t *Table[K, V]) shard(k K) *tableShard[K, V] {
	return &t.shards[maphash.Comparable(t.seed, k)%tableShards]
}

// live reports whether e is neither expired at the given time nor from an older generation. An at
// of zero reads the clock, and only for an entry that can expire, so a read of a table without a
// TTL never pays for it.
func (t *Table[K, V]) live(e tableEntry[V], at int64) bool {
	if e.expires != 0 {
		if at == 0 {
			at = now().UnixNano()
		}
		if e.expires <= at {
			return false
		}
	}
	if t.opts.gen != nil && e.stamp != t.opts.gen() {
		return false
	}
	return true
}

// entry builds the stored form of v with the given time to live; zero means never. It reads the
// clock only for an expiry or a write time, so a write to a table that keeps neither never pays
// for it.
func (t *Table[K, V]) entry(v V, ttl time.Duration) tableEntry[V] {
	var at time.Time
	if ttl > 0 || t.opts.writeTimes {
		at = now()
	}
	e := tableEntry[V]{v: v}
	if ttl > 0 {
		e.expires = at.Add(ttl).UnixNano()
	}
	switch {
	case t.opts.gen != nil:
		e.stamp = t.opts.gen()
	case t.opts.writeTimes:
		e.stamp = uint64(at.UnixNano())
	}
	return e
}

// OnSet makes fn hear every later write through Put, PutWithTTL, PutIfAbsent, CompareAndSwap,
// CompareAndSwapWithTTL and GetOrCompute, replacing the observer an earlier call installed; nil removes it. fn runs on the
// writer's goroutine after the write, outside every table lock, with the entry's write time (zero
// in a table that does not keep write times) and its absolute expiry (zero for none), both in
// Unix nanoseconds. PutIfNewer does not reach it.
func (t *Table[K, V]) OnSet(fn func(k K, v V, writtenAt, expiresAt int64)) {
	if fn == nil {
		t.onSet.Store(nil)
		return
	}
	t.onSet.Store(&fn)
}

// OnDelete makes fn hear every later Delete that found k, expired or not, every GetAndDelete that
// returned a value and every CompareAndDelete that removed one, replacing the observer an earlier call installed; nil removes it. fn runs
// on the deleting goroutine after the delete, outside every table lock, with the delete's time in
// Unix nanoseconds. DeleteIfNewer does not reach it.
func (t *Table[K, V]) OnDelete(fn func(k K, deletedAt int64)) {
	if fn == nil {
		t.onDelete.Store(nil)
		return
	}
	t.onDelete.Store(&fn)
}

// notifySet hands a write to the set observer, if there is one.
func (t *Table[K, V]) notifySet(k K, e tableEntry[V]) {
	fn := t.onSet.Load()
	if fn == nil {
		return
	}
	var writtenAt int64
	if t.opts.writeTimes {
		writtenAt = int64(e.stamp)
	}
	(*fn)(k, e.v, writtenAt, e.expires)
}

// notifyDelete hands a delete to the delete observer, if there is one.
func (t *Table[K, V]) notifyDelete(k K, at int64) {
	if fn := t.onDelete.Load(); fn != nil {
		(*fn)(k, at)
	}
}

// Get returns the value under k.
func (t *Table[K, V]) Get(k K) (V, bool) {
	sh := t.shard(k)
	sh.mu.RLock()
	e, ok := sh.get(k)
	sh.mu.RUnlock()
	if !ok || !t.live(e, 0) {
		var zero V
		return zero, false
	}
	return e.v, true
}

// Expiry returns when k's live entry expires, and false when k holds no live entry or its entry
// never expires.
func (t *Table[K, V]) Expiry(k K) (time.Time, bool) {
	sh := t.shard(k)
	sh.mu.RLock()
	e, ok := sh.get(k)
	sh.mu.RUnlock()
	if !ok || !t.live(e, 0) || e.expires == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, e.expires), true
}

// Put stores v under k, with the table's TTL.
func (t *Table[K, V]) Put(k K, v V) {
	t.PutWithTTL(k, v, t.opts.ttl)
}

// PutWithTTL stores v under k, expiring after ttl; zero never expires.
func (t *Table[K, V]) PutWithTTL(k K, v V, ttl time.Duration) {
	t.putEntry(k, t.entry(v, ttl))
}

// putEntry stores e under k and returns the entry stored, its interned parts shared.
func (t *Table[K, V]) putEntry(k K, e tableEntry[V]) tableEntry[V] {
	sh := t.shard(k)
	sh.mu.Lock()
	e = t.sharedLocked(sh, k, e)
	sh.set(k, e)
	sh.mu.Unlock()
	t.notifySet(k, e)
	return e
}

// sharedLocked returns e with the shared copies of its interned parts, counting their uses, and
// gives back the uses of the entry under k it replaces, live or expired; a table without Interns
// gets e back as it is. In a table created WithLabels it then moves k in the label index from the
// labels of the entry it replaces to those of the value returned, the one the table stores, so a
// label read from an interned part names the shared copy. Every write calls it right before sh.set,
// so no write skips the count or the index, and it inlines, so a table with neither pays two
// branches. The caller holds sh.mu.
func (t *Table[K, V]) sharedLocked(sh *tableShard[K, V], k K, e tableEntry[V]) tableEntry[V] {
	if len(t.interns) > 0 {
		e = t.shareLocked(sh, k, e)
	}
	if t.labels != nil {
		t.reindexLocked(sh, k, e.v)
	}
	return e
}

// shareLocked puts the shared copies of e's interned parts in e, counting their uses, and gives
// back the uses of the entry under k it replaces. The caller holds sh.mu.
func (t *Table[K, V]) shareLocked(sh *tableShard[K, V], k K, e tableEntry[V]) tableEntry[V] {
	for _, l := range t.interns {
		e.v = l.share(e.v)
	}
	if old, had := sh.get(k); had {
		t.release(old.v)
	}
	return e
}

// releaseLocked gives back the uses of the entry under k, live or expired, and takes k out of the
// label index. Every delete calls it right before sh.del, and it inlines as sharedLocked does. The
// caller holds sh.mu.
func (t *Table[K, V]) releaseLocked(sh *tableShard[K, V], k K) {
	if t.labels != nil {
		t.unindexLocked(sh, k)
	}
	if len(t.interns) > 0 {
		t.releaseKey(sh, k)
	}
}

// releaseKey gives back the uses of the entry under k, if any. The caller holds sh.mu.
func (t *Table[K, V]) releaseKey(sh *tableShard[K, V], k K) {
	if old, had := sh.get(k); had {
		t.release(old.v)
	}
}

// release gives back the uses v's interned parts hold, for an entry leaving the table.
func (t *Table[K, V]) release(v V) {
	for _, l := range t.interns {
		l.release(v)
	}
}

// GetOrCompute returns k's value, or runs compute and returns what it gives, storing it when
// compute says to, with the TTL compute gives (zero for none). On a table with a generation the
// value is stored under the generation read before compute ran, so a value computed while the
// data changed is computed again on the next call. compute may run concurrently for one key; its
// results must be equivalent. Callers that hand the value on to code that may change it clone it.
func (t *Table[K, V]) GetOrCompute(k K, compute func() (v V, ttl time.Duration, store bool)) V {
	var gen uint64
	if t.opts.gen != nil {
		gen = t.opts.gen()
	}
	if v, ok := t.Get(k); ok {
		return v
	}
	v, ttl, store := compute()
	if store {
		e := t.entry(v, ttl)
		if t.opts.gen != nil {
			e.stamp = gen // the generation read before compute, not the one entry just read
		}
		v = t.putEntry(k, e).v
	}
	return v
}

// PutIfAbsent stores v under k, expiring after ttl, only when k holds no live value. It reports
// whether it stored v.
//
// Only what this table holds is checked: a later PutIfNewer can still replace v.
func (t *Table[K, V]) PutIfAbsent(k K, v V, ttl time.Duration) bool {
	e := t.entry(v, ttl)
	sh := t.shard(k)
	sh.mu.Lock()
	if cur, ok := sh.get(k); ok && t.live(cur, 0) {
		sh.mu.Unlock()
		return false
	}
	e = t.sharedLocked(sh, k, e)
	sh.set(k, e)
	sh.mu.Unlock()
	t.notifySet(k, e)
	return true
}

// CompareAndSwap stores next under k in t only if the live value is still old, compared with
// ==; a missing value compares as the zero value, so a nil old inserts only when k is absent.
// With pointer values that are never changed after they are stored and a new pointer for every
// write, "the same pointer" means nobody wrote since it was read; storing a pointer that was
// stored before makes a read of it compare equal again. It is a function rather than a method
// so the compiler can require V to be comparable.
func CompareAndSwap[K, V comparable](t *Table[K, V], k K, old, next V) bool {
	return CompareAndSwapWithTTL(t, k, old, next, t.opts.ttl)
}

// CompareAndSwapWithTTL is CompareAndSwap with next expiring after ttl; zero never expires.
func CompareAndSwapWithTTL[K, V comparable](t *Table[K, V], k K, old, next V, ttl time.Duration) bool {
	e := t.entry(next, ttl)
	sh := t.shard(k)
	sh.mu.Lock()
	var cur V
	if c, ok := sh.get(k); ok && t.live(c, 0) {
		cur = c.v
	}
	if cur != old {
		sh.mu.Unlock()
		return false
	}
	e = t.sharedLocked(sh, k, e)
	sh.set(k, e)
	sh.mu.Unlock()
	t.notifySet(k, e)
	return true
}

// Delete removes k. The delete observer hears it when k was there, expired or not. The clock is
// read only when there is an observer to hand the time to.
func (t *Table[K, V]) Delete(k K) {
	fn := t.onDelete.Load()
	var at int64
	if fn != nil {
		at = now().UnixNano()
	}
	sh := t.shard(k)
	sh.mu.Lock()
	t.releaseLocked(sh, k)
	ok := sh.del(k)
	sh.mu.Unlock()
	if ok && fn != nil {
		(*fn)(k, at)
	}
}

// CompareAndDelete removes k from t only if it holds a live value equal to old, and reports whether
// it did. The delete observer hears it only then. It is a function for the reason CompareAndSwap is.
//
// Only what this table holds is checked: a write made elsewhere that has not arrived yet is not seen.
func CompareAndDelete[K, V comparable](t *Table[K, V], k K, old V) bool {
	at := now().UnixNano()
	sh := t.shard(k)
	sh.mu.Lock()
	if cur, ok := sh.get(k); !ok || !t.live(cur, at) || cur.v != old {
		sh.mu.Unlock()
		return false
	}
	t.releaseLocked(sh, k)
	sh.del(k)
	sh.mu.Unlock()
	t.notifyDelete(k, at)
	return true
}

// GetAndDelete removes k and returns its value, so of two callers taking the same key only one
// gets it. An expired value is removed and not returned; the delete observer hears it only when
// it returns one.
func (t *Table[K, V]) GetAndDelete(k K) (V, bool) {
	at := now().UnixNano()
	sh := t.shard(k)
	sh.mu.Lock()
	e, ok := sh.get(k)
	t.releaseLocked(sh, k)
	sh.del(k)
	sh.mu.Unlock()
	if !ok || !t.live(e, at) {
		var zero V
		return zero, false
	}
	t.notifyDelete(k, at)
	return e.v, true
}

// PutIfNewer stores v under k with the given write time and absolute expiry (zero for none), both
// in Unix nanoseconds, unless k's entry was written later; an entry written at the same time is
// replaced. It reports whether it stored v. The observers do not hear it. A table that does not
// keep write times has nothing to compare, so there it stores nothing and reports false.
func (t *Table[K, V]) PutIfNewer(k K, v V, writtenAt, expiresAt int64) bool {
	if !t.opts.writeTimes {
		return false
	}
	sh := t.shard(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if cur, ok := sh.get(k); ok && int64(cur.stamp) > writtenAt {
		return false
	}
	sh.set(k, t.sharedLocked(sh, k, tableEntry[V]{v: v, expires: expiresAt, stamp: uint64(writtenAt)}))
	return true
}

// DeleteIfNewer removes k unless its entry was written after deletedAt, in Unix nanoseconds; an
// entry written at the same time is removed. It reports whether it removed one. The observers do
// not hear it. A table that does not keep write times removes nothing and reports false.
func (t *Table[K, V]) DeleteIfNewer(k K, deletedAt int64) bool {
	if !t.opts.writeTimes {
		return false
	}
	sh := t.shard(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if cur, ok := sh.get(k); ok && int64(cur.stamp) > deletedAt {
		return false
	}
	t.releaseLocked(sh, k)
	return sh.del(k)
}

// Len reports how many live entries t holds. It visits every shard, so it is for setup, resets
// and reports, not for a per-request path.
func (t *Table[K, V]) Len() int {
	at := now().UnixNano()
	n := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.RLock()
		for _, v := range sh.plain {
			if t.live(tableEntry[V]{v: v}, at) {
				n++
			}
		}
		for _, e := range sh.m {
			if t.live(e, at) {
				n++
			}
		}
		sh.mu.RUnlock()
	}
	return n
}

// Flush drops every entry of t. Unlike Delete it calls no delete observer: it is for a component
// resetting state it owns, not for a write that others following the table should hear about.
func (t *Table[K, V]) Flush() {
	t.clear()
}

// Range calls fn for every live entry until fn returns false. Each shard is copied before fn
// runs, so fn may write the table.
func (t *Table[K, V]) Range(fn func(k K, v V) bool) {
	at := now().UnixNano()
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.RLock()
		keys := make([]K, 0, len(sh.plain)+len(sh.m))
		vals := make([]V, 0, len(sh.plain)+len(sh.m))
		for k, v := range sh.plain {
			if t.live(tableEntry[V]{v: v}, at) {
				keys = append(keys, k)
				vals = append(vals, v)
			}
		}
		for k, e := range sh.m {
			if t.live(e, at) {
				keys = append(keys, k)
				vals = append(vals, e.v)
			}
		}
		sh.mu.RUnlock()
		for j := range keys {
			if !fn(keys[j], vals[j]) {
				return
			}
		}
	}
}

// sweep removes entries that are expired at the given time or from an older generation, giving
// back their uses and taking them out of the label index.
func (t *Table[K, V]) sweep(at int64) {
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		if t.opts.gen != nil {
			// A memo's entries stored under generation zero are in plain, and age with the rest.
			for k, v := range sh.plain {
				if !t.live(tableEntry[V]{v: v}, at) {
					t.release(v)
					t.unindexValueLocked(sh, k, v)
					delete(sh.plain, k)
				}
			}
		}
		for k, e := range sh.m {
			if !t.live(e, at) {
				t.release(e.v)
				t.unindexValueLocked(sh, k, e.v)
				delete(sh.m, k)
			}
		}
		sh.mu.Unlock()
	}
}

// clear removes every entry, giving back their uses, and empties the label index. A table without
// Interns drops its maps whole.
func (t *Table[K, V]) clear() {
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		if len(t.interns) > 0 {
			for _, v := range sh.plain {
				t.release(v)
			}
			for _, e := range sh.m {
				t.release(e.v)
			}
		}
		sh.plain, sh.m, sh.labeled = nil, nil, nil
		sh.mu.Unlock()
	}
}

// deleteKey removes the entry for an entity ID, for tables KeyedBy a kind, whose keys are strings.
func (t *Table[K, V]) deleteKey(id string) {
	if k, ok := any(id).(K); ok {
		t.Delete(k)
	}
}

// WithLabels makes the table file each entry under the labels labels returns for its key and value,
// so DeleteByLabel drops every entry filed under one label without a scan: a token keyed by itself
// is cleared when the caller it was issued to goes. A label is a plain string, not a key=value pair.
// labels runs under the entry's lock on every write and delete, so it must be fast and pure: the
// same key and value always give the same labels. Store.DeleteByLabel reaches every table created
// WithLabels, so a label names what it is (EncodeKey("vk", id), not the bare ID), and two tables use
// the same label only when the same removal clears both.
func WithLabels[K comparable, V any](labels func(K, V) []string) TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.labels = labels })
}

// bindLabels returns a table's WithLabels function for its key and value types, nil when it was
// created without one, and names the table when the function takes other types.
func bindLabels[K comparable, V any](name string, labels any) (func(K, V) []string, error) {
	if labels == nil {
		return nil, nil
	}
	fn, ok := labels.(func(K, V) []string)
	if !ok {
		return nil, fmt.Errorf("livestore: table %q: WithLabels takes %T, not a function of the table's key and value types", name, labels)
	}
	return fn, nil
}

// DeleteByLabel removes every entry filed under label, expired or not, and reports how many it
// removed. The delete observer hears each removed key, as it hears Delete, so a table others follow
// tells them. Each shard's deletes are reported at a time taken under that shard's lock, after every
// write it removes, the observer's own writes into shards not yet visited included. A table created
// without WithLabels files no labels and removes nothing.
func (t *Table[K, V]) DeleteByLabel(label string) int {
	if t.labels == nil {
		return 0
	}
	fn := t.onDelete.Load()
	removed := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		var at int64
		if fn != nil {
			at = now().UnixNano()
		}
		held := sh.labeled[label]
		keys := make([]K, 0, len(held))
		for k := range held {
			keys = append(keys, k)
		}
		gone := keys[:0]
		for _, k := range keys {
			t.releaseLocked(sh, k)
			if sh.del(k) {
				gone = append(gone, k)
			}
		}
		sh.mu.Unlock()
		removed += len(gone)
		if fn != nil {
			for _, k := range gone {
				(*fn)(k, at)
			}
		}
	}
	return removed
}

// reindexLocked moves k in sh's label index from the labels of the entry it holds, if any, to the
// labels of v, the value about to replace it. The caller holds sh.mu.
func (t *Table[K, V]) reindexLocked(sh *tableShard[K, V], k K, v V) {
	t.unindexLocked(sh, k)
	for _, label := range t.labels(k, v) {
		keys := sh.labeled[label]
		if keys == nil {
			if sh.labeled == nil {
				sh.labeled = make(map[string]map[K]struct{})
			}
			keys = make(map[K]struct{})
			sh.labeled[label] = keys
		}
		keys[k] = struct{}{}
	}
}

// held returns the entry under k, live or expired, for a removal that must also reach an entry the
// sweep has not taken yet.
func (t *Table[K, V]) held(k K) (V, bool) {
	sh := t.shard(k)
	sh.mu.RLock()
	e, ok := sh.get(k)
	sh.mu.RUnlock()
	return e.v, ok
}

// keysWithLabel lists the keys filed under label, live or expired.
func (t *Table[K, V]) keysWithLabel(label string) []K {
	var keys []K
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.RLock()
		for k := range sh.labeled[label] {
			keys = append(keys, k)
		}
		sh.mu.RUnlock()
	}
	return keys
}

// unindexLocked takes k out of sh's label index, if the shard holds an entry under it. The caller
// holds sh.mu.
func (t *Table[K, V]) unindexLocked(sh *tableShard[K, V], k K) {
	if old, had := sh.get(k); had {
		t.unindexValueLocked(sh, k, old.v)
	}
}

// unindexValueLocked takes k, whose entry holds v, out of sh's label index under each label of v,
// dropping a label no key is filed under any more. A table without WithLabels has no index. The caller
// holds sh.mu.
func (t *Table[K, V]) unindexValueLocked(sh *tableShard[K, V], k K, v V) {
	if t.labels == nil {
		return
	}
	for _, label := range t.labels(k, v) {
		keys := sh.labeled[label]
		delete(keys, k)
		if len(keys) == 0 {
			delete(sh.labeled, label)
		}
	}
}

// DeleteByLabel removes the entries filed under label from every table created WithLabels and every
// cache created WithCacheLabels, and reports how many it removed. It is how a removal reaches what
// components hold for a caller without knowing which components hold anything: a caller's verified
// tokens. Each table's delete observer hears its keys, as Table.DeleteByLabel says. A cache is reached
// through its handle's Cache.EvictByLabel, never its own tables, which are internal and skipped, so
// its generation moves as for any eviction.
func (s *Store) DeleteByLabel(label string) int {
	s.tablesMu.RLock()
	tables := make([]tableHandle, 0, len(s.tables))
	for name, t := range s.tables {
		if !strings.HasPrefix(name, internalPrefix) {
			tables = append(tables, t)
		}
	}
	caches := slices.Clone(s.caches)
	s.tablesMu.RUnlock()
	removed := 0
	for _, t := range tables {
		removed += t.DeleteByLabel(label)
	}
	for _, c := range caches {
		removed += c.EvictByLabel(label)
	}
	return removed
}
