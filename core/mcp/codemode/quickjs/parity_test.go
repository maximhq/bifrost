//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// Go values a tool returns reach the script as the JavaScript value of the same JSON.
func TestCodecGoValuesReachTheScript(t *testing.T) {
	values := []interface{}{nil, true, int64(7), 2.5, "s", []interface{}{int64(1), "x"}, map[string]interface{}{"a": int64(1)}}
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	var out string
	err := execute(context.Background(), options{limits: limits,
		source: `return [goVal(0) === null, goVal(1) === true, goVal(2) === 7, goVal(3) === 2.5, goVal(4) === "s",
			Array.isArray(goVal(5)) && goVal(5)[1] === "x", Object.getPrototypeOf(goVal(6)) === Object.prototype && goVal(6).a === 1].join()`,
		install: func(e *execution) error {
			return e.rt.Set("goVal", func(i int) (qjs.Value, error) { return e.goToValue(values[i]) })
		},
		finish: func(_ *execution, v qjs.Value) error { out = v.String(); return nil },
	})
	if err != nil || out != "true,true,true,true,true,true,true" {
		t.Fatalf("Go values in the script: %q %v", out, err)
	}
}

// A schema whose allOf is too complex to merge still documents the root's own parameters.
func TestStubsKeepTheRootsOwnParametersBesideAComplexAllOf(t *testing.T) {
	members := make([]schemas.OrderedMap, 7)
	for i := range members {
		members[i] = *schemas.OrderedMapFromMap(map[string]interface{}{"anyOf": []interface{}{
			map[string]interface{}{"type": "object", "properties": map[string]interface{}{"left": map[string]interface{}{"type": "string"}}},
			map[string]interface{}{"type": "object", "properties": map[string]interface{}{"right": map[string]interface{}{"type": "string"}}},
		}})
	}
	params := &schemas.ToolFunctionParameters{
		Type:       "object",
		Properties: schemas.OrderedMapFromMap(map[string]interface{}{"id": map[string]interface{}{"type": "string"}}),
		Required:   []string{"id"},
		AllOf:      members,
	}
	if got := tsType(parametersSchema(params), 0); !strings.Contains(got, "id: string") {
		t.Fatalf("the root's own parameters are lost: %s", got)
	}
}

// searchTool is a tool with plain parameters, as live discovery builds it.
func searchTool() schemas.ChatTool {
	return schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
		Name:        "codey-search",
		Description: schemas.Ptr("Searches the index"),
		Parameters: &schemas.ToolFunctionParameters{
			Type: "object",
			Properties: schemas.OrderedMapFromMap(map[string]interface{}{
				"query": map[string]interface{}{"type": "string", "description": "Text to search for"},
				"limit": map[string]interface{}{"type": "integer"},
				"tags":  map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
			}),
			Required: []string{"query"},
		},
	}}
}

// fetchReportParams are arguments that are a root-level oneOf, as discovery keeps them.
func fetchReportParams() *schemas.ToolFunctionParameters {
	branch := func(tag, field string) schemas.OrderedMap {
		return *schemas.OrderedMapFromMap(map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"kind": map[string]interface{}{"type": "string", "const": tag},
				field:  map[string]interface{}{"type": "string"},
			},
			"required": []interface{}{"kind"},
		})
	}
	return &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMap(), OneOf: []schemas.OrderedMap{branch("sales", "region"), branch("inventory", "warehouse")}}
}

// BenchmarkTSParameters times a stub's parameter type end to end, for the same three schemas the
// Starlark stub benchmark renders.
func BenchmarkTSParameters(b *testing.B) {
	var refs schemas.ToolFunctionParameters
	if err := sonic.Unmarshal([]byte(`{"type":"object",
		"$defs":{"Sales":{"type":"object","properties":{"kind":{"const":"sales"},"region":{"type":"string"}},"required":["kind"]},
			"Inventory":{"type":"object","properties":{"kind":{"const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}},
		"oneOf":[{"$ref":"#/$defs/Sales"},{"$ref":"#/$defs/Inventory"}]}`), &refs); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		params *schemas.ToolFunctionParameters
	}{
		{"plain", searchTool().Function.Parameters},
		{"oneOf", fetchReportParams()},
		{"oneOf via $defs", &refs},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = tsType(parametersSchema(tc.params), 0)
			}
		})
	}
}

// BenchmarkTSSignatures times a server's declarations for a tool fresh from discovery and one
// restored from storage, as the Starlark parameter benchmark does.
func BenchmarkTSSignatures(b *testing.B) {
	data, err := json.Marshal(map[string]schemas.ChatTool{"codey-search": searchTool()})
	if err != nil {
		b.Fatal(err)
	}
	var restored map[string]schemas.ChatTool
	if err := sonic.Unmarshal(data, &restored); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		tool schemas.ChatTool
	}{
		{"fresh", searchTool()},
		{"restored", restored["codey-search"]},
	} {
		b.Run(tc.name, func(b *testing.B) {
			stub := codemode.Stub{Server: "codey", Tools: []schemas.ChatTool{tc.tool}, Names: map[string]string{"codey-search": "search"}}
			b.ReportAllocs()
			for b.Loop() {
				_ = signatures(stub)
			}
		})
	}
}

// The executeToolCode description is the one text every model reads before its first script: it
// says how a failed call is handled, and every global it lists exists in the sandbox.
func TestExecuteToolCodeDescriptionMatchesTheSandbox(t *testing.T) {
	description := profile.Texts(schemas.CodeModeBindingLevelServer).ExecuteToolCode
	for _, want := range []string{"throws an Error", "try/catch", "e.message"} {
		if !strings.Contains(description, want) {
			t.Errorf("description does not mention %s:\n%s", want, description)
		}
	}
	_, rest, ok := strings.Cut(description, "AVAILABLE: the standard built-ins (")
	if !ok {
		t.Fatalf("description lists no built-ins:\n%s", description)
	}
	listed, after, _ := strings.Cut(rest, ")")
	names := strings.Split(strings.TrimSuffix(listed, " and the like"), ", ")
	for _, extra := range []string{"console.log", "print"} {
		if !strings.Contains(after, extra) {
			t.Errorf("description does not list %s", extra)
		}
		names = append(names, extra)
	}
	result := engine{}.Run(context.Background(), codemode.Run{Source: "return [" + strings.Join(names, ", ") + "].every((x) => typeof x === \"function\" || typeof x === \"object\")", Limits: schemas.MCPCodeModeLimits{}.WithDefaults()})
	if result.Errors != nil || result.Result != true {
		t.Fatalf("a listed global does not exist in the sandbox: %+v %v", result.Errors, result.Result)
	}
}
