package typesafe

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// Typesafe question types accepted by POST /v1/systemone.
const (
	TypesafeQuestionTypeNoul   = "noul"
	TypesafeQuestionTypeChoice = "choice"
	TypesafeQuestionTypeScore  = "score"
	TypesafeQuestionTypeBox    = "box"
)

// TypesafeQuestion is one named question in a systemone request.
type TypesafeQuestion struct {
	Type         string      `json:"type"`
	Instructions interface{} `json:"instructions,omitempty"` // string, object, array, or absent
	Criteria     interface{} `json:"criteria,omitempty"`     // map for noul/choice, ordered array for score; null descriptions allowed

	position    int // zero for questions from unordered Go maps
	choiceOrder []string
}

// UnmarshalJSON decodes a question, reading "kind" as the type when "type" is
// absent: the deprecated /v1/decisions map body writes this same question
// with "kind", and it is decoded through this type.
func (q *TypesafeQuestion) UnmarshalJSON(data []byte) error {
	type alias TypesafeQuestion
	var decoded struct {
		alias
		Kind string `json:"kind"`
	}
	if err := sonic.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*q = TypesafeQuestion(decoded.alias)
	if q.Type == "" {
		q.Type = decoded.Kind
	}
	if q.Type == TypesafeQuestionTypeChoice {
		// The decoder uses the last matching field, even when it is null.
		var raw gjson.Result
		gjson.ParseBytes(data).ForEach(func(key, value gjson.Result) bool {
			if strings.EqualFold(key.String(), "criteria") {
				raw = value
			}
			return true
		})
		if raw.IsObject() {
			raw.ForEach(func(key, _ gjson.Result) bool {
				q.choiceOrder = append(q.choiceOrder, key.String())
				return true
			})
		}
	}
	return nil
}

// MarshalJSON writes choice labels in caller order while keeping Criteria
// usable as an ordinary Go map.
func (q TypesafeQuestion) MarshalJSON() ([]byte, error) {
	type alias TypesafeQuestion
	if len(q.choiceOrder) == 0 {
		return schemas.MarshalSorted(alias(q))
	}
	if criteria, ok := q.Criteria.(map[string]any); ok {
		q.Criteria = q.orderedChoices(criteria)
	}
	return schemas.MarshalSorted(alias(q))
}

func (q TypesafeQuestion) orderedChoices(criteria map[string]any) *schemas.OrderedMap {
	ordered := schemas.NewOrderedMapWithCapacity(len(criteria))
	for _, key := range q.choiceOrder {
		if description, ok := criteria[key]; ok {
			ordered.Set(key, description)
		}
	}
	if ordered.Len() < len(criteria) {
		for _, key := range slices.Sorted(maps.Keys(criteria)) {
			if _, exists := ordered.Get(key); !exists {
				ordered.Set(key, criteria[key])
			}
		}
	}
	return ordered
}

// TypesafeQuestions keeps JSON question order while supporting map lookup.
// Go maps without an input order fall back to alphabetical order.
type TypesafeQuestions map[string]TypesafeQuestion

func (q *TypesafeQuestions) UnmarshalJSON(data []byte) error {
	var questions map[string]TypesafeQuestion
	if err := sonic.Unmarshal(data, &questions); err != nil {
		return err
	}
	position := 0
	gjson.ParseBytes(data).ForEach(func(key, _ gjson.Result) bool {
		name := key.String()
		question, ok := questions[name]
		if ok {
			position++
			question.position = position
			questions[name] = question
		}
		return true
	})
	*q = questions
	return nil
}

