package logstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Trace sources name the SDK family a span was received from.
const (
	TraceSourceBraintrust = "braintrust"
	TraceSourceLangfuse   = "langfuse"
	TraceSourceArize      = "arize"
	TraceSourceOTel       = "otel"
)

// Trace span kinds are the canonical kinds every vendor type maps onto. A span the mappers cannot
// classify is stored as TraceSpanKindUnknown, never dropped.
const (
	TraceSpanKindLLM       = "llm"
	TraceSpanKindTool      = "tool"
	TraceSpanKindTask      = "task"
	TraceSpanKindFunction  = "function"
	TraceSpanKindAgent     = "agent"
	TraceSpanKindChain     = "chain"
	TraceSpanKindRetriever = "retriever"
	TraceSpanKindEmbedding = "embedding"
	TraceSpanKindReranker  = "reranker"
	TraceSpanKindGuardrail = "guardrail"
	TraceSpanKindScore     = "score"
	TraceSpanKindEval      = "eval"
	TraceSpanKindEvent     = "event"
	TraceSpanKindHTTP      = "http"
	TraceSpanKindUnknown   = "unknown"
)

// Trace span statuses.
const (
	TraceSpanStatusOK    = "ok"
	TraceSpanStatusError = "error"
)

// Trace upload statuses.
const (
	TraceUploadStatusPending = "pending"
	TraceUploadStatusDone    = "done"
	TraceUploadStatusError   = "error"
)

// Score and comment sources name who wrote the row.
const (
	TraceAuthorSDK       = "sdk"
	TraceAuthorEvaluator = "evaluator"
	TraceAuthorHuman     = "human"
)

// Linked log kinds name the gateway table a trace span points at.
const (
	TraceLinkedLogKindLLM = "llm"
	TraceLinkedLogKindMCP = "mcp"
)

// TraceSpanPart is one row exactly as an SDK sent it. Parts are append-only: the span row is a fold
// of its parts, so a late or retried part never loses data. The id is derived from the part's
// content, which makes a resent part a no-op.
type TraceSpanPart struct {
	ID         string     `gorm:"primaryKey;type:varchar(64)" json:"id"`
	ProjectID  string     `gorm:"type:varchar(128);not null;index:idx_trace_span_parts_span,priority:1" json:"project_id"`
	TraceID    string     `gorm:"type:varchar(128);not null;index:idx_trace_span_parts_span,priority:2" json:"trace_id"`
	SpanID     string     `gorm:"type:varchar(128);not null;index:idx_trace_span_parts_span,priority:3" json:"span_id"`
	RowID      string     `gorm:"type:varchar(255)" json:"row_id,omitempty"` // Braintrust row id, the SDK's merge key
	Source     string     `gorm:"type:varchar(32);not null" json:"source"`
	ReceivedAt time.Time  `gorm:"not null;index:idx_trace_span_parts_span,priority:4" json:"received_at"`
	IsMerge    bool       `json:"is_merge"` // Braintrust _is_merge: a partial update of an earlier row
	Payload    string     `gorm:"type:text" json:"payload"`
	ExpiresAt  *time.Time `gorm:"index:idx_trace_span_parts_expires_at" json:"expires_at,omitempty"`
}

func (TraceSpanPart) TableName() string { return "trace_span_parts" }

