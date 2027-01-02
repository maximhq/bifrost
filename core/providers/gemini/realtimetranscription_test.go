package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The Live frames below are trimmed captures from sessions against gemini-transcribe-live-1, on the Gemini API and on
// Vertex AI (location us). Vertex sends voiceActivity without the empty serverContent the Gemini API wraps it in, and
// names the response token fields candidates*.
const (
	liveSpeechStarted         = `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.200s"}}`
	liveInterimHello          = `{"serverContent":{"interimInputTranscription":{"text":"Hello."}}}`
	liveInterimRevised        = `{"serverContent":{"interimInputTranscription":{"text":"Hello,"}}}`
	liveInterimWords          = `{"serverContent":{"interimInputTranscription":{"text":"Hello, this is a short"}}}`
	liveFinalTranscript       = `{"serverContent":{"inputTranscription":{"text":"Hello, this is a short test.","languageCode":"en"}},"usageMetadata":{"promptTokenCount":172,"responseTokenCount":21,"totalTokenCount":193,"promptTokensDetails":[{"modality":"AUDIO","tokenCount":172}],"responseTokensDetails":[{"modality":"TEXT","tokenCount":21}]}}`
	liveVertexFinalTranscript = `{"serverContent":{"inputTranscription":{"text":"Hello, this is a short test.","languageCode":"en"}},"usageMetadata":{"promptTokenCount":175,"candidatesTokenCount":21,"totalTokenCount":196,"promptTokensDetails":[{"modality":"AUDIO","tokenCount":175}],"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":21}]}}`
	liveSpeechStopped         = `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"6.880s"}}`
	liveVertexSpeechStopped   = `{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"7s"}}`

	// Live echoes the client's activityStart and activityEnd when the client marks utterances, and ends silence
	// with no transcript at all.
	liveMarkStarted = `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0s"}}`
	liveMarkEnded   = `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"5.846562500s"}}`
)

const (
	liveTranscriptionModel             = "gemini-transcribe-live-1"
	liveTranscriptionSessionJSON       = `{"type":"transcription","audio":{"input":{"transcription":{"model":"gemini-transcribe-live-1"}}}}`
	liveManualTranscriptionSessionJSON = `{"type":"transcription","audio":{"input":{"transcription":{"model":"gemini-transcribe-live-1"},"turn_detection":null}}}`
	liveAudioAppend                    = `{"type":"input_audio_buffer.append","audio":"AQID"}`
	liveAudioCommit                    = `{"type":"input_audio_buffer.commit"}`
)

// readyLiveTranscription returns a translator whose session is set up with the given session object.
func readyLiveTranscription(t *testing.T, session string) *liveTranscriptionTranslator {
	t.Helper()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	out := liveSend(t, tr, `{"type":"session.update","session":`+session+`}`)
	require.Len(t, out.Provider, 1, "a session that names its model starts")
	liveReceive(t, tr, liveSetupComplete)
	return tr
}

// liveDeltas returns the delta of each delta event, in order.
func liveDeltas(events []json.RawMessage) []string {
	var deltas []string
	for _, event := range events {
		if gjson.GetBytes(event, "type").String() == string(schemas.RTEventInputAudioTransDelta) {
			deltas = append(deltas, gjson.GetBytes(event, "delta").String())
		}
	}
	return deltas
}

func TestLiveTranscriptionOpenAnnouncesTheSession(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")

	created := gjson.ParseBytes(tr.Open().Client[0])
	require.Equal(t, "session.created", created.Get("type").String())
	require.Equal(t, "transcription", created.Get("session.type").String())
	require.Equal(t, liveTranscriptionModel, created.Get("session.audio.input.transcription.model").String())
	require.Equal(t, "server_vad", created.Get("session.audio.input.turn_detection.type").String(), "Live detects speech unless the client marks it")
	require.Equal(t, int64(24000), created.Get("session.audio.input.format.rate").Int(), "OpenAI's default input audio")

	other := gjson.ParseBytes(newLiveTranscriptionTranslator(liveTranscriptionModel, "").Open().Client[0])
	require.NotEqual(t, created.Get("session.id").String(), other.Get("session.id").String(), "every connection has its own session id")
}

