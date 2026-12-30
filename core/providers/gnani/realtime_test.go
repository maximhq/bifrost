package gnani_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type prismaWrite struct {
	kind int
	data []byte
	at   time.Time
}

type prismaSocket struct{ writes chan prismaWrite }

func (s *prismaSocket) ReadMessage() (int, []byte, error) { return 0, nil, io.EOF }
func (s *prismaSocket) WriteMessage(kind int, data []byte) error {
	s.writes <- prismaWrite{kind, bytes.Clone(data), time.Now()}
	return nil
}
func (*prismaSocket) Close() error { return nil }

func prismaUpdate(model, lang string, rate int) []byte {
	return fmt.Appendf(nil, `{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"gnani/%s","language":"%s"},"format":{"type":"audio/pcm","rate":%d}}}}}`, model, lang, rate)
}

func TestPrismaRealtimeHandshakeAndAudio(t *testing.T) {
	for _, rate := range []int{8000, 16000, 44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			t.Parallel()
			p := providerFor(t, "https://example.org")
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			socket := &prismaSocket{make(chan prismaWrite, 8)}
			w, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{Value: *schemas.NewSecretVar("selected")}, "prisma-v2.5", "transcription", [][]byte{prismaUpdate("prisma-v2.5", "hi", rate)}, func(_ *schemas.BifrostContext, url string, h map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
				require.Equal(t, "wss://example.org/stt/v3/stream", url)
				require.Equal(t, "selected", h["x-api-key-id"])
				require.Equal(t, "hi-IN", h["language_code"])
				require.Equal(t, strconv.Itoa(rate), h["x-sample-rate"])
				require.Equal(t, "prisma-v2.5", h["model"])
				return socket, nil
			})
			require.Nil(t, err)
			t.Cleanup(func() { require.NoError(t, w.Close()) })
			data := bytes.Repeat([]byte{0x34, 0x12}, 1551)
			for _, chunk := range [][]byte{data[:1], data[1:1703], data[1703:]} {
				require.NoError(t, w.WriteMessage(2, chunk))
			}
			require.NoError(t, w.WriteMessage(1, []byte(`{"type":"commit"}`)))
			var pcm []byte
			var previous time.Time
			for i := 0; i < 5; i++ {
				select {
				case frame := <-socket.writes:
					if i == 4 {
						require.Equal(t, 1, frame.kind)
						require.JSONEq(t, `{"type":"commit"}`, string(frame.data))
						break
					}
					require.Equal(t, 2, frame.kind)
					require.Len(t, frame.data, 1024)
					if !previous.IsZero() {
						require.GreaterOrEqual(t, frame.at.Sub(previous), time.Second*512/time.Duration(rate)-time.Millisecond)
					}
					previous = frame.at
					pcm = append(pcm, frame.data...)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for paced audio")
				}
			}
			require.Equal(t, data, pcm[:len(data)])
			require.Equal(t, make([]byte, len(pcm)-len(data)), pcm[len(data):])
			cancel()
			require.NoError(t, w.Close())
			require.Error(t, w.WriteMessage(2, data))
		})
	}
}

