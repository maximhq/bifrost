package plugins

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/canonical/starlark/starlark"
	"github.com/canonical/starlark/starlarkstruct"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/starlarkrt"
	"github.com/tidwall/gjson"
)

// hookResultKind is what a hook asked for by returning a bifrost.* value instead of None.
type hookResultKind uint8

const (
	resultShortCircuit hookResultKind = iota + 1 // pre hooks: answer without calling upstream
	resultRecover                                // post hooks: replace an error with a response
	resultInvalidate                             // post hooks: replace a response with an error
	resultHTTPResponse                           // HTTP pre hooks: answer the HTTP request
	resultSkip                                   // stream chunk hook: drop this chunk
)

// hookResult is the value bifrost.short_circuit and its siblings return.
type hookResult struct {
	kind     hookResultKind
	response starlark.Value // a dict, a proxy, or None
	err      *errorSpec
	status   int
	headers  starlark.Value
	body     starlark.Value
}

func (r *hookResult) String() string       { return "<bifrost.hook_result>" }
func (r *hookResult) Type() string         { return "bifrost.hook_result" }
func (r *hookResult) Freeze()              {}
func (r *hookResult) Truth() starlark.Bool { return starlark.True }
func (r *hookResult) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable type: bifrost.hook_result")
}
func (r *hookResult) Safety() starlark.SafetyFlags { return proxySafety }

// errorSpec is the value bifrost.error returns.
type errorSpec struct {
	message        string
	status         int // 0 when unset
	errType        string
	code           string
	allowFallbacks starlark.Value // None, True or False
}

func (e *errorSpec) String() string               { return "<bifrost.error " + e.message + ">" }
func (e *errorSpec) Type() string                 { return "bifrost.error" }
func (e *errorSpec) Freeze()                      {}
func (e *errorSpec) Truth() starlark.Bool         { return starlark.True }
func (e *errorSpec) Hash() (uint32, error)        { return 0, fmt.Errorf("unhashable type: bifrost.error") }
func (e *errorSpec) Safety() starlark.SafetyFlags { return proxySafety }

func (e *errorSpec) bifrostError() *schemas.BifrostError {
	out := &schemas.BifrostError{Error: &schemas.ErrorField{Message: e.message}}
	if e.status > 0 {
		out.StatusCode = schemas.Ptr(e.status)
	}
	if e.errType != "" {
		out.Error.Type = schemas.Ptr(e.errType)
	}
	if e.code != "" {
		out.Error.Code = schemas.Ptr(e.code)
	}
	if b, ok := e.allowFallbacks.(starlark.Bool); ok {
		out.AllowFallbacks = schemas.Ptr(bool(b))
	}
	return out
}

func safeBuiltin(name string, fn func(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error)) *starlark.Builtin {
	return starlark.NewBuiltinWithSafety(name, starlarkrt.Safety, func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		return fn(thread, args, kwargs)
	})
}

