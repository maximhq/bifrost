package utils

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestPayloadParseErrorQuotesNoPayload: the description of a failed parse names
// the error's type and the payload's length, never the payload or the parser's
// text, and does not wrap the parser error.
func TestPayloadParseErrorQuotesNoPayload(t *testing.T) {
	payload := []byte(`{"bytes": secret-marker-81 not json`)
	var v map[string]any
	parseErr := sonic.Unmarshal(payload, &v)
	if parseErr == nil || !strings.Contains(parseErr.Error(), "secret-marker-81") {
		t.Fatalf("the parser error is expected to quote the payload: %v", parseErr)
	}
	err := PayloadParseError(parseErr, len(payload))
	if strings.Contains(err.Error(), "secret-marker-81") {
		t.Fatalf("the description quotes the payload: %s", err)
	}
	if !strings.HasSuffix(err.Error(), ", 35 bytes") {
		t.Errorf("the description does not give the payload length: %s", err)
	}
	if errors.Unwrap(err) != nil || errors.Is(err, parseErr) {
		t.Errorf("the description wraps the parser error, which quotes the payload")
	}
}

// TestNewPayloadUnmarshalErrorQuotesNoPayload: the error for a provider response
// that failed to parse quotes no payload in its message or in the wrapped error the
// caller receives as its "error" field, and the shared unary path returns it.
func TestNewPayloadUnmarshalErrorQuotesNoPayload(t *testing.T) {
	payload := []byte(`{"choices": secret-marker-82 not json`)
	var v map[string]any
	parseErr := sonic.Unmarshal(payload, &v)
	bifrostErr := NewPayloadUnmarshalError(parseErr, len(payload))
	wire, err := json.Marshal(bifrostErr.Error)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(wire), "secret-marker-82") {
		t.Fatalf("the error sent to the caller quotes the payload: %s", wire)
	}
	if NewPayloadUnmarshalError(nil, 3).Error.Error != nil {
		t.Error("a nil parser error must wrap nothing")
	}
	var out map[string]any
	_, _, handled := HandleProviderResponse(payload, &out, nil, false, false)
	if handled == nil {
		t.Fatal("an unreadable response was accepted")
	}
	if wire, _ := json.Marshal(handled.Error); strings.Contains(string(wire), "secret-marker-82") {
		t.Fatalf("the shared unary path quotes the payload: %s", wire)
	}
	raw := NewPayloadRawResponseUnmarshalError(parseErr, len(payload))
	if raw.Error.Message != schemas.ErrProviderRawResponseUnmarshal {
		t.Errorf("raw response parse message = %q, want %q", raw.Error.Message, schemas.ErrProviderRawResponseUnmarshal)
	}
	if wire, _ := json.Marshal(raw.Error); strings.Contains(string(wire), "secret-marker-82") {
		t.Fatalf("the raw response parse error quotes the payload: %s", wire)
	}
	if NewPayloadRawResponseUnmarshalError(nil, 3).Error.Error != nil {
		t.Error("a nil raw response parser error must wrap nothing")
	}
}

var parseWords = regexp.MustCompile(`(?i)pars|unmarshal|decod`)

// parseLogAllowed lists log arguments that carry no parser error over payload bytes,
// keyed file:argument:format, with the reason.
var parseLogAllowed = map[string]string{
	"gemini/gemini.go:err:Failed to decode base64 audio data: %v":      "a base64 error names only a byte offset",
	"bedrock/bedrock.go:err:Error decoding EventStream message: %v":    "an EventStream framing error (length, checksum) quotes no payload bytes",
	"bedrock/bedrock.go:err:error decoding %s EventStream message: %v": "an EventStream framing error (length, checksum) quotes no payload bytes",
}

// unmarshalSentinels are the messages whose wrapped error is a parser error over a
// provider payload.
var unmarshalSentinels = map[string]bool{
	"ErrProviderResponseUnmarshal":    true,
	"ErrProviderRawResponseUnmarshal": true,
	"ErrProviderRawRequestUnmarshal":  true,
}

