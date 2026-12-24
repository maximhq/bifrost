package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/maximhq/bifrost/core/schemas"
)

// MockLLMCaller implements schemas.BifrostLLMCaller for testing
type MockLLMCaller struct {
	chatResponses      []*schemas.BifrostChatResponse
	responsesResponses []*schemas.BifrostResponsesResponse
	chatCallCount      int
	responsesCallCount int
}

func (m *MockLLMCaller) ChatCompletionRequest(ctx context.Context, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if m.chatCallCount >= len(m.chatResponses) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "no more mock chat responses available",
			},
		}
	}

	response := m.chatResponses[m.chatCallCount]
	m.chatCallCount++
	return response, nil
}

func (m *MockLLMCaller) ResponsesRequest(ctx context.Context, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if m.responsesCallCount >= len(m.responsesResponses) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "no more mock responses api responses available",
			},
		}
	}

	response := m.responsesResponses[m.responsesCallCount]
	m.responsesCallCount++
	return response, nil
}

// MockLogger implements schemas.Logger for testing
type MockLogger struct{}

func (m *MockLogger) Debug(msg string, args ...any)                     {}
func (m *MockLogger) Info(msg string, args ...any)                      {}
func (m *MockLogger) Warn(msg string, args ...any)                      {}
func (m *MockLogger) Error(msg string, args ...any)                     {}
func (m *MockLogger) Fatal(msg string, args ...any)                     {}
func (m *MockLogger) SetLevel(level schemas.LogLevel)                   {}
func (m *MockLogger) SetOutputType(outputType schemas.LoggerOutputType) {}
func (m *MockLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// MockClientManager implements ClientManager for testing
type MockClientManager struct{}

func (m *MockClientManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	return nil, nil // Return nil to simulate no client found
}

func (m *MockClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	return nil
}

func (m *MockClientManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	return nil
}

func (m *MockClientManager) GetInstructionsForClient(_ context.Context, clientID string) string {
	return ""
}

func (m *MockClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return make(map[string][]schemas.ChatTool)
}

// GetCallerDiscovery serves the fake's tools, with no connect tools or instructions.
func (m *MockClientManager) GetCallerDiscovery(ctx context.Context, _ bool) CallerDiscovery {
	return CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
}

func (m *MockClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

func (m *MockClientManager) InstructionCaps() InstructionCaps { return InstructionCaps{} }

func (m *MockClientManager) GetPluginPipeline() PluginPipeline             { return nil }
func (m *MockClientManager) ReleasePluginPipeline(pipeline PluginPipeline) {}
func (m *MockClientManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	return nil, func() {}, nil
}
func (m *MockClientManager) ReconnectClient(id string) error { return nil }

func (m *MockClientManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	return false, nil
}
func (m *MockClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error()}}
	}
	return resp, nil
}

func TestHasToolCallsForChatResponse(t *testing.T) {
	// Test nil response
	if hasToolCallsForChatResponse(nil) {
		t.Error("Should return false for nil response")
	}

	// Test empty choices
	emptyResponse := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{},
	}
	if hasToolCallsForChatResponse(emptyResponse) {
		t.Error("Should return false for response with empty choices")
	}

	// Test response with tool_calls finish reason
	toolCallsResponse := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("tool_calls"),
			},
		},
	}
	if !hasToolCallsForChatResponse(toolCallsResponse) {
		t.Error("Should return true for response with tool_calls finish reason")
	}

	// Test response with actual tool calls
	responseWithToolCalls := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name: schemas.Ptr("test_tool"),
									},
								},
							},
						},
					},
				},
			},
		},
	}
	if !hasToolCallsForChatResponse(responseWithToolCalls) {
		t.Error("Should return true for response with tool calls in message")
	}

	// Test response with stop finish reason AND tool calls — should return true.
	// Some providers (e.g. Gemini) use "stop" even when returning tool calls, so
	// finish_reason alone is not sufficient to determine whether tool calls are present.
	responseWithStopReason := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("stop"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name: schemas.Ptr("test_tool"),
									},
								},
							},
						},
					},
				},
			},
		},
	}
	if !hasToolCallsForChatResponse(responseWithStopReason) {
		t.Error("Should return true for response with tool calls even when finish_reason is stop")
	}

	// Test response with stop finish reason and NO tool calls — should return false.
	responseWithStopNoTools := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("stop"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{},
				},
			},
		},
	}
	if hasToolCallsForChatResponse(responseWithStopNoTools) {
		t.Error("Should return false for response with stop finish reason and no tool calls")
	}

	// Test response where tool calls are in a non-first choice (Responses API conversion scenario).
	// ToBifrostChatResponse() splits text and tool calls across separate choices when a model
	// returns both text content and tool calls (e.g. Claude via the /v1/responses endpoint).
	responseWithToolCallsInSecondChoice := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				// First choice: text message only
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{},
				},
			},
			{
				// Second choice: tool calls
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name: schemas.Ptr("youtube_search"),
									},
								},
							},
						},
					},
				},
			},
		},
	}
	if !hasToolCallsForChatResponse(responseWithToolCallsInSecondChoice) {
		t.Error("Should return true when tool calls appear in a non-first choice (Responses API conversion)")
	}
}

func TestExtractToolCalls(t *testing.T) {
	// Test response without tool calls
	responseNoTools := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("stop"),
			},
		},
	}

	toolCalls := extractToolCalls(responseNoTools)
	if len(toolCalls) != 0 {
		t.Error("Should return empty slice for response without tool calls")
	}

	// Test response with tool calls
	expectedToolCalls := []schemas.ChatAssistantMessageToolCall{
		{
			ID: schemas.Ptr("call_123"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("test_tool"),
				Arguments: `{"param": "value"}`,
			},
		},
	}

	responseWithTools := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: expectedToolCalls,
						},
					},
				},
			},
		},
	}

	actualToolCalls := extractToolCalls(responseWithTools)
	if len(actualToolCalls) != 1 {
		t.Errorf("Expected 1 tool call, got %d", len(actualToolCalls))
	}

	if actualToolCalls[0].Function.Name == nil || *actualToolCalls[0].Function.Name != "test_tool" {
		t.Error("Tool call name mismatch")
	}
}

