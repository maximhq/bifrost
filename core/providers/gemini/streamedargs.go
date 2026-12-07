package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

// Vertex streamFunctionCallArguments sends a function call as a start part (name, id,
// thoughtSignature, willContinue), continuation parts that carry partialArgs pieces, and a
// bare {"functionCall":{}} end part. geminiStreamedCall turns the pieces back into the
// call's JSON arguments as append-only text, so each part's text can go out as one
// arguments delta, the way OpenAI streams tool call arguments.

// DefaultStreamFunctionCallArguments reports whether model streams function call
// arguments on Vertex when its datasheet row does not say: Gemini 3 and newer, except
// gemini-3.1-flash-lite, which the Vertex docs leave out.
func DefaultStreamFunctionCallArguments(model string) bool {
	return isGemini3Plus(model) && !strings.Contains(strings.ToLower(model), "gemini-3.1-flash-lite")
}

// ApplyStreamFunctionCallArguments asks Vertex to stream function call arguments on a
// streaming generateContent request. Vertex rejects the flag next to any built-in tool, and
// writes object keys raw into piece paths, so it is set only when every tool is a plain
// function declaration whose property names cannot be read as path syntax. A /genai client
// decides for itself (RecordStreamFunctionCallArguments): one that did not ask never gets
// it. On other routes eagerInputStreamingOff turns it off: the caller sets it when every
// function tool sets eager_input_streaming false, Bedrock's rule for its request-wide beta.
// The field is only ever written true; a request that does not qualify is left untouched.
func ApplyStreamFunctionCallArguments(ctx *schemas.BifrostContext, req *GeminiGenerationRequest, caps schemas.ModelCaps, eagerInputStreamingOff bool) {
	if req == nil || len(req.Tools) == 0 || eagerInputStreamingOff {
		return
	}
	if asked, recorded := streamFunctionCallArgumentsChoice(ctx); recorded && !asked {
		return
	}
	if req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig != nil &&
		req.ToolConfig.FunctionCallingConfig.Mode == FunctionCallingConfigModeNone {
		return
	}
	if !caps.SupportsStreamFunctionCallArguments(DefaultStreamFunctionCallArguments(caps.Model())) {
		return
	}
	declarations := 0
	for i := range req.Tools {
		tool := &req.Tools[i]
		if tool.Retrieval != nil || tool.GoogleSearch != nil || tool.GoogleSearchRetrieval != nil ||
			tool.EnterpriseWebSearch != nil || tool.GoogleMaps != nil || tool.URLContext != nil ||
			tool.ComputerUse != nil || tool.CodeExecution != nil {
			return
		}
		for _, fd := range tool.FunctionDeclarations {
			if fd == nil {
				continue
			}
			if !geminiStreamableParameters(fd) {
				return
			}
			declarations++
		}
	}
	if declarations == 0 {
		return
	}
	if req.ToolConfig == nil {
		req.ToolConfig = &ToolConfig{}
	}
	if req.ToolConfig.FunctionCallingConfig == nil {
		req.ToolConfig.FunctionCallingConfig = &FunctionCallingConfig{}
	}
	req.ToolConfig.FunctionCallingConfig.StreamFunctionCallArguments = new(true)
}

// geminiStreamFunctionCallArgumentsKey holds whether a /genai client set
// toolConfig.functionCallingConfig.streamFunctionCallArguments. Other routes leave it unset.
type geminiStreamFunctionCallArgumentsKeyType struct{}

var geminiStreamFunctionCallArgumentsKey = geminiStreamFunctionCallArgumentsKeyType{}

// RecordStreamFunctionCallArguments stores whether a /genai request asked for its function
// call arguments to stream as partialArgs, for the Vertex request and the /genai response.
func RecordStreamFunctionCallArguments(ctx *schemas.BifrostContext, req *GeminiGenerationRequest) {
	if ctx == nil || req == nil {
		return
	}
	asked := req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig != nil &&
		geminiWillContinue(req.ToolConfig.FunctionCallingConfig.StreamFunctionCallArguments)
	ctx.SetValue(geminiStreamFunctionCallArgumentsKey, asked)
}

// StreamFunctionCallArgumentsRequested reports whether a /genai client asked for streamed
// function call arguments.
func StreamFunctionCallArgumentsRequested(ctx *schemas.BifrostContext) bool {
	asked, _ := streamFunctionCallArgumentsChoice(ctx)
	return asked
}

// streamFunctionCallArgumentsChoice returns a /genai client's choice; recorded is false on
// routes where the gateway decides.
func streamFunctionCallArgumentsChoice(ctx *schemas.BifrostContext) (asked, recorded bool) {
	if ctx == nil {
		return false, false
	}
	asked, recorded = ctx.Value(geminiStreamFunctionCallArgumentsKey).(bool)
	return asked, recorded
}

// geminiStreamableParameters reports whether no property name in fd's parameters contains
// '.', '[' or '{', which a streamed piece path could not tell apart from nesting.
func geminiStreamableParameters(fd *FunctionDeclaration) bool {
	if fd.Parameters != nil && !geminiSchemaKeysPathSafe(fd.Parameters) {
		return false
	}
	switch raw := fd.ParametersJSONSchema.(type) {
	case nil:
		return true
	case json.RawMessage:
		return geminiJSONKeysPathSafe(raw)
	case []byte:
		return geminiJSONKeysPathSafe(raw)
	default:
		return false
	}
}

