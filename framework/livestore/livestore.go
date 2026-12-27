// Package livestore holds the data a Bifrost process keeps in memory: configuration records loaded
// from the config store, runtime state keyed by those records, and tables a component owns.
//
// New returns a store with a collection registered for each config store table, reached through
// Store.Collections, and the tables derived from them that several components read, reached through
// Store.Views. Configuration reaches memory three ways: LoadAll reads every registered kind from
// the database at boot, LoadRecords publishes records the caller built for a process without a
// database, and Refresh re-reads the named rows from the database after a write. A write reaches
// memory only through the refresh that follows it, so a record holds what the database held when
// its row was last read. Readers keep typed collections and read through them; nothing on the
// request path looks a collection up by name.
//
// Which structure holds a piece of data follows from what a miss means:
//
//   - Collection: every row of one config-database kind, loaded at boot and refreshed after every
//     write. A miss means the row does not exist; Load is only the safety net for a row written to
//     the database that no refresh has brought in yet.
//   - Cache: only the values someone asked for, fetched by a loader on a miss from wherever they
//     live (the config store included) and dropped by expiry or eviction. A miss means "go fetch".
//   - Table: what the process itself writes, with no loader. A miss means nothing was written yet.
//     State tables keyed by a record and tables with a generation are tables.
package livestore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

// Kind names one record type, such as "virtual_key" or "budget". Registration, ordering and
// refreshes refer to collections by kind; reads go through the typed handle instead.
type Kind string

// Hash identifies an interned value by its content.
type Hash [16]byte

var (
	// ErrNoDatabase is returned by calls that read the database when the store was booted from
	// records (LoadRecords) rather than from a database.
	ErrNoDatabase = errors.New("livestore: no database")
	// ErrNotLoaded is returned by refreshes and loads before LoadAll or LoadRecords has run.
	ErrNotLoaded = errors.New("livestore: store not loaded")
	// ErrLoaded is returned by a registration after LoadAll or LoadRecords, and by a second
	// LoadAll or LoadRecords.
	ErrLoaded = errors.New("livestore: store already loaded")
	// ErrInSubscriber is returned when a subscriber or a hook (Hook) calls a method that changes
	// the store (a refresh, a load, or creating or dropping a table) with the context it was given:
	// it runs inside a refresh or a publish, so the call would deadlock or change the store under it.
	ErrInSubscriber = errors.New("livestore: called from a subscriber or hook")
	// ErrUniqueConflict matches a UniqueConflictError: a write that would leave two records under
	// one key of a unique index, which is refused.
	ErrUniqueConflict = errors.New("livestore: unique index conflict")
	// ErrNoLiveStore is what a component that needs the live store wraps when it is given none,
	// so every such refusal reads the same and can be matched with errors.Is.
	ErrNoLiveStore = errors.New("live store is required")
	// ErrNoClientSettings is what a component that reads the client settings on every request wraps
	// when it is given a live store that holds none, so it fails when it is built.
	ErrNoClientSettings = errors.New("the live store holds no client settings")
)

// UniqueConflictError reports a write refused because it would leave more than one record under
// Key in the unique index Index of Kind. Nothing from that write was published.
type UniqueConflictError struct {
	Kind  Kind
	Index string
	Key   string
	IDs   []string // the records that would share the key, in ID order
}

// Error names the records and the index they would share a key in, never the key: a unique key
// can be a credential, such as a virtual key's value, and callers log this error. A caller that
// needs the key reads Key through errors.As.
func (e *UniqueConflictError) Error() string {
	return fmt.Sprintf("livestore: %s %s would share a key in unique index %s", e.Kind, strings.Join(e.IDs, ", "), e.Index)
}

// Is makes errors.Is(err, ErrUniqueConflict) match.
func (e *UniqueConflictError) Is(target error) bool { return target == ErrUniqueConflict }

const (
	// pageSize is how many rows LoadAll and RefreshKind read per page.
	pageSize = 1000
	// loadParallelism is how many kinds LoadAll reads at once. Each read holds one database
	// connection and its kind's pages until they are published.
	loadParallelism = 8
	// recordLockStripes is how many locks records are spread over; two records can share one.
	recordLockStripes = 1024
	// holderBatch is how many of the records a removal leaves to re-read are read and published at
	// once. A refresh of another record that shares their locks waits for one batch at most.
	holderBatch = 500
	// sweepInterval is how often expired table entries and unused interned values are removed.
	sweepInterval = 30 * time.Second
	// internedGrace is how long an interned value no record uses is kept, so a record that gives
	// its value up and takes it back soon after, as a reload or a reverted edit does, finds the
	// copy still there.
	internedGrace = 5 * time.Minute
)

// internalPrefix starts the name of every table the store creates for itself, such as the misses
// a collection's Load remembers. NewTable and DropTable refuse such names, so no component can
// create one ahead of the store or drop one from under it.
const internalPrefix = "internal:"

// now is the clock every expiry and grace period reads. Tests replace it.
var now = time.Now

// Ref names one database row and the record built from it. Refresh re-reads the row; a Remove
// ref drops the record without a read, and is for an explicit delete only. A caller that lists
// rows itself passes a held record its list leaves out as a plain ref, so the record is removed
// only when its own read finds the row gone: the list may be older than the record.
type Ref struct {
	Kind   Kind
	ID     string
	Remove bool // drop now, without reading the database: deletes
}

// MissingError reports rows a refresh with KeepMissing could not find. Their records are left as
// they were, unless the same refresh also reads a record the row is a child of: the parent's read
// of its children then settles the row's record as it settles any child's, so the record can be
// updated or removed although the row is still reported here.
type MissingError struct {
	Refs []Ref
}

// Error lists the rows that were still missing.
func (e *MissingError) Error() string {
	parts := make([]string, 0, len(e.Refs))
	for _, r := range e.Refs {
		parts = append(parts, string(r.Kind)+"/"+r.ID)
	}
	return "livestore: rows not found after retries: " + strings.Join(parts, ", ")
}

// Hook is what the store calls as its memory changes, for an owner that keeps its own record of
// what memory holds in step with the store's database loads. A store's hooks are given to New
// (WithHooks) and cannot change afterwards; at each point the store calls every hook, in the order
// they were given, one after another. A hook returns no error and cannot fail a load. It runs on
// the goroutine of the refresh that calls it, which waits for it, so it must be fast. Calling
// Refresh, RefreshKind, Collection.Load, NewTable, NewCache or DropTable with the context a hook is
// given returns ErrInSubscriber.
//
// Values pass from BeforeLoad to AfterLoad of one load on the context, as a plugin carries values
// from its pre-hook to its post-hook, but with context.WithValue: BeforeLoad returns its context with
// the values its AfterLoad needs added, the store passes that context on, and AfterLoad reads them
// with ctx.Value. Hooks only add values, each under an unexported key type of its own, as with any
// context key, so hooks see one another's values only when they share a key. The values belong to
// one load: a Refresh's retries, lock widenings and unique-conflict passes keep them, and a load that
// never reaches AfterLoad drops them. The loaders read with the caller's deadline, cancellation and
// values plus the hooks' values, and with no hook's mark.
//
// BeforeLoad and AfterLoadFailed are given the load's scope (LoadScope): what it was asked to read.
// The refs AfterLoad is given can reach past it, to the children a load follows and the holders of
// a contested unique key it re-reads.
//
// A load that reads records again through a link (the held children a parent it read no longer
// lists, the SetNull children of a record it found gone, the records a References link finds under
// a record it read back under another row ID or did not hold, the records it read that name a parent
// it found gone or created again) reads each such batch as a load of its own: BeforeLoad runs with the batch as
// its scope right before the batch's query, from the context the load's caller gave and under the
// record locks of the load that follows the link, and AfterLoad with the batch's records once that
// load publishes, after the load's own AfterLoad, or AfterLoadFailed when the batch's read fails. A
// pass that publishes nothing for another reason drops the batch's values, and reads the batch again
// with a BeforeLoad of its own when it runs again.
//
// The refs a hook is given are ordered by kind, then ID. A ref with Remove set names a record memory
// does not hold once the change is in; one without names a record memory holds as it was read. The
// store hands the same slice to every hook, so a hook must not change it, and keeps a copy when it
// keeps the list past its return. AfterLoad and AfterRemove run once their publish is in memory and
// its subscribers have run, while the record locks of that publish are still held, so for any one
// record the hook calls come in the order its memory changed; calls about different records may
// run at the same time. LoadAll, LoadRecords, table writes and the background sweep call no hook.
// Any new path that reads the database and publishes collection records calls BeforeLoad,
// AfterLoad and AfterLoadFailed as Refresh does.
type Hook interface {
	// BeforeLoad runs once per Refresh or RefreshKind that reads the database, after the
	// refresh's removals and before its first query, outside every record lock, so it may query db,
	// and once more before each batch such a load reads again through a link, under that load's
	// record locks.
	// It returns ctx with the values its AfterLoad needs added (context.WithValue under the hook's
	// own unexported key type), or ctx itself; a nil return keeps ctx. It only adds values: the load
	// reads with the returned context, so it keeps ctx's deadline and cancellation. Each hook is
	// given the context the hook before it returned. A Refresh's retries, lock widenings and
	// re-reads of the holders of a contested unique key share its one call and its values. A read
	// that fails or is refused for a unique key calls AfterLoadFailed instead of AfterLoad. A row
	// the read does not find reaches AfterLoad as a Remove ref, unless KeepMissing is given, when
	// neither hears of it. A Refresh with nothing to read (Remove refs alone) does not call
	// BeforeLoad. scope is what the load was asked to read.
	BeforeLoad(ctx context.Context, db *gorm.DB, scope LoadScope) context.Context
	// AfterLoad runs once the load's records are in memory, with every record it read: new,
	// changed, unchanged, or removed because its row (or its Cascade parent's) was gone. A Refresh
	// hands it the rows it named, the children it followed and the holders it re-read, a
	// RefreshKind every row of the kind it listed and the records it removed. ctx carries the
	// values every hook's BeforeLoad added for the load.
	AfterLoad(ctx context.Context, loaded []Ref)
	// AfterLoadFailed runs once when a load whose BeforeLoad ran ends without publishing what it
	// was asked to read: its read failed after its retries, or the database gives two of its records
	// one unique key. err is what the Refresh or RefreshKind returns. A Refresh that read in batches
	// may have published the batches before the one that failed, with their AfterLoad, before
	// AfterLoadFailed runs. A KeepMissing row the load does not find is not a failure here: the
	// caller's MissingError says whether the row should exist. ctx carries the values every hook's
	// BeforeLoad added for the load, and scope is the one BeforeLoad was given.
	AfterLoadFailed(ctx context.Context, scope LoadScope, err error)
	// AfterRemove runs once a Refresh's Remove refs and the Cascade children under them have
	// left memory, before anything is read. Records a load finds gone go to AfterLoad instead.
	AfterRemove(ctx context.Context, removed []Ref)
}

