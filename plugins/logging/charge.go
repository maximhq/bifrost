package logging

import (
	"encoding/json"
	"reflect"
	"time"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
)

// Limits of the structural walk that charges a queued entry.
const (
	// chargeOverhead covers the fixed-width columns and struct headers of an entry.
	chargeOverhead = 512
	// chargeFloor is the least an entry kind without a typed walk is charged.
	chargeFloor = 4 << 10
	// chargeDynamicNodes bounds the nodes visited in one dynamic value (an
	// interface or a map) before it is sized by marshaling it instead.
	chargeDynamicNodes = 4096
	// chargeDynamicDepth bounds the nesting walked inside one dynamic value.
	chargeDynamicDepth = 32
	// chargeTypedDepth bounds the nesting walked through typed fields.
	chargeTypedDepth = 64
	// chargeFieldSyntax approximates the serialized bytes of a non-empty field
	// besides its value: its quoted name, colon and separator.
	chargeFieldSyntax = 12
	// chargeQuotes are the quotes around a serialized string.
	chargeQuotes = 2
)

// Types the walk does not descend into: they hold no payload a row owns.
var (
	chargeSkipDeferred = reflect.TypeOf((*schemas.DeferredGuardrailResult)(nil))
	chargeSkipTime     = reflect.TypeOf(time.Time{})
	chargeSkipLocation = reflect.TypeOf((*time.Location)(nil))
)

// chargeWriteQueueEntry returns the bytes entry keeps alive and whether every
// value in it could be sized. LLM rows, log updates and MCP rows are walked
// field by field: every string and byte slice they reach (slices of other
// fixed-width values by capacity times element width), twice, since the writer
// keeps the serialized copy next to its parsed source until the row settles,
// plus chargeOverhead. The serialized copy also holds field names, quotes and
// separators, so each non-empty field, string, map entry and slice element adds
// its approximate syntax. Other kinds are charged twice the size estimate of their
// serialized fields, at least chargeFloor. A dynamic value over the walk's
// budget is sized by marshaling it once; one that cannot be marshaled (a cycle)
// adds nothing and makes the entry unsizable. The typed path allocates nothing.
func chargeWriteQueueEntry(entry *writeQueueEntry) (charge int, sizable bool) {
	if entry == nil {
		return 0, true
	}
	var root reflect.Value
	switch {
	case entry.log != nil:
		root = reflect.ValueOf(entry.log).Elem()
	case entry.logUpdate != nil:
		root = reflect.ValueOf(entry.logUpdate).Elem()
	case entry.mcpLog != nil:
		root = reflect.ValueOf(entry.mcpLog).Elem()
	default:
		return max(2*estimateSerializedEntrySize(entry), chargeFloor), true
	}
	w := chargeWalk{sizable: true}
	w.typed(root, 0)
	return 2*w.bytes + chargeOverhead, w.sizable
}

// chargeWalk accumulates the payload bytes of one entry.
type chargeWalk struct {
	bytes     int  // payload bytes found so far
	sizable   bool // false once a value could not be sized
	inDynamic bool // walking inside a dynamic value, under its budget
	nodes     int  // nodes left in the current dynamic value's budget
	exhausted bool // the current dynamic value ran out of budget or depth
}

// typed walks v, a value reached through typed fields, at the given depth.
// Interfaces and maps start a dynamic value with its own budget.
func (w *chargeWalk) typed(v reflect.Value, depth int) {
	if !v.IsValid() {
		return
	}
	if depth > chargeTypedDepth {
		w.fallback(v)
		return
	}
	switch v.Kind() {
	case reflect.String:
		w.bytes += v.Len() + chargeQuotes
	case reflect.Pointer:
		if v.IsNil() || v.Type() == chargeSkipDeferred || v.Type() == chargeSkipLocation {
			return
		}
		w.typed(v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == chargeSkipTime {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			before := w.bytes
			w.typed(v.Field(i), depth+1)
			if w.bytes > before+chargeQuotes {
				w.bytes += chargeFieldSyntax
			}
		}
	case reflect.Slice, reflect.Array:
		w.sequence(v, depth, w.typed)
	case reflect.Interface, reflect.Map:
		if v.IsNil() {
			return
		}
		w.dynamic(v)
	}
}

// sequence charges a slice or array: fixed-width elements by capacity times
// width, others element by element through visit.
func (w *chargeWalk) sequence(v reflect.Value, depth int, visit func(reflect.Value, int)) {
	elem := v.Type().Elem()
	switch elem.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		w.bytes += v.Cap() * int(elem.Size())
		return
	}
	for i := 0; i < v.Len(); i++ {
		visit(v.Index(i), depth+1)
	}
	w.bytes += v.Len() // separators
}

