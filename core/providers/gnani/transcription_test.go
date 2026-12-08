package gnani_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func prismaWAV(samples int) []byte {
	audio := make([]byte, 44+samples*2)
	copy(audio, "RIFF")
	binary.LittleEndian.PutUint32(audio[4:], uint32(len(audio)-8))
	copy(audio[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(audio[16:], 16)
	binary.LittleEndian.PutUint16(audio[20:], 1)
	binary.LittleEndian.PutUint16(audio[22:], 1)
	binary.LittleEndian.PutUint32(audio[24:], 8000)
	binary.LittleEndian.PutUint32(audio[28:], 16000)
	binary.LittleEndian.PutUint16(audio[32:], 2)
	binary.LittleEndian.PutUint16(audio[34:], 16)
	copy(audio[36:], "data")
	binary.LittleEndian.PutUint32(audio[40:], uint32(samples*2))
	return audio
}

func TestPrismaFileTranscription(t *testing.T) {
	for _, tc := range []struct {
		model, lang, wantLang, wantModel string
		options                          map[string]any
	}{
		{"prisma-v2.5", "hi", "hi-IN", "", map[string]any{"bias_list": []string{"Timbre"}, "bias_score": 1.5}},
		{"prisma-v3.0", "", "indic-auto", "prisma-v3.0", map[string]any{"format": "codemix", "keyterms": []string{"Timbre"}, "previous_text": "context", "enable_substitution": true}},
		{"prisma-v3.0", "hi,en-IN", "hi-IN,en-IN", "prisma-v3.0", nil},
	} {
		t.Run(tc.model+tc.lang, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/stt/v3", r.URL.Path)
				require.Equal(t, "selected", r.Header.Get("X-API-Key-ID"))
				require.NoError(t, r.ParseMultipartForm(1<<20))
				require.Equal(t, tc.wantLang, r.FormValue("language_code"))
				require.Equal(t, tc.wantModel, r.FormValue("model"))
				f, h, err := r.FormFile("audio_file")
				require.NoError(t, err)
				defer func() { _ = f.Close() }()
				require.Equal(t, "question.wav", h.Filename)
				for field := range tc.options {
					require.NotEmpty(t, r.FormValue(field))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"success":true,"transcript":"","detected_language_code":"hi-IN"}`)
			}))
			defer server.Close()
			req := &schemas.BifrostTranscriptionRequest{Model: tc.model, Input: &schemas.TranscriptionInput{File: prismaWAV(30 * 8000), Filename: "question.wav"}, Params: &schemas.TranscriptionParameters{Language: new(tc.lang), ExtraParams: tc.options}}
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := providerFor(t, server.URL).Transcription(ctx, schemas.Key{Value: *schemas.NewSecretVar("selected")}, req)
			require.Nil(t, err)
			require.Empty(t, res.Text)
			require.Equal(t, "hi-IN", *res.Language)
		})
	}
}

func TestPrismaRejectsInvalidAudioAndLanguage(t *testing.T) {
	provider := providerFor(t, "https://invalid.example")
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	for _, tc := range []struct {
		model, language string
		audio           []byte
	}{
		{"prisma-v2.5", "", prismaWAV(8000)}, {"prisma-v2.5", "indic-auto", prismaWAV(8000)}, {"prisma-v3.0", "fr", prismaWAV(8000)}, {"prisma-v3.0", "hi,en,ta,te,kn", prismaWAV(8)}, {"prisma-v3.0", "", prismaWAV(30*8000 + 1)}, {"prisma-v3.0", "", prismaWAV(8000)[:25]}, {"prisma-v3.0", "", nil}, {"evon-v3.5", "hi", prismaWAV(8)},
	} {
		_, err := provider.Transcription(ctx, schemas.Key{}, &schemas.BifrostTranscriptionRequest{Model: tc.model, Params: &schemas.TranscriptionParameters{Language: new(tc.language)}, Input: &schemas.TranscriptionInput{File: tc.audio}})
		require.NotNil(t, err)
		require.Equal(t, 400, *err.StatusCode)
	}
	for _, body := range []string{`{"success":false,"error":{"message":"corrupt audio"}}`, `{"success":true}`, "{"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		_, err := providerFor(t, server.URL).Transcription(ctx, schemas.Key{}, &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: bytes.Repeat([]byte{1}, 20)}})
		server.Close()
		require.NotNil(t, err)
	}
}

func TestPrismaTruncatedTranscript(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"transcript":"partial","truncated":true}`)
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	provider := providerFor(t, server.URL)
	req := &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: prismaWAV(8000)}}
	result, err := provider.Transcription(ctx, schemas.Key{}, req)
	require.Nil(t, err)
	require.True(t, result.Truncated)
	require.Equal(t, "partial", result.Text)
	req.Params = &schemas.TranscriptionParameters{ResponseFormat: new("text")}
	_, err = provider.Transcription(ctx, schemas.Key{}, req)
	require.NotNil(t, err)
	require.Contains(t, err.Error.Message, "partial transcript")
}
