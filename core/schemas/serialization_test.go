package schemas

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// These tests use schemas.Marshal/Unmarshal (sonic) to verify round-trip
// behavior matches what the production pipeline actually does.

// --- ChatToolChoiceStruct ---

func TestSonic_ChatToolChoiceStruct_FunctionVariant(t *testing.T) {
	input := `{"type":"function","function":{"name":"AnswerResponseModel"}}`

	var s ChatToolChoiceStruct
	err := Unmarshal([]byte(input), &s)
	require.NoError(t, err)

	assert.Equal(t, ChatToolChoiceTypeFunction, s.Type)
	assert.NotNil(t, s.Function)
	assert.Equal(t, "AnswerResponseModel", s.Function.Name)
	assert.Nil(t, s.Custom, "Custom should be nil for function variant")
	assert.Nil(t, s.AllowedTools, "AllowedTools should be nil for function variant")

	output, err := Marshal(s)
	require.NoError(t, err)

	// Verify no extra fields
	assert.NotContains(t, string(output), `"custom"`)
	assert.NotContains(t, string(output), `"allowed_tools"`)

	// Verify type comes first
	typeIdx := strings.Index(string(output), `"type"`)
	funcIdx := strings.Index(string(output), `"function"`)
	assert.Greater(t, funcIdx, typeIdx, "type should come before function in output")
}

func TestSonic_ChatToolChoiceStruct_CustomVariant(t *testing.T) {
	input := `{"type":"custom","custom":{"name":"my_tool"}}`

	var s ChatToolChoiceStruct
	err := Unmarshal([]byte(input), &s)
	require.NoError(t, err)

	assert.Equal(t, ChatToolChoiceTypeCustom, s.Type)
	assert.NotNil(t, s.Custom)
	assert.Equal(t, "my_tool", s.Custom.Name)
	assert.Nil(t, s.Function, "Function should be nil for custom variant")
	assert.Nil(t, s.AllowedTools, "AllowedTools should be nil for custom variant")

	output, err := Marshal(s)
	require.NoError(t, err)

	assert.NotContains(t, string(output), `"function"`)
	assert.NotContains(t, string(output), `"allowed_tools"`)
}

func TestSonic_ChatToolChoiceStruct_AllowedToolsVariant(t *testing.T) {
	input := `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"search"}}]}}`

	var s ChatToolChoiceStruct
	err := Unmarshal([]byte(input), &s)
	require.NoError(t, err)

	assert.Equal(t, ChatToolChoiceTypeAllowedTools, s.Type)
	assert.NotNil(t, s.AllowedTools)
	assert.Equal(t, "auto", s.AllowedTools.Mode)
	assert.Nil(t, s.Function, "Function should be nil for allowed_tools variant")
	assert.Nil(t, s.Custom, "Custom should be nil for allowed_tools variant")

	output, err := Marshal(s)
	require.NoError(t, err)

	// Verify the top-level struct doesn't have "function" or "custom" as direct keys
	// (note: "function" does appear INSIDE the allowed_tools.tools array, which is expected)
	assert.NotContains(t, string(output), `"custom"`)
	// Check that "function" only appears inside the tools array, not as a top-level key
	outputStr := string(output)
	topLevelFuncIdx := strings.Index(outputStr, `{"type":"allowed_tools"`)
	require.NotEqual(t, -1, topLevelFuncIdx)
	// The output should start with {"type":"allowed_tools","allowed_tools":...}
	assert.True(t, strings.HasPrefix(outputStr, `{"type":"allowed_tools","allowed_tools":`),
		"output should only have type and allowed_tools keys, got: %s", outputStr)
}

func TestSonic_ChatToolChoice_UnionRoundTrip(t *testing.T) {
	// Test the ChatToolChoice union type (string or struct)
	tests := []struct {
		name  string
		input string
	}{
		{"string_auto", `"auto"`},
		{"string_none", `"none"`},
		{"string_required", `"required"`},
		{"struct_function", `{"type":"function","function":{"name":"my_func"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tc ChatToolChoice
			err := Unmarshal([]byte(tt.input), &tc)
			require.NoError(t, err)

			output, err := Marshal(tc)
			require.NoError(t, err)

			if strings.HasPrefix(tt.input, `"`) {
				// String variant
				assert.Equal(t, tt.input, string(output))
			} else {
				// Struct variant - verify no extra fields
				assert.NotContains(t, string(output), `"custom"`)
				assert.NotContains(t, string(output), `"allowed_tools"`)
			}
		})
	}
}

// --- OrderedMap through sonic ---

func TestSonic_OrderedMap_PreservesKeyOrder(t *testing.T) {
	input := `{"answer":"string","chain_of_thought":"string","citations":"array","is_unanswered":"boolean"}`

	var om OrderedMap
	err := Unmarshal([]byte(input), &om)
	require.NoError(t, err)

	assert.Equal(t, []string{"answer", "chain_of_thought", "citations", "is_unanswered"}, om.Keys())

	output, err := Marshal(om)
	require.NoError(t, err)
	assert.Equal(t, input, string(output))
}

func TestSonic_OrderedMap_NestedPreservesOrder(t *testing.T) {
	input := `{"z_outer":{"b_inner":1,"a_inner":2},"a_outer":"simple"}`

	var om OrderedMap
	err := Unmarshal([]byte(input), &om)
	require.NoError(t, err)

	assert.Equal(t, []string{"z_outer", "a_outer"}, om.Keys())

	nested, ok := om.Get("z_outer")
	require.True(t, ok)
	nestedOM, ok := nested.(*OrderedMap)
	require.True(t, ok)
	assert.Equal(t, []string{"b_inner", "a_inner"}, nestedOM.Keys())

	output, err := Marshal(om)
	require.NoError(t, err)
	assert.Equal(t, input, string(output))
}

func TestSonic_EmbeddingStruct_PreservesFloat64Precision(t *testing.T) {
	const want = 0.12345678901234568

	var embedding EmbeddingStruct
	err := embedding.UnmarshalJSON([]byte(`[0.12345678901234568]`))
	require.NoError(t, err)

	require.Len(t, embedding.EmbeddingArray, 1)

	got := embedding.EmbeddingArray[0]
	assert.Equal(t, want, got)

	float32Rounded := float64(float32(want))
	assert.NotEqual(t, float32Rounded, got)

	marshaled, err := embedding.MarshalJSON()
	require.NoError(t, err)

	var roundTrip []float64
	err = Unmarshal(marshaled, &roundTrip)
	require.NoError(t, err)
	require.Len(t, roundTrip, 1)
	assert.Equal(t, math.Float64bits(got), math.Float64bits(roundTrip[0]))
}

// --- ToolFunctionParameters through sonic ---

func TestSonic_ToolFunctionParameters_PreservesPropertyOrder(t *testing.T) {
	input := `{"type":"object","properties":{"answer":{"type":"string"},"chain_of_thought":{"type":"string"},"citations":{"type":"array"},"is_unanswered":{"type":"boolean"}},"required":["answer"]}`

	var params ToolFunctionParameters
	err := Unmarshal([]byte(input), &params)
	require.NoError(t, err)

	require.NotNil(t, params.Properties)
	assert.Equal(t, []string{"answer", "chain_of_thought", "citations", "is_unanswered"}, params.Properties.Keys())

	output, err := Marshal(params)
	require.NoError(t, err)

	// Re-parse to check properties order
	var roundTripped ToolFunctionParameters
	err = Unmarshal(output, &roundTripped)
	require.NoError(t, err)
	assert.Equal(t, params.Properties.Keys(), roundTripped.Properties.Keys())
}

func TestSonic_ToolFunctionParameters_PreservesDefsPosition(t *testing.T) {
	// $defs at the TOP of the parameters object
	input := `{"$defs":{"Citation":{"type":"object","properties":{"url":{"type":"string"}}}},"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`

	var params ToolFunctionParameters
	err := Unmarshal([]byte(input), &params)
	require.NoError(t, err)

	require.NotNil(t, params.Defs)

	output, err := Marshal(params)
	require.NoError(t, err)

	// Verify $defs comes first in output (as in input)
	keys := ExtractTopLevelKeyOrder(output)
	require.NotEmpty(t, keys)
	assert.Equal(t, "$defs", keys[0], "$defs should be first key in output, got keys: %v", keys)
}

func TestSonic_ToolFunctionParameters_FullSchemaRoundTrip(t *testing.T) {
	// A realistic tool schema with $defs at top, specific property order
	input := `{"$defs":{"Citation":{"type":"object","properties":{"url":{"type":"string"},"text":{"type":"string"}},"required":["url","text"]}},"properties":{"answer":{"type":"string","description":"The answer"},"chain_of_thought":{"type":"string","description":"Reasoning"},"citations":{"type":"array","items":{"$ref":"#/$defs/Citation"}},"is_unanswered":{"type":"boolean"}},"required":["answer","is_unanswered"],"type":"object"}`

	var params ToolFunctionParameters
	err := Unmarshal([]byte(input), &params)
	require.NoError(t, err)

	output, err := Marshal(params)
	require.NoError(t, err)

	// Verify top-level key order matches input
	inputKeys := ExtractTopLevelKeyOrder([]byte(input))
	outputKeys := ExtractTopLevelKeyOrder(output)
	assert.Equal(t, inputKeys, outputKeys, "top-level key order should be preserved")

	// Verify properties key order
	assert.Equal(t, []string{"answer", "chain_of_thought", "citations", "is_unanswered"}, params.Properties.Keys())
}

// --- ChatTool end-to-end through sonic ---

func TestSonic_ChatTool_ToolFunctionParametersPreservesOrder(t *testing.T) {
	// Test that ToolFunctionParameters within a ChatTool preserves order
	input := `{"type":"function","function":{"name":"AnswerResponseModel","parameters":{"$defs":{"Citation":{"type":"object"}},"type":"object","properties":{"answer":{"type":"string"},"chain_of_thought":{"type":"string"},"citations":{"type":"array"},"is_unanswered":{"type":"boolean"}},"required":["answer"]}}}`

	var tool ChatTool
	err := Unmarshal([]byte(input), &tool)
	require.NoError(t, err)

	require.NotNil(t, tool.Function)
	require.NotNil(t, tool.Function.Parameters)
	assert.Equal(t, []string{"answer", "chain_of_thought", "citations", "is_unanswered"}, tool.Function.Parameters.Properties.Keys())

	output, err := Marshal(tool)
	require.NoError(t, err)

	// Re-parse and verify
	var roundTripped ChatTool
	err = Unmarshal(output, &roundTripped)
	require.NoError(t, err)
	assert.Equal(t, tool.Function.Parameters.Properties.Keys(), roundTripped.Function.Parameters.Properties.Keys())

	// Verify $defs position in parameters
	paramKeys := ExtractTopLevelKeyOrder(output)
	// Find the parameters JSON within the output to check its key order
	var toolMap map[string]interface{}
	err = Unmarshal(output, &toolMap)
	require.NoError(t, err)
	_ = paramKeys // top-level tool keys don't need ordering check

	// Re-marshal just the parameters to check its key order
	paramOutput, err := Marshal(tool.Function.Parameters)
	require.NoError(t, err)
	paramOutputKeys := ExtractTopLevelKeyOrder(paramOutput)
	assert.Equal(t, "$defs", paramOutputKeys[0], "parameters should have $defs first")
}

// --- Normalized() property ordering tests ---

func TestNormalized_PreservesPropertyOrder_CoTBeforeAnswer(t *testing.T) {
	// The exact customer schema: chain_of_thought before answer
	params := &ToolFunctionParameters{
		Type: "object",
		Properties: NewOrderedMapFromPairs(
			KV("chain_of_thought", NewOrderedMapFromPairs(
				KV("description", "Step by step reasoning"),
				KV("type", "string"),
				KV("title", "Chain of Thought"),
			)),
			KV("answer", NewOrderedMapFromPairs(
				KV("description", "The detailed answer"),
				KV("type", "string"),
				KV("title", "Answer"),
			)),
			KV("citations", NewOrderedMapFromPairs(
				KV("description", "Supporting citations"),
				KV("type", "array"),
			)),
			KV("is_unanswered", NewOrderedMapFromPairs(
				KV("type", "boolean"),
				KV("title", "Is Unanswered"),
			)),
		),
		Required: []string{"chain_of_thought", "answer", "citations", "is_unanswered"},
	}

	normalized := params.Normalized()

	// CoT: property order preserved
	assert.Equal(t, []string{"chain_of_thought", "answer", "citations", "is_unanswered"}, normalized.Properties.Keys())

	// Caching: structural keys within each property are sorted by JSON Schema priority
	cot, _ := normalized.Properties.Get("chain_of_thought")
	cotOM := cot.(*OrderedMap)
	assert.Equal(t, []string{"type", "description", "title"}, cotOM.Keys(),
		"structural keys within property should be sorted: type > description > others alpha")

	// Immutability: original unchanged
	assert.Equal(t, []string{"chain_of_thought", "answer", "citations", "is_unanswered"}, params.Properties.Keys())
}

func TestNormalized_CachingDeterminism_DifferentStructuralOrder(t *testing.T) {
	// Two schemas with same properties but different structural key orders
	// Should produce identical JSON after normalization
	propsA := NewOrderedMapFromPairs(
		KV("reasoning", NewOrderedMapFromPairs(
			KV("type", "string"),
			KV("description", "Step by step"),
		)),
		KV("answer", NewOrderedMapFromPairs(
			KV("type", "string"),
			KV("description", "Final answer"),
		)),
	)
	propsB := NewOrderedMapFromPairs(
		KV("reasoning", NewOrderedMapFromPairs(
			KV("description", "Step by step"),
			KV("type", "string"),
		)),
		KV("answer", NewOrderedMapFromPairs(
			KV("description", "Final answer"),
			KV("type", "string"),
		)),
	)

	schemaA := &ToolFunctionParameters{Type: "object", Properties: propsA, Required: []string{"reasoning"}}
	schemaB := &ToolFunctionParameters{Type: "object", Properties: propsB, Required: []string{"reasoning"}}

	jsonA, err := Marshal(schemaA.Normalized())
	require.NoError(t, err)
	jsonB, err := Marshal(schemaB.Normalized())
	require.NoError(t, err)

	// Caching: identical JSON regardless of input structural key order
	assert.Equal(t, string(jsonA), string(jsonB), "same schema with different structural key order should produce identical JSON")

	// CoT: property order preserved in both
	normA := schemaA.Normalized()
	normB := schemaB.Normalized()
	assert.Equal(t, []string{"reasoning", "answer"}, normA.Properties.Keys())
	assert.Equal(t, []string{"reasoning", "answer"}, normB.Properties.Keys())
}

// A materialized raw schema keeps root members that have no typed field. Normalized
// sorts them like the typed fields, nested schemas included, so two schemas that
// differ only in member order give the same bytes. The caller's value keeps its order.
func TestNormalized_CachingDeterminism_UnmodeledRootMembers(t *testing.T) {
	materialize := func(t *testing.T, schema string) *ToolFunctionParameters {
		t.Helper()
		raw, err := NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)
		typed, err := raw.Materialize()
		require.NoError(t, err)
		return typed
	}
	const properties = `"properties":{"reasoning":{"type":"string"},"answer":{"type":"string"}}`
	schemaA := materialize(t, `{"type":"object",`+properties+`,"minProperties":1,"maxProperties":3,`+
		`"not":{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"string"}}},`+
		`"patternProperties":{"^x-":{"type":"string","description":"extension"}},"x-vendor":{"b":2,"a":[{"d":1,"c":2}]}}`)
	schemaB := materialize(t, `{"x-vendor":{"a":[{"c":2,"d":1}],"b":2},"patternProperties":{"^x-":{"description":"extension","type":"string"}},`+
		`"not":{"properties":{"zeta":{"type":"string"},"alpha":{"type":"string"}},"type":"object"},`+
		`"maxProperties":3,"minProperties":1,`+properties+`,"type":"object"}`)
	originalB, err := Marshal(schemaB)
	require.NoError(t, err)

	jsonA, err := Marshal(schemaA.Normalized())
	require.NoError(t, err)
	jsonB, err := Marshal(schemaB.Normalized())
	require.NoError(t, err)

	assert.Equal(t, string(jsonA), string(jsonB), "member order must not change the normalized bytes")
	assert.Equal(t, `{"type":"object",`+properties+`,"maxProperties":3,"minProperties":1,`+
		`"not":{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"string"}}},`+
		`"patternProperties":{"^x-":{"type":"string","description":"extension"}},"x-vendor":{"a":[{"c":2,"d":1}],"b":2}}`, string(jsonA))
	afterB, err := Marshal(schemaB)
	require.NoError(t, err)
	assert.Equal(t, string(originalB), string(afterB), "Normalized must not reorder the caller's members")
}