// geminiSchemaKeysPathSafe walks a typed schema's property names.
func geminiSchemaKeysPathSafe(s *Schema) bool {
	if s == nil {
		return true
	}
	for name, prop := range s.Properties {
		if name == "" || strings.ContainsAny(name, ".[{") || !geminiSchemaKeysPathSafe(prop) {
			return false
		}
	}
	for _, sub := range s.AnyOf {
		if !geminiSchemaKeysPathSafe(sub) {
			return false
		}
	}
	return geminiSchemaKeysPathSafe(s.Items)
}

// geminiJSONKeysPathSafe reports whether no object key in raw JSON contains '.', '[' or
// '{'. It jumps between quotes, so long descriptions cost a byte search, not a decode.
func geminiJSONKeysPathSafe(raw []byte) bool {
	for i := 0; i < len(raw); {
		start := bytes.IndexByte(raw[i:], '"')
		if start < 0 {
			return true
		}
		start += i + 1
		end := start
		for {
			n := bytes.IndexByte(raw[end:], '"')
			if n < 0 {
				return true
			}
			end += n
			backslashes := 0
			for k := end - 1; k >= start && raw[k] == '\\'; k-- {
				backslashes++
			}
			if backslashes%2 == 0 {
				break
			}
			end++
		}
		next := end + 1
		for next < len(raw) && (raw[next] == ' ' || raw[next] == '\n' || raw[next] == '\t' || raw[next] == '\r') {
			next++
		}
		if next < len(raw) && raw[next] == ':' {
			if end == start {
				return false
			}
			for _, b := range raw[start:end] {
				if b == '.' || b == '[' || b == '{' {
					return false
				}
			}
		}
		i = end + 1
	}
	return true
}

// isGeminiStreamedCallStart reports whether fc opens a call whose arguments stream.
func isGeminiStreamedCallStart(fc *FunctionCall) bool {
	return fc.Name != "" && len(fc.Args) == 0 && (len(fc.PartialArgs) > 0 || geminiWillContinue(fc.WillContinue))
}

// isGeminiStreamedCallContinuation reports whether fc continues an open streamed call.
func isGeminiStreamedCallContinuation(fc *FunctionCall) bool {
	return fc != nil && fc.Name == "" && len(fc.Args) == 0
}

// geminiPartEndsStreamedCall reports whether part, arriving while a streamed call is
// open, closes it: anything but a continuation of that call or an empty part.
func geminiPartEndsStreamedCall(part *Part) bool {
	if part.FunctionCall != nil {
		return !isGeminiStreamedCallContinuation(part.FunctionCall)
	}
	return part.Text != "" || part.InlineData != nil || part.FileData != nil || part.ExecutableCode != nil ||
		part.CodeExecutionResult != nil || part.FunctionResponse != nil || part.ToolCall != nil || part.ToolResponse != nil
}

func geminiWillContinue(v *bool) bool { return v != nil && *v }

// appendGeminiStreamedArgsDelta adds the call's unsent arguments text as a chat tool call
// delta, which carries only the index after the call's first delta.
func appendGeminiStreamedArgsDelta(toolCalls []schemas.ChatAssistantMessageToolCall, c *geminiStreamedCall) []schemas.ChatAssistantMessageToolCall {
	d := c.delta()
	if d == "" {
		return toolCalls
	}
	return append(toolCalls, schemas.ChatAssistantMessageToolCall{
		Index:    uint16(c.index),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: d},
	})
}

// geminiArgsSeg is one step of a piece path: an object key, or an array index when index >= 0.
type geminiArgsSeg struct {
	key   string
	index int
}

// geminiArgsFrame is an open container in the arguments being rebuilt.
type geminiArgsFrame struct {
	seg      geminiArgsSeg // step from the parent; unused for the root
	isArray  bool
	children int
}

// geminiStreamedCall is the open streamed call of one stream. Its memory is the call's
// arguments text, held until the call closes; reset keeps small buffers for the next call.
type geminiStreamedCall struct {
	open    bool
	ended   bool   // the arguments JSON is closed
	index   int    // chat tool_calls index, or Responses output index
	itemID  string // Responses item id
	callID  string // call id the item was opened with; on chat it carries the thought signature
	name    string
	sig     []byte // Responses only: thought signature for the reasoning item after the call
	text    []byte // arguments so far
	sent    int    // bytes of text already emitted as deltas
	strPath string // path of the string value still open, "" when none
	frames  []geminiArgsFrame
	segs    []geminiArgsSeg
}

// begin opens a call; its arguments start empty.
func (c *geminiStreamedCall) begin(index int, callID, name string) {
	c.reset()
	c.open = true
	c.index = index
	c.callID = callID
	c.name = name
}

