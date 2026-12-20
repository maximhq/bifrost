package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// liveMaxQueuedBytes bounds what the translator holds for the client: the frames waiting while the
// session starts, and the items waiting for response.create. Live answers setup in about a second, so
// this is minutes of audio; reaching it means the session is not coming up, or the client never asks.
const liveMaxQueuedBytes = 4 << 20

// liveHeldPartOverhead is what each part held for response.create is charged on
// top of its text: 64 bytes, about the memory a part and its slot take, so many
// tiny parts cannot pass liveMaxQueuedBytes.
const liveHeldPartOverhead = 64

// maxPendingParts bounds the parts (text parts, instructions and function
// outputs) held for response.create: 4096.
const maxPendingParts = 4096

const (
	liveEventItemTruncate = "conversation.item.truncate"
	liveEventItemRetrieve = "conversation.item.retrieve"
)

type livePhase int

const (
	liveAwaitingSetup livePhase = iota // nothing has been sent to Live yet
	liveSettingUp                      // the setup frame is out and setupComplete is awaited
	liveReady                          // frames go straight through
)

// liveTranslator is the RealtimeTranslator for one Gemini Live connection. The OpenAI Realtime client
// and Live differ in ways a per-event mapping cannot bridge:
//
//   - Live takes one setup frame, first, and cannot change it. The translator builds it from the first
//     session.update (or from defaults when the client speaks first) and holds later client frames
//     until setupComplete.
//   - A Live frame can carry audio, a transcript, the end of a turn and its usage together, and a
//     turn's usage arrives only on the frame that ends it. One frame becomes several OpenAI events.
//   - Live answers function calls only when all of a turn's outputs arrive in one frame, and it needs
//     the function name that an OpenAI function_call_output does not carry.
//
// The relay calls it one step at a time, so it holds no locks.
type liveTranslator struct {
	model     string
	modelPath string // how the setup names the model when it is not "models/<model>"
	config    *liveConfig
	phase     livePhase
	// fromUpdate is set when the setup came from a session.update, which is answered with session.updated.
	fromUpdate  bool
	queued      []json.RawMessage
	queuedBytes int
	sessionID   string
	seq         int
	session     json.RawMessage // the settings the client has sent so far, which each session.update builds on

	turns        []*Content          // client turns held until response.create
	outputs      []*FunctionResponse // function outputs held until response.create
	heldBytes    int                 // the size of the turns and outputs held, with each part's overhead
	heldParts    int                 // the parts of the turns and outputs held
	calls        map[string]string   // function call id to name, until the client answers it
	inputActive  bool                // with manual detection, activityStart is sent and activityEnd is not
	audioPending bool                // audio was sent and the model has not started answering it
	nextTextOnly *bool               // the next response's modality, when response.create overrides it

	userItem *liveUserItem
	response *liveResponseState
	usage    *liveUsage
	// afterToolCall is set when a response ended with its function calls. A turnComplete that follows at once belongs to it.
	afterToolCall bool
	// cancelledToolTurn is set when Live interrupted a tool call; the turnComplete that follows ends it as a cancelled response.
	cancelledToolTurn bool
}

// liveUserItem is the conversation item for one utterance the client spoke.
type liveUserItem struct {
	id         string
	transcript string
	stopped    bool // the utterance is committed
	sealed     bool // the model answered or the client spoke again, so no more of the transcript is expected
}

// liveResponseState is the response being built from Live's turn.
type liveResponseState struct {
	id          string
	textOnly    bool
	items       []liveItem
	message     *liveMessage
	nextIndex   int
	interrupted bool
}

// liveMessage is the assistant message item of a response while its content streams.
type liveMessage struct {
	id    string
	index int
	text  strings.Builder
	audio bool
}

func newLiveTranslator(model string) (*liveTranslator, error) {
	return newLiveTranslatorWithModelPath(model, "")
}

// newLiveTranslatorWithModelPath builds a translator whose setup names the model by modelPath, for a Live
// host that does not address models as the Gemini API's "models/<model>", such as Vertex AI.
func newLiveTranslatorWithModelPath(model, modelPath string) (*liveTranslator, error) {
	t := &liveTranslator{model: model, modelPath: modelPath, calls: map[string]string{}}
	config, err := t.newConfig(&liveSessionUpdate{})
	if err != nil {
		return nil, err
	}
	t.config = config
	t.sessionID = t.id("sess_")
	t.config.session.ID = t.sessionID
	return t, nil
}

// newConfig resolves a session.update into the setup this connection sends.
func (t *liveTranslator) newConfig(update *liveSessionUpdate) (*liveConfig, error) {
	config, err := newLiveConfig(t.model, update)
	if err == nil && t.modelPath != "" {
		config.setup.Model = t.modelPath
	}
	return config, err
}

func (t *liveTranslator) id(prefix string) string {
	t.seq++
	return prefix + strconv.Itoa(t.seq)
}

