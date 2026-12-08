package realtime

import (
	"encoding/base64"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGnaniTimbreSpeechSession(t *testing.T) {
	requireGateway(t)
	vk := os.Getenv("BIFROST_VIRTUAL_KEY")
	if vk == "" && os.Getenv("GNANI_API_KEY") == "" {
		t.Skip("configure a Gnani-enabled gateway and set its BIFROST_VIRTUAL_KEY")
	}
	for _, tt := range []struct{ model, voice string }{{"timbre-v2.5", "Nalini"}, {"timbre-v3.0", "Avinash"}} {
		t.Run(tt.model, func(t *testing.T) {
			c := connect(t, dial{route: "/v1/audio/speech/stream", token: vk, anonymous: vk == ""})
			c.send(event{"type": "speech.config", "model": "gnani/" + tt.model, "voice": tt.voice, "response_format": "pcm", "language_code": "en-IN", "audio_config": map[string]any{"sample_rate": 16000}})
			created := c.until("speech.session.created")
			require.Equal(t, "pcm", created[0].Get("session.response_format").String())
			require.EqualValues(t, 16000, created[0].Get("session.sample_rate").Int())
			c.send(speechText("This text is cancelled before synthesis."), event{"type": "speech.cancel"})
			c.until("speech.cancelled")
			c.send(speechText("Good morning."), speechFlush(), speechText("Welcome home."), speechEnd())
			for segment := 2; segment <= 3; segment++ {
				frames := c.until("speech.segment.done")
				var audioBytes int
				for _, f := range frames {
					require.EqualValues(t, segment, f.Get("segment").Int())
					if f.Get("type").Str == "speech.audio.delta" {
						audio, err := base64.StdEncoding.DecodeString(f.Get("audio").Str)
						require.NoError(t, err)
						audioBytes += len(audio)
					}
				}
				require.Greater(t, audioBytes, 3200)
				require.Zero(t, audioBytes%2)
			}
			done := c.until("speech.audio.done")
			require.EqualValues(t, len("Good morning.Welcome home."), done[0].Get("usage.input_chars").Int())
		})
	}
}