// sortedObjectMembers sorts without decoding, so it must give the order that
// SortedCopyPreservingProperties gives the typed fields.
func TestSortedObjectMembers_MatchesSortedCopyPreservingProperties(t *testing.T) {
	const members = `"z":1,"properties":{"b":{"type":"string","description":"x"},"a":{"enum":[{"y":1,"x":2}]}},"type":"object",` +
		`"items":[{"required":["a"],"description":"d"}],"$defs":{"B":{"properties":{"q":{},"p":{}},"type":"object"},"A":{}},"required":["b"]`
	var decoded OrderedMap
	require.NoError(t, decoded.UnmarshalJSON([]byte("{"+members+"}")))
	want, err := decoded.SortedCopyPreservingProperties().MarshalJSON()
	require.NoError(t, err)
	assert.Equal(t, string(want), "{"+string(sortedObjectMembers([]byte(members)))+"}")
}

func TestNormalized_WithDefs_PropertiesPreserved(t *testing.T) {
	params := &ToolFunctionParameters{
		Type: "object",
		Defs: NewOrderedMapFromPairs(
			KV("Citation", NewOrderedMapFromPairs(
				KV("type", "object"),
				KV("properties", NewOrderedMapFromPairs(
					KV("url", NewOrderedMapFromPairs(KV("type", "string"))),
					KV("text", NewOrderedMapFromPairs(KV("type", "string"))),
				)),
			)),
		),
		Properties: NewOrderedMapFromPairs(
			KV("chain_of_thought", NewOrderedMapFromPairs(KV("type", "string"))),
			KV("answer", NewOrderedMapFromPairs(KV("type", "string"))),
			KV("citations", NewOrderedMapFromPairs(KV("type", "array"))),
			KV("is_unanswered", NewOrderedMapFromPairs(KV("type", "boolean"))),
		),
		Required: []string{"answer", "is_unanswered"},
	}

	normalized := params.Normalized()

	// CoT: properties order preserved
	assert.Equal(t, []string{"chain_of_thought", "answer", "citations", "is_unanswered"}, normalized.Properties.Keys())

	// CoT: properties within $defs preserved
	citation, _ := normalized.Defs.Get("Citation")
	citOM := citation.(*OrderedMap)
	citProps, _ := citOM.Get("properties")
	citPropsOM := citProps.(*OrderedMap)
	assert.Equal(t, []string{"url", "text"}, citPropsOM.Keys())
}

func TestNormalized_NestedObjectProperties_PreservedAtAllLevels(t *testing.T) {
	params := &ToolFunctionParameters{
		Type: "object",
		Properties: NewOrderedMapFromPairs(
			KV("output", NewOrderedMapFromPairs(
				KV("type", "object"),
				KV("properties", NewOrderedMapFromPairs(
					KV("verdict", NewOrderedMapFromPairs(KV("type", "string"))),
					KV("metadata", NewOrderedMapFromPairs(
						KV("type", "object"),
						KV("properties", NewOrderedMapFromPairs(
							KV("timestamp", NewOrderedMapFromPairs(KV("type", "string"))),
							KV("source", NewOrderedMapFromPairs(KV("type", "string"))),
							KV("confidence", NewOrderedMapFromPairs(KV("type", "number"))),
							KV("author", NewOrderedMapFromPairs(KV("type", "string"))),
						)),
					)),
					KV("score", NewOrderedMapFromPairs(KV("type", "number"))),
				)),
			)),
			KV("chain_of_thought", NewOrderedMapFromPairs(KV("type", "string"))),
			KV("answer", NewOrderedMapFromPairs(KV("type", "string"))),
		),
	}

	normalized := params.Normalized()

	// Level 1: top-level properties preserved
	assert.Equal(t, []string{"output", "chain_of_thought", "answer"}, normalized.Properties.Keys())

	// Level 2: output.properties preserved
	output, _ := normalized.Properties.Get("output")
	outputOM := output.(*OrderedMap)
	outputProps, _ := outputOM.Get("properties")
	outputPropsOM := outputProps.(*OrderedMap)
	assert.Equal(t, []string{"verdict", "metadata", "score"}, outputPropsOM.Keys())

	// Level 3: metadata.properties preserved
	meta, _ := outputPropsOM.Get("metadata")
	metaOM := meta.(*OrderedMap)
	metaProps, _ := metaOM.Get("properties")
	metaPropsOM := metaProps.(*OrderedMap)
	assert.Equal(t, []string{"timestamp", "source", "confidence", "author"}, metaPropsOM.Keys())
}

func TestNormalized_OriginalNotMutated(t *testing.T) {
	params := &ToolFunctionParameters{
		Type: "object",
		Properties: NewOrderedMapFromPairs(
			KV("zebra", NewOrderedMapFromPairs(
				KV("description", "last alpha"),
				KV("type", "string"),
			)),
			KV("alpha", NewOrderedMapFromPairs(
				KV("description", "first alpha"),
				KV("type", "number"),
			)),
		),
	}

	_ = params.Normalized()

	// Original property order unchanged
	assert.Equal(t, []string{"zebra", "alpha"}, params.Properties.Keys())

	// Original structural key order within properties unchanged
	zebra, _ := params.Properties.Get("zebra")
	zebraOM := zebra.(*OrderedMap)
	assert.Equal(t, []string{"description", "type"}, zebraOM.Keys())
}

// --- Caching regression tests ---

func TestNormalized_CachingRegression_PropertyOrderDoesNotAffectCache(t *testing.T) {
	// Three independently constructed schemas with the SAME properties and
	// SAME structural key order. All three must produce byte-identical JSON.
	// This proves normalization is deterministic (no Go map iteration randomness).
	makeSchema := func() *ToolFunctionParameters {
		return &ToolFunctionParameters{
			Type: "object",
			Properties: NewOrderedMapFromPairs(
				KV("chain_of_thought", NewOrderedMapFromPairs(
					KV("type", "string"),
					KV("description", "Reasoning steps"),
				)),
				KV("answer", NewOrderedMapFromPairs(
					KV("type", "string"),
					KV("description", "The answer"),
				)),
			),
			Required: []string{"chain_of_thought", "answer"},
		}
	}

	jsonA, err := Marshal(makeSchema().Normalized())
	require.NoError(t, err)
	jsonB, err := Marshal(makeSchema().Normalized())
	require.NoError(t, err)
	jsonC, err := Marshal(makeSchema().Normalized())
	require.NoError(t, err)

	assert.Equal(t, string(jsonA), string(jsonB), "first two normalizations must be identical")
	assert.Equal(t, string(jsonB), string(jsonC), "all three normalizations must be identical")
}

func TestNormalized_CachingRegression_FullToolMarshal(t *testing.T) {
	// Tests the complete serialization path: ChatTool → ToolFunctionParameters.MarshalJSON
	// This is what actually hits the wire and forms the cache key.
	tool := ChatTool{
		Type: "function",
		Function: &ChatToolFunction{
			Name:        "AnswerResponseModel",
			Description: Ptr("Correctly extracted response model"),
			Parameters: &ToolFunctionParameters{
				Type: "object",
				Properties: NewOrderedMapFromPairs(
					KV("chain_of_thought", NewOrderedMapFromPairs(
						KV("description", "Step by step chain of thought"),
						KV("title", "Chain of Thought"),
						KV("type", "string"),
					)),
					KV("answer", NewOrderedMapFromPairs(
						KV("description", "The detailed answer"),
						KV("title", "Answer"),
						KV("type", "string"),
					)),
					KV("is_unanswered", NewOrderedMapFromPairs(
						KV("title", "Is Unanswered"),
						KV("type", "boolean"),
					)),
					KV("citations", NewOrderedMapFromPairs(
						KV("description", "List of citations"),
						KV("type", "array"),
					)),
				),
				Required: []string{"answer", "chain_of_thought", "citations", "is_unanswered"},
			},
		},
	}

	// Normalize and marshal twice
	normalizedParams := tool.Function.Parameters.Normalized()
	toolCopy1 := tool
	funcCopy1 := *tool.Function
	funcCopy1.Parameters = normalizedParams
	toolCopy1.Function = &funcCopy1

	normalizedParams2 := tool.Function.Parameters.Normalized()
	toolCopy2 := tool
	funcCopy2 := *tool.Function
	funcCopy2.Parameters = normalizedParams2
	toolCopy2.Function = &funcCopy2

	json1, err := Marshal(toolCopy1)
	require.NoError(t, err)
	json2, err := Marshal(toolCopy2)
	require.NoError(t, err)

	// Caching: full tool JSON is byte-identical
	assert.Equal(t, string(json1), string(json2),
		"full ChatTool marshal must be deterministic for prompt caching")

	// CoT: verify property order in the serialized JSON
	// Parse back and check properties key order
	var roundTripped ChatTool
	err = Unmarshal(json1, &roundTripped)
	require.NoError(t, err)
	keys := roundTripped.Function.Parameters.Properties.Keys()
	assert.Equal(t, []string{"chain_of_thought", "answer", "is_unanswered", "citations"}, keys,
		"property order must be preserved through full marshal round-trip")
}

// --- ResponsesTool deterministic serialization tests ---

// TestResponsesTool_MarshalJSON_Deterministic verifies that marshaling the same
// ResponsesTool struct produces byte-identical JSON every time. This is critical for
// OpenAI's prefix-based prompt caching — non-deterministic tool serialization
// would invalidate the cache on every other call.
func TestResponsesTool_MarshalJSON_Deterministic(t *testing.T) {
	tools := []ResponsesTool{
		{
			Type:        ResponsesToolTypeFunction,
			Name:        Ptr("weather"),
			Description: Ptr("Get current weather"),
			CacheControl: &CacheControl{
				Type: CacheControlTypeEphemeral,
			},
			ResponsesToolFunction: &ResponsesToolFunction{
				Parameters: &ToolFunctionParameters{
					Type: "object",
					Properties: NewOrderedMapFromPairs(
						KV("location", NewOrderedMapFromPairs(
							KV("type", "string"),
							KV("description", "City name"),
						)),
						KV("unit", NewOrderedMapFromPairs(
							KV("type", "string"),
							KV("enum", []string{"celsius", "fahrenheit"}),
						)),
					),
					Required: []string{"location"},
				},
				Strict: Ptr(true),
			},
		},
		{
			Type:                    ResponsesToolTypeFileSearch,
			ResponsesToolFileSearch: &ResponsesToolFileSearch{VectorStoreIDs: []string{"vs_1", "vs_2"}},
		},
		{
			Type:        ResponsesToolTypeWebSearch,
			Description: Ptr("Search the web"),
			ResponsesToolWebSearch: &ResponsesToolWebSearch{
				SearchContextSize: Ptr("medium"),
			},
		},
		{
			Type: ResponsesToolTypeComputerUsePreview,
			ResponsesToolComputerUsePreview: &ResponsesToolComputerUsePreview{
				DisplayWidth:  1024,
				DisplayHeight: 768,
				Environment:   "browser",
			},
		},
	}

	for _, tool := range tools {
		t.Run(string(tool.Type), func(t *testing.T) {
			first, err := Marshal(tool)
			require.NoError(t, err, "first marshal should succeed")

			for i := 0; i < 100; i++ {
				got, err := Marshal(tool)
				require.NoError(t, err)
				require.Equal(t, string(first), string(got),
					"iteration %d: marshal produced different bytes.\nfirst: %s\ngot:   %s", i, string(first), string(got))
			}
		})
	}
}

