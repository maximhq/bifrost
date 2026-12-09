package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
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

// TestConvertBifrostReasoningToBedrockReasoningEncryptedContent keeps the original
// test's intent -- encrypted replay data must survive translation into the Bedrock
// signature field -- and corrects the shape it pinned.
//
// It previously asserted Text was nil. That is the state Bedrock rejects: `text` is
// omitempty, so a nil pointer means the key is absent from the serialised request,
// and Converse answers "reasoningContent.reasoningText.text ... Member must not be
// null". Preserving the signature was right; dropping the text was not.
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

// Claude's redacted thinking as AWS returns it (shapes checked live, December 2026):
// InvokeModel's redacted_thinking.data, and Converse's redactedContent, which is the
// same data base64-encoded once. Claude accepts each token only in its own block type:
// a redacted blob sent back as reasoningText.signature is a 400 "Invalid signature in
// thinking block", which Bifrost used to answer with strip-and-retry on every turn.
const (
	claudeConverseModel = "global.anthropic.claude-sonnet-5-5"
	claudeRedactedData1 = "EtADCnwIFBgCKkDfirstRedactedThinkingPayload+/="
	claudeRedactedData2 = "Eu4CCnwIFBgCKkDsecondRedactedThinkingPayload=="
	claudeThinkingSig   = "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMsignature"
)

var (
	claudeRedactedBlob1 = base64.StdEncoding.EncodeToString([]byte(claudeRedactedData1))
	claudeRedactedBlob2 = base64.StdEncoding.EncodeToString([]byte(claudeRedactedData2))
)

// claudeRedactedTurn is a Converse assistant turn mixing redacted and signed thinking,
// in the order Claude produced it.
func claudeRedactedTurn() []BedrockContentBlock {
	return []BedrockContentBlock{
		{ReasoningContent: &BedrockReasoningContent{RedactedContent: new(claudeRedactedBlob1)}},
		{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new(""), Signature: new(claudeThinkingSig)}}},
		{ReasoningContent: &BedrockReasoningContent{RedactedContent: new(claudeRedactedBlob2)}},
		{Text: new("Hi")},
	}
}

// streamClaudeRedactedTurn feeds claudeRedactedTurn through the Converse stream converter
// and returns the items of its output_item.done events, as a streaming client keeps them.
func streamClaudeRedactedTurn(t *testing.T, model string) []schemas.ResponsesMessage {
	t.Helper()
	state := NewBedrockResponsesStreamState()
	state.Model = &model
	var done []schemas.ResponsesMessage
	seq := 0
	emit := func(chunk *BedrockStreamEvent) {
		responses, bErr, _ := chunk.ToBifrostResponsesStream(seq, state)
		require.Nil(t, bErr)
		for _, r := range responses {
			if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.Item != nil {
				done = append(done, *r.Item)
			}
		}
		seq += len(responses)
	}
	emit(&BedrockStreamEvent{Role: new("assistant")})
	for i, block := range claudeRedactedTurn() {
		delta := &BedrockContentBlockDelta{Text: block.Text}
		if rc := block.ReasoningContent; rc != nil {
			delta = &BedrockContentBlockDelta{ReasoningContent: &BedrockReasoningContentText{RedactedContent: rc.RedactedContent}}
			if rc.ReasoningText != nil {
				delta.ReasoningContent = &BedrockReasoningContentText{Signature: rc.ReasoningText.Signature}
			}
		}
		emit(&BedrockStreamEvent{ContentBlockIndex: new(i), Delta: delta})
		emit(&BedrockStreamEvent{ContentBlockIndex: new(i), ContentBlockStop: true})
	}
	emit(&BedrockStreamEvent{StopReason: new("end_turn")})
	for _, r := range FinalizeBedrockStream(state, seq, &schemas.ResponsesResponseUsage{}, nil) {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.Item != nil {
			done = append(done, *r.Item)
		}
	}
	return done
}

