// Package managersplit is the lint rule that keeps handlers and managers on their own sides: a
// handler does the database work and a manager makes memory follow. It reports a handler that
// refreshes the live store itself, directly or through a method of the configuration type that
// does, and a manager method that writes the config store, directly, through a function or method
// of its own package, or through a method of the configuration type that does. What it finds is
// checked against an allowlist that gives each exception its reason. It is a package of the
// tests/lint module, which has no dependencies, so any module can run the same rule over its own tree.
//
// It also reports a handler constructor (an exported New...Handler function) whose last result is
// not an error: a constructor refuses a missing required dependency, so a server wired without it
// logs the fault at boot. It reports a nil comparison, in a method of a type a constructor builds,
// on a field the constructor fills from a dependency it refuses when nil: the constructor
// guarantees the field, so the check is dead. A dependency counts as refused when the constructor
// returns from an if whose condition compares it, or a field of it, to nil. It reports a field a
// constructor fills from one of its parameters that no method reads: the parameter only widens the
// constructor. These checks have no allowlist.
//
// It also reports each interface a core package declares with a store name (Store, or a name
// ending in Store): a core runtime reads configuration only through the account, so a store
// interface in core is either state the runtime owns, listed with its reason, or a configuration
// store still to be removed.
//
// It also reports a handler that writes the config store again in the branch that handles its
// manager's failure (a rollback, or a delete of the row it just wrote): a committed write stays, so
// such a write is a crossing the allowlist must name.
//
// It also reports a manager method named for no memory step and one that takes a bool: a method a
// handler calls after its write is Reload<X> for a create or update, Remove<X> for a delete and
// Evict<X> for a cache drop, and a removal is its own method, never a flag on the reload. A method
// that only reads or checks is named for that (Get, List, Is, Validate, ...); anything else is an
// action the allowlist names with its reason.
//
// It is a syntax check. It sees the config store through a selector or variable named
// ConfigStore or configStore, or a local variable assigned from one; the configuration type
// through a selector or variable named Config in a manager, and config, store or Config in a
// handler; and the live store through one named LiveStore or a call to RefreshLiveStore. A call
// through any other alias is not seen.
package managersplit

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The kinds of finding.
const (
	HandlerRefresh = "handlerrefresh" // a handler refreshes the live store
	ManagerWrite   = "managerwrite"   // a manager method writes the config store
	CoreStore      = "corestore"      // a core package declares a store interface
	Rollback       = "rollback"       // a handler writes the config store again after its manager failed
	ManagerVerb    = "managerverb"    // a manager method named for no memory step
	ManagerFlag    = "managerflag"    // a manager method that takes a bool
)

// Finding is one crossing: its kind, the package it is in, the function (Type.Method or Func)
// and, for a manager write, the write it reaches. A manager method reaching several writes is one
// finding per write, so an exception and a crossing in one method are listed apart.
type Finding struct {
	Kind, Package, Name, Via string
}

// String renders the finding the way an allowlist line starts.
func (f Finding) String() string {
	name := f.Name
	if f.Via != "" {
		name += " via " + f.Via
	}
	return f.Kind + "\t" + f.Package + "\t" + name
}

// storeReads are the config-store calls that write nothing: the prefixes of its reads, and the
// plumbing that opens transactions, locks, connections and migrations. Every other config-store
// method writes.
var (
	storeReadPrefixes = []string{"Get", "List", "Count", "Find", "Exists", "Has", "Is", "Search"}
	storeReadNames    = []string{"Close", "DB", "ExecuteTransaction", "MCPEndpointSlugTaken", "Ping", "RefreshConnectionPool", "RunMigration", "ScopedDB", "TryAcquireLock"}
)

