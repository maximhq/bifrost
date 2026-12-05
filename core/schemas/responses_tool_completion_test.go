package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatToResponsesDoesNotReemitToolCompletionWithUsage(t *testing.T) {
	for attempt := 0; attempt < 2; attempt++ {
		state := AcquireChatToResponsesStreamState()
		convert := func(raw string) []*BifrostResponsesStreamResponse {
			var chunk BifrostChatResponse
			if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
				t.Fatal(err)
			}
			return chunk.ToBifrostResponsesStreamResponse(state)
		}
		convert(`{"id":"response_test","model":"test-model","choices":[{"delta":{"reasoning":"Preserve reasoning"}}]}`)
		for _, event := range convert(`{"choices":[{"delta":{"content":"Preserve"},"finish_reason":""}]}`) {
			if event.Type == ResponsesStreamResponseTypeOutputTextDone || event.Type == ResponsesStreamResponseTypeCompleted {
				t.Error("empty finish reason closed a live stream")
			}
		}
		convert(`{"choices":[{"delta":{"content":" text"},"finish_reason":""}]}`)
		convert(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_one","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}}]}}]}`)
		convert(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"value\"}"}}]}}]}`)
		first := convert(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		last := convert(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":42,"completion_tokens":9,"total_tokens":51}}`)
		itemDone, argumentsDone := 0, 0
		for _, event := range append(first, last...) {
			if event.Type == ResponsesStreamResponseTypeFunctionCallArgumentsDone {
				argumentsDone++
			}
			if event.Type == ResponsesStreamResponseTypeOutputItemDone && event.Item != nil && event.Item.Type != nil && *event.Item.Type == ResponsesMessageTypeFunctionCall {
				itemDone++
			}
		}
		if itemDone != 1 || argumentsDone != 1 {
			t.Errorf("expected one tool completion and one arguments completion, got %d and %d", itemDone, argumentsDone)
		}
		final := last[len(last)-1].Response
		if final == nil || final.Usage == nil {
			t.Fatal("terminal response lost usage")
		}
		payload, err := json.Marshal(final.Output)
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range []string{"Preserve reasoning", "Preserve text", `"call_id":"call_one"`, `"name":"lookup"`, `{"key":"value"}`} {
			if !strings.Contains(strings.ReplaceAll(string(payload), `\"`, `"`), expected) {
				t.Errorf("terminal output lost %q: %s", expected, payload)
			}
		}
		ReleaseChatToResponsesStreamState(state)
	}
}
