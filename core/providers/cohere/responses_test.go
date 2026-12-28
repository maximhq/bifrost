package cohere

import (
	"encoding/json"
	"fmt"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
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

// responsesToolChoiceTools returns n function tools named as chatToolChoiceTools names them.
func responsesToolChoiceTools(n int) []schemas.ResponsesTool {
	tools := make([]schemas.ResponsesTool, n)
	for i := range tools {
		tools[i] = schemas.ResponsesTool{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  schemas.Ptr(toolChoiceToolName(i)),
			Description:           schemas.Ptr("a tool"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		}
	}
	return tools
}

// responsesToolChoiceRequest returns a Responses request with tools and a tool choice given as raw JSON, "" for none.
func responsesToolChoiceRequest(tb testing.TB, tools []schemas.ResponsesTool, toolChoice string) *schemas.BifrostResponsesRequest {
	tb.Helper()
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Cohere,
		Model:    "command-a-03-2025",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("what is the weather in Paris?")},
		}},
		Params: &schemas.ResponsesParameters{Tools: tools},
	}
	if toolChoice != "" {
		req.Params.ToolChoice = &schemas.ResponsesToolChoice{}
		require.NoError(tb, json.Unmarshal([]byte(toolChoice), req.Params.ToolChoice))
	}
	return req
}

// TestToCohereResponsesRequestToolChoiceNarrowsTools is the Responses parallel of
// TestToCohereChatRequestToolChoiceNarrowsTools. It also pins that a choice pinning a
// server tool, which the converter does not send, forces none of the function tools.
func TestToCohereResponsesRequestToolChoiceNarrowsTools(t *testing.T) {
	required, none := ToolChoiceRequired, ToolChoiceNone
	both := []string{"get_weather", "get_time"}
	weather := []string{"get_weather"}

	tests := []struct {
		name       string
		toolChoice string
		wantTools  []string
		want       *CohereToolChoice
	}{
		{name: "unset", toolChoice: "", wantTools: both},
		{name: "auto", toolChoice: `"auto"`, wantTools: both},
		{name: "required", toolChoice: `"required"`, wantTools: both, want: &required},
		{name: "any", toolChoice: `"any"`, wantTools: both, want: &required},
		{name: "struct required", toolChoice: `{"type":"required"}`, wantTools: both, want: &required},
		{name: "mode only required", toolChoice: `{"mode":"required"}`, wantTools: both, want: &required},
		{name: "named function", toolChoice: `{"type":"function","name":"get_weather"}`, wantTools: weather, want: &required},
		{name: "named custom", toolChoice: `{"type":"custom","name":"get_weather"}`, wantTools: weather, want: &required},
		{name: "named function not declared", toolChoice: `{"type":"function","name":"missing"}`, wantTools: both, want: &none},
		{name: "allowed tools auto", toolChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}`, wantTools: weather},
		{name: "allowed tools required", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"get_weather"}]}`, wantTools: weather, want: &required},
		{name: "allowed tools none", toolChoice: `{"type":"allowed_tools","mode":"none","tools":[{"type":"function","name":"get_weather"}]}`, wantTools: both, want: &none},
		{name: "allowed tools not declared", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"missing"}]}`, wantTools: both, want: &none},
		{name: "allowed tools beside a server tool", toolChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"mcp","server_label":"docs","name":"get_time"},{"type":"function","name":"get_weather"}]}`, wantTools: weather},
		{name: "allowed tools only server tools required", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search_preview"}]}`, wantTools: both, want: &none},
		{name: "allowed tools only server tools auto", toolChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"mcp","server_label":"docs","name":"get_weather"}]}`, wantTools: both, want: &none},
		{name: "allowed tools empty list", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[]}`, wantTools: both, want: &required},
		{name: "allowed tools nameless function", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function"}]}`, wantTools: both, want: &required},
		{name: "web search pinned", toolChoice: `{"type":"web_search_preview"}`, wantTools: both},
		{name: "mcp pinned", toolChoice: `{"type":"mcp","server_label":"docs","name":"get_weather"}`, wantTools: both},
		{name: "file search pinned", toolChoice: `{"type":"file_search"}`, wantTools: both},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := responsesToolChoiceRequest(t, responsesToolChoiceTools(2), tt.toolChoice)
			out, err := ToCohereResponsesRequest(req)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, cohereToolNames(out))
			assert.Equal(t, tt.want, out.ToolChoice)
			assert.Equal(t, responsesToolChoiceTools(2), req.Params.Tools, "the caller's tools are not written")
		})
	}
}

// TestToCohereResponsesRequestToolChoiceWithoutFunctionTools pins that a forced or
// restricting choice leaves tool_choice unset when every declared tool is a server tool,
// since Cohere takes REQUIRED only beside tools and none is sent. "none" stays NONE.
func TestToCohereResponsesRequestToolChoiceWithoutFunctionTools(t *testing.T) {
	none := ToolChoiceNone
	tests := []struct {
		name       string
		toolChoice string
		want       *CohereToolChoice
	}{
		{name: "required", toolChoice: `"required"`},
		{name: "struct required", toolChoice: `{"type":"required"}`},
		{name: "none", toolChoice: `"none"`, want: &none},
		{name: "named function", toolChoice: `{"type":"function","name":"get_weather"}`},
		{name: "allowed tools function", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"get_weather"}]}`},
		{name: "allowed tools only server tools", toolChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search_preview"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools := []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearchPreview}}
			out, err := ToCohereResponsesRequest(responsesToolChoiceRequest(t, tools, tt.toolChoice))
			require.NoError(t, err)
			assert.Empty(t, out.Tools)
			assert.Equal(t, tt.want, out.ToolChoice)
		})
	}
}

// BenchmarkToCohereResponsesRequestToolChoice measures the converter per tool choice and tool count.
func BenchmarkToCohereResponsesRequestToolChoice(b *testing.B) {
	choices := []struct{ name, toolChoice string }{
		{"unset", ""},
		{"auto", `"auto"`},
		{"required", `"required"`},
		{"named", `{"type":"function","name":"get_weather"}`},
		{"allowed_tools", `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}`},
	}
	for _, choice := range choices {
		for _, n := range []int{1, 128} {
			b.Run(fmt.Sprintf("%s/tools=%d", choice.name, n), func(b *testing.B) {
				req := responsesToolChoiceRequest(b, responsesToolChoiceTools(n), choice.toolChoice)
				b.ReportAllocs()
				for b.Loop() {
					if _, err := ToCohereResponsesRequest(req); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
