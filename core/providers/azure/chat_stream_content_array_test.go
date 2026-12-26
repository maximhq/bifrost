package azure

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// TestAzureChatCompletionStreamContentArray drives a thinking+text content-array chunk,
// a malformed frame, and a plain string-content chunk through the Azure OpenAI-compatible
// chat stream (gpt-4o, non-Anthropic branch, lenient handler) and asserts the malformed
// frame is logged and skipped without ending the stream.
func TestAzureChatCompletionStreamContentArray(t *testing.T) {
	var gotContent, gotReasoning strings.Builder
	var streamErr *schemas.BifrostError
	var sawFinishReason bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-ca","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me think. "}]},{"type":"text","text":"Hello "}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: {\n\n")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-ca","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"world"}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-ca","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider, err := NewAzureProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
	}, &authTestLogger{})
	if err != nil {
		t.Fatalf("NewAzureProvider: %v", err)
	}

	key := schemas.Key{
		Value:          *schemas.NewSecretVar("test-key"),
		Models:         []string{"*"},
		AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(server.URL)},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	passThrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passThrough, nil, key, &schemas.BifrostChatRequest{
		Model: "gpt-4o",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
	})
	if bifrostErr != nil {
		t.Fatalf("ChatCompletionStream: %+v", bifrostErr.Error)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for chunk := range stream {
			if chunk.BifrostError != nil {
				streamErr = chunk.BifrostError
				return
			}
			if chunk.BifrostChatResponse == nil || len(chunk.BifrostChatResponse.Choices) == 0 {
				continue
			}
			choice := chunk.BifrostChatResponse.Choices[0]
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				sawFinishReason = true
			}
			delta := choice.ChatStreamResponseChoice.Delta
			if delta == nil {
				continue
			}
			if delta.Content != nil {
				gotContent.WriteString(*delta.Content)
			}
			if delta.Reasoning != nil {
				gotReasoning.WriteString(*delta.Reasoning)
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stream did not terminate within 10s")
	}

	if !sawFinishReason {
		t.Error("no stream chunk arrived with FinishReason set")
	}

	if streamErr != nil {
		t.Fatalf("stream delivered an error: %+v", streamErr.Error)
	}
	if got := gotContent.String(); got != "Hello world" {
		t.Errorf("concatenated delta.content = %q, want %q", got, "Hello world")
	}
	if got := gotReasoning.String(); got != "Let me think. " {
		t.Errorf("concatenated delta.reasoning = %q, want %q", got, "Let me think. ")
	}
}

// TestAzureContentArrayStream mirrors TestMistralContentArray
// (core/providers/mistral/mistral_test.go) on the Azure OpenAI-compatible chat
// stream: a local SSE upstream emits thinking/text content-array deltas and the
// Azure path (LenientContentArrayStreamResponseHandler) must concatenate the
// complete answer text and the reasoning text, skipping malformed frames
// without surfacing an error to the caller.
func TestAzureContentArrayStream(t *testing.T) {
	cases := []struct {
		name          string
		deltas        []string
		wantText      string
		wantReasoning string
	}{
		{
			name: "ThinkingThenText",
			deltas: []string{
				`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me think. "}]}]}`,
				`{"content":[{"type":"text","text":"Hello "},{"type":"text","text":"world"}]}`,
			},
			wantText:      "Hello world",
			wantReasoning: "Let me think. ",
		},
		{
			name:     "TextArray",
			deltas:   []string{`{"role":"assistant","content":[{"type":"text","text":"Hello "},{"type":"text","text":"world"}]}`},
			wantText: "Hello world",
		},
		{
			name:     "TextArrayAcrossFrames",
			deltas:   []string{`{"content":[{"type":"text","text":"Hello "}]}`, `{"content":[{"type":"text","text":"world"}]}`},
			wantText: "Hello world",
		},
		{
			name: "MalformedFrameSkipped",
			deltas: []string{
				`{"content":[{"type":"text","text":"Hello "}]}`,
				"{",
				`{"content":[{"type":"text","text":"world"}]}`,
			},
			wantText: "Hello world",
		},
	}
	finishFrame := `{"id":"chatcmpl-ca","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frames := make([]string, 0, len(tc.deltas)+1)
			for _, delta := range tc.deltas {
				if delta == "{" {
					frames = append(frames, "{")
					continue
				}
				frames = append(frames, `{"id":"chatcmpl-ca","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":`+delta+`,"finish_reason":null}]}`)
			}
			frames = append(frames, finishFrame)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, f := range frames {
					_, _ = io.WriteString(w, "data: "+f+"\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider, err := NewAzureProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
			}, &authTestLogger{})
			if err != nil {
				t.Fatalf("NewAzureProvider: %v", err)
			}

			key := schemas.Key{
				Value:          *schemas.NewSecretVar("test-key"),
				Models:         []string{"*"},
				AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(server.URL)},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			passThrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return result, err
			}
			stream, bifrostErr := provider.ChatCompletionStream(ctx, passThrough, nil, key, &schemas.BifrostChatRequest{
				Model: "gpt-4o",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
			})
			if bifrostErr != nil {
				t.Fatalf("ChatCompletionStream: %+v", bifrostErr.Error)
			}

			var text, reasoning strings.Builder
			var streamErr *schemas.BifrostError
			var sawFinishReason bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				for chunk := range stream {
					if chunk.BifrostError != nil {
						streamErr = chunk.BifrostError
						return
					}
					if chunk.BifrostChatResponse == nil || len(chunk.BifrostChatResponse.Choices) == 0 {
						continue
					}
					choice := chunk.BifrostChatResponse.Choices[0]
					if choice.FinishReason != nil && *choice.FinishReason != "" {
						sawFinishReason = true
					}
					if choice.ChatStreamResponseChoice == nil {
						continue
					}
					delta := choice.Delta
					if delta == nil {
						continue
					}
					if delta.Content != nil {
						text.WriteString(*delta.Content)
					}
					if delta.Reasoning != nil {
						reasoning.WriteString(*delta.Reasoning)
					}
				}
			}()

			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("stream did not terminate within 10s")
			}

			if !sawFinishReason {
				t.Error("no stream chunk arrived with FinishReason set")
			}
			if streamErr != nil {
				t.Fatalf("stream delivered an error: %+v", streamErr.Error)
			}
			if got := text.String(); got != tc.wantText {
				t.Errorf("answer content lost: got %q, want %q", got, tc.wantText)
			}
			if got := reasoning.String(); got != tc.wantReasoning {
				t.Errorf("reasoning content lost: got %q, want %q", got, tc.wantReasoning)
			}
		})
	}
}
