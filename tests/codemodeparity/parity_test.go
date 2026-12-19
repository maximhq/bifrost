package codemodeparity

import (
	"path/filepath"
	"strings"
	"testing"
)

// scanned is every test the guard reads: the code mode engines and host, the MCP package, the
// MCP integration tests and the gateway handlers.
var scanned = []string{"core/mcp", "core/internal/mcptests", "transports/bifrost-http/handlers"}

// TestEveryStarlarkCodeModeTestHasAJavaScriptTwin fails on a test that runs or reads Starlark code
// mode with no JavaScript twin and no allowlist entry, on an allowlist entry that names nothing,
// and on an na entry whose nearest JavaScript test does not exist.
func TestEveryStarlarkCodeModeTestHasAJavaScriptTwin(t *testing.T) {
	root := filepath.Join("..", "..")
	tests, err := Scan(root, scanned...)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := Allowlist("allowlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	exists := map[string]bool{}
	for _, test := range tests {
		exists[test.Key()] = true
	}
	for _, key := range Untwinned(tests) {
		if _, ok := allowed[key]; !ok {
			t.Errorf("%s runs Starlark code mode and has no JavaScript twin: run it with forEachLanguage, forEachCodeModeLanguage or the conformance tables, add %s_JavaScript, or allowlist it with its reason", key, key)
		}
	}
	for key, entry := range allowed {
		if !exists[key] {
			t.Errorf("allowlist entry names no test any more, remove it: %s", key)
		}
		if group, reason, _ := strings.Cut(entry, "\t"); group == "na" {
			_, nearest, ok := strings.Cut(reason, "nearest: ")
			if !ok || !exists[strings.TrimSpace(nearest)] {
				t.Errorf("allowlist entry %s names no existing nearest JavaScript test: %q", key, reason)
			}
		}
	}
}

// TestUntwinnedSeesEachShape checks the guard on small bodies: a Starlark run is found, one run in
// every language or with a real named twin is not, and a body that never reaches code mode is
// ignored. A runner named only in a comment, a language only listed in a test that exercises
// nothing, an empty named twin, a twin that only builds a JavaScript manager without running it
// and a twin that always skips do not count.
func TestUntwinnedSeesEachShape(t *testing.T) {
	bodies := []struct{ name, body string }{
		{"TestRuns", `{ runSandbox(ctx, limits, "result = 1", nil, nil) }`},
		{"TestBoth", `{ forEachLanguage(t, func(t *testing.T, l lang) { runEngine(l, "result = 1") }) }`},
		{"TestTwinned", `{ CreateExecuteToolCodeCall("c", "result = 1") }`},
		{"TestTwinned_JavaScript", `{ m := setupMCPManagerIn(t, schemas.CodeModeLanguageJavaScript); callCodeModeTool(t, m, ctx, "executeToolCode", args) }`},
		{"TestSetupOnly", `{ CreateExecuteToolCodeCall("c", "result = 1") }`},
		{"TestSetupOnly_JavaScript", `{ m := setupMCPManagerIn(t, schemas.CodeModeLanguageJavaScript); _ = m }`},
		{"TestStarlarkThing", `{ starlarkcm.Engine() }`},
		{"TestJavaScriptThing", `{ m := jsCodeMode(t, level, lang); callCodeModeTool(t, m, ctx, "executeToolCode", args) }`},
		{"TestUnrelated", `{ x := 1; _ = x }`},
		{"TestCommentOnly", "{\n\t// forEachLanguage(t, ...) one day\n\tCreateExecuteToolCodeCall(\"c\", \"result = 1\")\n}"},
		{"TestConstantOnly", `{ CreateExecuteToolCodeCall("c", "result = 1"); _ = schemas.CodeModeLanguageJavaScript == lang }`},
		{"TestListedOnly", `{ CreateExecuteToolCodeCall("c", "result = 1"); _ = []schemas.CodeModeLanguage{schemas.CodeModeLanguageJavaScript} }`},
		{"TestEmptyTwin", `{ CreateExecuteToolCodeCall("c", "result = 1") }`},
		{"TestEmptyTwin_JavaScript", `{ }`},
		{"TestSkippedTwin", `{ CreateExecuteToolCodeCall("c", "result = 1") }`},
		{"TestSkippedTwin_JavaScript", `{ t.Skip("later"); jsCodeMode(t, level, lang) }`},
		// A JavaScript constant dropped unused is no JavaScript coverage beside a Starlark run.
		{"TestRunsListedOnly", `{ runSandbox(ctx, limits, "result = 1", nil, nil); _ = []schemas.CodeModeLanguage{schemas.CodeModeLanguageJavaScript} }`},
		// A comment or the test's own Go code is no Starlark run.
		{"TestCommentedStarlark", "{\n\t// result = 1\n\tx := 1\n\t_ = x\n}"},
		{"TestGoAssignment", `{ result := 0; result = 1; _ = result }`},
	}
	var tests []Test
	for _, b := range bodies {
		test, err := ParseTest("p", b.name, b.body)
		if err != nil {
			t.Fatalf("%s: %v", b.name, err)
		}
		tests = append(tests, test)
	}
	want := "p.TestCommentOnly,p.TestConstantOnly,p.TestEmptyTwin,p.TestListedOnly,p.TestRuns,p.TestRunsListedOnly,p.TestSetupOnly,p.TestSkippedTwin"
	if got := strings.Join(Untwinned(tests), ","); got != want {
		t.Fatalf("Untwinned = %s, want %s", got, want)
	}
}
