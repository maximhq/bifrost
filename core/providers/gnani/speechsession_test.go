package gnani_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type timbreSocket struct {
	writes    chan []byte
	reads     chan string
	closed    chan struct{}
	once      sync.Once
	readLimit int64
	firstRead chan int64
	readOnce  sync.Once
}

func newTimbreSocket() *timbreSocket {
	return &timbreSocket{writes: make(chan []byte, 4), reads: make(chan string, 8), closed: make(chan struct{}), firstRead: make(chan int64, 1)}
}
func (s *timbreSocket) SetReadLimit(limit int64) { s.readLimit = limit }
func (s *timbreSocket) WriteMessage(_ int, data []byte) error {
	select {
	case s.writes <- data:
		return nil
	case <-s.closed:
		return io.ErrClosedPipe
	}
}
func (s *timbreSocket) ReadMessage() (int, []byte, error) {
	s.readOnce.Do(func() { s.firstRead <- s.readLimit })
	select {
	case data := <-s.reads:
		return 1, []byte(data), nil
	case <-s.closed:
		return 0, nil, io.EOF
	}
}
func (s *timbreSocket) Close() error { s.once.Do(func() { close(s.closed) }); return nil }
func (s *timbreSocket) written(t *testing.T) gjson.Result {
	t.Helper()
	select {
	case wire := <-s.writes:
		return gjson.ParseBytes(wire)
	case <-time.After(time.Second):
		t.Fatal("no upstream synthesis request")
		return gjson.Result{}
	}
}
func (s *timbreSocket) complete() {
	s.reads <- `{"type":"start"}`
	s.reads <- `{"type":"audio","data":{"chunk_index":0,"audio":"AQI="}}`
	s.reads <- `{"type":"complete","data":{"chunk_index":1,"is_final":true}}`
}
func timbreSessionFor(t *testing.T, sockets ...*timbreSocket) schemas.SpeechSession {
	t.Helper()
	// The dialer also runs on the session worker after a cancel. Report failures on the test goroutine.
	dial := func(_ *schemas.BifrostContext, url string, h map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		if url != "wss://example.org/api/v1/tts" || h["x-api-key-id"] != "selected" || len(sockets) == 0 {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial refused"}}
		}
		c := sockets[0]
		sockets = sockets[1:]
		return c, nil
	}
	return timbreSessionWithDial(t, dial)
}