// bifrostModule is predeclared as bifrost in every plugin script.
var bifrostModule = &starlarkstruct.Module{
	Name: "bifrost",
	Members: starlark.StringDict{
		"error": safeBuiltin("error", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var message, errType, code string
			status := 0
			var allowFallbacks starlark.Value = starlark.None
			if err := starlark.UnpackArgs("error", args, kwargs, "message", &message, "status?", &status, "type?", &errType, "code?", &code, "allow_fallbacks?", &allowFallbacks); err != nil {
				return nil, err
			}
			if allowFallbacks != starlark.None {
				if _, ok := allowFallbacks.(starlark.Bool); !ok {
					return nil, fmt.Errorf("error: allow_fallbacks must be a bool or None")
				}
			}
			if status != 0 && (status < 100 || status > 599) {
				return nil, fmt.Errorf("error: status %d is not an HTTP status code", status)
			}
			return &errorSpec{message: message, status: status, errType: errType, code: code, allowFallbacks: allowFallbacks}, nil
		}),
		"short_circuit": safeBuiltin("short_circuit", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var response, errValue starlark.Value = starlark.None, starlark.None
			if err := starlark.UnpackArgs("short_circuit", args, kwargs, "response?", &response, "error?", &errValue); err != nil {
				return nil, err
			}
			spec, err := asErrorSpec("short_circuit", errValue)
			if err != nil {
				return nil, err
			}
			if (response == starlark.None) == (spec == nil) {
				return nil, fmt.Errorf("short_circuit: pass exactly one of response= or error=")
			}
			return &hookResult{kind: resultShortCircuit, response: response, err: spec}, nil
		}),
		"recover": safeBuiltin("recover", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var response starlark.Value
			if err := starlark.UnpackArgs("recover", args, kwargs, "response", &response); err != nil {
				return nil, err
			}
			if response == starlark.None {
				return nil, errors.New("recover: response must not be None")
			}
			return &hookResult{kind: resultRecover, response: response}, nil
		}),
		"invalidate": safeBuiltin("invalidate", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var errValue starlark.Value
			if err := starlark.UnpackArgs("invalidate", args, kwargs, "error", &errValue); err != nil {
				return nil, err
			}
			spec, err := asErrorSpec("invalidate", errValue)
			if err != nil {
				return nil, err
			}
			if spec == nil {
				return nil, fmt.Errorf("invalidate: error must be a bifrost.error")
			}
			return &hookResult{kind: resultInvalidate, err: spec}, nil
		}),
		"http_response": safeBuiltin("http_response", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			status := 200
			var body, headers starlark.Value = starlark.String(""), starlark.None
			if err := starlark.UnpackArgs("http_response", args, kwargs, "status?", &status, "body?", &body, "headers?", &headers); err != nil {
				return nil, err
			}
			if status < 100 || status > 599 {
				return nil, fmt.Errorf("http_response: status %d is not an HTTP status code", status)
			}
			return &hookResult{kind: resultHTTPResponse, status: status, body: body, headers: headers}, nil
		}),
		"skip": safeBuiltin("skip", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if err := starlark.UnpackArgs("skip", args, kwargs); err != nil {
				return nil, err
			}
			return &hookResult{kind: resultSkip}, nil
		}),
	},
}

func asErrorSpec(fn string, v starlark.Value) (*errorSpec, error) {
	switch e := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case *errorSpec:
		return e, nil
	case starlark.String:
		return &errorSpec{message: string(e), allowFallbacks: starlark.None}, nil
	}
	return nil, fmt.Errorf("%s: error must be a bifrost.error or a string, got %s", fn, v.Type())
}

// responseMember names the BifrostResponse member a short-circuit or recovered response fills
// for each request type, in its OpenAI-compatible JSON shape.
var responseMember = map[schemas.RequestType]string{
	schemas.ChatCompletionRequest:       "ChatResponse",
	schemas.ChatCompletionStreamRequest: "ChatResponse",
	schemas.TextCompletionRequest:       "TextCompletionResponse",
	schemas.TextCompletionStreamRequest: "TextCompletionResponse",
	schemas.ResponsesRequest:            "ResponsesResponse",
	schemas.ResponsesStreamRequest:      "ResponsesStreamResponse",
	schemas.EmbeddingRequest:            "EmbeddingResponse",
}

// toBifrostResponse builds the response a script handed back for a request of type rt.
func (c *proxyCall) toBifrostResponse(rt schemas.RequestType, v starlark.Value) (*schemas.BifrostResponse, error) {
	if p, ok := v.(proxyValue); ok {
		if rv := p.node().read(); rv.IsValid() && rv.Type() == reflect.TypeOf(schemas.BifrostResponse{}) {
			out := rv.Interface().(schemas.BifrostResponse)
			return &out, nil
		}
	}
	member, ok := responseMember[rt]
	if !ok {
		return nil, fmt.Errorf("a script cannot build a response for %s requests", rt)
	}
	out := &schemas.BifrostResponse{}
	field := reflect.ValueOf(out).Elem().FieldByName(member)
	target := reflect.New(field.Type().Elem())
	if err := c.unmarshalInto(v, target.Interface()); err != nil {
		return nil, fmt.Errorf("response does not fit a %s response: %w", rt, err)
	}
	field.Set(target)
	return out, nil
}

// unmarshalInto converts a script value to JSON and decodes it into dst.
func (c *proxyCall) unmarshalInto(v starlark.Value, dst interface{}) error {
	conv := c.conversion()
	goValue, err := conv.ToGo(v, 0)
	if err != nil {
		return err
	}
	data, err := sonic.Marshal(goValue)
	if err != nil {
		return err
	}
	return sonic.Unmarshal(data, dst)
}

