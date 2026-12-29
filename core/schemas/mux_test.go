package schemas

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestToChatMessages_PreservesDeveloperRole(t *testing.T) {
	messages := []ResponsesMessage{
		{
			Role: Ptr(ResponsesInputMessageRoleDeveloper),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{
						Type: ResponsesInputMessageContentBlockTypeText,
						Text: Ptr("You are helpful"),
					},
				},
			},
		},
	}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(chatMessages))
	}
	if chatMessages[0].Role != ChatMessageRoleDeveloper {
		t.Fatalf("expected role %q, got %q", ChatMessageRoleDeveloper, chatMessages[0].Role)
	}
}

func TestToChatRequest_NormalizesDeveloperRoleToSystemForFallback(t *testing.T) {
	req := &BifrostResponsesRequest{
		Input: []ResponsesMessage{
			{
				Role: Ptr(ResponsesInputMessageRoleDeveloper),
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{
						{
							Type: ResponsesInputMessageContentBlockTypeText,
							Text: Ptr("You are helpful"),
						},
					},
				},
			},
		},
		Params: &ResponsesParameters{},
	}

	chatReq := req.ToChatRequest()
	if chatReq == nil {
		t.Fatal("expected non-nil chat request")
	}
	if len(chatReq.Input) != 1 {
		t.Fatalf("expected 1 chat message, got %d", len(chatReq.Input))
	}
	if chatReq.Input[0].Role != ChatMessageRoleSystem {
		t.Fatalf("expected role %q in fallback conversion, got %q", ChatMessageRoleSystem, chatReq.Input[0].Role)
	}
}

func TestToChatMessages_LeavesExistingSupportedRolesUnchanged(t *testing.T) {
	messages := []ResponsesMessage{
		{Role: Ptr(ResponsesInputMessageRoleSystem)},
		{Role: Ptr(ResponsesInputMessageRoleUser)},
		{Role: Ptr(ResponsesInputMessageRoleAssistant)},
	}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != len(messages) {
		t.Fatalf("expected %d messages, got %d", len(messages), len(chatMessages))
	}

	if chatMessages[0].Role != ChatMessageRoleSystem {
		t.Fatalf("expected system role, got %q", chatMessages[0].Role)
	}
	if chatMessages[1].Role != ChatMessageRoleUser {
		t.Fatalf("expected user role, got %q", chatMessages[1].Role)
	}
	if chatMessages[2].Role != ChatMessageRoleAssistant {
		t.Fatalf("expected assistant role, got %q", chatMessages[2].Role)
	}
}

func TestToChatMessages_AttachesReasoningToNextAssistantMessage(t *testing.T) {
	reasoningText := "Let me think about this step by step."
	signature := "sig_abc"

	messages := []ResponsesMessage{
		{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hi")}},
		{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{
						Type:      ResponsesOutputMessageContentTypeReasoning,
						Text:      &reasoningText,
						Signature: &signature,
					},
				},
			},
		},
		{
			Role:    Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{ContentStr: Ptr("Hello!")},
		},
	}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != 2 {
		t.Fatalf("expected 2 chat messages (reasoning absorbed into assistant), got %d", len(chatMessages))
	}
	assistant := chatMessages[1]
	if assistant.Role != ChatMessageRoleAssistant {
		t.Fatalf("expected assistant role, got %q", assistant.Role)
	}
	if assistant.ChatAssistantMessage == nil {
		t.Fatal("expected ChatAssistantMessage attached to carry reasoning")
	}
	if assistant.ChatAssistantMessage.Reasoning == nil || *assistant.ChatAssistantMessage.Reasoning != reasoningText {
		t.Fatalf("expected reasoning %q, got %#v", reasoningText, assistant.ChatAssistantMessage.Reasoning)
	}
	if len(assistant.ChatAssistantMessage.ReasoningDetails) != 1 {
		t.Fatalf("expected 1 reasoning detail, got %d", len(assistant.ChatAssistantMessage.ReasoningDetails))
	}
	if assistant.ChatAssistantMessage.ReasoningDetails[0].Signature == nil || *assistant.ChatAssistantMessage.ReasoningDetails[0].Signature != signature {
		t.Fatalf("expected signature %q preserved, got %#v", signature, assistant.ChatAssistantMessage.ReasoningDetails[0].Signature)
	}
}

func TestToChatMessages_KeepsReasoningThatClosesTheTurn(t *testing.T) {
	text := "closing thought"
	signature := "sig_last"

	chatMessages := ToChatMessages([]ResponsesMessage{
		{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hi")}},
		{Role: Ptr(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentStr: Ptr("Hello!")}},
		{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeReasoning, Text: &text, Signature: &signature},
				},
			},
		},
	}, nil)

	if len(chatMessages) != 2 {
		t.Fatalf("expected user + assistant, got %d messages", len(chatMessages))
	}
	assistant := chatMessages[1].ChatAssistantMessage
	if assistant == nil || assistant.Reasoning == nil || *assistant.Reasoning != text {
		t.Fatalf("trailing reasoning was dropped: %#v", assistant)
	}
	if len(assistant.ReasoningDetails) != 1 || assistant.ReasoningDetails[0].Signature == nil || *assistant.ReasoningDetails[0].Signature != signature {
		t.Fatalf("trailing reasoning signature not kept: %#v", assistant.ReasoningDetails)
	}
}

func TestToChatMessages_KeepsClosingReasoningBeforeNextUserTurn(t *testing.T) {
	reasoning := func(text, signature string) ResponsesMessage {
		return ResponsesMessage{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeReasoning, Text: &text, Signature: &signature},
				},
			},
		}
	}
	user := func(text string) ResponsesMessage {
		return ResponsesMessage{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr(text)}}
	}

	t.Run("after assistant text", func(t *testing.T) {
		var sources []int
		chatMessages := ToChatMessages([]ResponsesMessage{
			user("hi"),
			{Role: Ptr(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentStr: Ptr("Hello!")}},
			reasoning("closing", "sig_a"),
			user("next"),
		}, &sources)

		if len(chatMessages) != 3 {
			t.Fatalf("expected user + assistant + user, got %d messages: %#v", len(chatMessages), chatMessages)
		}
		if chatMessages[1].Role != ChatMessageRoleAssistant || chatMessages[2].Role != ChatMessageRoleUser {
			t.Fatalf("closing reasoning moved past the next user turn: roles %s, %s", chatMessages[1].Role, chatMessages[2].Role)
		}
		assistant := chatMessages[1].ChatAssistantMessage
		if assistant == nil || assistant.Reasoning == nil || *assistant.Reasoning != "closing" {
			t.Fatalf("closing reasoning not on the assistant turn it closes: %#v", assistant)
		}
		if len(sources) != len(chatMessages) {
			t.Fatalf("sources %v not aligned with %d messages", sources, len(chatMessages))
		}
	})

	t.Run("reasoning-only turn", func(t *testing.T) {
		var sources []int
		chatMessages := ToChatMessages([]ResponsesMessage{
			user("hi"),
			reasoning("only thought", "sig_b"),
			user("next"),
		}, &sources)

		if len(chatMessages) != 3 {
			t.Fatalf("expected user + assistant + user, got %d messages: %#v", len(chatMessages), chatMessages)
		}
		roles := []ChatMessageRole{chatMessages[0].Role, chatMessages[1].Role, chatMessages[2].Role}
		if roles[0] != ChatMessageRoleUser || roles[1] != ChatMessageRoleAssistant || roles[2] != ChatMessageRoleUser {
			t.Fatalf("expected user, assistant, user; got %v", roles)
		}
		details := chatMessages[1].ChatAssistantMessage.ReasoningDetails
		if len(details) != 1 || details[0].Signature == nil || *details[0].Signature != "sig_b" {
			t.Fatalf("reasoning-only turn lost its signature: %#v", details)
		}
		if want := []int{0, -1, 2}; len(sources) != 3 || sources[0] != want[0] || sources[1] != want[1] || sources[2] != want[2] {
			t.Fatalf("sources = %v, want %v", sources, want)
		}
	})
}

func TestToChatMessages_MergesClosingReasoningIntoExistingReasoning(t *testing.T) {
	reasoning := func(text, signature string) ResponsesMessage {
		return ResponsesMessage{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeReasoning, Text: &text, Signature: &signature},
				},
			},
		}
	}

	chatMessages := ToChatMessages([]ResponsesMessage{
		{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hi")}},
		reasoning("opening", "sig_a"),
		{Role: Ptr(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentStr: Ptr("Hello!")}},
		reasoning("closing", "sig_b"),
	}, nil)

	if len(chatMessages) != 2 {
		t.Fatalf("expected user + assistant, got %d messages", len(chatMessages))
	}
	assistant := chatMessages[1].ChatAssistantMessage
	if assistant == nil || assistant.Reasoning == nil || *assistant.Reasoning != "opening\nclosing" {
		t.Fatalf("closing reasoning missing from Reasoning: %#v", assistant)
	}
	if len(assistant.ReasoningDetails) != 2 {
		t.Fatalf("expected both reasoning runs in ReasoningDetails, got %#v", assistant.ReasoningDetails)
	}
	for i, d := range assistant.ReasoningDetails {
		if d.Index != i {
			t.Fatalf("reasoning detail %d has index %d, want sequential indexes: %#v", i, d.Index, assistant.ReasoningDetails)
		}
	}
}

// Two reasoning runs can join one chat message: one before its text and one after its tool
// call, or one that closes the turn. Reasoning is all that chat upstreams receive, so it must
// hold each run's text exactly once.
func TestToChatMessages_KeepsEveryReasoningRunTextOnce(t *testing.T) {
	reasoning := func(text string) ResponsesMessage {
		return ResponsesMessage{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
				{Type: ResponsesOutputMessageContentTypeReasoning, Text: &text, Signature: Ptr("sig-" + text)},
			}},
		}
	}
	message := func(role ResponsesMessageRoleType, text string) ResponsesMessage {
		return ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: &role, Content: &ResponsesMessageContent{ContentStr: &text}}
	}
	user := message(ResponsesInputMessageRoleUser, "go")
	text := message(ResponsesInputMessageRoleAssistant, "X")
	call := ResponsesMessage{Type: Ptr(ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &ResponsesToolMessage{
		CallID: Ptr("c1"), Name: Ptr("get_weather"), Arguments: Ptr("{}"),
	}}
	output := ResponsesMessage{Type: Ptr(ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &ResponsesToolMessage{
		CallID: Ptr("c1"), Output: &ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: Ptr("ok")},
	}}

	for _, tc := range []struct {
		name      string
		input     []ResponsesMessage
		wantRoles []ChatMessageRole
		wantCalls int
	}{
		{"run after the tool call", []ResponsesMessage{user, reasoning("AAA"), text, call, reasoning("BBB"), output},
			[]ChatMessageRole{ChatMessageRoleUser, ChatMessageRoleAssistant, ChatMessageRoleTool}, 1},
		{"run that closes the turn", []ResponsesMessage{user, reasoning("AAA"), text, reasoning("BBB"), user},
			[]ChatMessageRole{ChatMessageRoleUser, ChatMessageRoleAssistant, ChatMessageRoleUser}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ToChatMessages(tc.input, nil)
			var roles []ChatMessageRole
			for _, m := range got {
				roles = append(roles, m.Role)
			}
			if !slices.Equal(roles, tc.wantRoles) {
				t.Fatalf("roles = %v, want %v", roles, tc.wantRoles)
			}
			assistant := got[1].ChatAssistantMessage
			if assistant == nil || len(assistant.ToolCalls) != tc.wantCalls {
				t.Fatalf("assistant message = %#v, want %d tool calls", assistant, tc.wantCalls)
			}
			if len(assistant.ReasoningDetails) != 2 {
				t.Fatalf("got %d reasoning details, want 2: %#v", len(assistant.ReasoningDetails), assistant.ReasoningDetails)
			}
			for i, want := range []string{"AAA", "BBB"} {
				d := assistant.ReasoningDetails[i]
				if d.Index != i || d.Text == nil || *d.Text != want || d.Signature == nil || *d.Signature != "sig-"+want {
					t.Fatalf("reasoning detail %d = %#v, want text %s at index %d", i, d, want, i)
				}
			}
			if assistant.Reasoning == nil {
				t.Fatal("assistant message has no reasoning text")
			}
			if want := "AAA\nBBB"; *assistant.Reasoning != want {
				t.Fatalf("Reasoning = %q, want %q", *assistant.Reasoning, want)
			}
		})
	}
}

func TestToChatMessages_AttachesReasoningToToolCallAssistantMessage(t *testing.T) {
	reasoningText := "I need to call the search tool."

	messages := []ResponsesMessage{
		{
			Type: Ptr(ResponsesMessageTypeReasoning),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeReasoning, Text: &reasoningText},
				},
			},
		},
		{
			Type: Ptr(ResponsesMessageTypeFunctionCall),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			ResponsesToolMessage: &ResponsesToolMessage{
				CallID:    Ptr("call_1"),
				Name:      Ptr("search"),
				Arguments: Ptr(`{"q":"x"}`),
			},
		},
		{
			Type: Ptr(ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &ResponsesToolMessage{
				CallID: Ptr("call_1"),
				Output: &ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: Ptr("done")},
			},
		},
	}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != 2 {
		t.Fatalf("expected 2 chat messages (tool-call assistant + tool result), got %d", len(chatMessages))
	}
	assistant := chatMessages[0]
	if assistant.ChatAssistantMessage == nil {
		t.Fatal("expected tool-call assistant message")
	}
	if len(assistant.ChatAssistantMessage.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(assistant.ChatAssistantMessage.ToolCalls))
	}
	if assistant.ChatAssistantMessage.Reasoning == nil || *assistant.ChatAssistantMessage.Reasoning != reasoningText {
		t.Fatalf("expected reasoning %q on tool-call assistant, got %#v", reasoningText, assistant.ChatAssistantMessage.Reasoning)
	}
}

func TestToChatMessages_MapsOutputTextInMultiPartAssistantMessage(t *testing.T) {
	messages := []ResponsesMessage{
		{
			Role: Ptr(ResponsesInputMessageRoleUser),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("hi")},
				},
			},
		},
		{
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeText, Text: Ptr("a")},
					{Type: ResponsesOutputMessageContentTypeText, Text: Ptr("b")},
				},
			},
		},
	}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != 2 {
		t.Fatalf("expected 2 chat messages, got %d", len(chatMessages))
	}

	assistant := chatMessages[1]
	if assistant.Content == nil || len(assistant.Content.ContentBlocks) != 2 {
		t.Fatalf("expected 2 content blocks on the assistant turn, got %#v", assistant.Content)
	}
	for i, block := range assistant.Content.ContentBlocks {
		// "output_text" is not a chat-completions content part: a block left with
		// the Responses spelling is rejected downstream as an unknown variant.
		if block.Type != ChatContentBlockTypeText {
			t.Fatalf("block %d: expected type %q, got %q", i, ChatContentBlockTypeText, block.Type)
		}
	}
	if assistant.Content.ContentBlocks[0].Text == nil || *assistant.Content.ContentBlocks[0].Text != "a" {
		t.Fatalf("expected first block text %q, got %#v", "a", assistant.Content.ContentBlocks[0].Text)
	}
	if assistant.Content.ContentBlocks[1].Text == nil || *assistant.Content.ContentBlocks[1].Text != "b" {
		t.Fatalf("expected second block text %q, got %#v", "b", assistant.Content.ContentBlocks[1].Text)
	}
}

func TestToResponsesMessages_EmitsReasoningMessageBeforeToolCalls(t *testing.T) {
	reasoning := "I should call Bash to list the directory."
	cm := &ChatMessage{
		Role: ChatMessageRoleAssistant,
		ChatAssistantMessage: &ChatAssistantMessage{
			Reasoning: &reasoning,
			ToolCalls: []ChatAssistantMessageToolCall{
				{
					ID:   Ptr("call_1"),
					Type: Ptr("function"),
					Function: ChatAssistantMessageToolCallFunction{
						Name: Ptr("Bash"),
					},
				},
			},
		},
	}

	out := cm.ToResponsesMessages()
	if len(out) != 2 {
		t.Fatalf("expected 2 messages (reasoning + function_call), got %d", len(out))
	}
	if out[0].Type == nil || *out[0].Type != ResponsesMessageTypeReasoning {
		t.Fatalf("expected first message to be reasoning, got %#v", out[0].Type)
	}
	if out[0].Content == nil || len(out[0].Content.ContentBlocks) != 1 {
		t.Fatal("expected reasoning message to carry a single content block")
	}
	if out[0].Content.ContentBlocks[0].Text == nil || *out[0].Content.ContentBlocks[0].Text != reasoning {
		t.Fatalf("expected reasoning text %q, got %#v", reasoning, out[0].Content.ContentBlocks[0].Text)
	}
	if out[1].Type == nil || *out[1].Type != ResponsesMessageTypeFunctionCall {
		t.Fatalf("expected second message to be function_call, got %#v", out[1].Type)
	}
}

