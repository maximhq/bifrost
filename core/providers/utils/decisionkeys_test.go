package utils

import (
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// TestDecisionProbabilitiesFromKeysLabelsScoreLevels pins that a score entry
// carries its level's label, and that a level written without one is labelled
// by its index, as DecisionLevel documents.
func TestDecisionProbabilitiesFromKeysLabelsScoreLevels(t *testing.T) {
	question := schemas.DecisionQuestion{
		Type: schemas.DecisionTypeScore,
		Levels: []schemas.DecisionLevel{
			{Description: schemas.NewDecisionText("can wait")},
			{Label: "high", Description: schemas.NewDecisionText("today")},
		},
	}
	got := DecisionProbabilitiesFromKeys(question, map[string]float64{"0": 0.25, "1": 0.75})
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	for i, want := range []string{"0", "high"} {
		if got[i].Label == nil || *got[i].Label != want {
			t.Errorf("entry %d label = %v, want %q", i, got[i].Label, want)
		}
		if got[i].Value.Num == nil || *got[i].Value.Num != float64(i) {
			t.Errorf("entry %d value = %+v, want %d", i, got[i].Value, i)
		}
	}
}

// TestPrepareDecisionMessagesPlainText guards the allocation-free path for
// ordinary message and tool output parts.
func TestPrepareDecisionMessagesPlainText(t *testing.T) {
	messages := []schemas.DecisionInputMessage{
		decisionUserMessage(decisionTextPart("question")),
		{Output: &schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{decisionTextPart("answer")}}},
	}
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Typesafe} {
		allocs := testing.AllocsPerRun(100, func() {
			got, unsupported := PrepareDecisionMessages(messages, provider)
			if unsupported != "" || &got[0] != &messages[0] {
				t.Fatalf("%s: plain messages must pass through unchanged", provider)
			}
		})
		if allocs != 0 {
			t.Errorf("%s: got %v allocations, want zero", provider, allocs)
		}
	}
}

// TestPrepareDecisionMessagesToolOutput preserves OpenAI's pass-through and
// Typesafe's text-only validation, including when the only metadata is on output.
func TestPrepareDecisionMessagesToolOutput(t *testing.T) {
	part := decisionImagePart("https://example.org/image", nil)
	part.MimeType = schemas.Ptr("image/png")
	output := &schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{part}}
	messages := []schemas.DecisionInputMessage{{Output: output}}
	got, unsupported := PrepareDecisionMessages(messages, schemas.OpenAI)
	if unsupported != "" || got[0].Output.Parts[0].MimeType != nil || output.Parts[0].MimeType == nil {
		t.Fatal("expected only the OpenAI copy to omit the image MIME type")
	}
	if _, unsupported := PrepareDecisionMessages(messages, schemas.Typesafe); unsupported != schemas.DecisionInputPartTypeImage {
		t.Errorf("Typesafe unsupported type = %q, want input_image", unsupported)
	}
}
