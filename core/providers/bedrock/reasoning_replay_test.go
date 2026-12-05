package bedrock

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Bedrock Converse requires reasoningContent.reasoningText.text on every reasoning
// block. Replaying reasoning history to Anthropic-on-Bedrock over the Responses
// path returns, once per prior assistant turn:
//
//	N validation errors detected: Value at 'messages.2.member.content.1.member.
//	reasoningContent.reasoningText.text' failed to satisfy constraint:
//	Member must not be null
//
// The tests below pin the invariant that prevents it. They are deliberately
// written against the serialised wire form as well as the struct, because
// BedrockReasoningContentText.Text is `*string json:"text,omitempty"` -- a nil
// Text does not serialise as `"text":null`, it vanishes from the request
// entirely, which is what made this defect invisible to every struct-level check.

// reasoningTextInvariant asserts the one rule that matters: no block leaves this
// converter without a Text. Run over every case's output, not just the ones the
// case author thought to check.
func reasoningTextInvariant(t *testing.T, blocks []BedrockContentBlock) {
	t.Helper()
	for i, block := range blocks {
		require.NotNil(t, block.ReasoningContent, "block %d: nil ReasoningContent", i)
		require.NotNil(t, block.ReasoningContent.ReasoningText, "block %d: nil ReasoningText", i)
		require.NotNil(t, block.ReasoningContent.ReasoningText.Text,
			"block %d: nil Text -- Bedrock rejects this with \"reasoningContent.reasoningText.text ... Member must not be null\"", i)
	}
}

func reasoningTextBlock(text string, signature *string) schemas.ResponsesMessageContentBlock {
	block := schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesOutputMessageContentTypeReasoning,
		Text: &text,
	}
	block.Signature = signature
	return block
}

func TestConvertBifrostReasoningToBedrockReasoning(t *testing.T) {
	signature := "EqQBCgIYAhIM...fixture"

	tests := []struct {
		name           string
		msg            *schemas.ResponsesMessage
		wantBlocks     int
		wantTexts      []string
		wantSignatures []*string
	}{
		{
			// The defect. This is exactly what the STREAMING ingress path emits
			// (responses.go, output_item.added: Summary is a non-nil empty slice and
			// EncryptedContent carries the Bedrock reasoning signature), so a client
			// replaying what Bifrost itself streamed lands here.
			name: "streaming shape: empty summary plus encrypted content",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: &signature,
				},
			},
			wantBlocks:     1,
			wantTexts:      []string{""},
			wantSignatures: []*string{&signature},
		},
		{
			// Non-nil but empty ContentBlocks must not shadow the encrypted payload.
			// The `else if` on Content made this drop the item entirely; the sibling
			// invoke path guards it with emittedFromContentBlocks (invoke.go).
			name: "empty content blocks slice does not shadow encrypted content",
			msg: &schemas.ResponsesMessage{
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{}},
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: &signature,
				},
			},
			wantBlocks:     1,
			wantTexts:      []string{""},
			wantSignatures: []*string{&signature},
		},
		{
			// Content blocks present but none of them reasoning: the summary is the
			// only reasoning data available and must not be lost.
			name: "content blocks without a reasoning block falls back to summary",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("not reasoning")},
				}},
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{{Text: "thinking about it"}},
				},
			},
			wantBlocks:     1,
			wantTexts:      []string{"thinking about it"},
			wantSignatures: []*string{nil},
		},
		{
			// Branch A baseline -- the NON-streaming ingress shape. Bedrock returns
			// reasoning here as content blocks with a per-block signature, which is
			// why replaying a non-streamed turn has always worked.
			name: "content block with text and signature",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					reasoningTextBlock("step by step", &signature),
				}},
			},
			wantBlocks:     1,
			wantTexts:      []string{"step by step"},
			wantSignatures: []*string{&signature},
		},
		{
			name: "content block with empty text keeps its signature",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					reasoningTextBlock("", &signature),
				}},
			},
			wantBlocks:     1,
			wantTexts:      []string{""},
			wantSignatures: []*string{&signature},
		},
		{
			// What the STREAMING path now closes a reasoning block with
			// (responses.go, output_item.done): the accumulated summary text plus the
			// signature that signs it. The signature has to land on the block, or the
			// replayed turn reaches Converse unsigned.
			name: "streaming shape: summary text plus encrypted content",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{{Text: "First I check the docs."}},
					EncryptedContent: &signature,
				},
			},
			wantBlocks:     1,
			wantTexts:      []string{"First I check the docs."},
			wantSignatures: []*string{&signature},
		},
		{
			name: "summary only",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{{Text: "first"}, {Text: "second"}},
				},
			},
			wantBlocks:     2,
			wantTexts:      []string{"first", "second"},
			wantSignatures: []*string{nil, nil},
		},
		{
			// An empty signature is not a signature. Echoing signature:"" back 400s
			// with "This model doesn't support the ... signature field" (see
			// reasoningSignatureForBedrock), so emitting nothing is correct.
			name: "empty encrypted content string emits nothing",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: schemas.Ptr(""),
				},
			},
			wantBlocks: 0,
		},
		{
			name:       "no reasoning and no content",
			msg:        &schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning)},
			wantBlocks: 0,
		},
		{
			name: "multiple content blocks preserve order",
			msg: &schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					reasoningTextBlock("one", nil),
					reasoningTextBlock("two", &signature),
				}},
			},
			wantBlocks:     2,
			wantTexts:      []string{"one", "two"},
			wantSignatures: []*string{nil, &signature},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			blocks := convertBifrostReasoningToBedrockReasoning(tc.msg, schemas.BedrockReasoningShapeText, false, false)

			require.Len(t, blocks, tc.wantBlocks)
			reasoningTextInvariant(t, blocks)

			for i := range tc.wantTexts {
				require.Equal(t, tc.wantTexts[i], *blocks[i].ReasoningContent.ReasoningText.Text,
					"block %d text", i)
			}
			for i := range tc.wantSignatures {
				got := blocks[i].ReasoningContent.ReasoningText.Signature
				if tc.wantSignatures[i] == nil {
					require.Nil(t, got, "block %d expected no signature", i)
					continue
				}
				require.NotNil(t, got, "block %d expected a signature", i)
				require.Equal(t, *tc.wantSignatures[i], *got, "block %d signature", i)
			}
		})
	}
}

