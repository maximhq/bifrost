package gemini

import (
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The Live frames below are trimmed captures from a session against gemini-3.8-live.
const (
	liveAudioFrame      = `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQADAAQAEgA="}}],"role":"model"},"outputTranscription":{"text":"Hello "}}}`
	liveAudioOnlyFrame  = `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"BQAGAAcA"}}]}}}`
	liveTranscriptFrame = `{"serverContent":{"outputTranscription":{"text":"there."}}}`
	liveGenerationDone  = `{"serverContent":{"generationComplete":true}}`
	liveTurnDoneUsage   = `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":548,"responseTokenCount":30,"totalTokenCount":578,"promptTokensDetails":[{"modality":"TEXT","tokenCount":306},{"modality":"AUDIO","tokenCount":222}],"responseTokensDetails":[{"modality":"AUDIO","tokenCount":30}],"thoughtsTokenCount":40}}`
	liveInProgressDone  = `{"serverContent":{"turnComplete":true,"interactionStatus":"IN_PROGRESS"},"usageMetadata":{"promptTokenCount":100,"responseTokenCount":10,"totalTokenCount":110}}`
	liveIdleDone        = `{"serverContent":{"turnComplete":true,"interactionStatus":"IDLE"},"usageMetadata":{"promptTokenCount":150,"responseTokenCount":40,"thoughtsTokenCount":20,"totalTokenCount":210}}`
	liveToolCallFrame   = `{"toolCall":{"functionCalls":[{"name":"get_weather","args":{
  "city": "Tokyo"
},"id":"call_960817"},{"name":"get_time","args":{"tz":"UTC"},"id":"call_960821"}]}}`
	liveSetupComplete = `{"setupComplete":{}}`
)

func liveClientEvent(t *testing.T, raw string) *schemas.BifrostRealtimeEvent {
	t.Helper()
	event, err := schemas.ParseRealtimeEvent([]byte(raw))
	require.NoError(t, err)
	return event
}

// liveSend runs a client event through the translator and fails the test if it is refused.
func liveSend(t *testing.T, tr *liveTranslator, raw string) schemas.RealtimeTranslation {
	t.Helper()
	out, err := tr.ToProvider(liveClientEvent(t, raw))
	require.NoError(t, err)
	return out
}

// liveReceive runs a Live frame through the translator.
func liveReceive(t *testing.T, tr *liveTranslator, frame string) schemas.RealtimeTranslation {
	t.Helper()
	out, err := tr.ToClient(json.RawMessage(frame))
	require.NoError(t, err)
	return out
}

// liveReceiveAll runs frames in order and joins what they produce.
func liveReceiveAll(t *testing.T, tr *liveTranslator, frames ...string) []json.RawMessage {
	t.Helper()
	var events []json.RawMessage
	for _, frame := range frames {
		events = append(events, liveReceive(t, tr, frame).Client...)
	}
	return events
}

func liveEventTypes(frames []json.RawMessage) []string {
	types := make([]string, len(frames))
	for i, frame := range frames {
		types[i] = gjson.GetBytes(frame, "type").String()
	}
	return types
}

func liveFind(t *testing.T, frames []json.RawMessage, eventType string) gjson.Result {
	t.Helper()
	for _, frame := range frames {
		if gjson.GetBytes(frame, "type").String() == eventType {
			return gjson.ParseBytes(frame)
		}
	}
	t.Fatalf("no %s event among %v", eventType, liveEventTypes(frames))
	return gjson.Result{}
}

func newLiveTestTranslator(t *testing.T) *liveTranslator {
	t.Helper()
	tr, err := newLiveTranslator("gemini-3.8-live")
	require.NoError(t, err)
	return tr
}

// readyLiveTranslator returns a translator whose session is set up with the given session.update.
func readyLiveTranslator(t *testing.T, session string) *liveTranslator {
	t.Helper()
	tr := newLiveTestTranslator(t)
	out := liveSend(t, tr, `{"type":"session.update","session":`+session+`}`)
	require.Len(t, out.Provider, 1)
	liveReceive(t, tr, liveSetupComplete)
	return tr
}

func TestLiveTranslatorOpenAnnouncesTheSession(t *testing.T) {
	t.Parallel()
	out := newLiveTestTranslator(t).Open()

	require.Empty(t, out.Provider, "Live takes nothing until the client has spoken")
	require.Len(t, out.Client, 1)
	created := gjson.ParseBytes(out.Client[0])
	require.Equal(t, "session.created", created.Get("type").String())
	require.Equal(t, "gemini-3.8-live", created.Get("session.model").String())
	require.Equal(t, `["audio"]`, created.Get("session.output_modalities").Raw)
	require.NotEmpty(t, created.Get("session.id").String())
	require.Equal(t, "inf", created.Get("session.max_output_tokens").String())
}

func TestLiveTranslatorSessionUpdateSendsOneSetupAndHoldsTheRest(t *testing.T) {
	t.Parallel()
	tr := newLiveTestTranslator(t)

	out := liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime","instructions":"Be brief.","temperature":0.7,"max_output_tokens":200,`+
		`"audio":{"input":{"transcription":{"model":"whisper-1"}},"output":{"voice":"Kore"}},`+
		`"tools":[{"type":"function","name":"get_weather","description":"Weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}}`)

	require.Len(t, out.Provider, 1, "the setup goes out at once")
	require.Empty(t, out.Client, "session.updated waits for Live to accept the setup")
	setup := gjson.ParseBytes(out.Provider[0]).Get("setup")
	require.Equal(t, "models/gemini-3.8-live", setup.Get("model").String())
	require.Equal(t, `["AUDIO"]`, setup.Get("generationConfig.responseModalities").Raw)
	require.Equal(t, 0.7, setup.Get("generationConfig.temperature").Float())
	require.Equal(t, int64(200), setup.Get("generationConfig.maxOutputTokens").Int())
	require.Equal(t, "Kore", setup.Get("generationConfig.speechConfig.voice_config.prebuiltVoiceConfig.voiceName").String())
	require.Equal(t, "Be brief.", setup.Get("systemInstruction.parts.0.text").String())
	require.Equal(t, "get_weather", setup.Get("tools.0.functionDeclarations.0.name").String())
	require.True(t, setup.Get("outputAudioTranscription").Exists(), "text output is the transcript of the audio")
	require.True(t, setup.Get("inputAudioTranscription").Exists(), "the client asked for input transcription")

	// Anything the client sends before Live accepts the setup is held, in order.
	require.Empty(t, liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`).Provider)
	require.Empty(t, liveSend(t, tr, `{"type":"response.create"}`).Provider)

	ready := liveReceive(t, tr, liveSetupComplete)
	require.Equal(t, []string{"session.updated"}, liveEventTypes(ready.Client))
	require.Len(t, ready.Provider, 1)
	require.Equal(t, "hi", gjson.ParseBytes(ready.Provider[0]).Get("clientContent.turns.0.parts.0.text").String())
	require.True(t, gjson.ParseBytes(ready.Provider[0]).Get("clientContent.turnComplete").Bool())
}

func TestLiveTranslatorSetsUpFromDefaultsWhenTheClientSpeaksFirst(t *testing.T) {
	t.Parallel()
	tr := newLiveTestTranslator(t)

	out := liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`)
	require.Len(t, out.Provider, 1, "only the default setup goes out; the item waits behind it")
	require.True(t, gjson.ParseBytes(out.Provider[0]).Get("setup").Exists())
	require.Equal(t, []string{"conversation.item.added", "conversation.item.done"}, liveEventTypes(out.Client))

	ready := liveReceive(t, tr, liveSetupComplete)
	require.Empty(t, ready.Client, "the client never sent a session.update, so none is answered")
	require.Empty(t, ready.Provider, "the item stays buffered until response.create")
}

const (
	liveWeatherTool = `{"type":"function","name":"get_weather","description":"Weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}`
	liveTimeTool    = `{"type":"function","name":"get_time","description":"Time","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}`
)