func TestLiveTranscriptionSetupFromTheSessionUpdate(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	session := `{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcm","rate":16000},"transcription":{"model":"gemini-transcribe-live-1","language":"en","prompt":"A talk about Kubernetes",` +
		`"language_codes":["hi-IN","en"],"custom_vocabulary":["Kubernetes"]},"turn_detection":{"type":"server_vad","silence_duration_ms":500,"interrupt_response":false}}}}`

	out := liveSend(t, tr, `{"type":"session.update","session":`+session+`}`)
	require.Len(t, out.Provider, 1)
	require.JSONEq(t, `{"setup":{"model":"models/gemini-transcribe-live-1","generationConfig":{"responseModalities":["TEXT"]},`+
		`"realtimeInputConfig":{"automaticActivityDetection":{"silenceDurationMs":500}},"inputAudioTranscription":{"languageCodes":["en","hi-IN"],"customVocabulary":["Kubernetes"]}}}`,
		string(out.Provider[0]), "the language leads the codes, Live takes no prompt, and a transcription has no response to interrupt")
	updated := liveFind(t, out.Client, "session.updated").Get("session")
	require.Equal(t, int64(16000), updated.Get("audio.input.format.rate").Int())
	require.Equal(t, "en", updated.Get("audio.input.transcription.language").String())
	require.Equal(t, int64(500), updated.Get("audio.input.turn_detection.silence_duration_ms").Int())

	appended := liveSend(t, tr, liveAudioAppend)
	require.Empty(t, appended.Provider, "audio waits for the setup to complete")
	ready := liveReceive(t, tr, liveSetupComplete)
	require.Len(t, ready.Provider, 1)
	require.JSONEq(t, `{"realtimeInput":{"audio":{"data":"AQID","mimeType":"audio/pcm;rate=16000"}}}`, string(ready.Provider[0]), "the audio goes out at the rate the client named")
	require.Empty(t, ready.Client, "the session was acknowledged with its update")
}

func TestLiveTranscriptionWaitsForTheModelBeforeStarting(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")

	early := liveSend(t, tr, `{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"language":"fr"}}}}}`)
	require.Empty(t, early.Provider, "the settings may still change until the model is named")
	require.Equal(t, []string{"session.updated"}, liveEventTypes(early.Client))

	named := liveSend(t, tr, `{"type":"session.update","session":`+liveTranscriptionSessionJSON+`}`)
	require.Len(t, named.Provider, 1)
	require.JSONEq(t, `["fr"]`, gjson.ParseBytes(named.Provider[0]).Get("setup.inputAudioTranscription.languageCodes").Raw, "an update builds on the ones before it")
}

func TestLiveTranscriptionStartsWhenAudioComesFirst(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")

	out := liveSend(t, tr, liveAudioAppend)
	require.Len(t, out.Provider, 1, "the setup goes out, and the audio waits behind it")
	require.JSONEq(t, `{"setup":{"model":"models/gemini-transcribe-live-1","generationConfig":{"responseModalities":["TEXT"]},"inputAudioTranscription":{}}}`, string(out.Provider[0]))
	ready := liveReceive(t, tr, liveSetupComplete)
	require.JSONEq(t, `{"realtimeInput":{"audio":{"data":"AQID","mimeType":"audio/pcm;rate=24000"}}}`, string(ready.Provider[0]))
}

func TestLiveTranscriptionRepeatsButNeverChangesASessionThatStarted(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	repeated := liveSend(t, tr, `{"type":"session.update","session":`+liveTranscriptionSessionJSON+`}`)
	require.Empty(t, repeated.Provider)
	require.Equal(t, []string{"session.updated"}, liveEventTypes(repeated.Client), "clients send their settings on every connect")

	_, err := tr.ToProvider(liveClientEvent(t, `{"type":"session.update","session":{"audio":{"input":{"transcription":{"language":"de"}}}}}`))
	require.ErrorContains(t, err, "gemini live fixes a session's settings when it starts")
}

