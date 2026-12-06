package livestore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	byID := holders.ByID
	holders.ByID = func(ctx context.Context, db *gorm.DB, ids []string) ([]*refHolder, error) {
		recs, err := byID(ctx, db, ids)
		if h := f.holderHook.Load(); h != nil {
			(*h)()
		}
		return recs, err
	}
	if f.holders, err = f.s.Register(Kind("holder"), []Kind{"target"}, holders,
		References(Kind("target"), func(h *refHolder) []string { return h.Targets }, SetNull),
	); err != nil {
		t.Fatal(err)
	}
	notes := rowLoader(noteID, buildNote, func() error {
		f.noteReads.Add(1)
		return nil
	})
	if f.notes, err = f.s.Register(Kind("note"), []Kind{"target"}, notes,
		MultiIndex("by_target", func(n *refNote) []string { return []string{n.TargetID} }),
		ReferencesByIndex[refNote](Kind("target"), "by_target", nil, Cascade),
	); err != nil {
		t.Fatal(err)
	}
	if f.members, err = f.s.Register(Kind("member"), []Kind{"target"},
		rowLoader(func(m *refMember) string { return m.ID }, func(r refMemberRow) *refMember { return &refMember{ID: r.ID, Part: refParts[r.PartID]} }, nil),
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