func timbreSessionWithDial(t *testing.T, dial schemas.SpeechSessionDialer) schemas.SpeechSession {
	t.Helper()
	p := providerFor(t, "https://example.org")
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	t.Cleanup(cancel)
	req := &schemas.BifrostSpeechRequest{Model: "timbre-v3.0", Params: &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("Avinash")}, LanguageCode: new("en-IN"), ResponseFormat: "pcm", ExtraParams: map[string]any{"audio_config": map[string]any{"sample_rate": 16000}}}}
	s, bErr := p.OpenSpeechSession(ctx, schemas.Key{Value: *schemas.NewSecretVar("selected")}, req, dial)
	require.Nil(t, bErr)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func timbreNext(t *testing.T, s schemas.SpeechSession, kind schemas.SpeechSessionEventType) *schemas.BifrostSpeechSessionEvent {
	t.Helper()
	select {
	case e, ok := <-s.Events():
		require.True(t, ok)
		require.Equal(t, kind, e.Type)
		return e
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", kind)
		return nil
	}
}
func TestTimbreSessionSegments(t *testing.T) {
	socket := newTimbreSocket()
	s := timbreSessionFor(t, socket)
	format, rate := s.AudioFormat()
	require.Equal(t, "pcm", format)
	require.Equal(t, 16000, rate)
	full := strings.Repeat("क", 2048)
	require.NoError(t, s.SendText(full+"नमस्ते"))
	first := socket.written(t)
	require.Equal(t, full, first.Get("text").Str)
	require.Equal(t, "timbre-v3.0", first.Get("model").Str)
	require.Equal(t, "raw", first.Get("audio_config.container").Str)
	require.Equal(t, int64(16000), first.Get("audio_config.sample_rate").Int())
	require.NoError(t, s.End())
	select {
	case <-socket.writes:
		t.Fatal("overlapping synthesis requests")
	default:
	}
	socket.complete()
	require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventAudioDelta).Segment)
	require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
	require.Equal(t, "नमस्ते", socket.written(t).Get("text").Str)
	socket.reads <- `{"type":"complete","message":"Streaming completed"}`
	socket.reads <- `{"type":"start"}`
	socket.reads <- `{"type":"audio","data":{"chunk_index":2,"audio":"AQ\r\nI="}}`
	socket.reads <- `{"type":"complete","data":{"chunk_index":3,"is_final":true}}`
	second := timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
	require.Equal(t, 2, second.Segment)
	require.Equal(t, "AQ\r\nI=", second.Audio)
	require.Equal(t, 2, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
	require.Equal(t, 2054, timbreNext(t, s, schemas.SpeechSessionEventAudioDone).Usage.InputChars)
	_, ok := <-s.Events()
	require.False(t, ok)
	require.Nil(t, s.Err())
}
func TestTimbreSessionCancelAndRedial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := newTimbreSocket(), newTimbreSocket()
		s := timbreSessionFor(t, old, next)
		require.NoError(t, s.SendText("old"))
		require.NoError(t, s.Flush())
		old.written(t)
		old.complete()
		synctest.Wait() // The worker holds the old delta until Events is read.
		require.NoError(t, s.Cancel())
		require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
		require.NoError(t, s.SendText("new"))
		require.NoError(t, s.Flush())
		require.Equal(t, "new", next.written(t).Get("text").Str)
		next.complete()
		require.Equal(t, 2, timbreNext(t, s, schemas.SpeechSessionEventAudioDelta).Segment)
		require.Equal(t, 2, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
		require.NoError(t, s.End())
		timbreNext(t, s, schemas.SpeechSessionEventAudioDone)
		for _, socket := range []*timbreSocket{old, next} {
			// Both readers have already delivered audio by this point.
			require.EqualValues(t, (2<<20)+(16<<10), <-socket.firstRead)
		}
	})
}
func TestTimbreSessionCancelBeforeFlush(t *testing.T) {
	socket := newTimbreSocket()
	session := timbreSessionFor(t, socket)
	require.NoError(t, session.SendText(strings.Repeat("क", 100)))
	require.NoError(t, session.Cancel())
	timbreNext(t, session, schemas.SpeechSessionEventCancelled)
	require.NoError(t, session.End())
	require.Zero(t, timbreNext(t, session, schemas.SpeechSessionEventAudioDone).Usage.InputChars)
	require.NoError(t, session.Close())
	require.Zero(t, session.(schemas.SpeechSessionInputMeter).SubmittedCharacters())
	require.Empty(t, socket.writes)
}

func TestTimbreSessionFailures(t *testing.T) {
	for name, frame := range map[string]string{
		"empty completion":   `{"type":"complete","data":{"chunk_index":1,"is_final":true}}`,
		"base64":             `{"type":"audio","data":{"chunk_index":0,"audio":"?"}}`,
		"data after padding": `{"type":"audio","data":{"chunk_index":0,"audio":"` + strings.Repeat("A", 1020) + `AQI=AAAA"}}`,
		"newlines only":      `{"type":"audio","data":{"chunk_index":0,"audio":"\r\n"}}`,
		"excess padding":     `{"type":"audio","data":{"chunk_index":0,"audio":"A==="}}`,
		"short quantum":      `{"type":"audio","data":{"chunk_index":0,"audio":"QQ="}}`,
		"order":              `{"type":"audio","data":{"chunk_index":6,"audio":"AQI="}}`,
		"upstream":           `{"type":"error","message":"synthesis failed"}`, "malformed": "[", "disconnect": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			socket := newTimbreSocket()
			s := timbreSessionFor(t, socket)
			require.NoError(t, s.SendText("test"))
			require.NoError(t, s.Flush())
			socket.written(t)
			socket.reads <- `{"type":"start"}`
			if frame == "" {
				require.NoError(t, socket.Close())
			} else {
				socket.reads <- frame
			}
			select {
			case _, ok := <-s.Events():
				require.False(t, ok)
			case <-time.After(time.Second):
				t.Fatal("session stayed open after an upstream failure")
			}
			require.NotNil(t, s.Err())
			require.NoError(t, s.Close())
			require.NoError(t, s.Close())
		})
	}
	t.Run("reconnect failure", func(t *testing.T) {
		sock := newTimbreSocket()
		s := timbreSessionFor(t, sock)
		require.Error(t, s.SendText(strings.Repeat("a", 2048*33)))
		require.NoError(t, s.SendText("first"))
		require.NoError(t, s.Flush())
		sock.written(t)
		require.NoError(t, s.Cancel())
		timbreNext(t, s, schemas.SpeechSessionEventCancelled)
		require.NoError(t, s.SendText("again"))
		require.NoError(t, s.Flush())
		_, ok := <-s.Events()
		require.False(t, ok)
		require.Equal(t, "dial refused", s.Err().Error.Message)
	})
	t.Run("close with unread audio", func(t *testing.T) {
		sock := newTimbreSocket()
		s := timbreSessionFor(t, sock)
		require.NoError(t, s.SendText("first"))
		require.NoError(t, s.Flush())
		sock.written(t)
		sock.complete()
		require.NoError(t, s.Close())
		require.Nil(t, s.Err())
		require.Error(t, s.SendText("late"))
	})
}

func TestTimbreSynthesisIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = time.Duration(schemas.DefaultStreamIdleTimeoutInSeconds) * time.Second
		socket := newTimbreSocket()
		s := timbreSessionFor(t, socket)
		time.Sleep(2 * timeout) // An open session can wait for text.
		require.NoError(t, s.SendText("hello"))
		require.NoError(t, s.Flush())
		socket.written(t)
		time.Sleep(timeout - time.Second)
		socket.reads <- `{"type":"start"}`
		synctest.Wait()
		time.Sleep(timeout - time.Second)
		socket.reads <- `{"type":"audio","data":{"chunk_index":0,"audio":"AQI="}}`
		synctest.Wait()
		time.Sleep(2 * timeout) // A slow event consumer does not time out the provider.
		timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
		time.Sleep(timeout / 2)
		require.NoError(t, s.SendText("queued"))
		time.Sleep(timeout/2 + time.Second)
		synctest.Wait()
		require.NotNil(t, s.Err(), "client commands must not extend the upstream timeout")
		require.Equal(t, 504, *s.Err().StatusCode)
		require.Equal(t, schemas.RequestTimedOut, *s.Err().Error.Type)
		_, open := <-socket.closed
		require.False(t, open)
	})
}

func TestTimbreCompletionPrecedesNextWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sock := newTimbreSocket()
		s := timbreSessionFor(t, sock)
		require.NoError(t, s.SendText("one"))
		require.NoError(t, s.Flush())
		sock.written(t)
		require.NoError(t, s.SendText("two"))
		require.NoError(t, s.End())
		sock.complete()
		timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
		synctest.Wait()
		require.Empty(t, sock.writes)
		require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
		require.Equal(t, "two", sock.written(t).Get("text").String())
	})
}

func TestTimbreCancelBoundsUnreadAcknowledgements(t *testing.T) {
	const maxPending = 32
	s := timbreSessionFor(t, newTimbreSocket())
	for range maxPending {
		require.NoError(t, s.Cancel())
	}
	require.Error(t, s.Cancel())
	for i := 1; i <= maxPending; i++ {
		require.Equal(t, i, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
	}
	require.NoError(t, s.Cancel())
	require.Equal(t, maxPending+1, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
}

func TestTimbreCancelPreservesCompletedSegment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sock := newTimbreSocket()
		s := timbreSessionFor(t, sock)
		require.NoError(t, s.SendText("one"))
		require.NoError(t, s.Flush())
		sock.written(t)
		sock.complete()
		timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
		synctest.Wait() // The completion is waiting for the client.
		require.NoError(t, s.Cancel())
		// Cancels must take effect even while nobody is draining Events.
		done := make(chan error, 1)
		go func() {
			if err := s.SendText("discard this too"); err != nil {
				done <- err
				return
			}
			done <- s.Cancel()
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("cancel blocked behind the unread segment completion")
		}
		require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
		require.Equal(t, 2, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
		require.Equal(t, 3, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
		require.NoError(t, s.End())
		timbreNext(t, s, schemas.SpeechSessionEventAudioDone)
	})
}

func TestTimbreReconnectFailureAfterPendingEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sock := newTimbreSocket()
		s := timbreSessionFor(t, sock) // No second socket: reconnect will fail.
		require.NoError(t, s.SendText("complete"))
		require.NoError(t, s.Flush())
		sock.written(t)
		sock.complete()
		timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
		synctest.Wait()
		require.NoError(t, s.Cancel())
		require.NoError(t, s.SendText("new"))
		require.NoError(t, s.Flush())
		synctest.Wait()
		require.Nil(t, s.Err())
		require.Equal(t, 1, timbreNext(t, s, schemas.SpeechSessionEventSegmentDone).Segment)
		require.Equal(t, 2, timbreNext(t, s, schemas.SpeechSessionEventCancelled).Segment)
		_, ok := <-s.Events()
		require.False(t, ok)
		require.NotNil(t, s.Err())
		require.Equal(t, "dial refused", s.Err().Error.Message)
	})
}

func TestTimbreCancelStalledWriteAfterEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sock := newTimbreSocket()
		sock.writes = make(chan []byte)
		s := timbreSessionFor(t, sock)
		require.NoError(t, s.SendText("never submitted"))
		require.NoError(t, s.End())
		synctest.Wait()
		result := make(chan error, 1)
		go func() { result <- s.Cancel() }()
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("cancel waited for the blocked write")
		}
		timbreNext(t, s, schemas.SpeechSessionEventCancelled)
		require.Zero(t, timbreNext(t, s, schemas.SpeechSessionEventAudioDone).Usage.InputChars)
		require.Zero(t, s.(schemas.SpeechSessionInputMeter).SubmittedCharacters())
	})
}

func TestTimbreRetiresPendingReconnect(t *testing.T) {
	for _, action := range []string{"cancel", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, late, fresh := newTimbreSocket(), newTimbreSocket(), newTimbreSocket()
				attempt := make(chan *schemas.BifrostContext, 1)
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				dials := 0
				s := timbreSessionWithDial(t, func(ctx *schemas.BifrostContext, _ string, _ map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
					dials++
					switch dials {
					case 1:
						return first, nil
					case 2:
						attempt <- ctx
						<-release // An upgrade can deliver a connection after cancellation.
						return late, nil
					default:
						return fresh, nil
					}
				})
				require.NoError(t, s.Cancel())
				timbreNext(t, s, schemas.SpeechSessionEventCancelled)
				require.NoError(t, s.SendText("discard me"))
				require.NoError(t, s.Flush())
				ctx := <-attempt
				stop := s.Cancel
				if action == "close" {
					stop = s.Close
				}
				done := make(chan error, 1)
				go func() { done <- stop() }()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(time.Second):
					t.Fatal("session waited for the pending reconnect")
				}
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				if action == "cancel" {
					timbreNext(t, s, schemas.SpeechSessionEventCancelled)
					require.NoError(t, s.SendText("fresh"))
					require.NoError(t, s.End())
				}
				unblock()
				select {
				case <-late.closed:
				case <-time.After(time.Second):
					t.Fatal("late upstream connection remained open")
				}
				require.Empty(t, late.writes)
				if action == "cancel" {
					require.Equal(t, "fresh", fresh.written(t).Get("text").String())
					fresh.complete()
					timbreNext(t, s, schemas.SpeechSessionEventAudioDelta)
					timbreNext(t, s, schemas.SpeechSessionEventSegmentDone)
					require.Equal(t, 5, timbreNext(t, s, schemas.SpeechSessionEventAudioDone).Usage.InputChars)
				}
				require.Nil(t, s.Err())
			})
		})
	}
}

func BenchmarkTimbreSession(b *testing.B) {
	p := providerFor(b, "https://example.org")
	ctx, cancel := schemas.NewBifrostContextWithCancel(b.Context())
	defer cancel()
	req := &schemas.BifrostSpeechRequest{Model: "timbre-v3.0", Params: &schemas.SpeechParameters{
		VoiceConfig: &schemas.SpeechVoiceInput{Voice: new("Avinash")},
	}}
	for b.Loop() {
		socket := newTimbreSocket()
		session, err := p.OpenSpeechSession(ctx, schemas.Key{}, req, func(*schemas.BifrostContext, string, map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
			return socket, nil
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := session.SendText("Hello"); err != nil {
			b.Fatal(err)
		}
		if err := session.Flush(); err != nil {
			b.Fatal(err)
		}
		<-socket.writes
		_ = session.Close()
	}
}

func TestVachanaSession(t *testing.T) {
	socket := newTimbreSocket()
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	embedding := map[string]any{"embedding": "opaque", "shape": []int{1, 768}, "dtype": "torch.bfloat16"}
	req := &schemas.BifrostSpeechRequest{Model: "vachana-vc-v1", Params: &schemas.SpeechParameters{ExtraParams: map[string]any{"speaker_embedding": embedding}}}
	session, bErr := providerFor(t, "https://example.org").OpenSpeechSession(ctx, schemas.Key{}, req, func(_ *schemas.BifrostContext, _ string, _ map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		return socket, nil
	})
	require.Nil(t, bErr)
	defer session.Close()
	require.NoError(t, session.SendText("Hello"))
	require.NoError(t, session.End())
	request := socket.written(t)
	require.Equal(t, "opaque", request.Get("speaker_embedding.embedding").Str)
	require.False(t, request.Get("voice").Exists())
	require.False(t, request.Get("language").Exists())
	socket.complete()
	timbreNext(t, session, schemas.SpeechSessionEventAudioDelta)
	timbreNext(t, session, schemas.SpeechSessionEventSegmentDone)
}
