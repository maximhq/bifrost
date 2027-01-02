package gemini

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// liveMaxUtterances bounds the utterances a transcription session tracks: the ones Live has not finished, which pile
// up only when the client commits faster than Live answers.
const liveMaxUtterances = 16

// liveTranscriptionTranslator is the RealtimeTranslator for an OpenAI Realtime transcription session on a Live model
// that only transcribes, such as gemini-transcribe-live-1. The client and Live differ in ways a per-event mapping
// cannot bridge:
//
//   - Live takes one setup frame, first, and cannot change it. The translator sends it with the first session.update
//     that names the model, or with the settings named so far when audio comes first, holds the audio behind it
//     until setupComplete, and refuses a later update that would change it.
//   - Live sends an utterance's transcript as interim text that grows and may be revised, then as final text, while
//     an OpenAI delta only appends. The delta event therefore carries the finished words the interim text adds, and
//     the whole interim text in a transcript field OpenAI does not send.
//   - Live ends every utterance, the ones it detects and the ones the client marks, after its final transcript, and
//     sends no transcript for silence. So an utterance is completed at its end, with the final transcript and the
//     usage Live reported with it, or with no words.
//
// The relay calls it one step at a time, so it holds no locks.
type liveTranscriptionTranslator struct {
	model       string
	modelPath   string // how the setup names the model when it is not "models/<model>"
	sessionID   string
	seq         int
	session     json.RawMessage          // the settings the client has sent so far, which each session.update builds on
	config      *liveTranscriptionConfig // the settings the session runs on, or will start with
	phase       livePhase
	queued      []json.RawMessage
	queuedBytes int

	utterances   []*liveUtterance // the utterances Live has not ended, oldest first; its transcripts are the oldest's
	audioPending bool             // audio was sent since the last commit
	lastItem     string           // the item committed last
}

// liveUtterance is one utterance of a transcription session, from the speech Live detected or the audio the client
// marked, to its end.
type liveUtterance struct {
	id        string
	committed bool       // input_audio_buffer.committed is sent
	final     string     // the final transcript so far
	partial   string     // the text the last delta event showed
	sent      string     // the text the deltas have added up to
	usage     *liveUsage // what Live reported for the utterance
}

// liveTranscriptionConfig is a transcription session.update resolved into the setup frame it fixes.
type liveTranscriptionConfig struct {
	frame     json.RawMessage // the setup frame
	audioMime string
	manualVAD bool                          // the client marks utterances itself, with activityStart and activityEnd
	input     liveTranscriptionSessionInput // the settings as the client is told them
}

// liveTranscriptionSessionUpdate is the part of a transcription session.update's session that Live reads.
type liveTranscriptionSessionUpdate struct {
	Audio struct {
		Input struct {
			Format        liveSessionAudioFormat          `json:"format"`
			Transcription liveTranscription               `json:"transcription"`
			TurnDetection liveOptional[liveTurnDetection] `json:"turn_detection"`
		} `json:"input"`
	} `json:"audio"`
}

// liveTranscriptionSession is the session object of a transcription session's session.created and session.updated.
type liveTranscriptionSession struct {
	ID     string                        `json:"id"`
	Object string                        `json:"object"`
	Type   string                        `json:"type"`
	Audio  liveTranscriptionSessionAudio `json:"audio"`
}

type liveTranscriptionSessionAudio struct {
	Input liveTranscriptionSessionInput `json:"input"`
}

type liveTranscriptionSessionInput struct {
	Format        liveSessionAudioFormat `json:"format"`
	Transcription liveTranscription      `json:"transcription"`
	TurnDetection *liveTurnDetection     `json:"turn_detection"`
}

// liveTranscriptionEvent is one OpenAI Realtime server event of a transcription session. Fields where zero is a real
// value are pointers.
type liveTranscriptionEvent struct {
	Type           string                    `json:"type"`
	EventID        string                    `json:"event_id"`
	Session        *liveTranscriptionSession `json:"session,omitempty"`
	Item           *liveItem                 `json:"item,omitempty"`
	Error          *liveError                `json:"error,omitempty"`
	ItemID         string                    `json:"item_id,omitempty"`
	PreviousItemID string                    `json:"previous_item_id,omitempty"`
	ContentIndex   *int                      `json:"content_index,omitempty"`
	Delta          *string                   `json:"delta,omitempty"`
	Transcript     *string                   `json:"transcript,omitempty"`
	AudioStartMs   *int                      `json:"audio_start_ms,omitempty"`
	AudioEndMs     *int                      `json:"audio_end_ms,omitempty"`
	Usage          *liveTranscriptionUsage   `json:"usage,omitempty"`
}

