package livestore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// refTargetRow, refHolderRow and refNoteRow are the schema of the References tests: a holder names any
// number of targets, kept as a comma-separated list, and a note belongs to one target.
type refTargetRow struct {
	ID string `gorm:"primaryKey"`
}

// TableName names the targets table.
func (refTargetRow) TableName() string { return "targets" }

type refHolderRow struct {
	ID      string `gorm:"primaryKey"`
	Targets string
}

// TableName names the holders table.
func (refHolderRow) TableName() string { return "holders" }

type refNoteRow struct {
	ID       string `gorm:"primaryKey"`
	TargetID string
}

// TableName names the notes table.
func (refNoteRow) TableName() string { return "notes" }

// refTarget, refHolder and refNote are the records the rows build.
type refTarget struct{ ID string }

type refHolder struct {
	ID      string
	Targets []string
}

type refNote struct{ ID, TargetID string }

// holderID and noteID key holders and notes; buildNote builds a note from its row.
func holderID(h *refHolder) string    { return h.ID }
func noteID(n *refNote) string        { return n.ID }
func buildNote(r refNoteRow) *refNote { return &refNote{ID: r.ID, TargetID: r.TargetID} }

// refMemberRow is a member: a record that names targets through the part it shares with other
// members.
type refMemberRow struct {
	ID     string `gorm:"primaryKey"`
	PartID string
}

// TableName names the members table.
func (refMemberRow) TableName() string { return "members" }

// refPart is what members share; refMember holds its part's shared copy.
type refPart struct{ Targets []string }

type refMember struct {
	ID   string
	Part *refPart
}

// refParts are the parts members share: part a names t1, part b names t2.
var refParts = map[string]*refPart{"a": {Targets: []string{"t1"}}, "b": {Targets: []string{"t2"}}}

// refFixture is a store where holders refer to targets (SetNull, found by reading every holder)
// and notes refer to their target (Cascade, found through an index).
type refFixture struct {
	db          *gorm.DB
	s           *Store
	targets     *Collection[refTarget]
	holders     *Collection[refHolder]
	notes       *Collection[refNote]
	holderReads atomic.Int32                 // calls to the holders ByID read
	holderErr   atomic.Pointer[func() error] // fails the holders ByID read when it returns an error
	holderHook  atomic.Pointer[func()]       // runs inside the holders ByID read, after the query
	noteReads   atomic.Int32                 // calls to the notes ByID read
	noteHook    atomic.Pointer[func()]       // runs inside the notes ByID read, after the query
	memberHook  atomic.Pointer[func()]       // runs inside the members ByID read, after the query
	members     *Collection[refMember]
	partChecks  atomic.Int32 // calls to the members' names, one per part checked
}

// newRefFixture registers targets, holders and notes over a fresh database with two targets, three
// holders and two notes, and loads it.
func newRefFixture(t *testing.T) *refFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&refTargetRow{}, &refHolderRow{}, &refNoteRow{}, &refMemberRow{}); err != nil {
		t.Fatal(err)
	}
	f := &refFixture{db: db, s: newStore()}
	t.Cleanup(f.s.Close)
	if f.targets, err = f.s.Register(Kind("target"), nil, rowLoader(func(t *refTarget) string { return t.ID }, func(r refTargetRow) *refTarget { return &refTarget{ID: r.ID} }, nil)); err != nil {
		t.Fatal(err)
	}
	holders := rowLoader(holderID, func(r refHolderRow) *refHolder {
		h := &refHolder{ID: r.ID}
		if r.Targets != "" {
			h.Targets = strings.Split(r.Targets, ",")
		}
		return h
	}, func() error {
		f.holderReads.Add(1)
		if fn := f.holderErr.Load(); fn != nil {
			return (*fn)()
		}
		return nil
	})
	if f.holders, err = f.s.Register(Kind("holder"), []Kind{"target"}, afterRead(holders, &f.holderHook),
		References(Kind("target"), func(h *refHolder) []string { return h.Targets }, SetNull),
	); err != nil {
		t.Fatal(err)
	}
	notes := rowLoader(noteID, buildNote, func() error {
		f.noteReads.Add(1)
		return nil
	})
	if f.notes, err = f.s.Register(Kind("note"), []Kind{"target"}, afterRead(notes, &f.noteHook),
		MultiIndex("by_target", func(n *refNote) []string { return []string{n.TargetID} }),
		ReferencesByIndex[refNote](Kind("target"), "by_target", nil, Cascade),
	); err != nil {
		t.Fatal(err)
	}
	if f.members, err = f.s.Register(Kind("member"), []Kind{"target"},
		afterRead(rowLoader(func(m *refMember) string { return m.ID }, func(r refMemberRow) *refMember { return &refMember{ID: r.ID, Part: refParts[r.PartID]} }, nil), &f.memberHook),
		referencesVia(Kind("target"), func(m *refMember) *refPart { return m.Part }, func(p *refPart) []string {
			f.partChecks.Add(1)
			return p.Targets
		}, Cascade),
	); err != nil {
		t.Fatal(err)
	}
	members := make([]refMemberRow, 0, 10)
	for i := range 10 {
		part := "a"
		if i%2 == 1 {
			part = "b"
		}
		members = append(members, refMemberRow{ID: "m" + string(rune('0'+i)), PartID: part})
	}
	mustCreate(t, db, members)
	mustCreate(t, db, []refTargetRow{{ID: "t1"}, {ID: "t2"}})
	mustCreate(t, db, []refHolderRow{{ID: "h1", Targets: "t1,t2"}, {ID: "h2", Targets: "t2"}, {ID: "h3"}})
	mustCreate(t, db, []refNoteRow{{ID: "n1", TargetID: "t1"}, {ID: "n2", TargetID: "t2"}})
	if err := f.s.LoadAll(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	f.holderReads.Store(0)
	f.noteReads.Store(0)
	f.partChecks.Store(0)
	return f
}

// afterRead returns l with hook, when set, run inside every ByID read once its query returned.
func afterRead[T any](l Loader[T], hook *atomic.Pointer[func()]) Loader[T] {
	byID := l.ByID
	l.ByID = func(ctx context.Context, db *gorm.DB, ids []string) ([]*T, error) {
		recs, err := byID(ctx, db, ids)
		if h := hook.Load(); h != nil {
			(*h)()
		}
		return recs, err
	}
	return l
}