// TestConvertBifrostReasoningToBedrockReasoningEncryptedContent checks that
// encrypted replay data survives translation into the Bedrock signature field with
// the text present as an explicit empty string.
//
// `text` is omitempty: a nil pointer leaves the key out of the serialised request,
// and Converse rejects that block with "reasoningContent.reasoningText.text ...
// Member must not be null". The signature alone is not a complete block.
func TestConvertBifrostReasoningToBedrockReasoningEncryptedContent(t *testing.T) {
	encryptedContent := "EqQBCgIYAhIM...fixture"
	message := &schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{},
			EncryptedContent: &encryptedContent,
		},
	}

	blocks := convertBifrostReasoningToBedrockReasoning(message, schemas.BedrockReasoningShapeText, false, false)
	require.Len(t, blocks, 1)
	require.NotNil(t, blocks[0].ReasoningContent)
	require.NotNil(t, blocks[0].ReasoningContent.ReasoningText)
	require.NotNil(t, blocks[0].ReasoningContent.ReasoningText.Text)
	require.Equal(t, encryptedContent, *blocks[0].ReasoningContent.ReasoningText.Signature)
}

// TestConvertBifrostReasoningToBedrockReasoningTextAlwaysSerialized is the
// assertion that maps one-to-one onto the upstream error message.
//
// A struct-level `Text != nil` check is not sufficient evidence here: omitempty is
// the mechanism that made this defect invisible. Only marshalling proves the key
// reaches the wire.
func TestConvertBifrostReasoningToBedrockReasoningTextAlwaysSerialized(t *testing.T) {
	signature := "EqQBCgIYAhIM...fixture"
	blocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{},
			EncryptedContent: &signature,
		},
	}, schemas.BedrockReasoningShapeText, false, false)
	require.Len(t, blocks, 1)

	raw, err := sonic.Marshal(blocks[0])
	require.NoError(t, err)

	text := gjson.GetBytes(raw, "reasoningContent.reasoningText.text")
	require.True(t, text.Exists(),
		"reasoningContent.reasoningText.text missing from the serialised block; Bedrock rejects this. got: %s", raw)
	require.Equal(t, gjson.String, text.Type, "text must serialise as a string, got: %s", raw)
	require.True(t, gjson.GetBytes(raw, "reasoningContent.reasoningText.signature").Exists(),
		"signature must survive alongside the text, got: %s", raw)
}

