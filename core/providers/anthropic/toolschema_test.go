package anthropic

import (
	"context"
	"net/http"
	"strings"
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// A root allOf with a member that never matches has no flattened object form, so the
// chat and Responses converters, which both normalize here, answer the caller with a 400.
func TestNormalizeAnthropicToolInputSchemaRejectsFalseAllOfMember(t *testing.T) {
	var params schemas.ToolFunctionParameters
	if err := schemas.Unmarshal([]byte(`{"type":"object","allOf":[{"not":{}},{"properties":{"q":{"type":"string"}},"required":["q"]}]}`), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	_, err := NormalizeAnthropicToolInputSchema(&params)
	if err == nil {
		t.Fatal("expected the schema to be rejected")
	}
	bifrostErr, ok := providerUtils.AsBifrostBadRequestError(err)
	if !ok || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected a 400, got %v", err)
	}
	if !strings.Contains(err.Error(), "never matches") {
		t.Fatalf("error does not say the schema never matches: %v", err)
	}
}

// codexUnionToolSchema returns a reduced version of Codex's automation_update
// schema: its root alternatives are references, while nullable fields retain a
// nested anyOf that Anthropic accepts.
func codexUnionToolSchema(t *testing.T) *schemas.ToolFunctionParameters {
	t.Helper()
	var schema schemas.ToolFunctionParameters
	raw := []byte(`{
		"type":"object",
		"properties":{},
		"$defs":{
			"view":{"type":"object","properties":{"mode":{"type":"string","enum":["view"]},"id":{"type":"string"}},"required":["mode","id"],"additionalProperties":false},
			"create":{"type":"object","properties":{"mode":{"type":"string","enum":["create"]},"name":{"type":"string"},"notificationPolicy":{"anyOf":[{"type":"string"},{"type":"null"}]}},"required":["mode","name"],"additionalProperties":false},
			"createGroup":{"oneOf":[{"$ref":"#/$defs/create"}]}
		},
		"oneOf":[{"$ref":"#/$defs/view"},{"$ref":"#/$defs/createGroup"}]
	}`)
	if err := schemas.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal test schema: %v", err)
	}
	return &schema
}

// TestNormalizeAnthropicToolInputSchemaOtherRootCompositions verifies the two
// other composition keywords named by Anthropic's validation error.
func TestNormalizeAnthropicToolInputSchemaOtherRootCompositions(t *testing.T) {
	for _, test := range []struct {
		name         string
		raw          string
		wantRequired []string
	}{
		{
			name:         "anyOf intersects required fields",
			raw:          `{"type":"object","anyOf":[{"type":"object","properties":{"mode":{"type":"string"},"left":{"type":"string"}},"required":["mode","left"]},{"type":"object","properties":{"mode":{"type":"string"},"right":{"type":"string"}},"required":["mode","right"]}]}`,
			wantRequired: []string{"mode"},
		},
		{
			name:         "allOf unions required fields",
			raw:          `{"type":"object","allOf":[{"type":"object","properties":{"left":{"type":"string"}},"required":["left"]},{"type":"object","properties":{"right":{"type":"string"}},"required":["right"]}]}`,
			wantRequired: []string{"left", "right"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var schema schemas.ToolFunctionParameters
			if err := schemas.Unmarshal([]byte(test.raw), &schema); err != nil {
				t.Fatalf("unmarshal schema: %v", err)
			}
			normalized, err := NormalizeAnthropicToolInputSchema(&schema)
			if err != nil {
				t.Fatalf("normalize schema: %v", err)
			}
			if len(normalized.OneOf) != 0 || len(normalized.AnyOf) != 0 || len(normalized.AllOf) != 0 {
				t.Fatal("expected root composition to be removed")
			}
			if !equalStringSlices(normalized.Required, test.wantRequired) {
				t.Fatalf("required = %v, want %v", normalized.Required, test.wantRequired)
			}
		})
	}
}