// pluginContextKey namespaces the keys a script sets with ctx.set, so a script can neither
// read nor write Bifrost's own context values or another plugin's.
type pluginContextKey struct {
	plugin string
	key    string
}

// pluginContextKeyCount counts the keys a plugin has set on one request, which maxContextKeys
// bounds. A type of its own, so no key a script sets can overwrite it.
type pluginContextKeyCount struct{ plugin string }

// ctxProxy is the ctx argument of every hook: a fixed set of request facts plus get and set
// for the plugin's own keys. It never exposes keys, tokens or Bifrost's internal handles.
type ctxProxy struct {
	ctx         *schemas.BifrostContext
	plugin      string
	requestType schemas.RequestType
	provider    schemas.ModelProvider
	model       string
	staged      map[string]starlark.Value // ctx.set writes of this call, published when it commits
}

// publish writes the call's staged ctx.set values into the request context. It runs only when
// the hook succeeded, so a failed hook leaves no state for the plugin's later hooks.
func (c *ctxProxy) publish() {
	if c.ctx == nil || len(c.staged) == 0 {
		return
	}
	count := pluginContextKeyCount{plugin: c.plugin}
	n, _ := c.ctx.Value(count).(int)
	for key, value := range c.staged {
		k := pluginContextKey{plugin: c.plugin, key: key}
		if c.ctx.Value(k) == nil {
			n++
		}
		c.ctx.SetValue(k, value)
	}
	c.ctx.SetValue(count, n)
}

var ctxProxyAttrs = []string{"get", "is_stream", "model", "provider", "request_id", "request_type", "set", "virtual_key_id", "virtual_key_name"}

func (c *ctxProxy) String() string                     { return "<bifrost.context>" }
func (c *ctxProxy) Type() string                       { return "bifrost.context" }
func (c *ctxProxy) Freeze()                            {}
func (c *ctxProxy) Truth() starlark.Bool               { return starlark.True }
func (c *ctxProxy) Hash() (uint32, error)              { return 0, fmt.Errorf("unhashable type: bifrost.context") }
func (c *ctxProxy) Safety() starlark.SafetyFlags       { return proxySafety }
func (c *ctxProxy) EstimateSize() starlark.SafeInteger { return proxySize }
func (c *ctxProxy) AttrNames() []string                { return ctxProxyAttrs }

func (c *ctxProxy) Attr(name string) (starlark.Value, error) { return c.SafeAttr(nil, name) }

func (c *ctxProxy) stringValue(key schemas.BifrostContextKey) starlark.Value {
	if c.ctx == nil {
		return starlark.None
	}
	if s, ok := c.ctx.Value(key).(string); ok && s != "" {
		return starlark.String(s)
	}
	return starlark.None
}

// virtualKey is the virtual key the request's grant attributes it to, or nil for a request
// nothing governs.
func (c *ctxProxy) virtualKey() *schemas.EntityRef {
	if c.ctx == nil {
		return nil
	}
	g := c.ctx.Grant()
	if g == nil {
		return nil
	}
	identity := g.Identity()
	if identity == nil {
		return nil
	}
	return identity.VirtualKey()
}

func optionalString(s string) starlark.Value {
	if s == "" {
		return starlark.None
	}
	return starlark.String(s)
}