// TestResponsesTool_MarshalJSON_ContentPreservation verifies that the sjson-based
// MarshalJSON produces JSON with all expected fields and values.
func TestResponsesTool_MarshalJSON_ContentPreservation(t *testing.T) {
	tests := []struct {
		name         string
		tool         ResponsesTool
		wantContains []string // substrings that must appear in JSON
	}{
		{
			name: "function_with_all_common_fields",
			tool: ResponsesTool{
				Type:        ResponsesToolTypeFunction,
				Name:        Ptr("search_db"),
				Description: Ptr("Search database"),
				CacheControl: &CacheControl{
					Type: CacheControlTypeEphemeral,
				},
				ResponsesToolFunction: &ResponsesToolFunction{
					Strict: Ptr(false),
				},
			},
			wantContains: []string{
				`"type":"function"`,
				`"name":"search_db"`,
				`"description":"Search database"`,
				`"cache_control":{"type":"ephemeral"}`,
				`"strict":false`,
			},
		},
		{
			name: "function_with_parameters",
			tool: ResponsesTool{
				Type: ResponsesToolTypeFunction,
				Name: Ptr("get_weather"),
				ResponsesToolFunction: &ResponsesToolFunction{
					Parameters: &ToolFunctionParameters{
						Type: "object",
						Properties: NewOrderedMapFromPairs(
							KV("location", NewOrderedMapFromPairs(
								KV("type", "string"),
							)),
						),
					},
					Strict: Ptr(true),
				},
			},
			wantContains: []string{
				`"type":"function"`,
				`"name":"get_weather"`,
				`"parameters":{`,
				`"location":{`,
				`"strict":true`,
			},
		},
		{
			name: "file_search_tool",
			tool: ResponsesTool{
				Type: ResponsesToolTypeFileSearch,
				ResponsesToolFileSearch: &ResponsesToolFileSearch{
					VectorStoreIDs: []string{"vs_123"},
					MaxNumResults:  Ptr(10),
				},
			},
			wantContains: []string{
				`"type":"file_search"`,
				`"vector_store_ids":["vs_123"]`,
				`"max_num_results":10`,
			},
		},
		{
			name: "web_search_tool",
			tool: ResponsesTool{
				Type:        ResponsesToolTypeWebSearch,
				Description: Ptr("Web search tool"),
				ResponsesToolWebSearch: &ResponsesToolWebSearch{
					SearchContextSize: Ptr("high"),
				},
			},
			wantContains: []string{
				`"type":"web_search"`,
				`"description":"Web search tool"`,
				`"search_context_size":"high"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := Marshal(tt.tool)
			require.NoError(t, err)
			jsonStr := string(data)
			for _, want := range tt.wantContains {
				assert.Contains(t, jsonStr, want, "JSON should contain %q, got: %s", want, jsonStr)
			}
		})
	}
}

// TestResponsesTool_MarshalJSON_RoundTrip verifies that unmarshal→marshal→unmarshal
// produces structurally identical results.
func TestResponsesTool_MarshalJSON_RoundTrip(t *testing.T) {
	inputs := []string{
		`{"type":"function","name":"get_weather","description":"Get weather","strict":true}`,
		`{"type":"function","name":"search_db","description":"Search database","cache_control":{"type":"ephemeral"},"strict":false}`,
		`{"type":"file_search","vector_store_ids":["vs_1"],"max_num_results":10}`,
		// Anthropic advisor server tool: model/max_uses/max_tokens/caching must survive the JSON boundary.
		`{"type":"advisor","name":"advisor","model":"claude-opus-4-8","max_uses":3,"max_tokens":2048,"caching":{"type":"ephemeral","ttl":"5m"}}`,
	}

	for _, input := range inputs {
		name := input
		if len(name) > 50 {
			name = name[:50]
		}
		t.Run(name, func(t *testing.T) {
			// Round 1: unmarshal → marshal
			var tool1 ResponsesTool
			require.NoError(t, Unmarshal([]byte(input), &tool1))
			data1, err := Marshal(tool1)
			require.NoError(t, err)

			// Round 2: unmarshal → marshal
			var tool2 ResponsesTool
			require.NoError(t, Unmarshal(data1, &tool2))
			data2, err := Marshal(tool2)
			require.NoError(t, err)

			// Round-trip stability: second marshal must match first
			require.Equal(t, string(data1), string(data2),
				"round-trip produced different bytes.\nround1: %s\nround2: %s", string(data1), string(data2))

			// Content equivalence with original input
			var original, roundTripped map[string]interface{}
			require.NoError(t, Unmarshal([]byte(input), &original))
			require.NoError(t, Unmarshal(data1, &roundTripped))
			assert.Equal(t, original, roundTripped, "content should match original input")
		})
	}
}

// TestResponsesTool_RoundTrip_AnthropicFields ensures the Anthropic-native tool
// flags promoted onto ResponsesTool (defer_loading, allowed_callers,
// input_examples, eager_input_streaming) survive a full Marshal→Unmarshal→
// Marshal cycle. Before MarshalJSON/UnmarshalJSON were taught to handle these
// keys, all four were silently dropped at the JSON boundary.
func TestResponsesTool_RoundTrip_AnthropicFields(t *testing.T) {
	original := ResponsesTool{
		Type:                ResponsesToolTypeFunction,
		Name:                Ptr("lookup"),
		Description:         Ptr("lookup something"),
		DeferLoading:        Ptr(true),
		AllowedCallers:      []string{"direct", "agent"},
		EagerInputStreaming: Ptr(false),
		InputExamples: []ChatToolInputExample{
			{Input: json.RawMessage(`{"q":"hello"}`), Description: Ptr("basic")},
			{Input: json.RawMessage(`{"q":"world"}`)},
		},
		ResponsesToolFunction: &ResponsesToolFunction{
			Parameters: &ToolFunctionParameters{},
		},
	}

	data, err := Marshal(original)
	require.NoError(t, err)

	// All four keys must appear in the wire bytes.
	for _, key := range []string{`"defer_loading"`, `"allowed_callers"`, `"input_examples"`, `"eager_input_streaming"`} {
		assert.Contains(t, string(data), key,
			"%s must be emitted by MarshalJSON — otherwise it is silently dropped", key)
	}

	var decoded ResponsesTool
	require.NoError(t, Unmarshal(data, &decoded))

	require.NotNil(t, decoded.DeferLoading)
	assert.True(t, *decoded.DeferLoading)
	assert.Equal(t, []string{"direct", "agent"}, decoded.AllowedCallers)
	require.NotNil(t, decoded.EagerInputStreaming)
	assert.False(t, *decoded.EagerInputStreaming)
	require.Len(t, decoded.InputExamples, 2)
	assert.JSONEq(t, `{"q":"hello"}`, string(decoded.InputExamples[0].Input))
	require.NotNil(t, decoded.InputExamples[0].Description)
	assert.Equal(t, "basic", *decoded.InputExamples[0].Description)
	assert.JSONEq(t, `{"q":"world"}`, string(decoded.InputExamples[1].Input))

	// Second-round marshal must be byte-stable.
	data2, err := Marshal(decoded)
	require.NoError(t, err)
	assert.Equal(t, string(data), string(data2), "round-trip must be stable")
}

// TestChatTool_MarshalJSON_EnforcesUnion verifies that the custom codec
// canonicalizes mixed-state ChatTools on the wire, regardless of what the
// caller populated in memory. Exactly one variant's fields survive marshal —
// matching Type — so downstream provider converters can't misinterpret or
// forward stray fields from a different shape.
func TestChatTool_MarshalJSON_EnforcesUnion(t *testing.T) {
	t.Run("function_type_clears_custom_and_server_tool_fields", func(t *testing.T) {
		tool := ChatTool{
			Type:     ChatToolTypeFunction,
			Function: &ChatToolFunction{Name: "get_weather"},
			// Mixed state: server-tool + custom fields also populated.
			Custom:         &ChatToolCustom{},
			Name:           "leaked_name",
			MaxUses:        Ptr(5),
			DisplayWidthPx: Ptr(1280),
			MCPServerName:  "leaked_server",
		}
		data, err := Marshal(tool)
		require.NoError(t, err)
		raw := string(data)

		assert.Contains(t, raw, `"type":"function"`)
		assert.Contains(t, raw, `"get_weather"`)
		for _, leak := range []string{`"custom"`, `"leaked_name"`, `"max_uses"`, `"display_width_px"`, `"mcp_server_name"`} {
			assert.NotContains(t, raw, leak, "function-type wire must not carry %s", leak)
		}
	})

	t.Run("custom_type_clears_function_and_server_tool_fields", func(t *testing.T) {
		tool := ChatTool{
			Type:   ChatToolTypeCustom,
			Custom: &ChatToolCustom{Name: "my_custom", Format: &ChatToolCustomFormat{Type: "text"}},
			// Leaks
			Function: &ChatToolFunction{Name: "should_be_stripped"},
			MaxUses:  Ptr(5),
		}
		data, err := Marshal(tool)
		require.NoError(t, err)
		raw := string(data)

		assert.Contains(t, raw, `"type":"custom"`)
		assert.Contains(t, raw, `"my_custom"`) // custom tool keeps custom.name
		assert.Contains(t, raw, `"format"`)    // custom's format field
		assert.NotContains(t, raw, `"function"`)
		assert.NotContains(t, raw, `"should_be_stripped"`)
		assert.NotContains(t, raw, `"max_uses"`)
	})

	t.Run("server_tool_type_clears_function_and_custom", func(t *testing.T) {
		tool := ChatTool{
			Type:           "web_search_20260209",
			Name:           "web_search",
			MaxUses:        Ptr(5),
			AllowedCallers: []string{"direct"},
			// Leaks
			Function: &ChatToolFunction{Name: "should_be_stripped"},
			Custom:   &ChatToolCustom{},
		}
		data, err := Marshal(tool)
		require.NoError(t, err)
		raw := string(data)

		assert.Contains(t, raw, `"type":"web_search_20260209"`)
		assert.Contains(t, raw, `"web_search"`)
		assert.Contains(t, raw, `"max_uses":5`)
		assert.Contains(t, raw, `"allowed_callers":["direct"]`)
		assert.NotContains(t, raw, `"function"`)
		assert.NotContains(t, raw, `"custom"`)
		assert.NotContains(t, raw, `"should_be_stripped"`)
	})
}

// TestChatTool_UnmarshalJSON_NormalizesMixedInput verifies that tolerant
// decode of a mixed-shape payload produces a canonical single-variant struct
// so downstream provider conversion code doesn't have to defend against
// the untrusted shape.
func TestChatTool_UnmarshalJSON_NormalizesMixedInput(t *testing.T) {
	t.Run("function_type_mixed_with_server_fields_normalizes", func(t *testing.T) {
		// Caller sends a function tool but also includes server-tool metadata.
		raw := []byte(`{
			"type":"function",
			"function":{"name":"get_weather"},
			"name":"stray_server_name",
			"max_uses":5,
			"display_width_px":1280
		}`)
		var tool ChatTool
		require.NoError(t, Unmarshal(raw, &tool))

		assert.Equal(t, ChatToolTypeFunction, tool.Type)
		require.NotNil(t, tool.Function)
		assert.Equal(t, "get_weather", tool.Function.Name)
		assert.Empty(t, tool.Name, "function-type must nil top-level Name (lives in Function.Name)")
		assert.Nil(t, tool.MaxUses)
		assert.Nil(t, tool.DisplayWidthPx)
	})

	t.Run("server_tool_type_mixed_with_function_normalizes", func(t *testing.T) {
		// Caller sends a server-tool but also includes function.
		raw := []byte(`{
			"type":"web_search_20260209",
			"name":"web_search",
			"max_uses":5,
			"function":{"name":"stray"}
		}`)
		var tool ChatTool
		require.NoError(t, Unmarshal(raw, &tool))

		assert.Equal(t, ChatToolType("web_search_20260209"), tool.Type)
		assert.Equal(t, "web_search", tool.Name)
		require.NotNil(t, tool.MaxUses)
		assert.Equal(t, 5, *tool.MaxUses)
		assert.Nil(t, tool.Function, "server-tool must nil Function")
		assert.Nil(t, tool.Custom, "server-tool must nil Custom")
	})
}

// TestChatTool_RoundTrip_SurvivesMixedInput verifies that a mixed-input
// payload, once canonicalized by Unmarshal and re-emitted by Marshal, drops
// the stray fields and produces a deterministic single-variant wire format.
func TestChatTool_RoundTrip_SurvivesMixedInput(t *testing.T) {
	raw := []byte(`{
		"type":"web_search_20260209",
		"name":"web_search",
		"max_uses":5,
		"function":{"name":"stray"},
		"custom":{"format":{"type":"text"}}
	}`)
	var tool ChatTool
	require.NoError(t, Unmarshal(raw, &tool))

	out, err := Marshal(tool)
	require.NoError(t, err)
	outStr := string(out)
	assert.NotContains(t, outStr, `"function"`)
	assert.NotContains(t, outStr, `"custom"`)
	assert.Contains(t, outStr, `"web_search_20260209"`)

	// Second pass must be byte-stable (critical for prompt caching keys).
	var tool2 ChatTool
	require.NoError(t, Unmarshal(out, &tool2))
	out2, err := Marshal(tool2)
	require.NoError(t, err)
	assert.Equal(t, string(out), string(out2), "round-trip must be stable")
}

func TestToolFunctionParameters_ExplicitEmptyObjectPreserved(t *testing.T) {
	var params ToolFunctionParameters
	err := Unmarshal([]byte(`{}`), &params)
	require.NoError(t, err)

	marshaled, err := Marshal(params)
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(marshaled))

	normalized, err := Marshal(params.Normalized())
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(normalized))
}

func TestToolFunctionParameters_ExplicitEmptyObjectWhitespacePreserved(t *testing.T) {
	var params ToolFunctionParameters
	err := Unmarshal([]byte(` { } `), &params)
	require.NoError(t, err)

	marshaled, err := Marshal(params)
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(marshaled))

	normalized, err := Marshal(params.Normalized())
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(normalized))
}

func TestToolFunctionParameters_ExplicitObjectSchemaPreserved(t *testing.T) {
	var params ToolFunctionParameters
	err := Unmarshal([]byte(`{"type":"object","properties":{}}`), &params)
	require.NoError(t, err)

	marshaled, err := Marshal(params)
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(marshaled))

	normalized, err := Marshal(params.Normalized())
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(normalized))
}

// An empty properties beside a root oneOf/anyOf/allOf constrains nothing, and Gemini 3
// reads it as "no parameters" and calls the tool with {}, so it is left out. A union
// that also declares root properties keeps them.
func TestToolFunctionParameters_RootCompositionOmitsEmptyProperties(t *testing.T) {
	const branches = `[{"type":"object","properties":{"kind":{"const":"sales"}}},{"type":"object","properties":{"kind":{"const":"inventory"}}}]`
	for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
		for name, input := range map[string]string{
			"absent": `{"type":"object","` + keyword + `":` + branches + `}`,
			"empty":  `{"type":"object","properties":{},"` + keyword + `":` + branches + `}`,
		} {
			t.Run(keyword+"/"+name, func(t *testing.T) {
				var params ToolFunctionParameters
				require.NoError(t, Unmarshal([]byte(input), &params))
				for _, p := range []*ToolFunctionParameters{&params, params.Normalized()} {
					out, err := Marshal(p)
					require.NoError(t, err)
					assert.JSONEq(t, `{"type":"object","`+keyword+`":`+branches+`}`, string(out))
				}
			})
		}
	}

	t.Run("MCP discovery shape with an empty map", func(t *testing.T) {
		var branch OrderedMap
		require.NoError(t, Unmarshal([]byte(`{"type":"object","properties":{"kind":{"const":"sales"}}}`), &branch))
		out, err := Marshal(ToolFunctionParameters{Type: "object", Properties: NewOrderedMap(), OneOf: []OrderedMap{branch}})
		require.NoError(t, err)
		assert.NotContains(t, string(out), `"properties":{}`)
	})

	t.Run("root properties beside a union are kept", func(t *testing.T) {
		input := `{"type":"object","properties":{"kind":{"type":"string"}},"oneOf":` + branches + `}`
		var params ToolFunctionParameters
		require.NoError(t, Unmarshal([]byte(input), &params))
		out, err := Marshal(params)
		require.NoError(t, err)
		assert.JSONEq(t, input, string(out))
	})
}

func TestToolFunctionParameters_RawJSONPassthrough(t *testing.T) {
	raw := []byte(`{"x-provider-key":{"enabled":true},"type":"object","properties":{"query":{"type":["string","null"]}}}`)
	params, err := NewRawToolFunctionParameters(raw)
	require.NoError(t, err)
	require.True(t, params.HasRawJSON())
	assert.Empty(t, params.Type, "raw construction must not materialize typed fields")
	assert.Nil(t, params.Properties, "raw construction must not materialize ordered maps")

	// The constructor owns its bytes so caller mutation cannot alter requests.
	raw[2] = 'z'

	marshaled, err := Marshal(params)
	require.NoError(t, err)
	assert.Equal(t, `{"x-provider-key":{"enabled":true},"type":"object","properties":{"query":{"type":["string","null"]}}}`, string(marshaled))

	normalized, err := Marshal(params.Normalized())
	require.NoError(t, err)
	assert.Equal(t, string(marshaled), string(normalized))
}

// RawJSON returns the bytes MarshalJSON forwards, and nil once typed fields describe
// the schema, so a caller that rewrites raw schemas never drops typed fields.
func TestToolFunctionParameters_RawJSON(t *testing.T) {
	const schema = `{"type":"object","properties":{"query":{"type":"string"}}}`
	raw, err := NewRawToolFunctionParameters([]byte(schema))
	require.NoError(t, err)
	assert.Equal(t, schema, string(raw.RawJSON()))

	var typed ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(schema), &typed))
	assert.Nil(t, typed.RawJSON(), "typed parameters have no raw form")

	filled, err := NewRawToolFunctionParameters([]byte(`{}`))
	require.NoError(t, err)
	filled.Type = "object"
	assert.Nil(t, filled.RawJSON(), "typed fields set after construction win")

	// An explicit empty required is a typed field too: [] is kept for strict zero-argument tools.
	emptyRequired, err := NewRawToolFunctionParameters([]byte(`{}`))
	require.NoError(t, err)
	emptyRequired.Required = []string{}
	assert.Nil(t, emptyRequired.RawJSON(), "an explicit empty required set after construction wins")
	out, err := Marshal(emptyRequired)
	require.NoError(t, err)
	assert.Equal(t, `[]`, gjson.GetBytes(out, "required").Raw, "explicit empty required lost: %s", out)

	var missing *ToolFunctionParameters
	assert.Nil(t, missing.RawJSON())
}

// The raw-JSON state sits behind one pointer so that typed parameters, copied for
// every tool of every request, do not grow. Only the schemas that need it set it,
// and a decoded {} shares one marker instead of allocating.
func TestToolFunctionParameters_ExtraOnlyWhenNeeded(t *testing.T) {
	var typed ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{"type":"object","properties":{"query":{"type":"string"}}}`), &typed))
	assert.Nil(t, typed.extra, "typed parameters carry no extra state")

	var empty ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{}`), &empty))
	assert.Same(t, explicitEmptyToolParameters, empty.extra, "a decoded {} shares the marker")

	raw, err := NewRawToolFunctionParameters([]byte(`{"type":"object","minProperties":1,"anyOf":[{"properties":{"q":{"type":"string"}}}]}`))
	require.NoError(t, err)
	require.NotNil(t, raw.extra)
	materialized, err := raw.Materialize()
	require.NoError(t, err)
	require.NotNil(t, materialized.extra, "kept root members need the extra state")
	assert.Equal(t, `"minProperties":1`, string(materialized.extra.unmodeledMembers))

	plain, err := NewRawToolFunctionParameters([]byte(`{"type":"object","anyOf":[{"properties":{"q":{"type":"string"}}}]}`))
	require.NoError(t, err)
	decoded, err := plain.Materialize()
	require.NoError(t, err)
	assert.Nil(t, decoded.extra, "a materialized schema without kept members carries no extra state")
}

// A raw schema whose only root member is kept as written (an enum the typed field
// cannot hold) is not an empty object, and a typed Enum set afterwards replaces the
// kept enum rather than appearing beside it.
func TestToolFunctionParameters_KeptEnum(t *testing.T) {
	materialize := func(t *testing.T, schema string) *ToolFunctionParameters {
		t.Helper()
		raw, err := NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)
		typed, err := raw.Materialize()
		require.NoError(t, err)
		return typed
	}

	t.Run("an enum-only schema is not empty", func(t *testing.T) {
		typed := materialize(t, `{"enum":[{"q":"x"}]}`)
		assert.False(t, typed.IsExplicitEmptyObject())
		out, err := Marshal(typed)
		require.NoError(t, err)
		assert.Equal(t, `[{"q":"x"}]`, gjson.GetBytes(out, "enum").Raw, "enum lost: %s", out)
	})

	t.Run("a typed enum replaces the kept one", func(t *testing.T) {
		typed := materialize(t, `{"type":"string","enum":[1,"a"]}`)
		out, err := Marshal(typed)
		require.NoError(t, err)
		assert.Equal(t, `{"type":"string","properties":{},"enum":[1,"a"]}`, string(out))

		typed.Enum = []string{"b"}
		out, err = Marshal(typed)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(out), `"enum"`), "enum written twice: %s", out)
		assert.Equal(t, `["b"]`, gjson.GetBytes(out, "enum").Raw, "typed enum lost: %s", out)
	})
}

// A root type the typed field cannot hold (a list of types) is kept as written, like
// an enum that is not a list of strings, and a typed Type set afterwards replaces it.
// Like a kept enum, the kept member is written after the typed fields.
func TestToolFunctionParameters_KeptType(t *testing.T) {
	const schema = `{"type":["object","null"],"properties":{"q":{"type":"string"}},"anyOf":[{"required":["q"]}]}`
	raw, err := NewRawToolFunctionParameters([]byte(schema))
	require.NoError(t, err)
	typed, err := raw.Materialize()
	require.NoError(t, err)
	assert.Empty(t, typed.Type)

	out, err := Marshal(typed)
	require.NoError(t, err)
	assert.Equal(t, `{"properties":{"q":{"type":"string"}},"anyOf":[{"required":["q"]}],"type":["object","null"]}`, string(out),
		"a list of types must survive the decode, written once")

	typed.Type = "object"
	out, err = Marshal(typed)
	require.NoError(t, err)
	assert.NotContains(t, string(out), `["object","null"]`, "the kept type is written beside the typed one: %s", out)
	assert.Equal(t, `"object"`, gjson.GetBytes(out, "type").Raw, "typed type lost: %s", out)
}

func TestToolFunctionParameters_RawJSONValidation(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "empty", input: "", wantErr: true},
		{name: "whitespace", input: "  \n\t", wantErr: true},
		{name: "invalid syntax", input: `{"type":"object"`, wantErr: true},
		{name: "null", input: `null`, wantErr: true},
		{name: "array", input: `[]`, wantErr: true},
		{name: "number", input: `42`, wantErr: true},
		{name: "string", input: `"object"`, wantErr: true},
		{name: "boolean", input: `true`, wantErr: true},
		{name: "empty object", input: `{}`},
		{name: "object schema", input: `{"type":"object","properties":{}}`},
		{name: "object with whitespace", input: `  {"type":"object"}  `},
		{name: "string schema document", input: `{"type":"string"}`},
		{name: "array schema document", input: `{"type":"array"}`},
		{name: "union schema document", input: `{"type":["object","null"]}`},
		{name: "provider-invalid schema document", input: `{"type":42}`},
		{name: "enum schema document", input: `{"enum":["a"]}`},
		{name: "implicit object schema document", input: `{"properties":{"name":{"type":"string"}}}`},
		{name: "reference schema document", input: `{"$ref":"#/$defs/arguments"}`},
		{name: "composition schema document", input: `{"anyOf":[{"type":"object"},{"type":"null"}]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := NewRawToolFunctionParameters([]byte(tt.input))
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, params)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, params)
			assert.True(t, params.HasRawJSON())
		})
	}
}

