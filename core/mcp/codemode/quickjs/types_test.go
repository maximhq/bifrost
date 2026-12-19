//go:build !tinygo && !wasm

package quickjs

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// schemaOf decodes a JSON Schema the way a discovered tool's arrives.
func schemaOf(t *testing.T, text string) *schemas.OrderedMap {
	t.Helper()
	node := schemas.NewOrderedMap()
	if err := json.Unmarshal([]byte(text), node); err != nil {
		t.Fatal(err)
	}
	return node
}

// A JSON Schema renders as the TypeScript type its declarations show.
func TestTSTypeFromJSONSchema(t *testing.T) {
	for _, tc := range []struct{ schema, want string }{
		{`{"type":"string"}`, `string`},
		{`{"type":"integer"}`, `number`},
		{`{"type":["string","null"]}`, `string | null`},
		{`{"enum":["open","closed",1,true,null]}`, `"open" | "closed" | 1 | true | null`},
		{`{"const":"a\"b\u2028c"}`, `"a\"b\u2028c"`},
		{`{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"number"}]}}`, `(string | number)[]`},
		{`{"type":"array"}`, `unknown[]`},
		{`{"type":"object","properties":{"a":{"type":"string"},"class":{"type":"boolean"},"my-key":{},"x\"y":{"type":"null"}},"required":["a"]}`,
			`{ a: string; class?: boolean; "my-key"?: unknown; "x\"y"?: null }`},
		{`{"type":"object","additionalProperties":{"type":"number"}}`, `{ [key: string]: number }`},
		{`{"type":"object","properties":{"id":{"type":"number"}},"required":["id"],"additionalProperties":{"type":"string"}}`, `{ id: number; [key: string]: string | number }`},
		{`{"type":"object","properties":{"id":{"type":"number"},"a":{"type":"boolean"}},"required":["id"],"additionalProperties":{"type":"string"}}`,
			`{ id: number; a?: boolean; [key: string]: string | number | boolean | undefined }`},
		{`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":{"type":"string"}}`, `{ id: string; [key: string]: string }`},
		{`{"oneOf":[{"type":"object","properties":{"kind":{"const":"a"}},"required":["kind"]},{"type":"object","properties":{"kind":{"const":"b"}}}]}`,
			`{ kind: "a" } | { kind?: "b" }`},
		{`{"allOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"b":{"type":"string"}}}]}`, `{ a?: string } & { b?: string }`},
		{`{"$ref":"#/$defs/x"}`, `unknown`},
		// A $ref is not resolved here, whatever sits beside it.
		{`{"$ref":"#/$defs/x","type":"string"}`, `unknown`},
		{`{"type":"string"}`, `string`},
		// Literals meet the composition they sit beside.
		{`{"enum":["a","b"],"allOf":[{"enum":["b","c"]}]}`, `("a" | "b") & ("b" | "c")`},
		{`{"const":"a","allOf":[{"const":"b"}]}`, `"a" & "b"`},
		// An object type stays an object beside a composition that allows null.
		{`{"type":"object","anyOf":[{"type":"null"},{"type":"object","properties":{"id":{"type":"string"}}}]}`, `object & (null | { id?: string })`},
		{`{}`, `unknown`},
		{`true`, `unknown`},
		{`false`, `never`},
		{`{"anyOf":[{"type":"string"},{}]}`, `unknown`},
		// A const or enum of objects or arrays keeps the schema's type.
		{`{"type":"object","const":{"a":1}}`, `{}`},
		{`{"type":"array","items":{"type":"integer"},"enum":[[1,2]]}`, `number[]`},
		// A schema's own type or properties beside a composition are one more part of the intersection.
		{`{"type":"string","allOf":[{"minLength":1}]}`, `string & unknown`},
		{`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"allOf":[{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"b":{"type":"string"}}}]}]}`,
			`{ id: string } & ({ a?: string } | { b?: string })`},
		{`{"type":"object","oneOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"b":{"type":"string"}}}]}`, `{ a?: string } | { b?: string }`},
		// not of everything matches nothing, and a property no value may take is left out.
		{`{"not":{}}`, `never`},
		{`{"anyOf":[{"not":{}},{"type":"string"}]}`, `never | string`},
		{`{"type":"object","properties":{"a":{"type":"string"},"b":false,"c":{"not":{}}}}`, `{ a?: string }`},
		// A required property no value may take makes the object impossible.
		{`{"type":"object","properties":{"x":false},"required":["x"]}`, `never`},
		{`{"type":"object","properties":{"x":{"not":{}}},"required":["x"]}`, `never`},
		{`{"type":"object","properties":{"x":{"not":true}},"required":["x"]}`, `never`},
		// A required name properties does not list is still required, typed by additionalProperties.
		{`{"type":"object","required":["id"]}`, `{ id: unknown }`},
		{`{"type":"object","properties":{"a":{"type":"string"}},"required":["a","id"],"additionalProperties":{"type":"number"}}`, `{ a: string; id: number; [key: string]: number | string }`},
		{`{"type":"object","required":["id"],"additionalProperties":false}`, `never`},
		// A required name a pattern may match is not an additional property: it stays possible.
		{`{"type":"object","required":["id"],"patternProperties":{"^id$":{"type":"string"}},"additionalProperties":false}`, `{ id: unknown }`},
		// A pattern-matched value may differ from additionalProperties, so the index admits anything.
		{`{"type":"object","required":["id"],"patternProperties":{"^id$":{"type":"string"}},"additionalProperties":{"type":"number"}}`, `{ id: unknown; [key: string]: unknown }`},
		// A property no value may take stays excluded from an index signature that would admit it.
		{`{"type":"object","properties":{"x":false},"additionalProperties":{"type":"string"}}`, `{ x?: never; [key: string]: string | undefined }`},
		{`{"type":"object","properties":{"x":false}}`, `{}`},
		// required with no type or properties constrains only objects, as properties does.
		{`{"required":["id"]}`, `{ id: unknown } | null | boolean | number | string | unknown[]`},
		{`{"required":["id"],"allOf":[{"type":"object","properties":{"id":{"type":"string"}}}]}`, `({ id: unknown } | null | boolean | number | string | unknown[]) & { id?: string }`},
		// properties with no type constrain only objects: every other value stays allowed, so a
		// nested parameter with no type may also be null.
		{`{"properties":{"x":{"type":"string"}}}`, `{ x?: string } | null | boolean | number | string | unknown[]`},
		{`{"type":"object","properties":{"p":{"properties":{"x":{"type":"string"}}}}}`, `{ p?: { x?: string } | null | boolean | number | string | unknown[] }`},
	} {
		var schema interface{}
		if tc.schema == "true" || tc.schema == "false" {
			schema = tc.schema == "true"
		} else {
			schema = schemaOf(t, tc.schema)
		}
		if got := tsType(schema, 0); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.schema, got, tc.want)
		}
	}
	// Both sides of each limit: six levels of nesting render, a seventh is unknown; sixteen union
	// members render, a seventeenth makes the union unknown.
	for _, tc := range []struct {
		levels int
		want   string
	}{{6, "string" + strings.Repeat("[]", 6)}, {7, "unknown" + strings.Repeat("[]", 7)}} {
		nested := `{"type":"string"}`
		for i := 0; i < tc.levels; i++ {
			nested = `{"type":"array","items":` + nested + `}`
		}
		if got := tsType(schemaOf(t, nested), 0); got != tc.want {
			t.Errorf("%d levels: got %s, want %s", tc.levels, got, tc.want)
		}
	}
	for _, width := range []int{16, 17} {
		literals := make([]string, 0, width)
		consts := make([]string, 0, width)
		for i := 0; i < width; i++ {
			literals = append(literals, fmt.Sprintf(`"v%d"`, i))
			consts = append(consts, fmt.Sprintf(`{"const":"v%d"}`, i))
		}
		want := strings.Join(literals, " | ")
		if width > maxUnionMembers {
			want = "unknown"
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			if got := tsType(schemaOf(t, `{"`+key+`":[`+strings.Join(consts, ",")+`]}`), 0); got != want {
				t.Errorf("%s of %d members: got %s, want %s", key, width, got, want)
			}
		}
	}
	deep := `{"type":"string"}`
	for i := 0; i < 20; i++ {
		deep = `{"type":"array","items":` + deep + `}`
	}
	if got := tsType(schemaOf(t, deep), 0); !strings.Contains(got, "unknown") {
		t.Errorf("deep nesting must end in unknown: %s", got)
	}
	members := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		members = append(members, `{"const":"v`+string(rune('a'+i))+`"}`)
	}
	if got := tsType(schemaOf(t, `{"anyOf":[`+strings.Join(members, ",")+`]}`), 0); got != "unknown" {
		t.Errorf("a wide union must be unknown: %s", got)
	}
}

