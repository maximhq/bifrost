// Package traceingest receives traces pushed by observability SDKs (Braintrust, Langfuse, Arize,
// any OTLP exporter), folds them into the trace store, and links them to the gateway calls they
// describe. The HTTP adapters that speak each vendor's wire format live in the transport.
package traceingest

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// SpanPart is one received piece of a span, already mapped onto Bifrost's own field names. An SDK
// may send a span whole (OTLP) or as a base row followed by merge rows (Braintrust, Langfuse
// events). An empty field means "this part does not say", never "clear it".
//
// Every vendor attribute with no field of its own is kept in Attributes, so nothing an SDK sent is
// dropped by the mapping.
//
// IsMerge marks a partial update of a span whose base row is sent separately. Upsert marks a
// complete row that is laid over the stored span instead of replacing it, such as a Langfuse
// trace-create, which the SDKs send again to update a trace. DefaultStartTime is the start used
// only when no part sets StartTime (an event's own time). CompletionStartTime is when the first
// token arrived; time to first token is computed from it after the parts fold, since it can come in
// a later update than the start.
type SpanPart struct {
	TraceID             string     `json:"trace_id"`
	SpanID              string     `json:"span_id"`
	ParentSpanIDs       []string   `json:"parent_span_ids,omitempty"`
	RowID               string     `json:"row_id,omitempty"`
	IsMerge             bool       `json:"is_merge,omitempty"`              // a partial update of a span sent whole elsewhere
	Upsert              bool       `json:"upsert,omitempty"`                // a complete row laid over the stored span
	DefaultStartTime    *time.Time `json:"default_start_time,omitempty"`    // the start when no part sets StartTime
	CompletionStartTime *time.Time `json:"completion_start_time,omitempty"` // when the first token arrived

	Name      string     `json:"name,omitempty"`
	Kind      string     `json:"kind,omitempty"`
	Status    string     `json:"status,omitempty"`
	Error     string     `json:"error,omitempty"`
	StartTime *time.Time `json:"start_time,omitempty"`
	EndTime   *time.Time `json:"end_time,omitempty"`

	Input    any `json:"input,omitempty"`
	Output   any `json:"output,omitempty"`
	Expected any `json:"expected,omitempty"`

	Metadata   map[string]any `json:"metadata,omitempty"`
	Tags       []string       `json:"tags,omitempty"`
	Attributes map[string]any `json:"attributes,omitempty"`

	Model             string   `json:"model,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	PromptTokens      int      `json:"prompt_tokens,omitempty"`
	CompletionTokens  int      `json:"completion_tokens,omitempty"`
	TotalTokens       int      `json:"total_tokens,omitempty"`
	CachedReadTokens  int      `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens int      `json:"cached_write_tokens,omitempty"`
	ReasoningTokens   int      `json:"reasoning_tokens,omitempty"`
	Cost              *float64 `json:"cost,omitempty"` // only a cost the SDK itself reported
	TimeToFirstToken  *float64 `json:"time_to_first_token_ms,omitempty"`

	SessionID          string `json:"session_id,omitempty"`
	UserID             string `json:"user_id,omitempty"`
	Environment        string `json:"environment,omitempty"`
	ExperimentID       string `json:"experiment_id,omitempty"`
	DatasetID          string `json:"dataset_id,omitempty"`
	ProviderResponseID string `json:"provider_response_id,omitempty"`

	Scores   map[string]float64 `json:"scores,omitempty"`   // sent on the span row; they become rows of their own
	Comments []string           `json:"comments,omitempty"` // as Scores

	ReceivedAt time.Time `json:"-"` // set from the stored part, not from the payload
	ID         string    `json:"-"` // as ReceivedAt

	contentAttributes []string // keys of Attributes that hold content, removed when content is hidden
	eventsKey         string   // key of Attributes the span events are stored under; empty means "events"
	linksKey          string   // key of Attributes the span links are stored under; empty means no links
	linkContentKeys   []string // keys of a link's attributes that hold content, as for the span's own
}

// eventsAttribute is the key of Attributes the span events are stored under.
func (p *SpanPart) eventsAttribute() string {
	if p.eventsKey != "" {
		return p.eventsKey
	}
	return "events"
}

// mapLinkAttributes replaces the attributes of every stored span link in attributes with what
// rewrite returns for them. The links are copied, so the maps the part was built from are not
// changed.
func (p *SpanPart) mapLinkAttributes(attributes map[string]any, rewrite func(map[string]any) map[string]any) {
	if p.linksKey == "" || len(p.linkContentKeys) == 0 {
		return
	}
	links, ok := attributes[p.linksKey].([]any)
	if !ok {
		return
	}
	rewritten := make([]any, len(links))
	for i, link := range links {
		if fields, isMap := link.(map[string]any); isMap {
			if linkAttributes, hasAttributes := fields["attributes"].(map[string]any); hasAttributes {
				copied := maps.Clone(fields)
				copied["attributes"] = rewrite(linkAttributes)
				link = copied
			}
		}
		rewritten[i] = link
	}
	attributes[p.linksKey] = rewritten
}

