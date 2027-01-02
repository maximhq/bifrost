package utils

import (
	"encoding/base64"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// Data on an Anthropic-format surface is Claude's unless Bifrost marked it as another
// provider's token, or already labelled it.
func TestLabelClaudeRedactedData(t *testing.T) {
	if got, want := LabelClaudeRedactedData("CAQSpgcK"), schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, "CAQSpgcK"); got != want {
		t.Errorf("LabelClaudeRedactedData(plain) = %q, want %q", got, want)
	}
	for _, value := range []string{
		"",
		"brid_rs_1:gAAAAABo",
		"bfts_call_1:EqsBCqgB",
		schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, "CAQSpgcK"),
	} {
		if got := LabelClaudeRedactedData(value); got != value {
			t.Errorf("LabelClaudeRedactedData(%q) = %q, want it unchanged", value, got)
		}
	}
}

// Converse's redactedContent is Anthropic's data base64-encoded once (checked live,
// December 2026). Only a blob that re-encodes byte for byte is decoded, so the replay can
// hand AWS the bytes it sent.
func TestClaudeRedactedDataFromConverse(t *testing.T) {
	data := "EtADCnwIFBgCKkD+/redacted=="
	blob := base64.StdEncoding.EncodeToString([]byte(data))
	got, ok := ClaudeRedactedDataFromConverse(blob)
	if !ok || got != data {
		t.Fatalf("ClaudeRedactedDataFromConverse(%q) = %q, %v; want %q", blob, got, ok, data)
	}
	if back := ConverseRedactedContentFromClaudeData(got); back != blob {
		t.Errorf("ConverseRedactedContentFromClaudeData(%q) = %q, want %q", got, back, blob)
	}
	for _, bad := range []string{
		"",
		"not base64!",
		base64.RawStdEncoding.EncodeToString([]byte("EtADCnwI")), // no padding: would not come back byte for byte
		base64.URLEncoding.EncodeToString([]byte("\xfb\xff")),
	} {
		if got, ok := ClaudeRedactedDataFromConverse(bad); ok {
			t.Errorf("ClaudeRedactedDataFromConverse(%q) = %q, want false", bad, got)
		}
	}
}

func TestReasoningDetailsWithTokenPayloads(t *testing.T) {
	plain := []schemas.ChatReasoningDetails{
		{Index: 0, Type: schemas.BifrostReasoningDetailsTypeText, Text: new("t"), Signature: new("sig")},
		{Index: 1, Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: new("CAQSpgcK")},
	}
	if got := ReasoningDetailsWithTokenPayloads(plain); &got[0] != &plain[0] {
		t.Error("details without labels must come back as the same slice")
	}

	label := schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, "CAQSpgcK")
	labelled := []schemas.ChatReasoningDetails{plain[0], {Index: 1, Type: schemas.BifrostReasoningDetailsTypeEncrypted, Data: &label}}
	got := ReasoningDetailsWithTokenPayloads(labelled)
	if *got[1].Data != "CAQSpgcK" {
		t.Errorf("Data = %q, want the payload", *got[1].Data)
	}
	if *labelled[1].Data != label {
		t.Error("the caller's details must not be changed")
	}
	if got[0].Signature != labelled[0].Signature {
		t.Error("details without a label are copied as they are")
	}
}

