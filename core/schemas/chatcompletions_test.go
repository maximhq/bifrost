package schemas

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ChatParameters' reasoning union accepts clients that mirror the same
// directive in both spellings (flat reasoning_* shorthand plus the reasoning
// object) and canonicalizes to the object form, while still rejecting
// contradictory values. Agents built on ai-sdk are known to emit every vendor
// dialect at once — reasoning_effort and reasoning.effort carrying the same
// value — and the previous "both present" rejection 400'd those requests
// before routing.
func TestChatParametersReasoningUnion(t *testing.T) {
	t.Run("duplicate spellings with equal values are accepted", func(t *testing.T) {
		var cp ChatParameters
		err := Unmarshal([]byte(`{"reasoning_effort":"high","reasoning":{"effort":"high"}}`), &cp)
		if err != nil {
			t.Fatalf("equal duplicate effort should decode, got %v", err)
		}
		if cp.Reasoning == nil || cp.Reasoning.Effort == nil || *cp.Reasoning.Effort != "high" {
			t.Fatalf("effort should canonicalize onto the reasoning object, got %+v", cp.Reasoning)
		}

		// Re-encoding must carry exactly one spelling so the union invariant
		// still holds on the wire.
		out, err := json.Marshal(&cp)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(out), "reasoning_effort") {
			t.Fatalf("marshalled payload should drop the shorthand, got %s", out)
		}
	})

	t.Run("conflicting effort values are rejected", func(t *testing.T) {
		var cp ChatParameters
		err := Unmarshal([]byte(`{"reasoning_effort":"high","reasoning":{"effort":"max"}}`), &cp)
		if err == nil {
			t.Fatal("conflicting effort values should error")
		}
		if !strings.Contains(err.Error(), "conflicts with reasoning.effort") {
			t.Fatalf("error should name the conflict, got %v", err)
		}
	})

	t.Run("shorthand and object max_tokens agree", func(t *testing.T) {
		var cp ChatParameters
		err := Unmarshal([]byte(`{"reasoning_max_tokens":2048,"reasoning":{"max_tokens":2048}}`), &cp)
		if err != nil {
			t.Fatalf("equal duplicate max_tokens should decode, got %v", err)
		}
		if cp.Reasoning == nil || cp.Reasoning.MaxTokens == nil || *cp.Reasoning.MaxTokens != 2048 {
			t.Fatalf("max_tokens should canonicalize onto the reasoning object, got %+v", cp.Reasoning)
		}
	})

	t.Run("conflicting max_tokens values are rejected", func(t *testing.T) {
		var cp ChatParameters
		err := Unmarshal([]byte(`{"reasoning_max_tokens":2048,"reasoning":{"max_tokens":4096}}`), &cp)
		if err == nil {
			t.Fatal("conflicting max_tokens values should error")
		}
	})

	t.Run("duplicate display agrees, conflict rejected", func(t *testing.T) {
		var cp ChatParameters
		if err := Unmarshal([]byte(`{"reasoning_display":"summarized","reasoning":{"display":"summarized"}}`), &cp); err != nil {
			t.Fatalf("equal duplicate display should decode, got %v", err)
		}
		if err := Unmarshal([]byte(`{"reasoning_display":"summarized","reasoning":{"display":"omitted"}}`), &cp); err == nil {
			t.Fatal("conflicting display values should error")
		}
	})

	t.Run("single-spelling requests keep working", func(t *testing.T) {
		var shorthand, object ChatParameters
		if err := Unmarshal([]byte(`{"reasoning_effort":"low"}`), &shorthand); err != nil {
			t.Fatalf("shorthand-only decode: %v", err)
		}
		if err := Unmarshal([]byte(`{"reasoning":{"effort":"low"}}`), &object); err != nil {
			t.Fatalf("object-only decode: %v", err)
		}
		if shorthand.Reasoning == nil || object.Reasoning == nil ||
			*shorthand.Reasoning.Effort != "low" || *object.Reasoning.Effort != "low" {
			t.Fatal("both single-spelling forms should decode to the same canonical state")
		}
	})
}

