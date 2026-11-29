// Package callerkeyed is the lint rule that keeps every store holding something for a caller in the
// caller-keyed cache contract: a live-store table or cache created with a "// caller-keyed: <store>"
// comment right above it must name a store a callerkeyedcaches_test.go file covers, and a table
// indexed by owner (livestore.OwnedBy) must carry that comment. It is a module of its own under
// tests/, with no dependencies, so any module can run the same rule over its own tree.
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

// findings is what a check reports: tables indexed by owner without a marker, markers naming a
// store no contract covers, and markers above no table or cache.
type findings struct {
	unmarked, uncovered, stray []string
}

// creation is one NewTable or NewCache call: where it is, the store its marker names ("" for none)
// and whether it indexes its entries by owner.
type creation struct {
	pos   string
	store string
	owned bool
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
			case c.store == "" && c.owned:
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
// line above it, and deletes from markers every marker it uses, so what is left above no call.
func creations(fset *token.FileSet, file *ast.File, markers map[int]string) []creation {
	var out []creation
	ast.Inspect(file, func(n ast.Node) bool {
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
			if inner, ok := arg.(*ast.CallExpr); ok && isCall(inner.Fun, "OwnedBy") {
				c.owned = true
			}
		}
		out = append(out, c)
		return true
	})
	return out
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
// covers passes, an owner-indexed table without a marker, a marker naming an uncovered store and a
// marker above no table are each reported, and an unmarked table without owners is left alone.
func TestCheckReportsEachFinding(t *testing.T) {
	const src = `package p

func build(live *livestore.Store) {
	// caller-keyed: covered tokens
	a, _ := live.NewTable[string, string](ctx, "a", livestore.OwnedBy(owners))
	b, _ := live.NewTable[string, string](ctx, "b", livestore.OwnedBy(owners))
	// caller-keyed: forgotten tickets
	c, _ := live.NewCache[string](ctx, "c")
	d, _ := live.NewTable[string, string](ctx, "d")
	// caller-keyed: nothing below
	_, _, _, _ = a, b, c, d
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
	if !slices.Equal(got.unmarked, []string{"p.go:6"}) {
		t.Errorf("unmarked = %v, want the owner-indexed table b", got.unmarked)
	}
	if !slices.Equal(got.uncovered, []string{"p.go:8 (forgotten tickets)"}) {
		t.Errorf("uncovered = %v, want the cache c", got.uncovered)
	}
	if !slices.Equal(got.stray, []string{"p.go:10 (nothing below)"}) {
		t.Errorf("stray = %v, want the marker above no table", got.stray)
	}
}

// TestRepositoryKeepsCallerKeyedStoresInTheContract fails on a table indexed by owner without a
// "// caller-keyed: <store>" comment right above it, on a marked table or cache whose store no
// callerkeyedcaches_test.go names, and on a marker above no table or cache. A store that holds
// something for a caller (keyed by a user, a virtual key or a token issued to one) gets the comment
// and a row in the contract, which checks it is cleared on every path that removes the caller or
// changes its access. It scans the repository root, two levels up; tests/ (this module included),
// examples/ and the git-ignored scratch directory are not scanned.
func TestRepositoryKeepsCallerKeyedStoresInTheContract(t *testing.T) {
	fset, files, contracts := scan(t, filepath.Join("..", ".."), "tests", "examples", "tmp")
	got := check(fset, files, contracts)
	for _, pos := range got.unmarked {
		t.Errorf("%s: a table indexed by owner needs a %q comment naming its store in the contract", pos, "// "+marker+" <store>")
	}
	for _, pos := range got.uncovered {
		t.Errorf("%s: no %s names this caller-keyed store; add its row", pos, contractFile)
	}
	for _, pos := range got.stray {
		t.Errorf("%s: a caller-keyed comment above no table or cache", pos)
	}
}