func (t *liveTranslator) newEvent(eventType string) *liveEvent {
	return &liveEvent{Type: eventType, EventID: t.id("event_")}
}

// Open announces the session before the client speaks. Nothing reaches Live yet: its setup waits for
// the client's first session.update or event.
func (t *liveTranslator) Open() schemas.RealtimeTranslation {
	out := &liveOutput{}
	event := t.newEvent("session.created")
	event.Session = &t.config.session
	out.client(event)
	// The event is plain data, so marshaling it cannot fail.
	return out.RealtimeTranslation
}

// Close turns the reason Live closed with into an error event for the client.
func (t *liveTranslator) Close(code int, reason string) schemas.RealtimeTranslation {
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

// ToProvider translates one client event. An error names what Live cannot do, and leaves the
// session as it was.
func (t *liveTranslator) ToProvider(event *schemas.BifrostRealtimeEvent) (schemas.RealtimeTranslation, error) {
	out := &liveOutput{}
	var err error
	switch event.Type {
	case schemas.RTEventSessionUpdate:
		err = t.sessionUpdate(out, event)
	case schemas.RTEventConversationItemCreate:
		err = t.itemCreate(out, event)
	case schemas.RTEventResponseCreate:
		err = t.responseCreate(out, event)
	case schemas.RTEventInputAudioAppend:
		err = t.audioAppend(out, event)
	case schemas.RTEventInputAudioCommit:
		err = t.audioCommit(out)
	case schemas.RTEventInputAudioClear:
		err = t.audioClear()
	case schemas.RTEventResponseCancel, liveEventItemTruncate:
		// Accepted and ignored: Live interrupts the model and drops unplayed audio when new input arrives.
	case schemas.RTEventConversationItemDelete, liveEventItemRetrieve:
		err = fmt.Errorf("%s is not supported by gemini live", event.Type)
	default:
		err = fmt.Errorf("unsupported event type %q", event.Type)
	}
	if err == nil {
		err = out.err
	}
	if err != nil {
		return schemas.RealtimeTranslation{}, err
	}
	return out.RealtimeTranslation, nil
}

// send routes up to two frames for Live as one step: all of them go or none does, so an event the queue
// refuses leaves the session as it was. The setup frame goes out the moment the client first speaks, and
// frames behind it wait for setupComplete.
func (t *liveTranslator) send(out *liveOutput, messages ...*GeminiLiveClientMessage) error {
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
	t.ensureSetup(out)
	if t.phase == liveReady {
		out.Provider = append(out.Provider, frames[:len(messages)]...)
		return nil
	}
	t.queued = append(t.queued, frames[:len(messages)]...)
	t.queuedBytes += size
	return nil
}

// ensureSetup starts the session from the current settings if the client has not configured one, so the
// setup handshake runs while the client is still building its first turn.
func (t *liveTranslator) ensureSetup(out *liveOutput) {
	if t.phase == liveAwaitingSetup {
		t.startSetup(out, false)
	}
}

func (t *liveTranslator) startSetup(out *liveOutput, fromUpdate bool) {
	frame := out.marshal(&GeminiLiveClientMessage{Setup: t.config.setup})
	if frame == nil {
		return
	}
	t.fromUpdate = fromUpdate
	t.phase = liveSettingUp
	out.Provider = append(out.Provider, frame)
}

// liveLateSettings are the settings a session.update can still change after the setup, on any Live model,
// because the translator keeps them itself: the text/audio choice and the input rate.
var liveLateSettings = []string{"output_modalities", "modalities", "input_audio_format", "audio.input.format"}

// liveLateContextSettings adds the settings a context update changes, which Gemini 3 and later accept.
var liveLateContextSettings = append(slices.Clone(liveLateSettings), "instructions", "tools", "tool_choice")

func (t *liveTranslator) sessionUpdate(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	// An update names only what it changes, so it is read on top of the settings sent before it.
	session, err := providerUtils.MergeJSONObjects(t.session, []byte(providerUtils.GetJSONField(event.RawData, "session").Raw))
	if err != nil {
		return fmt.Errorf("invalid session in session.update: %w", err)
	}
	if t.phase != liveAwaitingSetup {
		if session, err = t.settingsInEffect(session); err != nil {
			return err
		}
	}
	update, err := parseLiveSessionUpdate(session)
	if err != nil {
		return err
	}
	config, err := t.newConfig(update)
	if err != nil {
		return err
	}
	config.session.ID = t.sessionID
	if t.phase == liveAwaitingSetup {
		t.config, t.session = config, session
		t.startSetup(out, true)
		return nil
	}
	// Instructions and tools reach a running session as a context update, which waits behind the setup if it is still pending.
	if frame := liveContextUpdate(t.config.setup, config.setup); frame != nil {
		if err := t.send(out, frame); err != nil {
			return err
		}
		if out.err != nil {
			return out.err
		}
	}
	t.config, t.session = config, session
	reply := t.newEvent("session.updated")
	reply.Session = &t.config.session
	out.client(reply)
	return nil
}

// settingsInEffect narrows a session.update that comes after the setup to what a running session can take. Live fixes
// the rest with the setup, so those changes are ignored and the reply shows what is in effect. It returns the session as it stands.
func (t *liveTranslator) settingsInEffect(merged []byte) ([]byte, error) {
	settings := liveLateSettings
	if isGemini3Plus(t.model) {
		settings = liveLateContextSettings
	}
	effective := t.session
	if len(effective) == 0 {
		effective = []byte("{}")
	}
	for _, path := range settings {
		value := providerUtils.GetJSONField(merged, path)
		if !value.Exists() {
			continue
		}
		var err error
		if effective, err = providerUtils.SetRawJSONField(effective, path, []byte(value.Raw)); err != nil {
			return nil, fmt.Errorf("invalid %s in session.update: %w", path, err)
		}
	}
	return effective, nil
}

// liveContextUpdate is the frame that moves a running session from one setup's instructions and tools to another's, or nil when neither changed.
func liveContextUpdate(from, to *GeminiLiveSetup) *GeminiLiveClientMessage {
	var update GeminiLiveContextUpdate
	if !liveSameJSON(from.SystemInstruction, to.SystemInstruction) {
		update.SystemInstruction = to.SystemInstruction
		if update.SystemInstruction == nil {
			update.SystemInstruction = &Content{}
		}
	}
	if !liveSameJSON(from.Tools, to.Tools) {
		update.Tools = &GeminiLiveContextUpdateTools{Tools: append([]Tool{}, to.Tools...)}
	}
	if update.SystemInstruction == nil && update.Tools == nil {
		return nil
	}
	return &GeminiLiveClientMessage{ContextUpdate: &update}
}

// liveSameJSON reports whether two values mean the same JSON: the order of object keys does not matter and nothing differs from an empty list, because every needless context update costs the prefix cache.
func liveSameJSON(a, b any) bool {
	decode := func(value any) (any, bool) {
		raw, err := providerUtils.MarshalSorted(value)
		if err != nil {
			return nil, false
		}
		var decoded any
		if schemas.Unmarshal(raw, &decoded) != nil {
			return nil, false
		}
		if list, ok := decoded.([]any); ok && len(list) == 0 {
			return nil, true
		}
		return decoded, true
	}
	left, leftOK := decode(a)
	right, rightOK := decode(b)
	return leftOK && rightOK && reflect.DeepEqual(left, right)
}

func (t *liveTranslator) audioAppend(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	data := providerUtils.GetJSONField(event.RawData, "audio").String()
	if data == "" && len(event.Audio) > 0 {
		data = base64.StdEncoding.EncodeToString(event.Audio)
	}
	if data == "" {
		return errors.New("audio must be set for input_audio_buffer.append")
	}
	audio := &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{Audio: &GeminiLiveBlob{Data: data, MimeType: t.config.audioMime}}}
	if t.config.manualVAD && !t.inputActive {
		start := &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{ActivityStart: &GeminiLiveActivity{}}}
		if err := t.send(out, start, audio); err != nil {
			return err
		}
		t.inputActive = true
	} else if err := t.send(out, audio); err != nil {
		return err
	}
	t.audioPending = true
	return nil
}