func TestExecuteAgentForChatRequest(t *testing.T) {
	// Test with response that has no tool calls - should return immediately
	responseNoTools := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("stop"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						Role: schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello, how can I help you?"),
						},
					},
				},
			},
		},
	}

	llmCaller := &MockLLMCaller{}
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		return llmCaller.ChatCompletionRequest(ctx, req)
	}
	originalReq := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Hello"),
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	agentModeExecutor := &AgentModeExecutor{
		logger: &MockLogger{},
	}
	result, err := agentModeExecutor.ExecuteAgentForChatRequest(ctx, 10, originalReq, responseNoTools, makeReq, nil, nil, &MockClientManager{})
	if err != nil {
		t.Errorf("Expected no error for response without tool calls, got: %v", err)
	}
	if result != responseNoTools {
		t.Error("Expected same response to be returned for response without tool calls")
	}
}

func TestExecuteAgentForChatRequest_WithNonAutoExecutableTools(t *testing.T) {

	// Create a response with tool calls that will NOT be auto-executed
	responseWithNonAutoTools := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("tool_calls"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						Role: schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("I need to call a tool"),
						},
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									ID: schemas.Ptr("call_123"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("non_auto_executable_tool"),
										Arguments: `{"param": "value"}`,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	llmCaller := &MockLLMCaller{}
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		return llmCaller.ChatCompletionRequest(ctx, req)
	}
	originalReq := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Test message"),
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	agentModeExecutor := &AgentModeExecutor{
		logger: &MockLogger{},
	}
	// Execute agent mode - should return immediately with non-auto-executable tools
	result, err := agentModeExecutor.ExecuteAgentForChatRequest(ctx, 10, originalReq, responseWithNonAutoTools, makeReq, nil, nil, &MockClientManager{})

	// Should not return error for non-auto-executable tools
	if err != nil {
		t.Errorf("Expected no error for non-auto-executable tools, got: %v", err)
	}

	// Should return a response with the non-auto-executable tool calls
	if result == nil {
		t.Error("Expected result to be returned for non-auto-executable tools")
	}

	// Verify that no LLM calls were made (since tools are non-auto-executable)
	if llmCaller.chatCallCount != 0 {
		t.Errorf("Expected 0 LLM calls for non-auto-executable tools, got %d", llmCaller.chatCallCount)
	}
}

// codeModeAgentClients serves one code mode client, tavily, with one tool, and counts the reads of
// which servers the caller reaches.
type codeModeAgentClients struct {
	MockClientManager
	toolReads int
}

func (m *codeModeAgentClients) GetToolPerClient(context.Context) map[string][]schemas.ChatTool {
	m.toolReads++
	return map[string][]schemas.ChatTool{"tavily": {{Type: "function", Function: &schemas.ChatToolFunction{Name: "tavily-tavily_search"}}}}
}

func (m *codeModeAgentClients) GetClientByName(name string) *schemas.MCPClientState {
	if name != "tavily" {
		return nil
	}
	return &schemas.MCPClientState{ExecutionConfig: &schemas.MCPClientConfig{Name: "tavily", IsCodeModeClient: true}}
}

func chatToolCallResponse(name string) *schemas.BifrostChatResponse {
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		FinishReason: schemas.Ptr("tool_calls"),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
				ID: schemas.Ptr("call_1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: `{}`},
			}}},
		}},
	}}}
}

// A model that calls a code mode server, or a code mode tool in the wrong case, under a name the
// request never offered used to end the loop with the call unexecuted and no answer for the user.
// It now gets a tool result saying how to reach what it meant, and the loop goes on. A tool the
// caller offered under that name is still the caller's to run.
func TestExecuteAgentForChatRequest_AnswersCallsThatPointAtCodeMode(t *testing.T) {
	answer := &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		FinishReason: schemas.Ptr("stop"),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("done")},
		}},
	}}}
	for _, tc := range []struct {
		name, call   string
		offered      []string
		wantContinue bool
		wantHint     string
	}{
		{name: "server called as a tool", call: "tavily", wantContinue: true, wantHint: "tavily is an MCP server available through code mode"},
		{name: "server and tool joined", call: "tavily.search", wantContinue: true, wantHint: "result = tavily.tavily_search(...)"},
		{name: "server tool called directly", call: "tavily_search", wantContinue: true, wantHint: "result = tavily.tavily_search(...)"},
		{name: "code mode tool in the wrong case", call: "ListToolFiles", wantContinue: true, wantHint: "call listToolFiles instead"},
		{name: "the caller offered that name", call: "tavily", offered: []string{"tavily"}},
		{name: "a name that points at nothing", call: "send_email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []*schemas.BifrostChatRequest
			llm := &MockLLMCaller{chatResponses: []*schemas.BifrostChatResponse{answer}}
			makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
				sent = append(sent, req)
				return llm.ChatCompletionRequest(ctx, req)
			}
			req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Params: &schemas.ChatParameters{},
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("search the web")}}}}
			for _, name := range tc.offered {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{Type: "function", Function: &schemas.ChatToolFunction{Name: name}})
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			executor := &AgentModeExecutor{logger: &MockLogger{}}
			clients := &codeModeAgentClients{}
			result, err := executor.ExecuteAgentForChatRequest(ctx, 10, req, chatToolCallResponse(tc.call), makeReq, nil, nil, clients)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantContinue {
				if len(sent) != 0 {
					t.Fatalf("expected the call handed back without another model call, got %d calls", len(sent))
				}
				if len(tc.offered) > 0 && clients.toolReads != 0 {
					t.Errorf("a call to the caller's own tool read the code mode servers %d time(s)", clients.toolReads)
				}
				return
			}
			if len(sent) != 1 || result != answer {
				t.Fatalf("expected the loop to continue to the model's answer, got %d calls", len(sent))
			}
			var toolResult *schemas.ChatMessage
			for i := range sent[0].Input {
				if sent[0].Input[i].Role == schemas.ChatMessageRoleTool {
					toolResult = &sent[0].Input[i]
				}
			}
			if toolResult == nil || toolResult.ChatToolMessage == nil || toolResult.ChatToolMessage.ToolCallID == nil || *toolResult.ChatToolMessage.ToolCallID != "call_1" {
				t.Fatalf("expected a tool result for call_1, got %+v", sent[0].Input)
			}
			if toolResult.ChatToolMessage.IsError == nil || !*toolResult.ChatToolMessage.IsError {
				t.Error("expected the tool result to be marked as an error")
			}
			if content := *toolResult.Content.ContentStr; !strings.Contains(content, tc.wantHint) {
				t.Errorf("tool result %q does not contain %q", content, tc.wantHint)
			}
		})
	}
}

