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
	"slices"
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
	"gemini/gemini.go:err:Failed to decode base64 audio data: %v":            "a base64 error names only a byte offset",
	"bedrock/bedrock.go:err:Error decoding EventStream message: %v":          "an EventStream framing error (length, checksum) quotes no payload bytes",
	"bedrock/bedrock.go:err:error decoding %s EventStream message: %v":       "an EventStream framing error (length, checksum) quotes no payload bytes",
	"gemini/batch.go:err:gemini batch results file response parse error: %v": "geminiFileResultToBatchResultItem returns PayloadParseError's result or a constant message",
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

// rawParseErrorSites returns every site in file (named rel in the report) that hands
// raw parser text on, where a parser error is the error result of a parse call
// (parseCalls) over provider bytes and raw means not passed through PayloadParseError:
//   - an error constructor (New...Error) given a parser error, under any message, or
//     NewBifrostOperationError under an unmarshal sentinel given any error-shaped
//     value that is not sanitized (NewPayloadUnmarshalError and
//     NewPayloadRawResponseUnmarshalError build it sanitized);
//   - a log call (logSink) given a parser error, whatever its format, or whose format
//     (a literal, or the literal of an fmt.Sprintf or fmt.Errorf argument) names a
//     parse, unmarshal or decode and is given raw error text (see rawErrorIn), unless
//     parseLogAllowed lists it;
//   - a return of a parser error from a function literal passed to ParseJSONL, which
//     sends the returned error's text to the caller.
//
// The flow is tracked per variable (sanitizer): a variable is sanitized at a site only
// when every path reaching it, loop back edges, break, continue and fallthrough
// included, last assigned it PayloadParseError's result; it holds a parser error when
// any path did. A function literal called where it is written runs in that flow; any
// other literal (deferred, started as a goroutine, stored) may run later, so inside it
// an outer variable is sanitized only when every assignment to it in the function is
// PayloadParseError, and outside it a variable the literal assigns otherwise is never
// sanitized. An error returned up the stack and wrapped by a caller is not followed.
func rawParseErrorSites(fset *token.FileSet, file *ast.File, rel string) []string {
	var sites []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		z := newSanitizer(fn.Body, func(n ast.Node, lines []string) {
			at := rel + ":" + strconv.Itoa(fset.Position(n.Pos()).Line)
			for _, line := range lines {
				sites = append(sites, at+": "+line)
			}
		}, rel)
		z.block(fn.Body.List, sanitizedState{})
	}
	return sites
}

// Flags a variable carries in a sanitizedState.
const (
	varClean  uint8 = 1 << iota // last assigned PayloadParseError's result on every path
	varParsed                   // assigned a parser error on some path
)

// sanitizedState maps each variable (its declaration, so a shadowing variable is
// another one) to its flags. A variable missing from it is neither.
type sanitizedState map[any]uint8