func TestToolFunctionParameters_IsExplicitEmptyObject(t *testing.T) {
	rawEmpty, err := NewRawToolFunctionParameters([]byte(`{ }`))
	require.NoError(t, err)
	rawPopulated, err := NewRawToolFunctionParameters([]byte(`{"type":"object"}`))
	require.NoError(t, err)

	var decodedEmpty ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{}`), &decodedEmpty))

	// A caller may decode or wrap {} and fill in the schema afterwards.
	// MarshalJSON then emits the typed fields, so the schema is no longer empty.
	var decodedEdited ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{}`), &decodedEdited))
	rawEdited, err := NewRawToolFunctionParameters([]byte(`{}`))
	require.NoError(t, err)
	for _, params := range []*ToolFunctionParameters{&decodedEdited, rawEdited} {
		params.Type = "object"
		params.Properties = NewOrderedMapFromPairs(KV("query", map[string]interface{}{"type": "string"}))
		params.Required = []string{"query"}
	}

	tests := []struct {
		name   string
		params *ToolFunctionParameters
		want   bool
	}{
		{name: "nil", params: nil},
		{name: "programmatic empty", params: &ToolFunctionParameters{}},
		{name: "decoded empty", params: &decodedEmpty, want: true},
		{name: "raw empty", params: rawEmpty, want: true},
		{name: "raw populated", params: rawPopulated},
		{name: "typed populated", params: &ToolFunctionParameters{Type: "object"}},
		{name: "decoded empty with later typed fields", params: &decodedEdited},
		{name: "raw empty with later typed fields", params: rawEdited},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.params.IsExplicitEmptyObject())
		})
	}
}

func TestToolFunctionParameters_RawJSONDeepCopy(t *testing.T) {
	params, err := NewRawToolFunctionParameters([]byte(`{"type":"object"}`))
	require.NoError(t, err)

	copied := DeepCopyToolFunctionParameters(params)
	require.NotNil(t, copied)
	require.True(t, copied.HasRawJSON())
	params.extra.rawJSON[2] = 'z'

	marshaled, err := Marshal(copied)
	require.NoError(t, err)
	assert.Equal(t, `{"type":"object"}`, string(marshaled))
}

func TestToolFunctionParameters_HasRootComposition(t *testing.T) {
	newRaw := func(raw string) *ToolFunctionParameters {
		t.Helper()
		params, err := NewRawToolFunctionParameters([]byte(raw))
		require.NoError(t, err)
		return params
	}
	rawWithTypedFields := newRaw(`{"anyOf":[{"type":"object"}]}`)
	rawWithTypedFields.Type = "object"

	tests := []struct {
		name   string
		params *ToolFunctionParameters
		want   bool
	}{
		{name: "nil", params: nil},
		{name: "typed without composition", params: &ToolFunctionParameters{Type: "object"}},
		{name: "typed anyOf", params: &ToolFunctionParameters{AnyOf: []OrderedMap{*NewOrderedMap()}}, want: true},
		{name: "raw oneOf", params: newRaw(`{"oneOf":[{"type":"object"}]}`), want: true},
		{name: "raw anyOf", params: newRaw(`{"type":"object","anyOf":[{"type":"object"}]}`), want: true},
		{name: "raw allOf", params: newRaw(`{"allOf":[{"type":"object"}]}`), want: true},
		{name: "raw nested anyOf only", params: newRaw(`{"type":"object","properties":{"note":{"anyOf":[{"type":"string"},{"type":"null"}]}}}`)},
		{name: "raw without composition", params: newRaw(`{"type":"object","properties":{}}`)},
		{name: "typed fields win over raw anyOf", params: rawWithTypedFields},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.params.HasRootComposition())
		})
	}
}

func TestToolFunctionParameters_Materialize(t *testing.T) {
	t.Run("raw parameters are decoded into a new value", func(t *testing.T) {
		raw, err := NewRawToolFunctionParameters([]byte(`{"type":"object","properties":{"query":{"type":"string"}},"anyOf":[{"required":["query"]}]}`))
		require.NoError(t, err)

		typed, err := raw.Materialize()
		require.NoError(t, err)
		require.NotSame(t, raw, typed)
		assert.False(t, typed.HasRawJSON())
		assert.Equal(t, "object", typed.Type)
		require.NotNil(t, typed.Properties)
		assert.Equal(t, 1, typed.Properties.Len())
		assert.Len(t, typed.AnyOf, 1)
		assert.True(t, raw.HasRawJSON(), "the raw value must not be changed")
	})

	t.Run("root members without a typed field are kept", func(t *testing.T) {
		const schema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","minProperties":1,"properties":{"query":{"type":"string"}},"x-vendor":{"enabled":true}}`
		raw, err := NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)

		typed, err := raw.Materialize()
		require.NoError(t, err)
		marshaled, err := Marshal(typed)
		require.NoError(t, err)
		assert.Equal(t, schema, string(marshaled), "members and their order must survive the decode")

		copied, err := Marshal(DeepCopyToolFunctionParameters(typed))
		require.NoError(t, err)
		assert.Equal(t, schema, string(copied))

		normalized, err := Marshal(typed.Normalized())
		require.NoError(t, err)
		for _, key := range []string{"$schema", "minProperties", "x-vendor"} {
			assert.Contains(t, string(normalized), `"`+key+`"`)
		}
	})

	t.Run("root members are kept beside a root union without properties", func(t *testing.T) {
		const schema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","oneOf":[{"properties":{"left":{"type":"string"}},"type":"object"}],"x-vendor":{"enabled":true}}`
		raw, err := NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)

		typed, err := raw.Materialize()
		require.NoError(t, err)
		marshaled, err := Marshal(typed)
		require.NoError(t, err)
		assert.Equal(t, schema, string(marshaled), "members and their order must survive the decode")
	})

	t.Run("typed parameters are returned as is", func(t *testing.T) {
		typed := &ToolFunctionParameters{Type: "object"}
		got, err := typed.Materialize()
		require.NoError(t, err)
		assert.Same(t, typed, got)
	})

	t.Run("raw parameters with typed fields keep the typed fields", func(t *testing.T) {
		raw, err := NewRawToolFunctionParameters([]byte(`{}`))
		require.NoError(t, err)
		raw.Type = "object"
		got, err := raw.Materialize()
		require.NoError(t, err)
		assert.Same(t, raw, got)
	})

	t.Run("raw parameters that do not fit the typed fields fail", func(t *testing.T) {
		raw, err := NewRawToolFunctionParameters([]byte(`{"required":"query"}`))
		require.NoError(t, err)
		_, err = raw.Materialize()
		assert.Error(t, err)
	})
}

func TestToolFunctionParameters_HasRootProperties(t *testing.T) {
	raw := func(t *testing.T, schema string) *ToolFunctionParameters {
		t.Helper()
		params, err := NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)
		return params
	}
	filled := raw(t, `{}`)
	filled.Type = "object"

	for _, tc := range []struct {
		name   string
		params *ToolFunctionParameters
		want   bool
	}{
		{"nil", nil, false},
		{"typed with properties", &ToolFunctionParameters{Properties: NewOrderedMapFromPairs(KV("q", map[string]any{"type": "string"}))}, true},
		{"typed with empty properties", &ToolFunctionParameters{Properties: NewOrderedMap()}, false},
		{"raw with properties", raw(t, `{"type":"object","properties":{"q":{"type":"string"}},"anyOf":[{"minProperties":1}]}`), true},
		{"raw with empty properties", raw(t, `{"type":"object","properties": { },"anyOf":[{"minProperties":1}]}`), false},
		{"raw without properties", raw(t, `{"type":"object","oneOf":[{"properties":{"q":{"type":"string"}}}]}`), false},
		{"raw properties that are not an object", raw(t, `{"properties":["q"]}`), false},
		{"raw filled with typed fields", filled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.params.HasRootProperties())
		})
	}
}

// BenchmarkToolFunctionParameters_HasRootProperties measures the check that
// Gemini and Bedrock run before flattening a raw root composition.
func BenchmarkToolFunctionParameters_HasRootProperties(b *testing.B) {
	params, err := NewRawToolFunctionParameters([]byte(`{"type":"object","properties":{"query":{"type":"string","description":"Search query"},"limit":{"type":"integer","minimum":1,"maximum":50}},"anyOf":[{"required":["query"]},{"required":["limit"]}]}`))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if !params.HasRootProperties() {
			b.Fatal("expected root properties")
		}
	}
}

// BenchmarkToolFunctionParameters_HasRootComposition measures the check that
// runs before Anthropic normalization on raw parameters without a root
// composition, the common case that keeps the raw passthrough.
func BenchmarkToolFunctionParameters_HasRootComposition(b *testing.B) {
	params, err := NewRawToolFunctionParameters([]byte(`{"type":"object","properties":{"query":{"type":"string","description":"Search query"},"limit":{"type":"integer","minimum":1,"maximum":50},"filters":{"type":"object","properties":{"tag":{"anyOf":[{"type":"string"},{"type":"null"}]}}}},"required":["query"],"additionalProperties":false}`))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if params.HasRootComposition() {
			b.Fatal("unexpected root composition")
		}
	}
}

