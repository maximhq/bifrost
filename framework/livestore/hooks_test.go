package livestore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// hookCall is one call a recordingHook heard: the hook, the value BeforeLoad added to its context
// or AfterLoad or AfterLoadFailed read back from its own, the refs AfterLoad or AfterRemove was
// given, and the scope BeforeLoad or AfterLoadFailed was given.
type hookCall struct {
	hook  string // "BeforeLoad", "AfterLoad", "AfterLoadFailed" or "AfterRemove"
	value any
	refs  []Ref
	scope LoadScope
}

// recordingKey is the context key a recordingHook adds its value under. It names the hook, so two
// recordingHooks never see each other's values.
type recordingKey struct{ hook *recordingHook }

// recordingHook records every hook call in order. Its BeforeLoad adds 1 to the context on its first
// call, 2 on its second, and so on, and its AfterLoad records what it reads back, so a test can tell
// which BeforeLoad's values an AfterLoad was given; with addsNothing, BeforeLoad adds nothing and
// returns nil. inside, when set, runs at the end of every hook with the context the hook was given.
// noDB counts BeforeLoad calls given no database, and reused those whose context already held the
// hook's value. failedWith is the error the last AfterLoadFailed was given.
type recordingHook struct {
	mu          sync.Mutex
	calls       []hookCall
	loads       int
	addsNothing bool
	inside      func(ctx context.Context, hook string)
	noDB        atomic.Int32
	reused      atomic.Int32
	failedWith  error
}

// BeforeLoad records the call and returns ctx with the hook's next value added.
func (h *recordingHook) BeforeLoad(ctx context.Context, db *gorm.DB, scope LoadScope) context.Context {
	if db == nil {
		h.noDB.Add(1)
	}
	if ctx.Value(recordingKey{h}) != nil {
		h.reused.Add(1)
	}
	h.mu.Lock()
	h.loads++
	n := h.loads
	call := hookCall{hook: "BeforeLoad", value: n, scope: scope}
	if h.addsNothing {
		call.value = nil
	}
	h.calls = append(h.calls, call)
	inside := h.inside
	h.mu.Unlock()
	if inside != nil {
		inside(ctx, "BeforeLoad")
	}
	if h.addsNothing {
		return nil
	}
	return context.WithValue(ctx, recordingKey{h}, n)
}

// AfterLoad records the call with the value it reads back from ctx and its refs.
func (h *recordingHook) AfterLoad(ctx context.Context, loaded []Ref) {
	h.record(ctx, hookCall{hook: "AfterLoad", value: ctx.Value(recordingKey{h}), refs: loaded})
}

// AfterLoadFailed records the call with the value it reads back from ctx and its scope, and keeps
// err.
func (h *recordingHook) AfterLoadFailed(ctx context.Context, scope LoadScope, err error) {
	h.mu.Lock()
	h.failedWith = err
	h.mu.Unlock()
	h.record(ctx, hookCall{hook: "AfterLoadFailed", value: ctx.Value(recordingKey{h}), scope: scope})
}

// AfterRemove records the call with its refs.
func (h *recordingHook) AfterRemove(ctx context.Context, removed []Ref) {
	h.record(ctx, hookCall{hook: "AfterRemove", refs: removed})
}

// record appends c and runs inside, outside the lock so a hook running at the same time on another
// goroutine can record too.
func (h *recordingHook) record(ctx context.Context, c hookCall) {
	h.mu.Lock()
	h.calls = append(h.calls, c)
	inside := h.inside
	h.mu.Unlock()
	if inside != nil {
		inside(ctx, c.hook)
	}
}

// taken returns the calls recorded so far and forgets them; the values keep counting.
func (h *recordingHook) taken() []hookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.calls
	h.calls = nil
	return out
}

// withHook gives the fixture's store one recordingHook, as WithHooks gives New's. Call it before
// load, while nothing else reads the store.
func withHook(f *fixture) *recordingHook {
	h := &recordingHook{}
	f.s.hooks = []Hook{h}
	return h
}

// readRef names a record a load read and memory holds.
func readRef(kind, id string) Ref { return Ref{Kind: Kind(kind), ID: id} }

// goneRef names a record memory does not hold once the change is in.
func goneRef(kind, id string) Ref { return Ref{Kind: Kind(kind), ID: id, Remove: true} }

// beforeLoadCall is the BeforeLoad call that set value, for a load of scope.
func beforeLoadCall(value int, scope LoadScope) hookCall {
	return hookCall{hook: "BeforeLoad", value: value, scope: scope}
}

// afterLoadFailedCall is the AfterLoadFailed call that read value back, for a load of scope.
func afterLoadFailedCall(value int, scope LoadScope) hookCall {
	return hookCall{hook: "AfterLoadFailed", value: value, scope: scope}
}