func TestLiveTranslatorSessionUpdateAfterSetup(t *testing.T) {
	t.Parallel()

	t.Run("the same configuration is acknowledged", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief."}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be brief."}}`)
		require.Empty(t, out.Provider)
		require.Equal(t, []string{"session.updated"}, liveEventTypes(out.Client))
	})
	t.Run("what the setup does not hold can change", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief."}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be brief.","output_modalities":["text"]}}`)
		require.Equal(t, `["text"]`, gjson.ParseBytes(out.Client[0]).Get("session.output_modalities").Raw)
	})
	t.Run("changed instructions reach Live as a context update", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief."}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose."}}`)
		require.Len(t, out.Provider, 1)
		require.JSONEq(t, `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Be verbose."}]}}}`, string(out.Provider[0]))
		require.Equal(t, []string{"session.updated"}, liveEventTypes(out.Client))
		require.Equal(t, "Be verbose.", gjson.ParseBytes(out.Client[0]).Get("session.instructions").String())

		out = liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose."}}`)
		require.Empty(t, out.Provider, "the new instructions are the baseline, so repeating them sends nothing")
	})
	t.Run("a null session names nothing", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		liveSend(t, tr, `{"type":"session.update","session":null}`)
		liveReceive(t, tr, liveSetupComplete)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be brief."}}`)
		require.JSONEq(t, `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Be brief."}]}}}`, string(out.Provider[0]))
	})
	t.Run("cleared instructions send an empty system instruction", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief."}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":""}}`)
		require.JSONEq(t, `{"contextUpdate":{"systemInstruction":{}}}`, string(out.Provider[0]))
		require.Empty(t, gjson.ParseBytes(out.Client[0]).Get("session.instructions").String())
	})
	t.Run("replaced tools reach Live as a context update", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","tools":[`+liveWeatherTool+`]}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"tools":[`+liveTimeTool+`]}}`)
		require.Len(t, out.Provider, 1)
		frame := gjson.ParseBytes(out.Provider[0])
		require.Equal(t, []string{"contextUpdate"}, gjsonKeys(frame))
		require.Equal(t, []string{"tools"}, gjsonKeys(frame.Get("contextUpdate")), "only what changed is sent")
		require.Equal(t, "get_time", frame.Get("contextUpdate.tools.tools.0.functionDeclarations.0.name").String())
		require.Len(t, frame.Get("contextUpdate.tools.tools").Array(), 1, "the list replaces the old one")
		require.Equal(t, "get_time", gjson.ParseBytes(out.Client[0]).Get("session.tools.0.name").String())
	})
	t.Run("an empty tool list or tool_choice none clears the tools", func(t *testing.T) {
		for _, update := range []string{`{"tools":[]}`, `{"tool_choice":"none"}`} {
			tr := readyLiveTranslator(t, `{"type":"realtime","tools":[`+liveWeatherTool+`]}`)
			out := liveSend(t, tr, `{"type":"session.update","session":`+update+`}`)
			require.Len(t, out.Provider, 1, update)
			require.JSONEq(t, `{"contextUpdate":{"tools":{"tools":[]}}}`, string(out.Provider[0]), update)
		}
	})
	t.Run("clearing what was never set sends nothing", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		for _, update := range []string{`{"tools":[]}`, `{"tool_choice":"none"}`, `{"instructions":""}`, `{"instructions":"   "}`} {
			out := liveSend(t, tr, `{"type":"session.update","session":`+update+`}`)
			require.Empty(t, out.Provider, update)
			require.Equal(t, []string{"session.updated"}, liveEventTypes(out.Client), update)
		}
	})
	t.Run("sending the same tools again sends nothing", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","tools":[`+liveWeatherTool+`]}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"tools":[`+liveWeatherTool+`]}}`)
		require.Empty(t, out.Provider, "every update that sends a context update costs the prefix cache, so an unchanged one must not")
	})
	t.Run("the same tool with its properties in another order sends nothing", func(t *testing.T) {
		tool := func(properties string) string {
			return `{"type":"function","name":"get_weather","description":"Weather","parameters":{"type":"object","properties":` + properties + `}}`
		}
		tr := readyLiveTranslator(t, `{"type":"realtime","tools":[`+tool(`{"city":{"type":"string"},"unit":{"type":"string"}}`)+`]}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"tools":[`+tool(`{"unit":{"type":"string"},"city":{"type":"string"}}`)+`]}}`)
		require.Empty(t, out.Provider)
	})
	t.Run("instructions and tools travel in one frame", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief.","tools":[`+liveWeatherTool+`]}`)
		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose.","tools":[`+liveTimeTool+`]}}`)
		require.Len(t, out.Provider, 1)
		frame := gjson.ParseBytes(out.Provider[0])
		require.Equal(t, "Be verbose.", frame.Get("contextUpdate.systemInstruction.parts.0.text").String())
		require.Equal(t, "get_time", frame.Get("contextUpdate.tools.tools.0.functionDeclarations.0.name").String())
	})
	t.Run("an update only changes what it names", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief.","audio":{"input":{"turn_detection":null},"output":{"voice":"Kore"}}}`)

		out := liveSend(t, tr, `{"type":"session.update","session":{"output_modalities":["text"]}}`)
		session := gjson.ParseBytes(out.Client[0]).Get("session")
		require.Equal(t, `["text"]`, session.Get("output_modalities").Raw)
		require.Equal(t, "Be brief.", session.Get("instructions").String(), "what the update leaves out keeps its value")
		require.Empty(t, out.Provider, "and nothing is sent to Live")

		out = liveSend(t, tr, `{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":16000}}}}}`)
		require.Equal(t, "audio/pcm;rate=16000", tr.config.audioMime, "a nested field changes alone")
		require.True(t, tr.config.manualVAD, "and its siblings stay as they were")
		require.Equal(t, "Kore", gjson.ParseBytes(out.Client[0]).Get("session.audio.output.voice").String())
	})
	t.Run("settings Live cannot change are ignored and the reply shows what is in effect", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","instructions":"Be brief.","temperature":0.5,"audio":{"input":{"turn_detection":null},"output":{"voice":"Kore"}}}`)

		out := liveSend(t, tr, `{"type":"session.update","session":{"temperature":0.9,"audio":{"input":{"turn_detection":{"type":"server_vad"}},"output":{"voice":"Puck"}}}}`)
		require.Empty(t, out.Provider, "Live is sent nothing it cannot take")
		require.Equal(t, []string{"session.updated"}, liveEventTypes(out.Client))
		session := gjson.ParseBytes(out.Client[0]).Get("session")
		require.Equal(t, "Kore", session.Get("audio.output.voice").String(), "the voice is still the one Live was set up with")
		require.Equal(t, "null", session.Get("audio.input.turn_detection").Raw, "so is the turn detection")
		require.True(t, tr.config.manualVAD)
		require.InDelta(t, 0.5, *tr.config.setup.GenerationConfig.Temperature, 1e-9)

		out = liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose.","audio":{"output":{"voice":"Puck"}}}}`)
		require.Len(t, out.Provider, 1, "the settings that can change still do")
		require.JSONEq(t, `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Be verbose."}]}}}`, string(out.Provider[0]))
		require.Equal(t, "Kore", gjson.ParseBytes(out.Client[0]).Get("session.audio.output.voice").String(), "an ignored change leaves no trace")
	})
	t.Run("a model that takes no context update ignores instructions and tools", func(t *testing.T) {
		tr, err := newLiveTranslator("gemini-live-2.5-flash-native-audio")
		require.NoError(t, err)
		liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime","instructions":"Be brief.","tools":[`+liveWeatherTool+`]}}`)
		liveReceive(t, tr, liveSetupComplete)

		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose.","tools":[`+liveTimeTool+`]}}`)
		require.Empty(t, out.Provider)
		session := gjson.ParseBytes(out.Client[0]).Get("session")
		require.Equal(t, "Be brief.", session.Get("instructions").String())
		require.Equal(t, "get_weather", session.Get("tools.0.name").String())
	})
	t.Run("an update made while Live is still setting up is held until it accepts the setup", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		first := liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime","instructions":"Be brief."}}`)
		require.Len(t, first.Provider, 1, "the setup")

		out := liveSend(t, tr, `{"type":"session.update","session":{"instructions":"Be verbose."}}`)
		require.Empty(t, out.Provider, "Live takes nothing before setupComplete")

		ready := liveReceive(t, tr, liveSetupComplete)
		require.Len(t, ready.Provider, 1)
		require.JSONEq(t, `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Be verbose."}]}}}`, string(ready.Provider[0]))
	})
}

func gjsonKeys(result gjson.Result) []string {
	var keys []string
	result.ForEach(func(key, _ gjson.Result) bool {
		keys = append(keys, key.String())
		return true
	})
	return keys
}

func TestLiveTranslatorQueueIsBounded(t *testing.T) {
	t.Parallel()
	tr := newLiveTestTranslator(t)
	chunk := `{"type":"input_audio_buffer.append","audio":"` + strings.Repeat("A", 1<<20) + `"}`

	var err error
	for range 6 {
		_, err = tr.ToProvider(liveClientEvent(t, chunk))
		if err != nil {
			break
		}
	}
	require.ErrorContains(t, err, "did not start in time")
}

