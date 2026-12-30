package livestore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cache holds only the values someone asked for, fetched by its loader on a miss from wherever they
// live (the config store, another service), and dropped by expiry or eviction. A miss means "go
// fetch", never "does not exist": data whose every row memory must hold is a Collection, and data
// the process writes itself is a Table.
//
// A cache is read through Get with a request of type Req. The key function the cache was created
// with names the entry a request reads, and on a miss the cache's loader produces the value from the
// request. A request carries what a load needs beyond its key, such as a live subject token whose
// fingerprint is in the key; callers that share a load all get the answer to one caller's request,
// so a key names everything the answer depends on.
//
//   - Get never hands a caller that misses a load that started before its call, so a caller whose
//     own write and eviction committed while a load was running gets a fresh load, not that one.
//     Callers that miss while a load runs share one follow-up load, so a burst costs at most two
//     loads. A failed load is not cached, so the next caller retries it. A panicking loader releases
//     its waiters with an error and re-raises on the stack of the caller that ran it.
//   - A generation counter increments on every eviction and flush. A load records it before the
//     loader runs and drops its result if it moved, so a load racing an eviction never re-installs
//     what the eviction removed.
//   - An optional secondary index maps a loader-chosen string (typically a row's primary key) to the
//     cache key holding it, so a write path that knows only the row can evict it.
//   - An optional validator runs on every hit; an entry it rejects is removed and read as a miss, so
//     Get loads it again.
//   - Optional labels (WithCacheLabels) file each entry under strings its key and value name, so
//     EvictByLabel, and Store.DeleteByLabel, drop every entry filed under one label without a sweep.
//
// The cache holds no lock across a loader call, so a loader may do database reads or network I/O.
// Unlike an LRU, a Cache has no capacity: entries stay until evicted or expired.
type Cache[Req, V any] struct {
	cacheSettings[V]
	store *Store
	name  string
	// key names the entry a request reads; load produces it on a miss, with the secondary-index key
	// to register for it (empty for none).
	key     func(Req) string
	load    func(ctx context.Context, req Req) (V, string, error)
	entries *Table[string, cacheEntry[V]]
	// byIndex maps a secondary-index key to the cache key holding it; a binding expires with its
	// entry.
	byIndex *Table[string, string]

	// mu guards generation, byIndex and every write to entries, so a generation check and the write
	// it allows are one step.
	mu         sync.Mutex
	generation uint64
	// versions numbers every install, so each entry's version is unique for the cache's life.
	versions uint64

	// fills runs loads, one per key at a time, never sharing a load that started before a caller.
	fills readGroup
}

// cacheSettings is what a cache's options set. It names only the value type, so an option that does
// not know a cache's request type, such as Interns, can set it.
type cacheSettings[V any] struct {
	// sharedFills is the WithSharedFills setting, which NewCache hands the cache's fills.
	sharedFills bool
	validator   func(V) bool
	ttl         func(V) time.Duration
	negative    func(V) bool
	negativeTTL time.Duration
	// interns are the Interns declarations, which the entries table applies.
	interns []tableIntern[cacheEntry[V]]
	// labels is the WithCacheLabels function, which the entries table applies; nil for none.
	labels func(key string, value V) []string
}

// cacheEntry is one cached value, its secondary-index key, and the version it was installed at,
// unique for the cache's life, so a validator's verdict on a value read earlier is acted on only if
// it is still that value.
type cacheEntry[V any] struct {
	indexKey string
	value    V
	version  uint64
}

// CacheOption configures a Cache: WithSharedFills, WithValidator, WithCacheTTL,
// WithCacheNegativeTTL, WithCacheLabels and Interns make one.
type CacheOption[V any] interface{ applyCache(*cacheSettings[V]) }

// cacheOptionFunc is a CacheOption that sets fields of a cache's settings.
type cacheOptionFunc[V any] func(*cacheSettings[V])

// applyCache sets the option on s.
func (f cacheOptionFunc[V]) applyCache(s *cacheSettings[V]) { f(s) }

// WithSharedFills makes a caller of Get that misses while a load for the key is running share that
// load's result or error, instead of waiting for a load that starts after its call. It is for loads
// whose answer does not depend on when they started, such as a call to an upstream service, where
// concurrent callers should cause one call. Errors are still never cached.
func WithSharedFills[V any]() CacheOption[V] {
	return cacheOptionFunc[V](func(s *cacheSettings[V]) { s.sharedFills = true })
}

