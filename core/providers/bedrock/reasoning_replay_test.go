package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/cohere"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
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
			require.Equal(t, tc.want, converseRequiresSignedReasoning(context.Background(), tc.model))
		})
	}
}

func TestConverseRequiresSignedReasoningDatasheetWinsOverFamily(t *testing.T) {
	t.Run("row can turn it off for a claude id", func(t *testing.T) {
		const model = "global.anthropic.claude-sonnet-4-6"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{BedrockRequiresSignedReasoning: schemas.Ptr(false)})
		require.False(t, converseRequiresSignedReasoning(context.Background(), model))
	})
	t.Run("row can turn it on for a nova id", func(t *testing.T) {
		const model = "amazon.nova-pro-v1:0"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{BedrockRequiresSignedReasoning: schemas.Ptr(true)})
		require.True(t, converseRequiresSignedReasoning(context.Background(), model))
	})
	t.Run("empty row falls back to the family", func(t *testing.T) {
		const model = "global.anthropic.claude-sonnet-4-6"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{})
		require.True(t, converseRequiresSignedReasoning(context.Background(), model))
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

// claudeRedactedLabel is how Bifrost carries Claude's redacted thinking data in a field
// with no block type, and claudeSignatureLabel how it carries a Claude signature there.
func claudeRedactedLabel(data string) string {
	return schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, data)
}

func claudeSignatureLabel(signature string) string {
	return schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature)
}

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
		require.Equal(t, claudeRedactedLabel(claudeRedactedData1), *out.Output[0].ResponsesReasoning.EncryptedContent)
		require.Equal(t, claudeSignatureLabel(claudeThinkingSig), *out.Output[1].ResponsesReasoning.EncryptedContent, "the signature is labelled in encrypted_content")
		require.Nil(t, out.Output[1].Content, "and the text, empty here (display omitted), is in summary only")
		require.Empty(t, out.Output[1].ResponsesReasoning.Summary)
		require.Equal(t, claudeRedactedLabel(claudeRedactedData2), *out.Output[2].ResponsesReasoning.EncryptedContent)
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
		requireClaudeTurnReplayed(t, replayToConverse(t, claudeConverseModel, out.Output), true)
	})

	t.Run("streamed turn replays every block in place", func(t *testing.T) {
		done := streamClaudeRedactedTurn(t, claudeConverseModel)
		require.Len(t, done, 4)
		require.Equal(t, claudeRedactedLabel(claudeRedactedData1), *done[0].ResponsesReasoning.EncryptedContent)
		require.Equal(t, claudeSignatureLabel(claudeThinkingSig), *done[1].ResponsesReasoning.EncryptedContent, "a streamed signature is labelled as one")
		require.Equal(t, claudeRedactedLabel(claudeRedactedData2), *done[2].ResponsesReasoning.EncryptedContent)
		requireClaudeTurnReplayed(t, replayToConverse(t, claudeConverseModel, done), true)
	})

	t.Run("a turn replayed to a different Claude model keeps its blocks", func(t *testing.T) {
		// The upstream decides what another model can read; Bifrost must still send it.
		done := streamClaudeRedactedTurn(t, claudeConverseModel)
		requireClaudeTurnReplayed(t, replayToConverse(t, "us.anthropic.claude-opus-4-6-v1", done), true)
	})

	t.Run("OpenAI and xAI tokens stay unlabelled", func(t *testing.T) {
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

	t.Run("an unlabelled token keeps the signature replay", func(t *testing.T) {
		// Items held from before labels existed replay as before.
		item := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new(claudeThinkingSig),
		}}
		blocks := convertBifrostReasoningToBedrockReasoning(&item, schemas.BedrockReasoningShapeText, true, false)
		require.Len(t, blocks, 1)
		require.Nil(t, blocks[0].ReasoningContent.RedactedContent)
		require.Equal(t, claudeThinkingSig, *blocks[0].ReasoningContent.ReasoningText.Signature)
	})

	t.Run("a labelled token replayed to a redactedContent model goes back as AWS's blob", func(t *testing.T) {
		item := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
			EncryptedContent: new(claudeRedactedLabel(claudeRedactedData1)),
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
	labelled := claudeRedactedLabel(claudeRedactedData1)
	reasoningItem := schemas.ResponsesMessage{
		ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &labelled},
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
		require.Equal(t, claudeRedactedBlob1, *rc.RedactedContent, "the client gets AWS's blob, not the label")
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

		// A signature item opens no delta here, labelled or not; its signature streams as before.
		for _, signature := range []string{claudeThinkingSig, claudeSignatureLabel(claudeThinkingSig)} {
			sigItem := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: new(signature)}}
			event, err = ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, ContentIndex: new(0), Item: &sigItem,
			})
			require.NoError(t, err)
			require.True(t, event == nil || event.Delta == nil, "a signature item must not stream as redactedContent")
		}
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
	require.Equal(t, claudeRedactedLabel(claudeRedactedData1), *details[0].Data)
	require.Equal(t, claudeThinkingSig, *details[1].Signature)
	require.Equal(t, claudeRedactedLabel(claudeRedactedData2), *details[2].Data)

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
		require.Equal(t, claudeRedactedLabel(claudeRedactedData1),
			*chunk.Choices[0].ChatStreamResponseChoice.Delta.ReasoningDetails[0].Data)
	})

	t.Run("an unlabelled encrypted detail is still not sent to Claude", func(t *testing.T) {
		// Details held from before labels existed: nothing says what they are, so the
		// replay leaves them out as before.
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
// reasoning to Converse: unlabelled signatures (histories from before labels), labelled
// signatures (a Bedrock stream's) and labelled redacted thinking.
func BenchmarkConverseReasoningReplay(b *testing.B) {
	for _, tc := range []struct{ name, encrypted string }{
		{"signatures", claudeThinkingSig},
		{"labelled signatures", claudeSignatureLabel(claudeThinkingSig)},
		{"redacted", claudeRedactedLabel(claudeRedactedData1)},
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

// streamConverseReasoning streams one Converse reasoning block made of deltas, then a text
// block, and returns the items the stream completed.
func streamConverseReasoning(t *testing.T, model string, deltas ...*BedrockReasoningContentText) []schemas.ResponsesMessage {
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
	for _, delta := range deltas {
		emit(&BedrockStreamEvent{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{ReasoningContent: delta}})
	}
	emit(&BedrockStreamEvent{ContentBlockIndex: new(0), ContentBlockStop: true})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(1), Delta: &BedrockContentBlockDelta{Text: new("Hi")}})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(1), ContentBlockStop: true})
	emit(&BedrockStreamEvent{StopReason: new("end_turn")})
	for _, r := range FinalizeBedrockStream(state, seq, &schemas.ResponsesResponseUsage{}, nil) {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.Item != nil {
			done = append(done, *r.Item)
		}
	}
	return done
}

// echoBetweenUserTurns is the next request a client builds from output: the items
// serialised and decoded, between two user turns.
func echoBetweenUserTurns(t *testing.T, output []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	t.Helper()
	raw, err := sonic.Marshal(output)
	require.NoError(t, err)
	var echoed []schemas.ResponsesMessage
	require.NoError(t, json.Unmarshal(raw, &echoed))
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	return append(append([]schemas.ResponsesMessage{user("hi")}, echoed...), user("again"))
}

// anthropicAssistantBlocks converts input for Anthropic's API and returns the assistant
// turn's blocks as JSON.
func anthropicAssistantBlocks(t *testing.T, input []schemas.ResponsesMessage) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	out, err := anthropic.ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: new(2048), Reasoning: &schemas.ResponsesParametersReasoning{Effort: new("high")}},
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(out.Messages), 2)
	raw, err := sonic.Marshal(out.Messages[1].Content.ContentBlocks)
	require.NoError(t, err)
	return string(raw)
}

