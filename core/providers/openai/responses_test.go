package openai

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

func TestToOpenAIResponsesRequest_PreservesNamedOutputWithoutCallID(t *testing.T) {
	const body = `{"model":"gpt-6.1-sol","input":[{"role":"user","content":"Hello"},{"type":"function_call_output","name":"aaaaaa","output":"hi"}]}`
	var request OpenAIResponsesRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &request))
	bifrostRequest := request.ToBifrostResponsesRequest(nil)
	bifrostRequest.Provider = schemas.OpenAI
	require.Equal(t, "aaaaaa", *bifrostRequest.Input[1].Name)
	converted := ToOpenAIResponsesRequest(nil, bifrostRequest)
	wire, err := sonic.Marshal(converted)
	require.NoError(t, err)
	var payload struct {
		Input []json.RawMessage `json:"input"`
	}
	require.NoError(t, sonic.Unmarshal(wire, &payload))
	require.Len(t, payload.Input, 2)
	require.JSONEq(t, `{"type":"function_call_output","name":"aaaaaa","output":"hi"}`, string(payload.Input[1]))
	require.Equal(t, "aaaaaa", *bifrostRequest.Input[1].Name)
}

func TestToOpenAIResponsesRequest_NamedOutputCallIDVariants(t *testing.T) {
	for _, tc := range []struct {
		name string
		item string
		want string
	}{
		{"null call ID", `{"type":"function_call_output","name":"notify","call_id":null,"output":"hi"}`, `{"type":"function_call_output","name":"notify","output":"hi"}`},
		{"empty call ID", `{"type":"function_call_output","name":"notify","call_id":"","output":"hi"}`, `{"type":"function_call_output","name":"notify","call_id":"","output":"hi"}`},
		{"paired output", `{"type":"function_call_output","name":"notify","call_id":"call_123","output":"hi"}`, `{"type":"function_call_output","call_id":"call_123","output":"hi"}`},
		{"no name", `{"type":"function_call_output","output":"hi"}`, `{"type":"function_call_output","output":"hi"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request OpenAIResponsesRequest
			require.NoError(t, sonic.Unmarshal([]byte(`{"model":"gpt-6.1-sol","input":[`+tc.item+`]}`), &request))
			bifrostRequest := request.ToBifrostResponsesRequest(nil)
			bifrostRequest.Provider = schemas.OpenAI
			before, err := schemas.MarshalSorted(bifrostRequest)
			require.NoError(t, err)
			converted := ToOpenAIResponsesRequest(nil, bifrostRequest)
			wire, err := schemas.MarshalSorted(converted.Input.OpenAIResponsesRequestInputArray[0])
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(wire))
			after, err := schemas.MarshalSorted(bifrostRequest)
			require.NoError(t, err)
			require.Equal(t, string(before), string(after), "conversion must not mutate the caller's input")
		})
	}
}

func BenchmarkToOpenAIResponsesRequestNamedOutput(b *testing.B) {
	for _, tc := range []struct{ name, item string }{
		{"ordinary-message", `{"role":"user","content":"Hello"}`},
		{"paired-output", `{"type":"function_call_output","name":"notify","call_id":"call_123","output":"hi"}`},
		{"unpaired-output", `{"type":"function_call_output","name":"notify","output":"hi"}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var request OpenAIResponsesRequest
			if err := sonic.Unmarshal([]byte(`{"model":"gpt-6.1-sol","input":[`+tc.item+`]}`), &request); err != nil {
				b.Fatal(err)
			}
			bifrostRequest := request.ToBifrostResponsesRequest(nil)
			bifrostRequest.Provider = schemas.OpenAI
			b.ReportAllocs()
			for b.Loop() {
				_ = ToOpenAIResponsesRequest(nil, bifrostRequest)
			}
		})
	}
}

func TestToOpenAIResponsesRequest_ReasoningOnlyMessageSkip(t *testing.T) {
	tests := []struct {
		name                     string
		model                    string
		message                  schemas.ResponsesMessage
		expectedIncluded         bool
		expectedEncryptedContent *string // if non-nil, assert converted message preserves this value
		description              string
	}{
		{
			name:  "reasoning-only message skipped for non-gpt-oss model",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: nil,                                   // nil EncryptedContent
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: schemas.Ptr("reasoning text"),
						},
					}, // non-empty ContentBlocks
				},
			},
			expectedIncluded: false,
			description:      "Message with ResponsesReasoning != nil, empty Summary, non-empty ContentBlocks, non-gpt-oss model, and nil EncryptedContent should be skipped",
		},
		{
			name:  "message with Summary preserved for non-gpt-oss model",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "summary text",
						},
					}, // non-empty Summary
					EncryptedContent: nil,
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: schemas.Ptr("reasoning text"),
						},
					},
				},
			},
			expectedIncluded: true,
			description:      "Message with non-empty Summary should be preserved even if it has ContentBlocks",
		},
		{
			name:  "message with EncryptedContent skipped for non-reasoning model",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: schemas.Ptr("encrypted"),              // non-nil EncryptedContent
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: schemas.Ptr("reasoning text"),
						},
					},
				},
			},
			expectedIncluded: false,
			description:      "Non-reasoning models don't produce encrypted reasoning; cross-provider content should be skipped",
		},
		{
			name:  "message with EncryptedContent preserved for reasoning model",
			model: "o3",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: schemas.Ptr("encrypted"),              // non-nil EncryptedContent
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: schemas.Ptr("reasoning text"),
						},
					},
				},
			},
			expectedIncluded:         true,
			expectedEncryptedContent: schemas.Ptr("encrypted"),
			description:              "Reasoning models (o1/o3) produce encrypted content; should be preserved for multi-turn",
		},
		{
			name:  "message with empty ContentBlocks preserved for non-gpt-oss model",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: nil,
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{}, // empty ContentBlocks
				},
			},
			expectedIncluded: true,
			description:      "Message with empty ContentBlocks should be preserved",
		},
		{
			name:  "message with nil Content preserved for non-gpt-oss model",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: nil,
				},
				Content: nil, // nil Content
			},
			expectedIncluded: true,
			description:      "Message with nil Content should be preserved",
		},
		{
			name:  "reasoning-only message preserved for gpt-oss model",
			model: "gpt-oss",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{}, // empty Summary
					EncryptedContent: nil,
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: schemas.Ptr("reasoning text"),
						},
					},
				},
			},
			expectedIncluded: true,
			description:      "Message with reasoning-only content should be preserved for gpt-oss model",
		},
		{
			name:  "message without ResponsesReasoning preserved",
			model: "gpt-4o",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: schemas.Ptr("regular text"),
						},
					},
				},
			},
			expectedIncluded: true,
			description:      "Message without ResponsesReasoning should always be preserved",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostResponsesRequest{
				Model: tt.model,
				Input: []schemas.ResponsesMessage{tt.message},
			}

			result := ToOpenAIResponsesRequest(nil, bifrostReq)

			if result == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}

			messageCount := len(result.Input.OpenAIResponsesRequestInputArray)
			isIncluded := messageCount > 0

			if isIncluded != tt.expectedIncluded {
				t.Errorf("%s: expected message to be included=%v (messageCount=%d), got included=%v (messageCount=%d)",
					tt.description, tt.expectedIncluded, func() int {
						if tt.expectedIncluded {
							return 1
						}
						return 0
					}(), isIncluded, messageCount)
			}

			// If message should be included, verify it's actually present
			if tt.expectedIncluded && messageCount == 0 {
				t.Error("Expected message to be included but result array is empty")
			}

			// If message should be excluded, verify it's not present
			if !tt.expectedIncluded && messageCount > 0 {
				t.Errorf("Expected message to be excluded but found %d message(s) in result", messageCount)
			}

			// If expectedEncryptedContent is set, verify the converted message preserves it
			if tt.expectedEncryptedContent != nil && messageCount > 0 {
				msg := result.Input.OpenAIResponsesRequestInputArray[0]
				if msg.ResponsesReasoning == nil || msg.ResponsesReasoning.EncryptedContent == nil {
					t.Error("Expected EncryptedContent to be preserved but ResponsesReasoning or EncryptedContent is nil")
				} else if *msg.ResponsesReasoning.EncryptedContent != *tt.expectedEncryptedContent {
					t.Errorf("Expected EncryptedContent=%q, got %q", *tt.expectedEncryptedContent, *msg.ResponsesReasoning.EncryptedContent)
				}
			}
		})
	}
}

// TestToOpenAIResponsesRequest_ReasoningStringContent guards the Codex/GPT-5.5
// replay path: a reasoning item can arrive with content as a string (notably an
// empty "" round-tripped through the response path). OpenAI types reasoning.content
// as an array of reasoning_text blocks and rejects a string with
// "expected an array ... got a string", so the outbound conversion must drop the
// empty string and promote a non-empty one to a reasoning_text block.
func TestToOpenAIResponsesRequest_ReasoningStringContent(t *testing.T) {
	t.Run("empty string content is dropped", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-5.5",
			Input: []schemas.ResponsesMessage{{
				Type:               schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: schemas.Ptr("enc1")},
				Content:            &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("")},
			}},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		original := bifrostReq.Input[0].Content
		if original == nil || original.ContentStr == nil || *original.ContentStr != "" {
			t.Fatalf("expected input reasoning content string to remain unchanged, got %#v", original)
		}
		if len(original.ContentBlocks) != 0 {
			t.Fatalf("expected input reasoning content blocks to remain empty, got %#v", original.ContentBlocks)
		}
		if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
			t.Fatalf("expected one converted message, got %#v", result)
		}
		if c := result.Input.OpenAIResponsesRequestInputArray[0].Content; c != nil {
			t.Errorf("expected reasoning Content to be dropped, got %#v", c)
		}

		// End-to-end: the marshalled request must not carry content:"" on the reasoning item.
		out, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(out), `"content":""`) {
			t.Errorf("reasoning item serialized with empty-string content: %s", string(out))
		}
	})

	t.Run("non-empty string content is dropped for a non-gpt-oss model", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-5.5",
			Input: []schemas.ResponsesMessage{{
				Type:               schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: schemas.Ptr("enc1")},
				Content:            &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("thinking")},
			}},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		original := bifrostReq.Input[0].Content
		if original == nil || original.ContentStr == nil || *original.ContentStr != "thinking" {
			t.Fatalf("expected input reasoning content string to remain unchanged, got %#v", original)
		}
		if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
			t.Fatalf("expected one converted message, got %#v", result)
		}
		if c := result.Input.OpenAIResponsesRequestInputArray[0].Content; c != nil {
			t.Errorf("expected reasoning Content to be dropped for gpt-5.5, got %#v", c)
		}
	})

	t.Run("non-empty string content becomes a reasoning_text block for gpt-oss", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-oss-120b",
			Input: []schemas.ResponsesMessage{{
				Type:               schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: schemas.Ptr("enc1")},
				Content:            &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("thinking")},
			}},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		original := bifrostReq.Input[0].Content
		if original == nil || original.ContentStr == nil || *original.ContentStr != "thinking" {
			t.Fatalf("expected input reasoning content string to remain unchanged, got %#v", original)
		}
		if len(original.ContentBlocks) != 0 {
			t.Fatalf("expected input reasoning content blocks to remain empty, got %#v", original.ContentBlocks)
		}
		if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
			t.Fatalf("expected one converted message, got %#v", result)
		}
		c := result.Input.OpenAIResponsesRequestInputArray[0].Content
		if c == nil || c.ContentStr != nil || len(c.ContentBlocks) != 1 {
			t.Fatalf("expected a single content block, got %#v", c)
		}
		block := c.ContentBlocks[0]
		if block.Type != schemas.ResponsesOutputMessageContentTypeReasoning ||
			block.Text == nil || *block.Text != "thinking" {
			t.Errorf("expected reasoning_text block with text %q, got %#v", "thinking", block)
		}
	})
}

// TestToOpenAIResponsesRequest_ReasoningContentBlocksDropped guards the Anthropic
// replay path: Claude thinking blocks translate into a reasoning item whose content
// carries reasoning_text blocks (with Anthropic signatures). Replaying that item to a
// non-gpt-oss OpenAI/Azure reasoning model fails with
// "Invalid 'input[N].content': array too long. Expected an array with maximum length 0",
// because those models keep their reasoning state in summary + encrypted_content only.
// The outbound conversion must therefore drop content while preserving both.
func TestToOpenAIResponsesRequest_ReasoningContentBlocksDropped(t *testing.T) {
	newReasoningItem := func() schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:   schemas.Ptr("rs_abc"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{{
					Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
					Text: "summary text",
				}},
				EncryptedContent: schemas.Ptr("gAAAAAB-encrypted"),
			},
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{
						Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
						Text:      schemas.Ptr("first thinking block"),
						Signature: schemas.Ptr("anthropic-signature-1"),
					},
					{
						Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
						Text:      schemas.Ptr("second thinking block"),
						Signature: schemas.Ptr("anthropic-signature-2"),
					},
				},
			},
		}
	}

	// gpt-4o is not a reasoning model, so it additionally has cross-provider
	// encrypted_content stripped (it could never decrypt it).
	models := map[string]bool{"gpt-5.6-sol": true, "gpt-5.5": true, "o3": true, "gpt-4o": false}
	for model, keepsEncrypted := range models {
		t.Run(model, func(t *testing.T) {
			input := newReasoningItem()
			bifrostReq := &schemas.BifrostResponsesRequest{
				Model: model,
				Input: []schemas.ResponsesMessage{input},
			}

			result := ToOpenAIResponsesRequest(nil, bifrostReq)
			if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
				t.Fatalf("expected the reasoning item to be preserved, got %#v", result)
			}
			msg := result.Input.OpenAIResponsesRequestInputArray[0]
			if msg.Content != nil {
				t.Errorf("expected reasoning content to be dropped, got %#v", msg.Content)
			}
			if msg.ResponsesReasoning == nil || len(msg.ResponsesReasoning.Summary) != 1 {
				t.Fatalf("expected summary to be preserved, got %#v", msg.ResponsesReasoning)
			}
			if keepsEncrypted {
				if msg.ResponsesReasoning.EncryptedContent == nil ||
					*msg.ResponsesReasoning.EncryptedContent != "gAAAAAB-encrypted" {
					t.Errorf("expected encrypted_content to be preserved, got %#v", msg.ResponsesReasoning.EncryptedContent)
				}
			} else if msg.ResponsesReasoning.EncryptedContent != nil {
				t.Errorf("expected encrypted_content to be stripped for a non-reasoning model, got %q", *msg.ResponsesReasoning.EncryptedContent)
			}

			// The caller's input must not be mutated.
			if bifrostReq.Input[0].Content == nil || len(bifrostReq.Input[0].Content.ContentBlocks) != 2 {
				t.Errorf("expected caller input to keep its two reasoning blocks, got %#v", bifrostReq.Input[0].Content)
			}

			// End-to-end: nothing reasoning_text-shaped may reach the wire.
			out, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(out), "reasoning_text") ||
				strings.Contains(string(out), "anthropic-signature-1") {
				t.Errorf("reasoning item serialized with content blocks: %s", string(out))
			}
		})
	}

	t.Run("gpt-oss keeps reasoning content blocks", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-oss-120b",
			Input: []schemas.ResponsesMessage{newReasoningItem()},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
			t.Fatalf("expected the reasoning item to be preserved, got %#v", result)
		}
		c := result.Input.OpenAIResponsesRequestInputArray[0].Content
		if c == nil || len(c.ContentBlocks) != 2 {
			t.Fatalf("expected gpt-oss to keep both reasoning blocks, got %#v", c)
		}
	})
}

// TestToOpenAIResponsesRequest_VLLMKeepsReplayedReasoningContent pins that a replayed
// Anthropic thinking block (summary [] + one reasoning_text block) reaches vLLM's
// Responses endpoint with its content intact, whatever the model name. vLLM reads a
// reasoning item's content back into the prompt; dropping it hid the model's own
// earlier reasoning from it on the next turn.
func TestToOpenAIResponsesRequest_VLLMKeepsReplayedReasoningContent(t *testing.T) {
	thinking := "I privately choose the code word PAMPLEMOUSSE-47."
	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.VLLM,
		Model:    "frontier-gpt-5.4",
		Input: []schemas.ResponsesMessage{{
			Type:               schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			Role:               schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
					Text:      schemas.Ptr(thinking),
					Signature: schemas.Ptr("sig-123"),
				}},
			},
		}},
	}

	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	require.NotNil(t, result)
	require.Len(t, result.Input.OpenAIResponsesRequestInputArray, 1, "the reasoning item must be replayed to vLLM")
	c := result.Input.OpenAIResponsesRequestInputArray[0].Content
	require.NotNil(t, c)
	require.Len(t, c.ContentBlocks, 1)
	require.Equal(t, thinking, *c.ContentBlocks[0].Text)
	require.Nil(t, c.ContentBlocks[0].Signature, "the Anthropic signature must not reach the Responses wire")

	// The OpenAI-hosted path for the same name still drops the reasoning-only item.
	bifrostReq.Provider = schemas.OpenAI
	result = ToOpenAIResponsesRequest(nil, bifrostReq)
	require.NotNil(t, result)
	require.Empty(t, result.Input.OpenAIResponsesRequestInputArray)
}

// TestToOpenAIResponsesRequest_SummaryRewrittenAsContentKeepsSummaryArray pins that a
// summary-only reasoning item (history from an OpenAI model) rewritten as content blocks
// for vLLM or gpt-oss still carries summary: []. vLLM validates against OpenAI's
// ResponseReasoningItem, where summary is required; without it the item matches no input
// variant and the request fails with "203 validation errors".
func TestToOpenAIResponsesRequest_SummaryRewrittenAsContentKeepsSummaryArray(t *testing.T) {
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
	}{{schemas.VLLM, "glm-4.7-flash"}, {schemas.VLLM, "gpt-oss-20b"}, {schemas.OpenAI, "gpt-oss-120b"}} {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			result := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input: []schemas.ResponsesMessage{{
					ID:   schemas.Ptr("rs_x"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{
						{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "I choose the code word ZUCCHINI-9."},
					}},
				}},
			})
			require.NotNil(t, result)
			wire, err := sonic.Marshal(result)
			require.NoError(t, err)
			var payload struct {
				Input []struct {
					Summary *[]json.RawMessage `json:"summary"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"input"`
			}
			require.NoError(t, sonic.Unmarshal(wire, &payload))
			require.Len(t, payload.Input, 1, "wire: %s", wire)
			item := payload.Input[0]
			require.Len(t, item.Content, 1, "summary not rewritten as content: %s", wire)
			require.Equal(t, "I choose the code word ZUCCHINI-9.", item.Content[0].Text)
			require.NotNil(t, item.Summary, "summary missing from the rewritten item: %s", wire)
			require.Empty(t, *item.Summary)
		})
	}
}

// TestToOpenAIResponsesRequest_VLLMJoinsReasoningBlocks pins that vLLM receives a reasoning
// item's text as one content block. vLLM's general reader keeps only content[0] (or
// summary[0]), so a second thinking block or summary part never reached the model. Every
// part is kept, in order, joined with "\n" as vLLM's own harmony reader does. Other hosts
// read every block and keep receiving them separately.
func TestToOpenAIResponsesRequest_VLLMJoinsReasoningBlocks(t *testing.T) {
	blocks := func() *schemas.ResponsesMessageContent {
		return &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("The code word begins with PAMPLE."), Signature: schemas.Ptr("sig-1")},
			{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("It ends with MOUSSE-47.")},
		}}
	}
	summaries := []schemas.ResponsesReasoningSummary{
		{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "The code word begins with PAMPLE."},
		{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "It ends with MOUSSE-47."},
	}
	const joined = "The code word begins with PAMPLE.\nIt ends with MOUSSE-47."
	for _, tc := range []struct {
		name      string
		provider  schemas.ModelProvider
		model     string
		input     schemas.ResponsesMessage
		wantTexts []string
	}{
		{"vllm content blocks", schemas.VLLM, "qwen3.8-27b",
			schemas.ResponsesMessage{ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}, Content: blocks()},
			[]string{joined}},
		{"vllm summaries rewritten as content", schemas.VLLM, "qwen3.8-27b",
			schemas.ResponsesMessage{ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summaries}},
			[]string{joined}},
		{"other gpt-oss host keeps separate blocks", schemas.BedrockMantle, "openai.gpt-oss-120b",
			schemas.ResponsesMessage{ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}, Content: blocks()},
			[]string{"The code word begins with PAMPLE.", "It ends with MOUSSE-47."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.input.ID = schemas.Ptr("msg_rs_1")
			tc.input.Type = schemas.Ptr(schemas.ResponsesMessageTypeReasoning)
			original := tc.input.Content
			result := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{Provider: tc.provider, Model: tc.model, Input: []schemas.ResponsesMessage{tc.input}})
			require.NotNil(t, result)
			require.Len(t, result.Input.OpenAIResponsesRequestInputArray, 1)
			c := result.Input.OpenAIResponsesRequestInputArray[0].Content
			require.NotNil(t, c)
			var texts []string
			for _, b := range c.ContentBlocks {
				require.Equal(t, schemas.ResponsesOutputMessageContentTypeReasoning, b.Type)
				require.Nil(t, b.Signature, "signatures must not reach the Responses wire")
				texts = append(texts, *b.Text)
			}
			require.Equal(t, tc.wantTexts, texts)
			if original != nil {
				require.Len(t, original.ContentBlocks, 2, "the caller's input was mutated")
			}
		})
	}
}

func TestToOpenAIResponsesRequest_NormalizesReasoningEffort(t *testing.T) {
	// Register the custom "deepseek" provider so ParseModelString strips its prefix.
	schemas.RegisterKnownProvider(schemas.ModelProvider("deepseek"))
	defer schemas.UnregisterKnownProvider(schemas.ModelProvider("deepseek"))
	// GLM-5.2 (Z.ai) is also a custom OpenAI-compatible provider.
	schemas.RegisterKnownProvider(schemas.ModelProvider("zai"))
	defer schemas.UnregisterKnownProvider(schemas.ModelProvider("zai"))

	tests := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		effort   string
		expected string
	}{
		{
			name:     "preserves xhigh for gpt-5.4",
			model:    "gpt-5.4",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.2",
			model:    "gpt-5.2",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.2 pro",
			model:    "gpt-5.2-pro",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.2 codex",
			model:    "gpt-5.2-codex",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.3 codex",
			model:    "gpt-5.3-codex",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.4 mini",
			model:    "gpt-5.4-mini",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "preserves xhigh for gpt-5.5",
			model:    "gpt-5.5",
			effort:   "xhigh",
			expected: "xhigh",
		},
		{
			name:     "maps xhigh to high for gpt-5",
			model:    "gpt-5",
			effort:   "xhigh",
			expected: "high",
		},
		{
			name:     "maps xhigh to high for gpt-5.1",
			model:    "gpt-5.1",
			effort:   "xhigh",
			expected: "high",
		},
		{
			name:     "maps xhigh to high for gpt-5-pro",
			model:    "gpt-5-pro",
			effort:   "xhigh",
			expected: "high",
		},
		{
			name:     "maps minimal to low for gpt-5.4",
			model:    "gpt-5.4",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "preserves minimal for gpt-5",
			model:    "gpt-5",
			effort:   "minimal",
			expected: "minimal",
		},
		{
			name:     "preserves minimal for gpt-5-mini",
			model:    "gpt-5-mini",
			effort:   "minimal",
			expected: "minimal",
		},
		{
			name:     "preserves minimal for gpt-5-nano",
			model:    "gpt-5-nano",
			effort:   "minimal",
			expected: "minimal",
		},
		{
			name:     "maps minimal to low for gpt-5.2",
			model:    "gpt-5.2",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps minimal to low for gpt-5.6",
			model:    "gpt-5.6",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps minimal to low for o3",
			model:    "o3",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps minimal to low for o1",
			model:    "o1",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps minimal to low for o4",
			model:    "o4",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps minimal to low for gpt-oss",
			model:    "gpt-oss",
			effort:   "minimal",
			expected: "low",
		},
		{
			name:     "maps max to xhigh for xhigh-capable model",
			model:    "gpt-5.4",
			effort:   "max",
			expected: "xhigh",
		},
		{
			name:     "maps max to high for model without xhigh",
			model:    "gpt-5.1",
			effort:   "max",
			expected: "high",
		},
		{
			name:     "maps none to low for gpt-6-astra",
			model:    "gpt-6-astra",
			effort:   "none",
			expected: "low",
		},
		{
			name:     "preserves none for gpt-6-sol",
			model:    "gpt-6-sol",
			effort:   "none",
			expected: "none",
		},
		{
			name:     "preserves none for gpt-6-luna",
			model:    "gpt-6-luna",
			effort:   "none",
			expected: "none",
		},
		{
			name:     "maps none to minimal for gpt-5",
			model:    "gpt-5",
			effort:   "none",
			expected: "minimal",
		},
		{
			name:     "maps none to low for gpt-5-pro",
			model:    "gpt-5-pro",
			effort:   "none",
			expected: "low",
		},
		{
			name:     "maps none to low for o3",
			model:    "o3",
			effort:   "none",
			expected: "low",
		},
		{
			name:     "preserves none for gpt-5.1",
			model:    "gpt-5.1",
			effort:   "none",
			expected: "none",
		},
		{
			name:     "preserves none for gpt-5.6",
			model:    "gpt-5.6",
			effort:   "none",
			expected: "none",
		},
		{
			// DeepSeek V4 is routed via a custom OpenAI-compatible provider, so the
			// OpenAI-only reasoning-stripping doesn't apply and "max" passes through.
			name:     "preserves max for deepseek-v4-pro",
			provider: schemas.ModelProvider("deepseek"),
			model:    "deepseek-v4-pro",
			effort:   "max",
			expected: "max",
		},
		{
			name:     "preserves max for deepseek-v4-flash",
			provider: schemas.ModelProvider("deepseek"),
			model:    "deepseek-v4-flash",
			effort:   "max",
			expected: "max",
		},
		{
			name:     "preserves max for provider-prefixed deepseek-v4",
			provider: schemas.ModelProvider("deepseek"),
			model:    "deepseek/deepseek-v4-pro",
			effort:   "max",
			expected: "max",
		},
		{
			// GLM-5.2 (Z.ai) natively supports "max" reasoning effort.
			name:     "preserves max for glm-5.2",
			provider: schemas.ModelProvider("zai"),
			model:    "glm-5.2",
			effort:   "max",
			expected: "max",
		},
		{
			name:     "preserves max for provider-prefixed glm-5.2",
			provider: schemas.ModelProvider("zai"),
			model:    "zai/glm-5.2",
			effort:   "max",
			expected: "max",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := tt.provider
			if provider == "" {
				provider = schemas.OpenAI
			}
			req := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    tt.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						Effort:    schemas.Ptr(tt.effort),
						MaxTokens: schemas.Ptr(1024),
					},
				},
			})

			if req == nil {
				t.Fatal("expected OpenAI responses request")
			}
			if req.Reasoning == nil || req.Reasoning.Effort == nil {
				t.Fatal("expected reasoning effort to be set")
			}
			if got := *req.Reasoning.Effort; got != tt.expected {
				t.Fatalf("expected reasoning effort %q, got %q", tt.expected, got)
			}
			if req.Reasoning.MaxTokens != nil {
				t.Fatalf("expected reasoning max_tokens to be cleared, got %d", *req.Reasoning.MaxTokens)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_ReasoningContextAllTurns pins the
// reasoning.context gate: "all_turns" is a hard 400 on models that only accept
// "auto"/"current_turn" (gpt-5-pro, gpt-5, o-series), so it is dropped there and
// kept on the families that accept it. A datasheet row wins over the name
// default in both directions; "auto"/"current_turn" and non-OpenAI providers are
// never touched, and the caller's params are not mutated.
func TestToOpenAIResponsesRequest_ReasoningContextAllTurns(t *testing.T) {
	tests := []struct {
		name     string
		provider schemas.ModelProvider
		// baseProvider is the built-in provider a custom provider key resolves to,
		// carried on the context exactly as the router sets it.
		baseProvider schemas.ModelProvider
		model        string
		context      string
		record       *schemas.ModelCapabilities
		want         *string // nil means the field must be dropped
	}{
		{name: "drops all_turns for gpt-5-pro", model: "gpt-5-pro", context: schemas.ReasoningContextAllTurns},
		{name: "drops all_turns for gpt-5", model: "gpt-5", context: schemas.ReasoningContextAllTurns},
		{name: "drops all_turns for gpt-5.2", model: "gpt-5.2", context: schemas.ReasoningContextAllTurns},
		{name: "drops all_turns for o3", model: "o3", context: schemas.ReasoningContextAllTurns},
		{name: "drops all_turns for azure gpt-5-pro", provider: schemas.Azure, model: "gpt-5-pro", context: schemas.ReasoningContextAllTurns},
		{name: "keeps all_turns for gpt-5.4", model: "gpt-5.4", context: schemas.ReasoningContextAllTurns, want: new(schemas.ReasoningContextAllTurns)},
		{name: "keeps all_turns for gpt-5.5-pro", model: "gpt-5.5-pro", context: schemas.ReasoningContextAllTurns, want: new(schemas.ReasoningContextAllTurns)},
		{name: "keeps all_turns for gpt-5.6-sol", model: "gpt-5.6-sol", context: schemas.ReasoningContextAllTurns, want: new(schemas.ReasoningContextAllTurns)},
		{name: "keeps all_turns for azure gpt-5.6", provider: schemas.Azure, model: "gpt-5.6", context: schemas.ReasoningContextAllTurns, want: new(schemas.ReasoningContextAllTurns)},
		{
			name:    "row listing all_turns beats the name default",
			model:   "gpt-5-pro",
			context: schemas.ReasoningContextAllTurns,
			record: &schemas.ModelCapabilities{SupportedReasoningContexts: []string{
				schemas.ReasoningContextAuto, schemas.ReasoningContextCurrentTurn, schemas.ReasoningContextAllTurns,
			}},
			want: new(schemas.ReasoningContextAllTurns),
		},
		{
			name:    "row omitting all_turns beats the name default",
			model:   "gpt-5.6",
			context: schemas.ReasoningContextAllTurns,
			record: &schemas.ModelCapabilities{SupportedReasoningContexts: []string{
				schemas.ReasoningContextAuto, schemas.ReasoningContextCurrentTurn,
			}},
		},
		{
			name:    "row omitting auto drops auto too",
			model:   "gpt-5.4",
			context: schemas.ReasoningContextAuto,
			record: &schemas.ModelCapabilities{SupportedReasoningContexts: []string{
				schemas.ReasoningContextCurrentTurn, schemas.ReasoningContextAllTurns,
			}},
		},
		{name: "keeps current_turn for gpt-5-pro", model: "gpt-5-pro", context: schemas.ReasoningContextCurrentTurn, want: new(schemas.ReasoningContextCurrentTurn)},
		{name: "keeps auto for gpt-5-pro", model: "gpt-5-pro", context: schemas.ReasoningContextAuto, want: new(schemas.ReasoningContextAuto)},
		{name: "leaves other OpenAI-compatible providers alone", provider: schemas.Groq, model: "gpt-5-pro", context: schemas.ReasoningContextAllTurns, want: new(schemas.ReasoningContextAllTurns)},
		{
			// A custom provider reports its own key, so the gate has to resolve the
			// base provider from the context or the value reaches OpenAI as a 400.
			name:         "drops all_turns for a custom provider on an openai base",
			provider:     schemas.ModelProvider("my-openai"),
			baseProvider: schemas.OpenAI,
			model:        "gpt-5-pro",
			context:      schemas.ReasoningContextAllTurns,
		},
		{
			name:         "drops all_turns for a custom provider on an azure base",
			provider:     schemas.ModelProvider("my-azure"),
			baseProvider: schemas.Azure,
			model:        "gpt-5-pro",
			context:      schemas.ReasoningContextAllTurns,
		},
		{
			name:         "keeps all_turns for a custom provider on a non-OpenAI base",
			provider:     schemas.ModelProvider("my-anthropic"),
			baseProvider: schemas.Anthropic,
			model:        "gpt-5-pro",
			context:      schemas.ReasoningContextAllTurns,
			want:         new(schemas.ReasoningContextAllTurns),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := tt.provider
			if provider == "" {
				provider = schemas.OpenAI
			}
			if tt.record != nil {
				installCapabilityRecord(t, tt.model, tt.record)
			}
			params := &schemas.ResponsesParameters{
				Reasoning: &schemas.ResponsesParametersReasoning{
					Effort:  new("medium"),
					Context: new(tt.context),
				},
			}
			var ctx *schemas.BifrostContext
			if tt.baseProvider != "" {
				ctx = schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
					schemas.BifrostContextKeyBaseProviderType, tt.baseProvider)
			}
			req := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    tt.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: params,
			})

			require.NotNil(t, req)
			require.NotNil(t, req.Reasoning, "effort must survive; only context is gated")
			if tt.want == nil {
				require.Nil(t, req.Reasoning.Context, "reasoning.context must be dropped")
			} else {
				require.NotNil(t, req.Reasoning.Context, "reasoning.context must be kept")
				require.Equal(t, *tt.want, *req.Reasoning.Context)
			}
			require.NotNil(t, params.Reasoning.Context, "caller's params must not be mutated")
			require.Equal(t, tt.context, *params.Reasoning.Context)
		})
	}
}