// replayToConverse sends output back as a client would on the next turn: serialised,
// decoded, and placed between two user turns. It returns the assistant turn's blocks.
func replayToConverse(t *testing.T, model string, output []schemas.ResponsesMessage) gjson.Result {
	t.Helper()
	raw, err := sonic.Marshal(output)
	require.NoError(t, err)
	var echoed []schemas.ResponsesMessage
	require.NoError(t, json.Unmarshal(raw, &echoed))
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	input := append(append([]schemas.ResponsesMessage{user("hi")}, echoed...), user("again"))
	messages, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), model, input, false)
	require.NoError(t, err)
	wire, err := sonic.Marshal(messages)
	require.NoError(t, err)
	return gjson.GetBytes(wire, "1.content")
}

// requireClaudeTurnReplayed asserts the assistant turn reached Converse exactly as AWS
// produced it: each redacted blob back in redactedContent, in place, never as a signature.
func requireClaudeTurnReplayed(t *testing.T, content gjson.Result, withSignature bool) {
	t.Helper()
	want := []string{claudeRedactedBlob1, claudeThinkingSig, claudeRedactedBlob2, "Hi"}
	if !withSignature {
		want = []string{claudeRedactedBlob1, claudeRedactedBlob2, "Hi"}
	}
	blocks := content.Array()
	require.Len(t, blocks, len(want), "assistant turn: %s", content.Raw)
	for i, w := range want {
		switch b := blocks[i]; {
		case w == "Hi":
			require.Equal(t, w, b.Get("text").String(), "block %d: %s", i, b.Raw)
		case w == claudeThinkingSig:
			require.Equal(t, w, b.Get("reasoningContent.reasoningText.signature").String(), "block %d: %s", i, b.Raw)
			require.True(t, b.Get("reasoningContent.reasoningText.text").Exists(), "block %d: %s", i, b.Raw)
		default:
			require.Equal(t, w, b.Get("reasoningContent.redactedContent").String(), "block %d must be AWS's blob: %s", i, b.Raw)
			require.False(t, b.Get("reasoningContent.reasoningText").Exists(), "block %d sent as a signature: %s", i, b.Raw)
		}
	}
}