// clone copies the state for one path.
func (s sanitizedState) clone() sanitizedState {
	out := make(sanitizedState, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}

// replace makes s hold exactly what other holds.
func (s sanitizedState) replace(other sanitizedState) {
	for k := range s {
		delete(s, k)
	}
	for k, v := range other {
		s[k] = v
	}
}

// equal reports whether s and other give every variable the same flags.
func (s sanitizedState) equal(other sanitizedState) bool {
	for k, v := range s {
		if other[k] != v {
			return false
		}
	}
	for k, v := range other {
		if s[k] != v {
			return false
		}
	}
	return true
}

// mergeStates is the state after paths join: a variable is sanitized only when it is
// on every path, and holds a parser error when it does on any.
func mergeStates(paths ...sanitizedState) sanitizedState {
	out := sanitizedState{}
	for i, p := range paths {
		for k, v := range p {
			if _, seen := out[k]; seen {
				continue
			}
			flags := v & varParsed
			clean := v&varClean != 0
			for j, q := range paths {
				if j == i {
					continue
				}
				clean = clean && q[k]&varClean != 0
				flags |= q[k] & varParsed
			}
			if clean {
				flags |= varClean
			}
			if flags != 0 {
				out[k] = flags
			}
		}
	}
	return out
}

// branchTarget collects the states a break or continue carries to a loop, switch or
// select.
type branchTarget struct {
	label     string
	loop      bool
	breaks    []sanitizedState
	continues []sanitizedState
}

// sanitizer walks a function body statement by statement, carrying a sanitizedState:
// each branch gets its own copy, merged where the paths join, and every loop body is
// walked until the state at its head stops changing before its sites are reported.
type sanitizer struct {
	report      func(n ast.Node, lines []string)
	rel         string
	quiet       bool                  // walking a loop to its fixed point: report nothing
	wireReturns bool                  // in a literal passed to ParseJSONL
	label       string                // the label of the statement about to be walked
	targets     []*branchTarget       // enclosing loops, switches and selects, innermost last
	alwaysClean map[any]bool          // every assignment in the function is PayloadParseError
	escaped     map[any]bool          // assigned another value inside a literal that may run later
	inPlace     map[*ast.FuncLit]bool // literals called where they are written
}

// newSanitizer prepares the walk of one function body: it records the literals called
// where they are written, the variables only ever assigned PayloadParseError's
// result, and the outer variables a literal that may run later assigns otherwise.
func newSanitizer(body *ast.BlockStmt, report func(n ast.Node, lines []string), rel string) *sanitizer {
	z := &sanitizer{report: report, rel: rel, alwaysClean: map[any]bool{}, escaped: map[any]bool{}, inPlace: map[*ast.FuncLit]bool{}}
	later := map[*ast.CallExpr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.DeferStmt:
			later[x.Call] = true
		case *ast.GoStmt:
			later[x.Call] = true
		case *ast.CallExpr:
			if lit, ok := x.Fun.(*ast.FuncLit); ok && !later[x] {
				z.inPlace[lit] = true
			}
		}
		return true
	})
	var enclosing []*ast.FuncLit // literals that may run later, around the current node
	record := func(id *ast.Ident, clean bool) {
		if id == nil || id.Name == "_" {
			return
		}
		v := varOf(id)
		if old, seen := z.alwaysClean[v]; !seen || old {
			z.alwaysClean[v] = clean
		}
		if clean {
			return
		}
		for _, lit := range enclosing {
			if declaredOutside(id, lit) {
				z.escaped[v] = true
			}
		}
	}
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			if z.inPlace[x] {
				return true
			}
			enclosing = append(enclosing, x)
			ast.Inspect(x.Body, visit)
			enclosing = enclosing[:len(enclosing)-1]
			return false
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				id, _ := l.(*ast.Ident)
				record(id, len(x.Lhs) == len(x.Rhs) && isPayloadParseErrorCall(x.Rhs[i]))
			}
		case *ast.ValueSpec:
			for i, id := range x.Names {
				record(id, len(x.Names) == len(x.Values) && isPayloadParseErrorCall(x.Values[i]))
			}
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN {
				for _, e := range []ast.Expr{x.Key, x.Value} {
					id, _ := e.(*ast.Ident)
					record(id, false)
				}
			}
		}
		return true
	}
	ast.Inspect(body, visit)
	return z
}

// declaredOutside reports whether id names a variable declared outside lit. A name the
// parser did not resolve counts as declared outside.
func declaredOutside(id *ast.Ident, lit *ast.FuncLit) bool {
	if id.Obj == nil {
		return true
	}
	decl, ok := id.Obj.Decl.(ast.Node)
	if !ok {
		return true
	}
	return decl.Pos() < lit.Pos() || decl.Pos() >= lit.End()
}

// varOf is the variable an identifier names: its declaration when the parser resolved
// it, else its name.
func varOf(id *ast.Ident) any {
	if id.Obj != nil {
		return id.Obj
	}
	return id.Name
}