func (c *ctxProxy) SafeAttr(_ *starlark.Thread, name string) (starlark.Value, error) {
	switch name {
	case "request_id":
		return c.stringValue(schemas.BifrostContextKeyRequestID), nil
	case "virtual_key_id", "virtual_key_name":
		vk := c.virtualKey()
		if vk == nil {
			return starlark.None, nil
		}
		if name == "virtual_key_id" {
			return optionalString(vk.ID), nil
		}
		return optionalString(vk.Name), nil
	case "request_type":
		return optionalString(string(c.requestType)), nil
	case "is_stream":
		return starlark.Bool(bifrost.IsStreamRequestType(c.requestType)), nil
	case "provider":
		return optionalString(string(c.provider)), nil
	case "model":
		return optionalString(c.model), nil
	case "get":
		return safeBuiltin("get", func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var key string
			var def starlark.Value = starlark.None
			if err := starlark.UnpackArgs("get", args, kwargs, "key", &key, "default?", &def); err != nil {
				return nil, err
			}
			if v, ok := c.staged[key]; ok {
				return v, nil
			}
			if c.ctx == nil {
				return def, nil
			}
			if v, ok := c.ctx.Value(pluginContextKey{plugin: c.plugin, key: key}).(starlark.Value); ok {
				return v, nil
			}
			return def, nil
		}), nil
	case "set":
		return safeBuiltin("set", func(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var key string
			var value starlark.Value
			if err := starlark.UnpackArgs("set", args, kwargs, "key", &key, "value", &value); err != nil {
				return nil, err
			}
			if len(key) > maxContextKeyBytes {
				return nil, fmt.Errorf("set: a context key is limited to %d bytes", maxContextKeyBytes)
			}
			switch v := value.(type) {
			case starlark.NoneType, starlark.Bool, starlark.Float:
			case starlark.Int:
				if _, ok := v.Int64(); !ok {
					return nil, fmt.Errorf("set: a context int must fit in 64 bits")
				}
			case starlark.String:
				if len(v) > maxContextStringBytes {
					return nil, fmt.Errorf("set: a context string is limited to %d bytes", maxContextStringBytes)
				}
			default:
				return nil, fmt.Errorf("set: context values must be None, bool, int, float or string, got %s", value.Type())
			}
			if c.ctx == nil {
				return starlark.None, nil
			}
			if _, staged := c.staged[key]; !staged && c.ctx.Value(pluginContextKey{plugin: c.plugin, key: key}) == nil {
				n, _ := c.ctx.Value(pluginContextKeyCount{plugin: c.plugin}).(int)
				for k := range c.staged {
					if c.ctx.Value(pluginContextKey{plugin: c.plugin, key: k}) == nil {
						n++
					}
				}
				if n >= maxContextKeys {
					return nil, fmt.Errorf("set: a plugin may store at most %d context keys per request", maxContextKeys)
				}
			}
			if c.staged == nil {
				c.staged = make(map[string]starlark.Value, 1)
			}
			// A slice of a larger string shares its storage; copy both so a short key or value
			// never keeps a whole body alive for the rest of the request. The copies are charged
			// to the hook, so overwriting one key in a loop cannot allocate without bound.
			size := len(key)
			if str, ok := value.(starlark.String); ok {
				size += len(str)
			}
			if err := thread.AddAllocs(starlark.SafeInt(size)); err != nil {
				return nil, err
			}
			if str, ok := value.(starlark.String); ok {
				value = starlark.String(strings.Clone(string(str)))
			}
			c.staged[strings.Clone(key)] = value
			return starlark.None, nil
		}), nil
	}
	return nil, starlark.NoSuchAttrError(fmt.Sprintf("bifrost.context has no .%s field or method", name))
}

// maxContextStringBytes, maxContextKeyBytes and maxContextKeys bound what a script stores in the
// request context, which holds small values only: at most maxContextKeys keys per plugin per
// request, each named in at most maxContextKeyBytes and holding None, a bool, a float, a 64-bit
// int or a string of at most maxContextStringBytes. Overwriting a key is free, so a stream hook
// that updates the same keys on every chunk stays within the bound. The values are released with
// the request's context.
const (
	maxContextStringBytes = 4096
	maxContextKeyBytes    = 256
	maxContextKeys        = 32
)

var (
	httpRequestType          = reflect.TypeOf(schemas.HTTPRequest{})
	httpResponseType         = reflect.TypeOf(schemas.HTTPResponse{})
	httpResponseMetadataType = reflect.TypeOf(schemas.HTTPResponseMetadata{})
)

