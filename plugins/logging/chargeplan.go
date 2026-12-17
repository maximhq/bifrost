package logging

import (
	"reflect"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// chargeOp is what the planned walk does with one value of a planned type.
type chargeOp uint8

const (
	chargeOpScalar  chargeOp = iota // holds no payload: numbers, bools, time.Time and the skipped pointer types
	chargeOpString                  // a string
	chargeOpPointer                 // a pointer to a planned type
	chargeOpStruct                  // a struct whose fields are planned
	chargeOpSlice                   // a slice of a planned type
	chargeOpArray                   // an array of a planned type
	chargeOpFixed                   // a slice or array of fixed-width elements, charged by capacity
	chargeOpDynamic                 // an interface or a map, walked through reflection
)

// chargePlan is the walk of one Go type, derived from the type once at init.
type chargePlan struct {
	typ      reflect.Type
	op       chargeOp
	elem     *chargePlan   // element of a pointer, slice or array
	strings  []uintptr     // offsets of the struct's string fields
	pointers []chargeField // struct fields that are pointers to planned types
	fields   []chargeField // other struct fields that can hold payload
	scalars  int           // struct fields of chargeOpScalar, left out of fields
	length   int           // array length
}

// chargeField is one struct field of a plan.
type chargeField struct {
	index  int         // field index, for the reflection walk of a generic field
	offset uintptr     // field offset in the struct
	plan   *chargePlan // the field's plan, nil for a generic field
}

// Plans of the row types walked by chargeWriteQueueEntry, and of the parameter
// structs a row's ParamsParsed holds, found by type inside dynamic values.
var (
	chargeLogPlan     = newChargePlan(reflect.TypeOf(logstore.Log{}))
	chargeMCPPlan     = newChargePlan(reflect.TypeOf(logstore.MCPToolLog{}))
	chargeParamsPlans = newChargePlans(
		schemas.ChatParameters{}, schemas.TextCompletionParameters{}, schemas.ResponsesParameters{},
		schemas.EmbeddingParameters{}, schemas.RerankParameters{}, schemas.OCRParameters{},
		schemas.SpeechParameters{}, schemas.TranscriptionParameters{}, schemas.ImageGenerationParameters{},
		schemas.ImageEditParameters{}, schemas.ImageVariationParameters{}, schemas.VideoGenerationParameters{},
		schemas.VideoEditParameters{}, schemas.VideoLogParams{}, schemas.PassthroughLogParams{},
	)
)

// newChargePlans returns the plans of the types of values.
func newChargePlans(values ...any) []*chargePlan {
	plans := make([]*chargePlan, len(values))
	for i, v := range values {
		plans[i] = newChargePlan(reflect.TypeOf(v))
	}
	return plans
}

// newChargePlan derives the plan of t and every type it reaches through
// fields, pointers, slices and arrays. Recursive types share their plan.
func newChargePlan(t reflect.Type) *chargePlan {
	return buildChargePlan(t, map[reflect.Type]*chargePlan{})
}

// buildChargePlan derives the plan of t, reusing the plans in built.
func buildChargePlan(t reflect.Type, built map[reflect.Type]*chargePlan) *chargePlan {
	if p, ok := built[t]; ok {
		return p
	}
	p := &chargePlan{typ: t}
	built[t] = p
	if isUnencodableKind(t.Kind()) {
		p.op = chargeOpDynamic // the reflection walk decides, as it does for any such value
		return p
	}
	switch t.Kind() {
	case reflect.String:
		p.op = chargeOpString
	case reflect.Pointer:
		if t == chargeSkipDeferred || t == chargeSkipLocation {
			break
		}
		p.op, p.elem = chargeOpPointer, buildChargePlan(t.Elem(), built)
	case reflect.Struct:
		if t == chargeSkipTime {
			break
		}
		p.op = chargeOpStruct
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			switch {
			case isExtraParamsField(f):
				// Never charged: see chargeSkipsField.
			case isChargeScalar(f.Type):
				p.scalars++
			case !f.IsExported() && reachesDynamic(f.Type, map[reflect.Type]bool{}):
				p.fields = append(p.fields, chargeField{index: i, offset: f.Offset})
			default:
				field := chargeField{index: i, offset: f.Offset, plan: buildChargePlan(f.Type, built)}
				switch f.Type.Kind() {
				case reflect.String:
					p.strings = append(p.strings, f.Offset)
				case reflect.Pointer:
					p.pointers = append(p.pointers, field)
				default:
					p.fields = append(p.fields, field)
				}
			}
		}
	case reflect.Slice, reflect.Array:
		switch {
		case isUnencodableKind(t.Elem().Kind()):
			p.op = chargeOpDynamic // the reflection walk finds it unsizable
			return p
		case isFixedWidth(t.Elem().Kind()):
			p.op = chargeOpFixed
			if t.Kind() == reflect.Array {
				p.length = t.Len()
			}
		case t.Kind() == reflect.Slice:
			p.op = chargeOpSlice
		default:
			p.op, p.length = chargeOpArray, t.Len()
		}
		p.elem = buildChargePlan(t.Elem(), built)
	case reflect.Interface, reflect.Map:
		p.op = chargeOpDynamic
	}
	return p
}

// isChargeScalar reports whether a value of t never holds payload and is one
// node of a dynamic value's budget.
func isChargeScalar(t reflect.Type) bool {
	if isUnencodableKind(t.Kind()) {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Pointer, reflect.Struct, reflect.Slice, reflect.Array, reflect.Interface, reflect.Map:
		return t == chargeSkipDeferred || t == chargeSkipLocation || t == chargeSkipTime
	}
	return true
}