// A Converse stream carries a Claude signature in encrypted_content. A turn continued on
// another Claude host must send it as the signature of the thinking it signs; it went out
// as redacted_thinking data instead, next to a thinking block with an empty signature.
func TestConverseStreamSignatureReplaysToAnthropicAsThinking(t *testing.T) {
	done := streamConverseReasoning(t, claudeConverseModel,
		&BedrockReasoningContentText{Text: new("plan")},
		&BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
	require.JSONEq(t, `[{"type":"thinking","thinking":"plan","signature":"`+claudeThinkingSig+`"},{"type":"text","text":"Hi"}]`,
		anthropicAssistantBlocks(t, echoBetweenUserTurns(t, done)))

	t.Run("display omitted: a signature with no text", func(t *testing.T) {
		done := streamConverseReasoning(t, claudeConverseModel, &BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
		require.JSONEq(t, `[{"type":"thinking","thinking":"","signature":"`+claudeThinkingSig+`"},{"type":"text","text":"Hi"}]`,
			anthropicAssistantBlocks(t, echoBetweenUserTurns(t, done)))
	})

	t.Run("an /anthropic stream opens it as a thinking block", func(t *testing.T) {
		// The item that opens the block already carries the signature when no text came first.
		state := NewBedrockResponsesStreamState()
		state.Model = new(claudeConverseModel)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		var starts []string
		seq := 0
		for _, chunk := range []*BedrockStreamEvent{
			{Role: new("assistant")},
			{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{ReasoningContent: &BedrockReasoningContentText{Signature: new(claudeThinkingSig)}}},
			{ContentBlockIndex: new(0), ContentBlockStop: true},
		} {
			responses, bErr, _ := chunk.ToBifrostResponsesStream(seq, state)
			require.Nil(t, bErr)
			seq += len(responses)
			for _, r := range responses {
				for _, event := range anthropic.ToAnthropicResponsesStreamResponse(ctx, r) {
					if event.Type == anthropic.AnthropicStreamEventTypeContentBlockStart && event.ContentBlock != nil {
						starts = append(starts, string(event.ContentBlock.Type))
					}
				}
			}
		}
		require.Equal(t, []string{"thinking"}, starts, "a signature must open the thinking block it signs")
	})
}

// A Converse stream delta can carry a block's signature with text, and a redacted blob can
// come on a later delta; the item that closes the block must keep either (customer report,
// responses.go "subsequent reasoning deltas").
func TestConverseStreamLaterDeltaKeepsReplayToken(t *testing.T) {
	t.Run("signature on the same delta as text", func(t *testing.T) {
		done := streamConverseReasoning(t, claudeConverseModel,
			&BedrockReasoningContentText{Text: new("pl")},
			&BedrockReasoningContentText{Text: new("an"), Signature: new(claudeThinkingSig)})
		content := replayToConverse(t, claudeConverseModel, done)
		require.Equal(t, claudeThinkingSig, content.Get("0.reasoningContent.reasoningText.signature").String(), "%s", content.Raw)
		require.Equal(t, "plan", content.Get("0.reasoningContent.reasoningText.text").String(), "%s", content.Raw)
	})
	t.Run("redacted blob on a later delta", func(t *testing.T) {
		done := streamConverseReasoning(t, claudeConverseModel,
			&BedrockReasoningContentText{Text: new("plan")},
			&BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)})
		content := replayToConverse(t, claudeConverseModel, done)
		require.Equal(t, claudeRedactedBlob1, content.Get("0.reasoningContent.redactedContent").String(), "%s", content.Raw)
	})
}

// Redacted thinking from Anthropic's API, InvokeModel or Vertex, continued on Converse:
// Converse takes it as redactedContent, the data base64-encoded once. Through Responses it
// went out as a signature; through Chat it was dropped.
func TestAnthropicRedactedThinkingReplaysToConverse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	anthropicTurn := &anthropic.AnthropicMessageResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []anthropic.AnthropicContentBlock{
			{Type: anthropic.AnthropicContentBlockTypeRedactedThinking, Data: new(claudeRedactedData1)},
			{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
		},
	}

	t.Run("responses", func(t *testing.T) {
		resp := anthropicTurn.ToBifrostResponsesResponse(ctx)
		content := replayToConverse(t, claudeConverseModel, resp.Output)
		require.Equal(t, claudeRedactedBlob1, content.Get("0.reasoningContent.redactedContent").String(), "%s", content.Raw)
		require.False(t, content.Get("0.reasoningContent.reasoningText").Exists(), "%s", content.Raw)
	})

	t.Run("chat", func(t *testing.T) {
		resp := anthropicTurn.ToBifrostChatResponse(ctx)
		raw, err := sonic.Marshal(resp.Choices[0].ChatNonStreamResponseChoice.Message)
		require.NoError(t, err)
		var echoed schemas.ChatMessage
		require.NoError(t, json.Unmarshal(raw, &echoed))
		replayed, err := convertMessage(context.Background(), claudeConverseModel, echoed, newBedrockDocNamer())
		require.NoError(t, err)
		wire, err := sonic.Marshal(replayed)
		require.NoError(t, err)
		require.Equal(t, claudeRedactedBlob1, gjson.GetBytes(wire, "content.0.reasoningContent.redactedContent").String(), "%s", wire)
	})
}

// An /anthropic client served by Converse gets redacted_thinking with Claude's own data, the
// value Anthropic's API, InvokeModel and Vertex take, and sending it back reaches Converse as
// AWS's original blob.
func TestAnthropicRouteGetsClaudeDataForConverseRedactedThinking(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
		Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
	}}}
	bifrostResp, err := resp.ToBifrostResponsesResponse(ctx, claudeConverseModel)
	require.NoError(t, err)
	rendered := anthropic.ToAnthropicResponsesResponse(ctx, bifrostResp)
	raw, err := sonic.Marshal(rendered.Content)
	require.NoError(t, err)
	require.Equal(t, claudeRedactedData1, gjson.GetBytes(raw, "0.data").String(), "%s", raw)
	require.Equal(t, claudeRedactedData2, gjson.GetBytes(raw, "2.data").String(), "%s", raw)
	require.NotContains(t, string(raw), schemas.ReasoningTokenLabelPrefix)

	next := &anthropic.AnthropicMessageRequest{
		Model:     "bedrock/" + claudeConverseModel,
		MaxTokens: 2048,
		Messages: []anthropic.AnthropicMessage{
			{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentStr: new("hi")}},
			{Role: anthropic.AnthropicMessageRoleAssistant, Content: anthropic.AnthropicContent{ContentBlocks: rendered.Content}},
			{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentStr: new("again")}},
		},
	}
	breq := next.ToBifrostResponsesRequest(ctx)
	breq.Model = claudeConverseModel
	out, err := ToBedrockResponsesRequest(ctx, breq)
	require.NoError(t, err)
	wire, err := sonic.Marshal(out.Messages)
	require.NoError(t, err)
	requireClaudeTurnReplayed(t, gjson.GetBytes(wire, "1.content"), true)
}