// TestLiveTranslatorRefusedEventsLeaveTheSessionAsItWas pins that an event the setup queue refuses changes
// nothing: the session still starts, the held items are still held, and the client can try again.
func TestLiveTranslatorRefusedEventsLeaveTheSessionAsItWas(t *testing.T) {
	t.Parallel()

	t.Run("the first event of a session", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"input_audio_buffer.append","audio":"`+strings.Repeat("A", liveMaxQueuedBytes)+`"}`))
		require.ErrorContains(t, err, "did not start in time")

		out := liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		require.Len(t, out.Provider, 1, "the setup the refused event would have started goes out with the next one")
		require.True(t, gjson.ParseBytes(out.Provider[0]).Get("setup").Exists())
		queued := liveReceive(t, tr, liveSetupComplete).Provider
		require.Len(t, queued, 1)
		require.True(t, gjson.ParseBytes(queued[0]).Get("realtimeInput.audio").Exists())
	})
	t.Run("a response.create the queue cannot take", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime"}}`)
		liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Hello"}]}}`)
		tr.queuedBytes = liveMaxQueuedBytes - 8
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"instructions":"Be brief.","output_modalities":["text"]}}`))
		require.ErrorContains(t, err, "did not start in time")
		require.Len(t, tr.turns, 1, "the item held before the event is still held, and the instructions it carried are not")
		require.Nil(t, tr.nextTextOnly)

		tr.queuedBytes = 0
		liveReceive(t, tr, liveSetupComplete)
		out := liveSend(t, tr, `{"type":"response.create"}`)
		require.Len(t, out.Provider, 1)
		require.Equal(t, "Hello", gjson.ParseBytes(out.Provider[0]).Get("clientContent.turns.0.parts.0.text").String())
	})
	t.Run("an answer to a call, with the item held before it", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime"}}`)
		liveReceive(t, tr, liveToolCallFrame)
		liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Hello"}]}}`)
		tr.queuedBytes = liveMaxQueuedBytes - 8
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"input":[{"type":"function_call_output","call_id":"call_960817","output":"sunny"}]}}`))
		require.ErrorContains(t, err, "did not start in time")
		require.Len(t, tr.turns, 1)
		require.Empty(t, tr.outputs)
		require.Contains(t, tr.calls, "call_960817", "the call the refused event answered is open to answer again")
	})
	t.Run("audio under manual turn detection", func(t *testing.T) {
		tr := newLiveTestTranslator(t)
		liveSend(t, tr, `{"type":"session.update","session":{"type":"realtime","audio":{"input":{"turn_detection":null}}}}`)
		tr.queuedBytes = liveMaxQueuedBytes - 8
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"input_audio_buffer.append","audio":"AQID"}`))
		require.ErrorContains(t, err, "did not start in time")
		require.False(t, tr.inputActive, "no activityStart went out, so no utterance is open")
		require.False(t, tr.audioPending)
		require.Empty(t, tr.queued)
	})
}

func TestLiveTranslatorTextTurn(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	item := liveSend(t, tr, `{"type":"conversation.item.create","item":{"id":"item_user","type":"message","role":"user","content":[{"type":"input_text","text":"Say hello."}]}}`)
	require.Empty(t, item.Provider, "Live wants a turn's items together, so they wait for response.create")
	require.Equal(t, "item_user", gjson.ParseBytes(item.Client[0]).Get("item.id").String())

	create := liveSend(t, tr, `{"type":"response.create"}`)
	require.Len(t, create.Provider, 1)
	content := gjson.ParseBytes(create.Provider[0]).Get("clientContent")
	require.Equal(t, "user", content.Get("turns.0.role").String())
	require.Equal(t, "Say hello.", content.Get("turns.0.parts.0.text").String())
	require.True(t, content.Get("turnComplete").Bool())

	events := liveReceiveAll(t, tr, `{}`, `{"serverContent":{}}`, liveAudioFrame, liveAudioOnlyFrame, liveTranscriptFrame, liveGenerationDone, liveTurnDoneUsage)
	require.Equal(t, []string{
		"response.created",
		"response.output_item.added", "conversation.item.added", "response.content_part.added",
		"response.output_audio.delta", "response.output_audio_transcript.delta",
		"response.output_audio.delta",
		"response.output_audio_transcript.delta",
		"response.output_audio.done", "response.output_audio_transcript.done", "response.content_part.done",
		"response.output_item.done", "conversation.item.done",
		"response.done",
	}, liveEventTypes(events))

	require.Equal(t, "AQADAAQAEgA=", liveFind(t, events, "response.output_audio.delta").Get("delta").String(), "audio passes through untouched")
	done := liveFind(t, events, "response.done").Get("response")
	require.Equal(t, "completed", done.Get("status").String())
	require.Equal(t, "Hello there.", done.Get("output.0.content.0.transcript").String(), "the turn log reads the assistant text from here")
	require.Equal(t, "assistant", done.Get("output.0.role").String())

	// Live counts thinking separately from the response; the chat converter folds it into output.
	usage := done.Get("usage")
	require.Equal(t, int64(548), usage.Get("input_tokens").Int())
	require.Equal(t, int64(70), usage.Get("output_tokens").Int())
	require.Equal(t, int64(618), usage.Get("total_tokens").Int())
	require.Equal(t, int64(306), usage.Get("input_token_details.text_tokens").Int())
	require.Equal(t, int64(222), usage.Get("input_token_details.audio_tokens").Int())
	require.Equal(t, int64(30), usage.Get("output_token_details.audio_tokens").Int())
	require.Equal(t, int64(40), usage.Get("output_token_details.reasoning_tokens").Int())
}

func TestLiveTranslatorTextOnlyOutput(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime","output_modalities":["text"]}`)

	events := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveTurnDoneUsage)

	require.NotContains(t, liveEventTypes(events), "response.output_audio.delta", "text-only clients get no audio")
	require.Equal(t, "Hello ", liveFind(t, events, "response.output_text.delta").Get("delta").String())
	require.Equal(t, "Hello ", liveFind(t, events, "response.output_text.done").Get("text").String())
	require.Equal(t, "output_text", liveFind(t, events, "response.content_part.added").Get("part.type").String())
	require.Equal(t, "Hello ", liveFind(t, events, "response.done").Get("response.output.0.content.0.text").String())
}

func TestLiveTranslatorResponseCreateOverrides(t *testing.T) {
	t.Parallel()

	t.Run("instructions ride along as a turn and modalities apply to one response", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		out := liveSend(t, tr, `{"type":"response.create","response":{"instructions":"Please assist the user.","output_modalities":["text"]}}`)
		require.Equal(t, "Please assist the user.", gjson.ParseBytes(out.Provider[0]).Get("clientContent.turns.0.parts.0.text").String())

		first := liveReceiveAll(t, tr, liveAudioFrame, liveTurnDoneUsage)
		require.Contains(t, liveEventTypes(first), "response.output_text.delta")
		second := liveReceiveAll(t, tr, liveAudioFrame, liveTurnDoneUsage)
		require.Contains(t, liveEventTypes(second), "response.output_audio.delta", "the override ends with its response")
	})
	t.Run("input items are sent as turns", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		out := liveSend(t, tr, `{"type":"response.create","response":{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is 2+2?"}]}]}}`)
		require.Equal(t, "What is 2+2?", gjson.ParseBytes(out.Provider[0]).Get("clientContent.turns.0.parts.0.text").String())
	})
	t.Run("a bad input item leaves nothing buffered", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"input":[`+
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"ok"}]},{"type":"message","role":"system","content":"no"}]}}`))
		require.Error(t, err)
		require.Empty(t, tr.turns)
	})
	t.Run("without anything to say it asks for an answer", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		out := liveSend(t, tr, `{"type":"response.create"}`)
		require.True(t, gjson.ParseBytes(out.Provider[0]).Get("clientContent.turnComplete").Bool())
	})
}

func TestLiveTranslatorClientItemsAreValidated(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	for name, event := range map[string]string{
		"system messages":      `{"type":"conversation.item.create","item":{"type":"message","role":"system","content":[{"type":"input_text","text":"x"}]}}`,
		"audio without text":   `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_audio","audio":"AAAA"}]}}`,
		"images":               `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:"}]}}`,
		"empty messages":       `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[]}}`,
		"unknown item types":   `{"type":"conversation.item.create","item":{"type":"mcp_call"}}`,
		"outputs without call": `{"type":"conversation.item.create","item":{"type":"function_call_output","output":"x"}}`,
		"item deletion":        `{"type":"conversation.item.delete","item_id":"item_1"}`,
		"unknown events":       `{"type":"response.something_new"}`,
	} {
		_, err := tr.ToProvider(liveClientEvent(t, event))
		require.Error(t, err, name)
	}
	require.Empty(t, tr.turns, "refused items must not be buffered")
}

