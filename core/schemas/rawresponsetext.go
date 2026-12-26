package schemas

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// RawResponseFormat names the provider-native wire shape held in a streamed chunk's RawResponse.
type RawResponseFormat string

const (
	// RawResponseFormatOpenAIChatCompletionChunk is one or more OpenAI chat.completion.chunk frames joined by blank lines.
	RawResponseFormatOpenAIChatCompletionChunk RawResponseFormat = "openai.chat.completion.chunk"
	// RawResponseFormatOpenAITextCompletionChunk is one OpenAI legacy completions stream frame.
	RawResponseFormatOpenAITextCompletionChunk RawResponseFormat = "openai.text_completion.chunk"
	// RawResponseFormatOpenAIResponsesStreamEvent is one OpenAI Responses API stream event.
	RawResponseFormatOpenAIResponsesStreamEvent RawResponseFormat = "openai.responses.stream_event"
	// RawResponseFormatAnthropicMessagesStreamEvent is one Anthropic Messages API stream event, backing a Chat or a
	// Responses chunk.
	RawResponseFormatAnthropicMessagesStreamEvent RawResponseFormat = "anthropic.messages.stream_event"
	// RawResponseFormatBedrockConverseStreamEvent is the JSON payload of one Bedrock ConverseStream event.
	RawResponseFormatBedrockConverseStreamEvent RawResponseFormat = "bedrock.converse.stream_event"
	// RawResponseFormatCohereChatStreamEvent is one Cohere v2 chat stream event.
	RawResponseFormatCohereChatStreamEvent RawResponseFormat = "cohere.chat.stream_event"
	// RawResponseFormatGeminiStreamChunk is one Gemini generateContent stream chunk.
	RawResponseFormatGeminiStreamChunk RawResponseFormat = "gemini.generate_content.chunk"
	// RawResponseFormatGeminiInteractionsStreamEvent is one Gemini Interactions API stream event.
	RawResponseFormatGeminiInteractionsStreamEvent RawResponseFormat = "gemini.interactions.stream_event"
	// RawResponseFormatGeminiCloudCodeStreamChunk is one Cloud Code stream chunk: a Gemini generateContent chunk in "response".
	RawResponseFormatGeminiCloudCodeStreamChunk RawResponseFormat = "gemini.cloud_code.chunk"
	// RawResponseFormatReplicateStreamEvent is one Replicate prediction stream event encoded as {"Data","Event","ID"}.
	RawResponseFormatReplicateStreamEvent RawResponseFormat = "replicate.stream_event"
	// RawResponseFormatSageMakerStreamEvent is one stream event of a SageMaker container: a TGI or LMI token event, or an
	// OpenAI chat or completion chunk when the container serves that API.
	RawResponseFormatSageMakerStreamEvent RawResponseFormat = "sagemaker.invocations.stream_event"
)

// ErrRawResponseTextUnsupported reports a raw payload whose declared format, Go type, or field shape is
// not handled by SyncRawResponseText; callers keep their previous handling for that chunk.
var ErrRawResponseTextUnsupported = errors.New("raw response text synchronization is not supported for this payload")

// TextOnlyInDeltaEvents reports whether a format keeps streamed text only in its delta events. Its closing
// events (stop reason, usage) have no text field, so text released onto a closing chunk cannot be mirrored
// into that chunk's raw payload and has to be placed on an earlier text chunk instead.
func (format RawResponseFormat) TextOnlyInDeltaEvents() bool {
	return rawTextFormats[format].deltaOnly
}

// rawPayloadKind is a normalized stream chunk type a raw format can back.
type rawPayloadKind uint8

const (
	rawPayloadChat rawPayloadKind = iota + 1
	rawPayloadText
	rawPayloadResponses
)

// rawTextLayout describes where one declared format keeps the text of one normalized payload type. The zero value
// is a format whose frames use the normalized JSON paths themselves.
type rawTextLayout struct {
	// carries reports whether this format's events can hold the normalized field at path at all. Edits to
	// other fields, such as accumulated Responses text on a provider whose events only stream deltas, have no
	// raw counterpart and are left out. nil means every field.
	carries func(path []string) bool
	// slots returns, in text order, the raw paths in one frame that hold the normalized field at path; none
	// means the frame has no place for it, and such a field is never created. nil means the normalized path
	// itself, or the text blocks of a content array found there.
	slots func(frame []byte, path []string) []string
	// objects returns the raw paths in one frame that hold tool-call arguments as JSON objects rather than text;
	// an arguments edit replaces the object equal to its original value. nil means arguments are text.
	objects func(frame []byte) []string
	// whole returns the raw paths in one frame that hold a finished response's text, for a closing event that
	// may or may not list it. An edit to the normalized response's output rewrites every one equal to its
	// original text; a frame listing none is left alone.
	whole func(frame []byte) []string
}

// rawTextFormat describes one declared format: a layout for each normalized payload type its raw payload can back,
// and whether its closing events carry text (see TextOnlyInDeltaEvents).
type rawTextFormat struct {
	layouts   map[rawPayloadKind]rawTextLayout
	deltaOnly bool
}

// rawTextFormats lists every format SyncRawResponseText understands.
var rawTextFormats = map[RawResponseFormat]rawTextFormat{
	// Chat frames also back Text chunks (text served through chat) and Responses events (Responses served through
	// chat), whose streamed text sits in the frame's delta.
	RawResponseFormatOpenAIChatCompletionChunk: {layouts: map[rawPayloadKind]rawTextLayout{
		rawPayloadChat:      {},
		rawPayloadText:      {carries: isStreamedTextPath, slots: chatFrameTextSlots},
		rawPayloadResponses: {carries: isStreamedTextPath, slots: chatFrameTextSlots},
	}},
	RawResponseFormatOpenAITextCompletionChunk: {layouts: map[rawPayloadKind]rawTextLayout{rawPayloadText: {}}},
	// Responses events also back Chat chunks (chat served through Responses).
	RawResponseFormatOpenAIResponsesStreamEvent: {layouts: map[rawPayloadKind]rawTextLayout{
		rawPayloadResponses: {},
		rawPayloadChat:      {carries: isStreamedTextPath, slots: responsesEventTextSlots},
	}},
	RawResponseFormatAnthropicMessagesStreamEvent: eventFormat(rawTextLayout{carries: isStreamedTextPath, slots: anthropicTextSlots}, true),
	RawResponseFormatBedrockConverseStreamEvent:   eventFormat(rawTextLayout{carries: isStreamedTextPath, slots: bedrockTextSlots}, true),
	RawResponseFormatCohereChatStreamEvent:        eventFormat(rawTextLayout{carries: isStreamedTextPath, slots: cohereTextSlots}, true),
	RawResponseFormatGeminiStreamChunk:            eventFormat(rawTextLayout{carries: isStreamedTextPath, slots: geminiTextSlots, objects: geminiArgumentObjects}, false),
	RawResponseFormatReplicateStreamEvent:         eventFormat(rawTextLayout{carries: isStreamedTextPath, slots: replicateTextSlots}, true),
	// Interactions events back Responses chunks only. Their text streams in step.start and step.delta events;
	// a completion can list the steps again.
	RawResponseFormatGeminiInteractionsStreamEvent: {layouts: map[rawPayloadKind]rawTextLayout{
		rawPayloadResponses: {carries: isStreamedTextPath, slots: geminiInteractionsTextSlots, objects: geminiInteractionsArgumentObjects, whole: geminiInteractionsWholeTextSlots},
	}, deltaOnly: true},
}