// reset forgets the call, keeping buffers that stay small. It clears what they held, so a
// pooled state keeps no keys or arguments of the call.
func (c *geminiStreamedCall) reset() {
	clear(c.frames[:cap(c.frames)])
	clear(c.segs[:cap(c.segs)])
	text, frames, segs := c.text[:0], c.frames[:0], c.segs[:0]
	if cap(text) > 64*1024 {
		text = nil
	} else {
		clear(c.text)
	}
	*c = geminiStreamedCall{text: text, frames: frames, segs: segs}
}

// delta returns the arguments text not yet emitted.
func (c *geminiStreamedCall) delta() string {
	if c.sent == len(c.text) {
		return ""
	}
	d := string(c.text[c.sent:])
	c.sent = len(c.text)
	return d
}

// add writes the part's pieces, then closes the arguments when the call says no more follow.
func (c *geminiStreamedCall) add(fc *FunctionCall) {
	for _, piece := range fc.PartialArgs {
		if piece != nil {
			c.write(piece)
		}
	}
	if !geminiWillContinue(fc.WillContinue) {
		c.end()
	}
}

// write appends one piece. A string stays open until a piece for another path arrives, so a
// string sent in several pieces is one value. Pieces whose path cannot be read are skipped.
func (c *geminiStreamedCall) write(piece *PartialArg) {
	if c.ended {
		return
	}
	if c.strPath != "" {
		if piece.JSONPath == c.strPath && piece.NumberValue == "" && piece.BoolValue == nil {
			if piece.StringValue != nil {
				c.text = appendJSONStringBody(c.text, *piece.StringValue)
			}
			return // a piece with no value at the string's path ends it, like stringValue ""
		}
		c.text = append(c.text, '"')
		c.strPath = ""
	}
	segs, marker, ok := parseGeminiArgsPath(piece.JSONPath, c.segs[:0])
	c.segs = segs
	if !ok {
		return
	}
	// A marker names a container; a value lives in the container its last step leaves.
	containers := len(segs)
	if marker == 0 {
		if containers == 0 {
			return
		}
		containers--
	}
	if len(c.frames) == 0 {
		c.text = append(c.text, '{')
		c.frames = append(c.frames, geminiArgsFrame{})
	}
	// frames[k+1] is the container reached by segs[k]; close the ones this path leaves.
	k := 0
	for k < containers && k+1 < len(c.frames) && c.frames[k+1].seg == segs[k] {
		k++
	}
	for len(c.frames) > k+1 {
		c.closeFrame()
	}
	for ; k < containers; k++ {
		isArray := marker == '['
		if k+1 < containers || marker == 0 {
			isArray = segs[k+1].index >= 0
		}
		c.member(segs[k])
		if isArray {
			c.text = append(c.text, '[')
		} else {
			c.text = append(c.text, '{')
		}
		c.frames = append(c.frames, geminiArgsFrame{seg: segs[k], isArray: isArray})
	}
	if marker != 0 {
		return
	}
	c.member(segs[containers])
	switch {
	case piece.StringValue != nil:
		c.text = append(c.text, '"')
		c.text = appendJSONStringBody(c.text, *piece.StringValue)
		c.strPath = piece.JSONPath
	case piece.NumberValue != "":
		c.text = append(c.text, piece.NumberValue...)
	case piece.BoolValue != nil && *piece.BoolValue:
		c.text = append(c.text, "true"...)
	case piece.BoolValue != nil:
		c.text = append(c.text, "false"...)
	default:
		c.text = append(c.text, "null"...)
	}
}

// end closes the open string and every open container, making the arguments valid JSON.
func (c *geminiStreamedCall) end() {
	if c.ended {
		return
	}
	if c.strPath != "" {
		c.text = append(c.text, '"')
		c.strPath = ""
	}
	if len(c.frames) == 0 {
		c.text = append(c.text, '{')
		c.frames = append(c.frames, geminiArgsFrame{})
	}
	for len(c.frames) > 0 {
		c.closeFrame()
	}
	c.ended = true
}

// member writes the separator and, inside an object, the key that precede a new member.
func (c *geminiStreamedCall) member(seg geminiArgsSeg) {
	parent := &c.frames[len(c.frames)-1]
	if parent.children > 0 {
		c.text = append(c.text, ',')
	}
	parent.children++
	if !parent.isArray {
		c.text = append(c.text, '"')
		c.text = appendJSONStringBody(c.text, seg.key)
		c.text = append(c.text, '"', ':')
	}
}

func (c *geminiStreamedCall) closeFrame() {
	if c.frames[len(c.frames)-1].isArray {
		c.text = append(c.text, ']')
	} else {
		c.text = append(c.text, '}')
	}
	c.frames = c.frames[:len(c.frames)-1]
}

