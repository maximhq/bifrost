package livestore

import "fmt"

// OwnedBy makes the table index each entry under the owners owners returns for its key and value,
// so DeleteOwner drops every entry held for one owner without a scan: a token keyed by
// itself is cleared when the caller it was issued to goes. owners runs under the entry's lock on
// every write and delete, so it must be fast and pure: the same key and value always give the same
// owners. Store.DeleteOwner reaches every table created OwnedBy, so an owner names what it is
// (EncodeKey("vk", id), not the bare ID), and two tables index the same owner only when the same
// removal clears both.
func OwnedBy[K comparable, V any](owners func(K, V) []string) TableOption {
	return tableOptionFunc(func(o *tableOptions) { o.owners = owners })
}

// bindOwners returns a table's OwnedBy function for its key and value types, nil when it was
// created without one, and names the table when the function takes other types.
func bindOwners[K comparable, V any](name string, owners any) (func(K, V) []string, error) {
	if owners == nil {
		return nil, nil
	}
	fn, ok := owners.(func(K, V) []string)
	if !ok {
		return nil, fmt.Errorf("livestore: table %q: OwnedBy takes %T, not a function of the table's key and value types", name, owners)
	}
	return fn, nil
}

// DeleteOwner removes every entry held for owner, expired or not, and reports how many it removed.
// The delete observer hears each removed key, as it hears Delete, so a table others follow tells
// them. A table created without OwnedBy indexes no owners and removes nothing.
func (t *Table[K, V]) DeleteOwner(owner string) int {
	if t.owners == nil {
		return 0
	}
	fn := t.onDelete.Load()
	var at int64
	if fn != nil {
		at = now().UnixNano()
	}
	removed := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		held := sh.owned[owner]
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

// reindexLocked moves k in sh's owner index from the owners of the entry it holds, if any, to the
// owners of v, the value about to replace it. The caller holds sh.mu.
func (t *Table[K, V]) reindexLocked(sh *tableShard[K, V], k K, v V) {
	t.unindexLocked(sh, k)
	for _, owner := range t.owners(k, v) {
		keys := sh.owned[owner]
		if keys == nil {
			if sh.owned == nil {
				sh.owned = make(map[string]map[K]struct{})
			}
			keys = make(map[K]struct{})
			sh.owned[owner] = keys
		}
		keys[k] = struct{}{}
	}
}

// unindexLocked takes k out of sh's owner index, if the shard holds an entry under it. The caller
// holds sh.mu.
func (t *Table[K, V]) unindexLocked(sh *tableShard[K, V], k K) {
	if old, had := sh.get(k); had {
		t.unindexValueLocked(sh, k, old.v)
	}
}

// unindexValueLocked takes k, whose entry holds v, out of sh's owner index under each owner of v,
// dropping an owner no key is held for any more. A table without OwnedBy has no index. The caller
// holds sh.mu.
func (t *Table[K, V]) unindexValueLocked(sh *tableShard[K, V], k K, v V) {
	if t.owners == nil {
		return
	}
	for _, owner := range t.owners(k, v) {
		keys := sh.owned[owner]
		delete(keys, k)
		if len(keys) == 0 {
			delete(sh.owned, owner)
		}
	}
}

// ownedTable is a table that can drop the entries held for an owner; every Table is one.
type ownedTable interface {
	DeleteOwner(owner string) int
}

// DeleteOwner removes the entries held for owner from every table created OwnedBy, and reports how
// many it removed. It is how a removal reaches what components hold for an owner without knowing
// which components hold anything: a caller's verified tokens. Each table's
// delete observer hears its keys, as Table.DeleteOwner says.
func (s *Store) DeleteOwner(owner string) int {
	s.tablesMu.RLock()
	tables := make([]ownedTable, 0, len(s.tables))
	for _, t := range s.tables {
		if o, ok := t.(ownedTable); ok {
			tables = append(tables, o)
		}
	}
	s.tablesMu.RUnlock()
	removed := 0
	for _, t := range tables {
		removed += t.DeleteOwner(owner)
	}
	return removed
}