func (t *liveTranslator) audioCommit(out *liveOutput) error {
	if !t.audioPending {
		return errors.New("the input audio buffer is empty")
	}
	if !t.config.manualVAD {
		return t.send(out, &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{AudioStreamEnd: true}})
	}
	return t.endActivity(out)
}

// endActivity closes the utterance the client marked with activityStart.
func (t *liveTranslator) endActivity(out *liveOutput) error {
	if !t.inputActive {
		return nil
	}
	if err := t.send(out, &GeminiLiveClientMessage{RealtimeInput: &GeminiLiveRealtimeInput{ActivityEnd: &GeminiLiveActivity{}}}); err != nil {
		return err
	}
	t.inputActive = false
	return nil
}

// audioClear accepts a clear that has nothing to discard, which clients send on every interruption. Audio
// already sent in an open utterance cannot be taken back from Live.
func (t *liveTranslator) audioClear() error {
	if t.inputActive {
		return errors.New("gemini live cannot discard audio it has already been sent; commit it, or open a new session")
	}
	return nil
}

// liveClientItem is a conversation item the client created, as a message or a function output.
type liveClientItem struct {
	ID      string      `json:"id"`
	Type    string      `json:"type"`
	Role    string      `json:"role"`
	Content liveContent `json:"content"`
	CallID  string      `json:"call_id"`
	Output  string      `json:"output"`
}

type liveContentPart struct {
	Type       string `json:"type"`
	Text       string `json:"text"`
	Transcript string `json:"transcript"`
}

// liveContent is an item's content, an array of parts or a plain string.
type liveContent []liveContentPart

