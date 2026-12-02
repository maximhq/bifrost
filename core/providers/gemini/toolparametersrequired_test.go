package gemini

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// TestGeminiToolParametersOmitEmptyRequired checks that both Gemini tool converters leave an
// explicit empty root required out of parametersJsonSchema, keep a non-empty one, and do not
// modify the caller's schema.
func TestGeminiToolParametersOmitEmptyRequired(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		schema       string
		wantRequired []any
	}{
		{"explicit empty", `{"type":"object","properties":{},"required":[]}`, nil},
		{"absent", `{"type":"object","properties":{}}`, nil},
		{"non-empty", `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`, []any{"city"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var params schemas.ToolFunctionParameters
			require.NoError(t, schemas.Unmarshal([]byte(tc.schema), &params))
			before := params.Required

			chatTools, err := convertBifrostToolsToGemini([]schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_time", Parameters: &params},
			}}, false)
			require.NoError(t, err)

			responsesTools, err := convertResponsesToolsToGemini([]schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("get_time"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &params},
			}}, false, schemas.Gemini, "gemini-2.5-flash", false)
			require.NoError(t, err)

			for route, tools := range map[string][]Tool{"chat": chatTools, "responses": responsesTools} {
				require.Len(t, tools, 1, route)
				require.Len(t, tools[0].FunctionDeclarations, 1, route)
				raw, err := json.Marshal(tools[0].FunctionDeclarations[0].ParametersJSONSchema)
				require.NoError(t, err, route)
				var got map[string]any
				require.NoError(t, json.Unmarshal(raw, &got), route)
				required, ok := got["required"]
				if tc.wantRequired == nil {
					require.False(t, ok, "%s: required must be omitted: %s", route, raw)
					continue
				}
				require.Equal(t, tc.wantRequired, required, "%s: %s", route, raw)
			}
			require.Equal(t, before, params.Required, "the caller's schema must not be modified")
		})
	}
}
