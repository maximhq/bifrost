package utils

import (
	"strings"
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

	t.Run("returns unmarshal error and preserves raw response on malformed frame", func(t *testing.T) {
		body := []byte(`{`)
		var resp schemas.BifrostChatResponse
		_, rawResponse, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, true)
		if bifrostErr == nil {
			t.Fatal("expected unmarshal error for malformed frame, got nil")
		}
		if !bifrostErr.IsBifrostError || bifrostErr.Error == nil || bifrostErr.Error.Message != schemas.ErrProviderResponseUnmarshal {
			t.Fatalf("expected %q error, got %+v", schemas.ErrProviderResponseUnmarshal, bifrostErr)
		}
		if rawStr, ok := rawResponse.(string); !ok || rawStr != "{" {
			t.Fatalf("expected rawResponse %q, got %#v", "{", rawResponse)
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

	t.Run("returns error on numeric delta content", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":123}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr == nil {
			t.Fatal("expected error for numeric delta content, got nil")
		}
	})

	t.Run("returns error on content-array shape error", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":123}]}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := ContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr == nil {
			t.Fatal("expected error for content-array shape error, got nil")
		}
	})
}

func TestLenientContentArrayStreamResponseHandler(t *testing.T) {
	t.Run("passes malformed frame through between valid deltas", func(t *testing.T) {
		frames := [][]byte{
			[]byte(`{"choices":[{"index":0,"delta":{"content":"first"}}]}`),
			[]byte(`{`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":"second"}}]}`),
		}

		var got []string
		for i, frame := range frames {
			var resp schemas.BifrostChatResponse
			_, _, bifrostErr := LenientContentArrayStreamResponseHandler(frame, &resp, nil, false, false)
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

	t.Run("skips valid JSON frame with numeric delta content between valid deltas", func(t *testing.T) {
		frames := [][]byte{
			[]byte(`{"choices":[{"index":0,"delta":{"content":"first"}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":123}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":"second"}}]}`),
		}

		var got []string
		for i, frame := range frames {
			var resp schemas.BifrostChatResponse
			_, _, bifrostErr := LenientContentArrayStreamResponseHandler(frame, &resp, nil, false, false)
			if bifrostErr != nil {
				t.Fatalf("frame %d unexpected error: %v", i, bifrostErr)
			}
			if i == 1 && len(resp.Choices) != 0 {
				t.Fatalf("expected empty response choices for bad frame, got %+v", resp.Choices)
			}
			if len(resp.Choices) > 0 && resp.Choices[0].ChatStreamResponseChoice != nil && resp.Choices[0].ChatStreamResponseChoice.Delta != nil && resp.Choices[0].ChatStreamResponseChoice.Delta.Content != nil {
				got = append(got, *resp.Choices[0].ChatStreamResponseChoice.Delta.Content)
			}
		}

		if len(got) != 2 || got[0] != "first" || got[1] != "second" {
			t.Fatalf("expected deltas [first second], got %v", got)
		}
	})

	t.Run("skips trailing-junk frame without populating response", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":"bad"}}]}!`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := LenientContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		if len(resp.Choices) != 0 {
			t.Fatalf("expected empty choices for trailing-junk frame, got %+v", resp.Choices)
		}
	})

	t.Run("skips content-array shape error between valid deltas", func(t *testing.T) {
		frames := [][]byte{
			[]byte(`{"choices":[{"index":0,"delta":{"content":"first"}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":123}]}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":"second"}}]}`),
		}

		var got []string
		for i, frame := range frames {
			var resp schemas.BifrostChatResponse
			_, _, bifrostErr := LenientContentArrayStreamResponseHandler(frame, &resp, nil, false, false)
			if bifrostErr != nil {
				t.Fatalf("frame %d unexpected error: %v", i, bifrostErr)
			}
			if i == 1 && len(resp.Choices) != 0 {
				t.Fatalf("expected empty response choices for bad frame, got %+v", resp.Choices)
			}
			if len(resp.Choices) > 0 && resp.Choices[0].ChatStreamResponseChoice != nil && resp.Choices[0].ChatStreamResponseChoice.Delta != nil && resp.Choices[0].ChatStreamResponseChoice.Delta.Content != nil {
				got = append(got, *resp.Choices[0].ChatStreamResponseChoice.Delta.Content)
			}
		}

		if len(got) != 2 || got[0] != "first" || got[1] != "second" {
			t.Fatalf("expected deltas [first second], got %v", got)
		}
	})

	t.Run("skips thinking block after text block", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"ALFA"},{"type":"thinking","thinking":[{"type":"text","text":"step 1"}]}]}}]}`)
		var resp schemas.BifrostChatResponse
		_, _, bifrostErr := LenientContentArrayStreamResponseHandler(body, &resp, nil, false, false)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr)
		}
		if len(resp.Choices) != 0 {
			t.Fatalf("expected empty choices for thinking-after-text frame, got %+v", resp.Choices)
		}
	})

	t.Run("concatenates content and reasoning across malformed frame sequence", func(t *testing.T) {
		frames := [][]byte{
			[]byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"step 1"}]},{"type":"text","text":"ALFA"}]}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":123}]}}]}`),
			[]byte(`{"choices":[{"index":0,"delta":{"content":" BETA"}}]}`),
		}

		var content, reasoning strings.Builder
		for i, frame := range frames {
			var resp schemas.BifrostChatResponse
			_, _, bifrostErr := LenientContentArrayStreamResponseHandler(frame, &resp, nil, false, false)
			if bifrostErr != nil {
				t.Fatalf("frame %d unexpected error: %v", i, bifrostErr)
			}
			for _, choice := range resp.Choices {
				if choice.ChatStreamResponseChoice == nil || choice.ChatStreamResponseChoice.Delta == nil {
					continue
				}
				delta := choice.ChatStreamResponseChoice.Delta
				if delta.Content != nil {
					content.WriteString(*delta.Content)
				}
				if delta.Reasoning != nil {
					reasoning.WriteString(*delta.Reasoning)
				}
			}
		}

		if got := content.String(); got != "ALFA BETA" {
			t.Fatalf("expected concatenated delta.content %q, got %q", "ALFA BETA", got)
		}
		if got := reasoning.String(); got != "step 1" {
			t.Fatalf("expected concatenated delta.reasoning %q, got %q", "step 1", got)
		}
	})
}
