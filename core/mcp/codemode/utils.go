//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/mark3labs/mcp-go/mcp"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// serverInstructionsComment renders the client's upstream instructions as the caller on ctx sees
// them, commented in profile's language, or "" if it advertises none. Shared by readToolFile and
// getToolDocs: every stub documenting a server carries them.
func (s *Host) serverInstructionsComment(ctx context.Context, profile *Profile, clientName string) string {
	client := s.clientManager.GetClientByName(clientName)
	if client == nil || client.ExecutionConfig == nil {
		return ""
	}
	// Client override first, then the configured global. The aggregate total stays out of it:
	// a stub carries one server, so being clamped by the whole-set budget would cut it early.
	limit := client.ExecutionConfig.MaxInstructionsLength
	if limit <= 0 {
		limit = s.clientManager.InstructionCaps().PerClient
	}
	return codemcp.InstructionsCommentBlockWithPrefix(s.clientManager.GetInstructionsForClient(ctx, client.ExecutionConfig.ID), limit, profile.CommentPrefix)
}

// stub gathers what profile's renderers document for clientName's tools: their callable names,
// the server's instructions, and whether a code mode server is bound under a name.
func (s *Host) stub(ctx context.Context, profile *Profile, toolsPerClient map[string][]schemas.ChatTool, clientName string, tools []schemas.ChatTool, toolNames toolNameCache, toolLevel bool) Stub {
	return Stub{
		Server:       clientName,
		Tools:        tools,
		Names:        toolNames.of(clientName, toolsPerClient[clientName]).names,
		ToolLevel:    toolLevel,
		Instructions: s.serverInstructionsComment(ctx, profile, clientName),
		Hidden:       s.hiddenGlobals(ctx, profile, toolsPerClient),
	}
}

// hiddenGlobals returns the globals of profile a code mode server is bound under, nil (and no
// allocation) when none is.
func (s *Host) hiddenGlobals(ctx context.Context, profile *Profile, toolsPerClient map[string][]schemas.ChatTool) []string {
	var hidden []string
	for _, name := range profile.ShadowedGlobals {
		if s.serverBound(ctx, toolsPerClient, name) {
			hidden = append(hidden, name)
		}
	}
	return hidden
}

// serverBound reports whether a code mode server with tools is bound as name, which keeps a
// global of that name (Starlark's json module) out of a script's reach.
func (s *Host) serverBound(ctx context.Context, toolsPerClient map[string][]schemas.ChatTool, name string) bool {
	if len(toolsPerClient[name]) == 0 {
		return false
	}
	client := s.clientManager.GetClientByName(name)
	return client != nil && client.ExecutionConfig != nil && client.ExecutionConfig.CodeModeFor(ctx)
}

// extractResultFromChatMessage parses a chat message's result as JSON if possible (as text when textDepth > 0).
func extractResultFromChatMessage(msg *schemas.ChatMessage, textDepth int) interface{} {
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		return nil
	}
	return decodeResult(*msg.Content.ContentStr, textDepth)
}

// decodeResult is decodeToolResult, or decodeToolResultText with a textDepth above zero.
func decodeResult(raw string, textDepth int) interface{} {
	if textDepth > 0 {
		return decodeToolResultText(raw, textDepth)
	}
	return decodeToolResult(raw)
}

// decodeToolResultText is decodeToolResult for an engine that decodes JSON itself: it builds no
// Go value graph, and hands JSON over as JSONText, the same JSON decodeToolResult would decode
// (a JSON string holding an object or array unwrapped once). Plain text and a JSON string are
// strings, as decodeToolResult gives them, and so is text that is not JSON to its end however
// deeply it nests. The text is checked by validJSON, which never recurses and keeps one bit per
// open level: JSON nested deeper than maxDepth is handed over as JSONText, and the engine refuses
// it at its nesting limit.
func decodeToolResultText(raw string, maxDepth int) interface{} {
	trimmed := strings.TrimSpace(raw)
	if valid, _ := validJSON(trimmed, maxDepth); !valid {
		return raw
	}
	if !strings.HasPrefix(trimmed, `"`) {
		return JSONText(trimmed)
	}
	wrapped := gjson.Parse(trimmed).String()
	inner := strings.TrimSpace(wrapped)
	if strings.HasPrefix(inner, "{") || strings.HasPrefix(inner, "[") {
		if valid, _ := validJSON(inner, maxDepth); valid {
			return JSONText(inner)
		}
	}
	return wrapped
}