// scopeOf is the scope of a Refresh asked to read refs.
func scopeOf(refs ...Ref) LoadScope { return LoadScope{Refs: refs} }

// kindScope is the scope of a RefreshKind of kind.
func kindScope(kind string) LoadScope { return LoadScope{Kind: Kind(kind)} }

// afterLoadCall is the AfterLoad call that read value back and was given refs.
func afterLoadCall(value int, refs ...Ref) hookCall {
	return hookCall{hook: "AfterLoad", value: value, refs: refs}
}

// afterRemoveCall is the AfterRemove call with refs.
func afterRemoveCall(refs ...Ref) hookCall { return hookCall{hook: "AfterRemove", refs: refs} }

// requireCalls fails the test unless h heard exactly want since the last check, every BeforeLoad it
// heard was given the store's database, and every load started without the values of an earlier one.
func requireCalls(t *testing.T, h *recordingHook, want ...hookCall) {
	t.Helper()
	if n := h.noDB.Load(); n > 0 {
		t.Fatalf("%d BeforeLoad calls were given no database", n)
	}
	if n := h.reused.Load(); n > 0 {
		t.Fatalf("%d BeforeLoad calls found a value an earlier load added: each load starts from its caller's context", n)
	}
	got := h.taken()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hook calls:\n got %+v\nwant %+v", got, want)
	}
}

// TestRemoveRefsAloneCallAfterRemoveWithTheirCascadeChildrenAndReadNothing checks that a Refresh of
// Remove refs alone reports the records it dropped, the Cascade children under them included, and
// calls no BeforeLoad, since it reads nothing.
func TestRemoveRefsAloneCallAfterRemoveWithTheirCascadeChildrenAndReadNothing(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.refresh(t, Ref{Kind: "group", ID: "g1", Remove: true})
	requireCalls(t, h, afterRemoveCall(goneRef("group", "g1"), goneRef("item", "i1"), goneRef("item", "i2")))
}

// TestRemoveRefsRereadTheirSetNullChildrenAsALoad checks that the SetNull children of a removed
// record are re-read after AfterRemove, between one BeforeLoad and its AfterLoad.
func TestRemoveRefsRereadTheirSetNullChildrenAsALoad(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Model(&itemRow{}).Where("owner_id = ?", "o1").Update("owner_id", nil))
	f.mustExec(t, f.db.Delete(&ownerRow{ID: "o1"}))
	f.refresh(t, Ref{Kind: "owner", ID: "o1", Remove: true})
	requireCalls(t, h,
		afterRemoveCall(goneRef("owner", "o1")),
		beforeLoadCall(1, scopeOf(readRef("item", "i1"))),
		afterLoadCall(1, readRef("item", "i1")),
	)
	if it, _ := f.items.Get("i1"); it.OwnerID != "" {
		t.Fatalf("i1 = %+v, want the reference cleared", it)
	}
}

// TestRemoveRefsAndPlainRefsCallAfterRemoveThenBeforeLoadThenAfterLoad checks that a Refresh with
// both kinds of ref reports its removal first, then reads the rest as one load.
func TestRemoveRefsAndPlainRefsCallAfterRemoveThenBeforeLoadThenAfterLoad(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Delete(&itemRow{ID: "i3"}))
	f.mustExec(t, f.db.Delete(&groupRow{ID: "g2"}))
	f.mustExec(t, f.db.Model(&groupRow{}).Where("id = ?", "g1").Update("name", "n1b"))
	f.refresh(t, Ref{Kind: "group", ID: "g2", Remove: true}, Ref{Kind: "group", ID: "g1"})
	requireCalls(t, h,
		afterRemoveCall(goneRef("group", "g2"), goneRef("item", "i3")),
		beforeLoadCall(1, scopeOf(readRef("group", "g1"))),
		afterLoadCall(1, readRef("group", "g1"), readRef("item", "i1"), readRef("item", "i2")),
	)
}

// TestARowFoundGoneReachesAfterLoadWithItsCascadeChildren checks that a record a load finds gone,
// and the Cascade children removed with it, are reported to AfterLoad beside the records it read,
// and that AfterRemove, which is for Remove refs, is not called.
func TestARowFoundGoneReachesAfterLoadWithItsCascadeChildren(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Where("group_id = ?", "g1").Delete(&itemRow{}))
	f.mustExec(t, f.db.Delete(&groupRow{ID: "g1"}))
	f.refresh(t, Ref{Kind: "group", ID: "g1"}, Ref{Kind: "group", ID: "g2"})
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("group", "g1"), readRef("group", "g2"))),
		afterLoadCall(1,
			goneRef("group", "g1"), readRef("group", "g2"),
			goneRef("item", "i1"), goneRef("item", "i2"), readRef("item", "i3"),
		),
	)
	if _, ok := f.groups.Get("g1"); ok {
		t.Fatal("g1 must be removed")
	}
}

