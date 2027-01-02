package schemas

import (
	"testing"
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