// callName is the name a call is made by: the function, or the method's selector.
func callName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// rawParseErrorSites returns every call in file (named rel in the report) that
// returns or logs a parser error over provider payload bytes as it is:
//   - NewBifrostOperationError with an unmarshal sentinel and a wrapped error that is
//     neither PayloadParseError nor a constant message (NewPayloadUnmarshalError and
//     NewPayloadRawResponseUnmarshalError build it sanitized);
//   - a logger call whose format names a parse, unmarshal or decode and one of whose
//     arguments carries raw error text (see sanitizer.rawErrorIn), unless
//     parseLogAllowed lists it.
//
// A variable counts as sanitized at a call only when every path reaching the call
// last assigned it PayloadParseError's result (sanitizer). An argument of another
// shape (a count, an index, a name) carries no parser error.
func rawParseErrorSites(fset *token.FileSet, file *ast.File, rel string) []string {
	var sites []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		z := &sanitizer{report: func(call *ast.CallExpr, state sanitizedState) {
			at := rel + ":" + strconv.Itoa(fset.Position(call.Pos()).Line)
			sites = append(sites, checkParseErrorCall(call, state, rel, at)...)
		}}
		z.block(fn.Body.List, sanitizedState{})
	}
	return sites
}

// sanitizedState maps each variable (its declaration, so a shadowing variable is
// another one) to whether every path so far last assigned it PayloadParseError's
// result. A variable missing from it is not sanitized.
type sanitizedState map[any]bool

// clone copies the state for one path.
func (s sanitizedState) clone() sanitizedState {
	out := make(sanitizedState, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}

// mergeStates is the state after paths join: a variable is sanitized only when it is
// on every path.
func mergeStates(paths ...sanitizedState) sanitizedState {
	out := sanitizedState{}
	if len(paths) == 0 {
		return out
	}
	for k, v := range paths[0] {
		if !v {
			continue
		}
		all := true
		for _, p := range paths[1:] {
			all = all && p[k]
		}
		out[k] = all
	}
	return out
}

// sanitizer walks a function body statement by statement, carrying a sanitizedState:
// each branch and loop body gets its own copy, merged after it (a loop body or a branch
// without else may not run), and report sees every call with the state at that call.
type sanitizer struct {
	report func(call *ast.CallExpr, state sanitizedState)
}

// varOf is the variable an identifier names: its declaration when the parser resolved
// it, else its name.
func varOf(id *ast.Ident) any {
	if id.Obj != nil {
		return id.Obj
	}
	return id.Name
}

// block walks stmts in order and returns the state after them.
func (z *sanitizer) block(stmts []ast.Stmt, state sanitizedState) sanitizedState {
	for _, st := range stmts {
		state = z.stmt(st, state)
	}
	return state
}

// assign records lhs = rhs: a variable given PayloadParseError's result is sanitized,
// any other assignment (a multi-value one included) clears it.
func (z *sanitizer) assign(lhs, rhs []ast.Expr, state sanitizedState) {
	for i, l := range lhs {
		id, ok := l.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		clean := false
		if len(lhs) == len(rhs) {
			if call, ok := rhs[i].(*ast.CallExpr); ok && callName(call) == "PayloadParseError" {
				clean = true
			}
		}
		state[varOf(id)] = clean
	}
}

// expr reports every call in n with state; a function literal's body is walked with a
// copy of the state, since it may run at any time.
func (z *sanitizer) expr(n ast.Node, state sanitizedState) {
	if n == nil {
		return
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			z.block(x.Body.List, state.clone())
			return false
		case *ast.CallExpr:
			z.report(x, state)
		}
		return true
	})
}

