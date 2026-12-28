package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/internal/memtest"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

func TestExtractTypesFromValue(t *testing.T) {
	tests := []struct {
		name     string
		input    interface{}
		expected []string
	}{
		{
			name:     "string type",
			input:    "string",
			expected: []string{"string"},
		},
		{
			name:     "[]string array",
			input:    []string{"string", "null"},
			expected: []string{"string", "null"},
		},
		{
			name:     "[]interface{} array",
			input:    []interface{}{"string", "integer", "null"},
			expected: []string{"string", "integer", "null"},
		},
		{
			name:     "[]interface{} with non-string items (filtered out)",
			input:    []interface{}{"string", 123, "null"},
			expected: []string{"string", "null"},
		},
		{
			name:     "unsupported type returns nil",
			input:    123,
			expected: nil,
		},
		{
			name:     "nil returns nil",
			input:    nil,
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractTypesFromValue(tt.input)
			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("extractTypesFromValue() mismatch:\ngot:  %+v\nwant: %+v", result, tt.expected)
			}
		})
	}
}

func TestNormalizeSchemaForAnthropic(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]interface{}
		expected map[string]interface{}
	}{
		{
			name: "type array with string and null - converts to anyOf",
			input: map[string]interface{}{
				"type":        []interface{}{"string", "null"},
				"description": "A nullable string field",
				"enum":        []string{"value1", "value2", ""},
			},
			expected: map[string]interface{}{
				"description": "A nullable string field",
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": "string",
						"enum": []string{"value1", "value2", ""},
					},
					map[string]interface{}{"type": "null"},
				},
			},
		},
		{
			name: "type array with null and string - converts to anyOf",
			input: map[string]interface{}{
				"type":        []interface{}{"null", "string"},
				"description": "A nullable string field",
				"enum":        []string{"NODE-0", "NODE-1", ""},
			},
			expected: map[string]interface{}{
				"description": "A nullable string field",
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": "string",
						"enum": []string{"NODE-0", "NODE-1", ""},
					},
					map[string]interface{}{"type": "null"},
				},
			},
		},
		{
			name: "type array as []string format with null - converts to anyOf",
			input: map[string]interface{}{
				"type": []string{"string", "null"},
				"enum": []string{"option1", "option2"},
			},
			expected: map[string]interface{}{
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": "string",
						"enum": []string{"option1", "option2"},
					},
					map[string]interface{}{"type": "null"},
				},
			},
		},
		{
			name: "type array with single type (no null) - keeps as simple type",
			input: map[string]interface{}{
				"type": []string{"string"},
				"enum": []string{"option1", "option2"},
			},
			expected: map[string]interface{}{
				"type": "string",
				"enum": []string{"option1", "option2"},
			},
		},
		{
			name: "regular string type - no change",
			input: map[string]interface{}{
				"type":        "string",
				"description": "A regular string field",
			},
			expected: map[string]interface{}{
				"type":        "string",
				"description": "A regular string field",
			},
		},
		{
			name: "nested properties with nullable type arrays - converts to anyOf",
			input: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"field1": map[string]interface{}{
						"type": []interface{}{"string", "null"},
						"enum": []string{"a", "b"},
					},
					"field2": map[string]interface{}{
						"type": "number",
					},
				},
			},
			expected: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"field1": map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{
								"type": "string",
								"enum": []string{"a", "b"},
							},
							map[string]interface{}{"type": "null"},
						},
					},
					"field2": map[string]interface{}{
						"type": "number",
					},
				},
			},
		},
		{
			name: "array items with nullable type array - converts to anyOf",
			input: map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"type": []interface{}{"string", "null"},
					"enum": []string{"x", "y", "z"},
				},
			},
			expected: map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"anyOf": []interface{}{
						map[string]interface{}{
							"type": "string",
							"enum": []string{"x", "y", "z"},
						},
						map[string]interface{}{"type": "null"},
					},
				},
			},
		},
		{
			name: "anyOf with type arrays - nested anyOf gets flattened conceptually",
			input: map[string]interface{}{
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": []interface{}{"string", "null"},
					},
					map[string]interface{}{
						"type": "number",
					},
				},
			},
			expected: map[string]interface{}{
				"anyOf": []interface{}{
					map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "null"},
						},
					},
					map[string]interface{}{
						"type": "number",
					},
				},
			},
		},
		{
			name: "oneOf with nullable type arrays",
			input: map[string]interface{}{
				"oneOf": []interface{}{
					map[string]interface{}{
						"type": []interface{}{"string", "null"},
					},
				},
			},
			expected: map[string]interface{}{
				"oneOf": []interface{}{
					map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "null"},
						},
					},
				},
			},
		},
		{
			name: "allOf with nullable type arrays",
			input: map[string]interface{}{
				"allOf": []interface{}{
					map[string]interface{}{
						"type": []interface{}{"string", "null"},
					},
				},
			},
			expected: map[string]interface{}{
				"allOf": []interface{}{
					map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "null"},
						},
					},
				},
			},
		},
		{
			name: "definitions with nullable type arrays",
			input: map[string]interface{}{
				"definitions": map[string]interface{}{
					"myDef": map[string]interface{}{
						"type": []interface{}{"string", "null"},
					},
				},
			},
			expected: map[string]interface{}{
				"definitions": map[string]interface{}{
					"myDef": map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "null"},
						},
					},
				},
			},
		},
		{
			name: "$defs with nullable type arrays",
			input: map[string]interface{}{
				"$defs": map[string]interface{}{
					"myDef": map[string]interface{}{
						"type": []interface{}{"string", "null"},
					},
				},
			},
			expected: map[string]interface{}{
				"$defs": map[string]interface{}{
					"myDef": map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "null"},
						},
					},
				},
			},
		},
		{
			name: "complex nested schema - real world example with nullable enum",
			input: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"action": map[string]interface{}{
						"type": "string",
						"enum": []string{"continue", "transition"},
					},
					"target_node_id": map[string]interface{}{
						"type":        []interface{}{"string", "null"},
						"description": "The ID of the node to transition to. Required when action is 'transition', null when action is 'continue'",
						"enum":        []string{"NODE-0", "NODE-1", "NODE-2", ""},
					},
				},
				"required": []string{"action"},
			},
			expected: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"action": map[string]interface{}{
						"type": "string",
						"enum": []string{"continue", "transition"},
					},
					"target_node_id": map[string]interface{}{
						"description": "The ID of the node to transition to. Required when action is 'transition', null when action is 'continue'",
						"anyOf": []interface{}{
							map[string]interface{}{
								"type": "string",
								"enum": []string{"NODE-0", "NODE-1", "NODE-2", ""},
							},
							map[string]interface{}{"type": "null"},
						},
					},
				},
				"required": []string{"action"},
			},
		},
		{
			name:     "nil schema - returns nil",
			input:    nil,
			expected: nil,
		},
		{
			name:     "empty schema - returns empty",
			input:    map[string]interface{}{},
			expected: map[string]interface{}{},
		},
		{
			name: "type array with multiple non-null types - converts to anyOf",
			input: map[string]interface{}{
				"type":        []interface{}{"string", "integer"},
				"description": "A field that can be string or integer",
			},
			expected: map[string]interface{}{
				"description": "A field that can be string or integer",
				"anyOf": []interface{}{
					map[string]interface{}{"type": "string"},
					map[string]interface{}{"type": "integer"},
				},
			},
		},
		{
			name: "type array with multiple types including null - converts to anyOf with null",
			input: map[string]interface{}{
				"type":        []interface{}{"string", "integer", "null"},
				"description": "A nullable field that can be string or integer",
			},
			expected: map[string]interface{}{
				"description": "A nullable field that can be string or integer",
				"anyOf": []interface{}{
					map[string]interface{}{"type": "string"},
					map[string]interface{}{"type": "integer"},
					map[string]interface{}{"type": "null"},
				},
			},
		},
		{
			name: "type array with multiple types and enum - filters enum values by type in anyOf branches",
			input: map[string]interface{}{
				"type": []interface{}{"string", "integer"},
				"enum": []interface{}{"value1", 123},
			},
			expected: map[string]interface{}{
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": "string",
						"enum": []interface{}{"value1"},
					},
					map[string]interface{}{
						"type": "integer",
						"enum": []interface{}{123},
					},
				},
			},
		},
		{
			name: "nested properties with multi-type arrays - all convert to anyOf",
			input: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"field1": map[string]interface{}{
						"type": []interface{}{"string", "number"},
					},
					"field2": map[string]interface{}{
						"type": []interface{}{"boolean", "null"},
					},
				},
			},
			expected: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"field1": map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "string"},
							map[string]interface{}{"type": "number"},
						},
					},
					"field2": map[string]interface{}{
						"anyOf": []interface{}{
							map[string]interface{}{"type": "boolean"},
							map[string]interface{}{"type": "null"},
						},
					},
				},
			},
		},
		{
			name: "real world priority field with mixed string and integer enum - filters correctly",
			input: map[string]interface{}{
				"type":        []interface{}{"string", "integer"},
				"description": "Priority level - can be a number (1-10) or a string label (low/medium/high)",
				"enum":        []interface{}{"low", "medium", "high", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			},
			expected: map[string]interface{}{
				"description": "Priority level - can be a number (1-10) or a string label (low/medium/high)",
				"anyOf": []interface{}{
					map[string]interface{}{
						"type": "string",
						"enum": []interface{}{"low", "medium", "high"},
					},
					map[string]interface{}{
						"type": "integer",
						"enum": []interface{}{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := normalizeSchemaForAnthropic(tt.input)

			// Compare using JSON marshaling to handle []string vs []interface{} differences
			// Marshal both to JSON, then unmarshal back to normalized form for comparison
			// This ensures we compare actual structure, not field ordering
			gotJSON, err1 := sonic.Marshal(result)
			wantJSON, err2 := sonic.Marshal(tt.expected)

			if err1 != nil || err2 != nil {
				t.Fatalf("Failed to marshal for comparison: got err=%v, want err=%v", err1, err2)
			}

			// Unmarshal both back to interface{} to normalize the comparison
			// This handles both field ordering and []string vs []interface{} differences
			var gotNormalized, wantNormalized interface{}
			if err := sonic.Unmarshal(gotJSON, &gotNormalized); err != nil {
				t.Fatalf("Failed to unmarshal got JSON: %v", err)
			}
			if err := sonic.Unmarshal(wantJSON, &wantNormalized); err != nil {
				t.Fatalf("Failed to unmarshal want JSON: %v", err)
			}

			// Now compare the unmarshaled structures
			if !reflect.DeepEqual(gotNormalized, wantNormalized) {
				// Pretty print for error message
				gotJSONPretty, _ := sonic.MarshalIndent(result, "", "  ")
				wantJSONPretty, _ := sonic.MarshalIndent(tt.expected, "", "  ")
				t.Errorf("normalizeSchemaForAnthropic() mismatch:\ngot:  %s\nwant: %s", gotJSONPretty, wantJSONPretty)
			}
		})
	}
}

func TestConvertChatResponseFormatToAnthropicOutputFormat(t *testing.T) {
	tests := []struct {
		name     string
		input    *interface{}
		expected interface{}
	}{
		{
			name: "chat format with nullable enum gets normalized to anyOf",
			input: func() *interface{} {
				val := interface{}(map[string]interface{}{
					"type": "json_schema",
					"json_schema": map[string]interface{}{
						"name": "TestSchema",
						"schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"field": map[string]interface{}{
									"type": []interface{}{"string", "null"},
									"enum": []string{"value1", "value2"},
								},
							},
						},
					},
				})
				return &val
			}(),
			expected: map[string]interface{}{
				"type": "json_schema",
				"schema": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"field": map[string]interface{}{
							"anyOf": []interface{}{
								map[string]interface{}{
									"type": "string",
									"enum": []string{"value1", "value2"},
								},
								map[string]interface{}{"type": "null"},
							},
						},
					},
				},
			},
		},
		{
			name:     "nil input returns nil",
			input:    nil,
			expected: nil,
		},
		{
			name: "non-json_schema type returns nil",
			input: func() *interface{} {
				val := interface{}(map[string]interface{}{
					"type": "json",
				})
				return &val
			}(),
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertChatResponseFormatToAnthropicOutputFormat(tt.input)

			// Compare using JSON marshaling to handle field ordering differences
			resultJSON, err1 := sonic.Marshal(result)
			expectedJSON, err2 := sonic.Marshal(tt.expected)

			if err1 != nil || err2 != nil {
				t.Fatalf("Failed to marshal for comparison: result err=%v, expected err=%v", err1, err2)
			}

			// Unmarshal both back to interface{} to normalize the comparison
			var resultNormalized, expectedNormalized interface{}
			if err := sonic.Unmarshal(resultJSON, &resultNormalized); err != nil {
				t.Fatalf("Failed to unmarshal result JSON: %v", err)
			}
			if err := sonic.Unmarshal(expectedJSON, &expectedNormalized); err != nil {
				t.Fatalf("Failed to unmarshal expected JSON: %v", err)
			}

			if !reflect.DeepEqual(resultNormalized, expectedNormalized) {
				t.Errorf("convertChatResponseFormatToAnthropicOutputFormat() mismatch:\ngot:  %+v\nwant: %+v", result, tt.expected)
			}
		})
	}
}

func TestConvertResponsesTextConfigToAnthropicOutputFormatPreservesSchemaRefs(t *testing.T) {
	schemaType := "object"
	properties := map[string]interface{}{
		"record": map[string]interface{}{
			"$ref": "#/$defs/Document",
		},
	}
	defs := map[string]interface{}{
		"Document": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"title": map[string]interface{}{"type": "string"},
				"authors": map[string]interface{}{
					"type": "array",
					"items": map[string]interface{}{
						"$ref": "#/$defs/Person",
					},
				},
			},
			"required": []interface{}{"title", "authors"},
		},
		"Person": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":  map[string]interface{}{"type": "string"},
				"email": map[string]interface{}{"type": []interface{}{"string", "null"}},
			},
			"required": []interface{}{"name", "email"},
		},
	}

	result := convertResponsesTextConfigToAnthropicOutputFormat(&schemas.ResponsesTextConfig{
		Format: &schemas.ResponsesTextConfigFormat{
			Type: "json_schema",
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
				Type:       &schemaType,
				Properties: schemas.OrderedMapFromMap(properties),
				Required:   []string{"record"},
				Defs:       schemas.OrderedMapFromMap(defs),
			},
		},
	})
	if result == nil {
		t.Fatal("expected output format")
	}

	var output map[string]interface{}
	if err := sonic.Unmarshal(result, &output); err != nil {
		t.Fatalf("failed to unmarshal output format: %v", err)
	}

	if output["type"] != "json_schema" {
		t.Fatalf("expected json_schema type, got %v", output["type"])
	}

	schema, ok := output["schema"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected schema map, got %T", output["schema"])
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("expected additionalProperties=false, got %v", schema["additionalProperties"])
	}
	if _, ok := schema["$defs"].(map[string]interface{}); !ok {
		t.Fatalf("expected $defs to be preserved, got %v", schema["$defs"])
	}

	outputProperties, ok := schema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected properties map, got %T", schema["properties"])
	}
	recordSchema, ok := outputProperties["record"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected record schema map, got %T", outputProperties["record"])
	}
	if recordSchema["$ref"] != "#/$defs/Document" {
		t.Fatalf("expected record $ref to be preserved, got %v", recordSchema["$ref"])
	}
}

func TestConvertResponsesTextConfigToAnthropicOutputFormatPreservesLegacyDefinitions(t *testing.T) {
	schemaType := "object"
	properties := map[string]interface{}{
		"record": map[string]interface{}{
			"$ref": "#/definitions/Document",
		},
	}
	definitions := map[string]interface{}{
		"Document": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"title": map[string]interface{}{"type": "string"},
			},
			"required": []interface{}{"title"},
		},
	}

	result := convertResponsesTextConfigToAnthropicOutputFormat(&schemas.ResponsesTextConfig{
		Format: &schemas.ResponsesTextConfigFormat{
			Type: "json_schema",
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
				Type:        &schemaType,
				Properties:  schemas.OrderedMapFromMap(properties),
				Required:    []string{"record"},
				Definitions: schemas.OrderedMapFromMap(definitions),
			},
		},
	})
	if result == nil {
		t.Fatal("expected output format")
	}

	var output map[string]interface{}
	if err := sonic.Unmarshal(result, &output); err != nil {
		t.Fatalf("failed to unmarshal output format: %v", err)
	}

	schema, ok := output["schema"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected schema map, got %T", output["schema"])
	}
	if _, ok := schema["definitions"].(map[string]interface{}); !ok {
		t.Fatalf("expected definitions to be preserved, got %v", schema["definitions"])
	}

	outputProperties, ok := schema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected properties map, got %T", schema["properties"])
	}
	recordSchema, ok := outputProperties["record"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected record schema map, got %T", outputProperties["record"])
	}
	if recordSchema["$ref"] != "#/definitions/Document" {
		t.Fatalf("expected record $ref to be preserved, got %v", recordSchema["$ref"])
	}
}

func TestAddMissingBetaHeadersToContext_PerProvider(t *testing.T) {
	tests := []struct {
		name            string
		provider        schemas.ModelProvider
		req             *AnthropicMessageRequest
		expectHeaders   []string
		unexpectHeaders []string
	}{
		{
			name:     "Anthropic gets structured outputs header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				OutputFormat: json.RawMessage(`{"type":"json_schema"}`),
			},
			expectHeaders: []string{AnthropicStructuredOutputsBetaHeader},
		},
		{
			name:     "Vertex skips structured outputs header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				OutputFormat: json.RawMessage(`{"type":"json_schema"}`),
			},
			unexpectHeaders: []string{AnthropicStructuredOutputsBetaHeader},
		},
		{
			name:     "Vertex skips MCP header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				MCPServers: []AnthropicMCPServerV2{{URL: "http://example.com"}},
			},
			unexpectHeaders: []string{AnthropicMCPClientBetaHeader},
		},
		{
			name:     "Anthropic gets MCP header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				MCPServers: []AnthropicMCPServerV2{{URL: "http://example.com"}},
			},
			expectHeaders: []string{AnthropicMCPClientBetaHeader},
		},
		{
			name:     "Anthropic gets advisor header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{
					Type:                 schemas.Ptr(AnthropicToolTypeAdvisor20260301),
					Name:                 string(AnthropicToolNameAdvisor),
					AnthropicToolAdvisor: &AnthropicToolAdvisor{Model: "claude-opus-4-8"},
				}},
			},
			expectHeaders: []string{AnthropicAdvisorBetaHeader},
		},
		{
			name:     "Vertex skips advisor header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{
					Type:                 schemas.Ptr(AnthropicToolTypeAdvisor20260301),
					Name:                 string(AnthropicToolNameAdvisor),
					AnthropicToolAdvisor: &AnthropicToolAdvisor{Model: "claude-opus-4-8"},
				}},
			},
			unexpectHeaders: []string{AnthropicAdvisorBetaHeader},
		},
		{
			name:     "Bedrock skips advisor header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{
					Type:                 schemas.Ptr(AnthropicToolTypeAdvisor20260301),
					Name:                 string(AnthropicToolNameAdvisor),
					AnthropicToolAdvisor: &AnthropicToolAdvisor{Model: "claude-opus-4-8"},
				}},
			},
			unexpectHeaders: []string{AnthropicAdvisorBetaHeader},
		},
		{
			name:     "Azure skips advisor header",
			provider: schemas.Azure,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{
					Type:                 schemas.Ptr(AnthropicToolTypeAdvisor20260301),
					Name:                 string(AnthropicToolNameAdvisor),
					AnthropicToolAdvisor: &AnthropicToolAdvisor{Model: "claude-opus-4-8"},
				}},
			},
			unexpectHeaders: []string{AnthropicAdvisorBetaHeader},
		},
		{
			name:     "Vertex gets compaction header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				ContextManagement: &ContextManagement{
					Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeCompact}},
				},
			},
			expectHeaders: []string{AnthropicCompactionBetaHeader},
		},
		{
			name:     "Bedrock gets compaction header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				ContextManagement: &ContextManagement{
					Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeCompact}},
				},
			},
			expectHeaders: []string{AnthropicCompactionBetaHeader},
		},
		// Thinking display "updates" tests
		{
			name:     "Anthropic gets thinking display updates header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", Display: new("updates")},
			},
			expectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		{
			name:     "Vertex gets thinking display updates header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", Display: new("updates")},
			},
			expectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		{
			name:     "Bedrock gets thinking display updates header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", Display: new("updates")},
			},
			expectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		{
			name:     "Anthropic skips thinking display updates header for summarized",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "adaptive", Display: new("summarized")},
			},
			unexpectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		{
			name:     "Anthropic skips thinking display updates header without a display",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "adaptive"},
			},
			unexpectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		{
			name:     "Anthropic skips thinking display updates header when thinking is disabled",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "disabled", Display: new("updates")},
			},
			unexpectHeaders: []string{AnthropicThinkingDisplayUpdatesBetaHeader},
		},
		// thinking.block_binding tests
		{
			name:     "Anthropic gets thinking binding controls header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			expectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		{
			name:     "Azure gets thinking binding controls header",
			provider: schemas.Azure,
			req: &AnthropicMessageRequest{
				Model:    "claude-sonnet-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			expectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		{
			name:     "Vertex gets thinking binding controls header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			expectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		{
			name:     "Bedrock Mantle gets thinking binding controls header",
			provider: schemas.BedrockMantle,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			expectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		{
			name:     "Bedrock gets thinking binding controls header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Model:    "claude-opus-5-5",
				Thinking: &AnthropicThinking{Type: "adaptive", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			expectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		{
			name:     "Anthropic skips thinking binding controls header when thinking is disabled",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "disabled", BlockBinding: &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
			},
			unexpectHeaders: []string{AnthropicThinkingBindingControlsBetaHeader},
		},
		// Interleaved thinking tests
		{
			name:     "Anthropic gets interleaved thinking header for enabled",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "enabled", BudgetTokens: schemas.Ptr(2048)},
			},
			expectHeaders: []string{AnthropicInterleavedThinkingBetaHeader},
		},
		{
			name:     "Anthropic does not get interleaved thinking header for adaptive",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "adaptive"},
			},
			unexpectHeaders: []string{AnthropicInterleavedThinkingBetaHeader},
		},
		{
			name:     "Vertex gets interleaved thinking header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "enabled", BudgetTokens: schemas.Ptr(2048)},
			},
			expectHeaders: []string{AnthropicInterleavedThinkingBetaHeader},
		},
		{
			name:     "Bedrock gets interleaved thinking header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "enabled", BudgetTokens: schemas.Ptr(2048)},
			},
			expectHeaders: []string{AnthropicInterleavedThinkingBetaHeader},
		},
		{
			name:     "Disabled thinking does not get interleaved thinking header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Thinking: &AnthropicThinking{Type: "disabled"},
			},
			unexpectHeaders: []string{AnthropicInterleavedThinkingBetaHeader},
		},
		// Fast mode tests — fast mode is Opus 4.6 only (research preview),
		// so tests must set Model to exercise the path. Non-Opus-4.6 models
		// are model-gated out regardless of provider flag.
		{
			name:     "Anthropic gets fast mode header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Model: "claude-opus-4-6",
				Speed: schemas.Ptr("fast"),
			},
			expectHeaders: []string{AnthropicFastModeBetaHeader},
		},
		{
			name:     "Anthropic skips fast mode header on non-Opus-4.6 model",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Model: "claude-sonnet-4-6",
				Speed: schemas.Ptr("fast"),
			},
			unexpectHeaders: []string{AnthropicFastModeBetaHeader},
		},
		{
			name:     "Bedrock skips fast mode header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Model: "claude-opus-4-6", // fast mode is model-gated; set a supporting model so the test actually exercises provider suppression
				Speed: schemas.Ptr("fast"),
			},
			unexpectHeaders: []string{AnthropicFastModeBetaHeader},
		},
		{
			name:     "Azure skips fast mode header",
			provider: schemas.Azure,
			req: &AnthropicMessageRequest{
				Model: "claude-opus-4-6", // fast mode is model-gated; set a supporting model so the test actually exercises provider suppression
				Speed: schemas.Ptr("fast"),
			},
			unexpectHeaders: []string{AnthropicFastModeBetaHeader},
		},
		// Fine-grained tool streaming (eager_input_streaming) — per Table 20:
		// GA on Anthropic / Bedrock / Vertex, Beta on Azure. All four should
		// auto-inject fine-grained-tool-streaming-2025-05-14 when a tool has
		// eager_input_streaming: true.
		{
			name:     "Anthropic gets eager_input_streaming header",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1", EagerInputStreaming: schemas.Ptr(true)}},
			},
			expectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
		{
			name:     "Bedrock gets eager_input_streaming header",
			provider: schemas.Bedrock,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1", EagerInputStreaming: schemas.Ptr(true)}},
			},
			expectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
		{
			name:     "Vertex gets eager_input_streaming header",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1", EagerInputStreaming: schemas.Ptr(true)}},
			},
			expectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
		{
			name:     "Azure gets eager_input_streaming header",
			provider: schemas.Azure,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1", EagerInputStreaming: schemas.Ptr(true)}},
			},
			expectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
		{
			name:     "eager_input_streaming header absent when flag is false",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1", EagerInputStreaming: schemas.Ptr(false)}},
			},
			unexpectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
		{
			name:     "eager_input_streaming header absent when unset",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "t1"}},
			},
			unexpectHeaders: []string{AnthropicEagerInputStreamingBetaHeader},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			AddMissingBetaHeadersToContext(ctx, tt.req, tt.provider)

			var headers []string
			if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
				headers = extraHeaders[AnthropicBetaHeader]
			}

			for _, expected := range tt.expectHeaders {
				found := false
				for _, h := range headers {
					if h == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected header %q not found in %v", expected, headers)
				}
			}

			for _, unexpected := range tt.unexpectHeaders {
				for _, h := range headers {
					if h == unexpected {
						t.Errorf("unexpected header %q found in %v", unexpected, headers)
					}
				}
			}
		})
	}
}

// A client that already sends thinking-display-updates keeps it on the surfaces that ship the
// beta. Vertex validates betas and 400s on one it does not know, so the header is only forwarded
// where the feature flag says it is accepted.
func TestFilterBetaHeadersForProvider_ThinkingDisplayUpdates(t *testing.T) {
	for provider, want := range map[schemas.ModelProvider]bool{
		schemas.Anthropic:     true,
		schemas.Vertex:        true,
		schemas.Bedrock:       true,
		schemas.BedrockMantle: true,
		schemas.Azure:         true,
	} {
		got := slices.Contains(FilterBetaHeadersForProvider([]string{AnthropicThinkingDisplayUpdatesBetaHeader}, provider), AnthropicThinkingDisplayUpdatesBetaHeader)
		if got != want {
			t.Errorf("%s: header forwarded = %v, want %v", provider, got, want)
		}
	}
}

func TestAddMissingBetaHeadersToContext_PassthroughWins(t *testing.T) {
	// When a same-prefix header is already set from passthrough, auto-injection should NOT add a second version.
	t.Run("passthrough_mcp_header_prevents_auto_inject", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		// Simulate passthrough setting an old MCP header
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			"anthropic-beta": {AnthropicMCPClientBetaHeaderDeprecated},
		})
		// Request has MCP servers, which would normally auto-inject the new header
		req := &AnthropicMessageRequest{
			MCPServers: []AnthropicMCPServerV2{{URL: "http://example.com"}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Anthropic)

		extraHeaders := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		betaHeaders := extraHeaders[AnthropicBetaHeader]
		// Should only have the old header, not both
		if len(betaHeaders) != 1 {
			t.Errorf("expected 1 header, got %d: %v", len(betaHeaders), betaHeaders)
		}
		if betaHeaders[0] != AnthropicMCPClientBetaHeaderDeprecated {
			t.Errorf("expected passthrough header %q, got %q", AnthropicMCPClientBetaHeaderDeprecated, betaHeaders[0])
		}
	})

	t.Run("passthrough_computer_use_header_prevents_auto_inject", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		// Simulate passthrough setting an older computer-use header
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			"anthropic-beta": {AnthropicComputerUseBetaHeader20250124},
		})
		req := &AnthropicMessageRequest{
			Tools: []AnthropicTool{{
				Type: new(AnthropicToolTypeComputer20251124),
				Name: string(AnthropicToolNameComputer),
			}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Anthropic)

		extraHeaders := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		betaHeaders := extraHeaders[AnthropicBetaHeader]
		if len(betaHeaders) != 1 {
			t.Errorf("expected 1 header, got %d: %v", len(betaHeaders), betaHeaders)
		}
		if betaHeaders[0] != AnthropicComputerUseBetaHeader20250124 {
			t.Errorf("expected passthrough header %q, got %q", AnthropicComputerUseBetaHeader20250124, betaHeaders[0])
		}
	})

	t.Run("no_passthrough_allows_auto_inject", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		req := &AnthropicMessageRequest{
			MCPServers: []AnthropicMCPServerV2{{URL: "http://example.com"}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Anthropic)

		extraHeaders := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		betaHeaders := extraHeaders[AnthropicBetaHeader]
		if len(betaHeaders) != 1 || betaHeaders[0] != AnthropicMCPClientBetaHeader {
			t.Errorf("expected [%q], got %v", AnthropicMCPClientBetaHeader, betaHeaders)
		}
	})
}

func TestMergeBetaHeaders(t *testing.T) {
	t.Run("context_extra_headers_case_insensitive_key", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			"Anthropic-Beta": {"structured-outputs-2025-11-13"},
		})
		got := MergeBetaHeaders(ctx, nil)
		want := []string{"structured-outputs-2025-11-13"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("provider_extra_headers_case_insensitive_key", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		got := MergeBetaHeaders(ctx, schemas.NewSecretVarMap(map[string]string{
			"Anthropic-Beta": "mcp-client-2025-04-04",
		}))
		want := []string{"mcp-client-2025-04-04"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("merges_provider_then_context_deduping_tokens", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			"ANTHROPIC-BETA": {"foo,bar", "bar,baz"},
		})
		got := MergeBetaHeaders(ctx, schemas.NewSecretVarMap(map[string]string{
			"anthropic-beta": "foo",
		}))
		sort.Strings(got)
		wantSorted := []string{"bar", "baz", "foo"}
		if !slices.Equal(got, wantSorted) {
			t.Fatalf("got %v, want %v", got, wantSorted)
		}
	})
}