// BenchmarkExecuteAgentForChatRequest_CallersOwnTool measures a turn whose call names a tool the
// caller offered, which is handed back unexecuted: the path every manual tool takes.
func BenchmarkExecuteAgentForChatRequest_CallersOwnTool(b *testing.B) {
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Params: &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{Type: "function", Function: &schemas.ChatToolFunction{Name: "send_email"}}},
	}}
	response := chatToolCallResponse("send_email")
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	clients := &codeModeAgentClients{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := executor.ExecuteAgentForChatRequest(ctx, 10, req, response, nil, nil, nil, clients); err != nil {
			b.Fatal(err)
		}
	}
}

// The Responses API runs the same loop: the hint goes back as the call's output.
func TestExecuteAgentForResponsesRequest_AnswersCallsThatPointAtCodeMode(t *testing.T) {
	call := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		Role:                 schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("tavily"), Arguments: schemas.Ptr(`{}`)},
	}}}
	answer := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("done")},
	}}}
	var sent []*schemas.BifrostResponsesRequest
	llm := &MockLLMCaller{responsesResponses: []*schemas.BifrostResponsesResponse{answer}}
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		sent = append(sent, req)
		return llm.ResponsesRequest(ctx, req)
	}
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ResponsesMessage{{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("search the web")},
	}}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	if _, err := executor.ExecuteAgentForResponsesRequest(ctx, 10, req, call, makeReq, nil, nil, &codeModeAgentClients{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("expected the loop to continue to the model's answer, got %d calls", len(sent))
	}
	body, _ := json.Marshal(sent[0].Input)
	if !strings.Contains(string(body), "tavily is an MCP server available through code mode") {
		t.Errorf("the next turn does not carry the hint: %s", body)
	}

	// A function the caller declared inside a namespace tool is the caller's, even when its name
	// matches a code mode server's tool: it is handed back, not answered with a hint.
	sent = nil
	callMember := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		Role:                 schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_2"), Name: schemas.Ptr("tavily_search"), Arguments: schemas.Ptr(`{}`)},
	}}}
	req.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
		Type: schemas.ResponsesToolTypeNamespace, Name: schemas.Ptr("search"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("tavily_search")}}},
	}}}
	if _, err := executor.ExecuteAgentForResponsesRequest(ctx, 10, req, callMember, makeReq, nil, nil, &codeModeAgentClients{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(sent) != 0 {
		t.Errorf("a namespace member the caller declared was answered with a hint instead of handed back (%d model calls)", len(sent))
	}
}

// A turn that mixes a guided call with a call to the caller's own namespaced function is handed
// back with the caller's call as the model made it: its namespace survives the synthesized output.
func TestExecuteAgentForResponsesRequest_GuidedCallKeepsTheCallersNamespace(t *testing.T) {
	functionCall := func(id, name string, namespace *string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr(id), Name: schemas.Ptr(name), Namespace: namespace, Arguments: schemas.Ptr(`{}`),
			},
		}
	}
	turn := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{
		functionCall("call_email", "send_email", schemas.Ptr("search")),
		functionCall("call_tavily", "tavily", nil),
	}}
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4", Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
		Type: schemas.ResponsesToolTypeNamespace, Name: schemas.Ptr("search"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("send_email")}}},
	}}}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	result, err := executor.ExecuteAgentForResponsesRequest(ctx, 10, req, turn, nil, nil, nil, &codeModeAgentClients{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var handedBack *schemas.ResponsesToolMessage
	for _, item := range result.Output {
		if item.ResponsesToolMessage != nil && item.ResponsesToolMessage.CallID != nil && *item.ResponsesToolMessage.CallID == "call_email" {
			handedBack = item.ResponsesToolMessage
		}
	}
	if handedBack == nil {
		t.Fatalf("the caller's send_email call is not handed back: %+v", result.Output)
	}
	if handedBack.Namespace == nil || *handedBack.Namespace != "search" {
		t.Errorf("send_email lost its namespace: %v", handedBack.Namespace)
	}
}

func TestHasToolCallsForResponsesResponse(t *testing.T) {
	// Test nil response
	if hasToolCallsForResponsesResponse(nil) {
		t.Error("Should return false for nil response")
	}

	// Test empty output
	emptyResponse := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{},
	}
	if hasToolCallsForResponsesResponse(emptyResponse) {
		t.Error("Should return false for response with empty output")
	}

	// Test response with function call
	responseWithFunctionCall := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_123"),
					Name:   schemas.Ptr("test_tool"),
				},
			},
		},
	}
	if !hasToolCallsForResponsesResponse(responseWithFunctionCall) {
		t.Error("Should return true for response with function call")
	}

	// Test response with function call but no ResponsesToolMessage
	responseWithoutToolMessage := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				// No ResponsesToolMessage
			},
		},
	}
	if hasToolCallsForResponsesResponse(responseWithoutToolMessage) {
		t.Error("Should return false for response with function call type but no ResponsesToolMessage")
	}

	// Test response with regular message
	responseWithRegularMessage := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Hello"),
				},
			},
		},
	}
	if hasToolCallsForResponsesResponse(responseWithRegularMessage) {
		t.Error("Should return false for response with regular message")
	}
}

func TestExecuteAgentForResponsesRequest(t *testing.T) {

	// Test with response that has no tool calls - should return immediately
	responseNoTools := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Hello, how can I help you?"),
				},
			},
		},
	}

	llmCaller := &MockLLMCaller{}
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		return llmCaller.ResponsesRequest(ctx, req)
	}
	originalReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Hello"),
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	agentModeExecutor := &AgentModeExecutor{
		logger: &MockLogger{},
	}
	result, err := agentModeExecutor.ExecuteAgentForResponsesRequest(ctx, 10, originalReq, responseNoTools, makeReq, nil, nil, &MockClientManager{})
	if err != nil {
		t.Errorf("Expected no error for response without tool calls, got: %v", err)
	}
	if result != responseNoTools {
		t.Error("Expected same response to be returned for response without tool calls")
	}
}