// TestTheSetNullChildrenOfARecordFoundGoneAreReadAgainAsALoadOfTheirOwn checks that when a load
// finds a record's row gone, the SetNull children it reads again for that removal are a load of their
// own: a BeforeLoad with that batch as its scope, from the caller's context, before their read, and
// an AfterLoad with the batch once the load publishes, after the load's own.
func TestTheSetNullChildrenOfARecordFoundGoneAreReadAgainAsALoadOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Model(&itemRow{}).Where("owner_id = ?", "o1").Update("owner_id", nil))
	f.mustExec(t, f.db.Delete(&ownerRow{ID: "o1"}))
	f.refresh(t, Ref{Kind: "owner", ID: "o1"})
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("owner", "o1"))),
		beforeLoadCall(2, scopeOf(readRef("item", "i1"))),
		afterLoadCall(1, readRef("item", "i1"), goneRef("owner", "o1")),
		afterLoadCall(2, readRef("item", "i1")),
	)
	if it, _ := f.items.Get("i1"); it.OwnerID != "" {
		t.Fatalf("i1 = %+v, want the reference cleared", it)
	}
}

// TestARereadWhoseReadFailsCallsAfterLoadFailedWithItsBatch checks that a batch a load reads again
// through a link and cannot read calls AfterLoadFailed with its own scope and values, and that the
// load it belongs to then fails as a load whose read failed.
func TestARereadWhoseReadFailsCallsAfterLoadFailedWithItsBatch(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Model(&itemRow{}).Where("owner_id = ?", "o1").Update("owner_id", nil))
	f.mustExec(t, f.db.Delete(&ownerRow{ID: "o1"}))
	down := errors.New("SYNTHETIC items unreachable")
	fail := func() error { return down }
	f.itemErr.Store(&fail)
	err := f.s.Refresh(context.Background(), []Ref{{Kind: "owner", ID: "o1"}})
	if !errors.Is(err, down) {
		t.Fatalf("Refresh = %v, want the batch's read error", err)
	}
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("owner", "o1"))),
		beforeLoadCall(2, scopeOf(readRef("item", "i1"))),
		afterLoadFailedCall(2, scopeOf(readRef("item", "i1"))),
		afterLoadFailedCall(1, scopeOf(readRef("owner", "o1"))),
	)
	if _, ok := f.owners.Get("o1"); !ok {
		t.Fatal("a load that failed publishes nothing: o1 stays")
	}
}

// TestAnUnchangedRereadReachesAfterLoad checks that a row re-read equal to its record is reported,
// although the publish leaves the record alone and notifies no subscriber.
func TestAnUnchangedRereadReachesAfterLoad(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	notified := 0
	f.groups.Subscribe(func(context.Context, []Change[group]) { notified++ })

	f.refresh(t, Ref{Kind: "group", ID: "g3"})
	requireCalls(t, h, beforeLoadCall(1, scopeOf(readRef("group", "g3"))), afterLoadCall(1, readRef("group", "g3")))
	if notified != 0 {
		t.Fatalf("an unchanged re-read notified %d times", notified)
	}
}

// TestAFailedReadCallsNoAfterLoadAndRetriesKeepTheValuesItsBeforeLoadSet checks that a read that
// fails calls BeforeLoad and no AfterLoad, and that the retries of one Refresh share its one
// BeforeLoad, so the AfterLoad after a retry reads what that BeforeLoad added before the failed read.
func TestAFailedReadCallsNoAfterLoadAndRetriesKeepTheValuesItsBeforeLoadSet(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	ctx := context.Background()

	reads := failReads(f, 1, nil)
	if err := f.s.Refresh(ctx, []Ref{{Kind: "group", ID: "g3"}}, RetryErrors(3, time.Millisecond)); err != nil {
		t.Fatalf("Refresh = %v, want the retry to read the row", err)
	}
	if n := reads.Load(); n != 2 {
		t.Fatalf("made %d reads, want the failed one and one retry", n)
	}
	g3 := scopeOf(readRef("group", "g3"))
	requireCalls(t, h, beforeLoadCall(1, g3), afterLoadCall(1, readRef("group", "g3")))

	reads = failReads(f, 100, nil)
	if err := f.s.Refresh(ctx, []Ref{{Kind: "group", ID: "g3"}}, RetryErrors(2, time.Millisecond)); err == nil {
		t.Fatal("Refresh must return the read's error once the retries run out")
	}
	if n := reads.Load(); n != 3 {
		t.Fatalf("made %d reads, want the first and two retries", n)
	}
	requireCalls(t, h, beforeLoadCall(2, g3), afterLoadFailedCall(2, g3))
	if h.failedWith == nil {
		t.Fatal("AfterLoadFailed must be given the read's error")
	}
}