// validJSON reports whether text is one JSON value to its end, by the rules gjson.Valid applies,
// without recursing, and with maxDepth above zero whether it opens arrays and objects nested deeper
// than maxDepth (deep). The arrays and objects still open are kept as one bit each (openStack), so
// the scan needs depth/8 bytes whatever the depth, and it stops at the first byte that is not
// JSON. It runs in O(len(text)) time.
func validJSON(text string, maxDepth int) (valid, deep bool) {
	const (
		wantValue      = iota // a value
		wantValueOrEnd        // a value or ']', just after '['
		wantKeyOrEnd          // a key or '}', just after '{'
		wantKey               // a key, after ','
		wantColon             // ':' after a key
		wantMore              // ',' or the end of the open array or object; spaces only at the top
	)
	var open openStack
	state := wantValue
	for i := 0; i < len(text); {
		c := text[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		switch state {
		case wantValue, wantValueOrEnd:
			if c == ']' && state == wantValueOrEnd {
				open.pop()
				state = wantMore
				i++
				continue
			}
			switch {
			case c == '[' || c == '{':
				if maxDepth > 0 && open.depth >= maxDepth {
					deep = true
				}
				open.push(c == '{')
				state = wantKeyOrEnd
				if c == '[' {
					state = wantValueOrEnd
				}
				i++
				continue
			case c == '"':
				end, ok := scanJSONString(text, i+1)
				if !ok {
					return false, deep
				}
				i = end
			case c == '-' || (c >= '0' && c <= '9'):
				end, ok := scanJSONNumber(text, i)
				if !ok {
					return false, deep
				}
				i = end
			case strings.HasPrefix(text[i:], "true"):
				i += 4
			case strings.HasPrefix(text[i:], "false"):
				i += 5
			case strings.HasPrefix(text[i:], "null"):
				i += 4
			default:
				return false, deep
			}
			state = wantMore
		case wantKeyOrEnd, wantKey:
			if c == '}' && state == wantKeyOrEnd {
				open.pop()
				state = wantMore
				i++
				continue
			}
			if c != '"' {
				return false, deep
			}
			end, ok := scanJSONString(text, i+1)
			if !ok {
				return false, deep
			}
			i = end
			state = wantColon
		case wantColon:
			if c != ':' {
				return false, deep
			}
			i++
			state = wantValue
		case wantMore:
			if open.depth == 0 {
				return false, deep
			}
			object := open.top()
			switch {
			case c == ',':
				state = wantKey
				if !object {
					state = wantValue
				}
			case (c == ']' && !object) || (c == '}' && object):
				open.pop()
			default:
				return false, deep
			}
			i++
		}
	}
	return state == wantMore && open.depth == 0, deep
}

// openStack holds the arrays and objects a JSON scan has open, one bit each: set for an object.
type openStack struct {
	bits  []uint64
	depth int
}

// push opens an object, or an array when object is false.
func (s *openStack) push(object bool) {
	word, bit := s.depth/64, uint(s.depth%64)
	if word == len(s.bits) {
		if len(s.bits) == cap(s.bits) { // doubled, so growing costs at most twice the final size
			grown := make([]uint64, len(s.bits), max(4, 2*cap(s.bits)))
			copy(grown, s.bits)
			s.bits = grown
		}
		s.bits = s.bits[:word+1]
	}
	if object {
		s.bits[word] |= 1 << bit
	} else {
		s.bits[word] &^= 1 << bit
	}
	s.depth++
}

// pop closes the innermost open array or object.
func (s *openStack) pop() { s.depth-- }

// top reports whether the innermost open value is an object.
func (s *openStack) top() bool {
	word, bit := (s.depth-1)/64, uint((s.depth-1)%64)
	return s.bits[word]&(1<<bit) != 0
}

// scanJSONString returns the index after the JSON string whose contents start at i, and false
// when it is not one: a control character, an unknown escape or no closing quote.
func scanJSONString(text string, i int) (int, bool) {
	for ; i < len(text); i++ {
		switch c := text[i]; {
		case c < ' ':
			return i, false
		case c == '"':
			return i + 1, true
		case c == '\\':
			i++
			if i == len(text) {
				return i, false
			}
			switch text[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for j := 0; j < 4; j++ {
					i++
					if i >= len(text) || !isHexDigit(text[i]) {
						return i, false
					}
				}
			default:
				return i, false
			}
		}
	}
	return i, false
}

// scanJSONNumber returns the index after the JSON number starting at i, false when it is none.
func scanJSONNumber(text string, i int) (int, bool) {
	digits := func(i int) int {
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		return i
	}
	if text[i] == '-' {
		i++
	}
	if i == len(text) || text[i] < '0' || text[i] > '9' {
		return i, false
	}
	if text[i] == '0' {
		i++
	} else {
		i = digits(i)
	}
	if i < len(text) && text[i] == '.' {
		i++
		if i == len(text) || text[i] < '0' || text[i] > '9' {
			return i, false
		}
		i = digits(i)
	}
	if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
		i++
		if i < len(text) && (text[i] == '+' || text[i] == '-') {
			i++
		}
		if i == len(text) || text[i] < '0' || text[i] > '9' {
			return i, false
		}
		i = digits(i)
	}
	return i, true
}

