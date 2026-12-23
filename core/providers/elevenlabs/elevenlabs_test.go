package elevenlabs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestElevenlabsListModelsWithoutCatalog(t *testing.T) {
	for _, tc := range []struct {
		status int
		model  string
	}{
		{http.StatusOK, "eleven_turbo_v2_5"},
		{http.StatusOK, "scribe_v2"},
		{http.StatusUnauthorized, ""},
	} {
		t.Run(http.StatusText(tc.status)+"/"+tc.model, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write([]byte(`[{"model_id":"` + tc.model + `","name":"Upstream Model"}]`))
				} else {
					_, _ = w.Write([]byte(`{"detail":{"status":"invalid_api_key","message":"invalid api key"}}`))
				}
			}))
			defer server.Close()
			provider := elevenlabs.NewElevenlabsProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, AllowPrivateNetwork: true},
			}, bifrost.NewNoOpLogger())
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			response, failure := provider.ListModels(ctx, []schemas.Key{{
				ID: "key-1", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("test-key"),
			}}, &schemas.BifrostListModelsRequest{Provider: schemas.Elevenlabs})
			if tc.status != http.StatusOK {
				if failure == nil || failure.StatusCode == nil || *failure.StatusCode != tc.status {
					t.Fatalf("upstream status must be preserved, got %+v", failure)
				}
				return
			}
			if failure != nil {
				t.Fatal(failure.GetErrorString())
			}
			if len(response.Data) != 1 || response.Data[0].ID != "elevenlabs/"+tc.model {
				t.Fatalf("SDK without a catalog must retain the upstream-only listing, got %+v", response.Data)
			}
		})
	}
}

// A text-to-speech body and the voice of its path convert to the typed request governance, logs and cost read.
func TestElevenlabsSpeechRequestToBifrost(t *testing.T) {
	for _, tc := range []struct {
		name, modelID, wantModel string
		wantProvider             schemas.ModelProvider
	}{
		{"a model with no prefix", "eleven_v4_turbo", "eleven_v4_turbo", ""},
		{"a model of ElevenLabs by prefix", "elevenlabs/eleven_v4_turbo", "eleven_v4_turbo", schemas.Elevenlabs},
		{"a model of another provider", "openai/tts-1", "tts-1", schemas.OpenAI},
		{"no model", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			language := "hi"
			req := (&elevenlabs.ElevenlabsSpeechRequest{Text: "hello", ModelID: tc.modelID, LanguageCode: &language}).ToBifrostSpeechRequest("voice123")

			if req.Provider != tc.wantProvider || req.Model != tc.wantModel {
				t.Fatalf("provider and model = %q %q, want %q %q", req.Provider, req.Model, tc.wantProvider, tc.wantModel)
			}
			if req.Input.Input != "hello" || req.Params.VoiceConfig.Voice == nil || *req.Params.VoiceConfig.Voice != "voice123" || *req.Params.LanguageCode != "hi" {
				t.Fatalf("request = %+v %+v", req.Input, req.Params)
			}
		})
	}
}

// The model list is the Bifrost list in ElevenLabs' schema, as on the other native routes: each model under the id a
// client sends, which is the key's alias for an aliased model, with only what Bifrost knows of it. What ElevenLabs
// itself sent is not echoed.
func TestElevenlabsListModelsResponseIsTheBifrostList(t *testing.T) {
	name := "Eleven v4 Turbo"
	upstream := "eleven_multilingual_v2"
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "elevenlabs/eleven_v4_turbo", Name: &name},
			{ID: "elevenlabs/friendly", Alias: &upstream},
			{ID: "elevenlabs/eleven_flash_v2_5"},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{RawResponse: []any{json.RawMessage(`[{"model_id":"eleven_v4_turbo","can_do_text_to_speech":true,"languages":[{"language_id":"en","name":"English"}]}]`)}},
	}

	encoded, err := json.Marshal(elevenlabs.ToElevenlabsListModelsResponse(resp))

	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"model_id":"eleven_v4_turbo","name":"Eleven v4 Turbo"},{"model_id":"friendly"},{"model_id":"eleven_flash_v2_5"}]`; string(encoded) != want {
		t.Fatalf("list = %s, want %s", encoded, want)
	}
	if list := elevenlabs.ToElevenlabsListModelsResponse(nil); list != nil {
		t.Fatalf("list of no response = %+v", list)
	}
}

// A body forwarded as the client wrote it still names the model ElevenLabs knows, which the client may have written
// with the provider prefix or as a key's alias; the rest of the body goes as it was.
func TestElevenlabsSpeechRawBodyNamesTheResolvedModel(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"provider prefix", `{"text":"hi","model_id":"elevenlabs/eleven_v4_turbo","seed":3}`, `{"text":"hi","model_id":"eleven_v4_turbo","seed":3}`},
		{"key alias", `{"text":"hi","model_id":"friendly","seed":3}`, `{"text":"hi","model_id":"eleven_v4_turbo","seed":3}`},
		{"already named", `{"text":"hi","model_id":"eleven_v4_turbo","seed":3}`, `{"text":"hi","model_id":"eleven_v4_turbo","seed":3}`},
		{"no model", `{"text":"hi","seed":3}`, `{"text":"hi","seed":3}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got = string(body)
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte("audio-bytes"))
			}))
			defer server.Close()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			voice := "voice123"
			request := &schemas.BifrostSpeechRequest{
				Provider:       schemas.Elevenlabs,
				Model:          "eleven_v4_turbo",
				Input:          &schemas.SpeechInput{Input: "hi"},
				Params:         &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: &voice}},
				RawRequestBody: []byte(tc.body),
			}

			_, bifrostErr := passthroughProvider(t, server.URL).Speech(ctx, schemas.Key{Value: *schemas.NewSecretVar("provider-key")}, request)

			if bifrostErr != nil {
				t.Fatalf("speech failed: %+v", bifrostErr.Error)
			}
			if got != tc.want {
				t.Fatalf("upstream body = %s, want %s", got, tc.want)
			}
			if string(request.RawRequestBody) != tc.body {
				t.Fatalf("the client's body was changed in place: %s", request.RawRequestBody)
			}
		})
	}
}