// TestRefreshKindHandsAfterLoadTheWholeKind checks that RefreshKind calls BeforeLoad and reports
// every row it listed, changed or not, with the records it removed and the children it read with
// them.
func TestRefreshKindHandsAfterLoadTheWholeKind(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Delete(&groupRow{ID: "g3"}))
	f.mustExec(t, f.db.Create(&groupRow{ID: "g5", Name: "n5"}))
	if err := f.s.RefreshKind(context.Background(), Kind("group")); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, h,
		beforeLoadCall(1, kindScope("group")),
		afterLoadCall(1,
			readRef("group", "g1"), readRef("group", "g2"), goneRef("group", "g3"), readRef("group", "g5"),
			readRef("item", "i1"), readRef("item", "i2"), readRef("item", "i3"),
		),
	)
}

// TestARefreshKindThatFailsOrIsRefusedCallsAfterLoadFailed checks that a RefreshKind whose listing
// fails, or whose rows give two records one unique key, calls AfterLoadFailed with the whole kind
// and the values its BeforeLoad added, and no AfterLoad.
func TestARefreshKindThatFailsOrIsRefusedCallsAfterLoadFailed(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	ctx := context.Background()

	if err := f.db.Migrator().RenameTable(&groupRow{}, "groups_away"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RefreshKind(ctx, Kind("group")); err == nil {
		t.Fatal("RefreshKind must fail while its table is gone")
	}
	if err := f.db.Migrator().RenameTable("groups_away", &groupRow{}); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, h, beforeLoadCall(1, kindScope("group")), afterLoadFailedCall(1, kindScope("group")))

	f.mustExec(t, f.db.Create(&groupRow{ID: "g4", Name: "n1"}))
	if err := f.s.RefreshKind(ctx, Kind("group")); !errors.Is(err, ErrUniqueConflict) {
		t.Fatalf("RefreshKind = %v, want a UniqueConflictError", err)
	}
	requireCalls(t, h, beforeLoadCall(2, kindScope("group")), afterLoadFailedCall(2, kindScope("group")))
}

// TestAScopeNamesEachRecordTheRefreshWasAskedToReadOnce checks that a Refresh's scope holds its plain
// refs ordered by kind, then ID, each once, without its Remove refs or the children it follows.
func TestAScopeNamesEachRecordTheRefreshWasAskedToReadOnce(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Delete(&groupRow{ID: "g3"}))
	f.refresh(t, Ref{Kind: "group", ID: "g2"}, Ref{Kind: "owner", ID: "o1"}, Ref{Kind: "group", ID: "g1"},
		Ref{Kind: "group", ID: "g2"}, Ref{Kind: "group", ID: "g3", Remove: true})
	calls := h.taken()
	want := scopeOf(readRef("group", "g1"), readRef("group", "g2"), readRef("owner", "o1"))
	if len(calls) < 2 || !reflect.DeepEqual(calls[1], beforeLoadCall(1, want)) {
		t.Fatalf("hook calls %+v, want AfterRemove then BeforeLoad with scope %+v", calls, want)
	}
}

// TestLoadAllAndLoadRecordsCallNoHook checks that neither boot load calls a hook.
func TestLoadAllAndLoadRecordsCallNoHook(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	requireCalls(t, h)

	f = newFixture(t)
	h = withHook(f)
	if err := f.s.LoadRecords(context.Background(), []Record{Rec(f.groups, &group{ID: "g1", Name: "n1"})}); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, h)
}

// TestReadFromDBLeavesMemoryAndHooksAlone checks that ReadFromDB returns the row as the database holds
// it while memory keeps the record it held, calls no hook and notifies no subscriber, and that what
// it returns equals the record a refresh then publishes.
func TestReadFromDBLeavesMemoryAndHooksAlone(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	if _, err := f.groups.ReadFromDB(context.Background(), "g1"); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ReadFromDB before the load = %v, want ErrNotLoaded", err)
	}
	f.load(t)
	notified := 0
	f.groups.Subscribe(func(context.Context, []Change[group]) { notified++ })
	usesBefore, _ := usesOf(f.tags, f.tags.hash(&tagSet{Tag: "a"}))

	f.mustExec(t, f.db.Model(&groupRow{}).Where("id = ?", "g1").Update("name", "n1b"))
	got, err := f.groups.ReadFromDB(context.Background(), "g1", "gone", "g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["g1"] == nil || got["g1"].Name != "n1b" {
		t.Fatalf("ReadFromDB = %+v, want g1 as the database holds it and nothing for a gone row", got)
	}
	if g, _ := f.groups.Get("g1"); g.Name != "n1" {
		t.Fatalf("memory g1 = %+v, want the record it held", g)
	}
	if _, ok := f.groups.GetBy("name", "n1b"); ok {
		t.Fatal("ReadFromDB must not index what it read")
	}
	if uses, _ := usesOf(f.tags, f.tags.hash(&tagSet{Tag: "a"})); uses != usesBefore {
		t.Fatalf("interned uses = %d, want %d: ReadFromDB shares nothing", uses, usesBefore)
	}
	if notified != 0 {
		t.Fatalf("ReadFromDB notified %d times", notified)
	}
	requireCalls(t, h)

	f.refresh(t, Ref{Kind: "group", ID: "g1"})
	h.taken()
	if held, _ := f.groups.Get("g1"); !reflect.DeepEqual(held, got["g1"]) {
		t.Fatalf("published g1 = %+v, ReadFromDB read %+v: they must be equal", held, got["g1"])
	}

	f = newFixture(t)
	if err := f.s.LoadRecords(context.Background(), []Record{Rec(f.groups, &group{ID: "g1", Name: "n1"})}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.groups.ReadFromDB(context.Background(), "g1"); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("ReadFromDB on a store loaded from records = %v, want ErrNoDatabase", err)
	}
}

