package schemas

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// The customer's tagged union: two object alternatives sharing a const discriminator.
func TestFlattenRootCompositionMergesAlternatives(t *testing.T) {
	var params ToolFunctionParameters
	if err := Unmarshal([]byte(`{"type":"object","oneOf":[
		{"type":"object","properties":{"kind":{"type":"string","const":"sales"},"region":{"type":"string"}},"required":["kind"]},
		{"type":"object","properties":{"kind":{"type":"string","const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}
	]}`), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	flat, err := FlattenRootComposition(&params)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	if flat.OneOf != nil || flat.AnyOf != nil || flat.AllOf != nil {
		t.Fatalf("root composition left in place: %+v", flat)
	}
	if got := strings.Join(flat.Properties.Keys(), ","); got != "kind,region,warehouse" {
		t.Fatalf("properties = %s, want kind,region,warehouse", got)
	}
	if got := strings.Join(flat.Required, ","); got != "kind" {
		t.Fatalf("required = %s, want only the field every alternative requires", got)
	}
	kind, _ := flat.Properties.Get("kind")
	kindSchema, ok := kind.(*OrderedMap)
	if !ok {
		t.Fatalf("kind = %T, want the two consts merged under anyOf", kind)
	}
	if members, _ := kindSchema.Get("anyOf"); len(members.([]interface{})) != 2 {
		t.Fatalf("kind anyOf = %v, want both consts", members)
	}
	if len(params.OneOf) != 2 || params.Properties != nil && params.Properties.Len() != 0 {
		t.Fatalf("the caller's schema was mutated: %+v", params)
	}
}

func TestFlattenRootCompositionWithoutCompositionIsUnchanged(t *testing.T) {
	params := &ToolFunctionParameters{Type: "object", Properties: NewOrderedMap()}
	flat, err := FlattenRootComposition(params)
	if err != nil || flat != params {
		t.Fatalf("got (%p, %v), want the same schema back", flat, err)
	}
}

// Raw parameters (Go SDK) hold their root composition only in their bytes. They are flattened
// like decoded ones and keep root members that have no typed field; without a root composition
// they stay raw.
func TestFlattenRootCompositionRawSchemas(t *testing.T) {
	t.Run("root composition is flattened", func(t *testing.T) {
		params, err := NewRawToolFunctionParameters([]byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","minProperties":1,"oneOf":[
			{"type":"object","properties":{"kind":{"type":"string","const":"sales"},"region":{"type":"string"}},"required":["kind"]},
			{"type":"object","properties":{"kind":{"type":"string","const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}
		]}`))
		if err != nil {
			t.Fatalf("raw parameters: %v", err)
		}

		flat, err := FlattenRootComposition(params)
		if err != nil {
			t.Fatalf("flatten: %v", err)
		}
		data, err := Marshal(flat)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var root map[string]interface{}
		if err := Unmarshal(data, &root); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
			if _, ok := root[keyword]; ok {
				t.Fatalf("root %s left in place: %s", keyword, data)
			}
		}
		properties, _ := root["properties"].(map[string]interface{})
		for _, name := range []string{"kind", "region", "warehouse"} {
			if _, ok := properties[name]; !ok {
				t.Fatalf("property %q missing after flattening: %s", name, data)
			}
		}
		if got := fmt.Sprint(root["required"]); got != "[kind]" {
			t.Fatalf("required = %s, want [kind]: %s", got, data)
		}
		if root["$schema"] != "https://json-schema.org/draft/2020-12/schema" || root["minProperties"] != float64(1) {
			t.Fatalf("root members without a typed field were dropped: %s", data)
		}
		if !params.HasRawJSON() {
			t.Fatal("the caller's raw schema was changed")
		}
	})

	t.Run("without a root composition it stays raw", func(t *testing.T) {
		params, err := NewRawToolFunctionParameters([]byte(`{"type":"object","properties":{"note":{"anyOf":[{"type":"string"},{"type":"null"}]}}}`))
		if err != nil {
			t.Fatalf("raw parameters: %v", err)
		}
		flat, err := FlattenRootComposition(params)
		if err != nil || flat != params {
			t.Fatalf("got (%p, %v), want the same raw schema back", flat, err)
		}
	})

	// A boolean schema is a valid union member, which the typed fields cannot hold: false never
	// matches, so it adds no alternative, and true matches anything, so it requires nothing.
	t.Run("boolean union members are flattened", func(t *testing.T) {
		const branch = `{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`
		for name, tc := range map[string]struct {
			schema   string
			required string
		}{
			"false in anyOf": {`{"type":"object","anyOf":[false,` + branch + `]}`, `["q"]`},
			"true in oneOf":  {`{"type":"object","oneOf":[true,` + branch + `]}`, ``},
			"true in allOf":  {`{"type":"object","allOf":[true,` + branch + `]}`, `["q"]`},
		} {
			t.Run(name, func(t *testing.T) {
				params, err := NewRawToolFunctionParameters([]byte(tc.schema))
				if err != nil {
					t.Fatalf("raw parameters: %v", err)
				}
				flat, err := FlattenRootComposition(params)
				if err != nil {
					t.Fatalf("flatten: %v", err)
				}
				data, err := Marshal(flat)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				if got := gjson.GetBytes(data, "properties.q.type").String(); got != "string" {
					t.Fatalf("property q missing after flattening: %s", data)
				}
				if got := gjson.GetBytes(data, "required").Raw; got != tc.required {
					t.Fatalf("required = %s, want %s: %s", got, tc.required, data)
				}
			})
		}
	})

	// enum values need not be strings; one the typed field cannot hold is kept as written.
	t.Run("a root enum of objects is kept", func(t *testing.T) {
		params, err := NewRawToolFunctionParameters([]byte(`{"type":"object","enum":[{"q":"x"}],"anyOf":[{"properties":{"q":{"type":"string"}}}]}`))
		if err != nil {
			t.Fatalf("raw parameters: %v", err)
		}
		flat, err := FlattenRootComposition(params)
		if err != nil {
			t.Fatalf("flatten: %v", err)
		}
		data, err := Marshal(flat)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if got := gjson.GetBytes(data, "enum").Raw; got != `[{"q":"x"}]` || gjson.GetBytes(data, "anyOf").Exists() {
			t.Fatalf("enum = %s, want the caller's enum and no anyOf: %s", got, data)
		}
		if got := gjson.GetBytes(data, "properties.q.type").String(); got != "string" {
			t.Fatalf("property q missing after flattening: %s", data)
		}
	})

	t.Run("a raw schema that does not decode is an error", func(t *testing.T) {
		params, err := NewRawToolFunctionParameters([]byte(`{"required":"kind","oneOf":[{"type":"object"}]}`))
		if err != nil {
			t.Fatalf("raw parameters: %v", err)
		}
		if _, err := FlattenRootComposition(params); err == nil || errors.Is(err, ErrToolSchemaTooComplex) {
			t.Fatalf("got %v, want a decode error", err)
		}
	})
}

func TestFlattenRootCompositionReportsExcessiveComplexity(t *testing.T) {
	members := make([]string, 7) // 2^7 combinations exceed the 64-branch limit.
	for i := range members {
		members[i] = `{"anyOf":[{"type":"object","properties":{"left":{"type":"string"}}},{"type":"object","properties":{"right":{"type":"string"}}}]}`
	}
	var params ToolFunctionParameters
	if err := Unmarshal([]byte(`{"type":"object","allOf":[`+strings.Join(members, ",")+`]}`), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, err := FlattenRootComposition(&params); !errors.Is(err, ErrToolSchemaTooComplex) {
		t.Fatalf("got %v, want ErrToolSchemaTooComplex", err)
	}
}

// Repeated $refs inside nested allOf members expand exponentially while every step yields one
// branch, so a crafted tool schema could stall request conversion; the work budget stops it.
func TestFlattenRootCompositionBoundsExpansionWork(t *testing.T) {
	for _, fanout := range []int{2, 3} {
		t.Run(fmt.Sprintf("fanout %d", fanout), func(t *testing.T) {
			defs := `"d0":{"type":"object","properties":{"x":{"type":"string"}}}`
			for i := 1; i <= 15; i++ {
				refs := make([]string, fanout)
				for j := range refs {
					refs[j] = fmt.Sprintf(`{"$ref":"#/$defs/d%d"}`, i-1)
				}
				defs += fmt.Sprintf(`,"d%d":{"allOf":[%s]}`, i, strings.Join(refs, ","))
			}
			var params ToolFunctionParameters
			if err := Unmarshal([]byte(`{"type":"object","$defs":{`+defs+`},"oneOf":[{"$ref":"#/$defs/d15"}]}`), &params); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			// Without the budget this flattens successfully after exponential work.
			if _, err := FlattenRootComposition(&params); !errors.Is(err, ErrToolSchemaTooComplex) {
				t.Fatalf("got %v, want ErrToolSchemaTooComplex", err)
			}
		})
	}
}

// Keywords beside a $ref apply together with its target; annotations beside it change nothing.
func TestFlattenRootCompositionKeepsRefSiblings(t *testing.T) {
	flatten := func(member string) *ToolFunctionParameters {
		t.Helper()
		var params ToolFunctionParameters
		if err := Unmarshal([]byte(`{"type":"object",
			"$defs":{"A":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}},
			"allOf":[`+member+`]}`), &params); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		flat, err := FlattenRootComposition(&params)
		if err != nil {
			t.Fatalf("flatten: %v", err)
		}
		return flat
	}

	flat := flatten(`{"$ref":"#/$defs/A","properties":{"format":{"type":"string"}},"required":["format"]}`)
	if got := strings.Join(flat.Properties.Keys(), ","); got != "id,format" {
		t.Fatalf("properties = %s, want id,format", got)
	}
	if got := strings.Join(flat.Required, ","); got != "id,format" {
		t.Fatalf("required = %s, want id,format", got)
	}

	flat = flatten(`{"$ref":"#/$defs/A","description":"the record"}`)
	if got := strings.Join(flat.Properties.Keys(), ","); got != "id" {
		t.Fatalf("an annotation beside $ref changed the properties to %s", got)
	}
}

// A false (never-matching) alternative is dropped instead of loosening what the others require,
// and a true member adds no constraint.
func TestFlattenRootCompositionBooleanMembers(t *testing.T) {
	for name, tc := range map[string]struct{ schema, required string }{
		"false alternative at the root": {`{"type":"object","oneOf":[{"not":{}},{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}]}`, "id"},
		"false alternative nested":      {`{"type":"object","oneOf":[{"anyOf":[false,{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}]}]}`, "id"},
		"true member in a nested allOf": {`{"type":"object","oneOf":[{"allOf":[true,{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}]}]}`, "id"},
	} {
		t.Run(name, func(t *testing.T) {
			var params ToolFunctionParameters
			if err := Unmarshal([]byte(tc.schema), &params); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			flat, err := FlattenRootComposition(&params)
			if err != nil {
				t.Fatalf("flatten: %v", err)
			}
			if got := strings.Join(flat.Required, ","); got != tc.required {
				t.Fatalf("required = %q, want %q", got, tc.required)
			}
		})
	}
}

// A false allOf member forbids every value, so the schema can never be satisfied. It cannot be
// flattened into an object schema that keeps that meaning, so flattening reports it.
func TestFlattenRootCompositionFalseAllOfMember(t *testing.T) {
	for name, schema := range map[string]string{
		"raw false":    `{"type":"object","allOf":[false,{"properties":{"q":{"type":"string"}},"required":["q"]}]}`,
		"typed not {}": `{"type":"object","allOf":[{"not":{}},{"properties":{"q":{"type":"string"}},"required":["q"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			params, err := NewRawToolFunctionParameters([]byte(schema))
			if err != nil {
				t.Fatalf("raw: %v", err)
			}
			if _, err := FlattenRootComposition(params); err == nil || !strings.Contains(err.Error(), "never") {
				t.Fatalf("expected an error that the schema never matches, got %v", err)
			}
			var typed ToolFunctionParameters
			if err := Unmarshal([]byte(schema), &typed); err == nil {
				if _, err := FlattenRootComposition(&typed); err == nil || !strings.Contains(err.Error(), "never") {
					t.Fatalf("typed: expected an error that the schema never matches, got %v", err)
				}
			}
		})
	}
}

// A $ref is a URI fragment holding a JSON Pointer: generic type names arrive percent-encoded
// (typescript-json-schema writes Foo<Bar> as Foo%3CBar%3E) and "/" and "~" as ~1 and ~0.
func TestFlattenRootCompositionDecodesRefPointers(t *testing.T) {
	for name, tc := range map[string]struct{ key, ref string }{
		"plain key":       {"A", "#/$defs/A"},
		"escaped slash":   {"a/b", "#/$defs/a~1b"},
		"escaped tilde":   {"a~b", "#/$defs/a~0b"},
		"percent-encoded": {"Foo<Bar>", "#/definitions/Foo%3CBar%3E"},
		"encoded prefix":  {"A", "#/%24defs/A"},
	} {
		t.Run(name, func(t *testing.T) {
			collection := "$defs"
			if strings.HasPrefix(tc.ref, "#/definitions/") {
				collection = "definitions"
			}
			var params ToolFunctionParameters
			if err := Unmarshal([]byte(fmt.Sprintf(`{"type":"object","%s":{%q:{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}},"oneOf":[{"$ref":%q}]}`,
				collection, tc.key, tc.ref)), &params); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			flat, err := FlattenRootComposition(&params)
			if err != nil {
				t.Fatalf("flatten: %v", err)
			}
			if got := strings.Join(flat.Required, ","); got != "id" {
				t.Fatalf("required = %q, want the referenced definition's id", got)
			}
		})
	}
}

// A definition that is itself a $ref with constraining siblings keeps those siblings when a branch
// reaches it through a reference; a bare chain still resolves to its end.
func TestFlattenRootCompositionKeepsSiblingsAlongRefChains(t *testing.T) {
	flatten := func(a string) *ToolFunctionParameters {
		t.Helper()
		var params ToolFunctionParameters
		if err := Unmarshal([]byte(`{"type":"object","$defs":{"A":`+a+`,
			"B":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}},
			"oneOf":[{"$ref":"#/$defs/A"}]}`), &params); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		flat, err := FlattenRootComposition(&params)
		if err != nil {
			t.Fatalf("flatten: %v", err)
		}
		return flat
	}

	flat := flatten(`{"$ref":"#/$defs/B","properties":{"format":{"type":"string"}},"required":["format"]}`)
	if got := strings.Join(flat.Required, ","); got != "id,format" {
		t.Fatalf("required = %q, want id,format", got)
	}

	flat = flatten(`{"$ref":"#/$defs/B"}`)
	if got := strings.Join(flat.Properties.Keys(), ","); got != "id" {
		t.Fatalf("a bare chain resolved to %q, want id", got)
	}

	// A definition that refers to itself beside its own fields ends instead of recursing forever.
	var cyclic ToolFunctionParameters
	if err := Unmarshal([]byte(`{"type":"object","$defs":{"A":{"$ref":"#/$defs/A","properties":{"x":{"type":"string"}}}},
		"oneOf":[{"$ref":"#/$defs/A"}]}`), &cyclic); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	flat, err := FlattenRootComposition(&cyclic)
	if err != nil {
		t.Fatalf("a self-referencing definition failed with %v", err)
	}
	if got := strings.Join(flat.Properties.Keys(), ","); got != "x" {
		t.Fatalf("properties = %q, want the definition's own x", got)
	}
}

// BenchmarkFlattenRootComposition times the flattener Anthropic and Bedrock Claude run on every
// request with tools, and code-mode stubs run per read. "plain" is the no-union fast path.
func BenchmarkFlattenRootComposition(b *testing.B) {
	for _, tc := range []struct{ name, schema string }{
		{"plain", `{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`},
		{"oneOf", `{"type":"object","oneOf":[
			{"type":"object","properties":{"kind":{"type":"string","const":"sales"},"region":{"type":"string"}},"required":["kind"]},
			{"type":"object","properties":{"kind":{"type":"string","const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}]}`},
		{"oneOf via $defs", `{"type":"object",
			"$defs":{"Sales":{"type":"object","properties":{"kind":{"const":"sales"},"region":{"type":"string"}},"required":["kind"]},
				"Inventory":{"type":"object","properties":{"kind":{"const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}},
			"oneOf":[{"$ref":"#/$defs/Sales"},{"$ref":"#/$defs/Inventory"}]}`},
	} {
		var params ToolFunctionParameters
		if err := Unmarshal([]byte(tc.schema), &params); err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := FlattenRootComposition(&params); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestBoundRecursiveToolSchemaMaps(t *testing.T) {
	for _, tc := range []struct {
		name, input, path, want string
		exact                   map[string]string // gjson path -> the number exactly as written
	}{
		{
			name:  "ordinary shared reference",
			input: `{"$defs":{"A":{"type":"string"}},"properties":{"z":{"$ref":"#/$defs/A"},"a":{"$ref":"#/$defs/A"}}}`,
		},
		{
			name:  "optional property recursion",
			input: `{"$defs":{"A":{"type":"object","properties":{"child":{"$ref":"#/$defs/A"}}}},"properties":{"root":{"$ref":"#/$defs/A"}}}`,
		},
		{
			name:  "literal ref in an example",
			input: `{"examples":[{"$ref":"#/$defs/A"}],"$defs":{"A":{"additionalProperties":{"$ref":"#/$defs/A"}}}}`,
		},
		{
			name:  "mutual recursion through legacy definitions with escaped names",
			input: `{"properties":{"root":{"$ref":"#/definitions/A~1B"}},"definitions":{"A/B":{"anyOf":[{"type":"integer"},{"type":"object","additionalProperties":{"$ref":"#/definitions/C"}}]},"C":{"$ref":"#/definitions/A~1B"}}}`,
			path:  "properties.root.anyOf.1.additionalProperties.anyOf.0.type", want: "integer",
		},
		{
			name:  "annotated references",
			input: `{"$defs":{"Filter":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/Filter","description":"nested"}}]}},"properties":{"filter":{"$ref":"#/$defs/Filter","description":"top"}}}`,
			path:  "properties.filter.description", want: "top",
		},
		{
			name:  "malformed reference in an unused definition",
			input: `{"$defs":{"Bad":{"$ref":null},"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"r":{"$ref":"#/$defs/R"}}}`,
		},
		{
			name:  "pruning an anyOf reached through oneOf",
			input: `{"$defs":{"A":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/A"}}]}},"properties":{"v":{"oneOf":[{"$ref":"#/$defs/A"},{"type":"object"}]}}}`,
		},
		{
			name:  "integer beyond float64 precision",
			input: `{"$defs":{"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"id":{"const":9007199254740993},"r":{"$ref":"#/$defs/R"}}}`,
			path:  "properties.r.anyOf.1.additionalProperties.anyOf.0.type", want: "string",
			exact: map[string]string{"properties.id.const": "9007199254740993"},
		},
		{
			name:  "decimal beyond float64 precision",
			input: `{"$defs":{"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"id":{"const":9007199254740993.0},"r":{"$ref":"#/$defs/R"}}}`,
			path:  "properties.r.anyOf.1.additionalProperties.anyOf.0.type", want: "string",
			exact: map[string]string{"properties.id.const": "9007199254740993.0"},
		},
		{
			name:  "exponent beyond float64 precision",
			input: `{"$defs":{"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"id":{"const":9.007199254740993e15},"r":{"$ref":"#/$defs/R"}}}`,
			path:  "properties.r.anyOf.1.additionalProperties.anyOf.0.type", want: "string",
			exact: map[string]string{"properties.id.const": "9.007199254740993e15"},
		},
		{
			name:  "number beyond float64 precision in an unused definition",
			input: `{"$defs":{"Unused":{"const":9007199254740993.0},"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"r":{"$ref":"#/$defs/R"}}}`,
			path:  "properties.r.anyOf.1.additionalProperties.anyOf.0.type", want: "string",
		},
		{
			name:  "decimals that float64 writes back the same",
			input: `{"$defs":{"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{"ratio":{"type":"number","minimum":0.1,"maximum":1.50,"multipleOf":1e-3},"r":{"$ref":"#/$defs/R"}}}`,
			path:  "properties.r.anyOf.1.additionalProperties.anyOf.0.type", want: "string",
			exact: map[string]string{"properties.ratio.minimum": "0.1", "properties.ratio.maximum": "1.50", "properties.ratio.multipleOf": "1e-3"},
		},
		{
			name:  "zod json value recursing through items and additionalProperties",
			input: `{"$defs":{"__schema0":{"anyOf":[{"type":"string"},{"type":"number"},{"type":"boolean"},{"type":"null"},{"type":"array","items":{"$ref":"#/$defs/__schema0"}},{"type":"object","propertyNames":{"type":"string"},"additionalProperties":{"$ref":"#/$defs/__schema0"}}]}},"properties":{"value":{"$ref":"#/$defs/__schema0"}},"required":["value"],"type":"object"}`,
			path:  "properties.value.anyOf.5.additionalProperties.anyOf.0.type", want: "string",
		},
		{
			name:  "recursion through items only",
			input: `{"$defs":{"T":{"anyOf":[{"type":"string"},{"type":"array","items":{"$ref":"#/$defs/T"}}]}},"properties":{"t":{"$ref":"#/$defs/T"}}}`,
		},
		{
			name:  "no finite alternative",
			input: `{"properties":{"root":{"$ref":"#/$defs/A"}},"$defs":{"A":{"type":"object","additionalProperties":{"$ref":"#/$defs/A"}}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := BoundRecursiveToolSchemaMaps([]byte(tc.input))
			if tc.path == "" {
				if string(out) != tc.input {
					t.Fatalf("schema changed: %s", out)
				}
				return
			}
			if strings.Contains(string(out), `"$ref"`) {
				t.Fatalf("schema still has a reference: %s", out)
			}
			if got := gjson.GetBytes(out, tc.path).String(); got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.path, got, tc.want)
			}
			for path, want := range tc.exact {
				if got := gjson.GetBytes(out, path).Raw; got != want {
					t.Fatalf("%s = %s, want %s exactly: %s", path, got, want, out)
				}
			}
		})
	}
}

func TestBoundRecursiveToolSchemaMapsBudget(t *testing.T) {
	nested := strings.Repeat(`{"items":`, maxRecursiveToolSchemaDepth) + `{"type":"string"}` + strings.Repeat("}", maxRecursiveToolSchemaDepth)
	raw := []byte(`{"properties":{"recursive":{"$ref":"#/$defs/R"},"large":` + nested + `},"$defs":{"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}}}`)
	if out := BoundRecursiveToolSchemaMaps(raw); string(out) != string(raw) {
		t.Fatalf("schema exceeding the depth budget should pass through unchanged, got %s", out)
	}
}

// BenchmarkBoundRecursiveToolSchemaMaps measures the rewrite Gemini runs on a schema with a
// recursive map: a zod JSON value type beside ordinary properties with numeric bounds.
func BenchmarkBoundRecursiveToolSchemaMaps(b *testing.B) {
	raw := []byte(`{"$defs":{"__schema0":{"anyOf":[{"type":"string"},{"type":"number"},{"type":"boolean"},{"type":"null"},{"type":"array","items":{"$ref":"#/$defs/__schema0"}},{"type":"object","propertyNames":{"type":"string"},"additionalProperties":{"$ref":"#/$defs/__schema0"}}]}},` +
		`"properties":{"value":{"$ref":"#/$defs/__schema0"},"limit":{"type":"integer","minimum":1,"maximum":100},"ratio":{"type":"number","minimum":0.1,"maximum":1.5},"query":{"type":"string","description":"Search query"}},"required":["value"],"type":"object"}`)
	b.ReportAllocs()
	for b.Loop() {
		if out := BoundRecursiveToolSchemaMaps(raw); bytes.Contains(out, []byte(`"$ref"`)) {
			b.Fatal("schema was not bounded")
		}
	}
}

func TestBoundRecursiveToolSchemaMapsOutputBudget(t *testing.T) {
	var properties strings.Builder
	for i := range 128 {
		fmt.Fprintf(&properties, `"p%d":{"$ref":"#/$defs/Big"},`, i)
	}
	raw := []byte(`{"$defs":{"Big":{"enum":["` + strings.Repeat("x", 64<<10) + `"]},"R":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/R"}}]}},"properties":{` + properties.String() + `"r":{"$ref":"#/$defs/R"}}}`)
	if out := BoundRecursiveToolSchemaMaps(raw); string(out) != string(raw) {
		t.Fatalf("schema whose expansion exceeds the output budget should pass through unchanged, got %d bytes", len(out))
	}
}

func TestToolSchemaReferenceGraphHasCycle(t *testing.T) {
	edges := map[string][]string{
		"root":   {"left", "right"},
		"left":   {"shared"},
		"right":  {"shared"},
		"shared": {"external"},
	}
	if ToolSchemaReferenceGraphHasCycle(edges) {
		t.Fatal("shared and unknown references do not form a cycle")
	}
	edges["shared"] = []string{"root"}
	if !ToolSchemaReferenceGraphHasCycle(edges) {
		t.Fatal("expected a cycle through the root")
	}
}

func TestCollectToolSchemaReferences(t *testing.T) {
	root := gjson.Parse(`{"examples":[{"$ref":"#/example"}],"$ref":{"$ref":"#/nested"},"description":"$ref","items":{"$ref":"#/$defs/Item"}}`)
	got := CollectToolSchemaReferences(root)
	if strings.Join(got, ",") != "#/example,#/nested,#/$defs/Item" {
		t.Fatalf("unexpected references: %v", got)
	}
	if _, found := collectToolSchemaReferences(gjson.Parse(`{"$ref":null}`), nil); !found {
		t.Fatal("a malformed reference must still prevent a rewrite")
	}
	if _, found := collectToolSchemaReferences(gjson.Parse(`{"description":"$ref"}`), nil); found {
		t.Fatal("a literal value is not a reference")
	}
}
