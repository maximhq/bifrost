// Package codemodeconformance holds the behavior every code mode engine must have, as one table of
// cases each engine's tests run: the same inputs and the same assertions, with the source written
// in each language. A case that has no source for a language names why that behavior cannot exist
// there and the case that pins the nearest one, so a case cannot be added for one language only.
package codemodeconformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// Starlark and JavaScript are the languages a case is written in.
const (
	Starlark   = schemas.CodeModeLanguageStarlark
	JavaScript = schemas.CodeModeLanguageJavaScript
)

// Languages lists every language a case must cover, in a fixed order.
var Languages = []schemas.CodeModeLanguage{Starlark, JavaScript}

// Case is one behavior every engine must have.
type Case struct {
	Name     string
	Source   map[schemas.CodeModeLanguage]string // the script per language
	Absent   map[schemas.CodeModeLanguage]string // language -> "<why>; nearest: <case name>"
	Limits   schemas.MCPCodeModeLimits           // defaults applied before the run
	Bindings map[string][]string                 // nil binds Srv
	Reply    func(codemode.ToolCall) (interface{}, error)
	Text     string        // what the text tool returns
	Timeout  time.Duration // the run's deadline; zero is 30s
	Want     Want
	Check    func(t testing.TB, run Ran)                // further assertions
	Custom   func(t *testing.T, engine codemode.Engine) // a case that drives the engine itself
}

// Want is what a run must give. Zero fields are not checked.
type Want struct {
	Result    string                              // the result as sorted JSON
	NoResult  bool                                // the run reports no result
	Err       string                              // a substring of the error message in every language
	ErrBy     map[schemas.CodeModeLanguage]string // a substring of the error message per language
	Failed    bool                                // the run must fail, whatever the message
	Calls     int                                 // calls that must reach the gateway; -1 for none
	Logs      []string                            // the exact log lines
	HintsHave map[schemas.CodeModeLanguage][]string
	HintsLack map[schemas.CodeModeLanguage][]string
}

// Ran is a finished run handed to a case's Check.
type Ran struct {
	Language schemas.CodeModeLanguage
	Result   codemode.Result
	Gateway  *Gateway
}

// Srv binds one server, srv, with the tools Gateway answers.
var Srv = map[string][]string{"srv": {"srv-echo", "srv-fail", "srv-failed", "srv-big", "srv-deep", "srv-wait", "srv-log", "srv-text", "srv-get"}}

// Gateway is the fake host every case runs against. It records each call and answers by the
// tool name's last segment: echo returns its arguments, fail fails, failed returns an error
// result, big is over the result limit, deep is nested 100 deep, wait blocks until the run ends
// or Release, log writes a tool log line, text returns Text. A case's Reply answers instead.
type Gateway struct {
	Text    string
	Reply   func(codemode.ToolCall) (interface{}, error)
	Release chan struct{}
	Entered chan struct{}

	mu       sync.Mutex
	calls    []string
	noLedger bool // keeps no ledger, so a benchmark measures the engine and not the bookkeeping
}

// Calls returns the calls that reached the gateway as "<server>/<tool> <args JSON>".
func (g *Gateway) Calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