func TestConverseRedactedThinkingReplaysAsRedactedContent(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("non-streaming turn replays every block in place", func(t *testing.T) {
		resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
			Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
		}}}
		out, err := resp.ToBifrostResponsesResponse(ctx, claudeConverseModel)
		require.NoError(t, err)
		require.Len(t, out.Output, 4, "one reasoning item per thinking block, then the message")
		require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1), *out.Output[0].ResponsesReasoning.EncryptedContent)
		require.Nil(t, out.Output[1].ResponsesReasoning.EncryptedContent, "the signature stays on its content block")
		require.Equal(t, claudeThinkingSig, *out.Output[1].Content.ContentBlocks[0].Signature)
		require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob2), *out.Output[2].ResponsesReasoning.EncryptedContent)
		ids := map[string]bool{}
		for _, item := range out.Output[:3] {
			require.NotNil(t, item.ID)
			require.False(t, ids[*item.ID], "duplicate reasoning item id %q", *item.ID)
			ids[*item.ID] = true
		}
		requireClaudeTurnReplayed(t, replayToConverse(t, claudeConverseModel, out.Output), true)
	})

	t.Run("client that keeps only summary and encrypted_content", func(t *testing.T) {
		// Codex and the Vercel AI SDK send a reasoning item back as id, summary and
		// encrypted_content; the content blocks are not returned.
		resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
			Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
		}}}
		out, err := resp.ToBifrostResponsesResponse(ctx, claudeConverseModel)
		require.NoError(t, err)
		for i := range out.Output {
			if out.Output[i].Type != nil && *out.Output[i].Type == schemas.ResponsesMessageTypeReasoning {
				out.Output[i].Content = nil
			}
		}
		requireClaudeTurnReplayed(t, replayToConverse(t, claudeConverseModel, out.Output), false)
	})

	t.Run("streamed turn replays every block in place", func(t *testing.T) {
		done := streamClaudeRedactedTurn(t, claudeConverseModel)
		require.Len(t, done, 4)
		require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1), *done[0].ResponsesReasoning.EncryptedContent)
		require.Equal(t, claudeThinkingSig, *done[1].ResponsesReasoning.EncryptedContent, "a signature is never tagged")
		require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob2), *done[2].ResponsesReasoning.EncryptedContent)
		requireClaudeTurnReplayed(t, replayToConverse(t, claudeConverseModel, done), true)
	})

	t.Run("a turn replayed to a different Claude model keeps its blocks", func(t *testing.T) {
		// The upstream decides what another model can read; Bifrost must still send it.
		done := streamClaudeRedactedTurn(t, claudeConverseModel)
		requireClaudeTurnReplayed(t, replayToConverse(t, "us.anthropic.claude-opus-4-6-v1", done), true)
	})

	t.Run("OpenAI and xAI tokens stay untagged", func(t *testing.T) {
		for _, model := range []string{"openai.gpt-5.6-luna", "us.xai.grok-4.6"} {
			resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
				Role: BedrockMessageRoleAssistant,
				Content: []BedrockContentBlock{
					{ReasoningContent: &BedrockReasoningContent{RedactedContent: new(claudeRedactedBlob1)}},
					{Text: new("Hi")},
				},
			}}}
			out, err := resp.ToBifrostResponsesResponse(ctx, model)
			require.NoError(t, err)
			require.Equal(t, claudeRedactedBlob1, *out.Output[0].ResponsesReasoning.EncryptedContent, model)

			state := NewBedrockResponsesStreamState()
			state.Model = new(model)
			responses, bErr, _ := (&BedrockStreamEvent{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{
				ReasoningContent: &BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)},
			}}).ToBifrostResponsesStream(0, state)
			require.Nil(t, bErr)
			require.Equal(t, claudeRedactedBlob1, *responses[0].Item.ResponsesReasoning.EncryptedContent, model)
		}
	})

	t.Run("an untagged token keeps the signature replay", func(t *testing.T) {
		// Items held from before the tag existed, and every streamed signature, replay as today.
		item := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new(claudeThinkingSig),
		}}
		blocks := convertBifrostReasoningToBedrockReasoning(&item, schemas.BedrockReasoningShapeText, true, false)
		require.Len(t, blocks, 1)
		require.Nil(t, blocks[0].ReasoningContent.RedactedContent)
		require.Equal(t, claudeThinkingSig, *blocks[0].ReasoningContent.ReasoningText.Signature)
	})

	t.Run("a tagged token replayed to a redactedContent model goes back untagged", func(t *testing.T) {
		item := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
			EncryptedContent: new(providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1)),
		}}
		for _, requireSigned := range []bool{false, true} { // OpenAI, Grok
			blocks := convertBifrostReasoningToBedrockReasoning(&item, schemas.BedrockReasoningShapeRedacted, requireSigned, !requireSigned)
			require.Len(t, blocks, 1)
			require.Equal(t, claudeRedactedBlob1, *blocks[0].ReasoningContent.RedactedContent)
		}
	})
}

// TestConverseRouteRedactedThinkingRoundTrip covers /bedrock/model/{id}/converse and
// converse-stream: a Converse client gets AWS's own blob, and sending that blob back
// reaches AWS unchanged, where Bifrost used to turn it into a signature.
func TestConverseRouteRedactedThinkingRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	tagged := providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1)
	reasoningItem := schemas.ResponsesMessage{
		ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &tagged},
	}

	t.Run("request", func(t *testing.T) {
		body := `{"messages":[{"role":"user","content":[{"text":"hi"}]},` +
			`{"role":"assistant","content":[{"reasoningContent":{"redactedContent":"` + claudeRedactedBlob1 + `"}},{"text":"Hi"}]},` +
			`{"role":"user","content":[{"text":"again"}]}]}`
		var req BedrockConverseRequest
		require.NoError(t, sonic.Unmarshal([]byte(body), &req))
		req.ModelID = claudeConverseModel
		breq, err := req.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		out, err := ToBedrockResponsesRequest(ctx, breq)
		require.NoError(t, err)
		wire, err := sonic.Marshal(out.Messages)
		require.NoError(t, err)
		require.Equal(t, claudeRedactedBlob1, gjson.GetBytes(wire, "1.content.0.reasoningContent.redactedContent").String(), "%s", wire)
		require.False(t, gjson.GetBytes(wire, "1.content.0.reasoningContent.reasoningText").Exists(), "%s", wire)
	})

	t.Run("response", func(t *testing.T) {
		resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
			Model: claudeConverseModel,
			Output: []schemas.ResponsesMessage{reasoningItem, {
				Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("Hi")},
				}},
			}},
		})
		require.NoError(t, err)
		rc := resp.Output.Message.Content[0].ReasoningContent
		require.NotNil(t, rc)
		require.Equal(t, claudeRedactedBlob1, *rc.RedactedContent, "the client gets AWS's blob, not the tag")
	})

	t.Run("stream", func(t *testing.T) {
		event, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, ContentIndex: new(2), Item: &reasoningItem,
		})
		require.NoError(t, err)
		require.True(t, event != nil && event.ContentBlockIndex != nil && event.Delta != nil && event.Delta.ReasoningContent != nil,
			"a Converse-stream client must get the redacted block: %+v", event)
		require.Equal(t, 2, *event.ContentBlockIndex)
		require.Equal(t, claudeRedactedBlob1, *event.Delta.ReasoningContent.RedactedContent)

		// A signature item opens no delta here; its signature streams as before.
		sigItem := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: new(claudeThinkingSig)}}
		event, err = ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, ContentIndex: new(0), Item: &sigItem,
		})
		require.NoError(t, err)
		require.True(t, event == nil || event.Delta == nil, "a signature item must not stream as redactedContent")
	})
}

