package lib

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
)

func TestSpeechContentType(t *testing.T) {
	wav := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	ogg := []byte("OggS\x00\x02opus-frames")
	flac := []byte("fLaC\x00\x00\x00\x22")
	mp3 := []byte("ID3\x04\x00mp3-frames")
	raw := []byte{0x01, 0x02, 0x03, 0x04}
	for _, tc := range []struct {
		name   string
		format string
		audio  []byte
		want   string
	}{
		{"wav bytes win over the requested format", "mp3", wav, "audio/wav"},
		{"ogg bytes win over the requested format", "wav", ogg, "audio/ogg"},
		{"flac bytes win over the requested format", "", flac, "audio/flac"},
		{"mp3 bytes", "mp3", mp3, "audio/mpeg"},
		{"wav requested, no signature", "wav", raw, "audio/wav"},
		{"opus requested, no signature", "opus", raw, "audio/opus"},
		{"aac requested", "aac", raw, "audio/aac"},
		{"flac requested, no signature", "flac", raw, "audio/flac"},
		{"elevenlabs mp3 format", "mp3_44100_128", raw, "audio/mpeg"},
		{"elevenlabs pcm format", "pcm_16000", raw, "application/octet-stream"},
		{"elevenlabs ulaw format", "ulaw_8000", raw, "application/octet-stream"},
		{"empty format keeps the mp3 default", "", raw, "audio/mpeg"},
		{"unknown format keeps the mp3 default", "weird", raw, "audio/mpeg"},
		{"empty audio", "wav", nil, "audio/wav"},
		{"RIFF that is not WAVE", "", []byte("RIFF\x24\x00\x00\x00AVI "), "audio/mpeg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SpeechContentType(tc.format, tc.audio))
		})
	}
}

func TestSpeechAttachmentFilename(t *testing.T) {
	for format, want := range map[string]string{
		"": "speech.mp3", "mp3": "speech.mp3", "mp3_22050_32": "speech.mp3", "opus": "speech.opus", "aac": "speech.aac",
		"flac": "speech.flac", "wav": "speech.wav", "pcm_16000": "speech.pcm", "ulaw_8000": "speech.ulaw", "alaw_8000": "speech.alaw", "weird": "speech.mp3",
	} {
		assert.Equal(t, want, SpeechAttachmentFilename(format), "format %q", format)
	}
}

func TestSpeechLabels(t *testing.T) {
	pcm := []byte{0x14, 0x00, 0x0e, 0x00, 0x0a, 0x00, 0x07, 0x00}
	mp3Lookalike := []byte{0xff, 0xfb, 0x01, 0x00, 0x02, 0x00} // headerless samples whose first bytes match an mp3 frame
	wav := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	response := func(provider schemas.ModelProvider, model string, audio []byte) *schemas.BifrostSpeechResponse {
		return &schemas.BifrostSpeechResponse{Audio: audio, ExtraFields: schemas.BifrostResponseExtraFields{RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: model}}}
	}
	builtOn := func(base schemas.ModelProvider) *schemas.BifrostContext {
		return schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline, schemas.BifrostContextKeyBaseProviderType, base)
	}
	for _, tc := range []struct {
		name, format       string
		ctx                *schemas.BifrostContext
		resp               *schemas.BifrostSpeechResponse
		contentType, fname string
	}{
		{"gemini raw pcm without a format", "", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"gemini raw pcm asked as pcm", "pcm", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"gemini pcm that looks like mp3", "", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", mp3Lookalike), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"vertex gemini raw pcm", "", nil, response(schemas.Vertex, "gemini-2.5-flash-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"vertex gemini raw pcm under the google/ prefix", "pcm", nil, response(schemas.Vertex, "google/gemini-2.5-flash-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"gemini raw pcm whose samples open like a wav header", "pcm", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", wav), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"gemini raw pcm without a format whose samples open like a wav header", "", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", wav), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"gemini wav", "wav", nil, response(schemas.Gemini, "gemini-2.5-flash-preview-tts", wav), "audio/wav", "speech.wav"},
		{"vertex gemini wav under the google/ prefix", "wav", nil, response(schemas.Vertex, "google/gemini-2.5-flash-tts", wav), "audio/wav", "speech.wav"},
		{"vertex chirp mp3 keeps the mp3 default", "", nil, response(schemas.Vertex, "chirp-3-hd", pcm), "audio/mpeg", "speech.mp3"},
		{"openai keeps the mp3 default", "", nil, response(schemas.OpenAI, "tts-1", pcm), "audio/mpeg", "speech.mp3"},
		{"custom gemini raw pcm asked as pcm", "pcm", builtOn(schemas.Gemini), response("my-gemini", "gemini-2.5-flash-preview-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"custom gemini wav", "wav", builtOn(schemas.Gemini), response("my-gemini", "gemini-2.5-flash-preview-tts", wav), "audio/wav", "speech.wav"},
		{"custom openai keeps its label", "pcm", builtOn(schemas.OpenAI), response("my-openai", "gemini-2.5-flash-preview-tts", pcm), "application/octet-stream", "speech.pcm"},
		{"a cached gemini answer to an openai request", "", builtOn(schemas.OpenAI), response(schemas.Gemini, "gemini-2.5-flash-preview-tts", pcm), "audio/L16;codec=pcm;rate=24000", "speech.pcm"},
		{"a cached openrouter answer to a gemini request", "", builtOn(schemas.Gemini), response(schemas.OpenRouter, "gemini-2.5-flash-preview-tts", pcm), "audio/mpeg", "speech.mp3"},
		{"no response", "opus", nil, nil, "audio/opus", "speech.opus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType, filename := SpeechLabels(tc.ctx, tc.format, tc.resp)
			assert.Equal(t, tc.contentType, contentType)
			assert.Equal(t, tc.fname, filename)
		})
	}
}

func BenchmarkSpeechLabels(b *testing.B) {
	pcm := make([]byte, 4096)
	wav := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), pcm...)
	routed := func(provider schemas.ModelProvider, model string, audio []byte) *schemas.BifrostSpeechResponse {
		return &schemas.BifrostSpeechResponse{Audio: audio, ExtraFields: schemas.BifrostResponseExtraFields{RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: model}}}
	}
	for _, bc := range []struct {
		name, format string
		resp         *schemas.BifrostSpeechResponse
	}{
		{"gemini pcm", "", routed(schemas.Gemini, "gemini-2.5-flash-preview-tts", pcm)},
		{"gemini wav", "wav", routed(schemas.Gemini, "gemini-2.5-flash-preview-tts", wav)},
		{"openai mp3", "mp3", routed(schemas.OpenAI, "tts-1", pcm)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = SpeechLabels(nil, bc.format, bc.resp)
			}
		})
	}
}