func TestFilterBetaHeadersForProvider(t *testing.T) {
	allHeaders := []string{
		AnthropicComputerUseBetaHeader20251124,
		AnthropicStructuredOutputsBetaHeader,
		AnthropicMCPClientBetaHeader,
		AnthropicPromptCachingScopeBetaHeader,
		AnthropicCompactionBetaHeader,
		AnthropicContextManagementBetaHeader,
		AnthropicAdvancedToolUseBetaHeader,
		AnthropicFilesAPIBetaHeader,
		AnthropicInterleavedThinkingBetaHeader,
		AnthropicSkillsBetaHeader,
		AnthropicContext1MBetaHeader,
		AnthropicFastModeBetaHeader,
		AnthropicRedactThinkingBetaHeader,
	}

	containsHeader := func(result []string, h string) bool {
		for _, r := range result {
			if r == h {
				return true
			}
		}
		return false
	}

	t.Run("Anthropic/keeps_all_headers", func(t *testing.T) {
		result := FilterBetaHeadersForProvider(allHeaders, schemas.Anthropic)
		for _, h := range allHeaders {
			if !containsHeader(result, h) {
				t.Errorf("expected header %q to be kept for Anthropic, got %v", h, result)
			}
		}
	})

	t.Run("Vertex/drops_unsupported_headers", func(t *testing.T) {
		unsupported := []string{
			AnthropicStructuredOutputsBetaHeader,
			AnthropicMCPClientBetaHeader,
			AnthropicPromptCachingScopeBetaHeader,
			AnthropicAdvancedToolUseBetaHeader,
			AnthropicFilesAPIBetaHeader,
			AnthropicSkillsBetaHeader,
			AnthropicFastModeBetaHeader,
			AnthropicRedactThinkingBetaHeader,
		}
		for _, h := range unsupported {
			result := FilterBetaHeadersForProvider([]string{h}, schemas.Vertex)
			if len(result) != 0 {
				t.Errorf("expected header %q to be dropped for Vertex, got %v", h, result)
			}
		}
	})

	t.Run("Vertex/keeps_supported_headers", func(t *testing.T) {
		supported := []string{
			AnthropicComputerUseBetaHeader20251124,
			AnthropicCompactionBetaHeader,
			AnthropicContextManagementBetaHeader,
			AnthropicInterleavedThinkingBetaHeader,
			AnthropicContext1MBetaHeader,
			AnthropicEagerInputStreamingBetaHeader,
		}
		result := FilterBetaHeadersForProvider(supported, schemas.Vertex)
		if len(result) != len(supported) {
			t.Errorf("expected %d headers, got %d: %v", len(supported), len(result), result)
		}
	})

	t.Run("Bedrock/drops_unsupported_headers", func(t *testing.T) {
		unsupported := []string{
			AnthropicMCPClientBetaHeader,
			AnthropicPromptCachingScopeBetaHeader,
			AnthropicAdvancedToolUseBetaHeader,
			AnthropicFilesAPIBetaHeader,
			AnthropicSkillsBetaHeader,
			AnthropicFastModeBetaHeader,
			AnthropicRedactThinkingBetaHeader,
		}
		for _, h := range unsupported {
			result := FilterBetaHeadersForProvider([]string{h}, schemas.Bedrock)
			if len(result) != 0 {
				t.Errorf("expected header %q to be dropped for Bedrock, got %v", h, result)
			}
		}
	})

	t.Run("BedrockMantle/drops_structured_outputs_header", func(t *testing.T) {
		result := FilterBetaHeadersForProvider([]string{AnthropicStructuredOutputsBetaHeader}, schemas.BedrockMantle)
		if len(result) != 0 {
			t.Errorf("expected %q to be dropped for Bedrock Mantle, got %v", AnthropicStructuredOutputsBetaHeader, result)
		}
	})

	t.Run("Azure/drops_unsupported_headers", func(t *testing.T) {
		unsupported := []string{
			AnthropicFastModeBetaHeader,
		}
		for _, h := range unsupported {
			result := FilterBetaHeadersForProvider([]string{h}, schemas.Azure)
			if len(result) != 0 {
				t.Errorf("expected header %q to be dropped for Azure, got %v", h, result)
			}
		}
	})

	t.Run("Azure/keeps_supported_headers", func(t *testing.T) {
		supported := []string{
			AnthropicComputerUseBetaHeader20251124,
			AnthropicStructuredOutputsBetaHeader,
			AnthropicMCPClientBetaHeader,
			AnthropicPromptCachingScopeBetaHeader,
			AnthropicCompactionBetaHeader,
			AnthropicContextManagementBetaHeader,
			AnthropicAdvancedToolUseBetaHeader,
			AnthropicFilesAPIBetaHeader,
			AnthropicInterleavedThinkingBetaHeader,
			AnthropicSkillsBetaHeader,
			AnthropicContext1MBetaHeader,
			AnthropicRedactThinkingBetaHeader,
			AnthropicEagerInputStreamingBetaHeader,
		}
		result := FilterBetaHeadersForProvider(supported, schemas.Azure)
		if len(result) != len(supported) {
			t.Errorf("expected %d headers, got %d: %v", len(supported), len(result), result)
		}
	})

	t.Run("Bedrock/keeps_supported_headers", func(t *testing.T) {
		supported := []string{
			AnthropicComputerUseBetaHeader20251124,
			AnthropicStructuredOutputsBetaHeader,
			AnthropicCompactionBetaHeader,
			AnthropicContextManagementBetaHeader,
			AnthropicInterleavedThinkingBetaHeader,
			AnthropicContext1MBetaHeader,
			AnthropicEagerInputStreamingBetaHeader,
		}
		result := FilterBetaHeadersForProvider(supported, schemas.Bedrock)
		if len(result) != len(supported) {
			t.Errorf("expected %d headers, got %d: %v", len(supported), len(result), result)
		}
	})

	t.Run("Vertex/keeps_tool_search_beta_header", func(t *testing.T) {
		result := FilterBetaHeadersForProvider([]string{AnthropicToolSearchBetaHeader}, schemas.Vertex)
		if len(result) != 1 || result[0] != AnthropicToolSearchBetaHeader {
			t.Errorf("expected %q to be kept for Vertex, got %v", AnthropicToolSearchBetaHeader, result)
		}
	})

	t.Run("BedrockMantle/keeps_tool_search_beta_header", func(t *testing.T) {
		result := FilterBetaHeadersForProvider([]string{AnthropicToolSearchBetaHeader}, schemas.BedrockMantle)
		if len(result) != 1 || result[0] != AnthropicToolSearchBetaHeader {
			t.Errorf("expected %q to be kept for Bedrock Mantle, got %v", AnthropicToolSearchBetaHeader, result)
		}
	})

	t.Run("Bedrock/keeps_tool_search_beta_header", func(t *testing.T) {
		// tool-search-tool-2025-10-19 is InvokeModel-only per AWS's docs; the
		// Bedrock provider routes tool_search requests to InvokeModel, so the
		// header must survive (#6825).
		result := FilterBetaHeadersForProvider([]string{AnthropicToolSearchBetaHeader}, schemas.Bedrock)
		if !slices.Contains(result, AnthropicToolSearchBetaHeader) {
			t.Errorf("expected %q to be kept for Bedrock, got %v", AnthropicToolSearchBetaHeader, result)
		}
	})

	t.Run("unknown_headers_dropped_for_non_anthropic", func(t *testing.T) {
		result := FilterBetaHeadersForProvider([]string{"some-future-beta-2025"}, schemas.Vertex)
		if len(result) != 0 {
			t.Errorf("expected unknown header to be dropped for Vertex, got %v", result)
		}
	})

	t.Run("unknown_headers_forwarded_for_anthropic", func(t *testing.T) {
		headers := []string{"some-future-beta-2025"}
		result := FilterBetaHeadersForProvider(headers, schemas.Anthropic)
		if len(result) != len(headers) {
			t.Errorf("expected unknown header to be forwarded for Anthropic, got %v", result)
		}
	})

	t.Run("unknown_provider_allows_all", func(t *testing.T) {
		result := FilterBetaHeadersForProvider(allHeaders, schemas.ModelProvider("custom-provider"))
		if len(result) != len(allHeaders) {
			t.Errorf("expected all headers for unknown provider, got %v", result)
		}
	})

	t.Run("override_enables_unsupported_header", func(t *testing.T) {
		// redact-thinking is not supported on Vertex by default
		overrides := map[string]bool{AnthropicRedactThinkingBetaHeaderPrefix: true}
		result := FilterBetaHeadersForProvider([]string{AnthropicRedactThinkingBetaHeader}, schemas.Vertex, overrides)
		if len(result) != 1 || result[0] != AnthropicRedactThinkingBetaHeader {
			t.Errorf("expected override to allow header, got %v", result)
		}
	})

	t.Run("override_disables_supported_header", func(t *testing.T) {
		// compaction is supported on Vertex by default; override to false should drop it silently
		overrides := map[string]bool{"compact-": false}
		result := FilterBetaHeadersForProvider([]string{AnthropicCompactionBetaHeader}, schemas.Vertex, overrides)
		if len(result) != 0 {
			t.Errorf("expected override false to drop supported header, got %v", result)
		}
	})

	t.Run("override_nil_uses_defaults", func(t *testing.T) {
		// Passing nil overrides should behave identically to no overrides
		result := FilterBetaHeadersForProvider([]string{AnthropicCompactionBetaHeader}, schemas.Vertex, nil)
		if len(result) != 1 {
			t.Errorf("expected default behavior with nil overrides, got %v", result)
		}
	})

	// Custom override tests for all providers
	customOverrideProviders := []struct {
		provider                schemas.ModelProvider
		expectForwardNoOverride bool // unknown headers forwarded without override?
	}{
		{schemas.Anthropic, true},
		{schemas.Vertex, false},
		{schemas.Bedrock, false},
		{schemas.Azure, false},
	}

	for _, tc := range customOverrideProviders {
		tc := tc
		t.Run(fmt.Sprintf("%s/custom_override_enables_unknown_header", tc.provider), func(t *testing.T) {
			overrides := map[string]bool{"new-feature-": true}
			result := FilterBetaHeadersForProvider([]string{"new-feature-2026-01-01"}, tc.provider, overrides)
			if len(result) != 1 || result[0] != "new-feature-2026-01-01" {
				t.Errorf("expected custom override to allow header on %s, got %v", tc.provider, result)
			}
		})

		t.Run(fmt.Sprintf("%s/custom_override_disables_unknown_header", tc.provider), func(t *testing.T) {
			overrides := map[string]bool{"new-feature-": false}
			result := FilterBetaHeadersForProvider([]string{"new-feature-2026-01-01"}, tc.provider, overrides)
			if len(result) != 0 {
				t.Errorf("expected custom override false to drop header on %s, got %v", tc.provider, result)
			}
		})

		t.Run(fmt.Sprintf("%s/custom_override_no_match_still_handled_correctly", tc.provider), func(t *testing.T) {
			overrides := map[string]bool{"new-feature-": true}
			result := FilterBetaHeadersForProvider([]string{"other-thing-2026"}, tc.provider, overrides)
			if tc.expectForwardNoOverride {
				if len(result) != 1 {
					t.Errorf("expected unknown header forwarded to %s, got %v", tc.provider, result)
				}
			} else {
				if len(result) != 0 {
					t.Errorf("expected unknown header dropped for %s, got %v", tc.provider, result)
				}
			}
		})

		t.Run(fmt.Sprintf("%s/custom_override_with_multiple_prefixes", tc.provider), func(t *testing.T) {
			overrides := map[string]bool{
				"alpha-": true,
				"beta-":  false,
				"gamma-": true,
			}
			result := FilterBetaHeadersForProvider([]string{"alpha-2026-01"}, tc.provider, overrides)
			if len(result) != 1 {
				t.Errorf("expected alpha- allowed on %s, got %v", tc.provider, result)
			}
			result = FilterBetaHeadersForProvider([]string{"beta-2026-01"}, tc.provider, overrides)
			if len(result) != 0 {
				t.Errorf("expected beta- dropped on %s, got %v", tc.provider, result)
			}
			result = FilterBetaHeadersForProvider([]string{"gamma-2026-01"}, tc.provider, overrides)
			if len(result) != 1 {
				t.Errorf("expected gamma- allowed on %s, got %v", tc.provider, result)
			}
		})
	}

	// Claude Code auto mode sends two betas: dangerous-tool-use-* pairs with the
	// safeguards body field, and auto-mode-classifier-* rides on the classifier's
	// follow-up requests. Every surface that forwards safeguards must forward both.
	t.Run("auto_mode_classifier_follows_safeguards_gate", func(t *testing.T) {
		const classifierBeta = "auto-mode-classifier-2026-07-16"
		for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex, schemas.Azure} {
			result := FilterBetaHeadersForProvider([]string{classifierBeta}, provider)
			if !ProviderFeatures[provider].Safeguards {
				t.Fatalf("precondition: %s is expected to support safeguards", provider)
			}
			if !containsHeader(result, classifierBeta) {
				t.Errorf("expected %q forwarded to %s, got %v", classifierBeta, provider, result)
			}
		}
	})
}

// TestNetworkConfigBetaOverridesFlow proves the production sequence
//
//	FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, networkConfig.ExtraHeaders), provider, networkConfig.BetaHeaderOverrides)
//
// honours operator-configured BetaHeaderOverrides for each Anthropic-compatible provider.
// This is the exact call sequence used at anthropic.go:205, vertex.go:407,
// bedrock.go:208, and azure.go:259 — the wire layer where headers are set on the outbound request.
func TestNetworkConfigBetaOverridesFlow(t *testing.T) {
	type pCase struct {
		provider            schemas.ModelProvider
		droppedByDefault    string
		droppedByDefaultPfx string
		allowedByDefault    string
		allowedByDefaultPfx string
	}
	cases := []pCase{
		{
			schemas.Anthropic, "interleaved-thinking-2025-05-14", AnthropicInterleavedThinkingBetaHeaderPrefix,
			"prompt-caching-2024-07-31", "prompt-caching-",
		},
		{
			schemas.Vertex, "mcp-client-2025-11-20", AnthropicMCPClientBetaHeaderPrefix,
			"interleaved-thinking-2025-05-14", AnthropicInterleavedThinkingBetaHeaderPrefix,
		},
		{
			schemas.Bedrock, "files-api-2025-04-14", "files-api-",
			"context-management-2025-06-27", AnthropicContextManagementBetaHeaderPrefix,
		},
		{
			schemas.Azure, "fast-mode-2026-02-01", AnthropicFastModeBetaHeaderPrefix,
			"context-management-2025-06-27", AnthropicContextManagementBetaHeaderPrefix,
		},
	}

	for _, tc := range cases {
		tc := tc

		t.Run(string(tc.provider)+"/override_enables_default_dropped", func(t *testing.T) {
			if tc.provider == schemas.Anthropic {
				t.Skip("Anthropic accepts all known betas by default")
			}
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
				AnthropicBetaHeader: {tc.droppedByDefault},
			})
			overrides := map[string]bool{tc.droppedByDefaultPfx: true}
			got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), tc.provider, overrides)
			if len(got) != 1 || got[0] != tc.droppedByDefault {
				t.Fatalf("expected override to enable %q for %s, got %v", tc.droppedByDefault, tc.provider, got)
			}
		})

		t.Run(string(tc.provider)+"/override_disables_default_allowed", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
				AnthropicBetaHeader: {tc.allowedByDefault},
			})
			overrides := map[string]bool{tc.allowedByDefaultPfx: false}
			got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), tc.provider, overrides)
			if len(got) != 0 {
				t.Fatalf("expected override to disable %q for %s, got %v", tc.allowedByDefault, tc.provider, got)
			}
		})

		t.Run(string(tc.provider)+"/override_only_affects_targeted_prefix", func(t *testing.T) {
			const otherAllowed = "interleaved-thinking-2025-05-14"
			if tc.allowedByDefaultPfx == AnthropicInterleavedThinkingBetaHeaderPrefix {
				t.Skip("test fixture uses interleaved-thinking as the allowed beta")
			}
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
				AnthropicBetaHeader: {tc.allowedByDefault + "," + otherAllowed},
			})
			overrides := map[string]bool{tc.allowedByDefaultPfx: false}
			got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), tc.provider, overrides)
			if len(got) != 1 || got[0] != otherAllowed {
				t.Fatalf("expected only %q to survive for %s, got %v", otherAllowed, tc.provider, got)
			}
		})

		t.Run(string(tc.provider)+"/override_works_through_merge_with_provider_extra_headers", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
				AnthropicBetaHeader: {tc.allowedByDefault},
			})
			providerExtra := map[string]string{
				AnthropicBetaHeader: tc.allowedByDefault,
			}
			overrides := map[string]bool{tc.allowedByDefaultPfx: false}
			got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, schemas.NewSecretVarMap(providerExtra)), tc.provider, overrides)
			if len(got) != 0 {
				t.Fatalf("expected override to drop %q from merged sources for %s, got %v", tc.allowedByDefault, tc.provider, got)
			}
		})
	}
}