// isPayloadParseErrorCall reports whether e calls PayloadParseError.
func isPayloadParseErrorCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	return ok && callName(call) == "PayloadParseError"
}

// parseCalls are the calls whose error result is a parser error over the bytes they
// read, quoting them.
var parseCalls = map[string]bool{"Unmarshal": true, "UnmarshalString": true, "Decode": true}

// isParseCall reports whether e calls a parser (parseCalls).
func isParseCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	return ok && parseCalls[callName(call)]
}

// sanitized reports whether the variable id names is sanitized in state.
func (z *sanitizer) sanitized(id *ast.Ident, state sanitizedState) bool {
	v := varOf(id)
	return state[v]&varClean != 0 && !z.escaped[v]
}

// block walks stmts in order and returns the state after them.
func (z *sanitizer) block(stmts []ast.Stmt, state sanitizedState) sanitizedState {
	for _, st := range stmts {
		state = z.stmt(st, state)
	}
	return state
}

// assign records lhs = rhs: a variable given PayloadParseError's result is sanitized,
// one given a parse call's error, or a value carrying a parser error, holds one, and
// any other assignment clears both. In a multi-value assignment from a parse call the
// last variable gets its error.
func (z *sanitizer) assign(lhs, rhs []ast.Expr, state sanitizedState) {
	for i, l := range lhs {
		id, ok := l.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		var flags uint8
		switch {
		case len(lhs) == len(rhs) && isPayloadParseErrorCall(rhs[i]):
			flags = varClean
		case len(lhs) == len(rhs) && (isParseCall(rhs[i]) || z.carriesParsed(rhs[i], state)):
			flags = varParsed
		case len(rhs) == 1 && len(lhs) > 1 && i == len(lhs)-1 && isParseCall(rhs[0]):
			flags = varParsed
		}
		state[varOf(id)] = flags
	}
}

// expr checks every call in n with state. A function literal called where it is
// written runs its body in this flow, after its arguments; any other literal is
// walked by literal.
func (z *sanitizer) expr(n ast.Node, state sanitizedState) {
	if n == nil {
		return
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			z.literal(x, state, false)
			return false
		case *ast.CallExpr:
			if lit, ok := x.Fun.(*ast.FuncLit); ok {
				for _, a := range x.Args {
					z.expr(a, state)
				}
				after := z.block(lit.Body.List, state.clone())
				state.replace(after)
				return false
			}
			z.check(x, state)
			if callName(x) == "ParseJSONL" {
				for _, a := range x.Args {
					if lit, ok := a.(*ast.FuncLit); ok {
						z.literal(lit, state, true)
					} else {
						z.expr(a, state)
					}
				}
				return false
			}
		}
		return true
	})
}

// literal walks a function literal that may run later, from a copy of state where an
// outer variable stays sanitized only when every assignment to it is
// PayloadParseError. wireReturns marks a literal whose returned error reaches the
// caller.
func (z *sanitizer) literal(lit *ast.FuncLit, state sanitizedState, wireReturns bool) {
	inner := state.clone()
	for k, v := range inner {
		if v&varClean != 0 && !z.alwaysClean[k] {
			inner[k] = v &^ varClean
		}
	}
	saved, savedTargets, savedLabel := z.wireReturns, z.targets, z.label
	z.wireReturns, z.targets, z.label = wireReturns, nil, ""
	z.block(lit.Body.List, inner)
	z.wireReturns, z.targets, z.label = saved, savedTargets, savedLabel
}

// emit hands lines found at n to report, unless the walk is quiet.
func (z *sanitizer) emit(n ast.Node, lines []string) {
	if len(lines) > 0 && !z.quiet {
		z.report(n, lines)
	}
}

// push opens a break and continue target for the statement about to be walked.
func (z *sanitizer) push(loop bool) *branchTarget {
	t := &branchTarget{label: z.label, loop: loop}
	z.label = ""
	z.targets = append(z.targets, t)
	return t
}

