package livestore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// ownersOfValue indexes an entry under each comma-separated owner its value names.
func ownersOfValue(_ string, v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// ownedKeys lists the keys tb's owner index holds under owner, sorted.
func ownedKeys(tb *Table[string, string], owner string) []string {
	var keys []string
	for i := range tb.shards {
		sh := &tb.shards[i]
		sh.mu.RLock()
		for k := range sh.owned[owner] {
			keys = append(keys, k)
		}
		sh.mu.RUnlock()
	}
	slices.Sort(keys)
	return keys
}

// indexedOwners counts the owners tb's owner index holds anything for.
func indexedOwners(tb *Table[string, string]) int {
	n := 0
	for i := range tb.shards {
		sh := &tb.shards[i]
		sh.mu.RLock()
		n += len(sh.owned)
		sh.mu.RUnlock()
	}
	return n
}

// TestDeleteOwnerDropsTheEntriesHeldForOneOwner checks that DeleteOwner removes every entry indexed
// under the owner, expired ones included, and nothing else; that the delete observer hears each
// removed key; that an entry rewritten for another owner leaves the old one; and that every other
// way out of the table (Delete, GetAndDelete, DeleteIfNewer, the sweep, Flush) leaves the index.
func TestDeleteOwnerDropsTheEntriesHeldForOneOwner(t *testing.T) {
	clock := setClock(t, time.Unix(1_000_000, 0))
	s := newStore()
	defer s.Close()
	tb, err := s.NewTable[string, string](context.Background(), "owned", OwnedBy(ownersOfValue), WithWriteTimes())
	if err != nil {
		t.Fatal(err)
	}
	var deleted []string
	tb.OnDelete(func(k string, _ int64) { deleted = append(deleted, k) })

	tb.Put("tok-1", "alice")
	tb.PutWithTTL("tok-2", "alice,team", time.Second)
	tb.Put("tok-3", "bob")
	tb.Put("tok-4", "bob")
	tb.Put("tok-4", "alice") // rewritten for another owner
	*clock = clock.Add(time.Minute)

	if got := ownedKeys(tb, "bob"); !slices.Equal(got, []string{"tok-3"}) {
		t.Fatalf("bob holds %v, want only tok-3: a rewrite moves the key to its new owners", got)
	}
	if n := tb.DeleteOwner("alice"); n != 3 {
		t.Fatalf("DeleteOwner(alice) removed %d entries, want 3 (tok-2 expired, still removed)", n)
	}
	slices.Sort(deleted)
	if !slices.Equal(deleted, []string{"tok-1", "tok-2", "tok-4"}) {
		t.Fatalf("the delete observer heard %v", deleted)
	}
	if _, ok := tb.Get("tok-3"); !ok {
		t.Fatal("another owner's entry must stay")
	}
	if got := ownedKeys(tb, "team"); len(got) != 0 {
		t.Fatalf("a removed entry stays indexed under its other owner: %v", got)
	}
	if n := tb.DeleteOwner("alice"); n != 0 {
		t.Fatalf("a second DeleteOwner removed %d entries", n)
	}

	tb.Put("tok-5", "carol")
	tb.Put("tok-6", "carol")
	tb.Put("tok-7", "carol")
	tb.PutWithTTL("tok-8", "carol", time.Second)
	tb.Delete("tok-3")
	tb.Delete("tok-5")
	tb.GetAndDelete("tok-6")
	tb.DeleteIfNewer("tok-7", clock.UnixNano())
	*clock = clock.Add(time.Minute)
	tb.sweep(now().UnixNano())
	if n := indexedOwners(tb); n != 0 {
		t.Fatalf("the index holds %d owners after every entry left the table", n)
	}
	tb.Put("tok-9", "dave")
	tb.Flush()
	if n := indexedOwners(tb); n != 0 {
		t.Fatalf("the index holds %d owners after Flush", n)
	}
}

// TestStoreDeleteOwnerReachesEveryOwnedTable checks that Store.DeleteOwner clears the owner's entries
// from every table created OwnedBy, whatever their key and value types, and that a table without
// OwnedBy keeps its entries.
func TestStoreDeleteOwnerReachesEveryOwnedTable(t *testing.T) {
	s := newStore()
	defer s.Close()
	ctx := context.Background()
	tokens, err := s.NewTable[string, string](ctx, "tokens", OwnedBy(ownersOfValue))
	if err != nil {
		t.Fatal(err)
	}
	type grant struct{ owner string }
	grants, err := s.NewTable[int, grant](ctx, "grants", OwnedBy(func(_ int, g grant) []string { return []string{g.owner} }))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.NewTable[string, string](ctx, "plain")
	if err != nil {
		t.Fatal(err)
	}
	tokens.Put("tok-1", "alice")
	grants.Put(7, grant{owner: "alice"})
	grants.Put(8, grant{owner: "bob"})
	plain.Put("alice", "alice")

	if n := s.DeleteOwner("alice"); n != 2 {
		t.Fatalf("Store.DeleteOwner removed %d entries, want 2", n)
	}
	if _, ok := tokens.Get("tok-1"); ok {
		t.Fatal("the token held for the owner must go")
	}
	if _, ok := grants.Get(7); ok {
		t.Fatal("the grant held for the owner must go")
	}
	if _, ok := grants.Get(8); !ok {
		t.Fatal("another owner's grant must stay")
	}
	if _, ok := plain.Get("alice"); !ok {
		t.Fatal("a table without OwnedBy indexes no owners and keeps its entries")
	}
}

// TestOwnedByNeedsTheTablesTypes checks that a table refuses an OwnedBy function of other key or
// value types at creation, naming the table.
func TestOwnedByNeedsTheTablesTypes(t *testing.T) {
	s := newStore()
	defer s.Close()
	_, err := s.NewTable[string, int](context.Background(), "mismatched", OwnedBy(ownersOfValue))
	if err == nil || !strings.Contains(err.Error(), `"mismatched"`) {
		t.Fatalf("NewTable = %v, want a refusal naming the table", err)
	}
}
