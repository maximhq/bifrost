package output

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestPrintTable verifies common API collection envelopes render as rows.
func TestPrintTable(t *testing.T) {
	var buffer bytes.Buffer
	if err := Print(&buffer, []byte(`{"data":[{"id":"b","name":"Beta"},{"id":"a","name":"Alpha"}]}`), Table); err != nil {
		t.Fatal(err)
	}
	result := buffer.String()
	for _, expected := range []string{"ID", "NAME", "b", "Beta", "a", "Alpha"} {
		if !strings.Contains(result, expected) {
			t.Fatalf("table %q does not contain %q", result, expected)
		}
	}
}

// TestPrintWideTable verifies rich API objects stay readable in the default
// human-oriented format while complete data remains available as JSON/YAML.
func TestPrintWideTable(t *testing.T) {
	body := []byte(`{"data":[{"id":"f1a8276c-333c-4c7b-86a7-3e8d90b27201","name":"Z Test User 03598","email":"ztestuser03598@example.com","status":"active","roles":[{"id":"8837d356-83d2-49fe-9085-a6e33d25cd47","name":"viewer"}],"created_at":"2026-05-15T08:02:44Z","updated_at":"2026-05-15T08:02:44Z","department":"Load Testing","title":"Load Test","businessPhones":[],"extensionAttribute1":null}]}`)

	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	result := buffer.String()
	for _, expected := range []string{"ID", "NAME", "EMAIL", "STATUS", "ROLES", "viewer", " of 9 fields", "--output json"} {
		if !strings.Contains(result, expected) {
			t.Fatalf("table %q does not contain %q", result, expected)
		}
	}
	for _, unexpected := range []string{"businessPhones", "extensionAttribute1", `[{"id"`} {
		if strings.Contains(result, unexpected) {
			t.Fatalf("table %q unexpectedly contains %q", result, unexpected)
		}
	}

	buffer.Reset()
	if err := Print(&buffer, body, JSON); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{`"businessPhones": []`, `"extensionAttribute1": null`, `"name": "viewer"`} {
		if !strings.Contains(buffer.String(), expected) {
			t.Fatalf("JSON output does not contain complete field %q: %q", expected, buffer.String())
		}
	}
}

func TestPrintTableSummarizesAndTruncatesNestedValues(t *testing.T) {
	body := []byte(`[{"id":"one","metadata":{"region":"us-east-1","owner":"platform"},"providers":["openai","anthropic"],"description":"This description is deliberately longer than forty-eight Unicode code points so it is truncated."}]`)

	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	result := buffer.String()
	for _, expected := range []string{"region=us-east-1", "openai, anthropic", "…"} {
		if !strings.Contains(result, expected) {
			t.Fatalf("table %q does not contain %q", result, expected)
		}
	}
	if strings.Contains(result, `{"region"`) {
		t.Fatalf("table contains raw nested JSON: %q", result)
	}
}

// TestPrintRawIsByteIdentical verifies Raw writes the body without interpretation,
// including bodies that do not end in a newline.
func TestPrintRawIsByteIdentical(t *testing.T) {
	body := []byte(`{"ok":true}`)
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Raw); err != nil {
		t.Fatal(err)
	}
	if got := buffer.Bytes(); !bytes.Equal(got, body) {
		t.Fatalf("raw output = %q, want %q", got, body)
	}
}

// TestPrintPreservesLargeIntegers verifies integers beyond float64's exact
// range keep their lexeme through JSON, YAML, and table rendering.
func TestPrintPreservesLargeIntegers(t *testing.T) {
	body := []byte(`{"id":9007199254740993}`)

	var buffer bytes.Buffer
	if err := Print(&buffer, body, JSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buffer.String(), "9007199254740993") {
		t.Fatalf("JSON output = %q, want the exact integer lexeme", buffer.String())
	}

	buffer.Reset()
	if err := Print(&buffer, body, YAML); err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); !strings.Contains(got, "id: 9007199254740993") {
		t.Fatalf("YAML output = %q, want an unquoted numeric scalar", got)
	}

	buffer.Reset()
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buffer.String(), "9007199254740993") {
		t.Fatalf("table output = %q, want the exact integer lexeme", buffer.String())
	}
}