func TestLiveTranslatorFunctionOutputsAnswerOpenCalls(t *testing.T) {
	t.Parallel()
	answer := `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960817","output":"{\"temp_c\":18}"}}`

	t.Run("a call nobody made is refused", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_unknown","output":"x"}}`))
		require.ErrorContains(t, err, "no open function call")
		require.Empty(t, tr.outputs, "Live gets no output it cannot match to a name")
	})
	t.Run("a call is answered once", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		liveSend(t, tr, answer)
		_, err := tr.ToProvider(liveClientEvent(t, answer))
		require.ErrorContains(t, err, "no open function call")
		require.Len(t, tr.outputs, 1)
	})
	t.Run("a call Live cancelled is refused", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		liveReceive(t, tr, `{"toolCallCancellation":{"ids":["call_960817"]}}`)
		_, err := tr.ToProvider(liveClientEvent(t, answer))
		require.ErrorContains(t, err, "no open function call")
	})
	t.Run("a call Live cancels after its output is held is not sent", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		liveSend(t, tr, answer)
		liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960821","output":"plain text"}}`)
		liveReceive(t, tr, `{"toolCallCancellation":{"ids":["call_960817"]}}`)

		require.Len(t, tr.outputs, 1, "only the cancelled call's output goes")
		require.Equal(t, "call_960821", tr.outputs[0].ID)
		require.Equal(t, len(tr.outputs[0].Response)+liveHeldPartOverhead, tr.heldBytes, "the cancelled output's bytes are released")
		require.Equal(t, 1, tr.heldParts, "the cancelled output's part is released")

		out := liveSend(t, tr, `{"type":"response.create"}`)
		responses := gjson.ParseBytes(out.Provider[0]).Get("toolResponse.functionResponses").Array()
		require.Len(t, responses, 1)
		require.Equal(t, "call_960821", responses[0].Get("id").String())
		require.Zero(t, tr.heldBytes)
	})
	t.Run("nothing is sent for outputs that were all cancelled", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		liveSend(t, tr, answer)
		liveReceive(t, tr, `{"toolCallCancellation":{"ids":["call_960817","call_not_held"]}}`)

		require.Empty(t, tr.outputs)
		require.Zero(t, tr.heldBytes)
		out := liveSend(t, tr, `{"type":"response.create"}`)
		require.False(t, gjson.ParseBytes(out.Provider[0]).Get("toolResponse").Exists(), "a cancelled call's output never reaches Live")
	})
	t.Run("a refused response.create leaves the calls open to answer again", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"input":[`+
			`{"type":"function_call_output","call_id":"call_960817","output":"{\"temp_c\":18}"},{"type":"mcp_call"}]}}`))
		require.Error(t, err)
		require.Empty(t, tr.outputs)

		liveSend(t, tr, answer)
		out := liveSend(t, tr, `{"type":"response.create"}`)
		responses := gjson.ParseBytes(out.Provider[0]).Get("toolResponse.functionResponses")
		require.Equal(t, "get_weather", responses.Get("0.name").String(), "the retry still knows the function's name")
	})
}

func TestLiveTranslatorHeldItemsAreBounded(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)
	// Each item is charged its text plus one part's overhead, so four of them fill the bound exactly.
	item := `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("a", (1<<20)-liveHeldPartOverhead) + `"}]}}`

	held := 0
	var err error
	for range 6 {
		if _, err = tr.ToProvider(liveClientEvent(t, item)); err != nil {
			break
		}
		held++
	}
	require.ErrorContains(t, err, "too many items")
	require.Equal(t, 4, held)
	require.Len(t, tr.turns, 4, "the refused item is not kept")

	// A response.create that would cross the bound is refused whole.
	_, err = tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"`+strings.Repeat("a", 1<<20)+`"}]}]}}`))
	require.ErrorContains(t, err, "too many items")
	require.Len(t, tr.turns, 4)

	// Asking for the answer sends what was held, and room opens again.
	liveSend(t, tr, `{"type":"response.create"}`)
	_, err = tr.ToProvider(liveClientEvent(t, item))
	require.NoError(t, err)
}

func TestLiveTranslatorAcceptsAdvisoryEventsQuietly(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	// Clients send these on every interruption; Live already interrupted and dropped the audio.
	for _, event := range []string{`{"type":"response.cancel"}`, `{"type":"input_audio_buffer.clear"}`, `{"type":"conversation.item.truncate","item_id":"i","content_index":0,"audio_end_ms":10}`} {
		out := liveSend(t, tr, event)
		require.Empty(t, out.Provider)
		require.Empty(t, out.Client)
	}
}

func TestLiveTranslatorAudioInput(t *testing.T) {
	t.Parallel()

	t.Run("the sample rate comes from the session", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"format":{"type":"audio/pcm","rate":16000}}}}`)
		out := liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		audio := gjson.ParseBytes(out.Provider[0]).Get("realtimeInput.audio")
		require.Equal(t, "AQID", audio.Get("data").String())
		require.Equal(t, "audio/pcm;rate=16000", audio.Get("mimeType").String())
	})
	t.Run("the default is the 24 kHz of pcm16", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		out := liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		require.Equal(t, "audio/pcm;rate=24000", gjson.ParseBytes(out.Provider[0]).Get("realtimeInput.audio.mimeType").String())
	})
	t.Run("commit ends the stream when the server detects speech", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		out := liveSend(t, tr, `{"type":"input_audio_buffer.commit"}`)
		require.True(t, gjson.ParseBytes(out.Provider[0]).Get("realtimeInput.audioStreamEnd").Bool())
	})
	t.Run("with manual detection audio is bracketed", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"turn_detection":null}}}`)
		first := liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		require.Len(t, first.Provider, 2)
		require.True(t, gjson.ParseBytes(first.Provider[0]).Get("realtimeInput.activityStart").Exists())
		require.True(t, gjson.ParseBytes(first.Provider[1]).Get("realtimeInput.audio").Exists())
		second := liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"BAUG"}`)
		require.Len(t, second.Provider, 1, "activityStart is sent once per utterance")
		end := liveSend(t, tr, `{"type":"input_audio_buffer.commit"}`)
		require.True(t, gjson.ParseBytes(end.Provider[0]).Get("realtimeInput.activityEnd").Exists())
	})
	t.Run("with manual detection a recording in progress cannot be cleared", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"turn_detection":null}}}`)
		require.Empty(t, liveSend(t, tr, `{"type":"input_audio_buffer.clear"}`).Provider, "there is nothing to discard yet")
		liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"input_audio_buffer.clear"}`))
		require.ErrorContains(t, err, "cannot discard")
		end := liveSend(t, tr, `{"type":"input_audio_buffer.commit"}`)
		require.True(t, gjson.ParseBytes(end.Provider[0]).Get("realtimeInput.activityEnd").Exists(), "the refused clear changed nothing")
	})
	t.Run("an empty buffer cannot be committed", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"input_audio_buffer.commit"}`))
		require.ErrorContains(t, err, "empty")
	})
	t.Run("a response after audio does not interrupt the answer to it", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveSend(t, tr, `{"type":"input_audio_buffer.append","audio":"AQID"}`)
		liveSend(t, tr, `{"type":"input_audio_buffer.commit"}`)
		require.Empty(t, liveSend(t, tr, `{"type":"response.create"}`).Provider)
	})
}

func TestLiveTranslatorReportsSpeech(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{}}}}`)

	// Live reports the transcript just before the end of the speech.
	events := liveReceiveAll(t, tr,
		`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.160s"}}`,
		`{"serverContent":{"inputTranscription":{"text":"What is the capital of France?"}}}`,
		`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"1.366125s"}}`,
	)

	require.Equal(t, []string{
		"input_audio_buffer.speech_started",
		"input_audio_buffer.speech_stopped", "input_audio_buffer.committed", "conversation.item.added",
		"conversation.item.input_audio_transcription.completed", "conversation.item.done",
	}, liveEventTypes(events))
	require.Equal(t, int64(160), liveFind(t, events, "input_audio_buffer.speech_started").Get("audio_start_ms").Int())
	require.Equal(t, int64(1366), liveFind(t, events, "input_audio_buffer.speech_stopped").Get("audio_end_ms").Int())
	completed := liveFind(t, events, "conversation.item.input_audio_transcription.completed")
	require.Equal(t, "What is the capital of France?", completed.Get("transcript").String())
	require.Equal(t, liveFind(t, events, "input_audio_buffer.committed").Get("item_id").String(), completed.Get("item_id").String())
}

