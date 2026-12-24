package utils

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testStorageFields mirrors a provider whose bodies carry locations as an s3Location object and an
// s3Uri string.
var testStorageFields = StorageLocationFields{Strings: []string{"s3Uri"}, Objects: []string{"s3Location"}}

// collectLocations runs CheckJSONStorageLocations and returns every URI it was asked to check.
func collectLocations(body string, mayBeEscaped bool) ([]string, *schemas.BifrostError) {
	var seen []string
	bifrostErr := CheckJSONStorageLocations([]byte(body), testStorageFields, mayBeEscaped, func(uri string) *schemas.BifrostError {
		seen = append(seen, strings.Clone(uri))
		return nil
	})
	return seen, bifrostErr
}

// Every location member is found at any depth, in arrays, under any spelling AWS decodes to the
// same name, and each duplicate is checked.
func TestCheckJSONStorageLocationsFindsEveryLocation(t *testing.T) {
	cases := map[string]struct {
		body string
		want []string
	}{
		"nested object in array": {`{"a":[{"b":{"s3Location":{"uri":"s3://x/1"}}}]}`, []string{"s3://x/1"}},
		"string member":          {`{"cfg":{"s3Uri":"s3://x/out/"}}`, []string{"s3://x/out/"}},
		"other case":             {`{"S3LOCATION":{"URI":"s3://x/2"}}`, []string{"s3://x/2"}},
		"escaped member name":    {`{"s3Locatio\u006e":{"uri":"s3://x/3"}}`, []string{"s3://x/3"}},
		"duplicate members":      {`{"s3Location":{"uri":"s3://x/a"},"s3Location":{"uri":"s3://x/b"}}`, []string{"s3://x/a", "s3://x/b"}},
		"duplicate uri":          {`{"s3Location":{"uri":"s3://x/a","uri":"s3://x/b"}}`, []string{"s3://x/a", "s3://x/b"}},
		"escaped uri value":      {`{"s3Location":{"uri":"s3:\/\/x\/4"}}`, []string{"s3://x/4"}},
		"no location":            {`{"text":"mentions s3 and a location"}`, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			seen, bifrostErr := collectLocations(tc.body, true)
			require.Nil(t, bifrostErr, "%+v", bifrostErr)
			assert.Equal(t, tc.want, seen)
		})
	}
}

