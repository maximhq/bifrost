package schemas

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// BifrostDecisionRequest asks a list of questions about some evidence (Input).
// It is the one shape every decision route converts into and every provider
// converts out of: a route speaking another wire shape (Typesafe's
// named-question map, OpenAI's Decisions API) converts at its edge, and a
// provider that cannot express part of a request rejects or flattens it only
// on its own attempt.
type BifrostDecisionRequest struct {
	SafeguardStage   int                    `json:"-"` // Internal review requests never execute tools.
	Provider         ModelProvider          `json:"provider"`
	Model            string                 `json:"model"`
	Input            DecisionInput          `json:"input"`
	Questions        []DecisionQuestion     `json:"questions"`                   // in the order asked
	SafetyIdentifier *string                `json:"safety_identifier,omitempty"` // stable end-user identifier, forwarded by providers that accept one
	Fallbacks        []Fallback             `json:"fallbacks,omitempty"`
	RawRequestBody   []byte                 `json:"-"`
	ExtraParams      map[string]interface{} `json:"-"` // native extensions; sent only under the passthrough-extra-params flag

	// Prompt caching hints, forwarded by providers that cache prompts.
	PromptCacheKey     *string             `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions *PromptCacheOptions `json:"prompt_cache_options,omitempty"`
}

// GetRawRequestBody returns the raw request body for the decision request.
func (r *BifrostDecisionRequest) GetRawRequestBody() []byte {
	return r.RawRequestBody
}

// DecisionType identifies how a question is decided, and what an answer is.
type DecisionType string

const (
	// DecisionTypePredicate yields the probability that a condition is true.
	// Typesafe calls it "noul".
	DecisionTypePredicate DecisionType = "predicate"
	// DecisionTypeChoice yields one of the question's choices.
	DecisionTypeChoice DecisionType = "choice"
	// DecisionTypeScore yields a probability-weighted rubric score over the
	// question's level indexes, so it may fall between levels.
	DecisionTypeScore DecisionType = "score"
	// DecisionTypeBox yields the edges of a box around what the instructions
	// describe in an image. Typesafe serves it.
	DecisionTypeBox DecisionType = "box"
	// DecisionTypeLocate yields the spans of a text input that match the
	// instructions, as character offsets into the input. Perplexity's v1.3
	// deciders serve it; it takes no criteria, choices, or levels.
	DecisionTypeLocate DecisionType = "locate"
	// DecisionTypeRefusal marks a question the model declined to answer. It
	// only appears on answers.
	DecisionTypeRefusal DecisionType = "refusal"
)

// IsQuestionType reports whether the type is valid on a question.
func (t DecisionType) IsQuestionType() bool {
	return t == DecisionTypePredicate || t == DecisionTypeChoice || t == DecisionTypeScore || t == DecisionTypeBox || t == DecisionTypeLocate
}

// DecisionInput is the evidence a decision is judged on. At most one member is
// set: Text, Messages carrying text, image, and file parts, or Structured (a
// JSON object or array, such as a Typesafe state). None set is an explicit
// null, which providers that accept one forward as such.
//
// On the wire it is a string, an array of messages, an object, or null. An
// array always reads back as messages, so a structured array is written but
// never read; routes that accept array-shaped state build the input in Go.
type DecisionInput struct {
	Text       *string
	Messages   []DecisionInputMessage
	Structured interface{}
}

// IsEmpty reports whether no member is set, that is, whether the input is an
// explicit null.
func (in DecisionInput) IsEmpty() bool {
	return in.Text == nil && in.Messages == nil && in.Structured == nil
}

// Validate rejects an input with more than one member set.
func (in DecisionInput) Validate() error {
	set := 0
	for _, present := range []bool{in.Text != nil, in.Messages != nil, in.Structured != nil} {
		if present {
			set++
		}
	}
	if set > 1 {
		return fmt.Errorf("decision input carries more than one of text, messages, and structured input; send exactly one")
	}
	return nil
}

// HasAssetParts reports whether any message part is an asset: an image sent
// under an ID that the input, instructions, or criteria reference. Only
// Typesafe reads references; a provider that treats every image part as
// evidence must reject such a request rather than answer on the wrong images.
func (in DecisionInput) HasAssetParts() bool {
	for _, message := range in.Messages {
		for _, part := range message.Content.Parts {
			if part.IsAsset() {
				return true
			}
		}
	}
	return false
}

// HasFileParts reports whether any message or tool output part is an
// input_file.
func (in DecisionInput) HasFileParts() bool {
	for _, message := range in.Messages {
		parts := message.Content.Parts
		if message.Output != nil {
			parts = message.Output.Parts
		}
		for _, part := range parts {
			if part.Type == DecisionInputPartTypeFile {
				return true
			}
		}
	}
	return false
}

// NonTextPartType returns the type of the first message or tool output part
// that is not text (an image, or a part of a type Bifrost does not model, such
// as audio), "untyped" for a part sent without a type, or "" when every part
// is text, output text, a refusal, or JSON. A provider that reads only text or
// JSON must reject such a part rather than send its encoding as text, which
// would let the model answer without reading the evidence.
func (in DecisionInput) NonTextPartType() string {
	for _, message := range in.Messages {
		parts := message.Content.Parts
		if message.Output != nil {
			parts = message.Output.Parts
		}
		for _, part := range parts {
			if part.Type == "" {
				return "untyped"
			}
			if !part.IsTextual() {
				return part.Type
			}
		}
	}
	return ""
}

// MarshalJSON emits the set member, or null.
func (in DecisionInput) MarshalJSON() ([]byte, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	switch {
	case in.Text != nil:
		return Marshal(*in.Text)
	case in.Messages != nil:
		return Marshal(in.Messages)
	case in.Structured != nil:
		return Marshal(in.Structured)
	}
	return Marshal(nil)
}

// UnmarshalJSON reads a string as text, an array as messages, an object as
// structured input, and null as an empty input.
func (in *DecisionInput) UnmarshalJSON(data []byte) error {
	*in = DecisionInput{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := Unmarshal(trimmed, &text); err != nil {
			return err
		}
		in.Text = &text
		return nil
	case '[':
		var messages []DecisionInputMessage
		if err := Unmarshal(trimmed, &messages); err != nil {
			return fmt.Errorf("decision input array must be a list of messages: %w", err)
		}
		in.Messages = messages
		return nil
	case '{':
		var structured map[string]interface{}
		if err := Unmarshal(trimmed, &structured); err != nil {
			return err
		}
		in.Structured = structured
		return nil
	}
	return fmt.Errorf("decision input must be a string, an array of messages, or an object")
}

// Decision input item types. A message's type is optional; a tool call or
// tool output always states its own.
const (
	DecisionInputItemTypeMessage              = "message"
	DecisionInputItemTypeFunctionCall         = "function_call"           // carries Arguments
	DecisionInputItemTypeFunctionCallOutput   = "function_call_output"    // carries Output
	DecisionInputItemTypeCustomToolCall       = "custom_tool_call"        // carries Input
	DecisionInputItemTypeCustomToolCallOutput = "custom_tool_call_output" // carries Output
)

// DecisionInputMessage is one item of a decision input: a message (Type nil
// or "message") with Role, Content, and for an assistant Phase, or a tool call
// or tool output with the fields below, as OpenAI's Decisions API writes them.
// Type is kept as sent.
type DecisionInputMessage struct {
	Type    *string              `json:"type,omitempty"`
	Role    string               `json:"role,omitempty"`
	Content DecisionInputContent `json:"content,omitzero"`
	Phase   *string              `json:"phase,omitempty"` // assistant message: "commentary" or "final_answer"

	// Tool calls and tool outputs.
	ID        *string               `json:"id,omitempty"`
	CallID    *string               `json:"call_id,omitempty"` // a call's ID, which its output names
	Name      *string               `json:"name,omitempty"`
	Namespace *string               `json:"namespace,omitempty"`
	Arguments *string               `json:"arguments,omitempty"` // function_call
	Input     *string               `json:"input,omitempty"`     // custom_tool_call
	Output    *DecisionInputContent `json:"output,omitempty"`    // function_call_output, custom_tool_call_output
	Status    *string               `json:"status,omitempty"`
}

// DecisionInputContent is a message body or tool output: a text string, or an
// array of parts. Exactly one member is set.
type DecisionInputContent struct {
	Text  *string
	Parts []DecisionInputPart
}

// MarshalJSON emits the text string or the part array.
func (c DecisionInputContent) MarshalJSON() ([]byte, error) {
	if c.Text != nil && c.Parts != nil {
		return nil, fmt.Errorf("both decision message text and parts are set; only one should be non-nil")
	}
	if c.Text != nil {
		return Marshal(*c.Text)
	}
	if c.Parts != nil {
		return Marshal(c.Parts)
	}
	return Marshal(nil)
}

// UnmarshalJSON accepts a string or an array of parts.
func (c *DecisionInputContent) UnmarshalJSON(data []byte) error {
	*c = DecisionInputContent{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := Unmarshal(trimmed, &text); err == nil {
			c.Text = &text
			return nil
		}
	} else if trimmed[0] == '[' {
		var parts []DecisionInputPart
		err := Unmarshal(trimmed, &parts)
		if err == nil {
			scopeFileFields(parts)
			c.Parts = parts
			return nil
		}
		return fmt.Errorf("decision message content must be a string or an array of parts: %w", err)
	}
	return fmt.Errorf("decision message content must be a string or an array of parts")
}

// scopeFileFields keeps media fields only on the parts that can carry them.
func scopeFileFields(parts []DecisionInputPart) {
	for i := range parts {
		p := &parts[i]
		if p.Type != DecisionInputPartTypeFile {
			p.URL, p.Processing, p.Channels, p.SampleRate, p.VideoName = nil, nil, nil, nil, nil
			if p.Type != DecisionInputPartTypeImage {
				p.MimeType = nil
			}
		}
		if p.Type != DecisionInputPartTypeText && p.Type != DecisionInputPartTypeOutputText && p.Type != DecisionInputPartTypeImage {
			p.Annotations = nil
		}
	}
}

// Decision input part types.
const (
	// DecisionInputPartTypeText is a text part.
	DecisionInputPartTypeText = "input_text"
	// DecisionInputPartTypeImage is an image part: a base64 data URL or an
	// HTTP(S) URL.
	DecisionInputPartTypeImage = "input_image"
	// DecisionInputPartTypeJSON is a JSON part: an object or array, in Data.
	DecisionInputPartTypeJSON = "input_json"
	// DecisionInputPartTypeOutputText is an assistant message's text, in Text.
	DecisionInputPartTypeOutputText = "output_text"
	// DecisionInputPartTypeRefusal is an assistant message's refusal, in
	// Refusal.
	DecisionInputPartTypeRefusal = "refusal"
	// DecisionInputPartTypeFile is a file part: a PDF, audio, or video file
	// whose media type is in MimeType. Its bytes are in Data, or in the
	// multipart file part Name names, or it is fetched from URL.
	DecisionInputPartTypeFile = "input_file"
)

// DecisionInputPart is one content part of a decision input message or tool
// output: text, output text, a refusal, JSON, an image, or a file. A part of
// another type keeps only its type, by which providers reject it. Text is a
// string, or a structured value that Typesafe-family models read as given.
//
// ID is read only by Typesafe; every other provider rejects a part with an ID.
// An image part with an ID is an asset: it is not evidence itself, but
// Typesafe places it wherever the ID is written in the input, instructions, or
// criteria. The asset's file is in Data (base64 on the wire), and its format
// is read from the bytes.
//
// Data and Name carry a file's bytes for an asset or an input_file: in Data,
// base64 on the wire, or in a multipart request's file part named by Name,
// whose bytes the route moves into Data. An asset with a Name is sent to
// Typesafe as a file part again under the same name. Data holds an input_json
// part's object or array instead (see DecisionData). An image URI without an extension can
// supply MimeType explicitly. VideoName labels the video independently of Name.
type DecisionInputPart struct {
	Type     string        `json:"type"`
	Text     *DecisionText `json:"text,omitempty"`
	ImageURL *string       `json:"image_url,omitempty"` // inline image: base64 data URL or HTTP(S) URL
	Detail   *string       `json:"detail,omitempty"`    // image, video, or document resolution
	ID       *string       `json:"id,omitempty"`        // Typesafe asset reference
	Data     DecisionData  `json:"data,omitzero"`       // an asset's or input_file's bytes, or input_json's object or array
	Name     *string       `json:"name,omitempty"`      // multipart file part holding the bytes
	URL      *string       `json:"url,omitempty"`       // input_file: HTTPS URL or provider file URI to fetch it from
	MimeType *string       `json:"mime_type,omitempty"` // required for files, optional for image URLs

	Processing  *DecisionMediaProcessing                      `json:"processing,omitempty"`
	Channels    *int                                          `json:"channels,omitempty"`
	SampleRate  *int                                          `json:"sample_rate,omitempty"`
	VideoName   *string                                       `json:"video_name,omitempty"`
	Annotations []ResponsesOutputMessageContentTextAnnotation `json:"annotations,omitempty"`

	Refusal               *string                `json:"refusal,omitempty"`                 // refusal part
	PromptCacheBreakpoint *PromptCacheBreakpoint `json:"prompt_cache_breakpoint,omitempty"` // text or image part ending a cacheable prefix
}

// DecisionMediaProcessing selects a portion of a file. Audio uses only the
// offsets from VideoMetadata. Video can also specify FPS and content layers.
type DecisionMediaProcessing struct {
	Type string `json:"type,omitempty"`
	*VideoMetadata
	ContentLayers      []string                    `json:"content_layers,omitempty"`
	PageOptions        *DecisionPageOptions        `json:"page_options,omitempty"`
	SpreadsheetOptions *DecisionSpreadsheetOptions `json:"spreadsheet_options,omitempty"`
}

// UnmarshalJSON accepts a processing mode or an object with processing options.
func (p *DecisionMediaProcessing) UnmarshalJSON(data []byte) error {
	type options DecisionMediaProcessing
	if raw := bytes.TrimSpace(data); len(raw) > 0 && raw[0] == '"' {
		*p = DecisionMediaProcessing{}
		return Unmarshal(raw, &p.Type)
	}
	return Unmarshal(data, (*options)(p))
}

// DecisionPageOptions selects an inclusive, one-based page range and its layers.
type DecisionPageOptions struct {
	StartPage     *int     `json:"start_page,omitempty"`
	EndPage       *int     `json:"end_page,omitempty"`
	ContentLayers []string `json:"content_layers,omitempty"`
}

// DecisionSpreadsheetOptions selects a one-based sheet and an A1 cell range.
type DecisionSpreadsheetOptions struct {
	SheetIndex    *int     `json:"sheet_index,omitempty"`
	VisibleCells  *string  `json:"visible_cells,omitempty"`
	ContentLayers []string `json:"content_layers,omitempty"`
}

// DecisionData is a part's "data", which part types send under the same key:
// a file (File, base64 on the wire) for a Typesafe asset or an input_file, or
// an input_json part's object or array of objects (Structured). At most one
// member is set.
type DecisionData struct {
	File       []byte
	Structured interface{}
}

// MarshalJSON writes the file as base64, or the structured value with sorted
// keys, so the same value is always sent as the same bytes.
func (d DecisionData) MarshalJSON() ([]byte, error) {
	if d.File != nil && d.Structured != nil {
		return nil, fmt.Errorf("both decision part file and structured data are set; only one should be non-nil")
	}
	if d.Structured != nil {
		return MarshalSorted(d.Structured)
	}
	return Marshal(d.File)
}

// UnmarshalJSON reads an object or array as a structured value, keeping every
// number exactly, and a string as a base64 file. A data URL is rejected by
// name: the file's media type has a field of its own, so data is plain base64.
func (d *DecisionData) UnmarshalJSON(data []byte) error {
	*d = DecisionData{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.UseNumber()
		return decoder.Decode(&d.Structured)
	}
	if bytes.HasPrefix(trimmed, []byte(`"data:`)) {
		return fmt.Errorf("data must be the file base64-encoded, not a data URL")
	}
	return Unmarshal(trimmed, &d.File)
}