// stmt walks one statement and returns the state after it.
func (z *sanitizer) stmt(st ast.Stmt, state sanitizedState) sanitizedState {
	switch x := st.(type) {
	case nil:
		return state
	case *ast.BlockStmt:
		return z.block(x.List, state)
	case *ast.LabeledStmt:
		return z.stmt(x.Stmt, state)
	case *ast.AssignStmt:
		for _, r := range x.Rhs {
			z.expr(r, state)
		}
		z.assign(x.Lhs, x.Rhs, state)
		return state
	case *ast.DeclStmt:
		if gen, ok := x.Decl.(*ast.GenDecl); ok {
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, v := range vs.Values {
						z.expr(v, state)
					}
					lhs := make([]ast.Expr, len(vs.Names))
					for i, name := range vs.Names {
						lhs[i] = name
					}
					z.assign(lhs, vs.Values, state)
				}
			}
		}
		return state
	case *ast.IfStmt:
		state = z.stmt(x.Init, state)
		z.expr(x.Cond, state)
		then := z.block(x.Body.List, state.clone())
		other := state.clone()
		if x.Else != nil {
			other = z.stmt(x.Else, other)
		}
		return mergeStates(then, other)
	case *ast.ForStmt:
		state = z.stmt(x.Init, state)
		z.expr(x.Cond, state)
		body := z.block(x.Body.List, state.clone())
		body = z.stmt(x.Post, body)
		return mergeStates(state, body)
	case *ast.RangeStmt:
		z.expr(x.X, state)
		body := state.clone()
		z.assign([]ast.Expr{x.Key, x.Value}, nil, body)
		body = z.block(x.Body.List, body)
		return mergeStates(state, body)
	case *ast.SwitchStmt:
		state = z.stmt(x.Init, state)
		z.expr(x.Tag, state)
		return z.clauses(x.Body, state)
	case *ast.TypeSwitchStmt:
		state = z.stmt(x.Init, state)
		state = z.stmt(x.Assign, state)
		return z.clauses(x.Body, state)
	case *ast.SelectStmt:
		return z.clauses(x.Body, state)
	}
	z.expr(st, state)
	return state
}

// clauses walks the clauses of a switch or select, each from a copy of state, and
// merges them; without a default clause the path that runs none is merged too.
func (z *sanitizer) clauses(body *ast.BlockStmt, state sanitizedState) sanitizedState {
	var paths []sanitizedState
	hasDefault := false
	for _, c := range body.List {
		path := state.clone()
		switch cc := c.(type) {
		case *ast.CaseClause:
			hasDefault = hasDefault || cc.List == nil
			for _, e := range cc.List {
				z.expr(e, path)
			}
			path = z.block(cc.Body, path)
		case *ast.CommClause:
			hasDefault = hasDefault || cc.Comm == nil
			path = z.stmt(cc.Comm, path)
			path = z.block(cc.Body, path)
		}
		paths = append(paths, path)
	}
	if !hasDefault {
		paths = append(paths, state)
	}
	return mergeStates(paths...)
}

// errorWrappers are the calls whose result carries their arguments' text: formatting
// and error wrapping.
var errorWrappers = map[string]bool{"Errorf": true, "Sprintf": true, "Sprint": true, "Sprintln": true, "Join": true, "Wrap": true, "Wrapf": true}

// isSafeError reports whether e is a sanitized error: PayloadParseError's result, a
// constant message (errors.New or fmt.Errorf of a literal alone), or a variable
// sanitized on every path to here.
func isSafeError(e ast.Expr, state sanitizedState) bool {
	if call, ok := e.(*ast.CallExpr); ok {
		if callName(call) == "PayloadParseError" {
			return true
		}
		if (callName(call) == "New" || callName(call) == "Errorf") && len(call.Args) == 1 {
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				return true
			}
		}
	}
	if id, ok := e.(*ast.Ident); ok && state[varOf(id)] {
		return true
	}
	return false
}