func TestToOpenAIResponsesRequest_GPTOSS_SummaryToContentBlocks(t *testing.T) {
	tests := []struct {
		name              string
		model             string
		message           schemas.ResponsesMessage
		expectedBlocks    int
		expectedBlockText string
		// OpenAI accepts `role` only on message input items, so ToOpenAIResponsesRequest
		// strips it from a reasoning item that carries no explicit type. Set this for
		// those cases: the role is expected to be dropped, not preserved.
		expectRoleDropped bool
		description       string
	}{
		{
			name:  "gpt-oss converts Summary to ContentBlocks",
			model: "gpt-oss",
			message: schemas.ResponsesMessage{
				ID:     schemas.Ptr("msg-1"),
				Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Status: schemas.Ptr("completed"),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "First summary",
						},
						{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "Second summary",
						},
					},
					EncryptedContent: nil,
				},
				Content: nil, // No ContentBlocks initially
			},
			expectedBlocks:    2,
			expectedBlockText: "First summary",
			description:       "gpt-oss model should convert Summary to ContentBlocks when Content is nil",
		},
		{
			name:  "gpt-oss preserves message when Content already exists",
			model: "gpt-oss",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "summary text",
						},
					},
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: schemas.Ptr("existing content"),
						},
					},
				},
			},
			expectedBlocks:    1,
			expectedBlockText: "existing content",
			// Typeless reasoning item, so role is stripped here too — the strip
			// happens before the summary-conversion branch is chosen.
			expectRoleDropped: true,
			description:       "gpt-oss model should preserve message when Content already exists",
		},
		{
			name:  "gpt-oss variant model converts Summary to ContentBlocks",
			model: "provider/gpt-oss-variant",
			message: schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "variant summary",
						},
					},
				},
				Content: nil,
			},
			expectedBlocks:    1,
			expectedBlockText: "variant summary",
			// No explicit Type on a reasoning item, so role is stripped.
			expectRoleDropped: true,
			description:       "gpt-oss variant model should also convert Summary to ContentBlocks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostResponsesRequest{
				Model: tt.model,
				Input: []schemas.ResponsesMessage{tt.message},
			}

			result := ToOpenAIResponsesRequest(nil, bifrostReq)

			if result == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}

			if len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
				t.Fatalf("Expected 1 message, got %d", len(result.Input.OpenAIResponsesRequestInputArray))
			}

			resultMsg := result.Input.OpenAIResponsesRequestInputArray[0]

			// Check if Summary was converted to ContentBlocks for gpt-oss
			if strings.Contains(tt.model, "gpt-oss") && len(tt.message.ResponsesReasoning.Summary) > 0 && tt.message.Content == nil {
				if resultMsg.Content == nil {
					t.Fatal("Expected Content to be created from Summary")
				}

				if len(resultMsg.Content.ContentBlocks) != tt.expectedBlocks {
					t.Errorf("Expected %d ContentBlocks, got %d", tt.expectedBlocks, len(resultMsg.Content.ContentBlocks))
				}

				if len(resultMsg.Content.ContentBlocks) > 0 {
					firstBlock := resultMsg.Content.ContentBlocks[0]
					if firstBlock.Type != schemas.ResponsesOutputMessageContentTypeReasoning {
						t.Errorf("Expected ContentBlock type to be reasoning_text, got %s", firstBlock.Type)
					}

					if firstBlock.Text == nil || *firstBlock.Text != tt.expectedBlockText {
						t.Errorf("Expected first ContentBlock text to be %q, got %q", tt.expectedBlockText, func() string {
							if firstBlock.Text == nil {
								return "<nil>"
							}
							return *firstBlock.Text
						}())
					}
				}

				// Verify that original message fields are preserved. An assistant message
				// that keeps its id is a ResponseOutputMessageParam, so its status is
				// required and kept alongside the id (#8593).
				if tt.message.ID != nil && (resultMsg.ID == nil || *resultMsg.ID != *tt.message.ID) {
					t.Errorf("Expected ID to be preserved")
				}
				if tt.message.Type != nil && (resultMsg.Type == nil || *resultMsg.Type != *tt.message.Type) {
					t.Errorf("Expected Type to be preserved")
				}
				if tt.message.ID != nil && tt.message.Status != nil &&
					(resultMsg.Status == nil || *resultMsg.Status != *tt.message.Status) {
					t.Errorf("Expected Status to be preserved with the ID on an assistant output message")
				}
			} else {
				// For other cases, verify message is preserved as-is
				if resultMsg.Content != nil && len(resultMsg.Content.ContentBlocks) > 0 {
					if resultMsg.Content.ContentBlocks[0].Text == nil || *resultMsg.Content.ContentBlocks[0].Text != tt.expectedBlockText {
						t.Errorf("Expected ContentBlock text to be preserved as %q", tt.expectedBlockText)
					}
				}
			}

			// Role handling is asserted for every case, not just the
			// summary-conversion one: the converter strips role from any non-message
			// item before it reaches either branch, so scoping this check to
			// Content == nil would leave the existing-content path unverified.
			if tt.expectRoleDropped {
				if resultMsg.Role != nil {
					t.Errorf("Expected Role to be dropped for a typeless reasoning item, got %q", *resultMsg.Role)
				}
			} else if tt.message.Role != nil && (resultMsg.Role == nil || *resultMsg.Role != *tt.message.Role) {
				t.Errorf("Expected Role to be preserved")
			}
		})
	}
}

// =============================================================================
// ResponsesToolMessageActionStruct Marshal/Unmarshal Tests
// =============================================================================

func TestResponsesToolMessageActionStruct_MarshalUnmarshal_ComputerToolAction(t *testing.T) {
	tests := []struct {
		name     string
		action   schemas.ResponsesToolMessageActionStruct
		jsonData string
	}{
		{
			name: "computer tool action - click",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
					Type: "click",
					X:    schemas.Ptr(100),
					Y:    schemas.Ptr(200),
				},
			},
			jsonData: `{"type":"click","x":100,"y":200}`,
		},
		{
			name: "computer tool action - screenshot",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
					Type: "screenshot",
				},
			},
			jsonData: `{"type":"screenshot"}`,
		},
		{
			name: "computer tool action - type with text",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
					Type: "type",
					Text: schemas.Ptr("hello world"),
				},
			},
			jsonData: `{"type":"type","text":"hello world"}`,
		},
		{
			name: "computer tool action - scroll",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
					Type:    "scroll",
					ScrollX: schemas.Ptr(50),
					ScrollY: schemas.Ptr(100),
				},
			},
			jsonData: `{"type":"scroll","scroll_x":50,"scroll_y":100}`,
		},
		{
			name: "computer tool action - zoom with region",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
					Type:   "zoom",
					Region: []int{0, 0, 1024, 768},
				},
			},
			jsonData: `{"type":"zoom","region":[0,0,1024,768]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" - marshal", func(t *testing.T) {
			data, err := json.Marshal(tt.action)
			if err != nil {
				t.Fatalf("failed to marshal: %v", err)
			}

			// Unmarshal both to compare as maps (ignoring field order)
			var expected, actual map[string]interface{}
			if err := json.Unmarshal([]byte(tt.jsonData), &expected); err != nil {
				t.Fatalf("failed to unmarshal expected JSON: %v", err)
			}
			if err := json.Unmarshal(data, &actual); err != nil {
				t.Fatalf("failed to unmarshal actual JSON: %v", err)
			}

			if !mapsEqual(expected, actual) {
				t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", tt.jsonData, string(data))
			}
		})

		t.Run(tt.name+" - unmarshal", func(t *testing.T) {
			var action schemas.ResponsesToolMessageActionStruct
			if err := json.Unmarshal([]byte(tt.jsonData), &action); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if action.ResponsesComputerToolCallAction == nil {
				t.Fatal("expected ResponsesComputerToolCallAction to be populated")
			}

			if action.ResponsesComputerToolCallAction.Type != tt.action.ResponsesComputerToolCallAction.Type {
				t.Errorf("type mismatch: expected %s, got %s",
					tt.action.ResponsesComputerToolCallAction.Type,
					action.ResponsesComputerToolCallAction.Type)
			}

			// Verify all other fields are nil (union type should have only one set)
			if action.ResponsesWebSearchToolCallAction != nil {
				t.Error("expected ResponsesWebSearchToolCallAction to be nil")
			}
			if action.ResponsesLocalShellToolCallAction != nil {
				t.Error("expected ResponsesLocalShellToolCallAction to be nil")
			}
			if action.ResponsesMCPApprovalRequestAction != nil {
				t.Error("expected ResponsesMCPApprovalRequestAction to be nil")
			}
		})
	}
}

func TestResponsesToolMessageActionStruct_MarshalUnmarshal_WebSearchAction(t *testing.T) {
	tests := []struct {
		name     string
		action   schemas.ResponsesToolMessageActionStruct
		jsonData string
	}{
		{
			name: "web search action - search",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
					Type:  "search",
					Query: schemas.Ptr("golang testing"),
				},
			},
			jsonData: `{"type":"search","query":"golang testing"}`,
		},
		{
			name: "web search action - open_page",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
					Type: "open_page",
					URL:  schemas.Ptr("https://example.com"),
				},
			},
			jsonData: `{"type":"open_page","url":"https://example.com"}`,
		},
		{
			name: "web search action - find",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
					Type:    "find",
					Pattern: schemas.Ptr("error.*occurred"),
				},
			},
			jsonData: `{"type":"find","pattern":"error.*occurred"}`,
		},
		{
			name: "web search action - search with queries array",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
					Type:    "search",
					Queries: []string{"query1", "query2"},
				},
			},
			jsonData: `{"type":"search","queries":["query1","query2"]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" - marshal", func(t *testing.T) {
			data, err := json.Marshal(tt.action)
			if err != nil {
				t.Fatalf("failed to marshal: %v", err)
			}

			var expected, actual map[string]interface{}
			if err := json.Unmarshal([]byte(tt.jsonData), &expected); err != nil {
				t.Fatalf("failed to unmarshal expected JSON: %v", err)
			}
			if err := json.Unmarshal(data, &actual); err != nil {
				t.Fatalf("failed to unmarshal actual JSON: %v", err)
			}

			if !mapsEqual(expected, actual) {
				t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", tt.jsonData, string(data))
			}
		})

		t.Run(tt.name+" - unmarshal", func(t *testing.T) {
			var action schemas.ResponsesToolMessageActionStruct
			if err := json.Unmarshal([]byte(tt.jsonData), &action); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if action.ResponsesWebSearchToolCallAction == nil {
				t.Fatal("expected ResponsesWebSearchToolCallAction to be populated")
			}

			if action.ResponsesWebSearchToolCallAction.Type != tt.action.ResponsesWebSearchToolCallAction.Type {
				t.Errorf("type mismatch: expected %s, got %s",
					tt.action.ResponsesWebSearchToolCallAction.Type,
					action.ResponsesWebSearchToolCallAction.Type)
			}

			// Verify all other fields are nil
			if action.ResponsesComputerToolCallAction != nil {
				t.Error("expected ResponsesComputerToolCallAction to be nil")
			}
			if action.ResponsesLocalShellToolCallAction != nil {
				t.Error("expected ResponsesLocalShellToolCallAction to be nil")
			}
			if action.ResponsesMCPApprovalRequestAction != nil {
				t.Error("expected ResponsesMCPApprovalRequestAction to be nil")
			}
		})
	}
}

func TestResponsesToolMessageActionStruct_MarshalUnmarshal_LocalShellAction(t *testing.T) {
	tests := []struct {
		name     string
		action   schemas.ResponsesToolMessageActionStruct
		jsonData string
	}{
		{
			name: "local shell action - simple exec",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesLocalShellToolCallAction: &schemas.ResponsesLocalShellToolCallAction{
					Type:    "exec",
					Command: []string{"ls", "-la"},
					Env:     []string{"PATH=/usr/bin"},
				},
			},
			jsonData: `{"type":"exec","command":["ls","-la"],"env":["PATH=/usr/bin"]}`,
		},
		{
			name: "local shell action - with timeout and working directory",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesLocalShellToolCallAction: &schemas.ResponsesLocalShellToolCallAction{
					Type:             "exec",
					Command:          []string{"npm", "test"},
					Env:              []string{},
					TimeoutMS:        schemas.Ptr(5000),
					WorkingDirectory: schemas.Ptr("/home/user/project"),
				},
			},
			jsonData: `{"type":"exec","command":["npm","test"],"env":[],"timeout_ms":5000,"working_directory":"/home/user/project"}`,
		},
		{
			name: "local shell action - with user",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesLocalShellToolCallAction: &schemas.ResponsesLocalShellToolCallAction{
					Type:    "exec",
					Command: []string{"whoami"},
					Env:     []string{},
					User:    schemas.Ptr("testuser"),
				},
			},
			jsonData: `{"type":"exec","command":["whoami"],"env":[],"user":"testuser"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" - marshal", func(t *testing.T) {
			data, err := json.Marshal(tt.action)
			if err != nil {
				t.Fatalf("failed to marshal: %v", err)
			}

			var expected, actual map[string]interface{}
			if err := json.Unmarshal([]byte(tt.jsonData), &expected); err != nil {
				t.Fatalf("failed to unmarshal expected JSON: %v", err)
			}
			if err := json.Unmarshal(data, &actual); err != nil {
				t.Fatalf("failed to unmarshal actual JSON: %v", err)
			}

			if !mapsEqual(expected, actual) {
				t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", tt.jsonData, string(data))
			}
		})

		t.Run(tt.name+" - unmarshal", func(t *testing.T) {
			var action schemas.ResponsesToolMessageActionStruct
			if err := json.Unmarshal([]byte(tt.jsonData), &action); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if action.ResponsesLocalShellToolCallAction == nil {
				t.Fatal("expected ResponsesLocalShellToolCallAction to be populated")
			}

			if action.ResponsesLocalShellToolCallAction.Type != "exec" {
				t.Errorf("type mismatch: expected exec, got %s", action.ResponsesLocalShellToolCallAction.Type)
			}

			// Verify all other fields are nil
			if action.ResponsesComputerToolCallAction != nil {
				t.Error("expected ResponsesComputerToolCallAction to be nil")
			}
			if action.ResponsesWebSearchToolCallAction != nil {
				t.Error("expected ResponsesWebSearchToolCallAction to be nil")
			}
			if action.ResponsesMCPApprovalRequestAction != nil {
				t.Error("expected ResponsesMCPApprovalRequestAction to be nil")
			}
		})
	}
}

func TestResponsesToolMessageActionStruct_MarshalUnmarshal_MCPApprovalAction(t *testing.T) {
	tests := []struct {
		name     string
		action   schemas.ResponsesToolMessageActionStruct
		jsonData string
	}{
		{
			name: "mcp approval request action",
			action: schemas.ResponsesToolMessageActionStruct{
				ResponsesMCPApprovalRequestAction: &schemas.ResponsesMCPApprovalRequestAction{
					ID:          "approval-123",
					Type:        "mcp_approval_request",
					Name:        "test_tool",
					ServerLabel: "test-server",
					Arguments:   `{"key":"value"}`,
				},
			},
			jsonData: `{"id":"approval-123","type":"mcp_approval_request","name":"test_tool","server_label":"test-server","arguments":"{\"key\":\"value\"}"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" - marshal", func(t *testing.T) {
			data, err := json.Marshal(tt.action)
			if err != nil {
				t.Fatalf("failed to marshal: %v", err)
			}

			var expected, actual map[string]interface{}
			if err := json.Unmarshal([]byte(tt.jsonData), &expected); err != nil {
				t.Fatalf("failed to unmarshal expected JSON: %v", err)
			}
			if err := json.Unmarshal(data, &actual); err != nil {
				t.Fatalf("failed to unmarshal actual JSON: %v", err)
			}

			if !mapsEqual(expected, actual) {
				t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", tt.jsonData, string(data))
			}
		})

		t.Run(tt.name+" - unmarshal", func(t *testing.T) {
			var action schemas.ResponsesToolMessageActionStruct
			if err := json.Unmarshal([]byte(tt.jsonData), &action); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if action.ResponsesMCPApprovalRequestAction == nil {
				t.Fatal("expected ResponsesMCPApprovalRequestAction to be populated")
			}

			if action.ResponsesMCPApprovalRequestAction.Type != "mcp_approval_request" {
				t.Errorf("type mismatch: expected mcp_approval_request, got %s", action.ResponsesMCPApprovalRequestAction.Type)
			}

			// Verify all other fields are nil
			if action.ResponsesComputerToolCallAction != nil {
				t.Error("expected ResponsesComputerToolCallAction to be nil")
			}
			if action.ResponsesWebSearchToolCallAction != nil {
				t.Error("expected ResponsesWebSearchToolCallAction to be nil")
			}
			if action.ResponsesLocalShellToolCallAction != nil {
				t.Error("expected ResponsesLocalShellToolCallAction to be nil")
			}
		})
	}
}

func TestResponsesToolMessageActionStruct_EdgeCases(t *testing.T) {
	t.Run("empty action struct - marshal should error", func(t *testing.T) {
		action := schemas.ResponsesToolMessageActionStruct{}
		_, err := json.Marshal(action)
		if err == nil {
			t.Error("expected error when marshaling empty action struct")
		}
	})

	t.Run("unknown action type - unmarshal to computer tool (default)", func(t *testing.T) {
		jsonData := `{"type":"unknown_action"}`
		var action schemas.ResponsesToolMessageActionStruct
		if err := json.Unmarshal([]byte(jsonData), &action); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		// Default behavior is to unmarshal to computer tool
		if action.ResponsesComputerToolCallAction == nil {
			t.Error("expected ResponsesComputerToolCallAction to be populated for unknown type")
		}
	})

	t.Run("round trip - computer action", func(t *testing.T) {
		original := schemas.ResponsesToolMessageActionStruct{
			ResponsesComputerToolCallAction: &schemas.ResponsesComputerToolCallAction{
				Type: "click",
				X:    schemas.Ptr(150),
				Y:    schemas.Ptr(250),
			},
		}

		data, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var unmarshaled schemas.ResponsesToolMessageActionStruct
		if err := json.Unmarshal(data, &unmarshaled); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}

		if unmarshaled.ResponsesComputerToolCallAction == nil {
			t.Fatal("expected ResponsesComputerToolCallAction to be populated")
		}
		if unmarshaled.ResponsesComputerToolCallAction.Type != "click" {
			t.Errorf("type mismatch: expected click, got %s", unmarshaled.ResponsesComputerToolCallAction.Type)
		}
		if unmarshaled.ResponsesComputerToolCallAction.X == nil || *unmarshaled.ResponsesComputerToolCallAction.X != 150 {
			t.Errorf("X coordinate mismatch")
		}
	})
}

// =============================================================================
// ResponsesTool Marshal/Unmarshal Tests
// =============================================================================

func TestResponsesTool_MarshalUnmarshal_FunctionTool(t *testing.T) {
	tests := []struct {
		name     string
		tool     schemas.ResponsesTool
		jsonData string
	}{
		{
			name: "function tool with name and description",
			tool: schemas.ResponsesTool{
				Type:        schemas.ResponsesToolTypeFunction,
				Name:        schemas.Ptr("get_weather"),
				Description: schemas.Ptr("Get the current weather"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{
					Strict: schemas.Ptr(true),
				},
			},
			jsonData: `{"type":"function","name":"get_weather","description":"Get the current weather","strict":true}`,
		},
		{
			name: "function tool with cache control",
			tool: schemas.ResponsesTool{
				Type:        schemas.ResponsesToolTypeFunction,
				Name:        schemas.Ptr("search_db"),
				Description: schemas.Ptr("Search database"),
				CacheControl: &schemas.CacheControl{
					Type: "ephemeral",
				},
				ResponsesToolFunction: &schemas.ResponsesToolFunction{
					Strict: schemas.Ptr(false),
				},
			},
			jsonData: `{"type":"function","name":"search_db","description":"Search database","cache_control":{"type":"ephemeral"},"strict":false}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" - marshal", func(t *testing.T) {
			data, err := json.Marshal(tt.tool)
			if err != nil {
				t.Fatalf("failed to marshal: %v", err)
			}

			var expected, actual map[string]interface{}
			if err := json.Unmarshal([]byte(tt.jsonData), &expected); err != nil {
				t.Fatalf("failed to unmarshal expected JSON: %v", err)
			}
			if err := json.Unmarshal(data, &actual); err != nil {
				t.Fatalf("failed to unmarshal actual JSON: %v", err)
			}

			if !mapsEqual(expected, actual) {
				t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", tt.jsonData, string(data))
			}
		})

		t.Run(tt.name+" - unmarshal", func(t *testing.T) {
			var tool schemas.ResponsesTool
			if err := json.Unmarshal([]byte(tt.jsonData), &tool); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if tool.Type != schemas.ResponsesToolTypeFunction {
				t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeFunction, tool.Type)
			}

			if tool.ResponsesToolFunction == nil {
				t.Fatal("expected ResponsesToolFunction to be populated")
			}

			if tool.Name == nil || *tool.Name != *tt.tool.Name {
				t.Error("name mismatch")
			}
			if tool.Description == nil || *tool.Description != *tt.tool.Description {
				t.Error("description mismatch")
			}
		})
	}
}

func TestResponsesTool_MarshalUnmarshal_FileSearchTool(t *testing.T) {
	jsonData := `{"type":"file_search","vector_store_ids":null}`

	t.Run("file search tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:                    schemas.ResponsesToolTypeFileSearch,
			ResponsesToolFileSearch: &schemas.ResponsesToolFileSearch{},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("file search tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeFileSearch {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeFileSearch, tool.Type)
		}

		if tool.ResponsesToolFileSearch == nil {
			t.Fatal("expected ResponsesToolFileSearch to be populated")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_ComputerUseTool(t *testing.T) {
	jsonData := `{"type":"computer_use_preview","display_height":1080,"display_width":1920,"environment":"browser"}`

	t.Run("computer use preview tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeComputerUsePreview,
			ResponsesToolComputerUsePreview: &schemas.ResponsesToolComputerUsePreview{
				DisplayWidth:  1920,
				DisplayHeight: 1080,
				Environment:   "browser",
			},
		}
		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("computer use preview tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeComputerUsePreview {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeComputerUsePreview, tool.Type)
		}

		if tool.ResponsesToolComputerUsePreview == nil {
			t.Fatal("expected ResponsesToolComputerUsePreview to be populated")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_WebSearchTool(t *testing.T) {
	jsonData := `{"type":"web_search","search_context_size":"medium"}`

	t.Run("web search tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeWebSearch,
			ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{
				SearchContextSize: schemas.Ptr("medium"),
			},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("web search tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeWebSearch {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeWebSearch, tool.Type)
		}

		if tool.ResponsesToolWebSearch == nil {
			t.Fatal("expected ResponsesToolWebSearch to be populated")
		}

		if tool.ResponsesToolWebSearch.SearchContextSize == nil || *tool.ResponsesToolWebSearch.SearchContextSize != "medium" {
			t.Error("search_context_size mismatch")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_MCPTool(t *testing.T) {
	jsonData := `{"type":"mcp","name":"test_mcp_tool","server_label":"mcp-server-1"}`

	t.Run("mcp tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeMCP,
			Name: schemas.Ptr("test_mcp_tool"),
			ResponsesToolMCP: &schemas.ResponsesToolMCP{
				ServerLabel: "mcp-server-1",
			},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("mcp tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeMCP {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeMCP, tool.Type)
		}

		if tool.ResponsesToolMCP == nil {
			t.Fatal("expected ResponsesToolMCP to be populated")
		}

		if tool.ResponsesToolMCP.ServerLabel != "mcp-server-1" {
			t.Error("server_label mismatch")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_CodeInterpreterTool(t *testing.T) {
	jsonData := `{"type":"code_interpreter","container":null}`

	t.Run("code interpreter tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:                         schemas.ResponsesToolTypeCodeInterpreter,
			ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("code interpreter tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeCodeInterpreter {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeCodeInterpreter, tool.Type)
		}

		if tool.ResponsesToolCodeInterpreter == nil {
			t.Fatal("expected ResponsesToolCodeInterpreter to be populated")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_ImageGenerationTool(t *testing.T) {
	jsonData := `{"type":"image_generation"}`

	t.Run("image generation tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:                         schemas.ResponsesToolTypeImageGeneration,
			ResponsesToolImageGeneration: &schemas.ResponsesToolImageGeneration{},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("image generation tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeImageGeneration {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeImageGeneration, tool.Type)
		}

		if tool.ResponsesToolImageGeneration == nil {
			t.Fatal("expected ResponsesToolImageGeneration to be populated")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_LocalShellTool(t *testing.T) {
	jsonData := `{"type":"local_shell"}`

	t.Run("local shell tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:                    schemas.ResponsesToolTypeLocalShell,
			ResponsesToolLocalShell: &schemas.ResponsesToolLocalShell{},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("local shell tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeLocalShell {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeLocalShell, tool.Type)
		}

		if tool.ResponsesToolLocalShell == nil {
			t.Fatal("expected ResponsesToolLocalShell to be populated")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_CustomTool(t *testing.T) {
	jsonData := `{"type":"custom","name":"custom_tool","description":"A custom tool"}`

	t.Run("custom tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:                schemas.ResponsesToolTypeCustom,
			Name:                schemas.Ptr("custom_tool"),
			Description:         schemas.Ptr("A custom tool"),
			ResponsesToolCustom: &schemas.ResponsesToolCustom{},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("custom tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeCustom {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeCustom, tool.Type)
		}

		if tool.ResponsesToolCustom == nil {
			t.Fatal("expected ResponsesToolCustom to be populated")
		}

		if tool.Name == nil || *tool.Name != "custom_tool" {
			t.Error("name mismatch")
		}
		if tool.Description == nil || *tool.Description != "A custom tool" {
			t.Error("description mismatch")
		}
	})
}

func TestResponsesTool_MarshalUnmarshal_WebSearchPreviewTool(t *testing.T) {
	jsonData := `{"type":"web_search_preview","search_context_size":"high"}`

	t.Run("web search preview tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeWebSearchPreview,
			ResponsesToolWebSearchPreview: &schemas.ResponsesToolWebSearchPreview{
				SearchContextSize: schemas.Ptr("high"),
			},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("web search preview tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeWebSearchPreview {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeWebSearchPreview, tool.Type)
		}

		if tool.ResponsesToolWebSearchPreview == nil {
			t.Fatal("expected ResponsesToolWebSearchPreview to be populated")
		}
	})
}

func TestResponsesTool_EdgeCases(t *testing.T) {
	t.Run("missing type field - unmarshal should error", func(t *testing.T) {
		jsonData := `{"name":"test"}`
		var tool schemas.ResponsesTool
		err := json.Unmarshal([]byte(jsonData), &tool)
		if err == nil {
			t.Error("expected error when unmarshaling tool without type field")
		}
	})

	t.Run("round trip - function tool with all fields", func(t *testing.T) {
		original := schemas.ResponsesTool{
			Type:        schemas.ResponsesToolTypeFunction,
			Name:        schemas.Ptr("get_weather"),
			Description: schemas.Ptr("Get weather info"),
			CacheControl: &schemas.CacheControl{
				Type: "ephemeral",
			},
			ResponsesToolFunction: &schemas.ResponsesToolFunction{
				Strict: schemas.Ptr(true),
			},
		}

		data, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var unmarshaled schemas.ResponsesTool
		if err := json.Unmarshal(data, &unmarshaled); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}

		if unmarshaled.Type != schemas.ResponsesToolTypeFunction {
			t.Error("type mismatch")
		}
		if unmarshaled.Name == nil || *unmarshaled.Name != "get_weather" {
			t.Error("name mismatch")
		}
		if unmarshaled.Description == nil || *unmarshaled.Description != "Get weather info" {
			t.Error("description mismatch")
		}
		if unmarshaled.CacheControl == nil || unmarshaled.CacheControl.Type != "ephemeral" {
			t.Error("cache_control mismatch")
		}
		if unmarshaled.ResponsesToolFunction == nil || unmarshaled.ResponsesToolFunction.Strict == nil || !*unmarshaled.ResponsesToolFunction.Strict {
			t.Error("strict field mismatch")
		}
	})

	t.Run("round trip - web search tool with user location", func(t *testing.T) {
		original := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeWebSearch,
			ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{
				SearchContextSize: schemas.Ptr("medium"),
				UserLocation: &schemas.ResponsesToolWebSearchUserLocation{
					City:     schemas.Ptr("San Francisco"),
					Country:  schemas.Ptr("US"),
					Timezone: schemas.Ptr("America/Los_Angeles"),
				},
			},
		}

		data, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var unmarshaled schemas.ResponsesTool
		if err := json.Unmarshal(data, &unmarshaled); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}

		if unmarshaled.ResponsesToolWebSearch == nil {
			t.Fatal("expected ResponsesToolWebSearch to be populated")
		}
		if unmarshaled.ResponsesToolWebSearch.UserLocation == nil {
			t.Fatal("expected UserLocation to be populated")
		}
		if unmarshaled.ResponsesToolWebSearch.UserLocation.City == nil || *unmarshaled.ResponsesToolWebSearch.UserLocation.City != "San Francisco" {
			t.Error("city mismatch")
		}
	})

	t.Run("nil embedded struct - should marshal type only", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeFunction,
			Name: schemas.Ptr("test"),
			// ResponsesToolFunction is nil
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var result map[string]interface{}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatalf("failed to unmarshal result: %v", err)
		}

		if result["type"] != "function" {
			t.Error("type mismatch")
		}
		if result["name"] != "test" {
			t.Error("name mismatch")
		}
	})
}

func TestToOpenAIResponsesRequest_ToolNormalization(t *testing.T) {
	// Create function tool with unsorted properties
	unsortedParams := &schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("zebra", map[string]interface{}{"type": "string"}),
			schemas.KV("alpha", map[string]interface{}{"type": "number"}),
		),
		Required: []string{"zebra"},
	}

	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("hello"),
				},
			},
		},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("test_func"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: unsortedParams,
					},
				},
				{
					Type:                   schemas.ResponsesToolTypeWebSearch,
					ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{},
				},
			},
		},
	}

	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	// Find the function tool in the result (filterUnsupportedTools may reorder)
	var funcTool *schemas.ResponsesTool
	var nonFuncToolCount int
	for i := range result.Tools {
		if result.Tools[i].Type == schemas.ResponsesToolTypeFunction {
			funcTool = &result.Tools[i]
		} else {
			nonFuncToolCount++
		}
	}

	if funcTool == nil {
		t.Fatal("expected function tool in result")
	}

	// Verify parameters are normalized: Properties keys should preserve original order
	// (user-defined property names are kept in client order for LLM generation quality)
	normalizedParams := funcTool.ResponsesToolFunction.Parameters
	if normalizedParams == nil {
		t.Fatal("expected normalized parameters to be non-nil")
	}
	keys := normalizedParams.Properties.Keys()
	if len(keys) != 2 || keys[0] != "zebra" || keys[1] != "alpha" {
		t.Errorf("expected Properties keys preserved as [zebra, alpha], got %v", keys)
	}

	// Verify non-function tools are present and unaffected
	if nonFuncToolCount != 1 {
		t.Errorf("expected 1 non-function tool, got %d", nonFuncToolCount)
	}

	// Verify original bifrostReq.Params.Tools was NOT mutated
	origParams := bifrostReq.Params.Tools[0].ResponsesToolFunction.Parameters
	origKeys := origParams.Properties.Keys()
	if len(origKeys) != 2 || origKeys[0] != "zebra" || origKeys[1] != "alpha" {
		t.Errorf("original parameters were mutated: expected [zebra, alpha], got %v", origKeys)
	}

	// Verify the ResponsesToolFunction pointer is a different object
	if funcTool.ResponsesToolFunction == bifrostReq.Params.Tools[0].ResponsesToolFunction {
		t.Error("expected ResponsesToolFunction pointer to be a copy, not the original")
	}
}

func TestToOpenAIResponsesRequest_PreservesExplicitEmptyToolParameters(t *testing.T) {
	var tool schemas.ResponsesTool
	err := json.Unmarshal([]byte(`{"type":"function","name":"empty_schema","parameters":{},"strict":false}`), &tool)
	if err != nil {
		t.Fatalf("failed to unmarshal tool: %v", err)
	}

	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("hello"),
				},
			},
		},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{tool},
		},
	}

	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	params := result.Tools[0].ResponsesToolFunction.Parameters
	if params == nil {
		t.Fatal("expected tool parameters to be preserved")
	}

	marshaled, err := schemas.Marshal(params)
	if err != nil {
		t.Fatalf("failed to marshal parameters: %v", err)
	}
	if string(marshaled) != `{}` {
		t.Fatalf("expected parameters to remain {}, got %s", marshaled)
	}
}

func TestResponsesTool_MarshalUnmarshal_ToolSearchTool(t *testing.T) {
	jsonData := `{"type":"tool_search","execution":"client","description":"Search tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}}`

	t.Run("tool search tool - marshal", func(t *testing.T) {
		tool := schemas.ResponsesTool{
			Type:        schemas.ResponsesToolTypeToolSearch,
			Description: schemas.Ptr("Search tools"),
			ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{
				Execution: schemas.Ptr("client"),
				Parameters: &schemas.ToolFunctionParameters{
					Type: "object",
					Properties: schemas.NewOrderedMapFromPairs(
						schemas.KV("query", schemas.NewOrderedMapFromPairs(
							schemas.KV("type", "string"),
						)),
					),
					Required: []string{"query"},
					AdditionalProperties: &schemas.AdditionalPropertiesStruct{
						AdditionalPropertiesBool: schemas.Ptr(false),
					},
				},
			},
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("failed to marshal: %v", err)
		}

		var expected, actual map[string]interface{}
		if err := json.Unmarshal([]byte(jsonData), &expected); err != nil {
			t.Fatalf("failed to unmarshal expected JSON: %v", err)
		}
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatalf("failed to unmarshal actual JSON: %v", err)
		}

		if !mapsEqual(expected, actual) {
			t.Errorf("marshaled JSON mismatch\nexpected: %s\nactual:   %s", jsonData, string(data))
		}
	})

	t.Run("tool search tool - unmarshal", func(t *testing.T) {
		var tool schemas.ResponsesTool
		if err := json.Unmarshal([]byte(jsonData), &tool); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}

		if tool.Type != schemas.ResponsesToolTypeToolSearch {
			t.Errorf("type mismatch: expected %s, got %s", schemas.ResponsesToolTypeToolSearch, tool.Type)
		}
		if tool.ResponsesToolToolSearch == nil {
			t.Fatal("expected ResponsesToolToolSearch to be populated")
		}
		if tool.ResponsesToolToolSearch.Execution == nil || *tool.ResponsesToolToolSearch.Execution != "client" {
			t.Fatal("expected execution=client to be preserved")
		}
		if tool.ResponsesToolToolSearch.Parameters == nil {
			t.Fatal("expected parameters to be preserved")
		}
	})
}

func TestToOpenAIResponsesRequest_PreservesNamespaceAndWebSearchFields(t *testing.T) {
	externalWebAccess := true
	bifrostReq := &schemas.BifrostResponsesRequest{
		Model: "gpt-5.4",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeWebSearch,
					ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{
						ExternalWebAccess:  &externalWebAccess,
						SearchContentTypes: []string{"text", "image"},
					},
				},
				{
					Type:        schemas.ResponsesToolTypeNamespace,
					Name:        schemas.Ptr("mcp__node_repl__"),
					Description: schemas.Ptr("node repl tools"),
					ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
						Tools: []schemas.ResponsesTool{{
							Type:        schemas.ResponsesToolTypeFunction,
							Name:        schemas.Ptr("js"),
							Description: schemas.Ptr("run js"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("code", schemas.NewOrderedMapFromPairs(
											schemas.KV("type", "string"),
										)),
									),
									Required: []string{"code"},
								},
							},
						}},
					},
				},
			},
		},
	}

	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if len(result.Tools) != 2 {
		t.Fatalf("expected 2 tools to survive conversion, got %d", len(result.Tools))
	}

	webSearch := result.Tools[0].ResponsesToolWebSearch
	if webSearch == nil {
		t.Fatal("expected web_search tool to be preserved")
	}
	if webSearch.ExternalWebAccess == nil || !*webSearch.ExternalWebAccess {
		t.Fatal("expected external_web_access=true to be preserved")
	}
	if len(webSearch.SearchContentTypes) != 2 || webSearch.SearchContentTypes[0] != "text" || webSearch.SearchContentTypes[1] != "image" {
		t.Fatalf("expected search_content_types to be preserved, got %+v", webSearch.SearchContentTypes)
	}

	namespace := result.Tools[1]
	if namespace.Type != schemas.ResponsesToolTypeNamespace {
		t.Fatalf("expected namespace tool to survive conversion, got %s", namespace.Type)
	}
	if namespace.ResponsesToolNamespace == nil || len(namespace.ResponsesToolNamespace.Tools) != 1 {
		t.Fatal("expected namespace child tools to be preserved")
	}
}