// isFixedWidth reports whether elements of kind k are charged by width. The
// planned and the reflection walk both classify sequences with it and with
// isUnencodableKind, so they agree on every element kind.
func isFixedWidth(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// isUnencodableKind reports whether JSON cannot encode a value of kind k, so a
// value holding one is not sized.
func isUnencodableKind(k reflect.Kind) bool {
	switch k {
	case reflect.Chan, reflect.Func, reflect.UnsafePointer, reflect.Complex64, reflect.Complex128:
		return true
	}
	return false
}

// reachesDynamic reports whether a value of t can hold an interface or a map.
// An unexported field that can is walked through reflection, so the values
// below it keep the read-only state the reflection walk gives them.
func reachesDynamic(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Interface, reflect.Map:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return reachesDynamic(t.Elem(), seen)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if reachesDynamic(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}

// paramsPlanFor returns the plan of a parameter struct type, or nil.
func paramsPlanFor(t reflect.Type) *chargePlan {
	for _, p := range chargeParamsPlans {
		if p.typ == t {
			return p
		}
	}
	return nil
}

// planned walks the value of p's type at ptr, at the given depth. It charges
// exactly what typed (outside a dynamic value) or anyValue (inside one) charge
// for the same value, without reflecting on every field: offsets come from p,
// scalar fields are skipped (counted as one node each inside a dynamic value),
// and interfaces and maps go back to the reflection walk.
func (w *chargeWalk) planned(p *chargePlan, ptr unsafe.Pointer, depth int) {
	if p.op == chargeOpDynamic {
		if w.inDynamic {
			w.anyValue(reflect.NewAt(p.typ, ptr).Elem(), depth)
		} else {
			w.typed(reflect.NewAt(p.typ, ptr).Elem(), depth)
		}
		return
	}
	if w.inDynamic {
		if w.exhausted {
			return
		}
		if w.nodes--; w.nodes < 0 || depth > chargeDepthGuard {
			w.exhausted = true
			return
		}
	} else if depth > chargeDepthGuard {
		w.sizable = false
		return
	}
	switch p.op {
	case chargeOpString:
		w.bytes += len(*(*string)(ptr)) + chargeQuotes
	case chargeOpPointer:
		if elem := *(*unsafe.Pointer)(ptr); elem != nil {
			w.heap += int(p.elem.typ.Size())
			w.planned(p.elem, elem, depth+1)
		}
	case chargeOpStruct:
		w.plannedFields(p, ptr, depth)
	case chargeOpFixed:
		n := p.length
		if p.typ.Kind() == reflect.Slice {
			n = cap(*(*[]byte)(ptr))
		}
		w.bytes += n * int(p.typ.Elem().Size())
	case chargeOpSlice:
		s := *(*[]byte)(ptr)
		w.heap += cap(s) * int(p.elem.typ.Size())
		w.plannedElems(p.elem, unsafe.Pointer(unsafe.SliceData(s)), len(s), depth)
	case chargeOpArray:
		w.plannedElems(p.elem, ptr, p.length, depth)
	}
}

// plannedElems walks n consecutive elements of plan elem starting at data.
func (w *chargeWalk) plannedElems(elem *chargePlan, data unsafe.Pointer, n, depth int) {
	size := elem.typ.Size()
	for i := 0; i < n && !w.exhausted; i++ {
		w.planned(elem, unsafe.Add(data, uintptr(i)*size), depth+1)
	}
	w.bytes += n // separators
}

// plannedFields walks the fields of the struct of plan p at ptr, the struct
// being at depth: strings first, then pointers, then the other fields. Each
// field charges what it would in declaration order, since a field's charge
// does not depend on the others. A struct whose fields lie past the typed
// depth limit goes back to the reflection walk, which finds it unsizable.
func (w *chargeWalk) plannedFields(p *chargePlan, ptr unsafe.Pointer, depth int) {
	if w.inDynamic {
		w.nodes -= p.scalars + len(p.strings)
		if w.nodes < 0 || (p.typ.NumField() > 0 && depth+1 > chargeDepthGuard) {
			w.exhausted = true
			return
		}
	} else if depth+1 > chargeDepthGuard {
		w.typed(reflect.NewAt(p.typ, ptr).Elem(), depth)
		return
	}
	for _, offset := range p.strings {
		if n := len(*(*string)(unsafe.Add(ptr, offset))); n > 0 {
			w.bytes += n + chargeQuotes + chargeFieldSyntax
		} else {
			w.bytes += chargeQuotes
		}
	}
	for i := range p.pointers {
		f := &p.pointers[i]
		addr := unsafe.Add(ptr, f.offset)
		if *(*unsafe.Pointer)(addr) == nil {
			// A nil pointer charges nothing; inside a dynamic value it is one node.
			if w.inDynamic {
				if w.nodes--; w.nodes < 0 {
					w.exhausted = true
					return
				}
			}
			continue
		}
		before := w.bytes
		w.planned(f.plan, addr, depth+1)
		if w.bytes > before+chargeQuotes {
			w.bytes += chargeFieldSyntax
		}
	}
	for i := range p.fields {
		f := &p.fields[i]
		if !w.inDynamic && f.plan != nil && f.plan.op == chargeOpSlice && cap(*(*[]byte)(unsafe.Add(ptr, f.offset))) == 0 {
			continue // a slice without a backing array charges nothing
		}
		before := w.bytes
		if f.plan == nil {
			field := reflect.NewAt(p.typ, ptr).Elem().Field(f.index)
			if w.inDynamic {
				w.anyValue(field, depth+1)
			} else {
				w.typed(field, depth+1)
			}
		} else {
			w.planned(f.plan, unsafe.Add(ptr, f.offset), depth+1)
		}
		if w.bytes > before+chargeQuotes {
			w.bytes += chargeFieldSyntax
		}
	}
}