func TestLiveTranslatorJoinsTheSegmentsOfAnUtterance(t *testing.T) {
	t.Parallel()
	segment := func(text string) string { return `{"serverContent":{"inputTranscription":{"text":"` + text + `"}}}` }
	transcripts := func(events []json.RawMessage) []string {
		var got []string
		for _, event := range events {
			if gjson.GetBytes(event, "type").String() == "conversation.item.input_audio_transcription.completed" {
				got = append(got, gjson.GetBytes(event, "transcript").String())
			}
		}
		return got
	}

	t.Run("with manual detection, until the model answers", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{},"turn_detection":null}}}`)

		held := liveReceiveAll(t, tr, segment("What is the "), segment("capital of "), segment("France?"))
		require.Equal(t, []string{"input_audio_buffer.committed", "conversation.item.added"}, liveEventTypes(held), "one item for the utterance, still open")

		answered := liveReceiveAll(t, tr, liveAudioFrame)
		require.Equal(t, []string{
			"conversation.item.input_audio_transcription.completed", "conversation.item.done",
			"response.created", "response.output_item.added", "conversation.item.added", "response.content_part.added",
			"response.output_audio.delta", "response.output_audio_transcript.delta",
		}, liveEventTypes(answered))
		require.Equal(t, []string{"What is the capital of France?"}, transcripts(answered))
		require.Equal(t, liveFind(t, held, "input_audio_buffer.committed").Get("item_id").String(), liveFind(t, answered, "conversation.item.done").Get("item.id").String())
	})
	t.Run("until the next utterance starts", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{}}}}`)
		events := liveReceiveAll(t, tr, segment("Hello "), segment("there."), `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"5s"}}`)
		require.Equal(t, []string{"Hello there."}, transcripts(events))
		require.Equal(t, "conversation.item.done", liveEventTypes(events)[len(events)-2], "the finished item comes before the next utterance")
		require.Equal(t, "input_audio_buffer.speech_started", liveEventTypes(events)[len(events)-1])
	})
	t.Run("when it comes after the speech ended", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{}}}}`)
		events := liveReceiveAll(t, tr,
			`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.1s"}}`,
			`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"0.9s"}}`,
			segment("Hello "), segment("there."), liveTurnDoneUsage)
		require.Equal(t, []string{"Hello there."}, transcripts(events))
	})
	t.Run("a turn that ends without output still finishes it", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{}}}}`)
		events := liveReceiveAll(t, tr, segment("Hello."), liveTurnDoneUsage)
		require.Equal(t, []string{"Hello."}, transcripts(events))
		types := liveEventTypes(events)
		require.Less(t, slices.Index(types, "conversation.item.done"), slices.Index(types, "response.created"))
	})
}

func TestLiveTranslatorReportsSpeechWithoutATranscript(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	events := liveReceiveAll(t, tr,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.1s"}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"0.9s"}}`,
	)

	require.Equal(t, []string{
		"input_audio_buffer.speech_started",
		"input_audio_buffer.speech_stopped", "input_audio_buffer.committed", "conversation.item.added", "conversation.item.done",
	}, liveEventTypes(events), "no transcript was asked for, so the item completes at the end of the speech")
}

// TestLiveTranslatorFinishesASilentUtteranceWhenTheNextOneStarts pins that an utterance with transcription
// on that never gets a transcript, such as noise, still ends its item when the next utterance starts, instead
// of being replaced while it is open.
func TestLiveTranslatorFinishesASilentUtteranceWhenTheNextOneStarts(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime","audio":{"input":{"transcription":{}}}}`)

	first := liveReceiveAll(t, tr,
		`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.1s"}}`,
		`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"0.4s"}}`,
	)
	require.NotContains(t, liveEventTypes(first), "conversation.item.done", "it waits for a transcript")
	item := liveFind(t, first, "input_audio_buffer.committed").Get("item_id").String()

	next := liveReceiveAll(t, tr, `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"5s"}}`)
	require.Equal(t, []string{"conversation.item.done", "input_audio_buffer.speech_started"}, liveEventTypes(next))
	require.Equal(t, item, liveFind(t, next, "conversation.item.done").Get("item.id").String())
	require.False(t, liveFind(t, next, "conversation.item.done").Get("item.content.0.transcript").Exists(), "there was nothing to transcribe")
	require.NotEqual(t, item, liveFind(t, next, "input_audio_buffer.speech_started").Get("item_id").String())
}

// TestLiveContentDecodes pins how an item's content is read from a client event: a plain string is one
// input_text part, an array is its parts, and anything else is an error.
func TestLiveContentDecodes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
		want    liveContent
		wantErr bool
	}{
		{name: "a_string_is_one_text_part", content: `"hello"`, want: liveContent{{Type: "input_text", Text: "hello"}}},
		{name: "an_empty_string_is_one_empty_text_part", content: `""`, want: liveContent{{Type: "input_text"}}},
		{
			name:    "an_array_is_its_parts",
			content: `[{"type":"input_text","text":"hi"},{"type":"input_audio","transcript":"there"}]`,
			want:    liveContent{{Type: "input_text", Text: "hi"}, {Type: "input_audio", Transcript: "there"}},
		},
		{name: "an_empty_array_is_no_parts", content: `[]`, want: liveContent{}},
		{name: "null_is_one_empty_text_part", content: `null`, want: liveContent{{Type: "input_text"}}},
		{name: "a_number_is_an_error", content: `5`, wantErr: true},
		{name: "an_object_is_an_error", content: `{"type":"input_text"}`, wantErr: true},
		{name: "a_part_of_the_wrong_type_is_an_error", content: `[{"text":5}]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var item liveClientItem
			err := schemas.Unmarshal([]byte(`{"type":"message","role":"user","content":`+tt.content+`}`), &item)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, item.Content)
		})
	}
}

// TestLiveTranslatorWrapsAToolOutputThatIsNotAnObject pins that only a valid JSON object goes to Live as the
// function's response. Anything else, text that merely starts with a brace included, is wrapped under
// "output", so the answer reaches Live instead of failing when response.create sends it.
func TestLiveTranslatorWrapsAToolOutputThatIsNotAnObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		output  string
		wrapped bool
	}{
		{name: "a_valid_object_is_passed_on", output: `{"temp_c":18}`},
		{name: "text_that_starts_with_a_brace", output: `{name} was not found`, wrapped: true},
		{name: "an_unfinished_object", output: `{not json`, wrapped: true},
		{name: "an_object_followed_by_text", output: `{"temp_c":18} and more`, wrapped: true},
		{name: "an_array", output: `[1,2]`, wrapped: true},
		{name: "plain_text", output: `12:00`, wrapped: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := readyLiveTranslator(t, `{"type":"realtime"}`)
			liveReceiveAll(t, tr, liveToolCallFrame, liveGenerationDone, `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":612,"responseTokenCount":12,"totalTokenCount":624}}`)
			answer, err := json.Marshal(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "function_call_output", "call_id": "call_960817", "output": tt.output}})
			require.NoError(t, err)
			liveSend(t, tr, string(answer))
			liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960821","output":"12:00"}}`)

			out := liveSend(t, tr, `{"type":"response.create"}`)
			require.Len(t, out.Provider, 1)
			response := gjson.ParseBytes(out.Provider[0]).Get("toolResponse.functionResponses.0.response")
			if tt.wrapped {
				require.Equal(t, tt.output, response.Get("output").String())
				require.False(t, response.Get("temp_c").Exists())
				return
			}
			require.Equal(t, int64(18), response.Get("temp_c").Int())
			require.False(t, response.Get("output").Exists())
		})
	}
}

// TestLiveTranslatorIgnoresATranscriptItDidNotAskFor pins that a transcript Live sends when the session did
// not ask for transcription, with no utterance open to attach it to, is dropped instead of opening an item.
func TestLiveTranslatorIgnoresATranscriptItDidNotAskFor(t *testing.T) {
	t.Parallel()
	const transcript = `{"serverContent":{"inputTranscription":{"text":"hi"}}}`

	t.Run("with no utterance open", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		var events []json.RawMessage
		require.NotPanics(t, func() { events = liveReceiveAll(t, tr, transcript) })
		require.Empty(t, events)
	})
	t.Run("after the utterance ended", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceiveAll(t, tr, `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.1s"}}`, `{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"0.9s"}}`)
		var events []json.RawMessage
		require.NotPanics(t, func() { events = liveReceiveAll(t, tr, transcript) })
		require.Empty(t, events)
	})
}