// proxyMethod returns the helper methods HTTP values carry besides their fields: header
// access by any casing and edits to a JSON body without decoding it whole.
func proxyMethod(p *structProxy, name string) starlark.Value {
	base := p.n.vt.base
	if base != httpRequestType && base != httpResponseType && base != httpResponseMetadataType {
		return nil
	}
	switch name {
	case "header":
		return safeBuiltin(name, func(_ *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var key string
			if err := starlark.UnpackArgs(name, args, kwargs, "name", &key); err != nil {
				return nil, err
			}
			v := p.n.read()
			if !v.IsValid() {
				return starlark.None, nil
			}
			headers := v.FieldByName("Headers").Interface().(map[string]string)
			if value, ok := headers[key]; ok {
				return starlark.String(value), nil
			}
			// A lookup in any other letter case scans the whole map. When several keys match,
			// the first in byte order wins, so the answer does not depend on map order.
			if err := p.n.call.thread.AddSteps(starlark.SafeInt(len(headers) + 1)); err != nil {
				return nil, err
			}
			found, match := false, ""
			for k := range headers {
				if strings.EqualFold(k, key) && (!found || k < match) {
					found, match = true, k
				}
			}
			if !found {
				return starlark.None, nil
			}
			return starlark.String(headers[match]), nil
		})
	case "set_header", "delete_header":
		return safeBuiltin(name, func(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var key, value string
			var err error
			if name == "set_header" {
				err = starlark.UnpackArgs(name, args, kwargs, "name", &key, "value", &value)
			} else {
				err = starlark.UnpackArgs(name, args, kwargs, "name", &key)
			}
			if err != nil {
				return nil, err
			}
			if p.frozen {
				return nil, fmt.Errorf("%s: cannot modify a frozen value", name)
			}
			sv, err := p.n.own()
			if err != nil {
				return nil, err
			}
			slot := sv.FieldByName("Headers")
			if err := p.n.call.ownMap(slot); err != nil {
				return nil, err
			}
			headers, _ := slot.Interface().(map[string]string)
			// Owning the map is charged once; the scan for every letter case runs on each call.
			if err := thread.AddSteps(starlark.SafeInt(len(headers) + 1)); err != nil {
				return nil, err
			}
			replaced := false
			for k := range headers {
				if strings.EqualFold(k, key) {
					delete(headers, k)
					replaced = true
				}
			}
			if name == "set_header" {
				if !replaced {
					if err := chargeMapEntry(thread, slot.Type()); err != nil {
						return nil, err
					}
				}
				if headers == nil {
					headers = make(map[string]string, 1)
					slot.Set(reflect.ValueOf(headers))
					p.n.call.markOwned(slot.UnsafePointer())
				}
				headers[key] = value
			}
			return starlark.None, nil
		})
	}
	if base == httpResponseMetadataType {
		return nil
	}
	switch name {
	case "json_get":
		return safeBuiltin(name, func(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var path string
			if err := starlark.UnpackArgs(name, args, kwargs, "path", &path); err != nil {
				return nil, err
			}
			if err := checkJSONPath(name, path); err != nil {
				return nil, err
			}
			v := p.n.read()
			if !v.IsValid() {
				return starlark.None, nil
			}
			body := v.FieldByName("Body").Bytes()
			if err := chargeBytes(thread, len(body)); err != nil {
				return nil, err
			}
			// Look the value up in place, refuse it if it cannot fit, and only then copy it out of
			// the body and charge what decoding it builds, before decoding it.
			found := gjson.Get(unsafe.String(unsafe.SliceData(body), len(body)), path)
			if !found.Exists() {
				return starlark.None, nil
			}
			if len(found.Raw) > p.n.call.limits.MaxValueBytes {
				return nil, fmt.Errorf("plugin value exceeds size limit")
			}
			result := gjson.Parse(strings.Clone(found.Raw))
			entries := countJSONEntries(result, p.n.call.limits.MaxNestingDepth)
			if err := thread.AddSteps(starlark.SafeInt(entries + 1)); err != nil {
				return nil, err
			}
			if err := thread.AddAllocs(starlark.SafeAdd(len(result.Raw), starlark.SafeMul(entries, decodedEntrySize))); err != nil {
				return nil, err
			}
			value, err := jsonResultValue(result, p.n.call.limits.MaxNestingDepth)
			if err != nil {
				return nil, fmt.Errorf("json_get: %w", err)
			}
			conv := p.n.call.conversion()
			return conv.FromGo(value, 0)
		})
	case "json_set", "json_delete":
		return safeBuiltin(name, func(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var path string
			var value starlark.Value
			var err error
			if name == "json_set" {
				err = starlark.UnpackArgs(name, args, kwargs, "path", &path, "value", &value)
			} else {
				err = starlark.UnpackArgs(name, args, kwargs, "path", &path)
			}
			if err != nil {
				return nil, err
			}
			if err := checkJSONPath(name, path); err != nil {
				return nil, err
			}
			if p.frozen {
				return nil, fmt.Errorf("%s: cannot modify a frozen value", name)
			}
			sv, err := p.n.own()
			if err != nil {
				return nil, err
			}
			slot := sv.FieldByName("Body")
			body := slot.Bytes()
			if err := chargeBytes(thread, len(body)); err != nil {
				return nil, err
			}
			// The rewrite allocates a new body; charge it before it is built.
			if err := thread.AddAllocs(starlark.SafeInt(len(body))); err != nil {
				return nil, err
			}
			var updated []byte
			if name == "json_set" {
				conv := p.n.call.conversion()
				goValue, err := conv.ToGo(value, 0)
				if err != nil {
					return nil, err
				}
				raw, err := providerUtils.MarshalSorted(goValue)
				if err != nil {
					return nil, err
				}
				if err := thread.AddAllocs(starlark.SafeInt(len(raw))); err != nil {
					return nil, err
				}
				// Setting an index past an array's end pads it with nulls; charge them before
				// the setter builds them.
				padding, err := jsonSetPadding(body, path, func(scanned int) error { return chargeBytes(thread, scanned) })
				if err != nil {
					return nil, err
				}
				if padding > 0 {
					if err := thread.AddSteps(starlark.SafeInt(padding)); err != nil {
						return nil, err
					}
					if err := thread.AddAllocs(starlark.SafeMul(padding, len("null,"))); err != nil {
						return nil, err
					}
				}
				updated, err = providerUtils.SetRawJSONField(body, path, raw)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
			} else {
				updated, err = providerUtils.DeleteJSONField(body, path)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
			}
			slot.SetBytes(updated)
			return starlark.None, nil
		})
	}
	return nil
}

