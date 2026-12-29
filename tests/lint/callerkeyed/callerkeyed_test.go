// Package callerkeyed is the lint rule that keeps every store holding something for a caller in the
// caller-keyed cache contract: a live-store table or cache created with a "// caller-keyed: <store>"
// comment right above it must name a store a callerkeyedcaches_test.go file covers, and a labeled
// table or cache (livestore.WithLabels, livestore.WithCacheLabels) must carry that comment. It is a package of the
// tests/lint module, which has no dependencies, so any module can run the same rule over its own tree.
package callerkeyed

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// marker starts the comment that names a caller-keyed store.
const marker = "caller-keyed:"

// contractFile is the name of the test files whose string literals name the covered stores.
const contractFile = "callerkeyedcaches_test.go"

// findings is what a check reports: labeled tables and caches without a marker, markers naming a
// store no contract covers, and markers above no table or cache.
type findings struct {
	unmarked, uncovered, stray []string
}

// creation is one NewTable or NewCache call: where it is, the store its marker names ("" for none)
// and whether it files its entries under labels.
type creation struct {
	pos     string
	store   string
	labeled bool
}

// scan parses the Go files under root, skipping hidden directories, testdata, vendor, node_modules,
// the live store's own packages and every directory whose path relative to root starts with one of
// skip. It returns the non-test files and the contract files.
func scan(t *testing.T, root string, skip ...string) (fset *token.FileSet, files, contracts []*ast.File) {
	t.Helper()
	fset = token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if rel != "." && (strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, "livestore") || skipped(rel, skip)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		isContract := d.Name() == contractFile
		if strings.HasSuffix(path, "_test.go") && !isContract {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		if isContract {
			contracts = append(contracts, file)
		} else {
			files = append(files, file)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fset, files, contracts
}

// skipped reports whether rel is one of skip or under one.
func skipped(rel string, skip []string) bool {
	for _, s := range skip {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return true
		}
	}
	return false
}

// check reports what the rule finds in files against the stores the contracts name.
func check(fset *token.FileSet, files, contracts []*ast.File) findings {
	covered := map[string]bool{}
	for _, file := range contracts {
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil {
					covered[s] = true
				}
			}
			return true
		})
	}
	var out findings
	for _, file := range files {
		markers := map[int]string{} // the line each marker comment ends on, to its store
		for _, group := range file.Comments {
			for _, c := range group.List {
				text := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
				if store, ok := strings.CutPrefix(text, marker); ok {
					markers[fset.Position(c.End()).Line] = strings.TrimSpace(store)
				}
			}
		}
		for _, c := range creations(fset, file, markers) {
			switch {
			case c.store == "" && c.labeled:
				out.unmarked = append(out.unmarked, c.pos)
			case c.store != "" && !covered[c.store]:
				out.uncovered = append(out.uncovered, c.pos+" ("+c.store+")")
			}
		}
		for line, store := range markers {
			out.stray = append(out.stray, fset.Position(file.Pos()).Filename+":"+strconv.Itoa(line)+" ("+store+")")
		}
	}
	slices.Sort(out.unmarked)
	slices.Sort(out.uncovered)
	slices.Sort(out.stray)
	return out
}

// creations lists file's NewTable and NewCache calls, each with the store named by the marker on the
// line above it, and deletes from markers every marker it uses, so what is left above no call. A
// call is labeled when an argument holds a WithLabels or WithCacheLabels call, inline or through a
// variable its top-level declaration assigns one (see labelVars).
func creations(fset *token.FileSet, file *ast.File, markers map[int]string) []creation {
	var out []creation
	for _, decl := range file.Decls {
		vars := labelVars(decl)
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isCall(call.Fun, "NewTable", "NewCache") {
				return true
			}
			pos := fset.Position(call.Pos())
			c := creation{pos: pos.Filename + ":" + strconv.Itoa(pos.Line)}
			if store, ok := markers[pos.Line-1]; ok {
				c.store = store
				delete(markers, pos.Line-1)
			}
			for _, arg := range call.Args {
				c.labeled = c.labeled || holdsLabels(arg, vars)
			}
			out = append(out, c)
			return true
		})
	}
	return out
}

// labelVars lists the variables decl assigns a value holding a WithLabels or WithCacheLabels call,
// directly or through a variable listed before it, so options gathered before NewTable or NewCache
// count as labels. It reads one top-level declaration, so a variable of the same name elsewhere is
// not mistaken for it.
func labelVars(decl ast.Decl) map[string]bool {
	vars := map[string]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && holdsLabels(valueAt(s.Rhs, len(s.Lhs), i), vars) {
					vars[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			for i, name := range s.Names {
				if holdsLabels(valueAt(s.Values, len(s.Names), i), vars) {
					vars[name.Name] = true
				}
			}
		}
		return true
	})
	return vars
}

