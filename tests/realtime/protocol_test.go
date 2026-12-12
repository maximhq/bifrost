package realtime

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Protocol: client events the gateway refuses, rewrites or must not forward.

// One response at a time: a second response.create while one is running is refused by the
// gateway, which never forwards it (the provider would refuse it too, with an error of its own),
// and the running turn finishes normally.
func TestProtocol_SecondResponseWhileOneIsActiveIsRefused(t *testing.T) {
	requireGateway(t)
	t.Parallel()
	s := openSession(t)
	s.configure(textSession())

	s.client.send(userMessage("Say hello."), responseCreate(), responseCreate())
	frames := s.client.collect("response.done")

	require.Equal(t, 1, countType(frames, "error"), "only the gateway's refusal: %s", typesOf(frames))
	assertError(t, findType(frames, "error"), "invalid_request_error", "already has an active response")
	assert.Equal(t, 1, countType(frames, "response.created"))
	assert.Equal(t, "success", s.turnRow().Status)
}

func TestProtocol_MalformedJSONIsRefusedAndTheSessionGoesOn(t *testing.T) {
	requireGateway(t)
	t.Parallel()
	s := openSession(t)

	s.client.sendRaw(`{"type": "response.create"`)
	s.client.expectError("invalid_request_error", "failed to parse realtime event JSON")

	s.client.send(inputAudioClear())
	s.client.until("input_audio_buffer.cleared")
}

func TestProtocol_BinaryFrameEndsTheSession(t *testing.T) {
	requireGateway(t)
	t.Parallel()
	s := openSession(t)

	s.client.sendBinary([]byte{0x00, 0x01, 0x02})

	s.client.expectError("invalid_request_error", "only accepts text messages")
	s.client.expectClosed()
}

// Model names inside a session.update are written the way Bifrost's clients write them,
// provider/model; the provider only knows the bare name, and would refuse the prefixed one.
func TestProtocol_SessionUpdateModelPrefixesAreStripped(t *testing.T) {
	requireGateway(t)
	t.Parallel()
	s := openSession(t)

	updated := s.configure(map[string]any{
		"type":  "realtime",
		"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"model": "openai/" + transcribeModel}}},
	})

	assert.Equal(t, transcribeModel, updated.Get("session.audio.input.transcription.model").Str)
}

// A transcription session names its model in the first session.update rather than in the URL.
// The gateway holds the frames until it knows the model, dials upstream with intent=transcription,
// and each completed transcription is a turn.
func TestProtocol_TranscriptionSessionDiscoversItsModelInBand(t *testing.T) {
	requireGateway(t)
	t.Parallel()
	c := connect(t, dial{query: "intent=transcription"})

	c.send(sessionUpdate(map[string]any{
		"type": "transcription",
		"audio": map[string]any{"input": map[string]any{
			"transcription":  map[string]any{"model": "openai/" + transcribeModel},
			"turn_detection": map[string]any{"type": "server_vad"},
		}},
	}))
	c.until("session.created")
	c.streamAudio("testdata/ask-weather.wav")
	frames := c.until("conversation.item.input_audio_transcription.completed")

	transcript := frames[len(frames)-1].Get("transcript").Str
	assert.Contains(t, strings.ToLower(transcript), "weather")
	row := waitTurnRows(t, c.vk, 1)[0]
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, transcribeModel, row.Model)
	assert.Contains(t, row.raw.Raw, transcript)
}

// This profile uses an existing Gnani-enabled gateway. Only the virtual key travels to Bifrost.
func TestGnaniPrismaRealtime(t *testing.T) {
	requireGateway(t)
	vk := os.Getenv("BIFROST_VIRTUAL_KEY")
	if vk == "" && os.Getenv("GNANI_API_KEY") == "" {
		t.Skip("set BIFROST_VIRTUAL_KEY for a Gnani-enabled gateway, or configure GNANI_API_KEY in a local gateway")
	}
	wav, err := os.ReadFile("testdata/ask-weather.wav")
	require.NoError(t, err)
	require.Equal(t, uint32(24000), binary.LittleEndian.Uint32(wav[24:28]))
	dataAt := bytes.Index(wav, []byte("data"))
	require.Positive(t, dataAt)
	pcm := wav[dataAt+8:]
	// Prisma accepts 48 kHz. Repeat each 24 kHz fixture sample twice to preserve its duration.
	audio := make([]byte, 0, 2*len(pcm))
	for i := 0; i+1 < len(pcm); i += 2 {
		audio = append(audio, pcm[i], pcm[i+1], pcm[i], pcm[i+1])
	}
	for _, model := range []string{"prisma-v2.5", "prisma-v3.0"} {
		t.Run(model, func(t *testing.T) {
			d := dial{query: "intent=transcription", token: vk}
			if vk == "" {
				d.vk = createVirtualKey(t, keySpec{provider: "gnani", allowedModels: []string{model}})
			}
			c := connect(t, d)
			options := map[string]any{"model": "gnani/" + model, "language": "en", "format": "transcribe"}
			if model == "prisma-v3.0" {
				options["keyterms"] = []string{"Paris"}
				options["prompt"] = "Weather in Europe"
			}
			input := map[string]any{
				"format":         map[string]any{"type": "audio/pcm", "rate": 48000},
				"transcription":  options,
				"turn_detection": map[string]any{"type": "server_vad", "threshold": 0.6, "silence_duration_ms": 600},
			}
			c.send(sessionUpdate(map[string]any{"type": "transcription", "audio": map[string]any{"input": input}}))
			opened := c.until("session.updated")
			require.Equal(t, "session.created", opened[0].Get("type").String())
			c.send(sessionUpdate(map[string]any{"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"enable_substitution": false, "format": "verbatim"}}}}))
			c.until("session.updated")
			for off := 0; off < len(audio); off += 4093 {
				part := audio[off:min(off+4093, len(audio))]
				c.send(inputAudioAppend(base64.StdEncoding.EncodeToString(part)))
			}
			c.send(event{"type": "input_audio_buffer.commit"})
			frames := c.until("conversation.item.input_audio_transcription.completed")
			final := frames[len(frames)-1]
			text := strings.ToLower(final.Get("transcript").String())
			require.Contains(t, text, "weather")
			require.Contains(t, text, "paris")
			committedID := findType(frames, "input_audio_buffer.committed").Get("item_id").Str
			require.NotEmpty(t, committedID)
			require.Equal(t, committedID, final.Get("item_id").Str)
			require.False(t, findType(frames, "conversation.item.input_audio_transcription.delta").Exists())
		})
	}
}