// TestNormalizeAnthropicToolInputSchemaKeepsExplicitEmptyRequired checks a root
// composition: an explicit required: [] stays present, and an absent one stays absent.
func TestNormalizeAnthropicToolInputSchemaKeepsExplicitEmptyRequired(t *testing.T) {
	for _, test := range []struct {
		name, raw    string
		wantRequired bool
	}{
		{"explicit empty", `{"type":"object","properties":{},"required":[],"allOf":[{"type":"object","properties":{}}]}`, true},
		{"absent", `{"type":"object","properties":{},"allOf":[{"type":"object","properties":{}}]}`, false},
		{"absent with disjoint anyOf required", `{"type":"object","anyOf":[{"type":"object","properties":{"left":{"type":"string"}},"required":["left"]},{"type":"object","properties":{"right":{"type":"string"}},"required":["right"]}]}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var schema schemas.ToolFunctionParameters
			if err := schemas.Unmarshal([]byte(test.raw), &schema); err != nil {
				t.Fatalf("unmarshal schema: %v", err)
			}
			normalized, err := NormalizeAnthropicToolInputSchema(&schema)
			if err != nil {
				t.Fatalf("normalize schema: %v", err)
			}
			out, err := schemas.MarshalSorted(normalized)
			if err != nil {
				t.Fatalf("marshal schema: %v", err)
			}
			if got := strings.Contains(string(out), `"required":[]`); got != test.wantRequired {
				t.Fatalf("required: [] present = %v, want %v: %s", got, test.wantRequired, out)
			}
		})
	}
}

// TestNormalizeAnthropicToolInputSchemaRawRootCompositions verifies that raw
// parameters keep root compositions only in their bytes, so the normalizer must
// decode and rewrite them, while raw schemas without one still pass through.
func TestNormalizeAnthropicToolInputSchemaRawRootCompositions(t *testing.T) {
	for _, test := range []struct {
		name         string
		raw          string
		wantRequired []string
	}{
		{
			name:         "oneOf",
			raw:          `{"type":"object","oneOf":[{"type":"object","properties":{"mode":{"type":"string"},"left":{"type":"string"}},"required":["mode","left"]},{"type":"object","properties":{"mode":{"type":"string"},"right":{"type":"string"}},"required":["mode","right"]}]}`,
			wantRequired: []string{"mode"},
		},
		{
			name:         "anyOf",
			raw:          `{"type":"object","anyOf":[{"type":"object","properties":{"mode":{"type":"string"},"left":{"type":"string"}},"required":["mode","left"]},{"type":"object","properties":{"mode":{"type":"string"},"right":{"type":"string"}},"required":["mode","right"]}]}`,
			wantRequired: []string{"mode"},
		},
		{
			name:         "allOf",
			raw:          `{"type":"object","allOf":[{"type":"object","properties":{"left":{"type":"string"}},"required":["left"]},{"type":"object","properties":{"right":{"type":"string"}},"required":["right"]}]}`,
			wantRequired: []string{"left", "right"},
		},
		{
			// A list of types is valid JSON Schema; the flattened root is an object either way.
			name:         "anyOf under a list of types",
			raw:          `{"type":["object"],"anyOf":[{"type":"object","properties":{"mode":{"type":"string"},"left":{"type":"string"}},"required":["mode","left"]},{"type":"object","properties":{"mode":{"type":"string"},"right":{"type":"string"}},"required":["mode","right"]}]}`,
			wantRequired: []string{"mode"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			params, err := schemas.NewRawToolFunctionParameters([]byte(test.raw))
			if err != nil {
				t.Fatalf("create raw tool parameters: %v", err)
			}
			normalized, err := NormalizeAnthropicToolInputSchema(params)
			if err != nil {
				t.Fatalf("normalize schema: %v", err)
			}
			marshaled, err := schemas.Marshal(normalized)
			if err != nil {
				t.Fatalf("marshal normalized schema: %v", err)
			}
			var root map[string]interface{}
			if err := schemas.Unmarshal(marshaled, &root); err != nil {
				t.Fatalf("unmarshal normalized schema: %v", err)
			}
			for _, key := range []string{"oneOf", "anyOf", "allOf"} {
				if _, ok := root[key]; ok {
					t.Fatalf("root %s reached the Anthropic input_schema: %s", key, marshaled)
				}
			}
			if !equalStringSlices(normalized.Required, test.wantRequired) {
				t.Fatalf("required = %v, want %v", normalized.Required, test.wantRequired)
			}
			if root["type"] != "object" {
				t.Fatalf("root type = %v, want \"object\": %s", root["type"], marshaled)
			}
		})
	}

	t.Run("root members without a typed field survive the rewrite", func(t *testing.T) {
		params, err := schemas.NewRawToolFunctionParameters([]byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","minProperties":1,"anyOf":[{"type":"object","properties":{"mode":{"type":"string"},"left":{"type":"string"}},"required":["mode","left"]},{"type":"object","properties":{"mode":{"type":"string"},"right":{"type":"string"}},"required":["mode","right"]}]}`))
		if err != nil {
			t.Fatalf("create raw tool parameters: %v", err)
		}
		normalized, err := NormalizeAnthropicToolInputSchema(params)
		if err != nil {
			t.Fatalf("normalize schema: %v", err)
		}
		// The chat path also applies Normalized() before sending the schema.
		for name, schema := range map[string]*schemas.ToolFunctionParameters{"normalized": normalized, "key-sorted": normalized.Normalized()} {
			marshaled, err := schemas.Marshal(schema)
			if err != nil {
				t.Fatalf("%s: marshal schema: %v", name, err)
			}
			var root map[string]interface{}
			if err := schemas.Unmarshal(marshaled, &root); err != nil {
				t.Fatalf("%s: unmarshal schema: %v", name, err)
			}
			if _, ok := root["anyOf"]; ok {
				t.Fatalf("%s: root anyOf reached the Anthropic input_schema: %s", name, marshaled)
			}
			if root["$schema"] != "https://json-schema.org/draft/2020-12/schema" || root["minProperties"] != float64(1) {
				t.Fatalf("%s: root members without a typed field were lost: %s", name, marshaled)
			}
		}
	})

	t.Run("raw schema without a root composition stays raw", func(t *testing.T) {
		params, err := schemas.NewRawToolFunctionParameters([]byte(`{"type":"object","properties":{"note":{"anyOf":[{"type":"string"},{"type":"null"}]}}}`))
		if err != nil {
			t.Fatalf("create raw tool parameters: %v", err)
		}
		normalized, err := NormalizeAnthropicToolInputSchema(params)
		if err != nil {
			t.Fatalf("normalize schema: %v", err)
		}
		if normalized != params {
			t.Fatal("expected the raw schema to pass through without being decoded")
		}
	})

	t.Run("raw schema that does not decode is a bad request", func(t *testing.T) {
		params, err := schemas.NewRawToolFunctionParameters([]byte(`{"required":"mode","oneOf":[{"type":"object"}]}`))
		if err != nil {
			t.Fatalf("create raw tool parameters: %v", err)
		}
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		_, bifrostErr := BuildAnthropicChatRequestBody(ctx, &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-fable-5",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "broken", Parameters: params},
			}}},
		}, AnthropicRequestBuildConfig{Provider: schemas.Anthropic})
		assertAnthropicBadRequest(t, bifrostErr)
	})
}