// parseGeminiArgsPath splits a piece path ("$.a.b[0]", "$['a.b']", "$.tags[]", "$.meta{}") into steps,
// appended to segs. marker is '[' or '{' when the path names a container rather than a value.
func parseGeminiArgsPath(path string, segs []geminiArgsSeg) (_ []geminiArgsSeg, marker byte, ok bool) {
	if path == "" || path[0] != '$' {
		return segs, 0, false
	}
	for i := 1; i < len(path); {
		switch path[i] {
		case '.':
			j := i + 1
			for j < len(path) && path[j] != '.' && path[j] != '[' && path[j] != '{' {
				j++
			}
			if j == i+1 {
				return segs, 0, false
			}
			segs = append(segs, geminiArgsSeg{key: path[i+1 : j], index: -1})
			i = j
		case '[':
			if i+1 < len(path) && (path[i+1] == '\'' || path[i+1] == '"') {
				name, next, ok := parseGeminiPathName(path, i+1)
				if !ok || next >= len(path) || path[next] != ']' {
					return segs, 0, false
				}
				segs = append(segs, geminiArgsSeg{key: name, index: -1})
				i = next + 1
				continue
			}
			if i+1 < len(path) && path[i+1] == ']' {
				return segs, '[', i+2 == len(path)
			}
			j, n := i+1, 0
			for j < len(path) && j-i <= 9 && path[j] >= '0' && path[j] <= '9' {
				n = n*10 + int(path[j]-'0')
				j++
			}
			if j == i+1 || j >= len(path) || path[j] != ']' {
				return segs, 0, false
			}
			segs = append(segs, geminiArgsSeg{index: n})
			i = j + 1
		case '{':
			return segs, '{', i+2 == len(path) && path[i+1] == '}'
		default:
			return segs, 0, false
		}
	}
	return segs, 0, true
}

// parseGeminiPathName reads an RFC 9535 quoted name ('a.b' or "a.b") starting at the quote
// path[i], returning it decoded and the index after the closing quote.
func parseGeminiPathName(path string, i int) (name string, next int, ok bool) {
	quote, j, plain := path[i], i+1, true
	for ; j < len(path) && path[j] != quote; j++ {
		if path[j] == '\\' {
			plain = false
			j++
		}
	}
	if j >= len(path) {
		return "", 0, false
	}
	if plain {
		return path[i+1 : j], j + 1, true
	}
	// The escapes are JSON's plus \', so the name decodes as a JSON string once \' is
	// unescaped and a bare " is escaped.
	buf := make([]byte, 0, j-i+2)
	buf = append(buf, '"')
	for k := i + 1; k < j; k++ {
		switch c := path[k]; {
		case c == '\\' && path[k+1] == '\'':
			buf = append(buf, '\'')
			k++
		case c == '\\':
			buf = append(buf, c, path[k+1])
			k++
		case c == '"':
			buf = append(buf, '\\', '"')
		default:
			buf = append(buf, c)
		}
	}
	if sonic.Unmarshal(append(buf, '"'), &name) != nil {
		return "", 0, false
	}
	return name, j + 1, true
}

// appendJSONStringBody appends s escaped for the inside of a JSON string literal.
func appendJSONStringBody(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	start := 0
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x20 && b != '"' && b != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		switch b {
		case '"', '\\':
			dst = append(dst, '\\', b)
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xF])
		}
		start = i + 1
	}
	return append(dst, s[start:]...)
}

// processGeminiStreamedFunctionCallPart handles a part of a call whose arguments Vertex
// streams. The start part opens the function_call item as processGeminiFunctionCallPart
// does; each part's arguments go out as one delta, and the item closes when the call ends.
func processGeminiStreamedFunctionCallPart(part *Part, state *GeminiResponsesStreamState, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	var responses []*schemas.BifrostResponsesStreamResponse
	fc := part.FunctionCall
	call := &state.streamedCall
	if !call.open {
		if closeResponses := state.closeTextItemIfOpen(sequenceNumber); closeResponses != nil {
			responses = append(responses, closeResponses...)
		}
		outputIndex := state.nextOutputIndex()
		toolUseID := fc.ID
		if toolUseID == "" {
			toolUseID = newGeminiCallID()
		}
		itemID := "fc_" + schemas.GetRandomString(50)
		state.ItemIDs[outputIndex] = itemID
		state.ToolCallIDs[outputIndex] = toolUseID
		state.ToolCallNames[outputIndex] = fc.Name
		call.begin(outputIndex, toolUseID, fc.Name)
		call.itemID = itemID
		call.sig = part.ThoughtSignature
		state.HasStartedToolCall = true
		item := &schemas.ResponsesMessage{
			ID:     &itemID,
			Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			Status: schemas.Ptr("in_progress"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    &toolUseID,
				Name:      &fc.Name,
				Arguments: schemas.Ptr(""),
			},
			ProviderNativeParts: callSignaturePayload(part.ThoughtSignature),
		}
		if state.ClientToolSearchName != "" && fc.Name == state.ClientToolSearchName {
			// A client tool_search_call carries its arguments whole, so none stream as deltas.
			toClientToolSearchCall(item)
			item.Arguments = nil
		}
		responses = append(responses, &schemas.BifrostResponsesStreamResponse{
			Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
			SequenceNumber: sequenceNumber + len(responses),
			OutputIndex:    &outputIndex,
			ItemID:         &itemID,
			Item:           item,
		})
	}
	call.add(fc)
	if call.ended {
		return append(responses, closeGeminiStreamedCall(state, true, sequenceNumber+len(responses))...)
	}
	return append(responses, streamedArgsDeltaEvent(state, sequenceNumber+len(responses))...)
}

