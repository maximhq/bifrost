// Package codemodeparity finds code mode tests that run Starlark and have no JavaScript twin. A
// test reaches Starlark code mode when its body runs a script, reads a stub or builds a Starlark
// host; it is twinned when it runs in every language itself, when a test of its name in JavaScript
// drives JavaScript and does not always skip, or when the allowlist says why it cannot have one.
// What a test runs is read from its syntax, so comments and strings never count.
package codemodeparity

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Test is one test or benchmark function.
type Test struct {
	Package     string // the directory, relative to the repository root
	Name        string
	Body        string
	Calls       map[string]bool // the functions its code calls, as "F" and "pkg.F", comments never counted
	JSArgument  bool            // it uses the JavaScript language (passed, listed or set), not only compares to it
	SkipsAlways bool            // a statement of its body skips it unconditionally
	Exercises   bool            // it calls something besides setup and test plumbing (see exercising)
	Names       map[string]bool // the identifiers and pkg.Name selectors of its code, comments never counted
	Literals    []string        // the values of its string literals
}

// Key names a test as "<package>.<name>".
func (t Test) Key() string { return t.Package + "." + t.Name }

// starlarkCode are the names whose use in a body's code runs or reads Starlark code mode: a
// package name stands for any selector on it.
var starlarkCode = []string{
	"starlarkcm", "starlark.Engine", "NewStarlarkCodeMode", "runSandbox", "CreateExecuteToolCodeCall",
	"HandleExecuteToolCode", "ToolTypeExecuteToolCode",
}

// starlarkText is what a body's string literals hold when they are Starlark code mode source or a
// stub path: a literal, never a comment or the test's own Go code. A literal that is exactly
// executeToolCode names the tool a call sends a script to.
var starlarkText = []string{".pyi", "result = "}

// readsStarlark reports whether t's code names Starlark code mode or its string literals hold it.
func readsStarlark(t Test) bool {
	for _, name := range starlarkCode {
		if t.Names[name] {
			return true
		}
	}
	for _, literal := range t.Literals {
		if literal == "executeToolCode" || containsAny(literal, starlarkText) {
			return true
		}
	}
	return false
}

// languageRunners are the functions a test that runs in every language calls; any function of
// the codemodeconformance package counts too.
var languageRunners = []string{"forEachLanguage", "forEachLanguageB", "forEachCodeModeLanguage", "CreateExecuteToolCodeCallFor"}

// javaScriptDrivers are the functions a test that drives a JavaScript code mode calls.
var javaScriptDrivers = []string{"javaScriptExecutor", "jsCodeMode", "quickjs.Engine", "jsInternalClient"}

// Scan reads the test functions of every _test.go file under dirs, relative to root.
func Scan(root string, dirs ...string) ([]Test, error) {
	var tests []Test
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, filepath.Dir(path))
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Body == nil {
					continue
				}
				if !strings.HasPrefix(fn.Name.Name, "Test") && !strings.HasPrefix(fn.Name.Name, "Benchmark") {
					continue
				}
				body := string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
				tests = append(tests, newTest(filepath.ToSlash(rel), fn.Name.Name, body, fn.Body))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return tests, nil
}

// newTest reads what the guard needs of a test from its body's syntax, so a comment or a string
// naming a function never counts as calling it.
func newTest(pkg, name, body string, block *ast.BlockStmt) Test {
	t := Test{Package: pkg, Name: name, Body: body, Calls: map[string]bool{}, Names: map[string]bool{}}
	compared := map[ast.Node]bool{}  // operands of a comparison, which only read a language
	discarded := map[ast.Node]bool{} // what an assignment to _ drops: never reaches anything
	ast.Inspect(block, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			compared[node.X], compared[node.Y] = true, true
		case *ast.AssignStmt:
			blank := true
			for _, lhs := range node.Lhs {
				if ident, ok := lhs.(*ast.Ident); !ok || ident.Name != "_" {
					blank = false
				}
			}
			if blank {
				for _, rhs := range node.Rhs {
					ast.Inspect(rhs, func(inner ast.Node) bool {
						discarded[inner] = true
						return true
					})
				}
			}
		case *ast.SelectorExpr:
			if pkgIdent, ok := node.X.(*ast.Ident); ok {
				t.Names[pkgIdent.Name] = true
				t.Names[pkgIdent.Name+"."+node.Sel.Name] = true
			}
			t.Names[node.Sel.Name] = true
			if node.Sel.Name == "CodeModeLanguageJavaScript" && !compared[node] && !discarded[node] {
				t.JSArgument = true
			}
		case *ast.Ident:
			t.Names[node.Name] = true
			if node.Name == "javaScriptCallExample" && !discarded[node] {
				t.JSArgument = true
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if value, err := strconv.Unquote(node.Value); err == nil {
					t.Literals = append(t.Literals, value)
				}
			}
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			t.Calls[fn.Name] = true
			t.Exercises = t.Exercises || exercising("", fn.Name)
		case *ast.SelectorExpr:
			t.Calls[fn.Sel.Name] = true
			receiver := ""
			if pkgIdent, ok := fn.X.(*ast.Ident); ok {
				t.Calls[pkgIdent.Name+"."+fn.Sel.Name] = true
				receiver = pkgIdent.Name
			}
			t.Exercises = t.Exercises || exercising(receiver, fn.Sel.Name)
		}
		return true
	})
	for _, stmt := range block.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		if call, ok := expr.X.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && strings.HasPrefix(sel.Sel.Name, "Skip") {
				t.SkipsAlways = true
			}
		}
	}
	return t
}