func TestToResponsesMessages_KeepsTextBeforeToolCalls(t *testing.T) {
	text := "Let me list the files first."
	cm := &ChatMessage{
		Role:    ChatMessageRoleAssistant,
		Content: &ChatMessageContent{ContentStr: &text},
		ChatAssistantMessage: &ChatAssistantMessage{
			ToolCalls: []ChatAssistantMessageToolCall{
				{ID: Ptr("call_1"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Bash"), Arguments: `{"command":"ls -la"}`}},
				{ID: Ptr("call_2"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Read"), Arguments: `{"file_path":"README.md"}`}},
			},
		},
	}

	out := cm.ToResponsesMessages()
	if len(out) != 3 {
		t.Fatalf("expected 3 messages (text message + 2 function_calls), got %d", len(out))
	}
	if out[0].Type == nil || *out[0].Type != ResponsesMessageTypeMessage {
		t.Fatalf("expected first item to be a message, got %#v", out[0].Type)
	}
	if out[0].Role == nil || *out[0].Role != ResponsesInputMessageRoleAssistant {
		t.Fatalf("expected assistant role, got %#v", out[0].Role)
	}
	if out[0].Content == nil || len(out[0].Content.ContentBlocks) != 1 || out[0].Content.ContentBlocks[0].Text == nil || *out[0].Content.ContentBlocks[0].Text != text {
		t.Fatalf("expected text %q in first item, got %#v", text, out[0].Content)
	}
	for i, name := range []string{"Bash", "Read"} {
		fc := out[i+1]
		if fc.Type == nil || *fc.Type != ResponsesMessageTypeFunctionCall || fc.ResponsesToolMessage == nil || fc.ResponsesToolMessage.Name == nil || *fc.ResponsesToolMessage.Name != name {
			t.Fatalf("expected item %d to be function_call %q, got %#v", i+1, name, fc)
		}
	}

	// Round trip back to chat must yield one assistant turn carrying both the text and the calls.
	back := ToChatMessages(out, nil)
	if len(back) != 1 {
		t.Fatalf("expected round trip to yield 1 assistant message, got %d: %#v", len(back), back)
	}
	if back[0].Content == nil || back[0].Content.ContentStr == nil || *back[0].Content.ContentStr != text {
		t.Fatalf("expected round-tripped message to keep text %q, got %#v", text, back[0].Content)
	}
	if back[0].ChatAssistantMessage == nil || len(back[0].ChatAssistantMessage.ToolCalls) != 2 {
		t.Fatalf("expected round-tripped message to keep 2 tool calls, got %#v", back[0].ChatAssistantMessage)
	}
}

func TestToResponsesMessages_BlockTextBeforeToolCallsMatchesStringShape(t *testing.T) {
	text := "Let me list the files first."
	cm := &ChatMessage{
		Role:    ChatMessageRoleAssistant,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{Type: ChatContentBlockTypeText, Text: &text}}},
		ChatAssistantMessage: &ChatAssistantMessage{
			ToolCalls: []ChatAssistantMessageToolCall{{ID: Ptr("call_1"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Bash"), Arguments: `{"command":"ls -la"}`}}},
		},
	}

	out := cm.ToResponsesMessages()
	if len(out) != 2 {
		t.Fatalf("expected text message + function_call, got %d", len(out))
	}
	msg := out[0]
	if msg.Status == nil || *msg.Status != "completed" {
		t.Fatalf("expected status completed on the text message, got %#v", msg.Status)
	}
	if msg.Content == nil || len(msg.Content.ContentBlocks) != 1 {
		t.Fatalf("expected one content block, got %#v", msg.Content)
	}
	block := msg.Content.ContentBlocks[0]
	if block.Type != ResponsesOutputMessageContentTypeText || block.Text == nil || *block.Text != text {
		t.Fatalf("expected output_text %q, got %#v", text, block)
	}
	if block.ResponsesOutputMessageContentText == nil || block.ResponsesOutputMessageContentText.Annotations == nil || block.ResponsesOutputMessageContentText.LogProbs == nil {
		t.Fatalf("expected annotations and logprobs to be set, got %#v", block.ResponsesOutputMessageContentText)
	}
	if out[1].Type == nil || *out[1].Type != ResponsesMessageTypeFunctionCall {
		t.Fatalf("expected function_call second, got %#v", out[1].Type)
	}
}

// DeepSeek disables thinking when a replayed tool-call turn lacks Reasoning, so reasoning,
// text and calls must come back on the same assistant turn.
func TestToChatMessages_RoundTripKeepsReasoningTextAndCallsOnOneTurn(t *testing.T) {
	reasoning := "I should list the directory first."
	text := "Let me list the files."
	cm := &ChatMessage{
		Role:    ChatMessageRoleAssistant,
		Content: &ChatMessageContent{ContentStr: &text},
		ChatAssistantMessage: &ChatAssistantMessage{
			Reasoning: &reasoning,
			ToolCalls: []ChatAssistantMessageToolCall{
				{ID: Ptr("call_1"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Bash"), Arguments: `{"command":"ls -la"}`}},
				{ID: Ptr("call_2"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Read"), Arguments: `{"file_path":"README.md"}`}},
			},
		},
	}
	user := ChatMessage{Role: ChatMessageRoleUser, Content: &ChatMessageContent{ContentStr: Ptr("List the files.")}}
	toolResult := ChatMessage{Role: ChatMessageRoleTool, Content: &ChatMessageContent{ContentStr: Ptr("README.md")}, ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_1")}}

	var items []ResponsesMessage
	items = append(items, user.ToResponsesMessages()...)
	items = append(items, cm.ToResponsesMessages()...)
	items = append(items, toolResult.ToResponsesMessages()...)
	back := ToChatMessages(items, nil)

	if len(back) != 3 {
		t.Fatalf("expected user, assistant, tool messages, got %d: %#v", len(back), back)
	}
	a := back[1]
	if a.Role != ChatMessageRoleAssistant || a.ChatAssistantMessage == nil {
		t.Fatalf("expected an assistant turn, got %#v", a)
	}
	if a.ChatAssistantMessage.Reasoning == nil || *a.ChatAssistantMessage.Reasoning != reasoning {
		t.Fatalf("expected reasoning %q on the tool-call turn, got %#v", reasoning, a.ChatAssistantMessage.Reasoning)
	}
	if a.Content == nil || a.Content.ContentStr == nil || *a.Content.ContentStr != text {
		t.Fatalf("expected text %q on the tool-call turn, got %#v", text, a.Content)
	}
	if len(a.ChatAssistantMessage.ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls on the turn, got %d", len(a.ChatAssistantMessage.ToolCalls))
	}
	if back[2].Role != ChatMessageRoleTool {
		t.Fatalf("expected tool result after the assistant turn, got %#v", back[2])
	}
}

// TestToResponsesMessages_AssistantTextBlocksMatchStringContent pins that
// assistant text sent as content blocks converts like string content: an
// output_text block with annotations and logprobs, and a completed status.
func TestToResponsesMessages_AssistantTextBlocksMatchStringContent(t *testing.T) {
	text := "Let me list the files first."
	toolCalls := []ChatAssistantMessageToolCall{
		{ID: Ptr("call_1"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Bash"), Arguments: `{"command":"ls"}`}},
	}
	cases := []struct {
		name    string
		content *ChatMessageContent
		calls   []ChatAssistantMessageToolCall
	}{
		{name: "string", content: &ChatMessageContent{ContentStr: &text}},
		{name: "blocks", content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{Type: ChatContentBlockTypeText, Text: &text}}}},
		{name: "string with tool calls", content: &ChatMessageContent{ContentStr: &text}, calls: toolCalls},
		{name: "blocks with tool calls", content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{Type: ChatContentBlockTypeText, Text: &text}}}, calls: toolCalls},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm := &ChatMessage{Role: ChatMessageRoleAssistant, Content: tc.content}
			if tc.calls != nil {
				cm.ChatAssistantMessage = &ChatAssistantMessage{ToolCalls: tc.calls}
			}
			out := cm.ToResponsesMessages()
			if len(out) == 0 || out[0].Content == nil || len(out[0].Content.ContentBlocks) != 1 {
				t.Fatalf("expected a text message first, got %#v", out)
			}
			msg := out[0]
			if msg.Status == nil || *msg.Status != "completed" {
				t.Errorf("status = %v, want completed", msg.Status)
			}
			block := msg.Content.ContentBlocks[0]
			if block.Type != ResponsesOutputMessageContentTypeText {
				t.Errorf("block type = %q, want %q", block.Type, ResponsesOutputMessageContentTypeText)
			}
			raw, err := json.Marshal(block)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(raw), `"annotations":[]`) || !strings.Contains(string(raw), `"logprobs":[]`) {
				t.Errorf("output_text block = %s, want empty annotations and logprobs arrays", raw)
			}
		})
	}
}

func TestToBifrostResponsesResponse_KeepsTextAlongsideToolCalls(t *testing.T) {
	text := "I'll list the files.\n\n"
	finish := string(BifrostFinishReasonToolCalls)
	cr := &BifrostChatResponse{
		ID: "chatcmpl-1",
		Choices: []BifrostResponseChoice{{
			FinishReason: &finish,
			ChatNonStreamResponseChoice: &ChatNonStreamResponseChoice{
				Message: &ChatMessage{
					Role:    ChatMessageRoleAssistant,
					Content: &ChatMessageContent{ContentStr: &text},
					ChatAssistantMessage: &ChatAssistantMessage{
						ToolCalls: []ChatAssistantMessageToolCall{{ID: Ptr("call_1"), Type: Ptr("function"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("Bash"), Arguments: `{"command":"ls -la"}`}}},
					},
				},
			},
		}},
	}

	resp := cr.ToBifrostResponsesResponse()
	if len(resp.Output) != 2 {
		t.Fatalf("expected 2 output items (message + function_call), got %d", len(resp.Output))
	}
	if resp.Output[0].Type == nil || *resp.Output[0].Type != ResponsesMessageTypeMessage {
		t.Fatalf("expected first output item to be the text message, got %#v", resp.Output[0].Type)
	}
	if resp.Output[1].Type == nil || *resp.Output[1].Type != ResponsesMessageTypeFunctionCall {
		t.Fatalf("expected second output item to be function_call, got %#v", resp.Output[1].Type)
	}
}

func TestToResponsesMessages_ToolResultBlocksUseResponsesInputTypes(t *testing.T) {
	// A chat tool message with array content must become a function_call_output whose
	// output blocks use the Responses spellings; OpenAI rejects "text" there with
	// "Invalid value: 'text'. Supported values are: 'input_text', ...".
	cm := ChatMessage{
		Role:            ChatMessageRoleTool,
		ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_1")},
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{
			{Type: ChatContentBlockTypeText, Text: Ptr("18C, light rain"), CacheControl: &CacheControl{Type: CacheControlTypeEphemeral}},
			{Type: ChatContentBlockTypeImage, ImageURLStruct: &ChatInputImage{URL: "https://example.com/radar.png"}},
			{Type: ChatContentBlockTypeFile, File: &ChatInputFile{FileURL: Ptr("s3://bucket/document.pdf"), Filename: Ptr("pack.pdf"), FileType: Ptr("application/pdf")}},
			{Type: ChatContentBlockTypeFile, File: &ChatInputFile{FileContent: json.RawMessage(`[{"type":"text","text":"Budget."}]`), Filename: Ptr("pack")}, Citations: &Citations{Enabled: Ptr(true)}},
		}},
	}
	want := []ResponsesMessageContentBlockType{ResponsesInputMessageContentBlockTypeText, ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockTypeFile}

	check := func(t *testing.T, name string, msg *ResponsesMessage) {
		if msg == nil || msg.Type == nil || *msg.Type != ResponsesMessageTypeFunctionCallOutput {
			t.Fatalf("%s: expected a function_call_output message, got %#v", name, msg)
		}
		out := msg.ResponsesToolMessage.Output
		if out == nil || out.ResponsesFunctionToolCallOutputBlocks == nil || len(out.ResponsesFunctionToolCallOutputBlocks) != len(want) {
			t.Fatalf("%s: expected 4 output blocks, got %#v", name, out)
		}
		for i, b := range out.ResponsesFunctionToolCallOutputBlocks {
			if b.Type != want[i] {
				t.Errorf("%s: output[%d].type = %q, want %q", name, i, b.Type, want[i])
			}
			if file := cm.Content.ContentBlocks[i].File; file != nil {
				expected := &ResponsesInputMessageContentBlockFile{FileData: file.FileData, FileURL: file.FileURL, FileContent: file.FileContent, Filename: file.Filename, FileType: file.FileType}
				if !reflect.DeepEqual(expected, b.ResponsesInputMessageContentBlockFile) {
					t.Errorf("%s: output[%d] lost file data: %+v", name, i, b.ResponsesInputMessageContentBlockFile)
				}
				if !reflect.DeepEqual(cm.Content.ContentBlocks[i].Citations, b.Citations) {
					t.Errorf("%s: output[%d] lost citation settings", name, i)
				}
			}
		}
		if out.ResponsesFunctionToolCallOutputBlocks[0].CacheControl == nil {
			t.Errorf("%s: cache_control on the tool result block must survive the conversion", name)
		}
	}

	check(t, "ToResponsesToolMessage", cm.ToResponsesToolMessage())
	msgs := cm.ToResponsesMessages()
	if len(msgs) != 1 {
		t.Fatalf("ToResponsesMessages: expected 1 message, got %d", len(msgs))
	}
	check(t, "ToResponsesMessages", &msgs[0])
}

func BenchmarkToResponsesMessagesToolFileURL(b *testing.B) {
	message := ChatMessage{
		Role: ChatMessageRoleTool, ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_document")},
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
			Type: ChatContentBlockTypeFile, File: &ChatInputFile{FileURL: Ptr("s3://bucket/document.pdf"), Filename: Ptr("pack.pdf")},
		}}},
	}
	b.ReportAllocs()
	for b.Loop() {
		message.ToResponsesMessages()
	}
}

// TestToResponsesToolMessage_MarksAFailedToolResult pins that a tool result the chat surface marks
// failed keeps that mark in the Responses format: status "incomplete", the signal ToResponsesMessages
// already writes and ToChatMessages reads back as is_error. MCP's Responses-format execute converts
// through ToResponsesToolMessage, which dropped it, so a failed call came back looking successful.
func TestToResponsesToolMessage_MarksAFailedToolResult(t *testing.T) {
	failed := ChatMessage{
		Role:            ChatMessageRoleTool,
		ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_1"), IsError: Ptr(true)},
		Content:         &ChatMessageContent{ContentStr: Ptr("upstream refused")},
	}
	msg := failed.ToResponsesToolMessage()
	if msg == nil || msg.Status == nil || *msg.Status != "incomplete" {
		t.Fatalf("expected status \"incomplete\" on a failed tool result, got %#v", msg)
	}
	if out := msg.ResponsesToolMessage.Output; out == nil || out.ResponsesToolCallOutputStr == nil || *out.ResponsesToolCallOutputStr != "upstream refused" {
		t.Fatalf("expected the error text to stay the output, got %#v", out)
	}
	if general := failed.ToResponsesMessages(); len(general) != 1 || general[0].Status == nil || *general[0].Status != *msg.Status {
		t.Fatalf("expected ToResponsesMessages to mark it the same way, got %#v", general)
	}
	back := ToChatMessages([]ResponsesMessage{*msg}, nil)
	if len(back) != 1 || back[0].ChatToolMessage == nil || back[0].ChatToolMessage.IsError == nil || !*back[0].ChatToolMessage.IsError {
		t.Fatalf("expected the mark to read back as is_error, got %#v", back)
	}

	succeeded := ChatMessage{
		Role:            ChatMessageRoleTool,
		ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_2")},
		Content:         &ChatMessageContent{ContentStr: Ptr("18C")},
	}
	if msg := succeeded.ToResponsesToolMessage(); msg.Status != nil {
		t.Fatalf("expected no status on a successful tool result, got %q", *msg.Status)
	}
}

func TestToResponsesRequest_EmptyToolContentKeepsOutput(t *testing.T) {
	// A tool that ran but printed nothing sends content "". OpenAI and Azure reject a
	// function_call_output without output: "Missing required parameter: 'input[N].output'".
	req := &BifrostChatRequest{
		Provider: OpenAI,
		Model:    "gpt-6-luna",
		Input: []ChatMessage{
			{Role: ChatMessageRoleUser, Content: &ChatMessageContent{ContentStr: Ptr("What is the weather in Berlin?")}},
			{Role: ChatMessageRoleAssistant, ChatAssistantMessage: &ChatAssistantMessage{ToolCalls: []ChatAssistantMessageToolCall{{
				ID: Ptr("call_1"), Type: Ptr("function"),
				Function: ChatAssistantMessageToolCallFunction{Name: Ptr("get_weather"), Arguments: `{"location":"Berlin"}`},
			}}}},
			{Role: ChatMessageRoleTool, ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_1")}, Content: &ChatMessageContent{ContentStr: Ptr("")}},
		},
	}

	input := req.ToResponsesRequest().Input
	if len(input) != 3 {
		t.Fatalf("expected 3 input items, got %d", len(input))
	}
	data, err := MarshalSorted(input[2])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), `"output":""`) {
		t.Fatalf(`function_call_output must carry "output":"", got %s`, data)
	}
}

func TestToResponsesMessages_EmitsReasoningMessageBeforeTextContent(t *testing.T) {
	reasoning := "Thinking about how to summarize."
	cm := &ChatMessage{
		Role: ChatMessageRoleAssistant,
		Content: &ChatMessageContent{
			ContentStr: Ptr("Here's the summary."),
		},
		ChatAssistantMessage: &ChatAssistantMessage{
			Reasoning: &reasoning,
		},
	}

	out := cm.ToResponsesMessages()
	if len(out) != 2 {
		t.Fatalf("expected 2 messages (reasoning + assistant text), got %d", len(out))
	}
	if out[0].Type == nil || *out[0].Type != ResponsesMessageTypeReasoning {
		t.Fatalf("expected first message to be reasoning, got %#v", out[0].Type)
	}
	if out[1].Type == nil || *out[1].Type != ResponsesMessageTypeMessage {
		t.Fatalf("expected second message to be a regular assistant message, got %#v", out[1].Type)
	}
}