// streamedArgsDeltaEvent emits the open call's unsent arguments as one delta event.
func streamedArgsDeltaEvent(state *GeminiResponsesStreamState, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	call := &state.streamedCall
	if state.ClientToolSearchName != "" && call.name == state.ClientToolSearchName {
		return nil
	}
	d := call.delta()
	if d == "" {
		return nil
	}
	outputIndex, itemID := call.index, call.itemID
	return []*schemas.BifrostResponsesStreamResponse{{
		Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
		SequenceNumber: sequenceNumber,
		OutputIndex:    &outputIndex,
		ItemID:         &itemID,
		Delta:          &d,
	}}
}

// closeGeminiStreamedCall closes the open streamed call's item. A complete call finishes its
// JSON and emits function_call_arguments.done; an incomplete one (the turn was cut off)
// keeps the partial arguments and ends with status incomplete, with no arguments.done.
func closeGeminiStreamedCall(state *GeminiResponsesStreamState, complete bool, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	call := &state.streamedCall
	if !call.open {
		return nil
	}
	if complete {
		call.end()
	}
	responses := streamedArgsDeltaEvent(state, sequenceNumber)
	outputIndex, itemID, callID, name, signature := call.index, call.itemID, call.callID, call.name, call.sig
	args := string(call.text)
	status := "incomplete"
	if complete {
		status = "completed"
		if state.ClientToolSearchName == "" || name != state.ClientToolSearchName {
			responses = append(responses, &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
				SequenceNumber: sequenceNumber + len(responses),
				OutputIndex:    &outputIndex,
				ItemID:         &itemID,
				Arguments:      &args,
			})
		}
	}
	item := &schemas.ResponsesMessage{
		ID:     &itemID,
		Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		Status: &status,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:    &callID,
			Name:      &name,
			Arguments: &args,
		},
		ProviderNativeParts: callSignaturePayload(signature),
	}
	if state.ClientToolSearchName != "" && name == state.ClientToolSearchName {
		toClientToolSearchCall(item)
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber: sequenceNumber + len(responses),
		OutputIndex:    &outputIndex,
		ItemID:         &itemID,
		Item:           item,
	})
	call.reset()
	// A call that was cut off is left out of a replay, so only a complete one gets the item.
	if complete {
		responses = append(responses, callSignatureReasoningEvents(signature, state, sequenceNumber+len(responses))...)
	}
	return responses
}

// mergeGeminiStreamedCalls folds a function call that history replays the way it streamed
// (a start part, partialArgs continuation parts spread over chunk contents, an empty end
// part, as the SDK chat records a streamed reply) back into one functionCall part with whole
// args. Only the call's own end completes it: the end part, or a piece part that says no more
// follow; text in between stays where it is. A call still open when another call starts, the
// next turn starts or history ends was cut off and never ran, so it is left out, as Vertex
// would not take it back. History without streamed pieces is returned as it is.
func mergeGeminiStreamedCalls(contents []Content) []Content {
	if !hasGeminiStreamedPieces(contents) {
		return contents
	}
	out := make([]Content, 0, len(contents))
	var call geminiStreamedCall
	var merged *FunctionCall
	var cutOff []*FunctionCall
	finish := func() {
		if merged == nil {
			return
		}
		if call.ended {
			merged.Args = json.RawMessage(bytes.Clone(call.text))
		} else {
			cutOff = append(cutOff, merged)
		}
		merged = nil
	}
	for _, content := range contents {
		if content.Role != "model" {
			finish()
		}
		parts := make([]*Part, 0, len(content.Parts))
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			fc := part.FunctionCall
			if merged != nil {
				if fc != nil && isGeminiStreamedCallContinuation(fc) {
					call.add(fc)
					if call.ended {
						finish()
					}
					continue
				}
				if fc != nil {
					finish() // another call while this one is open: it was cut off
				}
			}
			switch {
			case fc != nil && isGeminiStreamedCallStart(fc):
				start := *part
				merged = &FunctionCall{ID: fc.ID, Name: fc.Name}
				start.FunctionCall = merged
				parts = append(parts, &start)
				call.begin(0, "", "")
				call.add(fc)
				if call.ended {
					finish()
				}
			case fc != nil && isGeminiStreamedCallContinuation(fc):
				// A piece of a call whose start part is missing: nothing to rebuild it into.
			default:
				parts = append(parts, part)
			}
		}
		if len(parts) > 0 {
			content.Parts = parts
			out = append(out, content)
		}
	}
	finish()
	if len(cutOff) == 0 {
		return out
	}
	kept := out[:0]
	for _, content := range out {
		content.Parts = slices.DeleteFunc(content.Parts, func(p *Part) bool { return slices.Contains(cutOff, p.FunctionCall) })
		if len(content.Parts) > 0 {
			kept = append(kept, content)
		}
	}
	return kept
}

// hasGeminiStreamedPieces reports whether any function call part in contents carries
// partialArgs or willContinue.
func hasGeminiStreamedPieces(contents []Content) bool {
	for i := range contents {
		for _, part := range contents[i].Parts {
			if part != nil && part.FunctionCall != nil &&
				(len(part.FunctionCall.PartialArgs) > 0 || part.FunctionCall.WillContinue != nil) {
				return true
			}
		}
	}
	return false
}