// TestLiveTranslatorSkipsEmptyTextParts pins that a text part with no text is not buffered. Live closes the
// session on an empty part, and items made only of them would add turns the held-bytes limit never counts.
func TestLiveTranslatorSkipsEmptyTextParts(t *testing.T) {
	t.Parallel()

	t.Run("an item with only empty parts is refused", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		for range 50 {
			_, err := tr.ToProvider(liveClientEvent(t, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}}`))
			require.ErrorContains(t, err, "no content gemini live can use")
		}
		require.Empty(t, tr.turns, "nothing is held")
	})
	t.Run("empty parts next to text are left out", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		created := liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":""},{"type":"input_text","text":"hello"},{"type":"input_text","text":""}]}}`)
		echo := liveFind(t, created.Client, "conversation.item.added").Get("item.content").Array()
		require.Len(t, echo, 1)
		require.Equal(t, "hello", echo[0].Get("text").String())

		out := liveSend(t, tr, `{"type":"response.create"}`)
		require.Len(t, out.Provider, 1)
		parts := gjson.ParseBytes(out.Provider[0]).Get("clientContent.turns.0.parts").Array()
		require.Len(t, parts, 1, "no empty part goes to Live")
		require.Equal(t, "hello", parts[0].Get("text").String())
	})
}

func TestLiveTranslatorToolCalls(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	events := liveReceiveAll(t, tr, liveToolCallFrame, liveGenerationDone, `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":612,"responseTokenCount":12,"totalTokenCount":624}}`)

	require.Equal(t, []string{
		"response.created",
		"response.output_item.added", "conversation.item.added", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done", "conversation.item.done",
		"response.output_item.added", "conversation.item.added", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done", "conversation.item.done",
		"response.done",
	}, liveEventTypes(events))
	done := liveFind(t, events, "response.done").Get("response")
	require.Equal(t, "function_call", done.Get("output.0.type").String())
	require.Equal(t, "get_weather", done.Get("output.0.name").String())
	require.Equal(t, "call_960817", done.Get("output.0.call_id").String())
	require.Equal(t, `{"city":"Tokyo"}`, done.Get("output.0.arguments").String(), "arguments are compact JSON, as OpenAI sends them")
	require.Equal(t, "call_960821", done.Get("output.1.call_id").String(), "parallel calls arrive as separate items")

	// The client answers each call as its own item; Live wants all of them in one frame, with names.
	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960817","output":"{\"temp_c\":18}"}}`)
	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960821","output":"12:00"}}`)
	out := liveSend(t, tr, `{"type":"response.create"}`)

	require.Len(t, out.Provider, 1, "one toolResponse for the whole turn, and no turnComplete that would interrupt the answer")
	responses := gjson.ParseBytes(out.Provider[0]).Get("toolResponse.functionResponses")
	require.Len(t, responses.Array(), 2)
	require.Equal(t, "call_960817", responses.Get("0.id").String())
	require.Equal(t, "get_weather", responses.Get("0.name").String())
	require.Equal(t, int64(18), responses.Get("0.response.temp_c").Int(), "an object output is passed on as it is")
	require.Equal(t, "get_time", responses.Get("1.name").String())
	require.Equal(t, "12:00", responses.Get("1.response.output").String(), "Live needs an object, so other outputs are wrapped")
}

// TestLiveTranslatorEndsAToolCallResponseWithoutATurnComplete pins the tool-call turn of the models that wait for the
// tool response before they end the turn (gemini-3.1-flash-live-preview, the 2.5 native-audio model): Live sends the
// toolCall and then nothing. The response ends with the function calls, so a client that answers after response.done
// can, and the single usage Live reports with the answer's turnComplete lands on the answer.
func TestLiveTranslatorEndsAToolCallResponseWithoutATurnComplete(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	calls := liveReceiveAll(t, tr, liveToolCallFrame)
	types := liveEventTypes(calls)
	require.Equal(t, "response.created", types[0])
	require.Equal(t, "response.done", types[len(types)-1], "the response ends with its function calls")
	first := liveFind(t, calls, "response.done").Get("response")
	require.Equal(t, "completed", first.Get("status").String())
	require.Equal(t, 2, len(first.Get("output").Array()))
	require.False(t, first.Get("usage").Exists(), "Live has reported no usage yet")

	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960817","output":"{\"temp_c\":18}"}}`)
	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960821","output":"12:00"}}`)
	out := liveSend(t, tr, `{"type":"response.create"}`)
	require.Len(t, out.Provider, 1, "the tool response reaches Live")

	answer := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveTurnDoneUsage)
	require.Equal(t, 1, strings.Count(strings.Join(liveEventTypes(answer), " "), "response.done"), "one response for the answer")
	done := liveFind(t, answer, "response.done").Get("response")
	require.Equal(t, "completed", done.Get("status").String())
	require.Equal(t, int64(548), done.Get("usage.input_tokens").Int(), "the usage Live sent with the answer's turnComplete")
	require.Equal(t, "message", done.Get("output.0.type").String())
}

// TestLiveTranslatorCarriesAToolTurnsUsageToTheAnswer pins the same turn on gemini-3.8-live, which does send a
// turnComplete with usage right after the toolCall: the response has already ended, so that frame adds no
// response of its own and its usage is counted with the answer's.
func TestLiveTranslatorCarriesAToolTurnsUsageToTheAnswer(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	calls := liveReceiveAll(t, tr, liveToolCallFrame, liveGenerationDone, `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":612,"responseTokenCount":12,"totalTokenCount":624}}`)
	require.Equal(t, 1, strings.Count(strings.Join(liveEventTypes(calls), " "), "response.done"), "the turnComplete after the toolCall adds no second response")
	require.Equal(t, 1, strings.Count(strings.Join(liveEventTypes(calls), " "), "response.created"))

	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960817","output":"{\"temp_c\":18}"}}`)
	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960821","output":"12:00"}}`)
	liveSend(t, tr, `{"type":"response.create"}`)

	answer := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveTurnDoneUsage)
	done := liveFind(t, answer, "response.done").Get("response")
	require.Equal(t, int64(612+548), done.Get("usage.input_tokens").Int(), "both generations are billed, on the answer")
	require.Equal(t, int64(12+70), done.Get("usage.output_tokens").Int())
}

// Live (gemini-3.1-flash-live-preview, probed) ends an interrupted tool call with toolCallCancellation, interrupted and a
// turnComplete that carries the cancelled turn's usage. That usage belongs on the cancelled turn, not on the next answer.
func TestLiveTranslatorKeepsAnInterruptedToolTurnsUsageOffTheNextResponse(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	calls := liveReceiveAll(t, tr, liveToolCallFrame)
	require.Equal(t, 1, strings.Count(strings.Join(liveEventTypes(calls), " "), "response.done"), "the function calls end their response")

	cancelled := liveReceiveAll(t, tr,
		`{"toolCallCancellation":{"ids":["call_960817","call_960821"]}}`,
		`{"serverContent":{"interrupted":true}}`,
		`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":213,"responseTokenCount":0,"totalTokenCount":213}}`)
	done := liveFind(t, cancelled, "response.done").Get("response")
	require.Equal(t, int64(213), done.Get("usage.input_tokens").Int(), "the cancelled turn is reported with its own tokens")
	require.Equal(t, "cancelled", done.Get("status").String(), "an interrupted turn is reported cancelled, like an interrupted answer")
	require.Equal(t, "cancelled", done.Get("status_details.type").String())
	require.Equal(t, "turn_detected", done.Get("status_details.reason").String())

	answer := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveTurnDoneUsage)
	reply := liveFind(t, answer, "response.done").Get("response")
	require.Equal(t, int64(548), reply.Get("usage.input_tokens").Int(), "the answer carries only its own tokens")
	require.Equal(t, "completed", reply.Get("status").String(), "the answer after the cancelled turn is not cancelled")
}

// An interrupt that is not followed by the cancelled turn's own turnComplete must not mark the next answer cancelled.
func TestLiveTranslatorAnAnswerAfterAnInterruptedToolCallIsNotCancelled(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	liveReceiveAll(t, tr, liveToolCallFrame)
	liveReceiveAll(t, tr, `{"serverContent":{"interrupted":true}}`)

	answer := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveTurnDoneUsage)
	reply := liveFind(t, answer, "response.done").Get("response")
	require.Equal(t, "completed", reply.Get("status").String())
	require.Equal(t, int64(548), reply.Get("usage.input_tokens").Int())
}

func TestLiveTranslatorInterruption(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	events := liveReceiveAll(t, tr, liveAudioFrame, `{"serverContent":{"interrupted":true}}`, liveTurnDoneUsage)

	require.Equal(t, "incomplete", liveFind(t, events, "response.output_item.done").Get("item.status").String())
	done := liveFind(t, events, "response.done").Get("response")
	require.Equal(t, "cancelled", done.Get("status").String())
	require.Equal(t, "cancelled", done.Get("status_details.type").String())
	require.Equal(t, int64(548), done.Get("usage.input_tokens").Int(), "an interrupted turn is still billed")
}

