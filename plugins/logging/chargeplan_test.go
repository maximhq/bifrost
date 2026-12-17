package logging

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// reflectCharge is chargeWriteQueueEntry computed by the reflection walk
// alone, field by field, with no plan: the reference the planned walk must
// match exactly.
func reflectCharge(entry *writeQueueEntry) (int, bool) {
	w := chargeWalk{sizable: true, noPlans: true}
	switch {
	case entry.log != nil:
		w.typed(reflect.ValueOf(entry.log).Elem(), 0)
	case entry.logUpdate != nil:
		w.typed(reflect.ValueOf(entry.logUpdate).Elem(), 0)
	case entry.mcpLog != nil:
		w.typed(reflect.ValueOf(entry.mcpLog).Elem(), 0)
	default:
		return chargeWriteQueueEntry(entry)
	}
	w.chargeVideoPricingExtras(entry)
	root := reflect.TypeOf(logstore.Log{})
	if entry.mcpLog != nil {
		root = reflect.TypeOf(logstore.MCPToolLog{})
	}
	return 2*w.bytes + w.heap + int(root.Size()) + chargeOverhead, w.sizable
}

// requireSameCharge fails when the planned charge of entry differs from the
// reflection walk's, in bytes or in sizability.
func requireSameCharge(t *testing.T, name string, entry *writeQueueEntry) {
	t.Helper()
	gotCharge, gotSizable := chargeWriteQueueEntry(entry)
	wantCharge, wantSizable := reflectCharge(entry)
	if !gotSizable && !wantSizable {
		return // an unsizable entry is stripped and charged again, so what the walk counted before it stopped is not used
	}
	if gotCharge != wantCharge || gotSizable != wantSizable {
		t.Fatalf("%s: planned charge %d (sizable %v), reflection walk %d (sizable %v)", name, gotCharge, gotSizable, wantCharge, wantSizable)
	}
}

// randomFiller fills values with random content: every exported field,
// scalars included, pointers set or nil, slices and maps of a few elements,
// interfaces holding a parameter struct, a map or a string.
type randomFiller struct {
	rng *rand.Rand
}

// fill sets v to random content, descending at most depth levels.
func (f randomFiller) fill(v reflect.Value, depth int) {
	if depth == 0 || !v.CanSet() || f.rng.Intn(4) == 0 {
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(strings.Repeat("x", f.rng.Intn(40)))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(f.rng.Intn(100)))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(f.rng.Intn(100)))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(f.rng.Float64())
	case reflect.Slice:
		n := f.rng.Intn(4)
		s := reflect.MakeSlice(v.Type(), n, n+f.rng.Intn(3))
		for i := 0; i < n; i++ {
			f.fill(s.Index(i), depth-1)
		}
		v.Set(s)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			f.fill(v.Index(i), depth-1)
		}
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		for i := f.rng.Intn(3); i > 0; i-- {
			k := reflect.New(v.Type().Key()).Elem()
			val := reflect.New(v.Type().Elem()).Elem()
			f.fill(k, depth-1)
			f.fill(val, depth-1)
			m.SetMapIndex(k, val)
		}
		v.Set(m)
	case reflect.Interface:
		if v.NumMethod() != 0 {
			return
		}
		switch f.rng.Intn(4) {
		case 0:
			p := chargeParamsPlans[f.rng.Intn(len(chargeParamsPlans))]
			ptr := reflect.New(p.typ)
			f.fill(ptr.Elem(), depth-1)
			v.Set(ptr)
		case 1:
			v.Set(reflect.ValueOf(map[string]any{"k": strings.Repeat("y", f.rng.Intn(30)), "n": 1.5, "l": []any{"a", map[string]any{"b": "c"}}}))
		case 2:
			v.Set(reflect.ValueOf(strings.Repeat("z", f.rng.Intn(30))))
		}
	case reflect.Pointer:
		if v.Type() == chargeSkipDeferred {
			return
		}
		p := reflect.New(v.Type().Elem())
		f.fill(p.Elem(), depth-1)
		v.Set(p)
	case reflect.Struct:
		if v.Type() == chargeSkipTime {
			v.Set(reflect.ValueOf(time.Unix(int64(f.rng.Intn(1e9)), 0)))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			f.fill(v.Field(i), depth-1)
		}
	}
}

// nestedAny returns a value nested depth levels deep in maps and slices.
func nestedAny(depth int) any {
	var v any = "leaf"
	for i := 0; i < depth; i++ {
		if i%2 == 0 {
			v = map[string]any{"k": v}
		} else {
			v = []any{v, "x"}
		}
	}
	return v
}