func TestToOpenAIResponsesRequest_WebSearchContentTypesProviderGating(t *testing.T) {
	tests := []struct {
		name         string
		provider     schemas.ModelProvider
		baseProvider schemas.ModelProvider
		unsupported  *bool
		want         []string
	}{
		{
			name:     "openai preserves search content types",
			provider: schemas.OpenAI,
			want:     []string{"text", "image"},
		},
		{
			name:        "openai datasheet can strip search content types",
			provider:    schemas.OpenAI,
			unsupported: schemas.Ptr(true),
		},
		{
			name:     "bedrock runtime fallback strips search content types",
			provider: schemas.Bedrock,
		},
		{
			name:     "bedrock mantle fallback strips search content types",
			provider: schemas.BedrockMantle,
		},
		{
			name:        "bedrock mantle datasheet can preserve search content types",
			provider:    schemas.BedrockMantle,
			unsupported: schemas.Ptr(false),
			want:        []string{"text", "image"},
		},
		{
			name:         "custom mantle provider uses base provider fallback",
			provider:     schemas.ModelProvider("my-mantle"),
			baseProvider: schemas.BedrockMantle,
		},
		{
			name:         "custom mantle provider reads base provider datasheet",
			provider:     schemas.ModelProvider("my-mantle"),
			baseProvider: schemas.BedrockMantle,
			unsupported:  schemas.Ptr(false),
			want:         []string{"text", "image"},
		},
		{
			name:     "unlisted provider preserves search content types",
			provider: schemas.ModelProvider("openai-compatible"),
			want:     []string{"text", "image"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unsupported != nil {
				capabilityProvider := tc.provider
				if tc.baseProvider != "" {
					capabilityProvider = tc.baseProvider
				}
				schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
					if provider != capabilityProvider || model != "openai.gpt-5.6-luna" {
						return nil
					}
					return &schemas.ModelCapabilities{UnsupportedFields: map[string]bool{
						schemas.FieldSearchContentTypes: *tc.unsupported,
					}}
				})
				t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
			}

			searchContentTypes := []string{"text", "image"}
			request := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "openai.gpt-5.6-luna",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
					Type: schemas.ResponsesToolTypeWebSearch,
					ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{
						SearchContentTypes: searchContentTypes,
					},
				}}},
			}

			var ctx *schemas.BifrostContext
			if tc.baseProvider != "" {
				ctx = schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
					schemas.BifrostContextKeyBaseProviderType, tc.baseProvider)
			}

			result := ToOpenAIResponsesRequest(ctx, request)
			require.NotNil(t, result)
			require.Len(t, result.Tools, 1)
			require.NotNil(t, result.Tools[0].ResponsesToolWebSearch)
			require.Equal(t, tc.want, result.Tools[0].ResponsesToolWebSearch.SearchContentTypes)
			require.Equal(t, searchContentTypes, request.Params.Tools[0].ResponsesToolWebSearch.SearchContentTypes,
				"conversion must not mutate the caller's tool")
		})
	}
}

// =============================================================================
// Helper Functions
// =============================================================================

// mapsEqual compares two maps for equality (including nested maps and arrays)
func mapsEqual(a, b map[string]interface{}) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v1 := range a {
		v2, ok := b[k]
		if !ok {
			return false
		}

		if !valuesEqual(v1, v2) {
			return false
		}
	}

	return true
}

// valuesEqual compares two values for equality (handles nested structures)
func valuesEqual(v1, v2 interface{}) bool {
	switch val1 := v1.(type) {
	case map[string]interface{}:
		val2, ok := v2.(map[string]interface{})
		if !ok {
			return false
		}
		return mapsEqual(val1, val2)

	case []interface{}:
		val2, ok := v2.([]interface{})
		if !ok {
			return false
		}
		if len(val1) != len(val2) {
			return false
		}
		for i := range val1 {
			if !valuesEqual(val1[i], val2[i]) {
				return false
			}
		}
		return true

	default:
		// For primitives, use direct comparison
		return v1 == v2
	}
}

func TestToOpenAIResponsesRequest_OpenRouterServerToolsPreserved(t *testing.T) {
	makeReq := func(provider schemas.ModelProvider, toolType schemas.ResponsesToolType) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    "anthropic/claude-haiku-4.5",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				},
			},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{{Type: toolType}},
			},
		}
	}

	// Any tool under the "openrouter:" namespace must survive for the OpenRouter
	// provider (web_search, web_fetch, and any future server tool).
	for _, toolType := range []schemas.ResponsesToolType{"openrouter:web_search", "openrouter:web_fetch"} {
		t.Run("openrouter keeps "+string(toolType), func(t *testing.T) {
			result := ToOpenAIResponsesRequest(nil, makeReq(schemas.OpenRouter, toolType))
			if result == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}
			if len(result.Tools) != 1 || result.Tools[0].Type != toolType {
				t.Fatalf("expected %s to be preserved for OpenRouter, got %+v", toolType, result.Tools)
			}
		})
	}

	t.Run("openai strips openrouter: namespace tools", func(t *testing.T) {
		result := ToOpenAIResponsesRequest(nil, makeReq(schemas.OpenAI, "openrouter:web_search"))
		if result == nil {
			t.Fatal("ToOpenAIResponsesRequest returned nil")
		}
		if len(result.Tools) != 0 {
			t.Fatalf("expected openrouter: tools to be stripped for OpenAI, got %+v", result.Tools)
		}
	})
}

// Reverse-direction guard for the Responses path: a Gemini thoughtSignature embedded in
// call_id ("<baseID>_ts_<sig>") must be stripped to the base ID before reaching OpenAI,
// which rejects input[].id over 64 chars. The call and its output strip identically so
// they still pair, and the caller's input is left intact.
func TestToOpenAIResponsesRequest_StripsThoughtSignatureFromCallID(t *testing.T) {
	// "_ts_" is the separator used by the native Gemini converters to embed signatures.
	embeddedID := "search_ts_" + strings.Repeat("A", 6000)

	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(embeddedID),
					Name:      schemas.Ptr("search"),
					Arguments: schemas.Ptr("{}"),
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(embeddedID),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesToolCallOutputStr: schemas.Ptr("result"),
					},
				},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	result := ToOpenAIResponsesRequest(ctx, req)
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	out := result.Input.OpenAIResponsesRequestInputArray
	callID := *out[0].ResponsesToolMessage.CallID
	outputCallID := *out[1].ResponsesToolMessage.CallID

	if callID != "search" {
		t.Errorf("function_call id: got %q, want %q", callID, "search")
	}
	if len(callID) > 64 {
		t.Errorf("function_call id exceeds OpenAI's 64-char limit: %d chars", len(callID))
	}
	if outputCallID != callID {
		t.Errorf("function_call_output id %q must match function_call id %q", outputCallID, callID)
	}

	// The caller's history must be untouched so a later Gemini turn can recover the signature.
	if *req.Input[0].ResponsesToolMessage.CallID != embeddedID {
		t.Error("original function_call call_id was mutated")
	}
	if *req.Input[1].ResponsesToolMessage.CallID != embeddedID {
		t.Error("original function_call_output call_id was mutated")
	}
}

// TestToOpenAIResponsesRequest_EncryptedFunctionArgsOnlyToOpenAI checks a replayed encrypted_function_args
// reaches OpenAI and no other host, as Codex does, and that the caller's history keeps it.
func TestToOpenAIResponsesRequest_EncryptedFunctionArgsOnlyToOpenAI(t *testing.T) {
	type host struct {
		provider schemas.ModelProvider
		base     schemas.ModelProvider // set for a custom provider
		keep     bool
	}
	hosts := []host{
		{provider: schemas.OpenAI, keep: true},
		{provider: schemas.Azure},
		{provider: schemas.BedrockMantle},
		{provider: schemas.Bedrock},
		{provider: schemas.Vertex},
		{provider: schemas.XAI},
		{provider: schemas.OpenRouter},
		{provider: schemas.Fireworks},
		{provider: schemas.Perplexity},
		{provider: schemas.Databricks},
		{provider: schemas.Baseten},
		{provider: schemas.BytePlus},
		{provider: schemas.GithubCopilot},
		{provider: schemas.VLLM},
		{provider: "my-openai-compatible", base: schemas.OpenAI},
	}
	input := func(args []string) []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{
			{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: new("spawn a worker")}},
			{Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"), Name: new("spawn_agent"), Namespace: new("collaboration"),
				Arguments: new(`{"message":"read clue-a.txt"}`), EncryptedFunctionArgs: new(args)}},
			{Type: new(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("spawned")}}},
		}
	}
	for _, h := range hosts {
		for name, args := range map[string][]string{"plaintext": {}, "encrypted": {"message"}} {
			t.Run(string(h.provider)+"/"+name, func(t *testing.T) {
				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				defer cancel()
				if h.base != "" {
					ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, h.base)
				}
				req := &schemas.BifrostResponsesRequest{Provider: h.provider, Model: "gpt-5.4-mini", Input: input(args)}
				compact := &schemas.BifrostCompactionRequest{Provider: h.provider, Model: "gpt-5.4-mini", Input: input(args)}

				result := ToOpenAIResponsesRequest(ctx, req)
				require.NotNil(t, result)
				body, err := sonic.Marshal(result.Input)
				require.NoError(t, err)
				compacted, err := sonic.Marshal(ToOpenAICompactionRequest(ctx, compact).Input)
				require.NoError(t, err)

				for label, sent := range map[string][]byte{"responses": body, "compaction": compacted} {
					require.Equal(t, h.keep, strings.Contains(string(sent), `"encrypted_function_args"`), "%s body: %s", label, sent)
				}
				require.Equal(t, args, *req.Input[1].ResponsesToolMessage.EncryptedFunctionArgs, "caller's history was mutated")
			})
		}
	}
}

// TestToOpenAIResponsesRequest_DropsForeignCustomToolCallItemID checks a custom_tool_call id must begin with "ctc".
func TestToOpenAIResponsesRequest_DropsForeignCustomToolCallItemID(t *testing.T) {
	for _, tc := range []struct {
		itemID string
		keep   bool
	}{{"fc_x", false}, {"ctc_x", true}} {
		t.Run(tc.itemID, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-5-mini",
				Input: []schemas.ResponsesMessage{{
					ID:   schemas.Ptr(tc.itemID),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeCustomToolCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:                  schemas.Ptr("call_1"),
						Name:                    schemas.Ptr("code_exec"),
						ResponsesCustomToolCall: &schemas.ResponsesCustomToolCall{Input: "print(1)"},
					},
				}},
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			converted := ToOpenAIResponsesRequest(ctx, req)
			got := converted.Input.OpenAIResponsesRequestInputArray[0]
			if tc.keep != (got.ID != nil && *got.ID == tc.itemID) || (!tc.keep && got.ID != nil) {
				t.Errorf("id = %v, keep = %v", got.ID, tc.keep)
			}
			if got.ResponsesToolMessage == nil || got.ResponsesToolMessage.CallID == nil || *got.ResponsesToolMessage.CallID != "call_1" {
				t.Error("call_id changed")
			}
			if req.Input[0].ID == nil || *req.Input[0].ID != tc.itemID {
				t.Error("original id was mutated")
			}
		})
	}
}

// TestToOpenAIResponsesRequest_DropsForeignFunctionCallItemID verifies that a
// replayed function_call item whose id does not begin with "fc" (e.g. Gemini
// streaming reuses the "<id>_ts_<sig>" call id as the item id) has its id dropped
// on the wire while call_id is left untouched, so the function_call_output still
// pairs with its call and the caller's history is not mutated.
func TestToOpenAIResponsesRequest_DropsForeignFunctionCallItemID(t *testing.T) {
	longSig := strings.Repeat("A", 100)
	cases := []struct {
		name       string
		itemID     *string
		callID     string
		wantID     *string // nil means the id key must be absent on the wire
		wantCallID string
	}{
		{name: "gemini _ts_ item id dropped, call_id kept", itemID: schemas.Ptr("call_abc_ts_QUJD"), callID: "call_abc_ts_QUJD", wantID: nil, wantCallID: "call_abc_ts_QUJD"},
		{name: "plain call_ item id dropped", itemID: schemas.Ptr("call_abc"), callID: "call_abc", wantID: nil, wantCallID: "call_abc"},
		{name: "fc_ item id preserved", itemID: schemas.Ptr("fc_abc"), callID: "call_abc", wantID: schemas.Ptr("fc_abc"), wantCallID: "call_abc"},
		{name: "nil item id stays absent", itemID: nil, callID: "call_abc", wantID: nil, wantCallID: "call_abc"},
		{name: "long _ts_ id: item id dropped and call_id stripped", itemID: schemas.Ptr("call_abc_ts_" + longSig), callID: "call_abc_ts_" + longSig, wantID: nil, wantCallID: "call_abc"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var origID *string
			if tc.itemID != nil {
				origID = schemas.Ptr(*tc.itemID)
			}
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o",
				Input: []schemas.ResponsesMessage{
					{
						Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("weather?")},
					},
					{
						ID:   origID,
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr(tc.callID),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{"city":"SF"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr(tc.callID),
							Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("22C")},
						},
					},
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			converted := ToOpenAIResponsesRequest(ctx, req)
			if converted == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}
			wire, err := sonic.Marshal(converted)
			if err != nil {
				t.Fatalf("marshal wire request: %v", err)
			}
			var payload struct {
				Input []map[string]json.RawMessage `json:"input"`
			}
			if err := sonic.Unmarshal(wire, &payload); err != nil {
				t.Fatalf("unmarshal wire request: %v", err)
			}
			if len(payload.Input) != 3 {
				t.Fatalf("wire input length: got %d, want 3", len(payload.Input))
			}

			functionCall := payload.Input[1]
			rawID, hasID := functionCall["id"]
			if tc.wantID == nil {
				if hasID {
					t.Errorf("function_call id must be absent on the wire, got %s", rawID)
				}
			} else {
				var gotID string
				if err := sonic.Unmarshal(rawID, &gotID); err != nil || gotID != *tc.wantID {
					t.Errorf("function_call id: got %q, want %q (err=%v)", gotID, *tc.wantID, err)
				}
			}
			var gotCallID string
			if err := sonic.Unmarshal(functionCall["call_id"], &gotCallID); err != nil || gotCallID != tc.wantCallID {
				t.Errorf("function_call call_id: got %q, want %q (err=%v)", gotCallID, tc.wantCallID, err)
			}
			var gotOutputCallID string
			if err := sonic.Unmarshal(payload.Input[2]["call_id"], &gotOutputCallID); err != nil || gotOutputCallID != gotCallID {
				t.Errorf("function_call_output call_id %q must match function_call call_id %q (err=%v)", gotOutputCallID, gotCallID, err)
			}

			// The caller's history is shared with plugins and the fallback chain.
			switch {
			case tc.itemID == nil && req.Input[1].ID != nil:
				t.Error("original function_call id was set")
			case tc.itemID != nil && (req.Input[1].ID == nil || *req.Input[1].ID != *tc.itemID):
				t.Error("original function_call id was mutated")
			}
			if *req.Input[1].ResponsesToolMessage.CallID != tc.callID {
				t.Error("original function_call call_id was mutated")
			}
		})
	}
}

func TestToOpenAIResponsesRequest_OmitsRoleFromNonMessageInputItems(t *testing.T) {
	assistant := schemas.ResponsesInputMessageRoleAssistant
	user := schemas.ResponsesInputMessageRoleUser
	messageType := schemas.ResponsesMessageTypeMessage
	functionCallType := schemas.ResponsesMessageTypeFunctionCall
	req := &schemas.BifrostResponsesRequest{
		Model: "gpt-4o",
		Input: []schemas.ResponsesMessage{
			{
				Type:    &messageType,
				Role:    &user,
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			},
			{
				Type: &functionCallType,
				Role: &assistant,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("call_123"),
					Name:      schemas.Ptr("search"),
					Arguments: schemas.Ptr(`{"query":"bifrost"}`),
				},
			},
		},
	}

	converted := ToOpenAIResponsesRequest(nil, req)
	if converted == nil {
		t.Fatal("ToOpenAIResponsesRequest returned nil")
	}
	wire, err := sonic.Marshal(converted)
	if err != nil {
		t.Fatalf("marshal wire request: %v", err)
	}

	var payload struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := sonic.Unmarshal(wire, &payload); err != nil {
		t.Fatalf("unmarshal wire request: %v", err)
	}

	items := make(map[string]map[string]json.RawMessage, len(payload.Input))
	for _, raw := range payload.Input {
		var item map[string]json.RawMessage
		if err := sonic.Unmarshal(raw, &item); err != nil {
			t.Fatalf("unmarshal input item: %v", err)
		}
		var itemType string
		if err := sonic.Unmarshal(item["type"], &itemType); err != nil {
			t.Fatalf("unmarshal input item type: %v", err)
		}
		items[itemType] = item
	}

	message := items["message"]
	var messageRole string
	if err := sonic.Unmarshal(message["role"], &messageRole); err != nil || messageRole != "user" {
		t.Errorf("message role: got %q, want %q (err=%v)", messageRole, "user", err)
	}
	functionCall := items["function_call"]
	if _, ok := functionCall["role"]; ok {
		t.Error("function_call role present in wire request")
	}
	for field, want := range map[string]string{"call_id": "call_123", "name": "search", "arguments": `{"query":"bifrost"}`} {
		var got string
		if err := sonic.Unmarshal(functionCall[field], &got); err != nil || got != want {
			t.Errorf("function_call %s: got %q, want %q (err=%v)", field, got, want, err)
		}
	}
	if req.Input[0].Role == nil || req.Input[1].Role == nil {
		t.Error("original input roles were mutated")
	}
}

// TestToOpenAIResponsesRequest_StripsGeminiResidueFromResponsesInput verifies that
// Gemini-streamed item fields (status, IDs, signatures, content-block shapes) are
// stripped when converting to OpenAI input. All items are value copies; the caller's
// input is never mutated. Each case documents which field and item type is stripped.
func TestToOpenAIResponsesRequest_StripsGeminiResidueFromResponsesInput(t *testing.T) {
	assistant := schemas.ResponsesInputMessageRoleAssistant
	user := schemas.ResponsesInputMessageRoleUser
	messageType := schemas.ResponsesMessageTypeMessage
	reasoningType := schemas.ResponsesMessageTypeReasoning
	functionCallOutputType := schemas.ResponsesMessageTypeFunctionCallOutput
	webSearchCallType := schemas.ResponsesMessageTypeWebSearchCall

	cases := []struct {
		name        string
		input       schemas.ResponsesMessage
		wantWire    func(t *testing.T, item map[string]json.RawMessage)
		origMutable bool // if true, assert original input still has the field
	}{
		{
			name: "status stripped from message",
			input: schemas.ResponsesMessage{
				Type:   &messageType,
				Role:   &user,
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("hello"),
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if _, ok := item["status"]; ok {
					t.Error("status present in wire request")
				}
			},
			origMutable: true,
		},
		{
			// An assistant message with an id is a ResponseOutputMessageParam, where id and
			// status are both required. Keeping the id while dropping the status leaves an
			// item that matches neither input shape, which strict validators reject (#8593).
			name: "status kept on assistant output message with id",
			input: schemas.ResponsesMessage{
				Type:   &messageType,
				Role:   &assistant,
				ID:     schemas.Ptr("msg_replayed"),
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("hello")},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if string(item["id"]) != `"msg_replayed"` {
					t.Errorf("id: got %s, want \"msg_replayed\"", item["id"])
				}
				if string(item["status"]) != `"completed"` {
					t.Errorf("status: got %s, want \"completed\" (id without status is not a valid input item)", item["status"])
				}
			},
			origMutable: true,
		},
		{
			name: "status stripped from reasoning",
			input: schemas.ResponsesMessage{
				Type:   &reasoningType,
				Status: schemas.Ptr("in_progress"),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Text: "thinking"},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if _, ok := item["status"]; ok {
					t.Error("status present in wire request")
				}
			},
			origMutable: true,
		},
		{
			name: "reasoning item ID stripped (non-rs_ prefix)",
			input: schemas.ResponsesMessage{
				Type:   &reasoningType,
				ID:     schemas.Ptr("msg_abc123_reasoning_0"),
				Status: schemas.Ptr("completed"),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Text: "thinking"},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if _, ok := item["id"]; ok {
					t.Error("id present in wire request for reasoning item")
				}
			},
			origMutable: true,
		},
		{
			name: "native reasoning ID preserved (rs_ prefix)",
			input: schemas.ResponsesMessage{
				Type:   &reasoningType,
				ID:     schemas.Ptr("rs_abc123"),
				Status: schemas.Ptr("completed"),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Text: "native thinking"},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				// rs_ IDs should be preserved for native replay
				if _, ok := item["id"]; !ok {
					t.Error("rs_ id should be preserved in wire request for reasoning item")
				}
				var id string
				if err := sonic.Unmarshal(item["id"], &id); err != nil {
					t.Fatalf("unmarshal id: %v", err)
				}
				if id != "rs_abc123" {
					t.Errorf("expected id rs_abc123, got %q", id)
				}
			},
			origMutable: true,
		},
		{
			name: "function_call_output ID and Name stripped",
			input: schemas.ResponsesMessage{
				Type:   &functionCallOutputType,
				Role:   &user,
				ID:     schemas.Ptr("func_resp_abc123"),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_123"),
					Name:   schemas.Ptr("get_weather"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature": 72}`),
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if _, ok := item["id"]; ok {
					t.Error("id present in wire request for function_call_output")
				}
				if _, ok := item["name"]; ok {
					t.Error("name present in wire request for function_call_output")
				}
				if _, ok := item["status"]; ok {
					t.Error("status present in wire request for function_call_output")
				}
			},
			origMutable: true,
		},
		{
			name: "web_search_call ID and status stripped",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("msg_abc_ws_0"),
				Status: schemas.Ptr("in_progress"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ws_123"),
					Name:   schemas.Ptr("web_search"),
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if _, ok := item["id"]; ok {
					t.Error("id present in wire request for web_search_call")
				}
				if _, ok := item["status"]; ok {
					t.Error("status present in wire request for web_search_call")
				}
			},
			origMutable: true,
		},
		{
			// A web_search_call with a native OpenAI "ws_" id and a valid status is replayed
			// as is: OpenAI rejects it without status ("Missing required parameter:
			// input[N].status") and Codex-style backends without id (#8382).
			name: "native web_search_call keeps id and status",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("ws_replay_probe"),
				Status: schemas.Ptr("completed"),
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if string(item["id"]) != `"ws_replay_probe"` {
					t.Errorf("id: got %s, want \"ws_replay_probe\"", item["id"])
				}
				if string(item["status"]) != `"completed"` {
					t.Errorf("status: got %s, want \"completed\"", item["status"])
				}
			},
			origMutable: true,
		},
		{
			// OpenAI defines "incomplete" for an interrupted web search, and requires
			// status on a replayed web_search_call just like the other values.
			name: "native incomplete web_search_call keeps id and status",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("ws_replay_probe"),
				Status: schemas.Ptr("incomplete"),
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				if string(item["id"]) != `"ws_replay_probe"` {
					t.Errorf("id: got %s, want \"ws_replay_probe\"", item["id"])
				}
				if string(item["status"]) != `"incomplete"` {
					t.Errorf("status: got %s, want \"incomplete\"", item["status"])
				}
			},
			origMutable: true,
		},
		{
			// Gemini synthesizes "ws_<n>" for an ID-less search call and marks it completed.
			// OpenAI does not know that id and answers 400 "Item with id ... not found".
			name: "gemini synthetic ws_<n> web_search_call stripped",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("ws_0"),
				Status: schemas.Ptr("completed"),
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				for _, field := range []string{"id", "status"} {
					if _, ok := item[field]; ok {
						t.Errorf("%s present in wire request for web_search_call", field)
					}
				}
			},
			origMutable: true,
		},
		{
			// A "ws_" id with a status OpenAI does not define is not a native item.
			name: "web_search_call with ws_ id and foreign status stripped",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("ws_replay_probe"),
				Status: schemas.Ptr("pending"),
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				for _, field := range []string{"id", "status"} {
					if _, ok := item[field]; ok {
						t.Errorf("%s present in wire request for web_search_call", field)
					}
				}
			},
			origMutable: true,
		},
		{
			name: "signature stripped from content blocks",
			input: schemas.ResponsesMessage{
				Type:   &messageType,
				Role:   &assistant,
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:      schemas.ResponsesOutputMessageContentTypeText,
							Text:      schemas.Ptr("hello"),
							Signature: schemas.Ptr("base64encodedSig"),
						},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				// Content is marshaled as a direct array of blocks
				var blocks []map[string]json.RawMessage
				if err := sonic.Unmarshal(item["content"], &blocks); err != nil {
					t.Fatalf("unmarshal content: %v", err)
				}
				if len(blocks) > 0 {
					if _, ok := blocks[0]["signature"]; ok {
						t.Error("signature present in content block")
					}
				}
			},
			origMutable: true,
		},
		{
			name: "signature stripping does not mutate caller's content blocks",
			input: schemas.ResponsesMessage{
				Type:   &messageType,
				Role:   &assistant,
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:      schemas.ResponsesOutputMessageContentTypeText,
							Text:      schemas.Ptr("thinking"),
							Signature: schemas.Ptr("sig_abc123"),
						},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				var blocks []map[string]json.RawMessage
				if err := sonic.Unmarshal(item["content"], &blocks); err != nil {
					t.Fatalf("unmarshal content: %v", err)
				}
				if len(blocks) > 0 && blocks[0] != nil {
					if _, ok := blocks[0]["signature"]; ok {
						t.Error("signature present in wire content block")
					}
				}
			},
			origMutable: false,
		},
		{
			// OpenAI's web_search_call input item carries only id, status and action;
			// Gemini-shaped history adds call_id and name, which OpenAI rejects with
			// "Unknown parameter: input[N].call_id". Live OpenAI accepts the bare item.
			name: "web_search_call call_id and name stripped",
			input: schemas.ResponsesMessage{
				Type:   &webSearchCallType,
				ID:     schemas.Ptr("msg_abc_ws_0"),
				Status: schemas.Ptr("in_progress"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ws_123"),
					Name:   schemas.Ptr("web_search"),
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				for _, field := range []string{"id", "status", "call_id", "name"} {
					if _, ok := item[field]; ok {
						t.Errorf("%s present in wire request for web_search_call", field)
					}
				}
			},
			origMutable: true,
		},
		{
			// arguments is a required string on function_call; a call with no
			// arguments (nil or "") must be sent as "{}" or OpenAI returns
			// "Missing required parameter: input[N].arguments".
			name: "function_call without arguments gets {}",
			input: schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_123"),
					Name:   schemas.Ptr("get_weather"),
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				var args string
				if err := sonic.Unmarshal(item["arguments"], &args); err != nil || args != "{}" {
					t.Errorf("function_call arguments = %s, want \"{}\" (err=%v)", item["arguments"], err)
				}
			},
			origMutable: true,
		},
		{
			name: "function_call with empty-string arguments gets {}",
			input: schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("call_123"),
					Name:      schemas.Ptr("get_weather"),
					Arguments: schemas.Ptr(""),
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				var args string
				if err := sonic.Unmarshal(item["arguments"], &args); err != nil || args != "{}" {
					t.Errorf("function_call arguments = %s, want \"{}\" (err=%v)", item["arguments"], err)
				}
			},
			origMutable: true,
		},
		{
			// A bare "text" content block (Anthropic/Gemini spelling) is not an
			// OpenAI content part; assistant history must be output_text.
			name: "bare text block retagged output_text on assistant message",
			input: schemas.ResponsesMessage{
				Type: &messageType,
				Role: &assistant,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesMessageContentBlockType("text"), Text: schemas.Ptr("This is a response"), Signature: schemas.Ptr("sig")},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				var blocks []map[string]json.RawMessage
				if err := sonic.Unmarshal(item["content"], &blocks); err != nil || len(blocks) != 1 {
					t.Fatalf("unmarshal content: %v (%s)", err, item["content"])
				}
				var typ string
				if err := sonic.Unmarshal(blocks[0]["type"], &typ); err != nil || typ != "output_text" {
					t.Errorf("assistant text block type = %s, want output_text", blocks[0]["type"])
				}
				if _, ok := blocks[0]["signature"]; ok {
					t.Error("signature present in content block")
				}
			},
			origMutable: false,
		},
		{
			name: "bare text block retagged input_text on user message",
			input: schemas.ResponsesMessage{
				Type: &messageType,
				Role: &user,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesMessageContentBlockType("text"), Text: schemas.Ptr("hello")},
					},
				},
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				var blocks []map[string]json.RawMessage
				if err := sonic.Unmarshal(item["content"], &blocks); err != nil || len(blocks) != 1 {
					t.Fatalf("unmarshal content: %v (%s)", err, item["content"])
				}
				var typ string
				if err := sonic.Unmarshal(blocks[0]["type"], &typ); err != nil || typ != "input_text" {
					t.Errorf("user text block type = %s, want input_text", blocks[0]["type"])
				}
			},
			origMutable: true,
		},
		{
			// summary is a required array on reasoning items. A reasoning item that
			// reaches the converter with no summary (e.g. a foreign wrapper shape the
			// schema could not map) must still carry "summary": [] on the wire; live
			// OpenAI accepts that, and rejects the item without the field.
			name: "reasoning item without summary emits summary []",
			input: schemas.ResponsesMessage{
				Type: &reasoningType,
				ID:   schemas.Ptr("msg_abc123_reasoning_0"),
			},
			wantWire: func(t *testing.T, item map[string]json.RawMessage) {
				raw, ok := item["summary"]
				if !ok {
					t.Fatalf("summary missing from reasoning item: %v", item)
				}
				var summary []json.RawMessage
				if err := sonic.Unmarshal(raw, &summary); err != nil || summary == nil || len(summary) != 0 {
					t.Errorf("summary = %s, want []", raw)
				}
				if _, ok := item["id"]; ok {
					t.Error("non-rs_ id present in wire request for reasoning item")
				}
			},
			origMutable: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Model: "gpt-4o",
				Input: []schemas.ResponsesMessage{tc.input},
			}
			// Snapshot the request's own item, since tc.input is only copied into it
			origStatus, origID := req.Input[0].Status, req.Input[0].ID
			var origStatusVal, origIDVal string
			if origStatus != nil {
				origStatusVal = *origStatus
			}
			if origID != nil {
				origIDVal = *origID
			}

			converted := ToOpenAIResponsesRequest(nil, req)
			if converted == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}

			wire, err := sonic.Marshal(converted)
			if err != nil {
				t.Fatalf("marshal wire request: %v", err)
			}

			var payload struct {
				Input []json.RawMessage `json:"input"`
			}
			if err := sonic.Unmarshal(wire, &payload); err != nil {
				t.Fatalf("unmarshal wire request: %v", err)
			}

			if len(payload.Input) == 0 {
				t.Fatal("no input items in converted request")
			}

			var item map[string]json.RawMessage
			if err := sonic.Unmarshal(payload.Input[0], &item); err != nil {
				t.Fatalf("unmarshal input item: %v", err)
			}

			tc.wantWire(t, item)

			// Verify caller's input is unmutated
			if tc.origMutable {
				if req.Input[0].Status != origStatus || (origStatus != nil && *origStatus != origStatusVal) {
					t.Error("original input status was mutated")
				}
				if req.Input[0].ID != origID || (origID != nil && *origID != origIDVal) {
					t.Error("original input ID was mutated")
				}
			} else {
				// origMutable: false means we should NOT have mutated content blocks
				if tc.input.Content != nil && len(tc.input.Content.ContentBlocks) > 0 {
					for _, block := range tc.input.Content.ContentBlocks {
						if block.Signature == nil {
							t.Error("original content block signature was mutated (should not be nil)")
						}
					}
				}
			}
		})
	}
}