func TestLiveTranslatorExtendedThinkingTurnsSpanTwoCompletions(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime","reasoning":{"effort":"high"}}`)

	filler := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone,
		`{"serverContent":{"turnComplete":true,"interactionStatus":"IN_PROGRESS"},"usageMetadata":{"promptTokenCount":100,"responseTokenCount":10,"totalTokenCount":110}}`)
	require.NotContains(t, liveEventTypes(filler), "response.done", "the model has more to say")

	answer := liveReceiveAll(t, tr, liveAudioOnlyFrame, liveGenerationDone,
		`{"serverContent":{"turnComplete":true,"interactionStatus":"IDLE"},"usageMetadata":{"promptTokenCount":150,"responseTokenCount":40,"thoughtsTokenCount":20,"totalTokenCount":210}}`)

	done := liveFind(t, answer, "response.done").Get("response")
	require.Len(t, done.Get("output").Array(), 2, "the filler and the answer are two messages of one response")
	require.Equal(t, int64(250), done.Get("usage.input_tokens").Int(), "each generation re-sends the context, and both are billed")
	require.Equal(t, int64(70), done.Get("usage.output_tokens").Int())
}

func TestLiveTranslatorKeepsUsageOfATurnWithoutOutput(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	events := liveReceiveAll(t, tr, liveTurnDoneUsage)

	require.Equal(t, []string{"response.created", "response.done"}, liveEventTypes(events))
	require.Equal(t, int64(548), liveFind(t, events, "response.done").Get("response.usage.input_tokens").Int())
}

func TestLiveTranslatorIgnoresFramesItDoesNotUse(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	for _, frame := range []string{`{}`, `{"serverContent":{}}`, `{"sessionResumptionUpdate":{"newHandle":"abc","resumable":true}}`, `{"goAway":{"timeLeft":"50s"}}`, `{"toolCallCancellation":{"ids":["x"]}}`} {
		out := liveReceive(t, tr, frame)
		require.Empty(t, out.Client, frame)
		require.Empty(t, out.Provider, frame)
	}
	_, err := tr.ToClient(json.RawMessage(`not json`))
	require.Error(t, err)
}

func TestLiveTranslatorCloseBecomesAnErrorEvent(t *testing.T) {
	t.Parallel()
	tr := newLiveTestTranslator(t)

	for name, tc := range map[string]struct {
		want, reason string
		closeCode    int
	}{
		"invalid key":        {want: "invalid_api_key", reason: "API key not valid. Please pass a valid API key.", closeCode: 1007},
		"no key":             {want: "invalid_api_key", reason: "Method doesn't allow unregistered callers (callers without established identity).", closeCode: 1008},
		"unknown model":      {want: "model_not_found", reason: "models/nope is not found for API version v1beta, or is not supported for bidiGenerateContent.", closeCode: 1008},
		"unsupported output": {want: "unsupported_modality", reason: "The requested combination of response modalities (AUDIO) is not supported by the model. models/gemini-3.5-transcribe-live", closeCode: 1007},
		"thinking level":     {want: "invalid_reasoning_effort", reason: "Thinking level must be specified for this model.", closeCode: 1007},
		"quota":              {want: "rate_limit_exceeded", reason: "Resource has been exhausted (e.g. check quota).", closeCode: 1011},
		"anything else":      {want: "gemini_live_closed", reason: "Deadline expired before operation could complete.", closeCode: 1011},
	} {
		out := tr.Close(tc.closeCode, tc.reason)
		require.Len(t, out.Client, 1, name)
		event := gjson.ParseBytes(out.Client[0])
		require.Equal(t, "error", event.Get("type").String(), name)
		require.Equal(t, tc.want, event.Get("error.code").String(), name)
	}

	leak := gjson.ParseBytes(tr.Close(1011, "Internal failure in models/gemini_api_beyond_live_rev25_x while serving").Client[0])
	require.Equal(t, "Internal failure in the model while serving", leak.Get("error.message").String(), "internal model ids are not shown")

	require.Empty(t, tr.Close(1000, "").Client, "a normal closure is not an error")
	require.Empty(t, tr.Close(1001, "going away").Client)
}