// pop closes the innermost target.
func (z *sanitizer) pop() {
	z.targets = z.targets[:len(z.targets)-1]
}

// target is the statement a break (loop false) or continue (loop true) with label
// leaves; nil when there is none.
func (z *sanitizer) target(label string, loop bool) *branchTarget {
	for i := len(z.targets) - 1; i >= 0; i-- {
		t := z.targets[i]
		if label != "" {
			if t.label == label {
				return t
			}
			continue
		}
		if !loop || t.loop {
			return t
		}
	}
	return nil
}

// loop walks a loop whose one pass from a head state is iterate: quietly until the
// state at the head (the state before the loop merged with every state a pass ends
// or continues with) stops changing, then once more reporting, and returns the state
// after the loop: the head (its condition failing) merged with every break.
func (z *sanitizer) loop(state sanitizedState, iterate func(head sanitizedState, t *branchTarget) sanitizedState) sanitizedState {
	label := z.label
	head := state
	quiet := z.quiet
	z.quiet = true
	for range 64 {
		z.label = label
		t := z.push(true)
		end := iterate(head.clone(), t)
		z.pop()
		next := mergeStates(append([]sanitizedState{head, end}, t.continues...)...)
		if next.equal(head) {
			break
		}
		head = next
	}
	z.quiet = quiet
	z.label = label
	t := z.push(true)
	iterate(head.clone(), t)
	z.pop()
	return mergeStates(append([]sanitizedState{head}, t.breaks...)...)
}