func TestLiveTranscriptionRefusesWhatLiveCannotDo(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")

	for name, tc := range map[string]struct{ session, refusal string }{
		"smart mode": {`{"audio":{"input":{"transcription":{"model":"gemini-transcribe-live-1","mode":"smart"}}}}`, `transcription mode "smart" is not supported by gemini live, only verbatim is`},
		"pcmu audio": {`{"audio":{"input":{"format":{"type":"audio/pcmu"},"transcription":{"model":"gemini-transcribe-live-1"}}}}`, `input audio format "audio/pcmu" is not supported by gemini live`},
	} {
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"session.update","session":`+tc.session+`}`))
		require.ErrorContains(t, err, tc.refusal, name)
	}
	require.Equal(t, liveAwaitingSetup, tr.phase, "a refused update does not start the session with something else")

	for _, event := range []string{`{"type":"response.create"}`, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`} {
		_, err := tr.ToProvider(liveClientEvent(t, event))
		require.ErrorContains(t, err, "is not supported by a gemini live transcription session", event)
	}
	_, err := tr.ToProvider(liveClientEvent(t, liveAudioCommit))
	require.EqualError(t, err, "the input audio buffer is empty")
}

func TestLiveTranscriptionUtteranceLiveDetects(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	events := liveReceiveAll(t, tr, liveSpeechStarted, liveInterimHello, liveInterimWords, liveFinalTranscript, liveGenerationDone, liveSpeechStopped)
	require.Equal(t, []string{
		"input_audio_buffer.speech_started",
		"conversation.item.input_audio_transcription.delta",
		"conversation.item.input_audio_transcription.delta",
		"input_audio_buffer.speech_stopped",
		"input_audio_buffer.committed",
		"conversation.item.added",
		"conversation.item.input_audio_transcription.delta",
		"conversation.item.input_audio_transcription.completed",
		"conversation.item.done",
	}, liveEventTypes(events))

	started := liveFind(t, events, "input_audio_buffer.speech_started")
	item := started.Get("item_id").String()
	for _, event := range events {
		if id := gjson.GetBytes(event, "item_id"); id.Exists() {
			require.Equal(t, item, id.String(), "every event names the utterance's item")
		}
	}
	require.Equal(t, int64(200), started.Get("audio_start_ms").Int())
	require.Equal(t, int64(6880), liveFind(t, events, "input_audio_buffer.speech_stopped").Get("audio_end_ms").Int())
	require.False(t, liveFind(t, events, "input_audio_buffer.committed").Get("previous_item_id").Exists(), "the first item follows none")

	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, "Hello, this is a short test.", completed.Get("transcript").String())
	require.Equal(t, completed.Get("transcript").String(), strings.Join(liveDeltas(events), ""), "the deltas add up to the transcript")
	require.JSONEq(t, `{"type":"tokens","total_tokens":193,"input_tokens":172,"output_tokens":21,`+
		`"input_token_details":{"text_tokens":0,"audio_tokens":172,"image_tokens":0,"cached_tokens":0},"output_token_details":{"text_tokens":21,"audio_tokens":0,"reasoning_tokens":0}}`,
		completed.Get("usage").Raw, "the usage Live reported with the final transcript bills the turn")
	require.Equal(t, "Hello, this is a short test.", liveFind(t, events, "conversation.item.done").Get("item.content.0.transcript").String())

	next := liveReceiveAll(t, tr, liveSpeechStarted, liveFinalTranscript, liveSpeechStopped)
	require.Equal(t, item, liveFind(t, next, "input_audio_buffer.committed").Get("previous_item_id").String(), "the next utterance follows the last")
}