// A location member of the wrong shape, or a body that is not JSON, cannot be checked: the
// provider would read something the check never saw, so it is refused with a 403.
func TestCheckJSONStorageLocationsRefusesWhatItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"truncated JSON":           `{"s3Location":{"uri":"s3://x/1"`,
		"location is a string":     `{"s3Location":"s3://x/1"}`,
		"location has no uri":      `{"s3Location":{"bucketOwner":"1"}}`,
		"uri is not a string":      `{"s3Location":{"uri":["s3://x/1"]}}`,
		"string member not string": `{"s3Uri":{"uri":"s3://x/1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, bifrostErr := collectLocations(body, true)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode)
			assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
			assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")
		})
	}
}

// A caller-written body must be valid JSON even when it spells no field name: the provider would
// decode what the check could not, so it is refused. A body Bifrost encoded itself that spells no
// field name is not parsed. A \u escape can spell a member name, and caller bytes can reach a body
// Bifrost encoded (a json.RawMessage is written as is), so any body that has one is walked.
func TestCheckJSONStorageLocationsSkipsOnlyBodiesThatCannotNameAField(t *testing.T) {
	_, bifrostErr := collectLocations(`{"text":"line\nbreak"`, false)
	assert.Nil(t, bifrostErr, "a body Bifrost encoded that names no field must not be parsed")
	_, bifrostErr = collectLocations(`{"text":"line\nbreak"`, true)
	require.NotNil(t, bifrostErr, "a malformed caller body must be refused even when it names no field")
	assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")
	_, bifrostErr = collectLocations(`{"text":"line\nbreak"}`, true)
	assert.Nil(t, bifrostErr, "a valid caller body naming no field is sent")
	seen, bifrostErr := collectLocations(`{"extra":{"s3Locatio\u006e":{"uri":"s3://x/1"}}}`, false)
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	assert.Equal(t, []string{"s3://x/1"}, seen, "an escaped member name in a Bifrost-encoded body must be walked")
}

// Members a provider passes through as opaque data (a tool's schema or arguments, an inline
// document) are not read for locations, so a property that happens to be named like one is not
// refused. A real location next to them is still checked. "parent.name" matches only inside parent,
// and an array passes its name to its elements.
func TestCheckJSONStorageLocationsSkipsOpaqueMembers(t *testing.T) {
	fields := StorageLocationFields{Strings: []string{"s3Uri"}, Objects: []string{"s3Location"}, Opaque: []string{"inputSchema", "toolUse.input", "content.json"}}
	body := `{"toolConfig":{"tools":[{"toolSpec":{"inputSchema":{"json":{"properties":{"s3Uri":{"type":"string"}}}}}}]},` +
		`"messages":[{"content":[{"toolUse":{"input":{"s3Location":"not a location"}}},{"json":{"s3Uri":7}},` +
		`{"image":{"source":{"s3Location":{"uri":"s3://x/img.png"}}}}]}],"input":{"s3Uri":"s3://x/top"}}`
	var seen []string
	bifrostErr := CheckJSONStorageLocations([]byte(body), fields, true, func(uri string) *schemas.BifrostError {
		seen = append(seen, strings.Clone(uri))
		return nil
	})
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	assert.Equal(t, []string{"s3://x/img.png", "s3://x/top"}, seen, "an input outside toolUse is not opaque")
}

// The walk keeps a bounded stack: a body nested deeper than it reads is refused as uncheckable,
// and opaque members are skipped however deep they nest.
func TestCheckJSONStorageLocationsBoundsDepth(t *testing.T) {
	deep := strings.Repeat(`{"a":`, maxStorageWalkDepth+1) + `{"s3Uri":"s3://x/1"}` + strings.Repeat("}", maxStorageWalkDepth+1)
	_, bifrostErr := collectLocations(deep, true)
	require.NotNil(t, bifrostErr)
	assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")

	fields := StorageLocationFields{Strings: []string{"s3Uri"}, Opaque: []string{"inputSchema"}}
	opaque := `{"inputSchema":` + strings.Repeat(`[`, maxStorageWalkDepth-1) + strings.Repeat(`]`, maxStorageWalkDepth-1) + `,"s3Uri":"s3://x/2"}`
	var seen []string
	bifrostErr = CheckJSONStorageLocations([]byte(opaque), fields, true, func(uri string) *schemas.BifrostError {
		seen = append(seen, strings.Clone(uri))
		return nil
	})
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	assert.Equal(t, []string{"s3://x/2"}, seen)
}

// Depth is bounded before the body is validated, since validation recurses once per container:
// a caller body nested past the limit is refused whether or not it names a field, opaque members
// included. A body Bifrost encoded that cannot name a field is still skipped without parsing.
func TestCheckJSONStorageLocationsRefusesDeepBodiesBeforeValidating(t *testing.T) {
	fields := StorageLocationFields{Strings: []string{"s3Uri"}, Opaque: []string{"inputSchema"}}
	nest := func(inner string) []byte {
		return []byte(strings.Repeat("[", 100000) + inner + strings.Repeat("]", 100000))
	}
	noop := func(string) *schemas.BifrostError { return nil }
	for name, body := range map[string][]byte{
		"no field":       nest(`1`),
		"field inside":   nest(`{"s3Uri":"s3://x/1"}`),
		"inside opaque":  []byte(`{"inputSchema":` + string(nest(`1`)) + `}`),
		"strings unseen": nest(`"]]]]"`),
	} {
		bifrostErr := CheckJSONStorageLocations(body, fields, true, noop)
		require.NotNil(t, bifrostErr, name)
		assert.Contains(t, bifrostErr.Error.Message, "nests deeper", name)
	}
	assert.Nil(t, CheckJSONStorageLocations(nest(`1`), fields, false, noop))
	assert.NotNil(t, CheckJSONStorageLocations(nest(`{"s3Uri":"s3://x/1"}`), fields, false, noop))
	exact := strings.Repeat("[", maxStorageWalkDepth) + strings.Repeat("]", maxStorageWalkDepth)
	assert.Nil(t, CheckJSONStorageLocations([]byte(exact), fields, true, noop))
}

// A caller body must be JSON to be forwarded, so an empty one is refused like whitespace; a body
// Bifrost encodes is never empty, and an empty one names nothing.
func TestCheckJSONStorageLocationsRefusesAnEmptyCallerBody(t *testing.T) {
	noop := func(string) *schemas.BifrostError { return nil }
	for _, body := range [][]byte{nil, {}, []byte("  ")} {
		assert.NotNil(t, CheckJSONStorageLocations(body, testStorageFields, true, noop), "%q", body)
	}
	assert.Nil(t, CheckJSONStorageLocations(nil, testStorageFields, false, noop))
}

// Member names fold ASCII case only, in the pre-scan and the walk alike: a name that matches only
// under Unicode folding (U+017F LATIN SMALL LETTER LONG S for "s") is neither, so the two halves
// never disagree on what a location member is.
func TestCheckJSONStorageLocationsFoldsASCIIOnly(t *testing.T) {
	seen, bifrostErr := collectLocations(`{"s3Uri":"s3://ok/1","ſ3Uri":"s3://x/2","ſ3uri":"s3://x/3"}`, true)
	require.Nil(t, bifrostErr)
	assert.Equal(t, []string{"s3://ok/1"}, seen)
	seen, bifrostErr = collectLocations("{\"s3Uri\":\"s3://ok/1\",\"ſ3Uri\":\"s3://x/2\"}", false)
	require.Nil(t, bifrostErr)
	assert.Equal(t, []string{"s3://ok/1"}, seen)
}

// The refusal for a location no key allows names it, the bucket and both remedies, and does not
// claim every key was tried: a pinned request is checked on its one key.
func TestStorageLocationNotAllowedErrorWording(t *testing.T) {
	bifrostErr := StorageLocationNotAllowedError("s3://b/k", "b", "batch_s3_config.buckets", "batch_s3_config.allow_any_bucket")
	assert.NotContains(t, bifrostErr.Error.Message, "any key")
	assert.Contains(t, bifrostErr.Error.Message, `"s3://b/k"`)
}

// The first refusal from check stops the walk and is returned as is.
func TestCheckJSONStorageLocationsReturnsTheFirstRefusal(t *testing.T) {
	calls := 0
	bifrostErr := CheckJSONStorageLocations([]byte(`[{"s3Uri":"s3://a/1"},{"s3Uri":"s3://b/2"},{"s3Uri":"s3://c/3"}]`), testStorageFields, false, func(uri string) *schemas.BifrostError {
		calls++
		if uri == "s3://b/2" {
			return StorageLocationNotAllowedError(uri, "b", "batch_s3_config.buckets", "batch_s3_config.allow_any_bucket")
		}
		return nil
	})
	require.NotNil(t, bifrostErr)
	assert.Equal(t, 2, calls)
	assert.Contains(t, bifrostErr.Error.Message, `"b"`)
	assert.Contains(t, bifrostErr.Error.Message, "batch_s3_config.buckets")
	assert.Contains(t, bifrostErr.Error.Message, "batch_s3_config.allow_any_bucket")
}

// containsFold matches ASCII case-insensitively, with and without a caseless anchor byte.
func TestContainsFold(t *testing.T) {
	assert.True(t, containsFold([]byte(`xx"S3LoCaTiOn"`), "s3Location"))
	assert.True(t, containsFold([]byte(`s3uri`), "s3Uri"))
	assert.False(t, containsFold([]byte(`s3Locatio`), "s3Location"))
	assert.False(t, containsFold([]byte(`3Location`), "s3Location"))
	assert.True(t, containsFold([]byte(`a FILEURI b`), "fileUri"))
	assert.False(t, containsFold([]byte(`fileUr`), "fileUri"))
}

// CheckJSONStrings hands every string value to check with the member that holds it: array
// elements keep their array's member, the root string has none, escapes are decoded, and member
// names and non-string values are not passed. The first refusal stops the walk.
func TestCheckJSONStringsVisitsEveryStringValue(t *testing.T) {
	var seen []string
	collect := func(member, value string) *schemas.BifrostError {
		seen = append(seen, member+"="+strings.Clone(value))
		return nil
	}
	body := `{"a":"x","b":[["y",1,{"c":"gs:\/\/z"}]],"d":{"e":true,"f":null}}`
	require.Nil(t, CheckJSONStrings([]byte(body), collect))
	assert.Equal(t, []string{"a=x", "b=y", "c=gs://z"}, seen)

	seen = nil
	require.Nil(t, CheckJSONStrings([]byte(` "gs://root" `), collect))
	assert.Equal(t, []string{"=gs://root"}, seen)

	refusal := storageLocationRefusal("stop")
	calls := 0
	got := CheckJSONStrings([]byte(`["a","b","c"]`), func(string, string) *schemas.BifrostError {
		calls++
		return refusal
	})
	assert.Same(t, refusal, got)
	assert.Equal(t, 1, calls)
}

// A body CheckJSONStrings cannot read is refused before check runs: nesting past
// maxStorageWalkDepth (refused at the same limit CheckJSONStorageLocations uses, however long the
// body), and anything that is not one JSON value: a byte order mark, binary, leading text.
func TestCheckJSONStringsRefusesWhatItCannotRead(t *testing.T) {
	never := func(member, value string) *schemas.BifrostError {
		t.Fatalf("check ran for %s=%s", member, value)
		return nil
	}
	nest := func(depth int) string {
		return `{"a":"gs://ok/x","b":` + strings.Repeat("[", depth) + `"gs://other/x"` + strings.Repeat("]", depth) + `}`
	}
	for name, body := range map[string]string{
		"one past the limit": nest(maxStorageWalkDepth),
		"far past the limit": nest(40000),
		"byte order mark":    "\xef\xbb\xbf" + `{"fileUri":"gs://other/x"}`,
		"binary":             "\x00\x01gs://other/x\xff",
		"leading text":       `x{"fileUri":"gs://other/x"}`,
		"two values":         `{} {"fileUri":"gs://other/x"}`,
		"empty":              ``,
	} {
		bifrostErr := CheckJSONStrings([]byte(body), never)
		require.NotNil(t, bifrostErr, name)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode, name)
		assert.Contains(t, bifrostErr.Error.Message, "cannot be checked", name)
	}
	var seen int
	require.Nil(t, CheckJSONStrings([]byte(nest(maxStorageWalkDepth-1)), func(string, string) *schemas.BifrostError {
		seen++
		return nil
	}))
	assert.Equal(t, 2, seen, "a body at the limit is walked to its deepest string")
}

// BenchmarkCheckJSONStrings walks a flat body, a nested one at the depth limit, and refuses a deep
// one (about 80 KB of brackets) after the stackless depth scan. Time grows with the body, not with
// its depth times its size, and none of them allocates.
func BenchmarkCheckJSONStrings(b *testing.B) {
	flat := []byte(`{"contents":[` + strings.Repeat(`{"text":"some words here"},`, 400) + `{"fileUri":"gs://x/1"}]}`)
	atLimit := []byte(strings.Repeat(`[`, maxStorageWalkDepth) + strings.Repeat(`"some words here",`, 400) + `"gs://x/1"` + strings.Repeat(`]`, maxStorageWalkDepth))
	deep := []byte(`{"a":"gs://ok/x","b":` + strings.Repeat(`[`, 40000) + strings.Repeat(`]`, 40000) + `}`)
	check := func(string, string) *schemas.BifrostError { return nil }
	for _, tc := range []struct {
		name string
		body []byte
	}{{"flat", flat}, {"at the depth limit", atLimit}, {"deep 80KB refused", deep}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			for b.Loop() {
				_ = CheckJSONStrings(tc.body, check)
			}
		})
	}
}

// BenchmarkCheckJSONStorageLocations walks a flat body and a nested one of about the same size.
// Work grows with the body, not with its depth times its size. The "no location" cases are a body
// that names no location field: one Bifrost encoded (skipped after the name scan) and one the
// caller wrote (validated, not walked). Neither may allocate.
func BenchmarkCheckJSONStorageLocations(b *testing.B) {
	plain := []byte(`{"messages":[` + strings.Repeat(`{"text":"some words here"},`, 400) + `{"text":"end"}]}`)
	flat := []byte(`{"messages":[` + strings.Repeat(`{"text":"some words here"},`, 400) + `{"s3Location":{"uri":"s3://x/1"}}]}`)
	nested := []byte(strings.Repeat(`{"a":[`, 30) + `{"s3Location":{"uri":"s3://x/1"}}` + strings.Repeat(`,{"text":"some words here"}`, 340) + strings.Repeat(`]}`, 30))
	check := func(string) *schemas.BifrostError { return nil }
	for _, tc := range []struct {
		name          string
		body          []byte
		callerWritten bool
	}{
		{"no location encoded", plain, false},
		{"no location caller", plain, true},
		{"flat", flat, true},
		{"nested", nested, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			for b.Loop() {
				_ = CheckJSONStorageLocations(tc.body, testStorageFields, tc.callerWritten, check)
			}
		})
	}
}

// TestMayNameStorageLocation pins what a storage hook reads after its equal-settings check: a chat
// or Responses request that cannot spell a scheme names no location, one that can may, any other
// request may, and large-payload mode always may because the typed request is empty.
func TestMayNameStorageLocation(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	large := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	large.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	chat := func(text string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{
			Input: []schemas.ChatMessage{{Content: &schemas.ChatMessageContent{ContentStr: new(text)}}}}}
	}
	responses := func(text string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{
			Input: []schemas.ResponsesMessage{{Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}}}}
	}
	for name, tc := range map[string]struct {
		ctx  *schemas.BifrostContext
		req  *schemas.BifrostRequest
		want bool
	}{
		"plain chat":                {ctx, chat("hello"), false},
		"chat naming a location":    {ctx, chat("gs://bucket/a.png"), true},
		"plain responses":           {ctx, responses("hello"), false},
		"responses naming one":      {ctx, responses("s3://bucket/a.png"), true},
		"other request":             {ctx, &schemas.BifrostRequest{EmbeddingRequest: &schemas.BifrostEmbeddingRequest{}}, true},
		"large payload, empty chat": {large, &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{}}, true},
		"large payload, plain chat": {large, chat("hello"), true},
	} {
		if got := MayNameStorageLocation(tc.ctx, tc.req); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