// geminiArgsEncoder turns a function call's JSON arguments, arriving as text cut anywhere,
// into the partialArgs pieces Vertex streams: the reverse of geminiStreamedCall. A string
// goes out as it arrives and ends with an empty piece, a number, bool or null goes out once
// complete, and an empty container as a "[]" or "{}" marker. Text that is not a JSON object
// stops the pieces.
type geminiArgsEncoder struct {
	failed  bool
	state   uint8
	frames  []geminiEncFrame // open containers, the root object first
	key     []byte           // object key being read
	str     []byte           // string value bytes not sent yet
	strPath string           // path of the string value being read
	tok     []byte           // number or literal being read
	esc     uint8            // 0, 1 after '\', 2-5 while reading \u hex digits
	hex     rune
	hi      rune // high surrogate waiting for its pair
}

type geminiEncFrame struct {
	isArray bool
	members int    // members started
	key     string // key of the current member, objects only
}

const (
	encValue        uint8 = iota // a value
	encValueOrClose              // a value or ']' (array just opened)
	encKeyOrClose                // a key or '}' (object just opened)
	encKey                       // a key
	encColon                     // ':'
	encAfterValue                // ',' or a closing bracket
	encString                    // inside a string value
	encKeyString                 // inside a key
	encNumber                    // inside a number
	encLiteral                   // inside true, false or null
	encDone                      // the root object closed
)

// feed reads the next slice of the arguments text and appends the pieces it completes.
func (e *geminiArgsEncoder) feed(text string, pieces []*PartialArg) []*PartialArg {
	for i := 0; i < len(text) && !e.failed; i++ {
		b := text[i]
		switch e.state {
		case encString, encKeyString:
			dst := &e.str
			if e.state == encKeyString {
				dst = &e.key
			}
			if e.esc == 0 && b != '\\' && b != '"' {
				j := i + 1
				for j < len(text) && text[j] != '\\' && text[j] != '"' {
					j++
				}
				e.flushSurrogate(dst)
				*dst = append(*dst, text[i:j]...)
				i = j - 1
				continue
			}
			if e.unescape(dst, b) {
				continue
			}
			e.flushSurrogate(dst)
			if e.state == encKeyString {
				e.frames[len(e.frames)-1].key = string(e.key)
				e.state = encColon
				continue
			}
			if len(e.str) > 0 {
				pieces = append(pieces, &PartialArg{JSONPath: e.strPath, StringValue: new(string(e.str)), WillContinue: new(true)})
				e.str = e.str[:0]
			}
			pieces = append(pieces, &PartialArg{JSONPath: e.strPath, StringValue: new("")})
			e.state = encAfterValue
		case encNumber, encLiteral:
			if b == '-' || b == '+' || b == '.' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				e.tok = append(e.tok, b)
				continue
			}
			pieces = e.endToken(pieces)
			i--
		default:
			if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
				continue
			}
			pieces = e.structural(b, pieces)
		}
	}
	if e.state == encString && !e.failed && len(e.str) > 0 {
		// Hold back a rune cut by the slice; it completes with the next one.
		n := len(e.str)
		for k := n - 1; k >= 0 && k >= n-utf8.UTFMax; k-- {
			if utf8.RuneStart(e.str[k]) {
				if !utf8.FullRune(e.str[k:]) {
					n = k
				}
				break
			}
		}
		if n > 0 {
			pieces = append(pieces, &PartialArg{JSONPath: e.strPath, StringValue: new(string(e.str[:n])), WillContinue: new(true)})
			e.str = append(e.str[:0], e.str[n:]...)
		}
	}
	return pieces
}

// structural reads a byte outside strings, numbers and literals.
func (e *geminiArgsEncoder) structural(b byte, pieces []*PartialArg) []*PartialArg {
	switch e.state {
	case encValue, encValueOrClose:
		if e.state == encValueOrClose && b == ']' {
			return e.close(b, pieces)
		}
		if len(e.frames) == 0 {
			if b != '{' {
				e.failed = true
				return pieces
			}
			e.frames = append(e.frames, geminiEncFrame{})
			e.state = encKeyOrClose
			return pieces
		}
		if top := &e.frames[len(e.frames)-1]; top.isArray {
			top.members++
		}
		switch {
		case b == '"':
			e.strPath = e.path("")
			e.str = e.str[:0]
			e.state = encString
		case b == '{':
			e.frames = append(e.frames, geminiEncFrame{})
			e.state = encKeyOrClose
		case b == '[':
			e.frames = append(e.frames, geminiEncFrame{isArray: true})
			e.state = encValueOrClose
		case b == '-' || (b >= '0' && b <= '9'):
			e.tok = append(e.tok[:0], b)
			e.state = encNumber
		case b == 't' || b == 'f' || b == 'n':
			e.tok = append(e.tok[:0], b)
			e.state = encLiteral
		default:
			e.failed = true
		}
	case encKeyOrClose, encKey:
		if e.state == encKeyOrClose && b == '}' {
			return e.close(b, pieces)
		}
		if b != '"' {
			e.failed = true
			return pieces
		}
		e.frames[len(e.frames)-1].members++
		e.key = e.key[:0]
		e.state = encKeyString
	case encColon:
		if b != ':' {
			e.failed = true
			return pieces
		}
		e.state = encValue
	case encAfterValue:
		switch {
		case b == ',' && e.frames[len(e.frames)-1].isArray:
			e.state = encValue
		case b == ',':
			e.state = encKey
		default:
			return e.close(b, pieces)
		}
	case encDone:
		e.failed = true
	}
	return pieces
}

