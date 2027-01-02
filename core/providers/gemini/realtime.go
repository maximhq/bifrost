package gemini

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"unsafe"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

var _ schemas.RealtimeNativeProvider = (*GeminiProvider)(nil)

// liveEndpointPath is the Live API (BidiGenerateContent) WebSocket endpoint under the API host.
const liveEndpointPath = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// SupportsRealtimeAPI reports that Gemini serves the Live API.
func (provider *GeminiProvider) SupportsRealtimeAPI() bool {
	return true
}

// RealtimeWebSocketURL returns the Live API endpoint. The model is not part of the URL: Live learns it
// from the setup frame.
func (provider *GeminiProvider) RealtimeWebSocketURL(_ *schemas.BifrostContext, _ schemas.Key, model, intent string) (string, *schemas.BifrostError) {
	if bifrostErr := providerUtils.CheckOperationAllowed(schemas.Gemini, provider.customProviderConfig, schemas.RealtimeRequest); bifrostErr != nil {
		return "", bifrostErr
	}
	if bifrostErr := CheckLiveSessionIntent(model, intent); bifrostErr != nil {
		return "", bifrostErr
	}
	endpoint, err := url.Parse(provider.networkConfig.BaseURL)
	if err != nil {
		return "", providerUtils.NewBifrostOperationError("invalid gemini base url", err)
	}
	switch endpoint.Scheme {
	case "https":
		endpoint.Scheme = "wss"
	case "http":
		endpoint.Scheme = "ws"
	}
	endpoint.Path = strings.TrimSuffix(endpoint.Path, "/v1beta") + liveEndpointPath
	endpoint.RawQuery = ""
	return endpoint.String(), nil
}

// RealtimeHeaders authenticates the WebSocket handshake with the API key header, as the other Gemini
// endpoints do, so the key never appears in the URL.
func (provider *GeminiProvider) RealtimeHeaders(_ *schemas.BifrostContext, key schemas.Key) (map[string]string, *schemas.BifrostError) {
	headers := make(map[string]string, len(provider.networkConfig.ExtraHeaders)+1)
	for name, value := range provider.networkConfig.ExtraHeaders {
		headers[name] = value.GetValue()
	}
	if apiKey := key.Value.GetValue(); apiKey != "" {
		headers["x-goog-api-key"] = apiKey
	}
	return headers, nil
}

// SupportsRealtimeWebRTC reports that Live has no WebRTC signaling.
func (provider *GeminiProvider) SupportsRealtimeWebRTC() bool {
	return false
}

// ExchangeRealtimeWebRTCSDP is not supported by Live.
func (provider *GeminiProvider) ExchangeRealtimeWebRTCSDP(_ *schemas.BifrostContext, _ schemas.Key, _ string, _ string, _ json.RawMessage) (string, *schemas.BifrostError) {
	return "", providerUtils.NewUnsupportedOperationError(schemas.RealtimeRequest, provider.GetProviderKey())
}

// NewRealtimeTranslator returns the per-connection translator between the OpenAI Realtime protocol
// the client speaks and Live's frames: a transcription session's on a model that only transcribes, and
// a conversation's on any other.
func (provider *GeminiProvider) NewRealtimeTranslator(_ *schemas.BifrostContext, _ schemas.Key, model string) (schemas.RealtimeTranslator, *schemas.BifrostError) {
	if strings.TrimSpace(model) == "" {
		return nil, providerUtils.NewBifrostOperationError("model is required for a gemini live session", nil)
	}
	if isLiveTranscriptionModel(model) {
		return newLiveTranscriptionTranslator(model, ""), nil
	}
	translator, err := newLiveTranslator(model)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create the gemini live translator", err)
	}
	return translator, nil
}

// NewLiveTranslatorForModelPath returns the per-connection translator for a Live host that names models by
// a resource path, such as Vertex AI's projects/<project>/locations/<location>/publishers/google/models/<model>.
// model is the short name the client sees, and modelPath is what the setup frame carries.
func NewLiveTranslatorForModelPath(model, modelPath string) (schemas.RealtimeTranslator, error) {
	if strings.TrimSpace(model) == "" || strings.TrimSpace(modelPath) == "" {
		return nil, errors.New("a live session needs a model and the path that names it")
	}
	if isLiveTranscriptionModel(model) {
		return newLiveTranscriptionTranslator(model, modelPath), nil
	}
	translator, err := newLiveTranslatorWithModelPath(model, modelPath)
	if err != nil {
		return nil, err
	}
	return translator, nil
}

// isLiveTranscriptionModel reports whether a Live model only transcribes, such as gemini-transcribe-live-1 and
// gemini-3.5-transcribe-live: it takes speech and answers with nothing but its transcript.
func isLiveTranscriptionModel(model string) bool {
	return strings.Contains(model, "transcribe-live")
}

