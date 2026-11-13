package datasets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// id names the span in a skipped result: project, trace and span, since trace and span ids repeat
// across projects.
func (r SpanRef) id() string { return r.ProjectID + "/" + r.TraceID + "/" + r.SpanID }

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
	if err := unmarshalNumbers([]byte(trimmed), &value); err != nil {
		return nil
	}
	fromChoices, descended := false, false
	if object, ok := value.(map[string]any); ok {
		for _, key := range []string{"messages", "input", "choices"} {
			if inner, found := object[key]; found {
				value = inner
				fromChoices, descended = key == "choices", true
				break
			}
		}
		// A single message object, such as one logged reply, reads as a list of one.
		if _, isMessage := object["role"].(string); isMessage {
			value = []any{object}
		} else if _, isWrapped := object["message"].(map[string]any); isWrapped && !descended {
			// A standalone OpenInference {"message": {...}} wrapper reads as a list of one.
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
		var content any
		// "text" is a text-completion choice's reply ({"choices":[{"text": ...}]}).
		for _, key := range []string{"content", "contents", "parts", "text"} {
			if inner, found := object[key]; found {
				content = inner
				break
			}
		}
		// An object with neither content nor tool calls, such as {"finish_reason": "stop"}, is
		// metadata and not a reply, so it cannot take the place of the reply before it.
		_, hasToolCalls := object["tool_calls"]
		if role == "" && replies && (isWrapped || fromChoices) && (content != nil || hasToolCalls) {
			role = "assistant"
		}
		if role == "" {
			continue
		}
		if role == "user" {
			// An Anthropic tool exchange answers a tool_use in a user message of tool_result blocks.
			// Each becomes a tool reply that keeps its tool_use_id, so a replayed chat request pairs it.
			if results, rest := splitToolResults(content); len(results) > 0 {
				messages = append(messages, results...)
				// Only a turn of nothing but tool results is dropped: a block that remains, even
				// one with no text such as an image, keeps the turn.
				if remaining, _ := rest.([]any); len(remaining) == 0 {
					continue
				}
				content = rest
			}
		}
		message := spanMessage{Role: role, Content: spanText(content)}
		calls, _ := object["tool_calls"].([]any)
		if raw := object["tool_calls"]; raw != nil && len(calls) == 0 {
			if _, isList := raw.([]any); !isList {
				// A value that is not a list is one malformed call, which the exchange refuses,
				// not a reply without calls.
				calls = []any{raw}
			}
		}
		if len(calls) == 0 {
			calls = toolUseCalls(content)
		}
		if len(calls) > 0 {
			if encoded, err := json.Marshal(chatToolCalls(calls)); err == nil {
				message.ToolCalls = encoded
			}
		}
		message.ToolCallID, _ = object["tool_call_id"].(string)
		messages = append(messages, message)
	}
	return messages
}

// unmarshalNumbers decodes JSON keeping numbers as json.Number, so an integer past 2^53 in logged
// tool arguments is stored as it was logged and not rounded through a float64.
func unmarshalNumbers(data []byte, v any) error {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	// One value only: text after it means the stored text is not this JSON, and it is kept as logged.
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// splitToolResults separates the tool_result blocks of a message's content, as tool replies keyed
// by their tool_use_id, from the blocks that remain.
func splitToolResults(content any) ([]spanMessage, any) {
	blocks, ok := content.([]any)
	if !ok {
		return nil, content
	}
	var results []spanMessage
	var rest []any
	for _, item := range blocks {
		block, isBlock := item.(map[string]any)
		if kind, _ := block["type"].(string); !isBlock || kind != "tool_result" {
			rest = append(rest, item)
			continue
		}
		id, _ := block["tool_use_id"].(string)
		results = append(results, spanMessage{Role: "tool", Content: spanText(block["content"]), ToolCallID: id})
	}
	if len(results) == 0 {
		return nil, content
	}
	return results, rest
}

// toolUseCalls reads the tool_use blocks of a message's content ({"type": "tool_use", "id", "name",
// "input"}, the Anthropic shape) as calls in the flat shape chatToolCalls normalizes. A block with
// no name is kept, so the exchange refuses it like a chat call without one.
func toolUseCalls(content any) []any {
	blocks, ok := content.([]any)
	if !ok {
		return nil
	}
	var calls []any
	for _, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := block["type"].(string); kind != "tool_use" {
			continue
		}
		function := map[string]any{"arguments": block["input"]}
		call := map[string]any{"function": function}
		if name, ok := block["name"].(string); ok {
			function["name"] = name
		}
		if id, ok := block["id"].(string); ok {
			call["id"] = id
		}
		calls = append(calls, call)
	}
	return calls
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
	var calls []any
	if err := unmarshalNumbers(raw, &calls); err != nil {
		return ex
	}
	for _, entry := range calls {
		call, isObject := entry.(map[string]any)
		if !isObject {
			// A malformed entry is a call with no name, which the exchange refuses, so the dataset
			// does not save the input without the calls the reply made.
			ex.addToolCall("", "")
			continue
		}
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
// list: its last user message is the input and the rest is the history, with the messages that
// follow the input (an assistant's tool calls and the tool replies) after the input slot
// (historyCell), and the tool calls of its reply are the expected tool calls. Any other span's input is copied as it is.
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
			history = historyCell(messages, last)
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
			ref := SpanRef{ProjectID: span.ProjectID, TraceID: span.TraceID, SpanID: span.SpanID}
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