// TestStoreChangesFromInsideAHookReturnErrInSubscriber checks that every call that changes the
// store, made with the context a hook was given, returns ErrInSubscriber from each of the three
// hooks, instead of deadlocking or changing the store under the refresh.
func TestStoreChangesFromInsideAHookReturnErrInSubscriber(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	var mu sync.Mutex
	errs := make(map[string]map[string]error)
	h.inside = func(ctx context.Context, hook string) {
		got := map[string]error{
			"Refresh":     f.s.Refresh(ctx, []Ref{{Kind: "group", ID: "g3"}}),
			"RefreshKind": f.s.RefreshKind(ctx, Kind("owner")),
			"DropTable":   f.s.DropTable(ctx, "from-hook"),
		}
		_, _, got["Load"] = f.items.Load(ctx, "i9")
		_, got["NewTable"] = f.s.NewTable[string, int](ctx, "from-hook")
		_, got["NewCache"] = f.s.NewCache[int, int](ctx, "from-hook-cache",
			func(int) string { return "k" },
			func(context.Context, int) (int, string, error) { return 0, "", nil })
		mu.Lock()
		errs[hook] = got
		mu.Unlock()
	}
	done := make(chan error, 1)
	go func() {
		done <- f.s.Refresh(context.Background(), []Ref{{Kind: "group", ID: "g2", Remove: true}, {Kind: "group", ID: "g1"}})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a store call from a hook deadlocked")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, hook := range []string{"BeforeLoad", "AfterLoad", "AfterRemove"} {
		got, ok := errs[hook]
		if !ok {
			t.Fatalf("%s never ran", hook)
		}
		for call, err := range got {
			if !errors.Is(err, ErrInSubscriber) {
				t.Errorf("%s from %s = %v, want ErrInSubscriber", call, hook, err)
			}
		}
	}
}

// TestAfterLoadReadsWhatItsBeforeLoadSet checks that each Refresh hands AfterLoad the values its own
// BeforeLoad added, and that the next Refresh starts without them.
func TestAfterLoadReadsWhatItsBeforeLoadSet(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.refresh(t, Ref{Kind: "group", ID: "g3"})
	f.refresh(t, Ref{Kind: "owner", ID: "o1"})
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("group", "g3"))), afterLoadCall(1, readRef("group", "g3")),
		beforeLoadCall(2, scopeOf(readRef("owner", "o1"))), afterLoadCall(2, readRef("item", "i1"), readRef("owner", "o1")),
	)
}

// TestAUniqueConflictCallsNoAfterLoadAndAFollowedRenameKeepsTheValuesItsBeforeLoadSet checks that a
// refresh refused for a unique key calls no AfterLoad, and that the pass that re-reads a key's holder
// belongs to the same load: one BeforeLoad, its values handed to AfterLoad, and the holder reported
// with the row the refresh named.
func TestAUniqueConflictCallsNoAfterLoadAndAFollowedRenameKeepsTheValuesItsBeforeLoadSet(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	ctx := context.Background()

	f.mustExec(t, f.db.Create(&groupRow{ID: "g4", Name: "n1"}))
	if err := f.s.Refresh(ctx, []Ref{{Kind: "group", ID: "g4"}}); !errors.Is(err, ErrUniqueConflict) {
		t.Fatalf("Refresh = %v, want a UniqueConflictError", err)
	}
	g4 := scopeOf(readRef("group", "g4"))
	requireCalls(t, h, beforeLoadCall(1, g4), afterLoadFailedCall(1, g4))
	if !errors.Is(h.failedWith, ErrUniqueConflict) {
		t.Fatalf("AfterLoadFailed was given %v, want the UniqueConflictError", h.failedWith)
	}

	f.mustExec(t, f.db.Model(&groupRow{}).Where("id = ?", "g1").Update("name", "n9"))
	f.refresh(t, Ref{Kind: "group", ID: "g4"})
	requireCalls(t, h,
		beforeLoadCall(2, g4),
		afterLoadCall(2, readRef("group", "g1"), readRef("group", "g4"), readRef("item", "i1"), readRef("item", "i2")),
	)
}

