package utils

import (
	"fmt"
	"strings"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

type skippedFrameLogger struct {
	warns  []string
	debugs []string
}

func (l *skippedFrameLogger) Debug(msg string, args ...any) {
	l.debugs = append(l.debugs, fmt.Sprintf(msg, args...))
}

func (l *skippedFrameLogger) Info(string, ...any) {}

func (l *skippedFrameLogger) Warn(msg string, args ...any) {
	l.warns = append(l.warns, fmt.Sprintf(msg, args...))
}

func (l *skippedFrameLogger) Error(string, ...any)                   {}
func (l *skippedFrameLogger) Fatal(string, ...any)                   {}
func (l *skippedFrameLogger) SetLevel(schemas.LogLevel)              {}
func (l *skippedFrameLogger) SetOutputType(schemas.LoggerOutputType) {}
func (l *skippedFrameLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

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

	t.Run("logs warning and raw chunk at debug for each lenient skip branch", func(t *testing.T) {
		cases := []struct {
			name  string
			frame string
		}{
			{
				name:  "invalid JSON",
				frame: `{`,
			},
			{
				name:  "content-array shape error",
				frame: `{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":123}]}}]}`,
			},
			{
				name:  "final-decode failure",
				frame: `{"choices":[{"index":0,"delta":{"content":123}}]}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fake := &skippedFrameLogger{}
				prev := getLogger()
				SetLogger(fake)
				t.Cleanup(func() { SetLogger(prev) })

				var resp schemas.BifrostChatResponse
				_, _, bifrostErr := LenientContentArrayStreamResponseHandler([]byte(tc.frame), &resp, nil, false, false)
				if bifrostErr != nil {
					t.Fatalf("unexpected error: %v", bifrostErr)
				}
				if len(fake.warns) != 1 || !strings.HasPrefix(fake.warns[0], "Failed to parse stream response: ") {
					t.Fatalf("expected 1 warn prefixed %q, got %q", "Failed to parse stream response: ", fake.warns)
				}
				wantDebug := "Skipped stream response chunk: " + tc.frame
				if len(fake.debugs) != 1 || fake.debugs[0] != wantDebug {
					t.Fatalf("expected 1 debug equal to %q, got %q", wantDebug, fake.debugs)
				}
			})
		}
	})
}

// Benchmarks for the content-array stream response handler.
//
// Every chat stream chunk whose delta.content is a text/thinking array passes
// through normalizeContentArrayStreamContent before it is decoded, so the
// per-chunk cost of the normalizer (gjson walk over the array, one rebuild of
// the choices array, delta.reasoning synthesis) is on the request path for
// every provider that wires this handler. Track it on its own, separate from
// the SSE framing loop.
//
// Run:
//
//	go test ./core/providers/utils/ -bench BenchmarkContentArrayStreamResponseHandler -benchmem

const benchPlainStringChunk = `{"choices":[{"index":0,"delta":{"content":"incrementally streamed token"}}]}`

const benchContentArrayChunk = `{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me think. "}]},{"type":"text","text":"Hello "}]}}]}`

func BenchmarkContentArrayStreamResponseHandler(b *testing.B) {
	b.Run("plain_string_chunk", func(b *testing.B) {
		body := []byte(benchPlainStringChunk)
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			var response schemas.BifrostChatResponse
			if _, _, err := ContentArrayStreamResponseHandler(body, &response, nil, false, false); err != nil {
				b.Fatalf("plain string chunk: %v", err)
			}
		}
	})

	b.Run("content_array_thinking_and_text", func(b *testing.B) {
		body := []byte(benchContentArrayChunk)
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			var response schemas.BifrostChatResponse
			if _, _, err := ContentArrayStreamResponseHandler(body, &response, nil, false, false); err != nil {
				b.Fatalf("content array chunk: %v", err)
			}
		}
	})
}