// Mantle requires an id on a replayed reasoning item and accepts any value, including the
// msg_ ids it mints itself, so the non-rs_ strip must not reach it. OpenAI keeps the strip.
func TestToOpenAIResponsesRequest_ReasoningIDOnMantle(t *testing.T) {
	reasoningType := schemas.ResponsesMessageTypeReasoning
	for _, tc := range []struct {
		provider schemas.ModelProvider
		wantID   bool
	}{
		{schemas.BedrockMantle, true},
		{schemas.Bedrock, true},
		{schemas.OpenAI, false},
		{schemas.Azure, false},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "openai.gpt-oss-120b",
				Input: []schemas.ResponsesMessage{{
					Type: &reasoningType,
					ID:   schemas.Ptr("msg_b742cb8249a3aff3"),
					Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("run ls")},
					}},
					ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
				}},
			}
			wire, err := sonic.Marshal(ToOpenAIResponsesRequest(nil, req))
			if err != nil {
				t.Fatalf("marshal wire request: %v", err)
			}
			var payload struct {
				Input []map[string]json.RawMessage `json:"input"`
			}
			if err := sonic.Unmarshal(wire, &payload); err != nil || len(payload.Input) != 1 {
				t.Fatalf("unmarshal wire request: %v (%s)", err, wire)
			}
			id, has := payload.Input[0]["id"]
			if tc.wantID && string(id) != `"msg_b742cb8249a3aff3"` {
				t.Errorf("id = %s, want the replayed msg_ id kept", id)
			}
			if !tc.wantID && has {
				t.Errorf("id = %s, want it stripped", id)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_DefaultsImageDetail verifies input_image blocks
// missing the detail field get "auto" on the wire (OpenAI's schema requires it
// and strict validators like vLLM reject requests without it), explicit values
// are preserved, and the caller's input is never mutated.
func TestToOpenAIResponsesRequest_DefaultsImageDetail(t *testing.T) {
	imageURL := "data:image/png;base64,iVBORw0KGgo="
	bifrostReq := &schemas.BifrostResponsesRequest{
		Model: "gpt-4o",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: schemas.Ptr("what is in this image?"),
						},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
								ImageURL: &imageURL,
							},
						},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
								ImageURL: &imageURL,
								Detail:   schemas.Ptr("high"),
							},
						},
					},
				},
			},
		},
	}

	req := ToOpenAIResponsesRequest(nil, bifrostReq)
	if req == nil {
		t.Fatal("converted request is nil")
	}

	blocks := req.Input.OpenAIResponsesRequestInputArray[0].Content.ContentBlocks
	if len(blocks) != 3 {
		t.Fatalf("content blocks: got %d, want 3", len(blocks))
	}
	if blocks[1].ResponsesInputMessageContentBlockImage.Detail == nil ||
		*blocks[1].ResponsesInputMessageContentBlockImage.Detail != "auto" {
		t.Errorf("missing detail not defaulted to auto: %v", blocks[1].ResponsesInputMessageContentBlockImage.Detail)
	}
	if blocks[2].ResponsesInputMessageContentBlockImage.Detail == nil ||
		*blocks[2].ResponsesInputMessageContentBlockImage.Detail != "high" {
		t.Errorf("explicit detail not preserved: %v", blocks[2].ResponsesInputMessageContentBlockImage.Detail)
	}

	// Wire-level: the marshaled JSON must carry detail on every input_image.
	data, err := sonic.Marshal(req)
	if err != nil {
		t.Fatalf("marshal converted request: %v", err)
	}
	if strings.Count(string(data), `"detail"`) != 2 {
		t.Errorf("wire JSON does not carry detail on both image blocks: %s", data)
	}

	// Caller's input must remain untouched.
	original := bifrostReq.Input[0].Content.ContentBlocks[1].ResponsesInputMessageContentBlockImage
	if original.Detail != nil {
		t.Errorf("caller's input was mutated: detail = %q", *original.Detail)
	}
}

// TestToOpenAIResponsesRequest_DefaultsToolOutputImageDetail verifies an input_image
// returned by a tool (inside function_call_output.output) gets the same "auto"
// default as one in a message's own content. vLLM rejects the whole request with
// "detail: Field required" otherwise, and the image stays in history so every later
// turn fails too.
func TestToOpenAIResponsesRequest_DefaultsToolOutputImageDetail(t *testing.T) {
	imageURL := "data:image/png;base64,iVBORw0KGgo="
	toolOutput := func(callType schemas.ResponsesMessageType, detail *string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(callType),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: schemas.Ptr("here is the file"),
						},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
								ImageURL: &imageURL,
								Detail:   detail,
							},
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name       string
		message    schemas.ResponsesMessage
		wantDetail string
	}{
		{"function_call_output missing detail", toolOutput(schemas.ResponsesMessageTypeFunctionCallOutput, nil), "auto"},
		{"custom_tool_call_output missing detail", toolOutput(schemas.ResponsesMessageTypeCustomToolCallOutput, nil), "auto"},
		{"explicit detail preserved", toolOutput(schemas.ResponsesMessageTypeFunctionCallOutput, schemas.Ptr("low")), "low"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostResponsesRequest{Model: "gpt-4o", Input: []schemas.ResponsesMessage{tt.message}}

			req := ToOpenAIResponsesRequest(nil, bifrostReq)
			require.NotNil(t, req)
			blocks := req.Input.OpenAIResponsesRequestInputArray[0].ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks
			require.Len(t, blocks, 2)
			require.NotNil(t, blocks[1].ResponsesInputMessageContentBlockImage.Detail, "tool output image left without detail")
			require.Equal(t, tt.wantDetail, *blocks[1].ResponsesInputMessageContentBlockImage.Detail)

			data, err := sonic.Marshal(req)
			require.NoError(t, err)
			require.Contains(t, string(data), `"detail":"`+tt.wantDetail+`"`, "wire JSON: %s", data)

			// Caller's input must remain untouched.
			original := tt.message.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[1].ResponsesInputMessageContentBlockImage
			if tt.wantDetail == "auto" {
				require.Nil(t, original.Detail, "caller's input was mutated")
			}
		})
	}
}

// TestToOpenAIResponsesRequest_ChatIngressToolImageDetail drives a /v1/chat/completions
// tool message carrying an image through the chat→Responses bridge: the image lands
// in function_call_output.output and must leave with detail "auto".
func TestToOpenAIResponsesRequest_ChatIngressToolImageDetail(t *testing.T) {
	imageURL := "data:image/png;base64,iVBORw0KGgo="
	chatReq := &schemas.BifrostChatRequest{
		Model: "gpt-4o",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Read /tmp/img.png")}},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       schemas.Ptr("call_1"),
						Type:     schemas.Ptr("function"),
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("read_file"), Arguments: `{"path":"/tmp/img.png"}`},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
					Type:           schemas.ChatContentBlockTypeImage,
					ImageURLStruct: &schemas.ChatInputImage{URL: imageURL},
				}}},
			},
		},
	}

	req := ToOpenAIResponsesRequest(nil, chatReq.ToResponsesRequest())
	require.NotNil(t, req)
	data, err := sonic.Marshal(req)
	require.NoError(t, err)
	wire := string(data)
	require.Contains(t, wire, `"type":"function_call_output"`, "wire JSON: %s", wire)
	require.Contains(t, wire, `"input_image"`, "wire JSON: %s", wire)
	require.Equal(t, strings.Count(wire, `"input_image"`), strings.Count(wire, `"detail":"auto"`), "every input_image needs detail: %s", wire)
}

// TestToOpenAIResponsesRequest_DefaultsStrictOnFunctionTools verifies function tools
// leave with an explicit strict rather than null. OpenAI resolves a null strict to
// false, but strict-pydantic upstreams (sglang's ResponseTool.strict is a non-Optional
// bool) reject the null with a bool_type validation error. Explicit caller values are
// preserved and the caller's tools are never mutated.
func TestToOpenAIResponsesRequest_DefaultsStrictOnFunctionTools(t *testing.T) {
	bifrostReq := &schemas.BifrostResponsesRequest{
		Model: "glm-5.2",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("Bash"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("Grep"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
						Strict:     schemas.Ptr(true),
					},
				},
			},
		},
	}

	req := ToOpenAIResponsesRequest(nil, bifrostReq)
	if req == nil {
		t.Fatal("converted request is nil")
	}

	if req.Tools[0].ResponsesToolFunction.Strict == nil || *req.Tools[0].ResponsesToolFunction.Strict {
		t.Errorf("nil strict not defaulted to false: %v", req.Tools[0].ResponsesToolFunction.Strict)
	}
	if req.Tools[1].ResponsesToolFunction.Strict == nil || !*req.Tools[1].ResponsesToolFunction.Strict {
		t.Errorf("explicit strict not preserved: %v", req.Tools[1].ResponsesToolFunction.Strict)
	}

	// Wire-level: no tool may carry a null strict.
	data, err := sonic.Marshal(req)
	if err != nil {
		t.Fatalf("marshal converted request: %v", err)
	}
	if strings.Contains(string(data), `"strict":null`) {
		t.Errorf("wire JSON carries a null strict: %s", data)
	}

	// Caller's tools must remain untouched.
	if bifrostReq.Params.Tools[0].ResponsesToolFunction.Strict != nil {
		t.Error("caller's tools were mutated")
	}
}

// TestToOpenAIResponsesRequest_FallbackBlockDropped verifies that Anthropic's
// server-side fallback boundary marker never reaches OpenAI. Unlike a compaction
// block (which is promoted to text), it carries no user content, so it is dropped.
func TestToOpenAIResponsesRequest_FallbackBlockDropped(t *testing.T) {
	t.Run("fallback block is dropped, surrounding content survives", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-5.5",
			Input: []schemas.ResponsesMessage{{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeFallback,
							ResponsesOutputMessageContentFallback: &schemas.ResponsesOutputMessageContentFallback{
								FromModel: "claude-fable-5",
								ToModel:   "claude-opus-4-8",
							},
						},
						{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("Hi there")},
					},
				},
			}},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		if result == nil || len(result.Input.OpenAIResponsesRequestInputArray) != 1 {
			t.Fatalf("expected one converted input message, got %#v", result)
		}
		msg := result.Input.OpenAIResponsesRequestInputArray[0]
		if msg.Content == nil {
			t.Fatal("expected converted message to retain content")
		}
		for _, b := range msg.Content.ContentBlocks {
			if b.Type == schemas.ResponsesOutputMessageContentTypeFallback {
				t.Fatalf("fallback block leaked to OpenAI: %#v", msg.Content.ContentBlocks)
			}
			// The marker must not be smuggled through as text either.
			if b.Text != nil && strings.Contains(*b.Text, "claude-fable-5") {
				t.Fatalf("fallback marker rendered as text: %q", *b.Text)
			}
		}
		if len(msg.Content.ContentBlocks) != 1 || msg.Content.ContentBlocks[0].Text == nil || *msg.Content.ContentBlocks[0].Text != "Hi there" {
			t.Fatalf("expected only the surviving text block, got %#v", msg.Content.ContentBlocks)
		}
	})

	t.Run("message with only a fallback block is skipped entirely", func(t *testing.T) {
		bifrostReq := &schemas.BifrostResponsesRequest{
			Model: "gpt-5.5",
			Input: []schemas.ResponsesMessage{{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{{
						Type: schemas.ResponsesOutputMessageContentTypeFallback,
						ResponsesOutputMessageContentFallback: &schemas.ResponsesOutputMessageContentFallback{
							FromModel: "claude-fable-5",
							ToModel:   "claude-opus-4-8",
						},
					}},
				},
			}},
		}

		result := ToOpenAIResponsesRequest(nil, bifrostReq)
		if result != nil && len(result.Input.OpenAIResponsesRequestInputArray) != 0 {
			t.Fatalf("expected the fallback-only message to be skipped, got %#v", result.Input.OpenAIResponsesRequestInputArray)
		}
	})
}

// TestToOpenAIResponsesRequest_ContextManagement_ProviderGating covers a real
// regression: bedrock/openai.gpt-5.4 through /v1/responses forwarded a
// context_management array straight through to Bedrock Mantle's OpenAI-compatible
// endpoint, which 400s with "Unknown parameter: 'context_management'" since it
// doesn't accept the field at all. OpenAI and Azure OpenAI must keep receiving it
// (default-open, like every other unlisted-provider field here); Bedrock and
// Bedrock Mantle are the explicit exceptions.
func TestToOpenAIResponsesRequest_ContextManagement_ProviderGating(t *testing.T) {
	cm := []byte(`[{"type":"compaction","compact_threshold":2000}]`)

	cases := []struct {
		name          string
		provider      schemas.ModelProvider
		wantForwarded bool
	}{
		{"openai forwards it", schemas.OpenAI, true},
		{"azure forwards it", schemas.Azure, true},
		{"bedrock drops it", schemas.Bedrock, false},
		{"bedrock mantle drops it", schemas.BedrockMantle, false},
		{"unlisted provider forwards it", schemas.ModelProvider("test-unlisted-provider"), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "gpt-5.4",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
				}},
				Params: &schemas.ResponsesParameters{
					ContextManagement: cm,
					ExtraParams: map[string]interface{}{
						"context_management": cm,
					},
				},
			}

			result := ToOpenAIResponsesRequest(nil, req)
			if result == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}

			gotNeutral := len(result.ContextManagement) > 0
			_, gotExtra := result.ExtraParams["context_management"]

			if gotNeutral != tc.wantForwarded {
				t.Errorf("neutral ContextManagement field: got present=%v, want present=%v", gotNeutral, tc.wantForwarded)
			}
			if gotExtra != tc.wantForwarded {
				t.Errorf("ExtraParams[\"context_management\"]: got present=%v, want present=%v", gotExtra, tc.wantForwarded)
			}
		})
	}
}

// TestOpenAIResponsesRetrieveAndDelete pins the OpenAI wire of the shared lifecycle
// handlers: method, path, query and bearer auth out, and the parsed body or upstream error back.
func TestOpenAIResponsesRetrieveAndDelete(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	received := make(chan string, 1)
	go fasthttp.Serve(ln, func(ctx *fasthttp.RequestCtx) { //nolint:errcheck
		received <- string(ctx.Method()) + " " + string(ctx.Request.Header.RequestURI()) + " " + string(ctx.Request.Header.Peek("Authorization"))
		ctx.SetContentType("application/json")
		switch {
		case strings.HasSuffix(string(ctx.Path()), "/resp_missing"):
			ctx.SetStatusCode(fasthttp.StatusNotFound)
			ctx.SetBodyString(`{"error":{"message":"Response with id 'resp_missing' not found.","type":"invalid_request_error"}}`)
		case string(ctx.Method()) == fasthttp.MethodDelete:
			ctx.SetBodyString(`{"id":"resp_1","object":"response.deleted","deleted":true}`)
		default:
			ctx.SetBodyString(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-5","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
		}
	})
	provider := &OpenAIProvider{client: &fasthttp.Client{}, networkConfig: schemas.NetworkConfig{BaseURL: "http://" + ln.Addr().String()}}
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test")}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	retrieved, bifrostErr := provider.ResponsesRetrieve(ctx, key, &schemas.BifrostResponsesRetrieveRequest{ResponseID: "resp_1", Include: []string{"reasoning.encrypted_content"}})
	require.Nil(t, bifrostErr)
	require.Equal(t, "GET /v1/responses/resp_1?include=reasoning.encrypted_content Bearer sk-test", <-received)
	require.Equal(t, "resp_1", *retrieved.ID)
	require.Equal(t, 5, retrieved.Usage.TotalTokens)
	require.Equal(t, schemas.OpenAI, retrieved.ExtraFields.Provider)

	deleted, bifrostErr := provider.ResponsesDelete(ctx, key, &schemas.BifrostResponsesDeleteRequest{ResponseID: "resp_1"})
	require.Nil(t, bifrostErr)
	require.Equal(t, "DELETE /v1/responses/resp_1 Bearer sk-test", <-received)
	require.True(t, deleted.Deleted)

	_, bifrostErr = provider.ResponsesRetrieve(ctx, key, &schemas.BifrostResponsesRetrieveRequest{ResponseID: "resp_missing"})
	<-received
	require.NotNil(t, bifrostErr)
	require.Equal(t, fasthttp.StatusNotFound, *bifrostErr.StatusCode)
	require.Contains(t, bifrostErr.Error.Message, "not found")
}

func TestBuildResponsesRetrieveQuery_Stream(t *testing.T) {
	t.Run("emits stream=true and other params when set", func(t *testing.T) {
		req := &schemas.BifrostResponsesRetrieveRequest{
			ResponseID:         "resp_123",
			Include:            []string{"reasoning.encrypted_content"},
			StartingAfter:      schemas.Ptr(7),
			IncludeObfuscation: schemas.Ptr(false),
			Stream:             schemas.Ptr(true),
		}
		parsed, err := url.ParseQuery(buildResponsesRetrieveQuery(req))
		if err != nil {
			t.Fatalf("query did not parse: %v", err)
		}
		if got := parsed.Get("stream"); got != "true" {
			t.Fatalf("stream = %q, want \"true\"", got)
		}
		if got := parsed.Get("starting_after"); got != "7" {
			t.Fatalf("starting_after = %q, want \"7\"", got)
		}
		if got := parsed.Get("include_obfuscation"); got != "false" {
			t.Fatalf("include_obfuscation = %q, want \"false\"", got)
		}
		if got := parsed.Get("include"); got != "reasoning.encrypted_content" {
			t.Fatalf("include = %q, want \"reasoning.encrypted_content\"", got)
		}
	})

	t.Run("omits stream when unset (unary retrieve)", func(t *testing.T) {
		req := &schemas.BifrostResponsesRetrieveRequest{ResponseID: "resp_123"}
		if strings.Contains(buildResponsesRetrieveQuery(req), "stream") {
			t.Fatalf("unary retrieve query must not contain stream: %q", buildResponsesRetrieveQuery(req))
		}
	})
}

func TestBifrostResponsesRetrieveRequest_IsStreamingRequested(t *testing.T) {
	cases := []struct {
		name string
		req  *schemas.BifrostResponsesRetrieveRequest
		want bool
	}{
		{"nil request", nil, false},
		{"stream unset", &schemas.BifrostResponsesRetrieveRequest{}, false},
		{"stream false", &schemas.BifrostResponsesRetrieveRequest{Stream: schemas.Ptr(false)}, false},
		{"stream true", &schemas.BifrostResponsesRetrieveRequest{Stream: schemas.Ptr(true)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.IsStreamingRequested(); got != tc.want {
				t.Fatalf("IsStreamingRequested() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSamplingParamGateReadsDatasheet covers the datasheet side of the sampling
// strip. Their verdict can be conditional on reasoning effort, so both
// unsupported_fields and conditionally_unsupported_fields have to drive it.
func TestSamplingParamGateReadsDatasheet(t *testing.T) {
	t.Run("name_fallback_strips_for_reasoning_model", func(t *testing.T) {
		caps := schemas.ResolveModelCaps(schemas.OpenAI, "o3")
		require.True(t, samplingParamUnsupported(caps, schemas.FieldTopP, "o3", "high"))
		require.False(t, samplingParamUnsupported(caps, schemas.FieldTopP, "gpt-4o", ""))
	})

	t.Run("name_fallback_keeps_gpt5x_while_effort_none", func(t *testing.T) {
		caps := schemas.ResolveModelCaps(schemas.OpenAI, "gpt-5.4")
		require.False(t, samplingParamUnsupported(caps, schemas.FieldTopP, "gpt-5.4", ""))
		require.True(t, samplingParamUnsupported(caps, schemas.FieldTopP, "gpt-5.4", "high"))
		require.True(t, samplingParamUnsupported(caps, schemas.FieldTopP, "gpt-5.4-pro", ""), "-pro always reasons")
	})

	t.Run("omitted_effort_reasons_from_gpt55", func(t *testing.T) {
		for _, model := range []string{"gpt-5.5", "gpt-5.6-sol"} {
			caps := schemas.ResolveModelCaps(schemas.OpenAI, model)
			require.True(t, samplingParamUnsupported(caps, schemas.FieldTemperature, model, ""), "%s defaults to medium", model)
			require.False(t, samplingParamUnsupported(caps, schemas.FieldTemperature, model, "none"), model)
		}
	})

	t.Run("codex_follows_its_version_default", func(t *testing.T) {
		caps := schemas.ResolveModelCaps(schemas.OpenAI, "gpt-5.3-codex")
		require.False(t, samplingParamUnsupported(caps, schemas.FieldTemperature, "gpt-5.3-codex", ""), "gpt-5.3-codex defaults to none")
		require.True(t, samplingParamUnsupported(caps, schemas.FieldTemperature, "gpt-5.3-codex", "low"))
	})

	t.Run("gpt6_rejects_whatever_the_effort", func(t *testing.T) {
		caps := schemas.ResolveModelCaps(schemas.OpenAI, "gpt-6-astra")
		for _, field := range []string{schemas.FieldTopP, schemas.FieldTemperature, schemas.FieldTopLogprobs, schemas.FieldLogprobs} {
			require.True(t, samplingParamUnsupported(caps, field, "gpt-6-astra", ""), field)
			require.True(t, samplingParamUnsupported(caps, field, "gpt-6-astra", "low"), field)
		}
	})

	t.Run("conditional_label_drives_both_directions", func(t *testing.T) {
		const model = "some-conditional-reasoner"
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{
			ConditionallyUnsupportedFields: map[string]string{
				schemas.FieldTopP:        schemas.ConditionWhenEffortNone,
				schemas.FieldTemperature: schemas.ConditionWhenEffortNone,
			},
		})

		caps := schemas.ResolveModelCaps(schemas.OpenAI, model)
		for _, field := range []string{schemas.FieldTopP, schemas.FieldTemperature} {
			require.False(t, samplingParamUnsupported(caps, field, model, ""), "allowed while reasoning is off")
			require.False(t, samplingParamUnsupported(caps, field, model, "none"))
			require.True(t, samplingParamUnsupported(caps, field, model, "low"), "rejected once reasoning is on")
		}
	})

	t.Run("default_reasoning_effort_row_drives_omitted_effort", func(t *testing.T) {
		const sol = "gpt-5.6-sol"
		installCapabilityRecord(t, sol, &schemas.ModelCapabilities{DefaultReasoningEffort: schemas.Ptr(schemas.ReasoningEffortNone)})
		require.False(t, samplingParamUnsupported(schemas.ResolveModelCaps(schemas.OpenAI, sol), schemas.FieldTemperature, sol, ""),
			"a row defaulting to none keeps sampling fields when effort is omitted")

		const g54 = "gpt-5.4"
		installCapabilityRecord(t, g54, &schemas.ModelCapabilities{DefaultReasoningEffort: schemas.Ptr(schemas.ReasoningEffortMedium)})
		require.True(t, samplingParamUnsupported(schemas.ResolveModelCaps(schemas.OpenAI, g54), schemas.FieldTemperature, g54, ""),
			"a row defaulting to medium strips them")
	})

	t.Run("outright_entry_beats_name_fallback", func(t *testing.T) {
		const model = "o3-with-top-p"
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{
			UnsupportedFields: map[string]bool{schemas.FieldTopP: false},
		})
		require.False(t, samplingParamUnsupported(schemas.ResolveModelCaps(schemas.OpenAI, model), schemas.FieldTopP, model, "high"),
			"an explicit false must beat the reasoning-model name check")
	})
}

// TestToOpenAIResponsesRequest_AlwaysReasoningModels pins the request shaping for
// models that cannot turn reasoning off: "none" maps to the lowest level the model
// accepts, and sampling fields OpenAI rejects are dropped without mutating the
// caller's params.
func TestToOpenAIResponsesRequest_AlwaysReasoningModels(t *testing.T) {
	convert := func(provider schemas.ModelProvider, model string, params *schemas.ResponsesParameters) *OpenAIResponsesRequest {
		return ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: params,
		})
	}

	t.Run("budget_zero_maps_to_lowest_level", func(t *testing.T) {
		req := convert(schemas.OpenAI, "gpt-6-astra", &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(0)},
		})
		require.Equal(t, "low", *req.Reasoning.Effort)
	})

	t.Run("datasheet_disable_flag_beats_name_fallback", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6-astra", &schemas.ModelCapabilities{SupportsReasoningDisable: new(true)})
		req := convert(schemas.OpenAI, "gpt-6-astra", &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")},
		})
		require.Equal(t, "none", *req.Reasoning.Effort)
	})

	t.Run("datasheet_ladder_sets_lowest_level", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-5.1", &schemas.ModelCapabilities{
			SupportsReasoningDisable: new(false),
			ReasoningEffortLevels:    []string{"medium", "high"},
		})
		req := convert(schemas.OpenAI, "gpt-5.1", &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")},
		})
		require.Equal(t, "medium", *req.Reasoning.Effort)
	})

	t.Run("strips_sampling_fields_for_gpt6", func(t *testing.T) {
		include := []string{schemas.ResponsesIncludeOutputTextLogProbs, "reasoning.encrypted_content"}
		params := &schemas.ResponsesParameters{
			Temperature: schemas.Ptr(0.2),
			TopP:        schemas.Ptr(0.9),
			TopLogProbs: schemas.Ptr(3),
			Include:     include,
		}
		for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure} {
			req := convert(provider, "gpt-6-astra", params)
			require.Nil(t, req.Temperature, provider)
			require.Nil(t, req.TopP, provider)
			require.Nil(t, req.TopLogProbs, provider)
			require.Equal(t, []string{"reasoning.encrypted_content"}, req.Include, provider)
		}
		require.Equal(t, []string{schemas.ResponsesIncludeOutputTextLogProbs, "reasoning.encrypted_content"}, params.Include,
			"caller's include must not be mutated")
	})

	t.Run("keeps_sampling_fields_while_effort_none", func(t *testing.T) {
		req := convert(schemas.OpenAI, "gpt-5.6", &schemas.ResponsesParameters{
			Temperature: schemas.Ptr(0.2),
			Reasoning:   &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")},
		})
		require.NotNil(t, req.Temperature)

		req = convert(schemas.OpenAI, "gpt-5.4", &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.2)})
		require.NotNil(t, req.Temperature, "gpt-5.4 defaults to none")

		req = convert(schemas.OpenAI, "gpt-5.5", &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.2)})
		require.Nil(t, req.Temperature, "gpt-5.5 defaults to medium")
	})

	t.Run("mantle_follows_effort_conditions", func(t *testing.T) {
		const model = "openai.gpt-6-luna"
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{
			DefaultReasoningEffort:   schemas.Ptr(schemas.ReasoningEffortMedium),
			SupportsReasoningDisable: new(true),
			ConditionallyUnsupportedFields: map[string]string{
				schemas.FieldTemperature: schemas.ConditionWhenEffortNone,
				schemas.FieldTopP:        schemas.ConditionWhenEffortNone,
				schemas.FieldLogprobs:    schemas.ConditionWhenEffortNone,
				schemas.FieldTopLogprobs: schemas.ConditionWhenEffortNone,
			},
		})
		params := func(effort string) *schemas.ResponsesParameters {
			p := &schemas.ResponsesParameters{
				Temperature: schemas.Ptr(0.5),
				TopLogProbs: schemas.Ptr(2),
				Include:     []string{schemas.ResponsesIncludeOutputTextLogProbs},
			}
			if effort != "" {
				p.Reasoning = &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(effort)}
			}
			return p
		}
		// The Bedrock provider serves the same models from Mantle without renaming the provider.
		for _, provider := range []schemas.ModelProvider{schemas.BedrockMantle, schemas.Bedrock} {
			for _, effort := range []string{"low", ""} {
				req := convert(provider, model, params(effort))
				require.Nil(t, req.Temperature, "%s effort %q", provider, effort)
				require.Nil(t, req.TopLogProbs, "%s effort %q", provider, effort)
				require.Empty(t, req.Include, "%s effort %q", provider, effort)
			}
			req := convert(provider, model, params("none"))
			require.NotNil(t, req.Temperature, provider)
			require.NotNil(t, req.TopLogProbs, provider)
			require.Equal(t, []string{schemas.ResponsesIncludeOutputTextLogProbs}, req.Include, provider)
		}
	})

	t.Run("mantle_non_openai_keeps_sampling", func(t *testing.T) {
		for _, provider := range []schemas.ModelProvider{schemas.BedrockMantle, schemas.Bedrock} {
			for _, model := range []string{"qwen.qwen3-32b", "google.gemma-4-31b", "moonshotai.kimi-k2-thinking"} {
				req := convert(provider, model, &schemas.ResponsesParameters{
					Temperature: schemas.Ptr(0.2),
					TopP:        schemas.Ptr(0.9),
					Reasoning:   &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("low")},
				})
				require.NotNil(t, req.Temperature, "%s %s", provider, model)
				require.NotNil(t, req.TopP, "%s %s", provider, model)
			}
		}
	})

	t.Run("mantle_gpt_oss_keeps_temperature", func(t *testing.T) {
		for _, provider := range []schemas.ModelProvider{schemas.BedrockMantle, schemas.Bedrock} {
			req := convert(provider, "openai.gpt-oss-120b", &schemas.ResponsesParameters{
				Temperature: schemas.Ptr(0.2),
				Reasoning:   &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("low")},
			})
			require.NotNil(t, req.Temperature, provider)
		}
	})

	t.Run("third_party_gpt_oss_keeps_temperature", func(t *testing.T) {
		req := convert(schemas.Groq, "openai/gpt-oss-120b", &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.2)})
		require.NotNil(t, req.Temperature)
	})
}