// rowLoader is a Loader over the table of R, building each record with build and keying it by id;
// before, when set, runs ahead of every ByID read and fails it with the error it returns.
func rowLoader[R any, T any](id func(*T) string, build func(R) *T, before func() error) Loader[T] {
	recs := func(rows []R) []*T {
		out := make([]*T, 0, len(rows))
		for _, r := range rows {
			out = append(out, build(r))
		}
		return out
	}
	return Loader[T]{
		ID: id,
		Page: func(ctx context.Context, db *gorm.DB, after string, limit int) ([]*T, string, error) {
			var rows []R
			if err := db.WithContext(ctx).Where("id > ?", after).Order("id").Limit(limit).Find(&rows).Error; err != nil {
				return nil, "", err
			}
			out := recs(rows)
			return out, nextCursor(len(out), limit, func() string { return id(out[len(out)-1]) }), nil
		},
		ByID: func(ctx context.Context, db *gorm.DB, want []string) ([]*T, error) {
			if before != nil {
				if err := before(); err != nil {
					return nil, err
				}
			}
			var rows []R
			if err := db.WithContext(ctx).Where("id IN ?", want).Find(&rows).Error; err != nil {
				return nil, err
			}
			return recs(rows), nil
		},
	}
}

// TestRemovingAReferencedRecordRereadsOnlyTheRecordsNamingIt removes a target whose row went with
// the holder's reference to it: the holder naming it is re-read and no longer names it, and a
// holder naming only another target is not read.
func TestRemovingAReferencedRecordRereadsOnlyTheRecordsNamingIt(t *testing.T) {
	f := newRefFixture(t)
	if err := f.db.Delete(&refTargetRow{ID: "t1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&refHolderRow{ID: "h1"}).Update("targets", "t2").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.targets.Get("t1"); ok {
		t.Fatal("the removed refTarget is still held")
	}
	h1, ok := f.holders.Get("h1")
	if !ok || strings.Join(h1.Targets, ",") != "t2" {
		t.Fatalf("h1 = %+v, want it re-read naming only t2", h1)
	}
	if got := f.holderReads.Load(); got != 1 {
		t.Fatalf("refHolder reads = %d, want one read of h1", got)
	}
}

// TestRefreshingAReferencedRecordReadsNoRecordNamingIt refreshes a target many holders name:
// nothing naming it is read.
func TestRefreshingAReferencedRecordReadsNoRecordNamingIt(t *testing.T) {
	f := newRefFixture(t)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t2"}}); err != nil {
		t.Fatal(err)
	}
	if got := f.holderReads.Load(); got != 0 {
		t.Fatalf("refHolder reads = %d, want none", got)
	}
	if got := f.noteReads.Load(); got != 0 {
		t.Fatalf("refNote reads = %d, want none", got)
	}
}

// TestARemovalStandsWhenTheRereadOfARecordNamingItFails removes a target while holder reads fail:
// the target is gone, the holder keeps its record, and Refresh returns the read's error.
func TestARemovalStandsWhenTheRereadOfARecordNamingItFails(t *testing.T) {
	f := newRefFixture(t)
	readFailed := errors.New("read failed")
	fail := func() error { return readFailed }
	f.holderErr.Store(&fail)
	err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}})
	if !errors.Is(err, readFailed) {
		t.Fatalf("Refresh = %v, want the refHolder read's error", err)
	}
	if _, ok := f.targets.Get("t1"); ok {
		t.Fatal("the removal did not stand")
	}
	if h1, ok := f.holders.Get("h1"); !ok || strings.Join(h1.Targets, ",") != "t1,t2" {
		t.Fatalf("h1 = %+v, want its previous record", h1)
	}
}

