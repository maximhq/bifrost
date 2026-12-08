package elevenlabs

import (
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// A retry or a second key reuses the same BifrostSpeechRequest, so converting it must not
// consume the caller's ExtraParams: every attempt has to send the same seed and settings.
func TestToElevenlabsSpeechRequest_ReuseKeepsExtraParams(t *testing.T) {
	req := &schemas.BifrostSpeechRequest{
		Model: "eleven_multilingual_v2",
		Input: &schemas.SpeechInput{Input: "Hello, Pip."},
		Params: &schemas.SpeechParameters{
			ExtraParams: map[string]interface{}{
				"seed":          float64(7), // JSON numbers decode as float64
				"stability":     0.5,
				"style":         0.25,
				"previous_text": "Once upon a time.",
				"unknown_field": "kept",
			},
		},
	}

	for attempt := 1; attempt <= 2; attempt++ {
		out := ToElevenlabsSpeechRequest(req)
		if out == nil {
			t.Fatalf("attempt %d: got nil request", attempt)
		}
		if out.Seed == nil || *out.Seed != 7 {
			t.Errorf("attempt %d: seed = %v, want 7", attempt, out.Seed)
		}
		if out.VoiceSettings == nil || out.VoiceSettings.Stability != 0.5 || out.VoiceSettings.Style != 0.25 {
			t.Errorf("attempt %d: voice settings = %+v, want stability 0.5 and style 0.25", attempt, out.VoiceSettings)
		}
		if out.PreviousText == nil || *out.PreviousText != "Once upon a time." {
			t.Errorf("attempt %d: previous_text = %v", attempt, out.PreviousText)
		}
		// Consumed keys leave the converted request's extra params, so passthrough does not send them twice.
		for _, k := range []string{"seed", "stability", "style", "previous_text"} {
			if _, ok := out.ExtraParams[k]; ok {
				t.Errorf("attempt %d: %q still in converted ExtraParams", attempt, k)
			}
		}
		if out.ExtraParams["unknown_field"] != "kept" {
			t.Errorf("attempt %d: unknown_field not kept in converted ExtraParams", attempt)
		}
	}

	if len(req.Params.ExtraParams) != 5 {
		t.Errorf("caller's ExtraParams was modified: %v", req.Params.ExtraParams)
	}
}
