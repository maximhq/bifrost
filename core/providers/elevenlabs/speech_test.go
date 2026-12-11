package elevenlabs_test

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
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
	if got.VoiceSettings.Stability == nil || *got.VoiceSettings.Stability != 0.25 {
		t.Errorf("stability = %v, want 0.25 (top-level field wins)", derefFloat(got.VoiceSettings.Stability))
	}
	if got.VoiceSettings.Style == nil || *got.VoiceSettings.Style != 0.0 {
		t.Error("style = nil or non-zero, want an explicit 0 from the nested object")
	}
	if got.VoiceSettings.SimilarityBoost == nil || *got.VoiceSettings.SimilarityBoost != 0.75 {
		t.Errorf("similarity_boost = %v, want 0.75", derefFloat(got.VoiceSettings.SimilarityBoost))
	}
	if got.VoiceSettings.UseSpeakerBoost == nil || !*got.VoiceSettings.UseSpeakerBoost {
		t.Error("use_speaker_boost = nil or false, want true")
	}
	if got.VoiceSettings.Speed == nil || *got.VoiceSettings.Speed != 0.9 {
		t.Errorf("speed = %v, want 0.9", derefFloat(got.VoiceSettings.Speed))
	}
	if _, ok := got.ExtraParams["voice_settings"]; ok {
		t.Error("voice_settings stayed in ExtraParams, so it can be forwarded twice")
	}
}

// A partial nested object must send only the keys the client wrote. ElevenLabs
// keeps its own defaults for the rest, and an omitted speed must not become 0.
func TestElevenlabsSpeechRequestOmitsUnsetVoiceSettings(t *testing.T) {
	req := speechRequestWithExtra(map[string]interface{}{
		"voice_settings": map[string]interface{}{
			"stability":        0.5,
			"similarity_boost": 0.75,
		},
	})

	got := elevenlabs.ToElevenlabsSpeechRequest(req)
	body := marshalBody(t, got)

	settings, ok := body["voice_settings"].(map[string]interface{})
	if !ok {
		t.Fatalf("voice_settings missing from the serialized body: %v", body)
	}
	if len(settings) != 2 {
		t.Fatalf("voice_settings = %v, want exactly stability and similarity_boost", settings)
	}
	if settings["stability"] != 0.5 || settings["similarity_boost"] != 0.75 {
		t.Errorf("voice_settings = %v, want stability 0.5 and similarity_boost 0.75", settings)
	}
	for _, omitted := range []string{"speed", "use_speaker_boost", "style"} {
		if _, ok := settings[omitted]; ok {
			t.Errorf("%s was sent although the client omitted it, which overrides the ElevenLabs default", omitted)
		}
	}
}

// Explicit zero values are caller intent and must survive, including a false
// use_speaker_boost and a zero speed.
func TestElevenlabsSpeechRequestKeepsExplicitZeroVoiceSettings(t *testing.T) {
	req := speechRequestWithExtra(map[string]interface{}{
		"voice_settings": map[string]interface{}{
			"stability":         0.0,
			"style":             0.0,
			"similarity_boost":  0.0,
			"use_speaker_boost": false,
			"speed":             0.0,
		},
	})

	got := elevenlabs.ToElevenlabsSpeechRequest(req)
	body := marshalBody(t, got)

	settings, ok := body["voice_settings"].(map[string]interface{})
	if !ok {
		t.Fatalf("voice_settings missing from the serialized body: %v", body)
	}
	for _, key := range []string{"stability", "style", "similarity_boost", "use_speaker_boost", "speed"} {
		if _, ok := settings[key]; !ok {
			t.Errorf("%s was dropped although the client sent it explicitly", key)
		}
	}
	if settings["use_speaker_boost"] != false {
		t.Errorf("use_speaker_boost = %v, want false", settings["use_speaker_boost"])
	}
}

// The typed top-level speed wins over a nested voice_settings.speed.
func TestElevenlabsSpeechRequestTopLevelSpeedWins(t *testing.T) {
	speed := 1.2
	req := speechRequestWithExtra(map[string]interface{}{
		"voice_settings": map[string]interface{}{"speed": 0.9},
	})
	req.Params.Speed = &speed

	got := elevenlabs.ToElevenlabsSpeechRequest(req)

	if got.VoiceSettings == nil || got.VoiceSettings.Speed == nil {
		t.Fatal("speed did not reach the ElevenLabs request")
	}
	if *got.VoiceSettings.Speed != 1.2 {
		t.Errorf("speed = %v, want the top-level 1.2", *got.VoiceSettings.Speed)
	}
}

// The converter is called again on retries, so it must not strip the consumed
// keys from the caller's map.
func TestElevenlabsSpeechRequestDoesNotMutateCallerExtraParams(t *testing.T) {
	req := speechRequestWithExtra(map[string]interface{}{
		"voice_settings": map[string]interface{}{"stability": 0.5},
		"seed":           1,
	})

	first := elevenlabs.ToElevenlabsSpeechRequest(req)
	second := elevenlabs.ToElevenlabsSpeechRequest(req)

	if _, ok := req.Params.ExtraParams["voice_settings"]; !ok {
		t.Error("voice_settings was removed from the caller's ExtraParams, so a retry loses the settings")
	}
	if _, ok := req.Params.ExtraParams["seed"]; !ok {
		t.Error("seed was removed from the caller's ExtraParams, so a retry loses it")
	}
	if second.VoiceSettings == nil || second.VoiceSettings.Stability == nil || *second.VoiceSettings.Stability != 0.5 {
		t.Error("the retry lost the nested voice settings")
	}
	if second.Seed == nil || *second.Seed != 1 {
		t.Error("the retry lost the seed")
	}
	firstBody, _ := providerUtils.MarshalSorted(first)
	secondBody, _ := providerUtils.MarshalSorted(second)
	if string(firstBody) != string(secondBody) {
		t.Errorf("attempts differ:\nfirst  %s\nsecond %s", firstBody, secondBody)
	}
}

func speechRequestWithExtra(extra map[string]interface{}) *schemas.BifrostSpeechRequest {
	return &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_multilingual_v2",
		Input:    &schemas.SpeechInput{Input: "Hello."},
		Params: &schemas.SpeechParameters{
			VoiceConfig: &schemas.SpeechVoiceInput{Voice: strPtr("21m00Tcm4TlvDq8ikWAM")},
			ExtraParams: extra,
		},
	}
}

func marshalBody(t *testing.T, req *elevenlabs.ElevenlabsSpeechRequest) map[string]interface{} {
	t.Helper()
	raw, err := providerUtils.MarshalSorted(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	return body
}

func derefFloat(v *float64) interface{} {
	if v == nil {
		return nil
	}
	return *v
}

func strPtr(s string) *string { return &s }
