package databricks

import (
	"context"
	"encoding/base64"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

const testSignature = "c2lnbmF0dXJlLfv/vw==" // standard base64 of "signature-\xfb\xff\xbf"

// signedID is id with testSignature embedded the way the Gemini provider embeds one.
func signedID(id string) string {
	raw, _ := base64.StdEncoding.DecodeString(testSignature)
	return id + "_ts_" + base64.RawURLEncoding.EncodeToString(raw)
}

func TestLiftToolCallSignatures(t *testing.T) {
	t.Parallel()
	reasoningText := schemas.ChatReasoningDetails{Index: 0, Type: schemas.BifrostReasoningDetailsTypeText, Text: new("thinking")}
	tests := []struct {
		name      string
		toolCall  schemas.ChatAssistantMessageToolCall
		details   []schemas.ChatReasoningDetails
		streamed  bool
		wantID    string
		wantIndex int // index of the signature entry; -1 when none is added
	}{
		{
			name:      "the signature moves into the id and a reasoning_details entry",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_weather"), ThoughtSignature: new(testSignature)},
			wantID:    signedID("get_weather"),
			wantIndex: 0,
		},
		{
			name:      "the entry follows the reasoning text",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_weather"), ThoughtSignature: new(testSignature)},
			details:   []schemas.ChatReasoningDetails{reasoningText},
			wantID:    signedID("get_weather"),
			wantIndex: 1,
		},
		{
			name:      "a streamed entry never takes the reasoning text's index",
			toolCall:  schemas.ChatAssistantMessageToolCall{Index: 2, ID: new("get_weather"), ThoughtSignature: new(testSignature)},
			streamed:  true,
			wantID:    signedID("get_weather"),
			wantIndex: 3,
		},
		{
			name:      "a call without a signature keeps its id",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_weather")},
			wantID:    "get_weather",
			wantIndex: -1,
		},
		{
			name:      "an id already holding the separator keeps it, and reasoning_details carries the signature",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_ts_weather"), ThoughtSignature: new(testSignature)},
			wantID:    "get_ts_weather",
			wantIndex: 0,
		},
		{
			name:      "an id ending in _ts keeps it, and reasoning_details carries the signature",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_weather_ts"), ThoughtSignature: new(testSignature)},
			wantID:    "get_weather_ts",
			wantIndex: 0,
		},
		{
			name:      "a signature that is not base64 is dropped",
			toolCall:  schemas.ChatAssistantMessageToolCall{ID: new("get_weather"), ThoughtSignature: new("not base64!")},
			wantID:    "get_weather",
			wantIndex: -1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolCalls := []schemas.ChatAssistantMessageToolCall{tt.toolCall}
			details := liftToolCallSignatures(toolCalls, tt.details, tt.streamed)
			if toolCalls[0].ThoughtSignature != nil {
				t.Errorf("thoughtSignature must not reach the client: %q", *toolCalls[0].ThoughtSignature)
			}
			if toolCalls[0].ID == nil || *toolCalls[0].ID != tt.wantID {
				t.Errorf("id: got %v, want %q", toolCalls[0].ID, tt.wantID)
			}
			added := details[len(tt.details):]
			if tt.wantIndex < 0 {
				if len(added) != 0 {
					t.Errorf("no reasoning_details entry expected, got %+v", added)
				}
				return
			}
			if len(added) != 1 {
				t.Fatalf("reasoning_details entries added: got %d, want 1", len(added))
			}
			entry := added[0]
			if entry.Type != schemas.BifrostReasoningDetailsTypeEncrypted || entry.Index != tt.wantIndex ||
				entry.ID == nil || *entry.ID != "tool_call_"+*tt.toolCall.ID || entry.Signature == nil || *entry.Signature != testSignature {
				t.Errorf("reasoning_details entry: got %+v (id %v, signature %v), want reasoning.encrypted at index %d for tool_call_%s",
					entry, entry.ID, entry.Signature, tt.wantIndex, *tt.toolCall.ID)
			}
		})
	}
}

