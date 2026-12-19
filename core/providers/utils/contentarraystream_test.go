package utils

import (
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

func TestContentArrayStreamResponseHandler(t *testing.T) {
	t.Run("normalizes thinking and text content array", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"step 1"}]},{"type":"text","text":"ALFA"}]}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		if len(resp.Choices) != 1 || resp.Choices[0].ChatStreamResponseChoice == nil || resp.Choices[0].ChatStreamResponseChoice.Delta == nil {
			t.Fatalf("expected 1 stream choice delta, got %+v", resp.Choices)
		}
		delta := resp.Choices[0].ChatStreamResponseChoice.Delta
		if delta.Content == nil || *delta.Content != "ALFA" {
			t.Fatalf("expected delta.content %q, got %v", "ALFA", delta.Content)
		}
		if delta.Reasoning == nil || *delta.Reasoning != "step 1" {
			t.Fatalf("expected delta.reasoning %q, got %v", "step 1", delta.Reasoning)
		}
	})

	t.Run("passes string content through unchanged", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		if len(resp.Choices) != 1 || resp.Choices[0].ChatStreamResponseChoice == nil || resp.Choices[0].ChatStreamResponseChoice.Delta == nil {
			t.Fatalf("expected 1 stream choice delta, got %+v", resp.Choices)
		}
		delta := resp.Choices[0].ChatStreamResponseChoice.Delta
		if delta.Content == nil || *delta.Content != "hello" {
			t.Fatalf("expected delta.content %q, got %v", "hello", delta.Content)
		}
		if delta.Reasoning != nil {
			t.Fatalf("expected nil delta.reasoning, got %q", *delta.Reasoning)
		}
	})

	t.Run("passes malformed frame through between valid deltas", func(t *testing.T) {
		frames := [][]byte{
			[]byte(`{"choices":[{"index":0,"delta":{"content":"first"}}]}`),
			[]byte(`{`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":"second"}}]}`),
		}

		var got []string
		for i, frame := range frames {
			var resp schemas.BifrostChatResponse
			_, _, bifrostErr := ContentArrayStreamResponseHandler(frame, &resp, nil, false, false)
			if bifrostErr != nil {
				t.Fatalf("frame %d unexpected error: %v", i, bifrostErr)
			}
			if len(resp.Choices) > 0 && resp.Choices[0].ChatStreamResponseChoice != nil && resp.Choices[0].ChatStreamResponseChoice.Delta != nil && resp.Choices[0].ChatStreamResponseChoice.Delta.Content != nil {
				got = append(got, *resp.Choices[0].ChatStreamResponseChoice.Delta.Content)
			}
		}

		if len(got) != 2 || got[0] != "first" || got[1] != "second" {
			t.Fatalf("expected deltas [first second], got %v", got)
		}
	})

	t.Run("rejects thinking block after text block", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"ALFA"},{"type":"thinking","thinking":[{"type":"text","text":"step 1"}]}]}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr == nil {
			t.Fatal("expected error for thinking block after text block, got nil")
		}
	})
}