// LoadScope is what one load was asked to read: the records Refs names, or with Kind set, every
// record of that kind (RefreshKind). The refs of a Refresh are its plain refs and the SetNull
// children its removals re-read, and those of a batch a load reads again through a link the batch's
// records, ordered by kind, then ID, each once, none with Remove set.
type LoadScope struct {
	Refs []Ref
	Kind Kind
}

// idsScope is the scope of a batch that reads ids of kind.
func idsScope(kind Kind, ids []string) LoadScope {
	refs := make([]Ref, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, Ref{Kind: kind, ID: id})
	}
	slices.SortFunc(refs, func(a, b Ref) int { return cmp.Compare(a.ID, b.ID) })
	return LoadScope{Refs: slices.Compact(refs)}
}

// refsScope is the scope of a Refresh that reads reads and re-reads holders.
func refsScope(reads, holders []Ref) LoadScope {
	refs := make([]Ref, 0, len(reads)+len(holders))
	for _, r := range append(slices.Clone(reads), holders...) {
		refs = append(refs, Ref{Kind: r.Kind, ID: r.ID})
	}
	slices.SortFunc(refs, func(a, b Ref) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	return LoadScope{Refs: slices.Compact(refs)}
}

// RefreshOption changes how Refresh treats the rows it reads.
type RefreshOption func(*refreshOptions)

// refreshOptions collects the options one Refresh call was given.
type refreshOptions struct {
	keepMissing bool
	retries     int
	wait        time.Duration
	errRetries  int
	errWait     time.Duration
	// errWithin is set by RetryErrorsWithin: a failed read is retried until errUntil, which
	// Refresh sets from the context's deadline, or errBudget from its start when there is none.
	errWithin bool
	errBudget time.Duration
	errUntil  time.Time
}

// RetryMissing re-reads a missing row up to n times, wait apart, when memory holds no record for
// it: a row written elsewhere can be named before it is readable here. A missing row whose record
// memory holds is gone, since a row once read does not come back, so its record is removed at once
// without a retry, and a row still missing after the retries is removed too (nothing is published
// for a row memory never held). Deletes are Remove refs, which read nothing.
func RetryMissing(n int, wait time.Duration) RefreshOption {
	return func(o *refreshOptions) {
		o.retries = n
		o.wait = wait
	}
}

// KeepMissing leaves the record of a row the refresh does not find as it is and reports the row in
// a MissingError, instead of removing it (unless the same refresh reads its parent; see
// MissingError), for a row that is never deleted, so a missing one is a failed read, and for a load
// that has nothing to publish when the row is not there. It composes with RetryMissing, whose
// retries then run before the row is reported, for every missing row, whether or not memory holds a
// record for it.
func KeepMissing() RefreshOption {
	return func(o *refreshOptions) {
		o.keepMissing = true
	}
}

// RetryErrors reads again when a refresh's read fails with an error, up to n times, wait apart,
// for a caller that cannot report the failure back, such as one applying a change made
// elsewhere. A failed read publishes nothing, and each retry reads every row again. It never
// retries once the context is cancelled or past its deadline, and returns the last read's error
// when the retries run out. It composes with RetryMissing and KeepMissing, which handle a read that
// succeeds without finding a row. It replaces a RetryErrorsWithin given before it.
func RetryErrors(n int, wait time.Duration) RefreshOption {
	return func(o *refreshOptions) {
		o.errRetries = n
		o.errWait = wait
		o.errWithin = false
	}
}

// RetryErrorsWithin reads again when a refresh's read fails with an error, wait apart, until the
// context's deadline, or until budget has passed since Refresh was called when the context has
// none: for a caller that answers for its own write, which has to give up in time to report the
// failure. A retry starts only when it would start before that limit, never once the context is
// cancelled or past its deadline, and the last read's error is returned when retrying stops. The
// limit is checked before each retry starts; a retry that has started then waits for its record
// locks like any refresh, so its read can run past the limit and its result is returned. As
// with RetryErrors, a failed read publishes nothing and each retry reads every row again; the one
// of the two given last applies. It composes with RetryMissing and KeepMissing, which handle a read
// that succeeds without finding a row.
func RetryErrorsWithin(budget, wait time.Duration) RefreshOption {
	return func(o *refreshOptions) {
		o.errRetries = 0
		o.errWithin = true
		o.errBudget = budget
		o.errWait = wait
	}
}

// DefaultWriteRetryBudget and DefaultWriteRetryWait are the RetryErrorsWithin bounds a writer uses
// to re-read the rows it just made: a failed read is retried DefaultWriteRetryWait apart until the
// context's deadline or, when it has none, for DefaultWriteRetryBudget, the first read and up to
// two retries. That rides out a dropped connection, a failover or a lock timeout while the caller
// still gets an answer within seconds.
const (
	DefaultWriteRetryBudget = 5 * time.Second
	DefaultWriteRetryWait   = 2 * time.Second
)

// RetryWriteErrors applies the shared error retry policy for post-commit reads.
func RetryWriteErrors() RefreshOption {
	return RetryErrorsWithin(DefaultWriteRetryBudget, DefaultWriteRetryWait)
}

// retryError reports whether a read that failed on attempt (0 for the first read) is read again:
// while RetryErrors' count lasts or, with RetryErrorsWithin, when a read after the wait would
// start before the limit.
func (o refreshOptions) retryError(attempt int) bool {
	if o.errWithin {
		return time.Now().Add(max(o.errWait, 0)).Before(o.errUntil)
	}
	return attempt < o.errRetries
}

// withinLimit reports whether a retry may still start now. With RetryErrorsWithin it is checked
// again once the wait is over, since a wait can end later than it was asked to; with RetryErrors
// the count alone decides.
func (o refreshOptions) withinLimit() bool {
	return !o.errWithin || time.Now().Before(o.errUntil)
}

// RetryRead runs read, a read of one row made outside Refresh, with the retries opts give a
// Refresh's reads, so a caller that reads a row itself waits for it exactly as a Refresh given the
// same options waits for a row memory holds no record for: RetryRead does not know what memory
// holds, so it waits for any row it does not find. read reports whether it found the row: one it
// did not find is read again as RetryMissing says, wait apart, and a read that fails with an error
// is run again, with the missing-row retries, as RetryErrors or RetryErrorsWithin says. It returns
// the last read's result, so a row still missing after the retries is found false with a nil error,
// and a read still failing returns its error; a context that ends while it waits to read a missing row
// again returns the context's error instead. With neither option a missing row is returned at once
// and a failed read is not retried.
func RetryRead(ctx context.Context, read func(context.Context) (bool, error), opts ...RefreshOption) (bool, error) {
	var cfg refreshOptions
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.errWithin {
		if deadline, ok := ctx.Deadline(); ok {
			cfg.errUntil = deadline
		} else {
			cfg.errUntil = time.Now().Add(cfg.errBudget)
		}
	}
	for attempt := 0; ; attempt++ {
		found, err := readWaitingForMissing(ctx, read, cfg)
		if err == nil || !cfg.retryError(attempt) || ctx.Err() != nil {
			return found, err
		}
		if retryWait(ctx, cfg.errWait) != nil || !cfg.withinLimit() {
			return false, err
		}
	}
}

// readWaitingForMissing is one attempt of RetryRead: read, then read again while the row is
// missing, as many times as RetryMissing allows, the wait apart, as Refresh reads a row it did not
// find. A failed read or an ended context ends the attempt with its error.
func readWaitingForMissing(ctx context.Context, read func(context.Context) (bool, error), cfg refreshOptions) (bool, error) {
	found, err := read(ctx)
	for attempt := 0; err == nil && !found && attempt < cfg.retries; attempt++ {
		if err := sleep(ctx, cfg.wait); err != nil {
			return false, err
		}
		found, err = read(ctx)
	}
	return found, err
}

// Record is one record handed to LoadRecords. Build it with Rec.
type Record struct {
	coll  kindHandle // the collection Rec built it from, which LoadRecords checks is its own
	id    string
	value any
}

// Rec builds the Record for v in collection c. The record keeps c, so LoadRecords can refuse a
// record built from a collection another store registered instead of publishing a value of the
// wrong type.
func Rec[T any](c *Collection[T], v *T) Record {
	return Record{coll: c, id: c.loader.ID(v), value: v}
}

// Store owns every collection and table, and the one write path for configuration records.
// Collections holds the typed collection of each config store table; a build that registers
// collections of its own keeps their handles beside it. Singletons holds the kinds stored as one
// value, the settings. Views holds the tables the store derives from those collections for every
// component.
//
// tablesMu is separate from mu, which a publish holds while subscribers run, so a table call made
// from a subscriber can never wait on its own publish.
type Store struct {
	Collections *Collections
	Singletons  *Singletons
	Views       *Views

	mu       sync.Mutex  // the kind registry, and one publish at a time
	frozen   atomic.Bool // set by LoadAll or LoadRecords; kind registration fails after it
	loaded   atomic.Bool
	db       *gorm.DB
	kinds    map[Kind]kindHandle
	interned map[Kind]internedHandle
	order    []Kind                 // collections in dependency order, referenced kinds first
	children map[Kind][]childHandle // the ChildOf and References links of each parent kind
	parents  map[Kind][]childHandle // the ChildOf links, under each child kind

	kindOptions map[Kind][]any // options KindOptions adds to a kind's registration, each an Option of its records

	// passes are the refresh passes under way, each told of every record removed while it reads
	// (noteRemoval). mu guards it.
	passes []*readPass

	tablesMu sync.RWMutex // guards tables, states and caches; see Store
	tables   map[string]tableHandle
	states   map[Kind][]tableHandle
	caches   []cacheHandle // every cache; its two tables are also in tables, as internal ones

	recordLocks [recordLockStripes]sync.Mutex

	hooks []Hook // what WithHooks gave New, in order; see WithHooks

	sweepOnce sync.Once
	closeOnce sync.Once
	stop      chan struct{}
}

// newStore returns a store with nothing registered. New builds on it; tests of the engine use it
// directly, with kinds of their own.
func newStore() *Store {
	return &Store{
		kinds:    make(map[Kind]kindHandle),
		interned: make(map[Kind]internedHandle),
		children: make(map[Kind][]childHandle),
		parents:  make(map[Kind][]childHandle),
		tables:   make(map[string]tableHandle),
		states:   make(map[Kind][]tableHandle),
		stop:     make(chan struct{}),
	}
}

// Close stops the background sweep of expired table entries.
func (s *Store) Close() {
	s.closeOnce.Do(func() { close(s.stop) })
}

// claimKind checks that a kind name is free for a new collection or interned set. It fails
// after the store has loaded, and when the name is empty or already taken. The caller holds s.mu.
func (s *Store) claimKind(kind Kind) error {
	if s.frozen.Load() {
		return fmt.Errorf("register %q: %w", kind, ErrLoaded)
	}
	if kind == "" {
		return errors.New("livestore: empty kind")
	}
	if _, ok := s.kinds[kind]; ok {
		return fmt.Errorf("livestore: kind %q registered twice", kind)
	}
	if _, ok := s.interned[kind]; ok {
		return fmt.Errorf("livestore: kind %q registered twice", kind)
	}
	return nil
}

// addCollection registers a collection and the parent links it declared with ChildOf and
// References, under each link's parent kind, and its ChildOf links under the collection's own. A
// loaded store refuses before taking the lock: subscribers only run once the store is loaded, and
// they run under that lock, so a registration from a subscriber fails instead of waiting forever.
func (s *Store) addCollection(kind Kind, h kindHandle, links []childHandle) error {
	if s.frozen.Load() {
		return fmt.Errorf("register %q: %w", kind, ErrLoaded)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimKind(kind); err != nil {
		return err
	}
	s.kinds[kind] = h
	for _, l := range links {
		s.children[l.parent] = append(s.children[l.parent], l)
		if !l.removalOnly {
			s.parents[kind] = append(s.parents[kind], l)
		}
	}
	return nil
}

// addInterned registers an interned set under its kind. Like addCollection, a loaded store
// refuses before taking the lock.
func (s *Store) addInterned(kind Kind, h internedHandle) error {
	if s.frozen.Load() {
		return fmt.Errorf("register %q: %w", kind, ErrLoaded)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimKind(kind); err != nil {
		return err
	}
	s.interned[kind] = h
	s.sweepOnce.Do(func() { go s.sweepLoop() })
	return nil
}

// freeze fixes the registry and computes the dependency order. It fails when called twice, on
// a dependency cycle, or when a dependency or ChildOf parent names an unknown kind; the registry
// stays open then, so the caller can fix it and load again.
func (s *Store) freeze() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return ErrLoaded
	}
	for parent, links := range s.children {
		if _, ok := s.kinds[parent]; !ok {
			return fmt.Errorf("livestore: %q is a child of unknown kind %q", links[0].child.kindName(), parent)
		}
	}
	names := make([]Kind, 0, len(s.kinds))
	for k := range s.kinds {
		names = append(names, k)
	}
	slices.Sort(names)
	state := make(map[Kind]int, len(names)) // 1 visiting, 2 done
	order := make([]Kind, 0, len(names))
	var visit func(k Kind, path []Kind) error
	visit = func(k Kind, path []Kind) error {
		switch state[k] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("livestore: dependency cycle: %v", append(path, k))
		}
		state[k] = 1
		deps := slices.Clone(s.kinds[k].dependencies())
		slices.Sort(deps)
		for _, d := range deps {
			if _, ok := s.interned[d]; ok {
				continue // interned values are shared as the records holding them publish
			}
			if _, ok := s.kinds[d]; !ok {
				return fmt.Errorf("livestore: %q depends on unknown kind %q", k, d)
			}
			if err := visit(d, append(path, k)); err != nil {
				return err
			}
		}
		state[k] = 2
		order = append(order, k)
		return nil
	}
	for _, k := range names {
		if err := visit(k, nil); err != nil {
			return err
		}
	}
	s.order = order
	s.frozen.Store(true)
	return nil
}