// TestARemovalDoesNotWaitForARecordItRereads removes a target while a refresh of a holder naming it
// has read the holder's row and waits: the target goes at once, and the removal's own read of the
// holder publishes after that refresh, so the holder ends without the target.
func TestARemovalDoesNotWaitForARecordItRereads(t *testing.T) {
	ctx := context.Background()
	f := newRefFixture(t)
	target, holder := Ref{Kind: "target", ID: "t1"}, Ref{Kind: "holder", ID: "h1"}
	requireDistinctStripes(t, target, holder)
	queried, release := holdFirstRead(t, &f.holderHook)
	inFlight := make(chan error, 1)
	go func() { inFlight <- f.s.Refresh(ctx, []Ref{holder}) }()
	waitStarted(t, queried, inFlight)

	if err := f.db.Delete(&refTargetRow{ID: "t1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&refHolderRow{ID: "h1"}).Update("targets", "t2").Error; err != nil {
		t.Fatal(err)
	}
	removal := make(chan error, 1)
	go func() { removal <- f.s.Refresh(ctx, []Ref{{Kind: target.Kind, ID: target.ID, Remove: true}}) }()
	deadline := time.Now().Add(5 * time.Second)
	for held := true; held; _, held = f.targets.Get("t1") {
		if time.Now().After(deadline) {
			t.Fatal("the removal waited for the read of a record that names the removed one")
		}
		time.Sleep(time.Millisecond)
	}
	release()
	waitRefreshes(t, inFlight, 1)
	waitRefreshes(t, removal, 1)
	if h1, ok := f.holders.Get("h1"); !ok || strings.Join(h1.Targets, ",") != "t2" {
		t.Fatalf("h1 = %+v, want it naming only t2", h1)
	}
}

// TestARemovalRereadsTheRecordsNamingItInBatches removes a target more holders name than one batch
// reads: each batch is published before the next is read, and a batch that fails stops the removal's
// reads there, with the batches before it published and the removal standing.
func TestARemovalRereadsTheRecordsNamingItInBatches(t *testing.T) {
	ctx := context.Background()
	f := newRefFixture(t)
	const extra = 2*holderBatch + 1
	rows := make([]refHolderRow, extra)
	refs := make([]Ref, extra)
	for i := range rows {
		rows[i] = refHolderRow{ID: fmt.Sprintf("x%d", i), Targets: "t2"}
		refs[i] = Ref{Kind: "holder", ID: rows[i].ID}
	}
	if err := f.db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refresh(ctx, refs); err != nil {
		t.Fatal(err)
	}
	// h1 and h2 name t2 as well.
	naming := func() (n int) {
		f.holders.Range(func(h *refHolder) bool {
			if slices.Contains(h.Targets, "t2") {
				n++
			}
			return true
		})
		return n
	}
	all := naming()
	if err := f.db.Delete(&refTargetRow{ID: "t2"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&refHolderRow{}).Where("1 = 1").Update("targets", "").Error; err != nil {
		t.Fatal(err)
	}
	f.holderReads.Store(0)
	readFailed := errors.New("read failed")
	var before []int
	fail := func() error {
		before = append(before, naming())
		if len(before) == 2 {
			return readFailed
		}
		return nil
	}
	f.holderErr.Store(&fail)
	if err := f.s.Refresh(ctx, []Ref{{Kind: "target", ID: "t2", Remove: true}}); !errors.Is(err, readFailed) {
		t.Fatalf("Refresh = %v, want the second batch's error", err)
	}
	if want := []int{all, all - holderBatch}; !slices.Equal(before, want) {
		t.Fatalf("holders naming the removed target before each read = %v, want %v", before, want)
	}
	if got := naming(); got != all-holderBatch {
		t.Fatalf("%d holders name the removed target, want %d: only the first batch was read", got, all-holderBatch)
	}
	if _, ok := f.targets.Get("t2"); ok {
		t.Fatal("the removal did not stand")
	}
}

// TestARemovedRecordNamingAnotherRemovedRecordIsNotReread removes a target together with a holder
// naming it: both are gone and the holder is not read.
func TestARemovedRecordNamingAnotherRemovedRecordIsNotReread(t *testing.T) {
	f := newRefFixture(t)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}, {Kind: "holder", ID: "h1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.holders.Get("h1"); ok {
		t.Fatal("the removed holder is held again")
	}
	if got := f.holderReads.Load(); got != 0 {
		t.Fatalf("refHolder reads = %d, want none", got)
	}
}

// TestACascadeReferenceRemovesTheRecordsNamingItWithoutARead removes a target: the note under it in
// the index goes in the same publish, with no read, and the other note stays.
func TestACascadeReferenceRemovesTheRecordsNamingItWithoutARead(t *testing.T) {
	f := newRefFixture(t)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.notes.Get("n1"); ok {
		t.Fatal("the refNote of the removed refTarget is still held")
	}
	if _, ok := f.notes.Get("n2"); !ok {
		t.Fatal("the refNote of the other refTarget was removed")
	}
	if got := f.noteReads.Load(); got != 0 {
		t.Fatalf("refNote reads = %d, want none", got)
	}
}

// TestRemovingSeveralReferencedRecordsRereadsEachRecordNamingThemOnce removes both targets in one
// refresh: every holder naming either is read once, in one read.
func TestRemovingSeveralReferencedRecordsRereadsEachRecordNamingThemOnce(t *testing.T) {
	f := newRefFixture(t)
	err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}, {Kind: "target", ID: "t2", Remove: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.holderReads.Load(); got != 1 {
		t.Fatalf("refHolder reads = %d, want one read of h1 and h2", got)
	}
	if _, ok := f.notes.Get("n2"); ok {
		t.Fatal("the refNote of the second removed refTarget is still held")
	}
}

// TestReferencesByIndexNeedsTheIndex registers a reference through an index the collection does not
// have: Register refuses it.
func TestReferencesByIndexNeedsTheIndex(t *testing.T) {
	for _, index := range []string{"by_target", ""} {
		s := newStore()
		t.Cleanup(s.Close)
		_, err := s.Register(Kind("note"), nil, rowLoader(noteID, buildNote, nil),
			ReferencesByIndex[refNote](Kind("target"), index, nil, Cascade),
		)
		if err == nil {
			t.Fatalf("Register accepted a reference through the missing index %q", index)
		}
	}
}

// TestKindOptionsApplyToTheKindTheyName registers a kind with an option KindOptions gave it, and
// refuses an option for records of another type.
func TestKindOptionsApplyToTheKindTheyName(t *testing.T) {
	s := newStore()
	t.Cleanup(s.Close)
	var o storeOptions
	KindOptions(Kind("note"), MultiIndex("by_target", func(n *refNote) []string { return []string{n.TargetID} }))(&o)
	s.kindOptions = o.kinds
	notes, err := s.Register(Kind("note"), nil, rowLoader(noteID, buildNote, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := notes.indexes["by_target"]; !ok {
		t.Fatal("the option KindOptions gave the kind was not applied")
	}
	KindOptions(Kind("holder"), MultiIndex("by_target", func(n *refNote) []string { return []string{n.TargetID} }))(&o)
	s.kindOptions = o.kinds
	if _, err := s.Register(Kind("holder"), nil, rowLoader(holderID, func(r refHolderRow) *refHolder { return &refHolder{ID: r.ID} }, nil)); err == nil {
		t.Fatal("Register applied an option for records of another type")
	}
}

// TestAReferenceThroughASharedPartChecksEachPartOnce removes a target five of ten members name
// through the one part they share: those five go, the others stay, and the removal checks parts,
// not members.
func TestAReferenceThroughASharedPartChecksEachPartOnce(t *testing.T) {
	f := newRefFixture(t)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "target", ID: "t1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	var left []string
	f.members.Range(func(m *refMember) bool {
		left = append(left, m.ID)
		return true
	})
	if len(left) != 5 {
		t.Fatalf("members left = %v, want the five on part b", left)
	}
	for _, id := range left {
		if m, _ := f.members.Get(id); m.Part != refParts["b"] {
			t.Fatalf("member %s on part a survived the removal of its target", id)
		}
	}
	if got := f.partChecks.Load(); got >= 10 {
		t.Fatalf("part checks = %d, want fewer than the ten members: each read of the collection checks a part once", got)
	}
}

// TestARefreshWhoseReadAnotherRemovalOutranReadsAgain removes a target while a refresh has read, from
// before the delete, a record that names it and that memory does not hold as naming it. The removal
// finds nothing to re-read and waits for no lock, and the refresh reads the record again instead of
// publishing the dead reference, however the link finds its records and whether the removal was told
// of the delete or read the row gone.
func TestARefreshWhoseReadAnotherRemovalOutranReadsAgain(t *testing.T) {
	removals := map[string]Ref{
		"a removal told of the delete":    {Kind: "target", ID: "t1", Remove: true},
		"a refresh that finds it deleted": {Kind: "target", ID: "t1"},
	}
	for removalName, remove := range removals {
		for _, tc := range []struct {
			name    string
			ref     Ref
			hook    func(*refFixture) *atomic.Pointer[func()]
			grant   func(db *gorm.DB) error // the record's row comes to name t1
			cleared func(db *gorm.DB) error // what the delete of t1 does to that row
			dead    func(*refFixture) string
		}{
			{
				name:    "a reference found by reading the collection",
				ref:     Ref{Kind: "holder", ID: "h3"},
				hook:    func(f *refFixture) *atomic.Pointer[func()] { return &f.holderHook },
				grant:   func(db *gorm.DB) error { return db.Model(&refHolderRow{ID: "h3"}).Update("targets", "t1,t2").Error },
				cleared: func(db *gorm.DB) error { return db.Model(&refHolderRow{ID: "h3"}).Update("targets", "t2").Error },
				dead: func(f *refFixture) string {
					if h, ok := f.holders.Get("h3"); !ok || strings.Join(h.Targets, ",") != "t2" {
						return fmt.Sprintf("h3 = %+v, want it naming only t2", h)
					}
					return ""
				},
			},
			{
				name:    "a reference found through an index",
				ref:     Ref{Kind: "note", ID: "n2"},
				hook:    func(f *refFixture) *atomic.Pointer[func()] { return &f.noteHook },
				grant:   func(db *gorm.DB) error { return db.Model(&refNoteRow{ID: "n2"}).Update("target_id", "t1").Error },
				cleared: func(db *gorm.DB) error { return db.Delete(&refNoteRow{ID: "n2"}).Error },
				dead: func(f *refFixture) string {
					if n, ok := f.notes.Get("n2"); ok {
						return fmt.Sprintf("n2 = %+v, want it gone with its target", n)
					}
					return ""
				},
			},
			{
				name:    "a reference through a shared part",
				ref:     Ref{Kind: "member", ID: "m1"},
				hook:    func(f *refFixture) *atomic.Pointer[func()] { return &f.memberHook },
				grant:   func(db *gorm.DB) error { return db.Model(&refMemberRow{ID: "m1"}).Update("part_id", "a").Error },
				cleared: func(db *gorm.DB) error { return db.Model(&refMemberRow{ID: "m1"}).Update("part_id", "b").Error },
				dead: func(f *refFixture) string {
					if m, ok := f.members.Get("m1"); !ok || m.Part != refParts["b"] {
						return fmt.Sprintf("m1 = %+v, want it holding part b", m)
					}
					return ""
				},
			},
		} {
			t.Run(tc.name+", "+removalName, func(t *testing.T) {
				ctx := context.Background()
				f := newRefFixture(t)
				requireDistinctStripes(t, Ref{Kind: "target", ID: "t1"}, tc.ref)
				if err := tc.grant(f.db); err != nil {
					t.Fatal(err)
				}
				queried, release := holdFirstRead(t, tc.hook(f))
				inFlight := make(chan error, 1)
				go func() { inFlight <- f.s.Refresh(ctx, []Ref{tc.ref}) }()
				waitStarted(t, queried, inFlight)

				if err := f.db.Delete(&refTargetRow{ID: "t1"}).Error; err != nil {
					t.Fatal(err)
				}
				if err := tc.cleared(f.db); err != nil {
					t.Fatal(err)
				}
				if err := f.s.Refresh(ctx, []Ref{remove}); err != nil {
					t.Fatal(err)
				}
				release()
				waitRefreshes(t, inFlight, 1)
				if _, ok := f.targets.Get("t1"); ok {
					t.Fatal("the removed target is still held")
				}
				if dead := tc.dead(f); dead != "" {
					t.Fatal(dead)
				}
			})
		}
	}
}

// TestARefreshEndsWhileRemovalsOfARecordItNamesKeepComing refreshes a holder whose row names a
// target that has no row, while removals of that target never stop: the refresh reads again a few
// times, then takes every record lock, so it publishes with the removals still coming.
func TestARefreshEndsWhileRemovalsOfARecordItNamesKeepComing(t *testing.T) {
	ctx := context.Background()
	f := newRefFixture(t)
	mustCreate(t, f.db, []refHolderRow{{ID: "h4", Targets: "t9"}})
	// Every read the refresh makes waits for a removal that began after it, but the last, whose
	// refresh holds every record lock: the removals wait for it. Once h4 is held, the removals re-read
	// it as a record naming t9; those reads are not the refresh's, and wait for nothing.
	var removals, reads atomic.Int64
	wait := func() {
		if _, held := f.holders.Get("h4"); held {
			return
		}
		from, limit := removals.Load(), 10*time.Second
		if reads.Add(1) > maxLockWidenings {
			limit = 300 * time.Millisecond
		}
		for deadline := time.Now().Add(limit); removals.Load() < from+2 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}
	f.holderHook.Store(&wait)
	stop, removing := make(chan struct{}), make(chan struct{})
	end := sync.OnceFunc(func() {
		close(stop)
		<-removing
	})
	t.Cleanup(end)
	go func() {
		defer close(removing)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := f.s.Refresh(ctx, []Ref{{Kind: "target", ID: "t9", Remove: true}}); err != nil {
				t.Error(err)
				return
			}
			removals.Add(1)
		}
	}()
	done := make(chan error, 1)
	go func() { done <- f.s.Refresh(ctx, []Ref{{Kind: "holder", ID: "h4"}}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Error("the refresh had not ended after thirty seconds of removals")
	}
	end()
	if t.Failed() {
		return
	}
	if n := reads.Load(); n != maxLockWidenings+1 {
		t.Fatalf("the refresh read h4 %d times, want %d", n, maxLockWidenings+1)
	}
	if _, ok := f.holders.Get("h4"); !ok {
		t.Fatal("h4 is not held after its refresh")
	}
}

// TestARefreshPublishesARecordWhoseRowNamesAMissingOne refreshes, at once, a holder and the target
// its row names, which has no row: the holder is read once more, in case the target's delete came
// after its first read, and published as its row reads, with no third read.
func TestARefreshPublishesARecordWhoseRowNamesAMissingOne(t *testing.T) {
	f := newRefFixture(t)
	mustCreate(t, f.db, []refHolderRow{{ID: "h4", Targets: "t9"}})
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "holder", ID: "h4"}, {Kind: "target", ID: "t9"}}); err != nil {
		t.Fatal(err)
	}
	if h4, ok := f.holders.Get("h4"); !ok || strings.Join(h4.Targets, ",") != "t9" {
		t.Fatalf("h4 = %+v, want it as its row reads", h4)
	}
	if got := f.holderReads.Load(); got != 2 {
		t.Fatalf("holder reads = %d, want 2", got)
	}
}

