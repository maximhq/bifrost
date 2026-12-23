package utils

import (
	"encoding/base64"
	"slices"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// The reasoning-token label grammar (schemas.ReasoningTokenLabelPrefix) lives in core/schemas,
// which the Responses and Chat converters there read too. These helpers apply it to Claude.

// ClaudeThinkingOutputItems puts the Claude thinking items of a Responses output in the
// one shape every Claude host and stream mode returns (ClaudeThinkingItem). Each signed
// thinking block becomes an item of its own: the first keeps the item's id, the rest add
// "_<n>" to it, as the stream numbers them. A thinking item is a reasoning item holding only
// signed reasoning_text blocks and no summary or encrypted_content, as the provider
// converters build it; other items are left alone. output is changed in place, and
// reallocated only when an item splits.
func ClaudeThinkingOutputItems(output []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	var split []schemas.ResponsesMessage
	for i := range output {
		item := &output[i]
		if !isClaudeThinkingItem(item) {
			if split != nil {
				split = append(split, *item)
			}
			continue
		}
		blocks := item.Content.ContentBlocks
		if len(blocks) == 1 && split == nil {
			ClaudeThinkingItem(item, *blocks[0].Text, *blocks[0].Signature)
			continue
		}
		if split == nil {
			split = make([]schemas.ResponsesMessage, i, len(output)+len(blocks)-1)
			copy(split, output[:i])
		}
		for j := range blocks {
			part := *item
			if j > 0 && item.ID != nil {
				part.ID = new(*item.ID + "_" + strconv.Itoa(j))
			}
			ClaudeThinkingItem(&part, *blocks[j].Text, *blocks[j].Signature)
			split = append(split, part)
		}
	}
	if split == nil {
		return output
	}
	return split
}

// isClaudeThinkingItem reports whether item holds only signed reasoning_text blocks and no
// other reasoning field (see ClaudeThinkingOutputItems).
func isClaudeThinkingItem(item *schemas.ResponsesMessage) bool {
	if item.Type == nil || *item.Type != schemas.ResponsesMessageTypeReasoning || item.Content == nil || len(item.Content.ContentBlocks) == 0 {
		return false
	}
	if item.ResponsesReasoning != nil && (item.ResponsesReasoning.EncryptedContent != nil || len(item.ResponsesReasoning.Summary) > 0) {
		return false
	}
	for _, block := range item.Content.ContentBlocks {
		if block.Type != schemas.ResponsesOutputMessageContentTypeReasoning || block.Text == nil || block.Signature == nil || *block.Signature == "" {
			return false
		}
	}
	return true
}

// ClaudeThinkingItem fills item with one Claude thinking block, the shape every Claude host
// returns on the Responses wire, stream or not. A signed block's text is a summary of
// Claude's reasoning (Claude never returns its raw chain of thought), so it goes in summary,
// where the Responses spec puts reasoning a client may show; reasoning_text content is the
// raw chain of thought of open-weight models. Its signature goes, labelled, in
// encrypted_content, the field the spec defines for opaque state to send back. The text
// appears once: no content block. Empty text (thinking display "omitted") gives an empty
// summary. An unsigned block (a host that signs none) keeps its text in content, with an
// empty summary, as raw reasoning does.
func ClaudeThinkingItem(item *schemas.ResponsesMessage, text, signature string) {
	item.ResponsesReasoning = &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}
	if signature == "" {
		item.Content = &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type: schemas.ResponsesOutputMessageContentTypeReasoning,
			Text: new(text),
		}}}
		return
	}
	item.Content = nil
	if text != "" {
		item.ResponsesReasoning.Summary = append(item.ResponsesReasoning.Summary, schemas.ResponsesReasoningSummary{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: text})
	}
	item.ResponsesReasoning.EncryptedContent = new(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature))
}

// LabelClaudeRedactedData labels the data of a redacted_thinking block that arrived on an
// Anthropic-format surface, where unmarked data is Claude's. Data Bifrost marked as another
// provider's token (ReasoningItemIDMarker, ThoughtSignatureCallMarker) and data already
// labelled come back unchanged.
func LabelClaudeRedactedData(data string) string {
	if data == "" || strings.HasPrefix(data, schemas.ReasoningTokenLabelPrefix) ||
		strings.HasPrefix(data, ReasoningItemIDMarker) || strings.HasPrefix(data, ThoughtSignatureCallMarker) {
		return data
	}
	return schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, data)
}

// ClaudeRedactedDataFromConverse returns the redacted_thinking data a Bedrock Converse
// redactedContent blob holds: Converse base64-encodes Anthropic's data once. It returns
// false for a blob that does not decode, or would not encode back to the same bytes, since
// its replay could then not hand AWS what it sent.
func ClaudeRedactedDataFromConverse(blob string) (string, bool) {
	data, err := base64.StdEncoding.DecodeString(blob)
	if err != nil || len(data) == 0 || base64.StdEncoding.EncodeToString(data) != blob {
		return "", false
	}
	return string(data), true
}

// ConverseRedactedContentFromClaudeData is the redactedContent blob Converse takes for
// Claude's redacted_thinking data.
func ConverseRedactedContentFromClaudeData(data string) string {
	return base64.StdEncoding.EncodeToString([]byte(data))
}

// ReasoningDetailsWithTokenPayloads returns details with every labelled Data replaced by
// the token it carries, for an upstream that takes reasoning_details as they are. It
// returns details itself when nothing is labelled.
func ReasoningDetailsWithTokenPayloads(details []schemas.ChatReasoningDetails) []schemas.ChatReasoningDetails {
	var out []schemas.ChatReasoningDetails
	for i := range details {
		if details[i].Data == nil || !strings.HasPrefix(*details[i].Data, schemas.ReasoningTokenLabelPrefix) {
			continue
		}
		if out == nil {
			out = slices.Clone(details)
		}
		out[i].Data = new(schemas.ReasoningTokenPayload(*details[i].Data))
	}
	if out == nil {
		return details
	}
	return out
}

// WithoutClaudeReasoningItems returns input without its reasoning items that carry a
// labelled Claude token, when model is not Claude. A conversation that moves from Claude
// to another model family keeps Claude's reasoning in its history; no other model can
// verify a Claude token, and forwarding one costs a 400 and the fail-soft strip-and-retry
// on every such turn. The gate is the model family, not the host: OpenRouter, Bedrock,
// Vertex and Azure serve both. input is returned as is when it holds no such item or model
// is Claude, so a request without Claude reasoning pays one prefix check per reasoning item.
func WithoutClaudeReasoningItems(ctx *schemas.BifrostContext, model string, input []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	first := -1
	for i := range input {
		if isClaudeReasoningItem(&input[i]) {
			first = i
			break
		}
	}
	if first < 0 || schemas.IsAnthropicModelFamily(ctx, model) {
		return input
	}
	kept := make([]schemas.ResponsesMessage, first, len(input)-1)
	copy(kept, input[:first])
	for i := first + 1; i < len(input); i++ {
		if !isClaudeReasoningItem(&input[i]) {
			kept = append(kept, input[i])
		}
	}
	return kept
}

// isClaudeReasoningItem reports whether item is a reasoning item whose encrypted_content
// is a labelled Claude token.
func isClaudeReasoningItem(item *schemas.ResponsesMessage) bool {
	if item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil ||
		(item.Type != nil && *item.Type != schemas.ResponsesMessageTypeReasoning) {
		return false
	}
	_, _, ok := schemas.ClaudeReasoningToken(*item.ResponsesReasoning.EncryptedContent)
	return ok
}
