package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestPrepareSpeechRequestVoiceValidation locks in the transport-layer voice
// requirement and its ElevenLabs carve-out. The transport cannot resolve
// virtual-key aliases, so it cannot tell a voice-less ElevenLabs sound-effect
// model (including an alias that resolves to one) from a text-to-speech model
// that omitted its voice. For ElevenLabs the voice check is therefore deferred
// to ElevenlabsProvider.Speech (which runs after alias resolution); every other
// provider keeps the handler-level "voice is required" 400.
func TestPrepareSpeechRequestVoiceValidation(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantError bool
	}{
		{
			// Regression: an alias like "my-sfx" -> "eleven_text_to_sound_v2"
			// carries no "eleven_text_to_sound" substring, so a name-based check
			// would wrongly 400 it before the provider could dispatch it.
			name:      "elevenlabs alias without voice is deferred to provider",
			body:      `{"model":"elevenlabs/my-sfx","input":"glass shattering on concrete"}`,
			wantError: false,
		},
		{
			name:      "elevenlabs literal sound model without voice is allowed",
			body:      `{"model":"elevenlabs/eleven_text_to_sound_v2","input":"rain on a tin roof"}`,
			wantError: false,
		},
		{
			name:      "elevenlabs tts without voice is deferred to provider (no transport 400)",
			body:      `{"model":"elevenlabs/eleven_multilingual_v2","input":"hello there"}`,
			wantError: false,
		},
		{
			name:      "non-elevenlabs provider without voice still errors at the transport",
			body:      `{"model":"openai/tts-1","input":"hello there"}`,
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(tt.body)

			_, _, err := prepareSpeechRequest(ctx, nil)
			if tt.wantError && err == nil {
				t.Fatalf("expected voice-required error, got nil")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tt.wantError && err != nil && err.Error() != "voice is required for speech completion" {
				t.Fatalf("error = %q, want %q", err.Error(), "voice is required for speech completion")
			}
		})
	}
}

// TestSpeechLabelsACustomGeminiProviderAsPCM pins that /v1/audio/speech labels the raw PCM of a provider
// built on Gemini as it does Gemini's own, although the response names the custom provider.
func TestSpeechLabelsACustomGeminiProviderAsPCM(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"FAAOAAoABwA="}}]}}]}`)
	}))
	defer upstream.Close()
	log := bifrost.NewNoOpLogger()
	SetLogger(log)
	config := libtest.FileOnlyGovernance(t, &lib.Config{},
		map[schemas.ModelProvider]configstore.ProviderConfig{
			"my-gemini": {
				CustomProviderConfig:     &schemas.CustomProviderConfig{BaseProviderType: schemas.Gemini},
				NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL + "/v1beta", AllowPrivateNetwork: true},
				ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
			},
		},
		map[schemas.ModelProvider][]schemas.Key{
			"my-gemini": {{ID: "gemini-key", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("k"), Weight: 1}},
		},
		nil,
	)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: lib.NewBaseAccount(config), Logger: log})
	require.NoError(t, err)
	defer client.Shutdown()
	h, err := NewInferenceHandler(nil, client, config)
	require.NoError(t, err)

	for _, format := range []string{"", `,"response_format":"pcm"`} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		ctx.Request.SetRequestURI("/v1/audio/speech")
		ctx.Request.SetBodyString(`{"model":"my-gemini/gemini-2.5-flash-preview-tts","input":"hello","voice":"Kore"` + format + `}`)
		h.speech(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
		require.Equal(t, "audio/L16;codec=pcm;rate=24000", string(ctx.Response.Header.ContentType()), "format %q", format)
		require.Equal(t, "attachment; filename=speech.pcm", string(ctx.Response.Header.Peek("Content-Disposition")), "format %q", format)
	}
}