// TestARefreshOfARecordAndTheOneItNamesReadsItAgainWhenThatOneIsGone refreshes a holder and a
// target it names in one call, with the target deleted between their two reads: the holder is read
// once more, and published without the target or, when its own row went with it, removed.
func TestARefreshOfARecordAndTheOneItNamesReadsItAgainWhenThatOneIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		holder func(*gorm.DB) error // what the target's delete does to the holder's row
		held   bool
	}{
		"the holder's row no longer names it": {
			holder: func(db *gorm.DB) error {
				return db.Model(&refHolderRow{ID: "h1"}).Update("targets", "t2").Error
			},
			held: true,
		},
		"the holder's row is gone too": {
			holder: func(db *gorm.DB) error { return db.Delete(&refHolderRow{ID: "h1"}).Error },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newRefFixture(t)
			// No other record names t5, so nothing but the holder's own read can bring the reference back.
			mustCreate(t, f.db, []refTargetRow{{ID: "t5"}})
			if err := f.s.Refresh(ctx, []Ref{{Kind: "target", ID: "t5"}}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.Model(&refHolderRow{ID: "h1"}).Update("targets", "t2,t5").Error; err != nil {
				t.Fatal(err)
			}
			var once sync.Once
			drop := func() {
				once.Do(func() {
					if err := f.db.Delete(&refTargetRow{ID: "t5"}).Error; err != nil {
						t.Error(err)
					}
					if err := tc.holder(f.db); err != nil {
						t.Error(err)
					}
				})
			}
			f.holderHook.Store(&drop)
			if err := f.s.Refresh(ctx, []Ref{{Kind: "holder", ID: "h1"}, {Kind: "target", ID: "t5"}}); err != nil {
				t.Fatal(err)
			}
			h, held := f.holders.Get("h1")
			if held != tc.held {
				t.Fatalf("h1 held = %t, want %t, as its row is", held, tc.held)
			}
			if held && strings.Join(h.Targets, ",") != "t2" {
				t.Fatalf("h1 names %v, want t2 alone, as its row does", h.Targets)
			}
			if _, ok := f.targets.Get("t5"); ok {
				t.Fatal("t5, whose row is gone, is still held")
			}
		})
	}
}