// eventFormat is a provider event format whose one layout serves every payload type, since the same provider events
// back Chat, Text, and Responses chunks.
func eventFormat(layout rawTextLayout, deltaOnly bool) rawTextFormat {
	return rawTextFormat{
		layouts:   map[rawPayloadKind]rawTextLayout{rawPayloadChat: layout, rawPayloadText: layout, rawPayloadResponses: layout},
		deltaOnly: deltaOnly,
	}
}

// RawTextEdit is one string field of a streamed chunk's normalized payload whose value a plugin changed from Before
// to After. Path holds the field's escaped GJSON/SJSON segments in the normalized payload's JSON: object keys are
// escaped and array positions are bare indexes, as in {"choices", "0", "delta", "content"}.
type RawTextEdit struct {
	Path   []string
	Before string
	After  string
}

// rawJSONFrames keeps the JSON values of a raw stream payload together with the exact bytes between them,
// so a rewrite changes only edited string fields and reassembles the payload byte-for-byte otherwise.
type rawJSONFrames struct {
	frames     [][]byte
	separators []string
	tail       string
	slots      map[rawFrameSlot]rawSlotEdit // whole fields edits matched, so each is matched as it was before any
}

// rawFrameSlot is one field of one frame.
type rawFrameSlot struct {
	frame int
	path  string
}

// rawSlotEdit is a field's raw value before any edit and, once an edit has written it, its new text.
type rawSlotEdit struct {
	before string
	after  *string
}

// original is the raw value of a frame's field before any edit. Every whole edit reads every field, so the first
// records them all before one is written.
func (f *rawJSONFrames) original(frame int, path string) string {
	key := rawFrameSlot{frame, path}
	if slot, ok := f.slots[key]; ok {
		return slot.before
	}
	if f.slots == nil {
		f.slots = make(map[rawFrameSlot]rawSlotEdit)
	}
	before := gjson.GetBytes(f.frames[frame], path).Raw
	f.slots[key] = rawSlotEdit{before: before}
	return before
}

// claim records that an edit writes after to a frame's field. It reports false when another edit wrote something
// else there, since nothing tells which of them the field follows.
func (f *rawJSONFrames) claim(frame int, path, after string) bool {
	key := rawFrameSlot{frame, path}
	slot := f.slots[key]
	if slot.after != nil {
		return *slot.after == after
	}
	slot.after = &after
	f.slots[key] = slot
	return true
}

// SyncRawResponseText applies the string changes a plugin made to a streamed chunk's normalized payload
// (before → after) to the chunk's provider-native raw payload, so both copies carry the same text.
//
// before and after must be a normalized type the format can back: *BifrostChatResponse,
// *BifrostTextCompletionResponse, or *BifrostResponsesStreamResponse. A payload of the type the format natively
// describes uses the same JSON field paths as the raw payload. Otherwise, and for provider event formats, streamed
// text (Chat content and tool-argument deltas, text-completion choices, Responses event deltas) maps to the field
// the raw event keeps it in, accumulated text the events never carry is left out, and tool arguments a format keeps
// as JSON objects replace the object equal to their original value. Each changed field is rewritten after verifying
// its original value in the raw payload. Text spread over several raw fields moves to the last of them; text added
// where the normalized payload had none goes into an existing empty field, or, for a natively described payload,
// into the last frame whose parent object exists. Every other raw byte is preserved.
//
// A payload whose normalized text did not change returns raw unchanged with no error, whatever its format. Otherwise
// it returns an error wrapping ErrRawResponseTextUnsupported when the format, payload type, or raw field shape is not
// handled, and a plain error when the raw text does not match the normalized original.
func SyncRawResponseText(raw any, format RawResponseFormat, before, after any) (any, error) {
	kind := rawPayloadKindOf(before)
	if kind == 0 || kind != rawPayloadKindOf(after) {
		return raw, fmt.Errorf("%w: before and after are not the same normalized payload type", ErrRawResponseTextUnsupported)
	}
	edits, err := normalizedStringEdits(before, after)
	if err != nil || len(edits) == 0 {
		return raw, err
	}
	return applyRawTextEdits(raw, format, kind, edits)
}

// SyncRawResponseTextEdits is SyncRawResponseText for a caller that already knows which normalized fields it
// changed: it applies edits to raw directly instead of diffing two copies of the payload. payload is the chunk's
// normalized payload (either copy) and only selects how the format lays out its text. Edits whose Before equals
// their After change nothing and are skipped, so raw is returned unchanged when no edit changes text; a changing edit
// with no Path is unsupported. Field lookup, verification, and errors are those of SyncRawResponseText.
func SyncRawResponseTextEdits(raw any, format RawResponseFormat, payload any, edits []RawTextEdit) (any, error) {
	kind := rawPayloadKindOf(payload)
	if kind == 0 {
		return raw, fmt.Errorf("%w: payload is %T, not a normalized stream chunk", ErrRawResponseTextUnsupported, payload)
	}
	if !slices.ContainsFunc(edits, func(edit RawTextEdit) bool { return edit.Before != edit.After }) {
		return raw, nil
	}
	changed := edits
	if slices.ContainsFunc(edits, func(edit RawTextEdit) bool { return edit.Before == edit.After }) {
		changed = slices.DeleteFunc(slices.Clone(edits), func(edit RawTextEdit) bool { return edit.Before == edit.After })
	}
	if slices.ContainsFunc(changed, func(edit RawTextEdit) bool { return len(edit.Path) == 0 }) {
		return raw, fmt.Errorf("%w: an edit names no field", ErrRawResponseTextUnsupported)
	}
	return applyRawTextEdits(raw, format, kind, changed)
}

// applyRawTextEdits writes edits to one normalized payload kind into raw using the format's layout for that kind.
// raw is returned unchanged on any error.
func applyRawTextEdits(raw any, format RawResponseFormat, kind rawPayloadKind, edits []RawTextEdit) (any, error) {
	layout, ok := rawTextFormats[format].layouts[kind]
	if !ok {
		return raw, fmt.Errorf("%w: format %q does not describe this payload", ErrRawResponseTextUnsupported, format)
	}
	rawText, ok := raw.(string)
	if !ok {
		return raw, fmt.Errorf("%w: raw payload is %T, not a string", ErrRawResponseTextUnsupported, raw)
	}
	frames, err := splitRawJSONFrames(rawText)
	if err != nil {
		return raw, err
	}
	for _, edit := range edits {
		if err := frames.apply(edit, layout); err != nil {
			return raw, err
		}
	}
	return frames.String(), nil
}

// rawPayloadKindOf classifies a normalized stream chunk; nil pointers and other types are not payloads.
func rawPayloadKindOf(payload any) rawPayloadKind {
	switch typed := payload.(type) {
	case *BifrostChatResponse:
		if typed != nil {
			return rawPayloadChat
		}
	case *BifrostTextCompletionResponse:
		if typed != nil {
			return rawPayloadText
		}
	case *BifrostResponsesStreamResponse:
		if typed != nil {
			return rawPayloadResponses
		}
	}
	return 0
}