// TestStreamingReasoningReplaySerialisesForBedrock drives the full request
// conversion, not just the reasoning helper, so it fails the same way a live
// request does.
//
// The input is the assistant turn a STREAMING client replays: Bifrost's streaming
// ingress emits a reasoning item with an empty summary and the signature in
// encrypted_content, and a faithful client sends that straight back on the next
// turn. Every prior assistant turn contributes one block, which is why the live
// error count scales 1:1 with conversation depth -- so this asserts across three
// replayed turns rather than one.
func TestStreamingReasoningReplaySerialisesForBedrock(t *testing.T) {
	signature := "EqQBCgIYAhIM...fixture"

	var input []schemas.ResponsesMessage
	input = append(input, schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Start.")},
	})
	for i := 0; i < 3; i++ {
		input = append(input,
			schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: &signature,
				},
			},
			schemas.ResponsesMessage{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Answer.")},
			},
			schemas.ResponsesMessage{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Continue.")},
			},
		)
	}

	messages, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), "anthropic.claude-sonnet-4-5-20250929-v1:0", input, false)
	require.NoError(t, err)

	raw, err := sonic.Marshal(messages)
	require.NoError(t, err)

	reasoningBlocks := gjson.GetBytes(raw, `#.content.#(reasoningContent)#`)
	require.True(t, reasoningBlocks.Exists(), "no reasoning survived the conversion: %s", raw)

	var seen int
	gjson.GetBytes(raw, "#.content").ForEach(func(_, content gjson.Result) bool {
		content.ForEach(func(_, block gjson.Result) bool {
			reasoning := block.Get("reasoningContent.reasoningText")
			if !reasoning.Exists() {
				return true
			}
			seen++
			require.True(t, reasoning.Get("text").Exists(),
				"replayed reasoning block %d serialised without a text key -- this is the live 400: %s", seen, reasoning.Raw)
			return true
		})
		return true
	})
	require.Equal(t, 3, seen, "expected one reasoning block per replayed assistant turn, got %d: %s", seen, raw)
}

// ---- redactedContent: the OpenAI/xAI reasoning shape on Converse ----
//
// Verified against bedrock-runtime us-east-1. gpt-5.6-* and grok-4.6 return
// reasoningContent.redactedContent, one opaque blob delivered whole in a single
// contentBlockDelta. They reject reasoningContent.reasoningText in EVERY form --
// empty text, prose text, with or without a signature -- with an opaque
// "The system encountered an unexpected error during processing." 500. Anthropic
// (through 4.8 adaptive thinking) and DeepSeek R1 are the other way round, and
// answer a redactedContent replay with a 400. Replaying the matching shape
// verbatim is the only thing either family accepts.

func TestConverseReasoningShapeFamilyFallback(t *testing.T) {
	tests := []struct {
		model string
		want  schemas.BedrockReasoningShape
	}{
		{"openai.gpt-5.6-luna", schemas.BedrockReasoningShapeRedacted},
		{"us.openai.gpt-5.6-sol", schemas.BedrockReasoningShapeRedacted},
		{"xai.grok-4.6", schemas.BedrockReasoningShapeRedacted},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", schemas.BedrockReasoningShapeText},
		{"us.anthropic.claude-opus-4-8", schemas.BedrockReasoningShapeText},
		{"us.deepseek.r1-v1:0", schemas.BedrockReasoningShapeText},
		{"us.amazon.nova-premier-v1:0", schemas.BedrockReasoningShapeText},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			require.Equal(t, tc.want, converseReasoningShape(tc.model))
		})
	}
}

func TestConverseReasoningShapeDatasheetWinsOverFamily(t *testing.T) {
	const model = "openai.gpt-5.6-luna"

	t.Run("row overrides the family fallback", func(t *testing.T) {
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			BedrockReasoningShape: schemas.BedrockReasoningShapeText,
		})
		require.Equal(t, schemas.BedrockReasoningShapeText, converseReasoningShape(model))
	})

	t.Run("unrecognised value falls back to the family", func(t *testing.T) {
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			BedrockReasoningShape: schemas.BedrockReasoningShape("something_new"),
		})
		require.Equal(t, schemas.BedrockReasoningShapeRedacted, converseReasoningShape(model))
	})

	t.Run("empty row falls back to the family", func(t *testing.T) {
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{})
		require.Equal(t, schemas.BedrockReasoningShapeRedacted, converseReasoningShape(model))
	})
}