// close ends the innermost container; an empty one other than the root goes out as a marker.
func (e *geminiArgsEncoder) close(b byte, pieces []*PartialArg) []*PartialArg {
	top := e.frames[len(e.frames)-1]
	if (b == ']') != top.isArray || (b != ']' && b != '}') {
		e.failed = true
		return pieces
	}
	e.frames = e.frames[:len(e.frames)-1]
	if len(e.frames) == 0 {
		e.state = encDone
		return pieces
	}
	if top.members == 0 {
		marker := "{}"
		if top.isArray {
			marker = "[]"
		}
		pieces = append(pieces, &PartialArg{JSONPath: e.path(marker)})
	}
	e.state = encAfterValue
	return pieces
}

// endToken writes the number or literal just read.
func (e *geminiArgsEncoder) endToken(pieces []*PartialArg) []*PartialArg {
	piece := &PartialArg{JSONPath: e.path("")}
	switch {
	case e.state == encNumber && json.Valid(e.tok):
		piece.NumberValue = json.Number(e.tok)
	case string(e.tok) == "true":
		piece.BoolValue = new(true)
	case string(e.tok) == "false":
		piece.BoolValue = new(false)
	case string(e.tok) == "null":
		piece.Null = true
	default:
		e.failed = true
		return pieces
	}
	e.state = encAfterValue
	return append(pieces, piece)
}

// unescape reads b as part of an escape sequence, reporting false for a byte that is not.
func (e *geminiArgsEncoder) unescape(dst *[]byte, b byte) bool {
	switch {
	case e.esc == 0:
		if b != '\\' {
			return false
		}
		e.esc = 1
	case e.esc == 1:
		e.esc = 0
		if b == 'u' {
			e.esc, e.hex = 2, 0
			return true
		}
		e.flushSurrogate(dst)
		switch b {
		case '"', '\\', '/':
			*dst = append(*dst, b)
		case 'b':
			*dst = append(*dst, '\b')
		case 'f':
			*dst = append(*dst, '\f')
		case 'n':
			*dst = append(*dst, '\n')
		case 'r':
			*dst = append(*dst, '\r')
		case 't':
			*dst = append(*dst, '\t')
		default:
			e.failed = true
		}
	default:
		var v rune
		switch {
		case b >= '0' && b <= '9':
			v = rune(b - '0')
		case b >= 'a' && b <= 'f':
			v = rune(b-'a') + 10
		case b >= 'A' && b <= 'F':
			v = rune(b-'A') + 10
		default:
			e.failed = true
			return true
		}
		e.hex = e.hex<<4 | v
		if e.esc++; e.esc < 6 {
			return true
		}
		e.esc = 0
		switch r := e.hex; {
		case utf16.IsSurrogate(r) && r < 0xDC00:
			e.flushSurrogate(dst)
			e.hi = r
		case utf16.IsSurrogate(r) && e.hi != 0:
			*dst = utf8.AppendRune(*dst, utf16.DecodeRune(e.hi, r))
			e.hi = 0
		default:
			e.flushSurrogate(dst)
			*dst = utf8.AppendRune(*dst, r)
		}
	}
	return true
}

// flushSurrogate writes a high surrogate that no low one followed as U+FFFD.
func (e *geminiArgsEncoder) flushSurrogate(dst *[]byte) {
	if e.hi != 0 {
		*dst = utf8.AppendRune(*dst, utf8.RuneError)
		e.hi = 0
	}
}

// path returns the path of the current value, with marker ("[]" or "{}") appended.
func (e *geminiArgsEncoder) path(marker string) string {
	var sb strings.Builder
	sb.WriteByte('$')
	for _, f := range e.frames {
		// The dot form only for a plain name ([A-Za-z_][A-Za-z0-9_]*), as ADK writes it.
		plain := !f.isArray && f.key != "" && (f.key[0] < '0' || f.key[0] > '9')
		for i := 0; plain && i < len(f.key); i++ {
			b := f.key[i]
			plain = b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
		}
		if f.isArray {
			sb.WriteByte('[')
			sb.WriteString(strconv.Itoa(f.members - 1))
			sb.WriteByte(']')
		} else if plain {
			sb.WriteByte('.')
			sb.WriteString(f.key)
		} else {
			// Any other key goes in brackets: RFC 9535 rejects it in the dot form, or reads "*"
			// as every member.
			sb.WriteString("['")
			for i := 0; i < len(f.key); i++ {
				switch b := f.key[i]; {
				case b == '\'' || b == '\\':
					sb.WriteByte('\\')
					sb.WriteByte(b)
				case b < 0x20:
					sb.Write(appendJSONStringBody(nil, f.key[i:i+1]))
				default:
					sb.WriteByte(b)
				}
			}
			sb.WriteString("']")
		}
	}
	sb.WriteString(marker)
	return sb.String()
}