func TestStripUnsupportedFieldsFromRawBody(t *testing.T) {
	t.Run("diagnostics_gated_via_feature_map", func(t *testing.T) {
		// diagnostics enables cache diagnostics (cache-diagnosis-2026-04-07,
		// diagnostics.previous_message_id) — Claude API only. Only Anthropic direct
		// keeps it; every other provider strips it fail-closed via Diagnostics=false.
		const body = `{"model":"claude-opus-4-7","diagnostics":{"previous_message_id":null}}`
		// Anthropic keeps it.
		result, err := StripUnsupportedFieldsFromRawBody([]byte(body), schemas.Anthropic, "claude-opus-4-7", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "diagnostics") {
			t.Errorf("expected diagnostics to be kept for Anthropic, got: %s", string(result))
		}
		// Azure, Bedrock, Vertex strip it.
		for _, provider := range []schemas.ModelProvider{schemas.Azure, schemas.Bedrock, schemas.Vertex} {
			result, err := StripUnsupportedFieldsFromRawBody([]byte(body), provider, "claude-opus-4-7", false)
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", provider, err)
			}
			if providerUtils.JSONFieldExists(result, "diagnostics") {
				t.Errorf("expected diagnostics to be stripped for %s, got: %s", provider, string(result))
			}
		}
	})

	t.Run("safeguards_gated_via_feature_map", func(t *testing.T) {
		// safeguards is the Claude Code auto-mode classifier request field —
		// supported providers retain it for Sonnet 5 / Opus 4.7+ / Fable only.
		const body = `{"model":"claude-opus-4-8","safeguards":{"check":"auto_mode"}}`
		const haikuBody = `{"model":"claude-haiku-4-5","safeguards":{"check":"auto_mode"}}`
		result, err := StripUnsupportedFieldsFromRawBody([]byte(body), schemas.Anthropic, "claude-opus-4-8", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "safeguards") {
			t.Errorf("expected safeguards to be kept for Anthropic, got: %s", string(result))
		}
		// Anthropic direct is model-gated too: haiku is outside the auto-mode set.
		result, err = StripUnsupportedFieldsFromRawBody([]byte(haikuBody), schemas.Anthropic, "claude-haiku-4-5", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "safeguards") {
			t.Errorf("expected safeguards to be stripped for Anthropic on haiku, got: %s", string(result))
		}
		// Cloud surfaces retain safeguards on supported models with the required beta.
		for _, provider := range []schemas.ModelProvider{schemas.Azure, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex} {
			for _, b := range []string{body, haikuBody} {
				result, err := StripUnsupportedFieldsFromRawBody([]byte(b), provider, "", false)
				if err != nil {
					t.Fatalf("unexpected error for %s: %v", provider, err)
				}
				if providerUtils.JSONFieldExists(result, "safeguards") != (b == body) {
					t.Errorf("unexpected safeguards model gate on %s, got: %s", provider, string(result))
				}
			}
		}
	})

	t.Run("bedrock_strips_new_request_level_fields", func(t *testing.T) {
		// Raw body with every new typed field. Targeting Bedrock: speed (no FastMode),
		// inference_geo (no InferenceGeo), mcp_servers (no MCP), container.skills
		// (no Skills), top-level cache_control.scope (no PromptCachingScope),
		// output_config.task_budget (no TaskBudgets). All should be stripped.
		input := []byte(`{
			"model":"claude-opus-4-6",
			"speed":"fast",
			"inference_geo":"us-east-1",
			"mcp_servers":[{"type":"url","url":"https://example.com","name":"x"}],
			"container":{"id":"c-1","skills":[{"skill_id":"s","type":"anthropic"}]},
			"cache_control":{"type":"ephemeral","ttl":"5m","scope":"user"},
			"output_config":{"task_budget":{"type":"tokens","total":20000}}
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Bedrock, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, path := range []string{"speed", "inference_geo", "mcp_servers", "container", "cache_control.scope", "output_config.task_budget"} {
			if providerUtils.JSONFieldExists(result, path) {
				t.Errorf("expected %q to be stripped for Bedrock, got: %s", path, string(result))
			}
		}
		// Confirm non-scope cache_control fields are retained.
		if !providerUtils.JSONFieldExists(result, "cache_control.ttl") {
			t.Errorf("expected cache_control.ttl to survive, got: %s", string(result))
		}
	})

	t.Run("vertex_keeps_supported_context_management_edits", func(t *testing.T) {
		// Vertex now accepts context_management with compact (Compaction:true) and
		// clear_tool_uses/clear_thinking (ContextEditing:true) edits. Re-enabled
		// 2026-05-01 (see core/providers/anthropic/types.go:153-168).
		input := []byte(`{"model":"claude-sonnet-4-6","context_management":{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"},{"type":"` + string(ContextManagementEditTypeClearToolUses) + `"}]}}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Vertex, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "context_management") {
			t.Errorf("expected context_management to be kept for Vertex, got: %s", string(result))
		}
	})

	t.Run("anthropic_keeps_context_management_per_edit_type", func(t *testing.T) {
		// Anthropic supports context_management; compact edits are kept, clear edits are also kept.
		input := []byte(`{"model":"claude-sonnet-4-6","context_management":{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"},{"type":"` + string(ContextManagementEditTypeClearToolUses) + `"}]}}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "context_management") {
			t.Errorf("expected context_management to be kept for Anthropic, got: %s", string(result))
		}
	})

	t.Run("vertex_strips_mcp_strict_and_input_examples_via_feature_check", func(t *testing.T) {
		// Vertex: no MCP, no InputExamples, no StructuredOutputs.
		// tool.strict stripped; tool.input_examples stripped; mcp_servers stripped.
		// tool.cache_control.scope stripped (Vertex has no PromptCachingScope).
		input := []byte(`{
			"model":"claude-sonnet-4-6",
			"mcp_servers":[{"type":"url","url":"u","name":"n"}],
			"tools":[{"name":"t1","strict":true,"input_examples":[{"input":{"a":1}}],"cache_control":{"type":"ephemeral","scope":"user"}}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Vertex, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, path := range []string{"mcp_servers", "tools.0.strict", "tools.0.input_examples", "tools.0.cache_control.scope"} {
			if providerUtils.JSONFieldExists(result, path) {
				t.Errorf("expected %q to be stripped for Vertex, got: %s", path, string(result))
			}
		}
		if !providerUtils.JSONFieldExists(result, "tools.0.name") {
			t.Errorf("expected tool name to survive")
		}
	})

	t.Run("vertex_keeps_strict_on_a_key_opted_in_to_structured_outputs", func(t *testing.T) {
		// Vertex serves strict tool use under the structured_outputs partner feature, for Claude 4.5+.
		input := []byte(`{"tools":[{"name":"t1","strict":true,"input_examples":[{"input":{"a":1}}]}]}`)
		for model, want := range map[string]bool{"claude-sonnet-4-6": true, "claude-haiku-5-5": true, "claude-opus-4-1": false} {
			result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Vertex, model, true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := providerUtils.JSONFieldExists(result, "tools.0.strict"); got != want {
				t.Errorf("%s: tools.0.strict kept = %v, want %v; got %s", model, got, want, string(result))
			}
			if providerUtils.JSONFieldExists(result, "tools.0.input_examples") {
				t.Errorf("%s: the opt-in must not keep other unsupported tool fields; got %s", model, string(result))
			}
		}
		// The opt-in exists only on Vertex keys; Mantle never serves strict.
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.BedrockMantle, "claude-opus-4-8", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "tools.0.strict") {
			t.Errorf("expected strict stripped on Bedrock Mantle, got %s", string(result))
		}
	})

	t.Run("bedrock_mantle_strips_strict_keeps_input_examples", func(t *testing.T) {
		// Mantle's native Anthropic surface rejects the structured-outputs beta:
		// tools[].strict 400s with "tools.0.custom.strict: Extra inputs are not
		// permitted". input_examples (tool-examples-2025-10-29) is unaffected.
		input := []byte(`{
			"model":"claude-opus-4-8",
			"tools":[{"name":"t1","strict":false,"input_examples":[{"input":{"a":1}}]}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.BedrockMantle, "claude-opus-4-8", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "tools.0.strict") {
			t.Errorf("expected tools[0].strict to be stripped for Bedrock Mantle, got: %s", string(result))
		}
		if !providerUtils.JSONFieldExists(result, "tools.0.input_examples") {
			t.Errorf("expected tools[0].input_examples to survive on Bedrock Mantle, got: %s", string(result))
		}
	})

	t.Run("bedrock_keeps_input_examples_via_standalone_flag", func(t *testing.T) {
		// Bedrock has InputExamples=true via tool-examples-2025-10-29 and
		// ToolSearch=true via InvokeModel routing (#6825), but
		// AdvancedToolUse=false. input_examples and defer_loading should be
		// KEPT; allowed_callers (bundle-only) should be STRIPPED.
		input := []byte(`{
			"model":"claude-opus-4-6",
			"tools":[{"name":"t1","input_examples":[{"input":{"a":1}}],"defer_loading":true,"allowed_callers":["direct"]}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Bedrock, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, path := range []string{"tools.0.input_examples", "tools.0.defer_loading"} {
			if !providerUtils.JSONFieldExists(result, path) {
				t.Errorf("expected %q to survive on Bedrock, got: %s", path, string(result))
			}
		}
		if providerUtils.JSONFieldExists(result, "tools.0.allowed_callers") {
			t.Errorf("expected tools[0].allowed_callers to be stripped for Bedrock (AdvancedToolUse bundle unsupported), got: %s", string(result))
		}
	})

	t.Run("speed_stripped_on_non_opus_46_even_on_anthropic", func(t *testing.T) {
		// Model gate: fast-mode is Opus 4.6 only per docs. Even on Anthropic
		// direct where FastMode=true, targeting a different model must strip.
		input := []byte(`{"model":"claude-sonnet-4-6","speed":"fast"}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "speed") {
			t.Errorf("expected speed stripped for non-Opus-4.6 model on Anthropic, got: %s", string(result))
		}
	})

	t.Run("anthropic_direct_is_noop", func(t *testing.T) {
		// Anthropic supports everything — body should survive untouched.
		input := []byte(`{"model":"claude-opus-4-6","speed":"fast","mcp_servers":[{"type":"url","url":"u","name":"n"}],"container":{"id":"c"},"tools":[{"name":"t","defer_loading":true,"input_examples":[{"input":{"a":1}}]}]}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, path := range []string{"speed", "mcp_servers", "container", "tools.0.defer_loading", "tools.0.input_examples"} {
			if !providerUtils.JSONFieldExists(result, path) {
				t.Errorf("expected %q preserved on Anthropic direct, got: %s", path, string(result))
			}
		}
	})

	t.Run("nested_scope_stripped_on_messages_and_system", func(t *testing.T) {
		// Nested scope on system blocks and message blocks must also be stripped
		// when the provider lacks PromptCachingScope.
		input := []byte(`{
			"model":"claude-opus-4-6",
			"system":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"user"}}],
			"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral","scope":"global"}}]}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Bedrock, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, path := range []string{"system.0.cache_control.scope", "messages.0.content.0.cache_control.scope"} {
			if providerUtils.JSONFieldExists(result, path) {
				t.Errorf("expected nested %q stripped, got: %s", path, string(result))
			}
		}
	})

	t.Run("unknown_provider_is_safe_noop", func(t *testing.T) {
		input := []byte(`{"model":"claude-opus-4-6","speed":"fast"}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.ModelProvider("custom"), "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "speed") {
			t.Errorf("expected speed preserved for unknown provider (safe default), got: %s", string(result))
		}
	})

	t.Run("container_empty_skills_stripped_but_container_preserved", func(t *testing.T) {
		// Skills=false provider (Bedrock), ContainerBasic=true.
		// skills:[] is a caller oversight — strip the empty key, preserve container.
		input := []byte(`{"model":"claude-opus-4-6","container":{"id":"c-1","skills":[]}}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Bedrock, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "container.skills") {
			t.Errorf("expected empty container.skills stripped on Skills=false provider, got: %s", string(result))
		}
		if !providerUtils.JSONFieldExists(result, "container.id") {
			t.Errorf("expected container.id preserved (bare form still valid), got: %s", string(result))
		}
	})

	t.Run("container_nonempty_skills_drops_whole_container", func(t *testing.T) {
		// Non-empty skills signals caller intent; provider doesn't support — drop container.
		input := []byte(`{"model":"claude-opus-4-6","container":{"id":"c-1","skills":[{"skill_id":"s","type":"anthropic"}]}}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Bedrock, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providerUtils.JSONFieldExists(result, "container") {
			t.Errorf("expected whole container dropped for non-empty skills on Skills=false, got: %s", string(result))
		}
	})

	t.Run("container_empty_skills_on_skills_capable_provider_preserved", func(t *testing.T) {
		// On Anthropic direct (Skills=true), the empty skills array must be preserved
		// as-is — our strip logic only fires when !features.Skills.
		input := []byte(`{"model":"claude-opus-4-6","container":{"id":"c-1","skills":[]}}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-opus-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !providerUtils.JSONFieldExists(result, "container.skills") {
			t.Errorf("expected container.skills preserved on Skills=true provider, got: %s", string(result))
		}
	})

	t.Run("advisor_tool_model_prefix_stripped", func(t *testing.T) {
		// Clients that read Bifrost's model catalog (e.g. Claude Code's /advisor)
		// embed "anthropic/<id>" in the advisor tool's model field. Anthropic's
		// upstream rejects that with `tools.N.model: anthropic/...`. The sanitizer
		// should rewrite to the bare id.
		input := []byte(`{
			"model":"claude-sonnet-4-6",
			"tools":[
				{"name":"Bash","description":"x","input_schema":{"type":"object"}},
				{"type":"advisor_20260301","name":"advisor","model":"anthropic/claude-opus-4-7"}
			]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := providerUtils.GetJSONField(result, "tools.1.model").String(); got != "claude-opus-4-7" {
			t.Errorf("expected tools.1.model to be stripped to 'claude-opus-4-7', got %q (full: %s)", got, string(result))
		}
		// Function tool without a model field must be untouched.
		if providerUtils.JSONFieldExists(result, "tools.0.model") {
			t.Errorf("unexpected model field on function tool: %s", string(result))
		}
	})

	t.Run("advisor_tool_bare_model_passes_through", func(t *testing.T) {
		// Bare model ids must not be rewritten — ParseModelString only splits on
		// known-provider prefixes, so "claude-opus-4-7" stays as-is.
		input := []byte(`{
			"model":"claude-sonnet-4-6",
			"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-7"}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := providerUtils.GetJSONField(result, "tools.0.model").String(); got != "claude-opus-4-7" {
			t.Errorf("expected bare model id to pass through unchanged, got %q", got)
		}
	})

	t.Run("advisor_tool_unknown_prefix_passes_through", func(t *testing.T) {
		// Namespaced model ids that aren't a Bifrost provider prefix (e.g.
		// "meta-llama/Llama-3.1-8B") must be preserved verbatim. ParseModelString
		// already encodes this rule; the test pins the behavior at the tool level.
		input := []byte(`{
			"model":"claude-sonnet-4-6",
			"tools":[{"type":"advisor_20260301","name":"advisor","model":"some-namespace/custom-model"}]
		}`)
		result, err := StripUnsupportedFieldsFromRawBody(input, schemas.Anthropic, "claude-sonnet-4-6", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := providerUtils.GetJSONField(result, "tools.0.model").String(); got != "some-namespace/custom-model" {
			t.Errorf("expected unknown-prefix model to pass through, got %q", got)
		}
	})
}

// TestStripUnsupportedAnthropicFields_DiagnosticsGating mirrors the raw-path
// diagnostics test on the typed path. Claude Code sends
// diagnostics.previous_message_id on every request; the /anthropic integration
// force-disables raw-body passthrough for non-native providers, so a Bedrock or
// Vertex request reaches the typed sanitizer and 400s with
// "diagnostics: Extra inputs are not permitted" if the field survives.
func TestStripUnsupportedAnthropicFields_DiagnosticsGating(t *testing.T) {
	t.Run("anthropic_keeps_diagnostics", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model:       "claude-opus-4-7",
			Diagnostics: &AnthropicDiagnostics{PreviousMessageID: nil},
		}
		stripUnsupportedAnthropicFields(req, schemas.Anthropic, "claude-opus-4-7", false)
		if req.Diagnostics == nil {
			t.Error("expected diagnostics preserved for Anthropic")
		}
	})

	t.Run("non_native_providers_strip_diagnostics", func(t *testing.T) {
		for _, provider := range []schemas.ModelProvider{schemas.Azure, schemas.Bedrock, schemas.Vertex} {
			req := &AnthropicMessageRequest{
				Model:       "claude-opus-4-7",
				Diagnostics: &AnthropicDiagnostics{PreviousMessageID: nil},
			}
			stripUnsupportedAnthropicFields(req, provider, "claude-opus-4-7", false)
			if req.Diagnostics != nil {
				t.Errorf("expected diagnostics stripped for %s", provider)
			}
		}
	})
}

// TestStripUnsupportedAnthropicFields_ContainerSkillsGating mirrors the raw-path
// tests above on the typed path — ensures the typed sanitizer treats explicit
// empty skills arrays as a stripable (not drop-triggering) signal.
func TestStripUnsupportedAnthropicFields_ContainerSkillsGating(t *testing.T) {
	t.Run("empty_skills_on_skills_false_provider_strips_skills_keeps_container", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model: "claude-opus-4-6",
			Container: &AnthropicContainer{
				ContainerObject: &AnthropicContainerObject{
					ID:     schemas.Ptr("c-1"),
					Skills: []AnthropicContainerSkill{}, // explicit empty
				},
			},
		}
		stripUnsupportedAnthropicFields(req, schemas.Bedrock, "claude-opus-4-6", false)
		if req.Container == nil {
			t.Fatalf("expected container preserved (bare form valid with empty skills), got nil")
		}
		if req.Container.ContainerObject == nil || req.Container.ContainerObject.Skills != nil {
			t.Errorf("expected skills cleared on Skills=false, got %v", req.Container.ContainerObject)
		}
	})

	t.Run("nonempty_skills_on_skills_false_provider_drops_container", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model: "claude-opus-4-6",
			Container: &AnthropicContainer{
				ContainerObject: &AnthropicContainerObject{
					ID:     schemas.Ptr("c-1"),
					Skills: []AnthropicContainerSkill{{SkillID: "s", Type: "anthropic"}},
				},
			},
		}
		stripUnsupportedAnthropicFields(req, schemas.Bedrock, "claude-opus-4-6", false)
		if req.Container != nil {
			t.Errorf("expected whole container dropped for non-empty skills on Skills=false, got %v", req.Container)
		}
	})

	t.Run("empty_skills_on_skills_true_provider_preserved", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model: "claude-opus-4-6",
			Container: &AnthropicContainer{
				ContainerObject: &AnthropicContainerObject{
					ID:     schemas.Ptr("c-1"),
					Skills: []AnthropicContainerSkill{},
				},
			},
		}
		stripUnsupportedAnthropicFields(req, schemas.Anthropic, "claude-opus-4-6", false)
		if req.Container == nil || req.Container.ContainerObject == nil {
			t.Fatalf("expected container preserved on Skills=true provider, got %v", req.Container)
		}
		if req.Container.ContainerObject.Skills == nil {
			t.Errorf("expected empty skills preserved on Skills=true provider (not nilled)")
		}
	})
}

// TestStripUnsupportedAnthropicFields_ToolSearchGating covers #5xxx: defer_loading
// used to be gated on AdvancedToolUse (the advanced-tool-use-2025-11-20 bundle), but
// per current Anthropic docs defer_loading now has its own beta
// (tool-search-tool-2025-10-19) and must be gated on ToolSearch instead. Vertex is a
// real example where the two flags diverge: ToolSearch=true, AdvancedToolUse=false.
func TestStripUnsupportedAnthropicFields_ToolSearchGating(t *testing.T) {
	t.Run("vertex_tool_search_true_advanced_tool_use_false_keeps_defer_loading", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model: "claude-sonnet-4-5",
			Tools: []AnthropicTool{
				{Name: "search", DeferLoading: schemas.Ptr(true)},
			},
		}
		stripUnsupportedAnthropicFields(req, schemas.Vertex, "claude-sonnet-4-5", false)
		if req.Tools[0].DeferLoading == nil || !*req.Tools[0].DeferLoading {
			t.Errorf("expected defer_loading to survive for Vertex (ToolSearch=true), got %v", req.Tools[0].DeferLoading)
		}
	})

	t.Run("bedrock_tool_search_true_keeps_defer_loading", func(t *testing.T) {
		// defer_loading rides on tool search, which Bedrock serves via
		// InvokeModel routing (#6825), so it survives stripping.
		req := &AnthropicMessageRequest{
			Model: "claude-sonnet-4-5",
			Tools: []AnthropicTool{
				{Name: "search", DeferLoading: schemas.Ptr(true)},
			},
		}
		stripUnsupportedAnthropicFields(req, schemas.Bedrock, "claude-sonnet-4-5", false)
		if req.Tools[0].DeferLoading == nil || !*req.Tools[0].DeferLoading {
			t.Errorf("expected defer_loading to survive for Bedrock (ToolSearch=true via InvokeModel routing), got %v", req.Tools[0].DeferLoading)
		}
	})

	t.Run("github_copilot_keeps_defer_loading", func(t *testing.T) {
		// Copilot serves tool search without the beta header, so the body survives.
		req := &AnthropicMessageRequest{
			Model: "claude-opus-5.5",
			Tools: []AnthropicTool{{Name: "search", DeferLoading: schemas.Ptr(true)}},
		}
		stripUnsupportedAnthropicFields(req, schemas.GithubCopilot, "claude-opus-5.5", false)
		if req.Tools[0].DeferLoading == nil || !*req.Tools[0].DeferLoading {
			t.Errorf("expected defer_loading to survive for GitHub Copilot, got %v", req.Tools[0].DeferLoading)
		}
	})
}

// TestToolSearchBetaHeaderPerProvider pins that GitHub Copilot serves tool search but answers
// 400 "unsupported beta header(s): tool-search-tool-2025-10-19" to the header, whether Bifrost
// derives it from defer_loading or the client (Claude Code) sends it.
func TestToolSearchBetaHeaderPerProvider(t *testing.T) {
	for provider, want := range map[schemas.ModelProvider]bool{
		schemas.Anthropic:     true,
		schemas.Vertex:        true,
		schemas.GithubCopilot: false,
	} {
		t.Run(string(provider), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			AddMissingBetaHeadersToContext(ctx, &AnthropicMessageRequest{
				Tools: []AnthropicTool{{Name: "search", DeferLoading: schemas.Ptr(true)}},
			}, provider)
			var derived []string
			if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
				derived = extraHeaders[AnthropicBetaHeader]
			}
			if got := slices.Contains(derived, AnthropicToolSearchBetaHeader); got != want {
				t.Errorf("derived from defer_loading = %v, want %v (headers %v)", got, want, derived)
			}

			forwarded := FilterBetaHeadersForProvider([]string{AnthropicToolSearchBetaHeader, AnthropicAdvancedToolUseBetaHeader}, provider)
			if got := slices.Contains(forwarded, AnthropicToolSearchBetaHeader); got != want {
				t.Errorf("client header forwarded = %v, want %v (got %v)", got, want, forwarded)
			}
			// Copilot serves tool search under advanced-tool-use, so that header must survive.
			if provider == schemas.GithubCopilot && !slices.Contains(forwarded, AnthropicAdvancedToolUseBetaHeader) {
				t.Errorf("advanced-tool-use must still be forwarded, got %v", forwarded)
			}
		})
	}
}

// TestStripUnsupportedAnthropicFields_StrictGating covers the typed path for
// tools[].strict. Mantle's native Anthropic surface rejects the field outright
// ("tools.0.custom.strict: Extra inputs are not permitted"), including the
// strict:false the AI SDK emits, so both values must be cleared there.
func TestStripUnsupportedAnthropicFields_StrictGating(t *testing.T) {
	for _, strict := range []bool{true, false} {
		t.Run(fmt.Sprintf("bedrock_mantle_strips_strict_%t", strict), func(t *testing.T) {
			req := &AnthropicMessageRequest{
				Model: "claude-opus-4-8",
				Tools: []AnthropicTool{{Name: "t1", Strict: schemas.Ptr(strict)}},
			}
			stripUnsupportedAnthropicFields(req, schemas.BedrockMantle, "claude-opus-4-8", false)
			if req.Tools[0].Strict != nil {
				t.Errorf("expected strict cleared for Bedrock Mantle, got %v", *req.Tools[0].Strict)
			}
			if req.Tools[0].Name != "t1" {
				t.Errorf("expected tool otherwise untouched, got %+v", req.Tools[0])
			}
		})
	}

	t.Run("anthropic_keeps_strict", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model: "claude-opus-4-8",
			Tools: []AnthropicTool{{Name: "t1", Strict: schemas.Ptr(true)}},
		}
		stripUnsupportedAnthropicFields(req, schemas.Anthropic, "claude-opus-4-8", false)
		if req.Tools[0].Strict == nil || !*req.Tools[0].Strict {
			t.Errorf("expected strict preserved on StructuredOutputs=true provider, got %v", req.Tools[0].Strict)
		}
	})
}

func TestStripAutoInjectableTools(t *testing.T) {
	t.Run("code_execution_without_web_search_preserved", func(t *testing.T) {
		// code_execution alone should NOT be stripped (no web_search/web_fetch to trigger auto-injection)
		input := []byte(`{"model":"claude-opus-4-6","tools":[{"type":"custom","name":"my_tool"},{"type":"code_execution_20250825","name":"code_execution"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools (preserved), got %d", len(arr))
		}
	})

	t.Run("code_execution_with_web_search_stripped", func(t *testing.T) {
		// code_execution should be stripped when web_search is present (auto-injection conflict)
		input := []byte(`{"tools":[{"type":"code_execution_20250825","name":"code_execution"},{"type":"web_search_20260209","name":"web_search"},{"type":"custom","name":"my_tool"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools, got %d", len(arr))
		}
		if arr[0].Get("name").String() != "web_search" {
			t.Errorf("expected first tool to be 'web_search', got '%s'", arr[0].Get("name").String())
		}
		if arr[1].Get("name").String() != "my_tool" {
			t.Errorf("expected second tool to be 'my_tool', got '%s'", arr[1].Get("name").String())
		}
	})

	t.Run("code_execution_with_web_fetch_stripped", func(t *testing.T) {
		// code_execution should be stripped when web_fetch is present
		input := []byte(`{"tools":[{"type":"code_execution_20250825","name":"code_execution"},{"type":"web_fetch_20250305","name":"web_fetch"},{"type":"custom","name":"my_tool"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools, got %d", len(arr))
		}
		if arr[0].Get("name").String() != "web_fetch" {
			t.Errorf("expected first tool to be 'web_fetch', got '%s'", arr[0].Get("name").String())
		}
		if arr[1].Get("name").String() != "my_tool" {
			t.Errorf("expected second tool to be 'my_tool', got '%s'", arr[1].Get("name").String())
		}
	})

	t.Run("web_search_alone_preserved", func(t *testing.T) {
		// web_search without code_execution should be preserved entirely
		input := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"},{"type":"custom","name":"search"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools (preserved), got %d", len(arr))
		}
	})

	t.Run("web_fetch_alone_preserved", func(t *testing.T) {
		// web_fetch without code_execution should be preserved entirely
		input := []byte(`{"tools":[{"type":"web_fetch_20250305","name":"web_fetch"},{"type":"custom","name":"fetch"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools (preserved), got %d", len(arr))
		}
	})

	t.Run("preserves_custom_tools_only", func(t *testing.T) {
		input := []byte(`{"tools":[{"type":"custom","name":"tool_a"},{"type":"custom","name":"tool_b"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 2 {
			t.Fatalf("expected 2 tools, got %d", len(arr))
		}
	})

	t.Run("no_tools_key", func(t *testing.T) {
		input := []byte(`{"model":"claude-opus-4-6","messages":[]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result) != string(input) {
			t.Errorf("expected body unchanged, got %s", string(result))
		}
	})

	t.Run("empty_tools_array", func(t *testing.T) {
		input := []byte(`{"tools":[]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result) != string(input) {
			t.Errorf("expected body unchanged, got %s", string(result))
		}
	})

	t.Run("code_execution_and_web_search_only_strips_code_execution", func(t *testing.T) {
		// When only code_execution + web_search (newer version), strip code_execution, keep web_search
		// Note: web_search_20260209 auto-injects code_execution, so explicit code_execution is stripped
		input := []byte(`{"model":"test","tools":[{"type":"code_execution_20250825","name":"code_execution"},{"type":"web_search_20260209","name":"web_search"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 1 {
			t.Fatalf("expected 1 tool, got %d", len(arr))
		}
		if arr[0].Get("name").String() != "web_search" {
			t.Errorf("expected remaining tool to be 'web_search', got '%s'", arr[0].Get("name").String())
		}
	})

	t.Run("strips_code_execution_keeps_web_search_and_custom", func(t *testing.T) {
		input := []byte(`{"tools":[{"type":"code_execution_20250825","name":"code_execution"},{"type":"custom","name":"my_tool"},{"type":"web_search_20260209","name":"web_search"},{"type":"custom","name":"other_tool"}]}`)
		result, err := StripAutoInjectableTools(input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tools := providerUtils.GetJSONField(result, "tools")
		arr := tools.Array()
		if len(arr) != 3 {
			t.Fatalf("expected 3 tools, got %d", len(arr))
		}
		if arr[0].Get("name").String() != "my_tool" {
			t.Errorf("expected first tool to be 'my_tool', got '%s'", arr[0].Get("name").String())
		}
		if arr[1].Get("name").String() != "web_search" {
			t.Errorf("expected second tool to be 'web_search', got '%s'", arr[1].Get("name").String())
		}
		if arr[2].Get("name").String() != "other_tool" {
			t.Errorf("expected third tool to be 'other_tool', got '%s'", arr[2].Get("name").String())
		}
	})
}

func TestAnthropicToolUnmarshalJSON_MCPToolset(t *testing.T) {
	t.Run("mcp_toolset is properly unmarshaled", func(t *testing.T) {
		data := []byte(`{
			"type": "mcp_toolset",
			"mcp_server_name": "example-mcp",
			"default_config": {"enabled": false},
			"configs": {
				"search_events": {"enabled": true},
				"create_event": {"enabled": true, "defer_loading": true}
			}
		}`)

		var tool AnthropicTool
		if err := sonic.Unmarshal(data, &tool); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}

		if tool.MCPToolset == nil {
			t.Fatal("expected MCPToolset to be populated, got nil")
		}
		if tool.MCPToolset.Type != "mcp_toolset" {
			t.Errorf("expected type 'mcp_toolset', got %q", tool.MCPToolset.Type)
		}
		if tool.MCPToolset.MCPServerName != "example-mcp" {
			t.Errorf("expected mcp_server_name 'example-mcp', got %q", tool.MCPToolset.MCPServerName)
		}
		if tool.MCPToolset.DefaultConfig == nil || tool.MCPToolset.DefaultConfig.Enabled == nil || *tool.MCPToolset.DefaultConfig.Enabled != false {
			t.Error("expected default_config.enabled to be false")
		}
		if len(tool.MCPToolset.Configs) != 2 {
			t.Fatalf("expected 2 configs, got %d", len(tool.MCPToolset.Configs))
		}
		if tool.MCPToolset.Configs["search_events"] == nil || *tool.MCPToolset.Configs["search_events"].Enabled != true {
			t.Error("expected search_events to be enabled")
		}
		if tool.MCPToolset.Configs["create_event"] == nil || tool.MCPToolset.Configs["create_event"].DeferLoading == nil || *tool.MCPToolset.Configs["create_event"].DeferLoading != true {
			t.Error("expected create_event defer_loading to be true")
		}
	})

	t.Run("regular tool is not affected by mcp_toolset unmarshal", func(t *testing.T) {
		data := []byte(`{
			"name": "get_weather",
			"description": "Get weather info",
			"input_schema": {"type": "object", "properties": {}}
		}`)

		var tool AnthropicTool
		if err := sonic.Unmarshal(data, &tool); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}

		if tool.MCPToolset != nil {
			t.Error("expected MCPToolset to be nil for regular tool")
		}
		if tool.Name != "get_weather" {
			t.Errorf("expected name 'get_weather', got %q", tool.Name)
		}
	})

	t.Run("mcp_toolset round-trips through marshal/unmarshal", func(t *testing.T) {
		original := AnthropicTool{
			MCPToolset: &AnthropicMCPToolsetTool{
				Type:          "mcp_toolset",
				MCPServerName: "test-server",
				DefaultConfig: &AnthropicMCPToolsetConfig{Enabled: new(false)},
				Configs: map[string]*AnthropicMCPToolsetConfig{
					"tool_a": {Enabled: new(true)},
				},
			},
		}

		marshaled, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("unexpected marshal error: %v", err)
		}

		var restored AnthropicTool
		if err := sonic.Unmarshal(marshaled, &restored); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}

		if restored.MCPToolset == nil {
			t.Fatal("expected MCPToolset to be populated after round-trip")
		}
		if restored.MCPToolset.MCPServerName != "test-server" {
			t.Errorf("expected mcp_server_name 'test-server', got %q", restored.MCPToolset.MCPServerName)
		}
		if len(restored.MCPToolset.Configs) != 1 {
			t.Fatalf("expected 1 config, got %d", len(restored.MCPToolset.Configs))
		}
	})

	t.Run("tools array with mixed regular and mcp_toolset tools", func(t *testing.T) {
		data := []byte(`[
			{"name": "get_weather", "description": "Get weather"},
			{"type": "mcp_toolset", "mcp_server_name": "my-mcp"},
			{"type": "computer_20251124", "name": "computer"}
		]`)

		var tools []AnthropicTool
		if err := sonic.Unmarshal(data, &tools); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}

		if len(tools) != 3 {
			t.Fatalf("expected 3 tools, got %d", len(tools))
		}

		// First: regular tool
		if tools[0].Name != "get_weather" {
			t.Errorf("expected first tool name 'get_weather', got %q", tools[0].Name)
		}
		if tools[0].MCPToolset != nil {
			t.Error("expected first tool MCPToolset to be nil")
		}

		// Second: mcp_toolset
		if tools[1].MCPToolset == nil {
			t.Fatal("expected second tool MCPToolset to be populated")
		}
		if tools[1].MCPToolset.MCPServerName != "my-mcp" {
			t.Errorf("expected mcp_server_name 'my-mcp', got %q", tools[1].MCPToolset.MCPServerName)
		}

		// Third: typed tool (computer)
		if tools[2].MCPToolset != nil {
			t.Error("expected third tool MCPToolset to be nil")
		}
	})
}

func TestGetRequestBodyForResponses_RawBodyStripsFallbacks(t *testing.T) {
	rawBody := []byte(`{"model":"claude-sonnet-4-5","max_tokens":1024,"messages":[{"role":"user","content":"hello"}],"fallbacks":["claude-haiku-4-5"],"temperature":0.7}`)

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

	request := &schemas.BifrostResponsesRequest{
		Provider:       schemas.Anthropic,
		Model:          "claude-sonnet-4-5",
		RawRequestBody: rawBody,
	}

	result, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
		Provider:    schemas.Anthropic,
		IsStreaming: false,
	})
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr)
	}

	if providerUtils.GetJSONField(result, "fallbacks").Exists() {
		t.Error("expected 'fallbacks' to be absent from raw-body output")
	}

	// Other fields must survive the round-trip
	if !providerUtils.GetJSONField(result, "model").Exists() {
		t.Error("expected 'model' to be present")
	}
	if !providerUtils.GetJSONField(result, "max_tokens").Exists() {
		t.Error("expected 'max_tokens' to be present")
	}
	if !providerUtils.GetJSONField(result, "temperature").Exists() {
		t.Error("expected 'temperature' to be present")
	}
}

// TestAnthropicFallbackEntry_UnmarshalJSON verifies the overloaded "fallbacks"
// field disambiguates Bifrost cross-provider strings from Anthropic native objects.
func TestAnthropicFallbackEntry_UnmarshalJSON(t *testing.T) {
	t.Run("string entry is a Bifrost fallback", func(t *testing.T) {
		var e AnthropicFallbackEntry
		if err := sonic.Unmarshal([]byte(`"openai/gpt-4o"`), &e); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if e.Native != nil {
			t.Errorf("expected Native nil, got %+v", e.Native)
		}
		if e.BifrostModel != "openai/gpt-4o" {
			t.Errorf("expected BifrostModel openai/gpt-4o, got %q", e.BifrostModel)
		}
	})

	t.Run("object entry is a native fallback", func(t *testing.T) {
		var e AnthropicFallbackEntry
		if err := sonic.Unmarshal([]byte(`{"model":"claude-opus-4-8","max_tokens":512}`), &e); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if e.BifrostModel != "" {
			t.Errorf("expected empty BifrostModel, got %q", e.BifrostModel)
		}
		if e.Native == nil || e.Native.Model != "claude-opus-4-8" {
			t.Fatalf("expected native model claude-opus-4-8, got %+v", e.Native)
		}
		if e.Native.MaxTokens == nil || *e.Native.MaxTokens != 512 {
			t.Errorf("expected max_tokens 512, got %+v", e.Native.MaxTokens)
		}
	})

	t.Run("marshal round-trips both forms", func(t *testing.T) {
		str := AnthropicFallbackEntry{BifrostModel: "anthropic/claude-sonnet-4-5"}
		if data, err := sonic.Marshal(str); err != nil {
			t.Fatalf("marshal string: %v", err)
		} else if string(data) != `"anthropic/claude-sonnet-4-5"` {
			t.Errorf("unexpected string marshal: %s", data)
		}
		obj := AnthropicFallbackEntry{Native: &AnthropicNativeFallback{Model: "claude-opus-4-8"}}
		if data, err := sonic.Marshal(obj); err != nil {
			t.Fatalf("marshal object: %v", err)
		} else if !gjson.GetBytes(data, "model").Exists() {
			t.Errorf("expected object marshal with model, got: %s", data)
		}
	})
}

// TestAnthropicMessageRequest_NativeFallbacksParse is the regression for the
// reported "Invalid JSON": a request carrying Anthropic's native fallbacks shape
// must parse instead of failing to unmarshal into the old []string field.
func TestAnthropicMessageRequest_NativeFallbacksParse(t *testing.T) {
	body := []byte(`{"model":"claude-fable-5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"fallbacks":[{"model":"claude-opus-4-8"}]}`)

	var req AnthropicMessageRequest
	if err := sonic.Unmarshal(body, &req); err != nil {
		t.Fatalf("native fallbacks must parse, got error: %v", err)
	}
	native := req.nativeFallbacks()
	if len(native) != 1 || native[0].Model != "claude-opus-4-8" {
		t.Fatalf("expected one native fallback claude-opus-4-8, got %+v", native)
	}
	if len(req.bifrostFallbackModels()) != 0 {
		t.Errorf("expected no bifrost fallbacks, got %v", req.bifrostFallbackModels())
	}

	// Bifrost string form still parses as a cross-provider fallback.
	var bifrostReq AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{"model":"anthropic/claude-sonnet-4-5","fallbacks":["openai/gpt-4o"]}`), &bifrostReq); err != nil {
		t.Fatalf("bifrost fallbacks must parse, got error: %v", err)
	}
	if got := bifrostReq.bifrostFallbackModels(); len(got) != 1 || got[0] != "openai/gpt-4o" {
		t.Errorf("expected bifrost fallback openai/gpt-4o, got %v", got)
	}
	if len(bifrostReq.nativeFallbacks()) != 0 {
		t.Errorf("expected no native fallbacks, got %v", bifrostReq.nativeFallbacks())
	}
}

// TestToBifrostResponsesRequest_FallbacksRouting verifies fallbacks route by shape:
// Bifrost strings become BifrostResponsesRequest.Fallbacks; native objects are
// carried in ExtraParams for verbatim forwarding to Anthropic.
func TestToBifrostResponsesRequest_FallbacksRouting(t *testing.T) {
	t.Run("native objects go to ExtraParams", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model:     "claude-fable-5",
			MaxTokens: 1024,
			Fallbacks: &AnthropicFallbacks{Entries: []AnthropicFallbackEntry{{Native: &AnthropicNativeFallback{Model: "claude-opus-4-8"}}}},
		}
		out := req.ToBifrostResponsesRequest(nil)
		if len(out.Fallbacks) != 0 {
			t.Errorf("expected no bifrost fallbacks, got %+v", out.Fallbacks)
		}
		native, ok := out.Params.ExtraParams["fallbacks"].([]AnthropicNativeFallback)
		if !ok || len(native) != 1 || native[0].Model != "claude-opus-4-8" {
			t.Fatalf("expected native fallback in ExtraParams, got %#v", out.Params.ExtraParams["fallbacks"])
		}
	})

	t.Run("bifrost strings go to Fallbacks", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model:     "anthropic/claude-sonnet-4-5",
			Fallbacks: &AnthropicFallbacks{Entries: []AnthropicFallbackEntry{{BifrostModel: "openai/gpt-4o"}}},
		}
		out := req.ToBifrostResponsesRequest(nil)
		if len(out.Fallbacks) != 1 || out.Fallbacks[0].Provider != schemas.OpenAI || out.Fallbacks[0].Model != "gpt-4o" {
			t.Fatalf("expected parsed bifrost fallback openai/gpt-4o, got %+v", out.Fallbacks)
		}
		if _, exists := out.Params.ExtraParams["fallbacks"]; exists {
			t.Errorf("expected no native fallbacks in ExtraParams")
		}
	})
}

// TestAddMissingBetaHeadersToContext_ServerSideFallback verifies the beta header
// is auto-added for native fallbacks on Anthropic and gated off on providers that
// do not support the feature.
func TestAddMissingBetaHeadersToContext_ServerSideFallback(t *testing.T) {
	t.Run("anthropic adds the beta header", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		req := &AnthropicMessageRequest{
			Fallbacks: &AnthropicFallbacks{Entries: []AnthropicFallbackEntry{{Native: &AnthropicNativeFallback{Model: "claude-opus-4-8"}}}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Anthropic)
		extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if !slices.Contains(extraHeaders[AnthropicBetaHeader], AnthropicServerSideFallbackBetaHeader) {
			t.Errorf("expected %q, got %v", AnthropicServerSideFallbackBetaHeader, extraHeaders[AnthropicBetaHeader])
		}
	})

	t.Run("vertex does not add the beta header", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		req := &AnthropicMessageRequest{
			Fallbacks: &AnthropicFallbacks{Entries: []AnthropicFallbackEntry{{Native: &AnthropicNativeFallback{Model: "claude-opus-4-8"}}}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Vertex)
		extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if slices.Contains(extraHeaders[AnthropicBetaHeader], AnthropicServerSideFallbackBetaHeader) {
			t.Errorf("did not expect server-side-fallback header on Vertex, got %v", extraHeaders[AnthropicBetaHeader])
		}
	})

	t.Run("bifrost string fallbacks do not add the beta header", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		req := &AnthropicMessageRequest{
			Fallbacks: &AnthropicFallbacks{Entries: []AnthropicFallbackEntry{{BifrostModel: "openai/gpt-4o"}}},
		}
		AddMissingBetaHeadersToContext(ctx, req, schemas.Anthropic)
		extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if slices.Contains(extraHeaders[AnthropicBetaHeader], AnthropicServerSideFallbackBetaHeader) {
			t.Errorf("did not expect server-side-fallback header for bifrost fallbacks, got %v", extraHeaders[AnthropicBetaHeader])
		}
	})
}

// TestBuildAnthropicResponsesRequestBody_NativeFallbacks covers the end-to-end
// body assembly for both the raw-passthrough and typed paths.
func TestBuildAnthropicResponsesRequestBody_NativeFallbacks(t *testing.T) {
	t.Run("raw path preserves native fallbacks and injects beta header", func(t *testing.T) {
		rawBody := []byte(`{"model":"claude-fable-5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"fallbacks":[{"model":"claude-opus-4-8"}]}`)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		request := &schemas.BifrostResponsesRequest{
			Provider:       schemas.Anthropic,
			Model:          "claude-fable-5",
			RawRequestBody: rawBody,
		}
		result, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
			Provider: schemas.Anthropic,
		})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		fb := gjson.GetBytes(result, "fallbacks")
		if !fb.IsArray() || len(fb.Array()) != 1 || fb.Array()[0].Get("model").String() != "claude-opus-4-8" {
			t.Errorf("expected native fallbacks preserved, got: %s", fb.Raw)
		}
		extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if !slices.Contains(extraHeaders[AnthropicBetaHeader], AnthropicServerSideFallbackBetaHeader) {
			t.Errorf("expected beta header injected, got %v", extraHeaders[AnthropicBetaHeader])
		}
	})

	t.Run("raw path still strips bifrost string fallbacks", func(t *testing.T) {
		rawBody := []byte(`{"model":"claude-sonnet-4-5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"fallbacks":["anthropic/claude-haiku-4-5"]}`)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		request := &schemas.BifrostResponsesRequest{
			Provider:       schemas.Anthropic,
			Model:          "claude-sonnet-4-5",
			RawRequestBody: rawBody,
		}
		result, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
			Provider: schemas.Anthropic,
		})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		if gjson.GetBytes(result, "fallbacks").Exists() {
			t.Errorf("expected bifrost fallbacks stripped, got: %s", result)
		}
	})

	t.Run("typed path emits native fallbacks and injects beta header", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		maxTokens := 1024
		request := &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-fable-5",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			Params: &schemas.ResponsesParameters{
				MaxOutputTokens: &maxTokens,
				ExtraParams: map[string]interface{}{
					"fallbacks": []AnthropicNativeFallback{{Model: "claude-opus-4-8"}},
				},
			},
		}
		result, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
			Provider: schemas.Anthropic,
		})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		fb := gjson.GetBytes(result, "fallbacks")
		if !fb.IsArray() || len(fb.Array()) != 1 || fb.Array()[0].Get("model").String() != "claude-opus-4-8" {
			t.Errorf("expected native fallbacks emitted, got: %s", fb.Raw)
		}
		extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if !slices.Contains(extraHeaders[AnthropicBetaHeader], AnthropicServerSideFallbackBetaHeader) {
			t.Errorf("expected beta header injected, got %v", extraHeaders[AnthropicBetaHeader])
		}
	})
}

func TestApplyMCPToolsetConfigToBifrostTool(t *testing.T) {
	t.Run("allowlist pattern merges correctly", func(t *testing.T) {
		bifrostTool := &schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeMCP,
			ResponsesToolMCP: &schemas.ResponsesToolMCP{
				ServerLabel: "test-server",
				ServerURL:   schemas.Ptr("https://example.com/mcp"),
			},
		}

		toolset := &AnthropicMCPToolsetTool{
			Type:          "mcp_toolset",
			MCPServerName: "test-server",
			DefaultConfig: &AnthropicMCPToolsetConfig{Enabled: schemas.Ptr(false)},
			Configs: map[string]*AnthropicMCPToolsetConfig{
				"search": {Enabled: new(true)},
				"create": {Enabled: schemas.Ptr(true)},
				"delete": {Enabled: schemas.Ptr(false)},
			},
		}

		applyMCPToolsetConfigToBifrostTool(bifrostTool, toolset)

		if bifrostTool.ResponsesToolMCP.AllowedTools == nil {
			t.Fatal("expected AllowedTools to be set")
		}
		allowedNames := bifrostTool.ResponsesToolMCP.AllowedTools.ToolNames
		if len(allowedNames) != 2 {
			t.Fatalf("expected 2 allowed tools, got %d: %v", len(allowedNames), allowedNames)
		}
		// Check that both "search" and "create" are present (order may vary due to map iteration)
		found := map[string]bool{}
		for _, name := range allowedNames {
			found[name] = true
		}
		if !found["search"] || !found["create"] {
			t.Errorf("expected allowed tools to contain 'search' and 'create', got %v", allowedNames)
		}
	})

	t.Run("all enabled by default does not set allowlist", func(t *testing.T) {
		bifrostTool := &schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeMCP,
			ResponsesToolMCP: &schemas.ResponsesToolMCP{
				ServerLabel: "test-server",
			},
		}

		toolset := &AnthropicMCPToolsetTool{
			Type:          "mcp_toolset",
			MCPServerName: "test-server",
			// No default_config (defaults to enabled=true)
		}

		applyMCPToolsetConfigToBifrostTool(bifrostTool, toolset)

		if bifrostTool.ResponsesToolMCP.AllowedTools != nil {
			t.Error("expected AllowedTools to be nil when all tools are enabled by default")
		}
	})

	t.Run("nil inputs are handled safely", func(t *testing.T) {
		// Should not panic
		applyMCPToolsetConfigToBifrostTool(nil, nil)
		applyMCPToolsetConfigToBifrostTool(&schemas.ResponsesTool{}, nil)
	})
}

func TestSupportsAdaptiveThinking(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"claude-opus-4-8-20260601", true},
		{"claude-opus-4.8-20260601", true},
		{"claude-opus-4-7-20260401", true},
		{"claude-opus-4.7-20260401", true},
		{"claude-opus-4-6-20250514", true},
		{"claude-opus-4.6-20250514", true},
		// Opus 5: shares Opus 4.8's adaptive-only surface.
		{"claude-opus-5", true},
		{"claude-opus-5-20260601", true},
		{"global.anthropic.claude-opus-5", true},
		{"claude-sonnet-4-6-20250514", true},
		{"claude-sonnet-4.6-20250514", true},
		// Sonnet 5+: adaptive is the only thinking-on mode.
		{"claude-sonnet-5", true},
		{"claude-sonnet-5-20260101", true},
		{"global.anthropic.claude-sonnet-5", true},
		// Fable/Mythos family: adaptive thinking is always on.
		{"claude-fable-5", true},
		{"claude-mythos-5", true},
		{"claude-mythos-preview", true},
		{"global.anthropic.claude-fable-5", true},
		// Haiku 5+: adaptive is the only thinking-on mode.
		{"claude-haiku-5-5", true},
		{"anthropic.claude-haiku-5-5", true},
		{"claude-haiku-5-5@default", true},
		{"claude-opus-4-5-20241022", false},
		{"claude-sonnet-4-5-20241022", false},
		{"claude-haiku-4-5-20251001", false},
		{"claude-haiku-4-6-20250514", false}, // haiku does not support adaptive
		{"claude-haiku-4-7-20260401", false}, // haiku, not opus
		{"claude-haiku-4-8-20260601", false}, // haiku, not opus
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			got := schemas.ResolveModelCaps(schemas.Anthropic, tt.model).SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(tt.model))
			if got != tt.expected {
				t.Errorf("schemas.ResolveModelCaps(schemas.Anthropic, %q).SupportsAdaptiveThinking() = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestIsFableFamily pins the Fable/Mythos family predicate. These models share
// Opus 4.7+'s adaptive-only / no-sampling surface and additionally reject
// thinking:{type:"disabled"}.
func TestIsFableFamily(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"claude-fable-5", true},
		{"claude-mythos-5", true},
		{"claude-mythos-preview", true},
		{"global.anthropic.claude-fable-5", true},
		{"anthropic.claude-mythos-5-v1", true},
		// Not Fable/Mythos.
		{"claude-opus-4-8", false},
		{"claude-opus-4-7", false},
		{"claude-sonnet-4-6", false},
		{"claude-haiku-4-5", false},
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := IsFableFamily(tt.model); got != tt.expected {
				t.Errorf("IsFableFamily(%q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestIsSonnet5Plus pins the Sonnet 5 predicate. Sonnet 5 adopts the Opus 4.7+
// request surface (adaptive-only thinking, temperature/top_p/top_k removed). The
// "sonnet-5" substring must NOT match "sonnet-4-5" or "3-5-sonnet".
func TestIsSonnet5Plus(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"claude-sonnet-5", true},
		{"claude-sonnet-5-20260101", true},
		{"Claude-Sonnet-5", true},
		{"global.anthropic.claude-sonnet-5", true},
		{"anthropic.claude-sonnet-5-v1", true},
		{"claude-sonnet-5@20260101", true},
		// Must NOT match older Sonnets or other families.
		{"claude-sonnet-4-5", false},
		{"claude-sonnet-4-5-20250929", false},
		{"claude-sonnet-4-6", false},
		{"claude-3-5-sonnet-20241022", false},
		{"claude-opus-4-8", false},
		{"claude-fable-5", false},
		{"claude-haiku-4-5", false},
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := IsSonnet5Plus(tt.model); got != tt.expected {
				t.Errorf("IsSonnet5Plus(%q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestIsHaiku5Plus pins the Haiku 5 predicate. Haiku 5.5 shares the Sonnet 5+
// request surface (adaptive-only thinking, temperature/top_p/top_k removed). The
// "haiku-5" substring must NOT match "haiku-4-5" or "3-5-haiku".
func TestIsHaiku5Plus(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"claude-haiku-5-5", true},
		{"Claude-Haiku-5-5", true},
		{"claude-haiku-5.5", true},
		{"anthropic.claude-haiku-5-5", true},
		{"global.anthropic.claude-haiku-5-5", true},
		{"claude-haiku-5-5@default", true},
		{"databricks-claude-haiku-5-5", true},
		// Must NOT match older Haikus or other families.
		{"claude-haiku-4-5", false},
		{"claude-haiku-4-5-20251001", false},
		{"anthropic.claude-haiku-4-5-20251001-v1:0", false},
		{"claude-3-5-haiku-20241022", false},
		{"claude-sonnet-5-5", false},
		{"claude-opus-5", false},
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := IsHaiku5Plus(tt.model); got != tt.expected {
				t.Errorf("IsHaiku5Plus(%q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestIsOpus5Plus pins the Opus 5 predicate. Opus 5 shares Opus 4.8's request
// surface (adaptive-only thinking, temperature/top_p/top_k removed, fast mode,
// effort, mid-conversation system). The "opus-5" substring must NOT match
// "opus-4-5" / "opus-4.5".
func TestIsOpus5Plus(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"claude-opus-5", true},
		{"claude-opus-5-20260601", true},
		{"Claude-Opus-5", true},
		{"global.anthropic.claude-opus-5", true},
		{"anthropic.claude-opus-5-v1", true},
		{"claude-opus-5@20260601", true},
		// Must NOT match Opus 4.5 or other families.
		{"claude-opus-4-5", false},
		{"claude-opus-4.5-20251101", false},
		{"claude-opus-4-5-20251101", false},
		{"claude-opus-4-8", false},
		{"claude-sonnet-5", false},
		{"claude-fable-5", false},
		{"claude-haiku-4-5", false},
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := IsOpus5Plus(tt.model); got != tt.expected {
				t.Errorf("IsOpus5Plus(%q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestIsAdaptiveOnlyThinkingModel covers the union gate used for the thinking
// and sampling-parameter surfaces: Opus 4.7+ OR Sonnet 5+ OR the Fable/Mythos family.
func TestIsAdaptiveOnlyThinkingModel(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		// Opus 4.7+ (including Opus 5).
		{"claude-opus-4-8", true},
		{"claude-opus-4-7", true},
		{"claude-opus-4.8-20260601", true},
		{"claude-opus-5", true},
		{"claude-opus-5-20260601", true},
		{"global.anthropic.claude-opus-5", true},
		// Sonnet 5+.
		{"claude-sonnet-5", true},
		{"claude-sonnet-5-20260101", true},
		{"global.anthropic.claude-sonnet-5", true},
		// Fable/Mythos.
		{"claude-fable-5", true},
		{"claude-mythos-5", true},
		{"claude-mythos-preview", true},
		// Haiku 5+.
		{"claude-haiku-5-5", true},
		{"global.anthropic.claude-haiku-5-5", true},
		// Adaptive-capable but NOT adaptive-only (budget_tokens still accepted).
		{"claude-opus-4-6", false},
		{"claude-sonnet-4-6", false},
		// Sonnet 4.5 must NOT match the "sonnet-5" substring gate.
		{"claude-sonnet-4-5", false},
		{"claude-sonnet-4-5-20250929", false},
		// Other.
		{"claude-opus-4-5", false},
		{"claude-haiku-4-5", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := schemas.ResolveModelCaps(schemas.Anthropic, tt.model).AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(tt.model)); got != tt.expected {
				t.Errorf("schemas.ResolveModelCaps(schemas.Anthropic, %q).AdaptiveOnlyThinking() = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestSupportsFastMode pins the helper against Anthropic's fast-mode docs.
// TestSupportsMidConversationSystem pins the helper: Anthropic API from Opus 4.8,
// cloud hosts from Claude 5 (verified live), no beta header required.
func TestSupportsMidConversationSystem(t *testing.T) {
	tests := []struct {
		provider schemas.ModelProvider
		model    string
		expected bool
	}{
		// Supported: Anthropic provider + Opus 4.8 (and Opus 5).
		{schemas.Anthropic, "claude-opus-4-8", true},
		{schemas.Anthropic, "claude-opus-4.8-20260601", true},
		{schemas.Anthropic, "claude-opus-4-8-20260601", true},
		{schemas.Anthropic, "claude-opus-5", true},
		{schemas.Anthropic, "claude-opus-5-20260601", true},
		// Cloud hosts: Claude 5 only, not Opus 4.8.
		{schemas.Bedrock, "global.anthropic.claude-opus-4-8", false},
		{schemas.Vertex, "claude-opus-4-8", false},
		{schemas.Bedrock, "global.anthropic.claude-opus-5", true},
		{schemas.Vertex, "claude-opus-5", true},
		{schemas.Azure, "claude-opus-5-5", true},
		{schemas.BedrockMantle, "anthropic.claude-haiku-5-5", true},
		{schemas.Vertex, "claude-sonnet-5", false},
		{schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", false},
		{schemas.OpenRouter, "anthropic/claude-opus-5-5", false},
		// Not supported: Anthropic but Opus 4.7 (feature is 4.8+ only).
		{schemas.Anthropic, "claude-opus-4-7", false},
		{schemas.Anthropic, "claude-opus-4.7-20260401", false},
		// Not supported: other model families.
		{schemas.Anthropic, "claude-sonnet-4-8", false},
		{schemas.Anthropic, "claude-haiku-4-8", false},
		// Supported: Fable/Mythos family (Anthropic provider). Fable post-dates
		// Opus 4.8 and supports mid-conversation system messages.
		{schemas.Anthropic, "claude-fable-5", true},
		{schemas.Anthropic, "claude-mythos-5", true},
		// Fable on cloud hosts; Mythos stays Anthropic-only.
		{schemas.Bedrock, "claude-fable-5", true},
		{schemas.Vertex, "claude-fable-5", true},
		{schemas.Vertex, "claude-mythos-5", false},
		// Defensive cases.
		{schemas.Anthropic, "", false},
		{"", "claude-opus-4-8", false},
	}

	for _, tt := range tests {
		name := string(tt.provider) + "/" + tt.model
		t.Run(name, func(t *testing.T) {
			got := schemas.ResolveModelCaps(tt.provider, tt.model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(tt.provider, tt.model))
			if got != tt.expected {
				t.Errorf("SupportsMidConversationSystem(%q, %q) = %v, want %v", tt.provider, tt.model, got, tt.expected)
			}
		})
	}
}

// Supported: Opus 4.6, Opus 4.7, Opus 4.8. All other models return false.
func TestSupportsFastMode(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		// Supported models.
		{"claude-opus-4-6", true},
		{"claude-opus-4.6-20250514", true},
		{"claude-opus-4-7", true},
		{"claude-opus-4.7-20260401", true},
		{"claude-opus-4-8", true},
		{"claude-opus-4.8-20260601", true},
		// Opus 5: fast mode via IsOpus47Plus.
		{"claude-opus-5", true},
		{"claude-opus-5-20260601", true},
		// Bedrock / Vertex prefixed IDs.
		{"global.anthropic.claude-opus-4-6", true},
		{"global.anthropic.claude-opus-4-7", true},
		{"global.anthropic.claude-opus-4-8", true},
		{"global.anthropic.claude-opus-5", true},
		// Not supported — other model families.
		{"claude-sonnet-4-6", false},
		{"claude-haiku-4-5", false},
		{"claude-opus-4-5", false},
		{"claude-opus-4-1", false},
		// Fable/Mythos do NOT support fast mode (Opus 4.6/4.7/4.8 only).
		{"claude-fable-5", false},
		{"claude-mythos-5", false},
		{"claude-mythos-preview", false},
		// Defensive cases.
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			got := schemas.ResolveModelCaps(schemas.Anthropic, tt.model).SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, tt.model))
			if got != tt.expected {
				t.Errorf("SupportsFastMode(schemas.Anthropic, %q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestDefaultSupportsFastModePerProvider pins the per-host model lists: the
// Claude API serves Opus 4.6 / 4.7+, Vertex serves Claude Fable 5.2 only.
// Source: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/partner-models/claude/fast-mode
func TestDefaultSupportsFastModePerProvider(t *testing.T) {
	tests := []struct {
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{schemas.Vertex, "claude-fable-5-2", true},
		{schemas.Vertex, "claude-fable-5-2@20261001", true},
		{schemas.Vertex, "claude-fable-5.2", true},
		{schemas.Vertex, "claude-fable-5-1", false},
		{schemas.Vertex, "claude-fable-5", false},
		{schemas.Vertex, "claude-opus-4-6", false},
		{schemas.Vertex, "claude-opus-5", false},
		{schemas.Anthropic, "claude-fable-5-2", false},
		{schemas.Anthropic, "claude-opus-4-6", true},
		{schemas.Bedrock, "claude-opus-4-7", true}, // model gate only; Bedrock's FastMode flag still strips it
	}
	for _, tt := range tests {
		t.Run(string(tt.provider)+"/"+tt.model, func(t *testing.T) {
			if got := DefaultSupportsFastMode(tt.provider, tt.model); got != tt.want {
				t.Errorf("DefaultSupportsFastMode(%s, %q) = %v, want %v", tt.provider, tt.model, got, tt.want)
			}
		})
	}
}

// TestVertexFastMode drives speed:"fast" through the Vertex request builder on
// both the typed and the raw-body path. Vertex keeps the field for Fable 5.2,
// strips it for every other model, and never carries the fast-mode-* beta,
// which Vertex does not use, even when the client sends it.
func TestVertexFastMode(t *testing.T) {
	betas := func(body []byte) []string {
		var out []string
		for _, v := range providerUtils.GetJSONField(body, "anthropic_beta").Array() {
			out = append(out, v.String())
		}
		return out
	}
	build := func(t *testing.T, model string, raw bool) []byte {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			AnthropicBetaHeader: {AnthropicFastModeBetaHeader},
		})
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    makeSimpleInput("hi"),
			Params:   &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"speed": "fast"}},
		}
		if raw {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			req.RawRequestBody = []byte(`{"model":"` + model + `","speed":"fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
		}
		body, err := BuildAnthropicResponsesRequestBody(ctx, req, AnthropicRequestBuildConfig{Provider: schemas.Vertex, Model: model})
		if err != nil {
			t.Fatalf("build: %v", err.Error.Message)
		}
		return body
	}
	for _, raw := range []bool{false, true} {
		path := "typed"
		if raw {
			path = "raw"
		}
		t.Run(path+"/fable-5-2 keeps speed", func(t *testing.T) {
			body := build(t, "claude-fable-5-2", raw)
			if got := providerUtils.GetJSONField(body, "speed").String(); got != "fast" {
				t.Fatalf("speed = %q, want fast; body=%s", got, body)
			}
			if slices.Contains(betas(body), AnthropicFastModeBetaHeader) {
				t.Fatalf("fast-mode beta must not reach Vertex; body=%s", body)
			}
		})
		t.Run(path+"/opus-4-6 strips speed", func(t *testing.T) {
			body := build(t, "claude-opus-4-6", raw)
			if providerUtils.JSONFieldExists(body, "speed") {
				t.Fatalf("speed must be stripped for a model Vertex does not serve fast; body=%s", body)
			}
		})
	}
	if slices.Contains(FilterBetaHeadersForProvider([]string{AnthropicFastModeBetaHeader}, schemas.Vertex), AnthropicFastModeBetaHeader) {
		t.Fatal("FilterBetaHeadersForProvider kept fast-mode beta for Vertex")
	}
	if !slices.Contains(FilterBetaHeadersForProvider([]string{AnthropicFastModeBetaHeader}, schemas.Anthropic), AnthropicFastModeBetaHeader) {
		t.Fatal("FilterBetaHeadersForProvider dropped fast-mode beta for Anthropic")
	}
}

// TestSupportsEffortParameter pins the helper against the explicit doc list
// at https://platform.claude.com/docs/en/build-with-claude/effort:
// "Mythos Preview, Opus 4.8, Opus 4.7, Opus 4.6, Sonnet 5, Sonnet 4.6, Opus 4.5".
func TestSupportsEffortParameter(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		// Supported per docs.
		{"claude-fable-5", true},
		{"claude-mythos-5", true},
		{"claude-mythos-preview", true},
		{"global.anthropic.claude-fable-5", true},
		{"claude-opus-4-8", true},
		{"claude-opus-4.8-20260601", true},
		{"claude-opus-5", true},
		{"claude-opus-5-20260601", true},
		{"global.anthropic.claude-opus-5", true},
		{"claude-opus-4-7", true},
		{"claude-opus-4.7-20260401", true},
		{"claude-opus-4-6", true},
		{"claude-opus-4.6-20250514", true},
		{"claude-sonnet-4-6", true},
		{"claude-sonnet-4.6-20250514", true},
		{"claude-sonnet-5", true},
		{"claude-sonnet-5-20260101", true},
		{"global.anthropic.claude-sonnet-5", true},
		{"claude-opus-4-5", true},
		{"claude-opus-4.5-20251101", true},
		{"claude-opus-4-5-20251101", true},
		{"claude-haiku-5-5", true},
		{"anthropic.claude-haiku-5-5", true},
		{"claude-haiku-5-5@default", true},
		// Bedrock + Vertex IDs for supported models keep the substring shape.
		{"anthropic.claude-opus-4-8-v1", true},
		{"anthropic.claude-opus-4-7-v1", true},
		{"global.anthropic.claude-sonnet-4-6", true},
		{"claude-opus-4-8@20260601", true},
		{"claude-opus-4-7@20260401", true},
		// Not supported - the failing case from the upstream 400.
		{"claude-haiku-4-5", false},
		{"claude-haiku-4-5-20251001", false},
		{"anthropic.claude-haiku-4-5-20251001-v1:0", false},
		{"claude-haiku-4-6-20250514", false},
		// Sonnet < 4.6 not in the supported list.
		{"claude-sonnet-4-5", false},
		{"claude-sonnet-4-5-20250929", false},
		{"claude-sonnet-4-20250514", false},
		// Opus < 4.5 not in the supported list.
		{"claude-opus-4-1", false},
		{"claude-opus-4-1-20250805", false},
		{"claude-opus-4-20250514", false},
		// Pre-4 generation.
		{"claude-3-5-sonnet-20241022", false},
		{"claude-3-opus", false},
		// Defensive cases.
		{"", false},
		{"some-non-claude-model", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			got := schemas.ResolveModelCaps(schemas.Anthropic, tt.model).SupportsNativeEffort(DefaultSupportsNativeEffort(tt.model))
			if got != tt.expected {
				t.Errorf("SupportsEffortParameter(schemas.Anthropic, %q) = %v, want %v", tt.model, got, tt.expected)
			}
		})
	}
}

// TestStripUnsupportedAnthropicFields_EffortGating exercises the typed path:
// effort is removed for non-supporting models and the empty parent is cleaned
// up; supporting models keep the effort value untouched.
func TestStripUnsupportedAnthropicFields_EffortGating(t *testing.T) {
	highEffort := "high"
	mediumEffort := "medium"

	tests := []struct {
		name       string
		model      string
		req        *AnthropicMessageRequest
		wantEffort *string
		wantOCNil  bool
	}{
		{
			name:  "haiku 4.5 strips effort and drops empty output_config",
			model: "claude-haiku-4-5",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: nil,
			wantOCNil:  true,
		},
		{
			name:  "opus 4.5 keeps effort (SupportsNativeEffort)",
			model: "claude-opus-4-5",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &mediumEffort},
			},
			wantEffort: &mediumEffort,
			wantOCNil:  false,
		},
		{
			name:  "sonnet 4.6 keeps effort",
			model: "claude-sonnet-4-6",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: &highEffort,
			wantOCNil:  false,
		},
		{
			name:  "sonnet 5 keeps effort",
			model: "claude-sonnet-5",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: &highEffort,
			wantOCNil:  false,
		},
		{
			name:  "opus 4.8 keeps effort",
			model: "claude-opus-4-8",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: &highEffort,
			wantOCNil:  false,
		},
		{
			name:  "opus 4.7 keeps effort",
			model: "claude-opus-4-7",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: &highEffort,
			wantOCNil:  false,
		},
		{
			name:  "sonnet 4.5 strips effort",
			model: "claude-sonnet-4-5",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{Effort: &highEffort},
			},
			wantEffort: nil,
			wantOCNil:  true,
		},
		{
			name:  "haiku 4.5 strips effort but preserves sibling Format",
			model: "claude-haiku-4-5",
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{
					Effort: &highEffort,
					Format: json.RawMessage(`{"type":"json_schema"}`),
				},
			},
			wantEffort: nil,
			wantOCNil:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stripUnsupportedAnthropicFields(tt.req, schemas.Anthropic, tt.model, false)
			if tt.wantOCNil {
				if tt.req.OutputConfig != nil {
					t.Fatalf("expected OutputConfig nil, got %+v", tt.req.OutputConfig)
				}
				return
			}
			if tt.req.OutputConfig == nil {
				t.Fatalf("expected OutputConfig non-nil")
			}
			gotEffort := tt.req.OutputConfig.Effort
			switch {
			case tt.wantEffort == nil && gotEffort != nil:
				t.Errorf("expected Effort nil, got %q", *gotEffort)
			case tt.wantEffort != nil && gotEffort == nil:
				t.Errorf("expected Effort %q, got nil", *tt.wantEffort)
			case tt.wantEffort != nil && gotEffort != nil && *tt.wantEffort != *gotEffort:
				t.Errorf("expected Effort %q, got %q", *tt.wantEffort, *gotEffort)
			}
		})
	}
}

// TestStripUnsupportedFieldsFromRawBody_EffortGating exercises the raw-bytes
// path. Same gating semantics as the typed path; verifies the JSON delete
// also drops an empty output_config parent.
func TestStripUnsupportedFieldsFromRawBody_EffortGating(t *testing.T) {
	tests := []struct {
		name           string
		model          string
		body           string
		wantHasEffort  bool
		wantHasOCField bool
	}{
		{
			name:           "haiku 4.5 strips effort and drops parent",
			model:          "claude-haiku-4-5",
			body:           `{"model":"claude-haiku-4-5","output_config":{"effort":"high"}}`,
			wantHasEffort:  false,
			wantHasOCField: false,
		},
		{
			name:           "opus 4.5 keeps effort",
			model:          "claude-opus-4-5",
			body:           `{"model":"claude-opus-4-5","output_config":{"effort":"high"}}`,
			wantHasEffort:  true,
			wantHasOCField: true,
		},
		{
			name:           "sonnet 4.6 keeps effort",
			model:          "claude-sonnet-4-6",
			body:           `{"model":"claude-sonnet-4-6","output_config":{"effort":"medium"}}`,
			wantHasEffort:  true,
			wantHasOCField: true,
		},
		{
			name:           "sonnet 5 keeps effort",
			model:          "claude-sonnet-5",
			body:           `{"model":"claude-sonnet-5","output_config":{"effort":"medium"}}`,
			wantHasEffort:  true,
			wantHasOCField: true,
		},
		{
			name:           "haiku 4.5 strips effort but keeps sibling format",
			model:          "claude-haiku-4-5",
			body:           `{"model":"claude-haiku-4-5","output_config":{"effort":"high","format":{"type":"json_schema"}}}`,
			wantHasEffort:  false,
			wantHasOCField: true,
		},
		{
			name:           "model fallback - haiku 4.5 inferred from body when arg empty",
			model:          "",
			body:           `{"model":"claude-haiku-4-5-20251001","output_config":{"effort":"high"}}`,
			wantHasEffort:  false,
			wantHasOCField: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := StripUnsupportedFieldsFromRawBody([]byte(tt.body), schemas.Anthropic, tt.model, false)
			if err != nil {
				t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
			}
			haveEffort := providerUtils.JSONFieldExists(out, "output_config.effort")
			if haveEffort != tt.wantHasEffort {
				t.Errorf("output_config.effort present=%v, want %v; body=%s", haveEffort, tt.wantHasEffort, string(out))
			}
			haveOC := providerUtils.JSONFieldExists(out, "output_config")
			if haveOC != tt.wantHasOCField {
				t.Errorf("output_config present=%v, want %v; body=%s", haveOC, tt.wantHasOCField, string(out))
			}
		})
	}
}

// A kept output_config.effort snaps onto the model's ladder: Opus 4.5 takes
// low/medium/high, Opus/Sonnet 4.6 add max, Opus 4.7+ add xhigh. Claude Code
// defaults to xhigh, which a retargeted request carries onto older models.
func TestStripUnsupportedFields_EffortLevelClamp(t *testing.T) {
	tests := []struct {
		model, effort, want string
	}{
		{"claude-opus-4-5", "xhigh", "high"},
		{"claude-opus-4-5", "max", "high"},
		{"claude-opus-4-5-20251101", "medium", "medium"},
		{"claude-opus-4-6", "xhigh", "max"},
		{"claude-sonnet-4-6", "max", "max"},
		{"claude-opus-4-7", "xhigh", "xhigh"},
		{"claude-opus-5-5", "max", "max"},
		{"claude-haiku-5-5", "low", "low"},
		{"claude-haiku-5-5", "xhigh", "xhigh"},
		{"claude-haiku-5-5", "max", "max"},
	}
	for _, tt := range tests {
		t.Run(tt.model+"/"+tt.effort+"/raw", func(t *testing.T) {
			body := []byte(`{"model":"` + tt.model + `","output_config":{"effort":"` + tt.effort + `"}}`)
			out, err := StripUnsupportedFieldsFromRawBody(body, schemas.Anthropic, tt.model, false)
			if err != nil {
				t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
			}
			if got := providerUtils.GetJSONField(out, "output_config.effort").String(); got != tt.want {
				t.Errorf("output_config.effort = %q, want %q; body=%s", got, tt.want, out)
			}
		})
		t.Run(tt.model+"/"+tt.effort+"/typed", func(t *testing.T) {
			req := &AnthropicMessageRequest{Model: tt.model, OutputConfig: &AnthropicOutputConfig{Effort: new(tt.effort)}}
			stripUnsupportedAnthropicFields(req, schemas.Anthropic, tt.model, false)
			if req.OutputConfig == nil || req.OutputConfig.Effort == nil || *req.OutputConfig.Effort != tt.want {
				t.Errorf("OutputConfig = %+v, want effort %q", req.OutputConfig, tt.want)
			}
		})
	}

	t.Run("datasheet_ladder_wins", func(t *testing.T) {
		model := "claude-opus-4-5-ladder-override"
		setOverride(t, model, schemas.ModelCapabilities{ReasoningEffortLevels: []string{"low", "medium", "high", "xhigh"}})
		body := []byte(`{"model":"` + model + `","output_config":{"effort":"xhigh"}}`)
		out, err := StripUnsupportedFieldsFromRawBody(body, schemas.Anthropic, model, false)
		if err != nil {
			t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
		}
		if got := providerUtils.GetJSONField(out, "output_config.effort").String(); got != "xhigh" {
			t.Errorf("output_config.effort = %q, want \"xhigh\" from the row's ladder; body=%s", got, out)
		}
	})
}

// TestStripUnsupportedFieldsFromRawBody_PerMessageOutputConfig pins the raw-passthrough
// gate for per-message effort (messages[].output_config, beta
// mid-conversation-output-config-2026-07-01). Claude Code 2.1.285 sends it on a
// text-bearing role:"system" message alongside the top-level output_config; Vertex
// rejects the nested field with "messages.1.output_config: Extra inputs are not
// permitted". Off Anthropic direct (or on a model without per-turn effort) the nested
// field is stripped, the message text and top-level effort survive, and an effort-only
// system message (no content) is dropped whole because it carries nothing else.
func TestStripUnsupportedFieldsFromRawBody_PerMessageOutputConfig(t *testing.T) {
	claudeCodeBody := func(model string) string {
		return `{"model":"` + model + `","max_tokens":1024,"output_config":{"effort":"medium"},"messages":[` +
			`{"role":"user","content":[{"type":"text","text":"hi"}]},` +
			`{"role":"system","content":[{"type":"text","text":"reminder"}],"output_config":{"effort":"medium"}},` +
			`{"role":"user","content":[{"type":"text","text":"go on"}]}]}`
	}
	effortOnlyBody := func(model string) string {
		return `{"model":"` + model + `","max_tokens":1024,"output_config":{"effort":"high"},"messages":[` +
			`{"role":"user","content":[{"type":"text","text":"hi"}]},` +
			`{"role":"system","content":[],"output_config":{"effort":"low"}},` +
			`{"role":"assistant","content":[{"type":"text","text":"ok"}]},` +
			`{"role":"system","content":"","output_config":{"effort":"low"}},` +
			`{"role":"user","content":[{"type":"text","text":"go on"}]}]}`
	}
	// piBody is Pi's shape: the top level pinned to "low" for caching, the active level in a
	// trailing effort-only message after the newest user turn.
	piBody := func(model, thinking string, tail string) string {
		return `{"model":"` + model + `","max_tokens":1024,"thinking":` + thinking + `,"output_config":{"effort":"low"},"messages":[` +
			`{"role":"user","content":"Review this diff."}` + tail + `]}`
	}
	const adaptive = `{"type":"adaptive"}`
	const xhighMarker = `,{"role":"system","content":[],"output_config":{"effort":"xhigh"}}`
	const toolLoop = `,{"role":"system","content":[],"output_config":{"effort":"high"}}` +
		`,{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]}` +
		`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}`
	const userOnly = `[{"role":"user","content":"Review this diff."}]`

	tests := []struct {
		name         string
		provider     schemas.ModelProvider
		model        string
		body         string
		wantKept     bool   // messages[].output_config forwarded verbatim
		wantMessages string // expected messages array when stripped
		wantTop      string // expected top-level effort; "" means unchanged
	}{
		{
			name: "bedrock opus 5 claude code shape", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5", body: claudeCodeBody("global.anthropic.claude-opus-5"),
			wantMessages: `[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"system","content":[{"type":"text","text":"reminder"}]},{"role":"user","content":[{"type":"text","text":"go on"}]}]`,
		},
		{
			name: "mantle opus 5 claude code shape", provider: schemas.BedrockMantle, model: "anthropic.claude-opus-5", body: claudeCodeBody("anthropic.claude-opus-5"),
			wantMessages: `[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"system","content":[{"type":"text","text":"reminder"}]},{"role":"user","content":[{"type":"text","text":"go on"}]}]`,
		},
		{
			name: "vertex sonnet 5 effort-only system messages dropped whole, level moves up", provider: schemas.Vertex, model: "claude-sonnet-5", body: effortOnlyBody("claude-sonnet-5"),
			wantMessages: `[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":[{"type":"text","text":"go on"}]}]`,
			wantTop:      "low",
		},
		{
			name: "anthropic opus 4.8 lacks per-turn effort", provider: schemas.Anthropic, model: "claude-opus-4-8", body: claudeCodeBody("claude-opus-4-8"),
			wantMessages: `[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"system","content":[{"type":"text","text":"reminder"}]},{"role":"user","content":[{"type":"text","text":"go on"}]}]`,
		},
		{name: "anthropic opus 5.5 keeps per-message effort", provider: schemas.Anthropic, model: "claude-opus-5-5", body: claudeCodeBody("claude-opus-5-5"), wantKept: true},
		{name: "anthropic opus 5.5 keeps effort-only system message", provider: schemas.Anthropic, model: "claude-opus-5-5", body: effortOnlyBody("claude-opus-5-5"), wantKept: true},
		{name: "vertex opus 5.5 keeps per-message effort", provider: schemas.Vertex, model: "claude-opus-5-5", body: claudeCodeBody("claude-opus-5-5"), wantKept: true},
		{name: "vertex fable 5.1 keeps per-message effort", provider: schemas.Vertex, model: "claude-fable-5-1", body: claudeCodeBody("claude-fable-5-1"), wantKept: true},
		{name: "azure sonnet 5.5 keeps effort-only system message", provider: schemas.Azure, model: "claude-sonnet-5-5", body: effortOnlyBody("claude-sonnet-5-5"), wantKept: true},
		{name: "bedrock invoke opus 5.5 keeps per-message effort", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5-5", body: claudeCodeBody("global.anthropic.claude-opus-5-5"), wantKept: true},
		{name: "mantle opus 5.5 keeps per-message effort", provider: schemas.BedrockMantle, model: "anthropic.claude-opus-5-5", body: claudeCodeBody("anthropic.claude-opus-5-5"), wantKept: true},
		{name: "anthropic haiku 5.5 keeps pi marker", provider: schemas.Anthropic, model: "claude-haiku-5-5", body: piBody("claude-haiku-5-5", adaptive, xhighMarker), wantKept: true},
		{name: "anthropic fable 5.2 keeps pi marker", provider: schemas.Anthropic, model: "claude-fable-5-2", body: piBody("claude-fable-5-2", adaptive, xhighMarker), wantKept: true},
		{name: "anthropic mythos 5.2 keeps pi marker", provider: schemas.Anthropic, model: "claude-mythos-5-2", body: piBody("claude-mythos-5-2", adaptive, xhighMarker), wantKept: true},
		{name: "vertex opus 5.5 keeps pi marker and the pinned top level", provider: schemas.Vertex, model: "claude-opus-5-5", body: piBody("claude-opus-5-5", adaptive, xhighMarker), wantKept: true},
		{
			name: "bedrock opus 5 pi marker after the newest user turn sets the reply's effort", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5",
			body: piBody("global.anthropic.claude-opus-5", adaptive, xhighMarker), wantMessages: userOnly, wantTop: "xhigh",
		},
		{
			name: "anthropic fable 5 pi marker sets the reply's effort", provider: schemas.Anthropic, model: "claude-fable-5",
			body: piBody("claude-fable-5", adaptive, xhighMarker), wantMessages: userOnly, wantTop: "xhigh",
		},
		{
			name: "opus 4.6 has no xhigh, so the moved level snaps onto its ladder", provider: schemas.Anthropic, model: "claude-opus-4-6",
			body: piBody("claude-opus-4-6", adaptive, xhighMarker), wantMessages: userOnly, wantTop: "max",
		},
		{
			name: "marker after an assistant turn waits for the next user turn", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5",
			body:         piBody("global.anthropic.claude-opus-5", adaptive, `,{"role":"assistant","content":"ok"},{"role":"system","content":[],"output_config":{"effort":"xhigh"}}`),
			wantMessages: `[{"role":"user","content":"Review this diff."},{"role":"assistant","content":"ok"}]`,
		},
		{
			name: "tool loop keeps the level set before the loop", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5",
			body:         piBody("global.anthropic.claude-opus-5", adaptive, toolLoop+xhighMarker),
			wantMessages: `[{"role":"user","content":"Review this diff."},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]`,
			wantTop:      "high",
		},
		{
			name: "tool result with new text counts as a user turn", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5",
			body: piBody("global.anthropic.claude-opus-5", adaptive, `,{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]}`+
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"also check tests"}]}`+xhighMarker),
			wantMessages: `[{"role":"user","content":"Review this diff."},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"also check tests"}]}]`,
			wantTop:      "xhigh",
		},
		{
			name: "thinking disabled keeps the top level", provider: schemas.Bedrock, model: "global.anthropic.claude-opus-5",
			body: piBody("global.anthropic.claude-opus-5", `{"type":"disabled"}`, xhighMarker), wantMessages: userOnly,
		},
		{
			name: "model without top-level effort gets none", provider: schemas.Anthropic, model: "claude-haiku-4-5",
			body:         `{"model":"claude-haiku-4-5","max_tokens":1024,"messages":[{"role":"user","content":"Review this diff."}` + xhighMarker + `]}`,
			wantMessages: userOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := StripUnsupportedFieldsFromRawBody([]byte(tt.body), tt.provider, tt.model, false)
			if err != nil {
				t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
			}
			wantTop := tt.wantTop
			if wantTop == "" {
				wantTop = providerUtils.GetJSONField([]byte(tt.body), "output_config.effort").String()
			}
			if got := providerUtils.GetJSONField(out, "output_config.effort").String(); got != wantTop {
				t.Errorf("top-level output_config.effort = %q, want %q; body=%s", got, wantTop, out)
			}
			gotMessages := providerUtils.GetJSONField(out, "messages").Raw
			if tt.wantKept {
				if want := providerUtils.GetJSONField([]byte(tt.body), "messages").Raw; gotMessages != want {
					t.Errorf("messages changed on a supported pair:\n got %s\nwant %s", gotMessages, want)
				}
				return
			}
			if gotMessages != tt.wantMessages {
				t.Errorf("messages:\n got %s\nwant %s", gotMessages, tt.wantMessages)
			}
		})
	}

	t.Run("hoist creates output_config and keeps its other fields", func(t *testing.T) {
		body := `{"model":"claude-fable-5","max_tokens":64,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[` +
			`{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":"max"}}]}`
		out, err := StripUnsupportedFieldsFromRawBody([]byte(body), schemas.Anthropic, "claude-fable-5", false)
		if err != nil {
			t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
		}
		if got := providerUtils.GetJSONField(out, "output_config").Raw; got != `{"format":{"type":"json_schema","schema":{"type":"object"}},"effort":"max"}` {
			t.Errorf("output_config = %s", got)
		}
		noTop := `{"model":"claude-fable-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":"medium"}}]}`
		out, err = StripUnsupportedFieldsFromRawBody([]byte(noTop), schemas.Anthropic, "claude-fable-5", false)
		if err != nil {
			t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
		}
		if got := providerUtils.GetJSONField(out, "output_config").Raw; got != `{"effort":"medium"}` {
			t.Errorf("output_config = %s, want the hoisted effort", got)
		}
	})
}

// TestStripUnsupportedFieldsFromRawBody_NoPerMessageWorkWithoutCandidates pins the hot
// path: a long Claude Code conversation on a surface that strips per-message effort and
// server-side fallback blocks (Vertex), where no message carries either. Both message
// walks are skipped by byte prefilters, so the strip's allocation must not grow with the
// number of messages. Before the prefilters each walk materialised every message
// (gjson Array) on every request.
func TestStripUnsupportedFieldsFromRawBody_NoPerMessageWorkWithoutCandidates(t *testing.T) {
	build := func(turns int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-opus-5-5","max_tokens":64,"output_config":{"effort":"medium"},"messages":[`)
		for i := range turns {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 200) + `"}]}`)
		}
		b.WriteString(`]}`)
		return b.Bytes()
	}
	strip := func(body []byte) func() {
		return func() {
			if _, err := StripUnsupportedFieldsFromRawBody(body, schemas.Vertex, "claude-opus-5-5", false); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}
	}
	small := memtest.AllocBytesPerOp(strip(build(50)))
	large := memtest.AllocBytesPerOp(strip(build(400)))
	t.Logf("strip allocation: %d B at 50 messages, %d B at 400", small, large)
	if large > small+small/2 {
		t.Fatalf("strip allocation grew with message count on a body with nothing to strip: %d B at 50 messages, %d B at 400", small, large)
	}
}

// TestMayCarryPerMessageOutputConfig pins the byte prefilter as conservative: it may only
// say "no" when no message can carry output_config. False positives are allowed (they fall
// through to the gjson walk); a false negative would forward the field to Vertex.
func TestMayCarryPerMessageOutputConfig(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"no output_config anywhere", `{"messages":[{"role":"user","content":"hi"}]}`, false},
		{"top-level only", `{"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`, false},
		{"top-level only, whitespace", `{ "output_config" : {"effort":"high"}, "messages":[]}`, false},
		{"mentioned inside a string value", `{"output_config":{"effort":"high"},"messages":[{"role":"user","content":"set \"output_config\" please"}]}`, false},
		{"per-message, no top-level", `{"messages":[{"role":"system","content":[],"output_config":{"effort":"low"}}]}`, true},
		{"per-message plus top-level", `{"output_config":{"effort":"high"},"messages":[{"role":"system","content":[],"output_config":{"effort":"low"}}]}`, true},
		{"value exactly output_config (false positive)", `{"output_config":{},"messages":[{"role":"user","content":"output_config"}]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayCarryPerMessageOutputConfig([]byte(tc.body)); got != tc.want {
				t.Fatalf("mayCarryPerMessageOutputConfig = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestStripUnsupportedFieldsFromRawBody_ToolChangeBlocks: tool_addition / tool_removal
// blocks (and a replayed compaction block's tool_changes) belong to the mid-conversation
// tool-changes beta. A surface without it (Vertex rejects "Input tag 'tool_addition' found
// using 'type' does not match any of the expected tags") must not receive them, while the
// surfaces that ship the beta get the messages byte-identical.
func TestStripUnsupportedFieldsFromRawBody_ToolChangeBlocks(t *testing.T) {
	const (
		toolAddition = `{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Skill","description":"d","input_schema":{"type":"object"}}}}`
		toolRemoval  = `{"type":"tool_removal","tool":{"type":"tool_reference","name":"Old"}}`
		userHi       = `{"role":"user","content":[{"type":"text","text":"hi"}]}`
		userGoOn     = `{"role":"user","content":[{"type":"text","text":"go on"}]}`
		assistantOk  = `{"role":"assistant","content":[{"type":"text","text":"ok"}]}`
		reminder     = `{"type":"text","text":"reminder"}`
	)
	build := func(messages ...string) string {
		return `{"model":"claude-opus-5-5","max_tokens":1024,"messages":[` + strings.Join(messages, ",") + `]}`
	}
	systemMsg := func(blocks ...string) string {
		return `{"role":"system","content":[` + strings.Join(blocks, ",") + `]}`
	}
	compaction := func(withChanges bool) string {
		changes := ""
		if withChanges {
			changes = `,"tool_changes":[` + toolAddition + `,` + toolRemoval + `]`
		}
		return `{"role":"assistant","content":[{"type":"compaction","content":"summary"` + changes + `}]}`
	}

	tests := []struct {
		name     string
		body     string
		wantKept bool // messages forwarded byte-identical on a surface that ships the beta
		want     string
	}{
		{
			name: "claude code shape: text plus tool_addition",
			body: build(userHi, systemMsg(reminder, toolAddition), userGoOn),
			want: `[` + userHi + `,` + systemMsg(reminder) + `,` + userGoOn + `]`,
		},
		{
			name: "tool_removal next to text",
			body: build(userHi, systemMsg(toolRemoval, reminder), userGoOn),
			want: `[` + userHi + `,` + systemMsg(reminder) + `,` + userGoOn + `]`,
		},
		{
			name: "tool-change-only system messages are dropped whole",
			body: build(userHi, systemMsg(toolAddition), assistantOk, systemMsg(toolRemoval, toolAddition), userGoOn),
			want: `[` + userHi + `,` + assistantOk + `,` + userGoOn + `]`,
		},
		{
			name: "compaction tool_changes removed, summary kept",
			body: build(userHi, compaction(true), userGoOn),
			want: `[` + userHi + `,` + compaction(false) + `,` + userGoOn + `]`,
		},
		{
			name:     "plain system message untouched",
			body:     build(userHi, systemMsg(reminder), userGoOn),
			wantKept: true,
		},
		{
			name:     "string-content system message untouched",
			body:     build(userHi, `{"role":"system","content":"reminder"}`, userGoOn),
			wantKept: true,
		},
		{
			name:     "no tool-change blocks at all",
			body:     build(userHi, assistantOk, userGoOn),
			wantKept: true,
		},
	}

	for _, p := range []struct {
		provider schemas.ModelProvider
		ships    bool
	}{
		{schemas.DeepSeek, false},
		{schemas.Fireworks, false},
		{schemas.Vertex, true},
		{schemas.Bedrock, true},
		{schemas.Azure, true},
		{schemas.Anthropic, true},
		{schemas.BedrockMantle, true},
	} {
		for _, tt := range tests {
			t.Run(string(p.provider)+"/"+tt.name, func(t *testing.T) {
				out, err := StripUnsupportedFieldsFromRawBody([]byte(tt.body), p.provider, "claude-opus-5-5", false)
				if err != nil {
					t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
				}
				got := providerUtils.GetJSONField(out, "messages").Raw
				if p.ships || tt.wantKept {
					if want := providerUtils.GetJSONField([]byte(tt.body), "messages").Raw; got != want {
						t.Fatalf("messages changed:\n got %s\nwant %s", got, want)
					}
					return
				}
				if got != tt.want {
					t.Fatalf("messages:\n got %s\nwant %s", got, tt.want)
				}
			})
		}
	}
}

// BenchmarkAnthropicStreamingBetaHeaderFiltering compares custom-key filtering with
// base-provider resolution, both without overrides.
func BenchmarkAnthropicStreamingBetaHeaderFiltering(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.Anthropic)
	customProvider := schemas.ModelProvider("anthropic-credits")
	headers := []string{AnthropicAdvisorBetaHeader}

	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{name: "no beta headers", headers: nil},
		{name: "one beta header", headers: headers},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("custom provider key", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_ = FilterBetaHeadersForProvider(tc.headers, customProvider)
				}
			})
			b.Run("resolved base provider", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					provider := schemas.ResolveBaseProvider(ctx, customProvider)
					_ = FilterBetaHeadersForProvider(tc.headers, provider)
				}
			})
		})
	}
}

// BenchmarkStripUnsupportedFieldsFromRawBody_ToolChangeBlocks measures the strip on a
// 400-turn Claude Code body for a provider without the beta (DeepSeek): the common case (nothing to strip, which pays only
// the byte prefilter) and one carrying a system message with a tool_addition block.
func BenchmarkStripUnsupportedFieldsFromRawBody_ToolChangeBlocks(b *testing.B) {
	build := func(withToolChange bool) []byte {
		var buf bytes.Buffer
		buf.WriteString(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[`)
		for i := range 400 {
			if i > 0 {
				buf.WriteByte(',')
			}
			if withToolChange && i == 200 {
				buf.WriteString(`{"role":"system","content":[{"type":"text","text":"reminder"},{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Skill","input_schema":{"type":"object"}}}}]},`)
			}
			buf.WriteString(`{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 200) + `"}]}`)
		}
		buf.WriteString(`]}`)
		return buf.Bytes()
	}
	for _, bc := range []struct {
		name string
		body []byte
	}{
		{"no tool-change blocks", build(false)},
		{"one tool_addition block", build(true)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := StripUnsupportedFieldsFromRawBody(bc.body, schemas.DeepSeek, "claude-opus-5-5", false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestMayCarryToolChangeBlocks pins the byte prefilter as conservative: it may only say
// "no" when no message can carry a tool_addition / tool_removal block. False positives fall
// through to the gjson walk; a false negative would forward the block to Vertex.
func TestMayCarryToolChangeBlocks(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"plain conversation", `{"messages":[{"role":"user","content":"hi"}]}`, false},
		{"tool_addition block", `{"messages":[{"role":"system","content":[{"type":"tool_addition"}]}]}`, true},
		{"tool_removal block, whitespace", `{"messages":[{"role":"system","content":[{"type": "tool_removal"}]}]}`, true},
		{"compaction tool_changes entry", `{"messages":[{"role":"assistant","content":[{"type":"compaction","tool_changes":[{"type":"tool_addition"}]}]}]}`, true},
		{"mentioned inside a string value", `{"messages":[{"role":"user","content":"explain \"tool_addition\" blocks"}]}`, false},
		{"tool_changes key without a change type", `{"messages":[{"role":"assistant","content":[{"type":"compaction","tool_changes":[]}]}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayCarryToolChangeBlocks([]byte(tc.body)); got != tc.want {
				t.Fatalf("mayCarryToolChangeBlocks = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestStripUnsupportedFieldsFromRawBody_ScopeTokenWithoutCacheControlScope: a "scope" key
// elsewhere (here a tool input property) passes the byte prefilter but no block carries
// cache_control.scope, so the detection pass must leave messages byte-identical.
func TestStripUnsupportedFieldsFromRawBody_ScopeTokenWithoutCacheControlScope(t *testing.T) {
	body := `{"model":"claude-opus-5-5","max_tokens":64,"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"auth","input":{"scope":"repo"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok","cache_control":{"type":"ephemeral"}}]}]}`
	out, err := StripUnsupportedFieldsFromRawBody([]byte(body), schemas.Vertex, "claude-opus-5-5", false)
	if err != nil {
		t.Fatalf("StripUnsupportedFieldsFromRawBody: %v", err)
	}
	want := providerUtils.GetJSONField([]byte(body), "messages").Raw
	if got := providerUtils.GetJSONField(out, "messages").Raw; got != want {
		t.Fatalf("messages changed:\n got %s\nwant %s", got, want)
	}
}

func TestAddMissingBetaHeadersToContext_TaskBudgets(t *testing.T) {
	tests := []struct {
		name            string
		provider        schemas.ModelProvider
		req             *AnthropicMessageRequest
		expectHeaders   []string
		unexpectHeaders []string
	}{
		{
			name:     "Anthropic gets task-budgets header when task_budget set",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{
					TaskBudget: &AnthropicTaskBudget{Type: "tokens", Total: 50000},
				},
			},
			expectHeaders: []string{AnthropicTaskBudgetsBetaHeader},
		},
		{
			name:     "Vertex does not get task-budgets header when task_budget set",
			provider: schemas.Vertex,
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{
					TaskBudget: &AnthropicTaskBudget{Type: "tokens", Total: 50000},
				},
			},
			unexpectHeaders: []string{AnthropicTaskBudgetsBetaHeader},
		},
		{
			name:     "no task-budgets header when task_budget is nil",
			provider: schemas.Anthropic,
			req: &AnthropicMessageRequest{
				OutputConfig: &AnthropicOutputConfig{},
			},
			unexpectHeaders: []string{AnthropicTaskBudgetsBetaHeader},
		},
		{
			name:            "no task-budgets header when output_config is nil",
			provider:        schemas.Anthropic,
			req:             &AnthropicMessageRequest{},
			unexpectHeaders: []string{AnthropicTaskBudgetsBetaHeader},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			AddMissingBetaHeadersToContext(ctx, tt.req, tt.provider)

			var headers []string
			if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
				headers = extraHeaders[AnthropicBetaHeader]
			}

			for _, expected := range tt.expectHeaders {
				found := false
				for _, h := range headers {
					if h == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected header %q not found in %v", expected, headers)
				}
			}

			for _, unexpected := range tt.unexpectHeaders {
				for _, h := range headers {
					if h == unexpected {
						t.Errorf("unexpected header %q found in %v", unexpected, headers)
					}
				}
			}
		})
	}
}

func TestAddMissingBetaHeadersToContext_CacheDiagnostics(t *testing.T) {
	tests := []struct {
		name            string
		provider        schemas.ModelProvider
		req             *AnthropicMessageRequest
		expectHeaders   []string
		unexpectHeaders []string
	}{
		{
			name:          "Anthropic gets cache-diagnosis header when diagnostics set",
			provider:      schemas.Anthropic,
			req:           &AnthropicMessageRequest{Diagnostics: &AnthropicDiagnostics{}},
			expectHeaders: []string{AnthropicCacheDiagnosisBetaHeader},
		},
		{
			name:            "Bedrock does not get cache-diagnosis header (Diagnostics=false)",
			provider:        schemas.Bedrock,
			req:             &AnthropicMessageRequest{Diagnostics: &AnthropicDiagnostics{}},
			unexpectHeaders: []string{AnthropicCacheDiagnosisBetaHeader},
		},
		{
			name:            "Vertex does not get cache-diagnosis header (Diagnostics=false)",
			provider:        schemas.Vertex,
			req:             &AnthropicMessageRequest{Diagnostics: &AnthropicDiagnostics{}},
			unexpectHeaders: []string{AnthropicCacheDiagnosisBetaHeader},
		},
		{
			name:            "Azure does not get cache-diagnosis header (Diagnostics=false)",
			provider:        schemas.Azure,
			req:             &AnthropicMessageRequest{Diagnostics: &AnthropicDiagnostics{}},
			unexpectHeaders: []string{AnthropicCacheDiagnosisBetaHeader},
		},
		{
			name:            "no cache-diagnosis header when diagnostics is nil",
			provider:        schemas.Anthropic,
			req:             &AnthropicMessageRequest{},
			unexpectHeaders: []string{AnthropicCacheDiagnosisBetaHeader},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			AddMissingBetaHeadersToContext(ctx, tt.req, tt.provider)

			var headers []string
			if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
				headers = extraHeaders[AnthropicBetaHeader]
			}

			for _, expected := range tt.expectHeaders {
				if !slices.Contains(headers, expected) {
					t.Errorf("expected header %q not found in %v", expected, headers)
				}
			}
			for _, unexpected := range tt.unexpectHeaders {
				if slices.Contains(headers, unexpected) {
					t.Errorf("unexpected header %q found in %v", unexpected, headers)
				}
			}
		})
	}
}

func TestDiagnostics_ResponsesRequestRoundTrip(t *testing.T) {
	// The diagnostics opt-in must survive the AnthropicMessageRequest -> Bifrost
	// -> AnthropicMessageRequest round-trip as a typed field (parity with
	// cache_control), not get dropped into ungated ExtraParams.
	prev := "msg_prev_123"
	cases := []struct {
		name string
		diag *AnthropicDiagnostics
		want string // expected previous_message_id raw JSON
	}{
		{"with_previous_id", &AnthropicDiagnostics{PreviousMessageID: &prev}, `"msg_prev_123"`},
		{"first_turn_null", &AnthropicDiagnostics{}, `null`}, // opt-in: previous_message_id must serialize as null, not be omitted
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &AnthropicMessageRequest{Model: "claude-opus-4-8", MaxTokens: 1024, Diagnostics: tc.diag}
			bifrostReq := req.ToBifrostResponsesRequest(nil)
			if bifrostReq == nil || bifrostReq.Params == nil {
				t.Fatal("ToBifrostResponsesRequest returned nil")
			}
			back, err := ToAnthropicResponsesRequest(nil, bifrostReq)
			if err != nil {
				t.Fatalf("ToAnthropicResponsesRequest: %v", err)
			}
			if back.Diagnostics == nil {
				t.Fatal("diagnostics dropped on round-trip")
			}
			out, err := sonic.Marshal(back)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := gjson.GetBytes(out, "diagnostics.previous_message_id")
			if !got.Exists() {
				t.Fatalf("diagnostics.previous_message_id missing from %s", string(out))
			}
			if got.Raw != tc.want {
				t.Errorf("previous_message_id = %s, want %s", got.Raw, tc.want)
			}
		})
	}
}

func TestDiagnostics_ResponseRoundTrip(t *testing.T) {
	const raw = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8",` +
		`"content":[{"type":"text","text":"hi"}],` +
		`"diagnostics":{"cache_miss_reason":{"type":"system_changed","cache_missed_input_tokens":41850}}}`
	var resp AnthropicMessageResponse
	if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Diagnostics == nil || resp.Diagnostics.CacheMissReason == nil {
		t.Fatal("diagnostics not parsed onto AnthropicMessageResponse")
	}
	if resp.Diagnostics.CacheMissReason.Type != "system_changed" {
		t.Errorf("type = %q, want system_changed", resp.Diagnostics.CacheMissReason.Type)
	}

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	bifrostResp := resp.ToBifrostResponsesResponse(ctx)
	if bifrostResp == nil || bifrostResp.Diagnostics == nil {
		t.Fatal("diagnostics dropped in ToBifrostResponsesResponse")
	}
	back := ToAnthropicResponsesResponse(ctx, bifrostResp)
	if back == nil || back.Diagnostics == nil || back.Diagnostics.CacheMissReason == nil {
		t.Fatal("diagnostics dropped in ToAnthropicResponsesResponse")
	}
	if got := back.Diagnostics.CacheMissReason.CacheMissedInputTokens; got == nil || *got != 41850 {
		t.Errorf("cache_missed_input_tokens not preserved: %+v", back.Diagnostics.CacheMissReason)
	}
}

// input_transformations (thinking-binding-controls-2026-08-01) lists the thinking blocks the
// API dropped or let through. It survives the typed round trip: entries as sent, an empty
// array as an empty array (the API's "nothing dropped", which clients check for), and an
// absent field stays absent.
func TestInputTransformations_ResponseRoundTrip(t *testing.T) {
	cases := map[string]string{
		"entries": `[{"type":"thinking_dropped","path":"messages.3.content.0","reason":"prefix_binding_mismatch"}]`,
		"empty":   `[]`,
		"absent":  ``,
	}
	for name, field := range cases {
		t.Run(name, func(t *testing.T) {
			raw := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"hi"}]`
			if field != "" {
				raw += `,"input_transformations":` + field
			}
			raw += `}`
			var resp AnthropicMessageResponse
			if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			back := ToAnthropicResponsesResponse(ctx, resp.ToBifrostResponsesResponse(ctx))
			out, err := sonic.Marshal(back)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := gjson.GetBytes(out, "input_transformations")
			if field == "" {
				if got.Exists() {
					t.Fatalf("input_transformations = %s, want it absent; body=%s", got.Raw, out)
				}
				return
			}
			if got.Raw != field {
				t.Fatalf("input_transformations = %q, want %q; body=%s", got.Raw, field, out)
			}
		})
	}
}

func TestDiagnostics_ChatResponseRoundTrip(t *testing.T) {
	// Chat path promotes the diagnostics opt-in on the request, so the response
	// payload must round-trip too rather than be silently dropped.
	const raw = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8",` +
		`"content":[{"type":"text","text":"hi"}],` +
		`"diagnostics":{"cache_miss_reason":{"type":"tools_changed","cache_missed_input_tokens":128}}}`
	var resp AnthropicMessageResponse
	if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	bifrostResp := resp.ToBifrostChatResponse(ctx)
	if bifrostResp == nil || bifrostResp.Diagnostics == nil {
		t.Fatal("diagnostics dropped in ToBifrostChatResponse")
	}
	back := ToAnthropicChatResponse(bifrostResp)
	if back == nil || back.Diagnostics == nil || back.Diagnostics.CacheMissReason == nil {
		t.Fatal("diagnostics dropped in ToAnthropicChatResponse")
	}
	if back.Diagnostics.CacheMissReason.Type != "tools_changed" {
		t.Errorf("type = %q, want tools_changed", back.Diagnostics.CacheMissReason.Type)
	}
}

// TestComputerUseGeneration verifies the (model -> generation) classifier
// covers every Claude model that Anthropic explicitly maps to a computer-use
// beta header version, plus the fallback for unknown / non-Claude models.
func TestComputerUseGeneration(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"claude-opus-4-8", ComputerUseGen20251124},
		{"claude-opus-4.8", ComputerUseGen20251124},
		{"claude-opus-4-8-20260601", ComputerUseGen20251124},
		{"claude-opus-4-7", ComputerUseGen20251124},
		{"claude-opus-4.7", ComputerUseGen20251124},
		{"Claude-Opus-4-7", ComputerUseGen20251124},
		{"claude-opus-4-7-20260321", ComputerUseGen20251124},
		{"claude-opus-4-6", ComputerUseGen20251124},
		// Opus 5 uses the new generation, like Opus 4.8.
		{"claude-opus-5", ComputerUseGen20251124},
		{"claude-opus-5-20260601", ComputerUseGen20251124},
		{"global.anthropic.claude-opus-5", ComputerUseGen20251124},
		{"claude-sonnet-4-6", ComputerUseGen20251124},
		{"claude-sonnet-4.6", ComputerUseGen20251124},
		// Sonnet 5+ uses the new generation (same tool surface as Sonnet 4.6).
		{"claude-sonnet-5", ComputerUseGen20251124},
		{"claude-sonnet-5-20260101", ComputerUseGen20251124},
		{"global.anthropic.claude-sonnet-5", ComputerUseGen20251124},
		{"claude-opus-4-5", ComputerUseGen20251124},
		{"claude-opus-4-5-20251101", ComputerUseGen20251124},
		// Fable/Mythos family uses the new generation, like Opus 4.8.
		{"claude-fable-5", ComputerUseGen20251124},
		{"claude-mythos-5", ComputerUseGen20251124},
		{"claude-mythos-preview", ComputerUseGen20251124},
		{"global.anthropic.claude-fable-5", ComputerUseGen20251124},
		{"claude-sonnet-4-5", ComputerUseGen20250124},
		{"claude-sonnet-4-5-20250929", ComputerUseGen20250124},
		{"claude-haiku-4-5", ComputerUseGen20250124},
		{"claude-haiku-4-5-20251001", ComputerUseGen20250124},
		{"claude-opus-4-1", ComputerUseGen20250124},
		{"claude-opus-4-1-20250805", ComputerUseGen20250124},
		{"claude-sonnet-4", ComputerUseGen20250124},
		{"claude-sonnet-4-20250514", ComputerUseGen20250124},
		{"claude-opus-4", ComputerUseGen20250124},
		{"claude-opus-4-20250514", ComputerUseGen20250124},
		{"claude-3-7-sonnet-20250219", ComputerUseGen20250124},
		{"claude-3-5-sonnet-20241022", ComputerUseGen20250124},
		{"", ComputerUseGen20250124},
		{"some-unknown-model", ComputerUseGen20250124},
		{"global.anthropic.claude-opus-4-7", ComputerUseGen20251124},
		{"global.anthropic.claude-sonnet-4-6", ComputerUseGen20251124},
		{"global.anthropic.claude-haiku-4-5-20251001-v1:0", ComputerUseGen20250124},
		// Opus 5.5 rejects every dated computer_* tool, so it resolves to the toolset.
		{"claude-opus-5-5", ComputerUseGenToolset20260801},
		{"claude-opus-5.5", ComputerUseGenToolset20260801},
		{"claude-opus-5-5-20260901", ComputerUseGenToolset20260801},
		{"global.anthropic.claude-opus-5-5", ComputerUseGenToolset20260801},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got := ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, tc.model))
			if got != tc.want {
				t.Errorf("ComputerUseGeneration(schemas.Anthropic, %q) = %q, want %q", tc.model, got, tc.want)
			}
		})
	}
}

// The toolset replaced the dated computer_* tools on the Claude API and Google
// Cloud only; AWS and Microsoft Foundry still serve computer_20251124 for the
// same model, so the generation is scoped to the surface as well as the model.
func TestComputerUseGeneration_ToolsetIsProviderScoped(t *testing.T) {
	const model = "claude-opus-5-5"
	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Vertex} {
		if got := ComputerUseGeneration(schemas.ResolveModelCaps(provider, model)); got != ComputerUseGenToolset20260801 {
			t.Errorf("%s: got %q, want the toolset — the dated tools are rejected there", provider, got)
		}
	}
	for _, provider := range []schemas.ModelProvider{schemas.Bedrock, schemas.BedrockMantle, schemas.Azure} {
		if got := ComputerUseGeneration(schemas.ResolveModelCaps(provider, model)); got != ComputerUseGen20251124 {
			t.Errorf("%s: got %q, want computer_20251124 — that surface still serves it", provider, got)
		}
	}
}

// TestNormalizedToolSpec verifies the canonical {type, name} pair returned per
// (generation, base-tool) pair matches Anthropic's strict Pydantic validators.
func TestNormalizedToolSpec(t *testing.T) {
	cases := []struct {
		generation string
		baseTool   string
		wantType   string
		wantName   string
	}{
		{ComputerUseGen20251124, "computer", "computer_20251124", "computer"},
		{ComputerUseGen20251124, "text_editor", "text_editor_20250728", "str_replace_based_edit_tool"},
		{ComputerUseGen20251124, "bash", "bash_20250124", "bash"},
		{ComputerUseGen20250124, "computer", "computer_20250124", "computer"},
		{ComputerUseGen20250124, "text_editor", "text_editor_20250124", "str_replace_editor"},
		{ComputerUseGen20250124, "bash", "bash_20250124", "bash"},
		// A toolset is named by its type alone; a name on the entry is a 400.
		{ComputerUseGenToolset20260801, "computer", "computer_toolset_20260801", ""},
		// Toolsets have no text_editor/bash members, so those stay on their own generation.
		{ComputerUseGenToolset20260801, "bash", "bash_20250124", "bash"},
		{ComputerUseGen20251124, "web_search", "", ""},
		{ComputerUseGen20250124, "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.generation+"/"+tc.baseTool, func(t *testing.T) {
			gotType, gotName := NormalizedToolSpec(tc.generation, tc.baseTool)
			if gotType != tc.wantType {
				t.Errorf("NormalizedToolSpec(%q, %q) type = %q, want %q", tc.generation, tc.baseTool, gotType, tc.wantType)
			}
			if gotName != tc.wantName {
				t.Errorf("NormalizedToolSpec(%q, %q) name = %q, want %q", tc.generation, tc.baseTool, gotName, tc.wantName)
			}
		})
	}
}

// TestRemapRawToolVersionsForProvider_NormalizesComputerUse covers the four
// permutations of (model generation, supplied tool generation):
//   - matched (no-op)
//   - mismatched (auto-corrects type AND name)
//
// for both directions, plus mixed-tool requests where only some tools need
// normalization.
func TestRemapRawToolVersionsForProvider_NormalizesComputerUse(t *testing.T) {
	type expectedTool struct {
		toolType string
		toolName string
	}
	cases := []struct {
		name      string
		model     string
		inputBody string
		expected  []expectedTool
	}{
		{
			name:  "sonnet-4-6 with new-gen tools (no-op)",
			model: "claude-sonnet-4-6",
			inputBody: `{"model":"claude-sonnet-4-6","tools":[
				{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768},
				{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},
				{"type":"bash_20250124","name":"bash"}
			]}`,
			expected: []expectedTool{
				{"computer_20251124", "computer"},
				{"text_editor_20250728", "str_replace_based_edit_tool"},
				{"bash_20250124", "bash"},
			},
		},
		{
			name:  "sonnet-4-5 with old-gen tools upgrades text_editor to new-gen",
			model: "claude-sonnet-4-5",
			inputBody: `{"model":"claude-sonnet-4-5","tools":[
				{"type":"computer_20250124","name":"computer","display_width_px":1024,"display_height_px":768},
				{"type":"text_editor_20250124","name":"str_replace_editor"},
				{"type":"bash_20250124","name":"bash"}
			]}`,
			expected: []expectedTool{
				{"computer_20250124", "computer"},
				{"text_editor_20250728", "str_replace_based_edit_tool"},
				{"bash_20250124", "bash"},
			},
		},
		{
			name:  "sonnet-4-6 with old-gen tools auto-upgrades",
			model: "claude-sonnet-4-6",
			inputBody: `{"model":"claude-sonnet-4-6","tools":[
				{"type":"computer_20250124","name":"computer","display_width_px":1024,"display_height_px":768},
				{"type":"text_editor_20250124","name":"str_replace_editor"},
				{"type":"bash_20250124","name":"bash"}
			]}`,
			expected: []expectedTool{
				{"computer_20251124", "computer"},
				{"text_editor_20250728", "str_replace_based_edit_tool"},
				{"bash_20250124", "bash"},
			},
		},
		{
			name:  "sonnet-4-5 with new-gen tools downgrades computer but keeps new-gen text_editor",
			model: "claude-sonnet-4-5",
			inputBody: `{"model":"claude-sonnet-4-5","tools":[
				{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768},
				{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},
				{"type":"bash_20250124","name":"bash"}
			]}`,
			expected: []expectedTool{
				{"computer_20250124", "computer"},
				{"text_editor_20250728", "str_replace_based_edit_tool"},
				{"bash_20250124", "bash"},
			},
		},
		{
			name:  "opus-4-7 with old-gen text_editor mid-list (only that tool changes)",
			model: "claude-opus-4-7",
			inputBody: `{"model":"claude-opus-4-7","tools":[
				{"type":"web_search_20250305","name":"web_search","max_uses":3},
				{"type":"text_editor_20250124","name":"str_replace_editor"},
				{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768}
			]}`,
			expected: []expectedTool{
				{"web_search_20250305", "web_search"},
				{"text_editor_20250728", "str_replace_based_edit_tool"},
				{"computer_20251124", "computer"},
			},
		},
		{
			name:      "no tools array is a clean no-op",
			model:     "claude-sonnet-4-6",
			inputBody: `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`,
			expected:  nil,
		},
		{
			name:  "bedrock-style global. prefix model classifies correctly",
			model: "global.anthropic.claude-opus-4-7",
			inputBody: `{"model":"global.anthropic.claude-opus-4-7","tools":[
				{"type":"text_editor_20250124","name":"str_replace_editor"}
			]}`,
			expected: []expectedTool{
				{"text_editor_20250728", "str_replace_based_edit_tool"},
			},
		},
		{
			// Mirrors the body-embedded fallback in StripUnsupportedFieldsFromRawBody:
			// when the caller passes model="", recover it from the body so a request
			// targeting opus-4-7 doesn't silently get the older 20250124 generation.
			name:  "recovers model from body when caller passes empty model",
			model: "",
			inputBody: `{"model":"claude-opus-4-7","tools":[
				{"type":"text_editor_20250124","name":"str_replace_editor"}
			]}`,
			expected: []expectedTool{
				{"text_editor_20250728", "str_replace_based_edit_tool"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := RemapRawToolVersionsForProvider([]byte(tc.inputBody), schemas.Anthropic, tc.model)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			toolsResult := providerUtils.GetJSONField(out, "tools")
			if tc.expected == nil {
				if toolsResult.Exists() && toolsResult.IsArray() && len(toolsResult.Array()) > 0 {
					t.Fatalf("expected no tools array, got %s", toolsResult.Raw)
				}
				return
			}
			tools := toolsResult.Array()
			if len(tools) != len(tc.expected) {
				t.Fatalf("got %d tools, want %d (body=%s)", len(tools), len(tc.expected), out)
			}
			for i, want := range tc.expected {
				gotType := tools[i].Get("type").String()
				gotName := tools[i].Get("name").String()
				if gotType != want.toolType {
					t.Errorf("tool[%d].type = %q, want %q (body=%s)", i, gotType, want.toolType, out)
				}
				if gotName != want.toolName {
					t.Errorf("tool[%d].name = %q, want %q (body=%s)", i, gotName, want.toolName, out)
				}
			}
		})
	}
}

// TestIsClaudeCodeRequest covers detection of Claude CLI / Claude Code clients
// via the User-Agent stored on BifrostContext. ClaudeCLI.Matches uses a
// case-insensitive substring check, so identifiers such as "claude-cli" should
// match version-suffixed strings like "claude-cli/2.1.128 (external, cli)".
func TestIsClaudeCodeRequest(t *testing.T) {
	tests := []struct {
		name      string
		setUA     bool        // false: do not set the user-agent key on the context
		userAgent interface{} // interface{} so we can also test non-string values
		expected  bool
	}{
		{
			name:      "claude-cli with version and metadata suffix",
			setUA:     true,
			userAgent: "claude-cli/2.1.128 (external, cli)",
			expected:  true,
		},
		{
			name:      "claude-cli older version",
			setUA:     true,
			userAgent: "claude-cli/1.0.0",
			expected:  true,
		},
		{
			name:      "claude-code identifier",
			setUA:     true,
			userAgent: "claude-code/0.5.2",
			expected:  true,
		},
		{
			name:      "claude-vscode identifier",
			setUA:     true,
			userAgent: "claude-vscode/0.1.0 (vscode)",
			expected:  true,
		},
		{
			name:      "uppercase CLAUDE-CLI matches case-insensitively",
			setUA:     true,
			userAgent: "CLAUDE-CLI/2.1.128 (external, cli)",
			expected:  true,
		},
		{
			name:      "claude-cli embedded in a larger user-agent string",
			setUA:     true,
			userAgent: "Mozilla/5.0 (compatible; claude-cli/2.1.128) extra-suffix",
			expected:  true,
		},
		{
			name:      "non-claude client (geminicli) does not match",
			setUA:     true,
			userAgent: "geminicli/0.4.1",
			expected:  false,
		},
		{
			name:      "non-claude client (python-requests) does not match",
			setUA:     true,
			userAgent: "python-requests/2.28.0",
			expected:  false,
		},
		{
			name:      "empty user-agent string",
			setUA:     true,
			userAgent: "",
			expected:  false,
		},
		{
			name:     "no user-agent set on context",
			setUA:    false,
			expected: false,
		},
		{
			name:      "non-string value stored under the user-agent key",
			setUA:     true,
			userAgent: 12345,
			expected:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			if tc.setUA {
				ctx.SetValue(schemas.BifrostContextKeyUserAgent, tc.userAgent)
			}
			got := IsClaudeCodeRequest(ctx)
			if got != tc.expected {
				t.Errorf("IsClaudeCodeRequest() = %v, want %v (userAgent=%v)", got, tc.expected, tc.userAgent)
			}
		})
	}
}

// TestBudgetTokensNeverExceedsMaxTokens verifies the strict budget_tokens < max_tokens
// invariant required by both Anthropic and Bedrock for all effort levels.
func TestBudgetTokensNeverExceedsMaxTokens(t *testing.T) {
	const minBudget = MinimumReasoningMaxTokens // 1024
	maxTokensValues := []int{1025, 4096, 16000, 32000, 64000, 128000}
	efforts := []string{"minimal", "low", "medium", "high", "xhigh", "max"}

	for _, maxTok := range maxTokensValues {
		for _, effort := range efforts {
			t.Run(fmt.Sprintf("effort=%s/maxTokens=%d", effort, maxTok), func(t *testing.T) {
				budget, err := providerUtils.GetBudgetTokensFromReasoningEffort(effort, minBudget, maxTok)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if budget >= maxTok {
					t.Errorf("effort=%q maxTokens=%d: budget_tokens=%d violates strict budget_tokens < max_tokens",
						effort, maxTok, budget)
				}
			})
		}
	}
}

// TestBudgetTokensMaxEffortCapsBelowMaxTokens specifically pins the "max" effort
// behavior: ratio=1.0 would produce budget==maxTokens without the cap, which both
// Anthropic and Bedrock reject ("max_tokens must be greater than thinking.budget_tokens").
func TestBudgetTokensMaxEffortCapsBelowMaxTokens(t *testing.T) {
	const minBudget = MinimumReasoningMaxTokens

	cases := []struct {
		maxTokens  int
		wantBudget int
	}{
		{maxTokens: 16000, wantBudget: 15999},
		{maxTokens: 32000, wantBudget: 31999},
		{maxTokens: 64000, wantBudget: 63999},
		{maxTokens: 128000, wantBudget: 127999},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("maxTokens=%d", tc.maxTokens), func(t *testing.T) {
			budget, err := providerUtils.GetBudgetTokensFromReasoningEffort("max", minBudget, tc.maxTokens)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if budget != tc.wantBudget {
				t.Errorf("max effort with maxTokens=%d: got budget=%d, want %d",
					tc.maxTokens, budget, tc.wantBudget)
			}
		})
	}
}

func TestStripEmptyThinkingBlocks(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		keepUnsigned  bool
		wantUnchanged bool
		wantMsgConts  []int // expected content-array length per message; -1 = string content, skip
	}{
		{
			name:         "strips block with empty thinking and empty signature",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""}]}]}`,
			wantMsgConts: []int{0},
		},
		{
			name:         "strips block with non-empty thinking but empty signature (OpenAI/Gemini cross-provider replay)",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"I need to solve this step by step","signature":""}]}]}`,
			wantMsgConts: []int{0},
		},
		{
			name:         "keeps valid Anthropic block with non-empty thinking and signature",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"I am reasoning about the answer","signature":"abc123"}]}]}`,
			wantMsgConts: []int{1},
		},
		{
			// thinking.display "omitted" (default on Opus 4.7+ and Claude 5.x) returns signed blocks with empty text.
			name:          "keeps signed block with empty thinking (display omitted)",
			input:         `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc123"}]}]}`,
			wantUnchanged: true,
			wantMsgConts:  []int{1},
		},
		{
			name: "keeps signed omitted block across a multi-turn replay",
			input: `{"messages":[` +
				`{"role":"user","content":"What is 27 * 453?"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EpYBCkYIBxgCKkD..."},{"type":"text","text":"12231"}]},` +
				`{"role":"user","content":"Now divide that by 9."}]}`,
			wantUnchanged: true,
			wantMsgConts:  []int{-1, 2, -1},
		},
		{
			// Anthropic never omits the field; a signed block without it is a converter artifact (Gemini thought signature).
			name:         "strips signed block with no thinking field",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"gemini-thought-sig"},{"type":"text","text":"hi"}]}]}`,
			wantMsgConts: []int{1},
		},
		{
			name:         "strips signed block with null thinking",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":null,"signature":"abc123"}]}]}`,
			wantMsgConts: []int{0},
		},
		{
			name:         "keepUnsigned: strips signed block with no thinking field",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"gemini-thought-sig"}]}]}`,
			keepUnsigned: true,
			wantMsgConts: []int{0},
		},
		{
			name:          "keepUnsigned: keeps signed block with empty thinking",
			input:         `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc123"}]}]}`,
			keepUnsigned:  true,
			wantUnchanged: true,
			wantMsgConts:  []int{1},
		},
		{
			name:          "keepUnsigned: keeps unsigned block with thinking text",
			input:         `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reasoning","signature":""}]}]}`,
			keepUnsigned:  true,
			wantUnchanged: true,
			wantMsgConts:  []int{1},
		},
		{
			name:         "keepUnsigned: still strips unsigned block with empty thinking",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""}]}]}`,
			keepUnsigned: true,
			wantMsgConts: []int{0},
		},
		{
			name:          "no thinking blocks, body returned unchanged",
			input:         `{"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`,
			wantUnchanged: true,
			wantMsgConts:  []int{1},
		},
		{
			name:         "mixed: strips invalid, keeps valid thinking and text blocks",
			input:        `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"some reasoning","signature":""},{"type":"thinking","thinking":"valid","signature":"sig1"},{"type":"text","text":"answer"}]}]}`,
			wantMsgConts: []int{2},
		},
		{
			name:          "redacted_thinking type is not affected",
			input:         `{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`,
			wantUnchanged: true,
			wantMsgConts:  []int{1},
		},
		{
			name: "multiple messages: strips invalid in first, keeps valid in second",
			input: `{"messages":[` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"reason","signature":""}]},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"valid","signature":"sig1"},{"type":"text","text":"hi"}]}` +
				`]}`,
			wantMsgConts: []int{0, 2},
		},
		{
			name:          "no messages field, body returned unchanged",
			input:         `{"model":"claude-opus-4-8","max_tokens":1024}`,
			wantUnchanged: true,
		},
		{
			name:         "string content (not array) is skipped without error",
			input:        `{"messages":[{"role":"user","content":"hello world"}]}`,
			wantMsgConts: []int{-1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := StripEmptyThinkingBlocks([]byte(tt.input), tt.keepUnsigned)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantUnchanged && string(out) != tt.input {
				t.Errorf("expected body unchanged\ngot:  %s\nwant: %s", string(out), tt.input)
			}
			if tt.wantMsgConts == nil {
				return
			}

			var result struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if jsonErr := json.Unmarshal(out, &result); jsonErr != nil {
				t.Fatalf("output is not valid JSON: %v", jsonErr)
			}
			for mi, wantLen := range tt.wantMsgConts {
				if mi >= len(result.Messages) {
					t.Fatalf("message index %d out of range (%d messages in output)", mi, len(result.Messages))
				}
				if wantLen == -1 {
					continue
				}
				var blocks []json.RawMessage
				if jsonErr := json.Unmarshal(result.Messages[mi].Content, &blocks); jsonErr != nil {
					t.Fatalf("messages[%d].content is not a JSON array: %v", mi, jsonErr)
				}
				if len(blocks) != wantLen {
					t.Errorf("messages[%d] content block count: got %d, want %d\noutput: %s",
						mi, len(blocks), wantLen, string(out))
				}
			}
		})
	}
}

func BenchmarkStripEmptyThinkingBlocks(b *testing.B) {
	for _, bc := range []struct {
		name string
		body []byte
	}{
		{"no thinking", []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)},
		{"signed omitted thinking", []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc123"},{"type":"text","text":"hi"}]}]}`)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := StripEmptyThinkingBlocks(bc.body, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestStripEmptyThinkingBlocks_AllocationScaling pins the allocation SHAPE of the
// strip, not a byte count.
//
// The original implementation called sjson Delete once per stripped block, and each
// of those reserialises the whole request body, so stripping N blocks from an S-byte
// body allocated N*S. A production heap profile attributed 23.6% of every byte the
// gateway had ever allocated to this one loop, all of it garbage: long agentic
// conversations carry hundreds of unsigned thinking blocks in a multi-megabyte body.
//
// memtest compares allocation growth against input growth, so it fails on the
// complexity class rather than on an absolute threshold that would encode this
// machine and today's Go version. Measured on the real before/after: 13.6x vs 3.9x.
func TestStripEmptyThinkingBlocks_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(turns int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-opus-4-8","messages":[`)
		for i := range turns {
			if i > 0 {
				b.WriteByte(',')
			}
			// One unsigned thinking block (stripped) plus one text block carrying
			// the bulk of the bytes (kept), so both N and the payload size scale.
			b.WriteString(`{"role":"assistant","content":[`)
			b.WriteString(`{"type":"thinking","thinking":"cross-provider reasoning","signature":""},`)
			b.WriteString(`{"type":"text","text":"` + strings.Repeat("x", 500) + `"}]}`)
		}
		b.WriteString(`]}`)
		return b.Bytes()
	}, func(body []byte) {
		if _, err := StripEmptyThinkingBlocks(body, false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestStripAutoInjectableTools_AllocationScaling covers the same rewrite shape on the
// tools array: the loop deletes one code_execution tool per iteration, and N grows with
// however many the client sent.
func TestStripAutoInjectableTools_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(tools int) []byte {
		var b bytes.Buffer
		// A web_search tool is what makes Anthropic auto-inject code_execution, which
		// is the precondition for this function doing anything at all. It also keeps
		// at least one tool un-stripped, avoiding the delete-the-whole-array fast path.
		b.WriteString(`{"model":"claude-opus-4-8","tools":[{"type":"web_search_20260209","name":"web_search"}`)
		for range tools {
			b.WriteString(`,{"type":"code_execution_20250522","name":"code_execution","description":"`)
			b.WriteString(strings.Repeat("d", 400))
			b.WriteString(`"}`)
		}
		b.WriteString(`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
		return b.Bytes()
	}, func(body []byte) {
		if _, err := StripAutoInjectableTools(body); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestRemapRawToolVersionsForProvider_AllocationScaling covers the tool-version remap,
// which writes tools.N.type and tools.N.name one tool at a time.
func TestRemapRawToolVersionsForProvider_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(tools int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-opus-4-8","tools":[`)
		for i := range tools {
			if i > 0 {
				b.WriteByte(',')
			}
			// An outdated bash version, which NormalizedToolSpec remaps to
			// bash_20250124, so every tool in the array triggers a write.
			b.WriteString(`{"type":"bash_20241022","name":"wrong_name","description":"`)
			b.WriteString(strings.Repeat("d", 400))
			b.WriteString(`"}`)
		}
		b.WriteString(`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
		return b.Bytes()
	}, func(body []byte) {
		if _, err := RemapRawToolVersionsForProvider(body, schemas.Anthropic, "claude-opus-4-8"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestApplyDefaultEagerInputStreamingToRawBody_AllocationScaling covers the
// passthrough eager_input_streaming default, which marks every custom tool in
// the request. Claude Code sends 50+ of them on Vertex and Bedrock.
func TestApplyDefaultEagerInputStreamingToRawBody_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(tools int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-opus-4-8","tools":[`)
		for i := range tools {
			if i > 0 {
				b.WriteByte(',')
			}
			// A custom tool with no eager_input_streaming, so every tool in the
			// array triggers a write.
			fmt.Fprintf(&b, `{"name":"tool_%d","input_schema":{"type":"object"},"description":"`, i)
			b.WriteString(strings.Repeat("d", 400))
			b.WriteString(`"}`)
		}
		b.WriteString(`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
		return b.Bytes()
	}, func(body []byte) {
		if _, err := ApplyDefaultEagerInputStreamingToRawBody(body, schemas.Vertex, "claude-opus-4-8"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestStripUnsupportedFieldsFromRawBody_AllocationScaling covers the system-block
// cache_control scope strip, whose loop walks every system block in the request.
func TestStripUnsupportedFieldsFromRawBody_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(blocks int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-sonnet-4-5","system":[`)
		for i := range blocks {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"type":"text","text":"`)
			b.WriteString(strings.Repeat("s", 400))
			b.WriteString(`","cache_control":{"type":"ephemeral","scope":"organization"}}`)
		}
		b.WriteString(`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
		return b.Bytes()
	}, func(body []byte) {
		// Bedrock gates PromptCachingScope off, which is what makes the strip run.
		if _, err := StripUnsupportedFieldsFromRawBody(body, schemas.Bedrock, "claude-sonnet-4-5", false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// betaHeaderTestProviders is every provider the beta-header gating knows about, derived
// from ProviderFeatures rather than hardcoded.
//
// A hardcoded list silently goes stale: a provider added to ProviderFeatures would not be
// exercised, and a header only that provider allows through FilterBetaHeadersForProvider
// would look uncovered and get wrongly excused in notEmittedByRequestGating. Reading the
// map means a new provider is covered the day it is added.
func betaHeaderTestProviders() []schemas.ModelProvider {
	out := make([]schemas.ModelProvider, 0, len(ProviderFeatures))
	for provider := range ProviderFeatures {
		out = append(out, provider)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// betaHeaderCorpus is the shared set of request bodies exercising every beta-header
// signal. Shared so TestEveryBetaHeaderIsCoveredByTheCorpus can assert it reaches every
// declared header, which is what keeps a newly added header from going unasserted.
func betaHeaderCorpus() map[string]string {
	const model = "claude-opus-4-8"
	return map[string]string{
		"bare request": `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,

		// --- the two messages-derived signals, which are the ones the gjson scan recovers ---
		"scoped cache_control in message block":                      `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"organization"}}]}]}`,
		"unscoped cache_control in message block (must NOT trigger)": `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
		// gjson's Exists() is `Type != Null || len(Raw) != 0`, so an explicit null is
		// present-but-null and reports true, while a missing key reports false. Typed
		// decoding puts nil in *string for both. Without an explicit null check the raw
		// path injects a prompt-caching-scope beta header the typed path never would.
		"explicit null scope in message block (must NOT trigger)": `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":null}}]}]}`,
		// Same present-but-null shape on the other signal. These already agree (gjson
		// .String() and a Go string field both yield ""), so this pins that agreement.
		"explicit null source type in message block (must NOT trigger)": `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"document","source":{"type":null}}]}]}`,
		"file source in message block":                                  `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file_123"}}]}]}`,
		"base64 source in message block (must NOT trigger)":             `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]}]}`,
		"both message signals at once":                                  `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"organization"}},{"type":"document","source":{"type":"file","file_id":"file_123"}}]}]}`,
		"signals on a later message, not the first":                     `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"one"}]},{"role":"assistant","content":[{"type":"text","text":"two"}]},{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file_9"}}]}]}`,
		"string content messages are skipped":                           `{"model":"` + model + `","messages":[{"role":"user","content":"plain string"}]}`,
		// Per-message effort is a sibling of content on the message itself, not a block
		// field, so it is read before the content-array gate; the effort-only form has an
		// empty content array and a string-content system message may carry it too.
		"per-message output_config.effort on an effort-only system message":   `{"model":"claude-opus-5-5","output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":"low"}}]}`,
		"per-message output_config.effort on a string-content system message": `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"},{"role":"system","content":"be brief","output_config":{"effort":"low"}}]}`,
		// Mid-conversation tool changes (#8207): a by-reference block needs the tool-changes
		// beta; a by-value tool_definition (on the block, or recorded in a compaction block's
		// tool_changes) additionally needs inline-tools.
		"tool_removal by reference on a system message":                 `{"model":"claude-sonnet-5-5","tools":[{"name":"t","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_removal","tool":{"type":"tool_reference","name":"t"}}]}]}`,
		"tool_addition with an inline tool_definition":                  `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"t","input_schema":{"type":"object"}}}}]}]}`,
		"compaction tool_changes with an inline tool_definition":        `{"model":"claude-sonnet-5-5","messages":[{"role":"assistant","content":[{"type":"compaction","content":"summary","tool_changes":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"t","input_schema":{"type":"object"}}}}]}]},{"role":"user","content":"hi"}]}`,
		"compaction tool_changes by reference only (no inline beta)":    `{"model":"claude-sonnet-5-5","tools":[{"name":"t","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"compaction","content":"summary","tool_changes":[{"type":"tool_removal","tool":{"type":"tool_reference","name":"t"}}]}]},{"role":"user","content":"hi"}]}`,
		"tool_addition inline definition with strict and defer_loading": `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"t","input_schema":{"type":"object"},"strict":true,"defer_loading":true}}}]}]}`,
		"compaction tool_changes inline definition with strict":         `{"model":"claude-sonnet-5-5","messages":[{"role":"assistant","content":[{"type":"compaction","content":"summary","tool_changes":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"t","input_schema":{"type":"object"},"strict":true}}}]}]},{"role":"user","content":"hi"}]}`,
		"tool_addition inline mcp_toolset definition":                   `{"model":"claude-sonnet-5-5","mcp_servers":[{"type":"url","url":"https://mcp.example.com","name":"calendar"}],"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"type":"mcp_toolset","mcp_server_name":"calendar"}}}]}]}`,
		"per-message output_config without effort (must NOT trigger)":   `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":null}}]}`,
		"no messages field at all":                                      `{"model":"` + model + `","max_tokens":64}`,

		// --- scope found elsewhere; the messages branch must not double-add or mask it ---
		"scoped cache_control in system": `{"model":"` + model + `","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","scope":"organization"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"scoped cache_control on a tool": `{"model":"` + model + `","tools":[{"name":"t","description":"d","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","scope":"organization"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"scope in system AND messages":   `{"model":"` + model + `","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","scope":"organization"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"organization"}}]}]}`,

		// --- top-level signals: these still go through the decode, so they guard the
		//     "drop messages before decoding" half of the change ---
		"computer use tool":                    `{"model":"` + model + `","tools":[{"type":"computer_20250124","name":"computer"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"computer use tool (newer generation)": `{"model":"` + model + `","tools":[{"type":"computer_20251124","name":"computer"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"advisor tool":                         `{"model":"` + model + `","tools":[{"type":"advisor_20260301","name":"advisor"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"safeguards (dangerous tool use)":      `{"model":"claude-sonnet-5","safeguards":[{"type":"opaque","payload":"x"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"native server-side fallbacks":         `{"model":"` + model + `","fallbacks":[{"model":"claude-haiku-4-5"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"default fallback routing":             `{"model":"claude-opus-5","fallbacks":"default","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"strict tool":                          `{"model":"` + model + `","tools":[{"name":"t","input_schema":{"type":"object"},"strict":true}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"defer_loading tool":                   `{"model":"` + model + `","tools":[{"name":"t","input_schema":{"type":"object"},"defer_loading":true}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"input_examples tool":                  `{"model":"` + model + `","tools":[{"name":"t","input_schema":{"type":"object"},"input_examples":[{"a":1}]}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"allowed_callers tool":                 `{"model":"` + model + `","tools":[{"name":"t","input_schema":{"type":"object"},"allowed_callers":["assistant"]}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"eager_input_streaming":                `{"model":"` + model + `","tools":[{"name":"t","input_schema":{"type":"object"},"eager_input_streaming":true}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"context_management compact":           `{"model":"` + model + `","context_management":{"edits":[{"type":"compact_20260112"}]},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"context_management clear":             `{"model":"` + model + `","context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"mcp_servers":                          `{"model":"` + model + `","mcp_servers":[{"type":"url","url":"https://example.com","name":"s"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"thinking enabled":                     `{"model":"` + model + `","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"speed":                                `{"model":"` + model + `","speed":"fast","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"output_config task_budget":            `{"model":"` + model + `","output_config":{"task_budget":{"type":"tokens","value":100}},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"output_format":                        `{"model":"` + model + `","output_format":{"type":"json_schema","schema":{"type":"object"}},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"diagnostics":                          `{"model":"` + model + `","diagnostics":{"cache":true},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		"fallback_credit_token":                `{"model":"` + model + `","fallback_credit_token":"tok_1","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,

		// thinking.display:"updates" is read off the decoded top-level thinking object, so it
		// agrees across both paths by construction; the corpus pins that and its negatives.
		"thinking display updates":                         `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"updates"},"messages":[{"role":"user","content":"hi"}]}`,
		"thinking display updates on enabled":              `{"model":"claude-opus-4-6","thinking":{"type":"enabled","budget_tokens":1024,"display":"updates"},"messages":[{"role":"user","content":"hi"}]}`,
		"thinking display summarized (must NOT trigger)":   `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"},"messages":[{"role":"user","content":"hi"}]}`,
		"thinking display updates but disabled (must NOT)": `{"model":"claude-opus-4-6","thinking":{"type":"disabled","display":"updates"},"messages":[{"role":"user","content":"hi"}]}`,

		// thinking.block_binding is read off the same decoded thinking object.
		"thinking block binding":                         `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"messages":[{"role":"user","content":"hi"}]}`,
		"thinking block binding but disabled (must NOT)": `{"model":"claude-opus-4-6","thinking":{"type":"disabled","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"messages":[{"role":"user","content":"hi"}]}`,

		// --- everything at once, to catch ordering/dedup divergence ---
		"kitchen sink": `{"model":"` + model + `","thinking":{"type":"enabled","budget_tokens":1024},` +
			`"tools":[{"type":"computer_20250124","name":"computer"},{"name":"t","input_schema":{"type":"object"},"strict":true,"defer_loading":true,"input_examples":[{"a":1}],"allowed_callers":["assistant"],"eager_input_streaming":true}],` +
			`"context_management":{"edits":[{"type":"compact_20260112"},{"type":"clear_thinking_20251015"}]},` +
			`"mcp_servers":[{"type":"url","url":"https://example.com","name":"s"}],` +
			`"output_format":{"type":"json_schema","schema":{"type":"object"}},"diagnostics":{"cache":true},` +
			`"system":[{"type":"text","text":"sys"}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"organization"}},{"type":"document","source":{"type":"file","file_id":"file_1"}}]}]}`,
	}
}

// TestAddMissingBetaHeadersFromRawBody_MatchesTypedPath is the safety net for replacing
// the raw-body probe-unmarshal with a gjson scan.
//
// BuildAnthropicResponsesRequestBody used to decode the entire request into an
// AnthropicMessageRequest purely to decide which anthropic-beta headers to inject, then
// throw the struct away. On a long agentic conversation that decode expands the messages
// array several-fold into structs; a production heap profile had it holding ~526 MB live.
// AddMissingBetaHeadersToContextFromRawBody drops the messages array before decoding and
// recovers the two signals the gating actually reads from it via gjson.
//
// Getting that wrong is not a performance bug, it is a hard 400 from Anthropic (either a
// header for an unsupported feature, or a missing header for a used one). So this asserts
// the two paths agree exactly, header-for-header, across every signal and several
// providers — rather than asserting that the new scan looks correct.
func TestAddMissingBetaHeadersFromRawBody_MatchesTypedPath(t *testing.T) {
	bodies := betaHeaderCorpus()

	providers := betaHeaderTestProviders()

	// headersVia runs one path and returns the anthropic-beta headers it put on a fresh context.
	headersVia := func(t *testing.T, apply func(ctx *schemas.BifrostContext) error) []string {
		t.Helper()
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		if err := apply(ctx); err != nil {
			t.Fatalf("applying beta headers failed: %v", err)
		}
		extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		if !ok {
			return nil
		}
		got := append([]string(nil), extraHeaders[AnthropicBetaHeader]...)
		sort.Strings(got)
		return got
	}

	for name, body := range bodies {
		for _, provider := range providers {
			t.Run(fmt.Sprintf("%s/%s", name, provider), func(t *testing.T) {
				raw := []byte(body)

				// The pre-change behaviour: full decode, then the typed entry point.
				want := headersVia(t, func(ctx *schemas.BifrostContext) error {
					var req AnthropicMessageRequest
					if err := sonic.Unmarshal(raw, &req); err != nil {
						t.Fatalf("corpus body is not a decodable AnthropicMessageRequest: %v", err)
					}
					return AddMissingBetaHeadersToContext(ctx, &req, provider)
				})

				got := headersVia(t, func(ctx *schemas.BifrostContext) error {
					return AddMissingBetaHeadersToContextFromRawBody(ctx, raw, provider)
				})

				if !reflect.DeepEqual(got, want) {
					t.Errorf("raw-body path disagrees with the typed path.\nraw:   %v\ntyped: %v\nbody:  %s",
						got, want, body)
				}
			})
		}
	}
}

// TestFastMode_StreamingForwardsSpeed verifies the per-event message_delta
// converter surfaces the served speed on the emitted chunk (client-facing usage
// visibility). NOTE: billing reads the terminal response.completed chunk, not
// message_delta — that end-to-end billing contract is covered by
// TestResponsesStream_TerminalChunkCarriesServedModifiers.
func TestFastMode_StreamingForwardsSpeed(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)

	// Final usage arrives on message_delta: speed:"fast" + 5m cache-creation tokens.
	raw := `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":2,"output_tokens":135,"cache_creation_input_tokens":44667,"cache_creation":{"ephemeral_5m_input_tokens":44667,"ephemeral_1h_input_tokens":0},"speed":"fast"}}`
	var chunk AnthropicStreamEvent
	if err := sonic.Unmarshal([]byte(raw), &chunk); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}

	responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, 0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}

	var sawUsage bool
	for _, r := range responses {
		if r.Response == nil || r.Response.Usage == nil {
			continue
		}
		sawUsage = true
		if r.Response.Speed == nil || *r.Response.Speed != "fast" {
			t.Fatalf("streamed message_delta did not forward speed=fast; got %v", r.Response.Speed)
		}
		// Cache-creation tokens must survive so the fast cache rate applies.
		if r.Response.Usage.InputTokensDetails == nil ||
			r.Response.Usage.InputTokensDetails.CachedWriteTokens != 44667 {
			t.Fatalf("cache-creation tokens not carried onto streamed usage")
		}
	}
	if !sawUsage {
		t.Fatalf("no usage-bearing response emitted from message_delta")
	}
}

// TestAccumulateResponsesUsage_BillsWebSearch verifies the streaming Responses
// usage accumulator carries server-tool web search counts onto both the response
// usage and the mirrored billed usage. The terminal chunk overwrites
// Response.Usage with this accumulator, so without this the per-event search count
// is lost and web search goes unbilled on streamed Responses requests.
func TestAccumulateResponsesUsage_BillsWebSearch(t *testing.T) {
	usage := &schemas.ResponsesResponseUsage{}
	billed := &schemas.BifrostLLMUsage{}
	accumulateResponsesUsageFromStruct(usage, billed, &AnthropicUsage{
		InputTokens:   105,
		OutputTokens:  6039,
		ServerToolUse: &AnthropicServerToolUseUsage{WebSearchRequests: 2},
	})

	if usage.OutputTokensDetails == nil || usage.OutputTokensDetails.NumSearchQueries == nil {
		t.Fatal("response usage NumSearchQueries not set")
	}
	if got := *usage.OutputTokensDetails.NumSearchQueries; got != 2 {
		t.Fatalf("response usage NumSearchQueries = %d, want 2", got)
	}
	if billed.CompletionTokensDetails == nil || billed.CompletionTokensDetails.NumSearchQueries == nil {
		t.Fatal("billed usage NumSearchQueries not set")
	}
	if got := *billed.CompletionTokensDetails.NumSearchQueries; got != 2 {
		t.Fatalf("billed usage NumSearchQueries = %d, want 2", got)
	}
	if got := usage.ToolUsage.WebSearch.NumRequests; got != 2 {
		t.Fatalf("response usage ToolUsage web search = %d, want 2", got)
	}
	if got := billed.ToolUsage.WebSearch.NumRequests; got != 2 {
		t.Fatalf("billed usage ToolUsage web search = %d, want 2", got)
	}
}

// TestToBifrostChatResponse_ForwardsWebSearchAndInferenceGeo verifies the chat
// converter surfaces server-tool web search counts (so they bill at
// search_context_cost_per_query) and forwards the served inference geography (so
// the data-residency multiplier applies) alongside fast-mode speed.
func TestToBifrostChatResponse_ForwardsWebSearchAndInferenceGeo(t *testing.T) {
	response := &AnthropicMessageResponse{
		ID:    "msg_ws",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-opus-4-8",
		Content: []AnthropicContentBlock{
			{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("hi")},
		},
		StopReason: AnthropicStopReasonEndTurn,
		Usage: &AnthropicUsage{
			InputTokens:   105,
			OutputTokens:  6039,
			ServerToolUse: &AnthropicServerToolUseUsage{WebSearchRequests: 3},
			InferenceGeo:  schemas.Ptr("us"),
			Speed:         schemas.Ptr("fast"),
		},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	result := response.ToBifrostChatResponse(ctx)
	if result == nil || result.Usage == nil {
		t.Fatal("expected non-nil result with usage")
	}
	if result.Usage.CompletionTokensDetails == nil || result.Usage.CompletionTokensDetails.NumSearchQueries == nil {
		t.Fatal("web search request count not forwarded to chat usage")
	}
	if got := *result.Usage.CompletionTokensDetails.NumSearchQueries; got != 3 {
		t.Fatalf("chat usage NumSearchQueries = %d, want 3", got)
	}
	if result.Usage.ToolUsage == nil || result.Usage.ToolUsage.WebSearch == nil || result.Usage.ToolUsage.WebSearch.NumRequests != 3 {
		t.Fatalf("chat usage ToolUsage = %+v, want web_search.num_requests 3", result.Usage.ToolUsage)
	}
	if result.InferenceGeo == nil || *result.InferenceGeo != "us" {
		t.Fatalf("inference_geo not forwarded; got %v", result.InferenceGeo)
	}
	if result.Speed == nil || *result.Speed != "fast" {
		t.Fatalf("speed not forwarded; got %v", result.Speed)
	}
}

// TestToBifrostResponsesResponse_ForwardsInferenceGeo verifies the non-streaming
// Responses converter forwards the served inference geography for data-residency
// billing (parity with the streaming message_delta path).
func TestToBifrostResponsesResponse_ForwardsInferenceGeo(t *testing.T) {
	response := &AnthropicMessageResponse{
		ID:    "msg_geo",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-opus-4-8",
		Content: []AnthropicContentBlock{
			{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("hi")},
		},
		StopReason: AnthropicStopReasonEndTurn,
		Usage: &AnthropicUsage{
			InputTokens:  10,
			OutputTokens: 5,
			InferenceGeo: schemas.Ptr("us"),
		},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	result := response.ToBifrostResponsesResponse(ctx)
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.InferenceGeo == nil || *result.InferenceGeo != "us" {
		t.Fatalf("inference_geo not forwarded; got %v", result.InferenceGeo)
	}
}

// TestResponsesStream_TerminalChunkCarriesServedModifiers pins the streaming
// Responses BILLING contract. Billing (framework/streaming/responses.go) prices
// the terminal response.completed chunk — whose builder starts fresh with no
// Speed/InferenceGeo/Usage. So the handler must (a) accumulate usage across events
// and (b) re-apply the served fast mode + data residency captured from earlier
// events onto that terminal chunk. This replays message_start → message_delta →
// message_stop through the real converters + accumulator and reproduces the
// handler's capture/apply, asserting the billed chunk carries speed=fast,
// inference_geo=us, the web-search count, and the cache-creation tokens. Without
// the re-apply, speed/geo silently fall back to standard/non-US rates.
func TestResponsesStream_TerminalChunkCarriesServedModifiers(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)

	usage := &schemas.ResponsesResponseUsage{}
	billed := &schemas.BifrostLLMUsage{}
	var servedSpeed, servedInferenceGeo *string

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-4-8","usage":{"input_tokens":2,"cache_creation_input_tokens":44667,"cache_creation":{"ephemeral_5m_input_tokens":44667}}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":2,"output_tokens":135,"cache_creation_input_tokens":44667,"cache_creation":{"ephemeral_5m_input_tokens":44667},"server_tool_use":{"web_search_requests":4},"speed":"fast","inference_geo":"us"}}`,
		`{"type":"message_stop"}`,
	}

	var finalResp *schemas.BifrostResponsesResponse
	for _, raw := range events {
		var event AnthropicStreamEvent
		if err := sonic.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// Handler step 1: extract usage (top-level or nested), accumulate, capture
		// served modifiers — unconditionally, mirroring HandleAnthropicResponsesStream.
		var usageToProcess *AnthropicUsage
		if event.Usage != nil {
			usageToProcess = event.Usage
		} else if event.Message != nil && event.Message.Usage != nil {
			usageToProcess = event.Message.Usage
		}
		if usageToProcess != nil {
			accumulateResponsesUsageFromStruct(usage, billed, usageToProcess)
			if usageToProcess.Speed != nil {
				servedSpeed = usageToProcess.Speed
			}
			if usageToProcess.InferenceGeo != nil {
				servedInferenceGeo = usageToProcess.InferenceGeo
			}
		}
		// Handler step 2: convert + on the terminal chunk, attach usage and re-apply
		// the captured served modifiers.
		responses, bErr, isLastChunk := event.ToBifrostResponsesStream(ctx, 0, state)
		if bErr != nil {
			t.Fatalf("ToBifrostResponsesStream: %v", bErr)
		}
		if isLastChunk && len(responses) > 0 {
			r := responses[len(responses)-1]
			if r.Response == nil {
				r.Response = &schemas.BifrostResponsesResponse{}
			}
			// Contract precondition: response.completed starts fresh (no served fields).
			if r.Response.Speed != nil || r.Response.InferenceGeo != nil {
				t.Fatal("expected fresh response.completed with no served modifiers")
			}
			r.Response.Usage = usage
			if servedSpeed != nil {
				r.Response.Speed = servedSpeed
			}
			if servedInferenceGeo != nil {
				r.Response.InferenceGeo = servedInferenceGeo
			}
			finalResp = r.Response
		}
	}

	if finalResp == nil {
		t.Fatal("no terminal (isLastChunk) response produced")
	}
	if finalResp.Speed == nil || *finalResp.Speed != "fast" {
		t.Fatalf("terminal billed chunk missing speed=fast; got %v", finalResp.Speed)
	}
	if finalResp.InferenceGeo == nil || *finalResp.InferenceGeo != "us" {
		t.Fatalf("terminal billed chunk missing inference_geo=us; got %v", finalResp.InferenceGeo)
	}
	if finalResp.Usage == nil || finalResp.Usage.OutputTokensDetails == nil ||
		finalResp.Usage.OutputTokensDetails.NumSearchQueries == nil ||
		*finalResp.Usage.OutputTokensDetails.NumSearchQueries != 4 {
		t.Fatal("terminal billed chunk missing web search count")
	}
	if finalResp.Usage.InputTokensDetails == nil || finalResp.Usage.InputTokensDetails.CachedWriteTokens != 44667 {
		t.Fatal("terminal billed chunk missing cache-creation tokens")
	}
}

// TestConvertChatResponseFormatToTool_OrderedMapSchema verifies the
// Responses→Chat fallback path: mux's ToChatRequest builds response_format with
// OrderedMap-valued schema fields (order-preserving), and the structured-output
// tool conversion must handle them rather than silently dropping the schema.
func TestConvertChatResponseFormatToTool_OrderedMapSchema(t *testing.T) {
	props := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", map[string]interface{}{"const": "text"}),
		schemas.KV("text", map[string]interface{}{"type": []interface{}{"string", "integer"}}),
	)
	// The schema arrives as an OrderedMap (mux's ToChatRequest emits the
	// order-preserving form of the client's Responses schema).
	schemaOM := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", props),
		schemas.KV("required", []string{"type", "text"}),
	)
	var responseFormat interface{} = map[string]interface{}{
		"type": "json_schema",
		"json_schema": map[string]interface{}{
			"name":   "reply",
			"schema": schemaOM,
		},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	tool := convertChatResponseFormatToTool(ctx, &schemas.ChatParameters{ResponseFormat: &responseFormat})
	if tool == nil {
		t.Fatal("OrderedMap-valued schema must not be dropped")
	}
	if tool.InputSchema == nil || tool.InputSchema.Properties == nil {
		t.Fatal("expected input schema with properties")
	}
	keys := tool.InputSchema.Properties.Keys()
	if !reflect.DeepEqual(keys, []string{"type", "text"}) {
		t.Fatalf("property order must be preserved through the fallback conversion, got %v", keys)
	}

	// The recursion must descend into OrderedMap values: Anthropic does not
	// accept multi-type arrays, so ["string","integer"] must become anyOf.
	textProp, ok := tool.InputSchema.Properties.Get("text")
	if !ok {
		t.Fatal("text property missing")
	}
	normalizedText, ok := schemas.SafeExtractOrderedMap(textProp)
	if !ok {
		t.Fatalf("text property should be a schema object, got %T", textProp)
	}
	if _, hasAnyOf := normalizedText.Get("anyOf"); !hasAnyOf {
		t.Fatal("nested multi-type union must be normalized to anyOf (recursion must descend into OrderedMap values)")
	}
}

// TestMidConversationToolChangesBetaHeaderRouting pins the Opus 5
// mid-conversation-tool-changes beta header: forwarded on the native Anthropic
// surfaces (Claude API + Bedrock Mantle) and dropped where the feature is
// unsupported (Bedrock Converse, Vertex, Azure).
func TestMidConversationToolChangesBetaHeaderRouting(t *testing.T) {
	t.Parallel()

	hdr := AnthropicMidConversationToolChangesBetaHeader
	for _, tc := range []struct {
		provider schemas.ModelProvider
		want     bool
	}{
		{schemas.Anthropic, true},
		{schemas.BedrockMantle, true},
		{schemas.Bedrock, true},
		{schemas.Vertex, true},
		{schemas.Azure, true},
		{schemas.DeepSeek, false},
		{schemas.Fireworks, false},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			t.Parallel()
			got := FilterBetaHeadersForProvider([]string{hdr}, tc.provider)
			if kept := slices.Contains(got, hdr); kept != tc.want {
				t.Errorf("FilterBetaHeadersForProvider(%q) kept=%v, want %v (got %v)", tc.provider, kept, tc.want, got)
			}
		})
	}
}

// Regression tests for maximhq/bifrost#6825 (InvokeModel routing on Bedrock).
//
// Bedrock model paths may carry a percent-encoded inference-profile ARN, e.g.
// /model/arn%3Aaws%3Abedrock%3A...%3Aapplication-inference-profile%2Fabc%2Fglobal.anthropic.claude-sonnet-4-6/invoke.
// net/http (the Converse path) sends that path verbatim. fasthttp, which the
// shared anthropic handlers use, normalises the path on parse and re-quotes it
// on write, so the ARN's %2F and %3A reach AWS as literal "/" and ":" and the
// request lands on a route AWS does not have (UnknownOperationException). The
// handlers must send the caller's escaping unchanged whenever the client asks
// for it (fasthttp.Client.DisablePathNormalizing), including through the
// streaming and large-response client clones the handlers build per request.

const encodedARNModel = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc123/global.anthropic.claude-sonnet-4-6"

type recordedRequestURI struct {
	mu  sync.Mutex
	uri string
}

func (r *recordedRequestURI) set(v string) { r.mu.Lock(); r.uri = v; r.mu.Unlock() }
func (r *recordedRequestURI) get() string  { r.mu.Lock(); defer r.mu.Unlock(); return r.uri }

func encodedPathServer(t *testing.T, rec *recordedRequestURI, streaming bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// r.RequestURI is the request-target exactly as it arrived on the wire.
		rec.set(r.RequestURI)
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(anthropicMessageStart + anthropicTextDelta + anthropicMessageStop))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
}

func assertEncodedPathPreserved(t *testing.T, got string) {
	t.Helper()
	want := "/model/" + url.PathEscape(encodedARNModel) + "/invoke"
	if !strings.HasPrefix(got, want) {
		t.Errorf("wire request-target lost the caller's percent-encoding\n got:  %s\n want: %s", got, want)
	}
}

func TestHandleAnthropicResponsesRequest_PreservesEncodedPath(t *testing.T) {
	rec := &recordedRequestURI{}
	server := encodedPathServer(t, rec, false)
	defer server.Close()

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    makeSimpleInput("Hello!"),
	}
	requestURL := server.URL + "/model/" + url.PathEscape(encodedARNModel) + "/invoke"

	_, bifrostErr := HandleAnthropicResponsesRequest(ctx, &fasthttp.Client{DisablePathNormalizing: true}, requestURL, request,
		AnthropicRequestBuildConfig{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6"},
		map[string]string{}, nil, nil, truncationTestLogger{})
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
	}
	assertEncodedPathPreserved(t, rec.get())
}

func TestHandleAnthropicResponsesStream_PreservesEncodedPath(t *testing.T) {
	rec := &recordedRequestURI{}
	server := encodedPathServer(t, rec, true)
	defer server.Close()

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    makeSimpleInput("Hello!"),
	}
	jsonData, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
		Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", IsStreaming: true,
	})
	if bifrostErr != nil {
		t.Fatalf("build: %s", bifrostErr.Error.Message)
	}
	requestURL := server.URL + "/model/" + url.PathEscape(encodedARNModel) + "/invoke-with-response-stream"

	stream, bifrostErr := HandleAnthropicResponsesStream(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{DisablePathNormalizing: true}), requestURL, jsonData,
		map[string]string{}, nil, 30, nil, false, false, schemas.Bedrock,
		truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
	}
	collectTruncationChunks(t, stream)
	assertEncodedPathPreserved(t, rec.get())
}

func TestHandleAnthropicChatCompletionStreaming_PreservesEncodedPath(t *testing.T) {
	rec := &recordedRequestURI{}
	server := encodedPathServer(t, rec, true)
	defer server.Close()

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	request := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello!")}}},
	}
	jsonData, bifrostErr := BuildAnthropicChatRequestBody(ctx, request, AnthropicRequestBuildConfig{
		Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", IsStreaming: true,
	})
	if bifrostErr != nil {
		t.Fatalf("build: %s", bifrostErr.Error.Message)
	}
	requestURL := server.URL + "/model/" + url.PathEscape(encodedARNModel) + "/invoke-with-response-stream"

	stream, bifrostErr := HandleAnthropicChatCompletionStreaming(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{DisablePathNormalizing: true}), requestURL, jsonData,
		map[string]string{}, nil, 30, nil, false, false, schemas.Bedrock,
		truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
	}
	collectTruncationChunks(t, stream)
	assertEncodedPathPreserved(t, rec.get())
}

func TestAnthropicProviderStreamingUsesBaseProviderForBetaFiltering(t *testing.T) {
	tests := []struct {
		name      string
		base      schemas.ModelProvider
		headers   []string
		overrides map[string]bool
		expected  string
	}{
		{
			name:      "anthropic override disables advisor beta",
			base:      schemas.Anthropic,
			headers:   []string{AnthropicAdvisorBetaHeader},
			overrides: map[string]bool{AnthropicAdvisorBetaHeaderPrefix: false},
		},
		{
			name: "bedrock filters beta headers",
			base: schemas.Bedrock,
			headers: []string{
				AnthropicFallbackCreditBetaHeader,
				AnthropicAdvisorBetaHeader,
				"made-up-beta-2030",
			},
			expected: AnthropicFallbackCreditBetaHeader,
		},
	}
	streamMethods := []struct {
		name string
		call func(*AnthropicProvider, *schemas.BifrostContext, schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError)
	}{
		{
			name: "chat",
			call: func(provider *AnthropicProvider, ctx *schemas.BifrostContext, key schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				request := &schemas.BifrostChatRequest{
					Provider: schemas.Anthropic,
					Model:    "claude-sonnet-4-6",
					Input: []schemas.ChatMessage{{
						Role:    schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello!")},
					}},
				}
				return provider.ChatCompletionStream(ctx, truncationPassthroughPostHook, nil, key, request)
			},
		},
		{
			name: "responses",
			call: func(provider *AnthropicProvider, ctx *schemas.BifrostContext, key schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				request := &schemas.BifrostResponsesRequest{
					Provider: schemas.Anthropic,
					Model:    "claude-sonnet-4-6",
					Input:    makeSimpleInput("Hello!"),
				}
				return provider.ResponsesStream(ctx, truncationPassthroughPostHook, nil, key, request)
			},
		},
	}

	for _, method := range streamMethods {
		for _, tc := range tests {
			t.Run(method.name+"/"+tc.name, func(t *testing.T) {
				gotHeader := make(chan string, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotHeader <- r.Header.Get(AnthropicBetaHeader)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(anthropicMessageStart + anthropicTextDelta + anthropicMessageStop))
				}))
				defer server.Close()

				provider := NewAnthropicProvider(&schemas.ProviderConfig{
					NetworkConfig: schemas.NetworkConfig{
						BaseURL:             server.URL,
						BetaHeaderOverrides: tc.overrides,
					},
					CustomProviderConfig: &schemas.CustomProviderConfig{
						CustomProviderKey: "anthropic-credits",
						BaseProviderType:  tc.base,
					},
				}, truncationTestLogger{})
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, tc.base)
				ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
					AnthropicBetaHeader: tc.headers,
				})
				key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}

				stream, bifrostErr := method.call(provider, ctx, key)
				if bifrostErr != nil {
					t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
				}
				collectTruncationChunks(t, stream)
				if got := <-gotHeader; got != tc.expected {
					t.Errorf("anthropic-beta = %q, want %q", got, tc.expected)
				}
			})
		}
	}
}

func TestAnthropicProviderTextCompletionUsesBaseProviderForBetaFiltering(t *testing.T) {
	tests := []struct {
		name      string
		base      schemas.ModelProvider
		overrides map[string]bool
	}{
		{
			name:      "anthropic override disables advisor beta",
			base:      schemas.Anthropic,
			overrides: map[string]bool{AnthropicAdvisorBetaHeaderPrefix: false},
		},
		{
			name: "bedrock feature table filters advisor beta",
			base: schemas.Bedrock,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type observedHeaders struct {
				beta          string
				authorization string
			}
			gotHeaders := make(chan observedHeaders, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeaders <- observedHeaders{
					beta:          r.Header.Get(AnthropicBetaHeader),
					authorization: r.Header.Get("Authorization"),
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"test","type":"completion","completion":"OK","model":"claude-opus-4-8","usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer server.Close()

			provider := NewAnthropicProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{
					BaseURL:             server.URL,
					BetaHeaderOverrides: tc.overrides,
				},
				CustomProviderConfig: &schemas.CustomProviderConfig{
					CustomProviderKey: "anthropic-credits",
					BaseProviderType:  tc.base,
				},
			}, truncationTestLogger{})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, tc.base)
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
				AnthropicBetaHeader: {AnthropicAdvisorBetaHeader},
			})
			ctx.SetValue(schemas.BifrostContextKeyPassthroughHeaders, map[string][]string{
				"authorization": {"Bearer caller-captured-token"},
			})
			key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}
			prompt := "Hello"

			_, bifrostErr := provider.TextCompletion(ctx, key, &schemas.BifrostTextCompletionRequest{
				Provider: schemas.ModelProvider("anthropic-credits"),
				Model:    "claude-opus-4-8",
				Input:    &schemas.TextCompletionInput{PromptStr: &prompt},
			})
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
			}
			got := <-gotHeaders
			if got.beta != "" {
				t.Errorf("anthropic-beta = %q, want it filtered", got.beta)
			}
			if got.authorization != "" {
				t.Errorf("custom upstream received captured caller Authorization %q", got.authorization)
			}
		})
	}
}

func BenchmarkAnthropicTextCompletionBaseProviderResolution(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.Anthropic)
	providerKey := schemas.ModelProvider("anthropic-credits")
	var resolved schemas.ModelProvider

	b.Run("provider-key", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			resolved = providerKey
		}
		if resolved != providerKey {
			b.Fatalf("provider key = %q, want %q", resolved, providerKey)
		}
	})
	b.Run("base-provider", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			resolved = schemas.ResolveBaseProvider(ctx, providerKey)
		}
		if resolved != schemas.Anthropic {
			b.Fatalf("base provider = %q, want %q", resolved, schemas.Anthropic)
		}
	})
}

// Automatic beta injection follows the strip gate and existing header policies.
func TestSafeguardsBetaGatesAndOverrides(t *testing.T) {
	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex, schemas.Azure, schemas.DeepSeek} {
		for _, model := range []string{"claude-opus-4-8", "claude-haiku-4-5"} {
			for _, present := range []bool{false, true} {
				ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
				req := &AnthropicMessageRequest{Model: model}
				if present {
					req.Safeguards = json.RawMessage(`{}`)
				}
				stripUnsupportedAnthropicFields(req, provider, model, false)
				if err := AddMissingBetaHeadersToContext(ctx, req, provider); err != nil {
					t.Fatal(err)
				}
				got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), provider)
				want := present && model == "claude-opus-4-8" && provider != schemas.DeepSeek
				if slices.Contains(got, AnthropicDangerousToolUseBetaHeader) != want {
					t.Fatalf("%s/%s present=%v: %v", provider, model, present, got)
				}
			}
		}
	}
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{AnthropicBetaHeader: {AnthropicDangerousToolUseBetaHeader, AnthropicCompactionBetaHeader}})
	req := &AnthropicMessageRequest{Model: "claude-opus-4-8", Safeguards: json.RawMessage(`{}`)}
	for range 2 {
		if err := AddMissingBetaHeadersToContext(ctx, req, schemas.Bedrock); err != nil {
			t.Fatal(err)
		}
	}
	got := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Bedrock)
	if len(got) != 2 {
		t.Fatalf("beta deduplication lost existing headers: %v", got)
	}
	got = FilterBetaHeadersForProvider(got, schemas.Bedrock, map[string]bool{AnthropicDangerousToolUseBetaHeaderPrefix: false})
	if slices.Contains(got, AnthropicDangerousToolUseBetaHeader) || !slices.Contains(got, AnthropicCompactionBetaHeader) {
		t.Fatalf("explicit override not respected: %v", got)
	}
}

func TestSafeguardsStreamHandler(t *testing.T) {
	const update = `{"type":"safeguards_update","safeguard_results":[{"id":"sg_1","verdict":"allow"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(AnthropicBetaHeader) != AnthropicDangerousToolUseBetaHeader {
			t.Errorf("missing beta on wire: %q", r.Header.Get(AnthropicBetaHeader))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []string{ptMsgStart(), update, `{"type":"future_unknown_event","safeguard_results":[]}`, ptMsgEnd()[0], ptMsgEnd()[1]} {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(frame, "type").String(), frame)
		}
	}))
	defer server.Close()
	for _, raw := range []bool{false, true} {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		body, buildErr := BuildAnthropicResponsesRequestBody(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic, Model: "claude-opus-4-8", Input: makeSimpleInput("hi"),
			Params: &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"safeguards": json.RawMessage(`{}`)}},
		}, AnthropicRequestBuildConfig{Provider: schemas.Anthropic, IsStreaming: true})
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		stream, err := HandleAnthropicResponsesStream(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{}), server.URL, body, nil, nil, 30, nil, false, raw, schemas.Anthropic, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		updates := 0
		for _, chunk := range collectTruncationChunks(t, stream) {
			if chunk.BifrostError != nil {
				t.Fatal(chunk.BifrostError)
			}
			response := chunk.BifrostResponsesStreamResponse
			if response == nil {
				continue
			}
			if response.Type == schemas.ResponsesStreamResponseTypeProviderRawEvent {
				t.Fatal("unknown event forwarded")
			}
			if response.Type == schemas.ResponsesStreamResponseTypeSafeguardsUpdate {
				updates++
				if raw && response.ExtraFields.RawResponse != update {
					t.Fatalf("raw frame lost: %v", response.ExtraFields.RawResponse)
				}
				out := ToAnthropicResponsesStreamResponse(ctx, response)
				if len(out) != 1 || string(out[0].SafeguardResults) != `[{"id":"sg_1","verdict":"allow"}]` {
					t.Fatalf("typed update lost: %#v", out)
				}
			}
		}
		if updates != 1 {
			t.Fatalf("raw=%v: got %d updates", raw, updates)
		}
	}
}

// TestResponsesStreamRawKeepsEveryUpstreamEvent: with raw capture on, the raw record (each chunk's
// raw in chunk order, a blank line apart, as the stream accumulator joins it for the log) holds every
// upstream event. Off the Anthropic routes message_delta makes no chunk of its own, so its frame,
// which carries stop_reason, usage and safeguard_results, rides ahead of message_stop; every held
// frame here comes right before message_stop, so this record is in upstream order
// (TestResponsesStreamRawHeldFrameOrder covers a held frame followed by a chunk with its own). On them
// a chunk's raw is echoed to the client as one SSE event, so every chunk keeps exactly one frame and a
// frame that makes no chunk (an event Bifrost does not know) stays out of the record.
func TestResponsesStreamRawKeepsEveryUpstreamEvent(t *testing.T) {
	const unknown = `{"type":"future_unknown_event"}`
	frames := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		unknown,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null,"safeguard_results":[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"toolu_1":{"type":"evaluated","outcome":"not_flagged"}}}}]},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(frame, "type").String(), frame)
		}
	}))
	defer server.Close()
	body := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)

	for _, tc := range []struct {
		name, integration string
		raw               bool
	}{
		{"go sdk", "", true},
		{"bedrock route", "bedrock", true},
		{"anthropic route", "anthropic", true},
		{"capture off", "bedrock", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.integration != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			}
			stream, err := HandleAnthropicResponsesStream(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{}), server.URL, body, nil, nil, 30, nil, false, tc.raw, schemas.Anthropic, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var record []string
			for _, chunk := range collectTruncationChunks(t, stream) {
				if chunk.BifrostError != nil {
					t.Fatal(chunk.BifrostError)
				}
				response := chunk.BifrostResponsesStreamResponse
				if response == nil || response.ExtraFields.RawResponse == nil {
					continue
				}
				raw, ok := response.ExtraFields.RawResponse.(string)
				if !ok {
					t.Fatalf("raw is %T, want string", response.ExtraFields.RawResponse)
				}
				// A single event declares its format; several in one chunk declare none.
				several := strings.Contains(raw, "\n\n")
				if several == (response.ExtraFields.RawResponseFormat != "") {
					t.Fatalf("format %q on raw %s", response.ExtraFields.RawResponseFormat, raw)
				}
				if several && tc.integration == "anthropic" {
					t.Fatalf("an Anthropic route chunk carries several frames: %s", raw)
				}
				record = append(record, raw)
			}
			if !tc.raw {
				if len(record) != 0 {
					t.Fatalf("raw captured with capture off: %v", record)
				}
				return
			}
			want := frames
			if tc.integration == "anthropic" {
				want = slices.DeleteFunc(slices.Clone(frames), func(f string) bool { return f == unknown })
			}
			if got, wantRecord := strings.Join(record, "\n\n"), strings.Join(want, "\n\n"); got != wantRecord {
				t.Fatalf("raw record:\n%s\nwant:\n%s", got, wantRecord)
			}
		})
	}
}