// A Grok alias resolves through capModel before reaching the converters, so the
// shape must follow the canonical name and not the opaque id the client sent.
func TestConverseReasoningShapeFollowsCanonicalModel(t *testing.T) {
	require.Equal(t, schemas.BedrockReasoningShapeRedacted, converseReasoningShape("grok-4.6"),
		"canonical Grok must pick the redacted shape")
	require.Equal(t, schemas.BedrockReasoningShapeText, converseReasoningShape("3dnkdwuaalc7"),
		"an unresolved opaque id carries no family and must not be guessed as redacted")
}

func TestConverseRequiresSignedReasoningFamilyFallback(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"global.anthropic.claude-sonnet-4-6", true},
		{"us.anthropic.claude-opus-4-8", true},
		{"anthropic.claude-3-5-sonnet-20240620-v1:0", true},
		{"amazon.nova-pro-v1:0", false},
		{"minimax.minimax-m2", false},
		{"us.deepseek.r1-v1:0", false},
		// Grok's signature carries the encrypted reasoning; OpenAI accepts unsigned text.
		{"us.xai.grok-4.6", true},
		{"global.xai.grok-4.7", true},
		{"us.openai.gpt-5.6-luna", false},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			require.Equal(t, tc.want, converseRequiresSignedReasoning(tc.model))
		})
	}
}

func TestConverseRequiresSignedReasoningDatasheetWinsOverFamily(t *testing.T) {
	t.Run("row can turn it off for a claude id", func(t *testing.T) {
		const model = "global.anthropic.claude-sonnet-4-6"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{BedrockRequiresSignedReasoning: schemas.Ptr(false)})
		require.False(t, converseRequiresSignedReasoning(model))
	})
	t.Run("row can turn it on for a nova id", func(t *testing.T) {
		const model = "amazon.nova-pro-v1:0"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{BedrockRequiresSignedReasoning: schemas.Ptr(true)})
		require.True(t, converseRequiresSignedReasoning(model))
	})
	t.Run("empty row falls back to the family", func(t *testing.T) {
		const model = "global.anthropic.claude-sonnet-4-6"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{})
		require.True(t, converseRequiresSignedReasoning(model))
	})
}

func TestConvertBifrostReasoningToBedrockReasoningRedactedShape(t *testing.T) {
	blob := "cnNuXzVaVnJpZjRKMGJYSXFtV2RsZWRqN1FJRmVGZWdz"

	t.Run("blob round-trips as redactedContent", func(t *testing.T) {
		blocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{},
				EncryptedContent: &blob,
			},
		}, schemas.BedrockReasoningShapeRedacted, false, false)

		require.Len(t, blocks, 1)
		require.NotNil(t, blocks[0].ReasoningContent)
		require.NotNil(t, blocks[0].ReasoningContent.RedactedContent)
		require.Equal(t, blob, *blocks[0].ReasoningContent.RedactedContent)
		require.Nil(t, blocks[0].ReasoningContent.ReasoningText)

		// Wire level: the struct check above passes even if reasoningText leaks
		// back in as an empty object, and that is what earns the 500.
		raw, err := sonic.Marshal(blocks[0])
		require.NoError(t, err)
		require.Equal(t, blob, gjson.GetBytes(raw, "reasoningContent.redactedContent").String())
		require.False(t, gjson.GetBytes(raw, "reasoningContent.reasoningText").Exists(),
			"reasoningText must never accompany a redacted-shape block")
	})

	t.Run("reasoning text is dropped rather than sent as reasoningText", func(t *testing.T) {
		// Exactly the payload that reproduced the 500: an empty, unsigned thinking
		// block replayed by a client that received a dropped redacted blob.
		blocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("", nil)},
			},
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{},
			},
		}, schemas.BedrockReasoningShapeRedacted, false, false)

		require.Empty(t, blocks, "an unreplayable block must be dropped, not reshaped")
	})

	t.Run("a token that is not a Converse blob is dropped, not sent", func(t *testing.T) {
		// Pair A2 of the provider-switch harness: Mantle mints the bare token Bedrock
		// would have base64-wrapped. redactedContent is a blob, so Bedrock answered
		// 400 SerializationException with an empty message, which no reasoning fail-soft
		// can recognise, and the turn failed instead of continuing without the token.
		// Driven through the upstream request converter: the Converse response renderer
		// shares the block builder and wraps foreign tokens for its client instead.
		foreign := "rsn_eyJhbGciOiJFUzI1NiIsInR5cCI6ImFyY2grandzIn0.e30.c2ln"
		messages, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), "us.openai.gpt-5.6-luna", []schemas.ResponsesMessage{
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &foreign}},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello!")}},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("again")}},
		}, false)
		require.NoError(t, err)
		raw, err := sonic.Marshal(messages)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "redactedContent", "a non-base64 token cannot deserialize as redactedContent: %s", raw)
		require.Contains(t, string(raw), "Hello!", "the assistant turn itself must survive: %s", raw)
	})

	t.Run("summary text is dropped too", func(t *testing.T) {
		blocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{{Text: "step by step"}},
			},
		}, schemas.BedrockReasoningShapeRedacted, false, false)

		require.Empty(t, blocks)
	})
}