// normalizedStringEdits returns every string field whose value differs between the two normalized payloads,
// sorted by path. extra_fields objects are ignored because they never reach the provider-native payload.
func normalizedStringEdits(before, after any) ([]RawTextEdit, error) {
	beforeJSON, err := Marshal(withoutExtraFields(before))
	if err != nil {
		return nil, fmt.Errorf("marshal normalized payload before change: %w", err)
	}
	afterJSON, err := Marshal(withoutExtraFields(after))
	if err != nil {
		return nil, fmt.Errorf("marshal normalized payload after change: %w", err)
	}
	if string(beforeJSON) == string(afterJSON) {
		return nil, nil
	}
	var beforeValue, afterValue any
	if err := Unmarshal(beforeJSON, &beforeValue); err != nil {
		return nil, fmt.Errorf("decode normalized payload before change: %w", err)
	}
	if err := Unmarshal(afterJSON, &afterValue); err != nil {
		return nil, fmt.Errorf("decode normalized payload after change: %w", err)
	}
	var edits []RawTextEdit
	if err := collectStringEdits(nil, beforeValue, afterValue, &edits); err != nil {
		return nil, err
	}
	sort.Slice(edits, func(i, j int) bool {
		return strings.Join(edits[i].Path, "\x00") < strings.Join(edits[j].Path, "\x00")
	})
	return edits, nil
}

// withoutExtraFields returns a shallow copy of a normalized payload with its top-level extra fields cleared. The diff
// ignores extra_fields, and clearing them first keeps the raw payload they carry out of the marshal and decode.
func withoutExtraFields(payload any) any {
	switch typed := payload.(type) {
	case *BifrostChatResponse:
		clone := *typed
		clone.ExtraFields = BifrostResponseExtraFields{}
		return &clone
	case *BifrostTextCompletionResponse:
		clone := *typed
		clone.ExtraFields = BifrostResponseExtraFields{}
		return &clone
	case *BifrostResponsesStreamResponse:
		clone := *typed
		clone.ExtraFields = BifrostResponseExtraFields{}
		return &clone
	}
	return payload
}

// collectStringEdits walks after against before and records changed or added string leaves.
// A string that disappears or changes type is not a text edit the raw payload can mirror.
func collectStringEdits(path []string, before, after any, edits *[]RawTextEdit) error {
	switch afterValue := after.(type) {
	case string:
		beforeText, beforeIsString := before.(string)
		if beforeIsString && beforeText == afterValue {
			return nil
		}
		if before != nil && !beforeIsString {
			return fmt.Errorf("%w: normalized field %q changed type", ErrRawResponseTextUnsupported, strings.Join(path, "."))
		}
		*edits = append(*edits, RawTextEdit{Path: append([]string(nil), path...), Before: beforeText, After: afterValue})
		return nil
	case map[string]any:
		beforeMap, beforeIsMap := before.(map[string]any)
		if !beforeIsMap && containsNonEmptyString(before) {
			return fmt.Errorf("%w: normalized field %q changed type", ErrRawResponseTextUnsupported, strings.Join(path, "."))
		}
		for key, child := range afterValue {
			if key == "extra_fields" {
				continue
			}
			if err := collectStringEdits(append(path, rawJSONPathKey(key)), beforeMap[key], child, edits); err != nil {
				return err
			}
		}
		for key, child := range beforeMap {
			if _, kept := afterValue[key]; !kept && key != "extra_fields" && containsNonEmptyString(child) {
				return fmt.Errorf("%w: normalized field %q was removed", ErrRawResponseTextUnsupported, strings.Join(append(path, rawJSONPathKey(key)), "."))
			}
		}
		return nil
	case []any:
		beforeSlice, beforeIsSlice := before.([]any)
		if !beforeIsSlice && containsNonEmptyString(before) {
			return fmt.Errorf("%w: normalized field %q changed type", ErrRawResponseTextUnsupported, strings.Join(path, "."))
		}
		for index, child := range afterValue {
			var beforeChild any
			if index < len(beforeSlice) {
				beforeChild = beforeSlice[index]
			}
			if err := collectStringEdits(append(path, strconv.Itoa(index)), beforeChild, child, edits); err != nil {
				return err
			}
		}
		for index := len(afterValue); index < len(beforeSlice); index++ {
			if containsNonEmptyString(beforeSlice[index]) {
				return fmt.Errorf("%w: normalized array %q lost an element", ErrRawResponseTextUnsupported, strings.Join(path, "."))
			}
		}
		return nil
	default:
		if text, beforeIsString := before.(string); beforeIsString && text != "" {
			return fmt.Errorf("%w: normalized field %q changed type", ErrRawResponseTextUnsupported, strings.Join(path, "."))
		}
		return nil
	}
}