// WithValidator installs a hit-time validity check: entries for which valid returns false are
// removed and read as misses.
func WithValidator[V any](valid func(V) bool) CacheOption[V] {
	return cacheOptionFunc[V](func(s *cacheSettings[V]) { s.validator = valid })
}

// WithCacheTTL gives each entry the TTL ttl reports for its value, so entries nobody reads again do
// not stay. Zero keeps the entry until it is evicted; a negative TTL means the value has already
// run out, and it is not installed.
func WithCacheTTL[V any](ttl func(V) time.Duration) CacheOption[V] {
	return cacheOptionFunc[V](func(s *cacheSettings[V]) { s.ttl = ttl })
}

// WithCacheNegativeTTL keeps negative results, the ones negative matches, for ttl only. Zero keeps
// them until they are evicted, as for any entry, and a negative ttl keeps no negative result.
func WithCacheNegativeTTL[V any](negative func(V) bool, ttl time.Duration) CacheOption[V] {
	return cacheOptionFunc[V](func(s *cacheSettings[V]) { s.negative, s.negativeTTL = negative, ttl })
}

// WithCacheLabels files each entry under the labels labels returns for its key and value, as
// WithLabels does for a table: EvictByLabel drops every entry filed under one label without a sweep,
// and Store.DeleteByLabel reaches the cache through it, so the same naming rules apply. labels runs
// on every install and removal, under the cache's lock, so it must be fast and pure.
func WithCacheLabels[V any](labels func(key string, value V) []string) CacheOption[V] {
	return cacheOptionFunc[V](func(s *cacheSettings[V]) { s.labels = labels })
}

// NewCache creates a cache under name. key names the entry a request reads, and load produces it on
// a miss: the value for the request, the secondary-index key to register for it (empty for none),
// and an error, which is returned to the callers the load serves and never cached. Its two tables
// are the store's own, internal:<name> and internal:<name>_index, so no component can drop them
// from under it. It fails when the name is empty, key or load is nil, or a cache of that name
// exists, and with ErrInSubscriber when ctx is a subscriber's.
func (s *Store) NewCache[Req, V any](ctx context.Context, name string, key func(Req) string, load func(ctx context.Context, req Req) (value V, indexKey string, err error), opts ...CacheOption[V]) (*Cache[Req, V], error) {
	if err := inSubscriber(ctx); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, errors.New("livestore: empty cache name")
	}
	if key == nil || load == nil {
		return nil, fmt.Errorf("livestore: cache %s needs a key function and a loader", name)
	}
	c := &Cache[Req, V]{store: s, name: name, key: key, load: load}
	for _, opt := range opts {
		opt.applyCache(&c.cacheSettings)
	}
	c.fills.shareInFlight = c.sharedFills
	// The options are applied first, so the entries table has its Interns before it is shared.
	entries := newTable[string, cacheEntry[V]](internalPrefix+name, tableOptions{})
	entries.interns = c.interns
	if labels := c.labels; labels != nil {
		entries.labels = func(key string, e cacheEntry[V]) []string { return labels(key, e.value) }
	}
	if err := s.addTable(entries.Name(), entries, ""); err != nil {
		return nil, err
	}
	byIndex := newTable[string, string](internalPrefix+name+"_index", tableOptions{})
	if err := s.addTable(byIndex.Name(), byIndex, ""); err != nil {
		s.dropTable(entries.Name())
		return nil, err
	}
	c.entries, c.byIndex = entries, byIndex
	s.tablesMu.Lock()
	s.caches = append(s.caches, c)
	s.tablesMu.Unlock()
	return c, nil
}

// Get returns the value for req: the entry held under req's key when the validator accepts it, or
// else what the cache's loader returns for req, run with ctx. A loaded value is installed unless an
// eviction or flush landed while the load ran; a loader error is returned with the value the loader
// gave and never cached. A caller that misses never receives a load that started before its call:
// one that arrives while a load runs waits for it, then shares one follow-up load with every other
// caller that arrived meanwhile, run with one of their requests, unless the cache was built
// WithSharedFills. A waiting caller whose ctx ends returns ctx.Err() without waiting further.
func (c *Cache[Req, V]) Get(ctx context.Context, req Req) (V, error) {
	key := c.key(req)
	if value, ok := c.Peek(key); ok {
		return value, nil
	}
	return c.fill(ctx, key, req)
}