// jsonResultValue is r.Value() with each integer decoded from its text, so an integer beyond a
// float64's 53 bits of precision reaches the script exact. Fractions and exponents stay floats.
// An integer outside the int64 and uint64 ranges is refused rather than rounded to a float.
// Containers deeper than maxDepth are cut off with an empty list, which the conversion refuses
// as too deeply nested.
func jsonResultValue(r gjson.Result, maxDepth int) (any, error) {
	switch {
	case r.Type == gjson.Number:
		if i, err := strconv.ParseInt(r.Raw, 10, 64); err == nil {
			return i, nil
		}
		if u, err := strconv.ParseUint(r.Raw, 10, 64); err == nil {
			return u, nil
		}
		if isJSONInteger(r.Raw) {
			return nil, fmt.Errorf("integer %s is outside the 64-bit range a script can hold exactly", r.Raw)
		}
		return r.Num, nil
	case r.IsArray():
		if maxDepth < 0 {
			return []any{}, nil
		}
		out := []any{}
		var err error
		r.ForEach(func(_, member gjson.Result) bool {
			var v any
			if v, err = jsonResultValue(member, maxDepth-1); err != nil {
				return false
			}
			out = append(out, v)
			return true
		})
		return out, err
	case r.IsObject():
		if maxDepth < 0 {
			return []any{}, nil
		}
		out := map[string]any{}
		var err error
		r.ForEach(func(key, member gjson.Result) bool {
			var v any
			if v, err = jsonResultValue(member, maxDepth-1); err != nil {
				return false
			}
			out[key.String()] = v
			return true
		})
		return out, err
	}
	return r.Value(), nil
}

// isJSONInteger reports whether the JSON number token raw has no fraction and no exponent.
func isJSONInteger(raw string) bool {
	return !strings.ContainsAny(raw, ".eE")
}

// checkJSONPath refuses a path that names more than keys and indexes. A projection ("#"), a
// wildcard, a modifier, a pipe or a multipath makes a lookup build, or a rewrite repeat, a result
// many times the body, which no charge taken beforehand bounds. A backslash makes the next
// character part of a key.
func checkJSONPath(name, path string) error {
	partStart := true
	for i := 0; i < len(path); i++ {
		switch c := path[i]; {
		case c == '\\':
			i++
			partStart = false
		case c == '.':
			partStart = true
		case c == '|' || c == '#' || c == '@' || c == '*' || c == '?', partStart && (c == '[' || c == '{' || c == '!'):
			return fmt.Errorf("%s: a path names keys and indexes only; write \\%c for a %c that is part of a key", name, c, c)
		default:
			partStart = false
		}
	}
	return nil
}

// maxJSONIndexDigits is the longest array index a path may name: every index that long fits an
// int, where a longer one wraps in the setter into an index the path does not spell.
const maxJSONIndexDigits = 18