// TestToChatRequest_PerMessageEffortForFallback: chat has no per-message effort, so the
// effort-only system item must not reach a chat provider as an empty system message, and the
// reply runs at the level in effect rather than the request-level one.
func TestToChatRequest_PerMessageEffortForFallback(t *testing.T) {
	var input []ResponsesMessage
	if err := json.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Review this diff."},
		{"type":"message","role":"system","content":[],"output_config":{"effort":"high"}}
	]`), &input); err != nil {
		t.Fatal(err)
	}
	req := &BifrostResponsesRequest{
		Input:  input,
		Params: &ResponsesParameters{Reasoning: &ResponsesParametersReasoning{Effort: Ptr("low")}},
	}

	chatReq := req.ToChatRequest()
	if len(chatReq.Input) != 1 || chatReq.Input[0].Role != ChatMessageRoleUser {
		raw, _ := json.Marshal(chatReq.Input)
		t.Fatalf("expected only the user message, got %s", raw)
	}
	if chatReq.Params == nil || chatReq.Params.Reasoning == nil || chatReq.Params.Reasoning.Effort == nil || *chatReq.Params.Reasoning.Effort != "high" {
		t.Fatalf("reasoning effort = %+v, want high", chatReq.Params)
	}
	if *req.Params.Reasoning.Effort != "low" || len(req.Input) != 2 {
		t.Fatal("caller's request was modified")
	}
}

func TestToChatRequest_FiltersUnsupportedResponsesToolsForFallback(t *testing.T) {
	validName := "valid_tool"
	invalidName := "  "
	req := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Tools: []ResponsesTool{
				{
					Type: ResponsesToolTypeFunction,
					Name: &validName,
					ResponsesToolFunction: &ResponsesToolFunction{
						Parameters: &ToolFunctionParameters{
							Type:       "object",
							Properties: &OrderedMap{},
						},
					},
				},
				{
					Type: ResponsesToolTypeFunction,
					Name: &invalidName,
				},
				{
					Type: ResponsesToolTypeMCP,
					Name: Ptr("mcp_tool"),
				},
				{
					Type: ResponsesToolTypeWebSearch,
					Name: Ptr("web_search"),
				},
			},
		},
	}

	chatReq := req.ToChatRequest()
	if chatReq == nil || chatReq.Params == nil {
		t.Fatal("expected non-nil chat request params")
	}
	if len(chatReq.Params.Tools) != 1 {
		t.Fatalf("expected 1 valid fallback tool, got %d", len(chatReq.Params.Tools))
	}
	if chatReq.Params.Tools[0].Type != ChatToolTypeFunction {
		t.Fatalf("expected tool type %q, got %q", ChatToolTypeFunction, chatReq.Params.Tools[0].Type)
	}
	if chatReq.Params.Tools[0].Function == nil || chatReq.Params.Tools[0].Function.Name != validName {
		t.Fatalf("expected function tool %q to be preserved", validName)
	}
}

func TestToChatRequest_DropsInvalidToolChoiceForFallback(t *testing.T) {
	validName := "valid_tool"
	invalidChoiceName := "missing_tool"
	req := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Tools: []ResponsesTool{
				{
					Type: ResponsesToolTypeFunction,
					Name: &validName,
				},
			},
			ToolChoice: &ResponsesToolChoice{
				ResponsesToolChoiceStruct: &ResponsesToolChoiceStruct{
					Type: ResponsesToolChoiceTypeFunction,
					Name: &invalidChoiceName,
				},
			},
		},
	}

	chatReq := req.ToChatRequest()
	if chatReq == nil || chatReq.Params == nil {
		t.Fatal("expected non-nil chat request params")
	}
	if chatReq.Params.ToolChoice != nil {
		t.Fatal("expected incompatible tool choice to be removed for fallback")
	}
}

func TestToChatRequest_AllNonFunctionToolsDropsToolsAndToolChoice(t *testing.T) {
	auto := string(ChatToolChoiceTypeAuto)
	req := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Tools: []ResponsesTool{
				{Type: ResponsesToolTypeMCP, Name: Ptr("mcp")},
				{Type: ResponsesToolTypeWebSearch, Name: Ptr("search")},
			},
			ToolChoice: &ResponsesToolChoice{
				ResponsesToolChoiceStr: &auto,
			},
		},
	}

	chatReq := req.ToChatRequest()
	if chatReq == nil || chatReq.Params == nil {
		t.Fatal("expected non-nil chat request params")
	}
	if chatReq.Params.Tools != nil {
		t.Fatalf("expected nil tools when all tools are unsupported, got %d", len(chatReq.Params.Tools))
	}
	if chatReq.Params.ToolChoice != nil {
		t.Fatal("expected tool choice to be dropped when no valid tools remain")
	}
}

func TestToChatRequest_DropsAllowedToolsAndCustomToolChoiceForFallback(t *testing.T) {
	validName := "valid_tool"
	tests := []ResponsesToolChoiceType{
		ResponsesToolChoiceTypeAllowedTools,
		ResponsesToolChoiceTypeCustom,
	}

	for _, choiceType := range tests {
		t.Run(string(choiceType), func(t *testing.T) {
			req := &BifrostResponsesRequest{
				Params: &ResponsesParameters{
					Tools: []ResponsesTool{
						{
							Type: ResponsesToolTypeFunction,
							Name: &validName,
						},
					},
					ToolChoice: &ResponsesToolChoice{
						ResponsesToolChoiceStruct: &ResponsesToolChoiceStruct{
							Type: choiceType,
						},
					},
				},
			}

			chatReq := req.ToChatRequest()
			if chatReq == nil || chatReq.Params == nil {
				t.Fatal("expected non-nil chat request params")
			}
			if chatReq.Params.ToolChoice != nil {
				t.Fatalf("expected %q tool choice to be dropped for fallback", choiceType)
			}
		})
	}
}

func TestToChatRequest_PreservesStringToolChoiceAutoAndNone(t *testing.T) {
	validName := "valid_tool"
	tests := []string{
		string(ChatToolChoiceTypeAuto),
		string(ChatToolChoiceTypeNone),
	}

	for _, choice := range tests {
		t.Run(choice, func(t *testing.T) {
			req := &BifrostResponsesRequest{
				Params: &ResponsesParameters{
					Tools: []ResponsesTool{
						{
							Type: ResponsesToolTypeFunction,
							Name: &validName,
						},
					},
					ToolChoice: &ResponsesToolChoice{
						ResponsesToolChoiceStr: &choice,
					},
				},
			}

			chatReq := req.ToChatRequest()
			if chatReq == nil || chatReq.Params == nil {
				t.Fatal("expected non-nil chat request params")
			}
			if chatReq.Params.ToolChoice == nil || chatReq.Params.ToolChoice.ChatToolChoiceStr == nil {
				t.Fatal("expected string tool choice to be preserved")
			}
			if *chatReq.Params.ToolChoice.ChatToolChoiceStr != choice {
				t.Fatalf("expected tool choice %q, got %q", choice, *chatReq.Params.ToolChoice.ChatToolChoiceStr)
			}
		})
	}
}

func TestToBifrostResponsesStreamResponse_PopulatesFinalDoneTextAndCompletedOutput(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	makeChunk := func(role *string, content *string, finishReason *string) *BifrostChatResponse {
		return &BifrostChatResponse{
			ID:    "chatcmpl-test",
			Model: "test-model",
			Choices: []BifrostResponseChoice{
				{
					FinishReason: finishReason,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{
							Role:    role,
							Content: content,
						},
					},
				},
			},
		}
	}

	role := string(ChatMessageRoleAssistant)
	part1 := "Hello"
	part2 := " world"
	stop := string(BifrostFinishReasonStop)

	var all []*BifrostResponsesStreamResponse
	all = append(all, makeChunk(&role, nil, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, makeChunk(nil, &part1, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, makeChunk(nil, &part2, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, makeChunk(nil, nil, &stop).ToBifrostResponsesStreamResponse(state)...)

	var outputTextDone *BifrostResponsesStreamResponse
	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt == nil {
			continue
		}
		if evt.Type == ResponsesStreamResponseTypeOutputTextDone {
			outputTextDone = evt
		}
		if evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
	}

	if outputTextDone == nil || outputTextDone.Text == nil {
		t.Fatal("expected response.output_text.done with text")
	}
	if *outputTextDone.Text != "Hello world" {
		t.Fatalf("expected output_text.done text %q, got %q", "Hello world", *outputTextDone.Text)
	}

	if completed == nil || completed.Response == nil || len(completed.Response.Output) != 1 {
		t.Fatal("expected response.completed with one output message")
	}
	msg := completed.Response.Output[0]
	if msg.Content == nil || len(msg.Content.ContentBlocks) == 0 || msg.Content.ContentBlocks[0].Text == nil {
		t.Fatal("expected completed output message to include text content block")
	}
	if *msg.Content.ContentBlocks[0].Text != "Hello world" {
		t.Fatalf("expected completed output text %q, got %q", "Hello world", *msg.Content.ContentBlocks[0].Text)
	}
}

func TestToBifrostResponsesStreamResponse_NilDeltaWithFinishReasonStillCompletes(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	role := string(ChatMessageRoleAssistant)
	part := "Hello"
	roleChunk := &BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{Role: &role}}},
		},
	}
	contentChunk := &BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{Content: &part}}},
		},
	}

	// Reproduces the real wire shape many OpenAI-compatible upstreams send on their
	// terminal chunk: {"choices":[{"delta":null,"finish_reason":"stop"}],"usage":{...}}
	var terminalChunk BifrostChatResponse
	terminalJSON := `{"id":"chatcmpl-test","model":"test-model","choices":[{"index":0,"delta":null,"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`
	if err := json.Unmarshal([]byte(terminalJSON), &terminalChunk); err != nil {
		t.Fatalf("failed to unmarshal terminal chunk fixture: %v", err)
	}

	var all []*BifrostResponsesStreamResponse
	all = append(all, roleChunk.ToBifrostResponsesStreamResponse(state)...)
	all = append(all, contentChunk.ToBifrostResponsesStreamResponse(state)...)
	all = append(all, terminalChunk.ToBifrostResponsesStreamResponse(state)...)

	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
	}

	if completed == nil {
		t.Fatal("expected a Completed event even though the terminal chunk had delta:null")
	}
	if completed.Response == nil || completed.Response.Usage == nil {
		t.Fatal("expected Completed event to carry usage")
	}
	if completed.Response.Usage.InputTokens != 5 || completed.Response.Usage.OutputTokens != 2 {
		t.Fatalf("unexpected usage: %+v", completed.Response.Usage)
	}
	if completed.Response.StopReason == nil || *completed.Response.StopReason != "stop" {
		t.Fatalf("expected stop_reason stop, got %+v", completed.Response.StopReason)
	}
}

func TestToBifrostResponsesStreamResponse_MissingDeltaKeyWithFinishReasonStillCompletes(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	role := string(ChatMessageRoleAssistant)
	part := "Hi"
	roleChunk := &BifrostChatResponse{
		ID:    "chatcmpl-test2",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{Role: &role}}},
		},
	}
	contentChunk := &BifrostChatResponse{
		ID:    "chatcmpl-test2",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{Content: &part}}},
		},
	}

	// Some upstreams omit the "delta" key entirely on the terminal chunk rather than
	// sending it as null, leaving ChatStreamResponseChoice itself nil after unmarshal.
	var terminalChunk BifrostChatResponse
	terminalJSON := `{"id":"chatcmpl-test2","model":"test-model","choices":[{"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	if err := json.Unmarshal([]byte(terminalJSON), &terminalChunk); err != nil {
		t.Fatalf("failed to unmarshal terminal chunk fixture: %v", err)
	}

	var all []*BifrostResponsesStreamResponse
	all = append(all, roleChunk.ToBifrostResponsesStreamResponse(state)...)
	all = append(all, contentChunk.ToBifrostResponsesStreamResponse(state)...)
	all = append(all, terminalChunk.ToBifrostResponsesStreamResponse(state)...)

	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
	}

	if completed == nil {
		t.Fatal("expected a Completed event even though the terminal chunk omitted the delta key")
	}
	if completed.Response == nil || completed.Response.Usage == nil {
		t.Fatal("expected Completed event to carry usage")
	}
}

func TestToBifrostResponsesResponse_MapsLengthToIncomplete(t *testing.T) {
	length := string(BifrostFinishReasonLength)
	resp := (&BifrostChatResponse{
		Choices: []BifrostResponseChoice{
			{FinishReason: &length},
		},
	}).ToBifrostResponsesResponse()

	if resp == nil || resp.Status == nil {
		t.Fatal("expected status to be set")
	}
	if *resp.Status != "incomplete" {
		t.Fatalf("expected status %q, got %q", "incomplete", *resp.Status)
	}
	if resp.IncompleteDetails == nil {
		t.Fatal("expected incomplete_details to be set")
	}
	if resp.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatalf("expected incomplete_details.reason %q, got %q", "max_output_tokens", resp.IncompleteDetails.Reason)
	}
	if resp.StopReason == nil || *resp.StopReason != length {
		t.Fatalf("expected stop_reason %q, got %v", length, resp.StopReason)
	}
}

func TestToBifrostResponsesResponse_MapsToolCallsToCompleted(t *testing.T) {
	toolCalls := string(BifrostFinishReasonToolCalls)
	resp := (&BifrostChatResponse{
		Choices: []BifrostResponseChoice{
			{FinishReason: &toolCalls},
		},
	}).ToBifrostResponsesResponse()

	if resp == nil || resp.Status == nil {
		t.Fatal("expected status to be set")
	}
	if *resp.Status != "completed" {
		t.Fatalf("expected status %q, got %q", "completed", *resp.Status)
	}
	if resp.IncompleteDetails != nil {
		t.Fatal("expected incomplete_details to be nil")
	}
	if resp.StopReason == nil || *resp.StopReason != toolCalls {
		t.Fatalf("expected stop_reason %q, got %v", toolCalls, resp.StopReason)
	}
}

func TestToBifrostResponsesResponse_PrioritizesLengthAcrossChoices(t *testing.T) {
	stop := string(BifrostFinishReasonStop)
	length := string(BifrostFinishReasonLength)
	resp := (&BifrostChatResponse{
		Choices: []BifrostResponseChoice{
			{FinishReason: &stop},
			{FinishReason: &length},
		},
	}).ToBifrostResponsesResponse()

	if resp == nil || resp.Status == nil {
		t.Fatal("expected status to be set")
	}
	if *resp.Status != "incomplete" {
		t.Fatalf("expected status %q, got %q", "incomplete", *resp.Status)
	}
	if resp.IncompleteDetails == nil || resp.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatal("expected max_output_tokens incomplete_details")
	}
}

func TestToBifrostResponsesResponse_UnknownFinishReasonLeavesStatusUnset(t *testing.T) {
	unknown := "some_unmapped_reason"
	resp := (&BifrostChatResponse{
		Choices: []BifrostResponseChoice{
			{FinishReason: &unknown},
		},
	}).ToBifrostResponsesResponse()

	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Status != nil {
		t.Fatalf("expected status to be nil, got %q", *resp.Status)
	}
	if resp.IncompleteDetails != nil {
		t.Fatal("expected incomplete_details to be nil")
	}
	if resp.StopReason != nil {
		t.Fatalf("expected stop_reason to be nil, got %q", *resp.StopReason)
	}
}

func TestToBifrostResponsesResponse_MapsContentFilterToIncomplete(t *testing.T) {
	for _, finish := range []string{"content_filter", "guardrail_intervened"} {
		t.Run(finish, func(t *testing.T) {
			fr := finish
			resp := (&BifrostChatResponse{
				Choices: []BifrostResponseChoice{
					{FinishReason: &fr},
				},
			}).ToBifrostResponsesResponse()

			if resp == nil {
				t.Fatal("expected non-nil response")
			}
			if resp.Status == nil || *resp.Status != ResponsesResponseStatusIncomplete {
				t.Fatalf("expected status %q, got %v", ResponsesResponseStatusIncomplete, resp.Status)
			}
			if resp.IncompleteDetails == nil || resp.IncompleteDetails.Reason != ResponsesResponseIncompleteReasonContentFilter {
				t.Fatalf("expected incomplete_details.reason %q, got %+v", ResponsesResponseIncompleteReasonContentFilter, resp.IncompleteDetails)
			}
			if resp.StopReason == nil || *resp.StopReason != finish {
				t.Fatalf("expected stop_reason %q, got %v", finish, resp.StopReason)
			}
		})
	}
}

func TestToBifrostResponsesStreamResponse_IncludesFunctionCallsInCompletedOutput(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	role := string(ChatMessageRoleAssistant)
	part1 := "Let me help"
	toolCallsFinish := string(BifrostFinishReasonToolCalls)
	funcName := "get_weather"
	toolCallID := "call_abc123"

	var all []*BifrostResponsesStreamResponse

	// Role chunk
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Role: &role,
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Text content chunk
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Content: &part1,
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Tool call chunk with function name
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						ToolCalls: []ChatAssistantMessageToolCall{
							{
								Index:    0,
								ID:       &toolCallID,
								Function: ChatAssistantMessageToolCallFunction{Name: &funcName, Arguments: `{"city":`},
							},
						},
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Tool call argument continuation
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						ToolCalls: []ChatAssistantMessageToolCall{
							{
								Index:    0,
								Function: ChatAssistantMessageToolCallFunction{Arguments: `"Paris"}`},
							},
						},
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Finish with tool_calls
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				FinishReason: &toolCallsFinish,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
	}

	if completed == nil || completed.Response == nil {
		t.Fatal("expected response.completed event")
	}
	if completed.Response.StopReason == nil || *completed.Response.StopReason != toolCallsFinish {
		t.Fatalf("expected completed stop_reason %q, got %v", toolCallsFinish, completed.Response.StopReason)
	}

	output := completed.Response.Output
	if len(output) < 2 {
		t.Fatalf("expected at least 2 output items (text + function_call), got %d", len(output))
	}

	var hasText, hasFunctionCall bool
	for _, item := range output {
		if item.Type != nil && *item.Type == ResponsesMessageTypeMessage {
			hasText = true
			if item.Content == nil || len(item.Content.ContentBlocks) == 0 || item.Content.ContentBlocks[0].Text == nil {
				t.Fatal("text message missing content")
			}
			if *item.Content.ContentBlocks[0].Text != "Let me help" {
				t.Fatalf("expected text %q, got %q", "Let me help", *item.Content.ContentBlocks[0].Text)
			}
		}
		if item.Type != nil && *item.Type == ResponsesMessageTypeFunctionCall {
			hasFunctionCall = true
			if item.ResponsesToolMessage == nil {
				t.Fatal("function_call item missing ResponsesToolMessage")
			}
			if item.Name == nil || *item.Name != "get_weather" {
				t.Fatalf("expected function name %q, got %v", "get_weather", item.Name)
			}
			if item.Arguments == nil || *item.Arguments != `{"city":"Paris"}` {
				t.Fatalf("expected arguments %q, got %v", `{"city":"Paris"}`, item.Arguments)
			}
			if item.CallID == nil || *item.CallID != toolCallID {
				t.Fatalf("expected call_id %q, got %v", toolCallID, item.CallID)
			}
		}
	}

	if !hasText {
		t.Fatal("expected text message in completed output")
	}
	if !hasFunctionCall {
		t.Fatal("expected function_call item in completed output")
	}
}

func TestToBifrostResponsesStreamResponse_ToolCallsOnlyInCompletedOutput(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	role := string(ChatMessageRoleAssistant)
	toolCallsFinish := string(BifrostFinishReasonToolCalls)
	funcName := "get_weather"
	toolCallID := "call_xyz789"

	var all []*BifrostResponsesStreamResponse

	// Role chunk
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Role: &role,
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Tool call chunk (no text content at all)
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						ToolCalls: []ChatAssistantMessageToolCall{
							{
								Index:    0,
								ID:       &toolCallID,
								Function: ChatAssistantMessageToolCallFunction{Name: &funcName, Arguments: `{"q":"test"}`},
							},
						},
					},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	// Finish with tool_calls
	all = append(all, (&BifrostChatResponse{
		ID:    "chatcmpl-test",
		Model: "test-model",
		Choices: []BifrostResponseChoice{
			{
				FinishReason: &toolCallsFinish,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{},
				},
			},
		},
	}).ToBifrostResponsesStreamResponse(state)...)

	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
	}

	if completed == nil || completed.Response == nil {
		t.Fatal("expected response.completed event")
	}

	output := completed.Response.Output
	if len(output) != 1 {
		t.Fatalf("expected 1 output item (function_call only), got %d", len(output))
	}

	item := output[0]
	if item.Type == nil || *item.Type != ResponsesMessageTypeFunctionCall {
		t.Fatal("expected function_call type")
	}
	if item.ResponsesToolMessage == nil {
		t.Fatal("function_call item missing ResponsesToolMessage")
	}
	if item.Name == nil || *item.Name != "get_weather" {
		t.Fatalf("expected function name %q, got %v", "get_weather", item.Name)
	}
	if item.Arguments == nil || *item.Arguments != `{"q":"test"}` {
		t.Fatalf("expected arguments %q, got %v", `{"q":"test"}`, item.Arguments)
	}
}

// TestToBifrostResponsesStreamResponse_ContentAfterToolStartNotEmittedPastDone pins the
// /v1/responses side of text -> tool_call -> text: once the tool call closes the text
// item (output_item.done), a trailing delta.content must not emit an output_text.delta
// on that finished item, and must not leak into the completed output text.
func TestToBifrostResponsesStreamResponse_ContentAfterToolStartNotEmittedPastDone(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	role := string(ChatMessageRoleAssistant)
	text := "Running it."
	newline := "\n"
	toolCallsFinish := string(BifrostFinishReasonToolCalls)
	funcName := "bash"
	toolCallID := "call_1"

	chunk := func(delta *ChatStreamResponseChoiceDelta, finish *string) *BifrostChatResponse {
		return &BifrostChatResponse{
			ID:    "chatcmpl-test",
			Model: "test-model",
			Choices: []BifrostResponseChoice{{
				FinishReason:             finish,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: delta},
			}},
		}
	}

	var all []*BifrostResponsesStreamResponse
	all = append(all, chunk(&ChatStreamResponseChoiceDelta{Role: &role, Content: &text}, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, chunk(&ChatStreamResponseChoiceDelta{ToolCalls: []ChatAssistantMessageToolCall{{
		Index: 0, ID: &toolCallID, Function: ChatAssistantMessageToolCallFunction{Name: &funcName, Arguments: `{"command":`},
	}}}, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, chunk(&ChatStreamResponseChoiceDelta{Content: &newline, ToolCalls: []ChatAssistantMessageToolCall{{
		Index: 0, Function: ChatAssistantMessageToolCallFunction{Arguments: `"echo hi"}`},
	}}}, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, chunk(&ChatStreamResponseChoiceDelta{}, &toolCallsFinish).ToBifrostResponsesStreamResponse(state)...)

	doneIndices := map[int]bool{}
	var completed *BifrostResponsesStreamResponse
	for _, evt := range all {
		switch evt.Type {
		case ResponsesStreamResponseTypeOutputItemDone:
			doneIndices[*evt.OutputIndex] = true
		case ResponsesStreamResponseTypeOutputTextDelta:
			if doneIndices[*evt.OutputIndex] {
				t.Fatalf("output_text.delta %q emitted for output_index %d after its output_item.done", *evt.Delta, *evt.OutputIndex)
			}
		case ResponsesStreamResponseTypeCompleted:
			completed = evt
		}
	}

	if completed == nil || completed.Response == nil {
		t.Fatal("expected response.completed event")
	}
	for _, item := range completed.Response.Output {
		if item.Type != nil && *item.Type == ResponsesMessageTypeMessage {
			if got := *item.Content.ContentBlocks[0].Text; got != text {
				t.Fatalf("completed text = %q, want %q", got, text)
			}
		}
		if item.Type != nil && *item.Type == ResponsesMessageTypeFunctionCall {
			if item.Arguments == nil || *item.Arguments != `{"command":"echo hi"}` {
				t.Fatalf("function_call arguments = %v, want %q", item.Arguments, `{"command":"echo hi"}`)
			}
		}
	}
}

func TestToBifrostResponsesStreamResponse_MapsLengthToIncompleteEvent(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	makeChunk := func(role *string, content *string, finishReason *string) *BifrostChatResponse {
		return &BifrostChatResponse{
			ID:    "chatcmpl-test",
			Model: "test-model",
			Choices: []BifrostResponseChoice{
				{
					FinishReason: finishReason,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{
							Role:    role,
							Content: content,
						},
					},
				},
			},
		}
	}

	role := string(ChatMessageRoleAssistant)
	part := "Hello"
	length := string(BifrostFinishReasonLength)

	var all []*BifrostResponsesStreamResponse
	all = append(all, makeChunk(&role, nil, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, makeChunk(nil, &part, nil).ToBifrostResponsesStreamResponse(state)...)
	all = append(all, makeChunk(nil, nil, &length).ToBifrostResponsesStreamResponse(state)...)

	var completed *BifrostResponsesStreamResponse
	var incomplete *BifrostResponsesStreamResponse
	for _, evt := range all {
		if evt == nil {
			continue
		}
		if evt.Type == ResponsesStreamResponseTypeCompleted {
			completed = evt
		}
		if evt.Type == ResponsesStreamResponseTypeIncomplete {
			incomplete = evt
		}
	}

	if completed != nil {
		t.Fatal("did not expect response.completed for finish_reason=length")
	}
	if incomplete == nil || incomplete.Response == nil {
		t.Fatal("expected response.incomplete with response payload")
	}
	if incomplete.Response.Status == nil || *incomplete.Response.Status != "incomplete" {
		t.Fatal("expected terminal response status to be incomplete")
	}
	if incomplete.Response.IncompleteDetails == nil || incomplete.Response.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatal("expected incomplete_details.reason to be max_output_tokens")
	}
	if incomplete.Response.StopReason == nil || *incomplete.Response.StopReason != length {
		t.Fatalf("expected stop_reason %q, got %v", length, incomplete.Response.StopReason)
	}
}

// ---------------------------------------------------------------------------
// response_format ↔ text.format conversion tests
// ---------------------------------------------------------------------------

func makeJSONSchemaResponseFormat(name, description string, strict bool, schema interface{}) interface{} {
	jsObj := map[string]interface{}{
		"name":   name,
		"strict": strict,
		"schema": schema,
	}
	if description != "" {
		jsObj["description"] = description
	}
	return map[string]interface{}{
		"type":        "json_schema",
		"json_schema": jsObj,
	}
}

func TestToResponsesRequest_ResponseFormat_JSONSchema(t *testing.T) {
	schema := map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{"name": map[string]interface{}{"type": "string"}},
		"required":   []interface{}{"name"},
	}
	rf := makeJSONSchemaResponseFormat("CityInfo", "City schema", true, schema)
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{ResponseFormat: &rf},
	}

	rr := chatReq.ToResponsesRequest()
	if rr.Params == nil || rr.Params.Text == nil || rr.Params.Text.Format == nil {
		t.Fatal("expected Text.Format to be set")
	}
	f := rr.Params.Text.Format
	if f.Type != "json_schema" {
		t.Fatalf("expected type json_schema, got %q", f.Type)
	}
	if f.Name == nil || *f.Name != "CityInfo" {
		t.Fatalf("expected Name=CityInfo, got %v", f.Name)
	}
	if f.Description == nil || *f.Description != "City schema" {
		t.Fatalf("expected Description='City schema', got %v", f.Description)
	}
	if f.Strict == nil || !*f.Strict {
		t.Fatal("expected Strict=true")
	}
	// JSONSchemaFromMap populates typed fields, not the raw Schema *any blob.
	if f.JSONSchema == nil {
		t.Fatal("expected JSONSchema to be set")
	}
	if f.JSONSchema.Type == nil || *f.JSONSchema.Type != "object" {
		t.Fatalf("expected JSONSchema.Type=object, got %v", f.JSONSchema.Type)
	}
	if f.JSONSchema.Properties == nil {
		t.Fatal("expected JSONSchema.Properties to be set")
	}
	if len(f.JSONSchema.Required) == 0 {
		t.Fatal("expected JSONSchema.Required to be set")
	}
}

func TestToResponsesRequest_ResponseFormat_JSONObject(t *testing.T) {
	rf := interface{}(map[string]interface{}{"type": "json_object"})
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{ResponseFormat: &rf},
	}

	rr := chatReq.ToResponsesRequest()
	if rr.Params == nil || rr.Params.Text == nil || rr.Params.Text.Format == nil {
		t.Fatal("expected Text.Format to be set")
	}
	if rr.Params.Text.Format.Type != "json_object" {
		t.Fatalf("expected type json_object, got %q", rr.Params.Text.Format.Type)
	}
}

func TestToResponsesRequest_ResponseFormat_Text(t *testing.T) {
	rf := interface{}(map[string]interface{}{"type": "text"})
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{ResponseFormat: &rf},
	}

	rr := chatReq.ToResponsesRequest()
	if rr.Params == nil || rr.Params.Text == nil || rr.Params.Text.Format == nil {
		t.Fatal("expected Text.Format to be set")
	}
	if rr.Params.Text.Format.Type != "text" {
		t.Fatalf("expected type text, got %q", rr.Params.Text.Format.Type)
	}
}

func TestToResponsesRequest_NoResponseFormat(t *testing.T) {
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{},
	}
	rr := chatReq.ToResponsesRequest()
	if rr.Params != nil && rr.Params.Text != nil && rr.Params.Text.Format != nil {
		t.Fatal("expected Text.Format to be nil when no response_format set")
	}
}

func TestToChatRequest_TextFormat_JSONSchema(t *testing.T) {
	// "type" before "required" is non-alphabetical on purpose: a regression to
	// sorted marshaling would reorder them and fail the exact-bytes assertion below.
	schema := NewOrderedMapFromPairs(
		KV("type", "object"),
		KV("required", []interface{}{"country"}),
	)
	rr := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Text: &ResponsesTextConfig{
				Format: &ResponsesTextConfigFormat{
					Type:        "json_schema",
					Name:        Ptr("CityInfo"),
					Description: Ptr("City schema"),
					Strict:      Ptr(true),
					JSONSchema:  &ResponsesTextConfigFormatJSONSchema{Schema: &JSONSchemaOrBool{SchemaMap: schema}},
				},
			},
		},
	}

	cr := rr.ToChatRequest()
	if cr.Params == nil || cr.Params.ResponseFormat == nil {
		t.Fatal("expected ResponseFormat to be set")
	}
	rfMap := responseFormatAsMap(t, cr.Params.ResponseFormat)
	if rfMap["type"] != "json_schema" {
		t.Fatalf("expected type json_schema, got %v", rfMap["type"])
	}
	jsObj := nestedMap(t, rfMap, "json_schema")
	if jsObj["name"] != "CityInfo" {
		t.Fatalf("expected name=CityInfo, got %v", jsObj["name"])
	}
	if jsObj["description"] != "City schema" {
		t.Fatalf("expected description='City schema', got %v", jsObj["description"])
	}
	if jsObj["strict"] != true {
		t.Fatalf("expected strict=true, got %v", jsObj["strict"])
	}
	if jsObj["schema"] == nil {
		t.Fatal("expected schema to be set")
	}
	schemaBytes, err := MarshalSorted(jsObj["schema"])
	if err != nil {
		t.Fatalf("failed to marshal schema: %v", err)
	}
	if want := `{"type":"object","required":["country"]}`; string(schemaBytes) != want {
		t.Fatalf("schema key order not preserved: want %s, got %s", want, string(schemaBytes))
	}
}

func TestToChatRequest_TextFormat_JSONObject(t *testing.T) {
	rr := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Text: &ResponsesTextConfig{
				Format: &ResponsesTextConfigFormat{Type: "json_object"},
			},
		},
	}

	cr := rr.ToChatRequest()
	if cr.Params == nil || cr.Params.ResponseFormat == nil {
		t.Fatal("expected ResponseFormat to be set")
	}
	rfMap := responseFormatAsMap(t, cr.Params.ResponseFormat)
	if rfMap["type"] != "json_object" {
		t.Fatalf("expected type json_object, got %v", rfMap["type"])
	}
	if _, hasJS := rfMap["json_schema"]; hasJS {
		t.Fatal("json_schema key should not be present for json_object type")
	}
}

func TestToChatRequest_NoTextFormat(t *testing.T) {
	rr := &BifrostResponsesRequest{
		Params: &ResponsesParameters{},
	}
	cr := rr.ToChatRequest()
	if cr.Params != nil && cr.Params.ResponseFormat != nil {
		t.Fatal("expected ResponseFormat to be nil when no text.format set")
	}
}

func TestResponseFormatRoundTrip_ChatToResponsesAndBack(t *testing.T) {
	schema := map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{"city": map[string]interface{}{"type": "string"}},
	}
	rf := makeJSONSchemaResponseFormat("CityInfo", "City schema", true, schema)
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{ResponseFormat: &rf},
	}

	// Chat → Responses → Chat
	rr := chatReq.ToResponsesRequest()
	cr := rr.ToChatRequest()

	if cr.Params == nil || cr.Params.ResponseFormat == nil {
		t.Fatal("expected ResponseFormat to survive round-trip")
	}
	rfMap := responseFormatAsMap(t, cr.Params.ResponseFormat)
	if rfMap["type"] != "json_schema" {
		t.Fatalf("type did not survive round-trip: got %v", rfMap["type"])
	}
	jsObj := nestedMap(t, rfMap, "json_schema")
	if jsObj["name"] != "CityInfo" {
		t.Fatalf("name did not survive round-trip: got %v", jsObj["name"])
	}
	if jsObj["description"] != "City schema" {
		t.Fatalf("description did not survive round-trip: got %v", jsObj["description"])
	}
	if jsObj["strict"] != true {
		t.Fatalf("strict did not survive round-trip: got %v", jsObj["strict"])
	}
}

// ---------------------------------------------------------------------------
// JSON wire-format tests (catch serialization bugs, not just struct values)
// ---------------------------------------------------------------------------

// TestToResponsesRequest_JSONSchema_NoDoubleNesting verifies that the json_schema
// body serializes as "schema": {...} and NOT "schema": {"schema": {...}}.
func TestToResponsesRequest_JSONSchema_NoDoubleNesting(t *testing.T) {
	schema := map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{"name": map[string]interface{}{"type": "string"}},
		"required":   []interface{}{"name"},
	}
	rf := makeJSONSchemaResponseFormat("CityInfo", "", true, schema)
	chatReq := &BifrostChatRequest{
		Params: &ChatParameters{ResponseFormat: &rf},
	}

	rr := chatReq.ToResponsesRequest()
	if rr.Params == nil || rr.Params.Text == nil || rr.Params.Text.Format == nil {
		t.Fatal("expected Text.Format to be set")
	}

	// Marshal to JSON and inspect the wire shape
	b, err := json.Marshal(rr.Params.Text.Format)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	var wire map[string]interface{}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	schemaVal, ok := wire["schema"]
	if !ok {
		t.Fatalf("expected 'schema' key in wire format, got: %s", string(b))
	}

	schemaMap, ok := schemaVal.(map[string]interface{})
	if !ok {
		t.Fatalf("expected schema to be an object, got: %T — wire: %s", schemaVal, string(b))
	}

	// Must NOT have a nested "schema" key (double-nesting bug)
	if _, nested := schemaMap["schema"]; nested {
		t.Fatalf("double-nested schema detected: wire=%s", string(b))
	}

	// Must have the actual schema fields at the top level
	if schemaMap["type"] != "object" {
		t.Fatalf("expected schema.type=object, wire=%s", string(b))
	}
}

// TestToChatRequest_TextFormat_TypedFields verifies that when a Responses API
// request has schema fields spread across the typed fields of
// ResponsesTextConfigFormatJSONSchema (Schema==nil), ToChatRequest still
// produces a valid response_format with a non-empty json_schema.schema body.
func TestToChatRequest_TextFormat_TypedFields(t *testing.T) {
	// "zip" before "age" is non-alphabetical on purpose: a regression to sorted
	// marshaling would reorder them and fail the exact-bytes assertion below.
	props := NewOrderedMapFromPairs(
		KV("zip", map[string]any{"type": "string"}),
		KV("age", map[string]any{"type": "integer"}),
	)
	rr := &BifrostResponsesRequest{
		Params: &ResponsesParameters{
			Text: &ResponsesTextConfig{
				Format: &ResponsesTextConfigFormat{
					Type:   "json_schema",
					Name:   Ptr("CityInfo"),
					Strict: Ptr(true),
					// Schema is nil — fields are spread across typed fields (direct client path)
					JSONSchema: &ResponsesTextConfigFormatJSONSchema{
						Type:       Ptr("object"),
						Properties: props,
						Required:   []string{"zip", "age"},
						// Schema is intentionally nil here
					},
				},
			},
		},
	}

	cr := rr.ToChatRequest()
	if cr.Params == nil || cr.Params.ResponseFormat == nil {
		t.Fatal("expected ResponseFormat to be set")
	}

	rfMap := responseFormatAsMap(t, cr.Params.ResponseFormat)

	jsObj := nestedMap(t, rfMap, "json_schema")

	// Schema body must be present and non-empty
	schemaVal, ok := jsObj["schema"]
	if !ok {
		t.Fatalf("schema body silently dropped: json_schema=%v", jsObj)
	}

	// The schema is handed back as an OrderedMap so the key order the client
	// declared survives the Responses -> Chat rewrite.
	schemaMap, ok := SafeExtractOrderedMap(schemaVal)
	if !ok {
		t.Fatalf("expected schema to be an ordered map, got %T", schemaVal)
	}
	if schemaType, _ := schemaMap.Get("type"); schemaType != "object" {
		t.Fatalf("expected schema.type=object, got %v", schemaType)
	}
	schemaProps, _ := schemaMap.Get("properties")
	propsBytes, err := MarshalSorted(schemaProps)
	if err != nil {
		t.Fatalf("failed to marshal properties: %v", err)
	}
	if want := `{"zip":{"type":"string"},"age":{"type":"integer"}}`; string(propsBytes) != want {
		t.Fatalf("properties key order not preserved: want %s, got %s", want, string(propsBytes))
	}
}

// streamChunk builds a single Chat streaming chunk for the reasoning/text ordering tests.
func streamChunk(id string, delta *ChatStreamResponseChoiceDelta, finishReason *string) *BifrostChatResponse {
	return &BifrostChatResponse{
		ID:    id,
		Model: "deepseek-reasoner",
		Choices: []BifrostResponseChoice{
			{
				Index:                    0,
				FinishReason:             finishReason,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: delta},
			},
		},
	}
}

// TestToBifrostResponsesStreamResponse_ReasoningOpensThinkingBlock reproduces the
// Claude Code "Content block not found" disconnect: a Chat-Completions reasoning
// model (reasoning_content first, then content) must yield a proper reasoning output
// item (added -> deltas carrying its ItemID -> done) BEFORE the text item, so the
// Anthropic reverse converter emits content_block_start type=thinking before any
// thinking delta. Previously reasoning only opened a text item and the reasoning
// delta had no ItemID, producing an orphan thinking block.
func TestToBifrostResponsesStreamResponse_ReasoningOpensThinkingBlock(t *testing.T) {
	state := AcquireChatToResponsesStreamState()
	defer ReleaseChatToResponsesStreamState(state)

	chunks := []*BifrostChatResponse{
		streamChunk("c1", &ChatStreamResponseChoiceDelta{Role: Ptr("assistant"), Reasoning: Ptr("")}, nil),
		streamChunk("c1", &ChatStreamResponseChoiceDelta{Reasoning: Ptr("The")}, nil),
		streamChunk("c1", &ChatStreamResponseChoiceDelta{Reasoning: Ptr(" user")}, nil),
		streamChunk("c1", &ChatStreamResponseChoiceDelta{Content: Ptr("Run ")}, nil),
		streamChunk("c1", &ChatStreamResponseChoiceDelta{Content: Ptr("tests")}, nil),
		streamChunk("c1", &ChatStreamResponseChoiceDelta{}, Ptr("stop")),
	}

	var events []*BifrostResponsesStreamResponse
	for _, c := range chunks {
		events = append(events, c.ToBifrostResponsesStreamResponse(state)...)
	}

	var reasoningItemID string
	reasoningOutputIndex, textOutputIndex := -1, -1
	reasoningAddedIdx, reasoningDoneIdx, textAddedIdx := -1, -1, -1
	firstReasoningDeltaIdx := -1

	for i, e := range events {
		switch e.Type {
		case ResponsesStreamResponseTypeOutputItemAdded:
			if e.Item != nil && e.Item.Type != nil && *e.Item.Type == ResponsesMessageTypeReasoning {
				if reasoningAddedIdx == -1 {
					reasoningAddedIdx = i
				}
				if e.Item.ID != nil {
					reasoningItemID = *e.Item.ID
				}
				if e.OutputIndex != nil {
					reasoningOutputIndex = *e.OutputIndex
				}
			}
			if e.Item != nil && e.Item.Type != nil && *e.Item.Type == ResponsesMessageTypeMessage {
				if textAddedIdx == -1 {
					textAddedIdx = i
				}
				if e.OutputIndex != nil {
					textOutputIndex = *e.OutputIndex
				}
			}
		case ResponsesStreamResponseTypeReasoningSummaryTextDelta:
			if firstReasoningDeltaIdx == -1 {
				firstReasoningDeltaIdx = i
			}
			if e.ItemID == nil || *e.ItemID == "" {
				t.Fatalf("reasoning delta at event %d has no ItemID (orphan thinking block)", i)
			}
			if e.ItemID != nil && *e.ItemID != reasoningItemID {
				t.Fatalf("reasoning delta ItemID %q != reasoning item ID %q", *e.ItemID, reasoningItemID)
			}
		case ResponsesStreamResponseTypeOutputItemDone:
			if e.Item != nil && e.Item.Type != nil && *e.Item.Type == ResponsesMessageTypeReasoning && reasoningDoneIdx == -1 {
				reasoningDoneIdx = i
			}
		}
	}

	if reasoningAddedIdx == -1 {
		t.Fatal("no reasoning output_item.added emitted")
	}
	if firstReasoningDeltaIdx == -1 {
		t.Fatal("no reasoning delta emitted")
	}
	if reasoningAddedIdx >= firstReasoningDeltaIdx {
		t.Fatalf("reasoning output_item.added (%d) must precede first reasoning delta (%d)", reasoningAddedIdx, firstReasoningDeltaIdx)
	}
	if reasoningDoneIdx == -1 {
		t.Fatal("no reasoning output_item.done emitted (thinking block never closed)")
	}
	if textAddedIdx == -1 {
		t.Fatal("no text output_item.added emitted")
	}
	if reasoningDoneIdx >= textAddedIdx {
		t.Fatalf("reasoning output_item.done (%d) must precede text output_item.added (%d)", reasoningDoneIdx, textAddedIdx)
	}
	if reasoningOutputIndex != 0 {
		t.Fatalf("reasoning output index = %d, want 0 (reasoning first)", reasoningOutputIndex)
	}
	if textOutputIndex <= reasoningOutputIndex {
		t.Fatalf("text output index %d must be greater than reasoning output index %d", textOutputIndex, reasoningOutputIndex)
	}
}

// responseFormatAsMap reads a converted chat response_format regardless of its
// representation. The Responses to Chat conversion emits raw JSON (the same
// representation the chat wire decode produces), so tests read it through the
// same accessor providers use rather than type-asserting a map.
func responseFormatAsMap(t *testing.T, responseFormat *interface{}) map[string]interface{} {
	t.Helper()
	om, ok := SafeExtractOrderedMap(*responseFormat)
	if !ok || om == nil {
		t.Fatalf("expected response_format to be readable as an object, got %T", *responseFormat)
	}
	return om.ToMap()
}

func nestedMap(t *testing.T, parent map[string]interface{}, key string) map[string]interface{} {
	t.Helper()
	om, ok := SafeExtractOrderedMap(parent[key])
	if !ok || om == nil {
		t.Fatalf("expected %q to be an object, got %T", key, parent[key])
	}
	return om.ToMap()
}

func responsesTextOutput(text string) []ResponsesMessage {
	return []ResponsesMessage{
		{
			Type: Ptr(ResponsesMessageTypeMessage),
			Role: Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeText, Text: &text},
				},
			},
		},
	}
}

func TestToBifrostChatResponse_MapsCompletedToStop(t *testing.T) {
	chatResp := (&BifrostResponsesResponse{
		Status: Ptr(ResponsesResponseStatusCompleted),
		Output: responsesTextOutput("ok"),
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) == 0 {
		t.Fatal("expected at least one choice")
	}
	if chatResp.Choices[0].FinishReason == nil {
		t.Fatal("expected finish_reason to be set")
	}
	if got := *chatResp.Choices[0].FinishReason; got != string(BifrostFinishReasonStop) {
		t.Fatalf("expected finish_reason %q, got %q", BifrostFinishReasonStop, got)
	}
}

func TestToBifrostChatResponse_MapsFunctionCallToToolCalls(t *testing.T) {
	chatResp := (&BifrostResponsesResponse{
		Status: Ptr(ResponsesResponseStatusCompleted),
		Output: []ResponsesMessage{
			{
				Type: Ptr(ResponsesMessageTypeFunctionCall),
				Role: Ptr(ResponsesInputMessageRoleAssistant),
				ResponsesToolMessage: &ResponsesToolMessage{
					CallID:    Ptr("call_1"),
					Name:      Ptr("search"),
					Arguments: Ptr(`{"q":"x"}`),
				},
			},
		},
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) == 0 {
		t.Fatal("expected at least one choice")
	}
	if chatResp.Choices[0].FinishReason == nil {
		t.Fatal("expected finish_reason to be set")
	}
	if got := *chatResp.Choices[0].FinishReason; got != string(BifrostFinishReasonToolCalls) {
		t.Fatalf("expected finish_reason %q, got %q", BifrostFinishReasonToolCalls, got)
	}
}

func TestToBifrostChatResponse_MapsIncompleteDetails(t *testing.T) {
	cases := map[string]string{
		ResponsesResponseIncompleteReasonMaxOutputTokens: string(BifrostFinishReasonLength),
		ResponsesResponseIncompleteReasonContentFilter:   "content_filter",
	}

	for reason, expected := range cases {
		t.Run(reason, func(t *testing.T) {
			chatResp := (&BifrostResponsesResponse{
				Status:            Ptr(ResponsesResponseStatusIncomplete),
				IncompleteDetails: &ResponsesResponseIncompleteDetails{Reason: reason},
				Output:            responsesTextOutput("partial"),
			}).ToBifrostChatResponse()

			if chatResp == nil || len(chatResp.Choices) == 0 {
				t.Fatal("expected at least one choice")
			}
			if chatResp.Choices[0].FinishReason == nil {
				t.Fatal("expected finish_reason to be set")
			}
			if got := *chatResp.Choices[0].FinishReason; got != expected {
				t.Fatalf("expected finish_reason %q, got %q", expected, got)
			}
		})
	}
}

func TestToBifrostChatResponse_PrefersExplicitStopReason(t *testing.T) {
	// A recognized stop_reason wins over the status-derived reason.
	chatResp := (&BifrostResponsesResponse{
		Status:     Ptr(ResponsesResponseStatusCompleted),
		StopReason: Ptr("guardrail_intervened"),
		Output:     responsesTextOutput("blocked"),
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) == 0 {
		t.Fatal("expected at least one choice")
	}
	if chatResp.Choices[0].FinishReason == nil || *chatResp.Choices[0].FinishReason != "guardrail_intervened" {
		t.Fatalf("expected finish_reason %q, got %v", "guardrail_intervened", chatResp.Choices[0].FinishReason)
	}
}

func TestToBifrostChatResponse_LeavesFinishReasonUnsetForNonTerminalState(t *testing.T) {
	for _, status := range []string{ResponsesResponseStatusInProgress, ResponsesResponseStatusQueued} {
		t.Run(status, func(t *testing.T) {
			// The stop_reason is deliberately set and recognized: an in-flight status
			// must outrank it, otherwise this test passes for the wrong reason.
			chatResp := (&BifrostResponsesResponse{
				Status:     Ptr(status),
				StopReason: Ptr(string(BifrostFinishReasonStop)),
				Output:     responsesTextOutput("partial"),
			}).ToBifrostChatResponse()

			if chatResp == nil || len(chatResp.Choices) == 0 {
				t.Fatal("expected at least one choice")
			}
			if chatResp.Choices[0].FinishReason != nil {
				t.Fatalf("expected finish_reason to be nil, got %q", *chatResp.Choices[0].FinishReason)
			}
		})
	}
}

// The served tier/speed/geo drive billing and are echoed to the client, so a
// chat request bridged to Responses (or a Responses request bridged to chat)
// must carry them across; pre-fix service_tier "fast" came back null.
func TestResponsesChatBridgeCarriesServedTier(t *testing.T) {
	tier := BifrostServiceTierFast
	speed, geo := "fast", "us"

	chat := (&BifrostResponsesResponse{
		Status:       Ptr(ResponsesResponseStatusCompleted),
		Output:       responsesTextOutput("ok"),
		ServiceTier:  &tier,
		Speed:        &speed,
		InferenceGeo: &geo,
	}).ToBifrostChatResponse()
	if chat.ServiceTier == nil || *chat.ServiceTier != tier {
		t.Fatalf("responses->chat dropped service_tier: %v", chat.ServiceTier)
	}
	if chat.Speed == nil || *chat.Speed != speed || chat.InferenceGeo == nil || *chat.InferenceGeo != geo {
		t.Fatalf("responses->chat dropped speed/inference_geo: %v %v", chat.Speed, chat.InferenceGeo)
	}

	back := (&BifrostChatResponse{ServiceTier: &tier, Speed: &speed, InferenceGeo: &geo}).ToBifrostResponsesResponse()
	if back.ServiceTier == nil || *back.ServiceTier != tier {
		t.Fatalf("chat->responses dropped service_tier: %v", back.ServiceTier)
	}
	if back.Speed == nil || *back.Speed != speed || back.InferenceGeo == nil || *back.InferenceGeo != geo {
		t.Fatalf("chat->responses dropped speed/inference_geo: %v %v", back.Speed, back.InferenceGeo)
	}

	chunk := (&BifrostResponsesStreamResponse{
		Type:     ResponsesStreamResponseTypeCompleted,
		Response: &BifrostResponsesResponse{Status: Ptr(ResponsesResponseStatusCompleted), ServiceTier: &tier, Speed: &speed, InferenceGeo: &geo},
	}).ToBifrostChatResponse()
	if chunk.ServiceTier == nil || *chunk.ServiceTier != tier {
		t.Fatalf("responses stream->chat chunk dropped service_tier: %v", chunk.ServiceTier)
	}
	if chunk.Speed == nil || *chunk.Speed != speed || chunk.InferenceGeo == nil || *chunk.InferenceGeo != geo {
		t.Fatalf("responses stream->chat chunk dropped speed/inference_geo: %v %v", chunk.Speed, chunk.InferenceGeo)
	}
}

// A chat stream served to a Responses client must carry the served tier/speed/geo onto
// the terminal response even when, as with OpenAI, they ride an earlier chunk and the
// finish chunk omits them; and a pooled state must not leak them into the next stream.
func TestChatStreamToResponsesStreamCarriesServedTier(t *testing.T) {
	tier := BifrostServiceTierFast
	speed, geo := "fast", "us"
	role := string(ChatMessageRoleAssistant)
	text := "ok"
	stop := string(BifrostFinishReasonStop)
	chunk := func(delta *ChatStreamResponseChoiceDelta, finish *string, served bool) *BifrostChatResponse {
		cr := &BifrostChatResponse{
			ID:    "chatcmpl-tier",
			Model: "gpt-6-astra",
			Choices: []BifrostResponseChoice{{
				FinishReason:             finish,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: delta},
			}},
		}
		if served {
			cr.ServiceTier, cr.Speed, cr.InferenceGeo = &tier, &speed, &geo
		}
		return cr
	}
	terminal := func(served bool) *BifrostResponsesResponse {
		state := AcquireChatToResponsesStreamState()
		defer ReleaseChatToResponsesStreamState(state)
		var events []*BifrostResponsesStreamResponse
		events = append(events, chunk(&ChatStreamResponseChoiceDelta{Role: &role}, nil, served).ToBifrostResponsesStreamResponse(state)...)
		events = append(events, chunk(&ChatStreamResponseChoiceDelta{Content: &text}, nil, served).ToBifrostResponsesStreamResponse(state)...)
		events = append(events, chunk(&ChatStreamResponseChoiceDelta{}, &stop, false).ToBifrostResponsesStreamResponse(state)...)
		for _, evt := range events {
			if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
				return evt.Response
			}
		}
		t.Fatal("no response.completed event")
		return nil
	}

	served := terminal(true)
	if served.ServiceTier == nil || *served.ServiceTier != tier {
		t.Fatalf("chat stream->responses completed dropped service_tier: %v", served.ServiceTier)
	}
	if served.Speed == nil || *served.Speed != speed || served.InferenceGeo == nil || *served.InferenceGeo != geo {
		t.Fatalf("chat stream->responses completed dropped speed/inference_geo: %v %v", served.Speed, served.InferenceGeo)
	}

	plain := terminal(false)
	if plain.ServiceTier != nil || plain.Speed != nil || plain.InferenceGeo != nil {
		t.Fatalf("pooled stream state leaked served metadata into the next stream: %v %v %v", plain.ServiceTier, plain.Speed, plain.InferenceGeo)
	}
}

func TestResponsesStreamToBifrostChatResponse_MapsIncompleteContentFilter(t *testing.T) {
	chunk := &BifrostResponsesStreamResponse{
		Type: ResponsesStreamResponseTypeIncomplete,
		Response: &BifrostResponsesResponse{
			Status:            Ptr(ResponsesResponseStatusIncomplete),
			IncompleteDetails: &ResponsesResponseIncompleteDetails{Reason: ResponsesResponseIncompleteReasonContentFilter},
		},
	}

	resp := chunk.ToBifrostChatResponse()
	if resp == nil || len(resp.Choices) == 0 {
		t.Fatal("expected at least one choice")
	}
	if resp.Choices[0].FinishReason == nil || *resp.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("expected finish_reason %q, got %v", "content_filter", resp.Choices[0].FinishReason)
	}
}

// Cohere never sets Status and Gemini sets it only on error, so a nil or "failed"
// status must still resolve through stop_reason rather than falling through to unset.
func TestToBifrostChatResponse_MapsStopReasonWithoutTerminalStatus(t *testing.T) {
	cases := []struct {
		name       string
		status     *string
		stopReason string
		expected   string
	}{
		{"nil status (cohere)", nil, string(BifrostFinishReasonStop), string(BifrostFinishReasonStop)},
		{"nil status tool calls", nil, string(BifrostFinishReasonToolCalls), string(BifrostFinishReasonToolCalls)},
		{"failed status (gemini safety)", Ptr(ResponsesResponseStatusFailed), "content_filter", "content_filter"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chatResp := (&BifrostResponsesResponse{
				Status:     tc.status,
				StopReason: Ptr(tc.stopReason),
				Output:     responsesTextOutput("hi"),
			}).ToBifrostChatResponse()

			if chatResp == nil || len(chatResp.Choices) == 0 {
				t.Fatal("expected at least one choice")
			}
			if chatResp.Choices[0].FinishReason == nil {
				t.Fatal("expected finish_reason to be set")
			}
			if got := *chatResp.Choices[0].FinishReason; got != tc.expected {
				t.Fatalf("expected finish_reason %q, got %q", tc.expected, got)
			}
		})
	}
}

// The Responses schema requires reasoning.summary to be an array. A nil slice marshals
// to null, which upstreams reject with "Invalid 'input': value did not match any
// expected variant" — breaking multi-turn tool loops that replay encrypted reasoning.
func TestToResponsesMessages_EncryptedReasoningMarshalsSummaryAsArray(t *testing.T) {
	encrypted := "rsn_abc123"
	cm := &ChatMessage{
		Role: ChatMessageRoleAssistant,
		ChatAssistantMessage: &ChatAssistantMessage{
			ReasoningDetails: []ChatReasoningDetails{
				{Index: 0, Type: BifrostReasoningDetailsTypeEncrypted, Data: &encrypted},
			},
		},
	}

	out := cm.ToResponsesMessages()
	if len(out) == 0 {
		t.Fatal("expected a reasoning message")
	}
	if out[0].Type == nil || *out[0].Type != ResponsesMessageTypeReasoning {
		t.Fatalf("expected a reasoning item, got %#v", out[0].Type)
	}
	if out[0].ResponsesReasoning == nil {
		t.Fatal("expected reasoning payload to be set")
	}
	if out[0].ResponsesReasoning.Summary == nil {
		t.Fatal("summary must be a non-nil slice so it marshals as [] rather than null")
	}

	encoded, err := json.Marshal(out[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"summary":[]`) {
		t.Fatalf(`expected "summary":[] in %s`, encoded)
	}
	if strings.Contains(string(encoded), `"summary":null`) {
		t.Fatalf("summary must never marshal as null: %s", encoded)
	}
}