func (c *liveContent) UnmarshalJSON(data []byte) error {
	var text string
	if schemas.Unmarshal(data, &text) == nil {
		*c = liveContent{{Type: "input_text", Text: text}}
		return nil
	}
	return schemas.Unmarshal(data, (*[]liveContentPart)(c))
}

func (t *liveTranslator) itemCreate(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	var item liveClientItem
	if err := schemas.Unmarshal([]byte(providerUtils.GetJSONField(event.RawData, "item").Raw), &item); err != nil {
		return fmt.Errorf("invalid item in conversation.item.create: %w", err)
	}
	echo, err := t.bufferItem(&item)
	if err != nil {
		return err
	}
	t.ensureSetup(out)
	added := t.newEvent("conversation.item.added")
	added.Item = echo
	out.client(added)
	done := t.newEvent("conversation.item.done")
	done.Item = echo
	out.client(done)
	return nil
}

// bufferItem holds a client item until response.create, because Live wants a turn's items together,
// and returns the item as the client should see it created.
func (t *liveTranslator) bufferItem(item *liveClientItem) (*liveItem, error) {
	echo := &liveItem{ID: item.ID, Object: "realtime.item", Type: item.Type, Status: "completed", Role: item.Role}
	if echo.ID == "" {
		echo.ID = t.id("item_")
	}
	switch item.Type {
	case "message":
		var role, partType string
		switch item.Role {
		case "user":
			role, partType = "user", "input_text"
		case "assistant":
			role, partType = "model", "output_text"
		default:
			return nil, fmt.Errorf("messages with role %q cannot be added to a gemini live session, set instructions with session.update", item.Role)
		}
		// The item is checked and charged before anything is built for it, so a
		// refused item allocates nothing and leaves the counters as they were.
		size, parts := 0, 0
		for _, part := range item.Content {
			switch part.Type {
			case "input_text", "output_text", "text":
				if part.Text == "" {
					continue
				}
				size += len(part.Text) + liveHeldPartOverhead
			case "input_audio", "output_audio":
				if part.Transcript == "" {
					return nil, errors.New("audio in a conversation item is not supported by gemini live, stream it with input_audio_buffer.append")
				}
				size += len(part.Transcript) + liveHeldPartOverhead
			default:
				return nil, fmt.Errorf("content of type %q is not supported by gemini live", part.Type)
			}
			parts++
		}
		if parts == 0 {
			return nil, errors.New("the message has no content gemini live can use")
		}
		if err := t.hold(size, parts); err != nil {
			return nil, err
		}
		turn := &Content{Role: role, Parts: make([]*Part, 0, parts)}
		echo.Content = make([]livePart, 0, parts)
		for _, part := range item.Content {
			text := part.Text
			if part.Type == "input_audio" || part.Type == "output_audio" {
				text = part.Transcript
			}
			if text == "" {
				continue
			}
			turn.Parts = append(turn.Parts, &Part{Text: text})
			echo.Content = append(echo.Content, livePart{Type: partType, Text: new(text)})
		}
		t.turns = append(t.turns, turn)
	case "function_call_output":
		if item.CallID == "" {
			return nil, errors.New("a function_call_output needs a call_id")
		}
		// Live needs the function's name, which only a call it made and nobody has answered still has.
		name, open := t.calls[item.CallID]
		if !open {
			return nil, fmt.Errorf("no open function call has call_id %q", item.CallID)
		}
		// The output is never shorter once shaped for Live (an object is kept as is, any
		// other value is wrapped and escaped), so it is refused on the least size its
		// shaped form can have before that copy is built; the exact size is charged once it is.
		if err := t.canHold(liveToolOutputMinSize(item.Output)+liveHeldPartOverhead, 1); err != nil {
			return nil, err
		}
		response, err := liveToolOutput(item.Output)
		if err != nil {
			return nil, err
		}
		if err := t.hold(len(response)+liveHeldPartOverhead, 1); err != nil {
			return nil, err
		}
		t.outputs = append(t.outputs, &FunctionResponse{ID: item.CallID, Name: name, Response: response})
		delete(t.calls, item.CallID)
		echo.CallID, echo.Output = item.CallID, item.Output
	default:
		return nil, fmt.Errorf("items of type %q are not supported by gemini live", item.Type)
	}
	return echo, nil
}

// canHold reports, without counting anything, whether an item of size bytes and
// parts parts fits the bounds on what is held for response.create.
func (t *liveTranslator) canHold(size, parts int) error {
	if t.heldBytes+size > liveMaxQueuedBytes || t.heldParts+parts > maxPendingParts {
		return errors.New("too many items are waiting for response.create; send it, or open a new session")
	}
	return nil
}

// hold counts an item kept until response.create, its size with each part's
// overhead and its parts, and refuses the one that would pass either bound. The
// counters change only when the item is accepted.
func (t *liveTranslator) hold(size, parts int) error {
	if err := t.canHold(size, parts); err != nil {
		return err
	}
	t.heldBytes += size
	t.heldParts += parts
	return nil
}