// rawErrorIn reports whether a log argument carries raw error text: an error-shaped
// value (carriesErrorText) that is not a safe error, an Error() call on one, or a
// formatting or wrapping call (errorWrappers) with such an argument, at any depth.
func rawErrorIn(e ast.Expr, state sanitizedState) bool {
	if isSafeError(e, state) {
		return false
	}
	if call, ok := e.(*ast.CallExpr); ok {
		if errorWrappers[callName(call)] {
			for _, a := range call.Args {
				if rawErrorIn(a, state) {
					return true
				}
			}
			return false
		}
		if callName(call) == "Error" && len(call.Args) == 0 {
			if recv, ok := call.Fun.(*ast.SelectorExpr); ok && isSafeError(recv.X, state) {
				return false
			}
			return true
		}
	}
	return carriesErrorText(e)
}

// checkParseErrorCall returns the report lines for one call (see rawParseErrorSites),
// at the position at, with state the variables' sanitized state at the call.
func checkParseErrorCall(call *ast.CallExpr, state sanitizedState, rel, at string) []string {
	switch name := callName(call); {
	case name == "NewBifrostOperationError" && len(call.Args) == 2:
		sel, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok || !unmarshalSentinels[sel.Sel.Name] {
			return nil
		}
		if id, ok := call.Args[1].(*ast.Ident); ok && id.Name == "nil" {
			return nil
		}
		if !isSafeError(call.Args[1], state) {
			return []string{at + ": returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError"}
		}
	case name == "Warn" || name == "Error" || name == "Debug" || name == "Info":
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !strings.Contains(strings.ToLower(types.ExprString(sel.X)), "logger") || len(call.Args) < 2 {
			return nil
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return nil
		}
		format, err := strconv.Unquote(lit.Value)
		if err != nil || !strings.Contains(format, "%") || !parseWords.MatchString(format) {
			return nil
		}
		var out []string
		for _, arg := range call.Args[1:] {
			if !rawErrorIn(arg, state) {
				continue
			}
			if _, ok := parseLogAllowed[rel+":"+types.ExprString(arg)+":"+format]; ok {
				continue
			}
			out = append(out, at+": logs a raw parser error ("+types.ExprString(arg)+"); wrap it in PayloadParseError")
		}
		return out
	}
	return nil
}

// carriesErrorText reports whether a log argument is error-shaped: an identifier or a
// field whose name ends in "err", or a call to an Error method.
func carriesErrorText(arg ast.Expr) bool {
	switch a := arg.(type) {
	case *ast.Ident:
		return strings.HasSuffix(strings.ToLower(a.Name), "err")
	case *ast.SelectorExpr:
		return strings.HasSuffix(strings.ToLower(a.Sel.Name), "err")
	case *ast.CallExpr:
		return callName(a) == "Error" && len(a.Args) == 0
	}
	return false
}