// TestReasoningContentBlocksGateReadsDatasheet covers the datasheet side of the
// reasoning-shape gate. The gpt-oss name fallback is covered by
// TestToOpenAIResponsesRequest_ReasoningOnlyMessageSkip and the Summary→blocks
// conversion test; these pin that a record drives it on a model whose name says
// otherwise, in both directions.
func TestReasoningContentBlocksGateReadsDatasheet(t *testing.T) {
	reasoningOnly := schemas.ResponsesMessage{
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{},
		},
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesOutputMessageContentTypeReasoning,
				Text: schemas.Ptr("reasoning text"),
			}},
		},
	}
	summaryOnly := schemas.ResponsesMessage{
		ID:     schemas.Ptr("msg-1"),
		Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Status: schemas.Ptr("completed"),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{{
				Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
				Text: "a summary",
			}},
		},
	}

	convert := func(t *testing.T, model string, msg schemas.ResponsesMessage) []schemas.ResponsesMessage {
		t.Helper()
		result := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Model: model,
			Input: []schemas.ResponsesMessage{msg},
		})
		require.NotNil(t, result)
		return result.Input.OpenAIResponsesRequestInputArray
	}

	t.Run("record_opts_a_non_oss_name_into_content_blocks", func(t *testing.T) {
		const model = "some-content-block-reasoner"
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{
			SupportsReasoningContentBlocks: new(true),
		})

		require.Len(t, convert(t, model, reasoningOnly), 1,
			"a content-block model must keep reasoning-only messages")

		out := convert(t, model, summaryOnly)
		require.Len(t, out, 1)
		require.NotNil(t, out[0].Content)
		require.Len(t, out[0].Content.ContentBlocks, 1, "summaries must be rewritten as content blocks")
	})

	t.Run("record_opts_an_oss_name_out_of_content_blocks", func(t *testing.T) {
		const model = "gpt-oss-summary-variant"
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{
			SupportsReasoningContentBlocks: new(false),
		})

		require.Empty(t, convert(t, model, reasoningOnly),
			"a summary model must skip reasoning-only content-block messages despite the gpt-oss name")

		out := convert(t, model, summaryOnly)
		require.Len(t, out, 1)
		require.Nil(t, out[0].Content, "summaries must stay as summaries")
	})
}

// Bedrock (mantle and runtime) rejects a user-defined namespace tool whose name
// it reserves for its own server-side tools with HTTP 400 "User-defined
// namespace 'web' collides with an existing tool namespace". Codex sends such a
// "web" namespace (web.run) whenever it believes the provider is OpenAI, so the
// serializer must drop it, and on Mantle replace it with the hosted web_search
// tool AWS documents for Codex.
func TestToOpenAIResponsesRequest_DropsReservedNamespaceForBedrock(t *testing.T) {
	webNS := schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeNamespace,
		Name: schemas.Ptr("web"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  schemas.Ptr("run"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		}}},
	}
	keepNS := webNS
	keepNS.Name = schemas.Ptr("multi_agent_v1")
	hostedWebSearch := schemas.ResponsesTool{
		Type:                   schemas.ResponsesToolTypeWebSearch,
		ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{ExternalWebAccess: schemas.Ptr(true)},
	}

	tests := []struct {
		name     string
		provider schemas.ModelProvider
		// baseProvider, when set, is stamped on the context the way core does for
		// a custom provider, so provider reads as a user-defined key.
		baseProvider schemas.ModelProvider
		tools        []schemas.ResponsesTool
		wantTypes    []schemas.ResponsesToolType
		wantNames    []string
		// wantExternalWebAccess asserts the external_web_access flag on the
		// resulting web_search tool when non-nil.
		wantExternalWebAccess *bool
	}{
		{
			name:                  "mantle drops web namespace and substitutes hosted web_search",
			provider:              schemas.BedrockMantle,
			tools:                 []schemas.ResponsesTool{keepNS, webNS},
			wantTypes:             []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace, schemas.ResponsesToolTypeWebSearch},
			wantNames:             []string{"multi_agent_v1", ""},
			wantExternalWebAccess: schemas.Ptr(false),
		},
		{
			name:                  "mantle keeps a caller-supplied web_search untouched",
			provider:              schemas.BedrockMantle,
			tools:                 []schemas.ResponsesTool{webNS, hostedWebSearch},
			wantTypes:             []schemas.ResponsesToolType{schemas.ResponsesToolTypeWebSearch},
			wantNames:             []string{""},
			wantExternalWebAccess: schemas.Ptr(true),
		},
		{
			name:      "bedrock runtime drops web namespace without substitution",
			provider:  schemas.Bedrock,
			tools:     []schemas.ResponsesTool{keepNS, webNS},
			wantTypes: []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace},
			wantNames: []string{"multi_agent_v1"},
		},
		{
			name:      "openai keeps the web namespace",
			provider:  schemas.OpenAI,
			tools:     []schemas.ResponsesTool{keepNS, webNS},
			wantTypes: []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace, schemas.ResponsesToolTypeNamespace},
			wantNames: []string{"multi_agent_v1", "web"},
		},
		{
			name:                  "custom provider on a mantle base drops web namespace and substitutes",
			provider:              schemas.ModelProvider("my-mantle"),
			baseProvider:          schemas.BedrockMantle,
			tools:                 []schemas.ResponsesTool{keepNS, webNS},
			wantTypes:             []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace, schemas.ResponsesToolTypeWebSearch},
			wantNames:             []string{"multi_agent_v1", ""},
			wantExternalWebAccess: schemas.Ptr(false),
		},
		{
			name:         "custom provider on a bedrock base drops web namespace without substitution",
			provider:     schemas.ModelProvider("my-bedrock"),
			baseProvider: schemas.Bedrock,
			tools:        []schemas.ResponsesTool{keepNS, webNS},
			wantTypes:    []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace},
			wantNames:    []string{"multi_agent_v1"},
		},
		{
			name:         "custom provider on an openai base keeps the web namespace",
			provider:     schemas.ModelProvider("my-openai"),
			baseProvider: schemas.OpenAI,
			tools:        []schemas.ResponsesTool{keepNS, webNS},
			wantTypes:    []schemas.ResponsesToolType{schemas.ResponsesToolTypeNamespace, schemas.ResponsesToolTypeNamespace},
			wantNames:    []string{"multi_agent_v1", "web"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "openai.gpt-5.6-luna",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				}},
				Params: &schemas.ResponsesParameters{Tools: tc.tools},
			}
			var ctx *schemas.BifrostContext
			if tc.baseProvider != "" {
				ctx = schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
					schemas.BifrostContextKeyBaseProviderType, tc.baseProvider)
			}
			result := ToOpenAIResponsesRequest(ctx, bifrostReq)
			require.NotNil(t, result)

			gotTypes := make([]schemas.ResponsesToolType, 0, len(result.Tools))
			gotNames := make([]string, 0, len(result.Tools))
			for _, tool := range result.Tools {
				gotTypes = append(gotTypes, tool.Type)
				name := ""
				if tool.Name != nil {
					name = *tool.Name
				}
				gotNames = append(gotNames, name)
			}
			require.Equal(t, tc.wantTypes, gotTypes)
			require.Equal(t, tc.wantNames, gotNames)

			if tc.wantExternalWebAccess != nil {
				var ws *schemas.ResponsesToolWebSearch
				for _, tool := range result.Tools {
					if tool.Type == schemas.ResponsesToolTypeWebSearch {
						ws = tool.ResponsesToolWebSearch
					}
				}
				require.NotNil(t, ws)
				require.NotNil(t, ws.ExternalWebAccess)
				require.Equal(t, *tc.wantExternalWebAccess, *ws.ExternalWebAccess)
			}

			// The caller's slice must not be mutated.
			require.Len(t, bifrostReq.Params.Tools, len(tc.tools))
		})
	}
}

// The reserved-namespace list is datasheet-first: a row's reserved_tool_namespaces
// replaces the hardcoded per-provider fallback for that (provider, model), and a
// provider with no fallback at all can still reserve names through a row. The row
// is looked up on the BASE provider so a custom provider wrapping Mantle reads
// the bedrock_mantle row.
func TestToOpenAIResponsesRequest_ReservedNamespacesFromDatasheet(t *testing.T) {
	rows := map[schemas.ModelProvider]map[string][]string{
		schemas.BedrockMantle: {"openai.gpt-5.6-luna": {"only_this"}},
		schemas.XAI:           {"grok-4.6": {"x_tools"}},
	}
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		reserved, ok := rows[provider][model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{ReservedToolNamespaces: reserved}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	namespace := func(name string) schemas.ResponsesTool {
		return schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeNamespace,
			Name: schemas.Ptr(name),
			ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("run"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			}}},
		}
	}

	tests := []struct {
		name         string
		provider     schemas.ModelProvider
		baseProvider schemas.ModelProvider
		model        string
		tools        []schemas.ResponsesTool
		wantNames    []string
	}{
		{
			name:      "mantle row replaces the hardcoded list, so web survives and only_this is dropped",
			provider:  schemas.BedrockMantle,
			model:     "openai.gpt-5.6-luna",
			tools:     []schemas.ResponsesTool{namespace("web"), namespace("only_this"), namespace("keep")},
			wantNames: []string{"web", "keep"},
		},
		{
			name:      "mantle model without a row keeps the hardcoded fallback",
			provider:  schemas.BedrockMantle,
			model:     "openai.gpt-5.6-terra",
			tools:     []schemas.ResponsesTool{namespace("web"), namespace("only_this"), namespace("keep")},
			wantNames: []string{"only_this", "keep", ""},
		},
		{
			name:      "a provider with no hardcoded entry reserves names through its row",
			provider:  schemas.XAI,
			model:     "grok-4.6",
			tools:     []schemas.ResponsesTool{namespace("x_tools"), namespace("keep")},
			wantNames: []string{"keep"},
		},
		{
			name:         "custom provider on a mantle base reads the bedrock_mantle row",
			provider:     schemas.ModelProvider("my-mantle"),
			baseProvider: schemas.BedrockMantle,
			model:        "openai.gpt-5.6-luna",
			tools:        []schemas.ResponsesTool{namespace("web"), namespace("only_this")},
			wantNames:    []string{"web"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				}},
				Params: &schemas.ResponsesParameters{Tools: tc.tools},
			}
			var ctx *schemas.BifrostContext
			if tc.baseProvider != "" {
				ctx = schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
					schemas.BifrostContextKeyBaseProviderType, tc.baseProvider)
			}
			result := ToOpenAIResponsesRequest(ctx, bifrostReq)
			require.NotNil(t, result)

			gotNames := make([]string, 0, len(result.Tools))
			for _, tool := range result.Tools {
				name := ""
				if tool.Name != nil {
					name = *tool.Name
				}
				gotNames = append(gotNames, name)
			}
			require.Equal(t, tc.wantNames, gotNames)
		})
	}
}

// Bedrock Mantle's /v1 Responses backend (gpt-oss) strips id, status and annotations from
// replayed assistant items before validating, so output_text history fails with
// status "failed" / invalid_prompt; only input_text (or a string) validates (#7074). gpt-5.x
// on /openai/v1 and OpenAI itself reject input_text on assistant items, so the retag must
// stay scoped to gpt-oss on Mantle.
func TestToOpenAIResponsesRequest_MantleGPTOSSReplaysAssistantTextAsInput(t *testing.T) {
	tests := []struct {
		name         string
		provider     schemas.ModelProvider
		baseProvider schemas.ModelProvider
		model        string
		wantType     string
	}{
		{name: "bedrock gpt-oss-120b", provider: schemas.Bedrock, model: "openai.gpt-oss-120b", wantType: "input_text"},
		{name: "bedrock_mantle gpt-oss-20b", provider: schemas.BedrockMantle, model: "openai.gpt-oss-20b", wantType: "input_text"},
		{name: "custom provider on a bedrock base", provider: schemas.ModelProvider("my-bedrock"), baseProvider: schemas.Bedrock, model: "openai.gpt-oss-120b", wantType: "input_text"},
		{name: "bedrock gpt-5.6 on /openai/v1 keeps output_text", provider: schemas.Bedrock, model: "openai.gpt-5.6-sol", wantType: "output_text"},
		{name: "bedrock_mantle gpt-5.6 keeps output_text", provider: schemas.BedrockMantle, model: "openai.gpt-5.6-sol", wantType: "output_text"},
		{name: "gpt-oss outside Mantle keeps output_text", provider: schemas.Groq, model: "openai/gpt-oss-120b", wantType: "output_text"},
		{name: "openai keeps output_text", provider: schemas.OpenAI, model: "gpt-5-mini", wantType: "output_text"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assistant := schemas.ResponsesMessage{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type:                              schemas.ResponsesOutputMessageContentTypeText,
					Text:                              schemas.Ptr("Hello! How can I help you today?"),
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{},
				}}},
			}
			bifrostReq := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input: []schemas.ResponsesMessage{
					{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}},
					assistant,
					{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Reply with OK.")}},
				},
			}
			var ctx *schemas.BifrostContext
			if tc.baseProvider != "" {
				ctx = schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
					schemas.BifrostContextKeyBaseProviderType, tc.baseProvider)
			}
			result := ToOpenAIResponsesRequest(ctx, bifrostReq)
			require.NotNil(t, result)

			body, err := sonic.Marshal(result)
			require.NoError(t, err)
			var wire struct {
				Input []json.RawMessage `json:"input"`
			}
			require.NoError(t, json.Unmarshal(body, &wire))
			require.Len(t, wire.Input, 3, "body: %s", body)
			var replayed struct {
				Role    string `json:"role"`
				Content []struct {
					Type        string          `json:"type"`
					Text        string          `json:"text"`
					Annotations json.RawMessage `json:"annotations"`
				} `json:"content"`
			}
			require.NoError(t, json.Unmarshal(wire.Input[1], &replayed), "input[1]: %s", wire.Input[1])
			require.Equal(t, "assistant", replayed.Role)
			require.Len(t, replayed.Content, 1)
			require.Equal(t, tc.wantType, replayed.Content[0].Type, "input[1]: %s", wire.Input[1])
			require.Equal(t, "Hello! How can I help you today?", replayed.Content[0].Text)
			if tc.wantType == "input_text" {
				require.Nil(t, replayed.Content[0].Annotations, "input_text carries no annotations: %s", wire.Input[1])
			}

			require.Equal(t, schemas.ResponsesOutputMessageContentTypeText, bifrostReq.Input[1].Content.ContentBlocks[0].Type,
				"the caller's input must not be mutated")
		})
	}
}

// Web search action sources are sanitized for OpenAI: provider-specific fields
// (title, encrypted_content, page_age) are stripped, while the OpenAI-native
// fields survive. That includes the name of specialized API sources
// ({"type":"api","name":"oai-weather"}), which carry no URL and must not gain a
// fabricated empty one.
func TestToOpenAIResponsesRequest_StripsWebSearchSourceProviderFields(t *testing.T) {
	history := `{
		"id": "ws_1",
		"type": "web_search_call",
		"status": "completed",
		"action": {
			"type": "search",
			"queries": ["weather in paris"],
			"sources": [
				{"type": "url", "url": "https://example.com", "title": "Example"},
				{"type": "api", "name": "oai-weather"}
			]
		}
	}`
	var webSearchCall schemas.ResponsesMessage
	require.NoError(t, schemas.Unmarshal([]byte(history), &webSearchCall))

	bifrostReq := &schemas.BifrostResponsesRequest{
		Model: "gpt-4o",
		Input: []schemas.ResponsesMessage{webSearchCall},
	}
	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	require.NotNil(t, result)

	body, err := sonic.Marshal(result)
	require.NoError(t, err)
	var wire struct {
		Input []struct {
			Action struct {
				Sources []map[string]any `json:"sources"`
			} `json:"action"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(body, &wire))
	require.Len(t, wire.Input, 1, "body: %s", body)
	require.Len(t, wire.Input[0].Action.Sources, 2, "body: %s", body)

	urlSource, apiSource := wire.Input[0].Action.Sources[0], wire.Input[0].Action.Sources[1]

	require.NotContains(t, urlSource, "title", "provider-specific title must be stripped: %s", body)
	require.Equal(t, "https://example.com", urlSource["url"], "url source keeps its url: %s", body)

	require.Equal(t, "api", apiSource["type"], "api source keeps its type: %s", body)
	require.Equal(t, "oai-weather", apiSource["name"], "api source keeps its name: %s", body)
	require.NotContains(t, apiSource, "url", "api source must not gain a fabricated empty url: %s", body)

	// The caller's input must not be mutated by the strip.
	require.NotNil(t, bifrostReq.Input[0].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources[0].Title,
		"the caller's input must not be mutated")
}

// TestToOpenAIResponsesRequest_KeepsIDLessWebSearchCallStatus: status is a required field of
// OpenAI's web_search_call input item, and strict Responses backends (the Codex backend)
// reject a replayed search without it: "Missing required parameter: 'input[N].status'".
// A valid status survives conversion on a replayed web_search_call with no id.
func TestToOpenAIResponsesRequest_KeepsIDLessWebSearchCallStatus(t *testing.T) {
	cases := []struct {
		name       string
		item       string
		wantStatus string // empty: the status must not reach the wire
	}{
		{
			name:       "completed search without an id (Codex replay shape)",
			item:       `{"type":"web_search_call","status":"completed","action":{"type":"search","query":"example.com"}}`,
			wantStatus: "completed",
		},
		{
			name:       "failed search",
			item:       `{"type":"web_search_call","status":"failed","action":{"type":"search","query":"example.com"}}`,
			wantStatus: "failed",
		},
		{
			name:       "incomplete search",
			item:       `{"type":"web_search_call","status":"incomplete","action":{"type":"search","query":"example.com"}}`,
			wantStatus: "incomplete",
		},
		{
			name:       "searching search",
			item:       `{"type":"web_search_call","status":"searching","action":{"type":"search","query":"example.com"}}`,
			wantStatus: "searching",
		},
		{
			name:       "in_progress search",
			item:       `{"type":"web_search_call","status":"in_progress","action":{"type":"search","query":"example.com"}}`,
			wantStatus: "in_progress",
		},
		{
			name: "status that web_search_call does not accept is stripped",
			item: `{"type":"web_search_call","status":"queued","action":{"type":"search","query":"example.com"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"gpt-4o","input":[{"role":"user","content":"Reply with OK only."},` + tc.item + `]}`
			var req schemas.BifrostResponsesRequest
			require.NoError(t, sonic.Unmarshal([]byte(body), &req))
			req.Provider = schemas.OpenAI

			converted := ToOpenAIResponsesRequest(nil, &req)
			require.NotNil(t, converted)
			wire, err := sonic.Marshal(converted)
			require.NoError(t, err)

			var payload struct {
				Input []map[string]json.RawMessage `json:"input"`
			}
			require.NoError(t, sonic.Unmarshal(wire, &payload))
			require.Len(t, payload.Input, 2, "wire: %s", wire)
			require.NotContains(t, payload.Input[1], "id", "wire: %s", wire)
			status, ok := payload.Input[1]["status"]
			if tc.wantStatus == "" {
				require.False(t, ok, "status must be stripped: %s", wire)
				return
			}
			require.True(t, ok, "web_search_call status must reach the wire: %s", wire)
			require.JSONEq(t, `"`+tc.wantStatus+`"`, string(status), "wire: %s", wire)
		})
	}
}

// TestToOpenAIResponsesRequest_ForwardsComputerTool locks in issue #7425: the
// bare `computer` tool (GPT-6 Astra / GPT-5.6 computer use) must pass the
// OpenAI tool whitelist unchanged, not be dropped or rewritten to
// computer_use_preview.
func TestToOpenAIResponsesRequest_ForwardsComputerTool(t *testing.T) {
	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-6-astra",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Click Settings."),
				},
			},
		},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeComputer}},
		},
	}

	result := ToOpenAIResponsesRequest(nil, bifrostReq)
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if len(result.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(result.Tools))
	}
	if result.Tools[0].Type != schemas.ResponsesToolTypeComputer {
		t.Fatalf("expected tool type %q, got %q", schemas.ResponsesToolTypeComputer, result.Tools[0].Type)
	}
	if result.Tools[0].ResponsesToolComputerUsePreview != nil {
		t.Fatal("expected no computer_use_preview fields on the bare computer tool")
	}
}

// TestToOpenAIResponsesRequest_EffortOnlySystemItemSkipped: the Anthropic per-message
// effort override (role:"system", content:[], output_config.effort) has no OpenAI
// equivalent. Once Bifrost carries it on the neutral request, the OpenAI-shaped egress
// (and every provider delegating to it) must drop the item instead of forwarding an
// empty-content system message with an unknown output_config key.
func TestToOpenAIResponsesRequest_EffortOnlySystemItemSkipped(t *testing.T) {
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Say hello."},
		{"type":"message","role":"system","content":[],"output_config":{"effort":"low"}}
	]`), &input))

	result := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5",
		Input:    input,
	})
	require.NotNil(t, result)

	raw, err := sonic.Marshal(result)
	require.NoError(t, err)
	require.Len(t, result.Input.OpenAIResponsesRequestInputArray, 1,
		"effort-only system item reached the OpenAI wire: %s", raw)
	require.NotContains(t, string(raw), "output_config",
		"per-message output_config leaked onto the OpenAI wire: %s", raw)
}

// TestToOpenAIResponsesRequest_PerMessageEffortBecomesReasoningEffort: a Claude request routed
// to OpenAI (fallback or routing rule) runs at the per-message level in effect, not the
// top-level value the client pinned for Anthropic's prompt cache.
func TestToOpenAIResponsesRequest_PerMessageEffortBecomesReasoningEffort(t *testing.T) {
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Review this diff."},
		{"type":"message","role":"system","content":[],"output_config":{"effort":"high"}}
	]`), &input))
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5",
		Input:    input,
		Params:   &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("low")}},
	}

	result := ToOpenAIResponsesRequest(nil, req)
	require.NotNil(t, result)
	raw, err := sonic.Marshal(result)
	require.NoError(t, err)
	require.NotNil(t, result.Reasoning, "wire: %s", raw)
	require.Equal(t, "high", *result.Reasoning.Effort, "wire: %s", raw)
	require.Equal(t, "low", *req.Params.Reasoning.Effort, "caller's request was modified")
	require.Len(t, req.Input, 2, "caller's input was modified")
}

// TestToOpenAIResponsesRequest_SanitizesGeminiShapedHarnessBodies decodes the exact
// request bodies of provider-harness cases 124-127 ("OpenAI Responses strips ...")
// and pins the wire shape that live OpenAI (gpt-4o) accepted with HTTP 200 for each.
// These bodies are Gemini-shaped histories replayed to OpenAI: non-rs_ ids, status,
// signatures, a "reasoning" wrapper, call_id/name on web_search_call, a function_call
// without arguments, an object function_call_output and bare "text" blocks.
func TestToOpenAIResponsesRequest_SanitizesGeminiShapedHarnessBodies(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantInput string
	}{
		{
			name: "124 reasoning item ID stripped",
			body: `{"model":"gpt-4o","input":[{"type":"reasoning","id":"msg_abc123_reasoning_0","reasoning":{"summary":["thinking about this"]}},{"type":"message","role":"user","content":"continue"}],"max_output_tokens":100}`,
			wantInput: `[{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking about this"}]},` +
				`{"type":"message","role":"user","content":"continue"}]`,
		},
		{
			name: "125 function_call_output ID and Name stripped",
			body: `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"get weather"},{"type":"function_call","call_id":"call_123","name":"get_weather"},{"type":"function_call_output","id":"func_resp_abc","name":"get_weather","call_id":"call_123","output":{"temperature":72}}],"max_output_tokens":100}`,
			wantInput: `[{"type":"message","role":"user","content":"get weather"},` +
				`{"type":"function_call","call_id":"call_123","name":"get_weather","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call_123","output":"{\"temperature\":72}"}]`,
		},
		{
			name: "126 signature stripped from content blocks",
			body: `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"what is in this text"},{"type":"message","role":"assistant","content":[{"type":"text","text":"This is a response","signature":"base64encodedSignature"}]}],"max_output_tokens":100}`,
			wantInput: `[{"type":"message","role":"user","content":"what is in this text"},` +
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"This is a response"}]}]`,
		},
		{
			name:      "127 web_search_call ID and status stripped",
			body:      `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"search web"},{"type":"web_search_call","id":"msg_abc_ws_0","call_id":"ws_123","name":"web_search","status":"in_progress"}],"max_output_tokens":100}`,
			wantInput: `[{"type":"message","role":"user","content":"search web"},{"type":"web_search_call"}]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req schemas.BifrostResponsesRequest
			require.NoError(t, sonic.Unmarshal([]byte(tc.body), &req))
			req.Provider = schemas.OpenAI

			converted := ToOpenAIResponsesRequest(nil, &req)
			require.NotNil(t, converted)
			wire, err := sonic.Marshal(converted)
			require.NoError(t, err)

			var payload struct {
				Input json.RawMessage `json:"input"`
			}
			require.NoError(t, sonic.Unmarshal(wire, &payload))
			require.JSONEq(t, tc.wantInput, string(payload.Input), "wire input for %s: %s", tc.name, payload.Input)
		})
	}
}

// TestFilterUnsupportedToolsKeepsShell locks the shell tool into the OpenAI
// allow list. Before this it was dropped before the request left Bifrost, so the
// model never saw the tool it was asked to use.
func TestFilterUnsupportedToolsKeepsShell(t *testing.T) {
	req := &OpenAIResponsesRequest{
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeShell,
					ResponsesToolShell: &schemas.ResponsesToolShell{
						Environment: &schemas.ResponsesToolShellEnvironment{Type: "local"},
					},
				},
			},
		},
	}

	req.filterUnsupportedTools(true, schemas.OpenAI, schemas.ModelCaps{})

	if len(req.Tools) != 1 || req.Tools[0].Type != schemas.ResponsesToolTypeShell {
		t.Fatalf("shell tool must survive the filter; got %+v", req.Tools)
	}
	if req.Tools[0].ResponsesToolShell == nil || req.Tools[0].ResponsesToolShell.Environment == nil {
		t.Fatalf("shell environment must survive the filter; got %+v", req.Tools[0])
	}
}

// TestShellToolSerializesForOpenAI checks the whole request body a shell turn
// produces: the tool definition, and a replayed shell_call / shell_call_output pair.
func TestShellToolSerializesForOpenAI(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-5.1",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeShellCall),
					ID:   schemas.Ptr("shc_1"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("call_1"),
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesShellToolCallAction: &schemas.ResponsesShellToolCallAction{
								Commands:  []string{"echo hi"},
								TimeoutMS: schemas.Ptr(5000),
							},
						},
						ResponsesShellCall: &schemas.ResponsesShellCall{
							Environment: &schemas.ResponsesShellCallEnvironment{Type: "local"},
						},
					},
				},
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeShellCallOutput),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("call_1"),
						Output: &schemas.ResponsesToolMessageOutputStruct{
							ResponsesShellCallOutput: []schemas.ResponsesShellCallOutputContent{{
								Stdout:  "hi\n",
								Outcome: schemas.ResponsesShellCallOutcome{Type: "exit", ExitCode: schemas.Ptr(0)},
							}},
						},
						ResponsesShellCall: &schemas.ResponsesShellCall{MaxOutputLength: schemas.Ptr(1000)},
					},
				},
			},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:           schemas.ResponsesToolTypeShell,
				AllowedCallers: []string{"direct"},
				ResponsesToolShell: &schemas.ResponsesToolShell{
					Environment: &schemas.ResponsesToolShellEnvironment{
						Type:          "container_auto",
						MemoryLimit:   schemas.Ptr("4g"),
						NetworkPolicy: &schemas.ResponsesToolShellNetworkPolicy{Type: "allowlist", AllowedDomains: []string{"example.com"}},
					},
				},
			}},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(jsonBytes)

	for _, want := range []string{
		`"type":"shell"`,
		`"allowed_callers":["direct"]`,
		`"type":"container_auto"`,
		`"memory_limit":"4g"`,
		`"allowed_domains":["example.com"]`,
		`"commands":["echo hi"]`,
		`"timeout_ms":5000`,
		`"shell_call_output"`,
		`"exit_code":0`,
		`"max_output_length":1000`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("missing %s in request body; raw=%s", want, raw)
		}
	}
}

// TestOpenAIAllowedCallersTranslation covers the caller vocabulary map: Anthropic
// names the sandbox caller by code execution tool version, OpenAI calls it
// "programmatic", and both know "direct". Unknown values stay put so OpenAI can
// reject them (it answers "Supported values are: 'direct' and 'programmatic'").
func TestOpenAIAllowedCallersTranslation(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "direct is shared", in: []string{"direct"}, want: []string{"direct"}},
		{name: "programmatic passes through", in: []string{"programmatic"}, want: []string{"programmatic"}},
		{name: "code execution caller", in: []string{"code_execution_20260120"}, want: []string{"programmatic"}},
		{name: "older code execution caller", in: []string{"code_execution_20250825"}, want: []string{"programmatic"}},
		{name: "newest code execution caller", in: []string{"code_execution_20260521"}, want: []string{"programmatic"}},
		// Anthropic ships new code execution versions regularly; every one of them is
		// "programmatic" to OpenAI, so they are matched by prefix rather than by list.
		{name: "code execution version newer than we know of", in: []string{"code_execution_20270101"}, want: []string{"programmatic"}},
		{name: "both callers", in: []string{"direct", "code_execution_20260120"}, want: []string{"direct", "programmatic"}},
		{name: "collapses to one programmatic", in: []string{"code_execution_20250825", "code_execution_20260120"}, want: []string{"programmatic"}},
		{name: "unknown value is left for OpenAI to reject", in: []string{"bogus_value"}, want: []string{"bogus_value"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := openAIAllowedCallers(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestShellToolAllowedCallersReachOpenAITranslated pins the translation to the wire.
func TestShellToolAllowedCallersReachOpenAITranslated(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-5.2",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:               schemas.ResponsesToolTypeShell,
				AllowedCallers:     []string{"direct", "code_execution_20260120"},
				ResponsesToolShell: &schemas.ResponsesToolShell{},
			}},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(jsonBytes)
	if !strings.Contains(raw, `"allowed_callers":["direct","programmatic"]`) {
		t.Errorf("allowed_callers must reach OpenAI translated; raw=%s", raw)
	}
	if strings.Contains(raw, "code_execution") {
		t.Errorf("Anthropic caller vocabulary must not reach OpenAI; raw=%s", raw)
	}
}

// TestNamespaceAllowedCallersStripped pins that namespace does not carry
// allowed_callers itself — OpenAI answers "Unknown parameter:
// 'tools[0].allowed_callers'". Its nested tools carry them instead.
func TestNamespaceAllowedCallersStripped(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-5.1",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:           schemas.ResponsesToolTypeNamespace,
				Name:           schemas.Ptr("jobs"),
				AllowedCallers: []string{"direct"},
				ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
					Tools: []schemas.ResponsesTool{{
						Type: schemas.ResponsesToolTypeFunction,
						Name: schemas.Ptr("start"),
					}},
				},
			}},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if raw := string(jsonBytes); strings.Contains(raw, "allowed_callers") {
		t.Errorf("namespace must not carry allowed_callers to OpenAI; raw=%s", raw)
	}
}