func TestPrismaRealtimeEvents(t *testing.T) {
	p := providerFor(t, "https://example.org")
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	socket := &prismaSocket{make(chan prismaWrite, 1)}
	dial := func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		return socket, nil
	}
	for _, bad := range [][]byte{prismaUpdate("prisma-v3.0", "en", 24000), prismaUpdate("prisma-v3.0", "invalid", 16000), []byte(`{"type":"session.update","session":{"input_audio_format":"g711_ulaw"}}`)} {
		_, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", [][]byte{bad}, dial)
		require.NotNil(t, err)
	}
	_, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v2.5", "transcription", nil, dial)
	require.NotNil(t, err)
	stream, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", nil, dial)
	require.Nil(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	tr, err := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
	require.Nil(t, err)
	tr.Open()
	client := func(frame string) []json.RawMessage {
		t.Helper()
		out, err := tr.ToClient([]byte(frame))
		require.NoError(t, err)
		return out.Client
	}
	initial, parseErr := schemas.ParseRealtimeEvent(prismaUpdate("prisma-v3.0", "indic-auto", 16000))
	require.NoError(t, parseErr)
	ack, sendErr := tr.ToProvider(initial)
	require.NoError(t, sendErr)
	require.Empty(t, ack.Client)
	created := client(`{"type":"connected"}`)
	require.Len(t, created, 2)
	require.Equal(t, "session.created", gjson.GetBytes(created[0], "type").String())
	require.Equal(t, "session.updated", gjson.GetBytes(created[1], "type").String())
	require.Equal(t, "indic-auto", gjson.GetBytes(created[0], "session.audio.input.transcription.language").String())
	e, parseErr := schemas.ParseRealtimeEvent(prismaUpdate("prisma-v3.0", "hi", 16000))
	require.NoError(t, parseErr)
	update, errGo := tr.ToProvider(e)
	require.NoError(t, errGo)
	require.Len(t, update.Provider, 2)
	require.JSONEq(t, `{"type":"commit"}`, string(update.Provider[0]))
	require.JSONEq(t, `{"type":"update_settings","language_code":"hi-IN"}`, string(update.Provider[1]))
	// Switch back before the first change has been acknowledged by Prisma.
	back, errGo := tr.ToProvider(initial)
	require.NoError(t, errGo)
	require.Len(t, back.Provider, 2)
	require.Empty(t, back.Client)
	require.JSONEq(t, `{"type":"update_settings","language_code":"indic-auto"}`, string(back.Provider[1]))
	now := client(`{"type":"settings_updated","config":{"language_code":"hi-IN"}}`)
	require.Equal(t, "hi-IN", gjson.GetBytes(now[0], "session.audio.input.transcription.language").String())
	backAck := client(`{"type":"settings_updated","config":{"language_code":"indic-auto"}}`)
	require.Equal(t, "indic-auto", gjson.GetBytes(backAck[0], "session.audio.input.transcription.language").String())
	start := client(`{"type":"speech_start","utterance_id":"a"}`)
	item := gjson.GetBytes(start[0], "item_id").String()
	require.NotEmpty(t, item)
	boundary := client(`{"type":"processing"}`)
	require.Len(t, boundary, 2)
	require.Equal(t, item, gjson.GetBytes(boundary[1], "item_id").String())
	require.Empty(t, client(`{"type":"transcript","is_final":false,"text":"unconfirmed"}`))
	final := `{"type":"transcript","utterance_id":"a","segment_index":1,"text":"नमस्ते","audio_duration_ms":1500,"detected_language_code":"hi-IN"}`
	reply := client(final)
	require.Len(t, reply, 1)
	require.Equal(t, item, gjson.GetBytes(reply[0], "item_id").String())
	require.Equal(t, "नमस्ते", gjson.GetBytes(reply[0], "transcript").String())
	require.Equal(t, 1.5, gjson.GetBytes(reply[0], "usage.seconds").Float())
	require.Empty(t, client(final))
	require.Equal(t, "error", gjson.GetBytes(client(`{"type":"error","message":"session expired"}`)[0], "type").String())
	require.Empty(t, tr.Close(1001, "session expired").Client)
}

// synctest runs the production pacer on a virtual clock, so a full minute
// of audio can pass through the same socket and translator in a unit test.
func TestPrismaRecordedMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
		defer cancel()
		p := providerFor(t, "https://example.org")
		socket := &prismaSocket{make(chan prismaWrite)}
		w, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", nil, func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
			return socket, nil
		})
		require.Nil(t, err)
		defer func() { require.NoError(t, w.Close()) }()
		tr, err := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
		require.Nil(t, err)
		tr.Open()
		pcm := bytes.Repeat([]byte{0x34, 0x12}, 60*16000)
		reply := make(chan []byte, 1)
		go func() {
			var received []byte
			for {
				select {
				case <-ctx.Done():
					return
				case msg := <-socket.writes:
					if msg.kind == 2 {
						received = append(received, msg.data...)
						continue
					}
					if bytes.Equal(pcm, received) && string(msg.data) == `{"type":"commit"}` {
						reply <- []byte(`{"type":"transcript","utterance_id":"a","text":"a full minute","audio_duration_ms":60000}`)
					} else {
						reply <- nil
					}
					return
				}
			}
		}()
		require.NoError(t, w.WriteMessage(2, pcm))
		require.NoError(t, w.WriteMessage(1, []byte(`{"type":"commit"}`)))
		msg := <-reply
		require.NotEmpty(t, msg)
		out, parseErr := tr.ToClient(msg)
		require.NoError(t, parseErr)
		last := out.Client[len(out.Client)-1]
		require.Equal(t, "conversation.item.input_audio_transcription.completed", gjson.GetBytes(last, "type").String())
		require.Equal(t, "a full minute", gjson.GetBytes(last, "transcript").String())
	})
}

