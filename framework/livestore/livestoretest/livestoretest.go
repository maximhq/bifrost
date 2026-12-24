// Package livestoretest builds live stores for tests.
package livestoretest

import (
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
)

// New returns a new live store that has not loaded, closed when the test ends. Code that reads
// settings needs a loaded one: see Loaded and WithClientSettings.
func New(t testing.TB) *livestore.Store {
	t.Helper()
	live, err := livestore.New()
	if err != nil {
		t.Fatalf("live store: %v", err)
	}
	t.Cleanup(live.Close)
	return live
}

// Loaded returns a new live store loaded with empty client settings and no other record, closed when
// the test ends.
func Loaded(t testing.TB) *livestore.Store {
	t.Helper()
	return WithClientSettings(t, configstore.ClientConfig{})
}

// WithClientSettings returns a new live store loaded with settings as its client settings and no other
// record, closed when the test ends.
func WithClientSettings(t testing.TB, settings configstore.ClientConfig) *livestore.Store {
	t.Helper()
	live := New(t)
	if err := live.LoadRecords(t.Context(), []livestore.Record{livestore.Rec(live.Singletons.ClientSettings.Collection, &settings)}); err != nil {
		t.Fatalf("live store: %v", err)
	}
	return live
}