// Every response family carrying a Usage must be reachable through
// NormalizedUsage, or be listed as a known exclusion. DecisionResponse was added
// to the logging plugin's switch but not here, so decision rows silently lost
// their token counts.
func TestNormalizedUsageCoversEveryUsageBearingFamily(t *testing.T) {
	handled := map[string]bool{}
	for _, name := range normalizedUsageFamilies {
		handled[name] = true
	}
	// Pre-existing gaps, present in the hand-rolled switch this replaced too.
	// Streams are accumulated into their non-stream family before they reach a
	// logging or span path; video has never been wired to either.
	knownExcluded := map[string]string{
		"SpeechStreamResponse":          "accumulated into SpeechResponse",
		"TranscriptionStreamResponse":   "accumulated into TranscriptionResponse",
		"ImageGenerationStreamResponse": "accumulated into ImageGenerationResponse",
		"VideoGenerationResponse":       "never wired to logging or spans",
	}

	rt := reflect.TypeOf(BifrostResponse{})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !strings.HasSuffix(f.Name, "Response") || f.Type.Kind() != reflect.Ptr {
			continue
		}
		inner := f.Type.Elem()
		if inner.Kind() != reflect.Struct {
			continue
		}
		if _, hasUsage := inner.FieldByName("Usage"); !hasUsage {
			continue
		}
		if handled[f.Name] {
			if _, excluded := knownExcluded[f.Name]; excluded {
				t.Errorf("%s is both handled and listed as excluded", f.Name)
			}
			continue
		}
		if _, excluded := knownExcluded[f.Name]; !excluded {
			t.Errorf("%s carries a Usage field but NormalizedUsage does not read it; "+
				"a request of that family would report zero tokens", f.Name)
		}
	}
	// A stale exclusion is drift too.
	for name := range knownExcluded {
		if _, ok := rt.FieldByName(name); !ok {
			t.Errorf("knownExcluded lists %s, which is no longer a BifrostResponse field", name)
		}
	}
}