// The last bytes of a stream can arrive in the same read as its end, and they are audio: a chunked body whose data and
// terminating chunk are written together ends in the read that returns the data.
func TestElevenlabsSpeechStreamKeepsTheBytesThatArriveWithTheEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: audio/mpeg\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\nb\r\naudio-bytes\r\n0\r\n\r\n")
		_ = rw.Flush()
	}))
	defer server.Close()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_v4_turbo",
		Input:    &schemas.SpeechInput{Input: "hi"},
		Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("voice-id")}},
	}
	passthrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	stream, bifrostErr := passthroughProvider(t, server.URL).SpeechStream(ctx, passthrough, nil, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, request)

	require.Nil(t, bifrostErr)
	var audio []byte
	for chunk := range stream {
		if chunk.BifrostSpeechStreamResponse != nil {
			audio = append(audio, chunk.BifrostSpeechStreamResponse.Audio...)
		}
	}
	require.Equal(t, "audio-bytes", string(audio))
}

// A body forwarded as the client wrote it names the model ElevenLabs knows on a stream as on a unary call.
func TestElevenlabsSpeechStreamNamesTheModelInARawBody(t *testing.T) {
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	defer server.Close()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	request := &schemas.BifrostSpeechRequest{
		Provider:       schemas.Elevenlabs,
		Model:          "eleven_v4_turbo",
		Input:          &schemas.SpeechInput{Input: "hi"},
		Params:         &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("voice-id")}},
		RawRequestBody: []byte(`{"text":"hi","model_id":"elevenlabs/eleven_v4_turbo","seed":3}`),
	}
	passthrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	stream, bifrostErr := passthroughProvider(t, server.URL).SpeechStream(ctx, passthrough, nil, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, request)

	require.Nil(t, bifrostErr)
	for range stream {
	}
	require.Equal(t, `{"text":"hi","model_id":"eleven_v4_turbo","seed":3}`, got)
}

// A stream is billed by the characters it spoke, which its last chunk reports as a unary response does.
func TestElevenlabsSpeechStreamReportsTheCharactersItSpoke(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	defer server.Close()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_v4_turbo",
		Input:    &schemas.SpeechInput{Input: "नमस्ते"}, // 6 characters in 18 bytes
		Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("voice-id")}},
	}
	passthrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	stream, bifrostErr := passthroughProvider(t, server.URL).SpeechStream(ctx, passthrough, nil, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, request)

	require.Nil(t, bifrostErr)
	var done *schemas.BifrostSpeechStreamResponse
	for chunk := range stream {
		if r := chunk.BifrostSpeechStreamResponse; r != nil && r.Type == schemas.SpeechStreamResponseTypeDone {
			done = r
		}
	}
	require.NotNil(t, done, "the stream ends with a done chunk")
	require.NotNil(t, done.Usage, "the done chunk carries the usage the cost is computed from")
	require.Equal(t, 6, done.Usage.InputChars)
}

func BenchmarkSpeechStreamFinalChunkUsage(b *testing.B) {
	request := &schemas.BifrostSpeechRequest{Input: &schemas.SpeechInput{Input: strings.Repeat("नमस्ते ", 700)}}
	b.ReportAllocs()
	for b.Loop() {
		done := &schemas.BifrostSpeechStreamResponse{Type: schemas.SpeechStreamResponseTypeDone}
		done.BackfillParams(request)
	}
}