// TestResponsesStreamRawHeldFrameOrder pins where a held frame goes when a chunk with its own frame
// arrives first. A chunk keeps exactly its own frame so raw text plugins can edit it, so off the
// Anthropic routes an event Bifrost does not know is held past the ping that follows it and goes
// out on the closing chunk. On the Anthropic routes nothing is held and the event stays out.
func TestResponsesStreamRawHeldFrameOrder(t *testing.T) {
	const (
		start   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}}`
		unknown = `{"type":"future_unknown_event"}`
		ping    = `{"type":"ping"}`
		delta   = `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`
		stop    = `{"type":"message_stop"}`
	)
	frames := []string{start, unknown, ping, delta, stop}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(frame, "type").String(), frame)
		}
	}))
	defer server.Close()
	body := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)

	for _, tc := range []struct {
		name, integration string
		want              []string
	}{
		{"go sdk", "", []string{start, ping, unknown, delta, stop}},
		{"bedrock route", "bedrock", []string{start, ping, unknown, delta, stop}},
		{"anthropic route", "anthropic", []string{start, ping, delta, stop}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.integration != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			}
			stream, err := HandleAnthropicResponsesStream(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{}), server.URL, body, nil, nil, 30, nil, false, true, schemas.Anthropic, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var record []string
			for _, chunk := range collectTruncationChunks(t, stream) {
				if chunk.BifrostError != nil {
					t.Fatal(chunk.BifrostError)
				}
				response := chunk.BifrostResponsesStreamResponse
				if response == nil || response.ExtraFields.RawResponse == nil {
					continue
				}
				raw := response.ExtraFields.RawResponse.(string)
				// A chunk with its own frame keeps exactly that frame, so raw text plugins can edit it.
				if raw == ping && response.ExtraFields.RawResponseFormat == "" {
					t.Fatalf("the ping chunk lost its single-frame format")
				}
				record = append(record, raw)
			}
			if got, want := strings.Join(record, "\n\n"), strings.Join(tc.want, "\n\n"); got != want {
				t.Fatalf("raw record:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestStripUnsupportedAnthropicFieldsSafeguards(t *testing.T) {
	mk := func(model string) *AnthropicMessageRequest {
		var req AnthropicMessageRequest
		if err := sonic.Unmarshal([]byte(`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"safeguards":{"check":"auto_mode"}}`), &req); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		return &req
	}

	req := mk("claude-opus-4-8")
	stripUnsupportedAnthropicFields(req, schemas.Anthropic, "claude-opus-4-8", false)
	out, err := sonic.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !gjson.GetBytes(out, "safeguards").Exists() {
		t.Errorf("expected safeguards to be kept for Anthropic, got: %s", string(out))
	}

	// Anthropic direct is still model-gated: Haiku is outside the auto-mode model
	// set, so the field is stripped rather than sent to a model that refuses it.
	req = mk("claude-haiku-4-5")
	stripUnsupportedAnthropicFields(req, schemas.Anthropic, "claude-haiku-4-5", false)
	out, err = sonic.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if gjson.GetBytes(out, "safeguards").Exists() {
		t.Errorf("expected safeguards to be stripped for Anthropic on haiku, got: %s", string(out))
	}

	for _, provider := range []schemas.ModelProvider{schemas.Azure, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex} {
		for _, model := range []string{"claude-opus-4-8", "claude-sonnet-5", "claude-haiku-4-5"} {
			req := mk(model)
			stripUnsupportedAnthropicFields(req, provider, model, false)
			out, err := sonic.Marshal(req)
			if err != nil {
				t.Fatalf("marshal request for %s/%s: %v", provider, model, err)
			}
			if gjson.GetBytes(out, "safeguards").Exists() != (model != "claude-haiku-4-5") {
				t.Errorf("unexpected safeguards model gate on %s/%s, got: %s", provider, model, string(out))
			}
		}
	}
}

// notEmittedByRequestGating records beta headers that AddMissingBetaHeadersToContext
// cannot produce from a request body, with the reason. Everything else must be exercised
// by the corpus in TestAddMissingBetaHeadersFromRawBody_MatchesTypedPath.
var notEmittedByRequestGating = map[string]string{
	"AnthropicMCPClientBetaHeaderDeprecated": "superseded version constant kept for inbound matching; " +
		"gating emits AnthropicMCPClientBetaHeader",
	"AnthropicContext1MBetaHeader":      "opted into via network config or passthrough headers, not derived from the request body",
	"AnthropicRedactThinkingBetaHeader": "opted into via network config or passthrough headers, not derived from the request body",
	"AnthropicSkillsBetaHeader":         "opted into via network config or passthrough headers, not derived from the request body",
	"AnthropicOAuthBetaHeader":          "added by setKeyAuth for a workload identity bearer, not derived from the request body",
}

// TestEveryBetaHeaderIsCoveredByTheCorpus makes a newly added beta header loud.
//
// The equivalence corpus is only as good as its coverage: a header added next quarter with
// no corpus entry would be asserted by nothing, and the raw-body path could stop emitting
// it silently. This enumerates every Anthropic*BetaHeader constant in the package and
// requires each to be either produced by the corpus or explicitly recorded as
// not-gating-emitted with a reason.
//
// Prefix constants are excluded: they are matching helpers for FilterBetaHeadersForProvider,
// not values that gating emits.
func TestEveryBetaHeaderIsCoveredByTheCorpus(t *testing.T) {
	// 1. Every header value the corpus puts ON THE WIRE, across every provider.
	//
	// Deliberately measured after MergeBetaHeaders + FilterBetaHeadersForProvider rather
	// than off the context. The gating computing a header is not the same as the request
	// carrying it: the filter can drop a value the provider does not support. Stopping at the context
	// would pass for a header that is computed correctly and then silently discarded
	// before req.Header.Set(AnthropicBetaHeader, ...) in anthropic.go.
	providers := betaHeaderTestProviders()
	emitted := map[string]bool{}
	for _, body := range betaHeaderCorpus() {
		for _, provider := range providers {
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(body), provider); err != nil {
				continue
			}
			// The exact pipeline anthropic.go runs before setting the header.
			for _, h := range FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), provider) {
				emitted[h] = true
			}
		}
	}
	if len(emitted) == 0 {
		t.Fatal("the corpus put no beta headers on the wire at all, so this test is measuring nothing")
	}

	// 2. Every beta-header constant declared in the package.
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parsing package: %v", err)
	}
	constRe := regexp.MustCompile(`^Anthropic[A-Za-z0-9]*BetaHeader[A-Za-z0-9]*$`)
	declared := map[string]string{} // ident -> value
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if !constRe.MatchString(name.Name) || i >= len(vs.Values) {
							continue
						}
						lit, ok := vs.Values[i].(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						declared[name.Name] = strings.Trim(lit.Value, `"`)
					}
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no Anthropic*BetaHeader constants; the scan has broken")
	}

	var uncovered []string
	for ident, value := range declared {
		switch {
		case ident == "AnthropicBetaHeader":
			continue // the HTTP header name, not a beta value
		case strings.HasSuffix(ident, "Prefix"):
			continue // matcher for FilterBetaHeadersForProvider, never emitted
		case emitted[value]:
			continue
		}
		if _, excused := notEmittedByRequestGating[ident]; excused {
			continue
		}
		uncovered = append(uncovered, fmt.Sprintf("  %s = %q", ident, value))
	}
	sort.Strings(uncovered)

	if len(uncovered) > 0 {
		t.Errorf("%d beta header(s) never reach the wire from any corpus entry:\n%s\n\n"+
			"Either add a request body to betaHeaderCorpus() that triggers it (which also puts it "+
			"under the raw-vs-typed equivalence assertion), or record it in "+
			"notEmittedByRequestGating with the reason it cannot come from a request body.\n\n"+
			"A header that IS gated but never survives FilterBetaHeadersForProvider for any "+
			"provider is dead code on the request path, and shows up here the same way.",
			len(uncovered), strings.Join(uncovered, "\n"))
	}
}

