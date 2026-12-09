package utils

import (
	"encoding/base64"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestReasoningTokenLabelRoundTrip(t *testing.T) {
	for name, tc := range map[string]struct {
		kind    ReasoningTokenKind
		id      string
		payload string
	}{
		"claude signature":            {ReasoningTokenKindSignature, "", "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIM"},
		"claude redacted, base64 pad": {ReasoningTokenKindRedacted, "", "EtADCnwIFBgCKkD+/redacted=="},
		"an id":                       {ReasoningTokenKindRedacted, "rs_014cb1034b98", "gAAAAABo-_token"},
		"an id holding colons":        {ReasoningTokenKindSignature, "functions.get_weather:0", "EqsBCqgB"},
		"an empty payload":            {ReasoningTokenKindSignature, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			label := LabelReasoningToken(tc.kind, ReasoningTokenFormatAnthropicClaude, tc.id, tc.payload)
			got, ok := ParseReasoningToken(label)
			want := ReasoningToken{Kind: tc.kind, Format: ReasoningTokenFormatAnthropicClaude, ID: tc.id, Payload: tc.payload}
			if !ok || got != want {
				t.Fatalf("ParseReasoningToken(%q) = %+v, %v; want %+v", label, got, ok, want)
			}
			if p := ReasoningTokenPayload(label); p != tc.payload {
				t.Errorf("ReasoningTokenPayload(%q) = %q, want %q", label, p, tc.payload)
			}
		})
	}
}

// Raw tokens, the older markers and anything not shaped like a label are not labels: they
// keep the handling they had before labels existed.
func TestParseReasoningTokenRejectsNonLabels(t *testing.T) {
	for _, value := range []string{
		"",
		"CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIM",     // a Claude signature
		"gAAAAABo_openai_encrypted_reasoning",      // an OpenAI token
		"brid_rs_1:gAAAAABo",                       // ReasoningItemIDMarker
		"bfts_call_1:EqsBCqgB",                     // ThoughtSignatureCallMarker
		"bifrost:converse_redacted:v1:Q0FRUw==",    // a prefix that is not this one
		"bifrost:rt1:",                             // no fields
		"bifrost:rt1:redacted",                     // no format
		"bifrost:rt1:redacted:anthropic-claude-v1", // no id or payload
		"bifrost:rt1::anthropic-claude-v1::x",      // empty kind
		"bifrost:rt1:redacted:::x",                 // empty format
		"x" + LabelClaudeReasoningToken(ReasoningTokenKindRedacted, "data"), // only at offset zero
	} {
		if got, ok := ParseReasoningToken(value); ok {
			t.Errorf("ParseReasoningToken(%q) = %+v, want no label", value, got)
		}
		if got := ReasoningTokenPayload(value); got != value {
			t.Errorf("ReasoningTokenPayload(%q) = %q, want it unchanged", value, got)
		}
		if _, _, ok := ClaudeReasoningToken(value); ok {
			t.Errorf("ClaudeReasoningToken(%q) ok, want false", value)
		}
	}
}

func TestClaudeReasoningTokenReadsOnlyClaudeLabels(t *testing.T) {
	kind, payload, ok := ClaudeReasoningToken(LabelClaudeReasoningToken(ReasoningTokenKindSignature, "sig"))
	if !ok || kind != ReasoningTokenKindSignature || payload != "sig" {
		t.Fatalf("ClaudeReasoningToken(signature label) = %q, %q, %v", kind, payload, ok)
	}
	other := LabelReasoningToken(ReasoningTokenKindRedacted, "openai-responses-v1", "rs_1", "gAAAA")
	if _, _, ok := ClaudeReasoningToken(other); ok {
		t.Errorf("ClaudeReasoningToken(%q) ok, want false for another format", other)
	}
	if got := ReasoningTokenPayload(other); got != "gAAAA" {
		t.Errorf("ReasoningTokenPayload(%q) = %q, want the payload of any label", other, got)
	}
}

// Data on an Anthropic-format surface is Claude's unless Bifrost marked it as another
// provider's token, or already labelled it.
func TestLabelClaudeRedactedData(t *testing.T) {
	if got, want := LabelClaudeRedactedData("CAQSpgcK"), LabelClaudeReasoningToken(ReasoningTokenKindRedacted, "CAQSpgcK"); got != want {
		t.Errorf("LabelClaudeRedactedData(plain) = %q, want %q", got, want)
	}
	for _, value := range []string{
		"",
		"brid_rs_1:gAAAAABo",
		"bfts_call_1:EqsBCqgB",
		LabelClaudeReasoningToken(ReasoningTokenKindRedacted, "CAQSpgcK"),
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

	label := LabelClaudeReasoningToken(ReasoningTokenKindRedacted, "CAQSpgcK")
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

// Every Claude token in a replayed conversation goes through ParseReasoningToken; an
// unlabelled one must cost nothing.
func BenchmarkParseReasoningToken(b *testing.B) {
	for name, value := range map[string]string{
		"unlabelled": "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMCAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIM",
		"labelled":   LabelClaudeReasoningToken(ReasoningTokenKindRedacted, "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIM"),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ClaudeReasoningToken(value)
			}
		})
	}
}