// TestChargePlanMatchesReflectionWalk: the planned walk charges every row
// exactly what the reflection walk charges, field by field, for random rows
// of every planned type (all exported fields, scalars, nil and set pointers,
// slices with spare capacity, maps, parameter structs behind ParamsParsed),
// and for dynamic values at and past the node and depth budgets. The plans
// take field offsets from reflect at init, so this also fails if a plan
// stopped describing the layout of the type it walks.
func TestChargePlanMatchesReflectionWalk(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	filler := randomFiller{rng: rng}
	for i := 0; i < 300; i++ {
		var row logstore.Log
		filler.fill(reflect.ValueOf(&row).Elem(), 7)
		requireSameCharge(t, fmt.Sprintf("random Log %d", i), &writeQueueEntry{log: &row})
		requireSameCharge(t, fmt.Sprintf("random log update %d", i), &writeQueueEntry{logUpdate: &row})
		var mcp logstore.MCPToolLog
		filler.fill(reflect.ValueOf(&mcp).Elem(), 7)
		requireSameCharge(t, fmt.Sprintf("random MCPToolLog %d", i), &writeQueueEntry{mcpLog: &mcp})
	}
	for _, p := range chargeParamsPlans {
		for i := 0; i < 50; i++ {
			params := reflect.New(p.typ)
			filler.fill(params.Elem(), 6)
			row := makeTestLog("params")
			row.ParamsParsed = params.Interface()
			requireSameCharge(t, fmt.Sprintf("random %s %d", p.typ.Name(), i), &writeQueueEntry{log: row})
		}
	}

	tools := make([]schemas.ChatTool, 5000)
	for i := range tools {
		tools[i].Type = schemas.ChatToolTypeFunction
		tools[i].Function = &schemas.ChatToolFunction{Name: "f", Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: &schemas.OrderedMap{}}}
	}
	for name, params := range map[string]any{
		"parameters over the node budget":  &schemas.ChatParameters{Tools: tools},
		"parameters under the node budget": &schemas.ChatParameters{Tools: tools[:100]},
		"parameter struct by value":        schemas.ChatParameters{User: new(string)},
	} {
		row := makeTestLog("budget")
		row.ParamsParsed = params
		requireSameCharge(t, name, &writeQueueEntry{log: row})
	}
	// Grow a parameter struct one tool at a time across the node ceiling, so
	// the exact node count (scalar fields included) decides where the walk
	// stops and the entry becomes unsizable.
	temperature := 0.5
	cross := sort.Search(len(tools), func(n int) bool {
		row := makeTestLog("boundary")
		row.ParamsParsed = &schemas.ChatParameters{Tools: tools[:n], Temperature: &temperature}
		_, sizable := reflectCharge(&writeQueueEntry{log: row})
		return !sizable
	})
	if cross == len(tools) {
		t.Fatalf("%d tools must cross the node ceiling", len(tools))
	}
	for n := cross - 50; n <= cross+50 && n <= len(tools); n++ {
		row := makeTestLog("boundary")
		row.ParamsParsed = &schemas.ChatParameters{Tools: tools[:n], Temperature: &temperature}
		requireSameCharge(t, fmt.Sprintf("parameters with %d tools", n), &writeQueueEntry{log: row})
	}
	// Nest a value one level at a time across the stack guard.
	deep := sort.Search(2*chargeDepthGuard, func(n int) bool {
		row := makeTestLog("depth")
		row.ParamsParsed = map[string]any{"v": nestedAny(n)}
		_, sizable := reflectCharge(&writeQueueEntry{log: row})
		return !sizable
	})
	if deep == 2*chargeDepthGuard {
		t.Fatalf("%d nested levels must cross the stack guard", deep)
	}
	for n := deep - 2; n <= deep+2; n++ {
		row := makeTestLog("depth")
		row.ParamsParsed = map[string]any{"v": nestedAny(n)}
		requireSameCharge(t, fmt.Sprintf("map nested %d levels", n), &writeQueueEntry{log: row})
	}
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	row := makeTestLog("cyclic")
	row.MetadataParsed = cyclic
	requireSameCharge(t, "cyclic metadata", &writeQueueEntry{log: row})
}

// rowLayout returns the fingerprint of t's fields: name, type and offset of
// each, in order.
func rowLayout(t reflect.Type) string {
	var b strings.Builder
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		fmt.Fprintf(&b, "%s %s %d;", f.Name, f.Type, f.Offset)
	}
	return fmt.Sprintf("%d fields, size %d, fnv %08x", t.NumField(), t.Size(), fnv32(b.String()))
}