func (q TypesafeQuestions) namesInOrder() []string {
	names := slices.Collect(maps.Keys(q))
	slices.SortFunc(names, func(a, b string) int {
		if order := cmp.Compare(q[a].position, q[b].position); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	return names
}

func (q TypesafeQuestions) MarshalJSON() ([]byte, error) {
	if q == nil {
		return []byte("null"), nil
	}
	ordered := schemas.NewOrderedMapWithCapacity(len(q))
	for _, name := range q.namesInOrder() {
		ordered.Set(name, q[name])
	}
	return ordered.MarshalJSON()
}

// TypesafeDecisionRequest is the body of POST /v1/systemone.
type TypesafeDecisionRequest struct {
	State       interface{}              `json:"state"`
	Model       string                   `json:"model"`
	Questions   TypesafeQuestions        `json:"questions"`
	Assets      map[string]TypesafeAsset `json:"assets,omitempty"` // images keyed by the reference written where each belongs
	ExtraParams map[string]interface{}   `json:"-"`                // native extensions, merged onto the wire by the provider
	stateSet    bool                     // "state" key present on decode; keeps an explicit null distinct from absent
}

// TypesafeAsset is one image of a systemone request: base64 in DataBase64, or,
// in a multipart request, the file part named by Part.
type TypesafeAsset struct {
	Type       string `json:"type,omitempty"` // "image" when sent
	Format     string `json:"format,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Part       string `json:"part,omitempty"`
	Data       []byte `json:"-"` // bytes of the multipart file part named by Part
}

// typesafeDecisionRequestKnownFields are the modelled top-level keys; anything
// else is a native extension carried in ExtraParams.
var typesafeDecisionRequestKnownFields = map[string]bool{
	"state":     true,
	"model":     true,
	"questions": true,
	"assets":    true,
}

// UnmarshalJSON decodes the modelled fields, records whether "state" was
// present, and captures unknown top-level properties verbatim (compacted) so
// they can be forwarded losslessly.
func (r *TypesafeDecisionRequest) UnmarshalJSON(data []byte) error {
	type alias TypesafeDecisionRequest
	decoded := struct {
		*alias
		State sonic.NoCopyRawMessage `json:"state"`
	}{alias: (*alias)(r)}
	if err := sonic.Unmarshal(data, &decoded); err != nil {
		return err
	}
	state, err := DecodeDecisionState(decoded.State)
	if err != nil {
		return err
	}
	r.State = state
	r.stateSet = len(decoded.State) != 0
	r.ExtraParams = nil
	gjson.ParseBytes(data).ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		if typesafeDecisionRequestKnownFields[name] {
			return true
		}
		if r.ExtraParams == nil {
			r.ExtraParams = make(map[string]interface{})
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(value.Raw)); err == nil {
			r.ExtraParams[name] = json.RawMessage(buf.Bytes())
		} else {
			r.ExtraParams[name] = json.RawMessage(value.Raw)
		}
		return true
	})
	return nil
}

// DecodeDecisionState keeps arrays and objects as compact JSON so callers keep
// their field order and numeric precision without allocating an intermediate
// map or array. Strings and other scalars retain their decoded Go representation.
func DecodeDecisionState(raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '{' || raw[0] == '[' {
		var compact bytes.Buffer
		compact.Grow(len(raw))
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		return schemas.OrderedDecisionJSON(compact.Bytes()), nil
	}
	var state any
	if err := sonic.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	return state, nil
}

// GetExtraParams implements providerUtils.RequestBodyWithExtraParams: the
// native extensions the SDK forwarded, merged onto the wire body by
// CheckContextAndGetRequestBody when passthrough is enabled.
func (r *TypesafeDecisionRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// TypesafeAnswer is one answer in a systemone response. Exactly one of Noul,
// Choice, Score, or Box is set, matching Type.
type TypesafeAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        *string            `json:"choice,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	// Legend echoes each score level's description verbatim (string, object,
	// or array), keyed by level number.
	Legend     map[string]any `json:"legend,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Box        *TypesafeBox   `json:"box,omitempty"`

	// Laya-specific fields
	AnswerConfidence    *float64        `json:"answer_confidence,omitempty"`
	Action              json.RawMessage `json:"action,omitempty"`
	Abstention          *string         `json:"abstention,omitempty"`
	AbstentionThreshold *float64        `json:"abstention_threshold,omitempty"`
	LowConfidence       *bool           `json:"low_confidence,omitempty"`
}

// TypesafeBox is a box answer's edges, each a fraction from 0 to 1 of the
// image's height (top, bottom) or width (left, right), from the top-left.
type TypesafeBox struct {
	Top    float64 `json:"top"`
	Bottom float64 `json:"bottom"`
	Left   float64 `json:"left"`
	Right  float64 `json:"right"`
}

// TypesafeUsage reports token consumption. Typesafe bills input tokens only.
type TypesafeUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`

	// Laya-specific fields
	StateTokens        *int     `json:"state_tokens,omitempty"`
	StateTokensDropped *int     `json:"state_tokens_dropped,omitempty"`
	Truncated          *bool    `json:"truncated,omitempty"`
	TruncatedQuestions []string `json:"truncated_questions,omitempty"`
}

// TypesafeDecisionResponse is the body of a successful systemone response.
type TypesafeDecisionResponse struct {
	Model   string                    `json:"model"`
	Answers map[string]TypesafeAnswer `json:"answers"`
	Usage   *TypesafeUsage            `json:"usage,omitempty"`

	// Laya-specific fields
	Routing json.RawMessage `json:"routing,omitempty"`
}

// TypesafeError is the JSON error body Typesafe returns on 400/401/422/429/529.
type TypesafeError struct {
	Message string      `json:"message,omitempty"`
	Detail  interface{} `json:"detail,omitempty"` // string, {error_type, message} object, or validation array
	Error   *struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
	Errors []TypesafeEnvelopeError `json:"errors,omitempty"` // Cloudflare Workers AI REST envelope
}

// TypesafeEnvelopeError is one entry of the errors array in a Cloudflare
// Workers AI REST envelope, which serves Jev-compatible models such as Clef.
type TypesafeEnvelopeError struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}
