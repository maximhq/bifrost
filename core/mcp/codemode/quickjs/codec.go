//go:build !tinygo && !wasm

package quickjs

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// The boundary between a script and the gateway is JSON text. A value leaves the runtime
// through the JSON.stringify the bootstrap captured, so the engine never hands Go an object
// graph, and enters through the captured JSON.parse. Go never decodes an engine value with
// reflection: it reads one string, after checking its length in the engine.

// The codec's bound errors are model-facing script errors: wherever one ends a run (a tool
// call's argument or result, a log line, the returned value), the model sees its own text.
var (
	errValueSize    = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode value exceeds size limit"}
	errValueNesting = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode value exceeds nesting limit"}
	errNotJSON      = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode value is not JSON"}
	errIntegerSize  = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode integer exceeds size limit: a BigInt over 4096 bits"}
)

// isBound reports whether err is one of the codec's size bounds, which end a run wherever they
// are met: the script cannot catch them.
func isBound(err error) bool {
	return errors.Is(err, errValueSize) || errors.Is(err, errValueNesting) || errors.Is(err, errIntegerSize)
}

// copyChunk is how many UTF-16 units of a long JSON text are copied to Go at once.
const copyChunk = 16 << 10

// textOf turns v into JSON text with the captured JSON.stringify. Script code can run while it
// does (a toJSON method, a getter, a Proxy trap); the caller sets the phase first. ok is false
// when v has no JSON form (undefined, a function, a symbol). A BigInt over 4096 bits is
// errIntegerSize. The text's length is read from the engine, in UTF-16 code units, before
// anything is copied: each unit is at least one byte of the UTF-8 copy and at most three, so a
// text with more units than max_value_bytes is refused without copying, and one that fits even
// at three bytes a unit is copied whole. Any other text is copied in pieces of copyChunk units,
// and refused as soon as the bytes copied pass the limit, so a copy never passes it by more than
// one piece.
func (e *execution) textOf(v qjs.Value) (text string, ok bool, err error) {
	return e.textWith(e.intrinsics.stringify, v)
}

// textWith is textOf through the given capture of stringify.
func (e *execution) textWith(stringify, v qjs.Value) (text string, ok bool, err error) {
	encoded, err := stringify.CallContext(e.ctx, v)
	if err != nil {
		var thrown *qjs.Error
		if errors.As(err, &thrown) && thrown.Value().StrictEqual(e.intrinsics.bigLimit) {
			return "", false, errIntegerSize
		}
		return "", false, err
	}
	if encoded.IsUndefined() {
		return "", false, nil
	}
	if !encoded.IsString() {
		return "", false, errNotJSON
	}
	length, err := encoded.Get("length")
	if err != nil {
		return "", false, err
	}
	units := length.Float()
	if units < 0 || units > float64(e.limits.MaxValueBytes) {
		return "", false, errValueSize
	}
	if units*3 <= float64(e.limits.MaxValueBytes) {
		return encoded.String(), true, nil
	}
	text, err = e.copyBounded(encoded, int(units))
	return text, err == nil, err
}

// copyBounded copies a string of units UTF-16 units in pieces of copyChunk units, never
// splitting a surrogate pair, and refuses it as soon as the copied bytes pass max_value_bytes.
func (e *execution) copyBounded(text qjs.Value, units int) (string, error) {
	var sb strings.Builder
	for from := 0; from < units; {
		to := min(from+copyChunk, units)
		if to < units {
			unit, err := e.intrinsics.unitAt.CallContext(e.ctx, text, to-1)
			if err != nil {
				return "", err
			}
			if high := unit.Int(); high >= 0xD800 && high <= 0xDBFF {
				to--
			}
		}
		piece, err := e.intrinsics.slice.CallContext(e.ctx, text, from, to)
		if err != nil {
			return "", err
		}
		part := piece.String()
		if sb.Len()+len(part) > e.limits.MaxValueBytes {
			return "", errValueSize
		}
		sb.WriteString(part)
		from = to
	}
	return sb.String(), nil
}