// stmt walks one statement and returns the state after it.
func (z *sanitizer) stmt(st ast.Stmt, state sanitizedState) sanitizedState {
	label := z.label // the label applies to this statement only
	z.label = ""
	switch x := st.(type) {
	case nil:
		return state
	case *ast.BlockStmt:
		return z.block(x.List, state)
	case *ast.LabeledStmt:
		z.label = x.Label.Name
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
	case *ast.DeferStmt:
		z.later(x.Call, state)
		return state
	case *ast.GoStmt:
		z.later(x.Call, state)
		return state
	case *ast.ReturnStmt:
		for _, r := range x.Results {
			z.expr(r, state)
			if z.wireReturns && z.carriesParsed(r, state) {
				z.emit(x, []string{"returns a raw parser error to ParseJSONL, which sends its text to the caller; return PayloadParseError"})
			}
		}
		return state
	case *ast.BranchStmt:
		to := ""
		if x.Label != nil {
			to = x.Label.Name
		}
		switch x.Tok {
		case token.BREAK:
			if t := z.target(to, false); t != nil {
				t.breaks = append(t.breaks, state.clone())
			}
		case token.CONTINUE:
			if t := z.target(to, true); t != nil {
				t.continues = append(t.continues, state.clone())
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
		z.label = label
		return z.loop(state, func(head sanitizedState, t *branchTarget) sanitizedState {
			z.expr(x.Cond, head)
			end := z.block(x.Body.List, head)
			end = mergeStates(append([]sanitizedState{end}, t.continues...)...)
			return z.stmt(x.Post, end)
		})
	case *ast.RangeStmt:
		z.expr(x.X, state)
		z.label = label
		return z.loop(state, func(head sanitizedState, _ *branchTarget) sanitizedState {
			z.assign([]ast.Expr{x.Key, x.Value}, nil, head)
			return z.block(x.Body.List, head)
		})
	case *ast.SwitchStmt:
		state = z.stmt(x.Init, state)
		z.expr(x.Tag, state)
		z.label = label
		return z.clauses(x.Body, state)
	case *ast.TypeSwitchStmt:
		state = z.stmt(x.Init, state)
		state = z.stmt(x.Assign, state)
		z.label = label
		return z.clauses(x.Body, state)
	case *ast.SelectStmt:
		z.label = label
		return z.clauses(x.Body, state)
	}
	z.expr(st, state)
	return state
}

// later walks a deferred or goroutine call: its arguments are evaluated now, and a
// function literal it calls runs later (literal).
func (z *sanitizer) later(call *ast.CallExpr, state sanitizedState) {
	for _, a := range call.Args {
		z.expr(a, state)
	}
	if lit, ok := call.Fun.(*ast.FuncLit); ok {
		z.literal(lit, state, false)
		return
	}
	z.expr(call.Fun, state)
	z.check(call, state)
}

// clauses walks the clauses of a switch or select, each from a copy of state merged
// with the end of the clause before it when that one falls through, and merges their
// ends and every break; without a default clause the path that runs none is merged too.
func (z *sanitizer) clauses(body *ast.BlockStmt, state sanitizedState) sanitizedState {
	t := z.push(false)
	defer z.pop()
	var paths []sanitizedState
	var fell sanitizedState
	hasDefault := false
	for _, c := range body.List {
		path := state.clone()
		if fell != nil {
			path = mergeStates(path, fell)
			fell = nil
		}
		var stmts []ast.Stmt
		switch cc := c.(type) {
		case *ast.CaseClause:
			hasDefault = hasDefault || cc.List == nil
			for _, e := range cc.List {
				z.expr(e, path)
			}
			stmts = cc.Body
			path = z.block(cc.Body, path)
		case *ast.CommClause:
			hasDefault = hasDefault || cc.Comm == nil
			path = z.stmt(cc.Comm, path)
			stmts = cc.Body
			path = z.block(cc.Body, path)
		}
		if n := len(stmts); n > 0 {
			if br, ok := stmts[n-1].(*ast.BranchStmt); ok && br.Tok == token.FALLTHROUGH {
				fell = path
			}
		}
		paths = append(paths, path)
	}
	if !hasDefault {
		paths = append(paths, state)
	}
	return mergeStates(append(paths, t.breaks...)...)
}

// isSafeError reports whether e is a sanitized error: PayloadParseError's result, a
// constant message (errors.New or fmt.Errorf of a literal alone), or a variable
// sanitized on every path to here.
func (z *sanitizer) isSafeError(e ast.Expr, state sanitizedState) bool {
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
	if id, ok := e.(*ast.Ident); ok && z.sanitized(id, state) {
		return true
	}
	return false
}

// rawErrorIn reports whether a value carries raw error text: an error-shaped value
// (carriesErrorText) or a variable holding a parser error, that is not a safe error,
// an Error() call on one, or any call given such an argument (formatting, wrapping,
// quoting), at any depth.
func (z *sanitizer) rawErrorIn(e ast.Expr, state sanitizedState) bool {
	if z.isSafeError(e, state) {
		return false
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		if callName(x) == "Error" && len(x.Args) == 0 {
			if recv, ok := x.Fun.(*ast.SelectorExpr); ok && z.isSafeError(recv.X, state) {
				return false
			}
			return true
		}
		for _, a := range x.Args {
			if z.rawErrorIn(a, state) {
				return true
			}
		}
		return false
	case *ast.Ident:
		return carriesErrorText(x) || state[varOf(x)]&varParsed != 0
	case *ast.ParenExpr:
		return z.rawErrorIn(x.X, state)
	}
	return carriesErrorText(e)
}

// carriesParsed reports whether e carries the raw text of a parser error: a variable
// holding one that is not sanitized, or an Error() call or any other call given one,
// at any depth. PayloadParseError's result carries none.
func (z *sanitizer) carriesParsed(e ast.Expr, state sanitizedState) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return state[varOf(x)]&varParsed != 0 && !z.sanitized(x, state)
	case *ast.ParenExpr:
		return z.carriesParsed(x.X, state)
	case *ast.CallExpr:
		if callName(x) == "PayloadParseError" {
			return false
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok && callName(x) == "Error" && z.carriesParsed(sel.X, state) {
			return true
		}
		for _, a := range x.Args {
			if z.carriesParsed(a, state) {
				return true
			}
		}
	}
	return false
}

// logSinkNames are the methods a logger call is made by, on a receiver whose name
// holds "log", and logFuncNames the function values that log.
var (
	logSinkNames = map[string]bool{"Warn": true, "Warnf": true, "Error": true, "Errorf": true, "Debug": true, "Debugf": true, "Info": true, "Infof": true, "Printf": true, "Print": true, "Println": true}
	logFuncNames = map[string]bool{"warnf": true, "debugf": true, "infof": true, "errorf": true, "logf": true}
)

// logSink reports whether call writes a log line or a span status message.
func logSink(call *ast.CallExpr) bool {
	if callName(call) == "EndSpan" {
		return true
	}
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return logFuncNames[fn.Name]
	case *ast.SelectorExpr:
		return logSinkNames[fn.Sel.Name] && strings.Contains(strings.ToLower(types.ExprString(fn.X)), "log")
	}
	return false
}