// TestLoadOnAMissCallsTheHooksAsARefreshDoes checks that Collection.Load calls BeforeLoad once,
// across the second read it makes under the lock of the parent the new record names, and reports
// the record; that a miss with no row calls no AfterLoad; and that a remembered miss calls nothing.
func TestLoadOnAMissCallsTheHooksAsARefreshDoes(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)
	ctx := context.Background()

	f.mustExec(t, f.db.Create(&itemRow{ID: "i9", GroupID: "g1", Label: "l9"}))
	reads := f.byID.Load()
	if _, ok, err := f.items.Load(ctx, "i9"); err != nil || !ok {
		t.Fatalf("Load i9 = %v, %v", ok, err)
	}
	if n := f.byID.Load() - reads; n != 2 {
		t.Fatalf("Load made %d reads, want a read and its repeat under g1's lock", n)
	}
	requireCalls(t, h, beforeLoadCall(1, scopeOf(readRef("item", "i9"))), afterLoadCall(1, readRef("item", "i9")))

	if _, ok, err := f.items.Load(ctx, "nope"); err != nil || ok {
		t.Fatalf("Load nope = %v, %v", ok, err)
	}
	requireCalls(t, h, beforeLoadCall(2, scopeOf(readRef("item", "nope"))))
	if _, _, err := f.items.Load(ctx, "nope"); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, h)
}

// TestHookCallsForOneRecordComeInTheOrderItsMemoryChanged checks that AfterLoad runs while the
// record locks of its publish are held: a second refresh of the same row, started from inside the
// first refresh's AfterLoad, cannot publish or report until that AfterLoad returns.
func TestHookCallsForOneRecordComeInTheOrderItsMemoryChanged(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	second := make(chan error, 1)
	var started, firstRunning, overlapped atomic.Bool
	var setupErr error
	secondRead := make(chan struct{})
	h.inside = func(_ context.Context, hook string) {
		switch {
		case hook == "BeforeLoad" && started.Load():
			close(secondRead)
		case hook == "AfterLoad" && started.CompareAndSwap(false, true):
			firstRunning.Store(true)
			defer firstRunning.Store(false)
			if setupErr = f.db.Model(&groupRow{}).Where("id = ?", "g3").Update("name", "n3b").Error; setupErr != nil {
				close(second)
				return
			}
			go func() { second <- f.s.Refresh(context.Background(), []Ref{{Kind: "group", ID: "g3"}}) }()
			<-secondRead
			// The second refresh is past its BeforeLoad and waits for g3's lock, which this
			// AfterLoad holds; give it time to publish and report if it could.
			time.Sleep(50 * time.Millisecond)
			if g, _ := f.groups.Get("g3"); g.Name != "n3" {
				overlapped.Store(true)
			}
		case hook == "AfterLoad" && firstRunning.Load():
			overlapped.Store(true)
		}
	}
	f.refresh(t, Ref{Kind: "group", ID: "g3"})
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if overlapped.Load() {
		t.Fatal("the second refresh published or reported while the first one's AfterLoad ran")
	}
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("group", "g3"))), afterLoadCall(1, readRef("group", "g3")),
		beforeLoadCall(2, scopeOf(readRef("group", "g3"))), afterLoadCall(2, readRef("group", "g3")),
	)
	if g, _ := f.groups.Get("g3"); g.Name != "n3b" {
		t.Fatalf("g3 = %+v, want the second refresh's read", g)
	}
}