// hideContent removes everything that carries content: the input, output and expected value, the
// content attributes the mapping kept unused, the attributes of span events, which carry the
// messages of older GenAI instrumentation, and the content keys of link attributes. Event names and
// times are kept.
func (p *SpanPart) hideContent() {
	p.Input, p.Output, p.Expected = nil, nil, nil
	if len(p.Attributes) == 0 {
		return
	}
	attributes := make(map[string]any, len(p.Attributes))
	for key, value := range p.Attributes {
		if !slices.Contains(p.contentAttributes, key) {
			attributes[key] = value
		}
	}
	p.mapLinkAttributes(attributes, func(linkAttributes map[string]any) map[string]any {
		kept := make(map[string]any, len(linkAttributes))
		for key, value := range linkAttributes {
			if !slices.Contains(p.linkContentKeys, key) {
				kept[key] = value
			}
		}
		return kept
	})
	if events, ok := attributes[p.eventsAttribute()].([]any); ok {
		kept := make([]any, len(events))
		for i, event := range events {
			if fields, isMap := event.(map[string]any); isMap {
				kept[i] = map[string]any{"name": fields["name"], "time": fields["time"]}
			} else {
				kept[i] = event
			}
		}
		attributes[p.eventsAttribute()] = kept
	}
	p.Attributes = attributes
	p.contentAttributes = nil
}

// MaskContent rewrites everything hideContent would remove with mask: the input, output and
// expected value, the metadata, the content attributes the mapping kept unused, and the attributes
// of span events.
func (p *SpanPart) MaskContent(mask func(any) any) {
	p.Input, p.Output, p.Expected = mask(p.Input), mask(p.Output), mask(p.Expected)
	if masked, ok := mask(p.Metadata).(map[string]any); ok {
		p.Metadata = masked
	}
	if len(p.Attributes) == 0 {
		return
	}
	attributes := make(map[string]any, len(p.Attributes))
	for key, value := range p.Attributes {
		if slices.Contains(p.contentAttributes, key) {
			value = mask(value)
		}
		attributes[key] = value
	}
	p.mapLinkAttributes(attributes, func(linkAttributes map[string]any) map[string]any {
		masked := make(map[string]any, len(linkAttributes))
		for key, value := range linkAttributes {
			if slices.Contains(p.linkContentKeys, key) {
				value = mask(value)
			}
			masked[key] = value
		}
		return masked
	})
	if events, ok := attributes[p.eventsAttribute()].([]any); ok {
		masked := make([]any, len(events))
		for i, event := range events {
			if fields, isMap := event.(map[string]any); isMap && fields["attributes"] != nil {
				copied := maps.Clone(fields)
				copied["attributes"] = mask(fields["attributes"])
				event = copied
			}
			masked[i] = event
		}
		attributes[p.eventsAttribute()] = masked
	}
	p.Attributes = attributes
}

// Validate reports whether the part names the span it belongs to.
func (p *SpanPart) Validate() error {
	if p.TraceID == "" || p.SpanID == "" {
		return fmt.Errorf("span part has no trace id or span id")
	}
	return nil
}

// keyedIdentity is the part's id under key: KeyedContentID of the part as it is now. Ingest takes it
// before the part hooks run, so the id follows what the client sent, not what the hooks made of it.
func (p *SpanPart) keyedIdentity(projectID string, key []byte) (string, error) {
	payload, err := schemas.MarshalSorted(p)
	if err != nil {
		return "", fmt.Errorf("failed to encode span part: %w", err)
	}
	identity := &logstore.TraceSpanPart{ProjectID: projectID, TraceID: p.TraceID, SpanID: p.SpanID, RowID: p.RowID, IsMerge: p.IsMerge, Payload: ownedString(payload)}
	return identity.KeyedContentID(key), nil
}

// toStoredPart wraps the part in the row the trace store keeps.
func (p *SpanPart) toStoredPart(projectID, source string, receivedAt time.Time, expiresAt *time.Time) (*logstore.TraceSpanPart, error) {
	payload, err := schemas.MarshalSorted(p)
	if err != nil {
		return nil, fmt.Errorf("failed to encode span part: %w", err)
	}
	stored := &logstore.TraceSpanPart{
		ProjectID: projectID, TraceID: p.TraceID, SpanID: p.SpanID, RowID: p.RowID, Source: source,
		ReceivedAt: receivedAt, IsMerge: p.IsMerge, Payload: ownedString(payload), ExpiresAt: expiresAt,
	}
	stored.ID = stored.ContentID()
	return stored, nil
}

// partDecoder reads stored parts. Integers decode as int64, as they were on the wire, so a value past
// 2^53 keeps its exact value when a later merge reloads the part. A whole-number float encodes the
// same either way.
var partDecoder = sonic.Config{UseInt64: true}.Froze()

// partFromStored reads a part back from its stored row.
func partFromStored(stored *logstore.TraceSpanPart) (*SpanPart, error) {
	var part SpanPart
	if err := partDecoder.UnmarshalFromString(stored.Payload, &part); err != nil {
		return nil, fmt.Errorf("failed to decode span part %s: %w", stored.ID, err)
	}
	part.TraceID, part.SpanID, part.IsMerge = stored.TraceID, stored.SpanID, stored.IsMerge
	part.ReceivedAt, part.ID = stored.ReceivedAt, stored.ID
	return &part, nil
}