// IsAsset reports whether the part is an image sent by reference.
func (p DecisionInputPart) IsAsset() bool {
	return p.Type == DecisionInputPartTypeImage && p.ID != nil
}

// ValidateFile checks an input_file part: its media type is set and is not an
// image, which is sent as an input_image, and its bytes come from exactly one
// of data (or the multipart file part name names, already moved into data) and
// url. Whether a provider reads that media type is the provider's check.
func (p DecisionInputPart) ValidateFile() error {
	if p.MimeType == nil || strings.TrimSpace(*p.MimeType) == "" {
		return fmt.Errorf("input_file part requires mime_type, the file's media type")
	}
	if strings.HasPrefix(strings.ToLower(*p.MimeType), "image/") {
		return fmt.Errorf("input_file part has image type %q; send images as input_image parts", *p.MimeType)
	}
	if p.Data.Structured != nil {
		return fmt.Errorf("input_file data must be the file base64-encoded")
	}
	hasData, hasURL := len(p.Data.File) > 0, p.URL != nil && *p.URL != ""
	switch {
	case hasData && hasURL:
		return fmt.Errorf("input_file part sends both data and url; send one")
	case hasData || hasURL:
		return nil
	case p.Name != nil:
		return fmt.Errorf("input_file part names file part %q, which needs a multipart request", *p.Name)
	}
	return fmt.Errorf("input_file part requires data, url, or a multipart file part named by name")
}