// isHexDigit reports whether c is a hexadecimal digit.
func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// decodeToolResult turns a tool's text result into the value a script receives: the decoded
// JSON when the text is JSON, the text itself otherwise. Some servers wrap their JSON payload
// in a JSON string, so a decode that yields a string holding an object or array is decoded
// once more. A quoted scalar such as "123" stays the string the server sent.
func decodeToolResult(raw string) interface{} {
	var value interface{}
	if err := sonic.Unmarshal([]byte(raw), &value); err != nil {
		return raw
	}
	if wrapped, ok := value.(string); ok {
		trimmed := strings.TrimSpace(wrapped)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var inner interface{}
			if err := sonic.Unmarshal([]byte(trimmed), &inner); err == nil {
				return inner
			}
		}
	}
	return value
}

// joinTextBlocks joins a result's text blocks. Several blocks that are each valid JSON become
// one JSON array, so a server that sends one result per block still hands the script a list;
// anything else is joined with newlines so adjacent blocks never run together.
func joinTextBlocks(texts []string) string {
	if len(texts) > 1 {
		allJSON := true
		for _, text := range texts {
			if valid, _ := validJSON(text, 0); !valid {
				allJSON = false
				break
			}
		}
		if allJSON {
			size := len(texts) + 1 // the brackets and the commas between blocks
			for _, text := range texts {
				size += len(text)
			}
			var sb strings.Builder
			sb.Grow(size)
			sb.WriteByte('[')
			for i, text := range texts {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString(text)
			}
			sb.WriteByte(']')
			return sb.String()
		}
	}
	return strings.Join(texts, "\n")
}

// extractResultFromResponsesMessage extracts the result or error from a ResponsesMessage.
func extractResultFromResponsesMessage(msg *schemas.ResponsesMessage, textDepth int) (interface{}, error) {
	if msg == nil {
		return nil, nil
	}

	if msg.ResponsesToolMessage != nil {
		if toolError := msg.ResponsesToolMessage.Error; toolError.IsError() {
			errText := toolError.Text()
			if errText == "" {
				errText = "tool call returned an error"
			}
			return nil, fmt.Errorf("%s", errText)
		}

		if msg.ResponsesToolMessage.Output != nil {
			if msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != nil {
				return decodeResult(*msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr, textDepth), nil
			}

			if len(msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks) > 0 {
				var textParts []string
				for _, block := range msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks {
					if block.Text != nil {
						textParts = append(textParts, *block.Text)
					}
				}
				if len(textParts) > 0 {
					return decodeResult(joinTextBlocks(textParts), textDepth), nil
				}
			}
		}
	}

	return nil, nil
}

// codeModeDiagnosticBytes bounds any tool text surfaced to the caller.
const codeModeDiagnosticBytes = 2048

// truncateDiagnostic bounds caller-visible text without JSON-encoding it. Cuts on
// a rune boundary: it is raised as an error, not only escaped into a log line.
func truncateDiagnostic(text string) string {
	if len(text) <= codeModeDiagnosticBytes {
		return text
	}
	// The marker counts against the cap, so reserve it before picking the prefix.
	const marker = "... (truncated)"
	cut := text[:codeModeDiagnosticBytes-len(marker)]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + marker
}

const structuredMediaKey = "_media"

// structuredMediaObject reports whether media can be named without replacing server data.
func structuredMediaObject(result *mcp.CallToolResult) (map[string]any, bool) {
	object, ok := result.StructuredContent.(map[string]any)
	if !ok || object == nil {
		return nil, false
	}
	_, taken := object[structuredMediaKey]
	return object, !taken
}