// ParseDir parses the non-test Go files of one package directory.
func ParseDir(dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// ConstructorsWithoutError returns the names of the exported functions in files named New...Handler
// that do not return (handler, error), sorted. Methods are not constructors and are skipped.
func ConstructorsWithoutError(files []*ast.File) []string {
	var out []string
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !fn.Name.IsExported() {
				continue
			}
			name := fn.Name.Name
			if !strings.HasPrefix(name, "New") || !strings.HasSuffix(name, "Handler") {
				continue
			}
			if !returnsHandlerAndError(fn.Type) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// RequiredNilChecks returns, sorted, each nil comparison in a method of a type a handler
// constructor builds on a field that constructor fills from a dependency it refuses when nil, as
// "Type.method: recv.field". A nested dependency the constructor refuses (store.LiveStore) is
// matched by its path under the field.
func RequiredNilChecks(files []*ast.File) []string {
	required := map[string]map[string]bool{}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "New") || !strings.HasSuffix(fn.Name.Name, "Handler") {
				continue
			}
			for typ, fields := range refusedFields(fn) {
				if required[typ] == nil {
					required[typ] = map[string]bool{}
				}
				for field := range fields {
					required[typ][field] = true
				}
			}
		}
	}
	var out []string
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || len(fn.Recv.List[0].Names) == 0 {
				continue
			}
			fields := required[recvType(fn)]
			recv := fn.Recv.List[0].Names[0].Name
			if len(fields) == 0 {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				cmp, ok := n.(*ast.BinaryExpr)
				if !ok || (cmp.Op != token.EQL && cmp.Op != token.NEQ) {
					return true
				}
				for _, side := range [][2]ast.Expr{{cmp.X, cmp.Y}, {cmp.Y, cmp.X}} {
					path := selectorPath(side[0])
					if isIdent(side[1], "nil") && strings.HasPrefix(path, recv+".") && fields[strings.TrimPrefix(path, recv+".")] {
						out = append(out, funcName(fn)+": "+path)
					}
				}
				return true
			})
		}
	}
	slices.Sort(out)
	return out
}