// dynamic walks one interface or map value under a fresh budget of
// chargeDynamicNodes nodes and chargeDynamicDepth levels; a value that runs out
// of either is sized by marshaling it instead. A dynamic value nested in
// another is walked under the outer budget.
func (w *chargeWalk) dynamic(v reflect.Value) {
	if w.inDynamic {
		w.anyValue(v, 0)
		return
	}
	before := w.bytes
	w.inDynamic, w.nodes, w.exhausted = true, chargeDynamicNodes, false
	w.anyValue(v, 0)
	w.inDynamic = false
	if w.exhausted {
		w.bytes = before
		w.fallback(v)
	}
}

// anyValue walks v inside a dynamic value, counting nodes and depth.
func (w *chargeWalk) anyValue(v reflect.Value, depth int) {
	if w.exhausted || !v.IsValid() {
		return
	}
	w.nodes--
	if w.nodes < 0 || depth > chargeDynamicDepth {
		w.exhausted = true
		return
	}
	switch v.Kind() {
	case reflect.String:
		w.bytes += v.Len() + chargeQuotes
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || v.Type() == chargeSkipDeferred || v.Type() == chargeSkipLocation {
			return
		}
		w.anyValue(v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == chargeSkipTime {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			before := w.bytes
			w.anyValue(v.Field(i), depth+1)
			if w.bytes > before+chargeQuotes {
				w.bytes += chargeFieldSyntax
			}
		}
	case reflect.Slice, reflect.Array:
		w.sequence(v, depth, w.anyValue)
	case reflect.Map:
		w.mapValue(v, depth)
	}
}

// mapValue walks a map's keys and values. The map types JSON-shaped payloads
// use are ranged directly, without allocating; other maps go through reflection.
func (w *chargeWalk) mapValue(v reflect.Value, depth int) {
	if v.IsNil() {
		return
	}
	if !v.CanInterface() && v.CanAddr() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	if v.CanInterface() {
		switch m := v.Interface().(type) {
		case map[string]any:
			for k, val := range m {
				w.bytes += len(k) + 2*chargeQuotes
				w.anyValue(reflect.ValueOf(val), depth+1)
			}
			return
		case map[string]string:
			for k, val := range m {
				w.bytes += len(k) + len(val) + 3*chargeQuotes
				w.nodes--
			}
			return
		case map[string][]string:
			for k, vals := range m {
				w.bytes += len(k) + 2*chargeQuotes
				for _, val := range vals {
					w.bytes += len(val) + chargeQuotes + 1
				}
				w.nodes--
			}
			return
		}
	}
	iter := v.MapRange()
	for iter.Next() {
		w.bytes += chargeQuotes
		w.anyValue(iter.Key(), depth+1)
		w.anyValue(iter.Value(), depth+1)
	}
}

// fallback sizes v by marshaling it once. A value that cannot be marshaled
// (a cycle, a channel) adds nothing and marks the entry unsizable.
func (w *chargeWalk) fallback(v reflect.Value) {
	if !v.CanInterface() && v.CanAddr() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	if !v.CanInterface() {
		w.sizable = false
		return
	}
	data, err := json.Marshal(v.Interface())
	if err != nil {
		w.sizable = false
		return
	}
	w.bytes += len(data)
}