// TestBetaGatingNeverReadsDroppedFields makes dropping messages and tools safe by
// construction instead of by vigilance.
//
// AddMissingBetaHeadersToContextFromRawBody deletes betaProbeDroppedFields from the body
// before decoding, so on that path req.Messages is nil, and every tool has had its bulk
// fields (input_schema, description) stripped. Everything the
// gating needs from them arrives as anthropicMessageBetaSignals. If someone adds a beta
// header gated on a new tool or message field and reads it off req directly, the typed
// path emits the header and the raw path silently does not — a passthrough request quietly
// loses it.
//
// The equivalence test catches that only when the corpus happens to contain a triggering
// body, and TestEveryBetaHeaderIsCoveredByTheCorpus can be silenced by an entry in
// notEmittedByRequestGating. This closes that gap at the source: the gating simply may not
// reference the dropped fields, so forgetting a signal is a compile-time-shaped failure
// rather than a behavioural one nobody notices.
func TestBetaGatingNeverReadsDroppedFields(t *testing.T) {
	// json field name -> Go struct field on AnthropicMessageRequest.
	// Checked on the source slice, not on `forbidden`: the tool bulk fields below are
	// added unconditionally, so a length check after them can never fire and an emptied
	// betaProbeDroppedFields would silently stop being covered.
	if len(betaProbeDroppedFields) == 0 {
		t.Fatal("betaProbeDroppedFields is empty; this guard would stop covering the dropped message fields")
	}
	forbidden := map[string]string{}
	for _, field := range betaProbeDroppedFields {
		forbidden[strings.ToUpper(field[:1])+field[1:]] = field
	}
	// Tool bulk fields are stripped from every tool before the probe decode, so the
	// gating must not read them either. Go field names for the json keys.
	for goName, jsonName := range map[string]string{"InputSchema": "input_schema", "Description": "description"} {
		forbidden[goName] = jsonName
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parsing package: %v", err)
	}

	var violations []string
	found := false
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != "addMissingBetaHeadersToContext" || fn.Body == nil {
					continue
				}
				found = true
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					recv, ok := sel.X.(*ast.Ident)
					if !ok || (recv.Name != "req" && recv.Name != "tool") {
						return true
					}
					if jsonName, bad := forbidden[sel.Sel.Name]; bad {
						violations = append(violations, fmt.Sprintf(
							"  %s reads %s.%s at %s (%q is removed on the raw-body path)",
							fn.Name.Name, recv.Name, sel.Sel.Name, fset.Position(sel.Pos()), jsonName))
					}
					return true
				})
			}
		}
	}
	if !found {
		t.Fatal("addMissingBetaHeadersToContext not found; this guard has broken and is asserting nothing")
	}

	sort.Strings(violations)
	if len(violations) > 0 {
		t.Errorf("the beta-header gating reads a field that the raw-body path removes before "+
			"decoding, so the raw and typed paths will disagree:\n%s\n\n"+
			"For a messages field: add it to anthropicMessageBetaSignals and compute it in BOTH "+
			"scanMessagesForBetaSignals (typed) and scanRawMessagesForBetaSignals (gjson).\n"+
			"For a tool field: remove it from betaProbeStrippedToolFields so the probe keeps it.",
			strings.Join(violations, "\n"))
	}
}