// TestClaudeTokenLabelsNeverReachAnUpstream drives Claude's reasoning tokens through every
// way they enter Bifrost and out to every upstream and native-route client that can receive
// them. Labels are Bifrost's own marking, so none may appear in a body that leaves the
// gateway, and a Claude host must get each token in the block it belongs to: a signature
// never as redacted data, redacted data never as a signature.
func TestClaudeTokenLabelsNeverReachAnUpstream(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	anthropicTurn := &anthropic.AnthropicMessageResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []anthropic.AnthropicContentBlock{
			{Type: anthropic.AnthropicContentBlockTypeRedactedThinking, Data: new(claudeRedactedData1)},
			{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new("plan"), Signature: new(claudeThinkingSig)},
			{Type: anthropic.AnthropicContentBlockTypeRedactedThinking, Data: new(claudeRedactedData2)},
			{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
		},
	}
	converseTurn := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
		Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
	}}}

	responsesSources := map[string]func(t *testing.T) []schemas.ResponsesMessage{
		"Anthropic response": func(t *testing.T) []schemas.ResponsesMessage {
			return anthropicTurn.ToBifrostResponsesResponse(ctx).Output
		},
		"Converse response": func(t *testing.T) []schemas.ResponsesMessage {
			out, err := converseTurn.ToBifrostResponsesResponse(ctx, claudeConverseModel)
			require.NoError(t, err)
			return out.Output
		},
		"Converse stream": func(t *testing.T) []schemas.ResponsesMessage {
			return streamClaudeRedactedTurn(t, claudeConverseModel)
		},
		"Converse stream, summarised thinking": func(t *testing.T) []schemas.ResponsesMessage {
			return streamConverseReasoning(t, claudeConverseModel,
				&BedrockReasoningContentText{Text: new("plan")}, &BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
		},
		"Codex-shaped replay of a Converse stream": func(t *testing.T) []schemas.ResponsesMessage {
			// Codex keeps only summary and encrypted_content on reasoning items.
			items := streamClaudeRedactedTurn(t, claudeConverseModel)
			for i := range items {
				if items[i].Type != nil && *items[i].Type == schemas.ResponsesMessageTypeReasoning {
					items[i].Content = nil
				}
			}
			return items
		},
		"an /anthropic client turn": func(t *testing.T) []schemas.ResponsesMessage {
			req := &anthropic.AnthropicMessageRequest{Model: "bedrock/" + claudeConverseModel, MaxTokens: 1024,
				Messages: []anthropic.AnthropicMessage{{Role: anthropic.AnthropicMessageRoleAssistant, Content: anthropic.AnthropicContent{ContentBlocks: anthropicTurn.Content}}}}
			return req.ToBifrostResponsesRequest(ctx).Input
		},
	}

	responsesSinks := map[string]func(t *testing.T, input []schemas.ResponsesMessage) any{
		"Anthropic API": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := anthropic.ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: input,
				Params: &schemas.ResponsesParameters{MaxOutputTokens: new(2048), Reasoning: &schemas.ResponsesParametersReasoning{Effort: new("high")}}})
			require.NoError(t, err)
			return out
		},
		"Converse, Claude": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: claudeConverseModel, Input: input})
			require.NoError(t, err)
			return out
		},
		"Converse, Nova": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: input})
			require.NoError(t, err)
			return out
		},
		"Converse, OpenAI model": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "openai.gpt-5.6-luna", Input: input})
			require.NoError(t, err)
			return out
		},
		"OpenAI": func(t *testing.T, input []schemas.ResponsesMessage) any {
			return openai.ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-5.4-mini", Input: input})
		},
		"Gemini": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := gemini.ToGeminiResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-3-flash-preview", Input: input})
			require.NoError(t, err)
			return out
		},
		"Cohere": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := cohere.ToCohereResponsesRequest(&schemas.BifrostResponsesRequest{Provider: schemas.Cohere, Model: "command-a-reasoning-08-2025", Input: input})
			require.NoError(t, err)
			return out
		},
		"/anthropic client": func(t *testing.T, input []schemas.ResponsesMessage) any {
			return anthropic.ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{Output: input})
		},
		"/bedrock converse client": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{Model: claudeConverseModel, Output: input})
			require.NoError(t, err)
			return out
		},
		"/bedrock invoke client": func(t *testing.T, input []schemas.ResponsesMessage) any {
			return toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{Output: input}, claudeConverseModel)
		},
	}

	for sourceName, source := range responsesSources {
		for sinkName, sink := range responsesSinks {
			t.Run(sourceName+" -> "+sinkName, func(t *testing.T) {
				requireNoLabelAndRightBlocks(t, sink(t, echoBetweenUserTurns(t, source(t))))
			})
		}
	}

	chatSources := map[string]func(t *testing.T) schemas.ChatMessage{
		"Anthropic response": func(t *testing.T) schemas.ChatMessage {
			return *anthropicTurn.ToBifrostChatResponse(ctx).Choices[0].ChatNonStreamResponseChoice.Message
		},
		"Converse response": func(t *testing.T) schemas.ChatMessage {
			out, err := converseTurn.ToBifrostChatResponse(context.Background(), claudeConverseModel)
			require.NoError(t, err)
			return *out.Choices[0].ChatNonStreamResponseChoice.Message
		},
		"a Converse stream bridged from Responses": func(t *testing.T) schemas.ChatMessage {
			messages := schemas.ToChatMessages(streamConverseReasoning(t, claudeConverseModel,
				&BedrockReasoningContentText{Text: new("plan")}, &BedrockReasoningContentText{Signature: new(claudeThinkingSig)}), nil)
			require.NotEmpty(t, messages)
			return messages[0]
		},
	}
	chatSinks := map[string]func(t *testing.T, req *schemas.BifrostChatRequest) any{
		"Anthropic API": func(t *testing.T, req *schemas.BifrostChatRequest) any {
			req.Provider, req.Model = schemas.Anthropic, "claude-sonnet-5-5"
			out, err := anthropic.ToAnthropicChatRequest(ctx, req)
			require.NoError(t, err)
			return out
		},
		"Converse, Claude": func(t *testing.T, req *schemas.BifrostChatRequest) any {
			req.Provider, req.Model = schemas.Bedrock, claudeConverseModel
			out, err := ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			return out
		},
		"OpenRouter": func(t *testing.T, req *schemas.BifrostChatRequest) any {
			req.Provider, req.Model = schemas.OpenRouter, "anthropic/claude-sonnet-5.5"
			return openai.ToOpenAIChatRequest(ctx, req)
		},
	}
	for sourceName, source := range chatSources {
		for sinkName, sink := range chatSinks {
			t.Run("chat: "+sourceName+" -> "+sinkName, func(t *testing.T) {
				raw, err := sonic.Marshal(source(t))
				require.NoError(t, err)
				var echoed schemas.ChatMessage
				require.NoError(t, json.Unmarshal(raw, &echoed))
				req := &schemas.BifrostChatRequest{
					Input: []schemas.ChatMessage{
						{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}},
						echoed,
						{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("again")}},
					},
					Params: &schemas.ChatParameters{MaxCompletionTokens: new(2048), Reasoning: &schemas.ChatReasoning{Effort: new("high")}},
				}
				requireNoLabelAndRightBlocks(t, sink(t, req))
			})
		}
	}
}

// requireNoLabelAndRightBlocks checks a body leaving the gateway: no Bifrost label, and on
// Anthropic and Converse shapes no Claude signature carried as redacted data or the reverse.
func requireNoLabelAndRightBlocks(t *testing.T, body any) {
	t.Helper()
	raw, err := sonic.Marshal(body)
	require.NoError(t, err)
	wire := string(raw)
	require.NotContains(t, wire, schemas.ReasoningTokenLabelPrefix, "a label left the gateway: %s", wire)
	require.NotContains(t, wire, "bifrost:converse_redacted", "%s", wire)
	redactedValues := map[string]bool{claudeRedactedData1: true, claudeRedactedData2: true, claudeRedactedBlob1: true, claudeRedactedBlob2: true}
	walkJSON(gjson.Parse(wire), func(object gjson.Result) {
		switch {
		case object.Get("type").String() == "redacted_thinking":
			require.NotEqual(t, claudeThinkingSig, object.Get("data").String(), "a signature sent as redacted data: %s", wire)
		case object.Get("type").String() == "thinking":
			require.False(t, redactedValues[object.Get("signature").String()], "redacted data sent as a signature: %s", wire)
		case object.Get("redactedContent").Exists():
			require.NotEqual(t, claudeThinkingSig, object.Get("redactedContent").String(), "a signature sent as redactedContent: %s", wire)
		case object.Get("reasoningText").Exists():
			require.False(t, redactedValues[object.Get("reasoningText.signature").String()], "redacted data sent as a signature: %s", wire)
		}
	})
}