// liveToolOutputMinSize is the least size liveToolOutput's result can have,
// computed without building it: the output itself when it is a JSON object, else
// the {"output":"..."} wrapper with each quote, backslash and control character
// escaped as the JSON encoder does. It is never larger than the real size, so a
// refusal based on it is always right. O(len(output)), no allocation.
func liveToolOutputMinSize(output string) int {
	if gjson.Valid(output) && gjson.Parse(output).IsObject() {
		return len(output)
	}
	size := len(`{"output":""}`)
	for i := 0; i < len(output); i++ {
		switch c := output[i]; {
		case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t' || c == '\b' || c == '\f':
			size += 2
		case c < 0x20:
			size += 6
		default:
			size++
		}
	}
	return size
}

// liveToolOutput shapes a function's output as the JSON object Live requires.
func liveToolOutput(output string) (json.RawMessage, error) {
	if gjson.Valid(output) && gjson.Parse(output).IsObject() {
		return json.RawMessage(output), nil
	}
	wrapped, err := providerUtils.MarshalSorted(struct {
		Output string `json:"output"`
	}{output})
	return wrapped, err
}

// liveResponseCreate is the response object of a response.create event.
type liveResponseCreate struct {
	Instructions     string           `json:"instructions"`
	Modalities       []string         `json:"modalities"`
	OutputModalities []string         `json:"output_modalities"`
	Input            []liveClientItem `json:"input"`
}

func (t *liveTranslator) responseCreate(out *liveOutput, event *schemas.BifrostRealtimeEvent) error {
	var create liveResponseCreate
	if raw := event.ExtraParams["response"]; len(raw) > 0 {
		if err := schemas.Unmarshal(raw, &create); err != nil {
			return fmt.Errorf("invalid response in response.create: %w", err)
		}
	}
	// A refused request is refused whole: the items held before it stay held, and the calls it answered are
	// open to answer again.
	turnsHeld, outputsHeld, bytesHeld, partsHeld, textOnlyBefore := len(t.turns), len(t.outputs), t.heldBytes, t.heldParts, t.nextTextOnly
	refuse := func(err error) error {
		for _, output := range t.outputs[outputsHeld:] {
			t.calls[output.ID] = output.Name
		}
		// The dropped slots are cleared so the backing arrays keep no reference
		// to what the refused request added.
		clear(t.turns[turnsHeld:])
		clear(t.outputs[outputsHeld:])
		t.turns, t.outputs, t.heldBytes, t.heldParts, t.nextTextOnly = t.turns[:turnsHeld], t.outputs[:outputsHeld], bytesHeld, partsHeld, textOnlyBefore
		return err
	}
	for i := range create.Input {
		if _, err := t.bufferItem(&create.Input[i]); err != nil {
			return refuse(err)
		}
	}
	// Live cannot scope instructions to one response, so they ride along as a turn from the user.
	if strings.TrimSpace(create.Instructions) != "" {
		if err := t.hold(len(create.Instructions)+liveHeldPartOverhead, 1); err != nil {
			return refuse(err)
		}
		t.turns = append(t.turns, &Content{Role: "user", Parts: []*Part{{Text: create.Instructions}}})
	}
	if textOnly, ok := liveWantsTextOnly(create.OutputModalities, create.Modalities); ok {
		t.nextTextOnly = &textOnly
	}

	turns, outputs := t.turns, t.outputs
	var err error
	switch {
	case len(outputs) > 0:
		answer := &GeminiLiveClientMessage{ToolResponse: &GeminiLiveToolResponse{FunctionResponses: outputs}}
		if len(turns) > 0 {
			err = t.send(out, &GeminiLiveClientMessage{ClientContent: &GeminiLiveClientContent{Turns: turns}}, answer)
		} else {
			err = t.send(out, answer)
		}
	case len(turns) > 0:
		err = t.send(out, &GeminiLiveClientMessage{ClientContent: &GeminiLiveClientContent{Turns: turns, TurnComplete: true}})
	case t.inputActive:
		err = t.endActivity(out)
	case t.audioPending:
		// The audio already asked for an answer, and asking again would interrupt it.
	default:
		err = t.send(out, &GeminiLiveClientMessage{ClientContent: &GeminiLiveClientContent{TurnComplete: true}})
	}
	if err != nil {
		return refuse(err)
	}
	t.turns, t.outputs, t.heldBytes, t.heldParts = nil, nil, 0, 0
	return nil
}