// normalizedUsageFamilies lists what NormalizedUsage reads.
var normalizedUsageFamilies = []string{
	"TextCompletionResponse", "ChatResponse", "ResponsesResponse", "CompactionResponse",
	"EmbeddingResponse", "RerankResponse", "DecisionResponse", "TranscriptionResponse",
	"SpeechResponse", "ImageGenerationResponse", "PassthroughResponse",
}

// A provider may report total_tokens: 0 alongside real input/output counts.
// Speech derived the total in that case; transcription only did so when the
// pointer was nil, so it returned zero. Both now agree.
func TestNormalizedUsageDerivesTotalWhenReportedZero(t *testing.T) {
	i64 := func(v int) *int { return &v }

	for _, tc := range []struct {
		name      string
		resp      *BifrostResponse
		wantTotal int
	}{
		{
			"transcription, total reported zero",
			&BifrostResponse{TranscriptionResponse: &BifrostTranscriptionResponse{
				Usage: &TranscriptionUsage{InputTokens: i64(7), OutputTokens: i64(3), TotalTokens: i64(0)},
			}},
			10,
		},
		{
			"transcription, total nil",
			&BifrostResponse{TranscriptionResponse: &BifrostTranscriptionResponse{
				Usage: &TranscriptionUsage{InputTokens: i64(7), OutputTokens: i64(3)},
			}},
			10,
		},
		{
			"transcription, total reported and correct",
			&BifrostResponse{TranscriptionResponse: &BifrostTranscriptionResponse{
				Usage: &TranscriptionUsage{InputTokens: i64(7), OutputTokens: i64(3), TotalTokens: i64(10)},
			}},
			10,
		},
		{
			"transcription, provider total wins when non-zero",
			&BifrostResponse{TranscriptionResponse: &BifrostTranscriptionResponse{
				Usage: &TranscriptionUsage{InputTokens: i64(7), OutputTokens: i64(3), TotalTokens: i64(99)},
			}},
			99,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.resp.NormalizedUsage()
			if u == nil {
				t.Fatal("NormalizedUsage returned nil")
			}
			if u.TotalTokens != tc.wantTotal {
				t.Errorf("TotalTokens = %d, want %d", u.TotalTokens, tc.wantTotal)
			}
		})
	}
}

// reasoning.type must survive the chat<->responses conversion used when a
// provider only implements one of the two APIs.
func TestReasoningTypeSurvivesChatResponsesConversion(t *testing.T) {
	chat := &BifrostChatRequest{
		Model:  "claude-sonnet-5-5",
		Params: &ChatParameters{Reasoning: &ChatReasoning{Type: Ptr("between_tools")}},
	}
	responses := chat.ToResponsesRequest()
	if responses.Params == nil || responses.Params.Reasoning == nil || responses.Params.Reasoning.Type == nil ||
		*responses.Params.Reasoning.Type != "between_tools" {
		t.Fatalf("chat->responses dropped reasoning.type: %+v", responses.Params)
	}
	back := responses.ToChatRequest()
	if back.Params == nil || back.Params.Reasoning == nil || back.Params.Reasoning.Type == nil ||
		*back.Params.Reasoning.Type != "between_tools" {
		t.Fatalf("responses->chat dropped reasoning.type: %+v", back.Params)
	}
}

// reasoning.mode must survive the chat<->responses conversion: a chat request that
// sets it is served by the Responses API, and a mode-only reasoning object must not
// be dropped by the "anything set?" guard.
func TestReasoningModeSurvivesChatResponsesConversion(t *testing.T) {
	chat := &BifrostChatRequest{
		Model:  "gpt-6-luna",
		Params: &ChatParameters{Reasoning: &ChatReasoning{Mode: Ptr("pro")}},
	}
	responses := chat.ToResponsesRequest()
	if responses.Params == nil || responses.Params.Reasoning == nil || responses.Params.Reasoning.Mode == nil ||
		*responses.Params.Reasoning.Mode != "pro" {
		t.Fatalf("chat->responses dropped reasoning.mode: %+v", responses.Params)
	}
	back := responses.ToChatRequest()
	if back.Params == nil || back.Params.Reasoning == nil || back.Params.Reasoning.Mode == nil ||
		*back.Params.Reasoning.Mode != "pro" {
		t.Fatalf("responses->chat dropped reasoning.mode: %+v", back.Params)
	}
}

