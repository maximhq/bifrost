package bedrock

import (
	"context"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// Bedrock Converse mirrors Anthropic's block structure, so a turn interrupted by
// a server-side tool comes back as sibling text blocks. choices[].message.content
// is typed string|null on the chat completions surface
// (openai-openapi ChatCompletionResponseMessage), so every text block has to fold
// into one string. The join is empty to match the streaming path, which forwards
// each text delta through without inserting a separator.
func TestMultiTextBlock_CollapsesToStringOnChatSurface(t *testing.T) {
	raw := `{
  "output": {
    "message": {
      "role": "assistant",
      "content": [
        { "text": "I'll compute 50! for you." },
        { "text": "**50! = 30,414,093,201,713,378,043,612,608,166,064,768,844,377,641,568,960,512,000,000,000,000**" }
      ]
    }
  },
  "stopReason": "end_turn",
  "usage": { "inputTokens": 12, "outputTokens": 40, "totalTokens": 52 }
}`

	var resp BedrockConverseResponse
	if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
	if err != nil {
		t.Fatalf("ToBifrostChatResponse: %v", err)
	}
	if bifrostResp == nil || len(bifrostResp.Choices) == 0 {
		t.Fatal("ToBifrostChatResponse returned no choices")
	}

	content := bifrostResp.Choices[0].Message.Content
	if content == nil {
		t.Fatal("assistant message has no content")
	}
	if content.ContentStr == nil {
		t.Fatalf("content did not collapse to a string; blocks = %+v", content.ContentBlocks)
	}
	if len(content.ContentBlocks) != 0 {
		t.Errorf("content blocks survived alongside the string: %+v", content.ContentBlocks)
	}

	got := *content.ContentStr
	for _, want := range []string{"I'll compute 50! for you.", "**50! = 30,414,093,201,713,378,043,612,608,166,064,768,844,377,641,568,960,512,000,000,000,000**"} {
		if !strings.Contains(got, want) {
			t.Errorf("joined content lost a segment.\n got: %q\nwant substring: %q", got, want)
		}
	}

	out, err := sonic.Marshal(bifrostResp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	if ct := gjson.GetBytes(out, "choices.0.message.content"); ct.Type != gjson.String {
		t.Errorf("wire content is %s, want a JSON string: %s", ct.Type, ct.Raw)
	}
}

// Unlike Anthropic's converter, Bedrock's also emits file blocks for document
// content, which have no string representation. A mixed response must keep the
// array shape rather than silently dropping the document.
func TestMultiTextBlock_NonTextBlocksKeepArrayShape(t *testing.T) {
	raw := `{
  "output": {
    "message": {
      "role": "assistant",
      "content": [
        { "text": "Here is the report." },
        { "document": { "name": "report", "format": "pdf", "source": { "bytes": "JVBERi0=" } } }
      ]
    }
  },
  "stopReason": "end_turn",
  "usage": { "inputTokens": 5, "outputTokens": 9, "totalTokens": 14 }
}`

	var resp BedrockConverseResponse
	if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
	if err != nil {
		t.Fatalf("ToBifrostChatResponse: %v", err)
	}

	content := bifrostResp.Choices[0].Message.Content
	if content == nil {
		t.Fatal("assistant message has no content")
	}
	if content.ContentStr != nil {
		t.Errorf("a document block was folded into a string, losing the file: %q", *content.ContentStr)
	}
	if len(content.ContentBlocks) != 2 {
		t.Fatalf("expected both blocks preserved, got %d: %+v", len(content.ContentBlocks), content.ContentBlocks)
	}
}

// A single text block must keep collapsing exactly as before.
func TestMultiTextBlock_SingleBlockUnchanged(t *testing.T) {
	raw := `{
  "output": {
    "message": {
      "role": "assistant",
      "content": [{ "text": "just one block" }]
    }
  },
  "stopReason": "end_turn",
  "usage": { "inputTokens": 3, "outputTokens": 4, "totalTokens": 7 }
}`

	var resp BedrockConverseResponse
	if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
	if err != nil {
		t.Fatalf("ToBifrostChatResponse: %v", err)
	}

	content := bifrostResp.Choices[0].Message.Content
	if content == nil || content.ContentStr == nil {
		t.Fatal("single text block did not collapse to a string")
	}
	if *content.ContentStr != "just one block" {
		t.Errorf("content = %q, want %q", *content.ContentStr, "just one block")
	}
}

// A Converse response can carry no usable content at all: an empty content
// array, empty text blocks, reasoning only, blocks this converter does not
// surface, or no output member. Without tool calls the chat surface still
// needs a string content ("" rather than null) and a finish_reason, so an
// empty stopReason defaults from what the turn produced. A tool-call-only
// turn keeps content null, as OpenAI-shaped clients expect.
func TestToBifrostChatResponse_EmptyContentAndStopReason(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		wantContent   *string // nil means JSON null
		wantFinish    string
		wantToolCalls int
		wantReasoning bool
	}{
		{
			name:        "empty content array and empty stop reason",
			raw:         `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
			wantContent: schemas.Ptr(""),
			wantFinish:  "stop",
		},
		{
			name:        "only empty text block",
			raw:         `{"output":{"message":{"role":"assistant","content":[{"text":""}]}},"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
			wantContent: schemas.Ptr(""),
			wantFinish:  "stop",
		},
		{
			name:          "only reasoning and empty stop reason",
			raw:           `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"thinking","signature":"sig"}}}]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":2,"totalTokens":5}}`,
			wantContent:   schemas.Ptr(""),
			wantFinish:    "stop",
			wantReasoning: true,
		},
		{
			name:        "only unhandled block and empty stop reason",
			raw:         `{"output":{"message":{"role":"assistant","content":[{}]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
			wantContent: schemas.Ptr(""),
			wantFinish:  "stop",
		},
		{
			name:          "only tool use and empty stop reason",
			raw:           `{"output":{"message":{"role":"assistant","content":[{"toolUse":{"toolUseId":"tool-1","name":"get_weather","input":{"city":"Paris"}}}]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":4,"totalTokens":7}}`,
			wantContent:   nil,
			wantFinish:    "tool_calls",
			wantToolCalls: 1,
		},
		{
			name:        "missing output and empty stop reason",
			raw:         `{"stopReason":"","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
			wantContent: schemas.Ptr(""),
			wantFinish:  "stop",
		},
		{
			name:        "missing output with end turn",
			raw:         `{"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
			wantContent: schemas.Ptr(""),
			wantFinish:  "stop",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp BedrockConverseResponse
			if err := sonic.Unmarshal([]byte(tt.raw), &resp); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}

			bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
			if err != nil {
				t.Fatalf("ToBifrostChatResponse: %v", err)
			}
			if bifrostResp == nil || len(bifrostResp.Choices) != 1 {
				t.Fatalf("expected one choice, got %+v", bifrostResp)
			}
			choice := bifrostResp.Choices[0]
			if choice.FinishReason == nil || *choice.FinishReason != tt.wantFinish {
				t.Errorf("finish_reason = %v, want %q", choice.FinishReason, tt.wantFinish)
			}
			if choice.Message == nil || choice.Message.Content == nil {
				t.Fatal("assistant message has no content")
			}
			content := choice.Message.Content
			if tt.wantContent == nil {
				if content.ContentStr != nil || len(content.ContentBlocks) != 0 {
					t.Errorf("content = %v / %+v, want null for a tool-call-only turn", content.ContentStr, content.ContentBlocks)
				}
			} else {
				if content.ContentStr == nil || *content.ContentStr != *tt.wantContent {
					t.Errorf("content = %v, want %q", content.ContentStr, *tt.wantContent)
				}
				if len(content.ContentBlocks) != 0 {
					t.Errorf("content blocks = %+v, want none", content.ContentBlocks)
				}
			}

			var toolCalls int
			var reasoning bool
			if choice.Message.ChatAssistantMessage != nil {
				toolCalls = len(choice.Message.ChatAssistantMessage.ToolCalls)
				reasoning = len(choice.Message.ChatAssistantMessage.ReasoningDetails) > 0
			}
			if toolCalls != tt.wantToolCalls {
				t.Errorf("tool calls = %d, want %d", toolCalls, tt.wantToolCalls)
			}
			if reasoning != tt.wantReasoning {
				t.Errorf("reasoning details present = %v, want %v", reasoning, tt.wantReasoning)
			}

			out, err := sonic.Marshal(bifrostResp)
			if err != nil {
				t.Fatalf("marshal response: %v", err)
			}
			wireContent := gjson.GetBytes(out, "choices.0.message.content")
			if tt.wantContent == nil {
				if wireContent.Type != gjson.Null {
					t.Errorf("wire content is %s, want JSON null: %s", wireContent.Type, out)
				}
			} else if wireContent.Type != gjson.String || wireContent.String() != *tt.wantContent {
				t.Errorf("wire content is %s %q, want JSON string %q: %s", wireContent.Type, wireContent.String(), *tt.wantContent, out)
			}
			if got := gjson.GetBytes(out, "choices.0.finish_reason").String(); got != tt.wantFinish {
				t.Errorf("wire finish_reason = %q, want %q: %s", got, tt.wantFinish, out)
			}
		})
	}
}

// Defaulting an empty turn's content and finish_reason must not drop its
// token accounting: Converse reports usage on the same response, and
// ToBifrostChatResponse maps it onto the chat surface (inputTokens ->
// prompt_tokens, outputTokens -> completion_tokens, totalTokens ->
// total_tokens), folding cache read/write tokens back into prompt_tokens
// because Converse excludes them from inputTokens. This pins that mapping
// for the empty-content turn this change defaults, so usage stays non-empty
// and correct there, not only on ordinary text turns.
func TestToBifrostChatResponse_EmptyContentKeepsUsage(t *testing.T) {
	tests := []struct {
		name           string
		raw            string
		wantPrompt     int
		wantCompletion int
		wantTotal      int
		wantCacheRead  int
		wantCacheWrite int
		wantWrite5m    int
		wantWrite1h    int
	}{
		{
			name:           "empty content and empty stop reason with usage",
			raw:            `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"","usage":{"inputTokens":11,"outputTokens":7,"totalTokens":18}}`,
			wantPrompt:     11,
			wantCompletion: 7,
			wantTotal:      18,
		},
		{
			name:           "missing output with cached usage",
			raw:            `{"stopReason":"","usage":{"inputTokens":10,"outputTokens":5,"totalTokens":42,"cacheReadInputTokens":20,"cacheWriteInputTokens":7,"cacheDetails":[{"inputTokens":4,"ttl":"5m"},{"inputTokens":3,"ttl":"1h"}]}}`,
			wantPrompt:     37, // 10 input + 20 cache read + 7 cache write
			wantCompletion: 5,
			wantTotal:      42,
			wantCacheRead:  20,
			wantCacheWrite: 7,
			wantWrite5m:    4,
			wantWrite1h:    3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp BedrockConverseResponse
			if err := sonic.Unmarshal([]byte(tt.raw), &resp); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			if resp.Usage == nil {
				t.Fatal("fixture lost its usage on unmarshal")
			}

			bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
			if err != nil {
				t.Fatalf("ToBifrostChatResponse: %v", err)
			}
			if bifrostResp.Usage == nil {
				t.Fatal("usage is nil, want the Converse usage mapped onto the chat response")
			}
			usage := bifrostResp.Usage
			if usage.PromptTokens != tt.wantPrompt || usage.CompletionTokens != tt.wantCompletion || usage.TotalTokens != tt.wantTotal {
				t.Errorf("usage = prompt %d, completion %d, total %d; want prompt %d, completion %d, total %d",
					usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
					tt.wantPrompt, tt.wantCompletion, tt.wantTotal)
			}
			if tt.wantCacheRead == 0 && tt.wantCacheWrite == 0 {
				if usage.PromptTokensDetails != nil {
					t.Errorf("prompt token details = %+v, want none without cached tokens", usage.PromptTokensDetails)
				}
			} else {
				details := usage.PromptTokensDetails
				if details == nil {
					t.Fatal("prompt token details missing for cached usage")
				}
				if details.CachedReadTokens != tt.wantCacheRead || details.CachedWriteTokens != tt.wantCacheWrite {
					t.Errorf("cached tokens = read %d, write %d; want read %d, write %d",
						details.CachedReadTokens, details.CachedWriteTokens, tt.wantCacheRead, tt.wantCacheWrite)
				}
				if details.CachedWriteTokenDetails == nil {
					t.Fatal("cached write token details missing")
				}
				if details.CachedWriteTokenDetails.CachedWriteTokens5m != tt.wantWrite5m ||
					details.CachedWriteTokenDetails.CachedWriteTokens1h != tt.wantWrite1h {
					t.Errorf("cached write breakdown = 5m %d, 1h %d; want 5m %d, 1h %d",
						details.CachedWriteTokenDetails.CachedWriteTokens5m,
						details.CachedWriteTokenDetails.CachedWriteTokens1h,
						tt.wantWrite5m, tt.wantWrite1h)
				}
			}

			out, err := sonic.Marshal(bifrostResp)
			if err != nil {
				t.Fatalf("marshal response: %v", err)
			}
			wire := gjson.GetBytes(out, "usage")
			if !wire.Exists() || wire.Type == gjson.Null {
				t.Fatalf("wire usage missing or null: %s", out)
			}
			if got := wire.Get("prompt_tokens").Int(); got != int64(tt.wantPrompt) {
				t.Errorf("wire usage.prompt_tokens = %d, want %d: %s", got, tt.wantPrompt, out)
			}
			if got := wire.Get("completion_tokens").Int(); got != int64(tt.wantCompletion) {
				t.Errorf("wire usage.completion_tokens = %d, want %d: %s", got, tt.wantCompletion, out)
			}
			if got := wire.Get("total_tokens").Int(); got != int64(tt.wantTotal) {
				t.Errorf("wire usage.total_tokens = %d, want %d: %s", got, tt.wantTotal, out)
			}
		})
	}
}

// BenchmarkToBifrostChatResponseEmptyContent measures the Converse -> chat
// conversion for an ordinary text turn against the empty-content turns whose
// content and finish_reason are defaulted, so the cost of the defaulting on
// the common path is visible next to the path it exists for.
func BenchmarkToBifrostChatResponseEmptyContent(b *testing.B) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "ordinary",
			raw:  `{"output":{"message":{"role":"assistant","content":[{"text":"hello"}]}},"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":1,"totalTokens":4}}`,
		},
		{
			name: "empty_content_empty_stop_reason",
			raw:  `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":0,"totalTokens":3}}`,
		},
		{
			name: "tool_use_empty_stop_reason",
			raw:  `{"output":{"message":{"role":"assistant","content":[{"toolUse":{"toolUseId":"tool-1","name":"get_weather","input":{"city":"Paris"}}}]}},"stopReason":"","usage":{"inputTokens":3,"outputTokens":4,"totalTokens":7}}`,
		},
	}

	for _, tc := range cases {
		var resp BedrockConverseResponse
		if err := sonic.Unmarshal([]byte(tc.raw), &resp); err != nil {
			b.Fatalf("unmarshal fixture: %v", err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), "global.anthropic.claude-opus-4-7")
				if err != nil {
					b.Fatal(err)
				}
				if bifrostResp == nil || len(bifrostResp.Choices) != 1 {
					b.Fatalf("expected one choice, got %+v", bifrostResp)
				}
			}
		})
	}
}