// Peek returns the entry held for key without loading it, for a caller that must know whether a
// value is held before it gathers what a load needs. An entry the validator rejects is removed and
// read as a miss.
func (c *Cache[Req, V]) Peek(key string) (V, bool) {
	var zero V
	ent, ok := c.entries.Get(key)
	if !ok {
		return zero, false
	}
	// The validator is caller code and may call back into the cache, so it runs without c.mu; the
	// entry is removed only if it is still the version that was judged.
	if c.validator != nil && !c.validator(ent.value) {
		c.mu.Lock()
		if cur, ok := c.entries.Get(key); ok && cur.version == ent.version {
			c.removeLocked(key, cur)
		}
		c.mu.Unlock()
		return zero, false
	}
	return ent.value, true
}

// Expiry returns when key's entry expires, and false when key holds no live entry or its entry
// never expires.
func (c *Cache[Req, V]) Expiry(key string) (time.Time, bool) {
	return c.entries.Expiry(key)
}

// fill is Get's miss path: it runs the loader for req and installs its result under key, whether or
// not key holds an entry, as Get describes.
func (c *Cache[Req, V]) fill(ctx context.Context, key string, req Req) (V, error) {
	var panicked any
	out, err := c.fills.DoValue(ctx, key, func() (any, error) {
		c.mu.Lock()
		gen := c.generation
		c.mu.Unlock()
		value, indexKey, err := c.runLoader(ctx, req, &panicked)
		if err == nil {
			c.setIfGeneration(key, indexKey, value, gen)
		}
		return value, err
	})
	if panicked != nil {
		panic(panicked)
	}
	value, _ := out.(V)
	return value, err
}

// runLoader calls the cache's loader for req, turning a panic into an error for the callers the load
// serves and recording it in panicked, so fill re-raises it on the stack of the caller that ran the
// load.
func (c *Cache[Req, V]) runLoader(ctx context.Context, req Req, panicked *any) (value V, indexKey string, err error) {
	defer func() {
		if r := recover(); r != nil {
			*panicked = r
			err = fmt.Errorf("livestore: cache loader panicked: %v", r)
		}
	}()
	return c.load(ctx, req)
}