// ElevenLabs bills a batch transcription for the audio it transcribed, which it reports as audio_duration_secs, trailing
// silence included, and per channel when the channels are transcribed apart.
func TestElevenlabsTranscriptionReportsTheAudioDurationAsUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		seconds *float64
	}{
		{"one transcript", `{"language_code":"eng","text":"hi","words":[{"text":"hi","type":"word","start":0,"end":1}],"audio_duration_secs":9.144}`, new(9.144)},
		{"a transcript per channel", `{"transcripts":[{"language_code":"eng","text":"a","words":[],"channel_index":0,"audio_duration_secs":6.144},{"language_code":"eng","text":"b","words":[],"channel_index":1,"audio_duration_secs":6.144}],"audio_duration_secs":12.288}`, new(12.288)},
		{"no duration", `{"language_code":"eng","text":"hi","words":[{"text":"hi","type":"word","start":0,"end":1}]}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			response, bifrostErr := passthroughProvider(t, server.URL).Transcription(ctx, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, &schemas.BifrostTranscriptionRequest{
				Provider: schemas.Elevenlabs,
				Model:    "scribe_v2",
				Input:    &schemas.TranscriptionInput{File: []byte("audio")},
			})

			require.Nil(t, bifrostErr)
			if tc.seconds == nil {
				require.Nil(t, response.Usage, "without the duration there is nothing to bill")
				return
			}
			require.NotNil(t, response.Usage)
			require.Equal(t, "duration", response.Usage.Type)
			require.NotNil(t, response.Usage.Seconds)
			require.InDelta(t, *tc.seconds, *response.Usage.Seconds, 1e-9)
		})
	}
}

// ElevenLabs serves WAV only for non-streaming requests, so wav is a real WAV there and stays raw PCM on a stream.
func TestElevenlabsSpeechOutputFormat(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		stream       bool
		want         string
	}{
		{"wav", "wav", false, "wav_44100"},
		{"wav on a stream", "wav", true, "pcm_44100"},
		{"pcm", "pcm", false, "pcm_44100"},
		{"pcm on a stream", "pcm", true, "pcm_44100"},
		{"mp3 by default", "", false, "mp3_44100_128"},
		{"opus", "opus", false, "opus_48000_128"},
		{"a native format", "ulaw_8000", false, "ulaw_8000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query().Get("output_format")
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte("audio-bytes"))
			}))
			defer server.Close()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			key := schemas.Key{Value: *schemas.NewSecretVar("xi-test")}
			request := &schemas.BifrostSpeechRequest{
				Provider: schemas.Elevenlabs,
				Model:    "eleven_v4_turbo",
				Input:    &schemas.SpeechInput{Input: "hi"},
				Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("voice-id")}, ResponseFormat: tc.format},
			}

			if tc.stream {
				passthrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return result, err
				}
				stream, bifrostErr := passthroughProvider(t, server.URL).SpeechStream(ctx, passthrough, nil, key, request)
				require.Nil(t, bifrostErr)
				for range stream {
				}
			} else {
				_, bifrostErr := passthroughProvider(t, server.URL).Speech(ctx, key, request)
				require.Nil(t, bifrostErr)
			}

			require.Equal(t, tc.want, got)
		})
	}
}

// A request that lacks the voice or the audio is the caller's mistake, so it is a 400 and never reaches ElevenLabs.
func TestElevenlabsRefusesAMissingVoiceOrFileAsABadRequest(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
	}))
	defer server.Close()
	provider := passthroughProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("xi-test")}
	withoutVoice := func() *schemas.BifrostSpeechRequest {
		return &schemas.BifrostSpeechRequest{
			Provider: schemas.Elevenlabs,
			Model:    "eleven_v4_turbo",
			Input:    &schemas.SpeechInput{Input: "hi"},
			Params:   &schemas.SpeechParameters{},
		}
	}

	for name, call := range map[string]func() *schemas.BifrostError{
		"speech without a voice": func() *schemas.BifrostError {
			_, err := provider.Speech(ctx, key, withoutVoice())
			return err
		},
		"speech stream without a voice": func() *schemas.BifrostError {
			_, err := provider.SpeechStream(ctx, func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return result, err
			}, nil, key, withoutVoice())
			return err
		},
		"transcription without a file or a URL": func() *schemas.BifrostError {
			_, err := provider.Transcription(ctx, key, &schemas.BifrostTranscriptionRequest{
				Provider: schemas.Elevenlabs,
				Model:    "scribe_v2",
				Input:    &schemas.TranscriptionInput{},
			})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			bifrostErr := call()

			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "an error without a status is a 500 to the client")
			require.Equal(t, 400, *bifrostErr.StatusCode)
			require.NotNil(t, bifrostErr.Error.Type)
			require.Equal(t, "invalid_request_error", *bifrostErr.Error.Type)
		})
	}
	require.Zero(t, calls, "a refused request must not reach ElevenLabs")
}

func TestElevenlabs(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("ELEVENLABS_API_KEY")) == "" {
		t.Skip("Skipping Elevenlabs tests because ELEVENLABS_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	realtimeAgentID := strings.TrimSpace(os.Getenv("ELEVENLABS_AGENT_ID"))
	hasRealtimeAgent := false

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:             schemas.Elevenlabs,
		SpeechSynthesisModel: "eleven_turbo_v2_5",
		TranscriptionModel:   "scribe_v1",
		RealtimeModel:        realtimeAgentID,
		SpeechSessionModel:   "eleven_v4_turbo",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false,
			TextCompletionStream:  false,
			SimpleChat:            false,
			CompletionStream:      false,
			MultiTurnConversation: false,
			ToolCalls:             false,
			MultipleToolCalls:     false,
			End2EndToolCalling:    false,
			AutomaticFunctionCall: false,
			ImageURL:              false,
			ImageBase64:           false,
			MultipleImages:        false,
			CompleteEnd2End:       false,
			SpeechSynthesis:       true,
			SpeechSynthesisStream: true,
			Transcription:         true,
			TranscriptionStream:   false,
			Embedding:             false,
			Reasoning:             false,
			ListModels:            false,
			Realtime:              hasRealtimeAgent,
			SpeechSession:         true,
		},
	}

	t.Run("ElevenlabsTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// The with-timestamps endpoint reports character timing in seconds as
// character_start_times_seconds / character_end_times_seconds. Speech must pass both
// alignments through to the client under the same names and units.
func TestElevenlabsSpeechWithTimestampsAlignment(t *testing.T) {
	t.Parallel()

	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"audio_base64": "AAAA",
			"alignment": {"characters": ["H", "i"], "character_start_times_seconds": [0.0, 0.18], "character_end_times_seconds": [0.18, 0.8]},
			"normalized_alignment": {"characters": ["H", "i"], "character_start_times_seconds": [0.0, 0.18], "character_end_times_seconds": [0.18, 0.8]}
		}`))
	}))
	defer server.Close()

	provider := elevenlabs.NewElevenlabsProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("xi-test")}

	response, bifrostErr := provider.Speech(ctx, key, &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_v4",
		Input:    &schemas.SpeechInput{Input: "Hi"},
		Params: &schemas.SpeechParameters{
			VoiceConfig:    &schemas.SpeechVoiceInput{Voice: schemas.Ptr("voice-id")},
			WithTimestamps: schemas.Ptr(true),
		},
	})
	require.Nil(t, bifrostErr)
	require.Equal(t, "/v1/text-to-speech/voice-id/with-timestamps", gotPath)
	require.NotNil(t, response.AudioBase64)
	require.Equal(t, "AAAA", *response.AudioBase64)

	// Assert on the JSON a client receives, field names included.
	body, err := sonic.Marshal(response)
	require.NoError(t, err)
	var got map[string]interface{}
	require.NoError(t, sonic.Unmarshal(body, &got))

	want := map[string]interface{}{
		"characters":                    []interface{}{"H", "i"},
		"character_start_times_seconds": []interface{}{0.0, 0.18},
		"character_end_times_seconds":   []interface{}{0.18, 0.8},
	}
	for _, field := range []string{"alignment", "normalized_alignment"} {
		t.Run(field, func(t *testing.T) {
			require.Equal(t, want, got[field])
		})
	}
}

// fakeSpeechUpstream is a provider socket a test drives: it feeds frames in and records what the session writes.
type fakeSpeechUpstream struct {
	reads     chan []byte
	writes    chan string
	closed    chan struct{}
	linger    chan struct{} // when set, reads keep delivering after Close until it is closed
	closeOnce sync.Once
}

func newFakeSpeechUpstream() *fakeSpeechUpstream {
	return &fakeSpeechUpstream{reads: make(chan []byte, 256), writes: make(chan string, 256), closed: make(chan struct{})}
}

func (f *fakeSpeechUpstream) ReadMessage() (int, []byte, error) {
	select {
	case frame := <-f.reads:
		return 1, frame, nil
	case <-f.closed:
		if f.linger == nil {
			return 0, nil, io.EOF
		}
		select {
		case frame := <-f.reads:
			return 1, frame, nil
		case <-f.linger:
			return 0, nil, io.EOF
		}
	}
}