// IsTextual reports whether the part is read as text: input or output text, a
// refusal, or JSON.
func (p DecisionInputPart) IsTextual() bool {
	switch p.Type {
	case DecisionInputPartTypeText, DecisionInputPartTypeOutputText, DecisionInputPartTypeRefusal, DecisionInputPartTypeJSON:
		return true
	}
	return false
}

// DecisionQuestion is one question of a decision request. Name is optional;
// answers carry it back. Criteria applies to predicate questions only, Choices
// to choice questions, and Levels to score questions.
type DecisionQuestion struct {
	Type         DecisionType      `json:"type"`
	Name         *string           `json:"name,omitempty"`
	Instructions *DecisionText     `json:"instructions,omitempty"`
	Criteria     *DecisionCriteria `json:"criteria,omitempty"`
	Choices      []DecisionChoice  `json:"choices,omitempty"`
	Levels       []DecisionLevel   `json:"levels,omitempty"`
}

// DecisionText is a piece of question text: a string, or a structured value
// (an object or array) that Typesafe-family models accept as given and other
// providers receive as JSON text. At most one member is set; with neither set
// it is an explicit null.
type DecisionText struct {
	Text       *string
	Structured interface{}
}

// NewDecisionText returns a DecisionText holding text.
func NewDecisionText(text string) *DecisionText {
	return &DecisionText{Text: &text}
}