func TestWithThoughtSignatures(t *testing.T) {
	t.Parallel()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	user := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("What is the weather in Paris?")}}
	answer := schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("18C and sunny.")}}
	step := func(ids ...string) []schemas.ChatMessage {
		calls := make([]schemas.ChatAssistantMessageToolCall, len(ids))
		messages := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: calls}}}
		for i, id := range ids {
			calls[i] = schemas.ChatAssistantMessageToolCall{ID: new(id), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("get_weather")}}
			messages = append(messages, schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new(id)}})
		}
		return messages
	}
	conversation := func(parts ...[]schemas.ChatMessage) []schemas.ChatMessage {
		var messages []schemas.ChatMessage
		for _, part := range parts {
			messages = append(messages, part...)
		}
		return messages
	}
	placeholderID := "get_weather_ts_" + base64.RawURLEncoding.EncodeToString([]byte(skipThoughtSignatureValidator))

	// want lists, per tool call in order, the id and thoughtSignature on the Databricks wire.
	type wireCall struct{ id, signature string }
	tests := []struct {
		name  string
		model string
		input []schemas.ChatMessage
		want  []wireCall
	}{
		{
			name:  "a signed id becomes the bare id plus thoughtSignature",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step(signedID("get_weather"))),
			want:  []wireCall{{"get_weather", testSignature}},
		},
		{
			name:  "parallel calls keep Gemini's own shape: only the first is signed",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step(signedID("get_weather"), "get_weather_2")),
			want:  []wireCall{{"get_weather", testSignature}, {"get_weather_2", ""}},
		},
		{
			name:  "a current-turn step from another model gets the placeholder on its first call",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step("call_a", "call_b")),
			want:  []wireCall{{"call_a", skipThoughtSignatureValidator}, {"call_b", ""}},
		},
		{
			name:  "a signed later call does not hide the unsigned first call",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step("call_a", signedID("call_b"))),
			want:  []wireCall{{"call_a", skipThoughtSignatureValidator}, {"call_b", testSignature}},
		},
		{
			name:  "an earlier turn's unsigned step is left unsigned",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step("call_a"), []schemas.ChatMessage{answer, user}),
			want:  []wireCall{{"call_a", ""}},
		},
		{
			name:  "an earlier turn's signed step keeps its signature",
			model: "databricks-gemini-3-1-flash-lite",
			input: conversation([]schemas.ChatMessage{user}, step(signedID("get_weather")), []schemas.ChatMessage{answer, user}),
			want:  []wireCall{{"get_weather", testSignature}},
		},
		{
			name:  "a placeholder from a Google SDK client travels as its literal text",
			model: "databricks-gemini-3-8-flash",
			input: conversation([]schemas.ChatMessage{user}, step(placeholderID)),
			want:  []wireCall{{"get_weather", skipThoughtSignatureValidator}},
		},
		{
			name:  "Gemini 2.5 gets no placeholder",
			model: "databricks-gemini-2-5-flash",
			input: conversation([]schemas.ChatMessage{user}, step("call_a")),
			want:  []wireCall{{"call_a", ""}},
		},
		{
			name:  "another model family keeps the signed id for the shared converter to strip",
			model: "databricks-claude-sonnet-4-5",
			input: conversation([]schemas.ChatMessage{user}, step(signedID("get_weather"))),
			want:  []wireCall{{signedID("get_weather"), ""}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := make([]string, 0, len(tt.input))
			for _, message := range tt.input {
				if message.ChatToolMessage != nil {
					before = append(before, *message.ChatToolMessage.ToolCallID)
				}
			}
			got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: tt.model, Input: tt.input})

			var calls []wireCall
			var results []string
			for _, message := range got.Input {
				if message.ChatAssistantMessage != nil {
					for _, toolCall := range message.ChatAssistantMessage.ToolCalls {
						call := wireCall{id: *toolCall.ID}
						if toolCall.ThoughtSignature != nil {
							call.signature = *toolCall.ThoughtSignature
						}
						calls = append(calls, call)
					}
				}
				if message.ChatToolMessage != nil {
					results = append(results, *message.ChatToolMessage.ToolCallID)
				}
			}
			if len(calls) != len(tt.want) {
				t.Fatalf("tool calls: got %+v, want %+v", calls, tt.want)
			}
			for i := range calls {
				if calls[i] != tt.want[i] {
					t.Errorf("tool call %d: got %+v, want %+v", i, calls[i], tt.want[i])
				}
				if results[i] != calls[i].id {
					t.Errorf("tool result %d id %q does not pair with its call id %q", i, results[i], calls[i].id)
				}
			}

			for i, message := range tt.input {
				if message.ChatAssistantMessage != nil {
					for _, toolCall := range message.ChatAssistantMessage.ToolCalls {
						if toolCall.ThoughtSignature != nil {
							t.Errorf("the caller's message %d was mutated: %+v", i, toolCall)
						}
					}
				}
			}
			var after []string
			for _, message := range tt.input {
				if message.ChatToolMessage != nil {
					after = append(after, *message.ChatToolMessage.ToolCallID)
				}
			}
			for i := range before {
				if before[i] != after[i] {
					t.Errorf("the caller's tool result was mutated: %q became %q", before[i], after[i])
				}
			}
		})
	}

	t.Run("an id without the signature falls back to its reasoning_details entry", func(t *testing.T) {
		entry := func(id string) schemas.ChatReasoningDetails {
			return schemas.ChatReasoningDetails{ID: new(id), Type: schemas.BifrostReasoningDetailsTypeEncrypted, Signature: new(testSignature)}
		}
		tests := []struct {
			name, entryID, want string
		}{
			{"the entry for this call signs it", "tool_call_get_weather", testSignature},
			{"an entry for another call is ignored", "tool_call_get_time", skipThoughtSignatureValidator},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				input := conversation([]schemas.ChatMessage{user}, step("get_weather"))
				input[1].ChatAssistantMessage.ReasoningDetails = []schemas.ChatReasoningDetails{entry(tt.entryID)}
				got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: input})
				toolCall := got.Input[1].ChatAssistantMessage.ToolCalls[0]
				if toolCall.ThoughtSignature == nil || *toolCall.ThoughtSignature != tt.want {
					t.Errorf("thoughtSignature: got %v, want %q", toolCall.ThoughtSignature, tt.want)
				}
				if *toolCall.ID != "get_weather" {
					t.Errorf("tool call id: got %q, want get_weather", *toolCall.ID)
				}
			})
		}
	})

	t.Run("a function name holding the separator is never split", func(t *testing.T) {
		named := func(withDetail bool) []schemas.ChatMessage {
			input := conversation([]schemas.ChatMessage{user}, step("get_ts_weather"))
			input[1].ChatAssistantMessage.ToolCalls[0].Function.Name = new("get_ts_weather")
			if withDetail {
				input[1].ChatAssistantMessage.ReasoningDetails = []schemas.ChatReasoningDetails{
					{ID: new("tool_call_get_ts_weather"), Type: schemas.BifrostReasoningDetailsTypeEncrypted, Signature: new(testSignature)},
				}
			}
			return input
		}
		tests := []struct {
			name       string
			withDetail bool
			want       string
		}{
			{"its reasoning_details entry signs it", true, testSignature},
			{"without an entry it gets the placeholder", false, skipThoughtSignatureValidator},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: named(tt.withDetail)})
				toolCall := got.Input[1].ChatAssistantMessage.ToolCalls[0]
				if *toolCall.ID != "get_ts_weather" {
					t.Errorf("tool call id: got %q, want get_ts_weather", *toolCall.ID)
				}
				if toolCall.ThoughtSignature == nil || *toolCall.ThoughtSignature != tt.want {
					t.Errorf("thoughtSignature: got %v, want %q", toolCall.ThoughtSignature, tt.want)
				}
				if id := *got.Input[2].ChatToolMessage.ToolCallID; id != "get_ts_weather" {
					t.Errorf("tool result id: got %q, want get_ts_weather", id)
				}
			})
		}
	})

	t.Run("a function name that would split in the wrong place round-trips through reasoning_details", func(t *testing.T) {
		for _, name := range []string{"get_ts_weather", "get_weather_ts"} {
			t.Run(name, func(t *testing.T) {
				call := schemas.ChatAssistantMessageToolCall{ID: new(name), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new(name)}, ThoughtSignature: new(testSignature)}
				assistant := &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{call}}
				assistant.ReasoningDetails = liftToolCallSignatures(assistant.ToolCalls, nil, false)
				input := []schemas.ChatMessage{
					user,
					{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: assistant},
					{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new(*assistant.ToolCalls[0].ID)}},
				}
				got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: input})
				toolCall := got.Input[1].ChatAssistantMessage.ToolCalls[0]
				if *toolCall.ID != name || toolCall.ThoughtSignature == nil || *toolCall.ThoughtSignature != testSignature {
					t.Errorf("replayed tool call: id %q, thoughtSignature %v; want %s and the original signature", *toolCall.ID, toolCall.ThoughtSignature, name)
				}
				if id := *got.Input[2].ChatToolMessage.ToolCallID; id != name {
					t.Errorf("tool result id: got %q, want %s", id, name)
				}
			})
		}
	})

	t.Run("an id holding the separator that is not the function name", func(t *testing.T) {
		tests := []struct {
			name       string
			withDetail bool
			want       string
		}{
			{"keeps its id when its reasoning_details entry matches", true, testSignature},
			{"keeps its id when the suffix is not a signature", false, skipThoughtSignatureValidator},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				input := conversation([]schemas.ChatMessage{user}, step("call_ts_x"))
				if tt.withDetail {
					input[1].ChatAssistantMessage.ReasoningDetails = []schemas.ChatReasoningDetails{
						{ID: new("tool_call_call_ts_x"), Type: schemas.BifrostReasoningDetailsTypeEncrypted, Signature: new(testSignature)},
					}
				}
				got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: input})
				toolCall := got.Input[1].ChatAssistantMessage.ToolCalls[0]
				if *toolCall.ID != "call_ts_x" || toolCall.ThoughtSignature == nil || *toolCall.ThoughtSignature != tt.want {
					t.Errorf("tool call: id %q, thoughtSignature %v; want call_ts_x and %q", *toolCall.ID, toolCall.ThoughtSignature, tt.want)
				}
				if id := *got.Input[2].ChatToolMessage.ToolCallID; id != "call_ts_x" {
					t.Errorf("tool result id: got %q, want call_ts_x", id)
				}
			})
		}
	})

	t.Run("a key alias naming a Gemini 3 model gets the placeholder", func(t *testing.T) {
		aliasCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		aliasCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
			Key:    "weather",
			Config: &schemas.AliasConfig{ModelID: "weather-endpoint", ModelName: new("gemini-3-pro")},
		})
		got := withThoughtSignatures(aliasCtx, &schemas.BifrostChatRequest{Model: "weather-endpoint", Input: conversation([]schemas.ChatMessage{user}, step("call_a"))})
		if signature := got.Input[1].ChatAssistantMessage.ToolCalls[0].ThoughtSignature; signature == nil || *signature != skipThoughtSignatureValidator {
			t.Errorf("thoughtSignature: got %v, want the placeholder", signature)
		}
	})

	t.Run("a client-sent thoughtSignature never reaches another model family", func(t *testing.T) {
		input := conversation([]schemas.ChatMessage{user}, step("call_a"))
		input[1].ChatAssistantMessage.ToolCalls[0].ThoughtSignature = new(testSignature)
		got := withThoughtSignatures(ctx, &schemas.BifrostChatRequest{Model: "databricks-claude-sonnet-4-5", Input: input})
		if signature := got.Input[1].ChatAssistantMessage.ToolCalls[0].ThoughtSignature; signature != nil {
			t.Errorf("thoughtSignature: got %q, want none", *signature)
		}
	})

	t.Run("a request without tool calls is returned as is", func(t *testing.T) {
		plain := &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: []schemas.ChatMessage{user}}
		if got := withThoughtSignatures(ctx, plain); got != plain {
			t.Errorf("expected the same request back")
		}
		other := &schemas.BifrostChatRequest{Model: "databricks-claude-sonnet-4-5", Input: conversation([]schemas.ChatMessage{user}, step(signedID("get_weather")))}
		if got := withThoughtSignatures(ctx, other); got != other {
			t.Errorf("expected the same request back for another model family")
		}
	})
}

