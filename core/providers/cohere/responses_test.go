package cohere

import (
	"encoding/json"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// TestToCohereResponsesRequestToolChoice pins the Responses-side tool_choice
// mapping. Cohere only accepts REQUIRED and NONE, so "auto" must be omitted
// rather than sent as an unsupported "AUTO" value, and a struct choice that
// names a tool must force a call like the string "required" does.
func TestToCohereResponsesRequestToolChoice(t *testing.T) {
	required := ToolChoiceRequired
	none := ToolChoiceNone

	tests := []struct {
		name       string
		toolChoice string // raw JSON, decoded through ResponsesToolChoice.UnmarshalJSON
		want       *CohereToolChoice
	}{
		{name: "auto is omitted", toolChoice: `"auto"`, want: nil},
		{name: "none", toolChoice: `"none"`, want: &none},
		{name: "required", toolChoice: `"required"`, want: &required},
		{name: "named function", toolChoice: `{"type":"function","name":"get_weather"}`, want: &required},
		{name: "struct none", toolChoice: `{"type":"none"}`, want: &none},
		{name: "struct auto is omitted", toolChoice: `{"type":"auto"}`, want: nil},
		{name: "allowed tools auto is omitted", toolChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}`, want: nil},
		{name: "allowed tools none", toolChoice: `{"type":"allowed_tools","mode":"none","tools":[{"type":"function","name":"get_weather"}]}`, want: &none},
		{name: "allowed tools required", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"get_weather"}]}`, want: &required},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var toolChoice schemas.ResponsesToolChoice
			require.NoError(t, json.Unmarshal([]byte(tt.toolChoice), &toolChoice))

			out, err := ToCohereResponsesRequest(&schemas.BifrostResponsesRequest{
				Provider: schemas.Cohere,
				Model:    "command-a-03-2025",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("what is the weather in Paris?")},
				}},
				Params: &schemas.ResponsesParameters{
					ToolChoice: &toolChoice,
				},
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, out.ToolChoice)
		})
	}
}