// LiveSessionIntent returns the intent a Live session on model runs with: transcription on a model that only
// transcribes, and none on a conversational model.
func LiveSessionIntent(model string) string {
	if isLiveTranscriptionModel(model) {
		return "transcription"
	}
	return ""
}

// CheckLiveSessionIntent refuses a session whose intent its model cannot serve: a transcription session needs a
// model that only transcribes, and such a model serves nothing else.
func CheckLiveSessionIntent(model, intent string) *schemas.BifrostError {
	switch {
	case intent == "transcription" && !isLiveTranscriptionModel(model):
		return providerUtils.NewBifrostBadRequestError(model + " does not transcribe a realtime session on its own; use a transcription model such as gemini-transcribe-live-1")
	case intent != "transcription" && isLiveTranscriptionModel(model):
		return providerUtils.NewBifrostBadRequestError(model + " is a transcription model; open the session with intent=transcription")
	}
	return nil
}

// The methods below serve a client that speaks Live itself, such as the Google GenAI SDK on /genai.
// Its frames are relayed as they are; these methods only tell the turn pipeline what each frame
// means and read a turn's usage off the frame that ends it. A client that speaks OpenAI Realtime is
// served by the translator and never reaches them.

// LiveSetupModel returns the model a client's setup frame asks for, which Live carries in that first
// frame rather than the URL. A Gemini client writes it as "models/<name>" and a Vertex AI client as a
// resource path, "projects/<p>/locations/<l>/publishers/<pub>/models/<name>", whose project and location
// are the client's own; Bifrost addresses it as "<name>", optionally behind a "<provider>/" prefix.
func LiveSetupModel(frame []byte) (string, error) {
	if !providerUtils.JSONFieldExists(frame, "setup") {
		return "", errors.New("the first message of a gemini live session must be a setup message")
	}
	model := strings.TrimSpace(providerUtils.GetJSONField(frame, "setup.model").String())
	if i := strings.LastIndex(model, "/models/"); i >= 0 {
		model = model[i+len("/models/"):]
	} else {
		model = strings.TrimPrefix(model, "models/")
	}
	if model == "" {
		return "", errors.New("setup.model is required")
	}
	return model, nil
}

// LiveSetupWithModelPath returns the client's setup frame addressed to the model Bifrost resolved, which
// differs from the client's when a key aliases it or the client named a provider. modelPath is what the
// host names models by: "models/<name>" on the Gemini API, a resource path on Vertex AI.
func LiveSetupWithModelPath(frame []byte, modelPath string) ([]byte, error) {
	return providerUtils.SetJSONField(frame, "setup.model", modelPath)
}

// NativeRealtimeSetup addresses a Live client's setup frame to the model Bifrost resolved.
func (provider *GeminiProvider) NativeRealtimeSetup(_ *schemas.BifrostContext, _ schemas.Key, setup []byte, model string) ([]byte, *schemas.BifrostError) {
	rewritten, err := LiveSetupWithModelPath(setup, "models/"+model)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError("invalid setup message: " + err.Error())
	}
	return rewritten, nil
}

// NativeRealtimeIntent returns the intent a Live client's session on model runs with.
func (provider *GeminiProvider) NativeRealtimeIntent(model string) string {
	return LiveSessionIntent(model)
}

// ToBifrostRealtimeEvent classifies one Live frame, from the client or from Live, as the event the
// turn pipeline understands. The frame stays the event's RawData, which is what gets relayed, so no
// frame is ever rewritten and an unrecognised one is simply relayed.
func (provider *GeminiProvider) ToBifrostRealtimeEvent(frame json.RawMessage) (*schemas.BifrostRealtimeEvent, error) {
	return liveFrameEvent(frame), nil
}

// ToProviderRealtimeEvent returns the client's frame as it came in.
func (provider *GeminiProvider) ToProviderRealtimeEvent(event *schemas.BifrostRealtimeEvent) (json.RawMessage, error) {
	if len(event.RawData) == 0 {
		return nil, errors.New("a gemini live frame is relayed as it came in, and this event has none")
	}
	return event.RawData, nil
}

// ShouldStartRealtimeTurn reports whether the event opens a turn: the client submitting input for the
// model to answer, or the model starting to answer input it detected itself. A model that only transcribes
// answers nothing, so its transcript of an utterance opens the turn: the first interim one, or the final one
// when no interim came. Only those models send interim transcripts, and usage with a final one.
func (provider *GeminiProvider) ShouldStartRealtimeTurn(event *schemas.BifrostRealtimeEvent) bool {
	switch event.Type {
	case schemas.RTEventResponseCreate, schemas.RTEventResponseAudioDelta, schemas.RTEventResponseTextDelta,
		schemas.RTEventResponseAudioTransDelta, schemas.RTEventResponseOutputItemDone, schemas.RTEventInputAudioTransDelta:
		return true
	case schemas.RTEventInputAudioTransCompleted:
		return providerUtils.JSONFieldExists(event.RawData, "usageMetadata")
	}
	return false
}

