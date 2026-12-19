package mcptests

import (
	"context"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/mcpattach"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// codeModeReplyCalls are the code mode calls an agent loop answers on its own, with what the
// model must get back: a fenced stub for readToolFile, compact sorted JSON for a dict result,
// and a failed run ending in the one-line server footer.
func codeModeReplyCalls(language schemas.CodeModeLanguage) []struct {
	id, name, args string
	check          func(t *testing.T, reply string)
} {
	fence := Src{Starlark: "python", JavaScript: "typescript"}.For(language)
	return []struct {
		id, name, args string
		check          func(t *testing.T, reply string)
	}{
		{"read", "readToolFile", Src{Starlark: `{"fileName":"servers/bifrostInternal.pyi"}`, JavaScript: `{"fileName":"servers/bifrostInternal.d.ts"}`}.For(language), func(t *testing.T, reply string) {
			assert.True(t, strings.HasPrefix(reply, "```"+fence+"\n") && strings.HasSuffix(reply, "\n```"), "readToolFile reply is not one %s fence:\n%s", fence, reply)
		}},
		{"dict", "executeToolCode", Src{
			Starlark:   `{"code":"result = {\"b\": [1, 2], \"a\": bifrostInternal.echo(message=\"x\")}"}`,
			JavaScript: `{"code":"return {b: [1, 2], a: bifrostInternal.echo({message: \"x\"})}"}`,
		}.For(language), func(t *testing.T, reply string) {
			// The whole line: the nested call's result under a, then b, compact and sorted.
			assert.Contains(t, reply, "Return value: {\"a\":{\"echoed\":\"x\"},\"b\":[1,2]}", "the dict result is not the compact sorted JSON of both values:\n%s", reply)
			assert.NotContains(t, reply, "Available servers:", "a successful run carries the server footer:\n%s", reply)
		}},
		{"fail", "executeToolCode", Src{Starlark: `{"code":"fail(\"stop\")"}`, JavaScript: `{"code":"throw new Error(\"stop\")"}`}.For(language), func(t *testing.T, reply string) {
			assert.NotContains(t, reply, "Environment:", "a failed run still has the Environment block:\n%s", reply)
			assert.True(t, strings.HasSuffix(reply, "\n\nAvailable servers: bifrostInternal"), "a failed run does not end with the server footer:\n%s", reply)
			assert.Equal(t, 1, strings.Count(reply, "bifrostInternal"), "the server list is repeated:\n%s", reply)
		}},
	}
}

// TestCodeModeAgent_RepliesReachTheModelFormatted pins the code mode replies the agent loop sends
// back to the model on both inference APIs, not only the /v1/mcp/tool/execute reply.
func TestCodeModeAgent_RepliesReachTheModelFormatted(t *testing.T) {
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		// Core's own client takes its configuration from the account record served for it.
		manager := setupMCPManagerIn(t, language, schemas.MCPClientConfig{
			ID:                 mcp.BifrostMCPClientKey,
			Name:               mcp.BifrostMCPClientKey,
			ConnectionType:     schemas.MCPConnectionTypeInProcess,
			IsCodeModeClient:   true,
			ToolsToExecute:     []string{"*"},
			ToolsToAutoExecute: []string{"*"},
		})
		require.NoError(t, RegisterEchoTool(manager))
		bf, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
			Account: &testAccount{},
			Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
		})
		require.NoError(t, err)
		t.Cleanup(bf.Shutdown)
		require.NoError(t, mcpattach.Attach(bf, manager))

		t.Run("chat", func(t *testing.T) {
			calls := make([]schemas.ChatAssistantMessageToolCall, 0, len(codeModeReplyCalls(language)))
			for _, c := range codeModeReplyCalls(language) {
				calls = append(calls, schemas.ChatAssistantMessageToolCall{
					ID:       schemas.Ptr(c.id),
					Type:     schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(c.name), Arguments: c.args},
				})
			}
			mocker := NewDynamicLLMMocker()
			mocker.AddStaticChatResponse(CreateChatResponseWithText("done"))
			req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ChatMessage{{
				Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("run it")},
			}}}
			_, bifrostErr := manager.CheckAndExecuteAgentForChatRequest(createTestContext(), req, CreateChatResponseWithToolCalls(calls), mocker.MakeChatRequest)
			require.Nil(t, bifrostErr)
			history := mocker.GetChatHistory()
			require.Len(t, history, 1, "the loop makes one follow-up request")
			for _, c := range codeModeReplyCalls(language) {
				reply, ok := GetToolResultFromChatHistory(history[0], c.id)
				require.True(t, ok, "no tool result for %s", c.id)
				t.Run(c.id, func(t *testing.T) { c.check(t, reply) })
			}
		})

		t.Run("responses", func(t *testing.T) {
			calls := make([]schemas.ResponsesToolMessage, 0, len(codeModeReplyCalls(language)))
			for _, c := range codeModeReplyCalls(language) {
				calls = append(calls, schemas.ResponsesToolMessage{CallID: schemas.Ptr(c.id), Name: schemas.Ptr(c.name), Arguments: schemas.Ptr(c.args)})
			}
			mocker := NewDynamicLLMMocker()
			mocker.AddStaticResponsesResponse(CreateResponsesResponseWithText("done"))
			req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ResponsesMessage{GetSampleResponsesUserMessage("run it")}}
			_, bifrostErr := manager.CheckAndExecuteAgentForResponsesRequest(createTestContext(), req, CreateResponsesResponseWithToolCalls(calls), mocker.MakeResponsesRequest)
			require.Nil(t, bifrostErr)
			history := mocker.GetResponsesHistory()
			require.Len(t, history, 1, "the loop makes one follow-up request")
			for _, c := range codeModeReplyCalls(language) {
				reply, ok := GetToolResultFromResponsesHistory(history[0], c.id)
				require.True(t, ok, "no function_call_output for %s", c.id)
				t.Run(c.id, func(t *testing.T) { c.check(t, reply) })
			}
		})
	})
}
