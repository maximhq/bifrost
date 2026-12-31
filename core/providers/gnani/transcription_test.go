package gnani_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/gnani"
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
			require.NotNil(t, res.Usage)
			require.Equal(t, "duration", res.Usage.Type)
			require.Equal(t, 30.0, *res.Usage.Seconds)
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
	for _, tc := range []struct {
		body    string
		status  int
		message string
	}{
		{`{"success":false,"error":{"message":"corrupt audio"}}`, 400, "corrupt audio"},
		{`{"success":false,"detail":{"message":"invalid sample rate"}}`, 400, "invalid sample rate"},
		{`{"success":true}`, 0, "transcript"},
		{"{", 0, ""},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
		_, err := providerFor(t, server.URL).Transcription(ctx, schemas.Key{}, &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: bytes.Repeat([]byte{1}, 20)}})
		server.Close()
		require.NotNil(t, err)
		require.Contains(t, err.Error.Message, tc.message)
		if tc.status != 0 {
			require.Equal(t, new(tc.status), err.StatusCode)
		}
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

func TestPrismaWAVStreamingSizesAndExtensibleFormats(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"transcript":"ok"}`)
	}))
	defer server.Close()
	provider := providerFor(t, server.URL)
	for _, tc := range []struct {
		name      string
		samples   int
		dataSize  uint32
		subformat byte
		tooLong   bool
	}{
		{"piped", 8000, 0xffffffff, 0, false}, {"zero size", 8000, 0, 0, false},
		{"piped over limit", 30*8000 + 1, 0xffffffff, 0, true},
		{"extensible PCM boundary", 30 * 8000, 30 * 16000, 1, false},
		{"extensible PCM over limit", 30*8000 + 1, 30*16000 + 2, 1, true},
		{"extensible float over limit", 30*8000 + 1, 30*16000 + 2, 3, true},
		{"compressed extensible", 30*8000 + 1, 30*16000 + 2, 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audio := prismaWAV(tc.samples)
			binary.LittleEndian.PutUint32(audio[40:], tc.dataSize)
			if tc.subformat != 0 {
				ext := []byte{22, 0, 16, 0, 0, 0, 0, 0, tc.subformat, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
				audio = append(audio[:36:36], append(ext, audio[36:]...)...)
				binary.LittleEndian.PutUint32(audio[4:], uint32(len(audio)-8))
				binary.LittleEndian.PutUint32(audio[16:], 40)
				binary.LittleEndian.PutUint16(audio[20:], 0xfffe)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
			defer cancel()
			res, err := provider.Transcription(ctx, schemas.Key{}, &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: audio}})
			if tc.tooLong {
				require.NotNil(t, err)
				require.Contains(t, err.Error.Message, "30-second")
				return
			}
			require.Nil(t, err)
			require.Equal(t, "ok", res.Text)
		})
	}
}
func TestPrismaAPIErrorCapture(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprint(w, `{"detail":{"message":"bad audio","error_code":"invalid_audio"}}`)
	}))
	defer server.Close()
	for _, capture := range []bool{false, true} {
		ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
		ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, capture)
		_, err := providerFor(t, server.URL).Transcription(ctx, schemas.Key{}, &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: prismaWAV(2)}})
		cancel()
		require.NotNil(t, err)
		require.Equal(t, "bad audio", err.Error.Message)
		require.Equal(t, capture, err.ExtraFields.RawResponse != nil)
	}
}

func TestPrismaMultipartFieldOrder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader, err := r.MultipartReader()
		require.NoError(t, err)
		var fields []string
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			fields = append(fields, part.FormName())
		}
		require.Equal(t, []string{"audio_file", "format", "keyterms", "language_code", "model"}, fields)
		_, _ = fmt.Fprint(w, `{"success":true,"transcript":"ok"}`)
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	req := &schemas.BifrostTranscriptionRequest{Model: "prisma-v3.0", Input: &schemas.TranscriptionInput{File: prismaWAV(10)}, Params: &schemas.TranscriptionParameters{ExtraParams: map[string]any{"keyterms": "test", "format": "verbatim"}}}
	_, err := providerFor(t, server.URL).Transcription(ctx, schemas.Key{}, req)
	require.Nil(t, err)
}

func TestPrismaBatchJobs(t *testing.T) {
	const path = "/stt/v3/batch/jobs"
	const config = `{"config":{"model":"prisma-v3.0","language_code":"indic-auto","with_diarization":true,"with_denoise":true},"callback_url":"https://example.org/results"}`
	for _, tc := range []struct {
		method, resource, body string
		status                 int
	}{
		{"POST", "", config, 201}, {"POST", "/job/start", "", 202}, {"GET", "", "", 200}, {"GET", "/job", "", 200}, {"GET", "/job/files", "", 200}, {"POST", "/job/cancel", `{"reason":"stop"}`, 409},
	} {
		t.Run(tc.method+tc.resource, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != tc.method || r.URL.Path != path+tc.resource || string(body) != tc.body || r.Header.Get("X-API-Key-ID") != "selected" || r.Header.Get("Authorization") != "" {
					t.Error("unexpected batch request")
				}
				if tc.method == "GET" && r.URL.RawQuery != "limit=1&cursor=a%2Bb" {
					t.Error("lost pagination")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"job_id":"job"}`)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
			defer cancel()
			req := &schemas.BifrostPassthroughRequest{Path: path + tc.resource, Method: tc.method, Body: []byte(tc.body), SafeHeaders: map[string]string{"Content-Type": "application/json", "X-API-Key-ID": "caller", "Authorization": "Bearer caller"}}
			if tc.method == "GET" {
				req.RawQuery = "limit=1&cursor=a%2Bb"
			}
			if tc.body == config {
				req.Model = "prisma-v3.0"
			}
			res, bErr := providerFor(t, server.URL).Passthrough(ctx, schemas.Key{Value: *schemas.NewSecretVar("selected")}, req)
			require.Nil(t, bErr)
			require.Equal(t, tc.status, res.StatusCode)
			require.JSONEq(t, `{"job_id":"job"}`, string(res.Body))
		})
	}
}