func walkJSON(value gjson.Result, visit func(object gjson.Result)) {
	if value.IsObject() {
		visit(value)
	}
	if value.IsObject() || value.IsArray() {
		value.ForEach(func(_, child gjson.Result) bool {
			walkJSON(child, visit)
			return true
		})
	}
}

// Stream accumulators merge reasoning_details fragments by index. Every Bedrock fragment had
// index 0, so a turn of redacted, signed and redacted thinking merged into one detail whose
// data was both blobs concatenated. Each block keeps its own index, and the merged details
// replay block for block.
func TestConverseChatStreamReasoningDetailsKeepTheirBlock(t *testing.T) {
	state := NewBedrockStreamState()
	state.model = claudeConverseModel
	var fragments []schemas.ChatReasoningDetails
	for _, step := range []struct {
		block int
		delta BedrockReasoningContentText
	}{
		{0, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)}},
		{1, BedrockReasoningContentText{Text: new("plan")}},
		{1, BedrockReasoningContentText{Signature: new(claudeThinkingSig)}},
		{2, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob2)}},
	} {
		chunk, bErr, _ := (&BedrockStreamEvent{ContentBlockIndex: new(step.block), Delta: &BedrockContentBlockDelta{ReasoningContent: &step.delta}}).ToBifrostChatCompletionStream(state)
		require.Nil(t, bErr)
		fragments = append(fragments, chunk.Choices[0].ChatStreamResponseChoice.Delta.ReasoningDetails...)
	}
	indexes := make([]int, 0, len(fragments))
	for _, fragment := range fragments {
		indexes = append(indexes, fragment.Index)
	}
	require.Equal(t, []int{0, 1, 1, 2}, indexes)

	// Merge the way the stream accumulators do: text and data appended, signature kept.
	merged := map[int]*schemas.ChatReasoningDetails{}
	for _, fragment := range fragments {
		detail, ok := merged[fragment.Index]
		if !ok {
			merged[fragment.Index] = &fragment
			continue
		}
		appendTo := func(dst **string, add *string) {
			if add == nil {
				return
			}
			if *dst == nil {
				*dst = new(*add)
				return
			}
			*dst = new(**dst + *add)
		}
		appendTo(&detail.Text, fragment.Text)
		appendTo(&detail.Data, fragment.Data)
		if fragment.Signature != nil {
			detail.Signature = fragment.Signature
		}
	}
	msg := schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("Hi")},
		ChatAssistantMessage: &schemas.ChatAssistantMessage{}}
	for i := range len(merged) {
		msg.ChatAssistantMessage.ReasoningDetails = append(msg.ChatAssistantMessage.ReasoningDetails, *merged[i])
	}
	replayed, err := convertMessage(context.Background(), claudeConverseModel, msg, newBedrockDocNamer())
	require.NoError(t, err)
	wire, err := sonic.Marshal(replayed)
	require.NoError(t, err)
	requireClaudeTurnReplayed(t, gjson.GetBytes(wire, "content"), true)
}

// rsnBlob is a redactedContent blob shaped like an xAI or OpenAI token on Bedrock: canonical
// base64 of an rsn_ JWS. Only a Claude model's blob is labelled.
var rsnBlob = base64.StdEncoding.EncodeToString([]byte("rsn_eyJhbGciOiJFUzI1NiJ9.e30.c2ln"))

// Core sends a Bedrock alias's model_id as the request model. When that is an inference
// profile ARN, only the alias's model_name says which model answers. The response side decided
// from the ARN, which matches no family, so an xAI token behind the profile was labelled as Claude's.
func TestConverseLabelsReadTheResolvedModel(t *testing.T) {
	const profileARN = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc123"
	jsonBody := `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"redactedContent":"` + rsnBlob + `"}},{"text":"Hi"}]}},` +
		`"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`
	jsonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(jsonBody))
	}))
	defer jsonServer.Close()
	streamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		writeEventStreamEvent(t, w, "messageStart", []byte(`{"role":"assistant"}`))
		writeEventStreamEvent(t, w, "contentBlockDelta", []byte(`{"delta":{"reasoningContent":{"redactedContent":"`+rsnBlob+`"}},"contentBlockIndex":0}`))
		writeEventStreamEvent(t, w, "contentBlockStop", []byte(`{"contentBlockIndex":0}`))
		writeEventStreamEvent(t, w, "contentBlockDelta", []byte(`{"delta":{"text":"Hi"},"contentBlockIndex":1}`))
		writeEventStreamEvent(t, w, "contentBlockStop", []byte(`{"contentBlockIndex":1}`))
		writeEventStreamEvent(t, w, "messageStop", []byte(`{"stopReason":"end_turn"}`))
		writeEventStreamEvent(t, w, "metadata", []byte(`{"usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2},"metrics":{"latencyMs":1}}`))
	}))
	defer streamServer.Close()
	aliasCtx := func(target string) *schemas.BifrostContext {
		ctx := testBedrockCtx()
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "team-model", Config: &schemas.AliasConfig{ModelID: profileARN, ModelName: new(target)}})
		return ctx
	}
	responsesReq := func() *schemas.BifrostResponsesRequest {
		req := testResponsesRequest()
		req.Model = profileARN // what core's req.SetModel leaves for the provider
		return req
	}
	chatReq := func() *schemas.BifrostChatRequest {
		req := testChatRequest()
		req.Model = profileARN
		return req
	}
	carried := map[string]func(t *testing.T, target string) string{
		"responses": func(t *testing.T, target string) string {
			resp, bErr := newTestProviderWithServer(t, jsonServer).Responses(aliasCtx(target), testBedrockKey(), responsesReq())
			require.Nil(t, bErr)
			require.Equal(t, profileARN, resp.Model, "the reply names the model the request named, not model_name")
			return *resp.Output[0].ResponsesReasoning.EncryptedContent
		},
		"chat": func(t *testing.T, target string) string {
			resp, bErr := newTestProviderWithServer(t, jsonServer).ChatCompletion(aliasCtx(target), testBedrockKey(), chatReq())
			require.Nil(t, bErr)
			require.Equal(t, profileARN, resp.Model, "the reply names the model the request named, not model_name")
			return *resp.Choices[0].ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ReasoningDetails[0].Data
		},
		"responses stream": func(t *testing.T, target string) string {
			stream, bErr := newTestProviderWithServer(t, streamServer).ResponsesStream(aliasCtx(target), noopPostHookRunner, nil, testBedrockKey(), responsesReq())
			require.Nil(t, bErr)
			for chunk := range stream {
				require.Nil(t, chunk.BifrostError)
				if r := chunk.BifrostResponsesStreamResponse; r != nil && r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone &&
					r.Item != nil && r.Item.ResponsesReasoning != nil && r.Item.ResponsesReasoning.EncryptedContent != nil {
					return *r.Item.ResponsesReasoning.EncryptedContent
				}
			}
			t.Fatal("no reasoning item")
			return ""
		},
		"chat stream": func(t *testing.T, target string) string {
			stream, bErr := newTestProviderWithServer(t, streamServer).ChatCompletionStream(aliasCtx(target), noopPostHookRunner, nil, testBedrockKey(), chatReq())
			require.Nil(t, bErr)
			for chunk := range stream {
				require.Nil(t, chunk.BifrostError)
				if r := chunk.BifrostChatResponse; r != nil && len(r.Choices) > 0 && r.Choices[0].ChatStreamResponseChoice != nil &&
					r.Choices[0].ChatStreamResponseChoice.Delta != nil && len(r.Choices[0].ChatStreamResponseChoice.Delta.ReasoningDetails) > 0 {
					return *r.Choices[0].ChatStreamResponseChoice.Delta.ReasoningDetails[0].Data
				}
			}
			t.Fatal("no reasoning detail")
			return ""
		},
	}
	for name, carry := range carried {
		t.Run(name+": an xAI model behind an inference profile keeps its own token", func(t *testing.T) {
			require.Equal(t, rsnBlob, carry(t, "us.xai.grok-4.6"))
		})
		t.Run(name+": a Claude model behind an inference profile is labelled", func(t *testing.T) {
			data, ok := providerUtils.ClaudeRedactedDataFromConverse(rsnBlob)
			require.True(t, ok)
			require.Equal(t, claudeRedactedLabel(data), carry(t, claudeConverseModel))
		})
	}
}