// ToClient translates one Live frame into the OpenAI events it carries.
func (t *liveTranslator) ToClient(frame json.RawMessage) (schemas.RealtimeTranslation, error) {
	var message GeminiLiveServerMessage
	if err := schemas.Unmarshal(frame, &message); err != nil {
		return schemas.RealtimeTranslation{}, fmt.Errorf("invalid gemini live frame: %w", err)
	}
	out := &liveOutput{}
	if message.SetupComplete != nil {
		t.setupComplete(out)
	}
	// Usage rides on the frame that ends the turn, so it is taken in before the turn is finished.
	if message.UsageMetadata != nil {
		if t.usage == nil {
			t.usage = &liveUsage{}
		}
		t.usage.add(message.UsageMetadata)
	}
	if message.VoiceActivity != nil {
		t.voiceActivity(out, message.VoiceActivity)
	}
	if message.ServerContent != nil {
		t.serverContent(out, message.ServerContent)
	}
	if message.ToolCall != nil {
		t.toolCall(out, message.ToolCall)
	}
	if message.ToolCallCancellation != nil {
		for _, id := range message.ToolCallCancellation.IDs {
			delete(t.calls, id)
			// Live no longer expects an output held for the call.
			t.outputs = slices.DeleteFunc(t.outputs, func(output *FunctionResponse) bool {
				if output.ID != id {
					return false
				}
				t.heldBytes -= len(output.Response) + liveHeldPartOverhead
				t.heldParts--
				return true
			})
		}
	}
	if out.err != nil {
		return schemas.RealtimeTranslation{}, out.err
	}
	return out.RealtimeTranslation, nil
}

func (t *liveTranslator) setupComplete(out *liveOutput) {
	if t.phase != liveSettingUp {
		return
	}
	t.phase = liveReady
	out.Provider = append(out.Provider, t.queued...)
	t.queued, t.queuedBytes = nil, 0
	if t.fromUpdate {
		event := t.newEvent("session.updated")
		event.Session = &t.config.session
		out.client(event)
	}
}

func (t *liveTranslator) serverContent(out *liveOutput, content *GeminiLiveServerContent) {
	if content.Interrupted && t.response != nil {
		t.response.interrupted = true
		t.closeMessage(out, "incomplete")
	}
	if content.Interrupted && t.response == nil {
		// An interrupted tool call is not answered; its turnComplete reports the cancelled turn's own usage.
		if t.afterToolCall {
			t.cancelledToolTurn = true
		}
		t.afterToolCall = false
	}
	if content.InputTranscription != nil {
		t.inputTranscript(out, content.InputTranscription.Text)
	}
	if content.ModelTurn != nil {
		for _, part := range content.ModelTurn.Parts {
			switch {
			case part.Thought:
			case part.InlineData != nil && strings.HasPrefix(part.InlineData.MimeType, "audio/"):
				t.appendAudio(out, part.InlineData.Data)
			case part.Text != "":
				t.appendText(out, part.Text)
			}
		}
	}
	if content.OutputTranscription != nil && content.OutputTranscription.Text != "" {
		t.appendText(out, content.OutputTranscription.Text)
	}
	if content.GenerationComplete {
		t.closeMessage(out, "completed")
	}
	// An extended-thinking model ends a turn with IN_PROGRESS when it will keep talking, and with IDLE
	// when it is done. The response stays open across the first.
	if content.TurnComplete && content.InteractionStatus != "IN_PROGRESS" {
		if t.afterToolCall && t.response == nil {
			// The function-call response ended with its calls. This turnComplete only reports its usage, which
			// stays in t.usage and is counted with the answer's.
			t.afterToolCall = false
		} else {
			if t.cancelledToolTurn && t.response == nil {
				t.ensureResponse(out).interrupted = true
			}
			t.finishResponse(out)
		}
	}
}

// ensureResponse opens the response the next output belongs to.
func (t *liveTranslator) ensureResponse(out *liveOutput) *liveResponseState {
	if t.response != nil {
		return t.response
	}
	t.sealUserItem(out)
	textOnly := t.config.textOnly
	if t.nextTextOnly != nil {
		textOnly, t.nextTextOnly = *t.nextTextOnly, nil
	}
	t.response = &liveResponseState{id: t.id("resp_"), textOnly: textOnly, items: []liveItem{}}
	t.audioPending, t.afterToolCall, t.cancelledToolTurn = false, false, false
	event := t.newEvent("response.created")
	event.Response = &liveResponse{ID: t.response.id, Object: "realtime.response", Status: "in_progress", Output: []liveItem{}}
	out.client(event)
	return t.response
}

// openMessage returns the assistant message the response is currently writing, starting one if needed.
func (t *liveTranslator) openMessage(out *liveOutput) (*liveResponseState, *liveMessage) {
	r := t.ensureResponse(out)
	if r.message != nil {
		return r, r.message
	}
	r.message = &liveMessage{id: t.id("item_"), index: r.nextIndex}
	r.nextIndex++
	item := &liveItem{ID: r.message.id, Object: "realtime.item", Type: "message", Status: "in_progress", Role: "assistant"}
	added := t.newEvent("response.output_item.added")
	added.ResponseID, added.OutputIndex, added.Item = r.id, new(r.message.index), item
	out.client(added)
	conversation := t.newEvent("conversation.item.added")
	conversation.Item = item
	out.client(conversation)

	part := &livePart{Type: "output_audio", Transcript: new("")}
	if r.textOnly {
		part = &livePart{Type: "output_text", Text: new("")}
	}
	partAdded := t.newEvent("response.content_part.added")
	partAdded.ResponseID, partAdded.ItemID, partAdded.OutputIndex, partAdded.ContentIndex, partAdded.Part = r.id, r.message.id, new(r.message.index), new(0), part
	out.client(partAdded)
	return r, r.message
}