// jsonPathIndex reads part as the setter does: an array index when, with its escapes removed, it
// is all digits and is not forced to be a key by a leading colon.
func jsonPathIndex(part string) (index int, isIndex bool, err error) {
	if strings.HasPrefix(part, ":") {
		return 0, false, nil
	}
	digits := unescapeJSONPathPart(part)
	if digits == "" {
		return 0, false, nil
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false, nil
		}
	}
	if len(digits) > maxJSONIndexDigits {
		return 0, false, fmt.Errorf("json_set: index %s... is too large", digits[:maxJSONIndexDigits])
	}
	index, err = strconv.Atoi(digits)
	return index, err == nil, err
}

// unescapeJSONPathPart returns part without the backslashes that escape its characters.
func unescapeJSONPathPart(part string) string {
	if !strings.Contains(part, `\`) {
		return part
	}
	out := make([]byte, 0, len(part))
	for i := 0; i < len(part); i++ {
		if part[i] == '\\' && i+1 < len(part) {
			i++
		}
		out = append(out, part[i])
	}
	return string(out)
}

// jsonSetPadding returns how many nulls setting path in body adds to pad arrays out to the
// indexes the path names. An index on an array that does not exist yet pads from zero; an index
// into an object is a key and pads nothing. Each index costs a lookup of its parent path in body,
// read in place; charge is called with the bytes that lookup scans before it runs, so a path of
// many indexes runs out of budget instead of doing the work first. A total that does not fit an
// int is an error.
func jsonSetPadding(body []byte, path string, charge func(scanned int) error) (padding int, err error) {
	parts := splitJSONPath(path)
	parentPath := make([]byte, 0, len(path))
	// Views of the buffers, not copies: gjson keeps neither.
	doc := unsafe.String(unsafe.SliceData(body), len(body))
	for i, part := range parts {
		if i > 0 {
			// gjson has no forced-key prefix: ":a" names the key "a" to sjson, so look it up as "a".
			if len(parentPath) > 0 {
				parentPath = append(parentPath, '.')
			}
			parentPath = append(parentPath, strings.TrimPrefix(parts[i-1], ":")...)
		}
		if i == len(parts)-1 && unescapeJSONPathPart(part) == "-1" {
			break
		}
		index, isIndex, err := jsonPathIndex(part)
		if err != nil {
			return 0, err
		}
		if !isIndex {
			continue
		}
		if err := charge(len(body) + len(parentPath)); err != nil {
			return 0, err
		}
		parent := gjson.Parse(doc)
		if len(parentPath) > 0 {
			parent = gjson.Get(doc, unsafe.String(&parentPath[0], len(parentPath)))
		}
		added := 0
		switch {
		case !parent.Exists():
			added = index
		case parent.IsArray():
			if n := int(gjson.Get(parent.Raw, "#").Int()); index > n {
				added = index - n
			}
		case !parent.IsObject():
			// A null, number, string or bool parent is replaced by an array padded from zero.
			added = index
		}
		if added > math.MaxInt-padding {
			return 0, fmt.Errorf("json_set: the path pads arrays with more elements than can be counted")
		}
		padding += added
	}
	return padding, nil
}

// splitJSONPath splits a dotted sjson path into its parts, keeping each part's escapes so the
// parts join back into a path gjson reads the same way. A part sjson forces to be a key (":5")
// keeps its colon and so never parses as an index.
func splitJSONPath(path string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case '\\':
			i++
		case '.':
			parts = append(parts, path[start:i])
			start = i + 1
		}
	}
	return append(parts, path[start:])
}

// chargeBytes bills a helper that scans n bytes outside the interpreter: one step per KiB, so
// a body scanned in a loop exhausts the step budget like any other work.
func chargeBytes(thread *starlark.Thread, n int) error {
	return thread.AddSteps(starlark.SafeInt(n/1024 + 1))
}

// countJSONEntries counts the containers in r and their members, down to maxDepth levels: one
// interface value each once decoded. A value nested deeper is refused by the conversion after.
func countJSONEntries(r gjson.Result, maxDepth int) int {
	if maxDepth < 0 || !(r.IsObject() || r.IsArray()) {
		return 0
	}
	n := 1
	r.ForEach(func(_, member gjson.Result) bool {
		n += 1 + countJSONEntries(member, maxDepth-1)
		return true
	})
	return n
}