// The Chat path carried the blob as a reasoning.encrypted detail and then dropped it on
// replay to Claude (#10177), losing the reasoning without an error.
func TestConverseChatRedactedThinkingReplay(t *testing.T) {
	resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
		Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
	}}}
	bifrostResp, err := resp.ToBifrostChatResponse(context.Background(), claudeConverseModel)
	require.NoError(t, err)
	msg := *bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
	details := msg.ChatAssistantMessage.ReasoningDetails
	require.Len(t, details, 3)
	require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1), *details[0].Data)
	require.Equal(t, claudeThinkingSig, *details[1].Signature)
	require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob2), *details[2].Data)

	// The client echoes the message back as JSON.
	raw, err := sonic.Marshal(msg)
	require.NoError(t, err)
	var echoed schemas.ChatMessage
	require.NoError(t, json.Unmarshal(raw, &echoed))
	replayed, err := convertMessage(context.Background(), claudeConverseModel, echoed, newBedrockDocNamer())
	require.NoError(t, err)
	wire, err := sonic.Marshal(replayed)
	require.NoError(t, err)
	requireClaudeTurnReplayed(t, gjson.GetBytes(wire, "content"), true)

	t.Run("stream", func(t *testing.T) {
		state := NewBedrockStreamState()
		state.model = claudeConverseModel
		chunk, bErr, _ := (&BedrockStreamEvent{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{
			ReasoningContent: &BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)},
		}}).ToBifrostChatCompletionStream(state)
		require.Nil(t, bErr)
		require.Equal(t, providerUtils.TagConverseRedactedThinking(claudeRedactedBlob1),
			*chunk.Choices[0].ChatStreamResponseChoice.Delta.ReasoningDetails[0].Data)
	})

	t.Run("an untagged encrypted detail is still not sent to Claude", func(t *testing.T) {
		// Anthropic's own redacted data and details held from before the tag existed:
		// nothing marks them as Converse blobs, so the replay leaves them out as before.
		legacy := schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{ContentStr: new("Hi")},
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ReasoningDetails: []schemas.ChatReasoningDetails{
				{Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: new(claudeRedactedBlob1)},
			}},
		}
		replayed, err := convertMessage(context.Background(), claudeConverseModel, legacy, newBedrockDocNamer())
		require.NoError(t, err)
		wire, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(wire, "content.0.reasoningContent").Exists(), "%s", wire)
	})
}

// BenchmarkConverseReasoningReplay measures replaying a ten-turn Claude conversation's
// reasoning to Converse: signed thinking, the common case the tag check sits in front
// of, and redacted thinking, which takes the tagged path.
func BenchmarkConverseReasoningReplay(b *testing.B) {
	for _, tc := range []struct{ name, encrypted string }{
		{"signatures", claudeThinkingSig},
		{"redacted", providerUtils.ConverseRedactedThinkingTag + claudeRedactedBlob1},
	} {
		var input []schemas.ResponsesMessage
		for range 10 {
			input = append(input,
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: new("next")}},
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new(tc.encrypted)}},
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
					Content: &schemas.ResponsesMessageContent{ContentStr: new("answer")}},
			)
		}
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := ConvertBifrostMessagesToBedrockMessages(ctx, claudeConverseModel, input, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