func (t *liveTranslator) delta(r *liveResponseState, m *liveMessage, eventType, delta string) *liveEvent {
	event := t.newEvent(eventType)
	event.ResponseID, event.ItemID, event.OutputIndex, event.ContentIndex, event.Delta = r.id, m.id, new(m.index), new(0), &delta
	return event
}

func (t *liveTranslator) appendAudio(out *liveOutput, data string) {
	r, m := t.openMessage(out)
	if r.textOnly || data == "" {
		return
	}
	m.audio = true
	out.client(t.delta(r, m, "response.output_audio.delta", data))
}

// appendText adds to the message text, which for Live is the transcript of the audio it speaks.
func (t *liveTranslator) appendText(out *liveOutput, text string) {
	r, m := t.openMessage(out)
	m.text.WriteString(text)
	eventType := "response.output_audio_transcript.delta"
	if r.textOnly {
		eventType = "response.output_text.delta"
	}
	out.client(t.delta(r, m, eventType, text))
}

// closeMessage finishes the open assistant message, if any, with the given item status.
func (t *liveTranslator) closeMessage(out *liveOutput, status string) {
	r := t.response
	if r == nil || r.message == nil {
		return
	}
	m := r.message
	r.message = nil
	text := m.text.String()
	base := func(eventType string) *liveEvent {
		event := t.newEvent(eventType)
		event.ResponseID, event.ItemID, event.OutputIndex, event.ContentIndex = r.id, m.id, new(m.index), new(0)
		return event
	}

	part := livePart{Type: "output_audio", Transcript: &text}
	if r.textOnly {
		part = livePart{Type: "output_text", Text: &text}
		done := base("response.output_text.done")
		done.Text = &text
		out.client(done)
	} else {
		if m.audio {
			out.client(base("response.output_audio.done"))
		}
		done := base("response.output_audio_transcript.done")
		done.Transcript = &text
		out.client(done)
	}
	partDone := base("response.content_part.done")
	partDone.Part = &part
	out.client(partDone)

	item := liveItem{ID: m.id, Object: "realtime.item", Type: "message", Status: status, Role: "assistant", Content: []livePart{part}}
	r.items = append(r.items, item)
	itemDone := t.newEvent("response.output_item.done")
	itemDone.ResponseID, itemDone.OutputIndex, itemDone.Item = r.id, new(m.index), &item
	out.client(itemDone)
	conversationDone := t.newEvent("conversation.item.done")
	conversationDone.Item = &item
	out.client(conversationDone)
}

// finishResponse ends the response with the usage Live reported for it. A turn that produced no
// output still gets a response, so its usage reaches the turn log.
func (t *liveTranslator) finishResponse(out *liveOutput) {
	r := t.ensureResponse(out)
	status, itemStatus, details := "completed", "completed", (*liveStatusDetails)(nil)
	if r.interrupted {
		status, itemStatus, details = "cancelled", "incomplete", &liveStatusDetails{Type: "cancelled", Reason: "turn_detected"}
	}
	t.closeMessage(out, itemStatus)
	done := t.newEvent("response.done")
	done.Response = &liveResponse{ID: r.id, Object: "realtime.response", Status: status, StatusDetails: details, Output: r.items, Usage: t.usage}
	out.client(done)
	t.response, t.usage = nil, nil
	t.sealUserItem(out)
}

// toolCall turns Live's function calls into function_call items, which the client answers.
func (t *liveTranslator) toolCall(out *liveOutput, call *GeminiLiveToolCall) {
	t.closeMessage(out, "completed")
	r := t.ensureResponse(out)
	for _, function := range call.FunctionCalls {
		arguments := liveCompactJSON(function.Args)
		index := r.nextIndex
		r.nextIndex++
		t.calls[function.ID] = function.Name

		pending := &liveItem{ID: t.id("item_"), Object: "realtime.item", Type: "function_call", Status: "in_progress", Name: function.Name, CallID: function.ID}
		added := t.newEvent("response.output_item.added")
		added.ResponseID, added.OutputIndex, added.Item = r.id, new(index), pending
		out.client(added)
		conversationAdded := t.newEvent("conversation.item.added")
		conversationAdded.Item = pending
		out.client(conversationAdded)

		for _, eventType := range []string{"response.function_call_arguments.delta", "response.function_call_arguments.done"} {
			event := t.newEvent(eventType)
			event.ResponseID, event.ItemID, event.OutputIndex, event.CallID = r.id, pending.ID, new(index), function.ID
			if strings.HasSuffix(eventType, ".delta") {
				event.Delta = &arguments
			} else {
				event.Arguments, event.Name = &arguments, function.Name
			}
			out.client(event)
		}

		item := *pending
		item.Status, item.Arguments = "completed", arguments
		r.items = append(r.items, item)
		done := t.newEvent("response.output_item.done")
		done.ResponseID, done.OutputIndex, done.Item = r.id, new(index), &item
		out.client(done)
		conversationDone := t.newEvent("conversation.item.done")
		conversationDone.Item = &item
		out.client(conversationDone)
	}
	// Live waits for the outputs, and some models send no turnComplete until they arrive, so the response ends with
	// its calls: a client answers a function call after response.done.
	t.finishResponse(out)
	t.afterToolCall = true
}