// setIfGeneration installs value under key unless an eviction or flush moved the generation since
// gen was read. A value whose TTL has already run out is not installed, and the entry it would have
// replaced keeps its index binding, so an eviction by that index key still reaches it. The TTL is
// worked out before c.mu is taken: the TTL functions are caller code and may call back into the
// cache, and they read only the value.
func (c *Cache[Req, V]) setIfGeneration(key, indexKey string, value V, gen uint64) {
	ttl, keep := c.entryTTL(value)
	if !keep {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != gen {
		return
	}
	c.versions++
	next := cacheEntry[V]{indexKey: indexKey, value: value, version: c.versions}
	if cur, ok := c.entries.Get(key); ok && cur.indexKey != indexKey && cur.indexKey != "" {
		if owner, _ := c.byIndex.Get(cur.indexKey); owner == key {
			c.byIndex.Delete(cur.indexKey)
		}
	}
	if indexKey != "" {
		c.evictIndexOwnerLocked(indexKey, key)
		c.byIndex.PutWithTTL(indexKey, key, ttl)
	}
	c.entries.PutWithTTL(key, next, ttl)
}

// entryTTL is the TTL an entry for value is stored with, zero for none, and false when the value has
// already run out, which a negative TTL means for negative results as for any other.
func (c *Cache[Req, V]) entryTTL(value V) (time.Duration, bool) {
	if c.negative != nil && c.negative(value) {
		return c.negativeTTL, c.negativeTTL >= 0
	}
	if c.ttl == nil {
		return 0, true
	}
	ttl := c.ttl(value)
	return ttl, ttl >= 0
}

// evictIndexOwnerLocked removes the entry bound to indexKey when it is not newKey, an invalidation
// of that key: the generation moves so a fill for the former owner cannot re-install it. Caller
// holds c.mu.
func (c *Cache[Req, V]) evictIndexOwnerLocked(indexKey, newKey string) {
	owner, ok := c.byIndex.Get(indexKey)
	if !ok || owner == newKey {
		return
	}
	if cur, ok := c.entries.Get(owner); ok {
		c.generation++
		c.removeLocked(owner, cur)
	}
}

// removeLocked drops key's entry and its index binding. Caller holds c.mu.
func (c *Cache[Req, V]) removeLocked(key string, ent cacheEntry[V]) {
	c.entries.Delete(key)
	if ent.indexKey != "" {
		if owner, _ := c.byIndex.Get(ent.indexKey); owner == key {
			c.byIndex.Delete(ent.indexKey)
		}
	}
}

// Evict removes the entry for key, if any.
func (c *Cache[Req, V]) Evict(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	if cur, ok := c.entries.Get(key); ok {
		c.removeLocked(key, cur)
	}
}

// EvictByIndex removes the entry registered under indexKey, if any.
func (c *Cache[Req, V]) EvictByIndex(indexKey string) {
	if indexKey == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	if key, ok := c.byIndex.Get(indexKey); ok {
		if cur, ok := c.entries.Get(key); ok {
			c.removeLocked(key, cur)
		}
	}
}

// EvictWhere removes every entry whose key matches pred: a linear sweep for rare bulk
// invalidations. The generation moves before pred runs, so a fill that completes during the sweep
// sees the invalidation even for a key not cached when the sweep started.
func (c *Cache[Req, V]) EvictWhere(pred func(key string) bool) {
	if pred == nil {
		return
	}
	c.mu.Lock()
	c.generation++
	c.mu.Unlock()
	// pred is caller code and runs without c.mu, as Peek's validator does.
	var keys []string
	c.entries.Range(func(key string, _ cacheEntry[V]) bool {
		if pred(key) {
			keys = append(keys, key)
		}
		return true
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range keys {
		if cur, ok := c.entries.Get(key); ok {
			c.removeLocked(key, cur)
		}
	}
}

// EvictByLabel removes every entry filed under label (see WithCacheLabels), expired or not, with its
// index binding, and reports how many it removed. The generation moves, as for every eviction, so a
// fill that started before it cannot re-install what it removed. A cache created without
// WithCacheLabels files no labels, removes nothing and leaves its running fills alone.
func (c *Cache[Req, V]) EvictByLabel(label string) int {
	if c.labels == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	removed := 0
	for _, key := range c.entries.keysWithLabel(label) {
		if cur, ok := c.entries.held(key); ok {
			c.removeLocked(key, cur)
			removed++
		}
	}
	return removed
}

// cacheName is the name the cache was created under.
func (c *Cache[Req, V]) cacheName() string { return c.name }

// Flush drops every entry.
func (c *Cache[Req, V]) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	c.entries.clear()
	c.byIndex.clear()
}

// Len reports the number of entries.
func (c *Cache[Req, V]) Len() int {
	n := 0
	c.entries.Range(func(string, cacheEntry[V]) bool { n++; return true })
	return n
}

// EncodeKey builds a collision-free composite key from parts, for
// callers whose key is a tuple of caller-controlled strings (e.g.
// (auth mode, identity, mcp client ID): identity is frequently a
// caller-asserted string with no charset restriction). A naive
// separator-joined key lets one part's content forge a boundary, e.g.
// join("\x00", "a\x00b", "c") and join("\x00", "a", "b\x00c") would build
// the identical string, aliasing two distinct tuples onto one entry
// and skewing any eviction predicate that parses the key back apart.
// Length-prefixing each part makes that forgery impossible regardless of
// what bytes a part contains. Pair with DecodeKey to parse it back. The key
// is built in one allocation of its exact size.
func EncodeKey(parts ...string) string {
	size := 0
	for _, p := range parts {
		size += decimalLen(len(p)) + 1 + len(p)
	}
	var b strings.Builder
	b.Grow(size)
	var digits [20]byte
	for _, p := range parts {
		b.Write(strconv.AppendInt(digits[:0], int64(len(p)), 10))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

// decimalLen is how many digits strconv.Itoa writes for n, which is never
// negative here.
func decimalLen(n int) int {
	digits := 1
	for n >= 10 {
		n /= 10
		digits++
	}
	return digits
}

// DecodeKey is EncodeKey's inverse: it parses exactly n length-prefixed
// parts out of key, in the order EncodeKey wrote them. ok is false for a
// key that isn't in the length-prefixed form EncodeKey builds for n parts
// (impossible for keys a well-behaved caller produces with EncodeKey).
func DecodeKey(key string, n int) (parts []string, ok bool) {
	if n < 0 {
		return nil, false
	}
	rest := key
	parts = make([]string, 0, n)
	for range n {
		i := strings.IndexByte(rest, ':')
		if i < 0 {
			return nil, false
		}
		lengthText := rest[:i]
		length, err := strconv.Atoi(lengthText)
		if err != nil || length < 0 || strconv.Itoa(length) != lengthText {
			return nil, false
		}
		rest = rest[i+1:]
		if length > len(rest) {
			return nil, false
		}
		parts = append(parts, rest[:length])
		rest = rest[length:]
	}
	if rest != "" {
		return nil, false
	}
	return parts, true
}