// logFormat returns a log call's format and the arguments formatted with it: the
// literal first argument, or the literal of an fmt.Sprintf or fmt.Errorf first
// argument and that call's arguments. Without a literal the format is empty and every
// argument is returned.
func logFormat(call *ast.CallExpr) (string, []ast.Expr) {
	if len(call.Args) == 0 {
		return "", nil
	}
	if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
		format, _ := strconv.Unquote(lit.Value)
		return format, call.Args[1:]
	}
	if inner, ok := call.Args[0].(*ast.CallExpr); ok && (callName(inner) == "Sprintf" || callName(inner) == "Errorf") && len(inner.Args) > 0 {
		if lit, ok := inner.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			format, _ := strconv.Unquote(lit.Value)
			return format, append(append([]ast.Expr{}, inner.Args[1:]...), call.Args[1:]...)
		}
	}
	return "", call.Args
}

// check reports call when it hands on raw parser text (see rawParseErrorSites).
func (z *sanitizer) check(call *ast.CallExpr, state sanitizedState) {
	name := callName(call)
	switch {
	case strings.HasPrefix(name, "New") && strings.HasSuffix(name, "Error") && !strings.HasPrefix(name, "NewPayload"):
		for _, a := range call.Args {
			if z.carriesParsed(a, state) {
				z.emit(call, []string{"returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError"})
				return
			}
		}
		if name != "NewBifrostOperationError" || len(call.Args) != 2 {
			return
		}
		sel, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok || !unmarshalSentinels[sel.Sel.Name] {
			return
		}
		if id, ok := call.Args[1].(*ast.Ident); ok && id.Name == "nil" {
			return
		}
		if !z.isSafeError(call.Args[1], state) {
			z.emit(call, []string{"returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError"})
		}
	case logSink(call):
		format, args := logFormat(call)
		aboutParsing := strings.Contains(format, "%") && parseWords.MatchString(format)
		var out []string
		for _, arg := range args {
			if !z.carriesParsed(arg, state) && !(aboutParsing && z.rawErrorIn(arg, state)) {
				continue
			}
			if _, ok := parseLogAllowed[z.rel+":"+types.ExprString(arg)+":"+format]; ok {
				continue
			}
			out = append(out, "logs a raw parser error ("+types.ExprString(arg)+"); wrap it in PayloadParseError")
		}
		z.emit(call, out)
	}
}

// carriesErrorText reports whether a value is error-shaped: an identifier or a field
// whose name ends in "err", or a call to an Error method.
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

