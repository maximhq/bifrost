package gemini

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// TestGeminiToolParametersOmitEmptyRequired checks that every Gemini tool converter leaves an
// explicit empty root required out of the tool schema it sends, keeps a non-empty one, and
// does not modify the caller's schema. Raw parameters from the Go SDK get the same treatment.
func TestGeminiToolParametersOmitEmptyRequired(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		schema       string
		raw          bool
		wantRequired []any
	}{
		{"explicit empty", `{"type":"object","properties":{},"required":[]}`, false, nil},
		{"absent", `{"type":"object","properties":{}}`, false, nil},
		{"non-empty", `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`, false, []any{"city"}},
		{"raw explicit empty", `{"type":"object","properties":{},"required":[ ]}`, true, nil},
		{"raw non-empty", `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`, true, []any{"city"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var params schemas.ToolFunctionParameters
			if tc.raw {
				rawParams, err := schemas.NewRawToolFunctionParameters([]byte(tc.schema))
				require.NoError(t, err)
				params = *rawParams
			} else {
				require.NoError(t, schemas.Unmarshal([]byte(tc.schema), &params))
			}
			before := params.Required
			beforeJSON, err := json.Marshal(&params)
			require.NoError(t, err)
			sent := map[string]any{}

			chatTools, err := convertBifrostToolsToGemini([]schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_time", Parameters: &params},
			}}, false, true)
			require.NoError(t, err)
			require.Len(t, chatTools, 1)
			require.Len(t, chatTools[0].FunctionDeclarations, 1)
			sent["chat"] = chatTools[0].FunctionDeclarations[0].ParametersJSONSchema

			responsesTools, err := convertResponsesToolsToGemini([]schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("get_time"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &params},
			}}, false, schemas.Gemini, "gemini-2.5-flash", false)
			require.NoError(t, err)
			require.Len(t, responsesTools, 1)
			require.Len(t, responsesTools[0].FunctionDeclarations, 1)
			sent["responses"] = responsesTools[0].FunctionDeclarations[0].ParametersJSONSchema

			interactionsTools, err := toGeminiInteractionsTools([]schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("get_time"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &params},
			}})
			require.NoError(t, err)
			require.Len(t, interactionsTools, 1)
			sent["interactions function"] = interactionsTools[0].Parameters

			search := toGeminiInteractionsToolSearchTool(schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeToolSearch,
				ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{
					Execution:  schemas.Ptr(schemas.ToolSearchExecutionClient),
					Parameters: &params,
				},
			})
			sent["interactions tool search"] = search.Parameters

			for route, schema := range sent {
				raw, err := json.Marshal(schema)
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
			afterJSON, err := json.Marshal(&params)
			require.NoError(t, err)
			require.Equal(t, string(beforeJSON), string(afterJSON), "the caller's schema must not be modified")
		})
	}
}