// Call answers one nested tool call.
func (g *Gateway) Call(ctx context.Context, call codemode.ToolCall) (interface{}, error) {
	if !g.noLedger {
		args, _ := schemas.MarshalSorted(call.Args)
		g.mu.Lock()
		g.calls = append(g.calls, call.Server+"/"+call.Tool+" "+string(args))
		g.mu.Unlock()
	}
	if g.Entered != nil {
		select {
		case g.Entered <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if g.Reply != nil {
		return g.Reply(call)
	}
	name := call.Tool[strings.LastIndex(call.Tool, "-")+1:]
	switch name {
	case "fail":
		// An upstream failure, as the host reports one: its public reason is what a model may see.
		return nil, &codemode.UpstreamError{Server: "srv", Tool: "fail", Public: "upstream said no", Cause: errors.New("upstream said no")}
	case "failed":
		return codemode.ToolError{Message: "contact 7 not found"}, nil
	case "big":
		return nil, codemode.ErrToolResultLimit
	case "deep":
		var v interface{} = int64(1)
		for i := 0; i < 100; i++ {
			v = []interface{}{v}
		}
		return v, nil
	case "wait":
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-g.Release:
			return int64(1), nil
		}
	case "log":
		call.Log("[TOOL] srv.log ran")
		return "logged", nil
	case "text":
		return g.Text, nil
	}
	return call.Args, nil
}

// absentSeparator joins an Absent reason's explanation and the case it points at.
const absentSeparator = "; nearest: "

// parseAbsent splits an Absent reason into its explanation and the nearest case's name; ok is
// false unless both are present and nonempty.
func parseAbsent(reason string) (why, near string, ok bool) {
	why, near, found := strings.Cut(reason, absentSeparator)
	why, near = strings.TrimSpace(why), strings.TrimSpace(near)
	return why, near, found && why != "" && near != ""
}

// Validate fails when a case covers neither a language nor names why it cannot, or names a nearest
// case that does not exist or has no source in that language.
func Validate(t testing.TB, cases []Case) {
	t.Helper()
	byName := map[string]Case{}
	for _, c := range cases {
		if _, dup := byName[c.Name]; dup {
			t.Errorf("case %q is defined twice", c.Name)
		}
		byName[c.Name] = c
	}
	for _, c := range cases {
		if c.Custom != nil {
			continue
		}
		for _, lang := range Languages {
			_, has := c.Source[lang]
			reason, absent := c.Absent[lang]
			switch {
			case has && absent:
				t.Errorf("case %q has a %s source and an absent reason", c.Name, lang)
			case !has && !absent:
				t.Errorf("case %q has no %s source and no reason why the behavior cannot exist in %s", c.Name, lang, lang)
			case absent:
				_, name, wellFormed := parseAbsent(reason)
				if !wellFormed {
					t.Errorf("case %q: %s reason %q is not \"<why>%s<case name>\"", c.Name, lang, reason, absentSeparator)
					continue
				}
				near, ok := byName[name]
				if !ok {
					t.Errorf("case %q: %s reason %q names no existing nearest case", c.Name, lang, reason)
				} else if _, has := near.Source[lang]; !has && near.Custom == nil {
					t.Errorf("case %q: nearest case %q has no %s source", c.Name, near.Name, lang)
				}
			}
		}
	}
}

// Run runs every case against engine, each as a subtest.
func Run(t *testing.T, engine codemode.Engine, cases []Case) {
	Validate(t, cases)
	lang := engine.Language()
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			if c.Custom != nil {
				c.Custom(t, engine)
				return
			}
			source, ok := c.Source[lang]
			if !ok {
				t.Skipf("no %s source: %s", lang, c.Absent[lang])
			}
			ran := RunOne(engine, c, source)
			check(t, c, ran)
		})
	}
}

// RunOne runs source as case c does and returns the run.
func RunOne(engine codemode.Engine, c Case, source string) Ran {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	g := &Gateway{Reply: c.Reply, Text: c.Text}
	bindings := c.Bindings
	if bindings == nil {
		bindings = Srv
	}
	result := engine.Run(ctx, codemode.Run{Source: source, Limits: c.Limits.WithDefaults(), Bindings: bindings, Call: g.Call})
	return Ran{Language: engine.Language(), Result: result, Gateway: g}
}

// short renders v for a failure message, cut to 200 bytes.
func short(v interface{}) string {
	text := fmt.Sprintf("%v", v)
	if len(text) > 200 {
		return text[:200] + "..."
	}
	return text
}