// UnreadDependencies returns, sorted, each field an exported New...Handler function fills straight
// from one of its parameters, in a composite literal, that no method of the literal's type reads,
// as "NewXHandler: Type.field". A method of a struct that embeds the type, directly or through
// another embedded struct, counts as the type's own. A read is a selector of the field's name on
// the method's receiver, directly or through the receiver's embedded fields; the same name selected
// on another value, or on one of the receiver's named fields, is another object's field. A read is
// credited to the type its selector reaches: h.Dep.ctx reads Dep's ctx, not the receiver's, and an
// embedder's own field shadows the embedded type's field of the same name. The target
// of a plain assignment, parenthesised or not, is written, not read: h.logger = nil reads nothing,
// while h.logger = wrap(h.logger) reads the field on its right-hand side.
func UnreadDependencies(files []*ast.File) []string {
	embedders := map[string][]string{}
	embeds := map[string]map[string]bool{}
	declares := map[string]map[string]bool{}
	reads := map[string]map[string]bool{}
	type stored struct{ ctor, typ, field string }
	var fills []stored
	for _, file := range files {
		for _, decl := range file.Decls {
			d, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, field := range st.Fields.List {
					if len(field.Names) > 0 {
						if declares[ts.Name.Name] == nil {
							declares[ts.Name.Name] = map[string]bool{}
						}
						for _, name := range field.Names {
							declares[ts.Name.Name][name.Name] = true
						}
						continue
					}
					t := field.Type
					if star, ok := t.(*ast.StarExpr); ok {
						t = star.X
					}
					if id, ok := t.(*ast.Ident); ok {
						embedders[id.Name] = append(embedders[id.Name], ts.Name.Name)
						if embeds[ts.Name.Name] == nil {
							embeds[ts.Name.Name] = map[string]bool{}
						}
						embeds[ts.Name.Name][id.Name] = true
					}
				}
			}
		}
	}
	// onReceiver reports whether x, parenthesised or not, is the receiver recv, of type typ, or a
	// field embedded in it through a chain of embedded fields, and returns the type x has. An embedded field is named after
	// its type, so each step must be a type the previous one embeds, not a named field.
	var onReceiver func(x ast.Expr, recv, typ string) (string, bool)
	onReceiver = func(x ast.Expr, recv, typ string) (string, bool) {
		switch e := x.(type) {
		case *ast.ParenExpr:
			return onReceiver(e.X, recv, typ)
		case *ast.Ident:
			return typ, e.Name == recv
		case *ast.SelectorExpr:
			if outer, ok := onReceiver(e.X, recv, typ); ok && embeds[outer][e.Sel.Name] {
				return e.Sel.Name, true
			}
		}
		return "", false
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			if d.Recv != nil {
				typ := recvType(d)
				if reads[typ] == nil {
					reads[typ] = map[string]bool{}
				}
				recv := ""
				if names := d.Recv.List[0].Names; len(names) > 0 {
					recv = names[0].Name
				}
				written := map[ast.Expr]bool{}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					if assign, ok := n.(*ast.AssignStmt); ok && assign.Tok == token.ASSIGN {
						for _, lhs := range assign.Lhs {
							for {
								paren, ok := lhs.(*ast.ParenExpr)
								if !ok {
									break
								}
								lhs = paren.X
							}
							written[lhs] = true
						}
					}
					sel, ok := n.(*ast.SelectorExpr)
					if !ok || written[sel] || recv == "" || recv == "_" {
						return true
					}
					if owner, on := onReceiver(sel.X, recv, typ); on {
						if reads[owner] == nil {
							reads[owner] = map[string]bool{}
						}
						reads[owner][sel.Sel.Name] = true
					}
					return true
				})
				continue
			}
			name := d.Name.Name
			if !d.Name.IsExported() || !strings.HasPrefix(name, "New") || !strings.HasSuffix(name, "Handler") {
				continue
			}
			params := map[string]bool{}
			for _, field := range d.Type.Params.List {
				for _, id := range field.Names {
					params[id.Name] = true
				}
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				typ, ok := lit.Type.(*ast.Ident)
				if !ok {
					return true
				}
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, keyOK := kv.Key.(*ast.Ident)
					value, valueOK := kv.Value.(*ast.Ident)
					if keyOK && valueOK && params[value.Name] {
						fills = append(fills, stored{name, typ.Name, key.Name})
					}
				}
				return true
			})
		}
	}
	var read func(typ, field string, seen map[string]bool) bool
	read = func(typ, field string, seen map[string]bool) bool {
		if seen[typ] {
			return false
		}
		seen[typ] = true
		if reads[typ][field] {
			return true
		}
		for _, outer := range embedders[typ] {
			// An embedder's own field of the same name shadows the embedded one.
			if !declares[outer][field] && read(outer, field, seen) {
				return true
			}
		}
		return false
	}
	var out []string
	for _, f := range fills {
		if !read(f.typ, f.field, map[string]bool{}) {
			out = append(out, f.ctor+": "+f.typ+"."+f.field)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// refusedFields returns, by the type a constructor builds, the fields it fills from a dependency it
// refuses when nil (an if comparing it to nil whose return carries an error, before any statement
// that can already return a handler) and every keyed literal of the type sets, each with the path of
// a refused field of that dependency under it.
func refusedFields(fn *ast.FuncDecl) map[string]map[string]bool {
	params := map[string]bool{}
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			params[name.Name] = true
		}
	}
	var refused []string
	for _, stmt := range fn.Body.List {
		// A check after a statement that can already return a handler applies to one mode only:
		// the other mode builds the handler without the dependency, so it stays optional.
		if returnsAHandler(stmt) {
			break
		}
		ifStmt, ok := stmt.(*ast.IfStmt)
		if !ok || ifStmt.Init != nil || ifStmt.Else != nil || len(ifStmt.Body.List) == 0 {
			continue
		}
		// Only a branch whose return carries an error refuses; one that builds the handler without
		// the dependency accepts it as nil.
		ret, returns := ifStmt.Body.List[0].(*ast.ReturnStmt)
		if !returns || len(ret.Results) == 0 || isIdent(ret.Results[len(ret.Results)-1], "nil") {
			continue
		}
		for _, path := range nilComparisons(ifStmt.Cond) {
			if root, _, _ := strings.Cut(path, "."); params[root] {
				refused = append(refused, path)
			}
		}
	}
	filled := map[string][][2]string{}
	// keyed holds, by type, the keys each keyed literal of it sets: a field one literal leaves unset
	// is built without the dependency in some mode, so it stays optional.
	keyed := map[string][]map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		typ, ok := lit.Type.(*ast.Ident)
		if !ok {
			return true
		}
		keys := map[string]bool{}
		positional := false
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				positional = true
				continue
			}
			key, keyOK := kv.Key.(*ast.Ident)
			if keyOK {
				keys[key.Name] = true
			}
			value, valueOK := kv.Value.(*ast.Ident)
			if keyOK && valueOK && params[value.Name] {
				filled[value.Name] = append(filled[value.Name], [2]string{typ.Name, key.Name})
			}
		}
		if !positional {
			keyed[typ.Name] = append(keyed[typ.Name], keys)
		}
		return true
	})
	out := map[string]map[string]bool{}
	for _, path := range refused {
		root, rest, nested := strings.Cut(path, ".")
		for _, target := range filled[root] {
			if slices.ContainsFunc(keyed[target[0]], func(keys map[string]bool) bool { return !keys[target[1]] }) {
				continue
			}
			field := target[1]
			if nested {
				field += "." + rest
			}
			if out[target[0]] == nil {
				out[target[0]] = map[string]bool{}
			}
			out[target[0]][field] = true
		}
	}
	return out
}

