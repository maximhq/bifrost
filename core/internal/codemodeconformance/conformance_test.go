package codemodeconformance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// recorder is a testing.TB that records failures instead of failing the test. Fatalf stops the
// checked function the way it stops a test, by unwinding to failures.
type recorder struct {
	testing.TB
	messages []string
}

// stopped is what Fatalf panics with, so failures can tell it from another panic.
type stopped struct{}

// Helper does nothing: the recorder reports no file positions.
func (r *recorder) Helper() {}

// Errorf records a failure and lets the checked function go on.
func (r *recorder) Errorf(format string, args ...any) {
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}

// Fatalf records a failure and stops the checked function.
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	panic(stopped{})
}

// failures runs fn against a recorder and returns the failures it reported.
func failures(fn func(t testing.TB)) (messages []string) {
	r := &recorder{}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(stopped); !ok {
				panic(p)
			}
		}
		messages = r.messages
	}()
	fn(r)
	return r.messages
}

// both is a source in each language.
func both(source string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{Starlark: source, JavaScript: source}
}

// TestValidateChecksTheAbsentReason pins that a case missing a language must say why in the form
// "<why>; nearest: <case name>", naming a case that has that language.
func TestValidateChecksTheAbsentReason(t *testing.T) {
	base := Case{Name: "baseline", Source: both("x")}
	onlyStarlark := func(reason string) Case {
		return Case{Name: "starlark only", Source: map[schemas.CodeModeLanguage]string{Starlark: "x"}, Absent: map[schemas.CodeModeLanguage]string{JavaScript: reason}}
	}
	if got := failures(func(t testing.TB) { Validate(t, []Case{base, onlyStarlark("no such syntax; nearest: baseline")}) }); len(got) != 0 {
		t.Fatalf("a well-formed reason must pass, got %q", got)
	}
	for _, reason := range []string{"nearest: baseline", "; nearest: baseline", "no such syntax; nearest: ", "no such syntax", "no such syntax; nearest: missing"} {
		if got := failures(func(t testing.TB) { Validate(t, []Case{base, onlyStarlark(reason)}) }); len(got) == 0 {
			t.Errorf("reason %q must fail", reason)
		}
	}
	noReason := Case{Name: "no reason", Source: map[schemas.CodeModeLanguage]string{Starlark: "x"}}
	if got := failures(func(t testing.TB) { Validate(t, []Case{base, noReason}) }); len(got) == 0 {
		t.Error("a missing language with no reason must fail")
	}
	if got := failures(func(t testing.TB) { Validate(t, []Case{base, base}) }); len(got) == 0 {
		t.Error("a case defined twice must fail")
	}
}

// fakeEngine returns a fixed result, after making the calls listed in calls.
type fakeEngine struct {
	result codemode.Result
	calls  []string
}

// Language reports Starlark.
func (f fakeEngine) Language() schemas.CodeModeLanguage { return Starlark }

// Profile returns an empty profile: check never reads it.
func (f fakeEngine) Profile() *codemode.Profile { return &codemode.Profile{} }

// Run makes the listed calls through run.Call and returns the fixed result.
func (f fakeEngine) Run(ctx context.Context, run codemode.Run) codemode.Result {
	for _, tool := range f.calls {
		_, _ = run.Call(ctx, codemode.ToolCall{Server: "srv", Tool: tool, Args: map[string]interface{}{}})
	}
	return f.result
}