// TestRawParseErrorSitesFlagsEveryForm: the guard flags a raw parser error logged,
// returned or handed to ParseJSONL in every shape and on every path that reaches the
// site (branches, loop back edges, break, continue, fallthrough, literals called in
// place or later), and accepts the sanitized forms, errors that do not come from a
// parse, and logs that are not about parsing. Each flagged line ends with a want
// comment holding the report.
func TestRawParseErrorSitesFlagsEveryForm(t *testing.T) {
	src := `package p

func multi(index int, err error)       { logger.Warn("Failed to parse chunk %d: %v", index, err) } // want: logs a raw parser error (err); wrap it in PayloadParseError
func errorText(err error)              { provider.logger.Warn("Failed to parse chunk: %s", err.Error()) } // want: logs a raw parser error (err.Error()); wrap it in PayloadParseError
func returned(err error) any            { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err) } // want: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError
func rawReturned(err error) any         { return providerUtils.NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, err) } // want: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError
func wrapped(err error, n int)          { logger.Warn("Failed to parse chunk: %v", providerUtils.PayloadParseError(err, n)) }
func assigned(i int, err error, n int) {
	parseErr := providerUtils.PayloadParseError(err, n)
	logger.Warn("failed to parse line %d: %v", i, parseErr)
	logger.Debug("failed to parse line: %s", parseErr.Error())
}
func nilWrapped() any                   { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, nil) }
func constant() any                     { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, fmt.Errorf("empty response")) }
func formatted(err error) any           { return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, fmt.Errorf("bad: %w", err)) } // want: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError
func unrelated(ms int, err error)       { logger.Warn("request done in %d ms: %v", ms, err) }
func notAnError(index int, name string) { logger.Warn("Failed to parse chunk %d of %s", index, name) }
func reassigned(first error, payload []byte, n int) {
	err := providerUtils.PayloadParseError(first, n)
	err = sonic.Unmarshal(payload, &out)
	logger.Warn("failed to parse: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
}
func shadowed(raw error, n int, ok bool) {
	parseErr := raw
	if ok {
		parseErr := providerUtils.PayloadParseError(raw, n)
		logger.Warn("failed to parse: %v", parseErr)
	}
	logger.Warn("failed to parse: %v", parseErr) // want: logs a raw parser error (parseErr); wrap it in PayloadParseError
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
	logger.Warn("failed to parse: %v", parseErr) // want: logs a raw parser error (parseErr); wrap it in PayloadParseError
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
	logger.Warn("failed to parse: %v", parseErr) // want: logs a raw parser error (parseErr); wrap it in PayloadParseError
}
func wrappedRaw(err error) { logger.Warn("failed to parse: %v", fmt.Errorf("decode failed: %w", err)) } // want: logs a raw parser error (fmt.Errorf("decode failed: %w", err)); wrap it in PayloadParseError
func wrappedSafe(err error, n int) {
	logger.Warn("failed to parse: %v", fmt.Errorf("decode failed: %w", providerUtils.PayloadParseError(err, n)))
}
func joinedRaw(err error) { logger.Warn("failed to decode: %v", errors.Join(errors.New("x"), err)) } // want: logs a raw parser error (errors.Join(errors.New("x"), err)); wrap it in PayloadParseError
func deferredAfterRaw(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	defer func() {
		logger.Warn("failed to parse: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
	}()
	err = raw
}
func deferredSanitizes(raw error, n int) {
	defer func() {
		logger.Warn("failed to parse: %v", providerUtils.PayloadParseError(raw, n))
	}()
	raw = nil
}
func deferredStaysClean(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	defer func() { logger.Warn("failed to parse: %v", err) }()
}
func goroutineWrites(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	go func() { err = raw }()
	logger.Warn("failed to parse: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
}
func inPlaceWrites(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	func() { err = raw }()
	logger.Warn("failed to parse: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
}
func inPlaceLeaves(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	func() { n++ }()
	logger.Warn("failed to parse: %v", err)
}
func forBackEdge(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	for i := 0; i < 2; i++ {
		logger.Warn("provider parse failed: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
		err = raw
	}
}
func rangeBackEdge(raw error, items []int) {
	err := providerUtils.PayloadParseError(raw, 0)
	for range items {
		logger.Warn("provider parse failed: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
		err = raw
	}
}
func loopSanitizesEachPass(raw error, items []int) {
	err := raw
	for _, n := range items {
		err = providerUtils.PayloadParseError(raw, n)
		logger.Warn("provider parse failed: %v", err)
		err = raw
	}
}
func continueEdge(raw error, items []int) {
	err := providerUtils.PayloadParseError(raw, 0)
	for _, n := range items {
		logger.Warn("provider parse failed: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
		if n > 0 {
			err = raw
			continue
		}
		err = providerUtils.PayloadParseError(raw, n)
	}
}
func breakEdge(raw error, n int, stop bool) {
	err := providerUtils.PayloadParseError(raw, n)
	for {
		if stop {
			err = raw
			break
		}
		err = providerUtils.PayloadParseError(raw, n)
	}
	logger.Warn("provider parse failed: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
}
func switchDirect(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	switch n {
	case 0:
		err = raw
	case 1:
		logger.Warn("provider parse failed: %v", err)
	}
}
func switchFallthrough(raw error, n int) {
	err := providerUtils.PayloadParseError(raw, n)
	switch n {
	case 0:
		err = raw
		fallthrough
	case 1:
		logger.Warn("provider parse failed: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
	}
}
func literalMessage(body []byte) any {
	if err := sonic.Unmarshal(body, &out); err != nil {
		return providerUtils.NewBifrostOperationError("error parsing raw response", err) // want: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError
	}
	return nil
}
func otherSentinel(body []byte) any {
	if err := sonic.Unmarshal(body, &out); err != nil {
		return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err) // want: returns a raw parser error; use NewPayloadUnmarshalError or NewPayloadRawResponseUnmarshalError
	}
	return nil
}
func otherSentinelNotAParse(resp any) any {
	if _, err := providerUtils.CheckAndDecodeBody(resp); err != nil {
		return providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	return nil
}
func formattedLog(line []byte) {
	if err := sonic.Unmarshal(line, &out); err != nil {
		provider.logger.Warn(fmt.Sprintf("failed to parse batch result line: %v", err)) // want: logs a raw parser error (err); wrap it in PayloadParseError
	}
}
func formattedLogNotAParse(ms int, err error) { logger.Warn(fmt.Sprintf("request done in %d ms: %v", ms, err)) }
func parsedAnyFormat(line []byte) {
	if err := sonic.Unmarshal(line, &out); err != nil {
		logger.Warn("skipping item: %v", err) // want: logs a raw parser error (err); wrap it in PayloadParseError
	}
}
func logFuncQuoted(line []byte, warnf func(string, ...any)) {
	if err := sonic.Unmarshal(line, &out); err != nil {
		warnf("batch results file parse error: %s", strconv.QuoteToASCII(err.Error())) // want: logs a raw parser error (strconv.QuoteToASCII(err.Error())); wrap it in PayloadParseError
	}
}
func jsonlRaw(body []byte) {
	providerUtils.ParseJSONL(body, func(line []byte) error {
		if err := sonic.Unmarshal(line, &out); err != nil {
			return err // want: returns a raw parser error to ParseJSONL, which sends its text to the caller; return PayloadParseError
		}
		return nil
	})
}
func jsonlSanitized(body []byte) {
	providerUtils.ParseJSONL(body, func(line []byte) error {
		if err := sonic.Unmarshal(line, &out); err != nil {
			return providerUtils.PayloadParseError(err, len(line))
		}
		return nil
	})
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	var want []string
	for i, line := range strings.Split(src, "\n") {
		if _, report, ok := strings.Cut(line, "// want: "); ok {
			want = append(want, "fixture.go:"+strconv.Itoa(i+1)+": "+report)
		}
	}
	got := rawParseErrorSites(fset, file, "fixture.go")
	slices.Sort(got)
	slices.Sort(want)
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