// containsNonEmptyString reports whether a decoded JSON value carries any non-empty string.
func containsNonEmptyString(value any) bool {
	switch typed := value.(type) {
	case string:
		return typed != ""
	case map[string]any:
		for _, child := range typed {
			if containsNonEmptyString(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if containsNonEmptyString(child) {
				return true
			}
		}
	}
	return false
}

// splitRawJSONFrames parses a raw payload made of one or more JSON objects separated only by whitespace. The frames
// share one copy of raw, each capped at its own end so a rewrite of one frame never spills into the next.
func splitRawJSONFrames(raw string) (*rawJSONFrames, error) {
	data := []byte(raw)
	result := &rawJSONFrames{}
	previousEnd := 0
	valid := true
	gjson.ForEachLine(raw, func(frame gjson.Result) bool {
		start, end := frame.Index, frame.Index+len(frame.Raw)
		valid = frame.IsObject() && start >= previousEnd && end <= len(raw) && raw[start:end] == frame.Raw &&
			strings.TrimSpace(raw[previousEnd:start]) == "" && gjson.Valid(frame.Raw)
		if valid {
			result.separators = append(result.separators, raw[previousEnd:start])
			result.frames = append(result.frames, data[start:end:end])
			previousEnd = end
		}
		return valid
	})
	if !valid || strings.TrimSpace(raw[previousEnd:]) != "" {
		return nil, fmt.Errorf("%w: raw payload is not a sequence of JSON objects", ErrRawResponseTextUnsupported)
	}
	if len(result.frames) == 0 {
		return nil, fmt.Errorf("%w: raw payload is empty", ErrRawResponseTextUnsupported)
	}
	result.tail = raw[previousEnd:]
	return result, nil
}

// apply rewrites one normalized string change into the frames after verifying the raw text it replaces.
func (f *rawJSONFrames) apply(edit RawTextEdit, layout rawTextLayout) error {
	if layout.objects != nil && isArgumentsPath(edit.Path) {
		return f.applyObjects(edit, layout.objects)
	}
	if layout.whole != nil && isResponseOutputTextPath(edit.Path) {
		return f.applyWhole(edit, layout.whole)
	}
	if layout.carries != nil && !layout.carries(edit.Path) {
		// Reasoning these provider events do carry is never mirrored, so a change to it is unsupported rather than
		// reported as synced while the raw event still holds the original.
		if edit.Before != "" && isChatReasoningPath(edit.Path) {
			return fmt.Errorf("%w: raw payload carries reasoning %q that cannot follow the edit", ErrRawResponseTextUnsupported, rawJSONPath(edit.Path))
		}
		return nil
	}
	slots := layout.slots
	if slots == nil {
		slots = sameShapeTextSlots
	}
	path := rawJSONPath(edit.Path)
	type candidate struct {
		frame int
		path  string
		value string
	}
	var candidates []candidate
	var joined strings.Builder
	for index, frame := range f.frames {
		for _, slot := range slots(frame, edit.Path) {
			field := gjson.GetBytes(frame, slot)
			// A null field holds no text (OpenAI-compatible upstreams send "content":null), so it is a place to put text.
			if !field.Exists() || field.Type == gjson.Null {
				continue
			}
			if field.Type != gjson.String {
				return fmt.Errorf("%w: raw field %q is not a string", ErrRawResponseTextUnsupported, slot)
			}
			candidates = append(candidates, candidate{frame: index, path: slot, value: field.String()})
			joined.WriteString(field.String())
		}
	}

	if edit.Before != "" {
		if len(candidates) == 0 {
			return fmt.Errorf("%w: raw payload has no field for %q", ErrRawResponseTextUnsupported, path)
		}
		if joined.String() != edit.Before {
			return fmt.Errorf("raw text for %q does not match the normalized text being replaced", path)
		}
		last := -1
		for index, item := range candidates {
			if item.value != "" {
				last = index
			}
		}
		for index, item := range candidates {
			if item.value == "" {
				continue
			}
			value := ""
			if index == last {
				value = edit.After
			}
			if err := f.set(item.frame, item.path, value); err != nil {
				return err
			}
		}
		return nil
	}

	if joined.Len() > 0 {
		return fmt.Errorf("raw text for %q carries text the normalized payload did not", path)
	}
	if edit.After == "" {
		return nil
	}
	if len(candidates) > 0 {
		last := candidates[len(candidates)-1]
		return f.set(last.frame, last.path, edit.After)
	}
	if layout.slots != nil {
		// Mapped formats only fill a field their event already has: adding one elsewhere (for example to a
		// closing event) would produce an event shape the provider never sends.
		return fmt.Errorf("%w: raw payload has no field that can carry %q", ErrRawResponseTextUnsupported, path)
	}
	parent := rawJSONPath(edit.Path[:len(edit.Path)-1])
	for index := len(f.frames) - 1; index >= 0; index-- {
		if parent == "" || gjson.GetBytes(f.frames[index], parent).IsObject() {
			if existing := gjson.GetBytes(f.frames[index], path); existing.Exists() && existing.Type != gjson.Null {
				// The field is there but holds no text slot (a content array without text blocks).
				return fmt.Errorf("%w: raw field %q has no text to replace", ErrRawResponseTextUnsupported, path)
			}
			return f.set(index, path, edit.After)
		}
	}
	return fmt.Errorf("raw payload has no object that can carry field %q", path)
}

// applyObjects replaces the raw tool-argument object equal to an arguments edit's original value with the edited
// arguments. Arguments the frames do not hold are left out, like other text a provider event does not carry; a
// partial fragment cannot be matched against whole objects, so it is unsupported wherever objects exist.
func (f *rawJSONFrames) applyObjects(edit RawTextEdit, objects func(frame []byte) []string) error {
	path := rawJSONPath(edit.Path)
	if edit.Before == "" {
		if edit.After == "" {
			return nil
		}
		return fmt.Errorf("%w: raw arguments objects cannot take arguments added to %q", ErrRawResponseTextUnsupported, path)
	}
	var original any
	if err := json.Unmarshal([]byte(edit.Before), &original); err != nil {
		for _, frame := range f.frames {
			if len(objects(frame)) > 0 {
				return fmt.Errorf("%w: partial arguments for %q cannot be matched to raw arguments objects", ErrRawResponseTextUnsupported, path)
			}
		}
		return nil
	}
	if !json.Valid([]byte(edit.After)) {
		return fmt.Errorf("%w: edited arguments for %q are not a JSON value", ErrRawResponseTextUnsupported, path)
	}
	for index := range f.frames {
		for _, slot := range objects(f.frames[index]) {
			var value any
			if err := json.Unmarshal([]byte(f.original(index, slot)), &value); err != nil || !reflect.DeepEqual(value, original) {
				continue
			}
			if !f.claim(index, slot, edit.After) {
				return fmt.Errorf("%w: raw arguments %q are changed to more than one value", ErrRawResponseTextUnsupported, slot)
			}
			updated, err := sjson.SetRawBytes(f.frames[index], slot, []byte(edit.After))
			if err != nil {
				return fmt.Errorf("rewrite raw arguments %q: %w", slot, err)
			}
			f.frames[index] = updated
		}
	}
	return nil
}

// applyWhole rewrites each of a closing event's text fields that equals the edit's original text. Text that is
// there but does not match could be the text being replaced in another shape, so it is unsupported.
func (f *rawJSONFrames) applyWhole(edit RawTextEdit, whole func(frame []byte) []string) error {
	matched, listed := false, false
	for index := range f.frames {
		for _, slot := range whole(f.frames[index]) {
			value := gjson.Parse(f.original(index, slot)).String()
			listed = listed || value != ""
			if value == "" || value != edit.Before {
				continue
			}
			if !f.claim(index, slot, edit.After) {
				return fmt.Errorf("%w: raw text %q is changed to more than one value", ErrRawResponseTextUnsupported, slot)
			}
			if err := f.set(index, slot, edit.After); err != nil {
				return err
			}
			matched = true
		}
	}
	if !matched && listed {
		return fmt.Errorf("%w: raw payload lists response text that %q cannot be matched to", ErrRawResponseTextUnsupported, rawJSONPath(edit.Path))
	}
	return nil
}

// isResponseOutputTextPath reports whether a normalized path is text in a finished response's output.
func isResponseOutputTextPath(path []string) bool {
	return len(path) > 3 && path[0] == "response" && path[1] == "output" && path[len(path)-1] == "text"
}

// isArgumentsPath reports whether a normalized path holds a tool call's arguments: a Chat tool-call delta, or a
// Responses function call's accumulated arguments (on its done event, its output item, or the completed response).
func isArgumentsPath(path []string) bool {
	return len(path) > 0 && path[len(path)-1] == "arguments"
}

// sameShapeTextSlots returns the normalized path itself, or the text blocks of a content array found there:
// some OpenAI-compatible providers stream content as typed blocks that the normalized payload joins into one
// string.
func sameShapeTextSlots(frame []byte, path []string) []string {
	joined := rawJSONPath(path)
	field := gjson.GetBytes(frame, joined)
	if !field.IsArray() {
		return []string{joined}
	}
	var slots []string
	index := 0
	field.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").String() == "text" {
			slots = append(slots, joined+"."+strconv.Itoa(index)+".text")
		}
		index++
		return true
	})
	return slots
}

// isStreamedTextPath reports whether a normalized path is per-chunk streamed text: a Chat content or tool-argument
// delta, a text-completion choice, or a Responses event delta.
func isStreamedTextPath(path []string) bool {
	switch len(path) {
	case 1:
		return path[0] == "delta"
	case 3:
		return path[0] == "choices" && path[2] == "text"
	case 4:
		return path[0] == "choices" && path[2] == "delta" && path[3] == "content"
	default:
		return isToolArgumentsPath(path)
	}
}

// isChatReasoningPath reports whether a normalized path is a Chat delta's reasoning text or reasoning details.
func isChatReasoningPath(path []string) bool {
	return len(path) >= 4 && path[0] == "choices" && path[2] == "delta" && (path[3] == "reasoning" || path[3] == "reasoning_details")
}

// isToolArgumentsPath reports whether a normalized path is a Chat tool-call arguments delta.
func isToolArgumentsPath(path []string) bool {
	return len(path) == 7 && path[0] == "choices" && path[2] == "delta" && path[3] == "tool_calls" &&
		path[5] == "function" && path[6] == "arguments"
}