// TestNormalizeAnthropicToolInputSchemaRootOneOf verifies that root
// alternatives are merged without removing accepted nested composition.
func TestNormalizeAnthropicToolInputSchemaRootOneOf(t *testing.T) {
	original := codexUnionToolSchema(t)
	normalized, err := NormalizeAnthropicToolInputSchema(original)
	if err != nil {
		t.Fatalf("normalize schema: %v", err)
	}

	if len(normalized.OneOf) != 0 || len(normalized.AnyOf) != 0 || len(normalized.AllOf) != 0 {
		t.Fatal("expected all root composition keywords to be removed")
	}
	if normalized.Type != "object" {
		t.Fatalf("expected object root, got %q", normalized.Type)
	}
	if got := normalized.Properties.Keys(); !equalStringSlices(got, []string{"mode", "id", "name", "notificationPolicy"}) {
		t.Fatalf("unexpected merged property order: %v", got)
	}
	if got := normalized.Required; !equalStringSlices(got, []string{"mode"}) {
		t.Fatalf("expected common required fields, got %v", got)
	}
	if normalized.AdditionalProperties == nil || normalized.AdditionalProperties.AdditionalPropertiesBool == nil || *normalized.AdditionalProperties.AdditionalPropertiesBool {
		t.Fatal("expected merged schema to retain additionalProperties:false")
	}
	mode, _ := normalized.Properties.Get("mode")
	modeSchema := testOrderedMap(mode)
	if modeSchema == nil {
		t.Fatal("expected merged mode schema")
	}
	if _, ok := modeSchema.Get("anyOf"); !ok {
		t.Fatal("expected conflicting mode definitions to become a nested anyOf")
	}
	notification, _ := normalized.Properties.Get("notificationPolicy")
	notificationSchema := testOrderedMap(notification)
	if notificationSchema == nil {
		t.Fatal("expected notificationPolicy schema")
	}
	if _, ok := notificationSchema.Get("anyOf"); !ok {
		t.Fatal("expected the existing nested anyOf to survive")
	}

	if len(original.OneOf) != 2 || original.Properties.Len() != 0 {
		t.Fatal("normalization mutated the caller-owned schema")
	}
}