// The full loop that produced the bug: Bedrock returns a redacted blob, Bifrost
// converts it to canonical form, and a client replays that turn.
func TestRedactedReasoningSurvivesTheReplayLoop(t *testing.T) {
	blob := "cnNuX2pRenlYWklGSkxscEt5ZmxZa0NmdndJRmVMK2Jp"
	const model = "openai.gpt-5.6-luna"

	resp := &BedrockConverseResponse{
		Output: &BedrockConverseOutput{
			Message: &BedrockMessage{
				Role: BedrockMessageRoleAssistant,
				Content: []BedrockContentBlock{
					{ReasoningContent: &BedrockReasoningContent{RedactedContent: &blob}},
					{Text: schemas.Ptr("Hello!")},
				},
			},
		},
	}

	bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), model)
	require.NoError(t, err)
	require.NotEmpty(t, bifrostResp.Choices)

	assistant := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message.ChatAssistantMessage
	require.NotNil(t, assistant, "the blob must reach the client, not be dropped")
	require.Len(t, assistant.ReasoningDetails, 1)
	require.Equal(t, schemas.BifrostReasoningDetailsTypeEncrypted, assistant.ReasoningDetails[0].Type)
	require.NotNil(t, assistant.ReasoningDetails[0].Data)
	require.Equal(t, blob, *assistant.ReasoningDetails[0].Data)

	// Replay that assistant turn back to Bedrock.
	replayed, err := convertMessage(context.Background(), model,
		*bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message, newBedrockDocNamer())
	require.NoError(t, err)

	raw, err := sonic.Marshal(replayed)
	require.NoError(t, err)
	require.Equal(t, blob, gjson.GetBytes(raw, "content.0.reasoningContent.redactedContent").String())
	require.False(t, gjson.GetBytes(raw, "content.0.reasoningContent.reasoningText").Exists())
}

// TestChatReplayDropsForeignRedactedToken is the Chat-path mirror of the Responses
// case above: an encrypted reasoning detail minted by another host is not a Converse
// blob, so it is dropped instead of failing the whole turn with SerializationException.
func TestChatReplayDropsForeignRedactedToken(t *testing.T) {
	foreign := "rsn_eyJhbGciOiJFUzI1NiIsInR5cCI6ImFyY2grandzIn0.e30.c2ln"
	msg := schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleAssistant,
		Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello!")},
		ChatAssistantMessage: &schemas.ChatAssistantMessage{
			ReasoningDetails: []schemas.ChatReasoningDetails{{Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: &foreign}},
		},
	}
	replayed, err := convertMessage(context.Background(), "openai.gpt-5.6-luna", msg, newBedrockDocNamer())
	require.NoError(t, err)
	raw, err := sonic.Marshal(replayed)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(raw, "content.#.reasoningContent").Exists() && len(gjson.GetBytes(raw, "content.#.reasoningContent").Array()) > 0,
		"a foreign token reached redactedContent: %s", raw)
	require.Equal(t, "Hello!", gjson.GetBytes(raw, "content.#.text").Array()[0].String())
}