// rowClientRow, rowToolRow, rowGrantRow and rowNoteRow are the schema of the row ID tests: a client
// has a row ID that a client created again under the same ID never reuses, a tool belongs to its
// client, a grant lists clients by ID and row ID, kept as comma-separated id@row pairs, and a note
// names its client.
type rowClientRow struct {
	ID    string `gorm:"primaryKey"`
	RowID string
}

// TableName names the clients table.
func (rowClientRow) TableName() string { return "row_clients" }

type rowToolRow struct {
	ID       string `gorm:"primaryKey"`
	ClientID string
}

// TableName names the tools table.
func (rowToolRow) TableName() string { return "row_tools" }

type rowGrantRow struct {
	ID      string `gorm:"primaryKey"`
	Entries string
}

// TableName names the grants table.
func (rowGrantRow) TableName() string { return "row_grants" }

type rowNoteRow struct {
	ID       string `gorm:"primaryKey"`
	ClientID string
}

// TableName names the notes table.
func (rowNoteRow) TableName() string { return "row_notes" }

// rowClient, rowTool, rowGrant and rowNote are the records the rows build; rowEntry is one client a
// grant lists.
type rowClient struct{ ID, RowID string }

type rowTool struct{ ID, ClientID string }

type rowEntry struct{ ClientID, RowID string }

type rowGrant struct {
	ID      string
	Entries []rowEntry
}

type rowNote struct{ ID, ClientID string }

// buildRowGrant builds a grant from its row: no entries for an empty column.
func buildRowGrant(r rowGrantRow) *rowGrant {
	g := &rowGrant{ID: r.ID}
	if r.Entries == "" {
		return g
	}
	for _, pair := range strings.Split(r.Entries, ",") {
		id, row, _ := strings.Cut(pair, "@")
		g.Entries = append(g.Entries, rowEntry{ClientID: id, RowID: row})
	}
	return g
}

// rowFixture is a store whose clients declare row IDs (RowID): tools are their children (ChildOf,
// Cascade), grants name them by ID (References, SetNull) and notes name them through an index
// (ReferencesByIndex, Cascade).
type rowFixture struct {
	db         *gorm.DB
	s          *Store
	clients    *Collection[rowClient]
	tools      *Collection[rowTool]
	grants     *Collection[rowGrant]
	notes      *Collection[rowNote]
	grantReads atomic.Int32           // calls to the grants ByID read
	grantHook  atomic.Pointer[func()] // runs inside the grants ByID read, after the query
}

