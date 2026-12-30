package gnani

import (
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestTimbreSnapshotsSpeed(t *testing.T) {
	params := &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("Avinash")}, Speed: new(1.0)}
	req := &schemas.BifrostSpeechRequest{Model: "timbre-v3.0", Params: params}
	options, err := timbreOptions(req)
	require.NoError(t, err)
	*params.Speed = 1.1
	require.Equal(t, 1.0, *options.Speed)

	params.Speed = nil
	options, err = timbreOptions(req)
	require.NoError(t, err)
	require.Nil(t, options.Speed)
}

func TestTimbreAudioConfiguration(t *testing.T) {
	for _, tc := range []struct {
		container, encoding, format, want string
		wantRate                          int
	}{
		{"raw", "pcm_mulaw", "ulaw", "mulaw", 8000},
		{"raw", "pcm_alaw", "", "alaw", 8000},
		{"raw", "oggopus", "opus", "ogg", 16000},
		{"ogg", "oggopus", "opus", "ogg", 16000},
		{"wav", "pcm_s16le", "wav", "wav", 16000},
		{"raw", "linear_pcm", "pcm", "raw", 16000},
		{"ogg", "pcm_mulaw", "", "", 0},
		{"raw", "pcm_mulaw", "pcm", "", 0},
		{"wav", "oggopus", "", "", 0},
	} {
		t.Run(tc.container+"_"+tc.encoding+"_"+tc.format, func(t *testing.T) {
			params := &schemas.SpeechParameters{
				VoiceConfig:    &schemas.SpeechVoiceInput{Voice: new("Avinash")},
				ResponseFormat: tc.format,
				ExtraParams:    map[string]any{"audio_config": map[string]any{"container": tc.container, "encoding": tc.encoding, "sample_rate": 16000}},
			}
			req, err := timbreOptions(&schemas.BifrostSpeechRequest{Model: "timbre-v3.0", Params: params})
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, req.AudioConfig.Container)
			require.Equal(t, tc.wantRate, req.AudioConfig.SampleRate)
		})
	}
	for _, tc := range []struct {
		channels, width int
		valid           bool
	}{
		{1, 1, true}, {8, 4, true}, {2, 3, true}, {0, 2, false}, {9, 2, false}, {1, 0, false}, {1, 5, false},
	} {
		audio := timbreAudioConfig{Container: "wav", NumChannels: &tc.channels, SampleWidth: &tc.width}
		require.Equal(t, tc.valid, audio.validate() == nil)
	}
}

func TestVachanaSpeech(t *testing.T) {
	embedding := map[string]any{"embedding": "opaque", "shape": []int{1, 768}, "dtype": "torch.bfloat16"}
	params := &schemas.SpeechParameters{ExtraParams: map[string]any{"speaker_embedding": embedding}, ResponseFormat: "wav"}
	req := &schemas.BifrostSpeechRequest{Model: "vachana-vc-v1", Input: &schemas.SpeechInput{Input: "Good morning"}, Params: params}
	payload, err := newTimbreRequest(req)
	require.NoError(t, err)
	data, err := providerUtils.MarshalSorted(payload)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"vachana-vc-v1","text":"Good morning","speaker_embedding":{"embedding":"opaque","shape":[1,768],"dtype":"torch.bfloat16"},"audio_config":{"container":"wav"}}`, string(data))
	for _, p := range []schemas.SpeechParameters{
		{}, {ExtraParams: map[string]any{"speaker_embedding": "secret"}},
		{ExtraParams: params.ExtraParams, VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("Nalini")}},
		{ExtraParams: params.ExtraParams, Speed: new(1.0)}, {ExtraParams: params.ExtraParams, LanguageCode: new("en-IN")},
		{ExtraParams: params.ExtraParams, ResponseFormat: "alaw"},
	} {
		req.Params = &p
		_, err := timbreOptions(req)
		require.Error(t, err)
	}
	req.Model = "timbre-v2.5"
	req.Params = params
	params.VoiceConfig = &schemas.SpeechVoiceInput{Voice: new("Nalini")}
	_, err = timbreOptions(req)
	require.Error(t, err)
}

func BenchmarkTimbreRequest(b *testing.B) {
	req := &schemas.BifrostSpeechRequest{
		Model: "timbre-v3.0",
		Input: &schemas.SpeechInput{Input: "Good morning"},
		Params: &schemas.SpeechParameters{
			VoiceConfig:    &schemas.SpeechVoiceInput{Voice: new("Avinash")},
			ResponseFormat: "wav",
		},
	}
	for b.Loop() {
		if _, err := newTimbreRequest(req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVachanaRequest(b *testing.B) {
	embedding := map[string]any{"embedding": "opaque", "shape": []int{1, 768}, "dtype": "torch.bfloat16"}
	params := &schemas.SpeechParameters{ExtraParams: map[string]any{"speaker_embedding": embedding}, ResponseFormat: "wav"}
	req := &schemas.BifrostSpeechRequest{Model: "vachana-vc-v1", Input: &schemas.SpeechInput{Input: "Good morning"}, Params: params}
	for b.Loop() {
		if _, err := newTimbreRequest(req); err != nil {
			b.Fatal(err)
		}
	}
}