// nilComparisons returns the selector paths cond compares equal to nil, either way round, through ||.
func nilComparisons(cond ast.Expr) []string {
	switch e := cond.(type) {
	case *ast.ParenExpr:
		return nilComparisons(e.X)
	case *ast.BinaryExpr:
		if e.Op == token.LOR {
			return append(nilComparisons(e.X), nilComparisons(e.Y)...)
		}
		if e.Op == token.EQL {
			for _, side := range [][2]ast.Expr{{e.X, e.Y}, {e.Y, e.X}} {
				if isIdent(side[1], "nil") {
					if path := selectorPath(side[0]); path != "" {
						return []string{path}
					}
				}
			}
		}
	}
	return nil
}

// selectorPath renders an identifier or a chain of field selectors on one (a.b.c), and "" for
// anything else.
func selectorPath(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return selectorPath(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if base := selectorPath(e.X); base != "" {
			return base + "." + e.Sel.Name
		}
	}
	return ""
}

// returnsHandlerAndError reports whether a function type has exactly two results, named or not,
// the last of them the predeclared error type: the (handler, error) pair CreateHandler takes.
func returnsHandlerAndError(fn *ast.FuncType) bool {
	if fn.Results == nil || len(fn.Results.List) == 0 {
		return false
	}
	count := 0
	for _, field := range fn.Results.List {
		count += max(1, len(field.Names))
	}
	last := fn.Results.List[len(fn.Results.List)-1]
	return count == 2 && isIdent(last.Type, "error")
}

// returnsAHandler reports whether stmt holds a return whose last result is nil, a constructor
// returning its handler; returns inside a function literal are the literal's, not the constructor's.
func returnsAHandler(stmt ast.Stmt) bool {
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(n.Results) > 0 && isIdent(n.Results[len(n.Results)-1], "nil") {
				found = true
			}
		}
		return !found
	})
	return found
}

// ManagerMethods returns the method names of every interface type in files whose name ends in
// "Manager": the methods a handler reaches its server through.
func ManagerMethods(files []*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || !strings.HasSuffix(spec.Name.Name, "Manager") {
				return true
			}
			iface, ok := spec.Type.(*ast.InterfaceType)
			if !ok {
				return true
			}
			for _, m := range iface.Methods.List {
				if _, isFunc := m.Type.(*ast.FuncType); isFunc {
					for _, name := range m.Names {
						out[name.Name] = true
					}
				}
			}
			return true
		})
	}
	return out
}

// managerVerbs are the prefixes of a manager method named for a memory step: Reload<X> brings a
// created or updated record into memory, Remove<X> drops a deleted one and Evict<X> drops what is
// cached. managerReadPrefixes are those of a method that reads or checks and changes nothing.
var (
	managerVerbs        = []string{"Reload", "Remove", "Evict"}
	managerReadPrefixes = []string{"Get", "List", "Is", "Validate", "Verify", "Requires", "Resolve", "Overlay", "Narrow", "Inspect", "Estimate", "Test"}
)

// ManagerNames reports, for each interface in files whose name ends in "Manager", each method whose
// name starts with neither a manager verb nor a read prefix, or that ends in FromConfigStore
// (ManagerVerb, named Interface.Method), and each bool parameter of a method (ManagerFlag, named
// Interface.Method(param), or by position when unnamed).
func ManagerNames(pkg string, files []*ast.File) []Finding {
	var out []Finding
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || !strings.HasSuffix(spec.Name.Name, "Manager") {
				return true
			}
			iface, ok := spec.Type.(*ast.InterfaceType)
			if !ok {
				return true
			}
			for _, m := range iface.Methods.List {
				fn, isFunc := m.Type.(*ast.FuncType)
				if !isFunc {
					continue
				}
				for _, name := range m.Names {
					method := spec.Name.Name + "." + name.Name
					if !hasAnyPrefix(name.Name, managerVerbs) && !hasAnyPrefix(name.Name, managerReadPrefixes) || strings.HasSuffix(name.Name, "FromConfigStore") {
						out = append(out, Finding{Kind: ManagerVerb, Package: pkg, Name: method})
					}
					for _, param := range boolParams(fn) {
						out = append(out, Finding{Kind: ManagerFlag, Package: pkg, Name: method + "(" + param + ")"})
					}
				}
			}
			return true
		})
	}
	sortFindings(out)
	return out
}