// TestFilterUnsupportedToolsKeepsBareOpenAITools locks the two bare tool types in
// TestFilterUnsupportedToolsDropsShellOnBedrockMantle pins the drop. Mantle serves no
// model that accepts the shell tool - its own error enumerates the types it takes and
// omits shell - so forwarding it is always a 400.
// The GA computer tool rejects a computer_call that carries action, alone or beside actions
// ("must include exactly one of action or actions" on OpenAI and Azure, "use actions instead"
// on Bedrock), so history replays the action as actions; computer_use_preview is left alone.
func TestComputerCallHistoryActionsForGAComputerTool(t *testing.T) {
	click := schemas.ResponsesComputerToolCallAction{Type: "click", X: schemas.Ptr(100), Y: schemas.Ptr(200), Button: schemas.Ptr("left")}
	call := func(withActions bool) schemas.ResponsesMessage {
		tm := &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("call_1"),
			Action: &schemas.ResponsesToolMessageActionStruct{ResponsesComputerToolCallAction: &click},
		}
		if withActions {
			tm.ResponsesComputerToolCall = &schemas.ResponsesComputerToolCall{Actions: []schemas.ResponsesComputerToolCallAction{click}}
		}
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeComputerCall), Status: schemas.Ptr("completed"), ResponsesToolMessage: tm}
	}
	wireCall := func(t *testing.T, tool schemas.ResponsesTool, msg schemas.ResponsesMessage) map[string]any {
		req := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-6-sol",
			Input:    []schemas.ResponsesMessage{msg},
			Params:   &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{tool}},
		})
		wire, err := sonic.Marshal(req)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var payload struct {
			Input []map[string]any `json:"input"`
		}
		if err := sonic.Unmarshal(wire, &payload); err != nil || len(payload.Input) != 1 {
			t.Fatalf("decode %s: %v", wire, err)
		}
		return payload.Input[0]
	}
	computer := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeComputer}

	for name, msg := range map[string]schemas.ResponsesMessage{
		"single action":         call(false),
		"action beside actions": call(true),
	} {
		t.Run(name, func(t *testing.T) {
			got := wireCall(t, computer, msg)
			if _, ok := got["action"]; ok {
				t.Fatalf("action must not reach the GA computer tool: %v", got)
			}
			actions, _ := got["actions"].([]any)
			if len(actions) != 1 || actions[0].(map[string]any)["type"] != "click" {
				t.Fatalf("want the click as the only action, got %v", got)
			}
		})
	}

	t.Run("computer_use_preview keeps action", func(t *testing.T) {
		preview := schemas.ResponsesTool{
			Type:                            schemas.ResponsesToolTypeComputerUsePreview,
			ResponsesToolComputerUsePreview: &schemas.ResponsesToolComputerUsePreview{DisplayWidth: 1024, DisplayHeight: 768, Environment: "browser"},
		}
		got := wireCall(t, preview, call(false))
		if _, ok := got["action"]; !ok {
			t.Fatalf("computer_use_preview history must keep action: %v", got)
		}
		if _, ok := got["actions"]; ok {
			t.Fatalf("computer_use_preview history must not gain actions: %v", got)
		}
	})

	// Anthropic's zoom has no OpenAI action, so every replayed entry becomes a screenshot
	// and loses its region, whichever tool the request declares.
	zoomCall := func() schemas.ResponsesMessage {
		zoom := schemas.ResponsesComputerToolCallAction{Type: "zoom", Region: []int{0, 0, 512, 384}}
		tm := &schemas.ResponsesToolMessage{
			CallID:                    schemas.Ptr("call_zoom"),
			Action:                    &schemas.ResponsesToolMessageActionStruct{ResponsesComputerToolCallAction: &zoom},
			ResponsesComputerToolCall: &schemas.ResponsesComputerToolCall{Actions: []schemas.ResponsesComputerToolCallAction{zoom}},
		}
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeComputerCall), Status: schemas.Ptr("completed"), ResponsesToolMessage: tm}
	}
	assertScreenshot := func(t *testing.T, field string, v any) {
		a, _ := v.(map[string]any)
		if a == nil || a["type"] != "screenshot" || a["region"] != nil {
			t.Fatalf("%s = %v, want a screenshot with no region", field, v)
		}
	}

	t.Run("zoom history on the GA tool", func(t *testing.T) {
		got := wireCall(t, computer, zoomCall())
		actions, _ := got["actions"].([]any)
		if len(actions) != 1 {
			t.Fatalf("want one action, got %v", got)
		}
		assertScreenshot(t, "actions[0]", actions[0])
	})

	t.Run("zoom history on computer_use_preview", func(t *testing.T) {
		preview := schemas.ResponsesTool{
			Type:                            schemas.ResponsesToolTypeComputerUsePreview,
			ResponsesToolComputerUsePreview: &schemas.ResponsesToolComputerUsePreview{DisplayWidth: 1024, DisplayHeight: 768, Environment: "browser"},
		}
		msg := zoomCall()
		got := wireCall(t, preview, msg)
		assertScreenshot(t, "action", got["action"])
		actions, _ := got["actions"].([]any)
		if len(actions) != 1 {
			t.Fatalf("want one action, got %v", got)
		}
		assertScreenshot(t, "actions[0]", actions[0])
		if msg.ResponsesToolMessage.ResponsesComputerToolCall.Actions[0].Type != "zoom" || msg.ResponsesToolMessage.Action.ResponsesComputerToolCallAction.Type != "zoom" {
			t.Fatalf("the caller's zoom was rewritten in place: %+v", msg.ResponsesToolMessage)
		}
	})

	t.Run("caller input is not mutated", func(t *testing.T) {
		msg := call(false)
		wireCall(t, computer, msg)
		if msg.ResponsesToolMessage.Action == nil || msg.ResponsesToolMessage.ResponsesComputerToolCall != nil {
			t.Fatalf("the caller's message was changed: %+v", msg.ResponsesToolMessage)
		}
	})
}

func TestFilterUnsupportedToolsDropsShellOnBedrockMantle(t *testing.T) {
	shellTool := schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeShell,
		ResponsesToolShell: &schemas.ResponsesToolShell{
			Environment: &schemas.ResponsesToolShellEnvironment{Type: "local"},
		},
	}
	applyPatchTool := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeApplyPatch}
	functionTool := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("get_price"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{},
	}

	newReq := func() *OpenAIResponsesRequest {
		return &OpenAIResponsesRequest{
			ResponsesParameters: schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{shellTool, applyPatchTool, functionTool},
			},
		}
	}

	types := func(tools []schemas.ResponsesTool) []schemas.ResponsesToolType {
		out := make([]schemas.ResponsesToolType, 0, len(tools))
		for _, tool := range tools {
			out = append(out, tool.Type)
		}
		return out
	}

	t.Run("dropped on bedrock_mantle", func(t *testing.T) {
		req := newReq()
		req.filterUnsupportedTools(true, schemas.BedrockMantle, schemas.ModelCaps{})
		got := types(req.Tools)
		for _, toolType := range got {
			if toolType == schemas.ResponsesToolTypeShell {
				t.Fatalf("shell must not reach mantle; got %v", got)
			}
		}
		// Only shell goes: apply_patch is accepted on every gpt-5.x/gpt-6 model there,
		// so dropping it would break requests that work today.
		if len(got) != 2 || got[0] != schemas.ResponsesToolTypeApplyPatch || got[1] != schemas.ResponsesToolTypeFunction {
			t.Fatalf("only shell may be dropped; got %v", got)
		}
	})

	t.Run("kept on openai", func(t *testing.T) {
		req := newReq()
		req.filterUnsupportedTools(true, schemas.OpenAI, schemas.ModelCaps{})
		if got := types(req.Tools); len(got) != 3 || got[0] != schemas.ResponsesToolTypeShell {
			t.Fatalf("shell must survive on openai; got %v", got)
		}
	})
}

// OpenAI's Tool union that carry no fields of their own. Both used to be stripped
// before the request left Bifrost: apply_patch is accepted by OpenAI today, and
// programmatic_tool_calling is what turns allowed_callers: ["programmatic"] on.
// OpenAI requires status on apply_patch_call and apply_patch_call_output input items
// ("Missing required parameter: 'input[N].status'"), and on the output it is the only
// sign a patch without output text failed, so the input status strip must skip them.
func TestApplyPatchReplayKeepsStatus(t *testing.T) {
	var input []schemas.ResponsesMessage
	if err := sonic.Unmarshal([]byte(`[
		{"type":"function_call","call_id":"call_fn","name":"get_time","arguments":"{}","status":"completed"},
		{"type":"apply_patch_call","call_id":"call_ap","status":"completed","operation":{"type":"create_file","path":"hello.txt","diff":"+hi\n"}},
		{"type":"apply_patch_call_output","call_id":"call_ap","status":"failed"}
	]`), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	req := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI, Model: "gpt-5.3-codex", Input: input,
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeApplyPatch}}},
	})
	wire, err := sonic.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var payload struct {
		Input []map[string]any `json:"input"`
	}
	if err := sonic.Unmarshal(wire, &payload); err != nil || len(payload.Input) != 3 {
		t.Fatalf("decode %s: %v", wire, err)
	}
	if _, ok := payload.Input[0]["status"]; ok {
		t.Fatalf("function_call status must still be stripped: %v", payload.Input[0])
	}
	if payload.Input[1]["status"] != "completed" {
		t.Fatalf("apply_patch_call lost its status: %v", payload.Input[1])
	}
	if payload.Input[2]["status"] != "failed" {
		t.Fatalf("apply_patch_call_output lost its failed status: %v", payload.Input[2])
	}
}

// TestFilterUnsupportedToolsVertexKeepsOnlyClientTools pins that Vertex's openai publisher,
// which runs no hosted tools, receives only tools the client executes, that the dropped types
// are reported, and that a tool_choice naming a dropped tool is cleared or pruned.
func TestFilterUnsupportedToolsVertexKeepsOnlyClientTools(t *testing.T) {
	fn := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
	clientSearch := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)}}
	kept := []schemas.ResponsesTool{
		fn,
		{Type: schemas.ResponsesToolTypeCustom, Name: schemas.Ptr("run_sql")},
		{Type: schemas.ResponsesToolTypeShell},
		clientSearch,
	}
	hosted := []schemas.ResponsesToolType{
		schemas.ResponsesToolTypeWebSearch, schemas.ResponsesToolTypeWebSearchPreview, schemas.ResponsesToolTypeFileSearch,
		schemas.ResponsesToolTypeCodeInterpreter, schemas.ResponsesToolTypeImageGeneration, schemas.ResponsesToolTypeMCP,
		schemas.ResponsesToolTypeComputer, schemas.ResponsesToolTypeComputerUsePreview, schemas.ResponsesToolTypeApplyPatch,
		schemas.ResponsesToolTypeLocalShell, schemas.ResponsesToolTypeProgrammaticToolCalling, schemas.ResponsesToolTypeWebFetch,
		schemas.ResponsesToolTypeMemory, schemas.ResponsesToolTypeToolSearch,
	}
	tools := append([]schemas.ResponsesTool{}, kept...)
	wantDropped := make([]string, 0, len(hosted))
	for _, toolType := range hosted {
		tools = append(tools, schemas.ResponsesTool{Type: toolType})
		wantDropped = append(wantDropped, string(toolType))
	}

	req := &OpenAIResponsesRequest{ResponsesParameters: schemas.ResponsesParameters{Tools: tools}}
	dropped := req.filterUnsupportedTools(true, schemas.Vertex, schemas.ModelCaps{})
	require.Equal(t, wantDropped, dropped)
	require.Len(t, req.Tools, len(kept))
	for i := range kept {
		require.Equal(t, kept[i].Type, req.Tools[i].Type)
	}

	// OpenAI itself keeps every one of these tools and reports nothing.
	openAIReq := &OpenAIResponsesRequest{ResponsesParameters: schemas.ResponsesParameters{Tools: append([]schemas.ResponsesTool{}, tools...)}}
	require.Empty(t, openAIReq.filterUnsupportedTools(true, schemas.OpenAI, schemas.ModelCaps{}))

	choiceFor := func(choice *schemas.ResponsesToolChoice) *schemas.ResponsesToolChoice {
		r := &OpenAIResponsesRequest{ResponsesParameters: schemas.ResponsesParameters{
			Tools:      []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}, {Type: schemas.ResponsesToolTypeMCP}, fn},
			ToolChoice: choice,
		}}
		r.filterUnsupportedTools(true, schemas.Vertex, schemas.ModelCaps{})
		return r.ToolChoice
	}
	t.Run("choice naming a dropped tool is cleared", func(t *testing.T) {
		require.Nil(t, choiceFor(&schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: schemas.ResponsesToolChoiceTypeWebSearchPreview}}))
		require.Nil(t, choiceFor(&schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: "web_search"}}))
	})
	t.Run("choice naming a kept tool stays", func(t *testing.T) {
		choice := &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("get_weather")}}
		require.Same(t, choice, choiceFor(choice))
		required := &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("required")}
		require.Same(t, required, choiceFor(required))
	})
	t.Run("allowed_tools loses only the dropped entries", func(t *testing.T) {
		original := &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeAllowedTools, Mode: schemas.Ptr("required"),
			Tools: []schemas.ResponsesToolChoiceAllowedToolDef{{Type: "web_search"}, {Type: "mcp", ServerLabel: schemas.Ptr("deepwiki")}, {Type: "function", Name: schemas.Ptr("get_weather")}},
		}}
		got := choiceFor(original)
		require.NotNil(t, got)
		require.Equal(t, []schemas.ResponsesToolChoiceAllowedToolDef{{Type: "function", Name: schemas.Ptr("get_weather")}}, got.ResponsesToolChoiceStruct.Tools)
		require.Len(t, original.ResponsesToolChoiceStruct.Tools, 3, "the caller's tool_choice must not be modified")
		require.Nil(t, choiceFor(&schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeAllowedTools, Tools: []schemas.ResponsesToolChoiceAllowedToolDef{{Type: "web_search"}},
		}}))
	})
}

// TestFilterUnsupportedToolsVertexFollowsDatasheet pins that a datasheet record for the model on
// Vertex turns a hosted tool back on without a release, and that each tool reads its own flag.
func TestFilterUnsupportedToolsVertexFollowsDatasheet(t *testing.T) {
	hosted := []schemas.ResponsesToolType{
		schemas.ResponsesToolTypeWebSearch, schemas.ResponsesToolTypeWebSearchPreview, schemas.ResponsesToolTypeFileSearch,
		schemas.ResponsesToolTypeCodeInterpreter, schemas.ResponsesToolTypeImageGeneration, schemas.ResponsesToolTypeMCP,
		schemas.ResponsesToolTypeComputer, schemas.ResponsesToolTypeComputerUsePreview, schemas.ResponsesToolTypeApplyPatch,
		schemas.ResponsesToolTypeProgrammaticToolCalling, schemas.ResponsesToolTypeWebFetch, schemas.ResponsesToolTypeMemory,
		schemas.ResponsesToolTypeToolSearch, schemas.ResponsesToolTypeLocalShell,
	}
	filter := func(caps schemas.ModelCaps) []string {
		tools := make([]schemas.ResponsesTool, 0, len(hosted))
		for _, toolType := range hosted {
			tools = append(tools, schemas.ResponsesTool{Type: toolType})
		}
		req := &OpenAIResponsesRequest{ResponsesParameters: schemas.ResponsesParameters{Tools: tools}}
		return req.filterUnsupportedTools(true, schemas.Vertex, caps)
	}

	t.Run("every flag on keeps every hosted tool but local_shell and the Anthropic-only web_fetch and memory", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6.2-sol", &schemas.ModelCapabilities{
			SupportsWebSearch: new(true), SupportsFileSearch: new(true), SupportsCodeExecution: new(true),
			SupportsImageGenTool: new(true), SupportsMCP: new(true), SupportsComputerUse: new(true),
			SupportsApplyPatch: new(true), SupportsProgrammaticToolCalling: new(true), SupportsWebFetch: new(true),
			SupportsMemoryTool: new(true), SupportsToolSearch: new(true),
		})
		require.Equal(t, []string{
			string(schemas.ResponsesToolTypeWebFetch), string(schemas.ResponsesToolTypeMemory), string(schemas.ResponsesToolTypeLocalShell),
		}, filter(schemas.ResolveModelCaps(schemas.Vertex, "gpt-6.2-sol")))
	})
	t.Run("one flag on keeps only that tool", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6.2-sol", &schemas.ModelCapabilities{SupportsWebSearch: new(true)})
		dropped := filter(schemas.ResolveModelCaps(schemas.Vertex, "gpt-6.2-sol"))
		require.NotContains(t, dropped, string(schemas.ResponsesToolTypeWebSearch))
		require.NotContains(t, dropped, string(schemas.ResponsesToolTypeWebSearchPreview))
		require.Contains(t, dropped, string(schemas.ResponsesToolTypeCodeInterpreter))
		require.Len(t, dropped, len(hosted)-2)
	})
}

func TestFilterUnsupportedToolsKeepsBareOpenAITools(t *testing.T) {
	req := &OpenAIResponsesRequest{
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeProgrammaticToolCalling},
				{Type: schemas.ResponsesToolTypeApplyPatch, AllowedCallers: []string{"programmatic"}},
			},
		},
	}

	req.filterUnsupportedTools(true, schemas.OpenAI, schemas.ModelCaps{})

	if len(req.Tools) != 2 {
		t.Fatalf("both bare tools must survive the filter; got %+v", req.Tools)
	}
	if req.Tools[0].Type != schemas.ResponsesToolTypeProgrammaticToolCalling ||
		req.Tools[1].Type != schemas.ResponsesToolTypeApplyPatch {
		t.Fatalf("tool types changed: %+v", req.Tools)
	}
}

// TestBareOpenAIToolsSerialize checks the wire shape: a bare type emits just its
// discriminator, and apply_patch keeps allowed_callers (OpenAI accepts it there).
func TestBareOpenAIToolsSerialize(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-5.1",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeProgrammaticToolCalling},
				{Type: schemas.ResponsesToolTypeApplyPatch, AllowedCallers: []string{"code_execution_20260120"}},
				{
					Type:                         schemas.ResponsesToolTypeCodeInterpreter,
					AllowedCallers:               []string{"direct"},
					ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Container: "auto"},
				},
			},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(jsonBytes)

	for _, want := range []string{
		`{"type":"programmatic_tool_calling"}`,
		`{"type":"apply_patch","allowed_callers":["programmatic"]}`, // Anthropic's caller vocabulary is translated
		`"type":"code_interpreter","allowed_callers":["direct"]`,    // allowed_callers is no longer stripped here
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("missing %s in request body; raw=%s", want, raw)
		}
	}
}

// TestResponsesToolBareTypesRoundTrip guards the codec for tool types that have no
// embedded struct: the discriminator and the common fields must survive.
func TestResponsesToolBareTypesRoundTrip(t *testing.T) {
	for _, input := range []string{
		`{"type":"programmatic_tool_calling"}`,
		`{"type":"apply_patch"}`,
		`{"type":"apply_patch","allowed_callers":["direct"]}`,
	} {
		var tool schemas.ResponsesTool
		if err := schemas.Unmarshal([]byte(input), &tool); err != nil {
			t.Fatalf("unmarshal %s: %v", input, err)
		}
		encoded, err := schemas.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal %s: %v", input, err)
		}
		if string(encoded) != input {
			t.Errorf("round trip changed %s -> %s", input, string(encoded))
		}
	}
}

// TestToOpenAIResponsesRequest_ToolChangeBlocksDropped (#8207): Anthropic's mid-conversation
// tool_addition / tool_removal blocks have no OpenAI equivalent and OpenAI rejects unknown
// block types, so they are dropped from a system item on the OpenAI-shaped egress. Text
// siblings survive; an item left with no blocks is skipped entirely.
func TestToOpenAIResponsesRequest_ToolChangeBlocksDropped(t *testing.T) {
	t.Parallel()
	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"hi"},
		{"type":"message","role":"system","content":[
			{"type":"tool_removal","tool":{"type":"tool_reference","name":"get_weather"}},
			{"type":"input_text","text":"Tool set updated."}
		]},
		{"type":"message","role":"system","content":[
			{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"type":"function","name":"get_weather"}}}
		]}
	]`), &input); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	out := ToOpenAIResponsesRequest(&schemas.BifrostContext{}, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input:    input,
	})
	if out == nil {
		t.Fatal("ToOpenAIResponsesRequest returned nil")
	}
	items := out.Input.OpenAIResponsesRequestInputArray
	raw, err := sonic.Marshal(items)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(raw)
	if strings.Contains(wire, "tool_addition") || strings.Contains(wire, "tool_removal") {
		t.Fatalf("tool-change blocks must not reach an OpenAI-shaped wire: %s", wire)
	}
	if len(items) != 2 {
		t.Fatalf("input items = %d, want 2 (user + the text-bearing system item; the tool-only item is skipped): %s", len(items), wire)
	}
	if !strings.Contains(wire, "Tool set updated.") {
		t.Fatalf("text sibling of a dropped tool-change block must survive: %s", wire)
	}
}

// TestToOpenAIResponsesRequest_StripsMCPToolsetConfig: the Anthropic mcp_toolset configuration
// carried on the neutral MCP tool (default_config / tool_configs) is not an OpenAI field and
// must not reach the OpenAI-shaped wire.
func TestToOpenAIResponsesRequest_StripsMCPToolsetConfig(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5.5",
		Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
			Type: schemas.ResponsesToolTypeMCP,
			ResponsesToolMCP: &schemas.ResponsesToolMCP{
				ServerLabel:   "calendar",
				ServerURL:     schemas.Ptr("https://mcp.example.com/calendar"),
				DefaultConfig: &schemas.ResponsesToolMCPToolConfig{Enabled: schemas.Ptr(true)},
				ToolConfigs:   map[string]*schemas.ResponsesToolMCPToolConfig{"delete_event": {Enabled: schemas.Ptr(false)}},
			},
		}}},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	out := ToOpenAIResponsesRequest(ctx, req)
	data, err := out.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, leaked := range []string{`"default_config"`, `"tool_configs"`} {
		if strings.Contains(string(data), leaked) {
			t.Errorf("%s leaked onto the OpenAI wire: %s", leaked, data)
		}
	}
	if !strings.Contains(string(data), `"server_label":"calendar"`) {
		t.Errorf("mcp tool itself must still be forwarded: %s", data)
	}
}

// TestToOpenAIResponsesRequest_StripsTextEditorMaxCharacters: max_characters is an Anthropic
// text_editor setting and must not reach the OpenAI-shaped wire.
func TestToOpenAIResponsesRequest_StripsTextEditorMaxCharacters(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5.5",
		Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolType("text_editor_20250728"), Name: schemas.Ptr("str_replace_based_edit_tool"), MaxCharacters: schemas.Ptr(10000)},
			{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("echo"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		}},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	data, err := ToOpenAIResponsesRequest(ctx, req).MarshalJSON()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), `"max_characters"`) {
		t.Errorf("max_characters leaked onto the OpenAI wire: %s", data)
	}
}

// The web_search_call branch and the image-detail default run for every input item, so the
// benchmark covers a history without web searches or tool images (the common case), the same
// history with one search per turn, and one with a tool returning an image per turn.
func BenchmarkToOpenAIResponsesRequestInput(b *testing.B) {
	messageType := schemas.ResponsesMessageTypeMessage
	webSearchCallType := schemas.ResponsesMessageTypeWebSearchCall
	functionCallOutputType := schemas.ResponsesMessageTypeFunctionCallOutput
	imageURL := "data:image/png;base64,iVBORw0KGgo="
	assistant := schemas.ResponsesInputMessageRoleAssistant
	user := schemas.ResponsesInputMessageRoleUser
	history := func(withSearch, withToolImage bool) []schemas.ResponsesMessage {
		var input []schemas.ResponsesMessage
		for i := 0; i < 8; i++ {
			input = append(input, schemas.ResponsesMessage{
				Type: &messageType,
				Role: &user,
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("what is new in the news today?"),
				},
			})
			if withToolImage {
				input = append(input, schemas.ResponsesMessage{
					Type: &functionCallOutputType,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("call_bench"),
						Output: &schemas.ResponsesToolMessageOutputStruct{
							ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
								Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
								ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL},
							}},
						},
					},
				})
			}
			if withSearch {
				input = append(input, schemas.ResponsesMessage{
					Type:   &webSearchCallType,
					ID:     schemas.Ptr("ws_bench"),
					Status: schemas.Ptr("completed"),
				})
			}
			input = append(input, schemas.ResponsesMessage{
				Type:   &messageType,
				Role:   &assistant,
				ID:     schemas.Ptr("msg_bench"),
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("here is a summary")},
					},
				},
			})
		}
		return input
	}
	for name, opts := range map[string]struct{ search, toolImage bool }{
		"plain-history":      {},
		"web-search-history": {search: true},
		"tool-image-history": {toolImage: true},
	} {
		b.Run(name, func(b *testing.B) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o",
				Input:    history(opts.search, opts.toolImage),
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = ToOpenAIResponsesRequest(nil, req)
			}
		})
	}
}

// BenchmarkToOpenAIResponsesRequestEncryptedFunctionArgs measures a 20-call history on OpenAI and on Azure,
// with and without encrypted_function_args on the calls.
func BenchmarkToOpenAIResponsesRequestEncryptedFunctionArgs(b *testing.B) {
	history := func(withField bool) []schemas.ResponsesMessage {
		var input []schemas.ResponsesMessage
		for range 20 {
			call := &schemas.ResponsesToolMessage{CallID: new("call_bench"), Name: new("spawn_agent"), Arguments: new(`{"message":"go"}`)}
			if withField {
				call.EncryptedFunctionArgs = new([]string{})
			}
			input = append(input,
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: call},
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: new("call_bench"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("ok")}}})
		}
		return input
	}
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure} {
		for name, withField := range map[string]bool{"without_field": false, "with_field": true} {
			b.Run(string(provider)+"/"+name, func(b *testing.B) {
				req := &schemas.BifrostResponsesRequest{Provider: provider, Model: "gpt-5.4-mini", Input: history(withField)}
				b.ReportAllocs()
				for b.Loop() {
					_ = ToOpenAIResponsesRequest(nil, req)
				}
			})
		}
	}
}

// TestToOpenAIResponsesRequest_MidConversationSystemFromDatasheet pins the Responses side of the
// supports_mid_conversation_system_messages gate: system/developer items after the leading run
// become <system-reminder> user items only when the datasheet row says false.
func TestToOpenAIResponsesRequest_MidConversationSystemFromDatasheet(t *testing.T) {
	const model = "accounts/fireworks/models/qwen3p8-max"
	msg := func(role schemas.ResponsesMessageRoleType, text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(role),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)},
		}
	}
	input := []schemas.ResponsesMessage{
		msg(schemas.ResponsesInputMessageRoleDeveloper, "be brief"),
		msg(schemas.ResponsesInputMessageRoleUser, "hi"),
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("answer in french")},
			}},
		},
		msg(schemas.ResponsesInputMessageRoleSystem, "stay polite"),
		msg(schemas.ResponsesInputMessageRoleUser, "how are you"),
	}
	newReq := func() *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: schemas.Fireworks, Model: model, Input: slices.Clone(input)}
	}

	t.Run("datasheet_false_inlines_mid_conversation_system", func(t *testing.T) {
		installCapabilityRecord(t, model, &schemas.ModelCapabilities{SupportsMidConversationSystem: schemas.Ptr(false)})
		req := newReq()
		out := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
		require.Len(t, out.Input.OpenAIResponsesRequestInputArray, 5)
		items := out.Input.OpenAIResponsesRequestInputArray
		require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *items[0].Role)
		require.Equal(t, schemas.ResponsesInputMessageRoleUser, *items[2].Role)
		require.Equal(t, "<system-reminder>\nanswer in french\n</system-reminder>\n", *items[2].Content.ContentBlocks[0].Text)
		require.Equal(t, schemas.ResponsesInputMessageRoleUser, *items[3].Role)
		require.Equal(t, "<system-reminder>\nstay polite\n</system-reminder>\n", *items[3].Content.ContentStr)
		// The caller's input is not rewritten.
		require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *req.Input[2].Role)
		require.Equal(t, "answer in french", *req.Input[2].Content.ContentBlocks[0].Text)
	})

	t.Run("datasheet_silent_keeps_mid_conversation_system", func(t *testing.T) {
		installCapabilityRecord(t, model, nil)
		out := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), newReq())
		require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *out.Input.OpenAIResponsesRequestInputArray[2].Role)
	})

	t.Run("custom_provider_falls_back_to_base_row", func(t *testing.T) {
		installProviderCapabilityRecords(t, model, map[schemas.ModelProvider]*schemas.ModelCapabilities{
			schemas.Fireworks: {SupportsMidConversationSystem: schemas.Ptr(false)},
		})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.Fireworks)
		req := newReq()
		req.Provider = "my-fireworks"
		out := ToOpenAIResponsesRequest(ctx, req)
		require.Equal(t, schemas.ResponsesInputMessageRoleUser, *out.Input.OpenAIResponsesRequestInputArray[2].Role)
	})
}

func developerResponsesRequest(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
			},
			{
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Be brief.")},
			},
			{
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			},
		},
	}
}

func TestToOpenAIResponsesRequest_DeveloperRoleAsSystem(t *testing.T) {
	stubDeveloperRoleDatasheet(t)
	req := developerResponsesRequest(schemas.Fireworks, "glm-5")
	result := ToOpenAIResponsesRequest(nil, req)
	require.NotNil(t, result)
	input := result.Input.OpenAIResponsesRequestInputArray
	require.Len(t, input, 3)
	require.Equal(t, schemas.ResponsesMessageTypeAdditionalTools, *input[0].Type)
	require.Equal(t, schemas.ResponsesInputMessageRoleSystem, *input[1].Role)
	require.Equal(t, schemas.ResponsesInputMessageRoleUser, *input[2].Role)
	require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *req.Input[1].Role)

	result = ToOpenAIResponsesRequest(nil, developerResponsesRequest(schemas.Fireworks, "qwen3-dev"))
	require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *result.Input.OpenAIResponsesRequestInputArray[1].Role)
}

// TestToOpenAIResponsesRequest_DeveloperRoleAndMidConversationSystem is the Responses side of
// TestToOpenAIChatRequest_DeveloperRoleAndMidConversationSystem.
func TestToOpenAIResponsesRequest_DeveloperRoleAndMidConversationSystem(t *testing.T) {
	const model = "test-model"
	msg := func(role schemas.ResponsesMessageRoleType, s string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(role),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(s)},
		}
	}
	const (
		dev  = schemas.ResponsesInputMessageRoleDeveloper
		sys  = schemas.ResponsesInputMessageRoleSystem
		user = schemas.ResponsesInputMessageRoleUser
	)
	input := []schemas.ResponsesMessage{
		msg(dev, "lead dev"),
		msg(sys, "lead sys"),
		msg(user, "hi"),
		msg(dev, "mid dev"),
		msg(sys, "mid sys"),
		msg(user, "bye"),
	}
	tests := []struct {
		name           string
		developerRole  bool
		midConvSystem  bool
		wantRoles      []schemas.ResponsesMessageRoleType
		wantMidInlined bool
	}{
		{"both_supported", true, true, []schemas.ResponsesMessageRoleType{dev, sys, user, dev, sys, user}, false},
		{"developer_unsupported", false, true, []schemas.ResponsesMessageRoleType{sys, sys, user, sys, sys, user}, false},
		{"mid_conversation_unsupported", true, false, []schemas.ResponsesMessageRoleType{dev, sys, user, user, user, user}, true},
		{"both_unsupported", false, false, []schemas.ResponsesMessageRoleType{sys, sys, user, user, user, user}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installCapabilityRecord(t, model, &schemas.ModelCapabilities{
				SupportsDeveloperRole:         schemas.Ptr(tt.developerRole),
				SupportsMidConversationSystem: schemas.Ptr(tt.midConvSystem),
			})
			req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: slices.Clone(input)}
			out := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			items := out.Input.OpenAIResponsesRequestInputArray
			require.Len(t, items, len(tt.wantRoles))
			for i, want := range tt.wantRoles {
				require.Equal(t, want, *items[i].Role, "item %d", i)
			}
			require.Equal(t, "lead dev", *items[0].Content.ContentStr)
			if tt.wantMidInlined {
				require.Equal(t, "<system-reminder>\nmid dev\n</system-reminder>\n", *items[3].Content.ContentStr)
				require.Equal(t, "<system-reminder>\nmid sys\n</system-reminder>\n", *items[4].Content.ContentStr)
			} else {
				require.Equal(t, "mid dev", *items[3].Content.ContentStr)
			}
			require.Equal(t, dev, *req.Input[0].Role)
			require.Equal(t, dev, *req.Input[3].Role)
		})
	}
}

// TestInlineResponsesMidConversationSystem_NilContent is the Responses side of
// TestInlineChatMidConversationSystem_NilContent.
func TestInlineResponsesMidConversationSystem_NilContent(t *testing.T) {
	out := inlineResponsesMidConversationSystem([]schemas.ResponsesMessage{
		{Role: new(schemas.ResponsesInputMessageRoleSystem)},
		{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}},
		{Role: new(schemas.ResponsesInputMessageRoleDeveloper)},
	})
	require.Equal(t, schemas.ResponsesInputMessageRoleSystem, *out[0].Role)
	require.Equal(t, schemas.ResponsesInputMessageRoleUser, *out[2].Role)
	require.Nil(t, out[2].Content)
}

// TestToOpenAIResponsesRequest_MidConversationSystemSkipsMetadataItems pins that metadata-only
// items (additional_tools, configuration_update) ahead of the opening instructions do not end the
// leading run, so the opening developer message keeps its role while later ones are inlined.
func TestToOpenAIResponsesRequest_MidConversationSystemSkipsMetadataItems(t *testing.T) {
	const model = "test-model"
	installCapabilityRecord(t, model, &schemas.ModelCapabilities{SupportsMidConversationSystem: schemas.Ptr(false)})
	msg := func(role schemas.ResponsesMessageRoleType, s string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(role),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(s)},
		}
	}
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    model,
		Input: []schemas.ResponsesMessage{
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper)},
			msg(schemas.ResponsesInputMessageRoleDeveloper, "be brief"),
			msg(schemas.ResponsesInputMessageRoleUser, "hi"),
			msg(schemas.ResponsesInputMessageRoleDeveloper, "answer in french"),
		},
	}
	items := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req).Input.OpenAIResponsesRequestInputArray
	require.Len(t, items, 4)
	require.Equal(t, schemas.ResponsesMessageTypeAdditionalTools, *items[0].Type)
	require.Equal(t, schemas.ResponsesInputMessageRoleDeveloper, *items[1].Role)
	require.Equal(t, "be brief", *items[1].Content.ContentStr)
	require.Equal(t, schemas.ResponsesInputMessageRoleUser, *items[3].Role)
	require.Equal(t, "<system-reminder>\nanswer in french\n</system-reminder>\n", *items[3].Content.ContentStr)
}

// TestToOpenAIResponsesRequest_DisableStoreContextKey pins that the disable-store context flag forces
// store=false on the converted request, including a passthrough extra_params store, without touching
// the caller's request that fallbacks to other providers share.
func TestToOpenAIResponsesRequest_DisableStoreContextKey(t *testing.T) {
	newReq := func() *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Fireworks,
			Model:    "accounts/fireworks/models/qwen3p8-max",
			Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
			Params:   &schemas.ResponsesParameters{Store: schemas.Ptr(true), ExtraParams: map[string]interface{}{"store": true}},
		}
	}

	t.Run("flag_set_forces_store_false", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
		req := newReq()
		out := ToOpenAIResponsesRequest(ctx, req)
		require.False(t, *out.Store)
		require.Equal(t, false, out.ExtraParams["store"])
		require.True(t, *req.Params.Store)
		require.Equal(t, true, req.Params.ExtraParams["store"])
	})

	t.Run("flag_unset_keeps_store", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), newReq())
		require.True(t, *out.Store)
		require.Equal(t, true, out.ExtraParams["store"])
	})
}

// BenchmarkToOpenAIResponsesRequestReasoningReplay measures the replayed-reasoning id handling
// on the OpenAI path (strips) and the Mantle path (keeps).
func BenchmarkToOpenAIResponsesRequestReasoningReplay(b *testing.B) {
	reasoningType := schemas.ResponsesMessageTypeReasoning
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.BedrockMantle} {
		b.Run(string(provider), func(b *testing.B) {
			req := &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    "openai.gpt-oss-120b",
				Input: []schemas.ResponsesMessage{{
					Type:               &reasoningType,
					ID:                 schemas.Ptr("msg_b742cb8249a3aff3"),
					ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
				}},
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = ToOpenAIResponsesRequest(nil, req)
			}
		})
	}
}

// BenchmarkToOpenAIResponsesRequestRejectingEffort measures the pass where a row
// that rejects reasoning_effort strips it from the caller's passthrough params
// while the surviving fields are edited as raw bytes.
func BenchmarkToOpenAIResponsesRequestRejectingEffort(b *testing.B) {
	rejecting := &schemas.ModelCapabilities{
		UnsupportedFields: map[string]bool{"reasoning_effort": true},
	}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.OpenAI && m == "gpt-5.4-mini" {
			return rejecting
		}
		return nil
	})
	b.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5.4-mini",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")},
			ExtraParams: map[string]interface{}{
				"reasoning": json.RawMessage(`{"effort":"high","summary":"auto"}`),
			},
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = ToOpenAIResponsesRequest(ctx, req)
	}
}

// Codex replays assistant message items carrying summary:null and encrypted_content.
// Those fields decode into the embedded ResponsesReasoning, which used to route the
// item through reasoning handling: content was stripped (OpenAI: "Missing required
// parameter: 'input[N].content'") and summary was re-emitted (OpenAI rejects it on a
// message), or, for non-reasoning models, the whole assistant turn was dropped.
// OpenAI never mints encrypted_content on a message item and rejects any it receives
// ("Encrypted content could not be decrypted or parsed"), even its own reasoning token;
// forwarding it cost a failed call whose fail-soft retry also strips the genuine reasoning
// items. So the message drops it for every model while separate reasoning items keep theirs.
func TestToOpenAIResponsesRequest_MessageItemWithEncryptedContent(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"rs_keep","summary":[],"encrypted_content":"gAAAA-reasoning"}`
	const assistant = `{"type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"ok","annotations":[]}],"summary":null,"encrypted_content":"gAAAA"}`
	tests := []struct {
		name          string
		model         string
		withReasoning bool
	}{
		{name: "reasoning model drops encrypted_content from the message only", model: "gpt-5-mini", withReasoning: true},
		{name: "non-reasoning model drops encrypted_content", model: "gpt-4o"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			history := assistant
			if tt.withReasoning {
				history = reasoning + "," + assistant
			}
			body := `{"model":"` + tt.model + `","input":[{"role":"user","content":"hi"},` + history + `,{"role":"user","content":"hi again"}]}`
			var request OpenAIResponsesRequest
			require.NoError(t, sonic.Unmarshal([]byte(body), &request))
			bifrostRequest := request.ToBifrostResponsesRequest(nil)
			bifrostRequest.Provider = schemas.OpenAI

			wire, err := sonic.Marshal(ToOpenAIResponsesRequest(nil, bifrostRequest))
			require.NoError(t, err)
			var payload struct {
				Input []map[string]json.RawMessage `json:"input"`
			}
			require.NoError(t, sonic.Unmarshal(wire, &payload))

			var item map[string]json.RawMessage
			var reasoningItems []map[string]json.RawMessage
			for _, in := range payload.Input {
				switch string(in["type"]) {
				case `"message"`:
					if string(in["role"]) == `"assistant"` {
						item = in
					}
				case `"reasoning"`:
					reasoningItems = append(reasoningItems, in)
				}
			}
			require.NotNil(t, item, "assistant turn must not be dropped: %s", wire)
			require.JSONEq(t, `[{"type":"output_text","text":"ok","annotations":[]}]`, string(item["content"]), "content must survive: %s", wire)
			require.NotContains(t, item, "summary", "OpenAI rejects summary on a message item: %s", wire)
			require.JSONEq(t, `"final_answer"`, string(item["phase"]))
			require.NotContains(t, item, "encrypted_content", "OpenAI rejects encrypted_content on a message item: %s", wire)
			if tt.withReasoning {
				require.Len(t, reasoningItems, 1, "the reasoning item must still be replayed: %s", wire)
				require.JSONEq(t, `"gAAAA-reasoning"`, string(reasoningItems[0]["encrypted_content"]), "a separate reasoning item keeps its token: %s", wire)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_CustomProviderBudgetEffortFollowsDatasheet is
// the Responses-API twin of the chat budget-effort test.
func TestToOpenAIResponsesRequest_CustomProviderBudgetEffortFollowsDatasheet(t *testing.T) {
	commandCodeRow := &schemas.ModelCapabilities{
		ReasoningEffortLevels:  []string{"off", "low", "medium", "xhigh", "max"},
		ReasoningEffortRenames: map[string]string{"high": "off"},
	}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == "commandcode" && m == "deepseek-v4.1-flash" {
			return commandCodeRow
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	req := &schemas.BifrostResponsesRequest{
		Provider: "commandcode",
		Model:    "deepseek-v4.1-flash",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning:       &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(20000)},
			MaxOutputTokens: schemas.Ptr(10000),
		},
	}
	out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), req)
	require.NotNil(t, out)
	require.NotNil(t, out.ResponsesParameters)
	require.NotNil(t, out.ResponsesParameters.Reasoning)
	require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
	require.Equal(t, "off", *out.ResponsesParameters.Reasoning.Effort)
}