func TestExecuteAgentForResponsesRequest_WithNonAutoExecutableTools(t *testing.T) {

	// Create a response with tool calls that will NOT be auto-executed
	responseWithNonAutoTools := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("call_123"),
					Name:      schemas.Ptr("non_auto_executable_tool"),
					Arguments: schemas.Ptr(`{"param": "value"}`),
				},
			},
		},
	}

	llmCaller := &MockLLMCaller{}
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		return llmCaller.ResponsesRequest(ctx, req)
	}
	originalReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Test message"),
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	agentModeExecutor := &AgentModeExecutor{
		logger: &MockLogger{},
	}
	// Execute agent mode - should return immediately with non-auto-executable tools
	result, err := agentModeExecutor.ExecuteAgentForResponsesRequest(ctx, 10, originalReq, responseWithNonAutoTools, makeReq, nil, nil, &MockClientManager{})

	// Should not return error for non-auto-executable tools
	if err != nil {
		t.Errorf("Expected no error for non-auto-executable tools, got: %v", err)
	}

	// Should return a response with the non-auto-executable tool calls
	if result == nil {
		t.Error("Expected result to be returned for non-auto-executable tools")
	}

	// Verify that no LLM calls were made (since tools are non-auto-executable)
	if llmCaller.responsesCallCount != 0 {
		t.Errorf("Expected 0 LLM calls for non-auto-executable tools, got %d", llmCaller.responsesCallCount)
	}
}

// collidingCodeModeClientManager serves one code mode client, crm, whose raw
// tool names get-user and get_user normalize to one identifier.
type collidingCodeModeClientManager struct {
	MockClientManager
	autoExecute schemas.WhiteList
}

func (m *collidingCodeModeClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	if clientName != "crm" {
		return nil
	}
	return &schemas.MCPClientState{Name: "crm", ExecutionConfig: &schemas.MCPClientConfig{
		Name:               "crm",
		IsCodeModeClient:   true,
		ToolsToExecute:     []string{"*"},
		ToolsToAutoExecute: m.autoExecute,
	}}
}

func (m *collidingCodeModeClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return map[string][]schemas.ChatTool{"crm": {
		{Function: &schemas.ChatToolFunction{Name: "crm-get_user"}},
		{Function: &schemas.ChatToolFunction{Name: "crm-get-user"}},
	}}
}

// The auto-execute check accepts exactly the identifiers executeToolCode binds
// to an allowed tool. get-user and get_user share the identifier get_user:
// get_user keeps it and get-user is bound as get_user_2, so allowing get-user
// must allow get_user_2 and not get_user.
func TestAutoExecuteAllowListResolvesCollidingCallableNames(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, tc := range []struct {
		allowed      schemas.WhiteList
		allow, block []string
	}{
		{allowed: []string{"get-user"}, allow: []string{"get_user_2"}, block: []string{"get_user"}},
		{allowed: []string{"get_user"}, allow: []string{"get_user"}, block: []string{"get_user_2"}},
		{allowed: []string{"get-user", "get_user"}, allow: []string{"get_user", "get_user_2"}},
	} {
		clientNames, allowed := buildAllowedAutoExecutionTools(ctx, &collidingCodeModeClientManager{autoExecute: tc.allowed}, map[string]bool{"crm": true})
		for _, name := range tc.allow {
			if !isToolCallAllowedForCodeMode("crm", name, clientNames, allowed) {
				t.Errorf("tools_to_auto_execute %v: crm.%s was not auto-executable (allowed: %v)", tc.allowed, name, allowed)
			}
		}
		for _, name := range tc.block {
			if isToolCallAllowedForCodeMode("crm", name, clientNames, allowed) {
				t.Errorf("tools_to_auto_execute %v: crm.%s was auto-executable (allowed: %v)", tc.allowed, name, allowed)
			}
		}
	}

	// Through the agent loop: an executeToolCode call to the allowed tool runs
	// without approval, and one to the other tool is returned for approval. A
	// script whose only dotted calls are on built-ins (x.append) runs without
	// approval.
	for _, tc := range []struct {
		code string
		runs bool
	}{
		{code: "result = crm.get_user_2()", runs: true},
		{code: "result = crm.get_user()", runs: false},
		{code: "x = []\nx.append(1)\nresult = x", runs: true},
	} {
		executed := false
		executeTool := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
			executed = true
			return &schemas.BifrostMCPResponse{ChatMessage: &schemas.ChatMessage{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: req.ChatAssistantMessageToolCall.ID},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ok")},
			}}, nil
		}
		finish := func(*schemas.BifrostContext, *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
			return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
				FinishReason:                schemas.Ptr("stop"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("done")}}},
			}}}, nil
		}
		arguments, _ := json.Marshal(map[string]string{"code": tc.code})
		response := &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
			FinishReason: schemas.Ptr("tool_calls"),
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID:       schemas.Ptr("call_code"),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(ToolTypeExecuteToolCode), Arguments: string(arguments)},
				}}},
			}},
		}}}
		request := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("look up a user")}}}}
		executor := &AgentModeExecutor{logger: &MockLogger{}}
		if _, err := executor.ExecuteAgentForChatRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), 10, request, response, finish, nil, executeTool,
			&collidingCodeModeClientManager{autoExecute: []string{"get-user"}}); err != nil {
			t.Fatalf("%s: agent loop failed: %v", tc.code, err)
		}
		if executed != tc.runs {
			t.Errorf("%s with tools_to_auto_execute [get-user]: executed = %v, want %v", tc.code, executed, tc.runs)
		}
	}
}

// manyCodeModeClients serves 8 code mode servers of 100 tools each, every one with a
// restricted tools_to_auto_execute list.
type manyCodeModeClients struct {
	MockClientManager
	tools map[string][]schemas.ChatTool
}

func newManyCodeModeClients() *manyCodeModeClients {
	m := &manyCodeModeClients{tools: map[string][]schemas.ChatTool{}}
	for s := range 8 {
		server := fmt.Sprintf("server%d", s)
		for i := range 100 {
			m.tools[server] = append(m.tools[server], schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: fmt.Sprintf("%s-tool-%d", server, i)}})
		}
	}
	return m
}

func (m *manyCodeModeClients) GetToolPerClient(context.Context) map[string][]schemas.ChatTool {
	return m.tools
}

func (m *manyCodeModeClients) GetClientByName(name string) *schemas.MCPClientState {
	if _, ok := m.tools[name]; !ok {
		return nil
	}
	return &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{
		Name: name, IsCodeModeClient: true, ToolsToExecute: []string{"*"}, ToolsToAutoExecute: []string{"tool-0"},
	}}
}

