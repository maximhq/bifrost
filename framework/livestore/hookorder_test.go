package livestore

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// TestABatchReadAgainThroughALinkIsReadAfterItsBeforeLoad checks that a batch a load reads again through
// a link calls the hooks' BeforeLoad before its query: a hook that reads the database there reads nothing
// a write committed after the batch's rows were read.
func TestABatchReadAgainThroughALinkIsReadAfterItsBeforeLoad(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Model(&itemRow{}).Where("owner_id = ?", "o1").Update("owner_id", nil))
	f.mustExec(t, f.db.Delete(&ownerRow{ID: "o1"}))
	var last hookCall
	query := func() error {
		h.mu.Lock()
		defer h.mu.Unlock()
		last = h.calls[len(h.calls)-1]
		return nil
	}
	f.itemErr.Store(&query)
	f.refresh(t, Ref{Kind: "owner", ID: "o1"})
	if want := beforeLoadCall(2, scopeOf(readRef("item", "i1"))); !reflect.DeepEqual(last, want) {
		t.Fatalf("the last hook call before the query = %+v, want %+v", last, want)
	}
}

// TestARemovalTellsReadsUnderWayBeforeItLooksForTheRecordsNamingItsRecord checks the order in which a
// removal works: a refresh pass under way hears of the removed record before the removal lists the records
// naming it. One published before that note is found by the list, and one published after it is read again,
// so none keeps the reference.
func TestARemovalTellsReadsUnderWayBeforeItLooksForTheRecordsNamingItsRecord(t *testing.T) {
	s := newStore()
	t.Cleanup(s.Close)
	targets, err := s.Register(Kind("target"), nil, rowLoader(func(t *refTarget) string { return t.ID }, func(r refTargetRow) *refTarget { return &refTarget{ID: r.ID} }, nil))
	if err != nil {
		t.Fatal(err)
	}
	var pass *readPass
	looked, told := false, false
	holders, err := s.Register(Kind("holder"), []Kind{"target"}, rowLoader(holderID, func(r refHolderRow) *refHolder { return &refHolder{ID: r.ID} }, nil),
		References(Kind("target"), func(h *refHolder) []string {
			if pass != nil && !looked {
				looked = true
				s.mu.Lock()
				told = reflect.DeepEqual(pass.removed, []Ref{{Kind: "target", ID: "t1"}})
				s.mu.Unlock()
			}
			return h.Targets
		}, SetNull),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LoadRecords(context.Background(), []Record{Rec(targets, &refTarget{ID: "t1"}), Rec(holders, &refHolder{ID: "h1", Targets: []string{"t1"}})}); err != nil {
		t.Fatal(err)
	}
	var end func()
	pass, end = s.beginPass()
	defer end()
	if err := s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if !looked || !told {
		t.Fatalf("looked for the records naming t1 = %t, the pass under way was told first = %t; want both", looked, told)
	}
}

// TestAfterRemoveRunsOnceTheRecordsLeftMemory checks that AfterRemove finds the records of a removal, and
// the Cascade children that went with them, out of memory.
func TestAfterRemoveRunsOnceTheRecordsLeftMemory(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	calls := 0
	h.inside = func(_ context.Context, hook string) {
		calls++
		if _, ok := f.groups.Get("g1"); ok {
			t.Errorf("%s: the removed group is still held", hook)
		}
		if _, ok := f.items.Get("i1"); ok {
			t.Errorf("%s: an item that went with it is still held", hook)
		}
	}
	f.refresh(t, Ref{Kind: "group", ID: "g1", Remove: true})
	if calls != 1 {
		t.Fatalf("%d hook calls, want AfterRemove alone", calls)
	}
}

// TestABeforeLoadHoldsNoRecordBack checks that the hooks' BeforeLoad, which reads the database, runs before
// the load locks a record: another refresh of a record the load reads ends while it runs.
func TestABeforeLoadHoldsNoRecordBack(t *testing.T) {
	for name, load := range map[string]func(s *Store) error{
		"a refresh":           func(s *Store) error { return s.Refresh(context.Background(), []Ref{{Kind: "group", ID: "g1"}}) },
		"a refresh of a kind": func(s *Store) error { return s.RefreshKind(context.Background(), "group") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.seed(t)
			h := withHook(f)
			f.load(t)
			var asked atomic.Bool
			h.inside = func(_ context.Context, hook string) {
				if hook != "BeforeLoad" || asked.Swap(true) {
					return
				}
				other := make(chan error, 1)
				go func() { other <- f.s.Refresh(context.Background(), []Ref{{Kind: "group", ID: "g1"}}) }()
				select {
				case err := <-other:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(5 * time.Second):
					t.Error("a refresh of the same record waits for the hook")
				}
			}
			if err := load(f.s); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestARecordABatchReadAgainFindsGoneReachesAfterLoad checks a batch a load reads again through a link
// whose own row is gone too: the batch's AfterLoad is told the record is gone, as a load's is.
func TestARecordABatchReadAgainFindsGoneReachesAfterLoad(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	h := withHook(f)
	f.load(t)

	f.mustExec(t, f.db.Delete(&itemRow{ID: "i1"}))
	f.mustExec(t, f.db.Delete(&ownerRow{ID: "o1"}))
	f.refresh(t, Ref{Kind: "owner", ID: "o1"})
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("owner", "o1"))),
		beforeLoadCall(2, scopeOf(readRef("item", "i1"))),
		afterLoadCall(1, goneRef("item", "i1"), goneRef("owner", "o1")),
		afterLoadCall(2, goneRef("item", "i1")),
	)
	if _, ok := f.items.Get("i1"); ok {
		t.Fatal("i1 is still held")
	}
}
