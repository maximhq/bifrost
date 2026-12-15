package livestore

import (
	"context"
	"testing"
)

func TestTableDeleteIf(t *testing.T) {
	s := newStore()
	defer s.Close()
	table, err := s.NewTable[string, string](context.Background(), "bindings", WithWriteTimes())
	if err != nil {
		t.Fatal(err)
	}
	deletes := 0
	table.OnDelete(func(k string, at int64) {
		if _, ok := table.Get(k); ok || at == 0 {
			t.Error("observer did not see a committed delete")
		}
		deletes++
	})
	table.PutWithTTL("session", "replacement", 0)
	if table.DeleteIf("session", func(v string) bool { return v == "old" }) || deletes != 0 {
		t.Fatal("stale deletion changed the binding or notified observers")
	}
	matches := func(v string) bool { return v == "replacement" }
	if !table.DeleteIf("session", matches) || deletes != 1 {
		t.Fatal("matching delete should notify exactly once")
	}
	if table.DeleteIf("session", matches) || deletes != 1 {
		t.Fatal("missing binding must not notify")
	}
}
