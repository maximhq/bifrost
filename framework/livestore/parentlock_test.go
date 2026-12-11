package livestore

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm/clause"
)

// holdFirstRead sets hook, which a loader runs after its query, to make the first read that runs it
// wait until release is called, and returns a channel closed once that read has queried. Later reads
// run straight through.
func holdFirstRead(t *testing.T, hook *atomic.Pointer[func()]) (queried <-chan struct{}, release func()) {
	t.Helper()
	done := make(chan struct{})
	gate, release := newGate(t)
	var reads atomic.Int32
	wait := func() {
		if reads.Add(1) == 1 {
			close(done)
			<-gate
		}
	}
	hook.Store(&wait)
	return done, release
}

// requireDistinctStripes fails the test when two of refs share a record lock stripe: the test waits
// on or holds each one's lock on its own, which a shared stripe would turn into a deadlock.
func requireDistinctStripes(t *testing.T, refs ...Ref) {
	t.Helper()
	seen := make(map[int]Ref, len(refs))
	for _, r := range refs {
		i := recordStripe(r.Kind, r.ID)
		if other, ok := seen[i]; ok {
			t.Fatalf("%s/%s and %s/%s share lock stripe %d", other.Kind, other.ID, r.Kind, r.ID, i)
		}
		seen[i] = r
	}
}

// holdRecordLock takes the record lock of r, as a refresh of r would, and returns the release,
// which is also a cleanup, so a test that fails while holding it never leaves a refresh waiting.
func holdRecordLock(t *testing.T, s *Store, r Ref) (release func()) {
	t.Helper()
	unlock := s.lockRecords([]Ref{r})
	var once sync.Once
	release = func() { once.Do(unlock) }
	t.Cleanup(release)
	return release
}

