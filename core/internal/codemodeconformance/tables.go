package codemodeconformance

import (
	"strconv"

	"github.com/maximhq/bifrost/core/schemas"
)

// The benchmark workloads and the schema renderings both engines share; the behaviors are in
// cases.go.

// manyTools binds one server with 800 tools.
var manyTools = func() map[string][]string {
	tools := make([]string, 800)
	for i := range tools {
		tools[i] = "server-tool_" + strconv.Itoa(i)
	}
	return map[string][]string{"server": tools}
}()

// Benchmarks is every workload both engines are measured on.
var Benchmarks = []BenchCase{
	{Name: "scalar", Source: src("result = 6 * 7", "return 6 * 7"), Bindings: one},
	{Name: "transform", Source: src("result = [x * 2 for x in range(100)]", "return Array.from({length: 100}, (_, x) => x * 2)"), Bindings: one},
	{Name: "tool", Source: src("result = server.echo(value=7)", "return server.echo({value: 7})"), Bindings: one},
	{Name: "one call on 800 bound tools", Source: src("result = server.tool_7(value=7)", "return server.tool_7({value: 7})"), Bindings: manyTools},
}

// SchemaCases are the property types each language's stubs render.
var SchemaCases = []SchemaCase{
	// Unions.
	{Name: "consts", Schema: `{"anyOf": [{"type": "string", "const": "sales"}, {"type": "string", "const": "inventory"}]}`, Want: want(`Literal["sales", "inventory"]`, `"sales" | "inventory"`)},
	{Name: "consts and enums", Schema: `{"oneOf": [{"const": "a"}, {"enum": ["b", "c"]}]}`, Want: want(`Literal["a", "b", "c"]`, `"a" | "b" | "c"`)},
	{Name: "types", Schema: `{"anyOf": [{"type": "string"}, {"type": "integer"}]}`, Want: want("str | int", "string | number")},
	{Name: "nullable", Schema: `{"oneOf": [{"type": "string"}, {"type": "null"}]}`, Want: want("str | None", "string | null")},
	{Name: "duplicates", Schema: `{"anyOf": [{"type": "string", "format": "date"}, {"type": "string"}]}`, Want: want("str", "string")},
	// Literals.
	{Name: "string enum", Schema: `{"type": "string", "enum": ["a", "b"]}`, Want: want(`Literal["a", "b"]`, `"a" | "b"`)},
	{Name: "integer enum", Schema: `{"type": "integer", "enum": [1, 2, 3]}`, Want: want("Literal[1, 2, 3]", "1 | 2 | 3")},
	{Name: "number enum", Schema: `{"type": "number", "enum": [0.5, 2]}`, Want: want("Literal[0.5, 2]", "0.5 | 2")},
	{Name: "mixed enum with null", Schema: `{"enum": ["a", 1, null]}`, Want: want(`Literal["a", 1, None]`, `"a" | 1 | null`)},
	{Name: "boolean const", Schema: `{"const": true}`, Want: want("Literal[True]", "true")},
	{Name: "integer const", Schema: `{"const": 7}`, Want: want("Literal[7]", "7")},
	{Name: "const narrows its enum", Schema: `{"enum": ["auto", "fixed"], "const": "fixed"}`, Want: want(`Literal["fixed"]`, `"fixed"`)},
	{Name: "numeric consts in a union", Schema: `{"anyOf": [{"const": 1}, {"const": 2}]}`, Want: want("Literal[1, 2]", "1 | 2")},
	{Name: "object const keeps the type", Schema: `{"type": "object", "const": {"a": 1}}`, Want: want("dict", "{}")},
	{Name: "list in an enum keeps the type", Schema: `{"type": "array", "items": {"type": "integer"}, "enum": [[1, 2]]}`, Want: want("list[int]", "number[]")},
	{Name: "type list", Schema: `{"type": ["string", "null"]}`, Want: want("str | None", "string | null")},
	// Property-level allOf: Starlark renders the narrowest member, TypeScript the intersection of
	// every part, the property's own type included.
	{Name: "allOf const and type", Schema: `{"allOf": [{"type": "string", "const": "sales"}, {"type": "string"}]}`, Want: want(`Literal["sales"]`, `"sales" & string`)},
	{Name: "allOf enums", Schema: `{"allOf": [{"enum": ["a", "b", "c"]}, {"enum": ["b", "c", "d"]}]}`, Want: want(`Literal["b", "c"]`, `("a" | "b" | "c") & ("b" | "c" | "d")`)},
	{Name: "allOf same type", Schema: `{"allOf": [{"type": "string", "format": "date"}, {"type": "string", "minLength": 1}]}`, Want: want("str", "string & string")},
	{Name: "allOf own type with untyped members", Schema: `{"type": "string", "allOf": [{"minLength": 1}]}`, Want: want("str", "string & unknown")},
	{Name: "allOf number narrowed to integer", Schema: `{"allOf": [{"type": "number"}, {"type": "integer"}]}`, Want: want("int", "number & number")},
	{Name: "allOf conflicting types", Schema: `{"allOf": [{"type": "string"}, {"type": "integer"}]}`, Want: want("Any", "string & number")},
	{Name: "allOf disjoint enums", Schema: `{"allOf": [{"enum": ["a"]}, {"enum": ["b"]}]}`, Want: want("Any", `"a" & "b"`)},
	// Boolean members follow their operator.
	{Name: "anyOf with true", Schema: `{"anyOf": [true, {"type": "string"}]}`, Want: want("Any", "unknown")},
	{Name: "oneOf with true", Schema: `{"oneOf": [true, {"type": "string"}]}`, Want: want("Any", "unknown")},
	{Name: "anyOf with false", Schema: `{"anyOf": [false, {"type": "string"}]}`, Want: want("str", "never | string")},
	{Name: "anyOf with never", Schema: `{"anyOf": [{"not": {}}, {"type": "string"}]}`, Want: want("str", "never | string")},
	{Name: "allOf with true", Schema: `{"allOf": [true, {"type": "string"}]}`, Want: want("str", "unknown & string")},
	{Name: "allOf with false", Schema: `{"allOf": [false, {"type": "string"}]}`, Want: want("Any", "never & string")},
	{Name: "allOf with never", Schema: `{"allOf": [{"not": {}}, {"type": "string"}]}`, Want: want("Any", "never & string")},
}

// want builds a per-language rendering map.
func want(starlark, javascript string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{Starlark: starlark, JavaScript: javascript}
}