// liveTranscriptionUsage is the token usage of conversation.item.input_audio_transcription.completed, which is where
// Bifrost reads what a transcription turn used.
type liveTranscriptionUsage struct {
	Type string `json:"type"`
	liveUsage
}

// newLiveTranscriptionConfig reads the settings a session names. An absent turn_detection is OpenAI's default,
// detection on the server, which Live does itself; a null one hands utterances to the client. The audio is OpenAI's
// default, 24 kHz PCM, unless the session says otherwise.
func newLiveTranscriptionConfig(model, modelPath string, session []byte) (*liveTranscriptionConfig, error) {
	var update liveTranscriptionSessionUpdate
	if len(session) > 0 {
		if err := schemas.Unmarshal(session, &update); err != nil {
			return nil, fmt.Errorf("invalid session in session.update: %w", err)
		}
	}
	input := update.Audio.Input
	rate, err := liveInputRate("", input.Format)
	if err != nil {
		return nil, err
	}
	transcription, err := input.Transcription.config()
	if err != nil {
		return nil, err
	}
	detection := input.TurnDetection
	if detection.Value != nil {
		// A transcription session has no response for speech to interrupt.
		value := *detection.Value
		value.InterruptResponse = nil
		detection.Value = &value
	}
	setup := &GeminiLiveSetup{
		Model:                   cmp.Or(modelPath, "models/"+strings.TrimPrefix(model, "models/")),
		GenerationConfig:        &GeminiLiveGenerationConfig{ResponseModalities: []string{"TEXT"}},
		RealtimeInputConfig:     liveInputConfig(detection),
		InputAudioTranscription: transcription,
	}
	frame, err := providerUtils.MarshalSorted(&GeminiLiveClientMessage{Setup: setup})
	if err != nil {
		return nil, err
	}
	config := &liveTranscriptionConfig{
		frame:     frame,
		audioMime: fmt.Sprintf("%s;rate=%d", liveAudioFormat, rate),
		manualVAD: detection.Set && detection.Value == nil,
		input: liveTranscriptionSessionInput{
			Format:        liveSessionAudioFormat{Type: liveAudioFormat, Rate: rate},
			Transcription: input.Transcription,
		},
	}
	config.input.Transcription.Model = model
	if !config.manualVAD {
		config.input.TurnDetection = cmp.Or(detection.Value, &liveTurnDetection{Type: "server_vad"})
	}
	return config, nil
}

func newLiveTranscriptionTranslator(model, modelPath string) *liveTranscriptionTranslator {
	// The defaults name no setting that can fail.
	config, _ := newLiveTranscriptionConfig(model, modelPath, nil)
	return &liveTranscriptionTranslator{
		model:     model,
		modelPath: modelPath,
		config:    config,
		sessionID: "sess_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
	}
}

func (t *liveTranscriptionTranslator) id(prefix string) string {
	t.seq++
	return prefix + strconv.Itoa(t.seq)
}

func (t *liveTranscriptionTranslator) newEvent(eventType string) *liveTranscriptionEvent {
	return &liveTranscriptionEvent{Type: eventType, EventID: t.id("event_")}
}

func (t *liveTranscriptionTranslator) sessionObject() *liveTranscriptionSession {
	return &liveTranscriptionSession{
		ID:     t.sessionID,
		Object: "realtime.session",
		Type:   "transcription",
		Audio:  liveTranscriptionSessionAudio{Input: t.config.input},
	}
}

// Open announces the session before the client speaks. Nothing reaches Live until the client names the model or
// sends audio.
func (t *liveTranscriptionTranslator) Open() schemas.RealtimeTranslation {
	out := &liveOutput{}
	event := t.newEvent("session.created")
	event.Session = t.sessionObject()
	out.client(event)
	return out.RealtimeTranslation
}

// Close turns the reason Live closed with into an error event for the client.
func (t *liveTranscriptionTranslator) Close(code int, reason string) schemas.RealtimeTranslation {
	failure := liveCloseError(code, reason)
	if failure == nil {
		return schemas.RealtimeTranslation{}
	}
	out := &liveOutput{}
	event := t.newEvent("error")
	event.Error = failure
	out.client(event)
	return out.RealtimeTranslation
}