// Value returns the text, the structured value, or nil, for a provider that
// sends it on as a plain JSON value.
func (t *DecisionText) Value() interface{} {
	if t == nil {
		return nil
	}
	if t.Text != nil {
		return *t.Text
	}
	return t.Structured
}

// MarshalJSON emits the text, the structured value, or null.
func (t DecisionText) MarshalJSON() ([]byte, error) {
	if t.Text != nil && t.Structured != nil {
		return nil, fmt.Errorf("both decision text and structured value are set; only one should be non-nil")
	}
	return Marshal(t.Value())
}

// UnmarshalJSON reads a string as text and an object or array as a structured
// value; null leaves both empty. Any other value is rejected.
func (t *DecisionText) UnmarshalJSON(data []byte) error {
	*t = DecisionText{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := Unmarshal(trimmed, &text); err != nil {
			return err
		}
		t.Text = &text
		return nil
	case '{', '[':
		var structured interface{}
		if err := Unmarshal(trimmed, &structured); err != nil {
			return err
		}
		t.Structured = structured
		return nil
	}
	return fmt.Errorf("decision text must be a string, object, or array")
}

// DecisionCriteria describes a predicate question's outcomes. Typesafe-family
// models read it; other providers fold it into the instructions. A nil side
// was not sent; a side that is an empty DecisionText was sent as null and is
// forwarded as null.
type DecisionCriteria struct {
	True  *DecisionText `json:"true,omitempty"`
	False *DecisionText `json:"false,omitempty"`
}