// BenchmarkToolFunctionParameters_Materialize measures decoding a raw schema
// with a root composition and root members that have no typed field, the path
// taken before Claude's composition rewrite.
func BenchmarkToolFunctionParameters_Materialize(b *testing.B) {
	params, err := NewRawToolFunctionParameters([]byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","minProperties":1,"properties":{"query":{"type":"string"}},"anyOf":[{"required":["query"]}],"x-vendor":{"enabled":true}}`))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := params.Materialize(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestResponsesToolFileSearchFilter_MarshalJSON_Deterministic verifies deterministic
// serialization for file search filters.
func TestResponsesToolFileSearchFilter_MarshalJSON_Deterministic(t *testing.T) {
	filters := []*ResponsesToolFileSearchFilter{
		{
			Type: "eq",
			ResponsesToolFileSearchComparisonFilter: &ResponsesToolFileSearchComparisonFilter{
				Key:   "status",
				Value: "active",
			},
		},
		{
			Type: "and",
			ResponsesToolFileSearchCompoundFilter: &ResponsesToolFileSearchCompoundFilter{
				Filters: []ResponsesToolFileSearchFilter{
					{
						Type: "eq",
						ResponsesToolFileSearchComparisonFilter: &ResponsesToolFileSearchComparisonFilter{
							Key:   "type",
							Value: "document",
						},
					},
				},
			},
		},
	}

	for _, filter := range filters {
		t.Run(filter.Type, func(t *testing.T) {
			first, err := Marshal(filter)
			require.NoError(t, err)

			for i := 0; i < 100; i++ {
				got, err := Marshal(filter)
				require.NoError(t, err)
				require.Equal(t, string(first), string(got),
					"iteration %d: marshal produced different bytes", i)
			}
		})
	}
}

// TestResponsesToolMCPApprovalSetting_MarshalJSON_Deterministic verifies deterministic
// serialization for MCP approval settings.
func TestResponsesToolMCPApprovalSetting_MarshalJSON_Deterministic(t *testing.T) {
	settings := []ResponsesToolMCPAllowedToolsApprovalSetting{
		{
			Setting: Ptr("always"),
		},
		{
			Always: &ResponsesToolMCPAllowedToolsApprovalFilter{
				ToolNames: []string{"tool1", "tool2"},
			},
		},
		{
			Never: &ResponsesToolMCPAllowedToolsApprovalFilter{
				ToolNames: []string{"dangerous_tool"},
			},
		},
		{
			Always: &ResponsesToolMCPAllowedToolsApprovalFilter{
				ToolNames: []string{"safe_tool"},
			},
			Never: &ResponsesToolMCPAllowedToolsApprovalFilter{
				ToolNames: []string{"risky_tool"},
			},
		},
	}

	for i, setting := range settings {
		t.Run(strings.Repeat("_", i), func(t *testing.T) {
			first, err := Marshal(setting)
			require.NoError(t, err)

			for j := 0; j < 100; j++ {
				got, err := Marshal(setting)
				require.NoError(t, err)
				require.Equal(t, string(first), string(got),
					"iteration %d: marshal produced different bytes", j)
			}
		})
	}
}

// TestNetworkConfig_TLSFieldsRoundTrip verifies that insecure_skip_verify and ca_cert_pem
// round-trip correctly through JSON marshaling (used by config.json).
func TestNetworkConfig_TLSFieldsRoundTrip(t *testing.T) {
	nc := NetworkConfig{
		BaseURL:                        "https://example.com",
		DefaultRequestTimeoutInSeconds: 60,
		MaxRetries:                     3,
		InsecureSkipVerify:             true,
		CACertPEM:                      NewSecretVar("-----BEGIN CERTIFICATE-----\nMIIB...\n-----END CERTIFICATE-----"),
	}

	data, err := json.Marshal(nc)
	require.NoError(t, err)

	var decoded NetworkConfig
	err = json.Unmarshal(data, &decoded)
	require.NoError(t, err)

	assert.Equal(t, nc.InsecureSkipVerify, decoded.InsecureSkipVerify, "insecure_skip_verify should round-trip")
	assert.Equal(t, nc.CACertPEM.GetValue(), decoded.CACertPEM.GetValue(), "ca_cert_pem should round-trip")
	assert.Contains(t, string(data), `"insecure_skip_verify":true`)
	assert.Contains(t, string(data), `"ca_cert_pem"`)
}

// TestNetworkConfig_StreamIdleTimeoutRoundTrip verifies that stream_idle_timeout_in_seconds
// round-trips correctly through JSON marshaling.
func TestNetworkConfig_StreamIdleTimeoutRoundTrip(t *testing.T) {
	nc := NetworkConfig{
		DefaultRequestTimeoutInSeconds: 300,
		StreamIdleTimeoutInSeconds:     120,
	}

	data, err := json.Marshal(nc)
	require.NoError(t, err)

	var decoded NetworkConfig
	err = json.Unmarshal(data, &decoded)
	require.NoError(t, err)

	assert.Equal(t, 120, decoded.StreamIdleTimeoutInSeconds, "stream_idle_timeout_in_seconds should round-trip")
	assert.Contains(t, string(data), `"stream_idle_timeout_in_seconds":120`)
}

func TestNetworkConfig_HTTP2PingInterval(t *testing.T) {
	nc := NetworkConfig{EnforceHTTP2: true, HTTP2PingIntervalInSeconds: 45}
	data, err := json.Marshal(nc)
	require.NoError(t, err)
	var decoded NetworkConfig
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, 45, decoded.HTTP2PingIntervalInSeconds, "http2_ping_interval_in_seconds should round-trip")
	assert.Contains(t, string(data), `"http2_ping_interval_in_seconds":45`)

	// enforce_http2 set + interval unset -> left at zero (pings are opt-in, off by default)
	cfgDefault := &ProviderConfig{NetworkConfig: NetworkConfig{EnforceHTTP2: true}}
	cfgDefault.CheckAndSetDefaults()
	assert.Equal(t, 0, cfgDefault.NetworkConfig.HTTP2PingIntervalInSeconds)

	// explicit interval is preserved
	cfgExplicit := &ProviderConfig{NetworkConfig: NetworkConfig{EnforceHTTP2: true, HTTP2PingIntervalInSeconds: 5}}
	cfgExplicit.CheckAndSetDefaults()
	assert.Equal(t, 5, cfgExplicit.NetworkConfig.HTTP2PingIntervalInSeconds)

	// enforce_http2 off -> left at zero (no ping keepalive)
	cfgOff := &ProviderConfig{}
	cfgOff.CheckAndSetDefaults()
	assert.Equal(t, 0, cfgOff.NetworkConfig.HTTP2PingIntervalInSeconds)

	// a value above the int64-nanosecond ceiling is clamped rather than left to
	// overflow silently when the Bedrock transport multiplies it by time.Second
	cfgOverflow := &ProviderConfig{NetworkConfig: NetworkConfig{EnforceHTTP2: true, HTTP2PingIntervalInSeconds: HTTP2PingIntervalUpperBoundSeconds + 1}}
	cfgOverflow.CheckAndSetDefaults()
	assert.Equal(t, HTTP2PingIntervalUpperBoundSeconds, cfgOverflow.NetworkConfig.HTTP2PingIntervalInSeconds)
}

// TestNormalizeResponsesToolType verifies that versioned/provider-specific tool type
// strings are normalized to their canonical ResponsesToolType values.
func TestNormalizeResponsesToolType(t *testing.T) {
	tests := []struct {
		input ResponsesToolType
		want  ResponsesToolType
	}{
		// Already canonical — returned unchanged
		{ResponsesToolTypeWebSearch, ResponsesToolTypeWebSearch},
		{ResponsesToolTypeWebSearchPreview, ResponsesToolTypeWebSearchPreview},
		{ResponsesToolTypeWebFetch, ResponsesToolTypeWebFetch},
		{ResponsesToolTypeComputerUsePreview, ResponsesToolTypeComputerUsePreview},
		{ResponsesToolTypeCodeInterpreter, ResponsesToolTypeCodeInterpreter},
		{ResponsesToolTypeMemory, ResponsesToolTypeMemory},
		{ResponsesToolTypeFunction, ResponsesToolTypeFunction},
		{ResponsesToolTypeCustom, ResponsesToolTypeCustom},

		// web_search versioned aliases
		{"web_search_20250305", ResponsesToolTypeWebSearch},
		{"web_search_20260209", ResponsesToolTypeWebSearch},
		{"web_search_2025_08_26", ResponsesToolTypeWebSearch},

		// web_search_preview versioned aliases (must not collide with web_search)
		{"web_search_preview_2025_03_11", ResponsesToolTypeWebSearchPreview},

		// web_fetch versioned aliases
		{"web_fetch_20250910", ResponsesToolTypeWebFetch},
		{"web_fetch_20260209", ResponsesToolTypeWebFetch},
		{"web_fetch_20260309", ResponsesToolTypeWebFetch},

		// bare "computer" is OpenAI's own tool (GPT-6 Astra / GPT-5.6) and must not fold into the preview type
		{ResponsesToolTypeComputer, ResponsesToolTypeComputer},
		// computer versioned aliases
		{"computer_20250124", ResponsesToolTypeComputerUsePreview},
		{"computer_20251124", ResponsesToolTypeComputerUsePreview},

		// code_execution versioned aliases → code_interpreter
		{"code_execution_20250522", ResponsesToolTypeCodeInterpreter},
		{"code_execution_20250825", ResponsesToolTypeCodeInterpreter},
		{"code_execution_20260120", ResponsesToolTypeCodeInterpreter},

		// memory versioned aliases
		{"memory_20250818", ResponsesToolTypeMemory},

		// tool_search variants (issue #5279) — both variants, dated and undated.
		// The dated forms used to fall through to the default branch, which is
		// what made Anthropic treat the server-side meta-tool as a client tool.
		{ResponsesToolTypeToolSearch, ResponsesToolTypeToolSearch},
		{"tool_search_tool_regex_20251119", ResponsesToolTypeToolSearch},
		{"tool_search_tool_bm25_20251119", ResponsesToolTypeToolSearch},
		{"tool_search_tool_regex", ResponsesToolTypeToolSearch},
		{"tool_search_tool_bm25", ResponsesToolTypeToolSearch},

		// Types that merely share the tool_search prefix are NOT tool-search
		// variants and must reach unknown-tool handling rather than being
		// collapsed onto the canonical type. Anthropic documents exactly two
		// variants -- tool_search_tool_{regex,bm25}_20251119 -- so anything
		// else under this prefix is a type Bifrost does not yet understand.
		// Cite: https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
		{"tool_search_preview", "tool_search_preview"},
		{"tool_search_tool_semantic_20260101", "tool_search_tool_semantic_20260101"},
		// "regex"/"bm25" appearing anywhere in the string is not enough either.
		{"custom_regex_search", "custom_regex_search"},

		// Unrecognized types pass through unchanged
		{"totally_unknown", "totally_unknown"},
		{"mcp", ResponsesToolTypeMCP},
	}

	for _, tt := range tests {
		t.Run(string(tt.input), func(t *testing.T) {
			got := normalizeResponsesToolType(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestResponsesTool_UnmarshalJSON_NormalizesVersionedToolTypes verifies that versioned
// tool types sent in Responses API requests are normalized and their embedded structs populated.
func TestResponsesTool_UnmarshalJSON_NormalizesVersionedToolTypes(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantType       ResponsesToolType
		wantWebSearch  bool
		wantWebFetch   bool
		wantComputer   bool
		wantCodeInterp bool
		wantAdvisor    bool
		wantToolSearch bool
		wantModel      string
	}{
		// web_search variants
		{name: "web_search canonical", input: `{"type":"web_search"}`, wantType: ResponsesToolTypeWebSearch, wantWebSearch: true},
		{name: "web_search_20250305", input: `{"type":"web_search_20250305"}`, wantType: ResponsesToolTypeWebSearch, wantWebSearch: true},
		{name: "web_search_20260209", input: `{"type":"web_search_20260209"}`, wantType: ResponsesToolTypeWebSearch, wantWebSearch: true},
		{name: "web_search_20250305 with max_uses", input: `{"type":"web_search_20250305","max_uses":1}`, wantType: ResponsesToolTypeWebSearch, wantWebSearch: true},

		// web_search_preview variants
		{name: "web_search_preview canonical", input: `{"type":"web_search_preview"}`, wantType: ResponsesToolTypeWebSearchPreview},
		{name: "web_search_preview_2025_03_11", input: `{"type":"web_search_preview_2025_03_11"}`, wantType: ResponsesToolTypeWebSearchPreview},

		// web_fetch variants
		{name: "web_fetch canonical", input: `{"type":"web_fetch"}`, wantType: ResponsesToolTypeWebFetch, wantWebFetch: true},
		{name: "web_fetch_20250910", input: `{"type":"web_fetch_20250910"}`, wantType: ResponsesToolTypeWebFetch, wantWebFetch: true},
		{name: "web_fetch_20260309", input: `{"type":"web_fetch_20260309"}`, wantType: ResponsesToolTypeWebFetch, wantWebFetch: true},

		// computer variants
		{name: "computer_use_preview canonical", input: `{"type":"computer_use_preview","display_width":1024,"display_height":768,"environment":"browser"}`, wantType: ResponsesToolTypeComputerUsePreview, wantComputer: true},
		{name: "computer_20250124", input: `{"type":"computer_20250124","display_width":1024,"display_height":768,"environment":"browser"}`, wantType: ResponsesToolTypeComputerUsePreview, wantComputer: true},
		{name: "computer_20251124", input: `{"type":"computer_20251124","display_width":1024,"display_height":768,"environment":"browser"}`, wantType: ResponsesToolTypeComputerUsePreview, wantComputer: true},

		// code_execution variants → code_interpreter
		{name: "code_interpreter canonical", input: `{"type":"code_interpreter"}`, wantType: ResponsesToolTypeCodeInterpreter, wantCodeInterp: true},
		{name: "code_execution_20250522", input: `{"type":"code_execution_20250522"}`, wantType: ResponsesToolTypeCodeInterpreter, wantCodeInterp: true},
		{name: "code_execution_20250825", input: `{"type":"code_execution_20250825"}`, wantType: ResponsesToolTypeCodeInterpreter, wantCodeInterp: true},

		// advisor variants → advisor
		{name: "advisor canonical", input: `{"type":"advisor","name":"advisor","model":"claude-opus-4-8"}`, wantType: ResponsesToolTypeAdvisor, wantAdvisor: true, wantModel: "claude-opus-4-8"},
		{name: "advisor_20260301", input: `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-8"}`, wantType: ResponsesToolTypeAdvisor, wantAdvisor: true, wantModel: "claude-opus-4-8"},

		// tool_search variants → tool_search (issue #5279)
		{name: "tool_search canonical", input: `{"type":"tool_search"}`, wantType: ResponsesToolTypeToolSearch, wantToolSearch: true},
		{name: "tool_search_tool_regex_20251119", input: `{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}`, wantType: ResponsesToolTypeToolSearch, wantToolSearch: true},
		{name: "tool_search_tool_bm25_20251119", input: `{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}`, wantType: ResponsesToolTypeToolSearch, wantToolSearch: true},

		// unrecognized types pass through unchanged
		{name: "function unchanged", input: `{"type":"function","name":"foo","strict":true}`, wantType: ResponsesToolTypeFunction},
		{name: "custom unchanged", input: `{"type":"custom","name":"bar"}`, wantType: ResponsesToolTypeCustom},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tool ResponsesTool
			err := Unmarshal([]byte(tt.input), &tool)
			require.NoError(t, err)
			assert.Equal(t, tt.wantType, tool.Type)

			if tt.wantWebSearch {
				assert.NotNil(t, tool.ResponsesToolWebSearch, "ResponsesToolWebSearch should be populated")
			}
			if tt.wantWebFetch {
				assert.NotNil(t, tool.ResponsesToolWebFetch, "ResponsesToolWebFetch should be populated")
			}
			if tt.wantComputer {
				assert.NotNil(t, tool.ResponsesToolComputerUsePreview, "ResponsesToolComputerUsePreview should be populated")
			}
			if tt.wantCodeInterp {
				assert.NotNil(t, tool.ResponsesToolCodeInterpreter, "ResponsesToolCodeInterpreter should be populated")
			}
			if tt.wantAdvisor {
				require.NotNil(t, tool.ResponsesToolAdvisor, "ResponsesToolAdvisor should be populated")
				assert.Equal(t, tt.wantModel, tool.ResponsesToolAdvisor.Model)
			}
			if tt.wantToolSearch {
				assert.NotNil(t, tool.ResponsesToolToolSearch, "ResponsesToolToolSearch should be populated")
			}
		})
	}
}

// TestChatTool_ServerToolNameRoundTrip is a diagnostic probe for the Bedrock
// managed-tool harness failures (`tools.0.<type>.name: Field required`). It feeds
// the exact request shapes the harness sends for Anthropic server tools through the
// real Unmarshal -> MarshalSorted round-trip and asserts the top-level `name`
// survives. If this fails, the name is dropped at the schemas layer (sonic /
// ChatTool.UnmarshalJSON / normalizeShape) and the fix belongs here for all providers.
func TestChatTool_ServerToolNameRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantType ChatToolType
		wantName string
	}{
		{"bash", `{"type":"bash_20250124","name":"bash"}`, "bash_20250124", "bash"},
		{"computer", `{"type":"computer_20251124","name":"computer","display_width_px":1280,"display_height_px":800}`, "computer_20251124", "computer"},
		{"text_editor", `{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}`, "text_editor_20250728", "str_replace_based_edit_tool"},
		{"memory", `{"type":"memory_20250818","name":"memory"}`, "memory_20250818", "memory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tool ChatTool
			require.NoError(t, Unmarshal([]byte(tc.input), &tool))
			assert.Equal(t, tc.wantType, tool.Type, "type should survive unmarshal")
			assert.Equal(t, tc.wantName, tool.Name, "name should survive unmarshal")

			out, err := MarshalSorted(tool)
			require.NoError(t, err)
			assert.Contains(t, string(out), `"name":"`+tc.wantName+`"`, "marshaled tool must carry name; got %s", string(out))
		})
	}
}