// Bound placeholder count and size before allocating the structured projection.
func structuredMediaPlaceholders(result *mcp.CallToolResult, valueLimit int) ([]string, error) {
	var names []string
	size := 0
	for _, block := range result.Content {
		kind, data := mediaKind(block)
		if data == "" {
			continue
		}
		if len(names) >= valueLimit/128 || len(kind) > valueLimit-size {
			return nil, ErrToolResultLimit
		}
		name := schemas.MediaPlaceholder(kind, len(data))
		if len(name) > valueLimit-size {
			return nil, ErrToolResultLimit
		}
		size += len(name)
		names = append(names, name)
	}
	return names, nil
}

// extractTextFromMCPResponse extracts text content from an MCP tool response,
// bounded by valueLimit bytes.
func extractTextFromMCPResponse(toolResponse *mcp.CallToolResult, toolName string, valueLimit int) (string, error) {
	if toolResponse == nil {
		return fmt.Sprintf("MCP tool '%s' executed successfully", toolName), nil
	}
	// Structured content is the machine-readable result the MCP spec defines; the text
	// blocks beside it are a copy kept for older clients. An error result keeps its text.
	if !toolResponse.IsError && toolResponse.StructuredContent != nil {
		value := toolResponse.StructuredContent
		if object, ok := structuredMediaObject(toolResponse); ok {
			names, err := structuredMediaPlaceholders(toolResponse, valueLimit)
			if err != nil {
				return "", err
			}
			if len(names) > 0 {
				named := maps.Clone(object)
				named[structuredMediaKey] = names
				value = named
			}
		}
		encoded, err := schemas.MarshalSorted(value)
		if err != nil {
			return "", err
		}
		if len(encoded) > valueLimit {
			return "", ErrToolResultLimit
		}
		return string(encoded), nil
	}
	if len(toolResponse.Content) > valueLimit/128 {
		return "", ErrToolResultLimit
	}
	blocks := make([]string, 0, len(toolResponse.Content))
	size := 0
	for _, contentBlock := range toolResponse.Content {
		if contentBlock = codemcp.ContentValue(contentBlock); contentBlock == nil {
			continue
		}
		var parts []string
		switch content := contentBlock.(type) {
		case mcp.TextContent:
			parts = []string{content.Text}
		case mcp.ImageContent, mcp.AudioContent:
			kind, data := mediaKind(contentBlock)
			if len(kind) > valueLimit-size {
				return "", ErrToolResultLimit
			}
			parts = []string{schemas.MediaPlaceholder(kind, len(data))}
		case mcp.EmbeddedResource:
			parts = []string{embeddedResourceText(content.Resource)}
		case mcp.ResourceLink:
			remaining := valueLimit - 256
			check := func(value string) bool {
				if len(value) > remaining/6 {
					return false
				}
				remaining -= 6 * len(value)
				return true
			}
			for _, value := range []string{content.Type, content.URI, content.Name, content.Description, content.MIMEType} {
				if !check(value) {
					return "", ErrToolResultLimit
				}
			}
			if content.Annotations != nil {
				if len(content.Annotations.Audience) > remaining/32 {
					return "", ErrToolResultLimit
				}
				remaining -= len(content.Annotations.Audience) * 32
				for _, role := range content.Annotations.Audience {
					if !check(string(role)) {
						return "", ErrToolResultLimit
					}
				}
			}
			encoded, err := schemas.MarshalSorted(content)
			if err != nil {
				return "", err
			}
			parts = []string{string(encoded)}
		default:
			return "", fmt.Errorf("unsupported code mode tool content type %T", contentBlock)
		}
		if len(blocks) > 0 {
			size++ // the separator joinTextBlocks puts between blocks
		}
		for _, part := range parts {
			if len(part) > valueLimit-size {
				return "", ErrToolResultLimit
			}
			size += len(part)
		}
		blocks = append(blocks, strings.Join(parts, ""))
	}
	if text := strings.TrimSpace(joinTextBlocks(blocks)); text != "" {
		return text, nil
	}
	return fmt.Sprintf("MCP tool '%s' executed successfully", toolName), nil
}

// orKind is mimeType, or kind when the server named none.
func orKind(mimeType, kind string) string {
	if mimeType == "" {
		return kind
	}
	return mimeType
}