// UnmarshalJSON decodes the two sides, keeping a side sent as null apart from
// an absent one. A plain decode sets a null pointer field to nil without
// consulting DecisionText, which would forward {"false": null} to Typesafe as
// if "false" had not been sent; the map form keeps it, and so must this.
// Keys other than "true" and "false" are ignored.
func (c *DecisionCriteria) UnmarshalJSON(data []byte) error {
	var sides map[string]json.RawMessage
	if err := Unmarshal(data, &sides); err != nil {
		return err
	}
	*c = DecisionCriteria{}
	for key, side := range map[string]**DecisionText{"true": &c.True, "false": &c.False} {
		raw, present := sides[key]
		if !present {
			continue
		}
		text := &DecisionText{}
		if err := text.UnmarshalJSON(raw); err != nil {
			return fmt.Errorf("criteria %q: %w", key, err)
		}
		*side = text
	}
	return nil
}

// DecisionChoice is one selectable value of a choice question. Value is a
// string or a boolean; Description is optional.
type DecisionChoice struct {
	Value       DecisionScalar `json:"value"`
	Description *DecisionText  `json:"description,omitempty"`
}

// Key is the choice's option name for a provider that keys choices by name:
// the string itself, or "true" or "false" for a boolean.
func (c DecisionChoice) Key() (string, error) {
	switch {
	case c.Value.Str != nil && c.Value.Bool == nil && c.Value.Num == nil:
		return *c.Value.Str, nil
	case c.Value.Bool != nil && c.Value.Str == nil && c.Value.Num == nil:
		return strconv.FormatBool(*c.Value.Bool), nil
	}
	return "", fmt.Errorf("choice value must be exactly one of a string or a boolean")
}