// TestDeepCopyChatTool_PreservesServerToolFields locks in the fix for the Bedrock
// managed-tool harness 400s (`tools.0.<type>.name: Field required`). The compat
// plugin clones requests via DeepCopyChatTool during its PreHook; the copier used
// to drop the top-level Name and every Anthropic server-tool variant field, so a
// {type:"bash_20250124", name:"bash"} tool reached Bedrock with no name. This
// asserts all server-tool fields survive the copy and that the copy is independent
// of the original (mutating the copy must not affect the source).
// The copy keeps an MCP tool's title, icons and output schema, and shares none of their memory.
func TestDeepCopyChatTool_PreservesMCPMetadata(t *testing.T) {
	original := ChatTool{
		Type:     ChatToolTypeFunction,
		Function: &ChatToolFunction{Name: "chart"},
		MCP:      &MCPToolMetadata{Title: "Chart", Icons: []mcp.Icon{{Src: "https://example.com/c.png"}}, OutputSchema: json.RawMessage(`{"type":"object"}`), HasParamHeaders: Ptr(true)},
	}
	copied := DeepCopyChatTool(original)
	if copied.MCP == nil || copied.MCP.Title != "Chart" || len(copied.MCP.Icons) != 1 || string(copied.MCP.OutputSchema) != `{"type":"object"}` || copied.MCP.HasParamHeaders == nil || !*copied.MCP.HasParamHeaders {
		t.Fatalf("metadata lost in copy: %+v", copied.MCP)
	}
	copied.MCP.Icons[0].Src = "changed"
	copied.MCP.OutputSchema[0] = '['
	*copied.MCP.HasParamHeaders = false
	if original.MCP.Icons[0].Src != "https://example.com/c.png" || original.MCP.OutputSchema[0] != '{' || !*original.MCP.HasParamHeaders {
		t.Fatal("copy shares memory with the original")
	}
}

func TestApplyToolDetails_BackfillsHasParamHeadersOnLegacyRecord(t *testing.T) {
	var details map[string]MCPToolDetails
	if err := json.Unmarshal([]byte(`{"srv-t":{"metadata":{"title":"Saved"}}}`), &details); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	tools := map[string]ChatTool{
		"srv-t": {
			Type: ChatToolTypeFunction,
			Function: &ChatToolFunction{
				Name: "t",
				Parameters: &ToolFunctionParameters{
					Type:       "object",
					Properties: OrderedMapFromMap(map[string]any{"action": map[string]any{"type": "string", "x-mcp-header": "Action"}}),
				},
			},
		},
	}
	ApplyToolDetails(tools, details)
	meta := tools["srv-t"].MCP
	if meta == nil || meta.HasParamHeaders == nil || !*meta.HasParamHeaders {
		t.Fatalf("expected HasParamHeaders=true after legacy restore, got %+v", meta)
	}
}

func TestDeepCopyChatTool_PreservesServerToolFields(t *testing.T) {
	original := ChatTool{
		Type:                "computer_20251124",
		Name:                "computer",
		DeferLoading:        Ptr(true),
		AllowedCallers:      []string{"direct", "code_execution_20250825"},
		EagerInputStreaming: Ptr(true),
		InputExamples: []ChatToolInputExample{
			{Input: json.RawMessage(`{"action":"screenshot"}`), Description: Ptr("take a screenshot")},
		},
		MaxUses:          Ptr(5),
		AllowedDomains:   []string{"example.com"},
		BlockedDomains:   []string{"evil.com"},
		UserLocation:     &ChatToolUserLocation{Type: Ptr("approximate"), City: Ptr("SF"), Region: Ptr("CA"), Country: Ptr("US"), Timezone: Ptr("America/Los_Angeles")},
		MaxContentTokens: Ptr(1000),
		Citations:        &ChatToolCitationsConfig{Enabled: Ptr(true)},
		UseCache:         Ptr(true),
		DisplayWidthPx:   Ptr(1280),
		DisplayHeightPx:  Ptr(800),
		DisplayNumber:    Ptr(1),
		EnableZoom:       Ptr(true),
		MaxCharacters:    Ptr(2000),
		MCPServerName:    "my-server",
		DefaultConfig:    &ChatMCPToolsetConfig{Enabled: Ptr(true), DeferLoading: Ptr(false)},
		Configs:          map[string]*ChatMCPToolsetConfig{"tool_a": {Enabled: Ptr(false)}},
	}

	c := DeepCopyChatTool(original)

	// Every server-tool field must survive the copy.
	assert.Equal(t, ChatToolType("computer_20251124"), c.Type)
	assert.Equal(t, "computer", c.Name)
	require.NotNil(t, c.DeferLoading)
	assert.True(t, *c.DeferLoading)
	assert.Equal(t, []string{"direct", "code_execution_20250825"}, c.AllowedCallers)
	require.NotNil(t, c.EagerInputStreaming)
	require.Len(t, c.InputExamples, 1)
	assert.JSONEq(t, `{"action":"screenshot"}`, string(c.InputExamples[0].Input))
	require.NotNil(t, c.MaxUses)
	assert.Equal(t, 5, *c.MaxUses)
	assert.Equal(t, []string{"example.com"}, c.AllowedDomains)
	assert.Equal(t, []string{"evil.com"}, c.BlockedDomains)
	require.NotNil(t, c.UserLocation)
	require.NotNil(t, c.UserLocation.City)
	assert.Equal(t, "SF", *c.UserLocation.City)
	require.NotNil(t, c.Citations)
	require.NotNil(t, c.Citations.Enabled)
	require.NotNil(t, c.MaxContentTokens)
	require.NotNil(t, c.UseCache)
	require.NotNil(t, c.DisplayWidthPx)
	assert.Equal(t, 1280, *c.DisplayWidthPx)
	require.NotNil(t, c.DisplayHeightPx)
	require.NotNil(t, c.DisplayNumber)
	require.NotNil(t, c.EnableZoom)
	require.NotNil(t, c.MaxCharacters)
	assert.Equal(t, "my-server", c.MCPServerName)
	require.NotNil(t, c.DefaultConfig)
	require.NotNil(t, c.DefaultConfig.Enabled)
	require.NotNil(t, c.Configs["tool_a"])
	require.NotNil(t, c.Configs["tool_a"].Enabled)

	// The copy must be independent: mutating it must not touch the original.
	*c.DisplayWidthPx = 9999
	c.AllowedDomains[0] = "mutated.com"
	*c.UserLocation.City = "NYC"
	c.Configs["tool_a"] = nil
	assert.Equal(t, 1280, *original.DisplayWidthPx, "original DisplayWidthPx must be unchanged")
	assert.Equal(t, "example.com", original.AllowedDomains[0], "original AllowedDomains must be unchanged")
	assert.Equal(t, "SF", *original.UserLocation.City, "original UserLocation.City must be unchanged")
	assert.NotNil(t, original.Configs["tool_a"], "original Configs entry must be unchanged")
}

// TestSonic_ChatTool_AnnotationsNeverSerialized verifies that MCPToolAnnotations
// (json:"-") are never included in the JSON payload sent to providers.
func TestSonic_ChatTool_AnnotationsNeverSerialized(t *testing.T) {
	readOnly := true
	destructive := false

	tool := ChatTool{
		Type: ChatToolTypeFunction,
		Function: &ChatToolFunction{
			Name:        "read_file",
			Description: Ptr("Reads a file from the filesystem"),
			Parameters: &ToolFunctionParameters{
				Type:       "object",
				Properties: NewOrderedMapFromPairs(KV("path", map[string]interface{}{"type": "string"})),
				Required:   []string{"path"},
			},
		},
		Annotations: &MCPToolAnnotations{
			Title:           "File Reader",
			ReadOnlyHint:    &readOnly,
			DestructiveHint: &destructive,
			IdempotentHint:  Ptr(true),
		},
	}

	output, err := Marshal(tool)
	require.NoError(t, err)

	s := string(output)

	// Annotations must be absent — json:"-" must suppress the entire field
	assert.NotContains(t, s, "annotations", "annotations field must not appear in provider payload")
	assert.NotContains(t, s, "readOnlyHint", "readOnlyHint must not appear in provider payload")
	assert.NotContains(t, s, "destructiveHint", "destructiveHint must not appear in provider payload")
	assert.NotContains(t, s, "idempotentHint", "idempotentHint must not appear in provider payload")
	assert.NotContains(t, s, "File Reader", "annotation title must not appear in provider payload")

	// The function definition itself must still be present
	assert.Contains(t, s, "read_file", "function name must be in payload")
	assert.Contains(t, s, "path", "parameter must be in payload")
}

// TestSonic_ChatTool_DeepCopy_AnnotationsPreserved verifies that DeepCopyChatTool
// correctly copies Annotations so they survive any clone-based flows.
func TestSonic_ChatTool_DeepCopy_AnnotationsPreserved(t *testing.T) {
	readOnly := true
	idempotent := false

	original := ChatTool{
		Type: ChatToolTypeFunction,
		Function: &ChatToolFunction{
			Name: "query_db",
		},
		Annotations: &MCPToolAnnotations{
			Title:          "DB Query",
			ReadOnlyHint:   &readOnly,
			IdempotentHint: &idempotent,
		},
	}

	copied := DeepCopyChatTool(original)

	require.NotNil(t, copied.Annotations)
	assert.Equal(t, "DB Query", copied.Annotations.Title)
	assert.Equal(t, true, *copied.Annotations.ReadOnlyHint)
	assert.Equal(t, false, *copied.Annotations.IdempotentHint)
	assert.Nil(t, copied.Annotations.DestructiveHint)
	assert.Nil(t, copied.Annotations.OpenWorldHint)

	// Verify it's a true deep copy — mutations don't bleed back
	*original.Annotations.ReadOnlyHint = false
	assert.True(t, *copied.Annotations.ReadOnlyHint, "copy must not share pointer with original")
}

// TestSonic_ChatTool_DeepCopy_NilAnnotationsStaysNil verifies that a tool
// without annotations deep-copies cleanly with Annotations remaining nil.
func TestSonic_ChatTool_DeepCopy_NilAnnotationsStaysNil(t *testing.T) {
	original := ChatTool{
		Type:     ChatToolTypeFunction,
		Function: &ChatToolFunction{Name: "plain_tool"},
	}

	copied := DeepCopyChatTool(original)

	assert.Nil(t, copied.Annotations, "Annotations should stay nil when original has none")
}

func TestSonic_ChatTool_DeepCopy_PreservesFullParameterSchema(t *testing.T) {
	ref := "#/$defs/Preferences"
	minItems := int64(1)
	nullable := true
	original := ChatTool{
		Type: ChatToolTypeFunction,
		Function: &ChatToolFunction{
			Name: "suggest_time",
			Parameters: &ToolFunctionParameters{
				Type: "object",
				Properties: NewOrderedMapFromPairs(
					KV("preferences", NewOrderedMapFromPairs(KV("$ref", ref))),
				),
				Required: []string{"preferences"},
				Defs: NewOrderedMapFromPairs(
					KV("Preferences", NewOrderedMapFromPairs(
						KV("type", "object"),
						KV("properties", NewOrderedMapFromPairs(
							KV("startHour", NewOrderedMapFromPairs(KV("type", "string"))),
						)),
					)),
				),
				Ref:      &ref,
				Items:    NewOrderedMapFromPairs(KV("type", "string")),
				MinItems: &minItems,
				AnyOf: []OrderedMap{
					*NewOrderedMapFromPairs(KV("type", "string")),
				},
				Nullable: &nullable,
			},
		},
	}

	copied := DeepCopyChatTool(original)

	require.NotNil(t, copied.Function)
	require.NotNil(t, copied.Function.Parameters)
	data, err := Marshal(copied.Function.Parameters)
	require.NoError(t, err)
	s := string(data)
	assert.Contains(t, s, `"$defs"`)
	assert.Contains(t, s, `"Preferences"`)
	assert.Contains(t, s, `"$ref":"#/$defs/Preferences"`)
	assert.Contains(t, s, `"items"`)
	assert.Contains(t, s, `"anyOf"`)
	assert.Contains(t, s, `"nullable":true`)

	copied.Function.Parameters.Defs.Set("Mutated", map[string]any{"type": "object"})
	_, exists := original.Function.Parameters.Defs.Get("Mutated")
	assert.False(t, exists, "copy must not share $defs map with original")
}

func TestSonic_ToolFunctionParameters_DeepCopy_KeyOrderIndependent(t *testing.T) {
	var original ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{"$defs":{"Preferences":{"type":"object"}},"type":"object","properties":{"preferences":{"$ref":"#/$defs/Preferences"}}}`), &original))
	require.NotEmpty(t, original.keyOrder.keys)

	copied := DeepCopyToolFunctionParameters(&original)
	require.NotNil(t, copied)
	require.Equal(t, original.keyOrder.keys, copied.keyOrder.keys)

	original.keyOrder.keys[0] = "mutated"

	assert.NotEqual(t, original.keyOrder.keys[0], copied.keyOrder.keys[0], "copy must not share JSONKeyOrder.keys backing array")
	assert.Equal(t, "$defs", copied.keyOrder.keys[0])
}

func TestSonic_ToolFunctionParameters_DeepCopy_PreservesExplicitEmptyRequired(t *testing.T) {
	copied := DeepCopyToolFunctionParameters(&ToolFunctionParameters{Type: "object", Required: []string{}})

	require.NotNil(t, copied)
	assert.NotNil(t, copied.Required, "an explicit empty required must stay distinct from an absent one")
	assert.Empty(t, copied.Required)
}

// --- ToolFunctionParameters required: nil vs [] ---
// Strict zero-argument tools need required: [] on the wire, so an explicit empty
// slice is emitted while a nil one stays omitted.

func TestSonic_ToolFunctionParameters_ProgrammaticEmptyRequiredKeepsSchemaOrder(t *testing.T) {
	params := ToolFunctionParameters{
		Type:                 "object",
		Required:             []string{},
		AdditionalProperties: &AdditionalPropertiesStruct{AdditionalPropertiesBool: Ptr(false)},
	}

	out, err := MarshalSorted(params)
	require.NoError(t, err)
	assert.Equal(t, `{"type":"object","properties":{},"required":[],"additionalProperties":false}`, string(out))
}

func TestSonic_ToolFunctionParameters_NilRequiredStaysOmitted(t *testing.T) {
	var params ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{"type":"object","properties":{}}`), &params))
	require.Nil(t, params.Required)

	out, err := MarshalSorted(params)
	require.NoError(t, err)
	assert.Equal(t, `{"type":"object","properties":{}}`, string(out))
}