// valueAt returns the value assigned to the i-th of n names: its own, or the one value of a
// multi-value call, or nil when there is none.
func valueAt(values []ast.Expr, n, i int) ast.Expr {
	switch {
	case len(values) == n:
		return values[i]
	case len(values) == 1:
		return values[0]
	}
	return nil
}

// holdsLabels reports whether expr holds a WithLabels or WithCacheLabels call, or names one of vars.
func holdsLabels(expr ast.Expr, vars map[string]bool) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.CallExpr:
			found = found || isCall(e.Fun, "WithLabels", "WithCacheLabels")
		case *ast.Ident:
			found = found || vars[e.Name]
		}
		return !found
	})
	return found
}

// isCall reports whether fun, with or without type arguments and a package or receiver, names one
// of names.
func isCall(fun ast.Expr, names ...string) bool {
	switch f := fun.(type) {
	case *ast.IndexExpr:
		return isCall(f.X, names...)
	case *ast.IndexListExpr:
		return isCall(f.X, names...)
	case *ast.SelectorExpr:
		return slices.Contains(names, f.Sel.Name)
	case *ast.Ident:
		return slices.Contains(names, f.Name)
	}
	return false
}

// TestCheckReportsEachFinding checks the rule on a synthetic package: a marked store the contract
// covers passes, a labeled table or cache without a marker (its labels passed inline, through an
// options variable or appended), a marker naming an uncovered store and a marker above no table are
// each reported, and an unmarked table without labels is left alone, an options variable of the same
// name in another function included.
func TestCheckReportsEachFinding(t *testing.T) {
	const src = `package p

func build(live *livestore.Store) {
	// caller-keyed: covered tokens
	a, _ := live.NewTable[string, string](ctx, "a", livestore.WithLabels(labels))
	b, _ := live.NewTable[string, string](ctx, "b", livestore.WithLabels(labels))
	// caller-keyed: forgotten tickets
	c, _ := live.NewCache[string, string](ctx, "c", key, load)
	d, _ := live.NewTable[string, string](ctx, "d")
	e, _ := live.NewCache[string, string](ctx, "e", key, load, livestore.WithCacheLabels(labels))
	opts := []livestore.CacheOption[string]{livestore.WithCacheLabels(labels)}
	f, _ := live.NewCache[string, string](ctx, "f", key, load, opts...)
	g, _ := live.NewTable[string, string](ctx, "g", append(base, livestore.WithLabels(labels))...)
	// caller-keyed: nothing below
	_, _, _, _, _, _, _ = a, b, c, d, e, f, g
}

func other(live *livestore.Store) {
	opts := []livestore.TableOption{livestore.WithTTL(ttl)}
	h, _ := live.NewTable[string, string](ctx, "h", opts...)
	_ = h
}
`
	const contract = `package p

var rows = []string{"covered tokens"}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	contractAST, err := parser.ParseFile(fset, contractFile, contract, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	got := check(fset, []*ast.File{file}, []*ast.File{contractAST})
	if !slices.Equal(got.unmarked, []string{"p.go:10", "p.go:12", "p.go:13", "p.go:6"}) {
		t.Errorf("unmarked = %v, want the labeled tables b and g and the labeled caches e and f", got.unmarked)
	}
	if !slices.Equal(got.uncovered, []string{"p.go:8 (forgotten tickets)"}) {
		t.Errorf("uncovered = %v, want the cache c", got.uncovered)
	}
	if !slices.Equal(got.stray, []string{"p.go:14 (nothing below)"}) {
		t.Errorf("stray = %v, want the marker above no table", got.stray)
	}
}

// TestRepositoryKeepsCallerKeyedStoresInTheContract fails on a labeled table or cache without a
// "// caller-keyed: <store>" comment right above it, on a marked table or cache whose store no
// callerkeyedcaches_test.go names, and on a marker above no table or cache. A store that holds
// something for a caller (keyed by a user, a virtual key or a token issued to one) gets the comment
// and a row in the contract, which checks it is cleared on every path that removes the caller or
// changes its access. It scans the repository root, two levels up; tests/ (this module included),
// examples/ and the git-ignored scratch directory are not scanned.
func TestRepositoryKeepsCallerKeyedStoresInTheContract(t *testing.T) {
	fset, files, contracts := scan(t, filepath.Join("..", "..", ".."), "tests", "examples", "tmp")
	got := check(fset, files, contracts)
	for _, pos := range got.unmarked {
		t.Errorf("%s: a labeled table or cache needs a %q comment naming its store in the contract", pos, "// "+marker+" <store>")
	}
	for _, pos := range got.uncovered {
		t.Errorf("%s: no %s names this caller-keyed store; add its row", pos, contractFile)
	}
	for _, pos := range got.stray {
		t.Errorf("%s: a caller-keyed comment above no table or cache", pos)
	}
}