func TestPrismaReplaysNegotiatedSettings(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	p := providerFor(t, "https://example.org")
	rate := []byte(`{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":8000}}}}}`)
	audio := []byte(`{"type":"input_audio_buffer.append","audio":"AQI="}`)
	update := prismaUpdate("prisma-v3.0", "en", 16000)
	_, failure := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", [][]byte{rate, audio, update},
		func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
			t.Fatal("must reject a rate change after buffered audio before dialing")
			return nil, nil
		})
	require.NotNil(t, failure)
	require.Equal(t, 400, *failure.StatusCode)
	require.Contains(t, failure.Error.Message, "sample rate")

	// The rate can change until the first append. Later updates must keep it.
	frames := [][]byte{rate, update, audio, update}
	socket := &prismaSocket{make(chan prismaWrite, 1)}
	w, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", frames, func(_ *schemas.BifrostContext, _ string, h map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		require.Equal(t, "16000", h["x-sample-rate"])
		return socket, nil
	})
	require.Nil(t, err)
	defer func() { require.NoError(t, w.Close()) }()
	tr, err := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
	require.Nil(t, err)
	tr.Open()
	for i, frame := range frames {
		e, err := schemas.ParseRealtimeEvent(frame)
		require.NoError(t, err)
		out, err := tr.ToProvider(e)
		require.NoError(t, err)
		if i == 2 {
			require.Len(t, out.Provider, 1)
			require.Equal(t, []byte{1, 2}, []byte(out.Provider[0]))
		} else {
			require.Empty(t, out.Provider)
		}
	}
	connected, parseErr := tr.ToClient([]byte(`{"type":"connected"}`))
	require.NoError(t, parseErr)
	require.Len(t, connected.Client, 2)
	for _, tc := range []struct {
		model string
		same  bool
	}{
		{"prisma-v3.0", true},
		{"gnani/prisma-v3.0", true},
		{"prisma-v2.5", false},
		{"openai/prisma-v3.0", false},
	} {
		event, err := schemas.ParseRealtimeEvent(fmt.Appendf(nil, `{"type":"session.update","session":{"input_audio_transcription":{"model":%q}}}`, tc.model))
		require.NoError(t, err)
		out, err := tr.ToProvider(event)
		if tc.same {
			require.NoError(t, err, tc.model)
			require.Len(t, out.Client, 1)
			require.Equal(t, "session.updated", gjson.GetBytes(out.Client[0], "type").Str)
		} else {
			require.EqualError(t, err, "open a new Prisma session to change the model")
		}
	}
}

func TestPrismaUnsupportedWebRTC(t *testing.T) {
	p := providerFor(t, "https://example.org")
	_, bErr := p.ExchangeRealtimeWebRTCSDP(nil, schemas.Key{}, "", "", nil)
	require.Equal(t, providerUtils.NewUnsupportedOperationError(schemas.RealtimeRequest, p.GetProviderKey()), bErr)
}