// RealtimeTurnFinalEvent is the event a frame with turnComplete becomes.
func (provider *GeminiProvider) RealtimeTurnFinalEvent() schemas.RealtimeEventType {
	return schemas.RTEventResponseDone
}

func (provider *GeminiProvider) RealtimeWebRTCDataChannelLabel() string {
	return ""
}

func (provider *GeminiProvider) RealtimeWebSocketSubprotocol() string {
	return ""
}

func (provider *GeminiProvider) ShouldForwardRealtimeEvent(*schemas.BifrostRealtimeEvent) bool {
	return true
}

// ShouldAccumulateRealtimeOutput collects the text the model speaks or writes for the turn's log. The
// frame that ends a turn can carry the last of it.
func (provider *GeminiProvider) ShouldAccumulateRealtimeOutput(eventType schemas.RealtimeEventType) bool {
	switch eventType {
	case schemas.RTEventResponseTextDelta, schemas.RTEventResponseAudioTransDelta, schemas.RTEventResponseDone:
		return true
	}
	return false
}

// ExtractRealtimeTurnUsage reads the turn's usage off the frame that ended it, counted the way the
// OpenAI-protocol route counts it.
func (provider *GeminiProvider) ExtractRealtimeTurnUsage(terminalFrame []byte) *schemas.BifrostLLMUsage {
	raw := providerUtils.GetJSONField(terminalFrame, "usageMetadata").Raw
	if raw == "" {
		return nil
	}
	var metadata GeminiLiveUsageMetadata
	if schemas.Unmarshal([]byte(raw), &metadata) != nil {
		return nil
	}
	var usage liveUsage
	usage.add(&metadata)
	return usage.bifrost()
}

// ExtractRealtimeInterimUsage reads the usage of a generation that did not end its turn. The frame's event
// carries it, because the relay adds it to the turn's total when the turn ends.
func (provider *GeminiProvider) ExtractRealtimeInterimUsage(event *schemas.BifrostRealtimeEvent) *schemas.BifrostLLMUsage {
	raw := event.ExtraParams["usageMetadata"]
	if len(raw) == 0 {
		return nil
	}
	var metadata GeminiLiveUsageMetadata
	if schemas.Unmarshal(raw, &metadata) != nil {
		return nil
	}
	var usage liveUsage
	usage.add(&metadata)
	return usage.bifrost()
}

// ExtractRealtimeTurnOutput leaves the turn's output to the text collected from its frames.
func (provider *GeminiProvider) ExtractRealtimeTurnOutput([]byte) *schemas.ChatMessage {
	return nil
}

// liveFrame is what one pass over a Live frame finds in it.
type liveFrame struct {
	turnComplete bool // from Live
	inProgress   bool // the model has more to say after this turnComplete
	interim      bool // turnComplete ended a generation, not the turn
	usage        string
	toolCall     bool
	modelTurn    bool // the frame carries the model's parts
	audio        bool
	outputText   string // text parts, in a text-only session
	outputSpeech string // the transcript of the audio the model speaks
	inputSpeech  string // the transcript of the audio the user spoke
	inputFinal   bool   // the frame carries the user's transcript, which may have no words
	inputInterim bool   // the frame carries the user's transcript so far, which a later frame finalizes

	audioIn     bool // from the client
	audioEnd    bool
	submitsTurn bool   // the client asks for an answer
	inputText   string // the client's text, kept for the turn's log
	holdsText   bool   // the client's text waits for a later turn
}