// BenchmarkConverseChatStreamReasoningDeltas is the Chat stream conversion of one turn's
// reasoning deltas (redacted, thinking text, signature, redacted), with a fresh stream state.
func BenchmarkConverseChatStreamReasoningDeltas(b *testing.B) {
	type step struct {
		block int
		delta BedrockReasoningContentText
	}
	steps := []step{
		{0, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)}},
		{1, BedrockReasoningContentText{Text: new("plan")}},
		{1, BedrockReasoningContentText{Signature: new(claudeThinkingSig)}},
		{2, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob2)}},
	}
	events := make([]*BedrockStreamEvent, len(steps))
	for i := range steps {
		events[i] = &BedrockStreamEvent{ContentBlockIndex: new(steps[i].block), Delta: &BedrockContentBlockDelta{ReasoningContent: &steps[i].delta}}
	}
	b.ReportAllocs()
	for b.Loop() {
		state := NewBedrockStreamState()
		state.model = claudeConverseModel
		for _, event := range events {
			if _, bErr, _ := event.ToBifrostChatCompletionStream(state); bErr != nil {
				b.Fatal(bErr.Error.Message)
			}
		}
	}
}

// BenchmarkClaudeReasoningRoundTrip measures a Claude turn on each Bedrock flow the reasoning
// labels touch: the reply or stream converted for the client, and for replies the next request
// built from it. "thinking" is the common turn (one signed thinking block); "with redacted" adds
// two redacted thinking blocks, which Claude returns only when a safety system redacts reasoning.
// Inputs are wire shapes, so the same benchmark runs on a gateway without labels.
func BenchmarkClaudeReasoningRoundTrip(b *testing.B) {
	const model = "global.anthropic.claude-sonnet-5-5"
	const sig = "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMsignature"
	blobA := base64.StdEncoding.EncodeToString([]byte("EqQBCkYIBxgCKkCfirstRedactedThinkingPayload+/="))
	blobB := base64.StdEncoding.EncodeToString([]byte("Eu4CCnwIBRgCKkDsecondRedactedThinkingPayload=="))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	chatUser := func(text string) schemas.ChatMessage {
		return schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}
	}
	reasoning := func(index int, delta BedrockReasoningContentText) *BedrockStreamEvent {
		return &BedrockStreamEvent{ContentBlockIndex: new(index), Delta: &BedrockContentBlockDelta{ReasoningContent: &delta}}
	}
	stop := func(index int) *BedrockStreamEvent {
		return &BedrockStreamEvent{ContentBlockIndex: new(index), ContentBlockStop: true}
	}
	text := func(index int) *BedrockStreamEvent {
		return &BedrockStreamEvent{ContentBlockIndex: new(index), Delta: &BedrockContentBlockDelta{Text: new("Hi")}}
	}
	thinkingBlock := `{"reasoningContent":{"reasoningText":{"text":"plan","signature":"` + sig + `"}}}`
	for _, turn := range []struct {
		name   string
		blocks string
		stream []*BedrockStreamEvent
	}{
		{"thinking", thinkingBlock + `,{"text":"Hi"}`, []*BedrockStreamEvent{{Role: new("assistant")},
			reasoning(0, BedrockReasoningContentText{Text: new("plan")}), reasoning(0, BedrockReasoningContentText{Signature: new(sig)}), stop(0),
			text(1), stop(1), {StopReason: new("end_turn")}}},
		{"with redacted", `{"reasoningContent":{"redactedContent":"` + blobA + `"}},` + thinkingBlock +
			`,{"reasoningContent":{"redactedContent":"` + blobB + `"}},{"text":"Hi"}`, []*BedrockStreamEvent{{Role: new("assistant")},
			reasoning(0, BedrockReasoningContentText{RedactedContent: new(blobA)}), stop(0),
			reasoning(1, BedrockReasoningContentText{Text: new("plan")}), reasoning(1, BedrockReasoningContentText{Signature: new(sig)}), stop(1),
			reasoning(2, BedrockReasoningContentText{RedactedContent: new(blobB)}), stop(2),
			text(3), stop(3), {StopReason: new("end_turn")}}},
	} {
		var reply BedrockConverseResponse
		if err := sonic.Unmarshal([]byte(`{"output":{"message":{"role":"assistant","content":[`+turn.blocks+`]}},`+
			`"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":20,"totalTokens":30}}`), &reply); err != nil {
			b.Fatal(err)
		}
		streamResponses := func() []*schemas.BifrostResponsesStreamResponse {
			state := NewBedrockResponsesStreamState()
			state.Model = new(model)
			var out []*schemas.BifrostResponsesStreamResponse
			for _, event := range turn.stream {
				events, bErr, _ := event.ToBifrostResponsesStream(len(out), state)
				if bErr != nil {
					b.Fatal(bErr.Error.Message)
				}
				out = append(out, events...)
			}
			out = append(out, FinalizeBedrockStream(state, len(out), &schemas.ResponsesResponseUsage{}, nil)...)
			releaseBedrockResponsesStreamState(state)
			return out
		}
		b.Run(turn.name+"/converse reply to responses and back", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp, err := reply.ToBifrostResponsesResponse(ctx, model)
				if err != nil {
					b.Fatal(err)
				}
				input := append(append([]schemas.ResponsesMessage{user("q")}, resp.Output...), user("next"))
				if _, _, err := ConvertBifrostMessagesToBedrockMessages(ctx, model, input, false); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(turn.name+"/converse reply to chat and back", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp, err := reply.ToBifrostChatResponse(ctx, model)
				if err != nil {
					b.Fatal(err)
				}
				req := &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: model,
					Input: []schemas.ChatMessage{chatUser("q"), *resp.Choices[0].Message, chatUser("next")}}
				if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(turn.name+"/converse reply to invoke reply", func(b *testing.B) {
			resp, err := reply.ToBifrostResponsesResponse(ctx, model)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = toBedrockInvokeAnthropicResponse(resp, model)
			}
		})
		b.Run(turn.name+"/converse stream to responses", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = streamResponses()
			}
		})
		b.Run(turn.name+"/converse stream to chat", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				state := NewBedrockStreamState()
				state.model = model
				for _, event := range turn.stream {
					if _, bErr, _ := event.ToBifrostChatCompletionStream(state); bErr != nil {
						b.Fatal(bErr.Error.Message)
					}
				}
			}
		})
		b.Run(turn.name+"/converse stream to invoke stream", func(b *testing.B) {
			events := streamResponses()
			b.ReportAllocs()
			for b.Loop() {
				streamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				for _, event := range events {
					if _, err := toAnthropicInvokeStreamBytes(streamCtx, event); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// Each form a Claude thinking item comes back in from Responses clients reaches Claude on
// Bedrock as the one signed thinking block it came from: the stored histories of every
// earlier release (content only), the clients that rebuild items from summary and
// encrypted_content (Codex, LangChain streaming, the AI SDK), pass-through clients (every
// field), and the clients that keep content text but not its signature (Codex, pydantic-ai).
func TestEveryClaudeThinkingReplayShapeReachesBedrockSigned(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	label := new(claudeSignatureLabel(claudeThinkingSig))
	for _, text := range []string{"plan", ""} {
		summary := []schemas.ResponsesReasoningSummary{}
		if text != "" {
			summary = []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: text}}
		}
		content := func(signature *string) *schemas.ResponsesMessageContent {
			return &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock(text, signature)}}
		}
		shapes := map[string]schemas.ResponsesMessage{
			"content only":                              {Content: content(new(claudeThinkingSig)), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}},
			"summary and encrypted_content":             {ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}},
			"every field":                               {Content: content(new(claudeThinkingSig)), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}},
			"unsigned content beside encrypted_content": {Content: content(nil), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: label}},
			"unsigned content, empty summary":           {Content: content(nil), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: label}},
		}
		for name, item := range shapes {
			item.ID, item.Type = new("rs_1"), new(schemas.ResponsesMessageTypeReasoning)
			sinks := map[string]func(t *testing.T) gjson.Result{
				"converse": func(t *testing.T) gjson.Result {
					return replayToConverse(t, claudeConverseModel, []schemas.ResponsesMessage{item, {Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{ContentStr: new("Hi")}}})
				},
				"invoke": func(t *testing.T) gjson.Result {
					raw, err := sonic.Marshal(item)
					require.NoError(t, err)
					var echoed schemas.ResponsesMessage
					require.NoError(t, json.Unmarshal(raw, &echoed))
					req := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.anthropic.claude-opus-5-5", Input: []schemas.ResponsesMessage{
						{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}},
						echoed,
						{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("again")}},
					}}
					body, bErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, (&BedrockProvider{}).invokeBuildConfig(req.Model, false, true, nil))
					require.Nil(t, bErr)
					return gjson.GetBytes(body, "messages.1.content")
				},
			}
			for sinkName, sink := range sinks {
				t.Run(sinkName+"/"+name+"/text="+text, func(t *testing.T) {
					var signed []gjson.Result
					for _, block := range sink(t).Array() {
						if rt := block.Get("reasoningContent.reasoningText"); rt.Exists() {
							signed = append(signed, rt)
						} else if block.Get("type").String() == "thinking" {
							signed = append(signed, block.Get("@this"))
						} else {
							require.False(t, block.Get("reasoningContent.redactedContent").Exists() || block.Get("type").String() == "redacted_thinking",
								"a signature replayed as redacted thinking: %s", block.Raw)
						}
					}
					require.Len(t, signed, 1, "one signed thinking block: %v", signed)
					require.Equal(t, claudeThinkingSig, signed[0].Get("signature").String(), "%s", signed[0].Raw)
					thinking := signed[0].Get("text")
					if !thinking.Exists() {
						thinking = signed[0].Get("thinking")
					}
					require.Equal(t, text, thinking.String(), "%s", signed[0].Raw)
				})
			}
		}
	}
}