func TestPrismaReplaysLanguageAroundAudio(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	p := providerFor(t, "https://example.org")
	frames := [][]byte{
		[]byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"language":"hi"},"format":{"type":"audio/pcm","rate":16000}}}}}`),
		[]byte(`{"type":"input_audio_buffer.append","audio":"AQI="}`),
		prismaUpdate("prisma-v3.0", "en", 16000),
	}
	var language string
	stream, bErr := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", frames, func(_ *schemas.BifrostContext, _ string, headers map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		language = headers["language_code"]
		return &prismaSocket{make(chan prismaWrite, 1)}, nil
	})
	require.Nil(t, bErr)
	defer func() { require.NoError(t, stream.Close()) }()
	tr, bErr := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
	require.Nil(t, bErr)
	tr.Open()
	audioFrames := 0
	for _, wire := range frames {
		event, err := schemas.ParseRealtimeEvent(wire)
		require.NoError(t, err)
		out, err := tr.ToProvider(event)
		require.NoError(t, err)
		for i, frame := range out.Provider {
			if out.IsProviderBinary(i) {
				audioFrames++
				require.Equal(t, "hi-IN", language)
				require.Equal(t, []byte{1, 2}, []byte(frame))
			} else if gjson.GetBytes(frame, "type").Str == "update_settings" {
				language = gjson.GetBytes(frame, "language_code").Str
			}
		}
	}
	require.Equal(t, 1, audioFrames)
	require.Equal(t, "en-IN", language)
}

func TestPrismaBlockedAppendCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
		defer cancel()
		socket := &prismaSocket{make(chan prismaWrite)}
		p := providerFor(t, "https://example.org")
		w, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", nil, func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
			return socket, nil
		})
		require.Nil(t, err)
		require.NoError(t, w.WriteMessage(2, make([]byte, 1<<20)))
		result := make(chan error, 1)
		go func() { result <- w.WriteMessage(2, []byte{1, 2}) }()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("append returned before space was available: %v", err)
		default:
		}
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		<-socket.writes // release the fake upstream's blocked first write
		require.NoError(t, w.Close())
	})
}

func TestPrismaReplaysFormatAroundAudio(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	p := providerFor(t, "https://example.org")
	frames := [][]byte{
		[]byte(`{"type":"session.update","session":{"input_audio_transcription":{"format":"verbatim","topic":"travel"}}}`),
		[]byte(`{"type":"input_audio_buffer.append","audio":"AQI="}`),
		[]byte(`{"type":"session.update","session":{"input_audio_transcription":{"model":"prisma-v3.0","format":"transcribe"}}}`),
	}
	conn, bErr := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", frames, func(_ *schemas.BifrostContext, _ string, h map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		require.Equal(t, "transcribe", h["format"])
		return &prismaSocket{}, nil
	})
	require.Nil(t, bErr)
	defer conn.Close()
	tr, bErr := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
	require.Nil(t, bErr)
	tr.Open()
	for i, raw := range frames {
		event, err := schemas.ParseRealtimeEvent(raw)
		require.NoError(t, err)
		out, err := tr.ToProvider(event)
		require.NoError(t, err)
		if i == 1 {
			require.True(t, out.IsProviderBinary(0))
			continue
		}
		require.Len(t, out.Provider, 2)
		require.JSONEq(t, `{"type":"update_settings","format":"`+[]string{"verbatim", "", "transcribe"}[i]+`"}`, string(out.Provider[1]))
	}
}

func TestPrismaSessionOptions(t *testing.T) {
	p := providerFor(t, "https://example.org")
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	frame := []byte(`{"type":"session.update","session":{"audio":{"input":{"turn_detection":{"type":"server_vad","threshold":0,"silence_duration_ms":650},"transcription":{"model":"gnani/prisma-v3.0","format":"codemix","keyterms":["Pune"],"topic":"travel","prompt":"train","speaker_names":["Ann"]}}}}}`)
	conn, bErr := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", [][]byte{frame}, func(_ *schemas.BifrostContext, _ string, h map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		require.Subset(t, h, map[string]string{"x-vad-threshold": "0", "x-min-silence-ms": "650", "format": "codemix", "keyterms": `["Pune"]`, "topic": "travel", "previous_text": "train", "speaker_names": `["Ann"]`})
		return &prismaSocket{}, nil
	})
	require.Nil(t, bErr)
	defer conn.Close()
	tr, bErr := p.NewRealtimeTranslator(ctx, schemas.Key{}, "prisma-v3.0")
	require.Nil(t, bErr)
	tr.Open()
	send := func(raw []byte) (schemas.RealtimeTranslation, error) {
		e, err := schemas.ParseRealtimeEvent(raw)
		require.NoError(t, err)
		return tr.ToProvider(e)
	}
	replay, err := send(frame)
	require.NoError(t, err)
	require.Empty(t, replay.Provider)
	updated, err := send([]byte(`{"type":"transcription_session.update","session":{"input_audio_transcription":{"keyterms":[],"format":"transcribe","enable_substitution":false}}}`))
	require.NoError(t, err)
	require.Len(t, updated.Provider, 2)
	require.JSONEq(t, `{"type":"update_settings","bias":{"list":[]},"format":"transcribe","substitution":{"enabled":false}}`, string(updated.Provider[1]))
	for _, raw := range []string{
		`{"input_audio_transcription":{"keyterms":["A"],"bias_list":["B"]}}`,
		`{"turn_detection":{"threshold":1.5}}`, `{"input_audio_transcription":{"topic":"new"}}`, `{"input_audio_transcription":{"bias_score":1.5}}`,
	} {
		_, err = send([]byte(`{"type":"session.update","session":` + raw + `}`))
		require.Error(t, err)
	}
}

func BenchmarkPrismaHandshake(b *testing.B) {
	p := providerFor(b, "https://example.org")
	ctx, cancel := schemas.NewBifrostContextWithCancel(b.Context())
	defer cancel()
	frames := [][]byte{[]byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gnani/prisma-v3.0","language":"en"}}}}}`)}
	dial := func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		return &prismaSocket{}, nil
	}
	for b.Loop() {
		conn, err := p.ConnectRealtimeWithBootstrap(ctx, schemas.Key{}, "prisma-v3.0", "transcription", frames, dial)
		if err != nil {
			b.Fatal(err)
		}
		conn.Close()
	}
}