// Azure OpenAI decorates a chat completion with a top-level prompt_filter_results
// array and a per-choice content_filter_results object. Clients read them to tell
// "filtered" from "empty", so a response must round-trip them untouched.
func TestChatResponsePreservesAzureContentFilterAnnotations(t *testing.T) {
	const upstream = `{
		"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o",
		"prompt_filter_results":[{"prompt_index":0,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}],
		"choices":[{"index":0,"finish_reason":"stop",
			"message":{"role":"assistant","content":"hello"},
			"content_filter_results":{"violence":{"filtered":false,"severity":"safe"}}}],
		"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

	var resp BifrostChatResponse
	if err := Unmarshal([]byte(upstream), &resp); err != nil {
		t.Fatalf("decode azure response: %v", err)
	}
	out, err := json.Marshal(&resp)
	if err != nil {
		t.Fatalf("encode response: %v", err)
	}

	var got struct {
		PromptFilterResults []struct {
			ContentFilterResults map[string]struct {
				Severity string `json:"severity"`
			} `json:"content_filter_results"`
		} `json:"prompt_filter_results"`
		Choices []struct {
			ContentFilterResults map[string]struct {
				Severity string `json:"severity"`
			} `json:"content_filter_results"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("re-decode %s: %v", out, err)
	}
	if len(got.PromptFilterResults) != 1 || got.PromptFilterResults[0].ContentFilterResults["hate"].Severity != "safe" {
		t.Fatalf("prompt_filter_results was dropped: %s", out)
	}
	if len(got.Choices) != 1 || got.Choices[0].ContentFilterResults["violence"].Severity != "safe" {
		t.Fatalf("choice content_filter_results was dropped: %s", out)
	}

	t.Run("responses without annotations stay unchanged", func(t *testing.T) {
		var plain BifrostChatResponse
		if err := Unmarshal([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}]}`), &plain); err != nil {
			t.Fatalf("decode: %v", err)
		}
		enc, err := json.Marshal(&plain)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if strings.Contains(string(enc), "filter_results") {
			t.Fatalf("annotation keys leaked into a response that had none: %s", enc)
		}
	})
}

// OpenRouter returns generated images on message.images / delta.images beside a
// string content. Decoding dropped the array: image tokens billed, no image returned.
func TestChatResponsePreservesGeneratedImages(t *testing.T) {
	const imageURL = "data:image/png;base64,iVBORw0KGgo="
	const images = `"images":[{"type":"image_url","image_url":{"url":"` + imageURL + `"}}]`

	type wireMessage struct {
		Content *string `json:"content"`
		Images  []struct {
			Type     string `json:"type"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		} `json:"images"`
	}
	roundTrip := func(t *testing.T, upstream string) wireMessage {
		t.Helper()
		var resp BifrostChatResponse
		if err := Unmarshal([]byte(upstream), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out, err := json.Marshal(&resp)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		var got struct {
			Choices []struct {
				Message wireMessage `json:"message"`
				Delta   wireMessage `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("re-decode %s: %v", out, err)
		}
		if len(got.Choices) != 1 {
			t.Fatalf("expected one choice: %s", out)
		}
		if strings.Contains(upstream, `"delta"`) {
			return got.Choices[0].Delta
		}
		return got.Choices[0].Message
	}
	assertImage := func(t *testing.T, msg wireMessage) {
		t.Helper()
		if len(msg.Images) != 1 || msg.Images[0].Type != "image_url" || msg.Images[0].ImageURL.URL != imageURL {
			t.Fatalf("generated image was dropped, got images %+v", msg.Images)
		}
	}

	t.Run("message with text keeps images and string content", func(t *testing.T) {
		msg := roundTrip(t, `{"id":"gen-1","object":"chat.completion","created":1,"model":"google/gemini-2.5-flash-image",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Here you go",`+images+`}}]}`)
		assertImage(t, msg)
		if msg.Content == nil || *msg.Content != "Here you go" {
			t.Fatalf("content must stay a string, got %v", msg.Content)
		}
	})

	t.Run("image-only message keeps images", func(t *testing.T) {
		assertImage(t, roundTrip(t, `{"id":"gen-1","object":"chat.completion","created":1,"model":"google/gemini-2.5-flash-image",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":null,`+images+`}}]}`))
	})

	t.Run("stream delta keeps images", func(t *testing.T) {
		assertImage(t, roundTrip(t, `{"id":"gen-1","object":"chat.completion.chunk","created":1,"model":"google/gemini-2.5-flash-image",
			"choices":[{"index":0,"finish_reason":null,"delta":{"role":"assistant","content":"",`+images+`}}]}`))
	})
}

// reasoning.mode ("standard" | "pro") is an OpenAI Responses-only knob that chat
// callers send inside the reasoning object, next to effort.
func TestChatParametersReasoningMode(t *testing.T) {
	var cp ChatParameters
	if err := Unmarshal([]byte(`{"reasoning":{"effort":"high","mode":"pro"}}`), &cp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cp.Reasoning == nil || cp.Reasoning.Mode == nil || *cp.Reasoning.Mode != "pro" {
		t.Fatalf("reasoning.mode should decode, got %+v", cp.Reasoning)
	}
	if cp.Reasoning.Effort == nil || *cp.Reasoning.Effort != "high" {
		t.Fatalf("reasoning.effort should decode alongside mode, got %+v", cp.Reasoning)
	}
}

func TestBifrostLLMUsageNormalizeReasoningTokens(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want *int
	}{
		{"sgl top-level", `{"completion_tokens":300,"reasoning_tokens":180}`, Ptr(180)},
		{"openai nested", `{"completion_tokens":300,"completion_tokens_details":{"reasoning_tokens":180}}`, Ptr(180)},
		{"nested wins over top-level", `{"completion_tokens_details":{"reasoning_tokens":180},"reasoning_tokens":7}`, Ptr(180)},
		{"zero top-level leaves details nil", `{"completion_tokens":300,"reasoning_tokens":0}`, nil},
		{"absent", `{"completion_tokens":300}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u BifrostLLMUsage
			if err := Unmarshal([]byte(tc.in), &u); err != nil {
				t.Fatal(err)
			}
			u.NormalizeReasoningTokens()
			if u.ReasoningTokens != 0 {
				t.Fatalf("expected top-level reasoning_tokens cleared, got %d", u.ReasoningTokens)
			}
			if tc.want == nil {
				if u.CompletionTokensDetails != nil {
					t.Fatalf("expected nil completion_tokens_details, got %+v", u.CompletionTokensDetails)
				}
				return
			}
			if u.CompletionTokensDetails == nil || u.CompletionTokensDetails.ReasoningTokens != *tc.want {
				t.Fatalf("expected reasoning_tokens=%d, got %+v", *tc.want, u.CompletionTokensDetails)
			}
		})
	}
	var nilUsage *BifrostLLMUsage
	nilUsage.NormalizeReasoningTokens()
}

func BenchmarkBifrostLLMUsageUnmarshal(b *testing.B) {
	cases := map[string][]byte{
		"openai": []byte(`{"prompt_tokens":1200,"completion_tokens":300,"total_tokens":1500,"prompt_tokens_details":{"cached_tokens":1024,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":180,"audio_tokens":0,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}}`),
		"sgl":    []byte(`{"prompt_tokens":1200,"completion_tokens":300,"total_tokens":1500,"prompt_tokens_details":{"cached_tokens":1024},"reasoning_tokens":180}`),
	}
	for name, data := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var u BifrostLLMUsage
				if err := Unmarshal(data, &u); err != nil {
					b.Fatal(err)
				}
				u.NormalizeReasoningTokens()
			}
		})
	}
}

// OpenAI-compatible clients such as the AI SDK's openai-compatible provider put
// cache_control on the message object rather than on a content block. The marker
// must survive decoding as the same breakpoint on the message's last block, or no
// provider ever sees it and the prompt is never cached.
func TestChatMessageUnmarshalMessageLevelCacheControl(t *testing.T) {
	decode := func(t *testing.T, raw string) ChatMessage {
		t.Helper()
		var msg ChatMessage
		if err := Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return msg
	}

	t.Run("string content becomes one marked text block", func(t *testing.T) {
		msg := decode(t, `{"role":"system","content":"You are a coding agent.","cache_control":{"type":"ephemeral"}}`)
		if msg.Content == nil || msg.Content.ContentStr != nil || len(msg.Content.ContentBlocks) != 1 {
			t.Fatalf("expected one content block, got %+v", msg.Content)
		}
		block := msg.Content.ContentBlocks[0]
		if block.Type != ChatContentBlockTypeText || block.Text == nil || *block.Text != "You are a coding agent." {
			t.Fatalf("block should carry the original text, got %+v", block)
		}
		if block.CacheControl == nil || block.CacheControl.Type != CacheControlTypeEphemeral {
			t.Fatalf("block should carry the marker, got %+v", block.CacheControl)
		}
	})

	t.Run("marker lands on the last block and ttl is kept", func(t *testing.T) {
		msg := decode(t, `{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"cache_control":{"type":"ephemeral","ttl":"1h"}}`)
		blocks := msg.Content.ContentBlocks
		if blocks[0].CacheControl != nil {
			t.Fatalf("first block should stay unmarked, got %+v", blocks[0].CacheControl)
		}
		if blocks[1].CacheControl == nil || blocks[1].CacheControl.TTL == nil || *blocks[1].CacheControl.TTL != "1h" {
			t.Fatalf("last block should carry the marker with its ttl, got %+v", blocks[1].CacheControl)
		}
	})

	t.Run("a block marker the client set wins", func(t *testing.T) {
		msg := decode(t, `{"role":"user","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"1h"}}],"cache_control":{"type":"ephemeral"}}`)
		got := msg.Content.ContentBlocks[0].CacheControl
		if got == nil || got.TTL == nil || *got.TTL != "1h" {
			t.Fatalf("block marker should be kept as sent, got %+v", got)
		}
	})

	t.Run("tool result string content is marked", func(t *testing.T) {
		msg := decode(t, `{"role":"tool","tool_call_id":"call_1","content":"2 notes.txt","cache_control":{"type":"ephemeral"}}`)
		if msg.ChatToolMessage == nil || msg.ChatToolMessage.ToolCallID == nil || *msg.ChatToolMessage.ToolCallID != "call_1" {
			t.Fatalf("tool fields should decode, got %+v", msg.ChatToolMessage)
		}
		if len(msg.Content.ContentBlocks) != 1 || msg.Content.ContentBlocks[0].CacheControl == nil {
			t.Fatalf("tool content should carry the marker, got %+v", msg.Content)
		}
	})

	t.Run("assistant tool call without content takes the marker", func(t *testing.T) {
		msg := decode(t, `{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"call_2","type":"function","function":{"name":"bash","arguments":"{}"}}],"cache_control":{"type":"ephemeral"}}`)
		calls := msg.ChatAssistantMessage.ToolCalls
		if calls[0].CacheControl != nil || calls[1].CacheControl == nil {
			t.Fatalf("only the last tool call should carry the marker, got %+v / %+v", calls[0].CacheControl, calls[1].CacheControl)
		}
	})

	t.Run("assistant tool call with empty string content takes the marker", func(t *testing.T) {
		msg := decode(t, `{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}],"cache_control":{"type":"ephemeral"}}`)
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != "" || msg.Content.ContentBlocks != nil {
			t.Fatalf("empty content should stay an empty string, got %+v", msg.Content)
		}
		if calls := msg.ChatAssistantMessage.ToolCalls; calls[0].CacheControl == nil {
			t.Fatalf("the last tool call should carry the marker, got %+v", calls[0].CacheControl)
		}
	})

	t.Run("nowhere to put it is not an error", func(t *testing.T) {
		msg := decode(t, `{"role":"assistant","content":null,"cache_control":{"type":"ephemeral"}}`)
		if msg.Content != nil && len(msg.Content.ContentBlocks) > 0 {
			t.Fatalf("no block should be invented, got %+v", msg.Content)
		}
	})

	t.Run("assistant tool call with empty block list takes the marker", func(t *testing.T) {
		msg := decode(t, `{"role":"assistant","content":[],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}],"cache_control":{"type":"ephemeral"}}`)
		if msg.ChatAssistantMessage.ToolCalls[0].CacheControl == nil {
			t.Fatalf("the tool call should carry the marker, got %+v", msg.ChatAssistantMessage.ToolCalls[0])
		}
	})

	t.Run("empty string content is not promoted", func(t *testing.T) {
		msg := decode(t, `{"role":"user","content":"","cache_control":{"type":"ephemeral"}}`)
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != "" || msg.Content.ContentBlocks != nil {
			t.Fatalf("empty content should stay an empty string, got %+v", msg.Content)
		}
	})

	t.Run("messages without a marker decode unchanged", func(t *testing.T) {
		msg := decode(t, `{"role":"user","content":"hi"}`)
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != "hi" || msg.Content.ContentBlocks != nil {
			t.Fatalf("string content should stay a string, got %+v", msg.Content)
		}
	})

	t.Run("re-encoding carries the marker on the block only", func(t *testing.T) {
		msg := decode(t, `{"role":"user","content":"hi","cache_control":{"type":"ephemeral"}}`)
		out, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		want := `{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}`
		if string(out) != want {
			t.Fatalf("re-encoded message\n got: %s\nwant: %s", out, want)
		}
	})
}

// BenchmarkChatMessageUnmarshalAssistant measures decoding an assistant reply message, the
// common shape without Azure's context and the On Your Data shape with it. Only the latter
// copies the raw context.
//
// The two reasoning_details rows measure the replay fold on the shape a client sends back
// after reading a Bifrost response. Every row pays for the fold's two pointer checks; the
// details rows also pay for the scan of the array, and "details_rejected_by_type" is the
// expensive end of it, since rejecting on Type means reading every entry rather than
// returning at the first plaintext one.
func BenchmarkChatMessageUnmarshalAssistant(b *testing.B) {
	plain := []byte(`{"role":"assistant","content":"Bifrost routes requests across providers.","refusal":null}`)
	withContext := []byte(`{"role":"assistant","content":"Bifrost routes requests [doc1].","context":{"citations":[{"content":"Bifrost routes requests across providers.","title":"overview.md","url":"https://example.com/overview.md"}],"intent":"[\"what does bifrost do\"]"}}`)
	detailsRejected := []byte(`{"role":"assistant","content":"Bifrost routes requests across providers.","reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"gAAAAExampleOpaqueBlob"},{"index":1,"type":"reasoning.summary","summary":"a derived digest of the turn"}]}`)
	detailsText := []byte(`{"role":"assistant","content":"Bifrost routes requests across providers.","reasoning_details":[{"index":0,"type":"reasoning.text","text":"Working through the escape counts night by night."}]}`)
	for name, data := range map[string][]byte{
		"plain":                    plain,
		"with_context":             withContext,
		"details_rejected_by_type": detailsRejected,
		"details_text_folded":      detailsText,
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var msg ChatMessage
				if err := Unmarshal(data, &msg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestBifrostCostZeroTotalSurvivesRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare zero", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":0}`, `{"total_cost":0}`},
		{"nested zero total", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":{"total_cost":0}}`, `{"total_cost":0}`},
		{"nested zero split", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":{"input_cost":0,"output_cost":0,"total_cost":0}}`, `{"total_cost":0}`},
		{"bare nonzero", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":0.25}`, `{"total_cost":0.25}`},
		{"nested split", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":{"input_cost":0.1,"output_cost":0.15,"total_cost":0.25}}`, `{"input_cost":0.1,"output_cost":0.15,"total_cost":0.25}`},
		{"absent", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}`, ""},
		{"null", `{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"cost":null}`, ""},
	}
	marshalers := map[string]func(any) ([]byte, error){
		"sonic":         Marshal,
		"encoding/json": json.Marshal,
	}
	for _, tc := range cases {
		for mName, marshal := range marshalers {
			t.Run(tc.name+"/"+mName, func(t *testing.T) {
				var u BifrostLLMUsage
				if err := Unmarshal([]byte(tc.in), &u); err != nil {
					t.Fatal(err)
				}
				out, err := marshal(&u)
				if err != nil {
					t.Fatal(err)
				}
				var got map[string]json.RawMessage
				if err := json.Unmarshal(out, &got); err != nil {
					t.Fatal(err)
				}
				cost, ok := got["cost"]
				if tc.want == "" {
					if ok {
						t.Fatalf("cost must stay absent, got %s in %s", cost, out)
					}
					return
				}
				if !ok || string(cost) != tc.want {
					t.Fatalf("cost = %s, want %s (usage %s)", cost, tc.want, out)
				}
			})
		}
	}
}

// A custom tool call keeps its name and input through a JSON round trip, and is not
// sent with an empty function object, on both the message and the stream delta.
func TestChatAssistantMessageToolCall_CustomRoundTrip(t *testing.T) {
	custom := `{"index":0,"type":"custom","id":"call_1","custom":{"name":"code_exec","input":"print(1)"}}`
	function := `{"index":1,"type":"function","id":"call_2","function":{"name":"f","arguments":""}}`
	body := `{"role":"assistant","content":null,"tool_calls":[` + custom + `,` + function + `]}`
	var msg ChatMessage
	if err := Unmarshal([]byte(body), &msg); err != nil {
		t.Fatal(err)
	}
	tc := msg.ChatAssistantMessage.ToolCalls[0]
	if tc.Custom == nil || tc.Custom.Name == nil || *tc.Custom.Name != "code_exec" || tc.Custom.Input != "print(1)" {
		t.Fatalf("custom call not decoded: %+v", tc.Custom)
	}
	out, err := Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"role":"assistant","content":null,"refusal":null,"tool_calls":[` + custom + `,` + function + `]}`; string(out) != want {
		t.Fatalf("message: got %s, want %s", out, want)
	}

	delta := ChatStreamResponseChoiceDelta{ToolCalls: msg.ChatAssistantMessage.ToolCalls[:1]}
	out, err = Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"tool_calls":[` + custom + `]}`; string(out) != want {
		t.Fatalf("delta: got %s, want %s", out, want)
	}

	// Calls without a custom entry keep their shape, empty function object included.
	plain := ChatStreamResponseChoiceDelta{ToolCalls: []ChatAssistantMessageToolCall{{Index: 0}}}
	out, err = Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"tool_calls":[{"index":0,"function":{"arguments":""}}]}`; string(out) != want {
		t.Fatalf("function delta changed shape: got %s, want %s", out, want)
	}
}

func BenchmarkChatStreamDeltaToolCallMarshal(b *testing.B) {
	delta := ChatStreamResponseChoiceDelta{ToolCalls: []ChatAssistantMessageToolCall{{
		Type: Ptr("function"), ID: Ptr("call_1"), Function: ChatAssistantMessageToolCallFunction{Name: Ptr("get_weather"), Arguments: `{"city":"Paris"}`},
	}}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Marshal(delta); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkChatStreamDeltaUnmarshal measures decoding one upstream stream chunk, which is
// the shape that reaches the client as a thinking_delta once the fold has put the text on
// Reasoning. "content_only" is the common case and pays nothing for the fold beyond the two
// pointer checks; the reasoning rows pay for the scan of the details array, and
// "details_opaque" is the expensive end of it, since rejecting on Type means reading every
// entry rather than returning at the first plaintext one.
func BenchmarkChatStreamDeltaUnmarshal(b *testing.B) {
	for name, data := range map[string][]byte{
		"content_only":   []byte(`{"role":"assistant","content":"Bifrost routes requests across providers."}`),
		"reasoning_text": []byte(`{"reasoning_content":"Working through the escape counts."}`),
		"details_text":   []byte(`{"reasoning_details":[{"index":0,"type":"reasoning.text","text":"Working through the escape counts night by night."}]}`),
		"details_opaque": []byte(`{"reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"gAAAAExampleOpaqueBlob"},{"index":1,"type":"reasoning.summary","summary":"a derived digest"}]}`),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var delta ChatStreamResponseChoiceDelta
				if err := Unmarshal(data, &delta); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestResponsesUsageZeroCostSurvivesRoundTrip(t *testing.T) {
	var u ResponsesResponseUsage
	if err := Unmarshal([]byte(`{"input_tokens":3,"output_tokens":1,"total_tokens":4,"cost":0}`), &u); err != nil {
		t.Fatal(err)
	}
	out, err := Marshal(&u)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"cost":{"total_cost":0}`) {
		t.Fatalf("zero cost lost on the responses usage: %s", out)
	}
}

func BenchmarkBifrostLLMUsageMarshalCost(b *testing.B) {
	cases := map[string]*BifrostLLMUsage{
		"zero":  {PromptTokens: 1200, CompletionTokens: 300, TotalTokens: 1500, Cost: &BifrostCost{}},
		"total": {PromptTokens: 1200, CompletionTokens: 300, TotalTokens: 1500, Cost: &BifrostCost{TotalCost: 0.0042}},
		"split": {PromptTokens: 1200, CompletionTokens: 300, TotalTokens: 1500, Cost: &BifrostCost{InputCost: 0.003, OutputCost: 0.0012, TotalCost: 0.0042}},
	}
	for name, u := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := Marshal(u); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestChatToolChoiceAllowedTools_CustomEntryRoundTrip(t *testing.T) {
	in := `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"custom","custom":{"name":"exec"}},{"type":"function","function":{"name":"get_weather"}}]}}`
	var choice ChatToolChoice
	if err := json.Unmarshal([]byte(in), &choice); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != in {
		t.Fatalf("got  %s\nwant %s", out, in)
	}
}

const replayDetailsPayload = `{"role":"assistant","content":"visible content","reasoning_details":[{"index":0,"type":"reasoning.text","text":"preserved hidden reasoning"}],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf 'CASE_002_OK\\\\n'\"}"}}]}`

// TestChatAssistantMessageIngressFoldsReasoningDetails pins the three replay spellings on the
// native ingress and the precedence between them: reasoning_content over reasoning over a
// reasoning_details text. The last is the regression this file exists for — a caller
// replaying only reasoning_details[].text kept Reasoning nil, and reasoning is the only
// field carried outbound, so the chain of thought never reached the model. The structured
// array must survive the fold untouched, since signed replay reads it directly.
func TestChatAssistantMessageIngressFoldsReasoningDetails(t *testing.T) {
	t.Run("reasoning_details populates Reasoning alongside tool calls", func(t *testing.T) {
		var msg ChatMessage
		require.NoError(t, json.Unmarshal([]byte(replayDetailsPayload), &msg))

		assistant := msg.ChatAssistantMessage
		require.NotNil(t, assistant, "a reasoning-bearing assistant turn must allocate ChatAssistantMessage")
		require.NotNil(t, assistant.Reasoning, "replayed reasoning_details must fold into Reasoning")
		assert.Equal(t, "preserved hidden reasoning", *assistant.Reasoning)

		require.Len(t, assistant.ReasoningDetails, 1, "the structured detail must survive the fold")
		require.NotNil(t, assistant.ReasoningDetails[0].Text)
		assert.Equal(t, "preserved hidden reasoning", *assistant.ReasoningDetails[0].Text)
		assert.Equal(t, BifrostReasoningDetailsTypeText, assistant.ReasoningDetails[0].Type)

		require.Len(t, assistant.ToolCalls, 1, "tool_calls must be untouched by the fold")
		require.NotNil(t, assistant.ToolCalls[0].ID)
		assert.Equal(t, "call_1", *assistant.ToolCalls[0].ID)
		assert.Equal(t, "bash", *assistant.ToolCalls[0].Function.Name)
	})

	t.Run("bare reasoning_content still wins", func(t *testing.T) {
		var msg ChatMessage
		require.NoError(t, json.Unmarshal(
			[]byte(`{"role":"assistant","reasoning_content":"reasoning A"}`), &msg))
		require.NotNil(t, msg.ChatAssistantMessage)
		require.NotNil(t, msg.ChatAssistantMessage.Reasoning)
		assert.Equal(t, "reasoning A", *msg.ChatAssistantMessage.Reasoning)
	})

	t.Run("bare reasoning alias is accepted", func(t *testing.T) {
		var msg ChatMessage
		require.NoError(t, json.Unmarshal(
			[]byte(`{"role":"assistant","reasoning":"reasoning B"}`), &msg))
		require.NotNil(t, msg.ChatAssistantMessage)
		require.NotNil(t, msg.ChatAssistantMessage.Reasoning)
		assert.Equal(t, "reasoning B", *msg.ChatAssistantMessage.Reasoning)
	})

	// All three spellings at once, deliberately different. reasoning_content is the
	// provider-native field and takes precedence; reasoning is the OpenRouter alias; a
	// details text is the last resort so a reasoning-only replay is still honoured.
	t.Run("precedence is reasoning_content over reasoning over details", func(t *testing.T) {
		var msg ChatMessage
		require.NoError(t, json.Unmarshal([]byte(`{"role":"assistant",
			"reasoning_content":"A",
			"reasoning":"B",
			"reasoning_details":[{"index":0,"type":"reasoning.text","text":"C"}]}`), &msg))
		require.NotNil(t, msg.ChatAssistantMessage)
		require.NotNil(t, msg.ChatAssistantMessage.Reasoning)
		assert.Equal(t, "A", *msg.ChatAssistantMessage.Reasoning,
			"reasoning_content must take precedence")

		require.Len(t, msg.ChatAssistantMessage.ReasoningDetails, 1,
			"the caller's details must be preserved verbatim")
		assert.Equal(t, "C", *msg.ChatAssistantMessage.ReasoningDetails[0].Text)
	})

	// reasoning_content wins over details even without the middle alias, which is the
	// shape a DeepSeek/xAI client replays.
	t.Run("reasoning_content wins over details", func(t *testing.T) {
		var msg ChatMessage
		require.NoError(t, json.Unmarshal([]byte(`{"role":"assistant",
			"reasoning_content":"A",
			"reasoning_details":[{"index":0,"type":"reasoning.text","text":"C"}]}`), &msg))
		require.NotNil(t, msg.ChatAssistantMessage.Reasoning)
		assert.Equal(t, "A", *msg.ChatAssistantMessage.Reasoning)
	})
}

// TestChatAssistantMessageIngressReasoningDetailsEdgeCases pins that the fold invents
// nothing. Only a reasoning.text detail carrying non-empty text yields plaintext: summary,
// encrypted, signature-only, untyped, null-text and empty-text entries all leave Reasoning
// nil, and entries the client did send are preserved rather than consumed.
//
// wantAssistant states whether ChatMessage allocates an assistant block at all, which is a
// separate decision from the fold: it keys on whether anything survived pruning, so a
// detail carrying no text, summary, signature or data leaves the message with no assistant
// fields and no block. Asserting it per row keeps the table's expectations honest instead
// of letting a nil block skip them.
func TestChatAssistantMessageIngressReasoningDetailsEdgeCases(t *testing.T) {
	tests := []struct {
		name           string
		payload        string
		wantReasoning  *string
		wantDetailsLen int
		wantAssistant  bool
	}{
		{
			name:           "empty details array",
			payload:        `{"role":"assistant","content":"hi","reasoning_details":[]}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
			wantAssistant:  false,
		},
		{
			// No payload of any kind, so the entry is pruned and the message is left
			// with no assistant fields at all.
			name:           "details with no text field at all",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.summary"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
			wantAssistant:  false,
		},
		{
			name:           "details with explicit null text",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.text","text":null}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
			wantAssistant:  false,
		},
		{
			name:           "details with empty-string text is not fabricated into reasoning",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.text","text":""}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
			wantAssistant:  false,
		},
		{
			// Signature/encrypted-only entries carry no plaintext. They must not be
			// summarised into a bogus Reasoning string; the provider path that can use
			// them reads the detail itself. They do carry a payload, so they survive.
			name:           "signature-only detail yields no plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.text","signature":"sig-abc"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			name:           "encrypted-only detail yields no plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"gAAAA..."}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			// Only detail Text is a plaintext chain of thought; a summary is a
			// derived digest and must not be passed off as reasoning.
			name:           "summary-only detail yields no plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.summary","summary":"a summary"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			// A type that carries opaque bytes must not lend its text field to Reasoning.
			// Whatever a provider put in reasoning.encrypted is not a readable chain of
			// thought, so folding it would ship opaque bytes upstream as reasoning_content.
			name:           "text stuffed into an encrypted detail is not plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"gAAAA...","text":"opaque bytes"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			name:           "text stuffed into a summary detail is not plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.summary","summary":"a digest","text":"digest text"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			// Only a reasoning.text detail is a plaintext carrier. Bifrost always stamps
			// type when it synthesizes one, so a client replaying our own response is
			// unaffected by the type requirement.
			name:           "detail with no type is not accepted as plaintext",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"text":"untyped text"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
			wantAssistant:  true,
		},
		{
			// Multiple details: the first text-bearing entry wins, and the whole
			// array is preserved in order for signed replay.
			name:           "multiple details take the first text-bearing entry",
			payload:        `{"role":"assistant","reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"blob"},{"index":1,"type":"reasoning.text","text":"first text"},{"index":2,"type":"reasoning.text","text":"second text"}]}`,
			wantReasoning:  strPtr("first text"),
			wantDetailsLen: 3,
			wantAssistant:  true,
		},
		{
			name:           "plain assistant message gains no reasoning fields",
			payload:        `{"role":"assistant","content":"plain answer"}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
			wantAssistant:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ChatMessage
			require.NoError(t, json.Unmarshal([]byte(tt.payload), &msg), "must not panic on malformed reasoning replay")

			if !tt.wantAssistant {
				require.Nil(t, msg.ChatAssistantMessage,
					"nothing survived pruning, so no assistant block must be allocated")
				return
			}
			require.NotNil(t, msg.ChatAssistantMessage)

			if tt.wantReasoning == nil {
				assert.Nil(t, msg.ChatAssistantMessage.Reasoning,
					"must not synthesize reasoning text from a detail that carries none")
			} else {
				require.NotNil(t, msg.ChatAssistantMessage.Reasoning)
				assert.Equal(t, *tt.wantReasoning, *msg.ChatAssistantMessage.Reasoning)
			}
			assert.Len(t, msg.ChatAssistantMessage.ReasoningDetails, tt.wantDetailsLen)
		})
	}
}

// TestChatStreamResponseChoiceDeltaIngressFoldsReasoningDetails pins the same fold on the
// streaming decoder. Upstream stream chunks are parsed here rather than at client ingress,
// so a delta carrying only reasoning_details[].text must still expose Reasoning: every
// downstream consumer that gates on reasoning reads that field, and the /anthropic stream
// path turns it into a thinking_delta.
//
// Each case is also marshalled and decoded again, because the delta the accumulator holds
// is re-serialized toward the client and a fold that did not survive that would show up
// there rather than here.
func TestChatStreamResponseChoiceDeltaIngressFoldsReasoningDetails(t *testing.T) {
	tests := []struct {
		name           string
		payload        string
		wantReasoning  *string
		wantDetailsLen int
	}{
		{
			name:           "details-only text folds into Reasoning",
			payload:        `{"content":"Case 001 done.","reasoning_details":[{"index":0,"type":"reasoning.text","text":"working it out"}]}`,
			wantReasoning:  strPtr("working it out"),
			wantDetailsLen: 1,
		},
		{
			name:           "reasoning_content wins over details",
			payload:        `{"reasoning_content":"A","reasoning_details":[{"index":0,"type":"reasoning.text","text":"C"}]}`,
			wantReasoning:  strPtr("A"),
			wantDetailsLen: 1,
		},
		{
			name:           "reasoning alias wins over details",
			payload:        `{"reasoning":"B","reasoning_details":[{"index":0,"type":"reasoning.text","text":"C"}]}`,
			wantReasoning:  strPtr("B"),
			wantDetailsLen: 1,
		},
		{
			// An empty reasoning_content is absent, not a value, so it must not outrank
			// a real reasoning on the next tier. The detail count is 1 because Reasoning
			// now carries text and no details survived, so one is synthesized.
			name:           "empty reasoning_content does not outrank a real reasoning",
			payload:        `{"reasoning_content":"","reasoning":"B"}`,
			wantReasoning:  strPtr("B"),
			wantDetailsLen: 1,
		},
		{
			name:           "empty detail text is not fabricated into Reasoning",
			payload:        `{"reasoning_details":[{"index":0,"type":"reasoning.text","text":""}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
		},
		{
			name:           "text in an encrypted detail is not plaintext",
			payload:        `{"reasoning_details":[{"index":0,"type":"reasoning.encrypted","data":"gAAAA","text":"opaque"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
		},
		{
			name:           "text in a summary detail is not plaintext",
			payload:        `{"reasoning_details":[{"index":0,"type":"reasoning.summary","summary":"digest","text":"digest text"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
		},
		{
			name:           "untyped detail text is not plaintext",
			payload:        `{"reasoning_details":[{"index":0,"text":"untyped"}]}`,
			wantReasoning:  nil,
			wantDetailsLen: 1,
		},
		{
			name:           "an ordinary content delta gains no reasoning",
			payload:        `{"content":"hello"}`,
			wantReasoning:  nil,
			wantDetailsLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var delta ChatStreamResponseChoiceDelta
			require.NoError(t, json.Unmarshal([]byte(tt.payload), &delta))

			assertReasoning := func(label string, d ChatStreamResponseChoiceDelta) {
				t.Helper()
				if tt.wantReasoning == nil {
					assert.Nil(t, d.Reasoning, "%s: must not synthesize reasoning text", label)
				} else {
					require.NotNil(t, d.Reasoning, "%s: reasoning_details[].text must fold into Reasoning", label)
					assert.Equal(t, *tt.wantReasoning, *d.Reasoning, label)
				}
				assert.Len(t, d.ReasoningDetails, tt.wantDetailsLen, label)
			}
			assertReasoning("after decode", delta)

			encoded, err := json.Marshal(delta)
			require.NoError(t, err)
			var back ChatStreamResponseChoiceDelta
			require.NoError(t, json.Unmarshal(encoded, &back))
			assertReasoning("after re-marshal", back)
		})
	}
}

// A plain assistant message must serialize exactly as before the fold - no empty
// reasoning, reasoning_content or reasoning_details keys.
func TestChatAssistantMessagePlainRoundTripIsUnchanged(t *testing.T) {
	content := "plain answer"
	encoded, err := json.Marshal(ChatMessage{
		Role:    ChatMessageRoleAssistant,
		Content: &ChatMessageContent{ContentStr: &content},
	})
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, "assistant", decoded["role"])
	assert.Equal(t, content, decoded["content"])
	for _, key := range []string{"reasoning", "reasoning_content", "reasoning_details"} {
		_, present := decoded[key]
		assert.False(t, present, "a message with no reasoning must not gain a %q key", key)
	}
}

// The fold must not mutate the caller's own message: the transport shares the parsed
// slice with plugins, so a second marshal of the same value must be byte-identical.
func TestChatAssistantMessageFoldDoesNotMutateCaller(t *testing.T) {
	var msg ChatMessage
	require.NoError(t, json.Unmarshal([]byte(replayDetailsPayload), &msg))

	first, err := json.Marshal(msg)
	require.NoError(t, err)
	second, err := json.Marshal(msg)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second), "repeated marshal must be stable")

	// The fold sets Reasoning from the detail text without rewriting the detail.
	require.Len(t, msg.ChatAssistantMessage.ReasoningDetails, 1)
	assert.Equal(t, "preserved hidden reasoning", *msg.ChatAssistantMessage.ReasoningDetails[0].Text)
}

// strPtr builds an expected value for table cases that must tell "absent" (nil) apart from
// "present but empty" (pointer to "") — a plain string field cannot express the difference,
// and the whole point of several cases below is that the two are not the same thing.
func strPtr(s string) *string { return &s }

// TestChatToolRoundTripPreservesExplicitEmptyRequired checks that an explicit
// required: [] survives decode and re-encode on the /v1/chat/completions ingress.
func TestChatToolRoundTripPreservesExplicitEmptyRequired(t *testing.T) {
	in := `{"type":"function","function":{"name":"run_tests","parameters":{"type":"object","properties":{},"required":[],"additionalProperties":false},"strict":true}}`
	var tool ChatTool
	if err := Unmarshal([]byte(in), &tool); err != nil {
		t.Fatal(err)
	}
	if tool.Function == nil || tool.Function.Parameters == nil || tool.Function.Parameters.Required == nil {
		t.Fatal("decode must keep an explicit [] distinct from an absent required")
	}
	out, err := MarshalSorted(tool)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != in {
		t.Fatalf("got  %s\nwant %s", out, in)
	}
}