func TestLiveTranslatorSessionConfigurationErrors(t *testing.T) {
	t.Parallel()
	tr := newLiveTestTranslator(t)

	for name, session := range map[string]string{
		"g711 input":     `{"input_audio_format":"g711_ulaw"}`,
		"pcmu input":     `{"audio":{"input":{"format":{"type":"audio/pcmu"}}}}`,
		"output rate":    `{"audio":{"output":{"format":{"type":"audio/pcm","rate":16000}}}}`,
		"mcp tools":      `{"tools":[{"type":"mcp","server_label":"x"}]}`,
		"nameless tools": `{"tools":[{"type":"function"}]}`,
	} {
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"session.update","session":`+session+`}`))
		require.Error(t, err, name)
	}
	// A refused update must not start the session with something else.
	require.Equal(t, liveAwaitingSetup, tr.phase)
}

// TestLiveTranslatorRefusesASessionUpdateThatIsNotAnObject pins the error for an update that cannot be laid
// over the settings sent before it. The relay parses events first and refuses such a session earlier, so the
// event is handed over as it would arrive if it got through.
func TestLiveTranslatorRefusesASessionUpdateThatIsNotAnObject(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	_, err := tr.ToProvider(&schemas.BifrostRealtimeEvent{Type: schemas.RTEventSessionUpdate, RawData: json.RawMessage(`{"type":"session.update","session":[1]}`)})
	require.ErrorContains(t, err, "invalid session in session.update")
}

// BenchmarkLiveTranslatorAudioFrame measures a Live audio chunk with its transcript becoming OpenAI
// events, the frame that dominates a voice session.
func BenchmarkLiveTranslatorAudioFrame(b *testing.B) {
	tr, err := newLiveTranslator("gemini-3.8-live")
	require.NoError(b, err)
	frame := json.RawMessage(fmt.Sprintf(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":%q}}]},"outputTranscription":{"text":"Hello "}}}`, strings.Repeat("AQID", 4000)))
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for b.Loop() {
		if _, err := tr.ToClient(frame); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkLiveTranslatorAudioAppend measures a client audio chunk becoming a Live frame.
func BenchmarkLiveTranslatorAudioAppend(b *testing.B) {
	tr, err := newLiveTranslator("gemini-3.8-live")
	require.NoError(b, err)
	session, err := schemas.ParseRealtimeEvent([]byte(`{"type":"session.update","session":{"type":"realtime"}}`))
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

// A trimmed capture from gemini-3.8-live on Vertex AI (location us). Vertex names the response token fields
// candidates*, where the Gemini API names them response*.
const liveVertexTurnDoneUsage = `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":60,"totalTokenCount":142,"promptTokensDetails":[{"modality":"TEXT","tokenCount":6}],"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":60}],"thoughtsTokenCount":76}}`

func TestLiveTranslatorReadsVertexUsageFieldNames(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)

	events := liveReceiveAll(t, tr, liveAudioFrame, liveGenerationDone, liveVertexTurnDoneUsage)

	usage := liveFind(t, events, "response.done").Get("response.usage")
	require.Equal(t, int64(6), usage.Get("input_tokens").Int())
	require.Equal(t, int64(136), usage.Get("output_tokens").Int(), "the response and the thinking, as the Gemini API frame counts them")
	require.Equal(t, int64(142), usage.Get("total_tokens").Int())
	require.Equal(t, int64(6), usage.Get("input_token_details.text_tokens").Int())
	require.Equal(t, int64(60), usage.Get("output_token_details.audio_tokens").Int())
	require.Equal(t, int64(76), usage.Get("output_token_details.reasoning_tokens").Int())
}

func TestLiveTranslatorNamesTheModelByItsPath(t *testing.T) {
	t.Parallel()
	const path = "projects/p/locations/us/publishers/google/models/gemini-3.8-live"
	const update = `{"type":"session.update","session":{"type":"realtime","instructions":"Be brief."}}`
	tr, err := newLiveTranslatorWithModelPath("gemini-3.8-live", path)
	require.NoError(t, err)

	created := gjson.ParseBytes(tr.Open().Client[0])
	require.Equal(t, "gemini-3.8-live", created.Get("session.model").String(), "the client sees the model by its short name")

	out := liveSend(t, tr, update)
	require.Len(t, out.Provider, 1)
	require.Equal(t, path, gjson.ParseBytes(out.Provider[0]).Get("setup.model").String())
	liveReceive(t, tr, liveSetupComplete)

	repeated := liveSend(t, tr, update)
	require.Empty(t, repeated.Provider, "repeating the settings is acknowledged, which compares the setup the path built")
	require.Equal(t, []string{"session.updated"}, liveEventTypes(repeated.Client))

	_, err = NewLiveTranslatorForModelPath("", path)
	require.Error(t, err)
	_, err = NewLiveTranslatorForModelPath("gemini-3.8-live", " ")
	require.Error(t, err)
	exported, err := NewLiveTranslatorForModelPath("gemini-3.8-live", path)
	require.NoError(t, err)
	require.NotNil(t, exported)

	plain := newLiveTestTranslator(t)
	require.Equal(t, "models/gemini-3.8-live", gjson.ParseBytes(liveSend(t, plain, update).Provider[0]).Get("setup.model").String(), "without a path the Gemini API form is kept")
}

// liveItemWithParts is a conversation.item.create for a user message with
// count text parts of the given text.
func liveItemWithParts(count int, text string) string {
	parts := make([]string, count)
	for i := range parts {
		parts[i] = `{"type":"input_text","text":` + strconv.Quote(text) + `}`
	}
	return `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[` + strings.Join(parts, ",") + `]}}`
}

// TestLiveTranslatorHeldItemsAreChargedPerPart: items held for response.create
// are charged for each part as well as its text, and the number of held parts
// is bounded, so many tiny parts cannot pass the byte bound.
func TestLiveTranslatorHeldItemsAreChargedPerPart(t *testing.T) {
	t.Parallel()

	t.Run("one item with more parts than the bound", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		_, err := tr.ToProvider(liveClientEvent(t, liveItemWithParts(5000, "a")))
		require.Error(t, err, "an item of 5000 one-byte parts was held")
		require.Empty(t, tr.turns)
		require.Zero(t, tr.heldBytes)
	})
	t.Run("items whose held parts add up past the bound", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		var err error
		for range 5 {
			if _, err = tr.ToProvider(liveClientEvent(t, liveItemWithParts(1000, "a"))); err != nil {
				break
			}
		}
		require.Error(t, err, "5000 held one-byte parts were accepted across items")
		require.Len(t, tr.turns, 4, "the items held before the refused one stay held")
	})
	t.Run("text near the byte bound split into parts", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		text := strings.Repeat("a", (liveMaxQueuedBytes-1000)/100)
		_, err := tr.ToProvider(liveClientEvent(t, liveItemWithParts(100, text)))
		require.Error(t, err, "100 parts carrying %d bytes of text were held without their per-part charge", 100*len(text))
	})
	t.Run("a function output near the byte bound", func(t *testing.T) {
		tr := readyLiveTranslator(t, `{"type":"realtime"}`)
		liveReceive(t, tr, liveToolCallFrame)
		output := strings.Repeat("a", liveMaxQueuedBytes-40)
		_, err := tr.ToProvider(liveClientEvent(t, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"call_960817","output":`+strconv.Quote(`{"o":"`+output+`"}`)+`}}`))
		require.Error(t, err, "a function output was held without its per-item charge")
		require.Contains(t, tr.calls, "call_960817", "the refused answer leaves the call open")
	})
}

// TestLiveTranslatorRefusedResponseCreateClearsDroppedItems: when a
// response.create is refused, the items it had already taken are dropped and
// their slots no longer reference them.
func TestLiveTranslatorRefusedResponseCreateClearsDroppedItems(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)
	liveSend(t, tr, `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"kept"}]}}`)
	_, err := tr.ToProvider(liveClientEvent(t, `{"type":"response.create","response":{"input":[
{"type":"message","role":"user","content":[{"type":"input_text","text":"dropped 1"}]},
{"type":"message","role":"user","content":[{"type":"input_text","text":"dropped 2"}]},
{"type":"message","role":"system","content":[{"type":"input_text","text":"refused"}]}]}}`))
	require.Error(t, err)
	require.Len(t, tr.turns, 1)
	for i, turn := range tr.turns[len(tr.turns):cap(tr.turns)] {
		require.Nil(t, turn, "dropped slot %d still references a turn", i)
	}
}

// TestLiveTranslatorHoldsOrdinaryItems: ordinary items, a long text in one
// part and a few parts each, are held and sent together as before.
func TestLiveTranslatorHoldsOrdinaryItems(t *testing.T) {
	t.Parallel()
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)
	liveSend(t, tr, liveItemWithParts(1, strings.Repeat("a", 1<<20)))
	liveSend(t, tr, liveItemWithParts(8, "hello"))
	liveSend(t, tr, liveItemWithParts(500, "b"))
	out := liveSend(t, tr, `{"type":"response.create"}`)
	require.Len(t, out.Provider, 1)
	turns := gjson.ParseBytes(out.Provider[0]).Get("clientContent.turns")
	require.Len(t, turns.Array(), 3)
	require.Len(t, turns.Get("2.parts").Array(), 500)
	require.Zero(t, tr.heldBytes, "sending the turns releases what they held")
}

// TestLiveTranslatorRefusesAFunctionOutputBeforeShapingIt: a function output
// that cannot fit what is left of the budget is refused on its own length,
// before the wrapped copy Live needs is built, and leaves the counters and the
// open call as they were.
func TestLiveTranslatorRefusesAFunctionOutputBeforeShapingIt(t *testing.T) {
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)
	liveReceive(t, tr, liveToolCallFrame)
	liveSend(t, tr, liveItemWithParts(1, strings.Repeat("a", liveMaxQueuedBytes-1024)))
	bytesBefore, partsBefore := tr.heldBytes, tr.heldParts
	output := strconv.Quote(strings.Repeat("o", 2<<20))
	allocated := func(callID string) (uint64, error) {
		event := liveClientEvent(t, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"`+callID+`","output":`+output+`}}`)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := tr.ToProvider(event)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc, err
	}
	// The baseline is the same event for a call that is not open: refused before
	// any shaping, so it costs only decoding the event.
	baseline, err := allocated("call_unknown")
	require.Error(t, err)
	refused, err := allocated("call_960817")
	require.Error(t, err)
	require.Equal(t, bytesBefore, tr.heldBytes)
	require.Equal(t, partsBefore, tr.heldParts)
	require.Contains(t, tr.calls, "call_960817", "the refused answer leaves the call open")
	require.Less(t, refused, baseline+(512<<10), "the refused output was shaped before it was refused (%d bytes against %d)", refused, baseline)
}

// TestLiveTranslatorRefusesAFunctionOutputWhoseEscapedFormDoesNotFit: an output
// whose raw text fits what is left of the budget but whose escaped, wrapped form
// does not is refused before that form is built.
func TestLiveTranslatorRefusesAFunctionOutputWhoseEscapedFormDoesNotFit(t *testing.T) {
	tr := readyLiveTranslator(t, `{"type":"realtime"}`)
	liveReceive(t, tr, liveToolCallFrame)
	liveSend(t, tr, liveItemWithParts(1, strings.Repeat("a", liveMaxQueuedBytes-(2<<20))))
	bytesBefore := tr.heldBytes
	output := strings.Repeat(`"`, 1536<<10) // 1.5 MiB raw fits the 2 MiB left; escaped it is 3 MiB
	quoted := strconv.Quote(output)
	allocated := func(callID string) (uint64, error) {
		event := liveClientEvent(t, `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"`+callID+`","output":`+quoted+`}}`)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := tr.ToProvider(event)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc, err
	}
	baseline, err := allocated("call_unknown")
	require.Error(t, err)
	refused, err := allocated("call_960817")
	require.Error(t, err)
	require.Equal(t, bytesBefore, tr.heldBytes)
	require.Contains(t, tr.calls, "call_960817", "the refused answer leaves the call open")
	require.Less(t, refused, baseline+(512<<10), "the escaped output was built before it was refused (%d bytes against %d)", refused, baseline)
}

// TestLiveToolOutputMinSizeNeverExceedsTheShapedSize: the size used to refuse an
// output early is never larger than the output once shaped, so no output that
// fits is refused.
func TestLiveToolOutputMinSizeNeverExceedsTheShapedSize(t *testing.T) {
	for _, output := range []string{"", "plain", `{"o":1}`, `"quoted" \\ back`, "tab\tnew\nline\rret\bbs\fff", "\x01\x02\x1f", "é€😀", "<html>&amp;", "\u2028\u2029", "[1,2]"} {
		shaped, err := liveToolOutput(output)
		require.NoError(t, err)
		require.LessOrEqual(t, liveToolOutputMinSize(output), len(shaped), "output %q", output)
	}
}