// BenchmarkWithThoughtSignatures measures the request rewrite on a conversation without tool
// calls (every request that does not replay one) and on a Gemini tool call replay.
func BenchmarkWithThoughtSignatures(b *testing.B) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	user := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("What is the weather in Paris?")}}
	plain := &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: []schemas.ChatMessage{user, user, user}}
	replay := &schemas.BifrostChatRequest{Model: "databricks-gemini-3-8-flash", Input: []schemas.ChatMessage{
		user,
		{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
			ID: new(signedID("get_weather")),
		}}}},
		{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new(signedID("get_weather"))}},
	}}

	b.Run("no tool calls", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = withThoughtSignatures(ctx, plain)
		}
	})
	b.Run("Gemini replay", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = withThoughtSignatures(ctx, replay)
		}
	})
}

// BenchmarkChatResponseHandler measures the Databricks chat response parse on a text answer
// and on a Gemini tool call carrying a thought signature.
func BenchmarkChatResponseHandler(b *testing.B) {
	text := []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"The weather in Paris is cloudy."},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	toolCall := []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"get_weather","type":"function","thoughtSignature":"` + testSignature + `","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)

	for _, bc := range []struct {
		name string
		body []byte
	}{{"text", text}, {"tool call", toolCall}} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var response schemas.BifrostChatResponse
				_, _, _ = chatResponseHandler(bc.body, &response, nil, false, false)
			}
		})
	}
}