// ToProvider translates one client event. An error names what Live cannot do, and leaves the session as it was.
func (t *liveTranscriptionTranslator) ToProvider(event *schemas.BifrostRealtimeEvent) (schemas.RealtimeTranslation, error) {
	out := &liveOutput{}
	var err error
	switch event.Type {
	case schemas.RTEventSessionUpdate:
		err = t.sessionUpdate(out, event)
	case schemas.RTEventInputAudioAppend:
		err = t.audioAppend(out, event)
	case schemas.RTEventInputAudioCommit:
		err = t.audioCommit(out)
	case schemas.RTEventInputAudioClear:
		t.audioClear(out)
	default:
		err = fmt.Errorf("%s is not supported by a gemini live transcription session", event.Type)
	}
	if err == nil {
		err = out.err
	}
	if err != nil {
		return schemas.RealtimeTranslation{}, err
	}
	return out.RealtimeTranslation, nil
}

// sessionUpdate builds on the settings the client has sent. The first update that names the model starts the
// session. Live cannot change a session once started, so a later update may only repeat its settings, which clients
// that send them on every connect do, and is acknowledged.
func (t *liveTranscriptionTranslator) sessionUpdate(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	merged, err := providerUtils.MergeJSONObjects(t.session, []byte(providerUtils.GetJSONField(event.RawData, "session").Raw))
	if err != nil {
		return fmt.Errorf("invalid session in session.update: %w", err)
	}
	config, err := newLiveTranscriptionConfig(t.model, t.modelPath, merged)
	if err != nil {
		return err
	}
	if t.phase != liveAwaitingSetup && !bytes.Equal(config.frame, t.config.frame) {
		return errors.New("gemini live fixes a session's settings when it starts, so this session.update would change them; send the settings first or open a new session")
	}
	t.session, t.config = merged, config
	if t.phase == liveAwaitingSetup && providerUtils.GetJSONField(merged, "audio.input.transcription.model").String() != "" {
		t.start(out)
	}
	reply := t.newEvent("session.updated")
	reply.Session = t.sessionObject()
	out.client(reply)
	return nil
}

// start sends the setup frame with the settings the client has named so far.
func (t *liveTranscriptionTranslator) start(out *liveOutput) {
	t.phase = liveSettingUp
	out.Provider = append(out.Provider, t.config.frame)
}

// send routes up to two frames for Live as one step: all of them go or none does. They go straight through once the
// session is set up, and wait behind the setup until then; audio that comes before the model is named starts it.
func (t *liveTranscriptionTranslator) send(out *liveOutput, messages ...*GeminiLiveClientMessage) error {
	var frames [2]json.RawMessage
	size := 0
	for i, message := range messages {
		if frames[i] = out.marshal(message); frames[i] == nil {
			return nil // out.err says why, and ToProvider reports it
		}
		size += len(frames[i])
	}
	if t.phase != liveReady && t.queuedBytes+size > liveMaxQueuedBytes {
		return errors.New("the gemini live session did not start in time")
	}
	if t.phase == liveAwaitingSetup {
		t.start(out)
	}
	if t.phase == liveReady {
		out.Provider = append(out.Provider, frames[:len(messages)]...)
		return nil
	}
	t.queued = append(t.queued, frames[:len(messages)]...)
	t.queuedBytes += size
	return nil
}

// audioAppend sends the audio. When the client marks utterances, the first audio after a commit opens one with
// activityStart.
func (t *liveTranscriptionTranslator) audioAppend(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	data := providerUtils.GetJSONField(event.RawData, "audio").String()
	if data == "" && len(event.Audio) > 0 {
		data = base64.StdEncoding.EncodeToString(event.Audio)
	}
	if data == "" {
		return errors.New("audio must be set for input_audio_buffer.append")
	}
	audio := &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{Audio: &GeminiLiveBlob{Data: data, MimeType: t.config.audioMime}}}
	if !t.config.manualVAD || t.marking() {
		if err := t.send(out, audio); err != nil {
			return err
		}
		t.audioPending = true
		return nil
	}
	if len(t.utterances) >= liveMaxUtterances {
		return fmt.Errorf("gemini live has not finished transcribing the last %d utterances", liveMaxUtterances)
	}
	if err := t.send(out, &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{ActivityStart: &GeminiLiveActivity{}}}, audio); err != nil {
		return err
	}
	t.utterances = append(t.utterances, &liveUtterance{id: t.id("item_")})
	t.audioPending = true
	return nil
}

// marking reports whether the client has an utterance open: its activityStart is sent and the commit that ends it
// is not.
func (t *liveTranscriptionTranslator) marking() bool {
	return len(t.utterances) > 0 && !t.utterances[len(t.utterances)-1].committed
}