// A conversation that moves from Claude to another model family carries Claude's reasoning
// in its history. The other model can verify none of it, and forwarding the token costs a
// 400 and the fail-soft strip-and-retry on every such turn, so a non-Claude target gets
// none of Claude's reasoning items. A Claude model behind an OpenAI-shaped host still gets
// the token, which is gated by model family and not by host.
// claudeBase64Sig and claudeBase64Data are a Claude signature and redacted data in the
// standard base64 Claude returns them in.
const (
	claudeBase64Sig  = "EqQBCkYIBxgCKkBjbGF1ZGUtdGhpbmtpbmctc2lnbmF0dXJlLWJ5dGVzAA=="
	claudeBase64Data = "EmwKAhgBEgxjbGF1ZGUtcmVkYWN0ZWQtdGhpbmtpbmctZGF0YQ=="
)

func TestClaudeReasoningIsNotSentToOtherModelFamilies(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	anthropicTurn := &anthropic.AnthropicMessageResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []anthropic.AnthropicContentBlock{
			{Type: anthropic.AnthropicContentBlockTypeRedactedThinking, Data: new(claudeRedactedData1)},
			{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new("plan"), Signature: new(claudeThinkingSig)},
			{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
		},
	}
	sources := map[string]func(t *testing.T) []schemas.ResponsesMessage{
		"Anthropic response": func(t *testing.T) []schemas.ResponsesMessage {
			return anthropicTurn.ToBifrostResponsesResponse(ctx).Output
		},
		"Converse response": func(t *testing.T) []schemas.ResponsesMessage {
			out, err := (&BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
				Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
			}}}).ToBifrostResponsesResponse(ctx, claudeConverseModel)
			require.NoError(t, err)
			return out.Output
		},
		"Converse stream": func(t *testing.T) []schemas.ResponsesMessage {
			return streamClaudeRedactedTurn(t, claudeConverseModel)
		},
		"Converse stream, summarised thinking": func(t *testing.T) []schemas.ResponsesMessage {
			return streamConverseReasoning(t, claudeConverseModel,
				&BedrockReasoningContentText{Text: new("plan")}, &BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
		},
		// Claude's real signatures and redacted data are standard base64, which a converter
		// that decodes a token of its own (Gemini's thought signatures) would accept.
		"Anthropic response, base64 tokens": func(t *testing.T) []schemas.ResponsesMessage {
			return (&anthropic.AnthropicMessageResponse{ID: "msg_2", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
				Content: []anthropic.AnthropicContentBlock{
					{Type: anthropic.AnthropicContentBlockTypeRedactedThinking, Data: new(claudeBase64Data)},
					{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new("plan"), Signature: new(claudeBase64Sig)},
					{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
				}}).ToBifrostResponsesResponse(ctx).Output
		},
		"Converse stream, base64 signature": func(t *testing.T) []schemas.ResponsesMessage {
			return streamConverseReasoning(t, claudeConverseModel,
				&BedrockReasoningContentText{Text: new("plan")}, &BedrockReasoningContentText{Signature: new(claudeBase64Sig)})
		},
	}
	request := func(provider schemas.ModelProvider, model string, input []schemas.ResponsesMessage) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: provider, Model: model, Input: input,
			Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: new("high")}}}
	}
	sinks := map[string]func(t *testing.T, input []schemas.ResponsesMessage) any{
		"OpenAI": func(t *testing.T, input []schemas.ResponsesMessage) any {
			return openai.ToOpenAIResponsesRequest(ctx, request(schemas.OpenAI, "gpt-5.4-mini", input))
		},
		"Gemini": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := gemini.ToGeminiResponsesRequest(ctx, request(schemas.Gemini, "gemini-3-flash-preview", input))
			require.NoError(t, err)
			return out
		},
		"Gemini interactions": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := gemini.ToGeminiInteractionsRequest(request(schemas.Gemini, "gemini-3-flash-preview", input))
			require.NoError(t, err)
			return out
		},
		"Cohere": func(t *testing.T, input []schemas.ResponsesMessage) any {
			out, err := cohere.ToCohereResponsesRequest(request(schemas.Cohere, "command-a-reasoning-08-2025", input))
			require.NoError(t, err)
			return out
		},
	}
	claudeTokens := []string{claudeThinkingSig, claudeRedactedData1, claudeRedactedData2, claudeRedactedBlob1, claudeRedactedBlob2, claudeBase64Sig, claudeBase64Data}
	for sourceName, source := range sources {
		for sinkName, sink := range sinks {
			t.Run(sourceName+" -> "+sinkName, func(t *testing.T) {
				raw, err := sonic.Marshal(sink(t, echoBetweenUserTurns(t, source(t))))
				require.NoError(t, err)
				for _, token := range claudeTokens {
					require.NotContains(t, string(raw), token, "a Claude token reached a %s upstream: %s", sinkName, raw)
				}
				require.Contains(t, string(raw), "again", "the rest of the conversation is kept: %s", raw)
			})
		}
		t.Run(sourceName+" -> Claude on OpenRouter", func(t *testing.T) {
			// OpenAI-shaped hosts already send encrypted_content to OpenAI reasoning models
			// only; what the family gate keeps here is the item itself.
			raw, err := sonic.Marshal(openai.ToOpenAIResponsesRequest(ctx, request(schemas.OpenRouter, "anthropic/claude-sonnet-5.5", echoBetweenUserTurns(t, source(t)))))
			require.NoError(t, err)
			require.Contains(t, string(raw), `"type":"reasoning"`, "a Claude model keeps its reasoning items on any host: %s", raw)
		})
	}
}