// check asserts c.Want and c.Check on a run.
func check(t testing.TB, c Case, ran Ran) {
	t.Helper()
	r := ran.Result
	w := c.Want
	wantErr := w.Err
	if by, ok := w.ErrBy[ran.Language]; ok {
		wantErr = by
	}
	switch {
	case wantErr != "" || w.Failed:
		if r.Errors == nil {
			t.Fatalf("want an error containing %q, got result %s", wantErr, short(r.Result))
		}
		if !strings.Contains(r.Errors.Message, wantErr) {
			t.Fatalf("want an error containing %q, got %q", wantErr, r.Errors.Message)
		}
		if r.HasResult {
			t.Fatalf("a failed run reported a result: %s", short(r.Result))
		}
	case r.Errors != nil:
		t.Fatalf("unexpected error: %s (hints %q)", r.Errors.Message, r.Errors.Hints)
	}
	if w.Result != "" {
		got, err := schemas.MarshalSorted(r.Result)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != w.Result || !r.HasResult {
			t.Fatalf("result %s (has %v), want %s", short(string(got)), r.HasResult, w.Result)
		}
	}
	if w.NoResult && r.HasResult {
		t.Fatalf("a result was reported: %s", short(r.Result))
	}
	switch {
	case w.Calls > 0 && len(ran.Gateway.Calls()) != w.Calls:
		t.Fatalf("%d calls reached the gateway, want %d: %q", len(ran.Gateway.Calls()), w.Calls, ran.Gateway.Calls())
	case w.Calls < 0 && len(ran.Gateway.Calls()) != 0:
		t.Fatalf("calls reached the gateway: %q", ran.Gateway.Calls())
	}
	if w.Logs != nil && !slices.Equal(r.Logs, w.Logs) {
		t.Fatalf("logs %q, want %q", r.Logs, w.Logs)
	}
	if have := w.HintsHave[ran.Language]; len(have) > 0 || len(w.HintsLack[ran.Language]) > 0 {
		if r.Errors == nil {
			t.Fatalf("want hints, the run succeeded: %s", short(r.Result))
		}
		hints := strings.Join(r.Errors.Hints, "\n")
		for _, want := range have {
			if !strings.Contains(hints, want) {
				t.Errorf("hints lack %q:\n%s", want, hints)
			}
		}
		for _, bad := range w.HintsLack[ran.Language] {
			if strings.Contains(hints, bad) {
				t.Errorf("hints carry %q:\n%s", bad, hints)
			}
		}
	}
	if c.Check != nil {
		c.Check(t, ran)
	}
}

// BenchCase is one workload every engine is measured on.
type BenchCase struct {
	Name     string
	Source   map[schemas.CodeModeLanguage]string
	Bindings map[string][]string
}

// released is a closed channel: a wait on it returns at once.
var released = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// Bench measures every benchmark case on engine, each as a sub-benchmark.
func Bench(b *testing.B, engine codemode.Engine, cases []BenchCase) {
	lang := engine.Language()
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	for _, c := range cases {
		source, ok := c.Source[lang]
		if !ok {
			b.Fatalf("benchmark %q has no %s source", c.Name, lang)
		}
		b.Run(c.Name, func(b *testing.B) {
			// Released from the start, so a case that calls wait ends: nothing else ends its run.
			g := &Gateway{noLedger: true, Release: released}
			call := g.Call // one method value for the whole benchmark, not one per run
			b.ReportAllocs()
			for b.Loop() {
				result := engine.Run(context.Background(), codemode.Run{Source: source, Limits: limits, Bindings: c.Bindings, Call: call})
				if result.Errors != nil {
					b.Fatal(result.Errors.Message)
				}
			}
		})
	}
}

// SchemaCase is one JSON Schema property and the type each language's stubs render for it.
type SchemaCase struct {
	Name   string
	Schema string
	Want   map[schemas.CodeModeLanguage]string
}

// RunSchemas checks render against every schema case for lang. render returns the type per
// schema shape it renders (a fresh decode and a stored one), keyed by the shape's name.
func RunSchemas(t *testing.T, lang schemas.CodeModeLanguage, cases []SchemaCase, render func(t *testing.T, schema string) map[string]string) {
	for _, c := range cases {
		want, ok := c.Want[lang]
		if !ok {
			t.Errorf("schema case %q has no %s rendering", c.Name, lang)
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			checkSchema(t, c.Schema, want, render(t, c.Schema))
		})
	}
}

// checkSchema compares every shape a renderer returned for schema with want, and fails when it
// returned none, so a renderer that stops producing shapes cannot pass.
func checkSchema(t testing.TB, schema, want string, got map[string]string) {
	t.Helper()
	if len(got) == 0 {
		t.Errorf("%s: the renderer returned no shape", schema)
		return
	}
	shapes := make([]string, 0, len(got))
	for shape := range got {
		shapes = append(shapes, shape)
	}
	sort.Strings(shapes)
	for _, shape := range shapes {
		if got[shape] != want {
			t.Errorf("%s: %s renders %q, want %q", shape, schema, got[shape], want)
		}
	}
}
