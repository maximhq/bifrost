package gnani_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func timbreInput(model, voice string) *schemas.BifrostSpeechRequest {
	return &schemas.BifrostSpeechRequest{Model: model, Input: &schemas.SpeechInput{Input: "Hello Pune"}, Params: &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new(voice)}, ResponseFormat: "pcm", ExtraParams: map[string]any{"audio_config": map[string]any{"sample_rate": 16000}}}}
}

func TestTimbreFormatsAndVoices(t *testing.T) {
	for _, tc := range []struct{ model, voice string }{{"timbre-v2.5", "Nalini"}, {"timbre-v3.0", "Avinash"}} {
		t.Run(tc.model, func(t *testing.T) {
			src := []byte{0, 1, 0, 2}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/tts/inference", r.URL.Path)
				require.Equal(t, "k", r.Header.Get("X-API-Key-ID"))
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, tc.model, gjson.GetBytes(body, "model").String())
				require.Equal(t, tc.voice, gjson.GetBytes(body, "voice").String())
				require.Equal(t, "raw", gjson.GetBytes(body, "audio_config.container").String())
				require.Equal(t, int64(16000), gjson.GetBytes(body, "audio_config.sample_rate").Int())
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(src)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
			defer cancel()
			result, bErr := providerFor(t, server.URL).Speech(ctx, schemas.Key{Value: *schemas.NewSecretVar("k")}, timbreInput(tc.model, tc.voice))
			require.Nil(t, bErr)
			require.Equal(t, src, result.Audio)
		})
	}
	provider := providerFor(t, "https://invalid.example")
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	for _, mutate := range []func(*schemas.BifrostSpeechRequest){
		func(r *schemas.BifrostSpeechRequest) { r.Params.VoiceConfig.Voice = new("Nalini") },
		func(r *schemas.BifrostSpeechRequest) { r.Input.Input = strings.Repeat("क", 2049) },
		func(r *schemas.BifrostSpeechRequest) { r.Params.Speed = new(1.7) },
		func(r *schemas.BifrostSpeechRequest) {
			r.Params.ExtraParams["audio_config"] = map[string]any{"sample_rate": 12345}
		},
	} {
		req := timbreInput("timbre-v3.0", "Shivani")
		mutate(req)
		_, err := provider.Speech(ctx, schemas.Key{}, req)
		require.NotNil(t, err)
		require.Equal(t, 400, *err.StatusCode)
	}
}

func TestTimbreSSE(t *testing.T) {
	const start = "event: start\ndata: {}\n\n"
	const a = "event: chunk\ndata: {\"chunk_index\":1,\"audio\":\"AQI=\"}\n\n"
	const b = "event: chunk\ndata: {\"chunk_index\":2,\"audio\":\"AwQ=\"}\n\n"
	const done = "event: complete\ndata: {\"chunk_index\":3,\"is_final\":true,\"audio\":\"\"}\n\n"
	for _, tc := range []struct {
		name, events string
		ok           bool
	}{
		{"complete", start + a + b + done + done, true}, {"premature eof", start + a, false}, {"bad base64", start + strings.Replace(a, "AQI=", "!bad", 1), false}, {"skipped index", start + b, false}, {"upstream error", start + a + "event: error\ndata: {\"message\":\"synthesis failed\"}\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/tts/sse", r.URL.Path)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.events)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			ch, err := providerFor(t, server.URL).SpeechStream(ctx, func(_ *schemas.BifrostContext, res *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return res, e
			}, nil, schemas.Key{}, timbreInput("timbre-v3.0", "Avinash"))
			require.Nil(t, err)
			var out bytes.Buffer
			var terminals, failures int
			for c := range ch {
				if c.BifrostError != nil {
					failures++
					continue
				}
				if r := c.BifrostSpeechStreamResponse; r != nil {
					switch r.Type {
					case schemas.SpeechStreamResponseTypeDelta:
						out.Write(r.Audio)
					case schemas.SpeechStreamResponseTypeDone:
						terminals++
					}
				}
			}
			require.Equal(t, 1, terminals+failures)
			if tc.ok {
				require.Equal(t, 1, terminals)
				require.Equal(t, []byte{1, 2, 3, 4}, out.Bytes())
			} else {
				require.Equal(t, 1, failures)
			}
		})
	}
}