// requireSDKAccumulatesReasoning checks a stream on the wire the way the OpenAI SDKs' stream
// helpers (openai-node responses.stream()) accumulate it: each event names an item that was
// added, a summary part is added before any event for it, a reasoning content part is added
// at the end of its item's content, and every delta is a string.
func requireSDKAccumulatesReasoning(t *testing.T, responses []*schemas.BifrostResponsesStreamResponse) {
	t.Helper()
	items := map[int64]string{}
	summaryParts := map[int64]int64{}
	contentParts := map[int64]int64{}
	for _, response := range responses {
		wire := response.WithDefaults()
		if wire == nil {
			continue
		}
		raw, err := sonic.Marshal(wire)
		require.NoError(t, err)
		event := gjson.ParseBytes(raw)
		index := event.Get("output_index").Int()
		if id := event.Get("item_id"); id.Exists() {
			require.Equal(t, items[index], id.String(), "event names another item: %s", raw)
		}
		switch event.Get("type").String() {
		case "response.output_item.added":
			require.Equal(t, int64(len(items)), index, "missing output at index: %s", raw)
			items[index] = event.Get("item.id").String()
		case "response.reasoning_summary_part.added":
			require.Equal(t, summaryParts[index], event.Get("summary_index").Int(), "missing content at index: %s", raw)
			summaryParts[index]++
		case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			require.Less(t, event.Get("summary_index").Int(), summaryParts[index], "missing content at index: %s", raw)
			if event.Get("type").String() == "response.reasoning_summary_text.delta" {
				require.Equal(t, gjson.String, event.Get("delta").Type, "delta must be a string: %s", raw)
			}
		case "response.content_part.added":
			if event.Get("part.type").String() == "reasoning_text" {
				require.Equal(t, contentParts[index], event.Get("content_index").Int(), "missing content at index: %s", raw)
				contentParts[index]++
			}
		}
	}
}

// Converse's Claude thinking streams as the OpenAI Responses events for a summarised
// reasoning item, and its output_item.done item carries the same replay fields as every
// other Claude path: content with the signed text, the text in summary, the labelled
// signature in encrypted_content.
func TestConverseStreamClaudeThinkingEventsFollowTheSpec(t *testing.T) {
	for name, deltas := range map[string][]*BedrockReasoningContentText{
		"text then signature": {{Text: new("plan")}, {Signature: new(claudeThinkingSig)}},
		"signature with text": {{Text: new("pl")}, {Text: new("an"), Signature: new(claudeThinkingSig)}},
		"display omitted":     {{Signature: new(claudeThinkingSig)}},
		"text signed at once": {{Text: new("plan"), Signature: new(claudeThinkingSig)}},
		"redacted thinking":   {{RedactedContent: new(claudeRedactedBlob1)}},
	} {
		t.Run(name, func(t *testing.T) {
			state := NewBedrockResponsesStreamState()
			state.Model = new(claudeConverseModel)
			var responses []*schemas.BifrostResponsesStreamResponse
			emit := func(chunk *BedrockStreamEvent) {
				converted, bErr, _ := chunk.ToBifrostResponsesStream(len(responses), state)
				require.Nil(t, bErr)
				responses = append(responses, converted...)
			}
			emit(&BedrockStreamEvent{Role: new("assistant")})
			for _, delta := range deltas {
				emit(&BedrockStreamEvent{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{ReasoningContent: delta}})
			}
			emit(&BedrockStreamEvent{ContentBlockIndex: new(1), Delta: &BedrockContentBlockDelta{Text: new("Hi")}})
			emit(&BedrockStreamEvent{StopReason: new("end_turn")})
			responses = append(responses, FinalizeBedrockStream(state, len(responses), &schemas.ResponsesResponseUsage{}, nil)...)
			requireSDKAccumulatesReasoning(t, responses)

			var done []schemas.ResponsesMessage
			for _, r := range responses {
				require.False(t, r.Part != nil && r.Part.Type == schemas.ResponsesOutputMessageContentTypeReasoning,
					"reasoning streams as a summary part, not a content part: %s", r.Type)
				if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.Item != nil && *r.Item.Type == schemas.ResponsesMessageTypeReasoning {
					done = append(done, *r.Item)
				}
			}
			// What a client streams is the thinking text: the summary deltas add up to it.
			streamed := ""
			for _, r := range responses {
				if r.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta && r.Delta != nil {
					streamed += *r.Delta
				}
			}
			if deltas[0].RedactedContent != nil {
				require.Empty(t, streamed, "redacted thinking streams no text")
				requireReplayableClaudeReasoning(t, done, map[string]string{}, []string{claudeRedactedData1})
				return
			}
			text := ""
			for _, delta := range deltas {
				if delta.Text != nil {
					text += *delta.Text
				}
			}
			require.Equal(t, text, streamed, "the summary deltas build the thinking text")
			requireReplayableClaudeReasoning(t, done, map[string]string{claudeThinkingSig: text}, nil)
		})
	}
}

// A chat client served through the Responses API (a chat request routed to Responses, the
// MCP agent) gets Claude's turn bridged by schemas.ToChatMessages, and replays its
// reasoning_details on the next turn. Each signed thinking block reaches Claude once.
func TestClaudeResponsesTurnBridgedToChatReplaysOnce(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	turn := &anthropic.AnthropicMessageResponse{ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []anthropic.AnthropicContentBlock{
			{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new("plan"), Signature: new(claudeThinkingSig)},
			{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
		}}
	chat := turn.ToBifrostResponsesResponse(ctx).ToBifrostChatResponse()
	raw, err := sonic.Marshal(chat.Choices[0].ChatNonStreamResponseChoice.Message)
	require.NoError(t, err)
	var echoed schemas.ChatMessage
	require.NoError(t, json.Unmarshal(raw, &echoed))
	request := func(provider schemas.ModelProvider, model string) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: provider, Model: model, Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}},
			echoed,
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("again")}},
		}, Params: &schemas.ChatParameters{MaxCompletionTokens: new(2048), Reasoning: &schemas.ChatReasoning{Effort: new("high")}}}
	}
	t.Run("Anthropic", func(t *testing.T) {
		out, err := anthropic.ToAnthropicChatRequest(ctx, request(schemas.Anthropic, "claude-sonnet-5-5"))
		require.NoError(t, err)
		wire, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(wire), claudeThinkingSig), "%s", wire)
	})
	t.Run("Converse", func(t *testing.T) {
		out, err := ToBedrockChatCompletionRequest(ctx, request(schemas.Bedrock, claudeConverseModel))
		require.NoError(t, err)
		wire, err := sonic.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(wire), claudeThinkingSig), "%s", wire)
	})
}

