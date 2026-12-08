package deepseek_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

func newOpenAIChatResponse() string {
	return `{"id":"chatcmpl_1","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
}

// captureDeepSeekChatBody drives request through DeepSeek's native
// OpenAI-compatible chat path and returns the decoded outbound wire body.
func captureDeepSeekChatBody(t *testing.T, request *schemas.BifrostChatRequest) map[string]any {
	t.Helper()
	_, captured := captureDeepSeekChatPayload(t, request)
	return captured
}

func captureDeepSeekChatPayload(t *testing.T, request *schemas.BifrostChatRequest) ([]byte, map[string]any) {
	t.Helper()

	var captured map[string]any
	var rawBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q, want /chat/completions", r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		rawBody = append(rawBody[:0], body...)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode body: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, newOpenAIChatResponse())
	}))
	defer server.Close()

	provider, err := newTestDeepSeekProvider(server.URL)
	if err != nil {
		t.Fatalf("NewDeepSeekProvider: %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: schemas.SecretVar{Val: "test-api-key"}}
	if _, bifrostErr := provider.ChatCompletion(ctx, key, request); bifrostErr != nil {
		t.Fatalf("ChatCompletion: %v", bifrostErr.Error.Message)
	}
	return rawBody, captured
}

// assistantMessageAt returns the decoded message at index i of the wire body.
func assistantMessageAt(t *testing.T, captured map[string]any, i int) map[string]any {
	t.Helper()
	messages, ok := captured["messages"].([]any)
	if !ok || len(messages) <= i {
		t.Fatalf("expected at least %d messages in wire payload, got %#v", i+1, captured["messages"])
	}
	msg, ok := messages[i].(map[string]any)
	if !ok {
		t.Fatalf("expected message object at index %d, got %#v", i, messages[i])
	}
	return msg
}

// TestChatCompletion_OpenAIEndpointKeepsThinkingForPlainMultiTurn reproduces #5887.
// DeepSeek enables thinking by default and does not require reasoning_content to be
// replayed when the history contains no tool calls, so Bifrost must not send
// thinking:{"type":"disabled"} for an ordinary multi-turn conversation.
func TestChatCompletion_OpenAIEndpointKeepsThinkingForPlainMultiTurn(t *testing.T) {
	t.Parallel()

	first := "What's the weather in Beijing?"
	answer := "Sunny, 32°C."
	followUp := "Which is bigger, 9.9 or 9.11? Think carefully."

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &first}},
			{
				Role:                 schemas.ChatMessageRoleAssistant,
				Content:              &schemas.ChatMessageContent{ContentStr: &answer},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{},
			},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &followUp}},
		},
		// Params must be non-nil: the gate short-circuits on nil Params, so a
		// nil-Params request would pass this test without exercising anything.
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(3000)},
	})

	if thinking, ok := captured["thinking"]; ok {
		t.Fatalf("thinking must be absent for plain multi-turn (DeepSeek defaults thinking on), got %#v", thinking)
	}
}

// TestChatCompletion_OpenAIEndpointKeepsThinkingWhenToolCallReasoningReplayed covers the
// tool-calling variation of #5887: the caller correctly replays reasoning_content on the
// assistant tool-call turn, so thinking must stay on AND the replayed reasoning_content
// must survive to the wire (DeepSeek 400s on a tool-call turn missing it).
func TestChatCompletion_OpenAIEndpointKeepsThinkingWhenToolCallReasoningReplayed(t *testing.T) {
	t.Parallel()

	chatTool := llmtests.GetSampleChatTool(llmtests.SampleToolTypeTime)
	if chatTool == nil {
		t.Fatal("GetSampleChatTool returned nil")
	}

	ask := "what time is it in UTC?"
	reasoning := "the user wants the current UTC time, call the tool"
	toolResult := "2026-08-05T12:00:00Z"
	answer := "It is 12:00 UTC."
	followUp := "Which is bigger, 9.9 or 9.11? Think carefully."
	toolCallID := "call_1"
	toolName := "get_current_time"

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &ask}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					Reasoning: &reasoning,
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       &toolCallID,
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: `{}`},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				Content:         &schemas.ChatMessageContent{ContentStr: &toolResult},
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &toolCallID},
			},
			{
				Role:                 schemas.ChatMessageRoleAssistant,
				Content:              &schemas.ChatMessageContent{ContentStr: &answer},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{},
			},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &followUp}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: schemas.Ptr(3000),
			Tools:               []schemas.ChatTool{*chatTool},
		},
	})

	if thinking, ok := captured["thinking"]; ok {
		t.Fatalf("thinking must stay on when tool-call reasoning_content is replayed, got %#v", thinking)
	}
	toolCallMsg := assistantMessageAt(t, captured, 1)
	if got, ok := toolCallMsg["reasoning_content"].(string); !ok || got != reasoning {
		t.Fatalf("reasoning_content must be preserved on the assistant tool-call turn, got %#v", toolCallMsg["reasoning_content"])
	}
}

// TestChatCompletion_OpenAIEndpointKeepsThinkingForReasoningDetailsOnly covers callers that
// replay reasoning as reasoning_details rather than reasoning_content.
func TestChatCompletion_OpenAIEndpointKeepsThinkingForReasoningDetailsOnly(t *testing.T) {
	t.Parallel()

	answer := "Sunny, 32°C."
	followUp := "Which is bigger, 9.9 or 9.11? Think carefully."
	reasoning := "recalling Beijing weather"

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: &answer},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ReasoningDetails: []schemas.ChatReasoningDetails{{
						Index: 0,
						Type:  schemas.BifrostReasoningDetailsTypeText,
						Text:  &reasoning,
					}},
				},
			},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &followUp}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(3000)},
	})

	if thinking, ok := captured["thinking"]; ok {
		t.Fatalf("thinking must stay on when reasoning is replayed as reasoning_details, got %#v", thinking)
	}
}

// TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithoutReasoning guards the
// safety net that must survive the fix: a tool-call turn genuinely missing reasoning_content
// would 400 upstream with thinking on, so thinking is forced off.
// This test is expected to pass both before and after the fix.
func TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithoutReasoning(t *testing.T) {
	t.Parallel()

	chatTool := llmtests.GetSampleChatTool(llmtests.SampleToolTypeTime)
	if chatTool == nil {
		t.Fatal("GetSampleChatTool returned nil")
	}

	ask := "what time is it in UTC?"
	toolResult := "2026-08-05T12:00:00Z"
	toolCallID := "call_1"
	toolName := "get_current_time"

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &ask}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       &toolCallID,
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: `{}`},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				Content:         &schemas.ChatMessageContent{ContentStr: &toolResult},
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &toolCallID},
			},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: schemas.Ptr(3000),
			Tools:               []schemas.ChatTool{*chatTool},
		},
	})

	thinking, ok := captured["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking block in outbound body, got %#v", captured)
	}
	if got := thinking["type"]; got != "disabled" {
		t.Fatalf("thinking.type = %v, want disabled", got)
	}
}

// TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithReasoningDetailsOnly
// covers a tool-call turn whose reasoning is carried only as reasoning_details.
// ReasoningDetails is inbound-only -- ConvertBifrostMessagesToOpenAIMessages copies
// Reasoning into reasoning_content and never populates reasoning_details (see
// core/providers/openai/types.go) -- so nothing reaches the wire to satisfy DeepSeek's
// replay requirement and thinking must be forced off.
func TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithReasoningDetailsOnly(t *testing.T) {
	t.Parallel()

	chatTool := llmtests.GetSampleChatTool(llmtests.SampleToolTypeTime)
	if chatTool == nil {
		t.Fatal("GetSampleChatTool returned nil")
	}

	ask := "what time is it in UTC?"
	reasoning := "the user wants the current UTC time, call the tool"
	toolResult := "2026-08-05T12:00:00Z"
	toolCallID := "call_1"
	toolName := "get_current_time"

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &ask}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       &toolCallID,
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: `{}`},
					}},
					ReasoningDetails: []schemas.ChatReasoningDetails{{
						Index: 0,
						Type:  schemas.BifrostReasoningDetailsTypeText,
						Text:  &reasoning,
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				Content:         &schemas.ChatMessageContent{ContentStr: &toolResult},
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &toolCallID},
			},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(3000),
			Tools:               []schemas.ChatTool{*chatTool},
		},
	})

	// The premise: reasoning_details never reaches DeepSeek, so the tool-call turn
	// really does go out with no replayed reasoning.
	toolCallMsg := assistantMessageAt(t, captured, 1)
	if got, ok := toolCallMsg["reasoning_content"]; ok {
		t.Fatalf("reasoning_details must not reach the wire as reasoning_content, got %#v", got)
	}

	thinking, ok := captured["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking block in outbound body, got %#v", captured)
	}
	if got := thinking["type"]; got != "disabled" {
		t.Fatalf("thinking.type = %v, want disabled", got)
	}
}

// TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithoutDeclaredTools covers a
// history that replays an assistant tool-call turn while the request itself declares no
// tools -- the shape a caller produces when it drops the tool list on a final summarizing
// turn. DeepSeek validates the replayed messages, not the tool declarations, so the missing
// reasoning_content still 400s and thinking must be forced off.
func TestChatCompletion_OpenAIEndpointDisablesThinkingForToolCallWithoutDeclaredTools(t *testing.T) {
	t.Parallel()

	ask := "what time is it in UTC?"
	toolResult := "2026-08-05T12:00:00Z"
	followUp := "thanks, now summarize that."
	toolCallID := "call_1"
	toolName := "get_current_time"

	captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &ask}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       &toolCallID,
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: `{}`},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				Content:         &schemas.ChatMessageContent{ContentStr: &toolResult},
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &toolCallID},
			},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &followUp}},
		},
		// Deliberately no Tools: the replay requirement follows the messages.
		Params: &schemas.ChatParameters{MaxCompletionTokens: new(3000)},
	})

	thinking, ok := captured["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking block in outbound body, got %#v", captured)
	}
	if got := thinking["type"]; got != "disabled" {
		t.Fatalf("thinking.type = %v, want disabled", got)
	}
}

// TestChatCompletion_DoesNotMutateCallerExtraParams ensures the thinking compatibility
// shim does not write through to the caller's shared ChatParameters, which would leak
// thinking:disabled into fallback attempts against other providers.
func TestChatCompletion_DoesNotMutateCallerExtraParams(t *testing.T) {
	t.Parallel()

	chatTool := llmtests.GetSampleChatTool(llmtests.SampleToolTypeTime)
	if chatTool == nil {
		t.Fatal("GetSampleChatTool returned nil")
	}

	ask := "what time is it in UTC?"
	toolCallID := "call_1"
	toolName := "get_current_time"
	// ExtraParams must be non-nil here. The shim allocates a fresh map before adding
	// thinking, so a nil caller map would take that allocation path no matter what --
	// and an implementation that only allocates *when* nil, aliasing the caller's map
	// otherwise, would pass this test while corrupting every real request. The sentinel
	// forces the aliasing path to be the one under test.
	params := &schemas.ChatParameters{
		MaxCompletionTokens: schemas.Ptr(3000),
		Tools:               []schemas.ChatTool{*chatTool},
		ExtraParams:         map[string]any{"sentinel": "preserve"},
	}

	captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4-flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &ask}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       &toolCallID,
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: `{}`},
					}},
				},
			},
		},
		Params: params,
	})

	if got := params.ExtraParams["sentinel"]; got != "preserve" {
		t.Fatalf("caller ExtraParams was replaced or corrupted, got %#v", params.ExtraParams)
	}
	if _, ok := params.ExtraParams["thinking"]; ok {
		t.Fatalf("caller ChatParameters must not be mutated, got ExtraParams=%#v", params.ExtraParams)
	}
}

func TestChatCompletion_OpenAIEndpointPreservesExplicitReasoningControls(t *testing.T) {
	t.Parallel()

	required := string(schemas.ChatToolChoiceTypeRequired)
	prompt := "hi"

	for _, thinkingType := range []string{"enabled", "disabled"} {
		t.Run(thinkingType, func(t *testing.T) {
			t.Parallel()

			captured := captureDeepSeekChatBody(t, &schemas.BifrostChatRequest{
				Provider: schemas.DeepSeek,
				Model:    "deepseek-flash",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: schemas.Ptr(1024),
					Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr(schemas.ReasoningEffortMax)},
					ToolChoice:          &schemas.ChatToolChoice{ChatToolChoiceStr: &required},
					ExtraParams: map[string]any{
						"clear_thinking": false,
						"thinking":       map[string]any{"type": thinkingType},
					},
				},
			})

			if got := captured["reasoning_effort"]; got != schemas.ReasoningEffortMax {
				t.Errorf("reasoning_effort = %v, want %q", got, schemas.ReasoningEffortMax)
			}
			thinking, ok := captured["thinking"].(map[string]any)
			if !ok {
				t.Fatalf("expected thinking block in outbound body, got %#v", captured)
			}
			if got := thinking["type"]; got != thinkingType {
				t.Errorf("thinking.type = %v, want %q", got, thinkingType)
			}
			if got, ok := captured["clear_thinking"]; !ok || got != false {
				t.Errorf("clear_thinking = %#v (present=%v), want false", got, ok)
			}
		})
	}
}

// TestDeepSeekOpenAIEndpoint_ForwardsUltraEffort pins that "ultra", which DeepSeek
// documents as an alias for max, reaches the upstream unchanged from both Chat
// Completions and the Responses fallback.
func TestDeepSeekOpenAIEndpoint_ForwardsUltraEffort(t *testing.T) {
	t.Parallel()

	var efforts []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		efforts = append(efforts, body["reasoning_effort"])
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, newOpenAIChatResponse())
	}))
	defer server.Close()

	provider, err := newTestDeepSeekProvider(server.URL)
	if err != nil {
		t.Fatalf("NewDeepSeekProvider: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: schemas.SecretVar{Val: "test-api-key"}}
	prompt := "hi"

	if _, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
		Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("ultra")}},
	}); bifrostErr != nil {
		t.Fatalf("ChatCompletion: %v", bifrostErr.Error.Message)
	}
	if _, bifrostErr := provider.Responses(ctx, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-flash",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
		}},
		Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("ultra")}},
	}); bifrostErr != nil {
		t.Fatalf("Responses: %v", bifrostErr.Error.Message)
	}

	if len(efforts) != 2 || efforts[0] != "ultra" || efforts[1] != "ultra" {
		t.Errorf("upstream reasoning_effort = %v, want [ultra ultra]", efforts)
	}
}

func TestChatCompletion_OpenAIEndpointRejectsUnsupportedReasoningEffort(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unsupported reasoning_effort must not reach upstream")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	provider, err := newTestDeepSeekProvider(server.URL)
	if err != nil {
		t.Fatalf("NewDeepSeekProvider: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: schemas.SecretVar{Val: "test-api-key"}}
	prompt := "hi"
	effort := "extreme"
	_, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
		Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: &effort}},
	})
	if bifrostErr == nil {
		t.Fatal("expected unsupported reasoning_effort to be rejected")
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %v, want 400", bifrostErr.StatusCode)
	}
	const want = `unsupported reasoning_effort "extreme" for DeepSeek; supported values are none, minimal, low, medium, high, xhigh, max, ultra`
	if got := bifrostErr.Error.Message; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

func TestChatCompletion_OpenAIEndpointPreservesNoReasoningWireBody(t *testing.T) {
	t.Parallel()
	prompt := "hi"
	body, _ := captureDeepSeekChatPayload(t, &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
		Params:   &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	})
	const want = `{"model":"deepseek-flash","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`
	if string(body) != want {
		t.Fatalf("wire body changed for a request without reasoning controls:\n got: %s\nwant: %s", body, want)
	}
}

// BenchmarkChatCompletion_DeepSeekExplicitReasoningControls measures the full
// native DeepSeek request path with an explicit thinking block and max effort.
func BenchmarkChatCompletion_DeepSeekExplicitReasoningControls(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, newOpenAIChatResponse())
	}))
	defer server.Close()

	provider, err := newTestDeepSeekProvider(server.URL)
	if err != nil {
		b.Fatalf("NewDeepSeekProvider: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: schemas.SecretVar{Val: "test-api-key"}}
	required := string(schemas.ChatToolChoiceTypeRequired)
	prompt := "hi"
	request := &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
		Params: &schemas.ChatParameters{
			Reasoning:  &schemas.ChatReasoning{Effort: schemas.Ptr(schemas.ReasoningEffortMax)},
			ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: &required},
			ExtraParams: map[string]any{
				"thinking": map[string]any{"type": "enabled"},
			},
		},
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, bifrostErr := provider.ChatCompletion(ctx, key, request); bifrostErr != nil {
			b.Fatalf("ChatCompletion: %v", bifrostErr.Error.Message)
		}
	}
}