// audioCommit ends the audio sent since the last commit. When the client marks utterances, it ends the open one,
// which is committed at once, as OpenAI commits it; when Live detects them, it asks Live to finish the one it hears,
// which Live then ends as it would have.
func (t *liveTranscriptionTranslator) audioCommit(out *liveOutput) error {
	if !t.audioPending {
		return errors.New("the input audio buffer is empty")
	}
	if !t.config.manualVAD {
		if err := t.send(out, &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{AudioStreamEnd: true}}); err != nil {
			return err
		}
		t.audioPending = false
		return nil
	}
	if err := t.send(out, &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{ActivityEnd: &GeminiLiveActivity{}}}); err != nil {
		return err
	}
	t.audioPending = false
	t.commit(out, t.utterances[len(t.utterances)-1])
	return nil
}

// audioClear accepts a clear, which clients send on every interruption. Live keeps the audio it has been sent, so
// speech in it is still transcribed.
func (t *liveTranscriptionTranslator) audioClear(out *liveOutput) {
	t.audioPending = false
	out.client(t.newEvent("input_audio_buffer.cleared"))
}

// ToClient translates one Live frame into the OpenAI events it carries.
func (t *liveTranscriptionTranslator) ToClient(frame json.RawMessage) (schemas.RealtimeTranslation, error) {
	var message GeminiLiveServerMessage
	if err := schemas.Unmarshal(frame, &message); err != nil {
		return schemas.RealtimeTranslation{}, fmt.Errorf("invalid gemini live frame: %w", err)
	}
	out := &liveOutput{}
	if message.SetupComplete != nil {
		t.setupComplete(out)
	}
	activity := message.VoiceActivity
	if activity != nil && activity.Type == "ACTIVITY_START" {
		t.speechStarted(out, activity)
	}
	if content := message.ServerContent; content != nil {
		if content.InterimInputTranscription != nil {
			t.interimTranscript(out, content.InterimInputTranscription.Text)
		}
		if content.InputTranscription != nil {
			t.finalTranscript(content.InputTranscription.Text)
		}
	}
	if message.UsageMetadata != nil {
		if u := t.current(); u != nil {
			u.addUsage(message.UsageMetadata)
		}
	}
	if activity != nil && activity.Type == "ACTIVITY_END" {
		t.speechStopped(out, activity)
	}
	if out.err != nil {
		return schemas.RealtimeTranslation{}, out.err
	}
	return out.RealtimeTranslation, nil
}

func (t *liveTranscriptionTranslator) setupComplete(out *liveOutput) {
	if t.phase != liveSettingUp {
		return
	}
	t.phase = liveReady
	out.Provider = append(out.Provider, t.queued...)
	t.queued, t.queuedBytes = nil, 0
}

// current returns the utterance Live is transcribing, the oldest it has not ended. When Live detects speech, a
// transcript with no utterance open opens one; when the client marks utterances, it belongs to none and is dropped.
func (t *liveTranscriptionTranslator) current() *liveUtterance {
	if len(t.utterances) == 0 {
		if t.config.manualVAD {
			return nil
		}
		t.utterances = append(t.utterances, &liveUtterance{id: t.id("item_")})
	}
	return t.utterances[0]
}

// speechStarted opens the utterance Live detected. When the client marks utterances, Live only echoes the mark, and
// OpenAI reports no speech events.
func (t *liveTranscriptionTranslator) speechStarted(out *liveOutput, activity *GeminiLiveVoiceActivity) {
	if t.config.manualVAD {
		return
	}
	// An utterance Live has not ended by now never will be, so it ends with what it has.
	for len(t.utterances) > 0 {
		t.finish(out)
	}
	u := t.current()
	event := t.newEvent("input_audio_buffer.speech_started")
	event.ItemID, event.AudioStartMs = u.id, new(liveOffsetMs(activity.AudioOffset))
	out.client(event)
}

// speechStopped ends the oldest utterance. Live reports the end of each one after its final transcript; when the
// client marks utterances, it ends only the ones the client committed.
func (t *liveTranscriptionTranslator) speechStopped(out *liveOutput, activity *GeminiLiveVoiceActivity) {
	if t.config.manualVAD {
		if len(t.utterances) > 0 && t.utterances[0].committed {
			t.finish(out)
		}
		return
	}
	u := t.current()
	event := t.newEvent("input_audio_buffer.speech_stopped")
	event.ItemID, event.AudioEndMs = u.id, new(liveOffsetMs(activity.AudioOffset))
	out.client(event)
	t.finish(out)
}