func (f *fakeSpeechUpstream) WriteMessage(_ int, data []byte) error {
	select {
	case <-f.closed:
		return errors.New("closed")
	default:
	}
	f.writes <- string(data)
	return nil
}

func (f *fakeSpeechUpstream) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeSpeechUpstream) send(frame string) { f.reads <- []byte(frame) }

// fakeSpeechDialer hands out a fresh fake socket for every dial and remembers how it was dialed.
type fakeSpeechDialer struct {
	mu      sync.Mutex
	sockets []*fakeSpeechUpstream
	urls    []string
	headers []map[string]string
	err     *schemas.BifrostError
}

func (d *fakeSpeechDialer) dial(_ *schemas.BifrostContext, url string, headers map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	socket := newFakeSpeechUpstream()
	d.sockets = append(d.sockets, socket)
	d.urls = append(d.urls, url)
	d.headers = append(d.headers, headers)
	return socket, nil
}

func (d *fakeSpeechDialer) socket(i int) *fakeSpeechUpstream {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sockets[i]
}

func (d *fakeSpeechDialer) dials() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sockets)
}

func speechSessionProvider() *elevenlabs.ElevenlabsProvider {
	return elevenlabs.NewElevenlabsProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:      "https://eleven.example.test",
			ExtraHeaders: map[string]schemas.SecretVar{"x-residency": *schemas.NewSecretVar("in")},
		},
	}, bifrost.NewNoOpLogger())
}

func speechSessionRequest(params *schemas.SpeechParameters) *schemas.BifrostSpeechRequest {
	return &schemas.BifrostSpeechRequest{Provider: schemas.Elevenlabs, Model: "eleven_v4_turbo", Params: params}
}

func speechSessionVoice(voice string) *schemas.SpeechParameters {
	return &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: &voice}, ResponseFormat: "pcm_24000"}
}

// openSpeechSession opens a session on a fake dialer; call it inside a synctest bubble.
func openSpeechSession(t *testing.T, params *schemas.SpeechParameters) (schemas.SpeechSession, *fakeSpeechDialer) {
	t.Helper()
	dialer := &fakeSpeechDialer{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	session, bifrostErr := speechSessionProvider().OpenSpeechSession(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, speechSessionRequest(params), dialer.dial)
	if bifrostErr != nil {
		t.Fatal(bifrostErr.GetErrorString())
	}
	return session, dialer
}

func nextSpeechSessionWrite(t *testing.T, socket *fakeSpeechUpstream) string {
	t.Helper()
	synctest.Wait()
	select {
	case frame := <-socket.writes:
		return frame
	default:
		t.Fatal("the session wrote nothing")
		return ""
	}
}

func assertNoSpeechSessionWrite(t *testing.T, socket *fakeSpeechUpstream) {
	t.Helper()
	synctest.Wait()
	select {
	case frame := <-socket.writes:
		t.Fatalf("unexpected write %s", frame)
	default:
	}
}

// nextSpeechSessionEvent returns the next event as "type:segment", with the audio when there is any.
func nextSpeechSessionEvent(t *testing.T, session schemas.SpeechSession) *schemas.BifrostSpeechSessionEvent {
	t.Helper()
	synctest.Wait()
	select {
	case event, ok := <-session.Events():
		if !ok {
			t.Fatal("events are closed")
		}
		return event
	default:
		t.Fatal("the session sent no event")
		return nil
	}
}

func assertSpeechSessionEvent(t *testing.T, session schemas.SpeechSession, eventType schemas.SpeechSessionEventType, segment int) *schemas.BifrostSpeechSessionEvent {
	t.Helper()
	event := nextSpeechSessionEvent(t, session)
	if event.Type != eventType || event.Segment != segment {
		t.Fatalf("got %s segment %d, want %s segment %d", event.Type, event.Segment, eventType, segment)
	}
	return event
}

func assertSpeechSessionEventsClosed(t *testing.T, session schemas.SpeechSession) {
	t.Helper()
	synctest.Wait()
	select {
	case event, ok := <-session.Events():
		if ok {
			t.Fatalf("unexpected event %+v", event)
		}
	default:
		t.Fatal("events are still open")
	}
}

func assertNoSpeechSessionEvent(t *testing.T, session schemas.SpeechSession) {
	t.Helper()
	synctest.Wait()
	select {
	case event, ok := <-session.Events():
		t.Fatalf("unexpected event %+v (open %v)", event, ok)
	default:
	}
}

func TestElevenlabsSpeechSessionOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		params := speechSessionVoice("voice-1")
		params.LanguageCode = new("hi")
		params.WithTimestamps = new(true)
		params.EnableLogging = new(false) // an enterprise client's zero-retention opt-out reaches ElevenLabs
		params.ExtraParams = map[string]interface{}{"stability": 0.4}
		params.PronunciationDictionaryLocators = []schemas.SpeechPronunciationDictionaryLocator{{PronunciationDictionaryID: "dict-1", VersionID: new("v1")}}
		session, dialer := openSpeechSession(t, params)
		defer session.Close()

		if dialer.dials() != 1 {
			t.Fatalf("expected one dial, got %d", dialer.dials())
		}
		wantURL := "wss://eleven.example.test/v1/text-to-dialogue/stream-input?enable_logging=false&language_code=hi&model_id=eleven_v4_turbo&output_format=pcm_24000&sync_alignment=true"
		if dialer.urls[0] != wantURL {
			t.Fatalf("url = %s, want %s", dialer.urls[0], wantURL)
		}
		if dialer.headers[0]["xi-api-key"] != "test-key" || dialer.headers[0]["x-residency"] != "in" {
			t.Fatalf("headers = %v", dialer.headers[0])
		}
		wantConfig := `{"voices":["voice-1"],"voice_settings":{"stability":0.4},"pronunciation_dictionary_locators":[{"pronunciation_dictionary_id":"dict-1","version_id":"v1"}]}`
		if got := nextSpeechSessionWrite(t, dialer.socket(0)); got != wantConfig {
			t.Fatalf("registration = %s, want %s", got, wantConfig)
		}
		if format, rate := session.AudioFormat(); format != "pcm" || rate != 24000 {
			t.Fatalf("audio format = %s %d", format, rate)
		}
	})
}