// hasAnyPrefix reports whether name starts with one of prefixes.
func hasAnyPrefix(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// boolParams returns the names of fn's parameters of type bool, an unnamed one by its position.
func boolParams(fn *ast.FuncType) []string {
	var out []string
	position := 0
	for _, field := range fn.Params.List {
		ident, isBool := field.Type.(*ast.Ident)
		isBool = isBool && ident.Name == "bool"
		if len(field.Names) == 0 {
			if isBool {
				out = append(out, fmt.Sprintf("#%d", position))
			}
			position++
			continue
		}
		for _, name := range field.Names {
			if isBool {
				out = append(out, name.Name)
			}
			position++
		}
	}
	return out
}

// StoreWriters returns the methods of type recv in files that write the config store, directly or
// through another method of recv or a function of the same package.
func StoreWriters(files []*ast.File, recv string) map[string]bool {
	pkg := index(files)
	out := map[string]bool{}
	for name, fn := range pkg.methods[recv] {
		if len(pkg.writes(fn, nil, nil)) > 0 {
			out[name] = true
		}
	}
	return out
}

// StoreInterfaces returns the names of the interface types in files named Store or ending in Store,
// sorted.
func StoreInterfaces(files []*ast.File) []string {
	var out []string
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				if _, ok := ts.Type.(*ast.InterfaceType); ok && strings.HasSuffix(ts.Name.Name, "Store") {
					out = append(out, ts.Name.Name)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// CoreStores reports each store interface (see StoreInterfaces) declared in the non-test files of
// root and the packages under it, each under its package directory relative to base, with forward
// slashes.
func CoreStores(base, root string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if d.Name() == "testdata" {
			return filepath.SkipDir
		}
		files, err := ParseDir(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		for _, name := range StoreInterfaces(files) {
			out = append(out, Finding{Kind: CoreStore, Package: filepath.ToSlash(rel), Name: name})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortFindings(out)
	return out, nil
}

// HandlerRefreshes reports each function in files that calls Refresh or RefreshKind on the live
// store, or RefreshLiveStore, the helper that refreshes it after a write.
func HandlerRefreshes(pkg string, files []*ast.File) []Finding {
	var out []Finding
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			found := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if refreshesLiveStore(n) {
					found = true
				}
				return !found
			})
			if found {
				out = append(out, Finding{Kind: HandlerRefresh, Package: pkg, Name: funcName(fn)})
			}
		}
	}
	sortFindings(out)
	return out
}

// HandlerConfigRefreshes reports, once per function and method, each call a function in files makes
// to a method named in refreshers (see LiveStoreRefreshers) on a selector or variable named config,
// store or Config, the fields a handler holds the configuration type in.
func HandlerConfigRefreshes(pkg string, files []*ast.File, refreshers map[string]bool) []Finding {
	var out []Finding
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			via := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if method := configCall(n); refreshers[method] {
					via["Config."+method] = true
				}
				return true
			})
			for method := range via {
				out = append(out, Finding{Kind: HandlerRefresh, Package: pkg, Name: funcName(fn), Via: method})
			}
		}
	}
	sortFindings(out)
	return out
}

// configCall returns the method n calls on a selector or variable named config, store or Config,
// and "" when n is no such call.
func configCall(n ast.Node) string {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return ""
	}
	fun, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	switch lastName(fun.X) {
	case "config", "store", "Config":
		return fun.Sel.Name
	}
	return ""
}

// LiveStoreRefreshers returns the methods of type recv in files that refresh the live store (see
// refreshesLiveStore), directly or through another method of recv or a function of the same
// package.
func LiveStoreRefreshers(files []*ast.File, recv string) map[string]bool {
	p := index(files)
	out := map[string]bool{}
	for name, fn := range p.methods[recv] {
		if p.refreshes(fn, map[*ast.FuncDecl]bool{}) {
			out[name] = true
		}
	}
	return out
}