// liveFrameEvent classifies a frame by walking it once and copying nothing but the text it extracts,
// because a voice session streams audio frames continuously in both directions.
func liveFrameEvent(frame []byte) *schemas.BifrostRealtimeEvent {
	text := unsafe.String(unsafe.SliceData(frame), len(frame))
	var f liveFrame
	gjson.Parse(text).ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "serverContent":
			f.readServerContent(value)
		case "toolCall":
			f.toolCall = true
		case "usageMetadata":
			f.usage = value.Raw
		case "realtimeInput", "realtime_input":
			f.readRealtimeInput(value)
		case "clientContent", "client_content":
			f.readClientContent(value)
		case "toolResponse", "tool_response":
			f.submitsTurn = true
		}
		return true
	})
	if f.turnComplete && f.inProgress {
		f.turnComplete, f.interim = false, true
	}
	if f.modelTurn {
		// Looked up by path, which stops at the audio's MIME type instead of reading the audio itself.
		if gjson.Get(text, "serverContent.modelTurn.parts.0.inlineData.mimeType").Exists() {
			f.audio = true
		} else {
			gjson.Get(text, "serverContent.modelTurn.parts").ForEach(func(_, part gjson.Result) bool {
				if answer := part.Get("text"); answer.Exists() && !part.Get("thought").Bool() {
					f.outputText += answer.String()
				}
				return true
			})
		}
	}

	event := &schemas.BifrostRealtimeEvent{RawData: frame}
	if f.outputText != "" || f.outputSpeech != "" {
		event.Delta = &schemas.RealtimeDelta{Text: f.outputText, Transcript: f.outputSpeech}
	}
	switch {
	case f.turnComplete:
		event.Type = schemas.RTEventResponseDone
	case f.toolCall:
		event.Type = schemas.RTEventResponseOutputItemDone
	case f.outputText != "":
		event.Type = schemas.RTEventResponseTextDelta
	case f.outputSpeech != "":
		event.Type = schemas.RTEventResponseAudioTransDelta
	case f.audio:
		event.Type = schemas.RTEventResponseAudioDelta
	case f.inputSpeech != "" || (f.inputFinal && f.usage != ""):
		// A final transcript with usage is a transcription model's, and ends its utterance even when it has no words.
		event.Type = schemas.RTEventInputAudioTransCompleted
		transcript, _ := providerUtils.MarshalSorted(f.inputSpeech)
		event.ExtraParams = map[string]json.RawMessage{"transcript": transcript}
	case f.inputInterim:
		event.Type = schemas.RTEventInputAudioTransDelta
	case f.submitsTurn:
		event.Type = schemas.RTEventResponseCreate
		if f.inputText != "" {
			event.ExtraParams = map[string]json.RawMessage{"response": liveResponseInput(f.inputText)}
		}
	case f.holdsText:
		event.Type = schemas.RTEventConversationItemCreate
		content, _ := providerUtils.MarshalSorted(liveInputMessageFor(f.inputText).Content)
		event.Item = &schemas.RealtimeItem{Type: "message", Role: "user", Content: content}
	case f.audioIn:
		event.Type = schemas.RTEventInputAudioAppend
	case f.audioEnd:
		event.Type = schemas.RTEventInputAudioCommit
	}
	if f.interim && f.usage != "" {
		if event.ExtraParams == nil {
			event.ExtraParams = make(map[string]json.RawMessage, 1)
		}
		event.ExtraParams["usageMetadata"] = json.RawMessage(f.usage)
	}
	return event
}

func (f *liveFrame) readServerContent(content gjson.Result) {
	content.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "turnComplete":
			f.turnComplete = value.Bool()
		case "interactionStatus":
			// An extended-thinking model ends a turn with IN_PROGRESS when it will keep talking, and with IDLE
			// when it is done.
			f.inProgress = value.String() == "IN_PROGRESS"
		case "outputTranscription":
			f.outputSpeech = value.Get("text").String()
		case "inputTranscription":
			f.inputSpeech = value.Get("text").String()
			f.inputFinal = true
		case "interimInputTranscription":
			f.inputInterim = true
		case "modelTurn":
			f.modelTurn = true
		}
		return true
	})
}

func (f *liveFrame) readRealtimeInput(input gjson.Result) {
	input.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "audio", "mediaChunks", "media_chunks":
			f.audioIn = true
		case "audioStreamEnd", "audio_stream_end":
			f.audioEnd = value.Bool()
		case "activityEnd", "activity_end":
			f.submitsTurn = true
		case "text":
			f.submitsTurn = true
			f.inputText = value.String()
		}
		return true
	})
}

func (f *liveFrame) readClientContent(content gjson.Result) {
	var text []string
	content.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "turnComplete", "turn_complete":
			f.submitsTurn = value.Bool()
		case "turns":
			value.ForEach(func(_, turn gjson.Result) bool {
				turn.Get("parts").ForEach(func(_, part gjson.Result) bool {
					if part.Get("text").Exists() {
						text = append(text, part.Get("text").String())
					}
					return true
				})
				return true
			})
		}
		return true
	})
	f.inputText = strings.Join(text, "\n")
	f.holdsText = !f.submitsTurn && f.inputText != ""
}

// liveInputMessage is an OpenAI user message, the shape the turn pipeline reads a turn's input from.
type liveInputMessage struct {
	Type    string     `json:"type"`
	Role    string     `json:"role"`
	Content []livePart `json:"content"`
}

func liveInputMessageFor(text string) liveInputMessage {
	return liveInputMessage{Type: "message", Role: "user", Content: []livePart{{Type: "input_text", Text: &text}}}
}

// liveResponseInput is the response.create body that carries the text the user submitted.
func liveResponseInput(text string) json.RawMessage {
	body, _ := providerUtils.MarshalSorted(struct {
		Input []liveInputMessage `json:"input"`
	}{[]liveInputMessage{liveInputMessageFor(text)}})
	return body
}