// TestNewGivesTheStoreTheHooksWithHooksNamesInOrder checks that every WithHooks call reaches the
// store New returns, the hooks of later calls after those of earlier ones and each call's in the
// order given, and that a store built without it has none.
func TestNewGivesTheStoreTheHooksWithHooksNamesInOrder(t *testing.T) {
	a, b, c := &recordingHook{}, &recordingHook{}, &recordingHook{}
	s, err := New(WithHooks(a), WithHooks(b, c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if want := []Hook{a, b, c}; !slices.Equal(s.hooks, want) {
		t.Fatalf("store hooks = %v, want %v", s.hooks, want)
	}
	plain, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.Close)
	if len(plain.hooks) != 0 {
		t.Fatalf("a store built without WithHooks has hooks %v", plain.hooks)
	}
}

// TestNewRefusesANilHook checks that New returns an error naming WithHooks, and no store, when
// any hook it is given is nil.
func TestNewRefusesANilHook(t *testing.T) {
	for name, opts := range map[string][]StoreOption{
		"alone":            {WithHooks(nil)},
		"among others":     {WithHooks(&recordingHook{}, nil)},
		"in a second call": {WithHooks(&recordingHook{}), WithHooks(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := New(opts...)
			if err == nil {
				s.Close()
				t.Fatal("New with a nil hook must fail")
			}
			if s != nil || !strings.Contains(err.Error(), "WithHooks") {
				t.Fatalf("New = %v, %v; want no store and an error naming WithHooks", s, err)
			}
		})
	}
}

// orderLog is the one log several orderedHooks write to, so a test sees the order the store calls
// them in across hooks.
type orderLog struct {
	names   []string // the names of the hooks writing to it, in the order the store calls them
	mu      sync.Mutex
	entries []string
	lists   map[string][]*Ref // the first ref of each list a hook was given, by hook and call
}

// add appends one entry.
func (l *orderLog) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

// list records the first element of a refs list a hook was given, which identifies the list.
func (l *orderLog) list(call string, refs []Ref) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(refs) > 0 {
		l.lists[call] = append(l.lists[call], &refs[0])
	}
}

// orderedKey is the context key an orderedHook adds its value under: the hook's name, so hooks
// with different names keep apart values under one key type, and a hook that knows another's name
// can read its value.
type orderedKey string

// orderedHook writes each call it gets to a shared log under its name. Its BeforeLoad logs what it
// sees under each name in the log's names, then adds a value naming the hook and counting its loads;
// its AfterLoad logs what it reads back under its own name. The log shows the order of the calls,
// whose value each AfterLoad finds, and what a later hook sees of an earlier one's.
type orderedHook struct {
	name  string
	log   *orderLog
	calls int
}

// BeforeLoad logs the call with what ctx holds under each name, and returns ctx with the hook's
// next value added.
func (h *orderedHook) BeforeLoad(ctx context.Context, _ *gorm.DB, _ LoadScope) context.Context {
	h.calls++
	value := fmt.Sprintf("%s#%d", h.name, h.calls)
	seen := make([]string, 0, len(h.log.names))
	for _, name := range h.log.names {
		seen = append(seen, fmt.Sprintf("%s=%v", name, ctx.Value(orderedKey(name))))
	}
	h.log.add(fmt.Sprintf("%s BeforeLoad sees %s, adds %s", h.name, strings.Join(seen, " "), value))
	return context.WithValue(ctx, orderedKey(h.name), value)
}

// AfterLoad logs the call with the value it reads back from ctx.
func (h *orderedHook) AfterLoad(ctx context.Context, loaded []Ref) {
	h.log.add(fmt.Sprintf("%s AfterLoad reads %v", h.name, ctx.Value(orderedKey(h.name))))
	h.log.list("AfterLoad", loaded)
}

// AfterLoadFailed logs the call with the value it reads back from ctx.
func (h *orderedHook) AfterLoadFailed(ctx context.Context, _ LoadScope, _ error) {
	h.log.add(fmt.Sprintf("%s AfterLoadFailed reads %v", h.name, ctx.Value(orderedKey(h.name))))
}

// AfterRemove logs the call.
func (h *orderedHook) AfterRemove(_ context.Context, removed []Ref) {
	h.log.add(h.name + " AfterRemove")
	h.log.list("AfterRemove", removed)
}