// BenchmarkExecuteAgentForChatRequest_ExecuteToolCodeCheck measures the auto-execute check of an
// executeToolCode call that touches one of 8 servers with 800 tools between them. The call is not
// auto-executable, so the turn is handed back for approval and nothing runs.
func BenchmarkExecuteAgentForChatRequest_ExecuteToolCodeCheck(b *testing.B) {
	arguments, _ := json.Marshal(map[string]string{"code": "result = server3.tool_1()"})
	response := &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		FinishReason: schemas.Ptr("tool_calls"),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
				ID:       schemas.Ptr("call_code"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(ToolTypeExecuteToolCode), Arguments: string(arguments)},
			}}},
		}},
	}}}
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4"}
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	clients := newManyCodeModeClients()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := executor.ExecuteAgentForChatRequest(ctx, 10, req, response, nil, nil, nil, clients); err != nil {
			b.Fatal(err)
		}
	}
}

// MockAutoClientManager returns a client state that marks all tools as auto-executable.
type MockAutoClientManager struct{}

func (m *MockAutoClientManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	return &schemas.MCPClientState{
		Name: "test-client",
		ExecutionConfig: &schemas.MCPClientConfig{
			Name:               "test-client",
			ToolsToExecute:     []string{"*"},
			ToolsToAutoExecute: []string{"*"},
		},
	}, &schemas.MCPDiscovery{}
}

func (m *MockAutoClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	return nil
}

func (m *MockAutoClientManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	return nil
}

func (m *MockAutoClientManager) GetInstructionsForClient(_ context.Context, clientID string) string {
	return ""
}

func (m *MockAutoClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return make(map[string][]schemas.ChatTool)
}

// GetCallerDiscovery serves the fake's tools, with no connect tools or instructions.
func (m *MockAutoClientManager) GetCallerDiscovery(ctx context.Context, _ bool) CallerDiscovery {
	return CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
}

func (m *MockAutoClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

func (m *MockAutoClientManager) InstructionCaps() InstructionCaps { return InstructionCaps{} }

func (m *MockAutoClientManager) GetPluginPipeline() PluginPipeline             { return nil }
func (m *MockAutoClientManager) ReleasePluginPipeline(pipeline PluginPipeline) {}
func (m *MockAutoClientManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	return nil, func() {}, nil
}
func (m *MockAutoClientManager) ReconnectClient(id string) error { return nil }

func (m *MockAutoClientManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	return false, nil
}
func (m *MockAutoClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error()}}
	}
	return resp, nil
}

// TestParallelToolCallsHaveUniqueMCPLogIDs verifies that parallel tool calls within a
// single LLM response each receive a unique BifrostContextKeyMCPLogID in their context.
//
// The logging plugin uses this ID as the primary key for MCPToolLog entries, so each
// parallel tool call must have a distinct value to avoid PK conflicts and input/output
// mismatches caused by multiple goroutines racing to update the same row.
func TestParallelToolCallsHaveUniqueMCPLogIDs(t *testing.T) {
	const requestID = "test-request-id-123"
	const numTools = 4

	// Collect the MCP log IDs seen by executeToolFunc across all parallel calls.
	var mu sync.Mutex
	seenMCPLogIDs := make([]string, 0, numTools)

	// Build a response with 4 parallel is_prime tool calls.
	toolCalls := make([]schemas.ChatAssistantMessageToolCall, numTools)
	for i := range toolCalls {
		id := fmt.Sprintf("call_%d", i)
		name := "is_prime"
		toolCalls[i] = schemas.ChatAssistantMessageToolCall{
			ID: &id,
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      &name,
				Arguments: fmt.Sprintf(`{"n": %d}`, i+2),
			},
		}
	}

	initialResponse := &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: schemas.Ptr("tool_calls"),
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: toolCalls,
						},
					},
				},
			},
		},
	}

	// makeReq returns a final non-tool response to terminate the agent loop.
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		return &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					FinishReason: schemas.Ptr("stop"),
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role:    schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("2, 3, and 5 are prime; 4 is not.")},
						},
					},
				},
			},
		}, nil
	}

	executeToolFunc := func(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		mcpLogID, ok := ctx.Value(schemas.BifrostContextKeyMCPLogID).(string)
		if !ok || mcpLogID == "" {
			return nil, fmt.Errorf("missing mcp log id in tool context")
		}
		mu.Lock()
		seenMCPLogIDs = append(seenMCPLogIDs, mcpLogID)
		mu.Unlock()

		toolCallID := ""
		if req.ChatAssistantMessageToolCall != nil && req.ChatAssistantMessageToolCall.ID != nil {
			toolCallID = *req.ChatAssistantMessageToolCall.ID
		}
		return &schemas.BifrostMCPResponse{
			ChatMessage: &schemas.ChatMessage{
				Role: schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{
					ToolCallID: &toolCallID,
				},
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("true"),
				},
			},
		}, nil
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)

	originalReq := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("check if 2,3,4,5 are prime")},
			},
		},
	}

	agentModeExecutor := &AgentModeExecutor{logger: &MockLogger{}}
	_, err := agentModeExecutor.ExecuteAgentForChatRequest(
		ctx, 10, originalReq, initialResponse, makeReq, nil, executeToolFunc, &MockAutoClientManager{},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(seenMCPLogIDs) != numTools {
		t.Fatalf("expected executeToolFunc to be called %d times, got %d", numTools, len(seenMCPLogIDs))
	}

	// Each parallel tool call must have a unique MCP log ID so the logging plugin
	// can create separate MCPToolLog entries without primary key conflicts.
	uniqueIDs := make(map[string]struct{})
	for _, id := range seenMCPLogIDs {
		uniqueIDs[id] = struct{}{}
	}
	if len(uniqueIDs) != numTools {
		t.Errorf(
			"expected %d unique MCP log IDs (one per parallel tool call), got %d",
			numTools, len(uniqueIDs),
		)
	}
}

// ============================================================================
// CONVERTER TESTS (Phase 2)
// ============================================================================

