package managersplit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// parseSource parses one file of source for a check.
func parseSource(t *testing.T, src string) []*ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return []*ast.File{file}
}

// names lists each finding as "kind name via".
func names(findings []Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, strings.TrimSpace(f.Kind+" "+f.Name+" "+f.Via))
	}
	return out
}

// TestHandlerRefreshesReportsLiveStoreRefreshes checks a handler function calling Refresh or
// RefreshKind on a selector named LiveStore, or RefreshLiveStore, is reported once, and a refresh on
// anything else, or a live-store read, is not.
func TestHandlerRefreshesReportsLiveStoreRefreshes(t *testing.T) {
	files := parseSource(t, `package p
type H struct{ store *Config }
func (h *H) one() { h.store.LiveStore.Refresh(ctx, refs); h.store.LiveStore.Refresh(ctx, refs) }
func (h *H) kind() error { return h.store.LiveStore.RefreshKind(ctx, k) }
func inLiteral(c *Config) { go func() { c.LiveStore.Refresh(ctx, refs) }() }
func throughHelper(c *Config) error { return lib.RefreshLiveStore(ctx, c.LiveStore, refs) }
func otherRefresh(t *Token) { t.Refresh(ctx) }
func read(c *Config) { c.LiveStore.Get(k) }
`)
	got := names(HandlerRefreshes("p", files))
	want := []string{"handlerrefresh H.kind", "handlerrefresh H.one", "handlerrefresh inLiteral", "handlerrefresh throughHelper"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestManagerWritesFollowsCallsToTheWrite checks a manager method is reported when it writes the
// config store directly, through a local assigned from it (type assertion included), through
// another method of its receiver, through a package function, or through a configuration method
// that writes; and is not reported for a write through another local, a store read, a transaction
// wrapper on its own, a method no manager interface names, or a method of another type.
func TestManagerWritesFollowsCallsToTheWrite(t *testing.T) {
	lib := parseSource(t, `package lib
type Config struct{}
func (c *Config) AddProvider() error { return c.save() }
func (c *Config) save() error { return c.ConfigStore.UpdateProvidersConfig(ctx, nil) }
func (c *Config) Provider() any { return c.ConfigStore.GetProvider(ctx) }
`)
	writers := StoreWriters(lib, "Config")
	if want := map[string]bool{"AddProvider": true, "save": true}; len(writers) != len(want) || !writers["AddProvider"] || !writers["save"] {
		t.Fatalf("writers = %v, want %v", writers, want)
	}
	handlers := parseSource(t, `package handlers
type ThingManager interface {
	Direct() error
	ThroughMethod() error
	ThroughFunc() error
	ThroughConfig() error
	ThroughAlias() error
	ThroughAssertedAlias() error
	OtherLocal() error
	Reads() error
	Wraps() error
	Other() error
	Embedded
}
type Reader interface{ NotAManager() error }
`)
	methods := ManagerMethods(handlers)
	server := parseSource(t, `package server
type S struct{ Config *lib.Config }
func (s *S) Direct() error { return s.Config.ConfigStore.DeleteThing(ctx, id) }
func (s *S) ThroughMethod() error { return s.helper() }
func (s *S) helper() error { return s.Config.ConfigStore.UpsertThing(ctx, t) }
func (s *S) ThroughFunc() error { return write(s) }
func write(s *S) error { configStore := s.store(); return configStore.CreateThing(ctx, t) }
func (s *S) ThroughConfig() error { return s.Config.AddProvider() }
func (s *S) ThroughAlias() error { store := s.extra.ConfigStore; return store.DeleteAlias(ctx, id) }
func (s *S) ThroughAssertedAlias() error { es, _ := s.Config.ConfigStore.(Extra); return es.RevokeThing(ctx, id) }
func (s *S) OtherLocal() error { store := s.memory; return store.DeleteThing(ctx, id) }
func (s *S) Reads() error { _, err := s.Config.ConfigStore.GetThing(ctx, id); return err }
func (s *S) Wraps() error { return s.Config.ConfigStore.ExecuteTransaction(ctx, nil) }
func (s *S) NotAManager() error { return s.Config.ConfigStore.DeleteThing(ctx, id) }
func (o *Other) Direct() error { return o.Config.ConfigStore.DeleteThing(ctx, id) }
`)
	got := names(ManagerWrites("server", server, "S", methods, writers))
	want := []string{
		"managerwrite S.Direct ConfigStore.DeleteThing",
		"managerwrite S.ThroughAlias ConfigStore.DeleteAlias",
		"managerwrite S.ThroughAssertedAlias ConfigStore.RevokeThing",
		"managerwrite S.ThroughConfig Config.AddProvider",
		"managerwrite S.ThroughFunc ConfigStore.CreateThing",
		"managerwrite S.ThroughMethod ConfigStore.UpsertThing",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestCompareNamesUnlistedAndStaleEntries checks the allowlist is exact: a finding it does not
// name and an entry that names nothing are both reported, and an entry needs a group and a reason.
func TestCompareNamesUnlistedAndStaleEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allowlist.txt")
	write := func(lines ...string) {
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	findings := []Finding{{Kind: HandlerRefresh, Package: "a", Name: "H.x"}, {Kind: ManagerWrite, Package: "b", Name: "S.Y", Via: "ConfigStore.DeleteY"}}
	write("# comment", "", "handlerrefresh\ta\tH.x\tqueued: moves to the manager", "managerwrite\tc\tS.Gone\tqueued: removed since")
	unlisted, stale, err := Compare(findings, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(unlisted) != 1 || unlisted[0].Name != "S.Y" {
		t.Fatalf("unlisted = %v, want S.Y", unlisted)
	}
	if len(stale) != 1 || !strings.Contains(stale[0], "S.Gone") {
		t.Fatalf("stale = %v, want the S.Gone entry", stale)
	}
	for _, entry := range []string{"handlerrefresh\ta\tH.x", "handlerrefresh\ta\tH.x\tqueued: ", "handlerrefresh\ta\tH.x\t: why"} {
		write(entry)
		if _, _, err := Compare(findings, path); err == nil {
			t.Fatalf("an entry without a group and a reason must be refused: %q", entry)
		}
	}
}

// TestRepositoryKeepsHandlersAndManagersApart fails on a handler that refreshes the live store
// and a manager method that writes the config store when the allowlist does not name it, and on
// an allowlist entry that no longer names one. A handler does the database work and calls its
// manager; a manager makes memory follow. When a crossing cannot move, add it to allowlist.txt
// with its group and reason.
func TestRepositoryKeepsHandlersAndManagersApart(t *testing.T) {
	root := filepath.Join("..", "..", "transports", "bifrost-http")
	parse := func(dir string) []*ast.File {
		files, err := ParseDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	handlers, server, lib := parse("handlers"), parse("server"), parse("lib")
	findings := HandlerRefreshes("handlers", handlers)
	findings = append(findings, ManagerWrites("server", server, "BifrostHTTPServer", ManagerMethods(handlers), StoreWriters(lib, "Config"))...)
	unlisted, stale, err := Compare(findings, "allowlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range unlisted {
		t.Errorf("crossing between handler and manager: %s; move the database work into the handler and the memory work into the manager, or allowlist it with its reason", f)
	}
	for _, entry := range stale {
		t.Errorf("allowlist entry names nothing any more, remove it: %s", entry)
	}
}