// fnv32 is the 32-bit FNV-1a hash of s.
func fnv32(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return h
}

// TestChargePlanRowLayoutIsPinned fails when a field of Log or MCPToolLog is
// added, removed, retyped or moved. The planned walk reads fields at offsets
// it derives from the compiled types, so it follows such a change by itself;
// this test makes the change visible so its charge is checked in the same
// change (TestWriteQueueEntryChargeCoversEveryPayloadField for a new payload
// field, TestChargePlanMatchesReflectionWalk for the walk), and then the
// fingerprint below is updated.
func TestChargePlanRowLayoutIsPinned(t *testing.T) {
	for _, row := range []struct {
		typ  reflect.Type
		want string
	}{
		{reflect.TypeOf(logstore.Log{}), "197 fields, size 2376, fnv 63fff5d1"},
		{reflect.TypeOf(logstore.MCPToolLog{}), "65 fields, size 784, fnv 7f3aed58"},
	} {
		if got := rowLayout(row.typ); got != row.want {
			t.Errorf("%s layout changed: %s, pinned %s; check its charge, then update the pin", row.typ.Name(), got, row.want)
		}
	}
}

// TestChargePlanAgreesOnUnencodableKinds: a planned struct holding a sequence
// of complex numbers, a complex field or a function gets the verdict the
// reflection walk gives it, inside a dynamic value and outside one: the plan
// compiler and the reference walk share one classification of kinds.
func TestChargePlanAgreesOnUnencodableKinds(t *testing.T) {
	type complexSeq struct {
		Name   string
		Values []complex128
	}
	type complexArray struct{ Values [2]complex64 }
	type complexField struct{ Value complex128 }
	type funcField struct{ F func() }
	for name, value := range map[string]any{
		"complex slice": &complexSeq{Name: "x", Values: []complex128{1, 2}},
		"complex array": &complexArray{},
		"complex field": &complexField{Value: 1},
		"func field":    &funcField{F: func() {}},
	} {
		v := reflect.ValueOf(value).Elem()
		plan := newChargePlan(v.Type())
		for _, inDynamic := range []bool{false, true} {
			planned := chargeWalk{sizable: true, inDynamic: inDynamic, nodes: chargeDynamicNodes}
			planned.planned(plan, v.Addr().UnsafePointer(), 1)
			reference := chargeWalk{sizable: true, inDynamic: inDynamic, nodes: chargeDynamicNodes, noPlans: true}
			if inDynamic {
				reference.anyValue(v, 1)
			} else {
				reference.typed(v, 1)
			}
			if planned.sizable != reference.sizable || planned.exhausted != reference.exhausted {
				t.Errorf("%s (in a dynamic value %v): planned sizable %v exhausted %v, reflection walk sizable %v exhausted %v",
					name, inDynamic, planned.sizable, planned.exhausted, reference.sizable, reference.exhausted)
			}
			if planned.sizable && (planned.bytes != reference.bytes || planned.heap != reference.heap) {
				t.Errorf("%s (in a dynamic value %v): planned %d+%d, reflection walk %d+%d", name, inDynamic, planned.bytes, planned.heap, reference.bytes, reference.heap)
			}
		}
	}
}

// TestChargeSkipsUnknownRequestFields: a request's ExtraParams (its unknown
// top-level fields, never stored) add nothing to a row's charge, through the
// plans and the reflection walk alike, so a caller cannot grow its row's
// charge with them; the deep nesting the walk cannot size does not make the
// row unsizable either.
func TestChargeSkipsUnknownRequestFields(t *testing.T) {
	plain := makeTestLog("extra-params")
	plain.ParamsParsed = &schemas.ChatParameters{User: schemas.Ptr("u")}
	want, _ := chargeWriteQueueEntry(&writeQueueEntry{log: plain})
	for name, extra := range map[string]any{"large string": strings.Repeat("p", 4<<20), "deep nesting": nestedAny(2 * chargeDepthGuard)} {
		row := makeTestLog("extra-params")
		row.ParamsParsed = &schemas.ChatParameters{User: schemas.Ptr("u"), ExtraParams: map[string]any{"pad": extra}}
		got, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row})
		if got != want || !sizable {
			t.Errorf("%s: charged %d (sizable %v), want %d as without it", name, got, sizable, want)
		}
		requireSameCharge(t, name, &writeQueueEntry{log: row})
	}
}
