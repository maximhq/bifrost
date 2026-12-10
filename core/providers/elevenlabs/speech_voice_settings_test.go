package elevenlabs_test

import (
	"testing"

	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/schemas"
)

// A client that shapes voice settings the way ElevenLabs documents them (nested
// under voice_settings) must reach ElevenLabs with those values. A top-level
// field of the same name still wins when both are sent.
func TestElevenlabsSpeechRequestReadsNestedVoiceSettings(t *testing.T) {
	req := &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_multilingual_v2",
		Input:    &schemas.SpeechInput{Input: "Hello."},
		Params: &schemas.SpeechParameters{
			VoiceConfig: &schemas.SpeechVoiceInput{Voice: strPtr("21m00Tcm4TlvDq8ikWAM")},
			ExtraParams: map[string]interface{}{
				"voice_settings": map[string]interface{}{
					"stability":         0.5,
					"style":             0.0,
					"similarity_boost":  0.75,
					"use_speaker_boost": true,
					"speed":             0.9,
				},
				"stability": 0.25,
			},
		},
	}

	got := elevenlabs.ToElevenlabsSpeechRequest(req)

	if got.VoiceSettings == nil {
		t.Fatal("voice_settings did not reach the ElevenLabs request")
	}
	if got.VoiceSettings.Stability != 0.25 {
		t.Errorf("stability = %v, want 0.25 (top-level field wins)", got.VoiceSettings.Stability)
	}
	if got.VoiceSettings.Style != 0.0 {
		t.Errorf("style = %v, want 0", got.VoiceSettings.Style)
	}
	if got.VoiceSettings.SimilarityBoost != 0.75 {
		t.Errorf("similarity_boost = %v, want 0.75", got.VoiceSettings.SimilarityBoost)
	}
	if !got.VoiceSettings.UseSpeakerBoost {
		t.Error("use_speaker_boost = false, want true")
	}
	if got.VoiceSettings.Speed != 0.9 {
		t.Errorf("speed = %v, want 0.9", got.VoiceSettings.Speed)
	}
	if _, ok := got.ExtraParams["voice_settings"]; ok {
		t.Error("voice_settings stayed in ExtraParams, so it can be forwarded twice")
	}
}

func strPtr(s string) *string { return &s }