// TestToOpenAIResponsesRequest_CustomProviderInferredNoneFollowsAlwaysReasoning
// pins that a budget-inferred "none" still respects a model that always reasons
// on the rowless path, where the caller's own effort stays verbatim.
func TestToOpenAIResponsesRequest_CustomProviderInferredNoneFollowsAlwaysReasoning(t *testing.T) {
	schemas.SetCapabilityResolver(nil)
	req := &schemas.BifrostResponsesRequest{
		Provider: "my-openai",
		Model:    "gpt-5",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(0)},
		},
	}
	out := ToOpenAIResponsesRequest(customProviderStandardBaseContext(schemas.OpenAI), req)
	require.NotNil(t, out)
	require.NotNil(t, out.ResponsesParameters)
	require.NotNil(t, out.ResponsesParameters.Reasoning)
	require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
	require.Equal(t, schemas.ReasoningEffortMinimal, *out.ResponsesParameters.Reasoning.Effort,
		"an inferred zero budget must still respect an always-reasoning model")
}

// TestToOpenAIResponsesRequest_BudgetEstimateReadsResolvedOutputLimit pins that
// the budget-derived effort is scaled against the ceiling the request's own
// resolved row publishes, including when that row is inherited from the base
// provider. Re-resolving the cap here looked the custom provider up a second
// time, missed the inherited row, and scaled the budget against the generic
// default instead.
func TestToOpenAIResponsesRequest_BudgetEstimateReadsResolvedOutputLimit(t *testing.T) {
	// The base row's ceiling is deliberately tiny, so the same budget maps to a
	// different rung than the DefaultCompletionMaxTokens fallback would give.
	baseRow := &schemas.ModelCapabilities{MaxOutputTokens: schemas.Ptr(1000)}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.OpenAI && m == "inherited-ceiling" {
			return baseRow
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	newReq := func(budget int) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: "acme",
			Model:    "inherited-ceiling",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning: &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(budget)},
			},
		}
	}

	ctx := customProviderContext(schemas.OpenAI)

	// A budget of 300 against the row's own 1000 ceiling normalizes to a ratio of
	// 0.299, which lands on "medium". Against the generic 4096 default it is a
	// ratio of 0.073, which lands on "low" — so the two answers discriminate.
	out := ToOpenAIResponsesRequest(ctx, newReq(300))
	require.NotNil(t, out)
	require.NotNil(t, out.ResponsesParameters.Reasoning)
	require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
	require.Equal(t, "medium", *out.ResponsesParameters.Reasoning.Effort,
		"the budget is scaled against the inherited row's ceiling, not the generic default")
}

// TestToOpenAIResponsesRequest_CustomProviderEffortRenamesFollowDatasheet is
// the Responses-API twin of the chat renames test.
func TestToOpenAIResponsesRequest_CustomProviderEffortRenamesFollowDatasheet(t *testing.T) {
	commandCodeRow := &schemas.ModelCapabilities{
		ReasoningEffortLevels:  []string{"off", "low", "medium", "high", "xhigh", "max"},
		ReasoningEffortRenames: map[string]string{"none": "off"},
	}
	opencodeGoRow := &schemas.ModelCapabilities{
		ReasoningEffortLevels:    []string{"none", "low", "medium", "high"},
		ReasoningEffortRenames:   map[string]string{"off": "none"},
		SupportsReasoningDisable: schemas.Ptr(true),
	}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		switch {
		case p == "commandcode" && m == "deepseek-v4.1-flash":
			return commandCodeRow
		case p == "opencode-go" && m == "deepseek-v4.1-flash":
			return opencodeGoRow
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	tests := []struct {
		name     string
		provider schemas.ModelProvider
		effort   string
		expected string
	}{
		{name: "commandcode renames none to off", provider: "commandcode", effort: "none", expected: "off"},
		{name: "opencode-go renames off to none", provider: "opencode-go", effort: "off", expected: "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: tt.provider,
				Model:    "deepseek-v4.1-flash",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(tt.effort)}},
			}
			out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), req)
			require.NotNil(t, out)
			require.NotNil(t, out.ResponsesParameters)
			require.NotNil(t, out.ResponsesParameters.Reasoning)
			require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
			require.Equal(t, tt.expected, *out.ResponsesParameters.Reasoning.Effort)
		})
	}
}

// TestToOpenAIResponsesRequest_UnsupportedEffortRowDropsEffort pins that a row
// rejecting reasoning_effort never receives an effort — neither estimated from a
// token budget nor the caller's own value — and that the serialized request has
// no reasoning.effort key at all.
func TestToOpenAIResponsesRequest_UnsupportedEffortRowDropsEffort(t *testing.T) {
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		switch {
		case p == "commandcode" && m == "no-effort-model":
			return &schemas.ModelCapabilities{
				UnsupportedFields: map[string]bool{schemas.FieldReasoningEffort: true},
			}
		case p == "commandcode" && m == "effort-model":
			return &schemas.ModelCapabilities{SupportsReasoningEffort: schemas.Ptr(true)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	ctx := customProviderContext(schemas.OpenAI)
	newReq := func(model string, reasoning *schemas.ResponsesParametersReasoning) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: "commandcode",
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning:       reasoning,
				MaxOutputTokens: schemas.Ptr(10000),
			},
		}
	}

	t.Run("a budget does not synthesize a rejected effort", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("no-effort-model", &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(20000)}))
		require.NotNil(t, out)
		require.Nil(t, out.ResponsesParameters.Reasoning, "the row rejects reasoning_effort, so no reasoning object goes out")
		body, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.NotContains(t, string(body), `"effort"`, "reasoning.effort must be absent, not null: %s", body)
	})

	t.Run("an explicit effort is dropped", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("no-effort-model", &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}))
		require.NotNil(t, out)
		require.Nil(t, out.ResponsesParameters.Reasoning)
	})

	t.Run("a permitted row still emits the effort", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("effort-model", &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}))
		require.NotNil(t, out)
		require.NotNil(t, out.ResponsesParameters.Reasoning)
		require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
		body, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, "high", gjson.GetBytes(body, "reasoning.effort").String(),
			"a resolved row that permits the effort must keep it on the wire: %s", body)
	})

	t.Run("a rowless provider passes the caller's effort through", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("deepseek-v4.1-flash", &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("max")}))
		require.NotNil(t, out)
		body, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, "max", gjson.GetBytes(body, "reasoning.effort").String(),
			"with no row anywhere the caller's effort is not normalized: %s", body)
	})

	t.Run("a requested summary survives without the effort", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("no-effort-model", &schemas.ResponsesParametersReasoning{
			Effort:  schemas.Ptr("high"),
			Summary: schemas.Ptr("auto"),
		}))
		require.NotNil(t, out)
		require.NotNil(t, out.ResponsesParameters.Reasoning, "the summary request is still something to send")
		require.Nil(t, out.ResponsesParameters.Reasoning.Effort)
		body, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, "auto", gjson.GetBytes(body, "reasoning.summary").String(), "wire body: %s", body)
		require.False(t, gjson.GetBytes(body, "reasoning.effort").Exists(), "reasoning.effort must be absent, not null: %s", body)
	})
}

// TestOpenAIResponsesRequest_MarshalJSON_BytePlusDropsEmptiedReasoning pins
// that a BytePlus request whose reasoning held nothing but the effort and the
// summary serializes without a reasoning key at all: Ark rejects
// reasoning.summary as an unknown field and the effort is dropped by the row,
// so the object left behind is empty and must not reach the wire as `{}`.
func TestOpenAIResponsesRequest_MarshalJSON_BytePlusDropsEmptiedReasoning(t *testing.T) {
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.BytePlus && m == "byteplus-effortless" {
			return &schemas.ModelCapabilities{
				UnsupportedFields: map[string]bool{schemas.FieldReasoningEffort: true},
			}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	ctx := customProviderContext(schemas.BytePlus)
	out := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.BytePlus,
		Model:    "byteplus-effortless",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{
				Effort:  schemas.Ptr("high"),
				Summary: schemas.Ptr("auto"),
			},
		},
	})
	require.NotNil(t, out)

	body, err := sonic.Marshal(out)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(body, "reasoning").Exists(),
		"an emptied reasoning object must not reach the wire: %s", body)
	require.NotContains(t, string(body), `"effort"`, "wire body: %s", body)
	require.NotContains(t, string(body), `"summary"`, "wire body: %s", body)

	t.Run("an object that still holds a field is kept", func(t *testing.T) {
		kept := *out
		kept.Reasoning = &schemas.ResponsesParametersReasoning{Context: schemas.Ptr(schemas.ReasoningContextCurrentTurn)}
		kept.omitReasoningEffort = true
		keptBody, err := sonic.Marshal(&kept)
		require.NoError(t, err)
		require.Equal(t, schemas.ReasoningContextCurrentTurn, gjson.GetBytes(keptBody, "reasoning.context").String(),
			"a reasoning object with something left to say is kept: %s", keptBody)
	})
}

// TestToOpenAIResponsesRequest_AlwaysReasoningRowTreatsOmittedEffortAsActive pins
// that an omitted effort counts as reasoning on for a row that can never disable
// reasoning, so a when_effort_none field is stripped without a declared default.
func TestToOpenAIResponsesRequest_AlwaysReasoningRowTreatsOmittedEffortAsActive(t *testing.T) {
	tests := []struct {
		name       string
		canDisable bool
		stripped   bool
	}{
		{name: "always reasoning strips", canDisable: false, stripped: true},
		{name: "can disable keeps", canDisable: true, stripped: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := &schemas.ModelCapabilities{
				SupportsReasoning:        schemas.Ptr(true),
				SupportsReasoningDisable: schemas.Ptr(tt.canDisable),
				ConditionallyUnsupportedFields: map[string]string{
					schemas.FieldTemperature: schemas.ConditionWhenEffortNone,
				},
			}
			schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
				if p == "commandcode" && m == "omitted-effort-model" {
					return row
				}
				return nil
			})
			t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

			out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), &schemas.BifrostResponsesRequest{
				Provider: "commandcode",
				Model:    "omitted-effort-model",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.5)},
			})
			require.NotNil(t, out)
			if tt.stripped {
				require.Nil(t, out.Temperature, "the row always reasons, so the when_effort_none condition fires")
			} else {
				require.NotNil(t, out.Temperature, "the row can disable reasoning, so an omitted effort counts as off")
			}
		})
	}
}

// TestToOpenAIResponsesRequest_EffortLadderRowTreatsOmittedEffortAsActive pins that
// a row declaring only an effort ladder, with no supports_reasoning flag, still counts
// as always reasoning when the caller omits the effort.
func TestToOpenAIResponsesRequest_EffortLadderRowTreatsOmittedEffortAsActive(t *testing.T) {
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	row := &schemas.ModelCapabilities{
		ReasoningEffortLevels:    []string{"low", "high"},
		SupportsReasoningDisable: schemas.Ptr(false),
		ConditionallyUnsupportedFields: map[string]string{
			schemas.FieldTemperature: schemas.ConditionWhenEffortNone,
		},
	}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == "commandcode" && m == "ladder-only-model" {
			return row
		}
		return nil
	})

	out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), &schemas.BifrostResponsesRequest{
		Provider: "commandcode",
		Model:    "ladder-only-model",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.5)},
	})
	require.NotNil(t, out)
	require.Nil(t, out.Temperature, "a ladder-only row always reasons, so the when_effort_none condition fires")
}

// Codex replays function_call items carrying encrypted_content, which decodes into the
// embedded ResponsesReasoning; the request then went out with summary:null and OpenAI
// rejected it with "Unknown parameter: 'input[N].summary'".
func TestToOpenAIResponsesRequest_FunctionCallItemWithEncryptedContent(t *testing.T) {
	const output = `{"type":"function_call_output","call_id":"call_1","output":"done"}`
	tests := []struct {
		name          string
		call          string
		wantEncrypted string
	}{
		{name: "codex replay with encrypted_content and summary null", call: `{"type":"function_call","id":"fc_keep","status":"completed","call_id":"call_1","name":"spawn_agent","namespace":"collaboration","arguments":"{\"task_name\":\"reader\"}","summary":null,"encrypted_content":"gAAAA-call"}`, wantEncrypted: `"gAAAA-call"`},
		{name: "empty summary array without encrypted_content", call: `{"type":"function_call","id":"fc_keep","status":"completed","call_id":"call_1","name":"spawn_agent","arguments":"{\"task_name\":\"reader\"}","summary":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"model":"gpt-5-mini","input":[{"role":"user","content":"hi"},` + tt.call + `,` + output + `]}`
			var request OpenAIResponsesRequest
			require.NoError(t, sonic.Unmarshal([]byte(body), &request))
			bifrostRequest := request.ToBifrostResponsesRequest(nil)
			bifrostRequest.Provider = schemas.OpenAI

			wire, err := sonic.Marshal(ToOpenAIResponsesRequest(nil, bifrostRequest))
			require.NoError(t, err)
			var payload struct {
				Input []map[string]json.RawMessage `json:"input"`
			}
			require.NoError(t, sonic.Unmarshal(wire, &payload))

			var item map[string]json.RawMessage
			for _, in := range payload.Input {
				if string(in["type"]) == `"function_call"` {
					item = in
				}
			}
			require.NotNil(t, item, "function_call must not be dropped: %s", wire)
			require.NotContains(t, item, "summary", "OpenAI rejects summary on a function_call item: %s", wire)
			if tt.wantEncrypted != "" {
				require.JSONEq(t, tt.wantEncrypted, string(item["encrypted_content"]), "encrypted_content must survive: %s", wire)
			}
			require.JSONEq(t, `"call_1"`, string(item["call_id"]))
			require.JSONEq(t, `"{\"task_name\":\"reader\"}"`, string(item["arguments"]))
		})
	}
}

// TestToOpenAIResponsesRequest_AccessPrograms_ProviderGating pins OpenAI's
// Daybreak access_programs selector. It is an OpenAI-only body field, so it must
// reach api.openai.com (and a custom provider whose base is OpenAI) as sent,
// including an empty object, and must not reach the other backends that reuse
// this converter, which do not define it and would reject or ignore it.
func TestToOpenAIResponsesRequest_AccessPrograms_ProviderGating(t *testing.T) {
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		base     schemas.ModelProvider
		params   string
		want     string // expected access_programs JSON on the wire, "" for absent
	}{
		{"openai forwards daybreak_blue", schemas.OpenAI, "", `{"access_programs":{"cyber":"daybreak_blue"}}`, `{"cyber":"daybreak_blue"}`},
		{"openai forwards explicit standard", schemas.OpenAI, "", `{"access_programs":{"cyber":"standard"}}`, `{"cyber":"standard"}`},
		{"openai forwards empty object", schemas.OpenAI, "", `{"access_programs":{}}`, `{}`},
		{"custom provider on openai base forwards it", "my-openai", schemas.OpenAI, `{"access_programs":{"cyber":"daybreak_red"}}`, `{"cyber":"daybreak_red"}`},
		{"openai without it sends nothing", schemas.OpenAI, "", `{}`, ""},
		{"openai forwards a misspelled member for OpenAI to reject", schemas.OpenAI, "", `{"access_programs":{"cyebr":"daybreak_red"}}`, `{"cyebr":"daybreak_red"}`},
		{"azure drops it", schemas.Azure, "", `{"access_programs":{"cyber":"daybreak_blue"}}`, ""},
		{"xai drops it", schemas.XAI, "", `{"access_programs":{"cyber":"daybreak_blue"}}`, ""},
		{"openrouter drops it", schemas.OpenRouter, "", `{"access_programs":{"cyber":"daybreak_blue"}}`, ""},
		{"bedrock mantle drops it", schemas.BedrockMantle, "", `{"access_programs":{"cyber":"daybreak_blue"}}`, ""},
		{"custom provider on azure base drops it", "my-azure", schemas.Azure, `{"access_programs":{"cyber":"daybreak_blue"}}`, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var params schemas.ResponsesParameters
			require.NoError(t, sonic.Unmarshal([]byte(tc.params), &params))
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "gpt-6-sol",
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
				}},
				Params: &params,
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			if tc.base != "" {
				ctx.SetValue(schemas.BifrostContextKeyIsCustomProvider, true)
				ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, tc.base)
			}

			out := ToOpenAIResponsesRequest(ctx, req)
			require.NotNil(t, out)
			body, err := out.MarshalJSON()
			require.NoError(t, err)

			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &fields))
			got, present := fields["access_programs"]
			if tc.want == "" {
				require.False(t, present, "access_programs must not reach %s: %s", tc.provider, body)
			} else {
				require.True(t, present, "access_programs missing for %s: %s", tc.provider, body)
				require.JSONEq(t, tc.want, string(got))
			}
			// Dropping it for one provider must not clear the caller's params: a
			// fallback to OpenAI reuses the same request.
			if strings.Contains(tc.params, "access_programs") {
				kept, err := sonic.Marshal(params)
				require.NoError(t, err)
				require.Contains(t, string(kept), `"access_programs"`, "converter must not clear the caller's params")
			}
		})
	}
}

// TestToOpenAIResponsesRequest_CustomRowTranslatedDisabledLabelKeepsConditionalTopP
// pins that a custom row spelling its disabled state in its own dialect (none ->
// off) is still recognized as reasoning off by the sampling gate: normalization
// translates "none" to "off" before the gate runs, so a literal-"none" match
// silently dropped a top_p the row permits when reasoning is off.
func TestToOpenAIResponsesRequest_CustomRowTranslatedDisabledLabelKeepsConditionalTopP(t *testing.T) {
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == "commandcode" && m == "deepseek-v4.1-flash" {
			return &schemas.ModelCapabilities{
				ReasoningEffortLevels:    []string{"off", "low", "medium", "high"},
				ReasoningEffortRenames:   map[string]string{"none": "off"},
				SupportsReasoningDisable: schemas.Ptr(true),
				ConditionallyUnsupportedFields: map[string]string{
					schemas.FieldTopP: schemas.ConditionWhenEffortNone,
				},
			}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	newReq := func(effort string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: "commandcode",
			Model:    "deepseek-v4.1-flash",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(effort)},
				TopP:      schemas.Ptr(0.5),
			},
		}
	}

	t.Run("the translated disabled label keeps the conditional top_p", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), newReq("none"))
		require.NotNil(t, out)
		require.NotNil(t, out.ResponsesParameters.Reasoning)
		require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
		require.Equal(t, "off", *out.ResponsesParameters.Reasoning.Effort,
			"the row renames none to off on the wire")
		require.NotNil(t, out.ResponsesParameters.TopP,
			"the row's translated disabled label counts as reasoning off, so the conditional top_p stays")
	})

	t.Run("an active effort still strips it", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), newReq("low"))
		require.NotNil(t, out)
		require.Nil(t, out.ResponsesParameters.TopP,
			"low is active reasoning, so the when_effort_none condition fires")
	})
}