// geminiEgressCall is a function call going to a /genai client that asked for partialArgs.
// Gemini sends one call's parts at a time, so a call whose arguments arrive while another
// is on the wire is held until that one ends.
type geminiEgressCall struct {
	outputIndex int
	name        string
	callID      string
	signature   []byte // thought signature of the call's item
	enc         geminiArgsEncoder
	fed         int    // bytes of the arguments received
	held        []byte // arguments received before the call went on the wire
	onWire      bool
	finished    bool // no more arguments follow
	complete    bool // the arguments finished (arguments.done), so the call gets its end part
}

// streamedCallAt returns the queued call at outputIndex, nil when the client did not ask
// for partialArgs or the call is not queued.
func (s *BifrostToGeminiStreamState) streamedCallAt(outputIndex *int) *geminiEgressCall {
	idx := 0
	if outputIndex != nil {
		idx = *outputIndex
	}
	for _, c := range s.streamedCalls {
		if c.outputIndex == idx {
			return c
		}
	}
	return nil
}

// streamedCallAdded queues a function call; the first in line goes on the wire.
func (s *BifrostToGeminiStreamState) streamedCallAdded(outputIndex *int, name, callID string, signature []byte) []*Part {
	call := &geminiEgressCall{name: name, callID: callID, signature: signature}
	if outputIndex != nil {
		call.outputIndex = *outputIndex
	}
	s.streamedCalls = append(s.streamedCalls, call)
	return s.drainStreamedCalls()
}

// streamedArgsDelta sends delta as pieces when its call is on the wire, and holds it otherwise.
func (s *BifrostToGeminiStreamState) streamedArgsDelta(call *geminiEgressCall, delta string) []*Part {
	if call.finished {
		return nil
	}
	call.fed += len(delta)
	if !call.onWire {
		call.held = append(call.held, delta...)
		return nil
	}
	return call.piecesPart(nil, call.enc.feed(delta, nil))
}

// streamedArgsEnd ends call with args, the whole arguments: the part not received as deltas
// goes out, then, for complete arguments, the end part, then the calls held behind it.
func (s *BifrostToGeminiStreamState) streamedArgsEnd(call *geminiEgressCall, args string, complete bool) []*Part {
	if call.finished {
		return nil
	}
	var parts []*Part
	if complete && len(args) > call.fed {
		rest := args[call.fed:]
		call.fed = len(args)
		if call.onWire {
			parts = call.piecesPart(parts, call.enc.feed(rest, nil))
		} else {
			call.held = append(call.held, rest...)
		}
	}
	// Arguments that are empty or only whitespace close as an empty object, as a whole call's do.
	if complete && call.enc.state == encValue && len(call.enc.frames) == 0 && !call.enc.failed && len(bytes.TrimSpace(call.held)) == 0 {
		if call.onWire {
			parts = call.piecesPart(parts, call.enc.feed("{}", nil))
		} else {
			call.held = append(call.held[:0], "{}"...)
		}
	}
	call.finished, call.complete = true, complete
	return append(parts, s.drainStreamedCalls()...)
}

// drainStreamedCalls puts the first queued call on the wire, ending it and moving on while
// the call in front has finished.
func (s *BifrostToGeminiStreamState) drainStreamedCalls() []*Part {
	var parts []*Part
	for len(s.streamedCalls) > 0 {
		call := s.streamedCalls[0]
		if !call.onWire {
			call.onWire = true
			parts = append(parts, call.startPart())
			if len(call.held) > 0 {
				parts = call.piecesPart(parts, call.enc.feed(string(call.held), nil))
				call.held = nil
			}
		}
		if !call.finished {
			break
		}
		// The end part says the call is whole, so it goes out only once its JSON closed: a chat
		// bridge sends arguments.done even for a call cut off by the token limit.
		if call.complete && call.enc.state == encDone && !call.enc.failed {
			parts = append(parts, &Part{FunctionCall: &FunctionCall{}})
		}
		s.streamedCalls[0] = nil
		s.streamedCalls = s.streamedCalls[1:]
		parts = append(parts, s.heldParts...) // what waited behind the call goes out after it
		s.heldParts = nil
	}
	return parts
}

// startPart opens the call: name, id and the thought signature of its item (or the one its
// call id carries), as the whole call's part on this route does.
func (c *geminiEgressCall) startPart() *Part {
	part := &Part{FunctionCall: &FunctionCall{Name: c.name, ID: c.callID, WillContinue: new(true)}, ThoughtSignature: c.signature}
	if _, sig, ok := strings.Cut(c.callID, thoughtSignatureSeparator); ok && len(c.signature) == 0 {
		if decoded, err := base64.RawURLEncoding.DecodeString(sig); err == nil {
			part.ThoughtSignature = decoded
		}
	}
	return part
}

// piecesPart appends a continuation part carrying pieces, when there are any.
func (c *geminiEgressCall) piecesPart(parts []*Part, pieces []*PartialArg) []*Part {
	if len(pieces) == 0 {
		return parts
	}
	return append(parts, &Part{FunctionCall: &FunctionCall{PartialArgs: pieces, WillContinue: new(true)}})
}