// TestResponsesToolMessageToChatAssistantMessageToolCall tests conversion of Responses tool message to Chat tool call
func TestResponsesToolMessageToChatAssistantMessageToolCall(t *testing.T) {
	// Test with valid tool message
	responsesToolMsg := &schemas.ResponsesToolMessage{
		CallID:    schemas.Ptr("call-123"),
		Name:      schemas.Ptr("calculate"),
		Arguments: schemas.Ptr("{\"x\": 10, \"y\": 20}"),
	}

	chatToolCall := responsesToolMsg.ToChatAssistantMessageToolCall()

	if chatToolCall == nil {
		t.Fatal("Expected non-nil ChatAssistantMessageToolCall")
	}

	if chatToolCall.Type == nil || *chatToolCall.Type != "function" {
		t.Errorf("Expected Type 'function', got %v", chatToolCall.Type)
	}

	if chatToolCall.Function.Name == nil || *chatToolCall.Function.Name != "calculate" {
		t.Errorf("Expected Name 'calculate', got %v", chatToolCall.Function.Name)
	}

	if chatToolCall.Function.Arguments != `{"x": 10, "y": 20}` {
		t.Errorf("Expected Arguments '{\"x\": 10, \"y\": 20}', got %s", chatToolCall.Function.Arguments)
	}
}

// TestResponsesToolMessageToChatAssistantMessageToolCall_Nil tests nil handling
func TestResponsesToolMessageToChatAssistantMessageToolCall_Nil(t *testing.T) {
	responsesToolMsg := &schemas.ResponsesToolMessage{
		CallID:    schemas.Ptr("call-123"),
		Name:      schemas.Ptr("calculate"),
		Arguments: nil, // Test nil Arguments case
	}

	chatToolCall := responsesToolMsg.ToChatAssistantMessageToolCall()
	if chatToolCall == nil {
		t.Fatal("Expected non-nil ChatAssistantMessageToolCall")
	}

	// Assert that nil Arguments produces a valid empty JSON object
	if chatToolCall.Function.Arguments != "{}" {
		t.Errorf("Expected Arguments '{}' for nil input, got %q", chatToolCall.Function.Arguments)
	}

	// Verify it's valid JSON by attempting to unmarshal
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(chatToolCall.Function.Arguments), &args); err != nil {
		t.Errorf("Expected valid JSON, but unmarshaling failed: %v", err)
	}
}

// TestChatMessageToResponsesToolMessage tests conversion of Chat tool result to Responses tool message
func TestChatMessageToResponsesToolMessage(t *testing.T) {
	// Test with valid chat tool message
	chatMsg := &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleTool,
		ChatToolMessage: &schemas.ChatToolMessage{
			ToolCallID: schemas.Ptr("call-123"),
		},
		Content: &schemas.ChatMessageContent{
			ContentStr: schemas.Ptr("Result: 30"),
		},
	}

	responsesMsg := chatMsg.ToResponsesToolMessage()

	if responsesMsg == nil {
		t.Fatal("Expected non-nil ResponsesMessage")
	}

	if responsesMsg.Type == nil || *responsesMsg.Type != schemas.ResponsesMessageTypeFunctionCallOutput {
		t.Errorf("Expected Type 'function_call_output', got %v", responsesMsg.Type)
	}

	if responsesMsg.ResponsesToolMessage == nil {
		t.Fatal("Expected non-nil ResponsesToolMessage")
	}

	if responsesMsg.ResponsesToolMessage.CallID == nil || *responsesMsg.ResponsesToolMessage.CallID != "call-123" {
		t.Errorf("Expected CallID 'call-123', got %v", responsesMsg.ResponsesToolMessage.CallID)
	}

	if responsesMsg.ResponsesToolMessage.Output == nil {
		t.Fatal("Expected non-nil Output")
	}

	if responsesMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr == nil {
		t.Fatal("Expected non-nil ResponsesToolCallOutputStr")
	}

	if *responsesMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != "Result: 30" {
		t.Errorf("Expected Output 'Result: 30', got %s", *responsesMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr)
	}
}

// TestChatMessageToResponsesToolMessage_Nil tests nil handling
func TestChatMessageToResponsesToolMessage_Nil(t *testing.T) {
	var chatMsg *schemas.ChatMessage

	responsesMsg := chatMsg.ToResponsesToolMessage()

	if responsesMsg != nil {
		t.Errorf("Expected nil for nil input, got %v", responsesMsg)
	}
}

// TestChatMessageToResponsesToolMessage_NoToolMessage tests with non-tool message
func TestChatMessageToResponsesToolMessage_NoToolMessage(t *testing.T) {
	// Chat message without ChatToolMessage
	chatMsg := &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant,
	}

	responsesMsg := chatMsg.ToResponsesToolMessage()

	if responsesMsg != nil {
		t.Errorf("Expected nil for non-tool message, got %v", responsesMsg)
	}
}

// ============================================================================
// RESPONSES API TOOL CONVERSION TESTS (Phase 3)
// ============================================================================

// TestExecuteAgentForResponsesRequest_ConversionRoundTrip tests that tool calls survive format conversion
// This is a unit test of the conversion logic only, not full agent execution
func TestExecuteAgentForResponsesRequest_ConversionRoundTrip(t *testing.T) {
	// Create a tool message in Responses format
	responsesToolMsg := &schemas.ResponsesToolMessage{
		CallID:    schemas.Ptr("call-456"),
		Name:      schemas.Ptr("readToolFile"),
		Arguments: schemas.Ptr("{\"file\": \"test.txt\"}"),
	}

	// Step 1: Convert Responses format to Chat format
	chatToolCall := responsesToolMsg.ToChatAssistantMessageToolCall()

	if chatToolCall == nil {
		t.Fatal("Failed to convert Responses to Chat format")
	}

	if *chatToolCall.ID != "call-456" {
		t.Errorf("ID lost in conversion: expected 'call-456', got %s", *chatToolCall.ID)
	}

	if *chatToolCall.Function.Name != "readToolFile" {
		t.Errorf("Name lost in conversion: expected 'readToolFile', got %s", *chatToolCall.Function.Name)
	}

	if chatToolCall.Function.Arguments != "{\"file\": \"test.txt\"}" {
		t.Errorf("Arguments lost in conversion: expected '%s', got %s",
			"{\"file\": \"test.txt\"}", chatToolCall.Function.Arguments)
	}

	// Step 2: Simulate tool execution by creating a result message
	chatResultMsg := &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleTool,
		ChatToolMessage: &schemas.ChatToolMessage{
			ToolCallID: chatToolCall.ID,
		},
		Content: &schemas.ChatMessageContent{
			ContentStr: schemas.Ptr("File contents here"),
		},
	}

	// Step 3: Convert tool result back to Responses format
	responsesResultMsg := chatResultMsg.ToResponsesToolMessage()

	if responsesResultMsg == nil {
		t.Fatal("Failed to convert Chat result to Responses format")
	}

	if responsesResultMsg.ResponsesToolMessage.CallID == nil {
		t.Error("CallID lost in round-trip conversion")
	} else if *responsesResultMsg.ResponsesToolMessage.CallID != "call-456" {
		t.Errorf("CallID changed in round-trip: expected 'call-456', got %s", *responsesResultMsg.ResponsesToolMessage.CallID)
	}

	// Verify output is preserved
	if responsesResultMsg.ResponsesToolMessage.Output == nil {
		t.Error("Output lost in conversion")
	} else if responsesResultMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr == nil {
		t.Error("Output content lost in conversion")
	} else if *responsesResultMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != "File contents here" {
		t.Errorf("Output content changed: expected 'File contents here', got %s",
			*responsesResultMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr)
	}

	// Verify message type is correct
	if responsesResultMsg.Type == nil || *responsesResultMsg.Type != schemas.ResponsesMessageTypeFunctionCallOutput {
		t.Errorf("Expected message type 'function_call_output', got %v", responsesResultMsg.Type)
	}
}