// valueToGo turns v into a Go value through JSON text (see textOf), decoded with node and
// depth bounds. ok is false when v has no JSON form. Numbers keep their JSON spelling.
func (e *execution) valueToGo(v qjs.Value) (value interface{}, ok bool, err error) {
	text, ok, err := e.textOf(v)
	if err != nil || !ok {
		return nil, ok, err
	}
	value, err = decodeBounded(text, e.limits)
	return value, err == nil, err
}

// goToValue turns a value from the gateway into a script value: JSON text checked against the
// limits, then the captured JSON.parse, which runs no script code. A codemode.JSONText is that
// text already; any other value is marshaled to it first.
func (e *execution) goToValue(v interface{}) (qjs.Value, error) {
	if text, isText := v.(codemode.JSONText); isText {
		return e.jsonTextToValue(string(text))
	}
	text, err := schemas.MarshalSorted(v)
	if err != nil {
		e.debug("code mode tool result is not JSON: %v", err)
		return qjs.Value{}, errNotJSON
	}
	return e.jsonTextToValue(string(text))
}

// jsonTextToValue turns JSON text into a script value: checked against max_value_bytes, the
// nesting depth and the value count without building anything, then read with the captured
// JSON.parse, which runs no script code. The gateway hands a tool result over as JSON text
// (codemode.JSONText), so no Go value graph is built for it.
func (e *execution) jsonTextToValue(text string) (qjs.Value, error) {
	if len(text) > e.limits.MaxValueBytes {
		return qjs.Value{}, errValueSize
	}
	if err := checkBounds(text, e.limits); err != nil {
		return qjs.Value{}, err
	}
	return e.intrinsics.parse.CallContext(e.ctx, text)
}

// isPlainObject reports whether v is an object whose prototype is Object.prototype or null,
// read with the captured Object.getPrototypeOf. A Proxy's trap runs here, as script code.
func (e *execution) isPlainObject(v qjs.Value) (bool, error) {
	if !v.IsObject() || v.IsArray() || v.IsFunction() {
		return false, nil
	}
	proto, err := e.intrinsics.protoOf.CallContext(e.ctx, v)
	if err != nil {
		return false, err
	}
	return proto.IsNull() || proto.StrictEqual(e.intrinsics.objProto), nil
}

// maxNodes bounds how many values a decoded text may hold, so a large text of tiny values
// cannot build a container graph many times its size.
func maxNodes(limits schemas.MCPCodeModeLimits) int {
	return max(1024, limits.MaxValueBytes/8)
}

// checkBounds scans JSON text for its nesting depth and value count without building or copying
// anything: it reads the string by index. Every value counts once: the top value, each container's
// first member (counted at its opening bracket, so an empty container counts one too many) and
// each member after a separator, an object's keys included. It assumes nothing about validity;
// the decoder that follows rejects malformed text.
func checkBounds(text string, limits schemas.MCPCodeModeLimits) error {
	depth, nodes, inString, escaped := 0, 1, false, false
	budget := maxNodes(limits)
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[', '{':
			depth++
			if depth > limits.MaxNestingDepth {
				return errValueNesting
			}
			nodes++
			if nodes > budget {
				return errValueSize
			}
		case ']', '}':
			depth--
		case ',', ':':
			nodes++
			if nodes > budget {
				return errValueSize
			}
		}
	}
	return nil
}

// decodeBounded decodes JSON text, checked with checkBounds first. A number stays a
// json.Number, so the gateway forwards the script's spelling of it.
func decodeBounded(text string, limits schemas.MCPCodeModeLimits) (interface{}, error) {
	if err := checkBounds(text, limits); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return nil, errNotJSON
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errNotJSON
	}
	return value, nil
}

// TakesJSONText reports that the engine decodes a JSON tool result itself, from bounded text
// (see jsonTextToValue), so the host builds no Go value graph for it.
func (engine) TakesJSONText() bool { return true }