func TestClaudeThinkingOutputItems(t *testing.T) {
	thinking := func(text, signature string) schemas.ResponsesMessageContentBlock {
		block := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new(text)}
		if signature != "" {
			block.Signature = new(signature)
		}
		return block
	}
	item := func(id string, blocks ...schemas.ResponsesMessageContentBlock) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: new(id), Type: new(schemas.ResponsesMessageTypeReasoning),
			Content:            &schemas.ResponsesMessageContent{ContentBlocks: blocks},
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}}
	}
	message := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage)}

	t.Run("a signed block gets its text only in summary and its signature only in encrypted_content", func(t *testing.T) {
		output := []schemas.ResponsesMessage{item("rs_1", thinking("plan", "sig")), message}
		got := ClaudeThinkingOutputItems(output)
		if &got[0] != &output[0] {
			t.Error("output that does not split comes back as the same slice")
		}
		if r := got[0].ResponsesReasoning; len(r.Summary) != 1 || r.Summary[0].Text != "plan" || r.EncryptedContent == nil ||
			*r.EncryptedContent != schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "sig") {
			t.Errorf("reasoning = %+v", r)
		}
		if got[0].Content != nil {
			t.Errorf("content = %+v, want none: the text is in summary", got[0].Content)
		}
	})
	t.Run("an empty text has an empty summary", func(t *testing.T) {
		got := ClaudeThinkingOutputItems([]schemas.ResponsesMessage{item("rs_1", thinking("", "sig"))})
		if r := got[0].ResponsesReasoning; len(r.Summary) != 0 || r.Summary == nil || r.EncryptedContent == nil {
			t.Errorf("reasoning = %+v", r)
		}
	})
	t.Run("several signed blocks split into an item each", func(t *testing.T) {
		got := ClaudeThinkingOutputItems([]schemas.ResponsesMessage{message, item("rs_1", thinking("a", "sig-a"), thinking("b", "sig-b")), message})
		if len(got) != 4 {
			t.Fatalf("got %d items, want 4", len(got))
		}
		for i, want := range []struct{ id, text, signature string }{{"rs_1", "a", "sig-a"}, {"rs_1_1", "b", "sig-b"}} {
			split := got[i+1]
			if *split.ID != want.id || split.Content != nil || len(split.ResponsesReasoning.Summary) != 1 || split.ResponsesReasoning.Summary[0].Text != want.text ||
				*split.ResponsesReasoning.EncryptedContent != schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, want.signature) {
				t.Errorf("item %d = %+v", i, split)
			}
		}
		if *got[3].Type != schemas.ResponsesMessageTypeMessage {
			t.Error("items after the split keep their place")
		}
	})
	t.Run("other items are left alone", func(t *testing.T) {
		withToken := item("rs_1", thinking("plan", "sig"))
		withToken.ResponsesReasoning.EncryptedContent = new("gAAAA")
		for name, other := range map[string]schemas.ResponsesMessage{
			"unsigned":             item("rs_1", thinking("plan", "")),
			"one block unsigned":   item("rs_1", thinking("a", "sig"), thinking("b", "")),
			"encrypted already":    withToken,
			"not reasoning":        message,
			"reasoning no content": {Type: new(schemas.ResponsesMessageTypeReasoning)},
		} {
			before := other.ResponsesReasoning
			got := ClaudeThinkingOutputItems([]schemas.ResponsesMessage{other})
			if len(got) != 1 || got[0].ResponsesReasoning != before {
				t.Errorf("%s: changed to %+v", name, got[0])
			}
		}
	})
}

func TestWithoutClaudeReasoningItems(t *testing.T) {
	reasoning := func(token string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new(token)}}
	}
	message := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage)}
	claude := []schemas.ResponsesMessage{
		message,
		reasoning(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "sig")),
		reasoning("gAAAA"),
		reasoning(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, "data")),
		message,
	}
	if got := WithoutClaudeReasoningItems(nil, "gpt-5.4-mini", claude); len(got) != 3 || *got[1].ResponsesReasoning.EncryptedContent != "gAAAA" {
		t.Errorf("a non-Claude model keeps every other item: %+v", got)
	}
	if len(claude) != 5 {
		t.Error("the caller's input must not be changed")
	}
	for _, model := range []string{"claude-sonnet-5-5", "anthropic/claude-sonnet-5.5", "global.anthropic.claude-sonnet-5-5"} {
		if got := WithoutClaudeReasoningItems(nil, model, claude); &got[0] != &claude[0] || len(got) != 5 {
			t.Errorf("%s: a Claude model keeps Claude's reasoning", model)
		}
	}
	plain := []schemas.ResponsesMessage{message, reasoning("gAAAA")}
	if got := WithoutClaudeReasoningItems(nil, "gpt-5.4-mini", plain); &got[0] != &plain[0] {
		t.Error("input without Claude reasoning comes back as the same slice")
	}
}

// A request without Claude reasoning must pay nothing for the check.
func BenchmarkWithoutClaudeReasoningItems(b *testing.B) {
	reasoning := func(token string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: new(token)}}
	}
	message := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage)}
	for name, input := range map[string][]schemas.ResponsesMessage{
		"no reasoning":     {message, message, message, message},
		"OpenAI reasoning": {message, reasoning("gAAAA"), message, reasoning("gAAAA")},
		"Claude reasoning": {message, reasoning(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "sig")), message},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				WithoutClaudeReasoningItems(nil, "gpt-5.4-mini", input)
			}
		})
	}
}