// newRowFixture registers clients, tools, grants and notes over a fresh database and loads it:
// client c1 on row 7 with tool k1 and note n1, client c2 on row 3 with tool k2, and grants h1 of
// c1's row 7 and c2's row 3, h2 of a row 8 of c1, and h3 of c2's row 3.
func newRowFixture(t *testing.T) *rowFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&rowClientRow{}, &rowToolRow{}, &rowGrantRow{}, &rowNoteRow{}); err != nil {
		t.Fatal(err)
	}
	f := &rowFixture{db: db, s: newStore()}
	t.Cleanup(f.s.Close)
	if f.clients, err = f.s.Register(Kind("client"), nil,
		rowLoader(func(c *rowClient) string { return c.ID }, func(r rowClientRow) *rowClient { return &rowClient{ID: r.ID, RowID: r.RowID} }, nil),
		RowID(func(c *rowClient) string { return c.RowID }),
	); err != nil {
		t.Fatal(err)
	}
	buildTool := func(r rowToolRow) *rowTool { return &rowTool{ID: r.ID, ClientID: r.ClientID} }
	toolsOf := func(ctx context.Context, db *gorm.DB, clientIDs []string) ([]*rowTool, error) {
		var found []rowToolRow
		if err := db.WithContext(ctx).Where("client_id IN ?", clientIDs).Find(&found).Error; err != nil {
			return nil, err
		}
		out := make([]*rowTool, 0, len(found))
		for _, r := range found {
			out = append(out, buildTool(r))
		}
		return out, nil
	}
	if f.tools, err = f.s.Register(Kind("tool"), []Kind{"client"},
		rowLoader(func(k *rowTool) string { return k.ID }, buildTool, nil),
		ChildOf(Kind("client"), func(k *rowTool) string { return k.ClientID }, toolsOf, Cascade),
	); err != nil {
		t.Fatal(err)
	}
	grantClients := func(g *rowGrant) []string {
		out := make([]string, 0, len(g.Entries))
		for _, e := range g.Entries {
			out = append(out, e.ClientID)
		}
		return out
	}
	grantLoader := rowLoader(func(g *rowGrant) string { return g.ID }, buildRowGrant, func() error {
		f.grantReads.Add(1)
		return nil
	})
	if f.grants, err = f.s.Register(Kind("grant"), []Kind{"client"}, afterRead(grantLoader, &f.grantHook),
		References(Kind("client"), grantClients, SetNull),
	); err != nil {
		t.Fatal(err)
	}
	if f.notes, err = f.s.Register(Kind("row_note"), []Kind{"client"},
		rowLoader(func(n *rowNote) string { return n.ID }, func(r rowNoteRow) *rowNote { return &rowNote{ID: r.ID, ClientID: r.ClientID} }, nil),
		MultiIndex("by_client", func(n *rowNote) []string { return []string{n.ClientID} }),
		ReferencesByIndex[rowNote](Kind("client"), "by_client", nil, Cascade),
	); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, db, []rowClientRow{{ID: "c1", RowID: "7"}, {ID: "c2", RowID: "3"}})
	mustCreate(t, db, []rowToolRow{{ID: "k1", ClientID: "c1"}, {ID: "k2", ClientID: "c2"}})
	mustCreate(t, db, []rowGrantRow{{ID: "h1", Entries: "c1@7,c2@3"}, {ID: "h2", Entries: "c1@8"}, {ID: "h3", Entries: "c2@3"}})
	mustCreate(t, db, &rowNoteRow{ID: "n1", ClientID: "c1"})
	if err := f.s.LoadAll(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	f.grantReads.Store(0)
	return f
}

// entriesOf returns grant id's entries as id@row pairs, and whether the grant is held.
func (f *rowFixture) entriesOf(id string) (string, bool) {
	g, ok := f.grants.Get(id)
	if !ok {
		return "", false
	}
	pairs := make([]string, 0, len(g.Entries))
	for _, e := range g.Entries {
		pairs = append(pairs, e.ClientID+"@"+e.RowID)
	}
	return strings.Join(pairs, ","), true
}

// TestARefreshThatReadsARecordOnItsOwnRowReadsNoRecordNamingIt refreshes a client whose row ID did
// not change: no grant naming it is read.
func TestARefreshThatReadsARecordOnItsOwnRowReadsNoRecordNamingIt(t *testing.T) {
	f := newRowFixture(t)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "client", ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if n := f.grantReads.Load(); n != 0 {
		t.Fatalf("grant reads = %d, want none", n)
	}
}