// TestOpenAIResponsesRequest_AccessProgramsNativeRoute pins the /openai/v1/responses
// ingress: the OpenAI SDK body is decoded into OpenAIResponsesRequest, turned into
// the neutral request, and must come back out on the OpenAI wire unchanged.
func TestOpenAIResponsesRequest_AccessProgramsNativeRoute(t *testing.T) {
	var in OpenAIResponsesRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"model":"openai/gpt-6-cyber","input":"hi","safety_identifier":"user-1","access_programs":{"cyber":"daybreak_red"}}`), &in))
	bifrostReq := in.ToBifrostResponsesRequest(nil)
	require.NotNil(t, bifrostReq)
	require.NotNil(t, bifrostReq.Params.AccessPrograms)
	require.Equal(t, "daybreak_red", *bifrostReq.Params.AccessPrograms.Cyber)

	body, err := ToOpenAIResponsesRequest(nil, bifrostReq).MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(body), `"access_programs":{"cyber":"daybreak_red"}`)
}

// TestToOpenAIResponsesRequest_CustomProviderBedrockKeepsBaseServiceTierGate is
// the Responses-API twin of the chat service-tier gate: a custom provider
// fronting Bedrock must report the base family on the resolved caps, or
// service_tier: auto|default leaks onto the Responses wire where the built-in
// Bedrock path drops it.
func TestToOpenAIResponsesRequest_CustomProviderBedrockKeepsBaseServiceTierGate(t *testing.T) {
	// Both rows exist, so the layered path is the one under test. The base row
	// publishes no service_tiers on purpose: the non-Bedrock fallback is
	// permissive and keeps an unlisted tier, so only the base family's identity
	// can drop it.
	customRow := &schemas.ModelCapabilities{SupportsDeveloperRole: schemas.Ptr(false)}
	bedrockRow := &schemas.ModelCapabilities{MaxOutputTokens: schemas.Ptr(8192)}
	tieredBedrockRow := &schemas.ModelCapabilities{ServiceTiers: []string{"priority", "flex"}}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		switch {
		case p == "bedrock-proxy" && m == "anthropic.claude-sonnet-4-5-v1:0":
			return customRow
		case p == schemas.Bedrock && m == "anthropic.claude-sonnet-4-5-v1:0":
			return bedrockRow
		case p == schemas.Bedrock && m == "anthropic.claude-opus-4-5-v1:0":
			return tieredBedrockRow
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	ctx := customProviderContext(schemas.Bedrock)

	newReq := func(model string, tier schemas.BifrostServiceTier) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: "bedrock-proxy",
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{ServiceTier: schemas.Ptr(tier)},
		}
	}

	for _, tier := range []schemas.BifrostServiceTier{schemas.BifrostServiceTierAuto, schemas.BifrostServiceTierDefault} {
		t.Run(string(tier)+" is dropped like the built-in Bedrock path", func(t *testing.T) {
			bifrostReq := newReq("anthropic.claude-sonnet-4-5-v1:0", tier)
			out := ToOpenAIResponsesRequest(ctx, bifrostReq)
			require.NotNil(t, out)
			require.Nil(t, out.ServiceTier, "Bedrock drops service_tier %q", tier)
			// The caller's parameters are reused across fallbacks.
			require.NotNil(t, bifrostReq.Params.ServiceTier)
			require.Equal(t, tier, *bifrostReq.Params.ServiceTier)

			body, err := sonic.Marshal(out)
			require.NoError(t, err)
			require.False(t, gjson.GetBytes(body, "service_tier").Exists(),
				"service_tier must be absent from the wire request: %s", body)
		})
	}

	t.Run("a tier the row lists still reaches the wire", func(t *testing.T) {
		out := ToOpenAIResponsesRequest(ctx, newReq("anthropic.claude-opus-4-5-v1:0", schemas.BifrostServiceTierPriority))
		require.NotNil(t, out)
		require.NotNil(t, out.ServiceTier)
		require.Equal(t, schemas.BifrostServiceTierPriority, *out.ServiceTier)
	})
}

// TestToOpenAIResponsesRequest_CustomProviderOnStandardBasePassesEffortThrough
// pins the Responses-API shape the custom marker misses: a custom provider whose
// base_provider_type is a standard provider is marked NOT custom by bifrost, yet
// with no row anywhere there is nothing to normalize its effort against, so the
// caller's value must reach the wire verbatim.
func TestToOpenAIResponsesRequest_CustomProviderOnStandardBasePassesEffortThrough(t *testing.T) {
	// No resolver installed at all: no own row, no base row.
	schemas.SetCapabilityResolver(nil)

	ctx := customProviderStandardBaseContext(schemas.OpenAI)
	newReq := func(reasoning *schemas.ResponsesParametersReasoning) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: "standard-base-custom",
			Model:    "some-upstream-model",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{Reasoning: reasoning},
		}
	}

	for _, effort := range []string{"minimal", "max", "none", "xhigh"} {
		t.Run(effort+" is untouched", func(t *testing.T) {
			effort := effort
			out := ToOpenAIResponsesRequest(ctx, newReq(&schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(effort)}))
			require.NotNil(t, out)
			require.NotNil(t, out.ResponsesParameters)
			require.NotNil(t, out.ResponsesParameters.Reasoning)
			require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
			require.Equal(t, effort, *out.ResponsesParameters.Reasoning.Effort,
				"no row resolves for this provider/model, so the effort must pass through")
		})
	}

	t.Run("a token budget is still converted to an effort", func(t *testing.T) {
		// The budget estimate needs no row: 20000 clamps to the 4096 default, a
		// full-budget ratio, and max_tokens is dropped by the marshaler, so the
		// request would otherwise carry no reasoning control at all.
		out := ToOpenAIResponsesRequest(ctx, newReq(&schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(20000)}))
		require.NotNil(t, out)
		require.NotNil(t, out.ResponsesParameters)
		require.NotNil(t, out.ResponsesParameters.Reasoning)
		require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
		require.Equal(t, "high", *out.ResponsesParameters.Reasoning.Effort)
		require.Nil(t, out.ResponsesParameters.Reasoning.MaxTokens, "the budget is replaced by the effort")
	})

	t.Run("a base row still normalizes", func(t *testing.T) {
		// Control: with a base row resolving, the same shape clamps onto the
		// row's ladder, so the passthrough is gated on the row's absence.
		schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if p == schemas.OpenAI && m == "some-upstream-model" {
				return &schemas.ModelCapabilities{ReasoningEffortLevels: []string{"low", "medium", "high"}}
			}
			return nil
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

		out := ToOpenAIResponsesRequest(ctx, newReq(&schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("max")}))
		require.NotNil(t, out)
		require.NotNil(t, out.ResponsesParameters)
		require.NotNil(t, out.ResponsesParameters.Reasoning)
		require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
		require.Equal(t, "high", *out.ResponsesParameters.Reasoning.Effort, "a base row clamps max onto the published ladder")
	})
}

// TestToOpenAIResponsesRequest_PassthroughDropsRejectedEffort pins that a row
// rejecting reasoning_effort keeps the field out of the caller-supplied
// passthrough params too: the merge runs after the typed object is encoded, so
// an effort left in ExtraParams would reach the upstream anyway.
func TestToOpenAIResponsesRequest_PassthroughDropsRejectedEffort(t *testing.T) {
	row := &schemas.ModelCapabilities{SupportsReasoningEffort: schemas.Ptr(false)}
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.OpenAI && m == "gpt-5.1" {
			return row
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	t.Run("the effort is stripped and the object kept", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-5.1",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning:   &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("max"), Summary: schemas.Ptr("auto")},
				ExtraParams: map[string]interface{}{"reasoning": map[string]interface{}{"effort": "max", "summary": "auto"}},
			},
		}
		out := ToOpenAIResponsesRequest(ctx, req)
		require.NotNil(t, out)
		reasoning, ok := out.GetExtraParams()["reasoning"].(map[string]interface{})
		require.True(t, ok, "the passthrough reasoning object must survive")
		require.NotContains(t, reasoning, "effort", "a rejected reasoning_effort must not reach the merged body")
		require.Equal(t, "auto", reasoning["summary"])
	})

	t.Run("an effort-only object is dropped whole", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-5.1",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning:   &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("max")},
				ExtraParams: map[string]interface{}{"reasoning": map[string]interface{}{"effort": "max"}},
			},
		}
		out := ToOpenAIResponsesRequest(ctx, req)
		require.NotNil(t, out)
		require.NotContains(t, out.GetExtraParams(), "reasoning",
			"an object left with nothing to say must be dropped whole")
	})
}

// The Responses path applies the same root-union gate as chat (rootUnionParams in chat_test.go).
func TestToOpenAIResponsesRequest_RootSchemaComposition(t *testing.T) {
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		kept     bool
	}{
		{schemas.OpenAI, "gpt-4o-mini", false},
		{schemas.Azure, "gpt-4.1", false},
		{schemas.OpenAI, "o3", false},
		{schemas.OpenAI, "gpt-5-mini", true},
		{schemas.Azure, "gpt-5.2", true},
		{schemas.OpenAI, "gpt-5.4-mini", true},
		{schemas.OpenAI, "gpt-5.6-luna", true},
	} {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			params := rootUnionParams(t)
			result := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  new("fetch_report"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params},
				}}},
			})
			require.NotNil(t, result)
			require.Len(t, result.Tools, 1)
			requireRootUnion(t, result.Tools[0].ResponsesToolFunction.Parameters, tc.kept)
			require.Len(t, params.OneOf, 2, "the caller's schema must not be mutated")
		})
	}
}

// A row can rename the disabled label (none -> off) and still refuse to turn
// reasoning off. Normalization renames first, so the always-reasoning guard has to
// recognize the row's own disabled label, not just the literal "none" it replaced.
func TestToOpenAIResponsesRequest_AlwaysReasoningRejectsRenamedDisabledLabel(t *testing.T) {
	installCapabilityRecord(t, "luna-off", &schemas.ModelCapabilities{
		ReasoningEffortLevels:    []string{"low", "medium", "high"},
		ReasoningEffortRenames:   map[string]string{"none": "off"},
		SupportsReasoningDisable: schemas.Ptr(false),
		SupportsReasoning:        schemas.Ptr(true),
	})
	out := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "luna-off",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(schemas.ReasoningEffortNone)},
		},
	})
	if out == nil {
		t.Fatal("expected an OpenAI responses request")
	}
	if out.Reasoning == nil || out.Reasoning.Effort == nil {
		t.Fatal("expected a reasoning effort on the wire")
	}
	if got := *out.Reasoning.Effort; got == "off" {
		t.Fatalf("a model that cannot disable reasoning must not receive its disabled label, got %q", got)
	} else if got != "low" {
		t.Fatalf("expected the lowest active level, got %q", got)
	}
}

// The Responses route shares the chat guard's scope: an explicit active level that
// the row also uses as its none-rename target is the caller's own choice, so only a
// request that asked to disable reasoning gets the lowest active level.
func TestToOpenAIResponsesRequest_AlwaysReasoningKeepsExplicitActiveRungThatRenamesNone(t *testing.T) {
	installCapabilityRecord(t, "luna-low", &schemas.ModelCapabilities{
		ReasoningEffortLevels:    []string{"minimal", "low", "high"},
		ReasoningEffortRenames:   map[string]string{"none": "low"},
		SupportsReasoningDisable: schemas.Ptr(false),
		SupportsReasoning:        schemas.Ptr(true),
	})
	newReq := func(effort string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "luna-low",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(effort)},
			},
		}
	}

	out := ToOpenAIResponsesRequest(nil, newReq("low"))
	require.NotNil(t, out)
	require.NotNil(t, out.Reasoning)
	require.NotNil(t, out.Reasoning.Effort)
	require.Equal(t, "low", *out.Reasoning.Effort,
		"an explicit low is a published rung, not a disable request")

	disabled := ToOpenAIResponsesRequest(nil, newReq(schemas.ReasoningEffortNone))
	require.NotNil(t, disabled.Reasoning)
	require.NotNil(t, disabled.Reasoning.Effort)
	require.Equal(t, "minimal", *disabled.Reasoning.Effort,
		"a request to disable reasoning lands on this ladder's lowest active level, minimal")
}

// The Responses route shares the correction, so it must land on an active level too:
// a row renaming both none and minimal onto its disabled spelling turns the
// correction's own replacement into a disabled label unless it is clamped.
func TestToOpenAIResponsesRequest_AlwaysReasoningCorrectionNeverEmitsADisabledLabel(t *testing.T) {
	installCapabilityRecord(t, "luna-renamed-minimal", &schemas.ModelCapabilities{
		ReasoningEffortLevels:    []string{"low", "high"},
		ReasoningEffortRenames:   map[string]string{"none": "off", "minimal": "off"},
		SupportsReasoningDisable: schemas.Ptr(false),
		SupportsReasoning:        schemas.Ptr(true),
	})
	newReq := func() *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "luna-renamed-minimal",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{
				Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(schemas.ReasoningEffortNone)},
			},
		}
	}

	out := ToOpenAIResponsesRequest(nil, newReq())
	require.NotNil(t, out)
	require.NotNil(t, out.Reasoning)
	require.NotNil(t, out.Reasoning.Effort)
	require.Equal(t, "low", *out.Reasoning.Effort,
		"the correction must land on an active level, never the row's disabled spelling")

	budgetReq := newReq()
	budgetReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(0)}
	budgetOut := ToOpenAIResponsesRequest(nil, budgetReq)
	require.NotNil(t, budgetOut)
	require.NotNil(t, budgetOut.Reasoning)
	require.NotNil(t, budgetOut.Reasoning.Effort)
	require.Equal(t, "low", *budgetOut.Reasoning.Effort,
		"an inferred disable must land on an active level too")
}

// The Responses-side consequence of an inherited active default: the row allows
// sampling fields only while reasoning is off, so a request that omits effort keeps
// its temperature only when the inherited default really means "off". An inherited
// default naming an active level must strip it, as the base row alone did.
func TestToOpenAIResponsesRequest_InheritedActiveDefaultStripsSampling(t *testing.T) {
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		switch {
		case p == "acme" && m == "gpt-5.1":
			return &schemas.ModelCapabilities{
				ReasoningEffortRenames:   map[string]string{"none": "off"},
				SupportsReasoningDisable: schemas.Ptr(true),
			}
		case p == schemas.OpenAI && m == "gpt-5.1":
			return &schemas.ModelCapabilities{
				DefaultReasoningEffort: schemas.Ptr("deep"),
				ReasoningEffortRenames: map[string]string{"high": "deep"},
				ConditionallyUnsupportedFields: map[string]string{
					schemas.FieldTemperature: schemas.ConditionWhenEffortNone,
				},
			}
		}
		return nil
	})
	out := ToOpenAIResponsesRequest(customProviderContext(schemas.OpenAI), &schemas.BifrostResponsesRequest{
		Provider: "acme",
		Model:    "gpt-5.1",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ResponsesParameters{Temperature: schemas.Ptr(0.2)},
	})
	require.NotNil(t, out)
	require.Nil(t, out.Temperature, "a row that reasons strips the when_effort_none sampling field")
}

func flatAudioRequest(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("What is said here?")},
				{
					Type:        schemas.ResponsesInputMessageContentBlockTypeAudio,
					AudioURL:    schemas.Ptr("data:audio/pcm;base64,AAAA"),
					AudioFormat: &schemas.ResponsesInputAudioFormat{Type: "audio/pcm", SampleRate: schemas.Ptr(24000)},
				},
			}},
		}},
	}
}

// TestCheckResponsesInputMedia pins which targets accept the flat input_audio block: the datasheet
// decides when it says anything, otherwise only gpt-6.3-astra on OpenAI and Azure, and providers
// Bifrost has no knowledge of pass through.
func TestCheckResponsesInputMedia(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		record   *schemas.ModelCapabilities
		wantErr  bool
	}{
		{"openai astra", schemas.OpenAI, "gpt-6.3-astra", nil, false},
		{"openai dated astra snapshot", schemas.OpenAI, "gpt-6.3-astra-2026-05-18", nil, false},
		{"openai earlier model", schemas.OpenAI, "gpt-6.2-sol", nil, true},
		{"azure astra", schemas.Azure, "gpt-6.3-astra", nil, false},
		{"azure earlier model", schemas.Azure, "gpt-5.6", nil, true},
		{"unknown provider passes", schemas.VLLM, "my-audio-model", nil, false},
		{"datasheet turns a model on", schemas.OpenAI, "gpt-6.2-sol", &schemas.ModelCapabilities{SupportsResponsesAudioInput: new(true)}, false},
		{"datasheet turns a model off", schemas.OpenAI, "gpt-6.3-astra", &schemas.ModelCapabilities{SupportsResponsesAudioInput: new(false)}, true},
		{"datasheet turns an unknown provider off", schemas.VLLM, "my-text-model", &schemas.ModelCapabilities{SupportsResponsesAudioInput: new(false)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.record != nil {
				installCapabilityRecord(t, tc.model, tc.record)
			}
			err := checkResponsesInputMedia(ctx, flatAudioRequest(tc.provider, tc.model))
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			bifrostErr, ok := providerUtils.AsBifrostBadRequestError(err)
			require.True(t, ok, "the rejection must surface as a 400, not a conversion failure")
			require.NotNil(t, bifrostErr.StatusCode)
			assert.Equal(t, http.StatusBadRequest, *bifrostErr.StatusCode)
			assert.Contains(t, bifrostErr.Error.Message, tc.model)
			// OpenAI's own refusal of audio input carries these, and clients branch on them.
			require.NotNil(t, bifrostErr.Error.Code)
			assert.Equal(t, "invalid_value", *bifrostErr.Error.Code)
			assert.Equal(t, "input", bifrostErr.Error.Param)
		})
	}

	t.Run("nested input_audio and requests without audio are not gated", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-6.2-sol", Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type:  schemas.ResponsesInputMessageContentBlockTypeAudio,
				Audio: &schemas.ResponsesInputMessageContentBlockAudio{Format: "wav", Data: "UklGRg=="},
			}}},
		}}}
		require.NoError(t, checkResponsesInputMedia(ctx, req))
		req.Input[0].Content.ContentBlocks[0] = schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("hi")}
		require.NoError(t, checkResponsesInputMedia(ctx, req))
	})

	t.Run("flat audio in a function_call_output is gated too", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-6.2-sol", Input: []schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
					Type: schemas.ResponsesInputMessageContentBlockTypeAudio, FileID: schemas.Ptr("file-abc123"),
				}}},
			},
		}}}
		require.Error(t, checkResponsesInputMedia(ctx, req))
	})
}

// TestResponsesFlatInputAudioReachesTheWire drives the provider end to end: an astra request
// carries audio_url and the PCM format to OpenAI unchanged, and an earlier model is refused with
// a 400 before any upstream call.
func TestResponsesFlatInputAudioReachesTheWire(t *testing.T) {
	var hits atomic.Int32
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		body.Store(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.3-astra","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(server.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
	}, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bErr := provider.Responses(ctx, key, flatAudioRequest(schemas.OpenAI, "gpt-6.3-astra"))
	require.Nil(t, bErr)
	raw, _ := body.Load().([]byte)
	block := gjson.GetBytes(raw, "input.0.content.1")
	assert.Equal(t, "input_audio", block.Get("type").String())
	assert.Equal(t, "data:audio/pcm;base64,AAAA", block.Get("audio_url").String())
	assert.Equal(t, "audio/pcm", block.Get("format.type").String())
	assert.Equal(t, int64(24000), block.Get("format.sample_rate").Int())
	assert.False(t, block.Get("input_audio").Exists())

	before := hits.Load()
	_, bErr = provider.Responses(ctx, key, flatAudioRequest(schemas.OpenAI, "gpt-6.2-sol"))
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	assert.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
	assert.Equal(t, before, hits.Load(), "a refused request must not reach the upstream")
}

func TestIsMarkableResponsesInputBlockFlatAudio(t *testing.T) {
	flat := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeAudio, AudioURL: schemas.Ptr("data:audio/wav;base64,UklGRg==")}
	nested := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeAudio, Audio: &schemas.ResponsesInputMessageContentBlockAudio{Format: "wav", Data: "UklGRg=="}}
	assert.True(t, isMarkableResponsesInputBlock(flat, true))
	assert.False(t, isMarkableResponsesInputBlock(flat, false))
	assert.False(t, isMarkableResponsesInputBlock(nested, true))
}

// BenchmarkCheckResponsesInputMedia measures the gate on the common case: a request without
// flat audio pays only the scan of its input blocks.
func BenchmarkCheckResponsesInputMedia(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	input := make([]schemas.ResponsesMessage, 0, 20)
	for i := 0; i < 20; i++ {
		input = append(input, schemas.ResponsesMessage{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("hello")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("https://example.com/a.png")}},
			}},
		})
	}
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-6.2-sol", Input: input}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := checkResponsesInputMedia(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

// A stream reports the tools dropped for its model on the final chunk, as the unary response does.
func TestResponsesStreamReportsDroppedTools(t *testing.T) {
	server := completeSSEServer(t, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":"+
		strings.ReplaceAll(codeInterpreterResponse, "\n", "")+"}\n\n")
	defer server.Close()

	req := containerSessionsRequest4g()
	req.Params.Tools = []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeVideoRead, ResponsesToolVideoRead: &schemas.ResponsesToolVideoRead{Execution: schemas.Ptr("client")}}}
	stream, bifrostErr := newStreamTestProvider(server.URL).ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), req)
	require.Nil(t, bifrostErr)
	chunks := collectChunks(t, stream)
	require.NotEmpty(t, chunks)
	last := chunks[len(chunks)-1].BifrostResponsesStreamResponse
	require.NotNil(t, last)
	assert.Equal(t, []string{"video_read"}, last.ExtraFields.DroppedUnsupportedTools)
}

// TestVideoReadToolGate pins where the video_read tool is sent: the datasheet decides when it
// says anything; otherwise gpt-6.3-astra on OpenAI and Azure only. Everywhere else, Vertex
// included, the tool is dropped unless the row turns it on.
func TestVideoReadToolGate(t *testing.T) {
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		record   *schemas.ModelCapabilities
		want     bool
	}{
		{"openai astra", schemas.OpenAI, "gpt-6.3-astra", nil, true},
		{"openai earlier model", schemas.OpenAI, "gpt-6.2-sol", nil, false},
		{"azure astra", schemas.Azure, "gpt-6.3-astra", nil, true},
		{"vertex astra without a row", schemas.Vertex, "gpt-6.3-astra", nil, false},
		{"vertex astra with a row", schemas.Vertex, "gpt-6.3-astra", &schemas.ModelCapabilities{SupportsVideoRead: new(true)}, true},
		{"openai-compatible provider", schemas.Groq, "gpt-6.3-astra", nil, false},
		{"bedrock", schemas.Bedrock, "gpt-6.3-astra", nil, false},
		{"datasheet turns a model on", schemas.OpenAI, "gpt-6.2-sol", &schemas.ModelCapabilities{SupportsVideoRead: new(true)}, true},
		{"datasheet turns astra off", schemas.OpenAI, "gpt-6.3-astra", &schemas.ModelCapabilities{SupportsVideoRead: new(false)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.record != nil {
				installCapabilityRecord(t, tc.model, tc.record)
			}
			caps := schemas.ResolveModelCaps(tc.provider, tc.model)
			assert.Equal(t, tc.want, isOpenAISupportedToolType(schemas.ResponsesToolTypeVideoRead, tc.provider, caps))
		})
	}

	t.Run("a dropped video_read is reported and clears a tool_choice naming it", func(t *testing.T) {
		req := &OpenAIResponsesRequest{ResponsesParameters: schemas.ResponsesParameters{
			Tools:      []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeVideoRead, ResponsesToolVideoRead: &schemas.ResponsesToolVideoRead{Execution: schemas.Ptr("server")}}},
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: "video_read"}},
		}}
		dropped := req.filterUnsupportedTools(true, schemas.OpenAI, schemas.ResolveModelCaps(schemas.OpenAI, "gpt-6.2-sol"))
		assert.Equal(t, []string{"video_read"}, dropped)
		assert.Empty(t, req.Tools)
		assert.Nil(t, req.ToolChoice)
	})
}

func TestCheckResponsesInputMediaVideoReference(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := func(model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeVideoReference, Execution: schemas.Ptr("server"), FileID: schemas.Ptr("file-abc"),
			}}},
		}}}
	}
	require.NoError(t, checkResponsesInputMedia(ctx, req("gpt-6.3-astra")))
	err := checkResponsesInputMedia(ctx, req("gpt-6.2-sol"))
	require.Error(t, err)
	bifrostErr, ok := providerUtils.AsBifrostBadRequestError(err)
	require.True(t, ok)
	assert.Contains(t, bifrostErr.Error.Message, "input_video_reference")
	require.NotNil(t, bifrostErr.Error.Code)
	assert.Equal(t, "invalid_value", *bifrostErr.Error.Code)
	assert.Equal(t, "tools", bifrostErr.Error.Param, "OpenAI points a video refusal at the video tool")

	installCapabilityRecord(t, "gpt-6.3-astra", &schemas.ModelCapabilities{SupportsVideoRead: new(false)})
	require.Error(t, checkResponsesInputMedia(ctx, req("gpt-6.3-astra")), "a row turning video_read off rejects the reference too")
}

// TestVideoReferenceGateMatchesTheVideoReadToolGate pins that an input_video_reference is
// accepted exactly where the video_read tool is kept, for every standard provider with and without
// a datasheet row: a reference that passed while the tool was dropped would reach the upstream
// with no tool to read it.
func TestVideoReferenceGateMatchesTheVideoReadToolGate(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := func(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: provider, Model: model, Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeVideoReference, Execution: schemas.Ptr("server"), FileID: schemas.Ptr("file-abc"),
			}}},
		}}}
	}
	check := func(t *testing.T, row string) {
		for _, provider := range schemas.StandardProviders {
			for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-sol"} {
				toolKept := isOpenAISupportedToolType(schemas.ResponsesToolTypeVideoRead, provider, schemas.ResolveModelCaps(provider, model))
				err := checkResponsesInputMedia(ctx, req(provider, model))
				assert.Equal(t, toolKept, err == nil, "%s/%s (%s): video_read kept=%v but the reference error is %v", provider, model, row, toolKept, err)
			}
		}
	}
	t.Run("no row", func(t *testing.T) { check(t, "no row") })
	t.Run("row on", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6.2-sol", &schemas.ModelCapabilities{SupportsVideoRead: new(true)})
		check(t, "row on")
	})
	t.Run("row off", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6.3-astra", &schemas.ModelCapabilities{SupportsVideoRead: new(false)})
		check(t, "row off")
	})
}

// TestResponsesVideoReadReachesTheWire drives the provider end to end for a client-run
// video_read turn: the tool, the reference and the replayed call/output items reach OpenAI as
// the caller sent them, and the same request on an earlier model loses the tool (reported in
// the dropped-tools list) and is refused for the reference.
func TestResponsesVideoReadReachesTheWire(t *testing.T) {
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body.Store(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.3-astra","output":[{"type":"video_read_call","id":"vr_2","call_id":"call_2","execution":"client","status":"completed","video_id":"vid_1","start_seconds":4,"end_seconds":8,"modalities":["frames"]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(server.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
	}, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}

	const input = `[
		{"role":"user","content":[{"type":"input_text","text":"What happens in this clip?"},{"type":"input_video_reference","execution":"client","video_id":"vid_1"}]},
		{"type":"video_read_call","id":"vr_1","call_id":"call_1","execution":"client","status":"completed","video_id":"vid_1","start_seconds":0,"end_seconds":4,"modalities":["frames"]},
		{"type":"video_read_call_output","call_id":"call_1","execution":"client","status":"completed","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,AAAA"}]}}
	]`
	build := func(model string) *schemas.BifrostResponsesRequest {
		var messages []schemas.ResponsesMessage
		require.NoError(t, json.Unmarshal([]byte(input), &messages))
		return &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: messages, Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeVideoRead, ResponsesToolVideoRead: &schemas.ResponsesToolVideoRead{Execution: schemas.Ptr("client")}}},
		}}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bErr := provider.Responses(ctx, key, build("gpt-6.3-astra"))
	require.Nil(t, bErr)
	raw, _ := body.Load().([]byte)
	assert.JSONEq(t, `[{"type":"video_read","execution":"client"}]`, gjson.GetBytes(raw, "tools").Raw)
	assert.JSONEq(t, `{"type":"input_video_reference","execution":"client","video_id":"vid_1"}`, gjson.GetBytes(raw, "input.0.content.1").Raw)
	var sent []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(raw, "input").Raw), &sent))
	var want []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(input), &want))
	require.Len(t, sent, 3)
	assert.JSONEq(t, string(want[1]), string(sent[1]))
	assert.JSONEq(t, string(want[2]), string(sent[2]))
	require.Len(t, resp.Output, 1)
	out, err := json.Marshal(resp.Output[0])
	require.NoError(t, err)
	assert.Equal(t, "video_read_call", gjson.GetBytes(out, "type").String())
	assert.Equal(t, 8.0, gjson.GetBytes(out, "end_seconds").Float())

	// The same turn on an earlier model: the reference is refused with a 400.
	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bErr = provider.Responses(ctx, key, build("gpt-6.2-sol"))
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	assert.Equal(t, http.StatusBadRequest, *bErr.StatusCode)

	// Without the reference, the tool alone is dropped and reported.
	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	toolOnly := build("gpt-6.2-sol")
	toolOnly.Input = toolOnly.Input[:1]
	toolOnly.Input[0].Content.ContentBlocks = toolOnly.Input[0].Content.ContentBlocks[:1]
	resp, bErr = provider.Responses(ctx, key, toolOnly)
	require.Nil(t, bErr)
	raw, _ = body.Load().([]byte)
	assert.False(t, gjson.GetBytes(raw, "tools").Exists() && len(gjson.GetBytes(raw, "tools").Array()) > 0, "video_read must not reach an earlier model")
	assert.Equal(t, []string{"video_read"}, resp.ExtraFields.DroppedUnsupportedTools, "the drop reaches the response, which sets x-bifrost-dropped-unsupported-tools")
}

// TestResponsesPersistentReasoningReachesTheWire drives the provider end to end: on
// gpt-6.3-astra the persistent block and the clock tool reach OpenAI with no reasoning.effort key
// at all (OpenAI requires it unset), and replayed run items pass unchanged; on an earlier model
// both are dropped and reported, so the request runs as ordinary reasoning.
func TestResponsesPersistentReasoningReachesTheWire(t *testing.T) {
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body.Store(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"incomplete","incomplete_details":{"reason":"reasoning_deadline_exceeded"},"model":"gpt-6.3-astra","output":[{"type":"reasoning_deadline","id":"rd_2","deadline":"2026-12-16T12:00:00Z","reason":"turn_start"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(server.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
	}, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}

	const input = `[
		{"role":"user","content":"Keep refining the plan until it is done."},
		{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-16T12:00:00Z","reason":"activated"},
		{"type":"clock_call","id":"cc_1","call_id":"call_9"},
		{"type":"clock_call_output","id":"cco_1","call_id":"call_9","output":"2026-12-15T13:00:01Z"},
		{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}
	]`
	build := func(model string) *schemas.BifrostResponsesRequest {
		var messages []schemas.ResponsesMessage
		require.NoError(t, json.Unmarshal([]byte(input), &messages))
		return &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: messages, Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Experimental: &schemas.ResponsesReasoningExperimental{
				Persistent: &schemas.ResponsesReasoningPersistent{Deadline: schemas.Ptr("24h")},
			}},
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeClock}},
		}}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bErr := provider.Responses(ctx, key, build("gpt-6.3-astra"))
	require.Nil(t, bErr)
	raw, _ := body.Load().([]byte)
	assert.Equal(t, "24h", gjson.GetBytes(raw, "reasoning.experimental.persistent.deadline").String())
	assert.False(t, gjson.GetBytes(raw, "reasoning.effort").Exists(), "reasoning.effort must be absent, not null: %s", gjson.GetBytes(raw, "reasoning").Raw)
	assert.JSONEq(t, `[{"type":"clock"}]`, gjson.GetBytes(raw, "tools").Raw)
	var sent, want []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(raw, "input").Raw), &sent))
	require.NoError(t, json.Unmarshal([]byte(input), &want))
	require.Len(t, sent, len(want))
	for i := 1; i < len(want); i++ {
		assert.JSONEq(t, string(want[i]), string(sent[i]))
	}
	require.NotNil(t, resp.IncompleteDetails)
	assert.Equal(t, schemas.ResponsesResponseIncompleteReasonReasoningDeadlineExceeded, resp.IncompleteDetails.Reason)
	require.Len(t, resp.Output, 1)
	assert.True(t, resp.Output[0].IsVerbatimItem())
	assert.Empty(t, resp.ExtraFields.DroppedCompatPluginParams)

	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bErr = provider.Responses(ctx, key, build("gpt-6.2-sol"))
	require.Nil(t, bErr)
	raw, _ = body.Load().([]byte)
	assert.False(t, gjson.GetBytes(raw, "reasoning.experimental").Exists())
	assert.False(t, gjson.GetBytes(raw, "tools").Exists() && len(gjson.GetBytes(raw, "tools").Array()) > 0)
	assert.Equal(t, []string{"reasoning.experimental"}, resp.ExtraFields.DroppedCompatPluginParams)
	assert.Equal(t, []string{"clock"}, resp.ExtraFields.DroppedUnsupportedTools)
	// The configuration_update item carried only persistent reasoning, so it goes with it, and
	// nothing else in the input changes.
	assert.NotContains(t, gjson.GetBytes(raw, "input").Raw, "experimental", "the input still carries persistent reasoning")
	assert.Len(t, gjson.GetBytes(raw, "input").Array(), 4)
}

// TestConfigurationUpdateLosesPersistentReasoningWhereUnsupported pins that a configuration_update
// item sent to a model without persistent reasoning keeps every other setting, including a
// repeated reasoning key, but no experimental block; an item left with nothing else is dropped, and
// on gpt-6.3-astra the item is sent as is. The drop is reported once.
func TestConfigurationUpdateLosesPersistentReasoningWhereUnsupported(t *testing.T) {
	const input = `[
		{"role":"user","content":"Plan it."},
		{"type":"configuration_update","reasoning":{"effort":"high","experimental":{"persistent":{"deadline":"24h"}}},"reasoning":{"experimental":{"persistent":{"deadline":"1h"}},"summary":"auto"}},
		{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}},
		{"type":"configuration_update","reasoning":{"experim\u0065ntal":{"persistent":{"deadline":"24h"}}}}
	]`
	build := func(model string) *schemas.BifrostResponsesRequest {
		var messages []schemas.ResponsesMessage
		require.NoError(t, json.Unmarshal([]byte(input), &messages))
		return &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: messages}
	}
	sentInput := func(req *OpenAIResponsesRequest) string {
		raw, err := req.MarshalJSON()
		require.NoError(t, err)
		return gjson.GetBytes(raw, "input").Raw
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	sent := sentInput(ToOpenAIResponsesRequest(ctx, build("gpt-6.2-sol")))
	assert.JSONEq(t, `[
		{"role":"user","content":"Plan it."},
		{"type":"configuration_update","reasoning":{"effort":"high"},"reasoning":{"summary":"auto"}}
	]`, sent)
	assert.NotContains(t, sent, "experimental")
	dropped, _ := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
	assert.Equal(t, []string{"reasoning.experimental"}, dropped)

	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	assert.Equal(t, 3, strings.Count(sentInput(ToOpenAIResponsesRequest(ctx, build("gpt-6.3-astra"))), `"type":"configuration_update"`))
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyCompatDroppedParams))

	// A provider that takes no configuration_update items drops them all, and still reports the
	// persistent reasoning they carried.
	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	mantle := build("openai.gpt-6.2-sol")
	mantle.Provider = schemas.BedrockMantle
	assert.NotContains(t, sentInput(ToOpenAIResponsesRequest(ctx, mantle)), "configuration_update")
	dropped, _ = ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
	assert.Equal(t, []string{"reasoning.experimental"}, dropped)
}

// TestOpenAIResponsesRequestKeepsEffortBesidePersistent pins that only an unset effort is removed:
// a caller who sets one with persistent reasoning gets it sent, and OpenAI answers for the clash.
func TestOpenAIResponsesRequestKeepsEffortBesidePersistent(t *testing.T) {
	persistent := &schemas.ResponsesReasoningExperimental{Persistent: &schemas.ResponsesReasoningPersistent{Deadline: schemas.Ptr("24h")}}
	req := &OpenAIResponsesRequest{Model: "gpt-6.3-astra", ResponsesParameters: schemas.ResponsesParameters{
		Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high"), Experimental: persistent},
	}}
	raw, err := req.MarshalJSON()
	require.NoError(t, err)
	assert.Equal(t, "high", gjson.GetBytes(raw, "reasoning.effort").String())

	// Without persistent reasoning an unset effort keeps today's encoding.
	req.Reasoning = &schemas.ResponsesParametersReasoning{Summary: schemas.Ptr("auto")}
	raw, err = req.MarshalJSON()
	require.NoError(t, err)
	assert.Equal(t, gjson.Null, gjson.GetBytes(raw, "reasoning.effort").Type)
	assert.True(t, gjson.GetBytes(raw, "reasoning.effort").Exists())

	// A reasoning.max_tokens budget is not turned into an effort beside persistent reasoning,
	// since OpenAI rejects one there; without persistent reasoning it still is.
	budget := func(model string) []byte {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		out := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: model, Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Plan it.")},
		}}, Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{MaxTokens: schemas.Ptr(4000), Experimental: persistent},
		}})
		raw, err := out.MarshalJSON()
		require.NoError(t, err)
		return raw
	}
	raw = budget("gpt-6.3-astra")
	assert.False(t, gjson.GetBytes(raw, "reasoning.effort").Exists(), "no effort beside persistent reasoning: %s", gjson.GetBytes(raw, "reasoning").Raw)
	assert.False(t, gjson.GetBytes(raw, "reasoning.max_tokens").Exists())
	assert.True(t, gjson.GetBytes(raw, "reasoning.experimental").Exists())
	raw = budget("gpt-6.2-sol")
	assert.NotEmpty(t, gjson.GetBytes(raw, "reasoning.effort").String())
	assert.False(t, gjson.GetBytes(raw, "reasoning.experimental").Exists())
}

func TestVertexMusePublisherModel(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, tc := range []struct {
		provider    schemas.ModelProvider
		model, want string
	}{
		{schemas.Vertex, "meta/muse-ember-1.1", "muse-ember-1.1"},
		{schemas.Vertex, "muse-ember-1.1", "muse-ember-1.1"},
		{schemas.Vertex, "meta/llama-4", "meta/llama-4"},
		{schemas.Vertex, "mistral-small-2503", "mistral-small-2503"},
		{schemas.Vertex, "xai/grok-4.20-non-reasoning", "xai/grok-4.20-non-reasoning"},
		{schemas.OpenRouter, "meta/muse-ember-1.1", "meta/muse-ember-1.1"},
		{schemas.OpenAI, "meta/muse-ember-1.1", "meta/muse-ember-1.1"},
	} {
		req := &schemas.BifrostResponsesRequest{Provider: tc.provider, Model: tc.model, Input: []schemas.ResponsesMessage{}}
		got := ToOpenAIResponsesRequest(ctx, req)
		require.NotNil(t, got)
		assert.Equal(t, tc.want, got.Model, "%s/%s", tc.provider, tc.model)
		assert.Equal(t, tc.model, req.Model)
	}
}

func BenchmarkVertexMusePublisherModel(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, model := range []string{"muse-ember-1.1", "meta/muse-ember-1.1"} {
		b.Run(model, func(b *testing.B) {
			req := &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model, Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}}}
			for b.Loop() {
				ToOpenAIResponsesRequest(ctx, req)
			}
		})
	}
}