func TestLiveTranscriptionDeltasNeverTakeWordsBack(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	events := liveReceiveAll(t, tr, liveSpeechStarted, liveInterimHello, liveInterimHello, liveInterimRevised,
		`{"serverContent":{"interimInputTranscription":{"text":"Hello, this is a"}}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Hello, this was a test"}}}`,
		`{"serverContent":{"inputTranscription":{"text":"Hello, this was a test."}}}`, liveSpeechStopped)

	require.Equal(t, []string{"", "", "Hello, this is ", ""}, liveDeltas(events),
		"a repeated interim adds nothing, the unfinished last word waits, and a revision of words already sent adds nothing")
	var transcripts []string
	for _, event := range events {
		if gjson.GetBytes(event, "type").String() == string(schemas.RTEventInputAudioTransDelta) {
			transcripts = append(transcripts, gjson.GetBytes(event, "transcript").String())
		}
	}
	require.Equal(t, []string{"Hello.", "Hello,", "Hello, this is a", "Hello, this was a test"}, transcripts, "the transcript field shows the whole interim text")
	require.Equal(t, "Hello, this was a test.", liveFind(t, events, "conversation.item.input_audio_transcription.completed").Get("transcript").String(), "the final text is the transcript")
}

func TestLiveTranscriptionJoinsTheSegmentsOfAnUtterance(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	events := liveReceiveAll(t, tr, liveSpeechStarted, liveFinalTranscript,
		`{"serverContent":{"interimInputTranscription":{"text":" And more"}}}`, liveFinalTranscript, liveSpeechStopped)

	require.Equal(t, "Hello, this is a short test. And more", liveFind(t, events, string(schemas.RTEventInputAudioTransDelta)).Get("transcript").String())
	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, "Hello, this is a short test. Hello, this is a short test.", completed.Get("transcript").String())
	require.Equal(t, int64(344), completed.Get("usage.input_tokens").Int(), "each segment's usage is billed")
	require.Equal(t, int64(42), completed.Get("usage.output_tokens").Int())
}

func TestLiveTranscriptionUtterancesTheClientMarks(t *testing.T) {
	t.Parallel()
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	setup := liveSend(t, tr, `{"type":"session.update","session":`+liveManualTranscriptionSessionJSON+`}`)
	require.True(t, gjson.ParseBytes(setup.Provider[0]).Get("setup.realtimeInputConfig.automaticActivityDetection.disabled").Bool())
	require.Equal(t, gjson.Null, liveFind(t, setup.Client, "session.updated").Get("session.audio.input.turn_detection").Type, "the client is told it marks utterances itself")
	liveReceive(t, tr, liveSetupComplete)

	first := liveSend(t, tr, liveAudioAppend)
	require.Len(t, first.Provider, 2)
	require.JSONEq(t, `{"realtimeInput":{"activityStart":{}}}`, string(first.Provider[0]), "the first audio opens the utterance")
	require.Len(t, liveSend(t, tr, liveAudioAppend).Provider, 1, "the rest of it is audio alone")

	commit := liveSend(t, tr, liveAudioCommit)
	require.Len(t, commit.Provider, 1)
	require.JSONEq(t, `{"realtimeInput":{"activityEnd":{}}}`, string(commit.Provider[0]))
	require.Equal(t, []string{"input_audio_buffer.committed", "conversation.item.added"}, liveEventTypes(commit.Client), "the commit is answered at once, as OpenAI answers it")
	item := liveFind(t, commit.Client, "input_audio_buffer.committed").Get("item_id").String()

	events := liveReceiveAll(t, tr, liveMarkStarted, liveInterimWords, liveFinalTranscript, liveGenerationDone, liveMarkEnded)
	require.Equal(t, []string{
		"conversation.item.input_audio_transcription.delta",
		"conversation.item.input_audio_transcription.delta",
		"conversation.item.input_audio_transcription.completed",
		"conversation.item.done",
	}, liveEventTypes(events), "Live's echo of the marks is not speech the client did not mark")
	require.Equal(t, item, liveFind(t, events, "conversation.item.input_audio_transcription.completed").Get("item_id").String())

	require.Len(t, liveSend(t, tr, liveAudioAppend).Provider, 2, "the next audio opens the next utterance")
}