// DecisionLevel is one ordered level of a score question. Label names the
// level; a level written without one is labelled by its index. Description is
// optional.
type DecisionLevel struct {
	Label       string        `json:"label"`
	Description *DecisionText `json:"description,omitempty"`
}

// DecisionQuestionNames returns a distinct name for each question, in order:
// its own name, or "question_<position>" for an unnamed one, suffixed until it
// collides with no other name. Providers that key questions by name send them
// under these names and match answers back by them; the names are
// deterministic, so recomputing them gives the same result. A name used by
// more than one question is an error, since their answers could not be told
// apart.
func DecisionQuestionNames(questions []DecisionQuestion) ([]string, error) {
	names := make([]*string, len(questions))
	for i, question := range questions {
		names[i] = question.Name
	}
	return assignDecisionNames(names)
}

// DecisionAnswerNames returns a distinct name for each answer, in order: its
// own name, or the name DecisionQuestionNames gives an unnamed question at the
// same position. Answers whose names repeat keep the first; the rest take
// generated names, since a response is rendered rather than rejected.
func DecisionAnswerNames(answers []DecisionAnswer) []string {
	names := make([]*string, len(answers))
	seen := make(map[string]struct{}, len(answers))
	for i, answer := range answers {
		if answer.Name == nil {
			continue
		}
		if _, repeated := seen[*answer.Name]; repeated {
			continue
		}
		seen[*answer.Name] = struct{}{}
		names[i] = answer.Name
	}
	assigned, _ := assignDecisionNames(names)
	return assigned
}

