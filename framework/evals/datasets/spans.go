package datasets

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
)

// SpanReader reads spans of traces pushed by observability SDKs. The log store implements it.
type SpanReader interface {
	FindTraceSpans(ctx context.Context, projectID string, keys []logstore.TraceSpanKey) ([]*logstore.TraceSpan, error)
}

// SetSpanReader gives the service the trace store. Without one, rows cannot be added from spans.
func (s *Service) SetSpanReader(spans SpanReader) { s.spans = spans }

// ErrNoTraceStore is returned by AddFromSpans when the gateway has no trace store.
var ErrNoTraceStore = invalid("adding rows from traces needs a log store, and this gateway has none")

// SpanRef names one span of a trace.
type SpanRef struct {
	ProjectID string `json:"project_id"`
	TraceID   string `json:"trace_id"`
	SpanID    string `json:"span_id"`
}

func (r SpanRef) id() string { return r.TraceID + "/" + r.SpanID }

// spanMessage is one message of a span's logged input. ToolCalls and ToolCallID keep a tool
// conversation replayable: a chat request needs both to pair a tool reply with its call.
type spanMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// spanText flattens logged content to text: a string as it is, content parts joined.
func spanText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, part := range v {
			if text := spanText(part); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, key := range []string{"text", "content", "message_content"} {
			if inner, ok := v[key]; ok {
				return spanText(inner)
			}
		}
	}
	return ""
}

// spanMessages reads a message list out of a span's stored input or output, in the shapes SDKs
// log one: a bare list, an object holding one, and OpenInference's {"message": {...}} wrappers.
// With replies set, a message read from a {"message": {...}} wrapper or a choices list that names
// no role is the assistant's reply; otherwise a message without a role is dropped. Tool calls are
// kept in the chat shape (chatToolCalls). It returns nil when the value is not a message list.
func spanMessages(stored string, replies bool) []spanMessage {
	trimmed := strings.TrimSpace(stored)
	if !strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
		return nil
	}
	fromChoices := false
	if object, ok := value.(map[string]any); ok {
		for _, key := range []string{"messages", "input", "choices"} {
			if inner, found := object[key]; found {
				value = inner
				fromChoices = key == "choices"
				break
			}
		}
		// A single message object, such as one logged reply, reads as a list of one.
		if _, isMessage := object["role"].(string); isMessage {
			value = []any{object}
		}
	}
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	var messages []spanMessage
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			continue
		}
		wrapped, isWrapped := object["message"].(map[string]any)
		if isWrapped {
			object = wrapped
		}
		role, _ := object["role"].(string)
		if role == "" && replies && (isWrapped || fromChoices) {
			role = "assistant"
		}
		var content any
		// "text" is a text-completion choice's reply ({"choices":[{"text": ...}]}).
		for _, key := range []string{"content", "contents", "parts", "text"} {
			if inner, found := object[key]; found {
				content = inner
				break
			}
		}
		if role == "" {
			continue
		}
		message := spanMessage{Role: role, Content: spanText(content)}
		if calls, isList := object["tool_calls"].([]any); isList && len(calls) > 0 {
			if encoded, err := json.Marshal(chatToolCalls(calls)); err == nil {
				message.ToolCalls = encoded
			}
		}
		message.ToolCallID, _ = object["tool_call_id"].(string)
		messages = append(messages, message)
	}
	return messages
}

// chatToolCalls returns logged tool calls in the chat shape a replayed request carries
// ({"id", "type": "function", "function": {"name", "arguments"}}): OpenInference's
// {"tool_call": {...}} wrapper is unwrapped, a missing type is "function" and arguments logged as
// an object are encoded as a JSON string. The call ID is kept, so a tool reply still pairs with its
// call. A call in any other shape is kept as it is.
func chatToolCalls(calls []any) []any {
	out := make([]any, 0, len(calls))
	for _, item := range calls {
		call, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		if wrapped, isWrapped := call["tool_call"].(map[string]any); isWrapped {
			call = wrapped
		}
		function, hasFunction := call["function"].(map[string]any)
		if !hasFunction {
			out = append(out, call)
			continue
		}
		normalized := make(map[string]any, len(call)+1)
		for key, value := range call {
			normalized[key] = value
		}
		if _, typed := normalized["type"].(string); !typed {
			normalized["type"] = "function"
		}
		switch arguments := function["arguments"].(type) {
		case string, nil:
		default:
			fields := make(map[string]any, len(function))
			for key, value := range function {
				fields[key] = value
			}
			fields["arguments"] = marshalString(arguments)
			normalized["function"] = fields
		}
		out = append(out, normalized)
	}
	return out
}

// spanToolCalls reads the tool calls of a logged reply into an exchange, which records a call with
// no name and one whose arguments are not a JSON object. A call is read in the chat shape
// ({"function": {"name", "arguments"}}), in the flat one ({"name", "arguments"}) and inside
// OpenInference's {"tool_call": {...}} wrapper; arguments sent as an object are kept as JSON.
func spanToolCalls(raw json.RawMessage) exchange {
	var ex exchange
	var calls []map[string]any
	if err := json.Unmarshal(raw, &calls); err != nil {
		return ex
	}
	for _, call := range calls {
		if wrapped, ok := call["tool_call"].(map[string]any); ok {
			call = wrapped
		}
		fields := call
		if function, ok := call["function"].(map[string]any); ok {
			fields = function
		}
		name, _ := fields["name"].(string)
		var arguments string
		switch value := fields["arguments"].(type) {
		case string:
			arguments = value
		case nil:
		default:
			arguments = marshalString(value)
		}
		ex.addToolCall(name, arguments)
	}
	return ex
}

