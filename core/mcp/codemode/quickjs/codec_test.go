//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"testing"

	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/schemas"
)

// codecHarness installs enc(value), which returns what Go decoded of value as Go-side JSON text
// ("<none>" when it has no JSON form, "error: ..." when it was refused), dec(json), which hands a
// Go value to the script, and plain(value), the plain-object check.
func codecHarness(limits schemas.MCPCodeModeLimits) func(e *execution) error {
	return func(e *execution) error {
		if err := e.rt.Set("enc", func(v qjs.Value) (string, error) {
			value, ok, err := e.valueToGo(v)
			switch {
			case err != nil:
				return "error: " + err.Error(), nil
			case !ok:
				return "<none>", nil
			}
			out, err := json.Marshal(value)
			return string(out), err
		}); err != nil {
			return err
		}
		if err := e.rt.Set("dec", func(text string) (qjs.Value, error) {
			var value interface{}
			if err := json.Unmarshal([]byte(text), &value); err != nil {
				return qjs.Value{}, err
			}
			return e.goToValue(value)
		}); err != nil {
			return err
		}
		return e.rt.Set("plain", func(v qjs.Value) (bool, error) { return e.isPlainObject(v) })
	}
}

// runCodec runs source with the codec harness and returns its result as text.
func runCodec(t *testing.T, limits schemas.MCPCodeModeLimits, source string) string {
	t.Helper()
	var out string
	err := execute(context.Background(), options{limits: limits, source: source, install: codecHarness(limits),
		finish: func(_ *execution, v qjs.Value) error { out = v.String(); return nil }})
	if err != nil {
		t.Fatalf("%s: %v", source, err)
	}
	return out
}

// Values cross the boundary as their JSON text, and values JSON cannot hold are refused.
func TestCodecCrossesAsJSONText(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	for _, tc := range []struct{ expr, want string }{
		{`{a: "héllo ☃ 😀", b: [1, 2.5, -0, 1e21]}`, `{"a":"héllo ☃ 😀","b":[1,2.5,0,1e+21]}`},
		{`"\ud800 lone"`, "\"\ufffd lone\""},
		{`{n: NaN, i: Infinity, m: -Infinity}`, `{"i":null,"m":null,"n":null}`},
		{`undefined`, `<none>`},
		{`null`, `null`},
		{`{u: undefined, f() {}, s: Symbol("x"), [Symbol("k")]: 1}`, `{}`},
		{`[undefined, () => 1, Symbol("x")]`, `[null,null,null]`},
		{`() => 1`, `<none>`},
		{`Symbol("x")`, `<none>`},
		{`new Date(0)`, `"1970-01-01T00:00:00.000Z"`},
		{`new Map([[1, 2]])`, `{}`},
		// A BigInt crosses as its decimal string, whatever the script did to BigInt.prototype.
		{`10n`, `"10"`},
		{`{b: 1n, c: [2n ** 70n, -3n]}`, `{"b":"1","c":["1180591620717411303424","-3"]}`},
		{`(BigInt.prototype.toString = () => "x", 5n)`, `"5"`},
		{`(1n << 4096n) - 1n`, `"` + new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 4096), big.NewInt(1)).String() + `"`},
	} {
		if got := runCodec(t, limits, `return enc(`+tc.expr+`)`); got != tc.want {
			t.Errorf("enc(%s) = %s, want %s", tc.expr, got, tc.want)
		}
	}
	// Values JSON cannot hold are refused with the engine's TypeError, a BigInt beside them too.
	for _, expr := range []string{`(() => { const a = []; a.push(a); return a })()`, `(() => { const a = [1n]; a.push(a); return a })()`} {
		if got := runCodec(t, limits, `return enc(`+expr+`)`); !strings.HasPrefix(got, "error: TypeError") {
			t.Errorf("enc(%s) = %s, want a TypeError", expr, got)
		}
	}
	// A BigInt over 4096 bits is the integer size bound, which the gateway tells from any
	// script error, so no boundary lets the script catch it.
	for _, expr := range []string{`[1n << 4096n]`, `-(1n << 5000n)`, `{ get a() { throw new TypeError("mine") }, b: 1n << 4096n }`} {
		got := runCodec(t, limits, `return enc(`+expr+`)`)
		if expr == "{ get a() { throw new TypeError(\"mine\") }, b: 1n << 4096n }" {
			if !strings.Contains(got, "mine") {
				t.Errorf("a script's own TypeError became the bound: %s", got)
			}
			continue
		}
		if got != "error: "+errIntegerSize.Error() {
			t.Errorf("enc(%s) = %s, want the integer bound", expr, got)
		}
	}
}