// reasoning.block_binding must survive the chat<->responses conversion, also when it is the
// only reasoning field set.
func TestReasoningBlockBindingSurvivesChatResponsesConversion(t *testing.T) {
	chat := &BifrostChatRequest{
		Model:  "claude-sonnet-5-5",
		Params: &ChatParameters{Reasoning: &ChatReasoning{BlockBinding: &ReasoningBlockBinding{PrefixMismatchBehavior: Ptr("drop_block")}}},
	}
	responses := chat.ToResponsesRequest()
	if responses.Params == nil || responses.Params.Reasoning == nil || responses.Params.Reasoning.BlockBinding == nil ||
		responses.Params.Reasoning.BlockBinding.PrefixMismatchBehavior == nil || *responses.Params.Reasoning.BlockBinding.PrefixMismatchBehavior != "drop_block" {
		t.Fatalf("chat->responses dropped reasoning.block_binding: %+v", responses.Params)
	}
	back := responses.ToChatRequest()
	if back.Params == nil || back.Params.Reasoning == nil || back.Params.Reasoning.BlockBinding == nil ||
		back.Params.Reasoning.BlockBinding.PrefixMismatchBehavior == nil || *back.Params.Reasoning.BlockBinding.PrefixMismatchBehavior != "drop_block" {
		t.Fatalf("responses->chat dropped reasoning.block_binding: %+v", back.Params)
	}
}

// TestGuardContentMarkerSurvivesChatResponsesMux: the Bedrock guard marker crosses the
// chat <-> responses bridge in both directions, like cache_control does.
func TestGuardContentMarkerSurvivesChatResponsesMux(t *testing.T) {
	marker := &GuardContent{Qualifiers: []string{"query"}}
	chat := ChatMessage{
		Role: ChatMessageRoleUser,
		Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{
			{Type: ChatContentBlockTypeText, Text: Ptr("context")},
			{Type: ChatContentBlockTypeText, Text: Ptr("question"), GuardContent: marker},
		}},
	}
	responses := chat.ToResponsesMessages()
	if len(responses) != 1 || responses[0].Content == nil || len(responses[0].Content.ContentBlocks) != 2 {
		t.Fatalf("unexpected responses shape: %+v", responses)
	}
	if responses[0].Content.ContentBlocks[0].GuardContent != nil {
		t.Error("unmarked block gained a guard marker")
	}
	if responses[0].Content.ContentBlocks[1].GuardContent != marker {
		t.Fatal("guard marker dropped on chat -> responses")
	}

	back := ToChatMessages(responses, nil)
	if len(back) != 1 || back[0].Content == nil || len(back[0].Content.ContentBlocks) != 2 {
		t.Fatalf("unexpected chat shape: %+v", back)
	}
	if back[0].Content.ContentBlocks[1].GuardContent != marker {
		t.Fatal("guard marker dropped on responses -> chat")
	}
}

// OpenAI pairs a reasoning item's id with its encrypted_content, and rejects a
// replay whose id does not match the token. The chat shape must therefore carry
// the id out on reasoning_details and hand the same id back when it is replayed.
func TestReasoningItemIDSurvivesChatRoundTrip(t *testing.T) {
	encrypted := "gAAAA-encrypted-token"
	items := []ResponsesMessage{
		{
			ID:   Ptr("rs_openai_original"),
			Type: Ptr(ResponsesMessageTypeReasoning),
			ResponsesReasoning: &ResponsesReasoning{
				Summary:          []ResponsesReasoningSummary{{Type: ResponsesReasoningContentBlockTypeSummaryText, Text: "thought about it"}},
				EncryptedContent: &encrypted,
			},
		},
		{
			Role:    Ptr(ResponsesInputMessageRoleAssistant),
			Content: &ResponsesMessageContent{ContentStr: Ptr("answer")},
		},
	}

	chat := ToChatMessages(items, nil)
	var assistant *ChatMessage
	for i := range chat {
		if chat[i].Role == ChatMessageRoleAssistant && chat[i].ChatAssistantMessage != nil {
			assistant = &chat[i]
		}
	}
	if assistant == nil || len(assistant.ChatAssistantMessage.ReasoningDetails) == 0 {
		t.Fatalf("expected reasoning_details on the assistant message, got %#v", chat)
	}
	for _, d := range assistant.ChatAssistantMessage.ReasoningDetails {
		if d.ID == nil || *d.ID != "rs_openai_original" {
			t.Fatalf("reasoning_details[%d] (%s) lost the reasoning item id: %#v", d.Index, d.Type, d.ID)
		}
	}

	replayed := assistant.ToResponsesMessages()
	if len(replayed) == 0 || replayed[0].Type == nil || *replayed[0].Type != ResponsesMessageTypeReasoning {
		t.Fatalf("expected a reasoning item first, got %#v", replayed)
	}
	if replayed[0].ID == nil || *replayed[0].ID != "rs_openai_original" {
		t.Fatalf("replay minted a new id instead of reusing the original: %#v", replayed[0].ID)
	}

	t.Run("no recorded id still mints a fresh rs_ id", func(t *testing.T) {
		cm := &ChatMessage{
			Role: ChatMessageRoleAssistant,
			ChatAssistantMessage: &ChatAssistantMessage{
				ReasoningDetails: []ChatReasoningDetails{{Index: 0, Type: BifrostReasoningDetailsTypeEncrypted, Data: &encrypted}},
			},
		}
		out := cm.ToResponsesMessages()
		if len(out) == 0 || out[0].ID == nil || !strings.HasPrefix(*out[0].ID, "rs_") || len(*out[0].ID) <= len("rs_") {
			t.Fatalf("expected a freshly minted rs_ id, got %#v", out)
		}
	})

	t.Run("the encrypted detail's id wins when several reasoning items merge", func(t *testing.T) {
		cm := &ChatMessage{
			Role: ChatMessageRoleAssistant,
			ChatAssistantMessage: &ChatAssistantMessage{
				ReasoningDetails: []ChatReasoningDetails{
					{ID: Ptr("rs_summary_only"), Index: 0, Type: BifrostReasoningDetailsTypeSummary, Summary: Ptr("s")},
					{ID: Ptr("rs_with_token"), Index: 1, Type: BifrostReasoningDetailsTypeEncrypted, Data: &encrypted},
				},
			},
		}
		out := cm.ToResponsesMessages()
		if len(out) == 0 || out[0].ID == nil || *out[0].ID != "rs_with_token" {
			t.Fatalf("expected the id paired with the encrypted token, got %#v", out[0].ID)
		}
	})
}

// The id sent with a reasoning item must be the one its encrypted token was issued with. When the
// token's own detail carries no id, borrowing another detail's id would pair the token with an id it
// was never issued with (OpenAI rejects that), so a fresh id is minted instead.
func TestReasoningIDIsTakenFromTheEncryptedDetailThatIsEmitted(t *testing.T) {
	tokenA, tokenB := "token-A", "token-B"
	replay := func(details ...ChatReasoningDetails) ResponsesMessage {
		t.Helper()
		out := (&ChatMessage{Role: ChatMessageRoleAssistant, ChatAssistantMessage: &ChatAssistantMessage{ReasoningDetails: details}}).ToResponsesMessages()
		if len(out) == 0 || out[0].Type == nil || *out[0].Type != ResponsesMessageTypeReasoning {
			t.Fatalf("expected a reasoning item first, got %#v", out)
		}
		return out[0]
	}

	t.Run("an encrypted detail without an id does not borrow a neighbour's id", func(t *testing.T) {
		item := replay(
			ChatReasoningDetails{ID: Ptr("rs_summary_only"), Index: 0, Type: BifrostReasoningDetailsTypeSummary, Summary: Ptr("s")},
			ChatReasoningDetails{Index: 1, Type: BifrostReasoningDetailsTypeEncrypted, Data: &tokenA},
		)
		if item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil || *item.ResponsesReasoning.EncryptedContent != tokenA {
			t.Fatalf("the encrypted token must still be replayed, got %#v", item.ResponsesReasoning)
		}
		if item.ID == nil || *item.ID == "rs_summary_only" {
			t.Fatalf("the token was paired with an unrelated id: %#v", item.ID)
		}
		if !strings.HasPrefix(*item.ID, "rs_") || len(*item.ID) <= len("rs_") {
			t.Fatalf("expected a freshly minted rs_ id, got %q", *item.ID)
		}
	})

	t.Run("with two encrypted details the one whose token is emitted decides the id", func(t *testing.T) {
		item := replay(
			ChatReasoningDetails{ID: Ptr("rs_a"), Index: 0, Type: BifrostReasoningDetailsTypeEncrypted, Data: &tokenA},
			ChatReasoningDetails{ID: Ptr("rs_b"), Index: 1, Type: BifrostReasoningDetailsTypeEncrypted, Data: &tokenB},
		)
		if item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil || *item.ResponsesReasoning.EncryptedContent != tokenB {
			t.Fatalf("expected the last token to be emitted, got %#v", item.ResponsesReasoning)
		}
		if item.ID == nil || *item.ID != "rs_b" {
			t.Fatalf("expected the id paired with the emitted token (rs_b), got %#v", item.ID)
		}
	})

	t.Run("with no token to pair, the first recorded id is kept", func(t *testing.T) {
		item := replay(
			ChatReasoningDetails{ID: Ptr("rs_summary_only"), Index: 0, Type: BifrostReasoningDetailsTypeSummary, Summary: Ptr("s")},
			ChatReasoningDetails{ID: Ptr("rs_later"), Index: 1, Type: BifrostReasoningDetailsTypeSummary, Summary: Ptr("t")},
		)
		if item.ID == nil || *item.ID != "rs_summary_only" {
			t.Fatalf("expected the first recorded id, got %#v", item.ID)
		}
	})
}

// reasoning.summary sent on a chat request must reach the Responses request the
// mux builds, including when it is the only reasoning field set.
func TestReasoningSummarySurvivesChatResponsesConversion(t *testing.T) {
	for body, want := range map[string]string{
		`{"reasoning":{"summary":"auto"}}`:                     "auto",
		`{"reasoning":{"effort":"high","summary":"detailed"}}`: "detailed",
	} {
		var params ChatParameters
		if err := Unmarshal([]byte(body), &params); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		chat := &BifrostChatRequest{Model: "gpt-6-astra", Params: &params}
		responses := chat.ToResponsesRequest()
		if responses.Params == nil || responses.Params.Reasoning == nil || responses.Params.Reasoning.Summary == nil {
			t.Fatalf("%s: chat->responses dropped reasoning.summary: %+v", body, responses.Params)
		}
		if *responses.Params.Reasoning.Summary != want {
			t.Fatalf("%s: summary = %q, want %q", body, *responses.Params.Reasoning.Summary, want)
		}
		back := responses.ToChatRequest().ToResponsesRequest()
		if back.Params == nil || back.Params.Reasoning == nil || back.Params.Reasoning.Summary == nil ||
			*back.Params.Reasoning.Summary != want {
			t.Fatalf("%s: responses->chat dropped reasoning.summary: %+v", body, back.Params)
		}
	}
}

// TestToChatMessages_DropsToolChangeBlocks: Responses-to-Chat is the fallback that
// OpenAI-compatible providers (Groq, Nebius, ...) take. Chat has no tool_addition /
// tool_removal content part, so the blocks are dropped: text siblings stay, a system message
// left with nothing is skipped rather than sent as an empty content array.
func TestToChatMessages_DropsToolChangeBlocks(t *testing.T) {
	removal := &ResponsesToolChangeTarget{Type: ResponsesToolChangeTargetTypeToolReference, Name: Ptr("get_weather")}
	chat := ToChatMessages([]ResponsesMessage{
		{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("What's the weather in Paris?")}},
		{Role: Ptr(ResponsesInputMessageRoleSystem), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
			{Type: ResponsesInputMessageContentBlockTypeToolRemoval, ToolChange: removal},
			{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("Weather lookups are disabled.")},
		}}},
		{Role: Ptr(ResponsesInputMessageRoleSystem), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
			{Type: ResponsesInputMessageContentBlockTypeToolRemoval, ToolChange: removal},
		}}},
	}, nil)
	if len(chat) != 2 {
		t.Fatalf("chat messages = %d, want 2 (the tool-change-only system message must be dropped): %+v", len(chat), chat)
	}
	sys := chat[1]
	if sys.Role != ChatMessageRoleSystem || sys.Content == nil {
		t.Fatalf("chat[1] = %+v, want the system message with content", sys)
	}
	var blocks []ChatContentBlock
	if sys.Content.ContentBlocks != nil {
		blocks = sys.Content.ContentBlocks
	}
	for _, b := range blocks {
		if string(b.Type) == string(ResponsesInputMessageContentBlockTypeToolRemoval) || string(b.Type) == string(ResponsesInputMessageContentBlockTypeToolAddition) {
			t.Fatalf("tool-change block forwarded as an unknown chat content part: %+v", blocks)
		}
	}
	if sys.Content.ContentStr != nil {
		if *sys.Content.ContentStr != "Weather lookups are disabled." {
			t.Errorf("system text = %q, want the text sibling", *sys.Content.ContentStr)
		}
	} else if len(blocks) != 1 || blocks[0].Text == nil || *blocks[0].Text != "Weather lookups are disabled." {
		t.Errorf("system content = %+v, want only the text sibling", blocks)
	}
}

// TestToChatMessages_DropsConfigurationUpdateItem pins #8616 on the Responses->Chat fallback:
// Chat Completions has no mid-conversation effort item, so a configuration_update must be
// dropped rather than emitted as a roleless, contentless chat message.
func TestToChatMessages_DropsConfigurationUpdateItem(t *testing.T) {
	var input []ResponsesMessage
	if err := Unmarshal([]byte(`[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"Say hi."}]`), &input); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}

	got := ToChatMessages(input, nil)
	if len(got) != 1 {
		t.Fatalf("expected only the user message, got %d messages: %+v", len(got), got)
	}
	if got[0].Role != ChatMessageRoleUser {
		t.Fatalf("expected the surviving message to be the user turn, got role %q", got[0].Role)
	}
}

// TestToChatMessages_DropsMCPCallItems pins #9721 on the Responses->Chat fallback: the
// mcp_call items an Anthropic mcp_tool_use / mcp_tool_result block becomes have no chat
// equivalent and no role, so they must be dropped rather than emitted as roleless messages.
func TestToChatMessages_DropsMCPCallItems(t *testing.T) {
	var input []ResponsesMessage
	if err := Unmarshal([]byte(`[
		{"role":"user","content":"look"},
		{"type":"mcp_call","id":"call_1","name":"analyze_image","arguments":"{}","server_label":"4_5v_mcp"},
		{"type":"mcp_call","status":"completed","call_id":"call_1","output":"a red pixel"},
		{"role":"user","content":"reply OK"}
	]`), &input); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}

	got := ToChatMessages(input, nil)
	if len(got) != 2 {
		t.Fatalf("expected only the two user messages, got %d messages: %+v", len(got), got)
	}
	for i, msg := range got {
		if msg.Role != ChatMessageRoleUser {
			t.Fatalf("chat[%d] role = %q, want %q", i, msg.Role, ChatMessageRoleUser)
		}
	}
}

// TestToChatMessages_DropsRolelessItemsWithoutChatEquivalent pins the rest of the #9721
// class: every typed Responses item that Chat Completions cannot express (MCP siblings,
// server-tool calls, item references) is dropped instead of becoming a roleless message,
// while the roleless items the converter does render (function_call / _output) survive.
func TestToChatMessages_DropsRolelessItemsWithoutChatEquivalent(t *testing.T) {
	var input []ResponsesMessage
	if err := Unmarshal([]byte(`[
		{"role":"user","content":"look"},
		{"type":"mcp_list_tools","id":"lt_1","server_label":"docs"},
		{"type":"mcp_approval_request","id":"ar_1","name":"search","arguments":"{}","server_label":"docs"},
		{"type":"mcp_approval_response","approval_request_id":"ar_1","approve":true},
		{"type":"web_search_call","id":"ws_1","status":"completed"},
		{"type":"code_interpreter_call","id":"ci_1","status":"completed"},
		{"type":"item_reference","id":"msg_prev"},
		{"type":"function_call","call_id":"fc_1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"fc_1","output":"ok"},
		{"role":"user","content":"reply OK"}
	]`), &input); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}

	got := ToChatMessages(input, nil)
	wantRoles := []ChatMessageRole{ChatMessageRoleUser, ChatMessageRoleAssistant, ChatMessageRoleTool, ChatMessageRoleUser}
	if len(got) != len(wantRoles) {
		t.Fatalf("expected %d messages, got %d: %+v", len(wantRoles), len(got), got)
	}
	for i, msg := range got {
		if msg.Role != wantRoles[i] {
			t.Fatalf("chat[%d] role = %q, want %q", i, msg.Role, wantRoles[i])
		}
	}
	if got[1].ChatAssistantMessage == nil || len(got[1].ChatAssistantMessage.ToolCalls) != 1 {
		t.Fatalf("chat[1] should carry the function_call as one tool call: %+v", got[1])
	}
}

func TestUsageConvertersKeepIterations(t *testing.T) {
	pass := ResponsesResponseUsage{Type: Ptr("advisor_message"), Model: Ptr("claude-opus-4-8"), InputTokens: 2000, OutputTokens: 900}
	responses := &ResponsesResponseUsage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11, Iterations: []ResponsesResponseUsage{pass}}

	llm := responses.ToBifrostLLMUsage()
	if len(llm.Iterations) != 1 || llm.Iterations[0].InputTokens != 2000 {
		t.Fatalf("ToBifrostLLMUsage Iterations = %+v, want the advisor pass", llm.Iterations)
	}
	back := llm.ToResponsesResponseUsage()
	if len(back.Iterations) != 1 || back.Iterations[0].Model == nil || *back.Iterations[0].Model != "claude-opus-4-8" {
		t.Fatalf("ToResponsesResponseUsage Iterations = %+v, want the advisor pass", back.Iterations)
	}
	back.Iterations[0].InputTokens = 999
	if responses.Iterations[0].InputTokens != 2000 || llm.Iterations[0].InputTokens != 2000 {
		t.Fatal("converted Iterations alias the source")
	}
}