// chatFrameTextSlots maps the streamed text of a Text chunk or a Responses event served through chat to the chat
// frames carrying it: the choice's delta content (or its text blocks), and for a Responses delta also the tool-call
// arguments, since an arguments delta comes from those.
func chatFrameTextSlots(frame []byte, path []string) []string {
	switch {
	case len(path) == 3 && path[0] == "choices" && path[2] == "text":
		return sameShapeTextSlots(frame, []string{"choices", path[1], "delta", "content"})
	case len(path) == 1 && path[0] == "delta":
		slots := sameShapeTextSlots(frame, []string{"choices", "0", "delta", "content"})
		index := 0
		gjson.GetBytes(frame, "choices.0.delta.tool_calls").ForEach(func(_, _ gjson.Result) bool {
			slots = append(slots, "choices.0.delta.tool_calls."+strconv.Itoa(index)+".function.arguments")
			index++
			return true
		})
		return slots
	}
	return nil
}

// responsesEventTextSlots maps a Chat chunk served through Responses to the Responses delta event backing it: answer
// content to an output_text.delta, tool-call arguments to a function_call_arguments.delta.
func responsesEventTextSlots(frame []byte, path []string) []string {
	switch eventType := gjson.GetBytes(frame, "type").String(); {
	case len(path) == 4 && path[3] == "content" && eventType == "response.output_text.delta",
		isToolArgumentsPath(path) && eventType == "response.function_call_arguments.delta":
		return []string{"delta"}
	}
	return nil
}

// anthropicTextSlots maps streamed text to an Anthropic content_block_delta: text_delta text, or input_json_delta
// partial JSON for tool arguments and tool-backed structured output. Thinking, signatures, and lifecycle events
// (message_start, content_block_stop, message_delta, ...) hold no mirrored text.
func anthropicTextSlots(frame []byte, path []string) []string {
	if gjson.GetBytes(frame, "type").String() != "content_block_delta" {
		return nil
	}
	switch gjson.GetBytes(frame, "delta.type").String() {
	case "text_delta":
		if !isToolArgumentsPath(path) {
			return []string{"delta.text"}
		}
	case "input_json_delta":
		return []string{"delta.partial_json"}
	}
	return nil
}

// bedrockTextSlots maps streamed text to a Bedrock contentBlockDelta payload: delta.text, or delta.toolUse.input for
// tool arguments and tool-backed structured output. Reasoning deltas and other events hold no mirrored text.
func bedrockTextSlots(frame []byte, path []string) []string {
	if !isToolArgumentsPath(path) && gjson.GetBytes(frame, "delta.text").Exists() {
		return []string{"delta.text"}
	}
	if gjson.GetBytes(frame, "delta.toolUse.input").Exists() {
		return []string{"delta.toolUse.input"}
	}
	return nil
}

// cohereTextSlots maps streamed text to a Cohere v2 chat event: content-delta text, tool-call arguments, or the tool
// plan a Responses stream shows as text. Thinking holds no mirrored text.
func cohereTextSlots(frame []byte, path []string) []string {
	if !isToolArgumentsPath(path) && gjson.GetBytes(frame, "delta.message.content.text").Exists() {
		return []string{"delta.message.content.text"}
	}
	if (isToolArgumentsPath(path) || len(path) == 1) && gjson.GetBytes(frame, "delta.message.tool_calls.function.arguments").Exists() {
		return []string{"delta.message.tool_calls.function.arguments"}
	}
	// A Responses stream shows the tool plan as answer text; Chat keeps it as reasoning.
	if len(path) == 1 && gjson.GetBytes(frame, "delta.message.tool_plan").Exists() {
		return []string{"delta.message.tool_plan"}
	}
	return nil
}

// geminiTextSlots maps streamed answer text to the non-thought text parts of a Gemini candidate, in order. A
// chunk with parts that are rendered into the normalized text (executable code, code results, function
// responses) cannot be mirrored, and function-call arguments are JSON objects rather than text.
func geminiTextSlots(frame []byte, path []string) []string {
	candidate := "0"
	switch {
	case len(path) == 4 && path[3] == "content", len(path) == 3 && path[2] == "text":
		candidate = path[1]
	case len(path) == 1:
	default:
		return nil
	}
	prefix := "candidates." + candidate + ".content.parts."
	var slots []string
	mirrorable := true
	index := 0
	gjson.GetBytes(frame, "candidates."+candidate+".content.parts").ForEach(func(_, part gjson.Result) bool {
		if part.Get("executableCode").Exists() || part.Get("codeExecutionResult").Exists() || part.Get("functionResponse").Exists() {
			mirrorable = false
			return false
		}
		if part.Get("text").Exists() && !part.Get("thought").Bool() {
			slots = append(slots, prefix+strconv.Itoa(index)+".text")
		}
		index++
		return true
	})
	if !mirrorable {
		return nil
	}
	return slots
}

// geminiArgumentObjects returns the functionCall args of every Gemini candidate part: Gemini keeps tool-call
// arguments as JSON objects, which the normalized payload carries as their JSON text.
func geminiArgumentObjects(frame []byte) []string {
	var slots []string
	candidateIndex := 0
	gjson.GetBytes(frame, "candidates").ForEach(func(_, candidate gjson.Result) bool {
		partIndex := 0
		candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			if part.Get("functionCall.args").Exists() {
				slots = append(slots, "candidates."+strconv.Itoa(candidateIndex)+".content.parts."+strconv.Itoa(partIndex)+".functionCall.args")
			}
			partIndex++
			return true
		})
		candidateIndex++
		return true
	})
	return slots
}

// replicateTextSlots maps streamed text to the Data of a Replicate "output" event.
func replicateTextSlots(frame []byte, path []string) []string {
	if isToolArgumentsPath(path) || gjson.GetBytes(frame, "Event").String() != "output" {
		return nil
	}
	return []string{"Data"}
}

// set writes one string value into a frame at a GJSON/SJSON path.
func (f *rawJSONFrames) set(frame int, path string, value string) error {
	updated, err := sjson.SetBytes(f.frames[frame], path, value)
	if err != nil {
		return fmt.Errorf("rewrite raw field %q: %w", path, err)
	}
	f.frames[frame] = updated
	return nil
}

// String reassembles the frames with their original separators.
func (f *rawJSONFrames) String() string {
	var out strings.Builder
	for index, frame := range f.frames {
		out.WriteString(f.separators[index])
		out.Write(frame)
	}
	out.WriteString(f.tail)
	return out.String()
}

// rawJSONPath joins escaped segments into one GJSON/SJSON path.
func rawJSONPath(segments []string) string {
	return strings.Join(segments, ".")
}

// rawJSONPathKey escapes one object key for a GJSON/SJSON path, matching the request-side raw rewriter.
func rawJSONPathKey(key string) string {
	return strings.ReplaceAll(gjson.Escape(key), ":", `\:`)
}

// rawStreamedValue identifies one value a format streams in pieces across frames, such as a choice's content, a
// content block, or a tool call's arguments. kind names the field, and index and inner hold the raw JSON indexes
// that tell its instances apart.
type rawStreamedValue struct {
	kind  string
	index string
	inner string
}

// rawStreamedPiece is one raw string field carrying part of a streamed value: token is the field's JSON string as
// it appears at offset start in the stored raw, and text is its decoded value.
type rawStreamedPiece struct {
	start int
	token string
	text  string
}

// rawStreamedPieces holds the pieces of each streamed value in a raw, each value's in raw order.
type rawStreamedPieces map[rawStreamedValue][]rawStreamedPiece