func TestPrismaBatchAdmission(t *testing.T) {
	const path = "/stt/v3/batch/jobs"
	for _, req := range []schemas.BifrostPassthroughRequest{
		{Method: "POST", Path: path, Body: []byte(`{"config":{"model":"prisma-v2.5","model":"prisma-v3.0"}}`)},
		{Method: "POST", Path: path, Body: []byte(`{"config":{"model":"evon-v3.5"}}`)},
		{Method: "POST", Path: path, Form: &multipart.Form{Value: map[string][]string{"config": {`{}`, `{}`}}}},
		{Method: "GET", Path: path + "/../other"},
		{Method: "GET", Path: path + "/job/cancel"},
		{Method: "POST", Path: "/v1/chat/completions"},
	} {
		_, err := gnani.PassthroughModel(&req)
		require.Error(t, err)
	}
	for _, req := range []schemas.BifrostPassthroughRequest{
		{Method: "POST", Path: path, Form: &multipart.Form{Value: map[string][]string{"config": {`{"model":"prisma-v2.5"}`}}}},
		{Method: "POST", Path: "/stt/v3/batch/v2/jobs", Body: []byte(`{"config":{"model":"prisma-v2.5"},"source":{"type":"direct_upload_url"}}`)},
	} {
		model, err := gnani.PassthroughModel(&req)
		require.NoError(t, err)
		require.Equal(t, "prisma-v2.5", model)
	}
}

func BenchmarkPrismaBatchAdmission(b *testing.B) {
	req := &schemas.BifrostPassthroughRequest{
		Method: "POST", Path: "/stt/v3/batch/jobs",
		Form: &multipart.Form{Value: map[string][]string{"config": {`{"model":"prisma-v3.0","with_diarization":true}`}}},
	}
	for b.Loop() {
		if _, err := gnani.PassthroughModel(req); err != nil {
			b.Fatal(err)
		}
	}
}