// refreshes reports whether fn refreshes the live store, following calls to functions of the
// package and to methods of fn's receiver; seen stops a cycle.
func (p pkgIndex) refreshes(fn *ast.FuncDecl, seen map[*ast.FuncDecl]bool) bool {
	if seen[fn] {
		return false
	}
	seen[fn] = true
	recvVar, recv := "", ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvVar, recv = fn.Recv.List[0].Names[0].Name, recvType(fn)
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if refreshesLiveStore(n) {
			found = true
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if callee := p.funcs[fun.Name]; callee != nil && p.refreshes(callee, seen) {
				found = true
			}
		case *ast.SelectorExpr:
			if recvVar != "" && isIdent(fun.X, recvVar) {
				if callee := p.methods[recv][fun.Sel.Name]; callee != nil && p.refreshes(callee, seen) {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// refreshesLiveStore reports whether n calls Refresh or RefreshKind on a selector or variable named
// LiveStore, or a function named RefreshLiveStore.
func refreshesLiveStore(n ast.Node) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "RefreshLiveStore"
	case *ast.SelectorExpr:
		if fun.Sel.Name == "RefreshLiveStore" {
			return true
		}
		return (fun.Sel.Name == "Refresh" || fun.Sel.Name == "RefreshKind") && lastName(fun.X) == "LiveStore"
	}
	return false
}

// ManagerWrites reports each config-store write a method of recv in files named in methods
// reaches: directly, through another method of recv or a function of the same package, or through
// a method named in writers called on a selector or variable named Config.
func ManagerWrites(pkg string, files []*ast.File, recv string, methods, writers map[string]bool) []Finding {
	p := index(files)
	var out []Finding
	for name, fn := range p.methods[recv] {
		if !methods[name] {
			continue
		}
		for _, via := range p.writes(fn, writers, managerConfigNames) {
			out = append(out, Finding{Kind: ManagerWrite, Package: pkg, Name: recv + "." + name, Via: via})
		}
	}
	sortFindings(out)
	return out
}

// pkgIndex holds a package's functions by name and its methods by receiver type and name, so a
// call inside the package can be followed.
type pkgIndex struct {
	funcs   map[string]*ast.FuncDecl
	methods map[string]map[string]*ast.FuncDecl
}

// index builds the pkgIndex of files.
func index(files []*ast.File) pkgIndex {
	p := pkgIndex{funcs: map[string]*ast.FuncDecl{}, methods: map[string]map[string]*ast.FuncDecl{}}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Recv == nil {
				p.funcs[fn.Name.Name] = fn
				continue
			}
			recv := recvType(fn)
			if p.methods[recv] == nil {
				p.methods[recv] = map[string]*ast.FuncDecl{}
			}
			p.methods[recv][fn.Name.Name] = fn
		}
	}
	return p
}

// The selectors and variables the configuration type is reached through: Config in a manager, and
// config, store or Config in a handler.
var (
	managerConfigNames = map[string]bool{"Config": true}
	handlerConfigNames = map[string]bool{"Config": true, "config": true, "store": true}
)

// writes returns the config-store writes fn reaches, sorted, as "ConfigStore.Method" or
// "Config.Method", following calls to functions of the package and to methods of fn's receiver.
// configNames are the selectors and variables a configuration method is called on.
func (p pkgIndex) writes(fn *ast.FuncDecl, writers, configNames map[string]bool) []string {
	found := map[string]bool{}
	p.collectWrites(fn, writers, configNames, found, map[*ast.FuncDecl]bool{})
	return sortedKeys(found)
}

// writesIn returns the config-store writes node, a part of fn's body, reaches, sorted, as writes
// does.
func (p pkgIndex) writesIn(fn *ast.FuncDecl, node ast.Node, writers, configNames map[string]bool) []string {
	found := map[string]bool{}
	p.collectWritesIn(fn, node, writers, configNames, found, map[*ast.FuncDecl]bool{fn: true})
	return sortedKeys(found)
}

// sortedKeys returns the keys of set, sorted.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

// collectWrites adds the writes fn reaches to found; seen stops a cycle.
func (p pkgIndex) collectWrites(fn *ast.FuncDecl, writers, configNames, found map[string]bool, seen map[*ast.FuncDecl]bool) {
	if seen[fn] {
		return
	}
	seen[fn] = true
	p.collectWritesIn(fn, fn.Body, writers, configNames, found, seen)
}

// collectWritesIn adds the writes node, a part of fn's body, reaches to found; seen stops a cycle.
func (p pkgIndex) collectWritesIn(fn *ast.FuncDecl, node ast.Node, writers, configNames, found map[string]bool, seen map[*ast.FuncDecl]bool) {
	recvVar, recv := "", ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvVar, recv = fn.Recv.List[0].Names[0].Name, recvType(fn)
	}
	aliases := storeAliases(fn.Body)
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if callee := p.funcs[fun.Name]; callee != nil {
				p.collectWrites(callee, writers, configNames, found, seen)
			}
		case *ast.SelectorExpr:
			on, method := lastName(fun.X), fun.Sel.Name
			switch {
			case (on == "ConfigStore" || on == "configStore" || aliases[on] && isIdent(fun.X, on)) && storeWrite(method):
				found["ConfigStore."+method] = true
			case configNames[on] && writers[method]:
				found["Config."+method] = true
			case recvVar != "" && isIdent(fun.X, recvVar):
				if callee := p.methods[recv][method]; callee != nil {
					p.collectWrites(callee, writers, configNames, found, seen)
				}
			}
		}
		return true
	})
}

