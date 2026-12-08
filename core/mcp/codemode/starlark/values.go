//go:build !tinygo && !wasm

package starlark

import (
	"github.com/canonical/starlark/starlark"
	"github.com/canonical/starlark/starlarkstruct"
	"github.com/maximhq/bifrost/core/starlarkrt"
)

// toolErrorValue is a nested call that answered with an error result. The script receives it
// as a tool_error struct whose .error holds the message; no successful result is ever a struct,
// so hasattr(r, "error") tells the two apart. Returned or passed on, it converts back like any
// struct, to {"error": "<message>"}.
type toolErrorValue struct {
	message string
}

var codeModeConversion = &starlarkrt.ConversionOptions{Subject: "code mode", FromGo: toolErrorFromGo}

// valueConversion converts one value under the limits of the execution running on its thread.
type valueConversion struct {
	starlarkrt.Conversion
}

// newValueConversion stays small enough to inline, so the conversion lives on its caller's stack.
func newValueConversion(thread *starlark.Thread) *valueConversion {
	return &valueConversion{codeModeConversionFor(thread)}
}

func codeModeConversionFor(thread *starlark.Thread) starlarkrt.Conversion {
	limits := sandboxLimits(thread)
	return starlarkrt.NewConversion(thread, limits.MaxValueBytes, limits.MaxNestingDepth, codeModeConversion)
}

func (c *valueConversion) toGo(v starlark.Value, depth int) (interface{}, error) {
	return c.ToGo(v, depth)
}

func (c *valueConversion) fromGo(v interface{}, depth int) (starlark.Value, error) {
	return c.FromGo(v, depth)
}

func (c *valueConversion) stringSize(s string) error {
	return c.StringSize(s)
}

// toolErrorFromGo hands a failed nested call to the script as a tool_error struct.
func toolErrorFromGo(v interface{}) (starlark.Value, int, bool) {
	val, ok := v.(toolErrorValue)
	if !ok {
		return nil, 0, false
	}
	return starlarkstruct.FromStringDict(starlark.String("tool_error"), starlark.StringDict{
		"error": starlark.String(val.message),
	}), len(val.message), true
}