// TestAnthropicOpenAICompatibleToolPathsNormalizeRootOneOf verifies both API
// integrations use the same Anthropic compatibility transform.
func TestAnthropicOpenAICompatibleToolPathsNormalizeRootOneOf(t *testing.T) {
	t.Run("chat completions", func(t *testing.T) {
		schema := codexUnionToolSchema(t)
		req := &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-fable-5",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:       "automation_update",
					Parameters: schema,
				},
			}}},
		}
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		converted, err := ToAnthropicChatRequest(ctx, req)
		if err != nil {
			t.Fatalf("convert chat request: %v", err)
		}
		assertAnthropicRootCompositionRemoved(t, converted.Tools[0].InputSchema)
	})

	t.Run("responses", func(t *testing.T) {
		schema := codexUnionToolSchema(t)
		name := "automation_update"
		tool := &schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeFunction,
			Name: &name,
			ResponsesToolFunction: &schemas.ResponsesToolFunction{
				Parameters: schema,
			},
		}
		convertedTools, _, err := convertBifrostToolsToAnthropic(
			schemas.ResolveModelCaps(schemas.Anthropic, "claude-fable-5"),
			[]schemas.ResponsesTool{*tool},
			schemas.Anthropic,
		)
		if err != nil {
			t.Fatalf("convert responses tools: %v", err)
		}
		if len(convertedTools) != 1 {
			t.Fatal("expected converted tool")
		}
		assertAnthropicRootCompositionRemoved(t, convertedTools[0].InputSchema)
	})
}

func TestNormalizeAnthropicToolInputSchemaPreservesAllOfPropertyConjunction(t *testing.T) {
	var schema schemas.ToolFunctionParameters
	if err := schemas.Unmarshal([]byte(`{
		"type":"object",
		"allOf":[
			{"type":"object","properties":{"name":{"type":"string"}}},
			{"type":"object","properties":{"name":{"maxLength":5}}}
		]
	}`), &schema); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}

	normalized, err := NormalizeAnthropicToolInputSchema(&schema)
	if err != nil {
		t.Fatalf("normalize schema: %v", err)
	}
	assertAnthropicPropertyComposition(t, normalized.Normalized(), "name", "allOf", 2)

	chatTool, err := convertFunctionToolToAnthropic(schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:       "constrained_name",
			Parameters: &schema,
		},
	})
	if err != nil {
		t.Fatalf("convert chat tool: %v", err)
	}
	assertAnthropicPropertyComposition(t, chatTool.InputSchema, "name", "allOf", 2)

	name := "constrained_name"
	responseTools, _, err := convertBifrostToolsToAnthropic(
		schemas.ResolveModelCaps(schemas.Anthropic, "claude-fable-5"),
		[]schemas.ResponsesTool{{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  &name,
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schema},
		}},
		schemas.Anthropic,
	)
	if err != nil {
		t.Fatalf("convert responses tool: %v", err)
	}
	assertAnthropicPropertyComposition(t, responseTools[0].InputSchema, "name", "allOf", 2)
}

func TestNormalizeAnthropicToolInputSchemaRejectsExcessiveComplexity(t *testing.T) {
	t.Run("branch count", func(t *testing.T) {
		_, err := NormalizeAnthropicToolInputSchema(explosiveAnthropicToolSchema(t))
		if err == nil || !strings.Contains(err.Error(), "branch count") {
			t.Fatalf("expected branch-count error, got %v", err)
		}
	})

	t.Run("recursion depth", func(t *testing.T) {
		branch := `{"type":"object","properties":{}}`
		for range 32 + 1 { // one past schemas.FlattenRootComposition's depth limit
			branch = `{"anyOf":[` + branch + `]}`
		}
		var schema schemas.ToolFunctionParameters
		if err := schemas.Unmarshal([]byte(`{"type":"object","oneOf":[`+branch+`]}`), &schema); err != nil {
			t.Fatalf("unmarshal deep schema: %v", err)
		}
		_, err := NormalizeAnthropicToolInputSchema(&schema)
		if err == nil || !strings.Contains(err.Error(), "depth") {
			t.Fatalf("expected depth error, got %v", err)
		}
	})
}