// SpanCells builds a row's cells from one span, by column type. A model call's input is a message
// list: its last user message is the input and the messages before it are the history, and the
// tool calls of its reply are the expected tool calls. Any other span's input is copied as it is.
// It returns a reason instead when the span cannot become a row: it holds no input, output or
// expected output, which is the case when its tracing key had content off, or the dataset copies
// tool calls and one of the reply's calls has no name or arguments that are not a JSON object.
func SpanCells(span *logstore.TraceSpan, columns []Column) (map[string]string, string) {
	if span.Input == "" && span.Output == "" && span.Expected == "" {
		return nil, skipNoSpanContent
	}
	input, history := span.Input, ""
	isModelCall := span.Kind == logstore.TraceSpanKindLLM
	if messages := spanMessages(span.Input, false); isModelCall && len(messages) > 0 {
		last := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "user" {
				last = i
				break
			}
		}
		if last >= 0 {
			input = messages[last].Content
			if last > 0 {
				history = marshalString(messages[:last])
			}
		}
	}
	output := span.Output
	var calls exchange
	if replies := spanMessages(span.Output, true); isModelCall && len(replies) > 0 {
		reply := replies[len(replies)-1]
		output = reply.Content
		calls = spanToolCalls(reply.ToolCalls)
	}
	cells := make(map[string]string, 4)
	for _, column := range columns {
		switch column.Type {
		case ColumnInput:
			cells[column.ID] = input
		case ColumnConversationHistory:
			if history != "" {
				cells[column.ID] = history
			}
		case ColumnOutput:
			cells[column.ID] = output
		case ColumnExpectedOutput:
			if span.Expected != "" {
				cells[column.ID] = span.Expected
			}
		case ColumnExpectedToolCalls:
			if calls.unnamedToolCall {
				return nil, "a tool call has no name, so it cannot be an expected tool call"
			}
			if calls.badToolCall != "" {
				return nil, fmt.Sprintf("the tool call %q has arguments that are not a JSON object, so it cannot be an expected tool call", calls.badToolCall)
			}
			if len(calls.toolCalls) > 0 {
				cells[column.ID] = marshalString(calls.toolCalls)
			}
		}
	}
	stripNUL(cells)
	return cells, ""
}

// skipNoSpanContent is why a span without content gives no row.
const skipNoSpanContent = "the span has no content; its tracing key does not store input and output"

// AddFromSpans adds one row per span of a pushed trace, mapped by column type. Spans that are
// missing or hold no content are skipped and reported.
func (s *Service) AddFromSpans(ctx context.Context, id string, refs []SpanRef, splitID, actor string) (*CurateResult, error) {
	if s.spans == nil {
		return nil, ErrNoTraceStore
	}
	// The cap counts the references as sent, so a request with many repeats is still
	// refused before it is read.
	if len(refs) > MaxLogsPerRequest {
		return nil, invalid("at most %d spans can be added in one call", MaxLogsPerRequest)
	}
	seen := make(map[SpanRef]struct{}, len(refs))
	unique := make([]SpanRef, 0, len(refs))
	for _, ref := range refs {
		if ref.ProjectID == "" || ref.TraceID == "" || ref.SpanID == "" {
			return nil, invalid("each span needs project_id, trace_id and span_id")
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		unique = append(unique, ref)
	}
	if len(unique) == 0 {
		return nil, invalid("at least one span is required")
	}
	if _, err := s.store.GetEvalDataset(ctx, id); err != nil {
		return nil, err
	}
	result := &CurateResult{Skipped: []Skipped{}}
	// The spans' text counts against maxCurateBytes, as logs and sessions do; past it the call
	// fails as invalid, before anything is written.
	spans := make([]*logstore.TraceSpan, 0, len(unique))
	used := 0
	for _, ref := range unique {
		found, err := s.spans.FindTraceSpans(ctx, ref.ProjectID, []logstore.TraceSpanKey{{TraceID: ref.TraceID, SpanID: ref.SpanID}})
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			result.Skipped = append(result.Skipped, Skipped{ID: ref.id(), Reason: "span not found"})
			continue
		}
		used += len(found[0].Input) + len(found[0].Output) + len(found[0].Expected)
		if used > maxCurateBytes {
			return nil, invalid("the spans hold more than %d MiB of text; add fewer spans per call", maxCurateBytes>>20)
		}
		spans = append(spans, found[0])
	}
	version, err := s.writeBulk(ctx, id, actor, "Added from traces", func(tx configstore.EvalDatasetTx) (func() error, error) {
		stored, err := tx.Columns()
		if err != nil {
			return nil, err
		}
		columns := toColumns(stored)
		encoded := make([]string, 0, len(spans))
		for _, span := range spans {
			ref := SpanRef{TraceID: span.TraceID, SpanID: span.SpanID}
			cells, skip := SpanCells(span, columns)
			if skip != "" {
				result.Skipped = append(result.Skipped, Skipped{ID: ref.id(), Reason: skip})
				continue
			}
			if len(cells) == 0 {
				result.Skipped = append(result.Skipped, Skipped{ID: ref.id(), Reason: "the dataset has no input, output, conversation history, expected output or expected tool calls column to fill"})
				continue
			}
			if !hasCellText(cells) {
				result.Skipped = append(result.Skipped, Skipped{ID: ref.id(), Reason: "the span holds no text for the dataset's columns"})
				continue
			}
			encoded = append(encoded, EncodeCellsMap(columns, cells))
		}
		if len(encoded) == 0 {
			return nil, nil
		}
		return func() error {
			if _, err := tx.AddRows(encoded, splitID); err != nil {
				return err
			}
			result.RowsAdded = len(encoded)
			return nil
		}, nil
	})
	if err != nil {
		return nil, err
	}
	if version != nil {
		result.Version = new(version.Number)
	}
	return result, nil
}