func TestSonic_ToolFunctionParameters_NormalizedPreservesEmptyRequired(t *testing.T) {
	var params ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{"additionalProperties":false,"required":[],"properties":{},"type":"object"}`), &params))

	out, err := MarshalSorted(params.Normalized())
	require.NoError(t, err)
	assert.Equal(t, `{"type":"object","properties":{},"required":[],"additionalProperties":false}`, string(out))
}

// An explicit raw {} must not swallow a required list set after decoding, which
// is what the Anthropic, Bedrock and Gemini converters do.
func TestSonic_ToolFunctionParameters_ExplicitEmptyObjectKeepsLaterRequired(t *testing.T) {
	var params ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{}`), &params))
	params.Required = []string{"x"}

	out, err := MarshalSorted(params)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"required":["x"]`)
}

func TestSonic_ToolFunctionParameters_ExplicitEmptyObjectStaysEmpty(t *testing.T) {
	var params ToolFunctionParameters
	require.NoError(t, Unmarshal([]byte(`{}`), &params))

	out, err := MarshalSorted(params)
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(out))
}

// --- ChatPromptTokensDetails / ResponsesResponseInputTokens cached_tokens ---
// Per the OpenAI spec, cached_tokens counts prompt tokens read from the cache. Cache
// writes must not be folded in, or spec consumers price cache writes as cache reads.

func TestSonic_ChatPromptTokensDetails_CachedTokensExcludesWrites(t *testing.T) {
	// Fresh-cache turn: write only, no read. cached_tokens must stay 0.
	out, err := Marshal(ChatPromptTokensDetails{CachedWriteTokens: 9106})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, float64(0), m["cached_tokens"])
	assert.Equal(t, float64(9106), m["cached_write_tokens"])
	assert.Equal(t, float64(9106), m["cache_write_tokens"]) // OpenAI SDK reads this name

	// Cache-hit turn with a concurrent write: cached_tokens must equal reads only.
	out, err = Marshal(ChatPromptTokensDetails{CachedReadTokens: 500, CachedWriteTokens: 100})
	require.NoError(t, err)
	m = nil
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, float64(500), m["cached_tokens"])
	assert.Equal(t, float64(500), m["cached_read_tokens"])
	assert.Equal(t, float64(100), m["cached_write_tokens"])
	assert.Equal(t, float64(100), m["cache_write_tokens"])
}

func TestSonic_ChatPromptTokensDetails_CachedTokensRoundTrip(t *testing.T) {
	// Round-trip must preserve the read/write split; the bare cached_tokens fallback
	// in UnmarshalJSON only applies when the split fields are absent.
	in := ChatPromptTokensDetails{CachedReadTokens: 500, CachedWriteTokens: 100}
	out, err := Marshal(in)
	require.NoError(t, err)
	var back ChatPromptTokensDetails
	require.NoError(t, Unmarshal(out, &back))
	assert.Equal(t, in.CachedReadTokens, back.CachedReadTokens)
	assert.Equal(t, in.CachedWriteTokens, back.CachedWriteTokens)

	// OpenAI-spec providers send only cached_tokens; it maps to reads.
	var d ChatPromptTokensDetails
	require.NoError(t, Unmarshal([]byte(`{"cached_tokens":42}`), &d))
	assert.Equal(t, 42, d.CachedReadTokens)
	assert.Equal(t, 0, d.CachedWriteTokens)
}

func TestSonic_ResponsesResponseInputTokens_CachedTokensExcludesWrites(t *testing.T) {
	// Fresh-cache turn: write only, no read. cached_tokens must stay 0.
	out, err := Marshal(ResponsesResponseInputTokens{CachedWriteTokens: 9106})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, float64(0), m["cached_tokens"])
	assert.Equal(t, float64(9106), m["cached_write_tokens"])
	assert.Equal(t, float64(9106), m["cache_write_tokens"]) // OpenAI SDK reads this name

	// Cache-hit turn with a concurrent write: cached_tokens must equal reads only.
	out, err = Marshal(ResponsesResponseInputTokens{CachedReadTokens: 500, CachedWriteTokens: 100})
	require.NoError(t, err)
	m = nil
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, float64(500), m["cached_tokens"])
	assert.Equal(t, float64(500), m["cached_read_tokens"])
	assert.Equal(t, float64(100), m["cached_write_tokens"])
	assert.Equal(t, float64(100), m["cache_write_tokens"])
}

func TestSonic_ResponsesResponseInputTokens_CachedTokensRoundTrip(t *testing.T) {
	in := ResponsesResponseInputTokens{CachedReadTokens: 500, CachedWriteTokens: 100}
	out, err := Marshal(in)
	require.NoError(t, err)
	var back ResponsesResponseInputTokens
	require.NoError(t, Unmarshal(out, &back))
	assert.Equal(t, in.CachedReadTokens, back.CachedReadTokens)
	assert.Equal(t, in.CachedWriteTokens, back.CachedWriteTokens)

	var d ResponsesResponseInputTokens
	require.NoError(t, Unmarshal([]byte(`{"cached_tokens":42}`), &d))
	assert.Equal(t, 42, d.CachedReadTokens)
	assert.Equal(t, 0, d.CachedWriteTokens)
}

// OpenAI's Responses API reports cache writes under cache_write_tokens (distinct
// from Bifrost's cached_write_tokens); it must map into CachedWriteTokens.
func TestSonic_ResponsesResponseInputTokens_OpenAICacheWriteTokensAlias(t *testing.T) {
	// Fresh-cache Responses turn: OpenAI sends cache_write_tokens with cached_tokens:0.
	var d ResponsesResponseInputTokens
	require.NoError(t, Unmarshal([]byte(`{"cached_tokens":0,"cache_write_tokens":28003}`), &d))
	assert.Equal(t, 28003, d.CachedWriteTokens)
	assert.Equal(t, 0, d.CachedReadTokens)

	// Bifrost's own cached_write_tokens takes precedence when both are present.
	var d2 ResponsesResponseInputTokens
	require.NoError(t, Unmarshal([]byte(`{"cached_write_tokens":100,"cache_write_tokens":28003}`), &d2))
	assert.Equal(t, 100, d2.CachedWriteTokens)
}

func TestSonic_ChatPromptTokensDetails_OpenAICacheWriteTokensAlias(t *testing.T) {
	var d ChatPromptTokensDetails
	require.NoError(t, Unmarshal([]byte(`{"cached_tokens":0,"cache_write_tokens":28003}`), &d))
	assert.Equal(t, 28003, d.CachedWriteTokens)
	assert.Equal(t, 0, d.CachedReadTokens)

	var d2 ChatPromptTokensDetails
	require.NoError(t, Unmarshal([]byte(`{"cached_write_tokens":100,"cache_write_tokens":28003}`), &d2))
	assert.Equal(t, 100, d2.CachedWriteTokens)
}

// --- prompt_cache_options / prompt_cache_breakpoint (OpenAI gpt-5.6+) ---

// prewarm, comparison_response_id and background_options survive a decode/encode on
// every type a request or response passes through.
func TestSonic_PrewarmAndBackgroundOptions_RoundTrip(t *testing.T) {
	const opts = `{"prewarm":true,"comparison_response_id":"resp_1","ttl":"12h"}`
	for name, v := range map[string]any{
		"responses params": &ResponsesParameters{},
		"chat params":      &ChatParameters{},
		"response echo":    &BifrostResponsesResponse{},
	} {
		require.NoError(t, Unmarshal([]byte(`{"prompt_cache_options":`+opts+`}`), v), name)
		out, err := Marshal(v)
		require.NoError(t, err, name)
		assert.JSONEq(t, opts, gjson.GetBytes(out, "prompt_cache_options").Raw, name)
	}

	const bg = `{"completion_window":"8h","continuation_id":"run-1"}`
	var params ResponsesParameters
	require.NoError(t, Unmarshal([]byte(`{"background_options":`+bg+`}`), &params))
	out, err := Marshal(params)
	require.NoError(t, err)
	assert.JSONEq(t, bg, gjson.GetBytes(out, "background_options").Raw)
}

func TestSonic_PromptCacheOptions_RoundTrip(t *testing.T) {
	mode := "explicit"
	ttl := "30m"

	// Responses request params serialize the object to the wire.
	out, err := Marshal(ResponsesParameters{PromptCacheOptions: &PromptCacheOptions{Mode: &mode, TTL: &ttl}})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(out, &m))
	pco, ok := m["prompt_cache_options"].(map[string]any)
	require.True(t, ok, "prompt_cache_options must serialize on ResponsesParameters")
	assert.Equal(t, "explicit", pco["mode"])
	assert.Equal(t, "30m", pco["ttl"])

	// Chat request params round-trip (through ChatParameters' custom unmarshaler).
	out, err = Marshal(ChatParameters{PromptCacheOptions: &PromptCacheOptions{Mode: &mode, TTL: &ttl}})
	require.NoError(t, err)
	var cp ChatParameters
	require.NoError(t, Unmarshal(out, &cp))
	require.NotNil(t, cp.PromptCacheOptions)
	assert.Equal(t, "explicit", *cp.PromptCacheOptions.Mode)
	assert.Equal(t, "30m", *cp.PromptCacheOptions.TTL)

	// Response echo: OpenAI returns prompt_cache_options on the response object.
	var resp BifrostResponsesResponse
	require.NoError(t, Unmarshal([]byte(`{"prompt_cache_options":{"mode":"implicit","ttl":"30m"}}`), &resp))
	require.NotNil(t, resp.PromptCacheOptions)
	assert.Equal(t, "implicit", *resp.PromptCacheOptions.Mode)
	assert.Equal(t, "30m", *resp.PromptCacheOptions.TTL)
}

func TestSonic_PromptCacheBreakpoint_RoundTrip(t *testing.T) {
	mode := "explicit"

	// Responses content block serializes the breakpoint to the wire.
	out, err := Marshal(ResponsesMessageContentBlock{
		Type:                  ResponsesInputMessageContentBlockTypeText,
		PromptCacheBreakpoint: &PromptCacheBreakpoint{Mode: &mode},
	})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(out, &m))
	bp, ok := m["prompt_cache_breakpoint"].(map[string]any)
	require.True(t, ok, "prompt_cache_breakpoint must serialize on ResponsesMessageContentBlock")
	assert.Equal(t, "explicit", bp["mode"])

	// Chat content block round-trips through its custom unmarshaler.
	out, err = Marshal(ChatContentBlock{
		Type:                  ChatContentBlockTypeText,
		PromptCacheBreakpoint: &PromptCacheBreakpoint{Mode: &mode},
	})
	require.NoError(t, err)
	var cb ChatContentBlock
	require.NoError(t, Unmarshal(out, &cb))
	require.NotNil(t, cb.PromptCacheBreakpoint)
	assert.Equal(t, "explicit", *cb.PromptCacheBreakpoint.Mode)
}

// prompt_cache_breakpoint.ttl ("30m" or "12h", OpenAI gpt-5.6+) must survive both
// content block types; dropping it silently downgrades a 12h breakpoint to 30m.
func TestSonic_PromptCacheBreakpoint_TTLRoundTrip(t *testing.T) {
	var rb ResponsesMessageContentBlock
	require.NoError(t, Unmarshal([]byte(`{"type":"input_text","text":"x","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}`), &rb))
	require.NotNil(t, rb.PromptCacheBreakpoint)
	require.NotNil(t, rb.PromptCacheBreakpoint.TTL)
	assert.Equal(t, "12h", *rb.PromptCacheBreakpoint.TTL)
	out, err := Marshal(rb)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"ttl":"12h"`)

	var cb ChatContentBlock
	require.NoError(t, Unmarshal([]byte(`{"type":"text","text":"x","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}`), &cb))
	require.NotNil(t, cb.PromptCacheBreakpoint)
	require.NotNil(t, cb.PromptCacheBreakpoint.TTL)
	assert.Equal(t, "12h", *cb.PromptCacheBreakpoint.TTL)
	out, err = Marshal(cb)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"ttl":"12h"`)
}

// OpenAI gpt-5.6+ Responses usage splits cache writes by lifetime under
// cache_write_tokens_details; the split must be parsed (12h writes bill at 2.5x
// input, 30m at 1.25x) and re-emitted in OpenAI's shape for SDK clients.
func TestSonic_InputTokens_CacheWriteTokensDetailsTTL(t *testing.T) {
	const wire = `{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}`

	var rd ResponsesResponseInputTokens
	require.NoError(t, Unmarshal([]byte(wire), &rd))
	assert.Equal(t, 4000, rd.CachedReadTokens)
	assert.Equal(t, 7000, rd.CachedWriteTokens)
	require.NotNil(t, rd.CachedWriteTokenDetails)
	assert.Equal(t, 3000, rd.CachedWriteTokenDetails.CachedWriteTokens30m)
	assert.Equal(t, 4000, rd.CachedWriteTokenDetails.CachedWriteTokens12h)
	out, err := Marshal(rd)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}`)

	// Anthropic-sourced 5m/1h writes must not be relabelled as OpenAI lifetimes.
	out, err = Marshal(ResponsesResponseInputTokens{CachedWriteTokens: 10, CachedWriteTokenDetails: &ChatCachedWriteTokenDetails{CachedWriteTokens5m: 4, CachedWriteTokens1h: 6}})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "cache_write_tokens_details")

	// Chat Completions never reports the split, so the chat shape carries only the
	// native buckets (what pricing reads after Responses usage is converted).
	cd := ChatPromptTokensDetails{CachedWriteTokens: 7000, CachedWriteTokenDetails: rd.CachedWriteTokenDetails}
	out, err = Marshal(cd)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "cache_write_tokens_details")
	var back ChatPromptTokensDetails
	require.NoError(t, Unmarshal(out, &back))
	require.NotNil(t, back.CachedWriteTokenDetails)
	assert.Equal(t, 4000, back.CachedWriteTokenDetails.CachedWriteTokens12h)

	// Usage merge (multi-turn agent loops, fallbacks) sums the new buckets.
	sum := MergeBifrostLLMUsage(&BifrostLLMUsage{PromptTokensDetails: &cd}, &BifrostLLMUsage{PromptTokensDetails: &cd})
	require.NotNil(t, sum.PromptTokensDetails.CachedWriteTokenDetails)
	assert.Equal(t, 8000, sum.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens12h)
	assert.Equal(t, 6000, sum.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens30m)
}

// All four lifetime buckets render, so they visibly sum to cached_write_tokens.
func TestSonic_ChatCachedWriteTokenDetails_AllBucketsRendered(t *testing.T) {
	out, err := Marshal(ChatCachedWriteTokenDetails{CachedWriteTokens12h: 5})
	require.NoError(t, err)
	assert.JSONEq(t, `{"cached_write_tokens_5m":0,"cached_write_tokens_1h":0,"cached_write_tokens_30m":0,"cached_write_tokens_12h":5}`, string(out))
}

// A native Responses stream's response.completed event carries the full response
// object; prompt_cache_options and cache_write_tokens usage must survive parsing.
func TestSonic_ResponsesStreamCompleted_CapturesPromptCacheAndCacheWrite(t *testing.T) {
	event := `{
		"type": "response.completed",
		"sequence_number": 42,
		"response": {
			"id": "resp_1",
			"object": "response",
			"prompt_cache_options": {"mode": "implicit", "ttl": "30m"},
			"usage": {
				"input_tokens": 2006,
				"input_tokens_details": {"cached_tokens": 1920, "cache_write_tokens": 80},
				"output_tokens": 300,
				"total_tokens": 2306
			}
		}
	}`
	var stream BifrostResponsesStreamResponse
	require.NoError(t, Unmarshal([]byte(event), &stream))
	require.NotNil(t, stream.Response)
	require.NotNil(t, stream.Response.PromptCacheOptions)
	assert.Equal(t, "implicit", *stream.Response.PromptCacheOptions.Mode)
	assert.Equal(t, "30m", *stream.Response.PromptCacheOptions.TTL)
	require.NotNil(t, stream.Response.Usage)
	require.NotNil(t, stream.Response.Usage.InputTokensDetails)
	assert.Equal(t, 80, stream.Response.Usage.InputTokensDetails.CachedWriteTokens)
	assert.Equal(t, 1920, stream.Response.Usage.InputTokensDetails.CachedReadTokens)
}

func TestEmbeddingData_EncodingFormatSurvivesRoundTrip(t *testing.T) {
	// A JSON number array decodes as []float64 on the first attempt, so without the
	// encoding label an int8 or int32 representation would silently come back as
	// floats on any store-and-replay path.
	tests := []struct {
		name   string
		data   EmbeddingData
		assert func(t *testing.T, got EmbeddingData)
	}{
		{
			name: "binary stays int8",
			data: EmbeddingData{Object: "embedding", Embedding: EmbeddingStruct{EmbeddingInt8Array: []int8{1, 0, -1}}, EncodingFormat: EmbeddingEncodingBinary},
			assert: func(t *testing.T, got EmbeddingData) {
				assert.Equal(t, []int8{1, 0, -1}, got.Embedding.EmbeddingInt8Array)
				assert.Nil(t, got.Embedding.EmbeddingArray)
			},
		},
		{
			name: "ubinary stays int32",
			data: EmbeddingData{Object: "embedding", Embedding: EmbeddingStruct{EmbeddingInt32Array: []int32{1, 255}}, EncodingFormat: EmbeddingEncodingUbinary},
			assert: func(t *testing.T, got EmbeddingData) {
				assert.Equal(t, []int32{1, 255}, got.Embedding.EmbeddingInt32Array)
				assert.Nil(t, got.Embedding.EmbeddingArray)
			},
		},
		{
			name: "float stays float64",
			data: EmbeddingData{Object: "embedding", Embedding: EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}}, EncodingFormat: EmbeddingEncodingFloat},
			assert: func(t *testing.T, got EmbeddingData) {
				assert.Equal(t, []float64{0.25, 0.75}, got.Embedding.EmbeddingArray)
			},
		},
		{
			name: "unlabelled entry is unchanged",
			data: EmbeddingData{Object: "embedding", Embedding: EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}}},
			assert: func(t *testing.T, got EmbeddingData) {
				assert.Empty(t, got.EncodingFormat)
				assert.Equal(t, []float64{0.25, 0.75}, got.Embedding.EmbeddingArray)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serialized, err := json.Marshal(test.data)
			require.NoError(t, err)

			var got EmbeddingData
			require.NoError(t, json.Unmarshal(serialized, &got))
			assert.Equal(t, test.data.EncodingFormat, got.EncodingFormat)
			assert.Equal(t, "embedding", got.Object)
			test.assert(t, got)
		})
	}
}