// TestChatToResponsesKeepsPromptCacheBreakpoint guards the caller's prompt-caching intent across the
// chat -> Responses conversion. A message block's prompt_cache_breakpoint was not copied, so a chat
// request the compat plugin routes to Responses (openai/gpt-5.6-sol, whose datasheet disables
// reasoning with tool calls on chat) reached OpenAI with its explicit 12h breakpoint gone and was
// cached at the default TTL. The single-block system message is the shape the provider harness sends.
func TestChatToResponsesKeepsPromptCacheBreakpoint(t *testing.T) {
	breakpoint := &PromptCacheBreakpoint{Mode: Ptr("explicit"), TTL: Ptr("12h")}
	img := &ChatInputImage{URL: "https://example.com/a.png"}
	for _, tc := range []struct {
		name   string
		role   ChatMessageRole
		blocks []ChatContentBlock
	}{
		{"system single text block", ChatMessageRoleSystem, []ChatContentBlock{
			{Type: ChatContentBlockTypeText, Text: Ptr("manual"), PromptCacheBreakpoint: breakpoint},
		}},
		{"user text and image", ChatMessageRoleUser, []ChatContentBlock{
			{Type: ChatContentBlockTypeText, Text: Ptr("manual"), PromptCacheBreakpoint: breakpoint},
			{Type: ChatContentBlockTypeImage, ImageURLStruct: img, PromptCacheBreakpoint: breakpoint},
		}},
		{"unmarked block stays unmarked", ChatMessageRoleUser, []ChatContentBlock{
			{Type: ChatContentBlockTypeText, Text: Ptr("plain")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := ChatMessage{Role: tc.role, Content: &ChatMessageContent{ContentBlocks: tc.blocks}}
			out := msg.ToResponsesMessages()
			if len(out) != 1 || out[0].Content == nil || len(out[0].Content.ContentBlocks) != len(tc.blocks) {
				t.Fatalf("unexpected conversion %+v", out)
			}
			for j, block := range out[0].Content.ContentBlocks {
				if !reflect.DeepEqual(block.PromptCacheBreakpoint, tc.blocks[j].PromptCacheBreakpoint) {
					t.Errorf("block %d: prompt_cache_breakpoint = %+v, want %+v", j, block.PromptCacheBreakpoint, tc.blocks[j].PromptCacheBreakpoint)
				}
			}
		})
	}
}

// BenchmarkToChatMessages measures the Responses->Chat fallback on a typical multi-turn
// history (text, a function call round trip, and server-tool items that are dropped).
func BenchmarkToChatMessages(b *testing.B) {
	var input []ResponsesMessage
	if err := Unmarshal([]byte(`[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"look"},
		{"type":"function_call","call_id":"fc_1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"fc_1","output":"ok"},
		{"role":"assistant","content":[{"type":"output_text","text":"done"}]},
		{"type":"mcp_call","id":"mcp_1","name":"search","arguments":"{}","server_label":"docs"},
		{"type":"web_search_call","id":"ws_1","status":"completed"},
		{"role":"user","content":"reply OK"}
	]`), &input); err != nil {
		b.Fatalf("unmarshal input: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ToChatMessages(input, nil)
	}
}

// Custom tools in the OpenAI Chat wire shape carry name and description inside
// "custom"; both must survive ingress and the chat -> responses conversion.
func TestToResponsesRequest_CustomToolKeepsNameAndDescription(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		wantDesc string
		wantFmt  bool
	}{
		{
			name:     "nested_with_grammar",
			tool:     `{"type":"custom","custom":{"name":"ApplyPatch","description":"Apply a patch","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: x"}}}}`,
			wantDesc: "Apply a patch",
			wantFmt:  true,
		},
		{
			name:     "nested_without_format",
			tool:     `{"type":"custom","custom":{"name":"ApplyPatch","description":"Apply a patch"}}`,
			wantDesc: "Apply a patch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tool ChatTool
			if err := json.Unmarshal([]byte(tc.tool), &tool); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			req := &BifrostChatRequest{Params: &ChatParameters{Tools: []ChatTool{tool}}}
			rt := req.ToResponsesRequest().Params.Tools[0]
			if rt.Type != ResponsesToolTypeCustom {
				t.Fatalf("type = %q, want custom", rt.Type)
			}
			if rt.Name == nil || *rt.Name != "ApplyPatch" {
				t.Fatalf("name = %v, want ApplyPatch", rt.Name)
			}
			if tc.wantDesc != "" && (rt.Description == nil || *rt.Description != tc.wantDesc) {
				t.Fatalf("description = %v, want %q", rt.Description, tc.wantDesc)
			}
			hasFmt := rt.ResponsesToolCustom != nil && rt.ResponsesToolCustom.Format != nil
			if hasFmt != tc.wantFmt {
				t.Fatalf("format present = %v, want %v", hasFmt, tc.wantFmt)
			}
		})
	}
}