// assignDecisionNames names each position: its own name when it has one, or a
// generated "question_<position>" that collides with no other name. A name
// given to more than one position is an error.
func assignDecisionNames(names []*string) ([]string, error) {
	taken := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == nil {
			continue
		}
		if _, seen := taken[*name]; seen {
			return nil, fmt.Errorf("question name %q is used more than once", *name)
		}
		taken[*name] = struct{}{}
	}
	assigned := make([]string, len(names))
	for i, name := range names {
		if name != nil {
			assigned[i] = *name
			continue
		}
		candidate := fmt.Sprintf("question_%d", i+1)
		for suffix := 2; ; suffix++ {
			if _, seen := taken[candidate]; !seen {
				break
			}
			candidate = fmt.Sprintf("question_%d_%d", i+1, suffix)
		}
		taken[candidate] = struct{}{}
		assigned[i] = candidate
	}
	return assigned, nil
}

// DecisionScalar is a JSON string, boolean, or number. Choice values are a
// string or a boolean; the value of a score probability entry is a number.
type DecisionScalar struct {
	Str  *string
	Bool *bool
	Num  *float64
}

// Key is the scalar as a distribution key: the string, "true"/"false", or the
// number in decimal form. A scalar with no value has none.
func (s DecisionScalar) Key() (string, bool) {
	switch {
	case s.Str != nil:
		return *s.Str, true
	case s.Bool != nil:
		return strconv.FormatBool(*s.Bool), true
	case s.Num != nil:
		return strconv.FormatFloat(*s.Num, 'f', -1, 64), true
	}
	return "", false
}

// MarshalJSON emits whichever member is set, or null when none is.
func (s DecisionScalar) MarshalJSON() ([]byte, error) {
	set := 0
	for _, present := range []bool{s.Str != nil, s.Bool != nil, s.Num != nil} {
		if present {
			set++
		}
	}
	if set > 1 {
		return nil, fmt.Errorf("decision scalar has more than one value set; only one should be non-nil")
	}
	switch {
	case s.Str != nil:
		return Marshal(*s.Str)
	case s.Bool != nil:
		return Marshal(*s.Bool)
	case s.Num != nil:
		return Marshal(*s.Num)
	}
	return Marshal(nil)
}

