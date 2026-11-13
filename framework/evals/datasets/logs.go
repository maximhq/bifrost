package datasets

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// ToolCall is one tool call a model made, in the shape the tool call accuracy
// evaluator and the expected_tool_calls column use.
type ToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// historyMessage is one message in a conversation_history cell. ToolCalls (in the chat shape) and
// ToolCallID keep a tool exchange replayable: a chat request needs both to pair a tool reply with
// its call.
type historyMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// HistoryInputSlot is the conversation_history message that stands for the row's input. A row
// built from a request that continued after its last user message (an assistant's tool calls and
// the tool replies) keeps those messages after the slot, so a run sends the history before the
// slot, the input in its place, and the messages after it, in the order they were logged.
// Logged text is stored with its braces escaped (escapeTemplateBraces), so a logged message never
// reads as the slot.
const HistoryInputSlot = `{"role":"user","content":"{{input}}"}`

// IsHistoryInputSlot reports whether one message of a conversation_history cell, as stored, is
// the input slot: a user message whose content is the {{input}} placeholder written with literal
// braces, and nothing else.
func IsHistoryInputSlot(raw json.RawMessage) bool {
	if !strings.Contains(string(raw), `"{{input}}"`) {
		return false
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 2 {
		return false
	}
	return fields["role"] == string(schemas.ChatMessageRoleUser) && fields["content"] == "{{input}}"
}

// historyCell encodes the conversation_history cell of a row whose input is messages[last]: the
// messages before it and, when the logged request continued after the input, the input slot
// (HistoryInputSlot) followed by the messages after it. It is empty when there is nothing besides
// the input.
func historyCell[M any](messages []M, last int) string {
	if last < 0 || last >= len(messages) {
		return ""
	}
	before := escapeTemplateBraces(marshalString(messages[:last]))
	if last == len(messages)-1 {
		if last == 0 {
			return ""
		}
		return before
	}
	after := escapeTemplateBraces(marshalString(messages[last+1:]))
	if len(before) < 2 || len(after) < 2 {
		return "" // a list that cannot be encoded
	}
	items := make([]string, 0, 3)
	if last > 0 {
		items = append(items, before[1:len(before)-1])
	}
	items = append(items, HistoryInputSlot, after[1:len(after)-1])
	return "[" + strings.Join(items, ",") + "]"
}

// SessionTurn is one request and reply of a session, as the agent evaluators read it.
type SessionTurn struct {
	Turn      int        `json:"turn"`
	Request   string     `json:"request"`
	Response  string     `json:"response"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// exchange is what one log contributes: the messages sent, the reply and its tool calls.
type exchange struct {
	messages  []historyMessage // every message of the request that has text, in order
	response  string
	toolCalls []ToolCall
	// finalUserTextless is set when the request's last user message has no text (an image
	// only), so no earlier text prompt stands in for it.
	finalUserTextless bool
	historyEnd        int    // number of kept messages read before the last user message
	badToolCall       string // name of the first call whose arguments are not a JSON object
	unnamedToolCall   bool   // a call has no name, so the calls cannot be expected tool calls
}

// chatText returns the text of a chat message's content.
func chatText(content *schemas.ChatMessageContent) string {
	if content == nil {
		return ""
	}
	if content.ContentStr != nil {
		return *content.ContentStr
	}
	var b strings.Builder
	for _, block := range content.ContentBlocks {
		if block.Text == nil || *block.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(*block.Text)
	}
	return b.String()
}

// responsesText returns the text of a Responses message's content.
func responsesText(content *schemas.ResponsesMessageContent) string {
	if content == nil {
		return ""
	}
	if content.ContentStr != nil {
		return *content.ContentStr
	}
	var b strings.Builder
	for _, block := range content.ContentBlocks {
		if block.Text == nil || *block.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(*block.Text)
	}
	return b.String()
}

// toolCall builds a ToolCall. Arguments arrive as a JSON string; they are kept as
// JSON when they parse, and as a JSON string when they do not.
func toolCall(name, arguments string) ToolCall {
	call := ToolCall{Name: name}
	arguments = strings.Trim(arguments, jsonWhitespace)
	switch {
	case arguments == "":
		call.Arguments = json.RawMessage(`{}`)
	case json.Valid([]byte(arguments)):
		call.Arguments = json.RawMessage(arguments)
	default:
		quoted, _ := json.Marshal(arguments)
		call.Arguments = quoted
	}
	return call
}

// argumentsAreObject reports whether logged call arguments can be an expected call's
// arguments: empty, null, or a JSON object, also one sent as a JSON string, as the
// tool call accuracy evaluator reads them.
func argumentsAreObject(arguments string) bool {
	arguments = strings.Trim(arguments, jsonWhitespace)
	switch {
	case arguments == "" || arguments == "null":
		return true
	case arguments[0] == '{':
		return decodesAsObject(arguments)
	case arguments[0] != '"':
		return false // an array, a number or a boolean is never an object
	}
	var text string
	if err := json.Unmarshal([]byte(arguments), &text); err != nil {
		return false
	}
	// The scorer decodes the string as it is, so only JSON whitespace is trimmed here.
	inner := strings.Trim(text, jsonWhitespace)
	return inner != "" && inner[0] == '{' && decodesAsObject(inner)
}

// jsonWhitespace are the characters JSON allows between tokens; strings.TrimSpace also
// removes U+00A0, which the scorer's decoder rejects.
const jsonWhitespace = " \t\r\n"

// decodesAsObject reports whether text decodes the way the scorer decodes it, which is
// stricter than json.Valid: a number must fit a float64, so {"n":1e400} is refused.
func decodesAsObject(text string) bool {
	var object map[string]any
	return json.Unmarshal([]byte(text), &object) == nil
}

// addToolCall appends a call to the exchange and records a call with no name and the first
// call whose arguments are not a JSON object. The call is kept either way, since a session
// only shows it.
func (ex *exchange) addToolCall(name, arguments string) {
	if name == "" {
		ex.unnamedToolCall = true
	}
	if ex.badToolCall == "" && !argumentsAreObject(arguments) {
		ex.badToolCall = name
	}
	ex.toolCalls = append(ex.toolCalls, toolCall(name, arguments))
}

// addChatToolCalls adds the tool calls of a chat reply to the exchange.
func (ex *exchange) addChatToolCalls(calls []schemas.ChatAssistantMessageToolCall) {
	for _, call := range calls {
		// A custom call carries its name and input in Custom; Function is empty then.
		if call.Custom != nil {
			name := ""
			if call.Custom.Name != nil {
				name = *call.Custom.Name
			}
			ex.addToolCall(name, call.Custom.Input)
			continue
		}
		name := ""
		if call.Function.Name != nil {
			name = *call.Function.Name
		}
		ex.addToolCall(name, call.Function.Arguments)
	}
}

// responsesToolCall reads a client tool call output item as a name and arguments: a
// function call's arguments, a custom tool call's input, or a local shell call's action as
// JSON under the name local_shell, as the logging plugin stores them. A function or custom
// call without a name is still returned, so the exchange can refuse it.
func responsesToolCall(item schemas.ResponsesMessage) (name, arguments string, ok bool) {
	tool := item.ResponsesToolMessage
	if item.Type == nil || tool == nil {
		return "", "", false
	}
	if tool.Name != nil {
		name = *tool.Name
	}
	switch *item.Type {
	case schemas.ResponsesMessageTypeFunctionCall:
		if tool.Arguments != nil {
			arguments = *tool.Arguments
		}
	case schemas.ResponsesMessageTypeCustomToolCall:
		if tool.ResponsesCustomToolCall != nil {
			arguments = tool.ResponsesCustomToolCall.Input
		}
	case schemas.ResponsesMessageTypeLocalShellCall:
		if strings.TrimSpace(name) == "" {
			name = "local_shell"
		}
		if tool.Action != nil && tool.Action.ResponsesLocalShellToolCallAction != nil {
			if encoded, err := schemas.MarshalString(tool.Action.ResponsesLocalShellToolCallAction); err == nil {
				arguments = encoded
			}
		}
	default:
		return "", "", false
	}
	return name, arguments, true
}

// responsesToolTurn reads a function call or a function call output item of a Responses input as
// the chat message a replayed request carries: an assistant message with the call, or a tool reply
// keyed by the call's id. Any other item is not a message of the conversation.
func responsesToolTurn(item schemas.ResponsesMessage) (historyMessage, bool) {
	tool := item.ResponsesToolMessage
	if item.Type == nil || tool == nil || tool.CallID == nil {
		return historyMessage{}, false
	}
	switch *item.Type {
	case schemas.ResponsesMessageTypeFunctionCall:
		function := map[string]any{"name": "", "arguments": ""}
		if tool.Name != nil {
			function["name"] = *tool.Name
		}
		if tool.Arguments != nil {
			function["arguments"] = *tool.Arguments
		}
		encoded, err := json.Marshal([]any{map[string]any{"id": *tool.CallID, "type": "function", "function": function}})
		if err != nil {
			return historyMessage{}, false
		}
		return historyMessage{Role: string(schemas.ChatMessageRoleAssistant), ToolCalls: encoded}, true
	case schemas.ResponsesMessageTypeFunctionCallOutput:
		text := ""
		if output := tool.Output; output != nil {
			if output.ResponsesToolCallOutputStr != nil {
				text = *output.ResponsesToolCallOutputStr
			} else {
				text = responsesText(&schemas.ResponsesMessageContent{ContentBlocks: output.ResponsesFunctionToolCallOutputBlocks})
			}
		}
		return historyMessage{Role: string(schemas.ChatMessageRoleTool), Content: text, ToolCallID: *tool.CallID}, true
	}
	return historyMessage{}, false
}

// readExchange pulls the conversation out of a log, whichever API shape it was logged in.
func readExchange(log *logstore.Log) exchange {
	var ex exchange
	switch {
	case len(log.InputHistoryParsed) > 0:
		for _, message := range log.InputHistoryParsed {
			text := chatText(message.Content)
			if message.Role == schemas.ChatMessageRoleUser {
				ex.finalUserTextless = text == ""
				ex.historyEnd = len(ex.messages)
			}
			kept := historyMessage{Role: string(message.Role), Content: text}
			if message.ChatAssistantMessage != nil && len(message.ChatAssistantMessage.ToolCalls) > 0 {
				if encoded, err := json.Marshal(message.ChatAssistantMessage.ToolCalls); err == nil {
					kept.ToolCalls = encoded
				}
			}
			if message.ChatToolMessage != nil && message.ChatToolMessage.ToolCallID != nil {
				kept.ToolCallID = *message.ChatToolMessage.ToolCallID
			}
			if text != "" || kept.ToolCalls != nil || kept.ToolCallID != "" {
				ex.messages = append(ex.messages, kept)
			}
		}
	case len(log.ResponsesInputHistoryParsed) > 0:
		for _, message := range log.ResponsesInputHistoryParsed {
			if message.Role == nil {
				if kept, ok := responsesToolTurn(message); ok {
					ex.messages = append(ex.messages, kept)
				}
				continue
			}
			text := responsesText(message.Content)
			if *message.Role == schemas.ResponsesInputMessageRoleUser {
				ex.finalUserTextless = text == ""
				ex.historyEnd = len(ex.messages)
			}
			if text != "" {
				ex.messages = append(ex.messages, historyMessage{Role: string(*message.Role), Content: text})
			}
		}
	}

	if out := log.OutputMessageParsed; out != nil {
		ex.response = chatText(out.Content)
		if out.ChatAssistantMessage != nil {
			ex.addChatToolCalls(out.ChatAssistantMessage.ToolCalls)
		}
	}
	var responseText strings.Builder
	for _, item := range log.ResponsesOutputParsed {
		if name, arguments, ok := responsesToolCall(item); ok {
			ex.addToolCall(name, arguments)
			continue
		}
		if item.Type != nil && *item.Type != schemas.ResponsesMessageTypeMessage {
			continue
		}
		if text := responsesText(item.Content); text != "" {
			if responseText.Len() > 0 {
				responseText.WriteByte('\n')
			}
			responseText.WriteString(text)
		}
	}
	if ex.response == "" {
		ex.response = responseText.String()
	}
	if len(ex.toolCalls) == 0 {
		ex.addChatToolCalls(log.ToolCallsParsed)
	}
	return ex
}

// lastUser returns the index of the last user message, or -1. It is -1 as well when the
// last user message has no text: an earlier prompt is not that turn's request.
func (ex exchange) lastUser() int {
	if ex.finalUserTextless {
		return -1
	}
	for i := len(ex.messages) - 1; i >= 0; i-- {
		if ex.messages[i].Role == string(schemas.ChatMessageRoleUser) {
			return i
		}
	}
	return -1
}

// textBytes is the size of an exchange's text: its messages, its reply and its tool calls.
func (ex exchange) textBytes() int {
	n := len(ex.response)
	for _, message := range ex.messages {
		n += len(message.Content) + len(message.ToolCalls)
	}
	for _, call := range ex.toolCalls {
		n += len(call.Name) + len(call.Arguments)
	}
	return n
}

// empty reports whether the exchange has no text and no tool calls.
func (ex exchange) empty() bool {
	return len(ex.messages) == 0 && ex.response == "" && len(ex.toolCalls) == 0
}

// marshalString returns v as JSON, or "" when it cannot be encoded.
func marshalString(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(data)
}

// escapeTemplateBraces stores tool calls copied from a log as data, not as a template:
// Tool Call Accuracy fills in {{name}} placeholders of an expected_tool_calls cell, and a
// captured argument that reads as one must stay as the model wrote it. In compact JSON two
// opening braces in a row occur only inside a string, so the second is written as the
// escape \u007b, which decodes back to a brace and is no placeholder.
func escapeTemplateBraces(text string) string {
	return strings.ReplaceAll(text, "{{", `{\u007b`)
}

// skipNoContent is why a log without content gives no row.
const skipNoContent = "the log has no text or tool calls to copy"

// LogCells builds a row's cells from one request log, by column type. It returns a
// reason instead when the log cannot become a row: it has no text or tool calls to copy
// (content logging off, an image-only request), or the dataset copies tool calls and one
// of them has arguments that are not a JSON object.
func LogCells(log *logstore.Log, columns []Column) (map[string]string, string) {
	return exchangeCells(readExchange(log), columns)
}

// exchangeCells builds a row's cells from an exchange read out of a log, as LogCells
// describes.
func exchangeCells(ex exchange, columns []Column) (map[string]string, string) {
	if ex.empty() {
		return nil, skipNoContent
	}
	last := ex.lastUser()
	cells := make(map[string]string, 4)
	for _, column := range columns {
		switch column.Type {
		case ColumnInput:
			if last >= 0 {
				cells[column.ID] = ex.messages[last].Content
			}
		case ColumnConversationHistory:
			switch {
			case last >= 0:
				if history := historyCell(ex.messages, last); history != "" {
					cells[column.ID] = history
				}
			case ex.finalUserTextless && ex.historyEnd > 0:
				// Only the kept messages read before the textless last turn are its history.
				cells[column.ID] = escapeTemplateBraces(marshalString(ex.messages[:ex.historyEnd]))
			}
		case ColumnOutput:
			cells[column.ID] = ex.response
		case ColumnExpectedToolCalls:
			if ex.unnamedToolCall {
				return nil, "a tool call has no name, so it cannot be an expected tool call"
			}
			if ex.badToolCall != "" {
				return nil, fmt.Sprintf("the tool call %q has arguments that are not a JSON object, so it cannot be an expected tool call", ex.badToolCall)
			}
			if len(ex.toolCalls) > 0 {
				cells[column.ID] = escapeTemplateBraces(marshalString(ex.toolCalls))
			}
		}
	}
	stripNUL(cells)
	return cells, ""
}

// hasCellText reports whether any cell holds text. Empty cells are not stored, so a row whose
// cells are all empty would be stored as an empty row.
func hasCellText(cells map[string]string) bool {
	for _, value := range cells {
		if value != "" {
			return true
		}
	}
	return false
}

// stripNUL drops NUL characters from cells built from logs. Log text is not typed by the user,
// so it is cleaned rather than refused; NormalizeCell refuses NUL in what the user sends.
func stripNUL(cells map[string]string) {
	for id, value := range cells {
		if strings.IndexByte(value, 0) >= 0 {
			cells[id] = strings.ReplaceAll(value, "\x00", "")
		}
	}
}

// SessionTurns turns a session's logs, oldest first, into turns. Each log repeats the
// earlier turns in its history, so a turn's request is only that log's last user
// message. Logs without content are left out.
func SessionTurns(logs []*logstore.Log) []SessionTurn {
	turns := make([]SessionTurn, 0, len(logs))
	for _, log := range logs {
		turns, _ = appendSessionTurn(turns, log)
	}
	return turns
}

// appendSessionTurn appends the turn one log of a session adds, and reports whether it
// added one: a log without content, or one with no request text, reply or tool calls
// (an image-only request left unanswered), adds none.
func appendSessionTurn(turns []SessionTurn, log *logstore.Log) ([]SessionTurn, bool) {
	ex := readExchange(log)
	if ex.empty() {
		return turns, false
	}
	turn := SessionTurn{Turn: len(turns), Response: ex.response, ToolCalls: ex.toolCalls}
	if last := ex.lastUser(); last >= 0 {
		turn.Request = ex.messages[last].Content
	}
	if turn.Request == "" && turn.Response == "" && len(turn.ToolCalls) == 0 {
		return turns, false
	}
	return append(turns, turn), true
}

// textBytes is the size of a turn's text: its request, its reply and its tool calls.
func (t SessionTurn) textBytes() int {
	n := len(t.Request) + len(t.Response)
	for _, call := range t.ToolCalls {
		n += len(call.Name) + len(call.Arguments)
	}
	return n
}

// SessionCells builds a row's cells from a session's turns: the whole session in the
// variable column named "session", the first request as the input and the last reply
// as the output. It returns false when there are no turns.
func SessionCells(turns []SessionTurn, columns []Column) (map[string]string, bool) {
	if len(turns) == 0 {
		return nil, false
	}
	cells := make(map[string]string, 3)
	for _, column := range columns {
		switch {
		case column.Type == ColumnVariable && column.Name == SessionColumnName:
			cells[column.ID] = marshalString(turns)
		case column.Type == ColumnInput:
			cells[column.ID] = turns[0].Request
		case column.Type == ColumnOutput:
			cells[column.ID] = turns[len(turns)-1].Response
		}
	}
	stripNUL(cells)
	return cells, true
}