// TestExecuteAgentForResponsesRequest_OutputStructured tests conversion with structured output blocks
func TestExecuteAgentForResponsesRequest_OutputStructured(t *testing.T) {
	chatResultMsg := &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleTool,
		ChatToolMessage: &schemas.ChatToolMessage{
			ToolCallID: schemas.Ptr("call-789"),
		},
		Content: &schemas.ChatMessageContent{
			ContentBlocks: []schemas.ChatContentBlock{
				{
					Type: schemas.ChatContentBlockTypeText,
					Text: schemas.Ptr("Block 1"),
				},
				{
					Type: schemas.ChatContentBlockTypeText,
					Text: schemas.Ptr("Block 2"),
				},
			},
		},
	}

	responsesMsg := chatResultMsg.ToResponsesToolMessage()

	if responsesMsg == nil {
		t.Fatal("Expected non-nil ResponsesMessage for structured output")
	}

	if responsesMsg.ResponsesToolMessage.Output == nil {
		t.Fatal("Expected non-nil Output for structured content")
	}

	if responsesMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks == nil {
		t.Error("Expected output blocks for structured content")
	} else if len(responsesMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks) != 2 {
		t.Errorf("Expected 2 output blocks, got %d", len(responsesMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks))
	}
}

// An automatically executed tool's media is named in the summary returned beside a pending tool call.
func TestExecutedToolSummaryNamesMedia(t *testing.T) {
	results := []*schemas.ChatMessage{{
		Role:            schemas.ChatMessageRoleTool,
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
		Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,iVBORw0KGgo="}},
		}},
	}}
	executed := []schemas.ChatAssistantMessageToolCall{{ID: schemas.Ptr("call_1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("plot")}}}
	pending := []schemas.ChatAssistantMessageToolCall{{ID: schemas.Ptr("call_2"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("deploy")}}}

	chat := createChatResponseWithExecutedToolsAndNonAutoExecutableCalls(&schemas.BifrostChatResponse{}, results, executed, pending)
	responses := createResponsesResponseWithExecutedToolsAndNonAutoExecutableCalls(&schemas.BifrostResponsesResponse{}, results, executed, pending)
	for name, response := range map[string]any{"chat": chat, "responses": responses} {
		data, err := json.Marshal(response)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !strings.Contains(string(data), "[image/png") {
			t.Errorf("%s: expected the image placeholder in the summary; got %s", name, data)
		}
	}
}

// fanoutTurn builds an assistant turn that calls each named tool once, with
// call IDs call_0, call_1, ... in order.
func fanoutTurn(names []string) *schemas.BifrostChatResponse {
	calls := make([]schemas.ChatAssistantMessageToolCall, len(names))
	for i, name := range names {
		calls[i] = schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr(fmt.Sprintf("call_%d", i)),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: `{"code":"result = 1"}`},
		}
	}
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		FinishReason: schemas.Ptr("tool_calls"),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role:                 schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: calls},
		}},
	}}}
}

// repeatedNames returns n copies of name.
func repeatedNames(name string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = name
	}
	return out
}

// fanoutStop is a makeReq that ends the agent loop with a plain answer and
// records the request it was given.
func fanoutStop(sent *[]*schemas.BifrostChatRequest) func(*schemas.BifrostContext, *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	var mu sync.Mutex
	return func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		mu.Lock()
		*sent = append(*sent, req)
		mu.Unlock()
		return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
			FinishReason: schemas.Ptr("stop"),
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("done")},
			}},
		}}}, nil
	}
}

// fanoutResult is the tool result an executor returns for req.
func fanoutResult(req *schemas.BifrostMCPRequest) *schemas.BifrostMCPResponse {
	id := *req.ChatAssistantMessageToolCall.ID
	return &schemas.BifrostMCPResponse{ChatMessage: &schemas.ChatMessage{
		Role:            schemas.ChatMessageRoleTool,
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &id},
		Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("result " + id)},
	}}
}

// inflightGauge counts calls running at once and keeps the peak.
type inflightGauge struct {
	mu   sync.Mutex
	cur  int
	peak int
}

// enter records one more running call and returns the count now running.
func (g *inflightGauge) enter() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cur++
	if g.cur > g.peak {
		g.peak = g.cur
	}
	return g.cur
}

// leave records one call finishing.
func (g *inflightGauge) leave() {
	g.mu.Lock()
	g.cur--
	g.mu.Unlock()
}

// reached returns the highest count of calls that ran at once so far.
func (g *inflightGauge) reached() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak
}

// waitUntil polls cond until it holds or the timeout passes, and reports
// whether it held.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

// toolResultIDs returns the tool call IDs answered by tool messages in req.
func toolResultIDs(req *schemas.BifrostChatRequest) map[string]bool {
	ids := map[string]bool{}
	for _, m := range req.Input {
		if m.Role == schemas.ChatMessageRoleTool && m.ChatToolMessage != nil && m.ToolCallID != nil {
			ids[*m.ToolCallID] = true
		}
	}
	return ids
}