// TestToBifrostChatResponse_TextBearingSuccessKeepsContentFinishReasonAndUsage
// guards the ordinary text-bearing Converse success against the empty-content
// defaulting: content, finish_reason and usage must pass through unchanged,
// whether the model is named by foundation model id or inference profile ARN.
func TestToBifrostChatResponse_TextBearingSuccessKeepsContentFinishReasonAndUsage(t *testing.T) {
	raw := `{"output":{"message":{"role":"assistant","content":[{"text":"hello from bedrock"}]}},"stopReason":"end_turn","usage":{"inputTokens":9,"outputTokens":4,"totalTokens":13}}`
	tests := []struct {
		name  string
		model string
	}{
		{name: "foundation model id", model: "anthropic.claude-opus-4-7"},
		{name: "inference profile arn", model: "arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.anthropic.claude-opus-4-7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp BedrockConverseResponse
			if err := sonic.Unmarshal([]byte(raw), &resp); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), tt.model)
			if err != nil {
				t.Fatalf("ToBifrostChatResponse: %v", err)
			}
			if bifrostResp == nil || len(bifrostResp.Choices) != 1 {
				t.Fatalf("expected one choice, got %+v", bifrostResp)
			}
			choice := bifrostResp.Choices[0]
			if choice.Message == nil || choice.Message.Content == nil || choice.Message.Content.ContentStr == nil || *choice.Message.Content.ContentStr != "hello from bedrock" {
				t.Errorf("content = %+v, want %q", choice.Message, "hello from bedrock")
			}
			if choice.FinishReason == nil || *choice.FinishReason != "stop" {
				t.Errorf("finish_reason = %v, want %q", choice.FinishReason, "stop")
			}
			if bifrostResp.Usage == nil || bifrostResp.Usage.PromptTokens != 9 || bifrostResp.Usage.CompletionTokens != 4 || bifrostResp.Usage.TotalTokens != 13 {
				t.Errorf("usage = %+v, want prompt 9, completion 4, total 13", bifrostResp.Usage)
			}
			out, err := sonic.Marshal(bifrostResp)
			if err != nil {
				t.Fatalf("marshal response: %v", err)
			}
			if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != "hello from bedrock" {
				t.Errorf("wire content = %q, want %q: %s", got, "hello from bedrock", out)
			}
			if got := gjson.GetBytes(out, "choices.0.finish_reason").String(); got != "stop" {
				t.Errorf("wire finish_reason = %q, want %q: %s", got, "stop", out)
			}
			if got := gjson.GetBytes(out, "usage.prompt_tokens").Int(); got != 9 {
				t.Errorf("wire usage.prompt_tokens = %d, want 9: %s", got, out)
			}
			if got := gjson.GetBytes(out, "usage.completion_tokens").Int(); got != 4 {
				t.Errorf("wire usage.completion_tokens = %d, want 4: %s", got, out)
			}
			if got := gjson.GetBytes(out, "usage.total_tokens").Int(); got != 13 {
				t.Errorf("wire usage.total_tokens = %d, want 13: %s", got, out)
			}
		})
	}
}