// TestConverseReplayKeepsClaudeSignatureForAnOpaqueModel covers Claude reached through an
// application inference profile ARN, which names no model: bare, or through an alias whose
// model_family says Claude but whose model_name is unset. Claude verifies the signature on
// every thinking block it is handed back, so the replay must keep it. A model Bifrost does
// recognise keeps its own rule: Nova gets no signature, and unsigned thinking stays unsigned.
func TestConverseReplayKeepsClaudeSignatureForAnOpaqueModel(t *testing.T) {
	const profileARN = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc123"
	plain := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	familyAlias := func() *schemas.BifrostContext {
		ctx := plain()
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "team-model",
			Config: &schemas.AliasConfig{ModelID: profileARN, ModelFamily: new(schemas.ModelFamilyAnthropic)}})
		return ctx
	}
	user := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: new("q")}}
	labelled := schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
		Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("plan", nil)}},
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}}, EncryptedContent: new(claudeSignatureLabel(claudeThinkingSig))}}
	onContent := schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
		Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("plan", new(claudeThinkingSig))}},
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}}
	unsigned := schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
		Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("plan", nil)}},
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}}
	answer := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("Hi")}}}}

	thinkingOf := func(t *testing.T, ctx *schemas.BifrostContext, model string, item schemas.ResponsesMessage) *BedrockReasoningContentText {
		t.Helper()
		msgs, _, err := ConvertBifrostMessagesToBedrockMessages(ctx, model, []schemas.ResponsesMessage{user, item, answer, user}, false)
		require.NoError(t, err)
		require.Len(t, msgs, 3)
		for _, block := range msgs[1].Content {
			if block.ReasoningContent != nil && block.ReasoningContent.ReasoningText != nil {
				return block.ReasoningContent.ReasoningText
			}
		}
		return nil
	}
	for name, tc := range map[string]struct {
		ctx   *schemas.BifrostContext
		model string
	}{
		"bare inference profile ARN":            {plain(), profileARN},
		"ARN alias with model_family anthropic": {familyAlias(), profileARN},
		"Claude model id (unchanged)":           {plain(), claudeConverseModel},
	} {
		for shape, item := range map[string]schemas.ResponsesMessage{"signature in the label": labelled, "signature on the content block": onContent} {
			got := thinkingOf(t, tc.ctx, tc.model, item)
			require.NotNil(t, got, "%s, %s: thinking dropped", name, shape)
			require.NotNil(t, got.Signature, "%s, %s: signature dropped", name, shape)
			require.Equal(t, claudeThinkingSig, *got.Signature, "%s, %s", name, shape)
			require.Equal(t, "plan", *got.Text, "%s, %s", name, shape)
		}
	}

	t.Run("a recognised model keeps its own rule", func(t *testing.T) {
		if got := thinkingOf(t, plain(), "us.amazon.nova-pro-v1:0", labelled); got != nil {
			require.Nil(t, got.Signature, "Nova verifies no signature and takes none")
		}
		got := thinkingOf(t, plain(), profileARN, unsigned)
		require.NotNil(t, got, "unsigned thinking still replays to an opaque model")
		require.Nil(t, got.Signature)
		require.Equal(t, "plan", *got.Text)
	})

	t.Run("chat replay", func(t *testing.T) {
		for name, ctx := range map[string]*schemas.BifrostContext{"bare ARN": plain(), "family alias": familyAlias()} {
			req := &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: profileARN, Params: &schemas.ChatParameters{}, Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("q")}},
				{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("Hi")}, ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ReasoningDetails: []schemas.ChatReasoningDetails{{Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: new(claudeSignatureLabel(claudeThinkingSig))}}}},
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("q2")}},
			}}
			out, err := ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			wire, err := sonic.Marshal(out.Messages[1].Content)
			require.NoError(t, err)
			require.Contains(t, string(wire), `"signature":"`+claudeThinkingSig+`"`, "%s: %s", name, wire)
		}
	})
}

// TestConverseReplayGivesClaudeSignatureOnlyToModelsThatKeepIt pins that a model which takes
// no reasoning signature (Nova, DeepSeek) gets Claude's thinking text without Claude's
// signature, whichever shape the item comes back in. A Claude item carries its signature in
// its label and its text in summary, and that shape takes the item-token path, which must
// strip the signature as the content-block path always has.
func TestConverseReplayGivesClaudeSignatureOnlyToModelsThatKeepIt(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	anthropicTurn := func(thinking string) []schemas.ResponsesMessage {
		return (&anthropic.AnthropicMessageResponse{ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
			Content: []anthropic.AnthropicContentBlock{
				{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new(thinking), Signature: new(claudeThinkingSig)},
				{Type: anthropic.AnthropicContentBlockTypeText, Text: new("Hi")},
			}}).ToBifrostResponsesResponse(ctx).Output
	}
	converseTurn := func(t *testing.T) []schemas.ResponsesMessage {
		out, err := (&BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{Role: BedrockMessageRoleAssistant,
			Content: []BedrockContentBlock{
				{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new("plan"), Signature: new(claudeThinkingSig)}}},
				{Text: new("Hi")},
			}}}}).ToBifrostResponsesResponse(ctx, claudeConverseModel)
		require.NoError(t, err)
		return out.Output
	}
	answer := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("Hi")}}}}
	item := func(content *schemas.ResponsesMessageContent, summary []schemas.ResponsesReasoningSummary, encrypted *string) []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning), Content: content,
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: encrypted}}, answer}
	}
	text := func(signature *string) *schemas.ResponsesMessageContent {
		return &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock("plan", signature)}}
	}
	sources := map[string]struct {
		turn     func(t *testing.T) []schemas.ResponsesMessage
		thinking string
	}{
		"Anthropic reply": {func(*testing.T) []schemas.ResponsesMessage { return anthropicTurn("plan") }, "plan"},
		"Anthropic reply, thinking display omitted": {func(*testing.T) []schemas.ResponsesMessage { return anthropicTurn("") }, ""},
		"Converse reply": {converseTurn, "plan"},
		"Converse stream": {func(t *testing.T) []schemas.ResponsesMessage {
			return streamConverseReasoning(t, claudeConverseModel, &BedrockReasoningContentText{Text: new("plan")}, &BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
		}, "plan"},
		"text beside the label (Codex)": {func(*testing.T) []schemas.ResponsesMessage {
			return item(text(nil), []schemas.ResponsesReasoningSummary{}, new(claudeSignatureLabel(claudeThinkingSig)))
		}, "plan"},
		"signature on the content block (v2.10 shape)": {func(*testing.T) []schemas.ResponsesMessage {
			return item(text(new(claudeThinkingSig)), []schemas.ResponsesReasoningSummary{}, nil)
		}, "plan"},
	}
	for name, source := range sources {
		for _, model := range []string{"us.amazon.nova-pro-v1:0", "us.deepseek.r1-v1:0"} {
			content := replayToConverse(t, model, source.turn(t))
			require.NotContains(t, content.Raw, claudeThinkingSig, "%s -> %s: Claude's signature reached a model that takes none: %s", name, model, content.Raw)
			if source.thinking != "" {
				require.Contains(t, content.Raw, `"text":"`+source.thinking+`"`, "%s -> %s: the thinking text is still replayed: %s", name, model, content.Raw)
			}
		}
		content := replayToConverse(t, claudeConverseModel, source.turn(t))
		require.Contains(t, content.Raw, claudeThinkingSig, "%s -> Claude: the signature still goes to Claude: %s", name, content.Raw)
	}
}

// TestConverseClaudeSignatureNeverDependsOnInclude pins that a Claude thinking item carries
// its labelled signature whether or not the request asked for
// include: ["reasoning.encrypted_content"]. OpenAI gates encrypted reasoning on it, but the
// Claude signature is required to replay the turn, and the AI SDK sends no include for a
// model id it does not know as OpenAI's.
func TestConverseClaudeSignatureNeverDependsOnInclude(t *testing.T) {
	body := `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"plan","signature":"` + claudeThinkingSig + `"}}},{"text":"Hi"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	for name, params := range map[string]*schemas.ResponsesParameters{
		"no parameters":             nil,
		"no include":                {},
		"include without reasoning": {Include: []string{"web_search_call.action.sources"}},
		"include with reasoning":    {Include: []string{"reasoning.encrypted_content"}},
	} {
		req := testResponsesRequest()
		req.Model = claudeConverseModel
		req.Params = params
		resp, bErr := newTestProviderWithServer(t, ts).Responses(testBedrockCtx(), testBedrockKey(), req)
		require.Nil(t, bErr, name)
		require.NotEmpty(t, resp.Output, name)
		reasoning := resp.Output[0].ResponsesReasoning
		require.NotNil(t, reasoning, name)
		require.NotNil(t, reasoning.EncryptedContent, "%s: the signature must not depend on include", name)
		require.Equal(t, claudeSignatureLabel(claudeThinkingSig), *reasoning.EncryptedContent, name)
	}
}