// ContentID is the part's identity: the span it belongs to plus what it says. Receive time is left
// out on purpose, so a retried request maps onto the row already stored.
func (p *TraceSpanPart) ContentID() string {
	h := sha256.New()
	var length [20]byte
	for _, field := range []string{p.ProjectID, p.TraceID, p.SpanID, p.RowID, strconv.FormatBool(p.IsMerge), p.Payload} {
		h.Write(strconv.AppendInt(length[:0], int64(len(field)), 10))
		h.Write([]byte{':'})
		// The payload can be megabytes. It is hashed in place: the hash only reads the bytes.
		h.Write(unsafe.Slice(unsafe.StringData(field), len(field)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// KeyedContentID is ContentID keyed with an HMAC, so the id says nothing about the content to anyone
// without the key. It repeats ContentID's loop rather than sharing it: writing through a hash.Hash
// interface moves ContentID's buffers to the heap, and ContentID runs on every received part.
func (p *TraceSpanPart) KeyedContentID(key []byte) string {
	h := hmac.New(sha256.New, key)
	for _, field := range []string{p.ProjectID, p.TraceID, p.SpanID, p.RowID, strconv.FormatBool(p.IsMerge), p.Payload} {
		h.Write(strconv.AppendInt(nil, int64(len(field)), 10))
		h.Write([]byte{':'})
		h.Write(unsafe.Slice(unsafe.StringData(field), len(field)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (p *TraceSpanPart) BeforeCreate(_ *gorm.DB) error {
	if p.ReceivedAt.IsZero() {
		p.ReceivedAt = time.Now().UTC()
	}
	if p.ID == "" {
		p.ID = p.ContentID()
	}
	return nil
}

// TraceSpan is the folded span. Its identity is project, trace and span together: an OTLP span id
// is unique only inside its own trace.
type TraceSpan struct {
	ProjectID string `gorm:"primaryKey;type:varchar(128);index:idx_trace_spans_project_start,priority:1" json:"project_id"`
	TraceID   string `gorm:"primaryKey;type:varchar(128)" json:"trace_id"`
	SpanID    string `gorm:"primaryKey;type:varchar(128)" json:"span_id"`

	ParentSpanID  string  `gorm:"type:varchar(128)" json:"parent_span_id,omitempty"` // the tree parent: the first of ParentSpanIDsParsed
	ParentSpanIDs *string `gorm:"type:text" json:"-"`
	RowID         string  `gorm:"type:varchar(255);index:idx_trace_spans_row_id" json:"row_id,omitempty"`
	Source        string  `gorm:"type:varchar(32);not null" json:"source"`
	Name          string  `gorm:"type:text" json:"name"`
	Kind          string  `gorm:"type:varchar(32);not null;default:'unknown'" json:"kind"`
	Status        string  `gorm:"type:varchar(16)" json:"status,omitempty"`
	Error         string  `gorm:"type:text" json:"error,omitempty"`
	Partial       bool    `json:"partial"` // no base row or no end yet: the span is still arriving

	StartTime  time.Time  `gorm:"not null;index:idx_trace_spans_project_start,priority:2" json:"start_time"`
	EndTime    *time.Time `json:"end_time,omitempty"`
	DurationMs *float64   `json:"duration_ms,omitempty"`

	Input      string  `gorm:"type:text" json:"input,omitempty"`
	Output     string  `gorm:"type:text" json:"output,omitempty"`
	Expected   string  `gorm:"type:text" json:"expected,omitempty"`
	Metadata   *string `gorm:"type:text" json:"-"`
	Tags       *string `gorm:"type:text" json:"-"`
	Attributes *string `gorm:"type:text" json:"-"` // vendor attributes with no column of their own

	Model              string     `gorm:"type:varchar(255)" json:"model,omitempty"`
	Provider           string     `gorm:"type:varchar(128)" json:"provider,omitempty"`
	PromptTokens       int        `json:"prompt_tokens,omitempty"`
	CompletionTokens   int        `json:"completion_tokens,omitempty"`
	TotalTokens        int        `json:"total_tokens,omitempty"`
	TotalReported      bool       `gorm:"not null;default:false" json:"-"` // the total was sent, not derived
	CachedReadTokens   int        `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens  int        `json:"cached_write_tokens,omitempty"`
	ReasoningTokens    int        `json:"reasoning_tokens,omitempty"`
	Cost               *float64   `json:"cost,omitempty"`
	CostEstimated      bool       `json:"cost_estimated,omitempty"` // priced by Bifrost from the model catalog, not sent by the SDK or the gateway
	TimeToFirstTokenMs *float64   `json:"time_to_first_token_ms,omitempty"`
	SessionID          string     `gorm:"type:varchar(255)" json:"session_id,omitempty"`
	UserID             string     `gorm:"type:varchar(255)" json:"user_id,omitempty"`
	Environment        string     `gorm:"type:varchar(128)" json:"environment,omitempty"`
	ExperimentID       string     `gorm:"type:varchar(128)" json:"experiment_id,omitempty"`
	DatasetID          string     `gorm:"type:varchar(128)" json:"dataset_id,omitempty"`
	ProviderResponseID string     `gorm:"type:varchar(255)" json:"provider_response_id,omitempty"`
	LinkMethod         string     `gorm:"type:varchar(32)" json:"link_method,omitempty"`
	LinkSnapshot       *string    `gorm:"type:text" json:"-"` // the gateway's numbers, copied when the link was made
	LinkedLogExpired   bool       `json:"linked_log_expired,omitempty"`
	ContentHidden      bool       `json:"content_hidden,omitempty"` // input and output were dropped by a content switch
	ExpiresAt          *time.Time `gorm:"index:idx_trace_spans_expires_at" json:"expires_at,omitempty"`
	CreatedAt          time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt          time.Time  `gorm:"not null" json:"updated_at"`

	ParentSpanIDsParsed []string           `gorm:"-" json:"parent_span_ids,omitempty"`
	MetadataParsed      map[string]any     `gorm:"-" json:"metadata,omitempty"`
	TagsParsed          []string           `gorm:"-" json:"tags,omitempty"`
	AttributesParsed    map[string]any     `gorm:"-" json:"attributes,omitempty"`
	LinkSnapshotParsed  *TraceLinkSnapshot `gorm:"-" json:"link_snapshot,omitempty"`

	keepUpdatedAt bool `gorm:"-"` // set by the ClickHouse enrichment copy, which keeps the version it read
}

func (TraceSpan) TableName() string { return "trace_spans" }

// TraceLinkSnapshot is the gateway's own figures for a call, kept on the span so they outlive the
// gateway row's retention.
type TraceLinkSnapshot struct {
	Model             string   `json:"model,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	PromptTokens      int      `json:"prompt_tokens,omitempty"`
	CompletionTokens  int      `json:"completion_tokens,omitempty"`
	TotalTokens       int      `json:"total_tokens,omitempty"`
	CachedReadTokens  int      `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens int      `json:"cached_write_tokens,omitempty"`
	ReasoningTokens   int      `json:"reasoning_tokens,omitempty"`
	Cost              *float64 `json:"cost,omitempty"`
	LatencyMs         *float64 `json:"latency_ms,omitempty"`
	ResponseIDs       []string `json:"response_ids,omitempty"` // provider response ids of the chain rows, sorted
}

// BeforeCreate stamps the row's times and serializes its parsed fields. updated_at is the row's
// version on ClickHouse, so a write is stamped strictly after the version it was built from (the
// UpdatedAt it carries): now, or a microsecond past that version when this clock is behind the one
// that wrote it. A write built from a row read therefore beats that row and any copy of it, whatever
// the clocks of the instances say. The ClickHouse enrichment copy keeps the version it read.
func (s *TraceSpan) BeforeCreate(_ *gorm.DB) error {
	s.StartTime = s.StartTime.UTC()
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	switch {
	case s.keepUpdatedAt && !s.UpdatedAt.IsZero():
	case now.After(s.UpdatedAt):
		s.UpdatedAt = now
	default:
		s.UpdatedAt = s.UpdatedAt.Add(time.Microsecond)
	}
	if s.Kind == "" {
		s.Kind = TraceSpanKindUnknown
	}
	return s.SerializeFields()
}

func (s *TraceSpan) AfterFind(_ *gorm.DB) error {
	return s.DeserializeFields()
}

// DeriveFields sets the columns that follow from others: the tree parent and the duration. It
// allocates nothing but the duration, so a span can be made readable before it is stored without
// encoding its JSON columns twice.
func (s *TraceSpan) DeriveFields() {
	if len(s.ParentSpanIDsParsed) > 0 {
		s.ParentSpanID = s.ParentSpanIDsParsed[0]
	}
	if s.EndTime != nil && !s.StartTime.IsZero() {
		s.DurationMs = new(float64(s.EndTime.Sub(s.StartTime)) / float64(time.Millisecond))
	}
}

// SerializeFields writes the parsed fields into their stored columns and derives the columns that
// follow from others: the tree parent and the duration. An empty parsed field empties its column,
// so the row always matches the parsed fields, including after a span hook changed them.
func (s *TraceSpan) SerializeFields() error {
	s.DeriveFields()
	for _, column := range []struct {
		name   string
		empty  bool
		parsed any
		stored **string
	}{
		{"parent span ids", len(s.ParentSpanIDsParsed) == 0, s.ParentSpanIDsParsed, &s.ParentSpanIDs},
		{"metadata", len(s.MetadataParsed) == 0, s.MetadataParsed, &s.Metadata},
		{"tags", len(s.TagsParsed) == 0, s.TagsParsed, &s.Tags},
		{"attributes", len(s.AttributesParsed) == 0, s.AttributesParsed, &s.Attributes},
		{"link snapshot", s.LinkSnapshotParsed == nil, s.LinkSnapshotParsed, &s.LinkSnapshot},
	} {
		if column.empty {
			*column.stored = nil
			continue
		}
		data, err := schemas.MarshalSorted(column.parsed)
		if err != nil {
			return fmt.Errorf("failed to serialize trace span %s: %w", column.name, err)
		}
		*column.stored = new(string(data))
	}
	return nil
}

// DeserializeFields reads the stored columns back into their parsed fields. A malformed column is
// left unparsed rather than failing the read.
func (s *TraceSpan) DeserializeFields() error {
	unmarshal := func(stored *string, v any) {
		if stored != nil && *stored != "" {
			_ = sonic.UnmarshalString(*stored, v)
		}
	}
	unmarshal(s.ParentSpanIDs, &s.ParentSpanIDsParsed)
	unmarshal(s.Metadata, &s.MetadataParsed)
	unmarshal(s.Tags, &s.TagsParsed)
	unmarshal(s.Attributes, &s.AttributesParsed)
	s.LinkSnapshotParsed = nil
	if s.LinkSnapshot != nil && *s.LinkSnapshot != "" {
		var snapshot TraceLinkSnapshot
		if err := sonic.UnmarshalString(*s.LinkSnapshot, &snapshot); err == nil {
			s.LinkSnapshotParsed = &snapshot
		}
	}
	return nil
}

// TraceSpanLink points a span at one gateway row. A span has one link per gateway row of its call,
// so a fallback or retry chain is counted in full.
type TraceSpanLink struct {
	ProjectID string    `gorm:"primaryKey;type:varchar(128)" json:"project_id"`
	TraceID   string    `gorm:"primaryKey;type:varchar(128)" json:"trace_id"`
	SpanID    string    `gorm:"primaryKey;type:varchar(128)" json:"span_id"`
	LogKind   string    `gorm:"primaryKey;type:varchar(16);index:idx_trace_span_links_log,priority:1" json:"log_kind"` // llm | mcp
	LogID     string    `gorm:"primaryKey;type:varchar(255);index:idx_trace_span_links_log,priority:2" json:"log_id"`
	Method    string    `gorm:"type:varchar(32);not null" json:"method"`
	CreatedAt time.Time `gorm:"not null" json:"created_at"`

	ExpiresAt *time.Time `gorm:"index:idx_trace_span_links_expires_at" json:"expires_at,omitempty"`
}

func (TraceSpanLink) TableName() string { return "trace_span_links" }

// Trace is the rollup row the trace list reads. The first span to arrive creates it, so a trace
// whose root has not landed yet is still listed, marked in progress.
type Trace struct {
	ProjectID string `gorm:"primaryKey;type:varchar(128);index:idx_traces_project_start,priority:1;index:idx_traces_project_session,priority:1" json:"project_id"`
	TraceID   string `gorm:"primaryKey;type:varchar(128)" json:"trace_id"`

	Source       string     `gorm:"type:varchar(32);not null" json:"source"`
	Name         string     `gorm:"type:text" json:"name"`
	RootSpanID   string     `gorm:"type:varchar(128)" json:"root_span_id,omitempty"`
	InProgress   bool       `json:"in_progress"`
	StartTime    time.Time  `gorm:"not null;index:idx_traces_project_start,priority:2" json:"start_time"`
	EndTime      *time.Time `json:"end_time,omitempty"`
	DurationMs   *float64   `json:"duration_ms,omitempty"`
	Input        string     `gorm:"type:text" json:"input,omitempty"`
	Output       string     `gorm:"type:text" json:"output,omitempty"`
	Tags         *string    `gorm:"type:text" json:"-"`
	Scores       *string    `gorm:"type:text" json:"-"`
	SessionID    string     `gorm:"type:varchar(255);index:idx_traces_project_session,priority:2" json:"session_id,omitempty"`
	UserID       string     `gorm:"type:varchar(255)" json:"user_id,omitempty"`
	Environment  string     `gorm:"type:varchar(128)" json:"environment,omitempty"`
	ExperimentID string     `gorm:"type:varchar(128)" json:"experiment_id,omitempty"`

	SpanCount         int      `json:"span_count"`
	LLMSpanCount      int      `json:"llm_span_count"`
	LinkedSpanCount   int      `json:"linked_span_count"`
	ErrorCount        int      `json:"error_count"`
	PromptTokens      int      `json:"prompt_tokens"`
	CompletionTokens  int      `json:"completion_tokens"`
	TotalTokens       int      `json:"total_tokens"`
	CachedReadTokens  int      `json:"cached_read_tokens"`
	Cost              *float64 `json:"cost,omitempty"`
	EstimatedCost     *float64 `json:"estimated_cost,omitempty"` // the share of Cost priced by Bifrost
	UnpricedSpanCount int      `json:"unpriced_span_count"`      // LLM spans with tokens but no price

	ExpiresAt *time.Time `gorm:"index:idx_traces_expires_at" json:"expires_at,omitempty"`
	// NextExpiry is the earliest expiry of a span or score counted in the rollup. Once it passes,
	// retention queues the trace for a recompute without the expired row.
	NextExpiry *time.Time `gorm:"index:idx_traces_next_expiry" json:"-"`
	CreatedAt  time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt  time.Time  `gorm:"not null" json:"updated_at"`

	TagsParsed   []string           `gorm:"-" json:"tags,omitempty"`
	ScoresParsed map[string]float64 `gorm:"-" json:"scores,omitempty"`
}

func (Trace) TableName() string { return "traces" }

func (t *Trace) BeforeCreate(_ *gorm.DB) error {
	t.StartTime = t.StartTime.UTC()
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	return t.SerializeFields()
}

func (t *Trace) AfterFind(_ *gorm.DB) error {
	return t.DeserializeFields()
}

// SerializeFields writes the parsed fields into their stored columns.
func (t *Trace) SerializeFields() error {
	if t.EndTime != nil && !t.StartTime.IsZero() {
		t.DurationMs = new(float64(t.EndTime.Sub(t.StartTime)) / float64(time.Millisecond))
	}
	if len(t.TagsParsed) > 0 {
		data, err := schemas.MarshalSorted(t.TagsParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize trace tags: %w", err)
		}
		t.Tags = new(string(data))
	}
	if len(t.ScoresParsed) > 0 {
		data, err := schemas.MarshalSorted(t.ScoresParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize trace scores: %w", err)
		}
		t.Scores = new(string(data))
	}
	return nil
}

// DeserializeFields reads the stored columns back into their parsed fields.
func (t *Trace) DeserializeFields() error {
	if t.Tags != nil && *t.Tags != "" {
		_ = sonic.UnmarshalString(*t.Tags, &t.TagsParsed)
	}
	if t.Scores != nil && *t.Scores != "" {
		_ = sonic.UnmarshalString(*t.Scores, &t.ScoresParsed)
	}
	return nil
}

// TraceScore is one score on a trace or on a span of it, from an SDK, an evaluator or a reviewer.
type TraceScore struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)" json:"id"`
	ProjectID   string    `gorm:"primaryKey;type:varchar(128);not null;index:idx_trace_scores_trace,priority:1" json:"project_id"` // an id is unique within its project
	TraceID     string    `gorm:"type:varchar(128);not null;index:idx_trace_scores_trace,priority:2" json:"trace_id"`
	SpanID      string    `gorm:"type:varchar(128)" json:"span_id,omitempty"` // empty = the score is on the trace
	Name        string    `gorm:"type:varchar(255);not null" json:"name"`
	Value       *float64  `json:"value,omitempty"`
	StringValue string    `gorm:"type:text" json:"string_value,omitempty"`
	DataType    string    `gorm:"type:varchar(32)" json:"data_type,omitempty"` // numeric | categorical | boolean | text
	Comment     string    `gorm:"type:text" json:"comment,omitempty"`
	Source      string    `gorm:"type:varchar(32);not null" json:"source"` // sdk | evaluator | human
	Author      string    `gorm:"type:varchar(255)" json:"author,omitempty"`
	AuthorID    string    `gorm:"type:varchar(255)" json:"-"` // a reviewer's user id, which ownership is checked against; Author is the name shown
	CreatedAt   time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time `gorm:"not null" json:"updated_at"`

	ExpiresAt *time.Time `gorm:"index:idx_trace_scores_expires_at" json:"expires_at,omitempty"`
}

func (TraceScore) TableName() string { return "trace_scores" }

// TraceComment is a reviewer's note on a trace or on a span of it.
type TraceComment struct {
	ID        string    `gorm:"primaryKey;type:varchar(64)" json:"id"`
	ProjectID string    `gorm:"primaryKey;type:varchar(128);not null;index:idx_trace_comments_trace,priority:1" json:"project_id"` // an id is unique within its project
	TraceID   string    `gorm:"type:varchar(128);not null;index:idx_trace_comments_trace,priority:2" json:"trace_id"`
	SpanID    string    `gorm:"type:varchar(128)" json:"span_id,omitempty"`
	Author    string    `gorm:"type:varchar(255)" json:"author,omitempty"`
	AuthorID  string    `gorm:"type:varchar(255)" json:"-"` // a reviewer's user id, which ownership is checked against; Author is the name shown
	Text      string    `gorm:"type:text" json:"text"`
	Source    string    `gorm:"type:varchar(32);not null" json:"source"` // sdk | human
	CreatedAt time.Time `gorm:"not null" json:"created_at"`

	ExpiresAt *time.Time `gorm:"index:idx_trace_comments_expires_at" json:"expires_at,omitempty"`
}

func (TraceComment) TableName() string { return "trace_comments" }

// TraceUploadWindow is how long an upload URL handed to an SDK stays usable after the upload is
// created or refreshed.
const TraceUploadWindow = 15 * time.Minute

// TraceUpload is a file an SDK uploads beside its spans: a Braintrust attachment or overflow body,
// Langfuse media, an Arize blob. The bytes live in the object store when one is configured, and in
// Data otherwise.
type TraceUpload struct {
	ID          string     `gorm:"primaryKey;type:varchar(128)" json:"id"`
	ProjectID   string     `gorm:"type:varchar(128);not null;index:idx_trace_uploads_project" json:"project_id"`
	Source      string     `gorm:"type:varchar(32);not null" json:"source"`
	ContentType string     `gorm:"type:varchar(255)" json:"content_type,omitempty"`
	Filename    string     `gorm:"type:text" json:"filename,omitempty"`
	SizeBytes   int64      `json:"size_bytes"`
	Status      string     `gorm:"type:varchar(16);not null" json:"status"` // pending | done | error
	ObjectKey   string     `gorm:"type:text" json:"object_key,omitempty"`
	Token       string     `gorm:"type:varchar(64)" json:"-"` // required in the upload URL when the id is derived, not random
	Data        []byte     `json:"-"`
	ExpiresAt   *time.Time `gorm:"index:idx_trace_uploads_expires_at" json:"expires_at,omitempty"`
	CreatedAt   time.Time  `gorm:"not null" json:"created_at"`
}

func (TraceUpload) TableName() string { return "trace_uploads" }

// TraceDirtyMark queues one trace for a rollup recompute. It is a table of its own, not a column on
// the rollup row, so marking a trace never rewrites that wide row.
type TraceDirtyMark struct {
	ProjectID string    `gorm:"primaryKey;type:varchar(128)" json:"project_id"`
	TraceID   string    `gorm:"primaryKey;type:varchar(128)" json:"trace_id"`
	Dirty     bool      `gorm:"index:idx_trace_dirty_marks_dirty,priority:1" json:"dirty"`
	MarkedAt  time.Time `gorm:"not null;index:idx_trace_dirty_marks_dirty,priority:2" json:"marked_at"`
}

func (TraceDirtyMark) TableName() string { return "trace_dirty_marks" }

// TraceExperiment is an experiment an SDK registered: a Braintrust experiment or a Langfuse dataset
// run. Its traces are the spans that carry its id. The row keeps what the id alone cannot: the name.
//
// A trace counts toward at most one experiment: the rollup keeps a single experiment id per trace,
// which summaries and the experiment filter read. A trace whose spans carry the ids of two
// experiments counts toward only one of them.
type TraceExperiment struct {
	ProjectID   string     `gorm:"primaryKey;type:varchar(128)" json:"project_id"`
	ID          string     `gorm:"primaryKey;type:varchar(128)" json:"id"`
	Name        string     `gorm:"type:varchar(255);not null" json:"name"`
	Source      string     `gorm:"type:varchar(32);not null" json:"source"`
	DatasetName string     `gorm:"type:varchar(255)" json:"dataset_name,omitempty"`
	Description string     `gorm:"type:text" json:"description,omitempty"`
	CreatedAt   time.Time  `gorm:"not null" json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

func (TraceExperiment) TableName() string { return "trace_experiments" }

// traceModels lists every trace table, in creation order.
func traceModels() []any {
	return []any{&TraceSpanPart{}, &TraceSpan{}, &TraceSpanLink{}, &Trace{}, &TraceScore{}, &TraceComment{}, &TraceUpload{}, &TraceDirtyMark{}}
}

// TraceKey names one trace.
type TraceKey struct {
	ProjectID string `json:"project_id"`
	TraceID   string `json:"trace_id"`
}

// DirtyTrace is a trace waiting for a rollup recompute, with the time it was last marked.
type DirtyTrace struct {
	TraceKey
	MarkedAt time.Time `json:"marked_at"`
}

// TraceStore is the storage surface of the Tracing feature. Every LogStore implements it.
type TraceStore interface {
	TraceReadStore
	BatchCreateTraceSpanParts(ctx context.Context, parts []*TraceSpanPart) (int, error)
	ListTraceSpanParts(ctx context.Context, projectID, traceID, spanID string) ([]*TraceSpanPart, error)
	ListTraceSpanPartHeadersForSpans(ctx context.Context, projectID, traceID string, spanIDs []string) ([]*TraceSpanPart, error)
	FindTraceSpanParts(ctx context.Context, ids []string) ([]*TraceSpanPart, error)
	UpsertTraceSpans(ctx context.Context, spans []*TraceSpan) error
	ListTraceSpans(ctx context.Context, projectID, traceID string) ([]*TraceSpan, error)
	ListTraceSpanSummaries(ctx context.Context, projectID, traceID string, withInput bool) ([]*TraceSpan, error)
	FindTraceSpans(ctx context.Context, projectID string, keys []TraceSpanKey) ([]*TraceSpan, error)
	FindTraceSpansByRowIDs(ctx context.Context, projectID string, rowIDs []string) ([]*TraceSpan, error)
	FindTrace(ctx context.Context, projectID, traceID string) (*Trace, error)
	RecomputeTraceRollup(ctx context.Context, projectID, traceID string) (*Trace, error)
	MarkTracesDirty(ctx context.Context, keys []TraceKey) error
	// ListRecentTraceKeys returns up to limit traces whose rollup row changed at or after since.
	ListRecentTraceKeys(ctx context.Context, since time.Time, limit int) ([]TraceKey, error)
	ListDirtyTraces(ctx context.Context, limit int) ([]DirtyTrace, error)
	ClearTraceDirty(ctx context.Context, trace DirtyTrace) error
	CreateTraceSpanLinks(ctx context.Context, links []*TraceSpanLink) error
	ListTraceSpanLinks(ctx context.Context, projectID, traceID string) ([]*TraceSpanLink, error)
	DeleteTraceSpanLinks(ctx context.Context, projectID, traceID, spanID string) error
	FindTraceSpanLinksByLog(ctx context.Context, logKind string, logIDs []string) ([]*TraceSpanLink, error)
	UpsertTraceScores(ctx context.Context, scores []*TraceScore) error
	ListTraceScores(ctx context.Context, projectID, traceID string) ([]*TraceScore, error)
	DeleteTraceScore(ctx context.Context, projectID, id string) error
	CreateTraceComment(ctx context.Context, comment *TraceComment) error
	ListTraceComments(ctx context.Context, projectID, traceID string) ([]*TraceComment, error)
	DeleteTraceComment(ctx context.Context, projectID, id string) error
	CreateTraceUpload(ctx context.Context, upload *TraceUpload) error
	FindTraceUpload(ctx context.Context, id string) (*TraceUpload, error)
	CompleteTraceUpload(ctx context.Context, id, status, objectKey string, data []byte) error
	// TraceUploadsAvailable reports whether the store has somewhere to keep upload bytes.
	TraceUploadsAvailable() bool
	SaveTraceUploadBytes(ctx context.Context, id string, data []byte) error
	// CompleteTraceUploadRow rewrites an upload row whole.
	CompleteTraceUploadRow(ctx context.Context, upload *TraceUpload) error
	ReadTraceUploadBytes(ctx context.Context, id string) (*TraceUpload, []byte, error)
	DeleteTraces(ctx context.Context, keys []TraceKey) error
	// DeleteProjectTraceUploads removes every upload of a project, with the bytes kept for them.
	DeleteProjectTraceUploads(ctx context.Context, projectID string) error
	// HasProjectTraceUploads reports whether a project still has an upload row, so a delete that
	// failed after its traces were removed can finish.
	HasProjectTraceUploads(ctx context.Context, projectID string) (bool, error)
	MarkOverdueTraces(ctx context.Context, now time.Time, batchSize int) error
	// Experiments registered by SDKs.
	RegisterTraceExperiment(ctx context.Context, experiment *TraceExperiment) error
	FindTraceExperiment(ctx context.Context, projectID, id string) (*TraceExperiment, error)
	// FindTraceExperimentByName loads the newest experiment of a project and source with the
	// name, ErrNotFound when there is none.
	FindTraceExperimentByName(ctx context.Context, projectID, name, source string) (*TraceExperiment, error)
	ListTraceExperiments(ctx context.Context, projectIDs []string, limit, offset int) ([]*TraceExperiment, error)
	// DeleteTraceExperiments removes every experiment of a project, when the project is deleted.
	DeleteTraceExperiments(ctx context.Context, projectID string) error
	// UpdateTraceSpanEnrichment writes what the matcher and the cost resolver add to a span.
	UpdateTraceSpanEnrichment(ctx context.Context, projectID, traceID, spanID string, enrichment TraceSpanEnrichment) error
	// Gateway rows a span can be linked to.
	FindGatewayCallsByTraceID(ctx context.Context, traceID string) ([]*GatewayCall, error)
	FindGatewayCallsByProviderResponseIDs(ctx context.Context, ids []string) ([]*GatewayCall, error)
	FindGatewayCallsByFingerprint(ctx context.Context, fingerprint string, from, to time.Time, virtualKeyIDs []string) ([]*GatewayCall, error)
	FindGatewayCallChain(ctx context.Context, logKind string, ids []string) ([]*GatewayCall, error)
	DeleteExpiredTraceRowsBatch(ctx context.Context, now time.Time, batchSize int) (int64, error)
}

// MaxFingerprintCandidates caps the gateway rows a fingerprint lookup returns. A full page means
// the caller cannot tell a fit is unique.
const MaxFingerprintCandidates = 50

// TraceSpanKey names one span inside a project.
type TraceSpanKey struct {
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

// replacesOnInsert reports whether a plain insert already replaces the row with the same key. That
// is ClickHouse: its trace tables are ReplacingMergeTree and it has no ON CONFLICT clause.
func (s *RDBLogStore) replacesOnInsert() bool {
	return s.db.Dialector.Name() == "clickhouse"
}

// traceCreateInBatches writes rows in chunks of batchSize. GORM's CreateInBatches wraps multiple
// chunks in a single transaction, which ClickHouse's native batch driver rejects when a second
// prepared insert starts on the same transaction, so ClickHouse commits each chunk in its own
// Create call.
func traceCreateInBatches[T any](db *gorm.DB, rows []T, batchSize int) *gorm.DB {
	if db.Dialector.Name() != "clickhouse" {
		return db.CreateInBatches(rows, batchSize)
	}
	var total int64
	for chunk := range slices.Chunk(rows, batchSize) {
		res := db.Session(&gorm.Session{}).Create(chunk)
		if res.Error != nil {
			res.RowsAffected += total
			return res
		}
		total += res.RowsAffected
	}
	return &gorm.DB{RowsAffected: total}
}

// traceUpsert inserts rows, replacing every column of a stored row with the same key except the
// kept ones. With no columns to replace, a stored row wins and the insert is a no-op.
func (s *RDBLogStore) traceUpsert(tx *gorm.DB, model any, key []string, keep ...string) *gorm.DB {
	if s.replacesOnInsert() {
		return tx
	}
	columns := make([]clause.Column, len(key))
	for i, name := range key {
		columns[i] = clause.Column{Name: name}
	}
	if keep == nil {
		return tx.Clauses(clause.OnConflict{Columns: columns, DoNothing: true})
	}
	return tx.Clauses(clause.OnConflict{Columns: columns, DoUpdates: s.traceReplaceSet(tx, model, key, keep)})
}

// traceReplaceSets caches traceReplaceSet by model and kept columns.
var traceReplaceSets sync.Map

// traceReplaceSet is the SET list of a trace table's upsert. It depends only on the model and the
// kept columns, so it is built once per table: parsing the schema and naming forty-odd columns on
// every write was a measurable share of ingest allocation. The cached value is only read.
func (s *RDBLogStore) traceReplaceSet(tx *gorm.DB, model any, key, keep []string) clause.Set {
	cacheKey := reflect.TypeOf(model).String() + "|" + strings.Join(key, ",") + "|" + strings.Join(keep, ",")
	if cached, ok := traceReplaceSets.Load(cacheKey); ok {
		return cached.(clause.Set)
	}
	skip := append(slices.Clone(key), keep...)
	set := clause.AssignmentColumns(replaceColumns(tx, model, skip...))
	traceReplaceSets.Store(cacheKey, set)
	return set
}

// traceDelete removes rows from a trace table and reports how many. It runs as plain SQL because
// GORM's Delete becomes a heavyweight mutation on ClickHouse, which needs a lightweight delete and
// never reports rows affected.
func (s *RDBLogStore) traceDelete(ctx context.Context, table, where string, args ...any) (int64, error) {
	db := s.db.WithContext(ctx)
	if !s.replacesOnInsert() {
		result := db.Exec("DELETE FROM "+table+" WHERE "+where, args...)
		return result.RowsAffected, result.Error
	}
	var count int64
	if err := db.Raw("SELECT count() FROM "+table+" WHERE "+where, args...).Scan(&count).Error; err != nil || count == 0 {
		return 0, err
	}
	return count, db.Exec("DELETE FROM "+table+" WHERE "+where+" SETTINGS lightweight_deletes_sync = 1", args...).Error
}

// BatchCreateTraceSpanParts stores received parts and reports how many were new. A part whose
// content is already stored is skipped, which makes an SDK retry harmless. ClickHouse cannot tell
// a new part from a resent one at insert time, so there the count is the batch size. A part given
// twice in one call is stored once, with its first copy: on ClickHouse both copies of one insert
// get the same version, and the later one would win the tie.
func (s *RDBLogStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*TraceSpanPart) (int, error) {
	type partKey struct{ projectID, traceID, spanID, id string }
	seen := make(map[partKey]struct{}, len(parts))
	parts = slices.DeleteFunc(slices.Clone(parts), func(p *TraceSpanPart) bool {
		if p == nil {
			return true
		}
		if p.ID == "" {
			p.ID = p.ContentID()
		}
		key := partKey{p.ProjectID, p.TraceID, p.SpanID, p.ID}
		if _, dup := seen[key]; dup {
			return true
		}
		seen[key] = struct{}{}
		return false
	})
	if len(parts) == 0 {
		return 0, nil
	}
	result := traceCreateInBatches(s.traceUpsert(s.db.WithContext(ctx), &TraceSpanPart{}, []string{"id"}), parts, 200)
	if result.Error != nil {
		return 0, result.Error
	}
	if s.replacesOnInsert() {
		return len(parts), nil
	}
	return int(result.RowsAffected), nil
}

// ListTraceSpanParts returns one span's parts in receive order.
func (s *RDBLogStore) ListTraceSpanParts(ctx context.Context, projectID, traceID, spanID string) ([]*TraceSpanPart, error) {
	var parts []*TraceSpanPart
	err := s.db.WithContext(ctx).
		Where("project_id = ? AND trace_id = ? AND span_id = ?", projectID, traceID, spanID).
		Order("received_at ASC, id ASC").
		Find(&parts).Error
	if err != nil {
		return nil, err
	}
	return parts, nil
}

// ListTraceSpanPartHeadersForSpans returns the parts of the named spans in receive order without
// their payloads. The ingest path holds the payloads of the parts it just wrote, so it reads the
// headers to learn what else exists and fetches only the payloads it lacks. A payload can be
// megabytes (an inline image), and reading it back on every write doubled the cost of storing it.
func (s *RDBLogStore) ListTraceSpanPartHeadersForSpans(ctx context.Context, projectID, traceID string, spanIDs []string) ([]*TraceSpanPart, error) {
	if len(spanIDs) == 0 {
		return nil, nil
	}
	var parts []*TraceSpanPart
	err := s.db.WithContext(ctx).
		Omit("payload").
		Where("project_id = ? AND trace_id = ? AND span_id IN ?", projectID, traceID, spanIDs).
		Order("received_at ASC, id ASC").
		Find(&parts).Error
	if err != nil {
		return nil, err
	}
	return parts, nil
}

// FindTraceSpanParts loads parts by id, payload included. An id that is not stored is left out.
func (s *RDBLogStore) FindTraceSpanParts(ctx context.Context, ids []string) ([]*TraceSpanPart, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// Read in chunks: a batch can name more earlier parts than a database takes as parameters in
	// one statement (SQLite's default limit is 32,766).
	parts := make([]*TraceSpanPart, 0, len(ids))
	for chunk := range slices.Chunk(ids, traceIDChunkSize) {
		var found []*TraceSpanPart
		if err := s.db.WithContext(ctx).Where("id IN ?", chunk).Find(&found).Error; err != nil {
			return nil, err
		}
		parts = append(parts, found...)
	}
	return parts, nil
}

// traceIDChunkSize bounds how many ids one IN list holds.
const traceIDChunkSize = 1000

// UpsertTraceSpans writes folded spans, replacing any stored row with the same project, trace and
// span. The fold always produces the whole span, so the write replaces every column.
func (s *RDBLogStore) UpsertTraceSpans(ctx context.Context, spans []*TraceSpan) error {
	spans = slices.DeleteFunc(slices.Clone(spans), func(span *TraceSpan) bool { return span == nil })
	if len(spans) == 0 {
		return nil
	}
	return traceCreateInBatches(s.traceUpsert(s.db.WithContext(ctx), &TraceSpan{}, []string{"project_id", "trace_id", "span_id"}, "created_at"), spans, 100).Error
}

// replaceColumns is every column of model that an upsert overwrites: all of them except the
// listed ones, which are the key and the columns that keep their first value.
func replaceColumns(tx *gorm.DB, model any, keep ...string) []string {
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(model); err != nil {
		return nil
	}
	columns := make([]string, 0, len(stmt.Schema.DBNames))
	for _, name := range stmt.Schema.DBNames {
		if slices.Contains(keep, name) {
			continue
		}
		columns = append(columns, name)
	}
	return columns
}

// ListTraceSpans returns every span of one trace in start order.
func (s *RDBLogStore) ListTraceSpans(ctx context.Context, projectID, traceID string) ([]*TraceSpan, error) {
	var spans []*TraceSpan
	err := s.db.WithContext(ctx).
		Where("project_id = ? AND trace_id = ?", projectID, traceID).
		Order("start_time ASC, span_id ASC").
		Find(&spans).Error
	if err != nil {
		return nil, err
	}
	return spans, nil
}

// traceSpanPayloadColumns are the columns that hold what a span carried, not what it measured. They
// are the bulk of a row: a model call's messages run to kilobytes, an inline image to megabytes.
var traceSpanPayloadColumns = []string{"output", "expected", "metadata", "attributes", "parent_span_ids"}

// traceRootUnshownColumns are the payload columns the rollup does not read from the root: the trace
// row shows the root's input and output and nothing else it carries.
var traceRootUnshownColumns = []string{"expected", "metadata", "attributes", "parent_span_ids"}

// ListTraceSpanSummaries returns every span of one trace in start order without its payload columns:
// ids, kind, times, status, tokens, cost, tags and the gateway link, which is all the rollup and the
// gateway matcher compute from. withInput keeps the input, which the matcher fingerprints.
func (s *RDBLogStore) ListTraceSpanSummaries(ctx context.Context, projectID, traceID string, withInput bool) ([]*TraceSpan, error) {
	omit := traceSpanPayloadColumns
	if !withInput {
		omit = append([]string{"input"}, omit...)
	}
	var spans []*TraceSpan
	err := s.db.WithContext(ctx).
		Omit(omit...).
		Where("project_id = ? AND trace_id = ?", projectID, traceID).
		Order("start_time ASC, span_id ASC").
		Find(&spans).Error
	if err != nil {
		return nil, err
	}
	return spans, nil
}

// FindTraceSpans loads the stored rows of the named spans. A span not stored yet is left out, and a
// span named more than once is returned once. The keys are read in chunks of traceSpanKeyChunk, one
// statement each, whatever number of traces they span.
func (s *RDBLogStore) FindTraceSpans(ctx context.Context, projectID string, keys []TraceSpanKey) ([]*TraceSpan, error) {
	// A key repeated across two chunks would come back from both statements.
	seen := make(map[TraceSpanKey]struct{}, len(keys))
	keys = slices.DeleteFunc(slices.Clone(keys), func(key TraceSpanKey) bool {
		_, repeated := seen[key]
		seen[key] = struct{}{}
		return repeated
	})
	var found []*TraceSpan
	for start := 0; start < len(keys); start += traceSpanKeyChunk {
		chunk := keys[start:min(start+traceSpanKeyChunk, len(keys))]
		pairs := make([][]any, len(chunk))
		for i, key := range chunk {
			pairs[i] = []any{key.TraceID, key.SpanID}
		}
		var spans []*TraceSpan
		if err := s.db.WithContext(ctx).Where("project_id = ? AND (trace_id, span_id) IN ?", projectID, pairs).Find(&spans).Error; err != nil {
			return nil, err
		}
		found = append(found, spans...)
	}
	return found, nil
}

// traceSpanKeyChunk is how many span keys one FindTraceSpans statement binds: two variables each,
// well under every backend's limit.
const traceSpanKeyChunk = 500

// FindTraceSpansByRowIDs loads the spans stored under the given vendor row ids. Braintrust
// addresses a span by its row id when it sends feedback or a comment. A row id is unique only inside
// one experiment, so every span holding one is returned and the caller picks by experiment.
func (s *RDBLogStore) FindTraceSpansByRowIDs(ctx context.Context, projectID string, rowIDs []string) ([]*TraceSpan, error) {
	var spans []*TraceSpan
	// A statement binds one variable per id, and backends cap that (SQLite at 32766), so the ids are
	// looked up in chunks.
	for start := 0; start < len(rowIDs); start += traceRowIDLookupChunk {
		chunk := rowIDs[start:min(start+traceRowIDLookupChunk, len(rowIDs))]
		query := s.db.WithContext(ctx).Where("row_id IN ?", chunk)
		if projectID != "" {
			query = query.Where("project_id = ?", projectID)
		}
		var found []*TraceSpan
		if err := query.Find(&found).Error; err != nil {
			return nil, err
		}
		spans = append(spans, found...)
	}
	return spans, nil
}

// traceRowIDLookupChunk is how many row ids one lookup statement binds, well under every backend's
// variable limit.
const traceRowIDLookupChunk = 1000

// countsTokens reports whether a span of this kind carries token usage of its own. Only model calls
// do. Frameworks often copy a child's usage onto the chain or agent span above it, so summing every
// span would count the same tokens at each level of the tree.
func countsTokens(kind string) bool {
	return kind == TraceSpanKindLLM || kind == TraceSpanKindEmbedding
}

// FindTrace loads one trace's rollup row, ErrNotFound when it does not exist.
func (s *RDBLogStore) FindTrace(ctx context.Context, projectID, traceID string) (*Trace, error) {
	var traces []Trace
	if err := s.db.WithContext(ctx).Where("project_id = ? AND trace_id = ?", projectID, traceID).Limit(1).Find(&traces).Error; err != nil {
		return nil, err
	}
	if len(traces) == 0 {
		return nil, ErrNotFound
	}
	return &traces[0], nil
}

// RecomputeTraceRollup rebuilds one trace's rollup row from its spans and scores and stores it.
//
// Each model call is counted once. A span linked to a gateway row is counted with the gateway's
// snapshot, and the numbers the SDK reported for that same call are left out. An unlinked span is
// counted with its own numbers.
//
// The root is the span that names no parent. Until it arrives the trace is in progress and takes
// its name from its earliest span.
func (s *RDBLogStore) RecomputeTraceRollup(ctx context.Context, projectID, traceID string) (*Trace, error) {
	// The rollup sums numbers, so it loads the spans without their payloads. Only the root's input
	// and output are shown on the trace row, and they are read on their own.
	spans, err := s.ListTraceSpanSummaries(ctx, projectID, traceID, false)
	if err != nil {
		return nil, err
	}
	// A row past its expiry is not counted even while it is still stored: on ClickHouse the TTL
	// merge can run hours later, and an overdue next_expiry would queue the trace on every pass.
	// Expired spans go before the root is chosen, so the root whose content is loaded is the one
	// the rollup takes.
	now := time.Now().UTC()
	stored := len(spans)
	spans = slices.DeleteFunc(spans, func(span *TraceSpan) bool { return span.ExpiresAt != nil && !span.ExpiresAt.After(now) })
	for _, span := range spans {
		if span.ParentSpanID != "" {
			continue
		}
		// The root is read again whole but for the payload columns the trace row does not show, and
		// that row replaces its summary: ingest can replace the root between the two reads, and the
		// trace row takes its name, end and partial flag from the same revision as its input and output.
		var root []TraceSpan
		err := s.db.WithContext(ctx).Omit(traceRootUnshownColumns...).
			Where("project_id = ? AND trace_id = ? AND span_id = ?", projectID, traceID, span.SpanID).Limit(1).Find(&root).Error
		if err != nil {
			return nil, err
		}
		if len(root) > 0 {
			*span = root[0]
			if span.ParentSpanID != "" {
				// A merge gave it a parent since the summaries were read. It is no longer a root
				// candidate, so the next parentless span is read whole in its place.
				continue
			}
		}
		break // buildTraceRollup takes the first parentless span as the root
	}
	scores, err := s.ListTraceScores(ctx, projectID, traceID)
	if err != nil {
		return nil, err
	}
	scores = slices.DeleteFunc(scores, func(score *TraceScore) bool { return score.ExpiresAt != nil && !score.ExpiresAt.After(now) })
	trace := buildTraceRollup(projectID, traceID, spans, scores)
	// A trace with no span left (expired, or deleted with its project) is not written back: a
	// fresh rollup would carry no expiry and outlive the trace forever. A stored one keeps its
	// past expiry, and empty-trace cleanup removes it.
	if len(spans) == 0 {
		if stored == 0 {
			if err := s.removeOrphanRollup(ctx, projectID, traceID); err != nil {
				return nil, err
			}
		}
		return trace, nil
	}
	// The upsert keeps the stored created_at. It is read here only so the returned row carries it.
	var created []time.Time
	if err := s.db.WithContext(ctx).Model(&Trace{}).Where("project_id = ? AND trace_id = ?", projectID, traceID).Limit(1).Pluck("created_at", &created).Error; err != nil {
		return nil, err
	}
	if len(created) > 0 {
		trace.CreatedAt = created[0]
	}
	if err := s.traceUpsert(s.db.WithContext(ctx), &Trace{}, []string{"project_id", "trace_id"}, "created_at").Create(trace).Error; err != nil {
		return nil, err
	}
	// Nothing serializes a recompute with DeleteTraces. A delete that finished between the read
	// above and the write leaves a rollup with no spans, which would outlive the trace, so the
	// write is checked after the fact. A delete still running removes the rollup itself, since
	// the rollup table is the last one it clears.
	var remaining int64
	if err := s.db.WithContext(ctx).Model(&TraceSpan{}).Where("project_id = ? AND trace_id = ?", projectID, traceID).Count(&remaining).Error; err != nil {
		return nil, err
	}
	if remaining == 0 {
		if _, err := s.traceDelete(ctx, "traces", "project_id = ? AND trace_id = ?", projectID, traceID); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return trace, nil
}

// removeOrphanRollup deletes a rollup with no expiry from a trace that has no span. Only a
// recompute that raced a trace delete, and wrote its rollup after the delete, leaves one: every
// other rollup with no expiry still has the span that keeps it forever, and a rollup with an
// expiry is removed by retention. A span stored after the delete queues the trace again, so the
// rollup is rebuilt from it.
func (s *RDBLogStore) removeOrphanRollup(ctx context.Context, projectID, traceID string) error {
	removed, err := s.traceDelete(ctx, "traces", "project_id = ? AND trace_id = ? AND expires_at IS NULL", projectID, traceID)
	if err != nil || removed == 0 {
		return err
	}
	var remaining int64
	if err := s.db.WithContext(ctx).Model(&TraceSpan{}).Where("project_id = ? AND trace_id = ?", projectID, traceID).Count(&remaining).Error; err != nil {
		return err
	}
	if remaining > 0 {
		return s.MarkTracesDirty(ctx, []TraceKey{{ProjectID: projectID, TraceID: traceID}})
	}
	return nil
}

// earliest returns the earlier of two optional times.
func earliest(a, b *time.Time) *time.Time {
	if b == nil || (a != nil && !b.Before(*a)) {
		return a
	}
	return b
}

// rollupRank orders the spans that share a provider response id by how well they stand for the
// call: a gateway snapshot first, then a span with both tokens and cost, then one with either.
func rollupRank(span *TraceSpan) int {
	if span.LinkSnapshotParsed != nil {
		return 3
	}
	rank := 0
	if span.TotalTokens > 0 {
		rank++
	}
	if span.Cost != nil {
		rank++
	}
	return rank
}

// hasTokenBreakdown reports whether the span splits its tokens into prompt and completion.
func hasTokenBreakdown(span *TraceSpan) bool {
	return span.PromptTokens+span.CompletionTokens > 0
}

// callKey names the call a span counts for. A linked span stands for the gateway call its snapshot
// describes, whatever response id the SDK reported, so two spans linked to different calls are two
// calls even when they report one id. Any other span, and a snapshot that lists no response ids,
// stands for its provider response id. Empty means the span is not deduplicated.
func callKey(span *TraceSpan) string {
	if linked := span.LinkSnapshotParsed; linked != nil && len(linked.ResponseIDs) > 0 {
		return "gateway:" + strings.Join(linked.ResponseIDs, "\x00")
	}
	if span.ProviderResponseID != "" {
		return "response:" + span.ProviderResponseID
	}
	return ""
}

// isLangfuseTraceContainer reports whether span is the root a Langfuse trace-create stores: it
// carries the trace's own id as its span id, which no OTLP span does.
func isLangfuseTraceContainer(span *TraceSpan) bool {
	return span.Source == TraceSourceLangfuse && span.SpanID == span.TraceID
}

// buildTraceRollup folds a trace's spans and scores into its rollup row.
func buildTraceRollup(projectID, traceID string, spans []*TraceSpan, scores []*TraceScore) *Trace {
	trace := &Trace{ProjectID: projectID, TraceID: traceID, InProgress: true}
	var root *TraceSpan
	var lastEnd, expires *time.Time
	open := 0
	var cost, estimated float64
	priced, keptForever := false, false
	// A wrapper span and its child can both report one provider response id: that is one call, so
	// its tokens and cost count once, on the span holding the gateway snapshot when there is one,
	// else on the span carrying the most usage, else on the first. Distinct provider calls never
	// share a response id, but two linked spans that report one still count separately when their
	// snapshots describe different gateway calls (callKey). Without a snapshot, the counted span takes the tokens or cost it lacks
	// from another span of the call that reports them (usageFrom, costFrom).
	var countedBy, usageFrom, costFrom map[string]*TraceSpan
	// covered holds the response ids a counted gateway snapshot stands for: a span without a snapshot
	// that reports one of them is part of that call, such as a fallback attempt of a linked chain.
	// Every linked span is counted unless another span links the same call, and that span lists the
	// same ids, so reading them from each linked span matches what the count loop keeps.
	var covered map[string]struct{}
	for _, span := range spans {
		if span.LinkSnapshotParsed != nil {
			for _, id := range span.LinkSnapshotParsed.ResponseIDs {
				if covered == nil {
					covered = make(map[string]struct{})
				}
				covered[id] = struct{}{}
			}
			if span.ProviderResponseID != "" {
				if covered == nil {
					covered = make(map[string]struct{})
				}
				covered[span.ProviderResponseID] = struct{}{}
			}
		}
		key := callKey(span)
		if key == "" || (!countsTokens(span.Kind) && span.LinkSnapshotParsed == nil) {
			continue
		}
		if countedBy == nil {
			countedBy = make(map[string]*TraceSpan)
		}
		if current := countedBy[key]; current == nil || rollupRank(span) > rollupRank(current) {
			countedBy[key] = span
		}
		if span.LinkSnapshotParsed != nil {
			continue
		}
		if usageFrom == nil {
			usageFrom, costFrom = make(map[string]*TraceSpan), make(map[string]*TraceSpan)
		}
		// The first span with tokens, but one that breaks the same total into prompt and completion
		// beats one that reports the total alone.
		if held, ok := usageFrom[span.ProviderResponseID]; span.TotalTokens > 0 && (!ok || (!hasTokenBreakdown(held) && hasTokenBreakdown(span) && span.TotalTokens == held.TotalTokens)) {
			usageFrom[span.ProviderResponseID] = span
		}
		// The first span with a cost, but an SDK-reported cost beats an estimate of the same call.
		if held, ok := costFrom[span.ProviderResponseID]; span.Cost != nil && (!ok || (held.CostEstimated && !span.CostEstimated)) {
			costFrom[span.ProviderResponseID] = span
		}
	}
	for _, span := range spans {
		if root == nil && span.ParentSpanID == "" {
			root = span
		}
		if trace.StartTime.IsZero() || span.StartTime.Before(trace.StartTime) {
			trace.StartTime = span.StartTime
		}
		if span.EndTime != nil && (lastEnd == nil || span.EndTime.After(*lastEnd)) {
			lastEnd = span.EndTime
		}
		if span.EndTime == nil || span.Partial {
			open++
		}
		// The trace lives as long as its longest-lived span, and forever when any span has no expiry.
		switch {
		case span.ExpiresAt == nil:
			keptForever = true
		case expires == nil || span.ExpiresAt.After(*expires):
			expires = span.ExpiresAt
		}
		trace.NextExpiry = earliest(trace.NextExpiry, span.ExpiresAt)
		if trace.Source == "" {
			trace.Source = span.Source
		}
		if trace.SessionID == "" {
			trace.SessionID = span.SessionID
		}
		if trace.UserID == "" {
			trace.UserID = span.UserID
		}
		if trace.Environment == "" {
			trace.Environment = span.Environment
		}
		if trace.ExperimentID == "" {
			trace.ExperimentID = span.ExperimentID
		}
		trace.SpanCount++
		if span.Status == TraceSpanStatusError {
			trace.ErrorCount++
		}
		linked := span.LinkSnapshotParsed
		if linked != nil {
			trace.LinkedSpanCount++
		}
		if !countsTokens(span.Kind) && linked == nil {
			continue
		}
		// A linked call adds its numbers whatever the span's kind, but only a model call is an LLM
		// span: a tool span linked to an MCP row carries a snapshot with no model.
		if countsTokens(span.Kind) || linked.Model != "" {
			trace.LLMSpanCount++
		}
		if key := callKey(span); key != "" && countedBy[key] != span {
			continue // the same call is counted on another span
		}
		if linked == nil && span.ProviderResponseID != "" {
			if _, ok := covered[span.ProviderResponseID]; ok {
				continue // a gateway snapshot on another span already counts this call
			}
		}
		tokens, spanCost := span.TotalTokens, span.Cost
		pricedBy := span
		if linked != nil {
			tokens, spanCost = linked.TotalTokens, linked.Cost
			trace.PromptTokens += linked.PromptTokens
			trace.CompletionTokens += linked.CompletionTokens
			trace.CachedReadTokens += linked.CachedReadTokens
		} else {
			usage := span
			if span.ProviderResponseID != "" {
				if other := usageFrom[span.ProviderResponseID]; other != nil && (span.TotalTokens == 0 ||
					(!hasTokenBreakdown(span) && hasTokenBreakdown(other) && other.TotalTokens == span.TotalTokens)) {
					usage = other
				}
				if other := costFrom[span.ProviderResponseID]; other != nil && (span.Cost == nil || (span.CostEstimated && !other.CostEstimated)) {
					pricedBy = other
				}
			}
			tokens, spanCost = usage.TotalTokens, pricedBy.Cost
			trace.PromptTokens += usage.PromptTokens
			trace.CompletionTokens += usage.CompletionTokens
			trace.CachedReadTokens += usage.CachedReadTokens
		}
		trace.TotalTokens += tokens
		switch {
		case spanCost != nil:
			priced = true
			cost += *spanCost
			if linked == nil && pricedBy.CostEstimated {
				estimated += *spanCost
			}
		case tokens > 0:
			trace.UnpricedSpanCount++
		}
	}
	if priced {
		trace.Cost = &cost
		if estimated > 0 {
			trace.EstimatedCost = &estimated
		}
	}
	if !keptForever {
		trace.ExpiresAt = expires
	}
	for _, score := range scores {
		trace.NextExpiry = earliest(trace.NextExpiry, score.ExpiresAt)
	}
	if root != nil {
		trace.RootSpanID = root.SpanID
		trace.Name = root.Name
		trace.Input = root.Input
		trace.Output = root.Output
		trace.TagsParsed = root.TagsParsed
		trace.EndTime = root.EndTime
		trace.InProgress = root.EndTime == nil || root.Partial
		// A Langfuse trace is a container with no end time of its own, stored as a root span under
		// the trace's id: it ends when it holds observations and every one of them has ended.
		if isLangfuseTraceContainer(root) && root.EndTime == nil && !root.Partial && trace.SpanCount > 1 && open == 1 {
			trace.EndTime = lastEnd
			trace.InProgress = false
		}
	} else {
		trace.EndTime = lastEnd
		if len(spans) > 0 {
			trace.Name = spans[0].Name
		}
	}
	if trace.StartTime.IsZero() {
		trace.StartTime = time.Now().UTC()
	}

	// A numeric score name is shown as the mean of its values across the trace.
	sums, counts := make(map[string]float64), make(map[string]int)
	for _, score := range scores {
		if score.Value == nil {
			continue
		}
		sums[score.Name] += *score.Value
		counts[score.Name]++
	}
	if len(sums) > 0 {
		trace.ScoresParsed = make(map[string]float64, len(sums))
		for name, sum := range sums {
			trace.ScoresParsed[name] = sum / float64(counts[name])
		}
	}
	return trace
}

// MarkTracesDirty queues traces for a rollup recompute.
func (s *RDBLogStore) MarkTracesDirty(ctx context.Context, keys []TraceKey) error {
	if len(keys) == 0 {
		return nil
	}
	return markTracesDirty(s.db.WithContext(ctx), keys)
}

// ListRecentTraceKeys returns up to limit traces whose rollup row changed at or after since, the
// newest first.
func (s *RDBLogStore) ListRecentTraceKeys(ctx context.Context, since time.Time, limit int) ([]TraceKey, error) {
	var keys []TraceKey
	err := s.db.WithContext(ctx).Model(&Trace{}).Select("project_id", "trace_id").
		Where("updated_at >= ?", since.UTC()).Order("updated_at DESC").Limit(limit).Find(&keys).Error
	return keys, err
}

// dirtyMarkUpsert makes an insert of dirty marks replace the stored mark of each trace. On
// ClickHouse a newer row replaces the stored one at merge time, so no clause is needed.
func dirtyMarkUpsert(db *gorm.DB) *gorm.DB {
	if db.Dialector.Name() == "clickhouse" {
		return db
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "project_id"}, {Name: "trace_id"}},
		DoUpdates: clause.AssignmentColumns(replaceColumns(db, &TraceDirtyMark{}, "project_id", "trace_id")),
	})
}

// traceMarkClock is the clock a SQL store stamps dirty marks with. It is a variable so a test can
// stand in for a node whose clock runs behind or ahead of another's.
var traceMarkClock = time.Now

// markTracesDirty writes dirty marks on db, which may be a transaction. A mark replaces the
// stored one for its trace. On ClickHouse a mark's time is its row version, so it is read from the
// server's clock: the marks of every node then follow one clock, and a mark written after another
// is newer whatever the writing node's own clock says, except for a mark whose time was read before
// the other's and written after it, a window of one round trip. A SQL store replaces the stored
// mark on conflict, whichever time it carries, so there the node's clock is used.
func markTracesDirty(db *gorm.DB, keys []TraceKey) error {
	if len(keys) == 0 {
		return nil
	}
	now := traceMarkClock().UTC()
	if db.Dialector.Name() == "clickhouse" {
		var server time.Time
		if err := db.Raw("SELECT now64(9)").Scan(&server).Error; err != nil {
			return fmt.Errorf("failed to read the time to mark traces with: %w", err)
		}
		now = server.UTC()
	}
	marks := make([]*TraceDirtyMark, 0, len(keys))
	seen := make(map[TraceKey]struct{}, len(keys))
	for _, key := range keys {
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		marks = append(marks, &TraceDirtyMark{ProjectID: key.ProjectID, TraceID: key.TraceID, Dirty: true, MarkedAt: now})
	}
	return traceCreateInBatches(dirtyMarkUpsert(db), marks, 200).Error
}

// ListDirtyTraces returns up to limit traces waiting for a rollup recompute, longest-waiting first.
func (s *RDBLogStore) ListDirtyTraces(ctx context.Context, limit int) ([]DirtyTrace, error) {
	var marks []TraceDirtyMark
	err := s.db.WithContext(ctx).Where("dirty = ?", true).Order("marked_at ASC").Limit(limit).Find(&marks).Error
	if err != nil {
		return nil, err
	}
	dirty := make([]DirtyTrace, len(marks))
	for i, mark := range marks {
		dirty[i] = DirtyTrace{TraceKey: TraceKey{ProjectID: mark.ProjectID, TraceID: mark.TraceID}, MarkedAt: mark.MarkedAt}
	}
	return dirty, nil
}

// ClearTraceDirty takes a trace off the recompute queue, unless it was marked again after the
// caller listed it. In that case the newer mark stays and the trace is recomputed once more.
//
// Recomputes are not serialized across instances, so the caller's rollup write can land after the
// write of a recompute that read newer spans. A clear that finds a newer mark, cleared or still
// pending, always queues the trace again (on a SQL store, any stored mark that is not the one
// listed, whichever way its time differs, since each node stamps marks with its own clock): the newer mark's own recompute may have written its
// rollup before this one, and its clear then matches its mark exactly and leaves nothing queued.
func (s *RDBLogStore) ClearTraceDirty(ctx context.Context, trace DirtyTrace) error {
	db := s.db.WithContext(ctx)
	if !s.replacesOnInsert() {
		result := db.Model(&TraceDirtyMark{}).
			Where("project_id = ? AND trace_id = ? AND marked_at = ?", trace.ProjectID, trace.TraceID, trace.MarkedAt).
			Update("dirty", false)
		if result.Error != nil || result.RowsAffected > 0 {
			return result.Error
		}
	}
	var marks []TraceDirtyMark
	if err := db.Where("project_id = ? AND trace_id = ?", trace.ProjectID, trace.TraceID).Limit(1).Find(&marks).Error; err != nil {
		return err
	}
	if len(marks) == 0 {
		return nil
	}
	mark := marks[0]
	// A SQL store replaces a stored mark with the writing node's own time, so a mark that is not
	// the listed one may carry an earlier time too. ClickHouse marks follow the server's clock,
	// so only a later one is newer.
	if mark.MarkedAt.After(trace.MarkedAt) || (!s.replacesOnInsert() && !mark.MarkedAt.Equal(trace.MarkedAt)) {
		return s.MarkTracesDirty(ctx, []TraceKey{trace.TraceKey})
	}
	if !s.replacesOnInsert() || !mark.MarkedAt.Equal(trace.MarkedAt) {
		return nil
	}
	return db.Create(&TraceDirtyMark{ProjectID: trace.ProjectID, TraceID: trace.TraceID, Dirty: false, MarkedAt: trace.MarkedAt}).Error
}

// CreateTraceSpanLinks stores links from spans to gateway rows. A link already stored is a no-op.
func (s *RDBLogStore) CreateTraceSpanLinks(ctx context.Context, links []*TraceSpanLink) error {
	if len(links) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for _, link := range links {
		if link.CreatedAt.IsZero() {
			link.CreatedAt = now
		}
	}
	return traceCreateInBatches(s.traceUpsert(s.db.WithContext(ctx), &TraceSpanLink{}, []string{"project_id", "trace_id", "span_id", "log_kind", "log_id"}), links, 200).Error
}

// ListTraceSpanLinks returns every link of one trace.
func (s *RDBLogStore) ListTraceSpanLinks(ctx context.Context, projectID, traceID string) ([]*TraceSpanLink, error) {
	var links []*TraceSpanLink
	err := s.db.WithContext(ctx).Where("project_id = ? AND trace_id = ?", projectID, traceID).Order("created_at ASC, log_id ASC").Find(&links).Error
	if err != nil {
		return nil, err
	}
	return links, nil
}

// DeleteTraceSpanLinks removes every link of one span, before a stronger match replaces them.
func (s *RDBLogStore) DeleteTraceSpanLinks(ctx context.Context, projectID, traceID, spanID string) error {
	_, err := s.traceDelete(ctx, "trace_span_links", "project_id = ? AND trace_id = ? AND span_id = ?", projectID, traceID, spanID)
	return err
}

// FindTraceSpanLinksByLog returns the links that point at the given gateway rows.
func (s *RDBLogStore) FindTraceSpanLinksByLog(ctx context.Context, logKind string, logIDs []string) ([]*TraceSpanLink, error) {
	if len(logIDs) == 0 {
		return nil, nil
	}
	var links []*TraceSpanLink
	if err := s.db.WithContext(ctx).Where("log_kind = ? AND log_id IN ?", logKind, logIDs).Find(&links).Error; err != nil {
		return nil, err
	}
	return links, nil
}

// UpsertTraceScores writes scores, replacing any stored score with the same id. Each score is
// stored with the expiry it carries, which its writer computes from the project's retention when
// it writes the score; nil keeps it until it is deleted. Nothing rewrites a score's expiry later.
// A score written under another trace than the stored one moves, and the trace it leaves is
// marked dirty. A score that is not a reviewer's is skipped when the stored score of its id is a
// reviewer's: an SDK or evaluator never replaces a human review.
func (s *RDBLogStore) UpsertTraceScores(ctx context.Context, scores []*TraceScore) error {
	if len(scores) == 0 {
		return nil
	}
	for _, score := range scores {
		if score.ID == "" {
			return fmt.Errorf("trace score has no id")
		}
	}
	scores = collapseTraceScores(scores)
	now := time.Now().UTC()
	for _, score := range scores {
		if score.CreatedAt.IsZero() {
			score.CreatedAt = now
		}
		score.UpdatedAt = now
	}
	// The trace a score moved away from no longer holds it: its rollup is rebuilt. The departed
	// traces are read inside the transaction that moves the scores, with the stored rows locked
	// where the database supports it, so a concurrent move of the same score waits and then
	// finds the trace this one left. The mark is written with the move, so a failed mark leaves
	// the score where it was and the retry finds the trace it leaves. ClickHouse has no
	// multi-statement transactions, so there the steps run directly.
	write := func(tx *gorm.DB) error {
		kept, left, err := tracesScoresLeave(tx, scores)
		if err != nil {
			return err
		}
		if len(kept) == 0 {
			return nil
		}
		if err := traceCreateInBatches(s.traceUpsert(tx, &TraceScore{}, []string{"project_id", "id"}, "created_at"), kept, 200).Error; err != nil {
			return err
		}
		return markTracesDirty(tx, left)
	}
	if s.replacesOnInsert() {
		return write(s.db.WithContext(ctx))
	}
	return s.db.WithContext(ctx).Transaction(write)
}

// tracesScoresLeave reads the stored scores of these ids through tx, locking the rows it reads. It
// returns the scores to write, which leaves out a score that is not a reviewer's when the stored
// score of its id is a reviewer's, and the traces that stored scores belong to now when the write
// moves a kept score to another trace. A kept score that is already stored takes its stored creation date.
func tracesScoresLeave(tx *gorm.DB, scores []*TraceScore) ([]*TraceScore, []TraceKey, error) {
	type scoreRef struct{ projectID, id string }
	next := make(map[scoreRef]*TraceScore, len(scores)) // the score written to each id
	idsByProject := make(map[string][]string)
	for _, score := range scores {
		next[scoreRef{score.ProjectID, score.ID}] = score
		idsByProject[score.ProjectID] = append(idsByProject[score.ProjectID], score.ID)
	}
	var stored []TraceScore
	for projectID, ids := range idsByProject {
		var rows []TraceScore
		if err := lockTraceRows(tx).Select("project_id", "trace_id", "id", "source", "created_at").
			Where("project_id = ? AND id IN ?", projectID, ids).Find(&rows).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to read stored scores: %w", err)
		}
		stored = append(stored, rows...)
	}
	reviewed := make(map[scoreRef]bool)
	for _, row := range stored {
		if row.Source == TraceAuthorHuman {
			reviewed[scoreRef{row.ProjectID, row.ID}] = true
		}
	}
	skipped := func(score *TraceScore) bool {
		return score.Source != TraceAuthorHuman && reviewed[scoreRef{score.ProjectID, score.ID}]
	}
	kept := make([]*TraceScore, 0, len(scores))
	for _, score := range scores {
		if !skipped(score) {
			kept = append(kept, score)
		}
	}
	// A score keeps the date it was first written. The SQL upsert already leaves the stored date
	// alone; ClickHouse replaces the whole row, so the stored date is carried into the new one.
	for _, row := range stored {
		if score := next[scoreRef{row.ProjectID, row.ID}]; !skipped(score) && !row.CreatedAt.IsZero() {
			score.CreatedAt = row.CreatedAt
		}
	}
	var left []TraceKey
	for _, row := range stored {
		if score := next[scoreRef{row.ProjectID, row.ID}]; !skipped(score) && row.TraceID != score.TraceID {
			left = append(left, TraceKey{ProjectID: row.ProjectID, TraceID: row.TraceID})
		}
	}
	return kept, left, nil
}

// lockTraceRows asks for a row lock on the next read. ClickHouse has no row locks and rejects the
// clause, so it reads without one.
func lockTraceRows(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "clickhouse" {
		return tx
	}
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

// collapseTraceScores keeps one score per project and id, the last one given, in the order each
// key was first seen. Postgres rejects a multi-row ON CONFLICT that touches one row twice.
func collapseTraceScores(scores []*TraceScore) []*TraceScore {
	type key struct{ projectID, id string }
	index := make(map[key]int, len(scores))
	collapsed := make([]*TraceScore, 0, len(scores))
	for _, score := range scores {
		k := key{score.ProjectID, score.ID}
		if i, seen := index[k]; seen {
			collapsed[i] = score
			continue
		}
		index[k] = len(collapsed)
		collapsed = append(collapsed, score)
	}
	return collapsed
}

// ListTraceScores returns every score of one trace, oldest first.
func (s *RDBLogStore) ListTraceScores(ctx context.Context, projectID, traceID string) ([]*TraceScore, error) {
	var scores []*TraceScore
	err := s.db.WithContext(ctx).Where("project_id = ? AND trace_id = ?", projectID, traceID).Order("created_at ASC, id ASC").Find(&scores).Error
	if err != nil {
		return nil, err
	}
	return scores, nil
}

// DeleteTraceScore removes one score of a project.
func (s *RDBLogStore) DeleteTraceScore(ctx context.Context, projectID, id string) error {
	_, err := s.traceDelete(ctx, "trace_scores", "project_id = ? AND id = ?", projectID, id)
	return err
}

// CreateTraceComment stores one comment with the expiry it carries, which its writer computes from
// the project's retention when it writes the comment; nil keeps it until it is deleted.
func (s *RDBLogStore) CreateTraceComment(ctx context.Context, comment *TraceComment) error {
	if comment.ID == "" {
		return fmt.Errorf("trace comment has no id")
	}
	if comment.CreatedAt.IsZero() {
		comment.CreatedAt = time.Now().UTC()
	}
	return s.traceUpsert(s.db.WithContext(ctx), &TraceComment{}, []string{"project_id", "id"}).Create(comment).Error
}

// ListTraceComments returns every comment of one trace, oldest first.
func (s *RDBLogStore) ListTraceComments(ctx context.Context, projectID, traceID string) ([]*TraceComment, error) {
	var comments []*TraceComment
	err := s.db.WithContext(ctx).Where("project_id = ? AND trace_id = ?", projectID, traceID).Order("created_at ASC, id ASC").Find(&comments).Error
	if err != nil {
		return nil, err
	}
	return comments, nil
}

// DeleteTraceComment removes one comment of a project.
func (s *RDBLogStore) DeleteTraceComment(ctx context.Context, projectID, id string) error {
	_, err := s.traceDelete(ctx, "trace_comments", "project_id = ? AND id = ?", projectID, id)
	return err
}

// CreateTraceUpload records an upload an SDK is about to send. An upload issued again after its
// window closed while still pending, for the same project, gets a fresh window and token, so the new
// URL works. Any other stored upload with the id is kept as it is (finished, another project's, or
// pending with its window still open, as after a concurrent renewal), and upload is filled with it, so
// every caller sees the project, status and token that hold.
func (s *RDBLogStore) CreateTraceUpload(ctx context.Context, upload *TraceUpload) error {
	if upload.ID == "" {
		return fmt.Errorf("trace upload has no id")
	}
	if upload.CreatedAt.IsZero() {
		upload.CreatedAt = time.Now().UTC()
	}
	if upload.Status == "" {
		upload.Status = TraceUploadStatusPending
	}
	upload.SizeBytes = max(upload.SizeBytes, int64(len(upload.Data)))
	staleBefore := upload.CreatedAt.Add(-TraceUploadWindow)
	if s.replacesOnInsert() {
		// ClickHouse has no conditional upsert: an insert replaces the row. The stored row is read
		// first so a finished upload, or another project's, is not replaced. Two concurrent issues of
		// one pending id can still both insert; the later token wins, as on the SQL path.
		stored, err := s.FindTraceUpload(ctx, upload.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if stored != nil && (stored.Status != TraceUploadStatusPending || stored.ProjectID != upload.ProjectID || stored.CreatedAt.After(staleBefore)) {
			*upload = *stored
			return nil
		}
		return s.db.WithContext(ctx).Create(upload).Error
	}
	result := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"created_at", "token", "content_type", "filename", "expires_at"}),
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Eq{Column: clause.Column{Table: "trace_uploads", Name: "status"}, Value: TraceUploadStatusPending},
			clause.Eq{Column: clause.Column{Table: "trace_uploads", Name: "project_id"}, Value: upload.ProjectID},
			clause.Lte{Column: clause.Column{Table: "trace_uploads", Name: "created_at"}, Value: staleBefore},
		}},
	}).Create(upload)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}
	stored, err := s.FindTraceUpload(ctx, upload.ID)
	if err != nil {
		return err
	}
	*upload = *stored
	return nil
}

// FindTraceUpload loads one upload, ErrNotFound when it does not exist.
func (s *RDBLogStore) FindTraceUpload(ctx context.Context, id string) (*TraceUpload, error) {
	var uploads []TraceUpload
	if err := s.db.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&uploads).Error; err != nil {
		return nil, err
	}
	if len(uploads) == 0 {
		return nil, ErrNotFound
	}
	return &uploads[0], nil
}

// CompleteTraceUpload settles an upload: its status, and where its bytes are. The bytes are either
// in the object store under objectKey or in data, kept on the row.
func (s *RDBLogStore) CompleteTraceUpload(ctx context.Context, id, status, objectKey string, data []byte) error {
	upload, err := s.FindTraceUpload(ctx, id)
	if err != nil {
		return err
	}
	upload.Status, upload.ObjectKey, upload.Data = status, objectKey, data
	if len(data) > 0 {
		upload.SizeBytes = int64(len(data))
	}
	return s.saveTraceUpload(ctx, upload)
}

// CompleteTraceUploadRow rewrites an upload row whole.
func (s *RDBLogStore) CompleteTraceUploadRow(ctx context.Context, upload *TraceUpload) error {
	return s.saveTraceUpload(ctx, upload)
}

// saveTraceUpload completes a pending upload. An upload takes one file: a completion of an upload
// that is no longer pending is refused with ErrTraceUploadClosed and changes nothing.
func (s *RDBLogStore) saveTraceUpload(ctx context.Context, upload *TraceUpload) error {
	if s.replacesOnInsert() {
		// ClickHouse has no conditional update, so the pending check is a read before the insert,
		// which two completions racing each other can both pass. On ClickHouse an insert is the
		// update, and the row's own expires_at TTL still applies.
		stored, err := s.FindTraceUpload(ctx, upload.ID)
		if err != nil {
			return err
		}
		if stored.Status != TraceUploadStatusPending {
			return ErrTraceUploadClosed
		}
		return s.db.WithContext(ctx).Create(completedUploadRow(stored, upload)).Error
	}
	// An update, never Save: Save inserts when the update matches no row, so a completion that
	// races the retention sweep would recreate the expired upload with its bytes. Select writes
	// zero values too, such as an empty object key or no data. The status condition makes the
	// completion the one step that claims the upload, so of two racing completions one wins.
	result := s.db.WithContext(ctx).Model(&TraceUpload{}).Where("id = ? AND status = ?", upload.ID, TraceUploadStatusPending).
		Select("status", "object_key", "data", "size_bytes").Updates(upload)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		if _, err := s.FindTraceUpload(ctx, upload.ID); err != nil {
			return err
		}
		return ErrTraceUploadClosed
	}
	return nil
}

// completedUploadRow is the stored row with the outcome of a completion laid over it: the status,
// where the bytes are and their size. Everything else stays as stored, so a completion that read
// its row before the upload URL was issued again cannot bring back the old token or window.
func completedUploadRow(stored, completion *TraceUpload) *TraceUpload {
	row := *stored
	row.Status, row.ObjectKey, row.Data, row.SizeBytes = completion.Status, completion.ObjectKey, completion.Data, completion.SizeBytes
	return &row
}

// ErrTraceUploadClosed is returned when an upload is completed after it was already completed: an
// upload URL takes one file.
var ErrTraceUploadClosed = errors.New("trace upload is no longer open")

// ErrTraceUploadsUnavailable is returned when the store has nowhere to keep upload bytes: ClickHouse
// with no object store configured.
var ErrTraceUploadsUnavailable = fmt.Errorf("trace uploads need an object store on this log store")

// TraceUploadsAvailable reports whether upload bytes can be kept on the row. ClickHouse is a poor
// home for blobs, so there uploads need an object store.
func (s *RDBLogStore) TraceUploadsAvailable() bool {
	return !s.replacesOnInsert()
}

// SaveTraceUploadBytes stores an upload's bytes on its row and marks it done.
func (s *RDBLogStore) SaveTraceUploadBytes(ctx context.Context, id string, data []byte) error {
	if !s.TraceUploadsAvailable() {
		return ErrTraceUploadsUnavailable
	}
	return s.CompleteTraceUpload(ctx, id, TraceUploadStatusDone, "", data)
}

// ReadTraceUploadBytes loads an upload and its bytes.
func (s *RDBLogStore) ReadTraceUploadBytes(ctx context.Context, id string) (*TraceUpload, []byte, error) {
	upload, err := s.FindTraceUpload(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return upload, upload.Data, nil
}

// traceChildTables are the tables that hold a trace's rows, the rollup row last so a trace stays
// listed until its rows are gone.
var traceChildTables = []string{"trace_span_parts", "trace_spans", "trace_span_links", "trace_scores", "trace_comments", "trace_dirty_marks", "traces"}

// DeleteTraces removes every row of the named traces. Uploads are keyed by project, not by trace,
// and go by their own expiry.
func (s *RDBLogStore) DeleteTraces(ctx context.Context, keys []TraceKey) error {
	_, err := s.deleteTraceRows(ctx, keys)
	return err
}

// DeleteProjectTraceUploads removes every upload row of a project, bytes kept on the row included.
func (s *RDBLogStore) DeleteProjectTraceUploads(ctx context.Context, projectID string) error {
	_, err := s.traceDelete(ctx, "trace_uploads", "project_id = ?", projectID)
	return err
}

// HasProjectTraceUploads reports whether a project has an upload row. Rows are removed after the
// objects they name, so a row left behind is what a retried delete looks for.
func (s *RDBLogStore) HasProjectTraceUploads(ctx context.Context, projectID string) (bool, error) {
	var ids []string
	if err := s.db.WithContext(ctx).Model(&TraceUpload{}).Where("project_id = ?", projectID).Limit(1).Pluck("id", &ids).Error; err != nil {
		return false, err
	}
	return len(ids) > 0, nil
}

// traceDeleteChunk is how many traces one delete statement names, well under every backend's
// variable limit and small enough that a statement stays short.
const traceDeleteChunk = 500

// deleteTraceRows deletes every row of the traces in keys and reports how many, the rollup
// marks excluded. Traces are grouped by project and deleted in chunks, one statement per table per
// chunk, so a large request needs a handful of statements rather than one per trace and table. On
// ClickHouse a trace's scores go by id as well as by trace: a score keyed by (project_id, id) can
// move to another trace, which leaves its older version stored under the first one, where a delete
// by trace alone would let it show again.
func (s *RDBLogStore) deleteTraceRows(ctx context.Context, keys []TraceKey) (int64, error) {
	byProject := make(map[string][]string)
	var projects []string
	for _, key := range keys {
		if _, seen := byProject[key.ProjectID]; !seen {
			projects = append(projects, key.ProjectID)
		}
		byProject[key.ProjectID] = append(byProject[key.ProjectID], key.TraceID)
	}
	var deleted int64
	for _, projectID := range projects {
		traceIDs := byProject[projectID]
		for start := 0; start < len(traceIDs); start += traceDeleteChunk {
			chunk := traceIDs[start:min(start+traceDeleteChunk, len(traceIDs))]
			for _, table := range traceChildTables {
				if table == "trace_scores" && s.replacesOnInsert() {
					count, err := s.deleteOwnedScoresByID(ctx, projectID, chunk)
					if err != nil {
						return deleted, fmt.Errorf("failed to delete %s of %d traces: %w", table, len(chunk), err)
					}
					deleted += count
				}
				count, err := s.traceDelete(ctx, table, "project_id = ? AND trace_id IN ?", projectID, chunk)
				if err != nil {
					return deleted, fmt.Errorf("failed to delete %s of %d traces: %w", table, len(chunk), err)
				}
				if table != "trace_dirty_marks" {
					deleted += count
				}
			}
		}
	}
	return deleted, nil
}

// deleteOwnedScoresByID deletes every version of the scores the given traces of a project currently
// own, found by reading the latest version of each id, and reports how many ids it deleted. It is
// for ClickHouse.
func (s *RDBLogStore) deleteOwnedScoresByID(ctx context.Context, projectID string, traceIDs []string) (int64, error) {
	db := s.db.WithContext(ctx)
	var ids []string
	if err := db.Raw("SELECT id FROM trace_scores FINAL WHERE project_id = ? AND trace_id IN ?", projectID, traceIDs).Scan(&ids).Error; err != nil {
		return 0, err
	}
	const chunk = 1000
	for start := 0; start < len(ids); start += chunk {
		batch := ids[start:min(start+chunk, len(ids))]
		if err := db.Exec("DELETE FROM trace_scores WHERE project_id = ? AND id IN ? SETTINGS lightweight_deletes_sync = 1", projectID, batch).Error; err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}

// DeleteExpiredTraceRowsBatch deletes trace rows whose own expires_at has passed and reports how
// many, at most batchSize: the retention drain reads a larger count as ClickHouse's whole-range
// delete and stops. Each row carries its expiry because retention is set per project. ClickHouse
// expires the same rows with a TTL on the column, so there this deletes nothing.
//
// Every row goes by its own expiry, in bounded batches. Spans expire one by one, with their links,
// and their trace is marked for a rollup recompute. A rollup is deleted only by a statement that
// finds no span left, so a span that arrived after the rollup was last computed is never taken with
// it. A deleted trace's scores and comments go with it only when they carry no expiry of their own;
// one that outlives its trace stays until it expires.
func (s *RDBLogStore) DeleteExpiredTraceRowsBatch(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 || s.replacesOnInsert() {
		return 0, nil
	}
	var deleted int64
	// Parts and uploads have a single-column key and expire on their own.
	for _, table := range []string{"trace_span_parts", "trace_uploads"} {
		count, err := s.deleteExpiredBatch(ctx, table, "expires_at", now, batchSize)
		if err != nil {
			return min(deleted, int64(batchSize)), err
		}
		deleted += count
	}
	count, err := s.deleteExpiredCommentsBatch(ctx, now, batchSize)
	deleted += count
	if err != nil {
		return min(deleted, int64(batchSize)), err
	}
	count, err = s.deleteExpiredScoresBatch(ctx, now, batchSize)
	deleted += count
	if err != nil {
		return min(deleted, int64(batchSize)), err
	}
	count, err = s.deleteExpiredSpansBatch(ctx, now, batchSize)
	deleted += count
	if err != nil {
		return min(deleted, int64(batchSize)), err
	}
	count, err = s.deleteEmptyExpiredTraces(ctx, now, batchSize)
	deleted += count
	return min(deleted, int64(batchSize)), err
}

// MarkOverdueTraces queues for a recompute every trace whose counted rows started to expire, so
// its rollup is rebuilt without them. On ClickHouse the TTL removes those rows on its own and this
// is the only thing that tells the rollup. A retention pass runs it once, before it drains the
// trace rows: the overdue set does not change between delete batches, and marking it again would
// give a mark the worker already listed a newer time and queue the trace again.
func (s *RDBLogStore) MarkOverdueTraces(ctx context.Context, now time.Time, batchSize int) error {
	if batchSize <= 0 {
		return nil
	}
	return s.markTracesPastNextExpiry(ctx, now, batchSize)
}

// maxNextExpiryPages caps how many pages of overdue traces one retention pass queues.
const maxNextExpiryPages = 100

// markTracesPastNextExpiry queues for a recompute every trace whose earliest counted expiry has
// passed, batchSize at a time, up to maxNextExpiryPages pages per pass. ClickHouse runs retention
// once a day, so a single page would build a backlog that never drains. The pages follow a keyset
// cursor on (next_expiry, project_id, trace_id), which does not depend on the worker moving
// next_expiry on. The recompute does move it on, so a trace is queued once per expiry.
func (s *RDBLogStore) markTracesPastNextExpiry(ctx context.Context, now time.Time, batchSize int) error {
	type overdue struct {
		ProjectID  string
		TraceID    string
		NextExpiry time.Time
	}
	// The ClickHouse driver binds a time.Time at second precision, which would leave out rows due
	// earlier in the cutoff's second and make the cursor re-read every row of its second, so there
	// both the cutoff and the cursor are bound as epoch milliseconds.
	expiry, expiryArg := "?", func(t time.Time) any { return t }
	if s.replacesOnInsert() {
		expiry, expiryArg = "fromUnixTimestamp64Milli(?)", func(t time.Time) any { return t.UnixMilli() }
	}
	var cursor *overdue
	for range maxNextExpiryPages {
		query := s.db.WithContext(ctx).Model(&Trace{}).Select("project_id", "trace_id", "next_expiry").Where("next_expiry < "+expiry, expiryArg(now))
		if cursor != nil {
			query = query.Where("(next_expiry > "+expiry+" OR (next_expiry = "+expiry+" AND (project_id > ? OR (project_id = ? AND trace_id > ?))))",
				expiryArg(cursor.NextExpiry), expiryArg(cursor.NextExpiry), cursor.ProjectID, cursor.ProjectID, cursor.TraceID)
		}
		var page []overdue
		if err := query.Order("next_expiry ASC, project_id ASC, trace_id ASC").Limit(batchSize).Scan(&page).Error; err != nil {
			return err
		}
		keys := make([]TraceKey, len(page))
		for i, row := range page {
			keys[i] = TraceKey{ProjectID: row.ProjectID, TraceID: row.TraceID}
		}
		if err := s.MarkTracesDirty(ctx, keys); err != nil {
			return err
		}
		if len(page) < batchSize {
			return nil
		}
		cursor = &page[len(page)-1]
	}
	return nil
}

// deleteExpiredScoresBatch deletes up to batchSize expired scores and marks their traces, whose
// rollups still count them, for a recompute. Each delete names the trace the score was picked
// under, so a score written again under another trace since the pick is left for the next pass,
// which finds it under its current trace and marks that one.
func (s *RDBLogStore) deleteExpiredScoresBatch(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	var expired []struct{ ProjectID, TraceID, ID string }
	if err := s.db.WithContext(ctx).Model(&TraceScore{}).Select("project_id", "trace_id", "id").
		Where("expires_at < ?", now).Order("expires_at ASC").Limit(batchSize).Scan(&expired).Error; err != nil {
		return 0, err
	}
	var deleted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		seen := map[TraceKey]struct{}{}
		var traces []TraceKey
		for _, score := range expired {
			result := tx.Exec("DELETE FROM trace_scores WHERE project_id = ? AND trace_id = ? AND id = ? AND expires_at < ?", score.ProjectID, score.TraceID, score.ID, now)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
			deleted += result.RowsAffected
			key := TraceKey{ProjectID: score.ProjectID, TraceID: score.TraceID}
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				traces = append(traces, key)
			}
		}
		return markTracesDirty(tx, traces)
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// deleteExpiredCommentsBatch deletes up to batchSize expired comments. A comment id is unique only
// within its project, so each delete names the project and rechecks the expiry: an id-only delete
// would take another project's unexpired comment with the same id. Comments are not counted in the
// rollup, so no trace is marked.
func (s *RDBLogStore) deleteExpiredCommentsBatch(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	var expired []struct{ ProjectID, ID string }
	if err := s.db.WithContext(ctx).Model(&TraceComment{}).Select("project_id", "id").
		Where("expires_at < ?", now).Order("expires_at ASC").Limit(batchSize).Scan(&expired).Error; err != nil {
		return 0, err
	}
	if len(expired) == 0 {
		return 0, nil
	}
	var deleted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, comment := range expired {
			result := tx.Exec("DELETE FROM trace_comments WHERE project_id = ? AND id = ? AND expires_at < ?", comment.ProjectID, comment.ID, now)
			if result.Error != nil {
				return result.Error
			}
			deleted += result.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// deleteExpiredSpansBatch deletes up to batchSize expired spans, oldest expiry first, with the links
// of those spans, and marks their traces dirty so each rollup is recomputed without them. Each
// trace's span delete, link delete and mark are one transaction: a failure leaves nothing half done,
// and the next pass picks the same rows again. This runs on SQL stores only.
func (s *RDBLogStore) deleteExpiredSpansBatch(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	var expired []struct{ ProjectID, TraceID, SpanID string }
	if err := s.db.WithContext(ctx).Model(&TraceSpan{}).Select("project_id", "trace_id", "span_id").
		Where("expires_at < ?", now).Order("expires_at ASC").Limit(batchSize).Scan(&expired).Error; err != nil {
		return 0, err
	}
	byTrace := map[TraceKey][]string{}
	var traces []TraceKey
	for _, span := range expired {
		key := TraceKey{ProjectID: span.ProjectID, TraceID: span.TraceID}
		if _, seen := byTrace[key]; !seen {
			traces = append(traces, key)
		}
		byTrace[key] = append(byTrace[key], span.SpanID)
	}
	var deleted int64
	for _, key := range traces {
		spans := byTrace[key]
		var count int64
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// The expiry is checked again, so a span refolded with a later expiry meanwhile stays.
			result := tx.Exec("DELETE FROM trace_spans WHERE project_id = ? AND trace_id = ? AND span_id IN ? AND expires_at < ?", key.ProjectID, key.TraceID, spans, now)
			if result.Error != nil {
				return fmt.Errorf("failed to delete expired spans of trace %s: %w", key.TraceID, result.Error)
			}
			count = result.RowsAffected
			// Only the links of spans that are really gone: a span the recheck spared keeps its links.
			result = tx.Exec(`DELETE FROM trace_span_links WHERE project_id = ? AND trace_id = ? AND span_id IN ?
				AND NOT EXISTS (SELECT 1 FROM trace_spans WHERE trace_spans.project_id = trace_span_links.project_id
					AND trace_spans.trace_id = trace_span_links.trace_id AND trace_spans.span_id = trace_span_links.span_id)`,
				key.ProjectID, key.TraceID, spans)
			if result.Error != nil {
				return fmt.Errorf("failed to delete links of expired spans of trace %s: %w", key.TraceID, result.Error)
			}
			count += result.RowsAffected
			if err := markTracesDirty(tx, []TraceKey{key}); err != nil {
				return err
			}
			return nil
		})
		// The count is taken only once the transaction committed: a rolled-back delete removed nothing.
		if err != nil {
			return deleted, err
		}
		deleted += count
	}
	return deleted, nil
}

// deleteEmptyExpiredTraces deletes up to batchSize expired rollups that have no span left, with
// what hangs off them: dirty marks written before the cleanup, leftover links, and scores and
// comments with no expiry of their own. The no-span check is part of the delete statement itself,
// and each trace's deletes are one transaction. Links, scores and comments are removed only while
// the trace still has no span, so a span stored after the no-span check keeps what hangs off it.
// This runs on SQL stores only.
func (s *RDBLogStore) deleteEmptyExpiredTraces(ctx context.Context, now time.Time, batchSize int) (int64, error) {
	const noSpans = "NOT EXISTS (SELECT 1 FROM trace_spans WHERE trace_spans.project_id = traces.project_id AND trace_spans.trace_id = traces.trace_id)"
	var keys []TraceKey
	if err := s.db.WithContext(ctx).Model(&Trace{}).Select("project_id", "trace_id").
		Where("expires_at < ?", now).Where(noSpans).Order("expires_at ASC").Limit(batchSize).Find(&keys).Error; err != nil {
		return 0, err
	}
	var deleted int64
	for _, key := range keys {
		var count int64
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			result := tx.Exec("DELETE FROM traces WHERE project_id = ? AND trace_id = ? AND expires_at < ? AND "+noSpans, key.ProjectID, key.TraceID, now)
			if result.Error != nil {
				return fmt.Errorf("failed to delete expired trace %s: %w", key.TraceID, result.Error)
			}
			if result.RowsAffected == 0 {
				return nil // a span arrived after the pick
			}
			count = result.RowsAffected
			children := []struct {
				table, where string
				args         []any
			}{
				// Children are deleted in the order scores, comments, links, marks, which is the order the
				// score sweep takes its locks in, so two cleaners never wait on each other.
				// Scores and comments go only while the trace still has no span, like its links: a
				// span stored after the rollup delete makes the trace live again.
				{"trace_scores", `project_id = ? AND trace_id = ? AND (expires_at IS NULL OR expires_at < ?) AND NOT EXISTS (SELECT 1 FROM trace_spans
					WHERE trace_spans.project_id = trace_scores.project_id AND trace_spans.trace_id = trace_scores.trace_id)`, []any{key.ProjectID, key.TraceID, now}},
				{"trace_comments", `project_id = ? AND trace_id = ? AND (expires_at IS NULL OR expires_at < ?) AND NOT EXISTS (SELECT 1 FROM trace_spans
					WHERE trace_spans.project_id = trace_comments.project_id AND trace_spans.trace_id = trace_comments.trace_id)`, []any{key.ProjectID, key.TraceID, now}},
				{"trace_span_links", `project_id = ? AND trace_id = ? AND NOT EXISTS (SELECT 1 FROM trace_spans WHERE trace_spans.project_id = trace_span_links.project_id
					AND trace_spans.trace_id = trace_span_links.trace_id AND trace_spans.span_id = trace_span_links.span_id)`, []any{key.ProjectID, key.TraceID}},
				// A mark ingest wrote after the cleanup started is for a new span, and stays: one
				// stamped later than now, and one stamped by a node whose clock runs behind, which
				// is told by the trace having a span again.
				{"trace_dirty_marks", `project_id = ? AND trace_id = ? AND marked_at <= ? AND NOT EXISTS (SELECT 1 FROM trace_spans
					WHERE trace_spans.project_id = trace_dirty_marks.project_id AND trace_spans.trace_id = trace_dirty_marks.trace_id)`, []any{key.ProjectID, key.TraceID, now}},
			}
			for _, child := range children {
				result := tx.Exec("DELETE FROM "+child.table+" WHERE "+child.where, child.args...)
				if result.Error != nil {
					return fmt.Errorf("failed to delete %s of expired trace %s: %w", child.table, key.TraceID, result.Error)
				}
				if child.table != "trace_dirty_marks" {
					count += result.RowsAffected
				}
			}
			return nil
		})
		// The count is taken only once the transaction committed: a rolled-back delete removed nothing.
		if err != nil {
			return deleted, err
		}
		deleted += count
	}
	return deleted, nil
}

// TraceSpanEnrichment is what Bifrost adds to a span after the fold: the gateway link and a cost
// estimate. A nil field is left as stored. On SQL it is written as a column update, so it cannot
// undo a part folded in the meantime. On ClickHouse it rewrites the full row (see
// UpdateTraceSpanEnrichment), so the write is ordered against fold commits.
type TraceSpanEnrichment struct {
	LinkMethod       *string
	LinkSnapshot     *TraceLinkSnapshot
	LinkedLogExpired *bool
	Cost             *float64
	CostEstimated    *bool
	Provider         *string
	PricedFrom       *TraceSpanPricingInputs // the usage an estimated cost was computed from
	ClearLink        bool                    // drop the link method, snapshot and expiry mark; LinkMethod, LinkSnapshot and LinkedLogExpired are then ignored
}

// TraceSpanPricingInputs is the part of a span an estimated cost is computed from. An estimate
// belongs to these values and is stale once any of them changes.
type TraceSpanPricingInputs struct {
	Kind              string // an embedding and a chat call of one model are priced differently
	Model             string
	Provider          string
	PromptTokens      int
	CompletionTokens  int
	TotalTokens       int
	CachedReadTokens  int
	CachedWriteTokens int
}

// TraceSpanPricingInputsOf reads the pricing inputs of a span.
func TraceSpanPricingInputsOf(span *TraceSpan) TraceSpanPricingInputs {
	return TraceSpanPricingInputs{
		Kind: span.Kind, Model: span.Model, Provider: span.Provider, PromptTokens: span.PromptTokens, CompletionTokens: span.CompletionTokens,
		TotalTokens: span.TotalTokens, CachedReadTokens: span.CachedReadTokens, CachedWriteTokens: span.CachedWriteTokens,
	}
}

// ErrTraceSpanChanged reports that an estimated cost was not written because the span's pricing
// inputs or cost changed after the caller read it. The caller prices the span again.
var ErrTraceSpanChanged = errors.New("trace span changed since it was priced")

// UpdateTraceSpanEnrichment writes the given enrichment fields onto one span. An estimated cost
// (CostEstimated true) is a fallback: it and the provider it names are written only while the span
// has no cost, so an SDK cost committed after the caller read the span is never replaced. With
// PricedFrom set, it is also written only while the span still has those pricing inputs; otherwise
// nothing of the estimate is written and ErrTraceSpanChanged is returned after the other fields.
//
// On SQL the write is a column update and cannot undo a fold. On ClickHouse it reads the row,
// patches it and inserts the whole row again, so a fold committed between the read and the insert
// must not be replaced. Inside one process the caller serializes this write with fold commits
// (traceingest.Service holds its span write lock). Across instances the row version orders them:
// the copy keeps the updated_at it read, so a fold committed after the read wins.
func (s *RDBLogStore) UpdateTraceSpanEnrichment(ctx context.Context, projectID, traceID, spanID string, enrichment TraceSpanEnrichment) error {
	estimate := enrichment.CostEstimated != nil && *enrichment.CostEstimated
	if enrichment.ClearLink {
		enrichment.LinkMethod, enrichment.LinkSnapshot, enrichment.LinkedLogExpired = nil, nil, nil
	}
	var changed error
	if estimate && !s.replacesOnInsert() {
		fallback := map[string]any{"cost_estimated": true, "updated_at": time.Now().UTC()}
		if enrichment.Cost != nil {
			fallback["cost"] = *enrichment.Cost
		}
		if enrichment.Provider != nil {
			fallback["provider"] = *enrichment.Provider
		}
		query := s.db.WithContext(ctx).Model(&TraceSpan{}).
			Where("project_id = ? AND trace_id = ? AND span_id = ? AND cost IS NULL", projectID, traceID, spanID)
		if from := enrichment.PricedFrom; from != nil {
			query = query.Where("kind = ? AND model = ? AND provider = ? AND prompt_tokens = ? AND completion_tokens = ? AND total_tokens = ? AND cached_read_tokens = ? AND cached_write_tokens = ?",
				from.Kind, from.Model, from.Provider, from.PromptTokens, from.CompletionTokens, from.TotalTokens, from.CachedReadTokens, from.CachedWriteTokens)
		}
		result := query.Updates(fallback)
		if result.Error != nil {
			return result.Error
		}
		if enrichment.PricedFrom != nil && result.RowsAffected == 0 {
			changed = ErrTraceSpanChanged
		}
		enrichment.Cost, enrichment.CostEstimated, enrichment.Provider = nil, nil, nil
	}
	updates := map[string]any{}
	if enrichment.ClearLink {
		updates["link_method"] = ""
		updates["link_snapshot"] = nil
		updates["linked_log_expired"] = false
	}
	if enrichment.LinkMethod != nil {
		updates["link_method"] = *enrichment.LinkMethod
	}
	if enrichment.LinkSnapshot != nil {
		data, err := schemas.MarshalSorted(enrichment.LinkSnapshot)
		if err != nil {
			return fmt.Errorf("failed to serialize trace link snapshot: %w", err)
		}
		updates["link_snapshot"] = string(data)
	}
	if enrichment.LinkedLogExpired != nil {
		updates["linked_log_expired"] = *enrichment.LinkedLogExpired
	}
	if enrichment.Cost != nil {
		updates["cost"] = *enrichment.Cost
	}
	if enrichment.CostEstimated != nil {
		updates["cost_estimated"] = *enrichment.CostEstimated
	}
	if enrichment.Provider != nil {
		updates["provider"] = *enrichment.Provider
	}
	if len(updates) == 0 {
		return changed
	}
	db := s.db.WithContext(ctx)
	if !s.replacesOnInsert() {
		updates["updated_at"] = time.Now().UTC()
		if err := db.Model(&TraceSpan{}).Where("project_id = ? AND trace_id = ? AND span_id = ?", projectID, traceID, spanID).Updates(updates).Error; err != nil {
			return err
		}
		return changed
	}
	// ClickHouse has no column update that is cheap: read the row, patch it, insert it again.
	found, err := s.FindTraceSpans(ctx, projectID, []TraceSpanKey{{TraceID: traceID, SpanID: spanID}})
	if err != nil || len(found) == 0 {
		return err
	}
	span := found[0]
	if estimate && (span.Cost != nil || (enrichment.PricedFrom != nil && TraceSpanPricingInputsOf(span) != *enrichment.PricedFrom)) {
		if enrichment.PricedFrom != nil {
			changed = ErrTraceSpanChanged // the span changed after the caller priced it
		}
		enrichment.Cost, enrichment.CostEstimated, enrichment.Provider = nil, nil, nil // an estimate never replaces a cost
		if !enrichment.ClearLink && enrichment.LinkMethod == nil && enrichment.LinkSnapshot == nil && enrichment.LinkedLogExpired == nil {
			return changed // nothing else to write
		}
	}
	if enrichment.ClearLink {
		span.LinkMethod, span.LinkSnapshot, span.LinkSnapshotParsed, span.LinkedLogExpired = "", nil, nil, false
	}
	if enrichment.LinkMethod != nil {
		span.LinkMethod = *enrichment.LinkMethod
	}
	if enrichment.LinkSnapshot != nil {
		span.LinkSnapshotParsed = enrichment.LinkSnapshot
	}
	if enrichment.LinkedLogExpired != nil {
		span.LinkedLogExpired = *enrichment.LinkedLogExpired
	}
	if enrichment.Cost != nil {
		span.Cost = enrichment.Cost
	}
	if enrichment.CostEstimated != nil {
		span.CostEstimated = *enrichment.CostEstimated
	}
	if enrichment.Provider != nil {
		span.Provider = *enrichment.Provider
	}
	if err := s.writeEnrichedSpanCopy(ctx, span); err != nil {
		return err
	}
	return changed
}

// writeEnrichedSpanCopy inserts a patched copy of a span read from ClickHouse. The copy keeps the
// updated_at it was read with, which is its row version: it replaces the row it read, since an
// equal version keeps the last insert, and loses to any fold built from that row or a later one,
// since BeforeCreate stamps a fold strictly after the version it read whatever the instances'
// clocks say. An enrichment lost that way is written again, because that fold marked the trace
// dirty and the next matcher pass repeats it.
func (s *RDBLogStore) writeEnrichedSpanCopy(ctx context.Context, span *TraceSpan) error {
	span.keepUpdatedAt = true
	defer func() { span.keepUpdatedAt = false }()
	return s.db.WithContext(ctx).Create(span).Error
}

// GatewayCall is the part of a gateway LLM or MCP row the trace matcher reads.
type GatewayCall struct {
	LogKind            string    `json:"log_kind"` // llm | mcp
	ID                 string    `json:"id"`
	ParentRequestID    *string   `json:"parent_request_id,omitempty"`
	Timestamp          time.Time `json:"timestamp"`
	Provider           string    `json:"provider,omitempty"`
	Model              string    `json:"model,omitempty"` // the tool name for an MCP row
	Status             string    `json:"status"`
	TraceID            *string   `json:"trace_id,omitempty"`
	ParentSpanID       *string   `json:"parent_span_id,omitempty"`
	ProviderResponseID *string   `json:"provider_response_id,omitempty"`
	InputFingerprint   *string   `json:"input_fingerprint,omitempty"`
	VirtualKeyID       *string   `json:"virtual_key_id,omitempty"`
	PromptTokens       int       `json:"prompt_tokens"`
	CompletionTokens   int       `json:"completion_tokens"`
	TotalTokens        int       `json:"total_tokens"`
	CachedReadTokens   int       `json:"cached_read_tokens"`
	Cost               *float64  `json:"cost,omitempty"`
	Latency            *float64  `json:"latency,omitempty"`
}

const (
	gatewayLLMCallColumns = "'llm' AS log_kind, id, parent_request_id, timestamp, provider, model, status, trace_id, parent_span_id, provider_response_id, input_fingerprint, virtual_key_id, prompt_tokens, completion_tokens, total_tokens, cached_read_tokens, cost, latency"
	gatewayMCPCallColumns = "'mcp' AS log_kind, id, timestamp, tool_name AS model, status, trace_id, parent_span_id, virtual_key_id, cost, latency"
	// gatewayCallLimit bounds one matcher lookup. A trace with more gateway calls than this links
	// the first ones and leaves the rest unlinked.
	gatewayCallLimit = 2000
)

// FindGatewayCallsByTraceID returns the gateway LLM and MCP rows that named this trace on their
// request, oldest first.
func (s *RDBLogStore) FindGatewayCallsByTraceID(ctx context.Context, traceID string) ([]*GatewayCall, error) {
	if traceID == "" {
		return nil, nil
	}
	var calls []*GatewayCall
	if err := s.db.WithContext(ctx).Table("logs").Select(gatewayLLMCallColumns).Where("trace_id = ?", traceID).Order("timestamp ASC").Limit(gatewayCallLimit).Scan(&calls).Error; err != nil {
		return nil, err
	}
	var tools []*GatewayCall
	if err := s.db.WithContext(ctx).Table("mcp_tool_logs").Select(gatewayMCPCallColumns).Where("trace_id = ?", traceID).Order("timestamp ASC").Limit(gatewayCallLimit).Scan(&tools).Error; err != nil {
		return nil, err
	}
	return mergeGatewayCallsOldestFirst(calls, tools), nil
}

// mergeGatewayCallsOldestFirst joins the LLM and MCP lookups of one trace into a single list in
// timestamp order. Each lookup is ordered on its own, so appending one to the other would put
// every call of one kind ahead of the other kind's older ones.
func mergeGatewayCallsOldestFirst(calls, tools []*GatewayCall) []*GatewayCall {
	merged := append(calls, tools...)
	slices.SortStableFunc(merged, func(a, b *GatewayCall) int { return a.Timestamp.Compare(b.Timestamp) })
	return merged
}

// FindGatewayCallsByProviderResponseIDs returns the gateway LLM rows whose provider gave one of
// these response ids.
func (s *RDBLogStore) FindGatewayCallsByProviderResponseIDs(ctx context.Context, ids []string) ([]*GatewayCall, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var calls []*GatewayCall
	err := s.db.WithContext(ctx).Table("logs").Select(gatewayLLMCallColumns).Where("provider_response_id IN ?", ids).Limit(gatewayCallLimit).Scan(&calls).Error
	return calls, err
}

// FindGatewayCallsByFingerprint returns the gateway LLM rows in a time window whose last user
// message has this fingerprint, limited to the given virtual keys when any are named.
func (s *RDBLogStore) FindGatewayCallsByFingerprint(ctx context.Context, fingerprint string, from, to time.Time, virtualKeyIDs []string) ([]*GatewayCall, error) {
	if fingerprint == "" {
		return nil, nil
	}
	dialect := s.db.Dialector.Name()
	fromPlaceholder, fromArg := timestampBound(dialect, from, lowerTimeBound)
	toPlaceholder, toArg := timestampBound(dialect, to, upperTimeBound)
	query := s.db.WithContext(ctx).Table("logs").Select(gatewayLLMCallColumns).
		Where("timestamp >= "+fromPlaceholder+" AND timestamp <= "+toPlaceholder+" AND input_fingerprint = ?", fromArg, toArg, fingerprint)
	if len(virtualKeyIDs) > 0 {
		query = query.Where("virtual_key_id IN ?", virtualKeyIDs)
	}
	var calls []*GatewayCall
	err := query.Order("timestamp ASC").Limit(MaxFingerprintCandidates).Scan(&calls).Error
	return calls, err
}

// FindGatewayCallChain returns the given gateway rows together with the fallback and retry
// attempts that hang off them, which name the first attempt as their parent request.
func (s *RDBLogStore) FindGatewayCallChain(ctx context.Context, logKind string, ids []string) ([]*GatewayCall, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var calls []*GatewayCall
	if logKind == TraceLinkedLogKindMCP {
		err := s.db.WithContext(ctx).Table("mcp_tool_logs").Select(gatewayMCPCallColumns).Where("id IN ?", ids).Limit(gatewayCallLimit).Scan(&calls).Error
		return calls, err
	}
	err := s.db.WithContext(ctx).Table("logs").Select(gatewayLLMCallColumns).
		Where("id IN ? OR parent_request_id IN ?", ids, ids).Order("timestamp ASC").Limit(gatewayCallLimit).Scan(&calls).Error
	return calls, err
}

// RegisterTraceExperiment records an experiment. Registering one that exists keeps the stored row:
// an SDK registers its experiment on every run of a script.
func (s *RDBLogStore) RegisterTraceExperiment(ctx context.Context, experiment *TraceExperiment) error {
	if experiment.CreatedAt.IsZero() {
		experiment.CreatedAt = time.Now().UTC()
	}
	if s.replacesOnInsert() {
		if _, err := s.FindTraceExperiment(ctx, experiment.ProjectID, experiment.ID); err == nil {
			return nil
		} else if err != ErrNotFound {
			return err
		}
	}
	return s.traceUpsert(s.db.WithContext(ctx), &TraceExperiment{}, []string{"project_id", "id"}).Create(experiment).Error
}

// FindTraceExperiment loads one experiment, ErrNotFound when it does not exist.
func (s *RDBLogStore) FindTraceExperiment(ctx context.Context, projectID, id string) (*TraceExperiment, error) {
	var experiments []TraceExperiment
	if err := s.db.WithContext(ctx).Where("project_id = ? AND id = ?", projectID, id).Limit(1).Find(&experiments).Error; err != nil {
		return nil, err
	}
	if len(experiments) == 0 {
		return nil, ErrNotFound
	}
	return &experiments[0], nil
}

// FindTraceExperimentByName loads the newest experiment of a project and source with the given
// name, ErrNotFound when there is none. Experiments with one name coexist when an SDK registers
// each run as a new one.
func (s *RDBLogStore) FindTraceExperimentByName(ctx context.Context, projectID, name, source string) (*TraceExperiment, error) {
	var experiments []TraceExperiment
	err := s.db.WithContext(ctx).Where("project_id = ? AND name = ? AND source = ?", projectID, name, source).
		Order("created_at DESC, id DESC").Limit(1).Find(&experiments).Error
	if err != nil {
		return nil, err
	}
	if len(experiments) == 0 {
		return nil, ErrNotFound
	}
	return &experiments[0], nil
}

// DeleteTraceExperiments removes every experiment registered in a project.
func (s *RDBLogStore) DeleteTraceExperiments(ctx context.Context, projectID string) error {
	if _, err := s.traceDelete(ctx, "trace_experiments", "project_id = ?", projectID); err != nil {
		return fmt.Errorf("failed to delete the experiments of project %s: %w", projectID, err)
	}
	return nil
}

// ListTraceExperiments lists one page of experiments, newest first. An empty project list means every project.
func (s *RDBLogStore) ListTraceExperiments(ctx context.Context, projectIDs []string, limit, offset int) ([]*TraceExperiment, error) {
	query := s.db.WithContext(ctx)
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	var experiments []*TraceExperiment
	err := query.Order("created_at DESC, project_id DESC, id DESC").Limit(limit).Offset(offset).Find(&experiments).Error
	return experiments, err
}