// DB is the database the store loaded from and refreshes read, nil before LoadAll and for a store
// loaded from records. A caller that has to read rows the way a refresh will, before it runs, reads
// them here.
func (s *Store) DB() *gorm.DB {
	return s.db
}

// Link is a relation a registration declares, through ChildOf, ChildIDsOf or References: Child's
// records name a Parent record.
type Link struct {
	Parent, Child Kind
}

// Links lists the links of every registered kind, by parent and then child, for a check that each
// relation in the database has one. The registry is fixed once the store loads; before that it is
// read under the registry lock.
func (s *Store) Links() []Link {
	if !s.frozen.Load() {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	var out []Link
	for parent, links := range s.children {
		for _, l := range links {
			out = append(out, Link{Parent: parent, Child: l.child.kindName()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Parent != out[j].Parent {
			return out[i].Parent < out[j].Parent
		}
		return out[i].Child < out[j].Child
	})
	return out
}

// LoadAll fixes the registry and fills every collection from db. The kinds' rows are read
// concurrently, since no loader reads another collection, those of the kinds that declare RowID before
// the others (readAllKinds); the records are then published page by
// page in dependency order, IDs shared as each page is published, exactly as a kind-by-kind load
// publishes them. Subscribers registered before it receive each kind once, every record as
// created. Registration fails after it with ErrLoaded, and so does a second LoadAll or
// LoadRecords. Rows that would put two records under one key of a unique index fail it with a
// UniqueConflictError, and a read that fails fails it before anything is published.
func (s *Store) LoadAll(ctx context.Context, db *gorm.DB) error {
	if err := inSubscriber(ctx); err != nil {
		return err
	}
	if db == nil {
		return ErrNoDatabase
	}
	if err := s.freeze(); err != nil {
		return err
	}
	s.db = db
	read, err := s.readAllKinds(ctx, db)
	if err != nil {
		return err
	}
	for i, kind := range s.order {
		h := s.kinds[kind]
		collect := h.hasSubscribers()
		var changes []anyChange
		for _, recs := range read[i] {
			// Every kind these records name is published by now, so their IDs share its copies.
			h.sharePage(recs)
			page := make(map[string]any, len(recs))
			ids := make([]string, 0, len(recs))
			for _, v := range recs {
				id := h.idOf(v)
				page[id] = v
				ids = append(ids, id)
			}
			s.mu.Lock()
			if conflicts := h.uniqueConflicts(page, nil); len(conflicts) > 0 {
				s.mu.Unlock()
				return conflicts[0]
			}
			if changed := h.putAll(ids, page); collect {
				changes = append(changes, changed...)
			}
			s.mu.Unlock()
		}
		read[i] = nil
		if len(changes) > 0 {
			s.mu.Lock()
			h.notify(withSubscriber(ctx), changes)
			s.mu.Unlock()
		}
	}
	s.loaded.Store(true)
	return nil
}

// readAllKinds reads every kind's pages, loadParallelism kinds at a time, and returns them in the
// order of s.order. The kinds that declare their rows' IDs (RowID) are read before the others start:
// a record that names one is then never older than it, so when a row is deleted and created again while
// the store loads, either memory holds the old row, which a later refresh finds replaced, or the
// records naming it were read after its delete. The first read that fails cancels the others.
func (s *Store) readAllKinds(ctx context.Context, db *gorm.DB) ([][][]any, error) {
	read := make([][][]any, len(s.order))
	for _, withRowIDs := range []bool{true, false} {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(loadParallelism)
		for i, kind := range s.order {
			h := s.kinds[kind]
			if h.declaresRowID() != withRowIDs {
				continue
			}
			g.Go(func() error {
				pages, err := readPages(gctx, db, kind, h)
				read[i] = pages
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}
	return read, nil
}

// readPages reads every page of kind, whose collection is h.
func readPages(ctx context.Context, db *gorm.DB, kind Kind, h kindHandle) ([][]any, error) {
	var pages [][]any
	after := ""
	for {
		recs, next, err := h.readPage(ctx, db, after, pageSize)
		if err != nil {
			return nil, fmt.Errorf("livestore: load %s: %w", kind, err)
		}
		pages = append(pages, recs)
		if next == "" || len(recs) == 0 {
			return pages, nil
		}
		after = next
	}
}

// LoadRecords is LoadAll for a store with no database: the records come from the caller, built
// with Rec. It runs once, like LoadAll. Afterwards every call that reads the database returns
// ErrNoDatabase; Remove refs still work. A record not built with Rec on one of this store's
// collections fails it with an error before anything is published.
func (s *Store) LoadRecords(ctx context.Context, recs []Record) error {
	if err := inSubscriber(ctx); err != nil {
		return err
	}
	if err := s.freeze(); err != nil {
		return err
	}
	p := newPlan()
	for _, r := range recs {
		if r.coll == nil {
			return errors.New("livestore: record not built with Rec")
		}
		kind := r.coll.kindName()
		h, ok := s.kinds[kind]
		if !ok {
			return fmt.Errorf("livestore: record of unknown kind %q", kind)
		}
		if h != r.coll {
			return fmt.Errorf("livestore: record %s/%s was built from a collection this store did not register", kind, r.id)
		}
		p.upsert(kind, r.id, r.value)
	}
	if conflicts := s.publish(ctx, p); len(conflicts) > 0 {
		return conflicts[0]
	}
	s.loaded.Store(true)
	return nil
}

// Refresh brings the named rows into memory from the database. A row that exists replaces its
// record, and a row that is gone removes it: with RetryMissing after its retries when memory held
// no record for the row, and kept and reported when KeepMissing is given. A read that fails
// publishes nothing and returns its error, unless RetryErrors or RetryErrorsWithin is given.
// Children declared with ChildOf follow their parents: a refreshed parent's children are re-read,
// and a removed parent's children are removed or re-read as its OnDelete says. A lock per record
// is held from read to publish, for the named rows and for every child a refresh re-reads, so of
// two refreshes that read one row the later read always publishes last. The lock of each parent a
// published record names is held from the record's read too, so a parent's removal never publishes
// between them: a record is never published under a parent removed after its read. Subscribers are
// called before Refresh returns; a subscriber that calls Refresh with the context it was given gets
// ErrInSubscriber.
//
// A Remove ref drops its record without a read, with the Cascade children under it, in a publish
// of their own made before anything is read, so a delete takes effect even when the database is
// unreachable and no failed read can hold it back. The SetNull children of the records it dropped
// are re-read after, the first of them with the other rows, in batches that each take their own
// record locks and publish on their own. A batch is retried as the options say, with RetryErrors
// counting its retries per batch and RetryErrorsWithin keeping one limit for the whole call. When
// a batch still fails, Refresh reads no further one and returns its error: the removal and the
// batches before it are published, and the children left keep the reference until their next
// refresh. A plain ref for one of those children is read once, with them: a row that is gone
// removes its record and is not reported in a MissingError.
//
// A unique index never holds two records under one key. When the rows read would give a key to a
// record while memory still gives it to another, the other record may be stale (a rename
// no refresh has brought in yet), so Refresh re-reads it too, and in turn any record whose key
// that re-read contests, until no new holder turns up, and publishes them all. If the database
// still gives two records one key, nothing is published and Refresh returns a
// UniqueConflictError.
//
// With hooks (Hook), the removal's publish is followed by each hook's AfterRemove, and when rows
// are left to read, each hook's BeforeLoad runs once before the first read and its AfterLoad once
// the read is published.
func (s *Store) Refresh(ctx context.Context, refs []Ref, opts ...RefreshOption) error {
	if err := inSubscriber(ctx); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	if !s.loaded.Load() {
		return ErrNotLoaded
	}
	var cfg refreshOptions
	for _, o := range opts {
		o(&cfg)
	}
	needsDB := false
	for _, r := range refs {
		if _, ok := s.kinds[r.Kind]; !ok {
			return fmt.Errorf("livestore: refresh of unknown kind %q", r.Kind)
		}
		if !r.Remove {
			needsDB = true
		}
	}
	if needsDB && s.db == nil {
		return ErrNoDatabase
	}
	if cfg.errWithin {
		// Fixed once, so the passes that follow contested unique keys share one limit.
		if deadline, ok := ctx.Deadline(); ok {
			cfg.errUntil = deadline
		} else {
			cfg.errUntil = time.Now().Add(cfg.errBudget)
		}
	}

	reads, holders := s.removeFirst(ctx, refs)
	reads = withoutRefs(reads, holders)
	if s.db == nil {
		holders = nil // a store loaded from records has no rows to re-read them from
	}
	if len(reads) == 0 && len(holders) == 0 {
		return nil
	}
	// The hooks' BeforeLoad runs once for the whole read, before any record lock is taken. The values
	// it adds ride on ctx to the batches, retries, lock widenings and passes below, so each attempt
	// that publishes hands them to AfterLoad, or to AfterLoadFailed when the read fails.
	var scope LoadScope
	if len(s.hooks) > 0 {
		scope = refsScope(reads, holders)
	}
	ctx = s.beforeLoad(ctx, scope)
	var missing []Ref
	for len(reads) > 0 || len(holders) > 0 {
		n := min(len(holders), holderBatch)
		lost, err := s.refreshContested(ctx, reads, holders[:n:n], cfg)
		if err != nil {
			s.afterLoadFailed(ctx, scope, err)
			return err
		}
		missing = append(missing, lost...)
		reads, holders = nil, holders[n:]
	}
	if len(missing) > 0 {
		return &MissingError{Refs: missing}
	}
	return nil
}

// refreshContested runs refreshRetrying and follows contested unique keys: each pass that conflicts
// adds the records memory holds under the contested keys and runs again, so a chain of renames is
// followed to its end. Holders only grow, so this ends: once a pass finds no new holder, the
// database itself gives a key to two records, and the conflict is returned.
func (s *Store) refreshContested(ctx context.Context, reads, holders []Ref, cfg refreshOptions) ([]Ref, error) {
	for {
		missing, conflicts, err := s.refreshRetrying(ctx, reads, holders, cfg)
		if err != nil || len(conflicts) == 0 {
			return missing, err
		}
		more := conflictHolders(conflicts, append(slices.Clone(reads), holders...))
		if len(more) == 0 {
			return nil, conflicts[0]
		}
		holders = append(holders, more...)
	}
}

// maxLockWidenings is how many attempts a refresh or a removal makes, each again with its record
// locks widened to records memory did not list when it took them, before one that takes every record
// lock instead. A refresh counts each attempt a removal that came after its read spoiled too: under
// every record lock no removal can, so it ends however many removals keep coming.
const maxLockWidenings = 2

// withoutRefs returns refs without the ones drop names, comparing kind and ID.
func withoutRefs(refs, drop []Ref) []Ref {
	if len(refs) == 0 || len(drop) == 0 {
		return refs
	}
	named := make(map[Ref]struct{}, len(drop))
	for _, r := range drop {
		named[Ref{Kind: r.Kind, ID: r.ID}] = struct{}{}
	}
	return slices.DeleteFunc(refs, func(r Ref) bool {
		_, ok := named[Ref{Kind: r.Kind, ID: r.ID}]
		return ok
	})
}

// removeFirst publishes, before anything is read, the removal of the records refs names with
// Remove, and of the Cascade children under them and theirs. It reads nothing, so the removal
// takes effect however the database is doing. It returns the refs left to read, and the SetNull
// children of the records it removed: their rows had the reference cleared, so Refresh re-reads
// them as holders.
//
// It holds the lock of every record it removes, and of no other: a SetNull child's refresh that is
// waiting on the database does not hold the removal back, and the child's re-read takes the child's
// lock after it, so it publishes last. It lists the children to lock before it takes the locks and
// walks them again under the locks, so a child published in between is outside them: the pass then
// publishes nothing and runs again with that child locked too.
func (s *Store) removeFirst(ctx context.Context, refs []Ref) (reads, setNull []Ref) {
	var removes []Ref
	for _, r := range refs {
		if r.Remove {
			removes = append(removes, Ref{Kind: r.Kind, ID: r.ID})
		} else {
			reads = append(reads, r)
		}
	}
	if len(removes) == 0 {
		return reads, nil
	}
	locked := append(slices.Clone(removes), s.childClosure(removes, true)...)
	for widenings := 0; ; widenings++ {
		cleared, outside := s.removeLocked(ctx, removes, locked, widenings >= maxLockWidenings)
		if len(outside) == 0 {
			return reads, cleared
		}
		locked = append(locked, outside...)
		locked = append(locked, s.childClosure(outside, true)...)
	}
}

// removeLocked is one pass of removeFirst under the record locks of locked, or of every record
// when all is set. When the removal reaches a record outside the locks it publishes nothing and
// returns those records, for the caller to lock and run again.
func (s *Store) removeLocked(ctx context.Context, removes, locked []Ref, all bool) (setNull, outside []Ref) {
	var unlock func()
	if all {
		unlock = s.lockAllRecords()
	} else {
		unlock = s.lockRecords(locked)
	}
	defer unlock()
	p := newPlan()
	seen := make(map[Ref]struct{}, len(removes))
	// Level by level, each kind's removed records at once, so a link that finds its records by
	// reading the collection reads it once per level rather than once per parent.
	for level := removes; len(level) > 0; {
		var next []Ref
		for _, kind := range kindsOf(level) {
			var ids []string
			for _, r := range level {
				if r.Kind != kind {
					continue
				}
				if _, ok := seen[r]; ok {
					continue
				}
				seen[r] = struct{}{}
				p.remove(r.Kind, r.ID)
				ids = append(ids, r.ID)
			}
			if len(ids) == 0 {
				continue
			}
			s.noteRemoval(nil, kind, ids)
			for _, l := range s.children[kind] {
				for _, id := range l.childrenOf(ids) {
					c := Ref{Kind: l.child.kindName(), ID: id}
					if l.onDelete == Cascade {
						next = append(next, c)
					} else {
						setNull = append(setNull, c)
					}
				}
			}
		}
		level = next
	}
	// Each is listed once, and one this pass removes is not re-read for naming another it removes.
	cleared := setNull[:0]
	for _, r := range setNull {
		if _, ok := seen[r]; !ok {
			seen[r] = struct{}{}
			cleared = append(cleared, r)
		}
	}
	if !all {
		if more := p.outside(lockedStripes(locked)); len(more) > 0 {
			return nil, more
		}
	}
	// A plan of removals only can leave no unique key with two records, so nothing is refused.
	s.publish(ctx, p)
	s.afterRemove(ctx, p)
	return cleared, nil
}

// refreshRetrying runs refresh and, with RetryErrors or RetryErrorsWithin, runs it again after an
// error, the wait apart and outside the record locks, until it succeeds or retrying stops. An
// error once ctx has ended is returned at once: its caller has stopped waiting.
func (s *Store) refreshRetrying(ctx context.Context, refs, holders []Ref, cfg refreshOptions) ([]Ref, []*UniqueConflictError, error) {
	for attempt := 0; ; attempt++ {
		missing, conflicts, err := s.refresh(ctx, refs, holders, cfg)
		if err == nil || !cfg.retryError(attempt) || ctx.Err() != nil {
			return missing, conflicts, err
		}
		if retryWait(ctx, cfg.errWait) != nil || !cfg.withinLimit() {
			return nil, nil, err
		}
	}
}

// retryWait is the wait between a failed read and its retry. Tests replace it to wake late, as a
// busy scheduler can.
var retryWait = sleep

// refresh is one attempt of Refresh: it reads refs and holders under their record locks,
// follows children and publishes, unless the result would break a unique index, in which case
// it publishes nothing and returns the conflicts. holders are records memory holds under a
// contested unique key, or SetNull children of records a Remove ref dropped; their rows are read
// once, and a holder whose row is gone is removed whatever the options say, since it was in
// memory and so was readable before.
//
// The locks cover the children memory lists under the records read, so a child's own refresh
// cannot publish between this refresh's read of the child and its publish, and the parents those
// records name in memory, so a parent's removal cannot publish between a record's read and its
// publish. A child the database lists that memory did not is outside those locks, and so is a
// parent that a record read names and memory did not, such as a new record's parent: the attempt
// publishes nothing and runs again with those records locked too. A record read before its
// parent's removal is then read again after it, without its row or with the reference cleared.
//
// A References link locks no parent, so the removal of a record that a record read names only
// through one can publish between that read and this publish. The removal notes what it removes
// before it looks for the records naming it (noteRemoval), and an attempt that read a record naming
// one noted since it began publishes nothing and reads again: the row was deleted before its removal
// began, so the second read finds the reference gone. After maxLockWidenings attempts that published
// nothing, of either cause, the next takes every record lock, which no removal runs beside.
func (s *Store) refresh(ctx context.Context, refs, holders []Ref, cfg refreshOptions) ([]Ref, []*UniqueConflictError, error) {
	locked := s.lockSet(append(slices.Clone(refs), holders...))
	for passes := 0; ; passes++ {
		missing, conflicts, more, err := s.refreshLocked(ctx, refs, holders, locked, passes >= maxLockWidenings, cfg)
		if errors.Is(err, errReadBeforeRemoval) {
			continue
		}
		if err != nil || len(more) == 0 {
			return missing, conflicts, err
		}
		locked = append(locked, more...)
	}
}

// errReadBeforeRemoval is what a refresh pass returns when a record it read names one removed, or
// created again, since the pass began: the pass published nothing, and refresh runs it again.
var errReadBeforeRemoval = errors.New("livestore: a record read names one removed since")

// readPass is one refresh pass under way: the records noted as removed or created again since it
// began.
type readPass struct {
	removed []Ref
}

// beginPass registers a refresh pass before its first read. The returned function ends it.
func (s *Store) beginPass() (*readPass, func()) {
	pass := &readPass{}
	s.mu.Lock()
	s.passes = append(s.passes, pass)
	s.mu.Unlock()
	return pass, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.passes = slices.DeleteFunc(s.passes, func(p *readPass) bool { return p == pass })
	}
}

// noteRemoval tells every refresh pass under way that the records ids of kind are being removed, or
// replaced by a record created again under their ID. Its caller does so before it looks for the
// records naming them: a record another pass published by then is found by that look, and a pass
// that publishes later sees the note and reads again. own is the pass that found them gone or
// replaced, nil for a removal that reads nothing; it is not told, since it reads the records naming
// them again itself, once (expandChildren), where a row that still names one would have it repeat
// forever. Only a kind some References link names is noted.
func (s *Store) noteRemoval(own *readPass, kind Kind, ids []string) {
	if len(ids) == 0 || !slices.ContainsFunc(s.children[kind], func(l childHandle) bool { return l.removalOnly }) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pass := range s.passes {
		if pass == own {
			continue
		}
		for _, id := range ids {
			pass.removed = append(pass.removed, Ref{Kind: kind, ID: id})
		}
	}
}

// readBeforeRemoval reports whether p publishes a record naming, through a References link, one its
// pass was told is removed. The caller holds s.mu.
func (s *Store) readBeforeRemoval(p *plan) bool {
	for _, kind := range kindsOf(p.pass.removed) {
		var ids []string
		for _, r := range p.pass.removed {
			if r.Kind == kind {
				ids = append(ids, r.ID)
			}
		}
		for _, l := range s.children[kind] {
			if l.removalOnly && len(l.names(p.upserts[l.child.kindName()], ids)) > 0 {
				return true
			}
		}
	}
	return false
}

// lockSet lists the records a refresh of refs locks: refs, the children memory holds under them and
// theirs, and the parents all of those name in memory.
func (s *Store) lockSet(refs []Ref) []Ref {
	out := append(slices.Clone(refs), s.childClosure(refs, false)...)
	return append(out, s.heldParents(out)...)
}

// heldParents lists, once each, the parents the held records among refs name through their kinds'
// ChildOf links.
func (s *Store) heldParents(refs []Ref) []Ref {
	var out []Ref
	seen := make(map[Ref]struct{})
	for _, r := range refs {
		links := s.parents[r.Kind]
		if len(links) == 0 {
			continue
		}
		rec, ok := s.kinds[r.Kind].heldRecord(r.ID)
		if !ok {
			continue
		}
		for _, l := range links {
			id := l.parentOf(rec)
			if id == "" {
				continue
			}
			parent := Ref{Kind: l.parent, ID: id}
			if _, ok := seen[parent]; !ok {
				seen[parent] = struct{}{}
				out = append(out, parent)
			}
		}
	}
	return out
}

// widen lists what a pass holding the locks of locked must lock too before it may publish p: each
// record p touches outside those locks, with what lockSet adds for it, and each parent outside them
// that a record p publishes names. It is empty when locked covers p.
func (s *Store) widen(p *plan, locked []Ref) []Ref {
	held := lockedStripes(locked)
	var out []Ref
	if outside := p.outside(held); len(outside) > 0 {
		out = s.lockSet(outside)
	}
	for kind, ups := range p.upserts {
		for _, l := range s.parents[kind] {
			for _, v := range ups {
				id := l.parentOf(v)
				if id == "" {
					continue
				}
				if i := recordStripe(l.parent, id); !held[i] {
					held[i] = true
					out = append(out, Ref{Kind: l.parent, ID: id})
				}
			}
		}
	}
	return out
}

// childClosure lists the children memory holds under refs, and theirs, that a refresh of refs
// publishes, or with removing set, that their removal does. A refresh follows ChildOf links and
// reaches no record through a References link; a removal follows the Cascade links of both, since a
// SetNull child is re-read after it. It goes level by level, each kind's records at once, so a link
// that finds its records by reading the collection reads it once per level.
func (s *Store) childClosure(refs []Ref, removing bool) []Ref {
	var out []Ref
	seen := make(map[Ref]struct{}, len(refs))
	for level := refs; len(level) > 0; {
		var next []Ref
		for _, kind := range kindsOf(level) {
			var ids []string
			for _, r := range level {
				if r.Kind == kind {
					ids = append(ids, r.ID)
				}
			}
			for _, l := range s.children[kind] {
				if removing && l.onDelete != Cascade || !removing && l.removalOnly {
					continue
				}
				for _, id := range l.childrenOf(ids) {
					c := Ref{Kind: l.child.kindName(), ID: id}
					if _, ok := seen[c]; ok {
						continue
					}
					seen[c] = struct{}{}
					out = append(out, c)
					next = append(next, c)
				}
			}
		}
		level = next
	}
	return out
}

// kindsOf returns the kinds refs name, once each, in sorted order.
func kindsOf(refs []Ref) []Kind {
	var kinds []Kind
	for _, r := range refs {
		if !slices.Contains(kinds, r.Kind) {
			kinds = append(kinds, r.Kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// refreshLocked is one pass of refresh under the record locks of locked, or of every record when
// all is set. When the plan touches a record outside the locks, or publishes one naming a parent
// outside them, it publishes nothing and returns what to lock too (widen), for the caller to lock
// and run again. A pass that publishes calls each hook's AfterLoad, while the locks are still held,
// with ctx, which carries the values the hooks' BeforeLoad added in Refresh.
func (s *Store) refreshLocked(ctx context.Context, refs, holders, locked []Ref, all bool, cfg refreshOptions) ([]Ref, []*UniqueConflictError, []Ref, error) {
	var unlock func()
	if all {
		unlock = s.lockAllRecords()
	} else {
		unlock = s.lockRecords(locked)
	}
	defer unlock()
	pass, end := s.beginPass()
	defer end()

	p := newPlan()
	p.pass = pass
	reads := make(map[Kind][]string)
	for _, r := range refs {
		if r.Remove {
			p.remove(r.Kind, r.ID)
			continue
		}
		reads[r.Kind] = append(reads[r.Kind], r.ID)
	}
	var missing []Ref
	for _, kind := range sortedKinds(reads) {
		h := s.kinds[kind]
		ids := dedupe(reads[kind])
		found, err := h.loadByID(ctx, s.db, ids)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("livestore: refresh %s: %w", kind, err)
		}
		lost := absent(ids, found)
		// Only a row memory holds no record for is waited for: one it holds was read before, so a
		// read that misses it now finds it deleted. Under KeepMissing a missing row is not a delete,
		// so every one is waited for.
		waiting := lost
		if !cfg.keepMissing {
			waiting = unheld(h, lost)
		}
		for attempt := 0; attempt < cfg.retries && len(waiting) > 0; attempt++ {
			if err := sleep(ctx, cfg.wait); err != nil {
				return nil, nil, nil, err
			}
			more, err := h.loadByID(ctx, s.db, waiting)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("livestore: refresh %s: %w", kind, err)
			}
			for id, v := range more {
				found[id] = v
			}
			waiting = absent(waiting, more)
		}
		lost = absent(lost, found)
		for id, v := range found {
			p.upsert(kind, id, v)
		}
		for _, id := range lost {
			if cfg.keepMissing {
				missing = append(missing, Ref{Kind: kind, ID: id})
				continue
			}
			p.remove(kind, id)
		}
	}
	held := make(map[Kind][]string)
	for _, r := range holders {
		held[r.Kind] = append(held[r.Kind], r.ID)
	}
	for _, kind := range sortedKinds(held) {
		ids := dedupe(held[kind])
		found, err := s.kinds[kind].loadByID(ctx, s.db, ids)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("livestore: refresh %s: %w", kind, err)
		}
		for _, id := range ids {
			if v, ok := found[id]; ok {
				p.upsert(kind, id, v)
			} else {
				p.remove(kind, id)
			}
		}
	}
	if err := s.expandChildren(ctx, p); err != nil {
		return nil, nil, nil, err
	}
	if !all {
		if more := s.widen(p, locked); len(more) > 0 {
			return nil, nil, more, nil
		}
	}
	conflicts, stale := s.publishRead(ctx, p)
	if stale {
		return nil, nil, nil, errReadBeforeRemoval
	}
	if len(conflicts) > 0 {
		return nil, conflicts, nil, nil
	}
	s.afterLoad(ctx, p)
	return missing, nil, nil, nil
}

// conflictHolders returns the records named in conflicts that refs did not name: the ones memory
// holds under a contested key, which a retry re-reads.
func conflictHolders(conflicts []*UniqueConflictError, refs []Ref) []Ref {
	named := make(map[Ref]struct{}, len(refs))
	for _, r := range refs {
		named[Ref{Kind: r.Kind, ID: r.ID}] = struct{}{}
	}
	var out []Ref
	for _, c := range conflicts {
		for _, id := range c.IDs {
			r := Ref{Kind: c.Kind, ID: id}
			if _, ok := named[r]; !ok {
				named[r] = struct{}{}
				out = append(out, r)
			}
		}
	}
	return out
}

// RefreshKind re-reads every row of kind and publishes the difference: new and changed rows replace
// their records, and records whose rows are gone are removed. It lists and publishes under every
// record lock, so its listing is never older than a record memory holds and a record it leaves out
// is removed without a re-read; every other refresh waits meanwhile. It is meant for small kinds
// whose change messages name no row. Children are followed as a Refresh follows them: a removed
// record's Cascade children go with it and its SetNull children are re-read, and the children of
// the records it read are read with them. If the rows would put two records under one key of a
// unique index, nothing is published and it returns a UniqueConflictError. With hooks (Hook), each
// hook's BeforeLoad runs before the listing, before any record lock is taken, and its AfterLoad
// once the listing is published, or its AfterLoadFailed when the listing fails or is refused.
func (s *Store) RefreshKind(ctx context.Context, kind Kind) error {
	if err := inSubscriber(ctx); err != nil {
		return err
	}
	if !s.loaded.Load() {
		return ErrNotLoaded
	}
	if s.db == nil {
		return ErrNoDatabase
	}
	h, ok := s.kinds[kind]
	if !ok {
		return fmt.Errorf("livestore: refresh of unknown kind %q", kind)
	}
	scope := LoadScope{Kind: kind}
	ctx = s.beforeLoad(ctx, scope)
	unlock := s.lockAllRecords()
	defer unlock()

	p := newPlan()
	seen := make(map[string]struct{})
	after := ""
	for {
		recs, next, err := h.loadPage(ctx, s.db, after, pageSize)
		if err != nil {
			err = fmt.Errorf("livestore: refresh %s: %w", kind, err)
			s.afterLoadFailed(ctx, scope, err)
			return err
		}
		for _, v := range recs {
			id := h.idOf(v)
			seen[id] = struct{}{}
			p.upsert(kind, id, v)
		}
		if next == "" || len(recs) == 0 {
			break
		}
		after = next
	}
	for _, id := range h.ids() {
		if _, ok := seen[id]; !ok {
			p.remove(kind, id)
		}
	}
	if err := s.expandChildren(ctx, p); err != nil {
		err = fmt.Errorf("livestore: refresh %s: %w", kind, err)
		s.afterLoadFailed(ctx, scope, err)
		return err
	}
	if conflicts := s.publish(ctx, p); len(conflicts) > 0 {
		s.afterLoadFailed(ctx, scope, conflicts[0])
		return conflicts[0]
	}
	s.afterLoad(ctx, p)
	return nil
}

// beforeLoad calls each hook's BeforeLoad, in order, for a load about to read scope from the
// database, and returns the context the load reads and publishes with: ctx plus the values the
// hooks added, and ctx itself under loadCallerKey, so a batch the load reads again through a link
// starts from it (reread). Each hook gets the context the hook before it returned, marked as a
// hook's; a nil return keeps it. With no hooks it returns ctx unchanged and allocates nothing.
func (s *Store) beforeLoad(ctx context.Context, scope LoadScope) context.Context {
	if len(s.hooks) == 0 {
		return ctx
	}
	hctx := withSubscriber(ctx)
	for _, h := range s.hooks {
		if next := h.BeforeLoad(hctx, s.db, scope); next != nil {
			hctx = next
		}
	}
	// The hooks' context carries the mark that refuses store-changing calls from a hook. The rest of
	// the load, its loaders and its publish, is not a hook, so a nil mark on top shadows it:
	// inSubscriber finds nil there, while every value the hooks added stays reachable below it.
	return context.WithValue(context.WithValue(hctx, subscriberKey{}, nil), loadCallerKey{}, ctx)
}

// loadCallerKey is the context key under which beforeLoad keeps the context a load's caller gave.
type loadCallerKey struct{}

// reread reads ids of h's kind again for p through a link, for the load that reads with ctx and
// holds its record locks, as a load of its own: each hook's BeforeLoad runs with the batch as its
// scope before the query, from the context the load's caller gave, and its AfterLoad once p is
// published (afterLoad), or AfterLoadFailed when the read fails. what names the records for the
// error.
func (s *Store) reread(ctx context.Context, p *plan, h kindHandle, ids []string, what string) (map[string]any, error) {
	if len(s.hooks) == 0 {
		found, err := h.loadByID(ctx, s.db, ids)
		if err != nil {
			return nil, fmt.Errorf("livestore: %s: %w", what, err)
		}
		return found, nil
	}
	caller, ok := ctx.Value(loadCallerKey{}).(context.Context)
	if !ok {
		caller = ctx
	}
	scope := idsScope(h.kindName(), ids)
	rctx := s.beforeLoad(caller, scope)
	found, err := h.loadByID(rctx, s.db, ids)
	if err != nil {
		err = fmt.Errorf("livestore: %s: %w", what, err)
		s.afterLoadFailed(rctx, scope, err)
		return nil, err
	}
	p.rereads = append(p.rereads, rereadLoad{ctx: rctx, scope: scope})
	return found, nil
}

// afterLoad calls each hook's AfterLoad, in order, with ctx, which carries the values the load's
// BeforeLoad calls added, marked again as a hook's, and every record p read, published or found
// unchanged, once p is in memory; then, for each batch p read again through a link (reread), with
// the context that batch's BeforeLoad calls returned and the batch's records as p publishes them.
// Each list is built once and shared by every hook. With no hooks, or a plan with no record, it
// calls nothing: the load read nothing it could report. The caller holds the record locks of p.
func (s *Store) afterLoad(ctx context.Context, p *plan) {
	if len(s.hooks) == 0 {
		return
	}
	loaded := p.refs()
	if len(loaded) == 0 {
		return
	}
	hctx := withSubscriber(ctx)
	for _, h := range s.hooks {
		h.AfterLoad(hctx, loaded)
	}
	for _, r := range p.rereads {
		batch := p.refsIn(r.scope)
		if len(batch) == 0 {
			continue
		}
		rctx := withSubscriber(r.ctx)
		for _, h := range s.hooks {
			h.AfterLoad(rctx, batch)
		}
	}
}

// afterLoadFailed calls each hook's AfterLoadFailed, in order, with ctx, which carries the values
// the load's BeforeLoad calls added, marked again as a hook's, for a load of scope that ended with
// err.
func (s *Store) afterLoadFailed(ctx context.Context, scope LoadScope, err error) {
	if len(s.hooks) == 0 {
		return
	}
	hctx := withSubscriber(ctx)
	for _, h := range s.hooks {
		h.AfterLoadFailed(hctx, scope, err)
	}
}

// afterRemove calls each hook's AfterRemove, in order, with every record p, a plan of removals made
// without a read, dropped from memory. The list is built once and shared by every hook. The caller
// holds the record locks of p.
func (s *Store) afterRemove(ctx context.Context, p *plan) {
	if len(s.hooks) == 0 {
		return
	}
	removed := p.refs()
	if len(removed) == 0 {
		return
	}
	hctx := withSubscriber(ctx)
	for _, h := range s.hooks {
		h.AfterRemove(hctx, removed)
	}
}

// expandChildren adds to p the children of every parent p touches, following ChildOf links
// level by level until no new parent appears, and References links for the parents p removes or
// reads back under another row ID (the records those links find are read again). A record p read
// that names a parent p found gone or created again is read once more, since p may have read it
// before the parent's delete. A held child a refreshed parent no longer lists is read by ID and
// kept, with its state, when its row still names a parent through the link (it moved to another
// parent) or the link is SetNull, whose children outlive their parent. Otherwise it is removed: its
// row is gone, or a Cascade child was left with no parent. A child a parent's read returns on a
// Cascade link whose record names no parent through any link (its row changed between the read of
// its ID and the read of its record) is not published, and is removed when held: nothing would ever
// drop it, since no parent lists it. Each batch it reads again by ID (the records a References link
// finds, the records named by a parent found gone or created again, a held child a parent no longer
// lists, the SetNull children of a parent found gone) is a load of its own for the hooks (reread).
func (s *Store) expandChildren(ctx context.Context, p *plan) error {
	done := make(map[Kind]map[string]struct{})
	seenOf := func(kind Kind) map[string]struct{} {
		seen := done[kind]
		if seen == nil {
			seen = make(map[string]struct{})
			done[kind] = seen
		}
		return seen
	}
	queue := p.kinds()
	for len(queue) > 0 {
		kind := queue[0]
		queue = queue[1:]
		links := s.children[kind]
		if len(links) == 0 {
			continue
		}
		seen := seenOf(kind)
		var present, removed []string
		for id := range p.upserts[kind] {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				present = append(present, id)
			}
		}
		for id := range p.removes[kind] {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				removed = append(removed, id)
			}
		}
		slices.Sort(present)
		slices.Sort(removed)
		// A record read under the ID of a held record with another row ID was created again. A
		// record naming it by ID alone cannot tell the old row from the new one, and may already
		// name the new one, so the records its References links find are read again, as their
		// rows hold them now. One memory does not hold may be that as well: memory never read the
		// old row, or dropped it and failed to read the records naming it. Its ChildOf children are
		// re-read below with the new record.
		h := s.kinds[kind]
		var recreated []string
		for _, id := range present {
			now := h.rowIDOf(p.upserts[kind][id])
			if now == "" {
				continue
			}
			held, ok := h.heldRecord(id)
			if !ok {
				recreated = append(recreated, id)
				continue
			}
			if was := h.rowIDOf(held); was != "" && was != now {
				recreated = append(recreated, id)
			}
		}
		replaced := append(slices.Clone(removed), recreated...)
		s.noteRemoval(p.pass, kind, replaced)
		for _, l := range links {
			childKind := l.child.kindName()
			touched := false
			again := s.readAgain(p, l, replaced, recreated)
			if len(again) > 0 {
				found, err := s.reread(ctx, p, l.child, again, "records naming "+string(kind))
				if err != nil {
					return err
				}
				for _, id := range again {
					if v, ok := found[id]; ok {
						p.upsert(childKind, id, v)
					} else {
						// Its row is gone since the first read, so it is not published. Its children
						// may have been followed as a read record's; now they follow its removal.
						delete(seenOf(childKind), id)
						p.drop(childKind, id)
					}
				}
				touched = true
			}
			if len(present) > 0 && s.db != nil && !l.removalOnly {
				found, err := l.byParent(ctx, s.db, present)
				if err != nil {
					return fmt.Errorf("livestore: children of %s: %w", kind, err)
				}
				for id, v := range found {
					if l.onDelete == Cascade && !l.namesAParent(v) {
						if _, held := l.child.heldID(id); held {
							p.remove(childKind, id)
							touched = true
						}
						continue
					}
					p.upsert(childKind, id, v)
					touched = true
				}
				// A held child the query no longer returns may have moved to another parent
				// rather than been deleted, so it is read by ID: a row that names a parent through
				// the link is kept under it, and a SetNull child is kept with the reference cleared.
				// A row that is gone removes its record. A Cascade child whose row names no parent
				// through the link is removed unless this pass read it as another link's child.
				// These children are under the parent's record locks already.
				var left []string
				for _, cid := range l.childrenOf(present) {
					if _, ok := found[cid]; !ok {
						left = append(left, cid)
					}
				}
				if len(left) > 0 {
					still, err := s.reread(ctx, p, l.child, left, "children of "+string(kind))
					if err != nil {
						return err
					}
					for _, id := range left {
						v, ok := still[id]
						switch {
						case !ok:
							delete(seenOf(childKind), id)
							p.drop(childKind, id)
						case l.onDelete == SetNull || l.parentOf(v) != "":
							p.upsert(childKind, id, v)
						default:
							p.remove(childKind, id)
						}
						touched = true
					}
				}
			}
			if len(removed) > 0 {
				ids := l.childrenOf(removed)
				switch l.onDelete {
				case Cascade:
					for _, id := range ids {
						p.remove(childKind, id)
						touched = true
					}
				case SetNull:
					// A record read again above is as its row holds it now.
					ids = slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(again, id) })
					if s.db != nil && len(ids) > 0 {
						found, err := s.reread(ctx, p, l.child, ids, "children of "+string(kind))
						if err != nil {
							return err
						}
						for _, id := range ids {
							if v, ok := found[id]; ok {
								p.upsert(childKind, id, v)
							} else {
								delete(seenOf(childKind), id)
								p.drop(childKind, id)
							}
							touched = true
						}
					}
				}
			}
			if touched {
				queue = append(queue, childKind)
			}
		}
	}
	return nil
}

// readAgain lists, in ID order, the records of l's kind that p must read again once it found the
// parents replaced gone or created again, recreated being the latter: each record p read that names
// one of replaced through l, whose read may be older than the parent's delete, and, through a
// References link, each record memory holds under one of recreated that p neither read nor removes.
// Without a database p read nothing, and there is nothing to read.
func (s *Store) readAgain(p *plan, l childHandle, replaced, recreated []string) []string {
	if len(replaced) == 0 || s.db == nil {
		return nil
	}
	kind := l.child.kindName()
	out := l.names(p.upserts[kind], replaced)
	if l.removalOnly && len(recreated) > 0 {
		for _, id := range l.childrenOf(recreated) {
			if _, ok := p.removes[kind][id]; ok {
				continue
			}
			if _, ok := p.upserts[kind][id]; ok {
				continue
			}
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// publish applies p under the store lock, kind by kind: the upserts in dependency order, calling
// each kind's subscribers once its records are in, then the removals in reverse order, calling
// each kind's subscribers once its records are gone. A reader therefore finds a referenced record,
// and what its subscribers derive from it, before any record that references it, and a removed
// record stays until nothing published references it. If p would leave two records under one key
// of a unique index, it applies nothing and returns the conflicts.
func (s *Store) publish(ctx context.Context, p *plan) []*UniqueConflictError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publishLocked(ctx, p)
}

// publishRead is publish for what a refresh pass read. When p holds a record naming one removed
// since the pass began it applies nothing and reports stale.
func (s *Store) publishRead(ctx context.Context, p *plan) (conflicts []*UniqueConflictError, stale bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readBeforeRemoval(p) {
		return nil, true
	}
	return s.publishLocked(ctx, p), false
}

// publishLocked is publish under s.mu, which the caller holds.
func (s *Store) publishLocked(ctx context.Context, p *plan) []*UniqueConflictError {
	var conflicts []*UniqueConflictError
	for _, kind := range s.order {
		if ups := p.upserts[kind]; len(ups) > 0 {
			conflicts = append(conflicts, s.kinds[kind].uniqueConflicts(ups, p.removes[kind])...)
		}
	}
	if len(conflicts) > 0 {
		return conflicts
	}
	sub := withSubscriber(ctx)
	for _, kind := range s.order {
		if c := s.applyUpserts(p, kind); len(c) > 0 {
			s.kinds[kind].notify(sub, c)
		}
	}
	for i := len(s.order) - 1; i >= 0; i-- {
		if c := s.applyRemovals(p, s.order[i]); len(c) > 0 {
			s.kinds[s.order[i]].notify(sub, c)
		}
	}
	return nil
}

// applyUpserts writes kind's upserts in p into its collection, in ID order, and returns what
// changed. Every record's new index keys are added before any old key is dropped (putAll). The
// caller holds s.mu.
func (s *Store) applyUpserts(p *plan, kind Kind) []anyChange {
	ups := p.upserts[kind]
	if len(ups) == 0 {
		return nil
	}
	s.tablesMu.RLock()
	defer s.tablesMu.RUnlock()
	h := s.kinds[kind]
	ids := make([]string, 0, len(ups))
	for id := range ups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return h.putAll(ids, ups)
}

// applyRemovals drops kind's removals in p from its collection, in ID order, clearing each
// removed record's state, and returns what changed. The caller holds s.mu.
func (s *Store) applyRemovals(p *plan, kind Kind) []anyChange {
	rems := p.removes[kind]
	if len(rems) == 0 {
		return nil
	}
	s.tablesMu.RLock()
	defer s.tablesMu.RUnlock()
	h := s.kinds[kind]
	ids := make([]string, 0, len(rems))
	for id := range rems {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var changes []anyChange
	for _, id := range ids {
		old := h.remove(id)
		if old == nil {
			continue
		}
		for _, t := range s.states[kind] {
			t.deleteKey(id)
		}
		changes = append(changes, anyChange{id: id, old: old})
	}
	return changes
}

// lockRecords takes the record locks for refs, in stripe order so two callers never deadlock,
// and returns the function that releases them.
func (s *Store) lockRecords(refs []Ref) func() {
	stripes := make([]int, 0, len(refs))
	for _, r := range refs {
		stripes = append(stripes, recordStripe(r.Kind, r.ID))
	}
	slices.Sort(stripes)
	stripes = slices.Compact(stripes)
	for _, i := range stripes {
		s.recordLocks[i].Lock()
	}
	return func() {
		for j := len(stripes) - 1; j >= 0; j-- {
			s.recordLocks[stripes[j]].Unlock()
		}
	}
}

// lockAllRecords takes every record lock, for a refresh of a whole kind.
func (s *Store) lockAllRecords() func() {
	for i := range s.recordLocks {
		s.recordLocks[i].Lock()
	}
	return func() {
		for i := len(s.recordLocks) - 1; i >= 0; i-- {
			s.recordLocks[i].Unlock()
		}
	}
}

// recordStripe picks the lock stripe for one record.
func recordStripe(kind Kind, id string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(id))
	return int(h.Sum32() % recordLockStripes)
}

// DropTable removes a table or state table and its entries, so a plugin that is removed or
// reloaded can register the same name again. Dropping a name that is not registered does
// nothing. A subscriber that calls it with the context it was given gets ErrInSubscriber, and a
// name starting with internal: is refused: the store owns those tables.
func (s *Store) DropTable(ctx context.Context, name string) error {
	if err := inSubscriber(ctx); err != nil {
		return err
	}
	if err := publicTableName(name); err != nil {
		return err
	}
	s.dropTable(name)
	return nil
}

// publicTableName refuses a name a component may not use: one in the store's internal: range.
func publicTableName(name string) error {
	if strings.HasPrefix(name, internalPrefix) {
		return fmt.Errorf("livestore: table name %q: the %s prefix is reserved for the store's own tables", name, internalPrefix)
	}
	return nil
}

// dropTable removes the table registered under name, if any, with its entries and its place in
// the state lists. It is DropTable without the checks, for the store's own tables too.
func (s *Store) dropTable(name string) {
	s.tablesMu.Lock()
	defer s.tablesMu.Unlock()
	t, ok := s.tables[name]
	if !ok {
		return
	}
	delete(s.tables, name)
	for kind, list := range s.states {
		s.states[kind] = slices.DeleteFunc(list, func(x tableHandle) bool { return x == t })
	}
	t.clear()
}

// addTable registers a table under its name, as state of kind of when of is set, and starts
// the background sweep. It fails when the name is empty or taken, or the kind is unknown. The
// kind registry is read without mu once the store is loaded, since it no longer changes then.
func (s *Store) addTable(name string, t tableHandle, of Kind) error {
	if name == "" {
		return errors.New("livestore: empty table name")
	}
	if of != "" && !s.kindKnown(of) {
		return fmt.Errorf("livestore: table %q is keyed by unknown kind %q", name, of)
	}
	s.tablesMu.Lock()
	defer s.tablesMu.Unlock()
	if _, ok := s.tables[name]; ok {
		return fmt.Errorf("livestore: table %q registered twice", name)
	}
	if of != "" {
		s.states[of] = append(s.states[of], t)
	}
	s.tables[name] = t
	s.sweepOnce.Do(func() { go s.sweepLoop() })
	return nil
}

// kindKnown reports whether a collection of kind is registered. Before the store loads it takes
// mu, since registration may still be running; after, the registry is fixed and needs no lock.
func (s *Store) kindKnown(kind Kind) bool {
	if !s.frozen.Load() {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	_, ok := s.kinds[kind]
	return ok
}

// sweepLoop runs sweep every sweepInterval until Close.
func (s *Store) sweepLoop() {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.sweep()
		}
	}
}

// sweep removes expired table entries and interned values no record has used for the grace
// period. It runs in the background so no publish pays for a scan. Interned values are shared and
// counted as records publish, so a value no record uses was used before and has been released.
func (s *Store) sweep() {
	s.tablesMu.RLock()
	tables := make([]tableHandle, 0, len(s.tables))
	for _, t := range s.tables {
		tables = append(tables, t)
	}
	s.tablesMu.RUnlock()
	at := now()
	for _, t := range tables {
		t.sweep(at.UnixNano())
	}
	s.mu.Lock()
	interned := make([]internedHandle, 0, len(s.interned))
	for _, in := range s.interned {
		interned = append(interned, in)
	}
	s.mu.Unlock()
	cutoff := at.Add(-internedGrace).UnixNano()
	for _, in := range interned {
		in.sweep(cutoff)
	}
}

// plan is the set of records one refresh will write: upserts and removals per kind. An upsert
// wins over a removal of the same record. pass is the refresh pass that read it, nil for a removal
// and for a RefreshKind, which holds every record lock.
type plan struct {
	upserts map[Kind]map[string]any
	removes map[Kind]map[string]struct{}
	pass    *readPass
	// rereads are the batches the plan read again through links, each a load of its own that the
	// hooks hear of once the plan is published (afterLoad).
	rereads []rereadLoad
}

// rereadLoad is one batch a plan read again through a link: the scope its BeforeLoad calls were
// given and the context they returned.
type rereadLoad struct {
	ctx   context.Context
	scope LoadScope
}

// newPlan returns an empty plan.
func newPlan() *plan {
	return &plan{upserts: make(map[Kind]map[string]any), removes: make(map[Kind]map[string]struct{})}
}

// upsert schedules v as the record for id, cancelling a scheduled removal.
func (p *plan) upsert(kind Kind, id string, v any) {
	m := p.upserts[kind]
	if m == nil {
		m = make(map[string]any)
		p.upserts[kind] = m
	}
	m[id] = v
	delete(p.removes[kind], id)
}

// remove schedules the record for id to be dropped, unless it is already being upserted.
func (p *plan) remove(kind Kind, id string) {
	if _, ok := p.upserts[kind][id]; ok {
		return
	}
	m := p.removes[kind]
	if m == nil {
		m = make(map[string]struct{})
		p.removes[kind] = m
	}
	m[id] = struct{}{}
}

// drop schedules the record for id to be dropped, in place of the one p would publish for it.
func (p *plan) drop(kind Kind, id string) {
	delete(p.upserts[kind], id)
	p.remove(kind, id)
}

// unheld lists the IDs of ids that h holds no record for, in order.
func unheld(h kindHandle, ids []string) []string {
	var out []string
	for _, id := range ids {
		if _, ok := h.heldRecord(id); !ok {
			out = append(out, id)
		}
	}
	return out
}

// lockedStripes marks the lock stripes of refs.
func lockedStripes(refs []Ref) *[recordLockStripes]bool {
	var held [recordLockStripes]bool
	for _, r := range refs {
		held[recordStripe(r.Kind, r.ID)] = true
	}
	return &held
}

// outside lists the records p touches whose lock stripe held does not mark.
func (p *plan) outside(held *[recordLockStripes]bool) []Ref {
	var out []Ref
	for kind, ups := range p.upserts {
		for id := range ups {
			if !held[recordStripe(kind, id)] {
				out = append(out, Ref{Kind: kind, ID: id})
			}
		}
	}
	for kind, rems := range p.removes {
		for id := range rems {
			if !held[recordStripe(kind, id)] {
				out = append(out, Ref{Kind: kind, ID: id})
			}
		}
	}
	return out
}

// kinds lists every kind the plan touches, in name order.
func (p *plan) kinds() []Kind {
	set := make(map[Kind]struct{})
	for k := range p.upserts {
		set[k] = struct{}{}
	}
	for k := range p.removes {
		set[k] = struct{}{}
	}
	out := make([]Kind, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// refs lists every record the plan touches, ordered by kind and then ID: an upsert as a plain ref,
// whether or not it changes the record memory holds, and a removal as a Remove ref, whether or not
// memory held the record.
func (p *plan) refs() []Ref {
	n := 0
	for _, ups := range p.upserts {
		n += len(ups)
	}
	for _, rems := range p.removes {
		n += len(rems)
	}
	out := make([]Ref, 0, n)
	for kind, ups := range p.upserts {
		for id := range ups {
			out = append(out, Ref{Kind: kind, ID: id})
		}
	}
	for kind, rems := range p.removes {
		for id := range rems {
			out = append(out, Ref{Kind: kind, ID: id, Remove: true})
		}
	}
	slices.SortFunc(out, func(a, b Ref) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// refsIn lists the records of scope as p publishes them, in scope's order: an upsert as a plain ref
// and a removal as a Remove ref.
func (p *plan) refsIn(scope LoadScope) []Ref {
	out := make([]Ref, 0, len(scope.Refs))
	for _, r := range scope.Refs {
		if _, ok := p.upserts[r.Kind][r.ID]; ok {
			out = append(out, Ref{Kind: r.Kind, ID: r.ID})
		} else if _, ok := p.removes[r.Kind][r.ID]; ok {
			out = append(out, Ref{Kind: r.Kind, ID: r.ID, Remove: true})
		}
	}
	return out
}

// anyChange is one record's change before it is typed for a collection's subscribers.
type anyChange struct {
	id       string
	old, new any
}

// kindHandle is what the store needs from a collection without knowing its record type.
type kindHandle interface {
	kindName() Kind
	dependencies() []Kind
	loadPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]any, string, error)
	readPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]any, string, error)
	sharePage(recs []any)
	loadByID(ctx context.Context, db *gorm.DB, ids []string) (map[string]any, error)
	idOf(v any) string
	declaresRowID() bool
	rowIDOf(v any) string
	heldRecord(id string) (any, bool)
	heldID(id string) (string, bool)
	putAll(ids []string, ups map[string]any) []anyChange
	remove(id string) (old any)
	uniqueConflicts(ups map[string]any, removes map[string]struct{}) []*UniqueConflictError
	ids() []string
	hasSubscribers() bool
	notify(ctx context.Context, changes []anyChange)
	stats(z *sizer, sample int) StructureStats
}

// childHandle is one ChildOf or References link. The store keeps it under its parent kind, to
// follow a parent's children, and a ChildOf link under its child kind too, to find the parents a
// child record names. A References link follows only its parents' removal: it has no byParent,
// parentOf or namesAParent.
type childHandle struct {
	parent       Kind
	child        kindHandle
	onDelete     OnDelete
	removalOnly  bool // a References link: a parent's refresh reads nothing for it and a record's refresh locks no parent through it
	byParent     func(ctx context.Context, db *gorm.DB, parentIDs []string) (map[string]any, error)
	childrenOf   func(parentIDs []string) []string                      // the records memory holds under any of parentIDs, once each
	names        func(recs map[string]any, parentIDs []string) []string // which of recs, records of the child kind by ID, name any of parentIDs through this link
	parentOf     func(rec any) string                                   // the parent a child record names through this link, "" for none
	namesAParent func(rec any) bool                                     // namesAParent reports whether a child record names a parent through any of its kind's links.
}

// internedHandle is what the store needs from an interned set.
type internedHandle interface {
	sweep(cutoff int64)
	stats(z *sizer, sample int) StructureStats
	valueType() reflect.Type
	holds(p unsafe.Pointer) bool
}

// tableHandle is what the store needs from a table without knowing its key and value types:
// Store.DeleteByLabel calls its DeleteByLabel, as it calls a cache's EvictByLabel.
type tableHandle interface {
	sweep(at int64)
	clear()
	deleteKey(id string)
	stats(z *sizer, sample int) StructureStats
	DeleteByLabel(label string) int
}

// cacheHandle is what the store holds of a cache: its name, under which Snapshot reports its two
// tables as one, and its label eviction, which Store.DeleteByLabel calls so the cache's generation
// and index move with what it removes.
type cacheHandle interface {
	cacheName() string
	EvictByLabel(label string) int
}

// sharedID returns the copy of id that the record of kind with that ID holds, or id when the store
// holds none. Loaders run once registration is over, so it reads the kinds map without the store
// lock, as the load paths do.
func (s *Store) sharedID(kind Kind, id string) string {
	if h, ok := s.kinds[kind]; ok {
		if held, ok := h.heldID(id); ok {
			return held
		}
	}
	return id
}

// subscriberKey marks a context passed to subscribers and hooks.
type subscriberKey struct{}

// withSubscriber marks ctx as the context of a subscriber or a hook.
func withSubscriber(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, subscriberKey{}, true)
}

// inSubscriber returns ErrInSubscriber when ctx is a subscriber's or a hook's context: a subscriber
// runs inside a publish and rebuilds derived data only, and a hook runs inside a refresh, so neither
// may write records, load, or create or drop tables.
func inSubscriber(ctx context.Context) error {
	if ctx != nil && ctx.Value(subscriberKey{}) != nil {
		return ErrInSubscriber
	}
	return nil
}

// sortedKinds returns the keys of m in name order.
func sortedKinds[V any](m map[Kind]V) []Kind {
	out := make([]Kind, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// dedupe returns ids sorted with repeats removed.
func dedupe(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return slices.Compact(out)
}

// absent returns the ids that found has no entry for.
func absent(ids []string, found map[string]any) []string {
	var out []string
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// sleep waits d and returns the context's error if it ended before or during the wait, so no
// retry starts with an ended context even when the timer and the end are ready together.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return ctx.Err()
}