// signalFieldsAssignedIn returns the anthropicMessageBetaSignals fields a function sets.
func signalFieldsAssignedIn(t *testing.T, fnName string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parsing package: %v", err)
	}
	assigned := map[string]bool{}
	found := false
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != fnName || fn.Body == nil {
					continue
				}
				found = true
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					assign, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for _, lhs := range assign.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok {
							continue
						}
						if recv, ok := sel.X.(*ast.Ident); ok && recv.Name == "signals" {
							assigned[sel.Sel.Name] = true
						}
					}
					return true
				})
			}
		}
	}
	if !found {
		t.Fatalf("%s not found; this guard has broken and is asserting nothing", fnName)
	}
	return assigned
}

// TestTypedAndRawSignalScansStayInLockstep closes the last way a stale signal list can
// silently lose a beta header.
//
// TestBetaGatingNeverReadsDroppedFields stops the gating reading req.Tools/req.Messages
// directly, so every value must arrive as a signal. That leaves one gap: adding a signal
// to the TYPED scan and forgetting the RAW one. The typed path would then emit the header
// and the raw path would not, which is invisible unless the corpus happens to contain a
// body that triggers it — and TestEveryBetaHeaderIsCoveredByTheCorpus can be silenced via
// notEmittedByRequestGating.
//
// Requiring both scans to populate the identical field set makes that impossible to miss,
// independent of any corpus.
//
// Tools are deliberately absent here: they are no longer reduced to signals at all. The
// raw path keeps the tools array and strips only input_schema and description from each
// tool, so there is no list of needed tool fields that can go stale.
func TestTypedAndRawSignalScansStayInLockstep(t *testing.T) {
	for _, pair := range []struct{ typed, raw string }{
		{"scanMessagesForBetaSignals", "scanRawMessagesForBetaSignals"},
	} {
		typed := signalFieldsAssignedIn(t, pair.typed)
		raw := signalFieldsAssignedIn(t, pair.raw)
		if len(typed) == 0 {
			t.Errorf("%s sets no signals at all; the guard is measuring nothing", pair.typed)
			continue
		}
		for field := range typed {
			if !raw[field] {
				t.Errorf("%s sets signals.%s but %s does not: the typed path would emit the "+
					"beta header and the raw (passthrough) path would silently not. Add the "+
					"equivalent gjson check to %s.", pair.typed, field, pair.raw, pair.raw)
			}
		}
		for field := range raw {
			if !typed[field] {
				t.Errorf("%s sets signals.%s but %s does not: the raw path would emit the beta "+
					"header and the typed path would silently not. Add the equivalent check to %s.",
					pair.raw, field, pair.typed, pair.typed)
			}
		}
	}
}