func TestLiveTranscriptionAnswersTheClientsCommitsInOrder(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveManualTranscriptionSessionJSON)

	liveSend(t, tr, liveAudioAppend)
	first := liveFind(t, liveSend(t, tr, liveAudioCommit).Client, "input_audio_buffer.committed").Get("item_id").String()
	liveSend(t, tr, liveAudioAppend)
	second := liveFind(t, liveSend(t, tr, liveAudioCommit).Client, "input_audio_buffer.committed")
	require.Equal(t, first, second.Get("previous_item_id").String())

	events := liveReceiveAll(t, tr, liveFinalTranscript, liveMarkEnded,
		`{"serverContent":{"inputTranscription":{"text":"And then this."}}}`, liveMarkEnded)
	var completed []gjson.Result
	for _, event := range events {
		if gjson.GetBytes(event, "type").String() == "conversation.item.input_audio_transcription.completed" {
			completed = append(completed, gjson.ParseBytes(event))
		}
	}
	require.Len(t, completed, 2)
	require.Equal(t, first, completed[0].Get("item_id").String())
	require.Equal(t, "Hello, this is a short test.", completed[0].Get("transcript").String())
	require.Equal(t, second.Get("item_id").String(), completed[1].Get("item_id").String())
	require.Equal(t, "And then this.", completed[1].Get("transcript").String())

	require.Empty(t, liveReceiveAll(t, tr, liveMarkEnded, liveInterimWords), "Live has nothing left the client committed, so a stray frame belongs to no utterance")
	require.Len(t, liveSend(t, tr, liveAudioAppend).Provider, 2, "and the next audio still opens an utterance")
}

func TestLiveTranscriptionSilenceCompletesWithNoWords(t *testing.T) {
	t.Parallel()

	marked := readyLiveTranscription(t, liveManualTranscriptionSessionJSON)
	liveSend(t, marked, liveAudioAppend)
	liveSend(t, marked, liveAudioCommit)
	events := liveReceiveAll(t, marked, liveMarkStarted, liveMarkEnded)
	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, "", completed.Get("transcript").String(), "Live sends no transcript for silence, and the commit is still answered")
	require.False(t, completed.Get("usage").Exists(), "Live bills nothing for it")

	detected := readyLiveTranscription(t, liveTranscriptionSessionJSON)
	events = liveReceiveAll(t, detected, liveSpeechStarted, liveSpeechStopped)
	require.Equal(t, []string{
		"input_audio_buffer.speech_started", "input_audio_buffer.speech_stopped", "input_audio_buffer.committed",
		"conversation.item.added", "conversation.item.input_audio_transcription.completed", "conversation.item.done",
	}, liveEventTypes(events))
}

func TestLiveTranscriptionEndsAnUtteranceLiveNeverEnded(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	events := liveReceiveAll(t, tr, liveSpeechStarted, liveFinalTranscript, liveSpeechStarted)
	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, "Hello, this is a short test.", completed.Get("transcript").String(), "the next speech ends the one before, with what it had")
	require.Equal(t, "input_audio_buffer.speech_started", liveEventTypes(events)[len(events)-1])
}

func TestLiveTranscriptionReadsVertexFrames(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	events := liveReceiveAll(t, tr, `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.280s"}}`, liveVertexFinalTranscript, liveGenerationDone, liveVertexSpeechStopped)
	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, int64(175), completed.Get("usage.input_tokens").Int())
	require.Equal(t, int64(175), completed.Get("usage.input_token_details.audio_tokens").Int())
	require.Equal(t, int64(21), completed.Get("usage.output_tokens").Int(), "Vertex AI names the output tokens candidates*")
	require.Equal(t, int64(7000), liveFind(t, events, "input_audio_buffer.speech_stopped").Get("audio_end_ms").Int())
}

func TestLiveTranscriptionClear(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	liveSend(t, tr, liveAudioAppend)
	cleared := liveSend(t, tr, `{"type":"input_audio_buffer.clear"}`)
	require.Empty(t, cleared.Provider, "Live cannot take back audio it has been sent")
	require.Equal(t, []string{"input_audio_buffer.cleared"}, liveEventTypes(cleared.Client))
	_, err := tr.ToProvider(liveClientEvent(t, liveAudioCommit))
	require.EqualError(t, err, "the input audio buffer is empty", "nothing is left to commit")
}