// TestPrintRejectsTrailingData verifies that formatting does not discard
// extra content after the first JSON value.
func TestPrintRejectsTrailingData(t *testing.T) {
	for _, body := range []string{`{"ok":true}garbage`, `{"ok":true}}`, `[1] ]trailing`, `true false`} {
		for _, format := range []Format{JSON, YAML, Table} {
			var buffer bytes.Buffer
			if err := Print(&buffer, []byte(body), format); err != nil {
				t.Fatal(err)
			}
			if got := buffer.String(); got != body {
				t.Errorf("%s output = %q, want fallback %q", format, got, body)
			}
		}
	}
}

func TestPrintAcceptsTrailingWhitespace(t *testing.T) {
	var buffer bytes.Buffer
	if err := Print(&buffer, []byte("[1] \t\r\n"), JSON); err != nil {
		t.Fatal(err)
	}
	if got, want := buffer.String(), "[\n  1\n]\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

// escapeCode is a literal ESC control byte, built at runtime so the JSON
// fixtures below carry a real control character rather than its escaped form.
var escapeCode = string(rune(0x1b))

// TestPrintTableFallbackSanitizesControlCharacters verifies malformed or
// trailing input that falls back from Table to a raw write still gets
// sanitized, since the user asked for human-oriented output, not Raw.
func TestPrintTableFallbackSanitizesControlCharacters(t *testing.T) {
	body := []byte("not json" + escapeCode + "[31mRed")
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("table fallback output contains an ESC control character: %q", buffer.String())
	}
	if !strings.Contains(buffer.String(), "Red") {
		t.Fatalf("table fallback output dropped surrounding text: %q", buffer.String())
	}
}

// TestPrintJSONFallbackStaysRaw verifies the JSON/YAML fallback for
// malformed input remains byte-preserving, unlike the Table fallback.
func TestPrintJSONFallbackStaysRaw(t *testing.T) {
	body := []byte("not json" + escapeCode + "[31mRed")
	var buffer bytes.Buffer
	if err := Print(&buffer, body, JSON); err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); got != string(body) {
		t.Fatalf("JSON fallback output = %q, want raw fallback %q", got, body)
	}
}

// TestPrintTableStripsControlCharacters verifies a row cell cannot inject
// terminal escape sequences into human-oriented table output.
func TestPrintTableStripsControlCharacters(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"data": []any{map[string]any{"id": "a", "name": "Evil" + escapeCode + "[31mRed"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("table output contains an ESC control character: %q", buffer.String())
	}
	if !strings.Contains(buffer.String(), "Red") {
		t.Fatalf("table output dropped surrounding text: %q", buffer.String())
	}
}

// TestPrintObjectStripsControlCharacters verifies the single-object rendering
// path (scalar) shares the same sanitizer as table cells.
func TestPrintObjectStripsControlCharacters(t *testing.T) {
	body, err := json.Marshal(map[string]any{"name": "Evil" + escapeCode + "[31mRed"})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("object output contains an ESC control character: %q", buffer.String())
	}
	if !strings.Contains(buffer.String(), "Red") {
		t.Fatalf("object output dropped surrounding text: %q", buffer.String())
	}
}

// TestPrintObjectKeyStripsControlCharacters verifies an object key
// containing ESC cannot inject terminal escape sequences via printObject.
func TestPrintObjectKeyStripsControlCharacters(t *testing.T) {
	key := "Evil" + escapeCode + "Key"
	body, err := json.Marshal(map[string]any{key: "value"})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("object output contains an ESC control character in a key: %q", buffer.String())
	}
}