func TestElevenlabsSpeechSessionOpenDefaultsAndRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		voice := "voice-2"
		session, dialer := openSpeechSession(t, &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{MultiVoiceConfig: []schemas.VoiceConfig{{Speaker: "a", Voice: voice}, {Speaker: "b", Voice: "voice-3"}}}})
		defer session.Close()
		if want := "wss://eleven.example.test/v1/text-to-dialogue/stream-input?model_id=eleven_v4_turbo&output_format=mp3_44100_128"; dialer.urls[0] != want {
			t.Fatalf("url = %s, want %s", dialer.urls[0], want)
		}
		if got := nextSpeechSessionWrite(t, dialer.socket(0)); got != `{"voices":["voice-2"]}` {
			t.Fatalf("registration = %s", got)
		}
		if format, rate := session.AudioFormat(); format != "mp3" || rate != 0 {
			t.Fatalf("audio format = %s %d", format, rate)
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		defer ctx.Cancel()
		provider := speechSessionProvider()
		if _, bifrostErr := provider.OpenSpeechSession(ctx, schemas.Key{}, speechSessionRequest(nil), dialer.dial); bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("a session without a voice must be a 400, got %+v", bifrostErr)
		}
		sound := speechSessionRequest(speechSessionVoice("voice-1"))
		sound.Model = "eleven_text_to_sound_v2"
		if _, bifrostErr := provider.OpenSpeechSession(ctx, schemas.Key{}, sound, dialer.dial); bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "unsupported_operation" {
			t.Fatalf("a sound model is not a session, got %+v", bifrostErr)
		}
		failing := &fakeSpeechDialer{err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial refused"}}}
		if _, bifrostErr := provider.OpenSpeechSession(ctx, schemas.Key{}, speechSessionRequest(speechSessionVoice("voice-1")), failing.dial); bifrostErr == nil || bifrostErr.Error.Message != "dial refused" {
			t.Fatalf("a dial failure must reach the caller, got %+v", bifrostErr)
		}
	})
}

func TestElevenlabsSpeechSessionTextFlushAndNewTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		defer session.Close()
		socket := dialer.socket(0)
		nextSpeechSessionWrite(t, socket) // registration

		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := session.SendText(""); err != nil {
			t.Fatal(err)
		}
		assertNoSpeechSessionWrite(t, socket)

		if err := session.SendText("Hello there, "); err != nil {
			t.Fatal(err)
		}
		if got := nextSpeechSessionWrite(t, socket); got != `{"inputs":[{"text":"Hello there, ","voice_id":"voice-1","new_turn":false}]}` {
			t.Fatalf("text frame = %s", got)
		}
		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := nextSpeechSessionWrite(t, socket); got != `{"flush":true}` {
			t.Fatalf("flush frame = %s", got)
		}
		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		assertNoSpeechSessionWrite(t, socket) // nothing was sent since the flush

		if err := session.SendText("and then more."); err != nil {
			t.Fatal(err)
		}
		if got := nextSpeechSessionWrite(t, socket); got != `{"inputs":[{"text":"and then more.","voice_id":"voice-1","new_turn":true}]}` {
			t.Fatalf("text after a flush must start a turn, got %s", got)
		}
		if err := session.SendText("Same turn."); err != nil {
			t.Fatal(err)
		}
		if got := nextSpeechSessionWrite(t, socket); got != `{"inputs":[{"text":"Same turn.","voice_id":"voice-1","new_turn":false}]}` {
			t.Fatalf("only the first text after a flush starts a turn, got %s", got)
		}
	})
}

func drainSpeechSessionWrites(t *testing.T, socket *fakeSpeechUpstream) []string {
	t.Helper()
	synctest.Wait()
	var frames []string
	for {
		select {
		case frame := <-socket.writes:
			frames = append(frames, frame)
		default:
			return frames
		}
	}
}

func TestElevenlabsSpeechSessionSegmentsAndEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		socket := dialer.socket(0)

		if err := session.SendText("First sentence is here. "); err != nil {
			t.Fatal(err)
		}
		socket.send(`{"audio":"QUFB"}`)
		socket.send(`{"audio":""}`) // empty audio frames are dropped
		socket.send(`{"audio":"QkJC"}`)
		if event := assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1); event.Audio != "QUFB" {
			t.Fatalf("audio = %s", event.Audio)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1)
		assertNoSpeechSessionEvent(t, session)

		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		socket.send(`{"is_final_audio_for_turn":true}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventSegmentDone, 1)

		if err := session.SendText("Second sentence follows. "); err != nil {
			t.Fatal(err)
		}
		socket.send(`{"audio":"Q0ND"}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 2)

		if err := session.End(); err != nil {
			t.Fatal(err)
		}
		writes := drainSpeechSessionWrites(t, socket)
		if len(writes) != 5 || writes[3] != `{"inputs":[{"text":"Second sentence follows. ","voice_id":"voice-1","new_turn":true}]}` || writes[4] != `{"close_socket":true}` {
			t.Fatalf("writes = %v", writes)
		}
		if err := session.SendText("too late"); err == nil {
			t.Fatal("text after End must be refused")
		}
		socket.send(`{"audio":"RERE"}`)
		socket.send(`{"is_final":true}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 2)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventSegmentDone, 2)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDone, 0)
		assertSpeechSessionEventsClosed(t, session)
		if session.Err() != nil {
			t.Fatalf("a finished session has no error, got %+v", session.Err())
		}
	})
}

func TestElevenlabsSpeechSessionEndAfterFlushClosesNoExtraSegment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		socket := dialer.socket(0)
		if err := session.SendText("Only sentence. "); err != nil {
			t.Fatal(err)
		}
		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := session.End(); err != nil {
			t.Fatal(err)
		}
		socket.send(`{"audio":"QUFB"}`)
		socket.send(`{"is_final_audio_for_turn":true}`)
		socket.send(`{"is_final":true}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventSegmentDone, 1)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDone, 0)
		assertSpeechSessionEventsClosed(t, session)
	})
}

func TestElevenlabsSpeechSessionEndWithoutSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, _ := openSpeechSession(t, speechSessionVoice("voice-1"))
		if err := session.Cancel(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventCancelled, 0)
		if err := session.End(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDone, 0)
		assertSpeechSessionEventsClosed(t, session)
	})
}