// Rollbacks reports each config-store write a function in files, a handler's package, makes in the
// branch that handles a failed manager call: the body of an if whose condition compares an error to
// nil (alone or as the first operand of &&), where that error is assigned, in the if's init or the
// statement just before it, from a call that reaches a manager. A call reaches a manager when it is
// made on a selector or variable named manager or ending in Manager, or calls a function of the
// package, or a method of the caller's receiver, that makes one. A write counts directly, through a
// function or method of the package, or through a method named in writers called on config, store
// or Config, in any branch inside it, one that tells the failure apart as saved but not applied
// included: the write stands whatever the manager answered. A function is one finding per write it
// reaches this way.
func Rollbacks(pkg string, files []*ast.File, writers map[string]bool) []Finding {
	p := index(files)
	var out []Finding
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			via := map[string]bool{}
			// check records the writes in branch's body when branch handles a failed manager call made
			// in its init or, when it has none, in prev, the statement just before it.
			check := func(branch *ast.IfStmt, prev ast.Stmt) {
				errVar := nilChecked(branch.Cond)
				if errVar == "" {
					return
				}
				source := branch.Init
				if source == nil {
					source = prev
				}
				call := assignedCall(source, errVar)
				if call == nil || !p.reachesManager(fn, call, map[*ast.FuncDecl]bool{}) {
					return
				}
				for _, write := range p.writesIn(fn, branch.Body, writers, handlerConfigNames) {
					via[write] = true
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				list := stmtList(n)
				for i, stmt := range list {
					branch, ok := stmt.(*ast.IfStmt)
					if !ok {
						continue
					}
					var prev ast.Stmt
					if i > 0 {
						prev = list[i-1]
					}
					check(branch, prev)
				}
				// An else if is in no statement list, so its condition can only name an error its own
				// init assigned.
				if outer, ok := n.(*ast.IfStmt); ok {
					if elseIf, ok := outer.Else.(*ast.IfStmt); ok {
						check(elseIf, nil)
					}
				}
				return true
			})
			for _, write := range sortedKeys(via) {
				out = append(out, Finding{Kind: Rollback, Package: pkg, Name: funcName(fn), Via: write})
			}
		}
	}
	sortFindings(out)
	return out
}

// stmtList returns the statements n holds in order: a block's, or a case or select clause's body.
func stmtList(n ast.Node) []ast.Stmt {
	switch b := n.(type) {
	case *ast.BlockStmt:
		return b.List
	case *ast.CaseClause:
		return b.Body
	case *ast.CommClause:
		return b.Body
	}
	return nil
}

// nilChecked returns the variable cond compares to nil with !=, alone or as the first operand of
// &&, and "" for any other condition.
func nilChecked(cond ast.Expr) string {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok {
		return ""
	}
	if bin.Op == token.LAND {
		return nilChecked(bin.X)
	}
	if bin.Op != token.NEQ || !isIdent(bin.Y, "nil") {
		return ""
	}
	if id, ok := bin.X.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// assignedCall returns the call stmt assigns to the variable name, and nil when stmt assigns it no
// call.
func assignedCall(stmt ast.Stmt, name string) *ast.CallExpr {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok {
		return nil
	}
	for i, lhs := range assign.Lhs {
		if !isIdent(lhs, name) {
			continue
		}
		rhs := assign.Rhs[0]
		if len(assign.Rhs) == len(assign.Lhs) {
			rhs = assign.Rhs[i]
		}
		call, _ := rhs.(*ast.CallExpr)
		return call
	}
	return nil
}

// isManager reports whether expr names a manager: a selector or variable named manager or ending
// in Manager.
func isManager(expr ast.Expr) bool {
	name := lastName(expr)
	return name == "manager" || strings.HasSuffix(name, "Manager")
}

// reachesManager reports whether call, made in fn, reaches a manager (see Rollbacks); seen stops a
// cycle.
func (p pkgIndex) reachesManager(fn *ast.FuncDecl, call *ast.CallExpr, seen map[*ast.FuncDecl]bool) bool {
	var callee *ast.FuncDecl
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		callee = p.funcs[fun.Name]
	case *ast.SelectorExpr:
		if isManager(fun.X) {
			return true
		}
		if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 && isIdent(fun.X, fn.Recv.List[0].Names[0].Name) {
			callee = p.methods[recvType(fn)][fun.Sel.Name]
		}
	}
	if callee == nil || seen[callee] {
		return false
	}
	seen[callee] = true
	found := false
	ast.Inspect(callee.Body, func(n ast.Node) bool {
		if inner, ok := n.(*ast.CallExpr); ok && !found && p.reachesManager(callee, inner, seen) {
			found = true
		}
		return !found
	})
	return found
}