// TestRawParseErrorSitesFlagsEveryForm: the guard flags a raw parser error logged
// with other arguments, logged through err.Error(), and returned under an unmarshal
// sentinel, and accepts the sanitized forms and logs that are not about parsing.
func TestRawParseErrorSitesFlagsEveryForm(t *testing.T) {
	src := `package p

func multi(index int, err error)       { logger.Warn("Failed to parse chunk %d: %v", index, err) }
func errorText(err error)              { provider.logger.Warn("Failed to parse chunk: %s", err.Error()) }
func returned(err error) any            { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err) }
func rawReturned(err error) any         { return providerUtils.NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, err) }
func wrapped(err error, n int)          { logger.Warn("Failed to parse chunk: %v", providerUtils.PayloadParseError(err, n)) }
func assigned(i int, err error, n int) {
	parseErr := providerUtils.PayloadParseError(err, n)
	logger.Warn("failed to parse line %d: %v", i, parseErr)
	logger.Debug("failed to parse line: %s", parseErr.Error())
}
func nilWrapped() any                   { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, nil) }
func constant() any                     { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, fmt.Errorf("empty response")) }
func formatted(err error) any           { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, fmt.Errorf("bad: %w", err)) }
func unrelated(ms int, err error)       { logger.Warn("request done in %d ms: %v", ms, err) }
func notAnError(index int, name string) { logger.Warn("Failed to parse chunk %d of %s", index, name) }
func reassigned(first error, payload []byte, n int) {
	err := providerUtils.PayloadParseError(first, n)
	err = sonic.Unmarshal(payload, &out)
	logger.Warn("failed to parse: %v", err)
}
func shadowed(raw error, n int, ok bool) {
	parseErr := raw
	if ok {
		parseErr := providerUtils.PayloadParseError(raw, n)
		logger.Warn("failed to parse: %v", parseErr)
	}
	logger.Warn("failed to parse: %v", parseErr)
}
func resanitized(first error, payload []byte, n int) {
	err := sonic.Unmarshal(payload, &out)
	err = providerUtils.PayloadParseError(err, n)
	logger.Warn("failed to parse: %v", err)
}
func conditional(raw error, n int, clean bool) {
	parseErr := raw
	if clean {
		parseErr = providerUtils.PayloadParseError(raw, n)
	}
	logger.Warn("failed to parse: %v", parseErr)
}
func bothBranches(raw error, n int, clean bool) {
	parseErr := raw
	if clean {
		parseErr = providerUtils.PayloadParseError(raw, n)
	} else {
		parseErr = providerUtils.PayloadParseError(raw, n+1)
	}
	logger.Warn("failed to parse: %v", parseErr)
}
func inLoop(raw error, items []int) {
	parseErr := raw
	for _, n := range items {
		parseErr = providerUtils.PayloadParseError(raw, n)
	}
	logger.Warn("failed to parse: %v", parseErr)
}
func wrappedRaw(err error) { logger.Warn("failed to parse: %v", fmt.Errorf("decode failed: %w", err)) }
func wrappedSafe(err error, n int) {
	logger.Warn("failed to parse: %v", fmt.Errorf("decode failed: %w", providerUtils.PayloadParseError(err, n)))
}
func joinedRaw(err error) { logger.Warn("failed to decode: %v", errors.Join(errors.New("x"), err)) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	// Lines 18 to 35 hold the reassignment, shadowing and resanitizing functions, 36 to 58
	// the branch and loop paths, 59 to 63 the formatting and wrapping calls.
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got := rawParseErrorSites(fset, file, "fixture.go")
	want := []string{
		"fixture.go:3: logs a raw parser error (err); wrap it in PayloadParseError",
		"fixture.go:4: logs a raw parser error (err.Error()); wrap it in PayloadParseError",
		"fixture.go:5: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError",
		"fixture.go:6: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError",
		"fixture.go:15: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError",
		"fixture.go:21: logs a raw parser error (err); wrap it in PayloadParseError",
		"fixture.go:29: logs a raw parser error (parseErr); wrap it in PayloadParseError",
		"fixture.go:41: logs a raw parser error (parseErr); wrap it in PayloadParseError",
		"fixture.go:57: logs a raw parser error (parseErr); wrap it in PayloadParseError",
		"fixture.go:59: logs a raw parser error (fmt.Errorf(\"decode failed: %w\", err)); wrap it in PayloadParseError",
		"fixture.go:63: logs a raw parser error (errors.Join(errors.New(\"x\"), err)); wrap it in PayloadParseError",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("flagged:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestProviderPayloadParseErrorsGoThroughPayloadParseError fails on a provider
// source file that returns or logs a parser error over provider payload bytes as it
// is (rawParseErrorSites): a returned unmarshal error must wrap PayloadParseError
// (NewPayloadUnmarshalError, NewPayloadRawResponseUnmarshalError), and a log about a
// failed parse must pass PayloadParseError, directly or through a variable assigned
// from it.
func TestProviderPayloadParseErrorsGoThroughPayloadParseError(t *testing.T) {
	root := ".."
	var problems []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		problems = append(problems, rawParseErrorSites(fset, file, filepath.ToSlash(rel))...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}
