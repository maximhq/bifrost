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

// TestStoreInterfacesReportsInterfacesNamedLikeAStore checks an interface named Store or ending in
// Store is reported, grouped declarations included, and a struct with such a name or an interface
// with another name is not.
func TestStoreInterfacesReportsInterfacesNamedLikeAStore(t *testing.T) {
	files := parseSource(t, `package p
type Store interface{ Get() }
type (
	PushStore interface{ Save() }
	Storage   interface{ Load() }
)
type memoryStore struct{}
type Reader interface{ Read() }
`)
	if got, want := StoreInterfaces(files), []string{"PushStore", "Store"}; !slices.Equal(got, want) {
		t.Fatalf("StoreInterfaces = %v, want %v", got, want)
	}
}

// TestHandlerRefreshesReportsLiveStoreRefreshes checks a handler function calling Refresh or
// RefreshKind on a selector named LiveStore, or RefreshLiveStore, is reported once, and a refresh on
// anything else, or a live-store read, is not. A call to a configuration method that refreshes, on
// a selector named config, store or Config, is reported once per method; a configuration method
// that does not refresh, and a refreshing name called on anything else, are not.
func TestHandlerRefreshesReportsLiveStoreRefreshes(t *testing.T) {
	lib := parseSource(t, `package lib
type Config struct{}
func (c *Config) RemoveThing() error { return c.drop() }
func (c *Config) drop() error { return RefreshLiveStore(ctx, c.LiveStore, refs) }
func (c *Config) AddThing() error { return c.LiveStore.Refresh(ctx, refs) }
func (c *Config) Thing() any { return c.LiveStore.Get(k) }
`)
	refreshers := LiveStoreRefreshers(lib, "Config")
	if want := map[string]bool{"RemoveThing": true, "drop": true, "AddThing": true}; len(refreshers) != len(want) || !refreshers["RemoveThing"] || !refreshers["drop"] || !refreshers["AddThing"] {
		t.Fatalf("refreshers = %v, want %v", refreshers, want)
	}
	files := parseSource(t, `package p
type H struct{ store *Config }
func (h *H) one() { h.store.LiveStore.Refresh(ctx, refs); h.store.LiveStore.Refresh(ctx, refs) }
func (h *H) kind() error { return h.store.LiveStore.RefreshKind(ctx, k) }
func inLiteral(c *Config) { go func() { c.LiveStore.Refresh(ctx, refs) }() }
func throughHelper(c *Config) error { return lib.RefreshLiveStore(ctx, c.LiveStore, refs) }
func otherRefresh(t *Token) { t.Refresh(ctx) }
func read(c *Config) { c.LiveStore.Get(k) }
func (h *H) throughConfig() { h.store.RemoveThing(); h.store.RemoveThing(); h.config.AddThing() }
func (h *H) configRead() any { return h.config.Thing() }
func (h *H) otherReceiver() { h.manager.RemoveThing() }
`)
	got := names(HandlerRefreshes("p", files))
	want := []string{"handlerrefresh H.kind", "handlerrefresh H.one", "handlerrefresh inLiteral", "handlerrefresh throughHelper"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = names(HandlerConfigRefreshes("p", files, refreshers))
	want = []string{"handlerrefresh H.throughConfig Config.AddThing", "handlerrefresh H.throughConfig Config.RemoveThing"}
	if !slices.Equal(got, want) {
		t.Fatalf("through the configuration: got %q, want %q", got, want)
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

// TestManagerNamesReportsUnnamedStepsAndFlags checks a manager method named for no memory step and
// a FromConfigStore reload are reported, and so is each bool parameter, a named one by name and an
// unnamed one by position. Reload, Remove and Evict methods, reads and checks, and the methods of
// an interface not named like a manager are not.
func TestManagerNamesReportsUnnamedStepsAndFlags(t *testing.T) {
	handlers := parseSource(t, `package handlers
type ThingManager interface {
	ReloadThing(ctx context.Context, id string) error
	RemoveThing(ctx context.Context, id string) error
	EvictThingCache(id string)
	GetThing(id string) any
	ValidateThing(thing any, enabled bool) error
	RefreshThing(ctx context.Context, id string, removed bool) error
	ReloadThingFromConfigStore(ctx context.Context) error
	OnThingAdded(context.Context, bool) error
}
type ThingReader interface{ OnRead() error }
`)
	var got []string
	for _, f := range ManagerNames("handlers", handlers) {
		got = append(got, f.String())
	}
	want := []string{
		"managerflag\thandlers\tThingManager.OnThingAdded(#1)",
		"managerflag\thandlers\tThingManager.RefreshThing(removed)",
		"managerflag\thandlers\tThingManager.ValidateThing(enabled)",
		"managerverb\thandlers\tThingManager.OnThingAdded",
		"managerverb\thandlers\tThingManager.RefreshThing",
		"managerverb\thandlers\tThingManager.ReloadThingFromConfigStore",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestConstructorsWithoutErrorReportsAConstructorWithoutAnErrorResult checks an exported
// New...Handler function is reported unless it returns exactly two results, the last of them error,
// named or not: one with no result, only an error, or more than two results is reported. An
// unexported function, a method and a function not named New...Handler are skipped.
func TestConstructorsWithoutErrorReportsAConstructorWithoutAnErrorResult(t *testing.T) {
	files := parseSource(t, `package p
func NewAHandler() (*A, error) { return nil, nil }
func NewBHandler() *B { return nil }
func NewCHandler() {}
func NewDHandler() (*D, bool) { return nil, false }
func NewEHandler() (h *E, err error) { return }
func newFHandler() *F { return nil }
func (x *X) NewGHandler() *G { return nil }
func NewThing() *T { return nil }
func NewHHandler() (*H, myerror) { return nil, nil }
func NewIHandler() error { return nil }
func NewJHandler() (a, b *J, err error) { return }
`)
	got := ConstructorsWithoutError(files)
	want := []string{"NewBHandler", "NewCHandler", "NewDHandler", "NewHHandler", "NewIHandler", "NewJHandler"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRepositoryHandlerConstructorsReturnAnError fails on an exported New...Handler function in the
// handlers package that does not return (handler, error). Every handler constructor returns its
// error and refuses a missing required dependency, so the server logs a wiring fault at boot and
// goes on without that handler's routes.
func TestRepositoryHandlerConstructorsReturnAnError(t *testing.T) {
	files, err := ParseDir(filepath.Join("..", "..", "..", "transports", "bifrost-http", "handlers"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range ConstructorsWithoutError(files) {
		t.Errorf("handler constructor without a (handler, error) result: %s; return (handler, error) and refuse a missing required dependency", name)
	}
}

// TestRequiredNilChecksReportsACheckOnARefusedDependency checks a nil comparison in a method is
// reported when it is on a field the type's constructor fills from a dependency it refuses when
// nil, directly or as a refused field of that dependency, either way round and through ||; and is
// not reported for a dependency the constructor accepts as nil, a field of a refused dependency the
// constructor does not refuse, the receiver itself, or a method of another type. A parenthesised
// field or nil is the field or nil. The constructor's own check is read either way round too, and
// only a branch that returns an error refuses: one that builds the handler without the dependency
// accepts it as nil, and so does a constructor that already returned a handler in another mode
// before the check, or that returns one without the field in another mode after it.
func TestRequiredNilChecksReportsACheckOnARefusedDependency(t *testing.T) {
	files := parseSource(t, `package p
func NewAHandler(manager M, store *Config, optional O) (*AHandler, error) {
	if manager == nil {
		return nil, errMissing("a", "manager")
	}
	if store == nil || store.LiveStore == nil {
		return nil, errMissing("a", "store")
	}
	return &AHandler{manager: manager, store: store, optional: optional, inner: &inner{store: store}}, nil
}
func (h *AHandler) one() bool { return h.manager == nil }
func (h *AHandler) two() bool { return nil != h.store || h.store.LiveStore != nil }
func (h *AHandler) kept() bool { return h == nil || h.optional == nil || h.store.ConfigStore == nil }
func (g *inner) three() bool { return g.store == nil }
func (o *Other) four() bool { return o.manager == nil }
func NewBHandler(manager M) (*BHandler, error) {
	if nil == manager {
		return nil, errMissing("b", "manager")
	}
	return &BHandler{manager: manager}, nil
}
func (h *BHandler) five() bool { return h.manager == nil }
func NewFHandler(optional O) (*FHandler, error) {
	if optional == nil {
		return &FHandler{}, nil
	}
	return &FHandler{optional: optional}, nil
}
func (h *FHandler) six() bool { return h.optional == nil }
func (h *BHandler) seven() bool { return (h.manager) == nil }
func NewKHandler(mode bool, dep D) (*KHandler, error) {
	if mode {
		return &KHandler{}, nil
	}
	if dep == nil {
		return nil, errMissing("k", "dep")
	}
	return &KHandler{dep: dep}, nil
}
func (h *KHandler) eight() bool { return h.dep == nil }
func NewMHandler(dep D, mode bool) (*MHandler, error) {
	if dep == nil {
		return nil, errMissing("m", "dep")
	}
	if mode {
		return &MHandler{}, nil
	}
	return &MHandler{dep: dep}, nil
}
func (h *MHandler) nine() bool { return h.dep == nil }
func (h *BHandler) ten() bool { return h.manager == (nil) }
func NewNHandler(manager M) (*NHandler, error) {
	if manager == (nil) {
		return nil, errMissing("n", "manager")
	}
	return &NHandler{manager: manager}, nil
}
func (h *NHandler) eleven() bool { return h.manager == nil }
`)
	got := RequiredNilChecks(files)
	want := []string{"AHandler.one: h.manager", "AHandler.two: h.store", "AHandler.two: h.store.LiveStore", "BHandler.five: h.manager", "BHandler.seven: h.manager", "BHandler.ten: h.manager", "NHandler.eleven: h.manager", "inner.three: g.store"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRepositoryHandlerMethodsHoldNoNilCheckOnARequiredDependency fails on a nil comparison, in a
// handler method, on a dependency the handler's constructor refuses when nil: the constructor
// guarantees it, so the check is dead. A dependency absent in some modes is accepted as nil by its
// constructor, which keeps its check out of this rule.
func TestRepositoryHandlerMethodsHoldNoNilCheckOnARequiredDependency(t *testing.T) {
	files, err := ParseDir(filepath.Join("..", "..", "..", "transports", "bifrost-http", "handlers"))
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range RequiredNilChecks(files) {
		t.Errorf("nil check on a dependency the constructor requires: %s; remove it, the constructor refuses a nil one", check)
	}
}

// TestUnreadDependenciesReportsAFieldNoMethodReads checks a field a handler constructor fills
// straight from a parameter is reported when no method of the built type reads it, and is not
// reported when a method of the type, or of a struct embedding it, reads it, when the value is not
// a bare parameter, or when the function is not an exported New...Handler. A method selecting a
// field of the same name on another value, or on one of its own named fields (even one named after
// a type something else embeds), does not read it; one reached through the receiver's own embedded
// fields does, the receiver parenthesised or not. A read is credited to the type that declares the
// field: an embedded struct's field of the same name is that struct's, and an embedder's own field
// shadows the embedded one. Assigning the field, parenthesised or not, is not a read either: only a
// use of its value is.
func TestUnreadDependenciesReportsAFieldNoMethodReads(t *testing.T) {
	files := parseSource(t, `package p
type AHandler struct{ ctx C; store S; logger L; resolver R; derived D }
type endpoint struct{ *AHandler }
func NewAHandler(ctx C, store S, logger L, resolver R) (*AHandler, error) {
	return &AHandler{ctx: ctx, store: store, logger: logger, resolver: resolver, derived: build(store)}, nil
}
func (h *AHandler) one() { h.store.Get() }
func (e *endpoint) two() { e.resolver.Resolve() }
func newBHandler(x X) (*B, error) { return &B{x: x}, nil }
func (o *Other) three() { o.logger.Info() }
func (h *AHandler) four(other *Other) { other.logger.Info(); h.store.ctx.Done() }
type CHandler struct{ logger L; store S }
func NewCHandler(logger L, store S) (*CHandler, error) { return &CHandler{logger: logger, store: store}, nil }
func (h *CHandler) reset() { h.logger = nil; (h.logger) = nil; h.store = wrap(h.store) }
type Dep struct{ ctx C }
type Wrapper struct{ Dep }
type DHandler struct{ ctx C; Dep *Dep }
func NewDHandler(ctx C) (*DHandler, error) { return &DHandler{ctx: ctx}, nil }
func (h *DHandler) use() { _ = h.Dep.ctx }
type EHandler struct{ ctx C }
type eOuter struct{ *EHandler }
func NewEHandler(ctx C) (*EHandler, error) { return &EHandler{ctx: ctx}, nil }
func (o *eOuter) use() { o.EHandler.ctx.Done() }
type GHandler struct{ logger L }
type gOuter struct{ *GHandler; logger L }
func NewGHandler(logger L) (*GHandler, error) { return &GHandler{logger: logger}, nil }
func (o *gOuter) use() { o.logger.Info() }
type hDep struct{ ctx C }
type HHandler struct{ ctx C; hDep }
func NewHHandler(ctx C) (*HHandler, error) { return &HHandler{ctx: ctx}, nil }
func (h *HHandler) use() { _ = h.hDep.ctx }
type LHandler struct{ store S }
func NewLHandler(store S) (*LHandler, error) { return &LHandler{store: store}, nil }
func (h *LHandler) use() { (h).store.Get() }
`)
	got := UnreadDependencies(files)
	want := []string{"NewAHandler: AHandler.ctx", "NewAHandler: AHandler.logger", "NewCHandler: CHandler.logger", "NewDHandler: DHandler.ctx", "NewGHandler: GHandler.logger", "NewHHandler: HHandler.ctx"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRepositoryHandlerConstructorsStoreNoUnreadDependency fails on a field a handler constructor
// fills from one of its parameters that no handler method reads: the parameter and the field go.
func TestRepositoryHandlerConstructorsStoreNoUnreadDependency(t *testing.T) {
	files, err := ParseDir(filepath.Join("..", "..", "..", "transports", "bifrost-http", "handlers"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range UnreadDependencies(files) {
		t.Errorf("handler constructor stores a dependency no method reads: %s; drop the parameter and the field", field)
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

// TestRepositoryKeepsHandlersAndManagersApart fails on a handler that refreshes the live store,
// directly or through a configuration method that does, a manager method that writes the config
// store, a manager method named for no memory step or taking a flag (see ManagerNames) and a core
// package that declares a store interface,
// when the allowlist does not name it, and on an allowlist entry that no longer names one. A handler
// does the database work and calls its manager; a manager makes memory follow; a core runtime reads
// configuration through the account. When a crossing cannot move, or a core store holds state the
// runtime owns, ask the owner to approve an allowlist.txt entry.
func TestRepositoryKeepsHandlersAndManagersApart(t *testing.T) {
	repo := filepath.Join("..", "..", "..")
	handlers, server, lib := parseTransport(t, "handlers"), parseTransport(t, "server"), parseTransport(t, "lib")
	findings := HandlerRefreshes("handlers", handlers)
	findings = append(findings, HandlerConfigRefreshes("handlers", handlers, LiveStoreRefreshers(lib, "Config"))...)
	findings = append(findings, ManagerWrites("server", server, "BifrostHTTPServer", ManagerMethods(handlers), StoreWriters(lib, "Config"))...)
	coreStores, err := CoreStores(repo, filepath.Join(repo, "core"))
	if err != nil {
		t.Fatal(err)
	}
	findings = append(findings, coreStores...)
	findings = append(findings, ManagerNames("handlers", handlers)...)
	unlisted, stale, err := Compare(findings, "allowlist.txt", HandlerRefresh, ManagerWrite, CoreStore, ManagerVerb, ManagerFlag)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range unlisted {
		if f.Kind == CoreStore {
			t.Errorf("store interface in core: %s; a core runtime reads configuration through the account, so remove it, or ask the owner to approve an allowlist entry for state the runtime owns", f)
			continue
		}
		if f.Kind == ManagerVerb || f.Kind == ManagerFlag {
			t.Errorf("manager method named for no memory step, or taking a flag: %s; name it Reload<X>, Remove<X> or Evict<X>, split a flag into a Reload and a Remove, or ask the owner to approve an allowlist entry for an action or an input", f)
			continue
		}
		t.Errorf("crossing between handler and manager: %s; move the database work into the handler and the memory work into the manager, or ask the owner to approve an allowlist entry", f)
	}
	for _, entry := range stale {
		t.Errorf("allowlist entry names nothing any more, ask the owner to approve removing it: %s", entry)
	}
}

// parseTransport parses the non-test files of one package of the HTTP transport.
func parseTransport(t *testing.T, dir string) []*ast.File {
	t.Helper()
	files, err := ParseDir(filepath.Join("..", "..", "..", "transports", "bifrost-http", dir))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestRollbacksReportsAWriteInTheBranchOfAFailedManagerCall checks a handler is reported for each
// config-store write it makes in the branch that handles a failed manager call, the error assigned
// in the if's init or the statement before it, from a call on the manager or through a method that
// makes one, and a write reached directly, through its own method or through a configuration method
// that writes, a branch that tells the failure apart as saved but not applied included. A write in
// the branch of a failed database call, a write after the branch, and a manager failure handled
// without a write are not reported.
func TestRollbacksReportsAWriteInTheBranchOfAFailedManagerCall(t *testing.T) {
	files := parseSource(t, `package p
type H struct{ manager Manager; config *Config; configStore Store }
func (h *H) direct() {
	if err := h.manager.ReloadThing(ctx, id); err != nil {
		h.configStore.DeleteThing(ctx, id)
	}
}
func (h *H) before() {
	err := h.manager.ReloadThing(ctx, id)
	if err != nil && !IsSavedNotApplied(err) {
		h.undo(ctx)
	}
}
func (h *H) undo(ctx context.Context) { h.configStore.UpdateThing(ctx, nil) }
func (h *H) throughHelper() {
	if err := h.reload(ctx); err != nil {
		h.config.RemoveThing(ctx, id)
	}
}
func (h *H) reload(ctx context.Context) error { return h.manager.ReloadThing(ctx, id) }
func (h *H) otherDomain() {
	if err := h.governanceManager.ReloadKey(ctx, id); err != nil {
		h.configStore.DeleteKey(ctx, id)
	}
}
func (h *H) databaseFailure() {
	if err := h.configStore.CreateThing(ctx, t); err != nil {
		h.configStore.DeleteThing(ctx, id)
	}
}
func (h *H) writeAfter() {
	if err := h.manager.ReloadThing(ctx, id); err != nil {
		return
	}
	h.configStore.UpdateThing(ctx, nil)
}
func (h *H) answered() {
	if err := h.manager.ReloadThing(ctx, id); err != nil {
		SendReloadFailure(ctx, "thing updated")
		h.configStore.GetThing(ctx, id)
	}
}
func (h *H) savedApart() {
	if err := h.manager.ReloadThing(ctx, id); err != nil {
		if lib.IsSavedNotApplied(err) {
			h.configStore.ClearThingPending(ctx, id)
			return
		}
		h.configStore.RestoreThing(ctx, id)
	}
}
func (h *H) elseIf() {
	if h.configStore == nil {
		return
	} else if err := h.manager.ReloadThing(ctx, id); err != nil {
		h.configStore.DeleteThing(ctx, id)
	}
}
func (h *H) savedApartInAChain() {
	if err := h.manager.ReloadThing(ctx, id); err != nil {
		if errors.Is(err, ErrNothingToDo) {
			log(err)
		} else if lib.IsNotApplied(err) {
			h.configStore.ClearThingPending(ctx, id)
		} else {
			h.configStore.DeleteThing(ctx, id)
		}
	}
}
`)
	writers := map[string]bool{"RemoveThing": true}
	got := names(Rollbacks("p", files, writers))
	want := []string{
		"rollback H.before ConfigStore.UpdateThing",
		"rollback H.direct ConfigStore.DeleteThing",
		"rollback H.elseIf ConfigStore.DeleteThing",
		"rollback H.otherDomain ConfigStore.DeleteKey",
		"rollback H.savedApart ConfigStore.ClearThingPending",
		"rollback H.savedApart ConfigStore.RestoreThing",
		"rollback H.savedApartInAChain ConfigStore.ClearThingPending",
		"rollback H.savedApartInAChain ConfigStore.DeleteThing",
		"rollback H.throughHelper Config.RemoveThing",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rollbacks:\n got %q\nwant %q", got, want)
	}
}

// TestRepositoryHandlersRollBackNothingAfterACommit fails on a handler that writes the config store
// again in the branch that handles its manager's failure (a rollback, or a delete of the row it
// wrote), when the allowlist does not name it, and on a rollback entry that names nothing any more.
// A write a handler committed stays: a failed re-read or a failed build answers SendReloadFailure,
// and a failed build keeps the runtime built before ("Runtimes behave alike" in AGENTS.md).
func TestRepositoryHandlersRollBackNothingAfterACommit(t *testing.T) {
	findings := Rollbacks("handlers", parseTransport(t, "handlers"), StoreWriters(parseTransport(t, "lib"), "Config"))
	unlisted, stale, err := Compare(findings, "allowlist.txt", Rollback)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range unlisted {
		t.Errorf("rollback after a commit: %s; keep the write and answer the manager's failure with SendReloadFailure, or ask the owner to approve an allowlist entry", f)
	}
	for _, entry := range stale {
		t.Errorf("allowlist entry names nothing any more, ask the owner to approve removing it: %s", entry)
	}
}