// runFanoutTurn runs one agent turn over initial with exec and returns the
// request the next model turn received.
func runFanoutTurn(t testing.TB, ctx *schemas.BifrostContext, initial *schemas.BifrostChatResponse, exec MCPToolExecutor) *schemas.BifrostChatRequest {
	t.Helper()
	var sent []*schemas.BifrostChatRequest
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ChatMessage{{
		Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("go")},
	}}}
	_, err := executor.ExecuteAgentForChatRequest(ctx, 10, req, initial, fanoutStop(&sent), nil, exec, &MockAutoClientManager{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err.Error.Message)
	}
	if len(sent) == 0 {
		t.Fatalf("the agent never asked the model again")
	}
	return sent[0]
}

// TestExecuteAgentForChatRequest_BoundsConcurrentToolCalls: a turn with many
// ordinary tool calls runs at most 16 of them at once, and every call still
// gets its result.
func TestExecuteAgentForChatRequest_BoundsConcurrentToolCalls(t *testing.T) {
	const calls = 40
	gauge := &inflightGauge{}
	exec := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		gauge.enter()
		defer gauge.leave()
		waitUntil(150*time.Millisecond, func() bool { return gauge.reached() >= calls })
		return fanoutResult(req), nil
	}
	next := runFanoutTurn(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), fanoutTurn(repeatedNames("lookup", calls)), exec)
	if gauge.peak > 16 {
		t.Errorf("%d tool calls ran at once; at most 16 ordinary calls may run together", gauge.peak)
	}
	if got := len(toolResultIDs(next)); got != calls {
		t.Errorf("%d of %d calls have a result", got, calls)
	}
}

// TestExecuteAgentForChatRequest_SixteenToolCallsRunTogether: a turn with 16
// or fewer ordinary calls starts them all at once.
func TestExecuteAgentForChatRequest_SixteenToolCallsRunTogether(t *testing.T) {
	const calls = 16
	gauge := &inflightGauge{}
	exec := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		gauge.enter()
		defer gauge.leave()
		waitUntil(2*time.Second, func() bool { return gauge.reached() >= calls })
		return fanoutResult(req), nil
	}
	next := runFanoutTurn(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), fanoutTurn(repeatedNames("lookup", calls)), exec)
	if gauge.peak != calls {
		t.Errorf("peak %d calls at once, want all %d", gauge.peak, calls)
	}
	if got := len(toolResultIDs(next)); got != calls {
		t.Errorf("%d of %d calls have a result", got, calls)
	}
}

// TestExecuteAgentForChatRequest_CodeModeCallNeverWaitsBehindOrdinaryCalls: a
// code mode call listed after many ordinary calls starts without waiting for
// any of them, while they wait for it.
func TestExecuteAgentForChatRequest_CodeModeCallNeverWaitsBehindOrdinaryCalls(t *testing.T) {
	names := append(repeatedNames("lookup", 20), ToolTypeExecuteToolCode)
	var codeModeDone sync.WaitGroup
	codeModeDone.Add(1)
	var mu sync.Mutex
	timedOut := 0
	exec := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		if *req.ChatAssistantMessageToolCall.Function.Name == ToolTypeExecuteToolCode {
			codeModeDone.Done()
			return fanoutResult(req), nil
		}
		done := make(chan struct{})
		go func() { codeModeDone.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			mu.Lock()
			timedOut++
			mu.Unlock()
		}
		return fanoutResult(req), nil
	}
	next := runFanoutTurn(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), fanoutTurn(names), exec)
	if timedOut > 0 {
		t.Errorf("%d ordinary calls waited out their timeout: the code mode call did not start first", timedOut)
	}
	if got := len(toolResultIDs(next)); got != len(names) {
		t.Errorf("%d of %d calls have a result", got, len(names))
	}
}

// TestExecuteAgentForChatRequest_CancelledTurnAnswersEveryCall: when the
// request is cancelled while calls are running or waiting, the calls still
// queued are not run, and every call of the turn is still answered: a queued
// call by a failed result saying the request ended before it ran.
func TestExecuteAgentForChatRequest_CancelledTurnAnswersEveryCall(t *testing.T) {
	const calls = 40
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	var once sync.Once
	var ran atomic.Int32
	exec := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		ran.Add(1)
		once.Do(cancel)
		time.Sleep(5 * time.Millisecond)
		return fanoutResult(req), nil
	}
	var sent []*schemas.BifrostChatRequest
	executor := &AgentModeExecutor{logger: &MockLogger{}}
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4"}
	if _, err := executor.ExecuteAgentForChatRequest(ctx, 10, req, fanoutTurn(repeatedNames("lookup", calls)), fanoutStop(&sent), nil, exec, &MockAutoClientManager{}); err != nil {
		t.Fatalf("unexpected error: %v", err.Error.Message)
	}
	if len(sent) == 0 {
		t.Fatal("the agent never asked the model again")
	}
	if got := len(toolResultIDs(sent[0])); got != calls {
		t.Errorf("%d of %d calls have a result after cancellation", got, calls)
	}
	if n := int(ran.Load()); n >= calls {
		t.Fatalf("all %d calls ran although the request was cancelled", n)
	}
	skipped := 0
	for _, m := range sent[0].Input {
		if m.Role != schemas.ChatMessageRoleTool || m.Content == nil || m.Content.ContentStr == nil {
			continue
		}
		if strings.Contains(*m.Content.ContentStr, errToolCallCancelled.Error()) {
			if m.ChatToolMessage == nil || m.IsError == nil || !*m.IsError {
				t.Errorf("a skipped call's result is not marked failed: %+v", m)
			}
			skipped++
		}
	}
	if want := calls - int(ran.Load()); skipped != want {
		t.Errorf("%d results say the call was cancelled, want %d (the calls that did not run)", skipped, want)
	}
}

// BenchmarkExecuteAgentForChatRequest_ToolFanout measures one agent turn that
// runs N ordinary tool calls, across the sizes around the concurrency bound.
func BenchmarkExecuteAgentForChatRequest_ToolFanout(b *testing.B) {
	exec := func(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		return fanoutResult(req), nil
	}
	for _, n := range []int{1, 16, 17, 200} {
		b.Run(fmt.Sprintf("calls=%d", n), func(b *testing.B) {
			initial := fanoutTurn(repeatedNames("lookup", n))
			b.ReportAllocs()
			for b.Loop() {
				runFanoutTurn(b, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), initial, exec)
			}
		})
	}
}