// TestClaudeRedactedReasoningSurvivesTheReplayLoop is the Claude half of
// TestRedactedReasoningSurvivesTheReplayLoop. The response side surfaces a Claude
// redacted-thinking block as an encrypted reasoning detail the same way it does for
// Grok, and replay has to carry that detail back for a text-shape model too.
//
// This currently assumes Bedrock/Anthropic returns a 400 for
// reasoningContent.redactedContent on Claude, which is not yet confirmed by a live
// run: the 400 documented on converseReasoningShape is about sending a model the
// other family's variant rather than a block Claude minted itself. Because the
// Responses converter already carries the identical item (empty summary plus
// encrypted content) for a text-shape model as an empty-text reasoningText with
// the blob in signature (TestConvertBifrostReasoningToBedrockReasoningEncryptedContent),
// the Chat path currently replays it the same way.
func TestClaudeRedactedReasoningSurvivesTheReplayLoop(t *testing.T) {
	blob := "Y2xhdWRlLXJlZGFjdGVkLWJsb2I="
	const model = "global.anthropic.claude-sonnet-4-6"

	t.Run("blob survives the replay in signature form", func(t *testing.T) {
		resp := &BedrockConverseResponse{
			Output: &BedrockConverseOutput{
				Message: &BedrockMessage{
					Role: BedrockMessageRoleAssistant,
					Content: []BedrockContentBlock{
						{ReasoningContent: &BedrockReasoningContent{RedactedContent: &blob}},
						{Text: schemas.Ptr("Hello!")},
					},
				},
			},
		}

		bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), model)
		require.NoError(t, err)
		require.NotEmpty(t, bifrostResp.Choices)

		assistant := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message.ChatAssistantMessage
		require.NotNil(t, assistant, "the blob must reach the client, not be dropped")
		require.Len(t, assistant.ReasoningDetails, 1)
		require.Equal(t, schemas.BifrostReasoningDetailsTypeEncrypted, assistant.ReasoningDetails[0].Type)
		require.NotNil(t, assistant.ReasoningDetails[0].Data)
		require.Equal(t, blob, *assistant.ReasoningDetails[0].Data)

		replayed, err := convertMessage(context.Background(), model,
			*bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err := sonic.Marshal(replayed)
		require.NoError(t, err)

		require.Equal(t, blob, gjson.GetBytes(raw, "content.0.reasoningContent.reasoningText.signature").String(),
			"the redacted blob was dropped from the replay: %s", raw)
		require.True(t, gjson.GetBytes(raw, "content.0.reasoningContent.reasoningText.text").Exists(),
			"an absent text key is the Converse 400 (see reasoningTextInvariant): %s", raw)
		require.False(t, gjson.GetBytes(raw, "content.#.reasoningContent.redactedContent").Exists() && len(gjson.GetBytes(raw, "content.#.reasoningContent.redactedContent").Array()) > 0,
			"the candidate shape is reasoningText, so redactedContent must not be emitted: %s", raw)
		require.Equal(t, "Hello!", gjson.GetBytes(raw, "content.#.text").Array()[0].String())
	})

	t.Run("a token that is not a Converse blob stays dropped", func(t *testing.T) {
		foreign := "rsn_eyJhbGciOiJFUzI1NiIsInR5cCI6ImFyY2grandzIn0.e30.c2ln"
		msg := schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello!")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ReasoningDetails: []schemas.ChatReasoningDetails{{Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: &foreign}},
			},
		}
		replayed, err := convertMessage(context.Background(), model, msg, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(raw, "content.#.reasoningContent").Exists() && len(gjson.GetBytes(raw, "content.#.reasoningContent").Array()) > 0,
			"a foreign token cannot deserialize for Claude either, so it must not reach the request: %s", raw)
		require.Equal(t, "Hello!", gjson.GetBytes(raw, "content.#.text").Array()[0].String())
	})
}