// TestEveryOutboundPathSetsBetaHeadersIdentically stops the streaming and unary request
// builders drifting apart on beta headers while letting streaming resolve custom providers.
//
// anthropic.go builds outbound requests in several places — unary chat, streaming chat,
// unary responses, streaming responses — and each sets anthropic-beta with its own copy of
// the same three lines. Copies drift: a fix applied to the unary path and not the streaming
// one means streaming requests silently go out with a different beta set, which surfaces as
// a feature working on one call shape and not the other.
//
// Rather than trust that they match, this extracts every block that sets the header and
// compares them after normalizing the provider argument. Each path resolves the base provider
// for beta filtering while keeping the original provider name for passthrough gating.
func TestEveryOutboundPathSetsBetaHeadersIdentically(t *testing.T) {
	source, err := os.ReadFile("anthropic.go")
	if err != nil {
		t.Fatalf("reading anthropic.go: %v", err)
	}
	lines := strings.Split(string(source), "\n")

	// Each site is the `if betaHeaders := ...` guard plus its Set/else/Del body.
	var blocks []string
	var at []int
	for i, line := range lines {
		if !strings.Contains(line, "FilterBetaHeadersForProvider(MergeBetaHeaders(") {
			continue
		}
		end := i
		// end+1, not end: the body reads lines[end] AFTER incrementing, so a matching
		// call inside the final few lines of the file would index one past the slice.
		for end+1 < len(lines) && end < i+6 {
			end++
			if strings.TrimSpace(lines[end]) == "}" {
				break
			}
		}
		var b strings.Builder
		for _, l := range lines[i : end+1] {
			b.WriteString(strings.TrimSpace(l))
			b.WriteByte('\n')
		}
		blocks = append(blocks, b.String())
		at = append(at, i+1)
	}

	if len(blocks) != 3 {
		t.Fatalf("found %d beta-header blocks in anthropic.go; expected one unary and two "+
			"streaming blocks. The guard has broken, or a call was added/removed.", len(blocks))
	}

	resolvedProvider := "schemas.ResolveBaseProvider(ctx, providerName)"
	for i := range blocks {
		if !strings.Contains(blocks[i], resolvedProvider) {
			t.Errorf("beta-header block at anthropic.go:%d should resolve the base provider", at[i])
		}
	}

	normalize := func(block string) string {
		return strings.ReplaceAll(block, resolvedProvider, "providerName")
	}
	for i := 1; i < len(blocks); i++ {
		if normalize(blocks[i]) != normalize(blocks[0]) {
			t.Errorf("the beta-header block at anthropic.go:%d differs from the one at "+
				"anthropic.go:%d beyond resolving the provider, so these request paths can "+
				"send different anthropic-beta values for the same request.\n\nfirst:\n%s\ndiffering:\n%s",
				at[i], at[0], blocks[0], blocks[i])
		}
	}
	t.Logf("%d outbound beta-header blocks have matching filtering logic (lines %v)", len(blocks), at)
}