// TestParametersSchemaRendersAToolsParameters checks the adapter from a tool's parameters to the
// renderer: a tool fresh from discovery and the same tool restored from its stored JSON render
// one declaration.
func TestParametersSchemaRendersAToolsParameters(t *testing.T) {
	properties := schemas.NewOrderedMap()
	properties.Set("id", map[string]interface{}{"type": "string"})
	properties.Set("limit", map[string]interface{}{"type": "integer"})
	fresh := &schemas.ToolFunctionParameters{Type: "object", Properties: properties, Required: []string{"id"}}
	stored, err := schemas.MarshalSorted(fresh)
	if err != nil {
		t.Fatal(err)
	}
	var restored schemas.ToolFunctionParameters
	if err := json.Unmarshal(stored, &restored); err != nil {
		t.Fatal(err)
	}
	const want = "{ id: string; limit?: number }"
	for name, params := range map[string]*schemas.ToolFunctionParameters{"fresh": fresh, "restored": &restored} {
		if got := tsType(parametersSchema(params), 0); got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
	if parametersSchema(nil) != nil {
		t.Error("no parameters must render as no schema")
	}
}

// TestRequiredNamesRenderTheAdditionalTypeOnce checks that a schema naming required keys properties
// does not list renders them all, each typed by additionalProperties rendered once, up to
// maxUnionMembers of them; past that it renders unknown rather than a list that leaves one out, and a
// closed schema that prohibits them is still never.
func TestRequiredNamesRenderTheAdditionalTypeOnce(t *testing.T) {
	required := func(n int, extra string) string {
		names := make([]string, 0, n)
		for i := 0; i < n; i++ {
			names = append(names, fmt.Sprintf(`"k%d"`, i))
		}
		return tsType(schemaOf(t, `{"type":"object","required":[`+strings.Join(names, ",")+`],"additionalProperties":`+extra+`}`), 0)
	}
	fields := make([]string, 0, maxUnionMembers+1)
	for i := 0; i < maxUnionMembers; i++ {
		fields = append(fields, fmt.Sprintf("k%d: string", i))
	}
	if got, want := required(maxUnionMembers, `{"type":"string"}`), "{ "+strings.Join(append(fields, "[key: string]: string"), "; ")+" }"; got != want {
		t.Fatalf("want every required name and the index signature:\n got %.300s\nwant %s", got, want)
	}
	for _, n := range []int{maxUnionMembers + 1, 1000} {
		if got := required(n, `{"type":"string"}`); got != "unknown" {
			t.Fatalf("%d required names: want unknown, not a list that leaves names out, got %.300s", n, got)
		}
		if got := required(n, `false`); got != "never" {
			t.Fatalf("%d required names a closed schema prohibits: want never, got %.300s", n, got)
		}
	}
}
