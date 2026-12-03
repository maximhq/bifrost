// Package managersplit is the lint rule that keeps handlers and managers on their own sides: a
// handler does the database work and a manager makes memory follow. It reports a handler that
// refreshes the live store itself, and a manager method that writes the config store, directly,
// through a function or method of its own package, or through a method of the configuration type
// that does. What it finds is checked against an allowlist that gives each exception its reason.
// It is a module of its own under tests/, with no dependencies, so any module can run the same
// rule over its own tree.
//
// It is a syntax check. It sees the config store through a selector or variable named
// ConfigStore or configStore, or a local variable assigned from one; the configuration type
// through a selector or variable named Config; and the live store through one named LiveStore or a
// call to RefreshLiveStore. A call through any other alias is not seen.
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
	storeReadNames    = []string{"Close", "DB", "ExecuteTransaction", "MCPEndpointSlugTaken", "Ping", "RefreshConnectionPool", "RetryOnNotFound", "RunMigration", "ScopedDB", "TryAcquireLock"}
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

// StoreWriters returns the methods of type recv in files that write the config store, directly or
// through another method of recv or a function of the same package.
func StoreWriters(files []*ast.File, recv string) map[string]bool {
	pkg := index(files)
	out := map[string]bool{}
	for name, fn := range pkg.methods[recv] {
		if len(pkg.writes(fn, nil)) > 0 {
			out[name] = true
		}
	}
	return out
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
		for _, via := range p.writes(fn, writers) {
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

// writes returns the config-store writes fn reaches, sorted, as "ConfigStore.Method" or
// "Config.Method", following calls to functions of the package and to methods of fn's receiver.
func (p pkgIndex) writes(fn *ast.FuncDecl, writers map[string]bool) []string {
	found := map[string]bool{}
	p.collectWrites(fn, writers, found, map[*ast.FuncDecl]bool{})
	out := make([]string, 0, len(found))
	for via := range found {
		out = append(out, via)
	}
	slices.Sort(out)
	return out
}

// collectWrites adds the writes fn reaches to found; seen stops a cycle.
func (p pkgIndex) collectWrites(fn *ast.FuncDecl, writers, found map[string]bool, seen map[*ast.FuncDecl]bool) {
	if seen[fn] {
		return
	}
	seen[fn] = true
	recvVar, recv := "", ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvVar, recv = fn.Recv.List[0].Names[0].Name, recvType(fn)
	}
	aliases := storeAliases(fn.Body)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if callee := p.funcs[fun.Name]; callee != nil {
				p.collectWrites(callee, writers, found, seen)
			}
		case *ast.SelectorExpr:
			on, method := lastName(fun.X), fun.Sel.Name
			switch {
			case (on == "ConfigStore" || on == "configStore" || aliases[on] && isIdent(fun.X, on)) && storeWrite(method):
				found["ConfigStore."+method] = true
			case on == "Config" && writers[method]:
				found["Config."+method] = true
			case recvVar != "" && isIdent(fun.X, recvVar):
				if callee := p.methods[recv][method]; callee != nil {
					p.collectWrites(callee, writers, found, seen)
				}
			}
		}
		return true
	})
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

// isIdent reports whether expr is the identifier name.
func isIdent(expr ast.Expr, name string) bool {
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
// package, name, "group: reason". Blank lines and lines starting with # are skipped. It returns
// the findings no entry names, and the entries that name no finding. An entry without a group and
// a reason is an error.
func Compare(findings []Finding, path string) (unlisted []Finding, stale []string, err error) {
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