// rawTextMatch is one span of a streamed value's joined text that a literal replacement replaces.
type rawTextMatch struct {
	start       int
	end         int
	replacement string
}

// rawStreamedTextFields lists, for each format, how to find the frame fields that hold answer text, refusals, and
// tool-call arguments, whether streamed in pieces or repeated whole on a closing event. Reasoning and signature deltas
// are not collected, since redaction leaves reasoning text alone.
var rawStreamedTextFields = map[RawResponseFormat]func(frame gjson.Result, pieces rawStreamedPieces){
	RawResponseFormatOpenAIChatCompletionChunk:     openAIChatStreamedText,
	RawResponseFormatOpenAITextCompletionChunk:     openAITextStreamedText,
	RawResponseFormatOpenAIResponsesStreamEvent:    openAIResponsesStreamedText,
	RawResponseFormatAnthropicMessagesStreamEvent:  anthropicStreamedText,
	RawResponseFormatBedrockConverseStreamEvent:    bedrockStreamedText,
	RawResponseFormatCohereChatStreamEvent:         cohereStreamedText,
	RawResponseFormatGeminiStreamChunk:             geminiStreamedText,
	RawResponseFormatReplicateStreamEvent:          replicateStreamedText,
	RawResponseFormatSageMakerStreamEvent:          sageMakerStreamedText,
	RawResponseFormatGeminiInteractionsStreamEvent: geminiInteractionsStreamedText,
	RawResponseFormatGeminiCloudCodeStreamChunk:    geminiCloudCodeStreamedText,
}

// RedactRawResponseText applies literal replacements to the text a declared format streams in pieces, so a value
// split across the frames of a stored stream raw (the stream's chunk payloads joined in order) is replaced like a
// whole one. The pieces of each streamed value, such as a choice's content, a content block, or a tool call's
// arguments, are joined and matched the way ApplyLiteralReplacements matches them. Each replacement is written into
// the piece holding the matched text's last byte, the matched text leaves the pieces before it, and text outside a
// match stays where it was.
//
// Only those streamed fields change, along with the closing events that repeat a streamed value whole where a format
// has them (Responses' *.done events and terminal response); any other whole value in a frame is left to the
// caller's own literal replacement. raw is returned unchanged when the format streams no text,
// nothing matches, or raw is not a sequence of whitespace-separated JSON objects, such as a truncated preview. Every
// byte outside the rewritten fields is preserved.
func RedactRawResponseText(raw string, format RawResponseFormat, replacements map[string]string) string {
	streamedText := rawStreamedTextFields[format]
	if streamedText == nil || len(replacements) == 0 {
		return raw
	}
	pieces, ok := collectStreamedPieces(raw, streamedText)
	if !ok {
		return raw
	}
	keys := literalReplacementOrder(replacements)
	var edits []rawStreamedPiece
	for _, valuePieces := range pieces {
		edits = redactStreamedValue(valuePieces, keys, replacements, edits)
	}
	if len(edits) == 0 {
		return raw
	}
	return spliceStreamedPieces(raw, edits)
}

// collectStreamedPieces gathers the streamed-text pieces of every frame in raw. It reports false when raw is not a
// sequence of whitespace-separated JSON objects or a piece is not where its frame located it.
func collectStreamedPieces(raw string, streamedText func(frame gjson.Result, pieces rawStreamedPieces)) (rawStreamedPieces, bool) {
	pieces := make(rawStreamedPieces)
	end, ok := 0, true
	gjson.ForEachLine(raw, func(frame gjson.Result) bool {
		ok = frame.IsObject() && frame.Index >= end && strings.TrimSpace(raw[end:frame.Index]) == "" && gjson.Valid(frame.Raw)
		if ok {
			streamedText(frame, pieces)
			end = frame.Index + len(frame.Raw)
		}
		return ok
	})
	if !ok || strings.TrimSpace(raw[end:]) != "" {
		return nil, false
	}
	for _, valuePieces := range pieces {
		for _, piece := range valuePieces {
			// gjson reports an unknown offset as 0, where a field inside a frame never sits.
			if piece.start <= 0 || piece.start+len(piece.token) > len(raw) || raw[piece.start:piece.start+len(piece.token)] != piece.token {
				return nil, false
			}
		}
	}
	return pieces, true
}

// add records field as the next piece of value when it is a JSON string.
func (pieces rawStreamedPieces) add(value rawStreamedValue, field gjson.Result) {
	if field.Type == gjson.String {
		pieces[value] = append(pieces[value], rawStreamedPiece{start: field.Index, token: field.Raw, text: field.Str})
	}
}

// redactStreamedValue joins the pieces of one streamed value, finds the spans the replacements replace, and appends
// every piece whose text changes, carrying its new text, to edits. A replacement goes into the piece holding its
// match's last byte, and the matched text leaves every piece it covers.
func redactStreamedValue(pieces []rawStreamedPiece, keys []string, replacements map[string]string, edits []rawStreamedPiece) []rawStreamedPiece {
	size := 0
	for _, piece := range pieces {
		size += len(piece.text)
	}
	var joined strings.Builder
	joined.Grow(size)
	for _, piece := range pieces {
		joined.WriteString(piece.text)
	}
	matches := literalReplacementMatches(joined.String(), keys, replacements)
	if len(matches) == 0 {
		return edits
	}
	offset := 0
	for _, piece := range pieces {
		start, end := offset, offset+len(piece.text)
		offset = end
		if start == end {
			continue
		}
		var text strings.Builder
		cursor, touched := start, false
		for _, match := range matches {
			if match.end <= start || match.start >= end {
				continue
			}
			if match.start > cursor {
				text.WriteString(piece.text[cursor-start : match.start-start])
			}
			if match.end <= end {
				text.WriteString(match.replacement)
			}
			cursor = min(match.end, end)
			touched = true
		}
		if !touched {
			continue
		}
		text.WriteString(piece.text[cursor-start:])
		piece.text = text.String()
		edits = append(edits, piece)
	}
	return edits
}

// literalReplacementMatches returns, in text order, the spans ApplyLiteralReplacements replaces in text: each key, in
// keys order, takes every occurrence from left to right that does not overlap a span an earlier key already took.
func literalReplacementMatches(text string, keys []string, replacements map[string]string) []rawTextMatch {
	var matches []rawTextMatch
	for _, key := range keys {
		for from := 0; ; {
			at := strings.Index(text[from:], key)
			if at < 0 {
				break
			}
			start, end := from+at, from+at+len(key)
			if slices.ContainsFunc(matches, func(match rawTextMatch) bool { return match.start < end && start < match.end }) {
				from = start + 1
				continue
			}
			matches = append(matches, rawTextMatch{start: start, end: end, replacement: replacements[key]})
			from = end
		}
	}
	slices.SortFunc(matches, func(a, b rawTextMatch) int { return a.start - b.start })
	return matches
}

// spliceStreamedPieces writes each edited piece's text over its JSON string in raw and copies every other byte as it
// was. Text is encoded without HTML escaping, as provider frames write it. raw is returned unchanged if a text cannot
// be encoded.
func spliceStreamedPieces(raw string, edits []rawStreamedPiece) string {
	slices.SortFunc(edits, func(a, b rawStreamedPiece) int { return a.start - b.start })
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	var out strings.Builder
	out.Grow(len(raw))
	cursor := 0
	for _, edit := range edits {
		encoded.Reset()
		if err := encoder.Encode(edit.text); err != nil {
			return raw
		}
		encoded.Truncate(encoded.Len() - 1) // Encode ends each value with a newline.
		out.WriteString(raw[cursor:edit.start])
		out.Write(encoded.Bytes())
		cursor = edit.start + len(edit.token)
	}
	out.WriteString(raw[cursor:])
	return out.String()
}