// embeddedResourceText is an embedded resource's text, or a placeholder for its blob.
func embeddedResourceText(resource mcp.ResourceContents) string {
	switch contents := codemcp.ResourceValue(resource).(type) {
	case mcp.TextResourceContents:
		return contents.Text
	case mcp.BlobResourceContents:
		return schemas.MediaPlaceholder(orKind(contents.MIMEType, "resource "+contents.URI), len(contents.Blob))
	}
	return "[embedded resource returned by the tool, not shown]"
}

// fencedText wraps model-facing text in a Markdown code fence. Code mode output
// is plain text: .pyi comments and listing headers start with "#", which
// Markdown-rendering clients otherwise draw as headings. The fence never
// collides with the content because it outgrows every backtick run. content is
// kept as is, so a caller that counted or selected its lines gets every one of
// them back; callers trim a trailing newline they do not want shown.
func fencedText(content, language string) string {
	longest, run := 0, 0
	for i := range len(content) {
		if content[i] == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	fenceLen := max(3, longest+1)
	var sb strings.Builder
	sb.Grow(2*fenceLen + len(language) + len(content) + 2)
	for range fenceLen {
		sb.WriteByte('`')
	}
	sb.WriteString(language)
	sb.WriteByte('\n')
	sb.WriteString(content)
	sb.WriteByte('\n')
	for range fenceLen {
		sb.WriteByte('`')
	}
	return sb.String()
}

// availableServersLine returns the one-line server footer for a failed
// executeToolCode run, or "" when no server is bound.
func availableServersLine(serverKeys []string) string {
	if len(serverKeys) == 0 {
		return ""
	}
	return "\n\nAvailable servers: " + strings.Join(serverKeys, ", ")
}

// createToolResponseMessage creates a tool response message with the execution result.
// isError marks the result failed so a CodeMode lookup or sandbox failure is not
// replayed to the model as a successful answer.
func createToolResponseMessage(toolCall schemas.ChatAssistantMessageToolCall, responseText string, isError bool) *schemas.ChatMessage {
	toolMsg := &schemas.ChatToolMessage{
		ToolCallID: toolCall.ID,
	}
	if isError {
		toolMsg.IsError = schemas.Ptr(true)
	}

	return &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleTool,
		Content: &schemas.ChatMessageContent{
			ContentStr: &responseText,
		},
		ChatToolMessage: toolMsg,
	}
}

// parseToolName normalizes a raw tool name into a Starlark-compatible identifier.
func parseToolName(toolName string) string {
	if toolName == "" {
		return ""
	}

	var result strings.Builder
	runes := []rune(toolName)

	// Process first character - must be letter, underscore, or dollar sign
	if len(runes) > 0 {
		first := runes[0]
		if unicode.IsLetter(first) || first == '_' || first == '$' {
			result.WriteRune(unicode.ToLower(first))
		} else {
			// If first char is invalid, prefix with underscore
			result.WriteRune('_')
			if unicode.IsDigit(first) {
				result.WriteRune(first)
			}
		}
	}

	// Process remaining characters
	for i := 1; i < len(runes); i++ {
		r := runes[i]
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' {
			result.WriteRune(unicode.ToLower(r))
		} else if unicode.IsSpace(r) || r == '-' {
			// Replace spaces and hyphens with single underscore
			// Avoid consecutive underscores
			if result.Len() > 0 && result.String()[result.Len()-1] != '_' {
				result.WriteRune('_')
			}
		}
		// Skip other invalid characters
	}

	parsed := result.String()

	// Remove trailing underscores
	parsed = strings.TrimRight(parsed, "_")

	// Ensure we have at least one character
	if parsed == "" {
		return "tool"
	}

	return parsed
}

// getCanonicalToolName returns the identifier a raw tool name normalizes to. Two
// raw names on one server can share it; callableChatToolNames gives each its own.
func getCanonicalToolName(clientName, originalToolName string) string {
	return parseToolName(stripClientPrefix(originalToolName, clientName))
}

// serverToolNames holds what one server's tools are called by: names maps each
// raw tool name to its callable name, bindings every identifier executeToolCode
// binds to the raw name it calls (see codemcp.CodeModeToolNames).
type serverToolNames struct {
	names    map[string]string
	bindings map[string]string
}

// toolNameCache computes each server's serverToolNames once per tool call, so
// the lookups, stubs and docs one call renders share them.
type toolNameCache map[string]serverToolNames