// voiceActivity reports the speech Live heard as the events a server-side detector would send.
func (t *liveTranslator) voiceActivity(out *liveOutput, activity *GeminiLiveVoiceActivity) {
	offset := liveOffsetMs(activity.AudioOffset)
	switch activity.Type {
	case "ACTIVITY_START":
		t.sealUserItem(out)
		if t.userItem != nil && t.userItem.stopped {
			// The speech before this is over, and no transcript for it came.
			t.finishUserItem(out)
		}
		t.userItem = &liveUserItem{id: t.id("item_")}
		event := t.newEvent("input_audio_buffer.speech_started")
		event.ItemID, event.AudioStartMs = t.userItem.id, &offset
		out.client(event)
	case "ACTIVITY_END":
		if t.userItem == nil {
			t.userItem = &liveUserItem{id: t.id("item_")}
		}
		stopped := t.newEvent("input_audio_buffer.speech_stopped")
		stopped.ItemID, stopped.AudioEndMs = t.userItem.id, &offset
		out.client(stopped)
		t.commitUserItem(out)
	}
}

// commitUserItem announces the utterance as committed and as a conversation item, then finishes it if
// there is no transcript to wait for.
func (t *liveTranslator) commitUserItem(out *liveOutput) {
	u := t.userItem
	u.stopped = true
	committed := t.newEvent("input_audio_buffer.committed")
	committed.ItemID = u.id
	out.client(committed)
	added := t.newEvent("conversation.item.added")
	added.Item = &liveItem{ID: u.id, Object: "realtime.item", Type: "message", Status: "completed", Role: "user", Content: []livePart{{Type: "input_audio"}}}
	out.client(added)

	if u.transcript != "" || t.config.setup.InputAudioTranscription == nil {
		t.finishUserItem(out)
	}
}

func (t *liveTranslator) inputTranscript(out *liveOutput, text string) {
	if text == "" {
		return
	}
	if t.userItem == nil {
		if t.config.setup.InputAudioTranscription == nil {
			return // not asked for, and no utterance is open to attach it to
		}
		t.userItem = &liveUserItem{id: t.id("item_")}
		t.commitUserItem(out)
	}
	t.userItem.transcript += text
	if t.userItem.sealed {
		t.finishUserItem(out)
	}
}

// sealUserItem marks the points after which no more of an utterance's transcript is expected: the model
// starts answering, the turn ends, or the client speaks again. Live sends a transcript in segments and
// never says which is the last, so the item stays open to them until then.
func (t *liveTranslator) sealUserItem(out *liveOutput) {
	u := t.userItem
	if u == nil || !u.stopped {
		return
	}
	u.sealed = true
	if u.transcript != "" {
		t.finishUserItem(out)
	}
}

// finishUserItem completes the utterance's conversation item, with its transcript when there is one.
func (t *liveTranslator) finishUserItem(out *liveOutput) {
	u := t.userItem
	t.userItem = nil
	content := livePart{Type: "input_audio"}
	if u.transcript != "" {
		completed := t.newEvent("conversation.item.input_audio_transcription.completed")
		completed.ItemID, completed.ContentIndex, completed.Transcript = u.id, new(0), &u.transcript
		out.client(completed)
		content.Transcript = &u.transcript
	}
	done := t.newEvent("conversation.item.done")
	done.Item = &liveItem{ID: u.id, Object: "realtime.item", Type: "message", Status: "completed", Role: "user", Content: []livePart{content}}
	out.client(done)
}

// liveOffsetMs converts a protobuf duration such as "1.366125s" to milliseconds.
func liveOffsetMs(duration string) int {
	seconds, err := strconv.ParseFloat(strings.TrimSuffix(duration, "s"), 64)
	if err != nil {
		return 0
	}
	return int(seconds * 1000)
}

// liveCompactJSON returns function arguments as compact JSON, the way OpenAI sends them. Live
// pretty-prints them.
func liveCompactJSON(arguments json.RawMessage) string {
	if len(arguments) == 0 {
		return "{}"
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, arguments); err != nil {
		return string(arguments)
	}
	return compact.String()
}