// rawStreamIndex returns the raw JSON index at path in object, reading a missing one as 0, since some providers omit
// a zero index, so frames of one value must not split on whether they wrote it.
func rawStreamIndex(object gjson.Result, path string) string {
	if index := object.Get(path).Raw; index != "" {
		return index
	}
	return "0"
}

// openAIChatStreamedText collects each choice's content, or the text blocks some OpenAI-compatible providers stream it
// as, its refusal, and each tool call's arguments.
func openAIChatStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	frame.Get("choices").ForEach(func(_, choice gjson.Result) bool {
		content := rawStreamedValue{kind: "content", index: rawStreamIndex(choice, "index")}
		if blocks := choice.Get("delta.content"); blocks.IsArray() {
			blocks.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").String() == "text" {
					pieces.add(content, block.Get("text"))
				}
				return true
			})
		} else {
			pieces.add(content, blocks)
		}
		pieces.add(rawStreamedValue{kind: "refusal", index: content.index}, choice.Get("delta.refusal"))
		choice.Get("delta.tool_calls").ForEach(func(_, call gjson.Result) bool {
			pieces.add(rawStreamedValue{kind: "arguments", index: content.index, inner: rawStreamIndex(call, "index")}, call.Get("function.arguments"))
			return true
		})
		return true
	})
}

// sageMakerStreamedText collects the token text of TGI and LMI stream events, special tokens skipped, the whole text
// their closing event repeats, and each prompt's pieces of LMI's dynamic-batch {"outputs": [...]} events. OpenAI
// chunks, which a container serving that API streams, are read as such, and so is a whole OpenAI reply the container
// sent unstreamed.
func sageMakerStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	if frame.Get("choices.0.message").Exists() {
		// A whole reply on the stream route, sent when the body did not ask the container to stream.
		frame.Get("choices").ForEach(func(_, choice gjson.Result) bool {
			index := rawStreamIndex(choice, "index")
			pieces.add(rawStreamedValue{kind: "content", index: index}, choice.Get("message.content"))
			pieces.add(rawStreamedValue{kind: "refusal", index: index}, choice.Get("message.refusal"))
			call := 0
			choice.Get("message.tool_calls").ForEach(func(_, toolCall gjson.Result) bool {
				pieces.add(rawStreamedValue{kind: "arguments", index: index, inner: strconv.Itoa(call)}, toolCall.Get("function.arguments"))
				call++
				return true
			})
			return true
		})
		return
	}
	if frame.Get("choices").Exists() {
		if IsTextCompletionChoice(frame, "delta") {
			openAITextStreamedText(frame, pieces)
			return
		}
		openAIChatStreamedText(frame, pieces)
		return
	}
	// TGI and LMI's TGI-compatible formatter mark a special token special; LMI's own formatter marks it special_token.
	if token := frame.Get("token"); !token.Get("special").Bool() && !token.Get("special_token").Bool() {
		pieces.add(rawStreamedValue{kind: "text"}, token.Get("text"))
	}
	pieces.add(rawStreamedValue{kind: "generated_text"}, frame.Get("generated_text"))
	// Only a list of outputs is LMI's; ForEach would read any other value as one item of it.
	if outputs := frame.Get("outputs"); outputs.IsArray() {
		prompt := 0
		outputs.ForEach(func(_, item gjson.Result) bool {
			pieces.add(rawStreamedValue{kind: "outputs", index: strconv.Itoa(prompt)}, item)
			prompt++
			return true
		})
	}
}

// IsTextCompletionChoice reports whether an OpenAI-style reply or chunk is a text completion rather than a chat one, by
// what its first choice carries: text, or else chatField (message in a reply, delta in a chunk). The object label
// decides only when the choice carries neither, because TGI 1.4 to 2.0 label chat replies and chunks text_completion.
func IsTextCompletionChoice(frame gjson.Result, chatField string) bool {
	choice := frame.Get("choices.0")
	if choice.Get("text").Exists() {
		return true
	}
	return !choice.Get(chatField).Exists() && frame.Get("object").String() == "text_completion"
}

// openAITextStreamedText collects each choice's text.
func openAITextStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	frame.Get("choices").ForEach(func(_, choice gjson.Result) bool {
		pieces.add(rawStreamedValue{kind: "text", index: rawStreamIndex(choice, "index")}, choice.Get("text"))
		return true
	})
}

// openAIResponsesStreamedText collects the output_text and refusal deltas of each content part and the function or
// custom tool call input deltas of each output item. The closing events that repeat such a value whole (the *.done
// events and the terminal response's output) are collected as values of their own.
func openAIResponsesStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	eventType := frame.Get("type").String()
	value := func() rawStreamedValue {
		return rawStreamedValue{kind: eventType, index: rawStreamIndex(frame, "output_index"), inner: rawStreamIndex(frame, "content_index")}
	}
	switch eventType {
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		pieces.add(value(), frame.Get("delta"))
	case "response.output_text.done":
		pieces.add(value(), frame.Get("text"))
	case "response.refusal.done":
		pieces.add(value(), frame.Get("refusal"))
	case "response.function_call_arguments.done":
		pieces.add(value(), frame.Get("arguments"))
	case "response.custom_tool_call_input.done":
		pieces.add(value(), frame.Get("input"))
	case "response.content_part.done":
		openAIResponsesContentText(frame.Get("part"), value(), pieces)
	case "response.output_item.done":
		openAIResponsesItemText(frame.Get("item"), value(), pieces)
	case "response.completed", "response.incomplete", "response.failed":
		frame.Get("response.output").ForEach(func(index, item gjson.Result) bool {
			openAIResponsesItemText(item, rawStreamedValue{kind: eventType, index: index.String()}, pieces)
			return true
		})
	}
}

// openAIResponsesItemText collects the text a Responses output item holds whole: each message content part's text,
// or a function or custom tool call's input. Reasoning items are left alone.
func openAIResponsesItemText(item gjson.Result, value rawStreamedValue, pieces rawStreamedPieces) {
	switch item.Get("type").String() {
	case "message":
		item.Get("content").ForEach(func(index, part gjson.Result) bool {
			value.inner = index.String()
			openAIResponsesContentText(part, value, pieces)
			return true
		})
	case "function_call":
		pieces.add(value, item.Get("arguments"))
	case "custom_tool_call":
		pieces.add(value, item.Get("input"))
	}
}

// openAIResponsesContentText collects a Responses message content part's text or refusal.
func openAIResponsesContentText(part gjson.Result, value rawStreamedValue, pieces rawStreamedPieces) {
	switch part.Get("type").String() {
	case "output_text":
		pieces.add(value, part.Get("text"))
	case "refusal":
		pieces.add(value, part.Get("refusal"))
	}
}

// anthropicStreamedText collects the text and tool-input JSON deltas of each content block.
func anthropicStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	if frame.Get("type").String() != "content_block_delta" {
		return
	}
	block := rawStreamedValue{kind: "block", index: rawStreamIndex(frame, "index")}
	switch frame.Get("delta.type").String() {
	case "text_delta":
		pieces.add(block, frame.Get("delta.text"))
	case "input_json_delta":
		pieces.add(block, frame.Get("delta.partial_json"))
	}
}

