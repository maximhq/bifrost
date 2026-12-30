package livestore

import (
	"context"
	"sync/atomic"
)

// Singleton is a collection of a kind stored as one value, such as the client settings, so it holds at
// most one record. It loads, refreshes and keeps its record on a failed read as any collection does.
// The record is also kept behind an atomic pointer, so Get takes no lock and allocates nothing: the
// request path reads settings on every request, where a collection's sharded map adds a lock per read.
type Singleton[T any] struct {
	*Collection[T]
	value atomic.Pointer[T] // the record, nil when there is none
}

// RegisterSingleton adds a kind stored as one value and returns its typed handle. load reads at most
// one record. It fails as Register does.
func (s *Store) RegisterSingleton[T any](kind Kind, load Loader[T]) (*Singleton[T], error) {
	c, err := s.Register(kind, nil, load)
	if err != nil {
		return nil, err
	}
	v := &Singleton[T]{Collection: c}
	// The kind's first subscriber, so every later one finds the new value in Get.
	c.Subscribe(func(_ context.Context, changes []Change[T]) {
		for _, ch := range changes {
			v.value.Store(ch.New)
		}
	})
	return v, nil
}

// Get returns the record, nil when nothing is stored or the store has not loaded. Everything that reads
// a singleton checks for nil, once when it is built or on each read. The record is shared by every
// reader and must not be changed.
func (v *Singleton[T]) Get() *T { return v.value.Load() }