// TestARefreshThatReadsARecordOnAnotherRowReadsTheRecordsNamingItAgain refreshes a client whose row
// was deleted and created again under the same ID, after memory already read a note created for the
// new client: the records naming the client are read again, so a grant of the old row loses it, a
// grant of the new row stays, the note of the old client goes, the note of the new one stays (it
// names the client by ID alone, like the old one), and the client's tools are read again under the
// new row.
func TestARefreshThatReadsARecordOnAnotherRowReadsTheRecordsNamingItAgain(t *testing.T) {
	ctx := context.Background()
	f := newRowFixture(t)
	if err := f.db.Model(&rowClientRow{}).Where("id = ?", "c1").Update("row_id", "8").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&rowToolRow{ID: "k1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&rowNoteRow{ID: "n1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&rowGrantRow{}).Where("id = ?", "h1").Update("entries", "c2@3").Error; err != nil {
		t.Fatal(err)
	}
	mustCreate(t, f.db, &rowToolRow{ID: "k3", ClientID: "c1"})
	mustCreate(t, f.db, &rowNoteRow{ID: "n2", ClientID: "c1"})
	if err := f.s.Refresh(ctx, []Ref{{Kind: "row_note", ID: "n2"}}); err != nil {
		t.Fatal(err)
	}

	if err := f.s.Refresh(ctx, []Ref{{Kind: "client", ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if c, ok := f.clients.Get("c1"); !ok || c.RowID != "8" {
		t.Fatalf("c1 = %+v, %v; want the record on row 8", c, ok)
	}
	if entries, _ := f.entriesOf("h1"); entries != "c2@3" {
		t.Fatalf("h1 = %q, want its grant of c1's old row 7 gone", entries)
	}
	if entries, _ := f.entriesOf("h2"); entries != "c1@8" {
		t.Fatalf("h2 = %q, want its grant of c1's new row 8 kept", entries)
	}
	if _, ok := f.notes.Get("n1"); ok {
		t.Fatal("n1, the old client's note, is still held")
	}
	if _, ok := f.notes.Get("n2"); !ok {
		t.Fatal("n2, the note of the client created again, was removed")
	}
	if _, ok := f.tools.Get("k1"); ok {
		t.Fatal("k1, the old row's tool, is still held")
	}
	if k, ok := f.tools.Get("k3"); !ok || k.ClientID != "c1" {
		t.Fatalf("k3 = %+v, %v; want the new row's tool read under c1", k, ok)
	}
}

// TestARefreshThatReadsARecordMemoryDoesNotHoldReadsTheRecordsNamingItAgain refreshes a client memory
// holds no record of while a grant still names its old row: once after the client was removed and the
// read of the grants naming it failed, and once when memory never read the client. The grant is read
// again both times, so the old row's entry goes.
func TestARefreshThatReadsARecordMemoryDoesNotHoldReadsTheRecordsNamingItAgain(t *testing.T) {
	ctx := context.Background()
	recreate := func(t *testing.T, f *rowFixture, id string) {
		t.Helper()
		mustCreate(t, f.db, &rowClientRow{ID: id, RowID: "8"})
		if err := f.s.Refresh(ctx, []Ref{{Kind: "client", ID: id}}); err != nil {
			t.Fatal(err)
		}
		if c, ok := f.clients.Get(id); !ok || c.RowID != "8" {
			t.Fatalf("%s = %+v, %v; want the record on row 8", id, c, ok)
		}
	}
	t.Run("the read after its removal failed", func(t *testing.T) {
		f := newRowFixture(t)
		if err := f.db.Delete(&rowClientRow{ID: "c1"}).Error; err != nil {
			t.Fatal(err)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := f.s.Refresh(cancelled, []Ref{{Kind: "client", ID: "c1", Remove: true}}); err == nil {
			t.Fatal("the removal reported no failed read")
		}
		if entries, _ := f.entriesOf("h1"); !strings.Contains(entries, "c1@7") {
			t.Fatalf("h1 = %q, want it as it was before the failed read", entries)
		}
		if err := f.db.Model(&rowGrantRow{}).Where("id = ?", "h1").Update("entries", "c2@3").Error; err != nil {
			t.Fatal(err)
		}
		recreate(t, f, "c1")
		if entries, _ := f.entriesOf("h1"); entries != "c2@3" {
			t.Fatalf("h1 = %q, want its grant of c1's old row 7 gone", entries)
		}
	})
	t.Run("memory never read it", func(t *testing.T) {
		f := newRowFixture(t)
		mustCreate(t, f.db, &rowGrantRow{ID: "h9", Entries: "c9@7"})
		if err := f.s.Refresh(ctx, []Ref{{Kind: "grant", ID: "h9"}}); err != nil {
			t.Fatal(err)
		}
		if err := f.db.Model(&rowGrantRow{}).Where("id = ?", "h9").Update("entries", "").Error; err != nil {
			t.Fatal(err)
		}
		recreate(t, f, "c9")
		if entries, ok := f.entriesOf("h9"); !ok || entries != "" {
			t.Fatalf("h9 = %q, %v; want it with no entry, as its row is", entries, ok)
		}
	})
}

// TestALoadReadsTheKindsWithRowIDsBeforeTheRecordsNamingThem deletes a client and creates it again
// under its ID while a store loads, right after the load read the grant naming the client. The next
// refresh of the client finds its row replaced and reads the grant again. The clients' read waits a
// while for the grants', so a load that starts both together reads the new client beside the old grant.
func TestALoadReadsTheKindsWithRowIDsBeforeTheRecordsNamingThem(t *testing.T) {
	ctx := context.Background()
	db := newRowFixture(t).db
	s := newStore()
	t.Cleanup(s.Close)
	recreated := make(chan struct{})
	clientLoader := rowLoader(func(c *rowClient) string { return c.ID }, func(r rowClientRow) *rowClient { return &rowClient{ID: r.ID, RowID: r.RowID} }, nil)
	readClients := clientLoader.Page
	clientLoader.Page = func(ctx context.Context, db *gorm.DB, after string, limit int) ([]*rowClient, string, error) {
		select {
		case <-recreated:
		case <-time.After(200 * time.Millisecond):
		}
		return readClients(ctx, db, after, limit)
	}
	if _, err := s.Register(Kind("client"), nil, clientLoader, RowID(func(c *rowClient) string { return c.RowID })); err != nil {
		t.Fatal(err)
	}
	grantLoader := rowLoader(func(g *rowGrant) string { return g.ID }, buildRowGrant, nil)
	readGrants := grantLoader.Page
	grantLoader.Page = func(ctx context.Context, db *gorm.DB, after string, limit int) ([]*rowGrant, string, error) {
		recs, next, err := readGrants(ctx, db, after, limit)
		if err != nil {
			return nil, "", err
		}
		defer close(recreated)
		if err := db.Model(&rowClientRow{}).Where("id = ?", "c1").Update("row_id", "8").Error; err != nil {
			return nil, "", err
		}
		return recs, next, db.Model(&rowGrantRow{}).Where("id = ?", "h1").Update("entries", "c2@3").Error
	}
	grants, err := s.Register(Kind("grant"), []Kind{"client"}, grantLoader, References(Kind("client"), func(g *rowGrant) []string {
		out := make([]string, 0, len(g.Entries))
		for _, e := range g.Entries {
			out = append(out, e.ClientID)
		}
		return out
	}, SetNull))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LoadAll(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx, []Ref{{Kind: "client", ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if h1, ok := grants.Get("h1"); !ok || len(h1.Entries) != 1 || h1.Entries[0].ClientID != "c2" {
		t.Fatalf("h1 = %+v, %v; want its grant of c1's old row 7 gone", h1, ok)
	}
}

// TestTheRecordsNamingARecordCreatedAgainAreReadAgainAsLoadsOfTheirOwn refreshes a client whose
// row was deleted and created again under the same ID: the grants and notes its References links
// find are read again, each link's batch a load of its own for the hooks, with a BeforeLoad that
// has the batch as its scope and an AfterLoad with the batch once the refresh publishes. The first
// pass reaches records outside its record locks and publishes nothing, so its batches hear no
// AfterLoad, and the pass that runs again reads them with BeforeLoad calls of their own.
func TestTheRecordsNamingARecordCreatedAgainAreReadAgainAsLoadsOfTheirOwn(t *testing.T) {
	f := newRowFixture(t)
	h := &recordingHook{}
	f.s.hooks = []Hook{h}
	if err := f.db.Model(&rowClientRow{}).Where("id = ?", "c1").Update("row_id", "8").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "client", ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, h,
		beforeLoadCall(1, scopeOf(readRef("client", "c1"))),
		beforeLoadCall(2, scopeOf(readRef("grant", "h1"), readRef("grant", "h2"))),
		beforeLoadCall(3, scopeOf(readRef("row_note", "n1"))),
		beforeLoadCall(4, scopeOf(readRef("grant", "h1"), readRef("grant", "h2"))),
		beforeLoadCall(5, scopeOf(readRef("row_note", "n1"))),
		afterLoadCall(1, readRef("client", "c1"), readRef("grant", "h1"), readRef("grant", "h2"), readRef("row_note", "n1"), readRef("tool", "k1")),
		afterLoadCall(4, readRef("grant", "h1"), readRef("grant", "h2")),
		afterLoadCall(5, readRef("row_note", "n1")),
	)
}

// TestARefreshThatReadBeforeARecordWasCreatedAgainReadsAgain reads a grant of a client's old row,
// holds that read while the client is deleted, created again and refreshed on its new row, and then
// lets it go: the grant is read again, so the old row's entry does not come back.
func TestARefreshThatReadBeforeARecordWasCreatedAgainReadsAgain(t *testing.T) {
	ctx := context.Background()
	f := newRowFixture(t)
	mustCreate(t, f.db, &rowGrantRow{ID: "h9", Entries: "c1@7"})
	queried, release := holdFirstRead(t, &f.grantHook)
	inFlight := make(chan error, 1)
	go func() { inFlight <- f.s.Refresh(ctx, []Ref{{Kind: "grant", ID: "h9"}}) }()
	waitStarted(t, queried, inFlight)
	if err := f.db.Model(&rowClientRow{}).Where("id = ?", "c1").Update("row_id", "8").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&rowGrantRow{}).Where("id = ?", "h9").Update("entries", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refresh(ctx, []Ref{{Kind: "client", ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	release()
	waitRefreshes(t, inFlight, 1)
	if entries, ok := f.entriesOf("h9"); !ok || entries != "" {
		t.Fatalf("h9 = %q, %v; want it with no entry, as its row is", entries, ok)
	}
}

// lampParentRow, lampRow and bulbRow are the schema of a record with parents of two kinds: a lamp
// has a lender and a room, both rows of one table, and a bulb belongs to its lamp. A refresh follows
// the lender first, as kinds are followed in name order.
type lampParentRow struct {
	ID string `gorm:"primaryKey"`
}

type lampRow struct {
	ID       string `gorm:"primaryKey"`
	RoomID   string
	LenderID string
}

type bulbRow struct {
	ID     string `gorm:"primaryKey"`
	LampID string
}

// lampFixture is a store with lamps under their lenders and rooms, and bulbs under their lamps.
type lampFixture struct {
	db    *gorm.DB
	s     *Store
	lamps *Collection[lampRow]
	bulbs *Collection[bulbRow]
}

// newLampFixture registers lenders, rooms, lamps and bulbs, linking a lamp to its lender and its
// room with the given options, and loads lamp l1 of room r1 and lender e1 with its bulb b1.
func newLampFixture(t *testing.T, links ...Option[lampRow]) *lampFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&lampParentRow{}, &lampRow{}, &bulbRow{}); err != nil {
		t.Fatal(err)
	}
	f := &lampFixture{db: db, s: newStore()}
	t.Cleanup(f.s.Close)
	for _, kind := range []Kind{"lender", "room"} {
		if _, err := f.s.Register(kind, nil, rowLoader(func(r *lampParentRow) string { return r.ID }, func(r lampParentRow) *lampParentRow { return &r }, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if f.lamps, err = f.s.Register(Kind("lamp"), []Kind{"lender", "room"},
		rowLoader(func(r *lampRow) string { return r.ID }, func(r lampRow) *lampRow { return &r }, nil), links...); err != nil {
		t.Fatal(err)
	}
	if f.bulbs, err = f.s.Register(Kind("bulb"), []Kind{"lamp"},
		rowLoader(func(r *bulbRow) string { return r.ID }, func(r bulbRow) *bulbRow { return &r }, nil),
		References(Kind("lamp"), func(b *bulbRow) []string { return []string{b.LampID} }, Cascade)); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, db, []lampParentRow{{ID: "r1"}, {ID: "e1"}})
	mustCreate(t, db, &lampRow{ID: "l1", RoomID: "r1", LenderID: "e1"})
	mustCreate(t, db, &bulbRow{ID: "b1", LampID: "l1"})
	if err := f.s.LoadAll(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return f
}

// lampsWhere reads the lamps whose column names any of the given parents, running before, when
// set, ahead of the query.
func lampsWhere(column string, before func()) func(context.Context, *gorm.DB, []string) ([]*lampRow, error) {
	return func(ctx context.Context, db *gorm.DB, ids []string) ([]*lampRow, error) {
		if before != nil {
			before()
		}
		var found []*lampRow
		err := db.WithContext(ctx).Where(column+" IN ?", ids).Find(&found).Error
		return found, err
	}
}

// TestAChildThatMovedToAParentOfAnotherKindStays takes a lamp out of its room, leaving its lender,
// both parents it would go with, and refreshes both in one call: the lender's read finds the lamp,
// and the room no longer listing it does not drop it.
func TestAChildThatMovedToAParentOfAnotherKindStays(t *testing.T) {
	f := newLampFixture(t,
		ChildOf(Kind("lender"), func(l *lampRow) string { return l.LenderID }, lampsWhere("lender_id", nil), Cascade),
		ChildOf(Kind("room"), func(l *lampRow) string { return l.RoomID }, lampsWhere("room_id", nil), Cascade))
	if err := f.db.Model(&lampRow{ID: "l1"}).Update("room_id", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "lender", ID: "e1"}, {Kind: "room", ID: "r1"}}); err != nil {
		t.Fatal(err)
	}
	if l, ok := f.lamps.Get("l1"); !ok || l.RoomID != "" || l.LenderID != "e1" {
		t.Fatalf("l1 = %+v, held %t, want it held under e1 alone", l, ok)
	}
	if _, ok := f.bulbs.Get("b1"); !ok {
		t.Fatal("b1 went though its lamp stays")
	}
}

// TestAChildWhoseRowGoesBetweenItsParentsReadsIsRemoved refreshes a lamp's lender and room in one
// call, with the lamp's row deleted after the lender's read found it and before the room's: the
// room's read of the lamp it no longer lists finds the row gone, so the lamp goes, and its bulb with
// it, rather than being published as the lender's read found it.
func TestAChildWhoseRowGoesBetweenItsParentsReadsIsRemoved(t *testing.T) {
	var db atomic.Pointer[gorm.DB]
	var once sync.Once
	deleteLamp := func() {
		once.Do(func() {
			for _, row := range []any{&bulbRow{ID: "b1"}, &lampRow{ID: "l1"}} {
				if err := db.Load().Delete(row).Error; err != nil {
					t.Error(err)
				}
			}
		})
	}
	f := newLampFixture(t,
		ChildOf(Kind("lender"), func(l *lampRow) string { return l.LenderID }, lampsWhere("lender_id", nil), Cascade),
		ChildOf(Kind("room"), func(l *lampRow) string { return l.RoomID }, lampsWhere("room_id", deleteLamp), Cascade))
	db.Store(f.db)
	if err := f.s.Refresh(context.Background(), []Ref{{Kind: "lender", ID: "e1"}, {Kind: "room", ID: "r1"}}); err != nil {
		t.Fatal(err)
	}
	if l, ok := f.lamps.Get("l1"); ok {
		t.Fatalf("l1 = %+v, want it gone, as its row is", l)
	}
	if b, ok := f.bulbs.Get("b1"); ok {
		t.Fatalf("b1 = %+v, want it gone with its lamp", b)
	}
}