// of returns the names of clientName's tools, computing them on first use.
func (c toolNameCache) of(clientName string, tools []schemas.ChatTool) serverToolNames {
	if cached, ok := c[clientName]; ok {
		return cached
	}
	var computed serverToolNames
	computed.names, computed.bindings = codemcp.CodeModeToolNames(clientName, rawToolNames(tools))
	c[clientName] = computed
	return computed
}

// callableChatToolNames maps each raw tool name of one server to the exact
// identifier it is called by in executeToolCode, which is also its file name
// and its def name (see codemcp.CodeModeCallableNames).
func callableChatToolNames(clientName string, tools []schemas.ChatTool) map[string]string {
	return codemcp.CodeModeCallableNames(clientName, rawToolNames(tools))
}

// rawToolNames returns the raw names of tools.
func rawToolNames(tools []schemas.ChatTool) []string {
	rawNames := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function != nil && tool.Function.Name != "" {
			rawNames = append(rawNames, tool.Function.Name)
		}
	}
	return rawNames
}

// getCompatibilityToolAlias returns the case-preserving alias derived from the raw tool name.
// This is used as a compatibility alias when the raw name is still a valid Starlark identifier.
func getCompatibilityToolAlias(clientName, originalToolName string) string {
	return strings.ReplaceAll(stripClientPrefix(originalToolName, clientName), "-", "_")
}

// matchesToolReference reports whether the requested tool name matches any supported identifier form.
// We accept the canonical callable name plus legacy display forms for backward compatibility.
func matchesToolReference(requestedToolName, clientName, originalToolName string) bool {
	requested := strings.ToLower(requestedToolName)
	if requested == "" {
		return false
	}

	candidates := []string{
		getCanonicalToolName(clientName, originalToolName),
		getCompatibilityToolAlias(clientName, originalToolName),
		stripClientPrefix(originalToolName, clientName),
	}

	for _, candidate := range candidates {
		if candidate != "" && requested == strings.ToLower(candidate) {
			return true
		}
	}

	return false
}

// findToolReference returns the index of the tool requestedToolName names, or
// -1. Two raw names such as get-user and get_user share one canonical name, so
// an identifier executeToolCode binds (see codemcp.CodeModeToolNames) wins,
// then an exact raw name, then a callable name matched case-insensitively,
// then the first loose match: a listed file or a stub's name resolves to the
// tool it was shown for, in any case, and a bound alias to the tool it calls.
// Callable names are lowercase and unique per server, so comparing them with
// the lowercased request names at most one tool, including a suffixed one such
// as get_user_2. EqualFold would not: it folds ſ (U+017F) to s, so crm-ſearch
// could answer a request for SEARCH ahead of crm-search. server holds the
// names of tools, the server's tools.
func findToolReference(tools []schemas.ChatTool, server serverToolNames, requestedToolName, clientName string) int {
	if bound, ok := server.bindings[requestedToolName]; ok {
		for i, tool := range tools {
			if tool.Function != nil && tool.Function.Name == bound {
				return i
			}
		}
	}
	for i, tool := range tools {
		if tool.Function != nil && stripClientPrefix(tool.Function.Name, clientName) == requestedToolName {
			return i
		}
	}
	lowered := strings.ToLower(requestedToolName)
	for i, tool := range tools {
		if tool.Function != nil && server.names[tool.Function.Name] == lowered {
			return i
		}
	}
	// The loose forms normalize every name, so they are tried only when
	// nothing above matched.
	for i, tool := range tools {
		if tool.Function != nil && matchesToolReference(requestedToolName, clientName, tool.Function.Name) {
			return i
		}
	}
	return -1
}

// validateNormalizedToolName validates a normalized tool name to prevent path traversal.
func validateNormalizedToolName(normalizedName string) error {
	if normalizedName == "" {
		return fmt.Errorf("tool name cannot be empty after normalization")
	}
	if strings.Contains(normalizedName, "/") {
		return fmt.Errorf("tool name cannot contain '/' (path separator) after normalization: %s", normalizedName)
	}
	if strings.Contains(normalizedName, "..") {
		return fmt.Errorf("tool name cannot contain '..' (path traversal) after normalization: %s", normalizedName)
	}
	return nil
}

// stripClientPrefix removes the client name prefix from a tool name.
func stripClientPrefix(prefixedToolName, clientName string) string {
	prefix := clientName + "-"
	if strings.HasPrefix(prefixedToolName, prefix) {
		return strings.TrimPrefix(prefixedToolName, prefix)
	}
	// If prefix doesn't match, return as-is (shouldn't happen, but be safe)
	return prefixedToolName
}