// BenchmarkConvertMessageRedactedReplay measures the request-path cost of the
// encrypted-detail branch. The plain case is the common path: a replayed tool
// turn with no reasoning details must not pay for the new branch. The docNamer
// is built once outside the loop because these messages carry no documents, so
// naming is not part of what is being measured.
func BenchmarkConvertMessageRedactedReplay(b *testing.B) {
	const model = "global.anthropic.claude-sonnet-4-6"

	toolTurn := func(details []schemas.ChatReasoningDetails) schemas.ChatMessage {
		return schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello!")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ReasoningDetails: details,
				ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					Index: 0,
					Type:  schemas.Ptr("function"),
					ID:    schemas.Ptr("call_1"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name: schemas.Ptr("get_time"), Arguments: `{"timezone":"UTC"}`,
					},
				}},
			},
		}
	}

	blob := func(size int) *string {
		encoded := base64.StdEncoding.EncodeToString(make([]byte, size))
		return &encoded
	}

	hundred := make([]schemas.ChatReasoningDetails, 100)
	for i := range hundred {
		hundred[i] = schemas.ChatReasoningDetails{
			Index: i,
			Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
			Data:  blob(1024),
		}
	}

	for _, bc := range []struct {
		name string
		msg  schemas.ChatMessage
	}{
		{"plain_tool_turn", toolTurn(nil)},
		{"encrypted_1KiB", toolTurn([]schemas.ChatReasoningDetails{{
			Index: 0, Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: blob(1024),
		}})},
		{"encrypted_64KiB", toolTurn([]schemas.ChatReasoningDetails{{
			Index: 0, Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: blob(64 * 1024),
		}})},
		{"encrypted_100x1KiB", toolTurn(hundred)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			namer := newBedrockDocNamer()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := convertMessage(ctx, model, bc.msg, namer); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Bedrock Grok (us.xai.grok-4.6 since November 2026) answers with reasoningText whose
// signature is the encrypted reasoning: a tampered signature is a 400 "invalid encrypted
// reasoning", a changed text is not. Replaying it unchanged is the only way the model keeps
// its earlier reasoning, so a redacted-shape model replays signed text verbatim and still
// drops unsigned text, on all three replay paths.
func TestRedactedShapeReplaysSignedReasoningText(t *testing.T) {
	const model = "us.xai.grok-4.6"
	sig := "rsn_eyJhbGciOiJFUzI1NiIsInR5cCI6ImFyY2grandzIn0.e30.c2ln"
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	assistant := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentStr: new("They meet at 5:00pm.")}}
	replay := func(t *testing.T, msgs []schemas.ResponsesMessage) []byte {
		t.Helper()
		out, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), model, msgs, false)
		require.NoError(t, err)
		raw, err := sonic.Marshal(out)
		require.NoError(t, err)
		return raw
	}

	t.Run("responses reasoning item: signed text replays verbatim", func(t *testing.T) {
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning),
				Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("Relative speed first.", &sig)}},
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}},
			assistant,
			user("Restate it."),
		})
		got := gjson.GetBytes(raw, "1.content.#(reasoningContent).reasoningContent")
		require.True(t, got.Exists(), "the signed reasoning was dropped: %s", raw)
		require.Equal(t, sig, got.Get("reasoningText.signature").String(), "%s", raw)
		require.Equal(t, "Relative speed first.", got.Get("reasoningText.text").String(), "%s", raw)
		require.False(t, got.Get("redactedContent").Exists(), "%s", raw)
	})

	t.Run("responses reasoning item: unsigned text is still dropped", func(t *testing.T) {
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning),
				Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("Relative speed first.", nil)}},
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}},
			assistant,
			user("Restate it."),
		})
		require.NotContains(t, string(raw), "reasoningContent", "%s", raw)
	})

	t.Run("responses message content block: signed text replays verbatim", func(t *testing.T) {
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					reasoningTextBlock("Relative speed first.", &sig),
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("They meet at 5:00pm.")},
				}}},
			user("Restate it."),
		})
		got := gjson.GetBytes(raw, "1.content.#(reasoningContent).reasoningContent.reasoningText")
		require.Equal(t, sig, got.Get("signature").String(), "%s", raw)
		require.Equal(t, "Relative speed first.", got.Get("text").String(), "%s", raw)
	})

	t.Run("chat reasoning_details: signed text replays verbatim, unsigned is dropped", func(t *testing.T) {
		msg := schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: new("They meet at 5:00pm.")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ReasoningDetails: []schemas.ChatReasoningDetails{
				{Type: schemas.BifrostReasoningDetailsTypeText, Text: new("Relative speed first."), Signature: &sig},
				{Type: schemas.BifrostReasoningDetailsTypeText, Text: new("unsigned aside")},
			}},
		}
		replayed, err := convertMessage(context.Background(), model, msg, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		reasoning := gjson.GetBytes(raw, "content.#.reasoningContent").Array()
		require.Len(t, reasoning, 1, "%s", raw)
		require.Equal(t, sig, reasoning[0].Get("reasoningText.signature").String(), "%s", raw)
		require.Equal(t, "Relative speed first.", reasoning[0].Get("reasoningText.text").String(), "%s", raw)
	})

	t.Run("responses reasoning item: streamed shape (summary plus signature) replays verbatim", func(t *testing.T) {
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{{Type: "summary_text", Text: "Relative speed first."}},
				EncryptedContent: &sig,
			}},
			assistant,
			user("Restate it."),
		})
		got := gjson.GetBytes(raw, "1.content.#(reasoningContent).reasoningContent")
		require.Equal(t, sig, got.Get("reasoningText.signature").String(), "%s", raw)
		require.Equal(t, "Relative speed first.", got.Get("reasoningText.text").String(), "%s", raw)
		require.False(t, got.Get("redactedContent").Exists(), "the signature must not also go out as a blob: %s", raw)
	})

	t.Run("responses reasoning item: signed text and a blob both replay, text first", func(t *testing.T) {
		blob := "cnNuX2pRenlYWklGSkxscEt5ZmxZa0NmdndJRmVMK2Jp"
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning),
				Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("Relative speed first.", &sig)}},
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &blob}},
			assistant,
			user("Restate it."),
		})
		reasoning := gjson.GetBytes(raw, "1.content.#.reasoningContent").Array()
		require.Len(t, reasoning, 2, "%s", raw)
		require.Equal(t, sig, reasoning[0].Get("reasoningText.signature").String(), "%s", raw)
		require.Equal(t, blob, reasoning[1].Get("redactedContent").String(), "%s", raw)
	})

	t.Run("responses reasoning item: a blob alone still replays as redactedContent", func(t *testing.T) {
		blob := "cnNuX2pRenlYWklGSkxscEt5ZmxZa0NmdndJRmVMK2Jp"
		raw := replay(t, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &blob}},
			assistant,
			user("Restate it."),
		})
		reasoning := gjson.GetBytes(raw, "1.content.#.reasoningContent").Array()
		require.Len(t, reasoning, 1, "%s", raw)
		require.Equal(t, blob, reasoning[0].Get("redactedContent").String(), "%s", raw)
		require.False(t, reasoning[0].Get("reasoningText").Exists(), "%s", raw)
	})

	t.Run("chat reasoning_details: a signature-only detail replays with empty text", func(t *testing.T) {
		msg := schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: new("They meet at 5:00pm.")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ReasoningDetails: []schemas.ChatReasoningDetails{
				{Type: schemas.BifrostReasoningDetailsTypeText, Text: new("Relative speed first.")},
				{Type: schemas.BifrostReasoningDetailsTypeText, Signature: &sig},
			}},
		}
		replayed, err := convertMessage(context.Background(), model, msg, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		reasoning := gjson.GetBytes(raw, "content.#.reasoningContent").Array()
		require.Len(t, reasoning, 1, "%s", raw)
		require.Equal(t, sig, reasoning[0].Get("reasoningText.signature").String(), "%s", raw)
		require.True(t, reasoning[0].Get("reasoningText.text").Exists(), "text must be present, even empty: %s", raw)
	})

	t.Run("OpenAI on Bedrock still gets no reasoningText, signed or not", func(t *testing.T) {
		// It does not verify signatures, and one minted by another model is a 400 there.
		const openaiModel = "us.openai.gpt-5.6-luna"
		out, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), openaiModel, []schemas.ResponsesMessage{
			user("When do the trains meet?"),
			{Type: new(schemas.ResponsesMessageTypeReasoning),
				Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("Relative speed first.", &sig)}},
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Type: "summary_text", Text: "Relative speed first."}}, EncryptedContent: &sig}},
			assistant,
			user("Restate it."),
		}, false)
		require.NoError(t, err)
		raw, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "reasoningContent", "%s", raw)

		replayed, err := convertMessage(context.Background(), openaiModel, schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: new("They meet at 5:00pm.")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ReasoningDetails: []schemas.ChatReasoningDetails{
				{Type: schemas.BifrostReasoningDetailsTypeText, Text: new("Relative speed first."), Signature: &sig},
			}},
		}, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err = sonic.Marshal(replayed)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "reasoningContent", "%s", raw)
	})

	t.Run("chat loop: Grok's signed reasoning survives the round trip", func(t *testing.T) {
		resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
			Role: BedrockMessageRoleAssistant,
			Content: []BedrockContentBlock{
				{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new("Relative speed first."), Signature: &sig}}},
				{Text: new("They meet at 5:00pm.")},
			},
		}}}
		bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), model)
		require.NoError(t, err)
		replayed, err := convertMessage(context.Background(), model, *bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message, newBedrockDocNamer())
		require.NoError(t, err)
		raw, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		require.Equal(t, sig, gjson.GetBytes(raw, "content.0.reasoningContent.reasoningText.signature").String(), "%s", raw)
	})
}