// UnmarshalJSON decodes a JSON string, boolean, or number and rejects any
// other shape.
func (s *DecisionScalar) UnmarshalJSON(data []byte) error {
	*s = DecisionScalar{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var str string
	if err := Unmarshal(trimmed, &str); err == nil {
		s.Str = &str
		return nil
	}
	var b bool
	if err := Unmarshal(trimmed, &b); err == nil {
		s.Bool = &b
		return nil
	}
	var n float64
	if err := Unmarshal(trimmed, &n); err == nil {
		s.Num = &n
		return nil
	}
	return fmt.Errorf("decision scalar must be a string, boolean, or number")
}

// DecisionProbability is one entry of an answer's probability distribution. For
// a choice answer Value is the option value; for a score answer it is the
// numeric level index and Label names the level.
type DecisionProbability struct {
	Value       DecisionScalar `json:"value"`
	Label       *string        `json:"label,omitempty"`
	Probability float64        `json:"probability"`
}

// DecisionAnswer is one answer of a decision response, in the order of the
// request's questions. Which of Probability, Choice, Score, Box, and Spans is
// set follows Type; a refusal carries only Type and Name. Confidence, Probabilities, and
// Legend carry per-answer metadata when the provider supplies it; Legend
// echoes each score level's description verbatim, keyed by level index.
type DecisionAnswer struct {
	Type          DecisionType          `json:"type"`
	Name          *string               `json:"name,omitempty"`
	Probability   *float64              `json:"probability,omitempty"`
	Choice        *DecisionScalar       `json:"choice,omitempty"`
	Score         *float64              `json:"score,omitempty"`
	Probabilities []DecisionProbability `json:"probabilities,omitempty"`
	Confidence    *float64              `json:"confidence,omitempty"`
	Legend        map[string]any        `json:"legend,omitempty"`
	Box           *DecisionBox          `json:"box,omitempty"`
	// Spans is a locate answer's matches. It is a pointer so that a locate
	// answer with no match keeps "spans": [] on the wire while every other
	// answer type omits the key.
	Spans *[]DecisionSpan `json:"spans,omitempty"`

	// Laya-specific fields
	AnswerConfidence    *float64        `json:"answer_confidence,omitempty"`    // calibrated probability of the reported answer
	Action              json.RawMessage `json:"action,omitempty"`               // action head, e.g. {"act_probability":1.0}; passed through untouched
	Abstention          *string         `json:"abstention,omitempty"`           // "passed" | "abstained" | "unevaluated" when min_confidence is set
	AbstentionThreshold *float64        `json:"abstention_threshold,omitempty"` // the min_confidence the answer was gated on
	LowConfidence       *bool           `json:"low_confidence,omitempty"`       // answer_confidence fell below abstention_threshold
}

// DecisionBox is a box answer: each edge a fraction from 0 to 1 of the image's
// height (Top, Bottom) or width (Left, Right), measured from the top-left.
type DecisionBox struct {
	Top    float64 `json:"top"`
	Bottom float64 `json:"bottom"`
	Left   float64 `json:"left"`
	Right  float64 `json:"right"`
}

// DecisionSpan is one match of a locate answer: Text is the input from Start
// to End, offsets in Unicode characters (code points) with End exclusive, as
// the provider reported them. Score is the provider's certainty for the span.
// Spans are passed through as received; nothing recomputes or normalizes them,
// so the offsets stay valid against the exact input that was sent. A span found
// in web search evidence has SearchResult set, and Text, Start, and End then
// refer to that result's snippet instead of the input.
type DecisionSpan struct {
	Text         string   `json:"text"`
	Start        int      `json:"start"`
	End          int      `json:"end"`
	Score        *float64 `json:"score,omitempty"`
	SearchResult *int     `json:"search_result,omitempty"` // index into the response's SearchResults
}

// BifrostDecisionResponse represents the response from a decision request.
// Answers follow the request's question order.
type BifrostDecisionResponse struct {
	ID             string                     `json:"id,omitempty"`
	Model          string                     `json:"model"`
	Answers        []DecisionAnswer           `json:"answers"`
	Usage          *BifrostLLMUsage           `json:"usage,omitempty"`
	ExtraFields    BifrostResponseExtraFields `json:"extra_fields"`
	NativeResponse json.RawMessage            `json:"-"` // provider body verbatim for native drop-in routes; never serialized

	// Laya-specific fields
	Routing json.RawMessage `json:"routing,omitempty"` // checkpoint routing report (model, reason, detection); passed through untouched

	// Perplexity-specific fields
	SearchResults *[]SearchResult `json:"search_results,omitempty"` // web_grounding evidence; a pointer so "no evidence" stays []
}