// TestHooksRunInTheOrderGivenWithTheirOwnValues checks that the store calls every hook at each point,
// in the order they were given; that each hook's BeforeLoad gets the context the one before it
// returned, so a later hook sees an earlier one's value only under that hook's key; that each hook's
// AfterLoad reads the value its own BeforeLoad added, kept across a failed read and its retry; and
// that every hook gets the same refs list.
func TestHooksRunInTheOrderGivenWithTheirOwnValues(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	log := &orderLog{names: []string{"a", "b"}, lists: make(map[string][]*Ref)}
	f.s.hooks = []Hook{&orderedHook{name: "a", log: log}, &orderedHook{name: "b", log: log}}
	f.load(t)

	reads := failReads(f, 1, nil)
	err := f.s.Refresh(context.Background(), []Ref{{Kind: "group", ID: "g2", Remove: true}, {Kind: "group", ID: "g1"}},
		RetryErrors(2, time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 2 {
		t.Fatalf("made %d reads, want the failed one and its retry", n)
	}
	f.refresh(t, Ref{Kind: "group", ID: "g3"})
	want := []string{
		"a AfterRemove", "b AfterRemove",
		"a BeforeLoad sees a=<nil> b=<nil>, adds a#1", "b BeforeLoad sees a=a#1 b=<nil>, adds b#1",
		"a AfterLoad reads a#1", "b AfterLoad reads b#1",
		"a BeforeLoad sees a=<nil> b=<nil>, adds a#2", "b BeforeLoad sees a=a#2 b=<nil>, adds b#2",
		"a AfterLoad reads a#2", "b AfterLoad reads b#2",
	}
	if !slices.Equal(log.entries, want) {
		t.Fatalf("hook calls:\n got %q\nwant %q", log.entries, want)
	}
	for call, firsts := range log.lists {
		for i := 0; i+1 < len(firsts); i += 2 {
			if firsts[i] != firsts[i+1] {
				t.Fatalf("the two hooks got different %s lists: the store builds one list and hands it to both", call)
			}
		}
	}
}

// callerKey is the key of a value the caller of a refresh puts on its context.
type callerKey struct{}

// TestABeforeLoadReturningNilKeepsTheContextAndItsAfterLoadStillRuns checks that a hook whose
// BeforeLoad returns nil leaves the load's context as it was, the caller's values and an earlier
// hook's included, and still gets its AfterLoad.
func TestABeforeLoadReturningNilKeepsTheContextAndItsAfterLoadStillRuns(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	adds, keeps := &recordingHook{}, &recordingHook{addsNothing: true}
	f.s.hooks = []Hook{adds, keeps}
	f.load(t)
	var callerSeen []any
	keeps.inside = func(ctx context.Context, hook string) {
		callerSeen = append(callerSeen, ctx.Value(callerKey{}))
	}

	ctx := context.WithValue(context.Background(), callerKey{}, "caller")
	if err := f.s.Refresh(ctx, []Ref{{Kind: "group", ID: "g3"}}); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, adds, beforeLoadCall(1, scopeOf(readRef("group", "g3"))), afterLoadCall(1, readRef("group", "g3")))
	requireCalls(t, keeps,
		hookCall{hook: "BeforeLoad", scope: scopeOf(readRef("group", "g3"))},
		hookCall{hook: "AfterLoad", refs: []Ref{readRef("group", "g3")}},
	)
	if !slices.Equal(callerSeen, []any{"caller", "caller"}) {
		t.Fatalf("the hook after a nil BeforeLoad saw %v for the caller's value, want it in both calls", callerSeen)
	}
}

// TestLoadersGetTheCallersContextNotAHooks checks that the reads a refresh makes, by ID and by page,
// while the store has hooks, get a context that is not marked as a hook's and carries the caller's
// values and the values the hooks' BeforeLoad added.
func TestLoadersGetTheCallersContextNotAHooks(t *testing.T) {
	type rec struct{ ID string }
	h := &recordingHook{}
	var mu sync.Mutex
	var checks []error
	var values, hookValues []any
	check := func(ctx context.Context) {
		mu.Lock()
		defer mu.Unlock()
		checks = append(checks, inSubscriber(ctx))
		values = append(values, ctx.Value(callerKey{}))
		hookValues = append(hookValues, ctx.Value(recordingKey{h}))
	}
	s := newStore()
	t.Cleanup(s.Close)
	probes, err := s.Register(Kind("probe"), nil, Loader[rec]{
		ID: func(r *rec) string { return r.ID },
		Page: func(ctx context.Context, _ *gorm.DB, after string, _ int) ([]*rec, string, error) {
			if ctx.Value(callerKey{}) != nil {
				check(ctx)
			}
			if after != "" {
				return nil, "", nil
			}
			return []*rec{{ID: "p1"}}, "", nil
		},
		ByID: func(ctx context.Context, _ *gorm.DB, ids []string) ([]*rec, error) {
			check(ctx)
			out := make([]*rec, 0, len(ids))
			for _, id := range ids {
				out = append(out, &rec{ID: id})
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.hooks = []Hook{h}
	if err := s.LoadAll(context.Background(), openDB(t)); err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), callerKey{}, "caller")
	if err := s.Refresh(ctx, []Ref{{Kind: "probe", ID: "p1"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := probes.Load(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshKind(ctx, Kind("probe")); err != nil {
		t.Fatal(err)
	}
	if len(h.taken()) == 0 {
		t.Fatal("the hook never ran")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(checks) < 3 {
		t.Fatalf("the loaders ran %d times, want a read for the Refresh, the Load and the RefreshKind", len(checks))
	}
	for i, err := range checks {
		if err != nil {
			t.Fatalf("read %d got a hook's context: %v", i, err)
		}
		if values[i] != "caller" {
			t.Fatalf("read %d got %v for the caller's value, want the caller's context", i, values[i])
		}
		if hookValues[i] == nil {
			t.Fatalf("read %d got no value from the hook's BeforeLoad, want the hooks' values on its context", i)
		}
	}
}
