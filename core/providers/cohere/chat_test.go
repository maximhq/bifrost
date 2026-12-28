package cohere

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Cohere tool messages take text: media a tool returned becomes a placeholder naming it.
func TestToCohereChatCompletionRequest_ToolResultNamesMedia(t *testing.T) {
	req, err := ToCohereChatCompletionRequest(&schemas.BifrostChatRequest{
		Provider: schemas.Cohere,
		Model:    "command-a-03-2025",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("plot it")}},
			{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("c1")}, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("chart below")},
				{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,iVBORw0KGgo="}},
				{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "SUQz", Format: schemas.Ptr("mp3")}},
			}}},
		},
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	wire, err := schemas.MarshalSorted(req.Messages[1])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{"chart below", "[image/png", "[audio/mp3"} {
		if !strings.Contains(string(wire), want) {
			t.Fatalf("expected %q in %s", want, wire)
		}
	}
	if strings.Contains(string(wire), "image_url") {
		t.Fatalf("no image part may reach a Cohere tool message: %s", wire)
	}
}

// TestToCohereChatRequestToolChoice pins how OpenAI tool_choice values map onto
// Cohere, which only accepts REQUIRED and NONE and lets the model decide when
// tool_choice is omitted. "auto" must therefore be omitted, not forced.
func TestToCohereChatRequestToolChoice(t *testing.T) {
	required := ToolChoiceRequired
	none := ToolChoiceNone

	tests := []struct {
		name       string
		toolChoice *schemas.ChatToolChoice
		want       *CohereToolChoice
	}{
		{
			name:       "auto string is omitted",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")},
			want:       nil,
		},
		{
			name:       "none string",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("none")},
			want:       &none,
		},
		{
			name:       "none struct maps to NONE",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{Type: schemas.ChatToolChoiceTypeNone}},
			want:       &none,
		},
		{
			name:       "required string",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("required")},
			want:       &required,
		},
		{
			name:       "any string",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("any")},
			want:       &required,
		},
		{
			name: "named function",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "get_weather"},
			}},
			want: &required,
		},
		{
			name: "allowed tools in auto mode is omitted",
			toolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:         schemas.ChatToolChoiceTypeAllowedTools,
				AllowedTools: &schemas.ChatToolChoiceAllowedTools{Mode: "auto"},
			}},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ToCohereChatCompletionRequest(&schemas.BifrostChatRequest{
				Provider: schemas.Cohere,
				Model:    "command-a-03-2025",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("what is the weather in Paris?")},
				}},
				Params: &schemas.ChatParameters{ToolChoice: tt.toolChoice},
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, out.ToolChoice)
		})
	}
}

// chatToolChoiceTools returns n function tools: get_weather, get_time, then generated names.
func chatToolChoiceTools(n int) []schemas.ChatTool {
	tools := make([]schemas.ChatTool, n)
	for i := range tools {
		tools[i] = schemas.ChatTool{
			Type:     schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{Name: toolChoiceToolName(i), Description: schemas.Ptr("a tool")},
		}
	}
	return tools
}

// toolChoiceToolName is the name of the i-th tool in the tool choice tests and benchmarks.
func toolChoiceToolName(i int) string {
	switch i {
	case 0:
		return "get_weather"
	case 1:
		return "get_time"
	default:
		return "tool_" + strconv.Itoa(i)
	}
}

// cohereToolNames returns the names of the tools a Cohere request declares, in order.
func cohereToolNames(req *CohereChatRequest) []string {
	names := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

// chatToolChoiceRequest returns a chat request with tools and a tool choice given as raw JSON, "" for none.
func chatToolChoiceRequest(tb testing.TB, tools []schemas.ChatTool, toolChoice string) *schemas.BifrostChatRequest {
	tb.Helper()
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Cohere,
		Model:    "command-a-03-2025",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("what is the weather in Paris?")},
		}},
		Params: &schemas.ChatParameters{Tools: tools},
	}
	if toolChoice != "" {
		req.Params.ToolChoice = &schemas.ChatToolChoice{}
		require.NoError(tb, json.Unmarshal([]byte(toolChoice), req.Params.ToolChoice))
	}
	return req
}

// TestToCohereChatRequestToolChoiceNarrowsTools pins that a choice naming tools sends
// only those tools, since Cohere's tool_choice cannot name one, and that every other
// choice sends all of them.
func TestToCohereChatRequestToolChoiceNarrowsTools(t *testing.T) {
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
		{name: "named function", toolChoice: `{"type":"function","function":{"name":"get_weather"}}`, wantTools: weather, want: &required},
		{name: "named custom", toolChoice: `{"type":"custom","custom":{"name":"get_weather"}}`, wantTools: weather, want: &required},
		{name: "named function not declared", toolChoice: `{"type":"function","function":{"name":"missing"}}`, wantTools: both, want: &none},
		{name: "allowed tools auto", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"get_weather"}}]}}`, wantTools: weather},
		{name: "allowed tools required", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"get_weather"}}]}}`, wantTools: weather, want: &required},
		{name: "allowed tools custom entry", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"custom","custom":{"name":"get_time"}}]}}`, wantTools: []string{"get_time"}, want: &required},
		{name: "allowed tools none", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"none","tools":[{"type":"function","function":{"name":"get_weather"}}]}}`, wantTools: both, want: &none},
		{name: "allowed tools not declared", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"missing"}}]}}`, wantTools: both, want: &none},
		{name: "allowed tools partly declared", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"missing"}},{"type":"function","function":{"name":"get_weather"}}]}}`, wantTools: weather},
		{name: "allowed tools without names", toolChoice: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[]}}`, wantTools: both, want: &required},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := chatToolChoiceRequest(t, chatToolChoiceTools(2), tt.toolChoice)
			out, err := ToCohereChatCompletionRequest(req)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTools, cohereToolNames(out))
			assert.Equal(t, tt.want, out.ToolChoice)
			assert.Equal(t, chatToolChoiceTools(2), req.Params.Tools, "the caller's tools are not written")
		})
	}
}

// BenchmarkToCohereChatCompletionRequestToolChoice measures the converter per tool choice and tool count.
func BenchmarkToCohereChatCompletionRequestToolChoice(b *testing.B) {
	choices := []struct{ name, toolChoice string }{
		{"unset", ""},
		{"auto", `"auto"`},
		{"required", `"required"`},
		{"named", `{"type":"function","function":{"name":"get_weather"}}`},
		{"allowed_tools", `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"get_weather"}}]}}`},
	}
	for _, choice := range choices {
		for _, n := range []int{1, 128} {
			b.Run(fmt.Sprintf("%s/tools=%d", choice.name, n), func(b *testing.B) {
				req := chatToolChoiceRequest(b, chatToolChoiceTools(n), choice.toolChoice)
				b.ReportAllocs()
				for b.Loop() {
					if _, err := ToCohereChatCompletionRequest(req); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