// bedrockStreamedText collects the text and tool-input deltas of each content block.
func bedrockStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	block := rawStreamedValue{kind: "block", index: rawStreamIndex(frame, "contentBlockIndex")}
	pieces.add(block, frame.Get("delta.text"))
	pieces.add(block, frame.Get("delta.toolUse.input"))
}

// cohereStreamedText collects the content and tool-call argument deltas at each index, and the tool plan, which a
// Responses stream shows as answer text.
func cohereStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	index := rawStreamIndex(frame, "index")
	pieces.add(rawStreamedValue{kind: "content", index: index}, frame.Get("delta.message.content.text"))
	pieces.add(rawStreamedValue{kind: "arguments", index: index}, frame.Get("delta.message.tool_calls.function.arguments"))
	pieces.add(rawStreamedValue{kind: "tool_plan"}, frame.Get("delta.message.tool_plan"))
}

// geminiStreamedText collects the non-thought text parts of each candidate and the strings in each function call's
// arguments, which arrive whole, as a JSON object.
func geminiStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	frame.Get("candidates").ForEach(func(_, candidate gjson.Result) bool {
		text := rawStreamedValue{kind: "text", index: rawStreamIndex(candidate, "index")}
		candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			if !part.Get("thought").Bool() {
				pieces.add(text, part.Get("text"))
				addWholeStrings(part.Get("functionCall.args"), pieces)
			}
			return true
		})
		return true
	})
}

// geminiCloudCodeStreamedText reads the Gemini chunk a Cloud Code stream chunk wraps.
func geminiCloudCodeStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	geminiStreamedText(frame.Get("response"), pieces)
}

// addWholeStrings collects every string inside a JSON value as a value of its own, keyed by its offset: none of them
// continues in another frame.
func addWholeStrings(value gjson.Result, pieces rawStreamedPieces) {
	switch {
	case value.Type == gjson.String:
		pieces.add(rawStreamedValue{kind: "whole", index: strconv.Itoa(value.Index)}, value)
	case value.IsObject() || value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			addWholeStrings(child, pieces)
			return true
		})
	}
}

// geminiInteractionsDeltaTextPath is the field of a Gemini Interactions step.delta that holds its
// streamed text: answer text, a thought summary, or a function call's argument fragment. Built-in
// tool deltas carry whole objects, not streamed text.
func geminiInteractionsDeltaTextPath(frame gjson.Result) string {
	if frame.Get("event_type").String() != "step.delta" {
		return ""
	}
	switch frame.Get("delta.type").String() {
	case "text":
		return "delta.text"
	case "thought_summary":
		return "delta.content.text"
	case "arguments_delta":
		if frame.Get("delta.arguments").Type == gjson.String {
			return "delta.arguments"
		}
	}
	return ""
}

// geminiInteractionsStepTextPaths are the text fields of the step at path: an answer's text blocks, or a
// thought's summary.
func geminiInteractionsStepTextPaths(step gjson.Result, path string) []string {
	list := ""
	switch step.Get("type").String() {
	case "model_output":
		list = "content"
	case "thought":
		list = "summary"
	default:
		return nil
	}
	var paths []string
	for i, block := range step.Get(list).Array() {
		if block.Get("type").String() == "text" && block.Get("text").Type == gjson.String {
			paths = append(paths, path+"."+list+"."+strconv.Itoa(i)+".text")
		}
	}
	return paths
}

// geminiInteractionsTextSlots maps a Responses event delta to the step.delta or step.start event backing it.
// The blocks of a step.start stream as one delta.
func geminiInteractionsTextSlots(frame []byte, path []string) []string {
	if len(path) != 1 || path[0] != "delta" {
		return nil
	}
	parsed := gjson.ParseBytes(frame)
	if slot := geminiInteractionsDeltaTextPath(parsed); slot != "" {
		return []string{slot}
	}
	if parsed.Get("event_type").String() == "step.start" {
		return geminiInteractionsStepTextPaths(parsed.Get("step"), "step")
	}
	return nil
}

// geminiInteractionsCompletedSteps calls fn with each step a completion lists and its path.
func geminiInteractionsCompletedSteps(parsed gjson.Result, fn func(step gjson.Result, path string)) {
	if parsed.Get("event_type").String() != "interaction.completed" {
		return
	}
	for i, step := range parsed.Get("interaction.steps").Array() {
		fn(step, "interaction.steps."+strconv.Itoa(i))
	}
}

// geminiInteractionsWholeTextSlots are the text fields of the steps a completion lists.
func geminiInteractionsWholeTextSlots(frame []byte) []string {
	var paths []string
	geminiInteractionsCompletedSteps(gjson.ParseBytes(frame), func(step gjson.Result, path string) {
		paths = append(paths, geminiInteractionsStepTextPaths(step, path)...)
	})
	return paths
}

// geminiInteractionsArgumentObjects are the arguments of the function calls a completion lists.
func geminiInteractionsArgumentObjects(frame []byte) []string {
	var paths []string
	geminiInteractionsCompletedSteps(gjson.ParseBytes(frame), func(step gjson.Result, path string) {
		if step.Get("type").String() == "function_call" && step.Get("arguments").IsObject() {
			paths = append(paths, path+".arguments")
		}
	})
	return paths
}

// geminiInteractionsStreamedText collects what the passthrough reader reads of an Interactions stream: each model
// output step's text, from the text parts its start event carries and its text deltas, and each function call step's
// arguments, from its start event and its argument deltas (see interactionsArgumentsDelta). The answer text and call
// arguments a completion repeats whole are values of their own. Thought summaries are not collected.
func geminiInteractionsStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	index := rawStreamIndex(frame, "index")
	switch frame.Get("event_type").String() {
	case "step.start":
		switch frame.Get("step.type").String() {
		case "model_output":
			for _, path := range geminiInteractionsStepTextPaths(frame.Get("step"), "step") {
				pieces.add(rawStreamedValue{kind: "text", index: index}, frame.Get(path))
			}
		case "function_call":
			// A function call can start with its arguments whole; each of their strings is a value of its own.
			addWholeStrings(frame.Get("step.arguments"), pieces)
		}
	case "step.delta":
		switch delta := frame.Get("delta"); delta.Get("type").String() {
		case "text":
			pieces.add(rawStreamedValue{kind: "text", index: index}, delta.Get("text"))
		case "arguments_delta":
			pieces.add(rawStreamedValue{kind: "arguments", index: index}, interactionsArgumentsDelta(delta))
		}
	default:
		geminiInteractionsCompletedSteps(frame, func(step gjson.Result, path string) {
			switch step.Get("type").String() {
			case "model_output":
				for _, text := range geminiInteractionsStepTextPaths(step, path) {
					addWholeStrings(frame.Get(text), pieces)
				}
			case "function_call":
				addWholeStrings(frame.Get(path+".arguments"), pieces)
			}
		})
	}
}

// interactionsArgumentsDelta returns the argument fragment an Interactions arguments_delta carries: arguments on the
// Gemini API, partial_arguments on Vertex.
func interactionsArgumentsDelta(delta gjson.Result) gjson.Result {
	if arguments := delta.Get("arguments"); arguments.Exists() {
		return arguments
	}
	return delta.Get("partial_arguments")
}

// replicateStreamedText collects the Data of each output event.
func replicateStreamedText(frame gjson.Result, pieces rawStreamedPieces) {
	if frame.Get("Event").String() == "output" {
		pieces.add(rawStreamedValue{kind: "output"}, frame.Get("Data"))
	}
}