// interimTranscript reports the utterance so far. Text the utterance has already shown adds nothing.
//
// The transcript field carries the whole text so far: the final text of the utterance's earlier segments, if any,
// then the interim text. The delta carries the words of it that are finished, the ones before its last space, that
// add to what the deltas have sent: Live revises the last word most, and a delta cannot be taken back. Text that
// revises words already sent adds nothing until it agrees with them again; the completed event carries the final text.
func (t *liveTranscriptionTranslator) interimTranscript(out *liveOutput, interim string) {
	u := t.current()
	if u == nil {
		return
	}
	text := liveJoinTranscript(u.final, strings.TrimSpace(interim))
	if text == "" || text == u.partial {
		return
	}
	u.partial = text
	delta := u.nextDelta(liveFinishedWords(text))
	event := t.newEvent(string(schemas.RTEventInputAudioTransDelta))
	event.ItemID, event.ContentIndex, event.Delta, event.Transcript = u.id, new(0), &delta, &text
	out.client(event)
}

// finalTranscript adds a final transcript to the utterance. In verbatim mode each one is a segment of the speech, so
// the utterance's text is all of them in order.
func (t *liveTranscriptionTranslator) finalTranscript(text string) {
	u := t.current()
	if u == nil {
		return
	}
	u.final = liveJoinTranscript(u.final, strings.TrimSpace(text))
	u.partial = u.final
}

// commit announces an utterance as committed, and as the conversation item its transcript belongs to.
func (t *liveTranscriptionTranslator) commit(out *liveOutput, u *liveUtterance) {
	u.committed = true
	committed := t.newEvent("input_audio_buffer.committed")
	committed.ItemID, committed.PreviousItemID = u.id, t.lastItem
	out.client(committed)
	t.lastItem = u.id
	added := t.newEvent(string(schemas.RTEventConversationItemAdded))
	added.Item = &liveItem{ID: u.id, Object: "realtime.item", Type: "message", Status: "completed", Role: "user", Content: []livePart{{Type: "input_audio"}}}
	out.client(added)
}

// finish ends the oldest utterance: committed, if it is not yet, then completed with its final transcript, after the
// deltas are brought up to it, and with the usage Live reported for it. Speech with no words completes empty.
func (t *liveTranscriptionTranslator) finish(out *liveOutput) {
	u := t.utterances[0]
	t.utterances = slices.Delete(t.utterances, 0, 1)
	if !u.committed {
		t.commit(out, u)
	}
	text := u.final
	if delta := u.nextDelta(text); delta != "" {
		flush := t.newEvent(string(schemas.RTEventInputAudioTransDelta))
		flush.ItemID, flush.ContentIndex, flush.Delta, flush.Transcript = u.id, new(0), &delta, &text
		out.client(flush)
	}
	completed := t.newEvent(string(schemas.RTEventInputAudioTransCompleted))
	completed.ItemID, completed.ContentIndex, completed.Transcript = u.id, new(0), &text
	if u.usage != nil {
		completed.Usage = &liveTranscriptionUsage{Type: "tokens", liveUsage: *u.usage}
	}
	out.client(completed)
	done := t.newEvent(string(schemas.RTEventConversationItemDone))
	done.Item = &liveItem{ID: u.id, Object: "realtime.item", Type: "message", Status: "completed", Role: "user", Content: []livePart{{Type: "input_audio", Transcript: &text}}}
	out.client(done)
}

// addUsage counts what Live reported for the utterance.
func (u *liveUtterance) addUsage(metadata *GeminiLiveUsageMetadata) {
	if u.usage == nil {
		u.usage = &liveUsage{}
	}
	u.usage.add(metadata)
}

// nextDelta returns what text adds to the deltas sent so far, or nothing when it does not extend them.
func (u *liveUtterance) nextDelta(text string) string {
	if !strings.HasPrefix(text, u.sent) {
		return ""
	}
	delta := text[len(u.sent):]
	u.sent = text
	return delta
}

// liveJoinTranscript appends a segment to a transcript.
func liveJoinTranscript(transcript, segment string) string {
	switch {
	case transcript == "":
		return segment
	case segment == "":
		return transcript
	}
	return transcript + " " + segment
}

// liveFinishedWords returns the text up to and including its last space.
func liveFinishedWords(text string) string {
	end := strings.LastIndexFunc(text, unicode.IsSpace)
	if end < 0 {
		return ""
	}
	_, size := utf8.DecodeRuneInString(text[end:])
	return text[:end+size]
}
