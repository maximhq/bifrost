package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// Bedrock repeats a streamed signature in the completed item's encrypted_content.
// It is the same signed thinking block, not another redacted thinking block.
func TestAnthropicStreamEgress_SignatureReplay(t *testing.T) {
	for _, tc := range []struct {
		name         string
		payload      string
		wantRedacted int
	}{
		{"same signature", "signed-thinking", 0},
		{"distinct encrypted payload", "opaque-reasoning", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []*schemas.BifrostResponsesStreamResponse{reasoningAddedFrame("", "")}
			frames = append(frames, &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
				OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), Delta: schemas.Ptr("Read the file."),
			})
			for _, part := range []string{"signed-", "thinking"} {
				frames = append(frames, &schemas.BifrostResponsesStreamResponse{
					Type:        schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
					OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), Signature: schemas.Ptr(part),
				})
			}
			frames = append(frames, &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0),
				Item: &schemas.ResponsesMessage{
					ID: schemas.Ptr("rs_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "Read the file."}},
						EncryptedContent: schemas.Ptr(tc.payload),
					},
				},
			})
			for _, frame := range frames {
				frame.ExtraFields.Provider = schemas.Bedrock
			}
			redacted, thinking, signature := 0, "", ""
			for _, event := range driveAnthropicEgress(t, frames) {
				if event.ContentBlock != nil && event.ContentBlock.Type == AnthropicContentBlockTypeRedactedThinking {
					redacted++
				}
				if event.Delta != nil {
					if event.Delta.Thinking != nil {
						thinking += *event.Delta.Thinking
					}
					if event.Delta.Signature != nil {
						signature += *event.Delta.Signature
					}
				}
			}
			if thinking != "Read the file." || signature != "signed-thinking" {
				t.Fatalf("thinking/signature changed: %q / %q", thinking, signature)
			}
			if redacted != tc.wantRedacted {
				t.Fatalf("got %d redacted blocks, want %d: streamed signature must not be replayed twice", redacted, tc.wantRedacted)
			}
		})
	}
}

// claudeThinkingReplayShapes are the forms a Claude thinking item comes back in from
// Responses clients: the stored histories of every earlier release (content only), the
// clients that rebuild items from summary and encrypted_content (Codex, LangChain
// streaming, the AI SDK), pass-through clients (every field), and the clients that keep
// content text but not its signature beside encrypted_content (Codex, pydantic-ai).
func claudeThinkingReplayShapes(text, signature string) map[string]schemas.ResponsesMessage {
	label := new(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature))
	summary := []schemas.ResponsesReasoningSummary{}
	if text != "" {
		summary = []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: text}}
	}
	content := func(signature *string) *schemas.ResponsesMessageContent {
		return &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new(text), Signature: signature},
		}}
	}
	item := func(content *schemas.ResponsesMessageContent, reasoning *schemas.ResponsesReasoning) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning), Content: content, ResponsesReasoning: reasoning}
	}
	return map[string]schemas.ResponsesMessage{
		"content only":                               item(content(new(signature)), &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}),
		"summary and encrypted_content":              item(nil, &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}),
		"every field":                                item(content(new(signature)), &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}),
		"unsigned content beside encrypted_content":  item(content(nil), &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}),
		"unsigned content, empty summary, encrypted": item(content(nil), &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: label}),
	}
}

// Each replay shape reaches Claude as the one signed thinking block it came from.
func TestToAnthropicResponsesRequest_ReplaysEveryClaudeThinkingShape(t *testing.T) {
	for _, text := range []string{"plan", ""} {
		for name, item := range claudeThinkingReplayShapes(text, "sig-a") {
			t.Run(name+"/text="+text, func(t *testing.T) {
				wire, err := json.Marshal(item)
				require.NoError(t, err)
				var echoed schemas.ResponsesMessage
				require.NoError(t, json.Unmarshal(wire, &echoed))
				out, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(nil, schemas.NoDeadline), &schemas.BifrostResponsesRequest{
					Model: "claude-sonnet-5-5",
					Input: []schemas.ResponsesMessage{echoed, functionCallItem()},
				})
				require.NoError(t, err)
				var thinking []AnthropicContentBlock
				for _, msg := range out.Messages {
					for _, block := range msg.Content.ContentBlocks {
						if block.Type == AnthropicContentBlockTypeThinking || block.Type == AnthropicContentBlockTypeRedactedThinking {
							thinking = append(thinking, block)
						}
					}
				}
				require.Len(t, thinking, 1, "%+v", thinking)
				require.Equal(t, AnthropicContentBlockTypeThinking, thinking[0].Type)
				require.NotNil(t, thinking[0].Signature)
				require.Equal(t, "sig-a", *thinking[0].Signature)
				require.NotNil(t, thinking[0].Thinking)
				require.Equal(t, text, *thinking[0].Thinking)
			})
		}
	}
}
