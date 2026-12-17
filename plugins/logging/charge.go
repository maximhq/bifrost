package logging

import (
	"encoding"
	"reflect"
	"time"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
)

// Limits of the structural walk that charges a queued entry.
const (
	// chargeOverhead covers the queue entry and the allocations a row keeps
	// besides its own struct, which is charged by its size.
	chargeOverhead = 512
	// chargeMapHeader is the memory of a non-nil map besides its slots.
	chargeMapHeader = 48
	// chargeFloor is the least an entry kind without a typed walk is charged.
	chargeFloor = 4 << 10
	// chargeDynamicNodes bounds the nodes visited in one dynamic value (an
	// interface or a map). A value with more nodes is not sized: the entry is
	// unsizable, and an LLM row is admitted without that field. The walk stays
	// linear in the nodes it visits and allocates nothing up to this ceiling.
	chargeDynamicNodes = 250_000
	// chargeDepthGuard bounds the recursion of the walk so it cannot exhaust
	// the goroutine stack. It counts Go levels (each pointer, struct, slice,
	// interface and map is one), several per JSON level, and lies far past any
	// payload a request carries: what ends a cycle in a dynamic value is the
	// node ceiling, chargeDynamicNodes, and a typed cycle stops here.
	chargeDepthGuard = 1000
	// chargeParamsPlanDepth is the deepest level of a dynamic value at which
	// the walk looks for a parameter struct's plan: a row's ParamsParsed holds
	// the struct behind an interface and a pointer.
	chargeParamsPlanDepth = 2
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
// its approximate syntax. The memory of the values themselves is charged once,
// at its Go size: the row struct, the pointee of every non-nil pointer, the
// backing array of every slice (capacity times element size), each map entry
// and each value boxed in an interface. Other kinds are charged twice the size estimate of their
// serialized fields, at least chargeFloor. Fields JSON skips are charged like
// any other, except a request's ExtraParams (chargeSkipsField). A value the walk cannot size makes the entry unsizable: a dynamic
// value of more than chargeDynamicNodes nodes (a cycle among them), nesting
// past chargeDepthGuard, or a kind JSON cannot encode (a channel, a
// function, a complex number, a map key that is not a string, an integer or a
// text marshaler). The walk never encodes a value and allocates nothing.
func chargeWriteQueueEntry(entry *writeQueueEntry) (charge int, sizable bool) {
	if entry == nil {
		return 0, true
	}
	var (
		root *chargePlan
		ptr  unsafe.Pointer
	)
	switch {
	case entry.log != nil:
		root, ptr = chargeLogPlan, unsafe.Pointer(entry.log)
	case entry.logUpdate != nil:
		root, ptr = chargeLogPlan, unsafe.Pointer(entry.logUpdate)
	case entry.mcpLog != nil:
		root, ptr = chargeMCPPlan, unsafe.Pointer(entry.mcpLog)
	default:
		return max(2*estimateSerializedEntrySize(entry), chargeFloor), true
	}
	w := chargeWalk{sizable: true}
	w.planned(root, ptr, 0)
	w.chargeVideoPricingExtras(entry)
	return 2*w.bytes + w.heap + int(root.typ.Size()) + chargeOverhead, w.sizable
}

// chargeVideoPricingExtras charges the unknown request fields a video row
// keeps for its job's pricing (videoPricingExtras) as the walk charges any
// map, since the walk skips ExtraParams. Other rows keep none.
func (w *chargeWalk) chargeVideoPricingExtras(entry *writeQueueEntry) {
	row := entry.log
	if row == nil {
		row = entry.logUpdate
	}
	if row == nil {
		return
	}
	var extra map[string]any
	switch params := row.ParamsParsed.(type) {
	case *schemas.VideoGenerationParameters:
		if params != nil {
			extra = params.ExtraParams
		}
	case *schemas.VideoEditParameters:
		if params != nil {
			extra = params.ExtraParams
		}
	}
	if len(extra) > 0 {
		w.typed(reflect.ValueOf(extra), 1)
		w.bytes += chargeFieldSyntax
	}
}

// chargeSkipsField reports whether field i of struct v is a request's
// ExtraParams: the unknown top-level fields of a request body, which a row
// never stores (json:"-") and a row's own copy of the parameters does not
// keep, so a caller cannot grow the charge of its row with them. Only map
// fields are looked up by name.
func chargeSkipsField(v reflect.Value, i int) bool {
	if v.Field(i).Kind() != reflect.Map {
		return false
	}
	return isExtraParamsField(v.Type().Field(i))
}

// isExtraParamsField reports whether f is a parameter struct's ExtraParams.
func isExtraParamsField(f reflect.StructField) bool {
	return f.Name == "ExtraParams" && f.Tag.Get("json") == "-"
}

// chargeWalk accumulates the payload bytes of one entry.
type chargeWalk struct {
	bytes     int  // payload bytes found so far
	heap      int  // Go memory of pointees, backing arrays, map entries and boxes, charged once
	sizable   bool // false once a value could not be sized
	inDynamic bool // walking inside a dynamic value, under its budget
	nodes     int  // nodes left in the current dynamic value's budget
	exhausted bool // the current dynamic value ran out of budget or depth, or holds a kind JSON cannot encode
	noPlans   bool // walk parameter structs through reflection too (the reference walk the plans are tested against)
}

// typed walks v, a value reached through typed fields, at the given depth.
// Interfaces and maps start a dynamic value with its own budget.
func (w *chargeWalk) typed(v reflect.Value, depth int) {
	if !v.IsValid() {
		return
	}
	if depth > chargeDepthGuard {
		w.sizable = false
		return
	}
	switch v.Kind() {
	case reflect.String:
		w.bytes += v.Len() + chargeQuotes
	case reflect.Pointer:
		if v.IsNil() || v.Type() == chargeSkipDeferred || v.Type() == chargeSkipLocation {
			return
		}
		w.heap += int(v.Type().Elem().Size())
		w.typed(v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == chargeSkipTime {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if chargeSkipsField(v, i) {
				continue
			}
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
// width, others element by element through visit. Complex numbers cannot be
// encoded, so a sequence of them is not sized.
func (w *chargeWalk) sequence(v reflect.Value, depth int, visit func(reflect.Value, int)) {
	elem := v.Type().Elem()
	switch {
	case isUnencodableKind(elem.Kind()):
		w.unencodable()
		return
	case isFixedWidth(elem.Kind()):
		w.bytes += v.Cap() * int(elem.Size())
		return
	}
	if v.Kind() == reflect.Slice {
		w.heap += v.Cap() * int(elem.Size())
	}
	for i := 0; i < v.Len() && !w.exhausted; i++ {
		visit(v.Index(i), depth+1)
	}
	w.bytes += v.Len() // separators
}

// dynamic walks one interface or map value under a fresh budget of
// chargeDynamicNodes nodes, nested at most chargeDepthGuard levels. A value
// that runs out of either, or holds a kind JSON cannot encode, makes the entry unsizable; what
// the walk counted before it stopped stays charged. A dynamic value nested in
// another is walked under the outer budget.
func (w *chargeWalk) dynamic(v reflect.Value) {
	if w.inDynamic {
		w.anyValue(v, 0)
		return
	}
	w.inDynamic, w.nodes, w.exhausted = true, chargeDynamicNodes, false
	w.anyValue(v, 0)
	w.inDynamic = false
	if w.exhausted {
		w.sizable, w.exhausted = false, false
	}
}

// unencodable marks a value JSON cannot encode: inside a dynamic value it ends
// that value's walk, and either way the entry is unsizable.
func (w *chargeWalk) unencodable() {
	w.sizable = false
	if w.inDynamic {
		w.exhausted = true
	}
}

// anyValue walks v inside a dynamic value, counting nodes and depth. Every
// value is a node, a nil one (an absent interface) included.
func (w *chargeWalk) anyValue(v reflect.Value, depth int) {
	if w.exhausted {
		return
	}
	w.nodes--
	if w.nodes < 0 || depth > chargeDepthGuard {
		w.exhausted = true
		return
	}
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.String:
		w.bytes += v.Len() + chargeQuotes
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || v.Type() == chargeSkipDeferred || v.Type() == chargeSkipLocation {
			return
		}
		if v.Kind() == reflect.Pointer {
			w.heap += int(v.Type().Elem().Size())
		} else {
			w.boxed(v.Elem().Type())
		}
		w.anyValue(v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == chargeSkipTime {
			return
		}
		// A parameter struct is the value of a row's ParamsParsed: the
		// interface, a pointer, then the struct, so its plan is looked up only
		// that near the top; a struct deeper in a dynamic value is walked
		// field by field, which charges the same.
		if depth <= chargeParamsPlanDepth && !w.noPlans && v.CanAddr() && v.CanInterface() {
			if p := paramsPlanFor(v.Type()); p != nil {
				w.plannedFields(p, unsafe.Pointer(v.UnsafeAddr()), depth)
				return
			}
		}
		for i := 0; i < v.NumField(); i++ {
			if chargeSkipsField(v, i) {
				continue
			}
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
	default:
		if isUnencodableKind(v.Kind()) {
			w.unencodable()
		}
	}
}

// spend takes n nodes from the current dynamic value's budget and reports
// whether the walk may go on.
func (w *chargeWalk) spend(n int) bool {
	if n > w.nodes {
		w.exhausted = true
		return false
	}
	w.nodes -= n
	return true
}

// mapValue walks a map's keys and values, each entry being at least one node.
// The map types JSON-shaped payloads use are ranged directly, without
// allocating; other maps go through reflection, and a map whose key type JSON
// cannot encode is not sized.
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
			w.heap += mapHeap(len(m), 16+16)
			for k, val := range m {
				if w.exhausted {
					return
				}
				w.bytes += len(k) + 2*chargeQuotes
				if val != nil {
					w.boxed(reflect.TypeOf(val))
				}
				w.anyValue(reflect.ValueOf(val), depth+1)
			}
			return
		case map[string]string:
			w.heap += mapHeap(len(m), 16+16)
			for k, val := range m {
				if !w.spend(1) {
					return
				}
				w.bytes += len(k) + len(val) + 3*chargeQuotes
			}
			return
		case map[string][]string:
			w.heap += mapHeap(len(m), 16+24)
			for k, vals := range m {
				if !w.spend(1 + len(vals)) {
					return
				}
				w.bytes += len(k) + 2*chargeQuotes
				w.heap += cap(vals) * 16
				for _, val := range vals {
					w.bytes += len(val) + chargeQuotes + 1
				}
			}
			return
		}
	}
	if !jsonMapKey(v.Type().Key()) {
		w.unencodable()
		return
	}
	w.heap += mapHeap(v.Len(), int(v.Type().Key().Size()+v.Type().Elem().Size()))
	iter := v.MapRange()
	for iter.Next() && !w.exhausted {
		w.bytes += chargeQuotes
		w.anyValue(iter.Key(), depth+1)
		w.anyValue(iter.Value(), depth+1)
	}
}

// boxed charges the heap copy an interface keeps of a value of type t: values
// that are not pointer-shaped are boxed.
func (w *chargeWalk) boxed(t reflect.Type) {
	switch t.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return
	}
	w.heap += int(t.Size())
}

// mapHeap is the memory of a non-nil map of n entries whose key and value
// take slot bytes: its header, and its slots in groups of eight with one
// control byte each, at most seven eighths full, the slot count a power of
// two. A map with entries has at least one group.
func mapHeap(n, slot int) int {
	if n == 0 {
		return chargeMapHeader
	}
	slots := 8
	for slots*7/8 < n {
		slots *= 2
	}
	return chargeMapHeader + slots*(slot+1)
}

// textMarshalerType is the interface a map key type can implement to be
// encoded as a JSON object key.
var textMarshalerType = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()

// jsonMapKey reports whether JSON can encode a map with keys of type t: a
// string, an integer, or a text marshaler.
func jsonMapKey(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return t.Implements(textMarshalerType)
}