// TestRawPathWithCallerBetaHeadersMatchesTypedPath covers prefix suppression.
//
// When the caller supplies its own anthropic-beta, betaHeaderPrefixExists suppresses every
// derived header sharing a prefix with it. Both paths must reach the same answer: the raw
// path decodes a body whose tools have been stripped of input_schema and description, the
// typed path decodes them whole, and neither difference may change which headers survive.
// Checked for every corpus body and provider.
//
// A divergence here means the bet is wrong: some tool-derived header whose prefix the
// caller did not claim is emitted by the typed path and lost by the raw one.
func TestRawPathWithCallerBetaHeadersMatchesTypedPath(t *testing.T) {
	// A caller header that claims one unrelated prefix, so most derived headers are still
	// eligible. This is the adversarial case: if dropping tools loses anything, it shows here.
	callerBeta := []string{AnthropicContext1MBetaHeader}

	for name, body := range betaHeaderCorpus() {
		for _, provider := range betaHeaderTestProviders() {
			t.Run(fmt.Sprintf("%s/%s", name, provider), func(t *testing.T) {
				raw := []byte(body)

				headersOf := func(apply func(ctx *schemas.BifrostContext) error) []string {
					ctx := schemas.NewBifrostContext(nil, time.Time{})
					ctx.SetValue(schemas.BifrostContextKeyExtraHeaders,
						map[string][]string{AnthropicBetaHeader: callerBeta})
					if err := apply(ctx); err != nil {
						t.Fatalf("applying beta headers: %v", err)
					}
					extra, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
					got := append([]string(nil), extra[AnthropicBetaHeader]...)
					sort.Strings(got)
					return got
				}

				want := headersOf(func(ctx *schemas.BifrostContext) error {
					var req AnthropicMessageRequest
					if err := sonic.Unmarshal(raw, &req); err != nil {
						t.Fatalf("corpus body is not decodable: %v", err)
					}
					return AddMissingBetaHeadersToContext(ctx, &req, provider)
				})
				got := headersOf(func(ctx *schemas.BifrostContext) error {
					return AddMissingBetaHeadersToContextFromRawBody(ctx, raw, provider)
				})

				if !reflect.DeepEqual(got, want) {
					t.Errorf("with a caller-supplied anthropic-beta the raw path drops tools and "+
						"disagrees with the typed path.\nraw:   %v\ntyped: %v\nbody:  %s",
						got, want, body)
				}
			})
		}
	}
}

// TestBetaProbeNeverMutatesTheOutboundBody is the blast-radius check on stripping
// input_schema and description.
//
// Those fields are removed only from a local copy used for the probe decode. If the strip
// ever reached the body that goes upstream, every tool would arrive at Anthropic with no
// schema and no description: tool calling would break outright, on every request, for
// every passthrough client. That is a far worse failure than the memory it saves, so it is
// asserted rather than assumed.
func TestBetaProbeNeverMutatesTheOutboundBody(t *testing.T) {
	body := []byte(`{"model":"claude-opus-4-8","tools":[` +
		`{"type":"custom","name":"lookup","description":"Look something up",` +
		`"input_schema":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},` +
		`{"type":"computer_20250124","name":"computer","description":"Use the computer",` +
		`"input_schema":{"type":"object"}}` +
		`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)

	// Byte-for-byte snapshot: aliasing bugs show up as in-place edits, not just as a
	// different length.
	original := append([]byte(nil), body...)

	for _, provider := range betaHeaderTestProviders() {
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		if err := AddMissingBetaHeadersToContextFromRawBody(ctx, body, provider); err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		if !bytes.Equal(body, original) {
			t.Fatalf("%s: the probe mutated the caller's body in place.\ngot:  %s\nwant: %s",
				provider, body, original)
		}
	}

	// Belt and braces: the fields the probe strips are still present and intact.
	for i, want := range []string{"Look something up", "Use the computer"} {
		if got := providerUtils.GetJSONField(body, fmt.Sprintf("tools.%d.description", i)).String(); got != want {
			t.Errorf("tools.%d.description = %q, want %q", i, got, want)
		}
		if !providerUtils.JSONFieldExists(body, fmt.Sprintf("tools.%d.input_schema", i)) {
			t.Errorf("tools.%d.input_schema was removed from the outbound body", i)
		}
	}
	if got := providerUtils.GetJSONField(body, "tools.0.input_schema.properties.q.type").String(); got != "string" {
		t.Errorf("the nested schema was altered: tools.0.input_schema.properties.q.type = %q, want \"string\"", got)
	}
}

// TestAddMissingBetaHeaders_PerMessageEffortInjectsMidConversationOutputConfig: a
// per-message output_config.effort (Pi's mid-conversation effort override) is gated by
// beta mid-conversation-output-config-2026-07-01. Bifrost derives beta headers from the
// request body on both the typed and the raw-body path, so the header must be injected
// on both, and only when the per-message field is present.
func TestAddMissingBetaHeaders_PerMessageEffortInjectsMidConversationOutputConfig(t *testing.T) {
	const want = "mid-conversation-output-config-2026-07-01"
	withoutOverride := `{"model":"claude-opus-5-5","max_tokens":128,"output_config":{"effort":"high"},` +
		`"messages":[{"role":"user","content":"Say hello."}]}`

	t.Run("typed path", func(t *testing.T) {
		var req AnthropicMessageRequest
		if err := schemas.Unmarshal([]byte(perMessageEffortPiBody), &req); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if err := AddMissingBetaHeadersToContext(ctx, &req, schemas.Anthropic); err != nil {
			t.Fatalf("AddMissingBetaHeadersToContext: %v", err)
		}
		merged := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic)
		if !slices.Contains(merged, want) {
			t.Fatalf("typed path did not inject %q for a per-message output_config.effort; got %v", want, merged)
		}
	})

	t.Run("raw-body path", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(perMessageEffortPiBody), schemas.Anthropic); err != nil {
			t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
		}
		merged := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic)
		if !slices.Contains(merged, want) {
			t.Fatalf("raw-body path did not inject %q for a per-message output_config.effort; got %v", want, merged)
		}
	})

	t.Run("not injected without the per-message field", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(withoutOverride), schemas.Anthropic); err != nil {
			t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
		}
		merged := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic)
		if slices.Contains(merged, want) {
			t.Fatalf("%q injected although no message carries output_config: %v", want, merged)
		}
	})
}

// TestAddMissingBetaHeaders_ToolChangesInjectBetas (#8207): tool_addition / tool_removal
// blocks derive mid-conversation-tool-changes-2026-07-01 from the body; a by-value
// tool_definition (on the block or inside a compaction block's tool_changes) additionally
// derives inline-tools-2026-09-15. Both paths (typed and raw body) must agree, and the
// headers must not appear for a body without the blocks.
func TestAddMissingBetaHeaders_ToolChangesInjectBetas(t *testing.T) {
	corpus := betaHeaderCorpus()
	cases := []struct {
		name       string
		body       string
		wantChange bool
		wantInline bool
	}{
		{"by-reference removal", corpus["tool_removal by reference on a system message"], true, false},
		{"inline definition", corpus["tool_addition with an inline tool_definition"], true, true},
		{"compaction tool_changes inline definition", corpus["compaction tool_changes with an inline tool_definition"], true, true},
		{"compaction tool_changes by reference", corpus["compaction tool_changes by reference only (no inline beta)"], true, false},
		{"no tool changes", corpus["bare request"], false, false},
	}
	check := func(t *testing.T, merged []string, wantChange, wantInline bool) {
		t.Helper()
		if got := slices.Contains(merged, AnthropicMidConversationToolChangesBetaHeader); got != wantChange {
			t.Errorf("%s present=%v, want %v; got %v", AnthropicMidConversationToolChangesBetaHeader, got, wantChange, merged)
		}
		if got := slices.Contains(merged, AnthropicInlineToolsBetaHeader); got != wantInline {
			t.Errorf("%s present=%v, want %v; got %v", AnthropicInlineToolsBetaHeader, got, wantInline, merged)
		}
	}
	for _, tc := range cases {
		if tc.body == "" {
			t.Fatalf("corpus entry for %q missing", tc.name)
		}
		t.Run(tc.name+"/typed", func(t *testing.T) {
			var req AnthropicMessageRequest
			if err := schemas.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContext(ctx, &req, schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContext: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic), tc.wantChange, tc.wantInline)
		})
		t.Run(tc.name+"/raw", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(tc.body), schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic), tc.wantChange, tc.wantInline)
		})
	}
	t.Run("dropped where the provider lacks the feature", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(corpus["tool_addition with an inline tool_definition"]), schemas.DeepSeek); err != nil {
			t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
		}
		check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.DeepSeek), false, false)
	})
	for _, provider := range []schemas.ModelProvider{schemas.Vertex, schemas.Bedrock, schemas.Azure} {
		t.Run("kept on "+string(provider), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(corpus["tool_addition with an inline tool_definition"]), provider); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), provider), true, true)
		})
	}
}

// TestDefaultSupportsMidConversationSystem_ModelList pins the documented model list for
// mid-conversation system messages: Opus 4.8+, Sonnet 5.5 (not Sonnet 5), Fable/Mythos.
// Source: https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages
func TestDefaultSupportsMidConversationSystem_ModelList(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{"claude-opus-4-8", true},
		{"claude-opus-5", true},
		{"claude-opus-5-5", true},
		{"claude-sonnet-5-5", true},
		{"claude-fable-5-1", true},
		{"claude-haiku-5-5", true},
		{"claude-haiku-5-5-20261101", true},
		{"claude-sonnet-5", false},
		{"claude-opus-4-7", false},
		{"claude-haiku-4-5", false},
	} {
		if got := DefaultSupportsMidConversationSystem(schemas.Anthropic, tc.model); got != tc.want {
			t.Errorf("DefaultSupportsMidConversationSystem(anthropic, %q) = %v, want %v", tc.model, got, tc.want)
		}
	}
	if !DefaultSupportsMidConversationSystem(schemas.Vertex, "claude-sonnet-5-5") {
		t.Error("Vertex Sonnet 5.5 must report mid-conversation system support")
	}
	if DefaultSupportsMidConversationSystem(schemas.Vertex, "claude-sonnet-5") {
		t.Error("Vertex Sonnet 5 must not report mid-conversation system support")
	}
	// Per-message effort is the narrower gate: Opus 4.8 has system messages but no per-turn effort.
	if DefaultSupportsMidConversationOutputConfig(schemas.Anthropic, "claude-opus-4-8") {
		t.Error("Opus 4.8 must not report per-message effort support")
	}
	if !DefaultSupportsMidConversationOutputConfig(schemas.Anthropic, "claude-sonnet-5-5") {
		t.Error("Sonnet 5.5 must report per-message effort support")
	}
}

// TestHandleAnthropicResponsesRequest_KeepsBedrockInvokeGuardrailOutcome: Bedrock's native
// InvokeModel reports the guardrail outcome as top-level amazon-bedrock-* fields that
// AnthropicMessageResponse has no member for; the handler must keep them on the response.
func TestHandleAnthropicResponsesRequest_KeepsBedrockInvokeGuardrailOutcome(t *testing.T) {
	const trace = `{"guardrail":{"input":{"gr-1":[{"topicPolicy":{"topics":[{"name":"x","action":"BLOCKED"}]}}]},"outputs":[]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1},"amazon-bedrock-guardrailAction":"INTERVENED","amazon-bedrock-trace":` + trace + `}`))
	}))
	defer server.Close()

	run := func(provider schemas.ModelProvider) *schemas.BifrostResponsesResponse {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		request := &schemas.BifrostResponsesRequest{Provider: provider, Model: "claude-sonnet-4-6", Input: makeSimpleInput("Hello!")}
		resp, bifrostErr := HandleAnthropicResponsesRequest(ctx, &fasthttp.Client{}, server.URL+"/model/m/invoke", request,
			AnthropicRequestBuildConfig{Provider: provider, Model: "claude-sonnet-4-6"},
			map[string]string{}, nil, nil, truncationTestLogger{})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		return resp
	}

	resp := run(schemas.Bedrock)
	if got := resp.ProviderExtraFields[BedrockInvokeGuardrailActionKey]; got != "INTERVENED" {
		t.Errorf("guardrail action = %v, want INTERVENED", got)
	}
	raw, _ := resp.ProviderExtraFields[BedrockInvokeGuardrailTraceKey].(json.RawMessage)
	if string(raw) != trace {
		t.Errorf("guardrail trace = %s, want %s", raw, trace)
	}

	if extra := run(schemas.Anthropic).ProviderExtraFields; len(extra) != 0 {
		t.Errorf("a non-Bedrock response must not grow guardrail fields: %v", extra)
	}
}

// TestHandleAnthropicResponsesStream_KeepsBedrockInvokeGuardrailOutcome: on a native
// InvokeModelWithResponseStream the guardrail outcome arrives as top-level amazon-bedrock-*
// fields of the final event, which AnthropicStreamEvent has no member for; the terminal
// response chunk must carry them, verbatim.
func TestHandleAnthropicResponsesStream_KeepsBedrockInvokeGuardrailOutcome(t *testing.T) {
	const trace = `{"guardrail":{"input":{"gr-1":[{"topicPolicy":{"topics":[{"name":"x","action":"BLOCKED"}]}}]},"outputs":[]}}`
	body := anthropicMessageStart + anthropicTextDelta +
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":5},"amazon-bedrock-guardrailAction":"INTERVENED","amazon-bedrock-trace":` + trace + `}` + "\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	run := func(plain string) []*schemas.BifrostStreamChunk {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		request := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "claude-sonnet-4-6", Input: makeSimpleInput("Hello!")}
		jsonData, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{Provider: schemas.Bedrock, Model: "claude-sonnet-4-6", IsStreaming: true})
		if bifrostErr != nil {
			t.Fatalf("build: %s", bifrostErr.Error.Message)
		}
		stream, bifrostErr := HandleAnthropicResponsesStream(ctx, providerUtils.BuildStreamingClient(&fasthttp.Client{}), server.URL+"/model/m/invoke-with-response-stream"+plain, jsonData,
			map[string]string{}, nil, 30, nil, false, false, schemas.Bedrock,
			truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		return collectTruncationChunks(t, stream)
	}

	chunks := run("")
	var carrying int
	for _, chunk := range chunks {
		if chunk.BifrostResponsesStreamResponse == nil || chunk.BifrostResponsesStreamResponse.Response == nil {
			continue
		}
		extra := chunk.BifrostResponsesStreamResponse.Response.ProviderExtraFields
		if extra[BedrockInvokeGuardrailActionKey] == nil && extra[BedrockInvokeGuardrailTraceKey] == nil {
			continue
		}
		carrying++
		if chunk.BifrostResponsesStreamResponse.Type != schemas.ResponsesStreamResponseTypeCompleted {
			t.Errorf("guardrail outcome rode on %s, want the terminal completed chunk", chunk.BifrostResponsesStreamResponse.Type)
		}
		if got := extra[BedrockInvokeGuardrailActionKey]; got != "INTERVENED" {
			t.Errorf("guardrail action = %v, want INTERVENED", got)
		}
		raw, _ := extra[BedrockInvokeGuardrailTraceKey].(json.RawMessage)
		if string(raw) != trace {
			t.Errorf("guardrail trace = %s, want %s", raw, trace)
		}
	}
	if carrying != 1 {
		t.Fatalf("%d chunks carried the guardrail outcome, want exactly 1", carrying)
	}
}

// TestResolveAnthropicProgrammaticCaller pins the version rule. allowed_callers must
// name the code execution version the request declares: Anthropic auto-injects a
// code_execution tool for the caller, which 400s ("Auto-injecting tools would
// conflict with existing tool names: ['code_execution']") when the versions differ.
func TestResolveAnthropicProgrammaticCaller(t *testing.T) {
	tests := []struct {
		name            string
		declaredVersion string
		hasCodeExec     bool
		wantCaller      string
		wantEmitVersion string
	}{
		{
			name:        "no code execution tool: Anthropic auto-injects the named version",
			hasCodeExec: false,
			wantCaller:  "code_execution_20260120",
		},
		{
			name:            "version-less code_interpreter is raised to reach programmatic tool calling",
			declaredVersion: "",
			hasCodeExec:     true,
			wantCaller:      "code_execution_20260120",
			wantEmitVersion: "code_execution_20260120",
		},
		{
			name:            "explicit 20250825 is matched verbatim",
			declaredVersion: "code_execution_20250825",
			hasCodeExec:     true,
			wantCaller:      "code_execution_20250825",
		},
		{
			name:            "explicit 20260120 is matched verbatim",
			declaredVersion: "code_execution_20260120",
			hasCodeExec:     true,
			wantCaller:      "code_execution_20260120",
		},
		{
			name:            "explicit 20260521 is matched verbatim",
			declaredVersion: "code_execution_20260521",
			hasCodeExec:     true,
			wantCaller:      "code_execution_20260521",
		},
		{
			name:            "unrecognized version is named as declared and left alone",
			declaredVersion: "code_execution_20270101",
			hasCodeExec:     true,
			wantCaller:      "code_execution_20270101",
		},
		{
			name:            "legacy 20250522 has no caller value",
			declaredVersion: "code_execution_20250522",
			hasCodeExec:     true,
			wantCaller:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caller, emitVersion := resolveAnthropicProgrammaticCaller(tt.declaredVersion, tt.hasCodeExec)
			if caller != tt.wantCaller {
				t.Errorf("caller = %q, want %q", caller, tt.wantCaller)
			}
			if emitVersion != tt.wantEmitVersion {
				t.Errorf("emitVersion = %q, want %q", emitVersion, tt.wantEmitVersion)
			}
		})
	}
}

// TestAnthropicAllowedCallers covers the value rewrite itself.
func TestAnthropicAllowedCallers(t *testing.T) {
	tests := []struct {
		name               string
		in                 []string
		programmaticCaller string
		want               []string
	}{
		{name: "direct is shared", in: []string{"direct"}, programmaticCaller: "code_execution_20260120", want: []string{"direct"}},
		{name: "programmatic is renamed", in: []string{"programmatic"}, programmaticCaller: "code_execution_20260120", want: []string{"code_execution_20260120"}},
		{name: "renamed to the declared version", in: []string{"programmatic"}, programmaticCaller: "code_execution_20250825", want: []string{"code_execution_20250825"}},
		{name: "mixed list", in: []string{"direct", "programmatic"}, programmaticCaller: "code_execution_20260521", want: []string{"direct", "code_execution_20260521"}},
		{name: "anthropic values pass through", in: []string{"code_execution_20260120"}, programmaticCaller: "code_execution_20260120", want: []string{"code_execution_20260120"}},
		{name: "collapses duplicates after rename", in: []string{"programmatic", "code_execution_20260120"}, programmaticCaller: "code_execution_20260120", want: []string{"code_execution_20260120"}},
		{name: "unexpressible caller is dropped", in: []string{"programmatic"}, programmaticCaller: "", want: nil},
		{name: "unexpressible caller leaves direct alone", in: []string{"direct", "programmatic"}, programmaticCaller: "", want: []string{"direct"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := anthropicAllowedCallers(tt.in, tt.programmaticCaller)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestAddMissingBetaHeaders_InlineDefinitionCarriesItsOwnBetas: a tool defined by value inside
// a tool_addition block needs the same beta headers its tools[] twin would get (strict ->
// structured outputs, defer_loading -> tool search), on both the typed and the raw path, and
// inside compaction tool_changes too. An inline mcp_toolset needs the MCP client beta.
func TestAddMissingBetaHeaders_InlineDefinitionCarriesItsOwnBetas(t *testing.T) {
	corpus := betaHeaderCorpus()
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			"inline strict + defer_loading", corpus["tool_addition inline definition with strict and defer_loading"],
			[]string{AnthropicStructuredOutputsBetaHeader, AnthropicToolSearchBetaHeader, AnthropicInlineToolsBetaHeader},
		},
		{
			"compaction inline strict", corpus["compaction tool_changes inline definition with strict"],
			[]string{AnthropicStructuredOutputsBetaHeader, AnthropicInlineToolsBetaHeader},
		},
		{
			"inline mcp_toolset", corpus["tool_addition inline mcp_toolset definition"],
			[]string{AnthropicMCPClientInlineToolsBetaHeader, AnthropicInlineToolsBetaHeader},
		},
	}
	for _, tc := range cases {
		if tc.body == "" {
			t.Fatalf("corpus entry for %q missing", tc.name)
		}
		check := func(t *testing.T, merged []string) {
			t.Helper()
			for _, want := range tc.want {
				if !slices.Contains(merged, want) {
					t.Errorf("beta %s missing; got %v", want, merged)
				}
			}
		}
		t.Run(tc.name+"/typed", func(t *testing.T) {
			var req AnthropicMessageRequest
			if err := schemas.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContext(ctx, &req, schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContext: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic))
		})
		t.Run(tc.name+"/raw", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(tc.body), schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic))
		})
	}
}

// TestAddMissingBetaHeaders_SingleMCPClientDate: mcp_servers and an inline mcp_toolset must
// not produce two mcp-client-* betas. With an inline toolset present the inline-era date is
// the one sent; without it the regular one stays.
func TestAddMissingBetaHeaders_SingleMCPClientDate(t *testing.T) {
	corpus := betaHeaderCorpus()
	cases := []struct {
		name string
		body string
		want string
	}{
		{"mcp_servers + inline toolset", corpus["tool_addition inline mcp_toolset definition"], AnthropicMCPClientInlineToolsBetaHeader},
		{"mcp_servers only", `{"model":"claude-sonnet-5-5","mcp_servers":[{"type":"url","url":"https://mcp.example.com","name":"calendar"}],"messages":[{"role":"user","content":"hi"}]}`, AnthropicMCPClientBetaHeader},
	}
	for _, tc := range cases {
		check := func(t *testing.T, merged []string) {
			t.Helper()
			var mcp []string
			for _, h := range merged {
				if strings.HasPrefix(h, AnthropicMCPClientBetaHeaderPrefix) {
					mcp = append(mcp, h)
				}
			}
			if len(mcp) != 1 || mcp[0] != tc.want {
				t.Errorf("mcp-client betas = %v, want exactly [%s]", mcp, tc.want)
			}
		}
		t.Run(tc.name+"/typed", func(t *testing.T) {
			var req AnthropicMessageRequest
			if err := schemas.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContext(ctx, &req, schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContext: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic))
		})
		t.Run(tc.name+"/raw", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if err := AddMissingBetaHeadersToContextFromRawBody(ctx, []byte(tc.body), schemas.Anthropic); err != nil {
				t.Fatalf("AddMissingBetaHeadersToContextFromRawBody: %v", err)
			}
			check(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.Anthropic))
		})
	}
}

// parseJSONInput backs every /v1/responses tool_use site (function_call,
// mcp_call, mcp_approval_request). Invalid arguments must come back as {}:
// the raw bytes would fail the request marshal with a 500.
func TestParseJSONInput(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"empty":            {``, `{}`},
		"empty object":     {`{}`, `{}`},
		"valid keeps keys": {`{"z": 1, "a": {"b": true}}`, `{"z":1,"a":{"b":true}}`},
	}
	for name, arguments := range invalidToolArgumentCases {
		cases[name] = struct{ in, want string }{arguments, `{}`}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := string(parseJSONInput(tc.in)); got != tc.want {
				t.Errorf("parseJSONInput(%q) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

// ConvertBifrostFinishReasonToAnthropic is the shared egress mapping for Anthropic-shaped
// responses. Only reasons Anthropic defines may leave it: a policy block (content_filter,
// Bedrock's guardrail_intervened) is refusal, any other unknown reason is end_turn.
func TestConvertBifrostFinishReasonToAnthropic(t *testing.T) {
	tests := []struct {
		name     string
		reason   string
		expected AnthropicStopReason
	}{
		{"stop", "stop", AnthropicStopReasonEndTurn},
		{"length", "length", AnthropicStopReasonMaxTokens},
		{"tool_calls", "tool_calls", AnthropicStopReasonToolUse},
		{"content_filter", "content_filter", AnthropicStopReasonRefusal},
		{"refusal passes through", "refusal", AnthropicStopReasonRefusal},
		{"model_context_window_exceeded passes through", "model_context_window_exceeded", AnthropicStopReasonModelContextWindowExceeded},
		{"guardrail_intervened becomes refusal", "guardrail_intervened", AnthropicStopReasonRefusal},
		{"malformed_model_output becomes end_turn", "malformed_model_output", AnthropicStopReasonEndTurn},
		{"unset stays empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ConvertBifrostFinishReasonToAnthropic(tt.reason); got != tt.expected {
				t.Errorf("ConvertBifrostFinishReasonToAnthropic(%q) = %q, want %q", tt.reason, got, tt.expected)
			}
		})
	}
}

// A Bedrock guardrail block reaching /anthropic/v1/messages has no guardrail header to carry
// the signal, so it must surface as refusal rather than an ordinary end_turn.
func TestToAnthropicResponsesResponse_GuardrailInterventionIsRefusal(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	resp := ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{
		ID:         schemas.Ptr("resp_1"),
		Model:      "global.anthropic.claude-haiku-4-5-20251001-v1:0",
		StopReason: schemas.Ptr("guardrail_intervened"),
		IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{
			Reason: schemas.ResponsesResponseIncompleteReasonContentFilter,
		},
		Output: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Sorry, the model cannot answer this question.")},
		}},
	})
	if resp == nil {
		t.Fatal("ToAnthropicResponsesResponse returned nil")
	}
	if resp.StopReason != AnthropicStopReasonRefusal {
		t.Errorf("stop_reason = %q, want %q", resp.StopReason, AnthropicStopReasonRefusal)
	}
}

func BenchmarkConvertBifrostFinishReasonToAnthropic(b *testing.B) {
	for _, reason := range []string{"stop", "refusal", "guardrail_intervened", "malformed_model_output"} {
		b.Run(reason, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = ConvertBifrostFinishReasonToAnthropic(reason)
			}
		})
	}
}