// TestPrintRowsHeaderKeyStripsControlCharacters verifies a collection's
// column header cannot inject terminal escape sequences via printRows.
func TestPrintRowsHeaderKeyStripsControlCharacters(t *testing.T) {
	key := "Evil" + escapeCode + "Key"
	body, err := json.Marshal(map[string]any{
		"data": []any{map[string]any{key: "value", "id": "a"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("table output contains an ESC control character in a header key: %q", buffer.String())
	}
}

// TestPrintNestedObjectKeyStripsControlCharacters verifies summarized nested
// objects cannot inject terminal escape sequences through their keys.
func TestPrintNestedObjectKeyStripsControlCharacters(t *testing.T) {
	key := "Evil" + escapeCode + "Key"
	body, err := json.Marshal(map[string]any{
		"data": []any{map[string]any{"id": "row", "metadata": map[string]any{key: "value"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Table); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(buffer.String(), '\x1b') {
		t.Fatalf("table output contains an ESC control character in a nested key: %q", buffer.String())
	}
	if !strings.Contains(buffer.String(), "EvilKey=value") {
		t.Fatalf("table output dropped the sanitized nested key: %q", buffer.String())
	}
}

// TestPrintRawDoesNotSanitizeControlCharacters verifies Raw stays unfiltered.
func TestPrintRawDoesNotSanitizeControlCharacters(t *testing.T) {
	body := []byte(escapeCode + "[31mRed" + escapeCode + "[0m")
	var buffer bytes.Buffer
	if err := Print(&buffer, body, Raw); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buffer.Bytes(), body) {
		t.Fatalf("raw output modified control characters: %q", buffer.Bytes())
	}
}

// TestPrintJSON verifies compact input is normalized for automation.
func TestPrintJSON(t *testing.T) {
	var buffer bytes.Buffer
	if err := Print(&buffer, []byte(`{"ok":true}`), JSON); err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); got != "{\n  \"ok\": true\n}\n" {
		t.Fatalf("JSON output = %q", got)
	}
}

// TestPrintYAML verifies structured output is available for configuration workflows.
func TestPrintYAML(t *testing.T) {
	var buffer bytes.Buffer
	if err := Print(&buffer, []byte(`{"name":"test","enabled":true}`), YAML); err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); !strings.Contains(got, "name: test") || !strings.Contains(got, "enabled: true") {
		t.Fatalf("YAML output = %q", got)
	}
}

// TestPrintYAMLScalarTyping pins how every JSON scalar shape renders in YAML:
// numbers stay unquoted with their lexeme, strings that a YAML reader would
// type as a number, boolean, null or timestamp are quoted, and nesting,
// multi-line text and top-level scalars keep their layout.
func TestPrintYAMLScalarTyping(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"YAML-SCALAR-01 integer", `{"i":42}`, "i: 42\n"},
		{"YAML-SCALAR-02 negative integer", `{"i":-7}`, "i: -7\n"},
		{"YAML-SCALAR-03 large integer", `{"i":9007199254740993}`, "i: 9007199254740993\n"},
		{"YAML-SCALAR-04 float", `{"f":1.5}`, "f: 1.5\n"},
		{"YAML-SCALAR-05 float with zero fraction", `[2.0]`, "- 2.0\n"},
		{"YAML-SCALAR-06 exponent", `{"x":1e10}`, "x: 1e10\n"},
		{"YAML-SCALAR-07 boolean", `{"b":false}`, "b: false\n"},
		{"YAML-SCALAR-08 null value and reserved key", `{"n":null}`, "\"n\": null\n"},
		{"YAML-SCALAR-09 numeric string", `{"s":"123"}`, "s: \"123\"\n"},
		{"YAML-SCALAR-10 boolean string", `{"t":"true"}`, "t: \"true\"\n"},
		{"YAML-SCALAR-11 yes string and reserved key", `{"y":"yes"}`, "\"y\": \"yes\"\n"},
		{"YAML-SCALAR-12 off string and reserved key", `{"off":"off"}`, "\"off\": \"off\"\n"},
		{"YAML-SCALAR-13 tilde string", `{"t":"~"}`, "t: \"~\"\n"},
		{"YAML-SCALAR-14 empty string", `{"e":""}`, "e: \"\"\n"},
		{"YAML-SCALAR-15 date string", `{"d":"2024-01-01"}`, "d: \"2024-01-01\"\n"},
		{"YAML-SCALAR-16 octal string", `{"o":"0o17"}`, "o: \"0o17\"\n"},
		{"YAML-SCALAR-17 hex string", `{"h":"0x1F"}`, "h: \"0x1F\"\n"},
		{"YAML-SCALAR-18 colon string", `{"c":"a: b"}`, "c: 'a: b'\n"},
		{"YAML-SCALAR-19 multi-line string", `{"m":"a\nb"}`, "m: |-\n    a\n    b\n"},
		{"YAML-SCALAR-20 unicode string", `{"u":"h\u00e9llo"}`, "u: h\u00e9llo\n"},
		{"YAML-SCALAR-21 nested array of mixed scalars", `{"o":{"arr":[1,"2",null,{"k":"0x1F"}]}}`, "o:\n    arr:\n        - 1\n        - \"2\"\n        - null\n        - k: \"0x1F\"\n"},
		{"YAML-SCALAR-22 sorted keys", `{"b":1,"a":2}`, "a: 2\nb: 1\n"},
		{"YAML-SCALAR-23 top-level string", `"plain"`, "plain\n"},
		{"YAML-SCALAR-24 top-level number", `42`, "42\n"},
		{"YAML-SCALAR-25 top-level null", `null`, "null\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buffer bytes.Buffer
			if err := Print(&buffer, []byte(tc.body), YAML); err != nil {
				t.Fatal(err)
			}
			if got := buffer.String(); got != tc.want {
				t.Fatalf("YAML output for %s = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

// TestPrintYAMLLeadingNewline pins how a string that starts with a newline renders:
// the block scalar keeps every leading newline, so the YAML decodes back to the
// same string, as a value, as a multi-line value and as a top-level string.
func TestPrintYAMLLeadingNewline(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		want  string
		value any
	}{
		{"YAML-LEAD-01 value with one leading newline", `{"k":"\nlead"}`, "k: |4-\n\n    lead\n", map[string]any{"k": "\nlead"}},
		{"YAML-LEAD-02 multi-line value with two leading newlines", `{"k":"\n\nlead\nx"}`, "k: |4-\n\n\n    lead\n    x\n", map[string]any{"k": "\n\nlead\nx"}},
		{"YAML-LEAD-03 top-level string with a leading newline", `"\nlead"`, "|4-\n\n    lead\n", "\nlead"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buffer bytes.Buffer
			if err := Print(&buffer, []byte(tc.body), YAML); err != nil {
				t.Fatal(err)
			}
			if got := buffer.String(); got != tc.want {
				t.Fatalf("YAML output for %s = %q, want %q", tc.body, got, tc.want)
			}
			var decoded any
			if err := yaml.Unmarshal(buffer.Bytes(), &decoded); err != nil {
				t.Fatalf("YAML output for %s does not decode: %v", tc.body, err)
			}
			if !reflect.DeepEqual(decoded, tc.value) {
				t.Fatalf("YAML output for %s decodes to %#v, want %#v", tc.body, decoded, tc.value)
			}
		})
	}
}

// TestCLIRequiresMaintainedYAMLModule verifies the CLI module requires the
// maintained go.yaml.in/yaml/v3 directly and no longer lists the archived
// gopkg.in/yaml.v3 as a direct requirement (an indirect one pulled in by
// another dependency is allowed).
func TestCLIRequiresMaintainedYAMLModule(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	direct := map[string]bool{}
	inRequire := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "require (":
			inRequire = true
			continue
		case inRequire && line == ")":
			inRequire = false
			continue
		case strings.HasPrefix(line, "require "):
			line = strings.TrimSpace(strings.TrimPrefix(line, "require "))
		case !inRequire:
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.Contains(line, "// indirect") {
			continue
		}
		direct[fields[0]] = true
	}
	if direct["gopkg.in/yaml.v3"] {
		t.Errorf("cli/go.mod requires the archived gopkg.in/yaml.v3 directly; use go.yaml.in/yaml/v3")
	}
	if !direct["go.yaml.in/yaml/v3"] {
		t.Errorf("cli/go.mod does not require go.yaml.in/yaml/v3 directly")
	}
}