// A chat custom tool forwarded as-is must keep custom.name on the outbound wire.
func TestChatTool_CustomToolNameSurvivesRoundTrip(t *testing.T) {
	in := `{"type":"custom","custom":{"name":"ApplyPatch","description":"Apply a patch","format":{"type":"text"}}}`
	var tool ChatTool
	if err := json.Unmarshal([]byte(in), &tool); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, err := json.Marshal(tool)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"custom","custom":{"name":"ApplyPatch","description":"Apply a patch","format":{"type":"text"}}}`
	if string(out) != want {
		t.Fatalf("round trip:\n got  %s\n want %s", out, want)
	}
}

func TestResponsesToolToChatTool_CustomToolKeepsNameAndDescription(t *testing.T) {
	for _, in := range []string{
		`{"type":"custom","name":"ApplyPatch","description":"Apply a patch","format":{"type":"grammar","syntax":"lark","definition":"start: x"}}`,
		`{"type":"custom","name":"ApplyPatch","description":"Apply a patch"}`,
	} {
		var rt ResponsesTool
		if err := json.Unmarshal([]byte(in), &rt); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out, err := json.Marshal(rt.ToChatTool())
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(out), `"name":"ApplyPatch"`) || !strings.Contains(string(out), `"description":"Apply a patch"`) {
			t.Fatalf("ToChatTool(%s) = %s, want name and description inside custom", in, out)
		}
	}
}

// Chat logprobs must survive the chat -> Responses conversion, which carries them
// as an include entry rather than a boolean.
func TestToResponsesRequest_LogProbsAddsInclude(t *testing.T) {
	cases := []struct {
		name     string
		logprobs *bool
		want     bool
	}{
		{name: "true", logprobs: Ptr(true), want: true},
		{name: "false", logprobs: Ptr(false), want: false},
		{name: "unset", logprobs: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			brr := (&BifrostChatRequest{
				Model:  "gpt-6-luna",
				Params: &ChatParameters{LogProbs: tc.logprobs, TopLogProbs: Ptr(2)},
			}).ToResponsesRequest()
			got := slices.Contains(brr.Params.Include, ResponsesIncludeOutputTextLogProbs)
			if got != tc.want {
				t.Fatalf("include %q present = %v, want %v (include=%v)", ResponsesIncludeOutputTextLogProbs, got, tc.want, brr.Params.Include)
			}
			if brr.Params.TopLogProbs == nil || *brr.Params.TopLogProbs != 2 {
				t.Fatalf("expected top_logprobs 2, got %v", brr.Params.TopLogProbs)
			}
		})
	}
}

func responsesTextOutputWithLogProbs(text string, logprobs []ResponsesOutputMessageContentTextLogProb) []ResponsesMessage {
	out := responsesTextOutput(text)
	out[0].Content.ContentBlocks[0].ResponsesOutputMessageContentText = &ResponsesOutputMessageContentText{LogProbs: logprobs}
	return out
}

func TestToBifrostChatResponse_MapsOutputTextLogProbs(t *testing.T) {
	logprobs := []ResponsesOutputMessageContentTextLogProb{
		{Bytes: []int{72, 105}, LogProb: -0.0001, Token: "Hi", TopLogProbs: []LogProb{{Bytes: []int{72, 105}, LogProb: -0.0001, Token: "Hi"}}},
		{Bytes: []int{33}, LogProb: -0.00002, Token: "!", TopLogProbs: []LogProb{{Bytes: []int{33}, LogProb: -0.00002, Token: "!"}}},
	}
	chatResp := (&BifrostResponsesResponse{
		Status: Ptr(ResponsesResponseStatusCompleted),
		Output: responsesTextOutputWithLogProbs("Hi!", logprobs),
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) != 1 {
		t.Fatalf("expected one choice, got %+v", chatResp)
	}
	lp := chatResp.Choices[0].LogProbs
	if lp == nil {
		t.Fatal("expected choices[0].logprobs to be set")
	}
	want := []ContentLogProb{
		{Bytes: []int{72, 105}, LogProb: -0.0001, Token: "Hi", TopLogProbs: []LogProb{{Bytes: []int{72, 105}, LogProb: -0.0001, Token: "Hi"}}},
		{Bytes: []int{33}, LogProb: -0.00002, Token: "!", TopLogProbs: []LogProb{{Bytes: []int{33}, LogProb: -0.00002, Token: "!"}}},
	}
	if !reflect.DeepEqual(lp.Content, want) {
		t.Fatalf("logprobs.content mismatch:\n got %+v\nwant %+v", lp.Content, want)
	}
}

// OpenAI echoes "logprobs": [] on every text block, requested or not; that must
// stay null on the chat side, as it is on a native chat completion.
func TestToBifrostChatResponse_EmptyOutputTextLogProbsStayNull(t *testing.T) {
	chatResp := (&BifrostResponsesResponse{
		Status: Ptr(ResponsesResponseStatusCompleted),
		Output: responsesTextOutputWithLogProbs("Hi!", []ResponsesOutputMessageContentTextLogProb{}),
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) != 1 {
		t.Fatalf("expected one choice, got %+v", chatResp)
	}
	if chatResp.Choices[0].LogProbs != nil {
		t.Fatalf("expected nil logprobs, got %+v", chatResp.Choices[0].LogProbs)
	}
}

// Each choice built from an output message carries only that message's logprobs, even
// when items with no chat message of their own (reasoning) sit between them.
func TestToBifrostChatResponse_LogProbsFollowTheirMessage(t *testing.T) {
	hi := []ResponsesOutputMessageContentTextLogProb{{Bytes: []int{72, 105}, LogProb: -0.1, Token: "Hi", TopLogProbs: []LogProb{}}}
	bye := []ResponsesOutputMessageContentTextLogProb{{Bytes: []int{66, 121, 101}, LogProb: -0.2, Token: "Bye", TopLogProbs: []LogProb{}}}
	output := append(responsesTextOutputWithLogProbs("Hi", hi), ResponsesMessage{
		Type:               Ptr(ResponsesMessageTypeReasoning),
		ResponsesReasoning: &ResponsesReasoning{Summary: []ResponsesReasoningSummary{}},
	})
	output = append(output, responsesTextOutputWithLogProbs("Bye", bye)...)

	chatResp := (&BifrostResponsesResponse{Status: Ptr(ResponsesResponseStatusCompleted), Output: output}).ToBifrostChatResponse()
	if chatResp == nil || len(chatResp.Choices) != 2 {
		t.Fatalf("expected two choices, got %+v", chatResp)
	}
	for i, want := range []struct{ text, token string }{{"Hi", "Hi"}, {"Bye", "Bye"}} {
		choice := chatResp.Choices[i]
		if got := choice.Message.Content.ContentStr; got == nil || *got != want.text {
			t.Fatalf("choices[%d] text = %v, want %q", i, got, want.text)
		}
		if choice.LogProbs == nil || len(choice.LogProbs.Content) != 1 || choice.LogProbs.Content[0].Token != want.token {
			t.Fatalf("choices[%d] logprobs = %+v, want only token %q", i, choice.LogProbs, want.token)
		}
	}
}

// A standalone tool call ahead of the text gets no logprobs, and a call after the text
// merges into that text's choice without taking a later message's logprobs.
func TestToBifrostChatResponse_LogProbsSurviveInterleavedToolCalls(t *testing.T) {
	call := func(id string) ResponsesMessage {
		return ResponsesMessage{
			Type:                 Ptr(ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &ResponsesToolMessage{CallID: Ptr(id), Name: Ptr("get_weather"), Arguments: Ptr("{}")},
		}
	}
	hi := []ResponsesOutputMessageContentTextLogProb{{Bytes: []int{72, 105}, LogProb: -0.1, Token: "Hi", TopLogProbs: []LogProb{}}}
	bye := []ResponsesOutputMessageContentTextLogProb{{Bytes: []int{66, 121, 101}, LogProb: -0.2, Token: "Bye", TopLogProbs: []LogProb{}}}
	output := []ResponsesMessage{call("call_1")}
	output = append(output, responsesTextOutputWithLogProbs("Hi", hi)...)
	output = append(output, call("call_2"))
	output = append(output, responsesTextOutputWithLogProbs("Bye", bye)...)

	chatResp := (&BifrostResponsesResponse{Status: Ptr(ResponsesResponseStatusCompleted), Output: output}).ToBifrostChatResponse()
	if chatResp == nil || len(chatResp.Choices) != 3 {
		t.Fatalf("expected three choices (call_1, Hi+call_2, Bye), got %+v", chatResp)
	}
	if lp := chatResp.Choices[0].LogProbs; lp != nil {
		t.Fatalf("standalone tool-call choice must carry no logprobs, got %+v", lp)
	}
	for i, want := range []struct{ text, token, call string }{{"Hi", "Hi", "call_2"}, {"Bye", "Bye", ""}} {
		choice := chatResp.Choices[i+1]
		if got := choice.Message.Content.ContentStr; got == nil || *got != want.text {
			t.Fatalf("choices[%d] text = %v, want %q", i+1, got, want.text)
		}
		if want.call != "" {
			calls := choice.Message.ChatAssistantMessage.ToolCalls
			if len(calls) != 1 || calls[0].ID == nil || *calls[0].ID != want.call {
				t.Fatalf("choices[%d] tool calls = %+v, want %s merged", i+1, calls, want.call)
			}
		}
		if choice.LogProbs == nil || len(choice.LogProbs.Content) != 1 || choice.LogProbs.Content[0].Token != want.token {
			t.Fatalf("choices[%d] logprobs = %+v, want only token %q", i+1, choice.LogProbs, want.token)
		}
	}
}

func TestResponsesStreamToBifrostChatResponse_MapsOutputTextDeltaLogProbs(t *testing.T) {
	chunk := &BifrostResponsesStreamResponse{
		Type:  ResponsesStreamResponseTypeOutputTextDelta,
		Delta: Ptr("Hi"),
		LogProbs: []ResponsesOutputMessageContentTextLogProb{
			{Bytes: []int{72, 105}, LogProb: -0.0001, Token: "Hi", TopLogProbs: []LogProb{}},
		},
	}

	resp := chunk.ToBifrostChatResponse()
	if resp == nil || len(resp.Choices) != 1 {
		t.Fatalf("expected one choice, got %+v", resp)
	}
	lp := resp.Choices[0].LogProbs
	if lp == nil || len(lp.Content) != 1 || lp.Content[0].Token != "Hi" || lp.Content[0].LogProb != -0.0001 {
		t.Fatalf("expected delta logprobs for token Hi, got %+v", lp)
	}

	chunk.LogProbs = []ResponsesOutputMessageContentTextLogProb{}
	if resp := chunk.ToBifrostChatResponse(); resp.Choices[0].LogProbs != nil {
		t.Fatalf("expected nil logprobs for an empty delta list, got %+v", resp.Choices[0].LogProbs)
	}
}
func customToolCallItem() ResponsesMessage {
	return ResponsesMessage{
		ID:     Ptr("ctc_1"),
		Type:   Ptr(ResponsesMessageTypeCustomToolCall),
		Status: Ptr("completed"),
		ResponsesToolMessage: &ResponsesToolMessage{
			CallID:                  Ptr("call_1"),
			Name:                    Ptr("code_exec"),
			ResponsesCustomToolCall: &ResponsesCustomToolCall{Input: "print(1)"},
		},
	}
}

func requireCustomChatToolCall(t *testing.T, tc ChatAssistantMessageToolCall, input string) {
	t.Helper()
	if tc.Type == nil || *tc.Type != string(ChatToolTypeCustom) {
		t.Fatalf("tool call type = %v, want custom", tc.Type)
	}
	if tc.ID == nil || *tc.ID != "call_1" {
		t.Fatalf("tool call id = %v, want call_1", tc.ID)
	}
	if tc.Custom == nil || tc.Custom.Name == nil || *tc.Custom.Name != "code_exec" || tc.Custom.Input != input {
		t.Fatalf("custom = %+v, want code_exec/%q", tc.Custom, input)
	}
}

// A chat request served through the Responses API answers a custom tool call with a
// chat custom tool call, not an empty choices list.
func TestResponsesToChatResponse_CustomToolCall(t *testing.T) {
	resp := &BifrostResponsesResponse{ID: Ptr("resp_1"), Status: Ptr(ResponsesResponseStatusCompleted), Output: []ResponsesMessage{customToolCallItem()}}
	chat := resp.ToBifrostChatResponse()
	if len(chat.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(chat.Choices))
	}
	choice := chat.Choices[0]
	if choice.FinishReason == nil || *choice.FinishReason != string(BifrostFinishReasonToolCalls) {
		t.Fatalf("finish_reason = %v, want tool_calls", choice.FinishReason)
	}
	calls := choice.Message.ChatAssistantMessage.ToolCalls
	if len(calls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(calls))
	}
	requireCustomChatToolCall(t, calls[0], "print(1)")
}

func TestResponsesStreamToChat_CustomToolCall(t *testing.T) {
	item := customToolCallItem()
	item.ResponsesCustomToolCall = &ResponsesCustomToolCall{}
	added := (&BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: Ptr(0), Item: &item}).ToBifrostChatResponse()
	calls := added.Choices[0].Delta.ToolCalls
	if len(calls) != 1 {
		t.Fatalf("added: tool calls = %d, want 1", len(calls))
	}
	requireCustomChatToolCall(t, calls[0], "")

	delta := (&BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeCustomToolCallInputDelta, OutputIndex: Ptr(0), ItemID: Ptr("ctc_1"), Delta: Ptr("pri")}).ToBifrostChatResponse()
	calls = delta.Choices[0].Delta.ToolCalls
	if len(calls) != 1 || calls[0].Custom == nil || calls[0].Custom.Input != "pri" || calls[0].Custom.Name != nil {
		t.Fatalf("delta: tool calls = %+v, want one custom input delta", calls)
	}

	completed := (&BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeCompleted, Response: &BifrostResponsesResponse{Output: []ResponsesMessage{customToolCallItem()}}}).ToBifrostChatResponse()
	if fr := completed.Choices[0].FinishReason; fr == nil || *fr != string(BifrostFinishReasonToolCalls) {
		t.Fatalf("finish_reason = %v, want tool_calls", fr)
	}
}

// Replayed chat history keeps a custom call and its result custom on the Responses wire;
// OpenAI pairs a custom_tool_call only with a custom_tool_call_output.
func TestChatToResponsesRequest_CustomToolCallHistory(t *testing.T) {
	req := &BifrostChatRequest{Input: []ChatMessage{
		{Role: ChatMessageRoleUser, Content: &ChatMessageContent{ContentStr: Ptr("run it")}},
		{Role: ChatMessageRoleAssistant, ChatAssistantMessage: &ChatAssistantMessage{ToolCalls: []ChatAssistantMessageToolCall{{
			ID: Ptr("call_1"), Type: Ptr("custom"), Custom: &ChatAssistantMessageToolCallCustom{Name: Ptr("code_exec"), Input: "print(1)"},
		}}}},
		{Role: ChatMessageRoleTool, ChatToolMessage: &ChatToolMessage{ToolCallID: Ptr("call_1")}, Content: &ChatMessageContent{ContentStr: Ptr("1")}},
	}}
	input := req.ToResponsesRequest().Input
	if len(input) != 3 {
		t.Fatalf("input items = %d, want 3", len(input))
	}
	call := input[1]
	if *call.Type != ResponsesMessageTypeCustomToolCall || call.ResponsesCustomToolCall == nil || call.ResponsesCustomToolCall.Input != "print(1)" ||
		*call.Name != "code_exec" || *call.CallID != "call_1" || call.Arguments != nil {
		t.Fatalf("call item = %+v", call)
	}
	if output := input[2]; *output.Type != ResponsesMessageTypeCustomToolCallOutput || *output.CallID != "call_1" {
		t.Fatalf("output item type = %v, want custom_tool_call_output", *output.Type)
	}
}

// A chat response carrying a custom call converts to a custom_tool_call output item.
func TestChatToResponsesResponse_CustomToolCall(t *testing.T) {
	chat := &BifrostChatResponse{Choices: []BifrostResponseChoice{{
		FinishReason: Ptr("tool_calls"),
		ChatNonStreamResponseChoice: &ChatNonStreamResponseChoice{Message: &ChatMessage{
			Role: ChatMessageRoleAssistant,
			ChatAssistantMessage: &ChatAssistantMessage{ToolCalls: []ChatAssistantMessageToolCall{{
				ID: Ptr("call_1"), Type: Ptr("custom"), Custom: &ChatAssistantMessageToolCallCustom{Name: Ptr("code_exec"), Input: "print(1)"},
			}}},
		}},
	}}}
	output := chat.ToBifrostResponsesResponse().Output
	if len(output) != 1 || *output[0].Type != ResponsesMessageTypeCustomToolCall || output[0].ResponsesCustomToolCall.Input != "print(1)" {
		t.Fatalf("output = %+v", output)
	}
}

func TestToolChoiceAllowedTools_CustomEntryNameSurvivesResponses(t *testing.T) {
	choice := &ChatToolChoice{ChatToolChoiceStruct: &ChatToolChoiceStruct{
		Type: ChatToolChoiceTypeAllowedTools,
		AllowedTools: &ChatToolChoiceAllowedTools{Mode: "required", Tools: []ChatToolChoiceAllowedToolsTool{
			{Type: "custom", Custom: &ChatToolChoiceCustom{Name: "exec"}},
		}},
	}}
	rtc := choice.ToResponsesToolChoice()
	if got := rtc.ResponsesToolChoiceStruct.Tools[0].Name; got == nil || *got != "exec" {
		t.Fatalf("responses entry name = %v", got)
	}
	back := rtc.ToChatToolChoice().ChatToolChoiceStruct.AllowedTools.Tools[0]
	if back.Type != "custom" || back.Custom == nil || back.Custom.Name != "exec" || back.Function.Name != "" {
		t.Fatalf("chat entry = %+v", back)
	}
}

func reasoningOnlyResponse() []ResponsesMessage {
	return []ResponsesMessage{{
		Type: Ptr(ResponsesMessageTypeReasoning),
		Role: Ptr(ResponsesInputMessageRoleAssistant),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
			{Type: ResponsesOutputMessageContentTypeReasoning, Text: Ptr("thinking"), Signature: Ptr("sig-only")},
		}},
	}}
}

func TestToChatMessages_KeepsReasoningOnlyTurn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history []ResponsesMessage
	}{
		{"only output", nil},
		{"after user message", []ResponsesMessage{{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hi")}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sources []int
			got := ToChatMessages(append(tc.history, reasoningOnlyResponse()...), &sources)
			if len(got) != len(tc.history)+1 {
				t.Fatalf("got %d messages, want %d", len(got), len(tc.history)+1)
			}
			msg := got[len(got)-1]
			assistant := msg.ChatAssistantMessage
			if msg.Role != ChatMessageRoleAssistant || assistant == nil || assistant.Reasoning == nil || *assistant.Reasoning != "thinking" {
				t.Fatalf("reasoning-only assistant message missing: %#v", msg)
			}
			if len(assistant.ReasoningDetails) != 1 || assistant.ReasoningDetails[0].Signature == nil || *assistant.ReasoningDetails[0].Signature != "sig-only" {
				t.Fatalf("reasoning signature missing: %#v", assistant.ReasoningDetails)
			}
		})
	}
}

func TestToChatRequest_DropsOrphanReasoning(t *testing.T) {
	encryptedOnly := ResponsesMessage{
		Type: Ptr(ResponsesMessageTypeReasoning),
		ResponsesReasoning: &ResponsesReasoning{
			EncryptedContent: Ptr("enc-blob"),
		},
	}
	userHi := ResponsesMessage{
		Role:    Ptr(ResponsesInputMessageRoleUser),
		Content: &ResponsesMessageContent{ContentStr: Ptr("hi")},
	}
	userAgain := ResponsesMessage{
		Role:    Ptr(ResponsesInputMessageRoleUser),
		Content: &ResponsesMessageContent{ContentStr: Ptr("again")},
	}
	assistantHello := ResponsesMessage{
		Type:    Ptr(ResponsesMessageTypeMessage),
		Role:    Ptr(ResponsesInputMessageRoleAssistant),
		Content: &ResponsesMessageContent{ContentStr: Ptr("hello")},
	}

	t.Run("reasoning between two user messages does not synthesize empty assistant", func(t *testing.T) {
		chatReq := (&BifrostResponsesRequest{
			Input: []ResponsesMessage{userHi, encryptedOnly, userAgain},
		}).ToChatRequest()
		if len(chatReq.Input) != 2 {
			t.Fatalf("got %d messages, want 2: %#v", len(chatReq.Input), chatReq.Input)
		}
		if chatReq.Input[0].Role != ChatMessageRoleUser || chatReq.Input[1].Role != ChatMessageRoleUser {
			t.Fatalf("unexpected roles: %#v", chatReq.Input)
		}
	})

	t.Run("trailing reasoning after user message does not synthesize empty assistant prefill", func(t *testing.T) {
		chatReq := (&BifrostResponsesRequest{
			Input: []ResponsesMessage{userHi, encryptedOnly},
		}).ToChatRequest()
		if len(chatReq.Input) != 1 || chatReq.Input[0].Role != ChatMessageRoleUser {
			t.Fatalf("got %d messages, want 1 user message: %#v", len(chatReq.Input), chatReq.Input)
		}
	})

	t.Run("reasoning after existing assistant message still merges into it", func(t *testing.T) {
		chatReq := (&BifrostResponsesRequest{
			Input: []ResponsesMessage{userHi, assistantHello, encryptedOnly, userAgain},
		}).ToChatRequest()
		if len(chatReq.Input) != 3 {
			t.Fatalf("got %d messages, want 3: %#v", len(chatReq.Input), chatReq.Input)
		}
		assistant := chatReq.Input[1].ChatAssistantMessage
		if chatReq.Input[1].Role != ChatMessageRoleAssistant || assistant == nil || len(assistant.ReasoningDetails) != 1 {
			t.Fatalf("expected reasoning merged into existing assistant message, got %#v", chatReq.Input[1])
		}
	})
}

func TestToBifrostChatResponse_ReasoningOnlyOutput(t *testing.T) {
	chatResp := (&BifrostResponsesResponse{
		Status: Ptr(ResponsesResponseStatusCompleted),
		Output: reasoningOnlyResponse(),
	}).ToBifrostChatResponse()

	if chatResp == nil || len(chatResp.Choices) != 1 {
		t.Fatalf("expected one choice, got %#v", chatResp)
	}
	msg := chatResp.Choices[0].Message
	if msg == nil || msg.ChatAssistantMessage == nil || msg.ChatAssistantMessage.Reasoning == nil || *msg.ChatAssistantMessage.Reasoning != "thinking" {
		t.Fatalf("reasoning-only choice missing reasoning: %#v", msg)
	}
}

func BenchmarkToChatMessagesReasoningOnly(b *testing.B) {
	input := reasoningOnlyResponse()
	var sources []int
	for b.Loop() {
		sources = sources[:0]
		ToChatMessages(input, &sources)
	}
}

// TestToChatMessages_ConvertsFlatInputAudio pins that a Responses request falling back to a
// chat-shaped provider carries a flat audio_url block as chat input_audio, and that a file_id-only
// block (no bytes to inline) and a raw PCM block (chat has no field for its sample rate) do not
// become input_audio.
func TestToChatMessages_ConvertsFlatInputAudio(t *testing.T) {
	messages := []ResponsesMessage{{
		Role: Ptr(ResponsesInputMessageRoleUser),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
			{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("transcribe")},
			{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/mpeg;base64,SUQz")},
			{Type: ResponsesInputMessageContentBlockTypeAudio, FileID: Ptr("file-abc123")},
			{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/pcm;base64,AAAA"), AudioFormat: &ResponsesInputAudioFormat{Type: "audio/pcm", SampleRate: Ptr(24000)}},
		}},
	}}

	chatMessages := ToChatMessages(messages, nil)
	if len(chatMessages) != 1 || chatMessages[0].Content == nil || len(chatMessages[0].Content.ContentBlocks) != 4 {
		t.Fatalf("expected one message with 4 blocks, got %+v", chatMessages)
	}
	audio := chatMessages[0].Content.ContentBlocks[1]
	if audio.Type != ChatContentBlockTypeInputAudio || audio.InputAudio == nil {
		t.Fatalf("expected an input_audio block, got %+v", audio)
	}
	if audio.InputAudio.Data != "SUQz" || audio.InputAudio.Format == nil || *audio.InputAudio.Format != "mp3" {
		t.Fatalf("audio_url not inlined: data=%q format=%v", audio.InputAudio.Data, audio.InputAudio.Format)
	}
	if chatMessages[0].Content.ContentBlocks[2].InputAudio != nil {
		t.Fatalf("file_id-only audio must not become an empty input_audio")
	}
	if pcm := chatMessages[0].Content.ContentBlocks[3].InputAudio; pcm != nil {
		t.Fatalf("raw pcm audio must not become input_audio without its sample rate, got format %v", pcm.Format)
	}
}

// The matched stop sequence and refusal detail must survive every chat <-> responses hop,
// streamed or not, so neither API loses why the model stopped.
func TestStopSequenceAndStopDetails_SurviveChatResponsesConversion(t *testing.T) {
	details := &ResponsesStopDetails{Type: "refusal", Category: Ptr("cyber")}
	assertStop := func(t *testing.T, where string, seq *string, got *ResponsesStopDetails) {
		t.Helper()
		if seq == nil || *seq != "5" {
			t.Fatalf("%s: stop_sequence = %v, want 5", where, seq)
		}
		if !reflect.DeepEqual(got, details) {
			t.Fatalf("%s: stop_details = %+v, want %+v", where, got, details)
		}
	}

	t.Run("chat to responses", func(t *testing.T) {
		chat := &BifrostChatResponse{
			Choices: []BifrostResponseChoice{{
				FinishReason:                Ptr("stop"),
				StopSequence:                Ptr("5"),
				StopDetails:                 details,
				ChatNonStreamResponseChoice: &ChatNonStreamResponseChoice{Message: &ChatMessage{Role: ChatMessageRoleAssistant, Content: &ChatMessageContent{ContentStr: Ptr("1 2 3 4 ")}}},
			}},
		}
		resp := chat.ToBifrostResponsesResponse()
		assertStop(t, "responses", resp.StopSequence, resp.StopDetails)
	})

	t.Run("responses to chat", func(t *testing.T) {
		chat := (&BifrostResponsesResponse{
			Status:       Ptr(ResponsesResponseStatusCompleted),
			StopReason:   Ptr("stop"),
			StopSequence: Ptr("5"),
			StopDetails:  details,
			Output:       responsesTextOutput("1 2 3 4 "),
		}).ToBifrostChatResponse()
		if len(chat.Choices) == 0 {
			t.Fatal("expected a choice")
		}
		assertStop(t, "chat choice", chat.Choices[0].StopSequence, chat.Choices[0].StopDetails)
	})

	t.Run("chat stream to responses stream", func(t *testing.T) {
		state := AcquireChatToResponsesStreamState()
		defer ReleaseChatToResponsesStreamState(state)
		text := "1 2 3 4 "
		content := &BifrostChatResponse{ID: "c", Model: "m", Choices: []BifrostResponseChoice{
			{ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{Content: &text}}},
		}}
		terminal := &BifrostChatResponse{ID: "c", Model: "m", Choices: []BifrostResponseChoice{{
			FinishReason:             Ptr("stop"),
			StopSequence:             Ptr("5"),
			StopDetails:              details,
			ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{}},
		}}}
		var completed *BifrostResponsesStreamResponse
		for _, evt := range append(content.ToBifrostResponsesStreamResponse(state), terminal.ToBifrostResponsesStreamResponse(state)...) {
			if evt != nil && evt.Type == ResponsesStreamResponseTypeCompleted {
				completed = evt
			}
		}
		if completed == nil || completed.Response == nil {
			t.Fatal("expected a response.completed event")
		}
		assertStop(t, "response.completed", completed.Response.StopSequence, completed.Response.StopDetails)
	})

	t.Run("responses stream to chat stream", func(t *testing.T) {
		chunk := (&BifrostResponsesStreamResponse{
			Type: ResponsesStreamResponseTypeCompleted,
			Response: &BifrostResponsesResponse{
				StopReason:   Ptr("stop"),
				StopSequence: Ptr("5"),
				StopDetails:  details,
			},
		}).ToBifrostChatResponse()
		if chunk == nil || len(chunk.Choices) == 0 {
			t.Fatal("expected a terminal chat chunk")
		}
		assertStop(t, "terminal chunk", chunk.Choices[0].StopSequence, chunk.Choices[0].StopDetails)
	})
}

// A Claude thinking item carries its text in content and summary, and its signature on the
// content block and, labelled, in encrypted_content. Bridged to chat it becomes one signed
// text detail. Items that carry only one of each keep every detail they had.
func TestToChatMessagesBridgesClaudeThinkingOnce(t *testing.T) {
	reasoning := func(content *ResponsesMessageContent, summary []ResponsesReasoningSummary, encrypted *string) ResponsesMessage {
		return ResponsesMessage{ID: Ptr("rs_1"), Type: Ptr(ResponsesMessageTypeReasoning), Content: content,
			ResponsesReasoning: &ResponsesReasoning{Summary: summary, EncryptedContent: encrypted}}
	}
	text := func(s string, signature *string) *ResponsesMessageContent {
		return &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesOutputMessageContentTypeReasoning, Text: Ptr(s), Signature: signature}}}
	}
	summary := []ResponsesReasoningSummary{{Type: ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}}
	none := []ResponsesReasoningSummary{}
	label := Ptr(LabelClaudeReasoningToken(ReasoningTokenKindSignature, "sig"))
	describe := func(details []ChatReasoningDetails) []string {
		var out []string
		for _, d := range details {
			switch d.Type {
			case BifrostReasoningDetailsTypeText:
				signature := "-"
				if d.Signature != nil {
					signature = *d.Signature
				}
				out = append(out, "text("+*d.Text+","+signature+")")
			case BifrostReasoningDetailsTypeSummary:
				out = append(out, "summary("+*d.Summary+")")
			case BifrostReasoningDetailsTypeEncrypted:
				out = append(out, "encrypted("+*d.Data+")")
			}
		}
		return out
	}
	// A Claude thinking item becomes the one text detail Chat carries Claude's thinking in,
	// its signature native, whichever shape the client sent it back in.
	for name, tc := range map[string]struct {
		item ResponsesMessage
		want []string
	}{
		"Claude item, signature only in the label":       {reasoning(text("plan", nil), summary, label), []string{"text(plan,sig)"}},
		"Claude text beside the label (Codex)":           {reasoning(text("plan", nil), none, label), []string{"text(plan,sig)"}},
		"Claude summary and label (AI SDK)":              {reasoning(nil, summary, label), []string{"text(plan,sig)"}},
		"Claude thinking display omitted":                {reasoning(text("", nil), none, label), []string{"text(,sig)"}},
		"Claude signature on the block and in the label": {reasoning(text("plan", Ptr("sig")), summary, label), []string{"text(plan,sig)"}},
		"Claude signature on the block only (v2.10)":     {reasoning(text("plan", Ptr("sig")), none, nil), []string{"text(plan,sig)"}},
		"Gemini thought, signature unlabelled":           {reasoning(text("plan", Ptr("sig")), none, Ptr("sig")), []string{"text(plan,sig)", "encrypted(sig)"}},
		"OpenAI reasoning":                               {reasoning(nil, summary, Ptr("gAAAA")), []string{"summary(plan)", "encrypted(gAAAA)"}},
		"Claude redacted thinking":                       {reasoning(nil, none, Ptr("bifrost:rt1:redacted:anthropic-claude-v1::data")), []string{"encrypted(bifrost:rt1:redacted:anthropic-claude-v1::data)"}},
	} {
		t.Run(name, func(t *testing.T) {
			answer := "Hi"
			messages := ToChatMessages([]ResponsesMessage{tc.item, {Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleAssistant),
				Content: &ResponsesMessageContent{ContentStr: &answer}}}, nil)
			if len(messages) != 1 || messages[0].ChatAssistantMessage == nil {
				t.Fatalf("want one assistant message, got %+v", messages)
			}
			if got := describe(messages[0].ChatAssistantMessage.ReasoningDetails); !slices.Equal(got, tc.want) {
				t.Fatalf("reasoning_details = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestToChatMessagesKeepsSummaryBesideReasoningText pins that a reasoning item's summary
// reaches Chat next to its reasoning text. They are different fields (gpt-oss returns its
// raw chain of thought in content and a summary beside it); only a Claude item, whose label
// signs one thinking block, carries the same text in both.
func TestToChatMessagesKeepsSummaryBesideReasoningText(t *testing.T) {
	user := ResponsesMessage{Type: new(ResponsesMessageTypeMessage), Role: new(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: new("q")}}
	item := ResponsesMessage{ID: new("rs_1"), Type: new(ResponsesMessageTypeReasoning),
		Content:            &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesOutputMessageContentTypeReasoning, Text: new("raw")}}},
		ResponsesReasoning: &ResponsesReasoning{Summary: []ResponsesReasoningSummary{{Type: ResponsesReasoningContentBlockTypeSummaryText, Text: "brief"}}, EncryptedContent: new("gAAAAB")}}
	answer := ResponsesMessage{Type: new(ResponsesMessageTypeMessage), Role: new(ResponsesInputMessageRoleAssistant),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesOutputMessageContentTypeText, Text: new("Hi")}}}}
	var got []string
	for _, m := range ToChatMessages([]ResponsesMessage{user, item, answer}, nil) {
		if m.ChatAssistantMessage == nil {
			continue
		}
		for _, d := range m.ChatAssistantMessage.ReasoningDetails {
			switch d.Type {
			case BifrostReasoningDetailsTypeText:
				got = append(got, "text("+*d.Text+")")
			case BifrostReasoningDetailsTypeSummary:
				got = append(got, "summary("+*d.Summary+")")
			case BifrostReasoningDetailsTypeEncrypted:
				got = append(got, "encrypted("+*d.Data+")")
			}
		}
	}
	if want := []string{"text(raw)", "summary(brief)", "encrypted(gAAAAB)"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning details = %v, want %v", got, want)
	}
}

// TestChatToResponsesKeepsSignedThinkingWithoutText pins that a signed reasoning.text detail
// survives the Chat to Responses conversion when it has no text. Claude's thinking with
// display "omitted" is that detail (empty text, its signature), and a streamed signature
// delta carries the signature alone; dropping either loses the turn's thinking on replay.
func TestChatToResponsesKeepsSignedThinkingWithoutText(t *testing.T) {
	user := ResponsesMessage{Type: new(ResponsesMessageTypeMessage), Role: new(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: new("q")}}
	answer := ResponsesMessage{Type: new(ResponsesMessageTypeMessage), Role: new(ResponsesInputMessageRoleAssistant),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesOutputMessageContentTypeText, Text: new("Hi")}}}}
	omitted := ResponsesMessage{ID: new("rs_1"), Type: new(ResponsesMessageTypeReasoning),
		ResponsesReasoning: &ResponsesReasoning{Summary: []ResponsesReasoningSummary{}, EncryptedContent: new(LabelClaudeReasoningToken(ReasoningTokenKindSignature, "sig"))}}
	assistant := func(detail ChatReasoningDetails) ChatMessage {
		return ChatMessage{Role: ChatMessageRoleAssistant, Content: &ChatMessageContent{ContentStr: new("Hi")},
			ChatAssistantMessage: &ChatAssistantMessage{ReasoningDetails: []ChatReasoningDetails{detail}}}
	}
	for name, chat := range map[string][]ChatMessage{
		"Claude thinking display omitted, bridged to Chat and back": ToChatMessages([]ResponsesMessage{user, omitted, answer}, nil),
		"empty text and its signature":                              {assistant(ChatReasoningDetails{Type: BifrostReasoningDetailsTypeText, Text: new(""), Signature: new("sig")})},
		"a signature with no text (a streamed signature delta)":     {assistant(ChatReasoningDetails{Type: BifrostReasoningDetailsTypeText, Signature: new("sig")})},
	} {
		var blocks []ResponsesMessageContentBlock
		for _, m := range chat {
			for _, rm := range m.ToResponsesMessages() {
				if rm.Type != nil && *rm.Type == ResponsesMessageTypeReasoning && rm.Content != nil {
					blocks = append(blocks, rm.Content.ContentBlocks...)
				}
			}
		}
		if len(blocks) != 1 || blocks[0].Signature == nil || *blocks[0].Signature != "sig" || blocks[0].Text == nil || *blocks[0].Text != "" {
			t.Errorf("%s: reasoning blocks = %+v, want one empty reasoning_text block signed \"sig\"", name, blocks)
		}
	}
}