// TestAChildReadBeforeItsParentIsRemovedFollowsTheRemoval checks a new child's refresh against its
// parent's removal: the child's row is read while the parent is still there, the parent's row is
// then deleted and its record removed, and the child's refresh publishes after. Published as read,
// a Cascade child would outlive its parent, and a SetNull child would name a removed record until
// its next refresh. The child's refresh holds the lock of the parent its record names from its read
// to its publish, so it reads the row again once it holds that lock: the Cascade child is not
// published, and the SetNull child is published with the reference cleared.
func TestAChildReadBeforeItsParentIsRemovedFollowsTheRemoval(t *testing.T) {
	ctx := context.Background()
	owner := "o1"
	for _, tc := range []struct {
		name   string
		child  itemRow
		parent Ref
		// locked are the records the parent's removal locks; none may share the child's stripe, or
		// the removal would wait for the child's held read.
		locked []Ref
		// remove deletes the parent's row as the database's foreign keys would.
		remove []string
		check  func(t *testing.T, f *fixture)
	}{
		{
			name:   "Cascade",
			child:  itemRow{ID: "i9", GroupID: "g3", Label: "l9"},
			parent: Ref{Kind: "group", ID: "g3"},
			locked: []Ref{{Kind: "group", ID: "g3"}},
			remove: []string{"DELETE FROM items WHERE group_id = 'g3'", "DELETE FROM groups WHERE id = 'g3'"},
			check: func(t *testing.T, f *fixture) {
				if it, ok := f.items.Get("i9"); ok {
					t.Fatalf("i9 = %+v; a child read before its parent's removal was published under the removed parent", it)
				}
			},
		},
		{
			name:   "SetNull",
			child:  itemRow{ID: "i8", GroupID: "g2", OwnerID: &owner, Label: "l8"},
			parent: Ref{Kind: "owner", ID: "o1"},
			locked: []Ref{{Kind: "owner", ID: "o1"}, {Kind: "item", ID: "i1"}, {Kind: "group", ID: "g1"}},
			remove: []string{"UPDATE items SET owner_id = NULL WHERE owner_id = 'o1'", "DELETE FROM owners WHERE id = 'o1'"},
			check: func(t *testing.T, f *fixture) {
				if it, ok := f.items.Get("i8"); !ok || it.OwnerID != "" || it.GroupID != "g2" {
					t.Fatalf("i8 = %+v, %v; want it kept under g2 with the removed owner cleared", it, ok)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireDistinctStripes(t, append([]Ref{{Kind: "item", ID: tc.child.ID}}, tc.locked...)...)
			f := newFixture(t)
			f.seed(t)
			f.load(t)
			f.mustExec(t, f.db.Create(&tc.child))
			queried, release := holdFirstRead(t, &f.itemHook)

			child := make(chan error, 1)
			go func() { child <- f.s.Refresh(ctx, []Ref{{Kind: "item", ID: tc.child.ID}}) }()
			waitStarted(t, queried, child)
			execAll(t, f.db, tc.remove...)
			removed := make(chan error, 1)
			go func() {
				removed <- f.s.Refresh(ctx, []Ref{{Kind: tc.parent.Kind, ID: tc.parent.ID, Remove: true}})
			}()
			waitRefreshes(t, removed, 1)
			release()
			waitRefreshes(t, child, 1)
			tc.check(t, f)
		})
	}
}

// TestARemovalLocksAChildPublishedWhileItWaited checks that a removal holds the lock of every
// record it removes, a child published under the removed record after the removal listed the
// records to lock included: it walks the children again once it holds its locks, and when one is
// outside them it takes that lock too before it publishes, so it never removes a record whose lock
// another caller holds.
func TestARemovalLocksAChildPublishedWhileItWaited(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.seed(t)
	f.load(t)
	parent, held, late := Ref{Kind: "group", ID: "g2"}, Ref{Kind: "item", ID: "i3"}, Ref{Kind: "item", ID: "i9"}
	requireDistinctStripes(t, parent, held, late)

	releaseParent := holdRecordLock(t, f.s, parent)
	f.idOf.Store(0)
	errs := make(chan error, 1)
	go func() { errs <- f.s.Refresh(ctx, []Ref{{Kind: parent.Kind, ID: parent.ID, Remove: true}}) }()
	// g2's one child is held in the parent index under its record, so listing g2's children reads
	// i3's ID: once it has, the removal has its list and waits for g2's lock.
	deadline := time.Now().Add(10 * time.Second)
	for f.idOf.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the removal to list the children it locks")
		}
		time.Sleep(time.Millisecond)
	}
	p := newPlan()
	p.upsert(late.Kind, late.ID, &item{ID: late.ID, GroupID: parent.ID, Label: "l9"})
	if conflicts := f.s.publish(ctx, p); len(conflicts) > 0 {
		t.Fatal(conflicts[0])
	}
	releaseLate := holdRecordLock(t, f.s, late)
	releaseParent()
	select {
	case err := <-errs:
		t.Fatalf("the removal returned (%v) while another caller held the lock of i9, a child it removes", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseLate()
	waitRefreshes(t, errs, 1)
	for _, r := range []Ref{held, late} {
		if it, ok := f.items.Get(r.ID); ok {
			t.Fatalf("%s = %+v; want it removed with its parent", r.ID, it)
		}
	}
}

// BenchmarkRefreshOfAProviderKey measures the refresh a provider key write makes: of a new key,
// which names a provider its record's lock set did not cover, and of a held key, whose provider
// memory already names.
func BenchmarkRefreshOfAProviderKey(b *testing.B) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(b.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = cs.Close(ctx) })
	db := cs.DB()
	provider := &tables.TableProvider{Name: "openai"}
	if err := db.Omit(clause.Associations).Create(provider).Error; err != nil {
		b.Fatal(err)
	}
	var keys atomic.Int64
	addKey := func(b *testing.B) string {
		b.Helper()
		id := fmt.Sprintf("key-%d", keys.Add(1))
		row := &tables.TableKey{Name: id, KeyID: id, ProviderID: provider.ID, Provider: provider.Name, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}}
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			b.Fatal(err)
		}
		return id
	}
	s, err := New()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(s.Close)
	if err := s.LoadAll(ctx, db); err != nil {
		b.Fatal(err)
	}
	refresh := func(b *testing.B, id string) {
		b.Helper()
		if err := s.Refresh(ctx, []Ref{{Kind: KindProviderKey, ID: id}}); err != nil {
			b.Fatal(err)
		}
	}

	// Each new key is deleted again outside the timer, so every refresh finds the provider holding
	// the same keys.
	b.Run("new key", func(b *testing.B) {
		for range b.N {
			b.StopTimer()
			id := addKey(b)
			b.StartTimer()
			refresh(b, id)
			b.StopTimer()
			if err := db.Where("key_id = ?", id).Delete(&tables.TableKey{}).Error; err != nil {
				b.Fatal(err)
			}
			if err := s.Refresh(ctx, []Ref{{Kind: KindProviderKey, ID: id, Remove: true}}); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})
	b.Run("held key", func(b *testing.B) {
		id := addKey(b)
		refresh(b, id)
		for b.Loop() {
			refresh(b, id)
		}
	})
}