func TestLiveTranscriptionBoundsWhatItHolds(t *testing.T) {
	t.Parallel()

	starting := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	chunk := `{"type":"input_audio_buffer.append","audio":"` + strings.Repeat("A", 1<<20) + `"}`
	var err error
	for range 6 {
		if _, err = starting.ToProvider(liveClientEvent(t, chunk)); err != nil {
			break
		}
	}
	require.ErrorContains(t, err, "did not start in time")

	stalled := readyLiveTranscription(t, liveManualTranscriptionSessionJSON)
	for range liveMaxUtterances {
		liveSend(t, stalled, liveAudioAppend)
		liveSend(t, stalled, liveAudioCommit)
	}
	_, err = stalled.ToProvider(liveClientEvent(t, liveAudioAppend))
	require.ErrorContains(t, err, "gemini live has not finished transcribing the last 16 utterances")
	liveReceiveAll(t, stalled, liveFinalTranscript, liveMarkEnded)
	liveSend(t, stalled, liveAudioAppend)
}

func TestLiveTranscriptionCloseBecomesAnErrorEvent(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranscription(t, liveTranscriptionSessionJSON)

	event := gjson.ParseBytes(tr.Close(1008, "Method doesn't allow unregistered callers (callers without established identity).").Client[0])
	require.Equal(t, "error", event.Get("type").String())
	require.Equal(t, "invalid_api_key", event.Get("error.code").String())
	require.Empty(t, tr.Close(1000, "").Client, "a normal closure is not an error")
}

func TestLiveTranscriptionNamesTheModelByItsPath(t *testing.T) {
	t.Parallel()
	const path = "projects/p/locations/us/publishers/google/models/gemini-transcribe-live-1"
	tr, err := NewLiveTranslatorForModelPath(liveTranscriptionModel, path)
	require.NoError(t, err)

	created := gjson.ParseBytes(tr.Open().Client[0])
	require.Equal(t, "transcription", created.Get("session.type").String(), "a model that only transcribes gets the transcription translator")
	require.Equal(t, liveTranscriptionModel, created.Get("session.audio.input.transcription.model").String(), "the client sees the model by its short name")
	out := liveSend(t, tr, `{"type":"session.update","session":`+liveTranscriptionSessionJSON+`}`)
	require.Equal(t, path, gjson.ParseBytes(out.Provider[0]).Get("setup.model").String())
}

// BenchmarkLiveTranscriptionInterimFrame measures an interim transcript becoming a delta event, the frame Live sends
// several times a second while someone speaks.
func BenchmarkLiveTranscriptionInterimFrame(b *testing.B) {
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	frames := []json.RawMessage{json.RawMessage(liveInterimWords), json.RawMessage(`{"serverContent":{"interimInputTranscription":{"text":"Hello, this is a short test"}}}`)}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, err := tr.ToClient(frames[i%2]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

// BenchmarkLiveTranscriptionAudioAppend measures a client audio chunk becoming a Live frame.
func BenchmarkLiveTranscriptionAudioAppend(b *testing.B) {
	tr := newLiveTranscriptionTranslator(liveTranscriptionModel, "")
	session, err := schemas.ParseRealtimeEvent([]byte(`{"type":"session.update","session":` + liveTranscriptionSessionJSON + `}`))
	require.NoError(b, err)
	_, err = tr.ToProvider(session)
	require.NoError(b, err)
	_, err = tr.ToClient(json.RawMessage(liveSetupComplete))
	require.NoError(b, err)
	event, err := schemas.ParseRealtimeEvent([]byte(`{"type":"input_audio_buffer.append","audio":"` + strings.Repeat("AQID", 700) + `"}`))
	require.NoError(b, err)
	b.ReportAllocs()
	b.SetBytes(int64(len(event.RawData)))
	for b.Loop() {
		if _, err := tr.ToProvider(event); err != nil {
			b.Fatal(err)
		}
	}
}