// A value is serialized once: a getter beside a BigInt runs one time.
func TestCodecSerializesOnce(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	if got := runCodec(t, limits, `let n = 0; const v = { get a() { n++; return n }, b: 1n }; enc(v); return n`); got != "1" {
		t.Fatalf("the getter ran %s times", got)
	}
}

// A text whose UTF-16 length fits but whose UTF-8 copy might not is copied in pieces: a value
// that fits round-trips exactly, a surrogate pair across a piece boundary included, and one that
// does not fit is refused.
func TestCodecCopiesLongTextInPieces(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxValueBytes: 100000}.WithDefaults()
	source := `return enc("a".repeat(` + strconv.Itoa(copyChunk-2) + `) + "😀é".repeat(9000))`
	want, _ := json.Marshal(strings.Repeat("a", copyChunk-2) + strings.Repeat("😀é", 9000))
	if got := runCodec(t, limits, source); got != string(want) {
		t.Fatalf("a long multibyte text did not round-trip (%d bytes, want %d)", len(got), len(want))
	}
	if got := runCodec(t, limits, `return enc("☃".repeat(40000))`); got != "error: "+errValueSize.Error() {
		t.Fatalf("a text over the limit in bytes: %.80s", got)
	}
}

// A tool result handed over as JSON text is checked against the bounds before it is parsed,
// with no Go value built for it.
func TestCodecJSONTextResults(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxValueBytes: 4096, MaxNestingDepth: 3}.WithDefaults()
	var got []string
	err := execute(context.Background(), options{limits: limits, source: `return 1`,
		install: func(e *execution) error {
			for _, text := range []string{`{"a":[1,"x"]}`, `[[[[1]]]]`, `[` + strings.Repeat("0,", 3000) + `0]`, `"` + strings.Repeat("x", 5000) + `"`} {
				v, err := e.jsonTextToValue(text)
				if err != nil {
					got = append(got, err.Error())
					continue
				}
				out, _, err := e.valueToGo(v)
				if err != nil {
					return err
				}
				encoded, _ := json.Marshal(out)
				got = append(got, string(encoded))
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`{"a":[1,"x"]}`, errValueNesting.Error(), errValueSize.Error(), errValueSize.Error()}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The size, depth and value-count bounds refuse what passes them, in both directions.
func TestCodecBounds(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxValueBytes: 4096, MaxNestingDepth: 8}.WithDefaults()
	if got := runCodec(t, limits, `return enc("x".repeat(5000))`); !strings.Contains(got, "size limit") {
		t.Errorf("oversize: %s", got)
	}
	// Three bytes per unit: a text under the limit in units but over it in bytes is refused after the bounded copy.
	if got := runCodec(t, limits, `return enc("☃".repeat(2000))`); !strings.Contains(got, "size limit") {
		t.Errorf("oversize in bytes: %s", got)
	}
	if got := runCodec(t, limits, `return enc("☃".repeat(1000))`); strings.HasPrefix(got, "error") {
		t.Errorf("within the limit: %s", got)
	}
	if got := runCodec(t, limits, `let v = 1; for (let i = 0; i < 9; i++) v = [v]; return enc(v)`); !strings.Contains(got, "nesting limit") {
		t.Errorf("deep: %s", got)
	}
	if got := runCodec(t, limits, `let v = 1; for (let i = 0; i < 8; i++) v = {k: v}; return enc(v)`); strings.HasPrefix(got, "error") {
		t.Errorf("at the depth limit: %s", got)
	}
	if got := runCodec(t, limits, `return enc(new Array(2000).fill(0))`); !strings.Contains(got, "size limit") {
		t.Errorf("too many values: %s", got)
	}
	// Containers count: 1023 one-item arrays hold 2047 values, past the 1024 a 4 KiB limit allows,
	// while a flat array of 1023 numbers (1024 values) is within it.
	if got := runCodec(t, limits, `return enc(new Array(1023).fill([0]))`); !strings.Contains(got, "size limit") {
		t.Errorf("nested containers must count: %s", got)
	}
	if got := runCodec(t, limits, `return enc(new Array(1023).fill(0))`); strings.HasPrefix(got, "error") {
		t.Errorf("a flat array within the count: %s", got)
	}
	// Structure inside strings is not structure.
	if got := runCodec(t, limits, `return enc("[[[[[[[[[[[[,,,,]]]]]]]]")`); strings.HasPrefix(got, "error") {
		t.Errorf("brackets in a string: %s", got)
	}
	for _, text := range []string{`"` + strings.Repeat("x", 5000) + `"`, `[[[[[[[[[1]]]]]]]]]`} {
		if got := runCodec(t, limits, `try { dec(`+jsQuote(text)+`); return "accepted" } catch (e) { return String(e) }`); got == "accepted" {
			t.Errorf("dec(%.20s...) accepted a value over the limits", text)
		}
	}
	if got := runCodec(t, limits, `const v = dec('{"a":[1,"x",null,true],"b":{"c":"\u2028"}}'); return Object.getPrototypeOf(v) === Object.prototype && v.a[1] === "x" && v.b.c === "\u2028"`); got != "true" {
		t.Errorf("dec: %s", got)
	}
}

// A bound error that ends a run reaches the model as its own text, not as an internal error.
func TestCodecBoundErrorsKeepTheirText(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxValueBytes: 2048, MaxNestingDepth: 3}.WithDefaults()
	for source, want := range map[string]string{
		`return "x".repeat(4096)`: "code mode value exceeds size limit",
		`return [[[[1]]]]`:        "code mode value exceeds nesting limit",
	} {
		err := execute(context.Background(), options{limits: limits, source: source,
			finish: func(e *execution, v qjs.Value) error { _, _, err := e.valueToGo(v); return err }})
		if err == nil || err.Error() != want {
			t.Errorf("%s: want %q, got %v", source, want, err)
		}
	}
}

// Only an object whose prototype is Object.prototype or null is a plain object.
func TestPlainObjectCheck(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	got := runCodec(t, limits, `class C {}; return [plain({}), plain(Object.create(null)), plain({a: 1}), plain([]), plain(new C()), plain(new Date()),
		plain(() => 1), plain("s"), plain(null), plain(new Map())].join(",")`)
	if got != "true,true,true,false,false,false,false,false,false,false" {
		t.Fatalf("plain: %s", got)
	}
}

// jsQuote quotes text as a JavaScript string literal.
func jsQuote(text string) string {
	out, _ := json.Marshal(text)
	return string(out)
}

// FuzzDecodeBounded feeds arbitrary text to the bounded decoder: it must never panic or pass the bounds.
func FuzzDecodeBounded(f *testing.F) {
	for _, seed := range []string{`{}`, `[1,[2,[3]]]`, `"\ud800"`, `{"a":"]]]]"}`, `[`, `"unterminated`, `1e999`, `{"a":1}{"b":2}`, `[` + strings.Repeat("[", 100), `"\\"`} {
		f.Add(seed)
	}
	limits := schemas.MCPCodeModeLimits{MaxValueBytes: 4096, MaxNestingDepth: 16}.WithDefaults()
	f.Fuzz(func(t *testing.T, text string) {
		value, err := decodeBounded(text, limits)
		if err != nil {
			return
		}
		// What decoded must have stayed within the depth bound.
		var depth func(v interface{}) int
		depth = func(v interface{}) int {
			d := 0
			switch v := v.(type) {
			case []interface{}:
				for _, x := range v {
					d = max(d, depth(x))
				}
				return d + 1
			case map[string]interface{}:
				for _, x := range v {
					d = max(d, depth(x))
				}
				return d + 1
			}
			return 0
		}
		if depth(value) > limits.MaxNestingDepth {
			t.Fatalf("decoded deeper than the limit: %q", text)
		}
	})
}

// BenchmarkCodecRoundTrip measures a value crossing to Go and back.
func BenchmarkCodecRoundTrip(b *testing.B) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	payload := map[string]interface{}{"items": make([]interface{}, 0, 64)}
	for i := 0; i < 64; i++ {
		payload["items"] = append(payload["items"].([]interface{}), map[string]interface{}{"id": i, "title": "issue title number", "open": true})
	}
	b.ReportAllocs()
	for b.Loop() {
		err := execute(context.Background(), options{limits: limits, source: `return 1`, install: func(e *execution) error {
			v, err := e.goToValue(payload)
			if err != nil {
				return err
			}
			_, _, err = e.valueToGo(v)
			return err
		}})
		if err != nil {
			b.Fatal(err)
		}
	}
}