// storeAliases returns the local variables body assigns from the config store, so a write through
// one (store := s.Config.ConfigStore; store.DeleteThing(...)) counts as a write through the field.
func storeAliases(body *ast.BlockStmt) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && len(s.Lhs) > 0 && isConfigStore(s.Rhs[0]) {
				if id, ok := s.Lhs[0].(*ast.Ident); ok {
					out[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			if len(s.Values) == 1 && len(s.Names) > 0 && isConfigStore(s.Values[0]) {
				out[s.Names[0].Name] = true
			}
		}
		return true
	})
	return out
}

// isConfigStore reports whether expr names the config store: a selector or variable named
// ConfigStore or configStore, possibly behind a type assertion or parentheses.
func isConfigStore(expr ast.Expr) bool {
	for {
		switch e := expr.(type) {
		case *ast.TypeAssertExpr:
			expr = e.X
			continue
		case *ast.ParenExpr:
			expr = e.X
			continue
		}
		break
	}
	name := lastName(expr)
	return name == "ConfigStore" || name == "configStore"
}

// storeWrite reports whether a config-store method writes.
func storeWrite(method string) bool {
	if slices.Contains(storeReadNames, method) {
		return false
	}
	for _, prefix := range storeReadPrefixes {
		if strings.HasPrefix(method, prefix) {
			return false
		}
	}
	return true
}

// lastName returns the name an expression ends in: an identifier's name or a selector's last
// name, and "" for anything else.
func lastName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.ParenExpr:
		return lastName(e.X)
	}
	return ""
}

// isIdent reports whether expr, parenthesised or not, is the identifier name.
func isIdent(expr ast.Expr, name string) bool {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

// recvType returns the name of a method's receiver type, without a pointer or type parameters.
func recvType(fn *ast.FuncDecl) string {
	t := fn.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	switch e := t.(type) {
	case *ast.IndexExpr:
		t = e.X
	case *ast.IndexListExpr:
		t = e.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// funcName returns Type.Method for a method and the function's name otherwise.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv != nil {
		return recvType(fn) + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// sortFindings orders findings by kind, package and name.
func sortFindings(out []Finding) {
	slices.SortFunc(out, func(a, b Finding) int { return strings.Compare(a.String(), b.String()) })
}

// Compare checks findings against the allowlist at path, one entry per line, tab-separated: kind,
// package, name, "group: reason". Blank lines and lines starting with # are skipped, and so is an
// entry whose kind kinds does not name, when kinds names any. It returns the findings no entry
// names, and the entries that name no finding. An entry without a group and a reason is an error.
func Compare(findings []Finding, path string, kinds ...string) (unlisted []Finding, stale []string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	listed := map[string]string{}
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := scanner.Text()
		if strings.TrimSpace(text) == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.SplitN(text, "\t", 4)
		if len(fields) != 4 || !hasReason(fields[3]) {
			return nil, nil, fmt.Errorf("%s:%d: want kind, package, name and \"group: reason\" separated by tabs", path, line)
		}
		if len(kinds) > 0 && !slices.Contains(kinds, fields[0]) {
			continue
		}
		listed[strings.Join(fields[:3], "\t")] = text
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}
	for _, f := range findings {
		if _, ok := listed[f.String()]; ok {
			delete(listed, f.String())
			continue
		}
		unlisted = append(unlisted, f)
	}
	for _, entry := range listed {
		stale = append(stale, entry)
	}
	slices.Sort(stale)
	return unlisted, stale, nil
}

// hasReason reports whether an allowlist field reads "group: reason" with both parts non-empty.
func hasReason(field string) bool {
	group, reason, ok := strings.Cut(field, ":")
	return ok && strings.TrimSpace(group) != "" && strings.TrimSpace(reason) != ""
}