// ParseTest builds a Test from a function body's source, for the guard's own tests.
func ParseTest(pkg, name, body string) (Test, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "t.go", "package p\nfunc "+name+"(t *testing.T) "+body, 0)
	if err != nil {
		return Test{}, err
	}
	return newTest(pkg, name, body, file.Decls[0].(*ast.FuncDecl).Body), nil
}

// runsEveryLanguage reports whether t calls a function that runs it in every language.
func runsEveryLanguage(t Test) bool {
	for name := range t.Calls {
		if strings.HasPrefix(name, "codemodeconformance.") {
			return true
		}
	}
	return callsAny(t, languageRunners)
}

// drivesJavaScript reports whether t runs JavaScript code mode: in the JavaScript engine's
// package, in every language, through a JavaScript driver, or with the JavaScript language passed,
// listed or set rather than only compared against, in a test that exercises something with it.
func drivesJavaScript(t Test) bool {
	return strings.HasSuffix(t.Package, "/quickjs") || runsEveryLanguage(t) || callsAny(t, javaScriptDrivers) || (t.JSArgument && t.Exercises)
}

// setupPattern matches the names of functions that only build what a test then uses: a manager,
// a host, an engine, a context, a client, a tool call to send.
var setupPattern = regexp.MustCompile(`(?i)^(setup|new|make|create|register|attached|js[A-Z]|engine$)`)

// plumbing are the receivers whose calls are test plumbing or utilities, never the code under
// test: assertions, the testing.T, B or F, and packages a test uses for data.
var plumbing = map[string]bool{"assert": true, "require": true, "t": true, "b": true, "f": true, "schemas": true, "json": true, "sonic": true,
	"strings": true, "fmt": true, "time": true, "errors": true, "context": true, "sync": true, "atomic": true, "os": true, "filepath": true,
	"strconv": true, "slices": true, "maps": true, "sort": true}

// builtins are Go's predeclared functions.
var builtins = map[string]bool{"len": true, "cap": true, "make": true, "new": true, "append": true, "copy": true, "delete": true,
	"panic": true, "recover": true, "print": true, "println": true, "min": true, "max": true, "clear": true}

// exercising reports whether a call of name, on receiver (a package or variable, empty for a
// plain function), exercises code under test: it is neither setup (setupPattern), plumbing nor
// a builtin. A twin that only builds a manager and drops it exercises nothing.
func exercising(receiver, name string) bool {
	if plumbing[receiver] || (receiver == "" && builtins[name]) {
		return false
	}
	return !setupPattern.MatchString(name)
}

// callsAny reports whether t calls any of names.
func callsAny(t Test, names []string) bool {
	for _, name := range names {
		if t.Calls[name] {
			return true
		}
	}
	return false
}

// containsAny reports whether s holds any of subs.
func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// twinNames are the names a JavaScript twin of name may have.
func twinNames(name string) []string {
	prefix := "Test"
	if strings.HasPrefix(name, "Benchmark") {
		prefix = "Benchmark"
	}
	rest := strings.TrimPrefix(name, prefix)
	return []string{
		name + "_JavaScript",
		strings.Replace(name, "Starlark", "JavaScript", 1),
		prefix + "JavaScript" + rest,
	}
}

// Untwinned returns the keys of the tests that reach Starlark code mode with no JavaScript twin.
func Untwinned(tests []Test) []string {
	byPackage := map[string]map[string]Test{}
	for _, t := range tests {
		if byPackage[t.Package] == nil {
			byPackage[t.Package] = map[string]Test{}
		}
		byPackage[t.Package][t.Name] = t
	}
	var out []string
	for _, t := range tests {
		if !readsStarlark(t) || drivesJavaScript(t) {
			continue
		}
		// A twin by name counts only when it drives JavaScript itself, exercises what it builds
		// rather than only building it, and does not always skip.
		twinned := false
		for _, name := range twinNames(t.Name) {
			if twin, ok := byPackage[t.Package][name]; ok && name != t.Name && drivesJavaScript(twin) && twin.Exercises && !twin.SkipsAlways {
				twinned = true
			}
		}
		if !twinned {
			out = append(out, t.Key())
		}
	}
	sort.Strings(out)
	return out
}

// Allowlist reads path: one entry per line, tab-separated: "<package>.<name>", a group (na,
// neutral or blocked) and the reason, which for na names the nearest JavaScript test as
// "nearest: <package>.<name>".
func Allowlist(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries := map[string]string{}
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		text := scanner.Text()
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.SplitN(text, "\t", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("%s:%d: want key, group and reason separated by tabs", path, line)
		}
		switch fields[1] {
		case "na", "neutral", "blocked":
		default:
			return nil, fmt.Errorf("%s:%d: unknown group %q", path, line, fields[1])
		}
		entries[fields[0]] = fields[1] + "\t" + fields[2]
	}
	return entries, scanner.Err()
}