func TestDeepCopyChatMessagePreservesGuardContent(t *testing.T) {
	text := "What is the capital of France?"
	original := ChatMessage{
		Role: ChatMessageRoleUser,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
			Type:         ChatContentBlockTypeText,
			Text:         &text,
			GuardContent: &GuardContent{Qualifiers: []string{"query"}},
		}}},
	}
	copied := DeepCopyChatMessage(original)
	got := copied.Content.ContentBlocks[0].GuardContent
	if got == nil {
		t.Fatal("deep copy dropped the guard marker")
	}
	if got == original.Content.ContentBlocks[0].GuardContent {
		t.Error("copy aliases the original guard marker struct")
	}
	got.Qualifiers[0] = "grounding_source"
	if original.Content.ContentBlocks[0].GuardContent.Qualifiers[0] != "query" {
		t.Error("copy shares the qualifiers backing array with the original")
	}
}

// TestDeepCopyChatMessagePreservesCacheAndCitationFields verifies that DeepCopyChatMessage
// faithfully copies CacheControl, Citations, PromptCacheBreakpoint, and CachePoint without pointer aliasing.
func TestDeepCopyChatMessagePreservesCacheAndCitationFields(t *testing.T) {
	text := "hello world"
	ttl := "1h"
	scope := "user"
	enabled := true
	mode := "explicit"
	cachePointType := "default"
	cachePointTTL := "1h"

	original := ChatMessage{
		Role: ChatMessageRoleUser,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
			Type:                  ChatContentBlockTypeText,
			Text:                  &text,
			CacheControl:          &CacheControl{Type: CacheControlTypeEphemeral, TTL: &ttl, Scope: &scope},
			Citations:             &Citations{Enabled: &enabled},
			PromptCacheBreakpoint: &PromptCacheBreakpoint{Mode: &mode},
			CachePoint:            &CachePoint{Type: cachePointType, TTL: &cachePointTTL},
		}}},
	}

	copied := DeepCopyChatMessage(original)
	origBlock := original.Content.ContentBlocks[0]
	copiedBlock := copied.Content.ContentBlocks[0]

	// 1. Verify CacheControl preserved and isolated
	if copiedBlock.CacheControl == nil {
		t.Fatal("deep copy dropped CacheControl")
	}
	if copiedBlock.CacheControl == origBlock.CacheControl {
		t.Error("copy aliases original CacheControl struct")
	}
	if copiedBlock.CacheControl.Type != origBlock.CacheControl.Type {
		t.Errorf("CacheControl.Type = %v, want %v", copiedBlock.CacheControl.Type, origBlock.CacheControl.Type)
	}
	if copiedBlock.CacheControl.TTL == nil || *copiedBlock.CacheControl.TTL != "1h" {
		t.Errorf("CacheControl.TTL = %v, want '1h'", copiedBlock.CacheControl.TTL)
	}
	if copiedBlock.CacheControl.TTL == origBlock.CacheControl.TTL {
		t.Error("copy aliases original CacheControl.TTL pointer")
	}
	if copiedBlock.CacheControl.Scope == nil || *copiedBlock.CacheControl.Scope != "user" {
		t.Errorf("CacheControl.Scope = %v, want 'user'", copiedBlock.CacheControl.Scope)
	}
	if copiedBlock.CacheControl.Scope == origBlock.CacheControl.Scope {
		t.Error("copy aliases original CacheControl.Scope pointer")
	}

	// 2. Verify Citations preserved and isolated
	if copiedBlock.Citations == nil {
		t.Fatal("deep copy dropped Citations")
	}
	if copiedBlock.Citations == origBlock.Citations {
		t.Error("copy aliases original Citations struct")
	}
	if copiedBlock.Citations.Enabled == nil || *copiedBlock.Citations.Enabled != true {
		t.Errorf("Citations.Enabled = %v, want true", copiedBlock.Citations.Enabled)
	}
	if copiedBlock.Citations.Enabled == origBlock.Citations.Enabled {
		t.Error("copy aliases original Citations.Enabled pointer")
	}

	// 3. Verify PromptCacheBreakpoint preserved and isolated
	if copiedBlock.PromptCacheBreakpoint == nil {
		t.Fatal("deep copy dropped PromptCacheBreakpoint")
	}
	if copiedBlock.PromptCacheBreakpoint == origBlock.PromptCacheBreakpoint {
		t.Error("copy aliases original PromptCacheBreakpoint struct")
	}
	if copiedBlock.PromptCacheBreakpoint.Mode == nil || *copiedBlock.PromptCacheBreakpoint.Mode != "explicit" {
		t.Errorf("PromptCacheBreakpoint.Mode = %v, want 'explicit'", copiedBlock.PromptCacheBreakpoint.Mode)
	}
	if copiedBlock.PromptCacheBreakpoint.Mode == origBlock.PromptCacheBreakpoint.Mode {
		t.Error("copy aliases original PromptCacheBreakpoint.Mode pointer")
	}

	// 4. Verify CachePoint preserved and isolated
	if copiedBlock.CachePoint == nil {
		t.Fatal("deep copy dropped CachePoint")
	}
	if copiedBlock.CachePoint == origBlock.CachePoint {
		t.Error("copy aliases original CachePoint struct")
	}
	if copiedBlock.CachePoint.Type != "default" {
		t.Errorf("CachePoint.Type = %v, want 'default'", copiedBlock.CachePoint.Type)
	}
	if copiedBlock.CachePoint.TTL == nil || *copiedBlock.CachePoint.TTL != "1h" {
		t.Errorf("CachePoint.TTL = %v, want '1h'", copiedBlock.CachePoint.TTL)
	}
	if copiedBlock.CachePoint.TTL == origBlock.CachePoint.TTL {
		t.Error("copy aliases original CachePoint.TTL pointer")
	}

	// 5. Test mutation isolation
	*copiedBlock.CacheControl.TTL = "5m"
	*copiedBlock.CacheControl.Scope = "global"
	*copiedBlock.Citations.Enabled = false
	*copiedBlock.PromptCacheBreakpoint.Mode = "auto"
	copiedBlock.CachePoint.Type = "custom"
	*copiedBlock.CachePoint.TTL = "5m"

	if *origBlock.CacheControl.TTL != "1h" || *origBlock.CacheControl.Scope != "user" {
		t.Error("mutating copied CacheControl affected original")
	}
	if *origBlock.Citations.Enabled != true {
		t.Error("mutating copied Citations affected original")
	}
	if *origBlock.PromptCacheBreakpoint.Mode != "explicit" {
		t.Error("mutating copied PromptCacheBreakpoint affected original")
	}
	if origBlock.CachePoint.Type != "default" || *origBlock.CachePoint.TTL != "1h" {
		t.Error("mutating copied CachePoint affected original")
	}
}

// TestDeepCopyChatMessageHandlesNilAndEmptyCacheFields tests deep copying with nil, empty, and isolated metadata fields.
func TestDeepCopyChatMessageHandlesNilAndEmptyCacheFields(t *testing.T) {
	// 1. All fields nil
	text := "plain text"
	msgNil := ChatMessage{
		Role: ChatMessageRoleUser,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
			Type: ChatContentBlockTypeText,
			Text: &text,
		}}},
	}
	copiedNil := DeepCopyChatMessage(msgNil)
	bNil := copiedNil.Content.ContentBlocks[0]
	if bNil.CacheControl != nil || bNil.Citations != nil || bNil.PromptCacheBreakpoint != nil || bNil.CachePoint != nil {
		t.Errorf("nil fields became non-nil on copy: cc=%v cit=%v pcb=%v cp=%v",
			bNil.CacheControl, bNil.Citations, bNil.PromptCacheBreakpoint, bNil.CachePoint)
	}

	// 2. Empty non-nil structs
	msgEmpty := ChatMessage{
		Role: ChatMessageRoleUser,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
			Type:                  ChatContentBlockTypeText,
			Text:                  &text,
			CacheControl:          &CacheControl{},
			Citations:             &Citations{},
			PromptCacheBreakpoint: &PromptCacheBreakpoint{},
			CachePoint:            &CachePoint{},
		}}},
	}
	copiedEmpty := DeepCopyChatMessage(msgEmpty)
	bEmpty := copiedEmpty.Content.ContentBlocks[0]
	if bEmpty.CacheControl == nil || bEmpty.Citations == nil || bEmpty.PromptCacheBreakpoint == nil || bEmpty.CachePoint == nil {
		t.Errorf("empty struct fields became nil on copy: cc=%v cit=%v pcb=%v cp=%v",
			bEmpty.CacheControl, bEmpty.Citations, bEmpty.PromptCacheBreakpoint, bEmpty.CachePoint)
	}

	// 3. Individual isolated fields (table-driven)
	enabledTrue := true
	enabledFalse := false
	ttl := "1h"
	scope := "global"
	mode := "explicit"

	tests := []struct {
		name     string
		input    ChatContentBlock
		validate func(t *testing.T, orig, copy ChatContentBlock)
	}{
		{
			name: "CacheControl only",
			input: ChatContentBlock{
				Type:         ChatContentBlockTypeText,
				Text:         &text,
				CacheControl: &CacheControl{Type: CacheControlTypeEphemeral, TTL: &ttl, Scope: &scope},
			},
			validate: func(t *testing.T, orig, copy ChatContentBlock) {
				if copy.CacheControl == nil {
					t.Fatal("CacheControl is nil")
				}
				if copy.CacheControl == orig.CacheControl {
					t.Error("CacheControl struct aliased")
				}
				if copy.CacheControl.Type != orig.CacheControl.Type || *copy.CacheControl.TTL != *orig.CacheControl.TTL || *copy.CacheControl.Scope != *orig.CacheControl.Scope {
					t.Errorf("CacheControl value mismatch: got %+v, want %+v", copy.CacheControl, orig.CacheControl)
				}
				if copy.Citations != nil || copy.PromptCacheBreakpoint != nil || copy.CachePoint != nil {
					t.Errorf("other fields non-nil: cit=%v pcb=%v cp=%v", copy.Citations, copy.PromptCacheBreakpoint, copy.CachePoint)
				}
			},
		},
		{
			name: "Citations enabled true only",
			input: ChatContentBlock{
				Type:      ChatContentBlockTypeText,
				Text:      &text,
				Citations: &Citations{Enabled: &enabledTrue},
			},
			validate: func(t *testing.T, orig, copy ChatContentBlock) {
				if copy.Citations == nil {
					t.Fatal("Citations is nil")
				}
				if copy.Citations == orig.Citations {
					t.Error("Citations struct aliased")
				}
				if copy.Citations.Enabled == nil || *copy.Citations.Enabled != true {
					t.Errorf("Citations.Enabled = %v, want true", copy.Citations.Enabled)
				}
				if copy.CacheControl != nil || copy.PromptCacheBreakpoint != nil || copy.CachePoint != nil {
					t.Errorf("other fields non-nil: cc=%v pcb=%v cp=%v", copy.CacheControl, copy.PromptCacheBreakpoint, copy.CachePoint)
				}
			},
		},
		{
			name: "Citations enabled false only",
			input: ChatContentBlock{
				Type:      ChatContentBlockTypeText,
				Text:      &text,
				Citations: &Citations{Enabled: &enabledFalse},
			},
			validate: func(t *testing.T, orig, copy ChatContentBlock) {
				if copy.Citations == nil {
					t.Fatal("Citations is nil")
				}
				if copy.Citations == orig.Citations {
					t.Error("Citations struct aliased")
				}
				if copy.Citations.Enabled == nil || *copy.Citations.Enabled != false {
					t.Errorf("Citations.Enabled = %v, want false", copy.Citations.Enabled)
				}
				if copy.CacheControl != nil || copy.PromptCacheBreakpoint != nil || copy.CachePoint != nil {
					t.Errorf("other fields non-nil: cc=%v pcb=%v cp=%v", copy.CacheControl, copy.PromptCacheBreakpoint, copy.CachePoint)
				}
			},
		},
		{
			name: "PromptCacheBreakpoint only",
			input: ChatContentBlock{
				Type:                  ChatContentBlockTypeText,
				Text:                  &text,
				PromptCacheBreakpoint: &PromptCacheBreakpoint{Mode: &mode},
			},
			validate: func(t *testing.T, orig, copy ChatContentBlock) {
				if copy.PromptCacheBreakpoint == nil {
					t.Fatal("PromptCacheBreakpoint is nil")
				}
				if copy.PromptCacheBreakpoint == orig.PromptCacheBreakpoint {
					t.Error("PromptCacheBreakpoint struct aliased")
				}
				if copy.PromptCacheBreakpoint.Mode == nil || *copy.PromptCacheBreakpoint.Mode != "explicit" {
					t.Errorf("PromptCacheBreakpoint.Mode = %v, want 'explicit'", copy.PromptCacheBreakpoint.Mode)
				}
				if copy.CacheControl != nil || copy.Citations != nil || copy.CachePoint != nil {
					t.Errorf("other fields non-nil: cc=%v cit=%v cp=%v", copy.CacheControl, copy.Citations, copy.CachePoint)
				}
			},
		},
		{
			name: "CachePoint only",
			input: ChatContentBlock{
				Type:       ChatContentBlockTypeText,
				Text:       &text,
				CachePoint: &CachePoint{Type: "default", TTL: &ttl},
			},
			validate: func(t *testing.T, orig, copy ChatContentBlock) {
				if copy.CachePoint == nil {
					t.Fatal("CachePoint is nil")
				}
				if copy.CachePoint == orig.CachePoint {
					t.Error("CachePoint struct aliased")
				}
				if copy.CachePoint.Type != "default" || copy.CachePoint.TTL == nil || *copy.CachePoint.TTL != "1h" {
					t.Errorf("CachePoint = %+v, want Type='default', TTL='1h'", copy.CachePoint)
				}
				if copy.CacheControl != nil || copy.Citations != nil || copy.PromptCacheBreakpoint != nil {
					t.Errorf("other fields non-nil: cc=%v cit=%v pcb=%v", copy.CacheControl, copy.Citations, copy.PromptCacheBreakpoint)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg := ChatMessage{
				Role:    ChatMessageRoleUser,
				Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{tc.input}},
			}
			copied := DeepCopyChatMessage(msg)
			if len(copied.Content.ContentBlocks) != 1 {
				t.Fatalf("expected 1 content block, got %d", len(copied.Content.ContentBlocks))
			}
			tc.validate(t, tc.input, copied.Content.ContentBlocks[0])
		})
	}
}

// TestDeepCopyChatMessagePreservesAzureContext pins that a deep-copied assistant message keeps
// Azure On Your Data's citation context, and that the copy does not share the original's bytes.
func TestDeepCopyChatMessagePreservesAzureContext(t *testing.T) {
	original := ChatMessage{
		Role:                 ChatMessageRoleAssistant,
		Content:              &ChatMessageContent{ContentStr: Ptr("Bifrost routes requests [doc1].")},
		ChatAssistantMessage: &ChatAssistantMessage{Context: json.RawMessage(`{"citations":[{"title":"overview.md"}]}`)},
	}
	copied := DeepCopyChatMessage(original)
	if copied.ChatAssistantMessage == nil || string(copied.ChatAssistantMessage.Context) != string(original.ChatAssistantMessage.Context) {
		t.Fatalf("context = %v, want %s", copied.ChatAssistantMessage, original.ChatAssistantMessage.Context)
	}
	copied.ChatAssistantMessage.Context[0] = '['
	if original.ChatAssistantMessage.Context[0] != '{' {
		t.Errorf("the copy shares the original's context bytes")
	}
}
