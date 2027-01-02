package logstore

import (
	"reflect"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// keptParsedFields are the Parsed fields ClearParsedPayload leaves alone.
// They are not offloaded payload: their columns stay in the row when
// ClearPayload runs. Some of them could not be dropped safely anyway, such as
// AttemptTrailParsed, whose column SerializeFields clears when the field is empty.
var keptParsedFields = map[string]bool{
	"BatchDebugParsed":        true,
	"VideoDebugParsed":        true,
	"MetadataParsed":          true,
	"SafeguardsParsed":        true,
	"AttemptTrailParsed":      true,
	"OverheadBreakdownParsed": true,
	"BudgetIDsParsed":         true,
	"RateLimitIDsParsed":      true,
	"TeamIDsParsed":           true,
	"TeamNamesParsed":         true,
	"CustomerIDsParsed":       true,
	"CustomerNamesParsed":     true,
	"EntityIDsParsed":         true,
	"BusinessUnitIDsParsed":   true,
	"BusinessUnitNamesParsed": true,
}

// parsedFieldNames returns the names of every Parsed field on Log.
func parsedFieldNames(t *testing.T) []string {
	t.Helper()
	var names []string
	typ := reflect.TypeOf(Log{})
	for i := 0; i < typ.NumField(); i++ {
		if name := typ.Field(i).Name; strings.HasSuffix(name, "Parsed") {
			names = append(names, name)
		}
	}
	return names
}

// fillParsedField sets a Parsed field to a non-nil value of its type.
func fillParsedField(t *testing.T, field reflect.Value, name string) {
	t.Helper()
	switch field.Kind() {
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
	case reflect.Slice:
		field.Set(reflect.MakeSlice(field.Type(), 1, 1))
	case reflect.Map:
		field.Set(reflect.MakeMap(field.Type()))
	case reflect.Interface:
		field.Set(reflect.ValueOf(map[string]any{"k": "v"}))
	default:
		t.Fatalf("%s has kind %s; teach fillParsedField how to fill it", name, field.Kind())
	}
}

// TestClearParsedPayloadCoversEveryParsedField fails when a Parsed field is
// added to Log without a decision on whether a queued row may drop it: a new
// payload field left out of ClearParsedPayload stays in memory while the row
// waits in the logging write queue.
func TestClearParsedPayloadCoversEveryParsedField(t *testing.T) {
	var l Log
	v := reflect.ValueOf(&l).Elem()
	names := parsedFieldNames(t)
	for _, name := range names {
		fillParsedField(t, v.FieldByName(name), name)
	}
	ClearParsedPayload(&l)
	for _, name := range names {
		cleared := v.FieldByName(name).IsNil()
		switch {
		case cleared && keptParsedFields[name]:
			t.Errorf("%s is cleared but listed in keptParsedFields; remove it from the list after checking SerializeFields keeps its column when the field is nil", name)
		case !cleared && !keptParsedFields[name]:
			t.Errorf("%s is neither cleared by ClearParsedPayload nor listed in keptParsedFields; decide which it belongs to", name)
		}
	}
}

// TestClearParsedPayloadKeepsColumnsOnReserialize pins that every field
// ClearParsedPayload drops keeps its serialized column when the row is
// serialized again, as GORM's BeforeCreate does at insert. A cleared field whose
// column SerializeFields clears when the field is nil would lose that data.
func TestClearParsedPayloadKeepsColumnsOnReserialize(t *testing.T) {
	var l Log
	v := reflect.ValueOf(&l).Elem()
	var cleared []string
	for _, name := range parsedFieldNames(t) {
		if !keptParsedFields[name] {
			cleared = append(cleared, name)
			fillParsedField(t, v.FieldByName(name), name)
		}
	}
	// A zero embedding does not marshal; give it a vector.
	l.EmbeddingOutputParsed = []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.5}}}}
	if err := l.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error = %v", err)
	}
	columns := make(map[string]string, len(cleared))
	for _, name := range cleared {
		column := v.FieldByName(strings.TrimSuffix(name, "Parsed"))
		if !column.IsValid() || column.Kind() != reflect.String {
			t.Fatalf("%s has no string column %s", name, strings.TrimSuffix(name, "Parsed"))
		}
		if column.String() == "" {
			t.Fatalf("%s serialized to an empty column", name)
		}
		columns[name] = column.String()
	}

	ClearParsedPayload(&l)
	if err := l.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() after clearing error = %v", err)
	}
	for _, name := range cleared {
		if got := v.FieldByName(strings.TrimSuffix(name, "Parsed")).String(); got != columns[name] {
			t.Errorf("%s column changed after clearing and reserializing: got %q, want %q", name, got, columns[name])
		}
	}
}