func TestElevenlabsSpeechSessionCancelRedialsOnNextText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		defer session.Close()
		first := dialer.socket(0)
		first.linger = make(chan struct{})
		if err := session.SendText("Something the user interrupts. "); err != nil {
			t.Fatal(err)
		}
		first.send(`{"audio":"QUFB"}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1)

		if err := session.Cancel(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventCancelled, 1)
		<-first.closed // the socket is closed, not flushed
		for _, frame := range drainSpeechSessionWrites(t, first) {
			if strings.Contains(frame, "flush") || strings.Contains(frame, "close_socket") {
				t.Fatalf("a cancel must not flush the socket, wrote %s", frame)
			}
		}
		first.send(`{"audio":"TEFURQ=="}`) // late audio the cancelled socket still delivers
		first.send(`{"is_final_audio_for_turn":true}`)
		synctest.Wait()
		close(first.linger)
		assertNoSpeechSessionEvent(t, session)
		if dialer.dials() != 1 {
			t.Fatalf("the session must not dial until there is text, dialed %d times", dialer.dials())
		}

		if err := session.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := session.SendText("A fresh sentence for the new socket. "); err != nil {
			t.Fatal(err)
		}
		if dialer.dials() != 2 || dialer.urls[1] != dialer.urls[0] {
			t.Fatalf("expected a second dial of the same url, got %v", dialer.urls)
		}
		second := dialer.socket(1)
		writes := drainSpeechSessionWrites(t, second)
		if len(writes) != 2 || writes[0] != `{"voices":["voice-1"]}` || writes[1] != `{"inputs":[{"text":"A fresh sentence for the new socket. ","voice_id":"voice-1","new_turn":false}]}` {
			t.Fatalf("the new socket must register the voice and start a fresh turn, wrote %v", writes)
		}
		second.send(`{"audio":"QkJC"}`)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 2)

		if err := session.Cancel(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventCancelled, 2)
	})
}

func TestElevenlabsSpeechSessionCancelWhileEnding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		if err := session.SendText("The reply is done being written. "); err != nil {
			t.Fatal(err)
		}
		if err := session.End(); err != nil {
			t.Fatal(err)
		}
		if err := session.Cancel(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventCancelled, 1)
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDone, 0)
		assertSpeechSessionEventsClosed(t, session)
		<-dialer.socket(0).closed
	})
}

func TestElevenlabsSpeechSessionKeepAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		socket := dialer.socket(0)
		nextSpeechSessionWrite(t, socket) // registration

		time.Sleep(9 * time.Second)
		assertNoSpeechSessionWrite(t, socket)
		time.Sleep(2 * time.Second)
		if got := nextSpeechSessionWrite(t, socket); got != `{"keep_alive":true}` {
			t.Fatalf("expected a keep alive after 10 s of silence, got %s", got)
		}
		// A write counts as activity.
		time.Sleep(6 * time.Second)
		if err := session.SendText("Still talking. "); err != nil {
			t.Fatal(err)
		}
		nextSpeechSessionWrite(t, socket)
		time.Sleep(6 * time.Second)
		assertNoSpeechSessionWrite(t, socket)

		// No keep alive follows the end of input.
		time.Sleep(6 * time.Second)
		if err := session.End(); err != nil {
			t.Fatal(err)
		}
		if got := nextSpeechSessionWrite(t, socket); got != `{"close_socket":true}` {
			t.Fatalf("expected close_socket, got %s", got)
		}
		time.Sleep(time.Minute)
		assertNoSpeechSessionWrite(t, socket)
		session.Close()
	})
}

func TestElevenlabsSpeechSessionErrorFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		socket := dialer.socket(0)
		if err := session.SendText("Text for a voice nobody registered. "); err != nil {
			t.Fatal(err)
		}
		socket.send(`{"message":"voice is not registered","error":"unregistered_voice","code":1008,"param":"voice_id"}`)
		assertSpeechSessionEventsClosed(t, session)
		bifrostErr := session.Err()
		if bifrostErr == nil || bifrostErr.Error == nil {
			t.Fatal("an error frame must end the session with an error")
		}
		if bifrostErr.Error.Message != "voice is not registered" || bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "unregistered_voice" || bifrostErr.Error.Param != "voice_id" {
			t.Fatalf("error = %+v", bifrostErr.Error)
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("a refused request is a 400, got %v", bifrostErr.StatusCode)
		}
		if bifrostErr.ExtraFields.Provider != schemas.Elevenlabs || bifrostErr.ExtraFields.RequestType != schemas.SpeechStreamRequest {
			t.Fatalf("extra fields = %+v", bifrostErr.ExtraFields)
		}
		if err := session.SendText("more"); err == nil {
			t.Fatal("a failed session must refuse text")
		}
		<-socket.closed
	})
}

func TestElevenlabsSpeechSessionUnexpectedClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		if err := session.SendText("Text before the provider drops. "); err != nil {
			t.Fatal(err)
		}
		_ = dialer.socket(0).Close()
		assertSpeechSessionEventsClosed(t, session)
		if bifrostErr := session.Err(); bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Message != schemas.ErrProviderStreamTruncated {
			t.Fatalf("a socket that drops before is_final is a truncated stream, got %+v", bifrostErr)
		}
	})
}

func TestElevenlabsSpeechSessionRedialFailureEndsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		if err := session.Cancel(); err != nil {
			t.Fatal(err)
		}
		assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventCancelled, 0)
		dialer.mu.Lock()
		dialer.err = &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial refused"}}
		dialer.mu.Unlock()
		if err := session.SendText("Text that needs a new socket. "); err == nil || err.Error() != "dial refused" {
			t.Fatalf("expected the dial failure, got %v", err)
		}
		assertSpeechSessionEventsClosed(t, session)
		if bifrostErr := session.Err(); bifrostErr == nil || bifrostErr.Error.Message != "dial refused" {
			t.Fatalf("the dial failure must end the session, got %+v", bifrostErr)
		}
	})
}

func TestElevenlabsSpeechSessionCloseIsIdempotent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		// Fill the event buffer so the reader is blocked sending when the session closes.
		if err := session.SendText("Text whose audio nobody reads. "); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 80; i++ {
			dialer.socket(0).send(`{"audio":"QUFB"}`)
		}
		synctest.Wait()
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		for range session.Events() { // drains what was queued, then ends
		}
		if session.Err() != nil {
			t.Fatalf("a closed session has no error, got %+v", session.Err())
		}
		for name, call := range map[string]func() error{"text": func() error { return session.SendText("x") }, "flush": session.Flush, "end": session.End, "cancel": session.Cancel} {
			if call() == nil {
				t.Fatalf("%s on a closed session must fail", name)
			}
		}
		<-dialer.socket(0).closed
		// The bubble ends only when the reader and keep alive goroutines have exited.
	})
}

func TestElevenlabsSpeechSessionAlignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, dialer := openSpeechSession(t, speechSessionVoice("voice-1"))
		defer session.Close()
		socket := dialer.socket(0)
		socket.send(`{"audio":"QUFB","alignment":{"chars":["H","i"],"char_start_times_ms":[0,50],"char_durations_ms":[50,70]},"normalized_alignment":{"chars":["h"],"char_start_times_ms":[0],"char_durations_ms":[1]}}`)
		socket.send(`{"audio":"","alignment":{"chars":["!"],"char_start_times_ms":[120],"char_durations_ms":[30]}}`)
		first := assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1)
		if first.Alignment == nil || strings.Join(first.Alignment.Characters, "") != "Hi" ||
			first.Alignment.CharacterStartTimesSeconds[1] != 0.05 || first.Alignment.CharacterEndTimesSeconds[0] != 0.05 || first.Alignment.CharacterEndTimesSeconds[1] != 0.12 {
			t.Fatalf("alignment = %+v", first.Alignment)
		}
		second := assertSpeechSessionEvent(t, session, schemas.SpeechSessionEventAudioDelta, 1)
		if second.Audio != "" || second.Alignment == nil || second.Alignment.CharacterEndTimesSeconds[0] != 0.15 {
			t.Fatalf("an alignment without audio must still be delivered, got %+v", second)
		}
	})
}

func BenchmarkElevenlabsSpeechSessionFrames(b *testing.B) {
	audio := strings.Repeat("QUFB", 4096) // a 12 KB audio chunk, as base64
	for name, frame := range map[string]string{
		"audio":     `{"audio":"` + audio + `"}`,
		"alignment": `{"audio":"` + audio + `","alignment":{"chars":["H","e","l","l","o"," ","t","h","e","r","e"],"char_start_times_ms":[0,40,80,120,160,200,240,280,320,360,400],"char_durations_ms":[40,40,40,40,40,40,40,40,40,40,40]}}`,
	} {
		b.Run(name, func(b *testing.B) {
			dialer := &fakeSpeechDialer{}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			session, bifrostErr := speechSessionProvider().OpenSpeechSession(ctx, schemas.Key{}, speechSessionRequest(speechSessionVoice("voice-1")), dialer.dial)
			if bifrostErr != nil {
				b.Fatal(bifrostErr.GetErrorString())
			}
			defer session.Close()
			socket := dialer.socket(0)
			payload := []byte(frame)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				socket.reads <- payload
				<-session.Events()
			}
		})
	}
}

// voiceUpstream records the escaped path of every request and answers with
// audio.
func voiceUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.EscapedPath())
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// speechWithVoice runs Speech or SpeechStream for voice and returns the error,
// draining a stream (the first error it delivers).
func speechWithVoice(t *testing.T, serverURL, voice string, stream bool) *schemas.BifrostError {
	t.Helper()
	return speechWithVoiceAt(t, serverURL, voice, stream, "")
}

// speechWithVoiceAt is speechWithVoice with the request's URL path override
// (BifrostContextKeyURLPath) set to urlPath when it is not "".
func speechWithVoiceAt(t *testing.T, serverURL, voice string, stream bool, urlPath string) *schemas.BifrostError {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if urlPath != "" {
		ctx.SetValue(schemas.BifrostContextKeyURLPath, urlPath)
	}
	key := schemas.Key{Value: *schemas.NewSecretVar("xi-test")}
	request := &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs,
		Model:    "eleven_v4_turbo",
		Input:    &schemas.SpeechInput{Input: "hi"},
		Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: &voice}},
	}
	provider := passthroughProvider(t, serverURL)
	if !stream {
		_, err := provider.Speech(ctx, key, request)
		return err
	}
	ch, err := provider.SpeechStream(ctx, func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}, nil, key, request)
	if err != nil {
		return err
	}
	// The first error the stream delivers, after the upstream answered 200, fails the call.
	var streamErr *schemas.BifrostError
	for chunk := range ch {
		if chunk != nil && chunk.BifrostError != nil && streamErr == nil {
			streamErr = chunk.BifrostError
		}
	}
	return streamErr
}

// TestSpeechWithVoiceAtReportsAMidStreamError: a speech stream that fails
// after the upstream answered 200 is a failed call for the voice tests, so their
// success checks cannot pass on a stream that broke.
func TestSpeechWithVoiceAtReportsAMidStreamError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("audio-bytes"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	t.Cleanup(server.Close)
	require.NotNil(t, speechWithVoiceAt(t, server.URL, "voice-1", true, ""), "a stream cut after 200 was reported as a success")
}

// TestElevenlabsRefusesAVoiceThatIsNotOnePathSegment: a voice that would add,
// remove or escape path segments, or carry a query or fragment, is refused as a
// bad request before anything is sent, on speech and on speech streams.
func TestElevenlabsRefusesAVoiceThatIsNotOnePathSegment(t *testing.T) {
	for _, voice := range []string{"../../v1/user", "..", ".", "a/b", `a\b`, "v?x=1", "v#frag", "v%2F..%2Fuser", "v\x01", "v\n"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q stream=%v", voice, stream), func(t *testing.T) {
				server, paths := voiceUpstream(t)
				bifrostErr := speechWithVoice(t, server.URL, voice, stream)
				require.Empty(t, paths(), "the request reached the upstream")
				require.NotNil(t, bifrostErr)
				require.NotNil(t, bifrostErr.StatusCode)
				require.Equal(t, 400, *bifrostErr.StatusCode)
			})
		}
	}
}

// TestElevenlabsVoiceIsSentAsOneEncodedSegment: an ordinary or non-ASCII voice
// id is sent as one path segment, percent-encoded once.
func TestElevenlabsVoiceIsSentAsOneEncodedSegment(t *testing.T) {
	for voice, want := range map[string]string{
		"21m00Tcm4TlvDq8ikWAM": "/v1/text-to-speech/21m00Tcm4TlvDq8ikWAM",
		"voice_id-1":           "/v1/text-to-speech/voice_id-1",
		"vöice":                "/v1/text-to-speech/v%C3%B6ice",
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%v", voice, stream), func(t *testing.T) {
				server, paths := voiceUpstream(t)
				require.Nil(t, speechWithVoice(t, server.URL, voice, stream))
				got := paths()
				require.Len(t, got, 1)
				expected := want
				if stream {
					expected += "/stream"
				}
				require.Equal(t, expected, got[0])
			})
		}
	}
}

// TestElevenlabsSoundGenerationReportsWholeSeconds: a sound effect with a
// requested duration reports that duration on usage as whole seconds, rounded
// to the nearest second as before.
func TestElevenlabsSoundGenerationReportsWholeSeconds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("sound-bytes"))
	}))
	defer server.Close()
	for duration, want := range map[float64]int{1.49: 1, 1.5: 2, 4: 4, 0.6: 1} {
		t.Run(fmt.Sprint(duration), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := passthroughProvider(t, server.URL).Speech(ctx, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, &schemas.BifrostSpeechRequest{
				Provider: schemas.Elevenlabs,
				Model:    "eleven_text_to_sound_v2",
				Input:    &schemas.SpeechInput{Input: "thunder"},
				Params:   &schemas.SpeechParameters{ExtraParams: map[string]interface{}{"duration_seconds": duration}},
			})
			require.Nil(t, bifrostErr)
			require.NotNil(t, resp.Usage)
			require.Equal(t, want, resp.Usage.AudioSeconds)
		})
	}
}

// TestElevenlabsSoundGenerationReportsExactSeconds: a sound effect reports the
// exact requested duration next to the rounded whole seconds.
func TestElevenlabsSoundGenerationReportsExactSeconds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("sound-bytes"))
	}))
	defer server.Close()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bifrostErr := passthroughProvider(t, server.URL).Speech(ctx, schemas.Key{Value: *schemas.NewSecretVar("xi-test")}, &schemas.BifrostSpeechRequest{
		Provider: schemas.Elevenlabs, Model: "eleven_text_to_sound_v2", Input: &schemas.SpeechInput{Input: "thunder"},
		Params: &schemas.SpeechParameters{ExtraParams: map[string]interface{}{"duration_seconds": 1.49}},
	})
	require.Nil(t, bifrostErr)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 1, resp.Usage.AudioSeconds)
	require.NotNil(t, resp.Usage.AudioSecondsExact)
	require.InDelta(t, 1.49, *resp.Usage.AudioSecondsExact, 1e-9)
}

// TestElevenlabsVoiceIsNotCheckedWhenTheURLIsOverridden: a complete custom URL
// or a custom path replaces the path the voice would be interpolated into, so a
// voice that is not one path segment is accepted there, on speech and streams.
func TestElevenlabsVoiceIsNotCheckedWhenTheURLIsOverridden(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("complete URL stream=%v", stream), func(t *testing.T) {
			server, paths := voiceUpstream(t)
			require.Nil(t, speechWithVoiceAt(t, server.URL, "folder/voice", stream, server.URL+"/custom/tts"))
			require.Equal(t, []string{"/custom/tts"}, paths())
		})
		t.Run(fmt.Sprintf("custom path stream=%v", stream), func(t *testing.T) {
			server, paths := voiceUpstream(t)
			require.Nil(t, speechWithVoiceAt(t, server.URL, "folder/voice", stream, "/custom/path"))
			require.Equal(t, []string{"/custom/path"}, paths())
		})
	}
}

// TestElevenlabsRefusesARequestWithoutAVoiceOnEveryPath: a speech request that
// names no voice is refused with 400 before anything is sent, on the default path,
// a custom path and a complete URL, on speech and on speech streams.
func TestElevenlabsRefusesARequestWithoutAVoiceOnEveryPath(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, override := range []string{"", "/custom/path", "complete URL"} {
			t.Run(fmt.Sprintf("override=%q stream=%v", override, stream), func(t *testing.T) {
				server, paths := voiceUpstream(t)
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				switch override {
				case "":
				case "complete URL":
					ctx.SetValue(schemas.BifrostContextKeyURLPath, server.URL+"/custom/tts")
				default:
					ctx.SetValue(schemas.BifrostContextKeyURLPath, override)
				}
				key := schemas.Key{Value: *schemas.NewSecretVar("xi-test")}
				request := &schemas.BifrostSpeechRequest{Provider: schemas.Elevenlabs, Model: "eleven_v4_turbo", Input: &schemas.SpeechInput{Input: "hi"}, Params: &schemas.SpeechParameters{}}
				provider := passthroughProvider(t, server.URL)
				var bifrostErr *schemas.BifrostError
				if stream {
					_, bifrostErr = provider.SpeechStream(ctx, func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
						return result, err
					}, nil, key, request)
				} else {
					_, bifrostErr = provider.Speech(ctx, key, request)
				}
				require.Empty(t, paths(), "the request reached the upstream")
				require.NotNil(t, bifrostErr)
				require.NotNil(t, bifrostErr.StatusCode)
				require.Equal(t, 400, *bifrostErr.StatusCode)
			})
		}
	}
}

// TestElevenlabsRefusesAnEmptyVoiceOnTheDefaultPath: an empty voice id would
// leave the default speech path without its voice segment, so it is refused
// before anything is sent, on speech and on speech streams.
func TestElevenlabsRefusesAnEmptyVoiceOnTheDefaultPath(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, paths := voiceUpstream(t)
			bifrostErr := speechWithVoice(t, server.URL, "", stream)
			require.Empty(t, paths(), "the request reached the upstream")
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode)
			require.Equal(t, 400, *bifrostErr.StatusCode)
		})
	}
}