func TestAnthropicSchemaComplexityErrorsAreBadRequests(t *testing.T) {
	schema := explosiveAnthropicToolSchema(t)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	chatRequest := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-fable-5",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
			Type:     schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{Name: "complex", Parameters: schema},
		}}},
	}
	_, chatErr := BuildAnthropicChatRequestBody(ctx, chatRequest, AnthropicRequestBuildConfig{Provider: schemas.Anthropic})
	assertAnthropicBadRequest(t, chatErr)

	name := "complex"
	responsesRequest := &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-fable-5",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  &name,
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: schema},
		}}},
	}
	_, responsesErr := BuildAnthropicResponsesRequestBody(ctx, responsesRequest, AnthropicRequestBuildConfig{Provider: schemas.Anthropic})
	assertAnthropicBadRequest(t, responsesErr)
}

func explosiveAnthropicToolSchema(t *testing.T) *schemas.ToolFunctionParameters {
	t.Helper()
	members := make([]string, 7) // 2^7 combinations exceed the 64-branch limit.
	for i := range members {
		members[i] = `{"anyOf":[{"type":"object","properties":{"left":{"type":"string"}}},{"type":"object","properties":{"right":{"type":"string"}}}]}`
	}
	var schema schemas.ToolFunctionParameters
	if err := schemas.Unmarshal([]byte(`{"type":"object","allOf":[`+strings.Join(members, ",")+`]}`), &schema); err != nil {
		t.Fatalf("unmarshal explosive schema: %v", err)
	}
	return &schema
}

func assertAnthropicPropertyComposition(t *testing.T, schema *schemas.ToolFunctionParameters, property, keyword string, wantMembers int) {
	t.Helper()
	value, ok := schema.Properties.Get(property)
	if !ok {
		t.Fatalf("property %q missing", property)
	}
	propertySchema := testOrderedMap(value)
	members, ok := propertySchema.Get(keyword)
	if !ok {
		t.Fatalf("property %q does not contain %s", property, keyword)
	}
	if got := len(testSchemaList(members)); got != wantMembers {
		t.Fatalf("property %q %s has %d members, want %d", property, keyword, got, wantMembers)
	}
	if _, ok := propertySchema.Get("anyOf"); keyword == "allOf" && ok {
		t.Fatalf("property %q conjunction was broadened to anyOf", property)
	}
}

// testOrderedMap reads a property schema in either decoded shape.
func testOrderedMap(value interface{}) *schemas.OrderedMap {
	switch typed := value.(type) {
	case *schemas.OrderedMap:
		return typed
	case schemas.OrderedMap:
		return &typed
	case map[string]interface{}:
		return schemas.OrderedMapFromMap(typed)
	}
	return nil
}

// testSchemaList reads a composition's members in either decoded shape.
func testSchemaList(value interface{}) []interface{} {
	switch typed := value.(type) {
	case []interface{}:
		return typed
	case []schemas.OrderedMap:
		members := make([]interface{}, len(typed))
		for i := range typed {
			members[i] = typed[i]
		}
		return members
	}
	return nil
}

func assertAnthropicBadRequest(t *testing.T, err *schemas.BifrostError) {
	t.Helper()
	if err == nil || err.StatusCode == nil || *err.StatusCode != 400 {
		t.Fatalf("expected HTTP 400 error, got %+v", err)
	}
}

// assertAnthropicRootCompositionRemoved checks the provider-facing schema.
func assertAnthropicRootCompositionRemoved(t *testing.T, schema *schemas.ToolFunctionParameters) {
	t.Helper()
	if schema == nil {
		t.Fatal("expected input schema")
	}
	if len(schema.OneOf) != 0 || len(schema.AnyOf) != 0 || len(schema.AllOf) != 0 {
		t.Fatalf("root composition survived Anthropic conversion: %+v", schema)
	}
	if schema.Properties == nil || schema.Properties.Len() != 4 {
		t.Fatalf("expected four merged properties, got %v", schema.Properties)
	}
}

// equalStringSlices reports whether two strings slices have identical order.
func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