// TestCheckAssertsEveryWant runs check on runs that meet and miss each kind of expectation, with
// and without a Check.
func TestCheckAssertsEveryWant(t *testing.T) {
	ok := codemode.Result{Result: int64(1), HasResult: true, Logs: []string{"a", "b"}}
	for _, tc := range []struct {
		name   string
		engine fakeEngine
		want   Want
		fails  bool
	}{
		{"matching result and logs", fakeEngine{result: ok}, Want{Result: "1", Logs: []string{"a", "b"}}, false},
		{"another result", fakeEngine{result: ok}, Want{Result: "2"}, true},
		{"log boundaries differ", fakeEngine{result: codemode.Result{Result: int64(1), HasResult: true, Logs: []string{"a\nb"}}}, Want{Logs: []string{"a", "b"}}, true},
		{"an empty log line where none is wanted", fakeEngine{result: codemode.Result{HasResult: true, Result: int64(1), Logs: []string{""}}}, Want{Logs: []string{}}, true},
		{"an error that was not wanted", fakeEngine{result: codemode.Failure("boom")}, Want{}, true},
		{"the wanted error", fakeEngine{result: codemode.Failure("boom")}, Want{Err: "boom"}, false},
		{"a wanted error that did not happen", fakeEngine{result: ok}, Want{Err: "boom"}, true},
		{"the wanted calls", fakeEngine{result: ok, calls: []string{"srv-echo"}}, Want{Calls: 1}, false},
		{"calls where none are wanted", fakeEngine{result: ok, calls: []string{"srv-echo"}}, Want{Calls: -1}, true},
		{"a result where none is wanted", fakeEngine{result: ok}, Want{NoResult: true}, true},
	} {
		// A Check adds assertions and replaces none, so each row gives the same outcome with one.
		for _, extra := range []func(testing.TB, Ran){nil, func(testing.TB, Ran) {}} {
			c := Case{Name: tc.name, Source: both("x"), Want: tc.want, Check: extra}
			got := failures(func(t testing.TB) { check(t, c, RunOne(tc.engine, c, "x")) })
			if failed := len(got) != 0; failed != tc.fails {
				t.Errorf("%s (Check set: %v): failed %v, want %v (%q)", tc.name, extra != nil, failed, tc.fails, got)
			}
		}
	}
}

// TestCheckSchemaRejectsAnEmptyRendering pins that a renderer returning no shape fails, and that
// every shape it returns is compared.
func TestCheckSchemaRejectsAnEmptyRendering(t *testing.T) {
	for _, tc := range []struct {
		name  string
		got   map[string]string
		fails bool
	}{
		{"no shape", nil, true},
		{"an empty map", map[string]string{}, true},
		{"every shape matches", map[string]string{"fresh": "string", "stored": "string"}, false},
		{"one shape differs", map[string]string{"fresh": "string", "stored": "number"}, true},
	} {
		got := failures(func(t testing.TB) { checkSchema(t, `{"type":"string"}`, "string", tc.got) })
		if failed := len(got) != 0; failed != tc.fails {
			t.Errorf("%s: failed %v, want %v (%q)", tc.name, failed, tc.fails, strings.Join(got, "; "))
		}
	}
}

// TestGatewayEnteredStopsWithTheCall pins that a call announcing itself on Entered returns with
// its context when nobody receives, and goes on when someone does.
func TestGatewayEnteredStopsWithTheCall(t *testing.T) {
	g := &Gateway{Entered: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := g.Call(ctx, codemode.ToolCall{Server: "srv", Tool: "srv-echo", Args: map[string]interface{}{}})
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled call with no receiver: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a call with no receiver on Entered outlived its context")
	}
	go func() { <-g.Entered }()
	if result, err := g.Call(context.Background(), codemode.ToolCall{Server: "srv", Tool: "srv-echo", Args: map[string]interface{}{"a": int64(1)}}); err != nil || result == nil {
		t.Fatalf("a call with a receiver: %v, %v", result, err)
	}
}

// TestBenchEndsACaseThatWaits pins that a benchmark case calling the wait tool finishes: Bench's
// gateway releases every wait.
func TestBenchEndsACaseThatWaits(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		testing.Benchmark(func(b *testing.B) {
			Bench(b, fakeEngine{result: codemode.Result{HasResult: true, Result: int64(1)}, calls: []string{"srv-wait"}}, []BenchCase{{Name: "wait", Source: both("x"), Bindings: Srv}})
		})
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a benchmark case that waits never finished")
	}
}

// TestEveryCaseCoversEveryLanguage fails on a case with no source and no reason for a language,
// or a reason whose nearest case does not exist.
func TestEveryCaseCoversEveryLanguage(t *testing.T) {
	Validate(t, Cases)
	for _, c := range SchemaCases {
		for _, lang := range Languages {
			if _, ok := c.Want[lang]; !ok {
				t.Errorf("schema case %q has no %s rendering", c.Name, lang)
			}
		}
	}
	for _, c := range Benchmarks {
		for _, lang := range Languages {
			if _, ok := c.Source[lang]; !ok {
				t.Errorf("benchmark %q has no %s source", c.Name, lang)
			}
		}
	}
}
