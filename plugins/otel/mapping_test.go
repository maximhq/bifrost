package otel

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"

	"github.com/bytedance/sonic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/tracing"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// contentAttrKeysWant is the set of content-bearing attribute keys the OTEL exporter must
// strip when content logging is disabled. The exporter delegates to schemas.IsContentAttribute
// so there is no local list to drift; this fixture asserts the classification the exporter
// depends on, including the keys a hand-maintained mirror previously missed
// (prompt, instructions, reasoning).
var contentAttrKeysWant = []string{
	schemas.AttrInputText,
	schemas.AttrInputMessages,
	schemas.AttrInputSpeech,
	schemas.AttrInputEmbedding,
	schemas.AttrOutputMessages,
	schemas.AttrPrompt,
	schemas.AttrInstructions,
	schemas.AttrRespReasoningText,
	schemas.AttrTools, schemas.AttrRespTools,
	schemas.AttrToolName, schemas.AttrToolCallID,
	schemas.AttrToolCallArguments, schemas.AttrToolCallResult, schemas.AttrToolType,
	schemas.AttrToolChoiceType, schemas.AttrToolChoiceName,
	schemas.AttrRespToolChoiceType, schemas.AttrRespToolChoiceName,
}

// TestIsContentAttributeCoversCanonicalSet is the A5 drift guard: every content key must be
// classified as content (and thus stripped) on export, and representative metadata keys must
// not be. The exporter shares core's classifier, so a new content attribute in core is stripped
// by OTEL automatically; this test pins the keys that must never regress to metadata.
func TestIsContentAttributeCoversCanonicalSet(t *testing.T) {
	for _, key := range contentAttrKeysWant {
		if !schemas.IsContentAttribute(key) {
			t.Errorf("IsContentAttribute(%q) = false, want true — content key not stripped on export", key)
		}
	}

	// Metadata must survive.
	for _, key := range []string{schemas.AttrRequestModel, schemas.AttrProviderName, schemas.AttrTotalTokens} {
		if schemas.IsContentAttribute(key) {
			t.Errorf("IsContentAttribute(%q) = true, want false — metadata must not be stripped as content", key)
		}
	}
}

// TestConvertAttributesStripsContentAllSpans verifies the A path: when disableContentLogging is
// true, convertAttributesToKeyValues drops every content-bearing attribute while retaining
// metadata. This is the all-spans strip (converter_test.go covers only the root-only variant).
func TestConvertAttributesStripsContentAllSpans(t *testing.T) {
	attrs := map[string]any{
		schemas.AttrInputMessages:     `[{"role":"user","content":"secret"}]`,
		schemas.AttrOutputMessages:    `[{"role":"assistant","content":"secret"}]`,
		schemas.AttrInputText:         "secret prompt",
		schemas.AttrToolCallArguments: `{"q":"secret"}`,
		schemas.AttrRequestModel:      "gpt-4o-mini",
		schemas.AttrProviderName:      "openai",
		schemas.AttrTotalTokens:       int64(42),
	}

	// Content logging enabled: everything is present.
	kept := kvMap(convertAttributesToKeyValues(attrs, false))
	for k := range attrs {
		if _, ok := kept[k]; !ok {
			t.Errorf("with content enabled, attribute %q was dropped", k)
		}
	}

	// Content logging disabled: content + tool content gone, metadata retained.
	stripped := kvMap(convertAttributesToKeyValues(attrs, true))
	for _, gone := range []string{schemas.AttrInputMessages, schemas.AttrOutputMessages, schemas.AttrInputText, schemas.AttrToolCallArguments} {
		if _, ok := stripped[gone]; ok {
			t.Errorf("content attribute %q survived disableContentLogging", gone)
		}
	}
	for _, keep := range []string{schemas.AttrRequestModel, schemas.AttrProviderName, schemas.AttrTotalTokens} {
		if _, ok := stripped[keep]; !ok {
			t.Errorf("metadata attribute %q was dropped by disableContentLogging", keep)
		}
	}
}

// TestAnyToKeyValueFidelity is the B (value/type fidelity) golden: every Go type branch in
// anyToKeyValue must land in the correct OTEL AnyValue variant with the correct value. This is
// the connector's most bug-prone surface and was previously untested.
func TestAnyToKeyValueFidelity(t *testing.T) {
	t.Run("scalars", func(t *testing.T) {
		if got := anyToKeyValue("s", "hello").Value.GetStringValue(); got != "hello" {
			t.Errorf("string: got %q", got)
		}
		// Integer widths all collapse to IntValue.
		for _, tc := range []struct {
			name string
			in   any
		}{
			{"int", int(7)}, {"int32", int32(7)}, {"int64", int64(7)},
			{"uint", uint(7)}, {"uint32", uint32(7)}, {"uint64", uint64(7)},
		} {
			kv := anyToKeyValue(tc.name, tc.in)
			if _, ok := kv.Value.GetValue().(*IntValue); !ok {
				t.Errorf("%s: variant = %T, want *IntValue", tc.name, kv.Value.GetValue())
			}
			if got := kv.Value.GetIntValue(); got != 7 {
				t.Errorf("%s: got %d, want 7", tc.name, got)
			}
		}
		for _, tc := range []struct {
			name string
			in   any
		}{{"float32", float32(1.5)}, {"float64", float64(1.5)}} {
			kv := anyToKeyValue(tc.name, tc.in)
			if _, ok := kv.Value.GetValue().(*DoubleValue); !ok {
				t.Errorf("%s: variant = %T, want *DoubleValue", tc.name, kv.Value.GetValue())
			}
			if got := kv.Value.GetDoubleValue(); got != 1.5 {
				t.Errorf("%s: got %v, want 1.5", tc.name, got)
			}
		}
		if kv := anyToKeyValue("b", true); kv.Value.GetBoolValue() != true {
			t.Errorf("bool: got %v", kv.Value.GetBoolValue())
		}
	})

	t.Run("slices", func(t *testing.T) {
		kv := anyToKeyValue("ss", []string{"a", "b"})
		arr := kv.Value.GetArrayValue()
		if arr == nil || len(arr.Values) != 2 || arr.Values[0].GetStringValue() != "a" {
			t.Errorf("[]string: got %#v", arr)
		}

		kvi := anyToKeyValue("ii", []int{1, 2, 3})
		if arr := kvi.Value.GetArrayValue(); arr == nil || len(arr.Values) != 3 || arr.Values[2].GetIntValue() != 3 {
			t.Errorf("[]int: got %#v", arr)
		}

		kvi64 := anyToKeyValue("i64", []int64{9})
		if arr := kvi64.Value.GetArrayValue(); arr == nil || arr.Values[0].GetIntValue() != 9 {
			t.Errorf("[]int64: got %#v", kvi64.Value.GetArrayValue())
		}

		kvf := anyToKeyValue("ff", []float64{2.5})
		if arr := kvf.Value.GetArrayValue(); arr == nil || arr.Values[0].GetDoubleValue() != 2.5 {
			t.Errorf("[]float64: got %#v", kvf.Value.GetArrayValue())
		}

		// []any with mixed element types, each converted by the recursive path.
		kva := anyToKeyValue("mixed", []any{"x", int64(1), true})
		arr = kva.Value.GetArrayValue()
		if arr == nil || len(arr.Values) != 3 {
			t.Fatalf("[]any: got %#v", arr)
		}
		if arr.Values[0].GetStringValue() != "x" || arr.Values[1].GetIntValue() != 1 || arr.Values[2].GetBoolValue() != true {
			t.Errorf("[]any values mismatched: %#v", arr.Values)
		}
	})

	t.Run("map", func(t *testing.T) {
		kv := anyToKeyValue("m", map[string]any{"model": "gpt-4o", "n": int64(2)})
		list := kv.Value.GetKvlistValue()
		if list == nil || len(list.Values) != 2 {
			t.Fatalf("map: got %#v", list)
		}
		got := kvMap(list.Values)
		if got["model"].GetStringValue() != "gpt-4o" || got["n"].GetIntValue() != 2 {
			t.Errorf("map values mismatched: %#v", list.Values)
		}
	})

	t.Run("struct fallback", func(t *testing.T) {
		// An unrecognized type is marshalled then re-decoded into a generic value: a struct
		// becomes a kvlist keyed by its JSON field names.
		type payload struct {
			Model string `json:"model"`
			N     int    `json:"n"`
		}
		kv := anyToKeyValue("p", payload{Model: "claude", N: 3})
		list := kv.Value.GetKvlistValue()
		if list == nil {
			t.Fatalf("struct fallback: expected kvlist, got %#v", kv.Value.GetValue())
		}
		got := kvMap(list.Values)
		if got["model"].GetStringValue() != "claude" {
			t.Errorf("struct fallback model = %q, want claude", got["model"].GetStringValue())
		}
		// JSON numbers decode as float64, so N lands in DoubleValue.
		if got["n"].GetDoubleValue() != 3 {
			t.Errorf("struct fallback n = %v, want 3", got["n"].GetDoubleValue())
		}
	})
}

// TestConvertAttributesEdgeCases is the E (nil/edge safety) path: nil map, empty string, and
// empty slices must all yield no attribute rather than a zero-value or a panic.
func TestConvertAttributesEdgeCases(t *testing.T) {
	if got := convertAttributesToKeyValues(nil, false); got != nil {
		t.Errorf("nil attrs: got %#v, want nil", got)
	}

	// nil interface value and empty string both drop.
	if kv := anyToKeyValue("nilval", nil); kv != nil {
		t.Errorf("nil value: got %#v, want nil", kv)
	}
	if kv := anyToKeyValue("empty", ""); kv != nil {
		t.Errorf("empty string: got %#v, want nil (empty strings are dropped)", kv)
	}

	// Empty slices contribute no attribute.
	for name, v := range map[string]any{
		"[]string":  []string{},
		"[]int":     []int{},
		"[]int64":   []int64{},
		"[]float64": []float64{},
		"[]any":     []any{},
	} {
		if kv := anyToKeyValue(name, v); kv != nil {
			t.Errorf("%s empty: got %#v, want nil", name, kv)
		}
	}

	// A map with only-droppable values still emits the outer key (an empty kvlist), but the
	// whole-map empty case drops.
	if kv := anyToKeyValue("emptymap", map[string]any{}); kv != nil {
		t.Errorf("empty map: got %#v, want nil", kv)
	}
}

// TestConvertTraceRequestHeaderFiltering is the C path: only allow-listed request headers are
// emitted, prefixed http.request.header.*, and only on the root span — never on children.
func TestConvertTraceRequestHeaderFiltering(t *testing.T) {
	p := &OtelPlugin{pluginSpanFilter: &PluginSpanFilter{}}

	root := makeSpan("aaaa", "", "request", schemas.SpanKindInternal)
	child := makeSpan("bbbb", "aaaa", "chat", schemas.SpanKindLLMCall)
	trace := &schemas.Trace{
		TraceID:  "00000000000000000000000000000042",
		RootSpan: root,
		Spans:    []*schemas.Span{root, child},
		RequestHeaders: map[string]string{
			"x-tenant-id":   "acme",
			"authorization": "Bearer secret",
		},
	}

	rs := p.convertTraceToResourceSpan("svc", trace, convertOptions{requestHeaders: []string{"x-tenant-id"}})
	spans := rs.ScopeSpans[0].Spans

	rootOut := findRoot(spans)
	if got := attrString(rootOut, "http.request.header.x-tenant-id"); got != "acme" {
		t.Errorf("root allow-listed header = %q, want acme", got)
	}
	if got := attrString(rootOut, "http.request.header.authorization"); got != "" {
		t.Errorf("non-allow-listed header leaked to root: %q", got)
	}

	// Headers are a root-span-only concern; children must carry none.
	for _, s := range spans {
		if s == rootOut {
			continue
		}
		if got := attrString(s, "http.request.header.x-tenant-id"); got != "" {
			t.Errorf("child span %q carried a request header: %q", s.Name, got)
		}
	}
}

// TestConvertSpanKindExhaustive is the D drift guard: every schemas.SpanKind* value (except the
// deliberately-unspecified zero value) must map to a concrete, non-UNSPECIFIED OTEL kind. A new
// SpanKind added to core without a case in convertSpanKind falls through to UNSPECIFIED and is
// caught here (this is how SpanKindMCPClient's missing mapping was found).
func TestConvertSpanKindExhaustive(t *testing.T) {
	allKinds := []schemas.SpanKind{
		schemas.SpanKindLLMCall, schemas.SpanKindPlugin, schemas.SpanKindMCPTool,
		schemas.SpanKindMCPClient, schemas.SpanKindRetry, schemas.SpanKindFallback,
		schemas.SpanKindHTTPRequest, schemas.SpanKindEmbedding, schemas.SpanKindSpeech,
		schemas.SpanKindTranscription, schemas.SpanKindInternal,
	}
	for _, k := range allKinds {
		if got := convertSpanKind(k); got == tracepb.Span_SPAN_KIND_UNSPECIFIED {
			t.Errorf("convertSpanKind(%q) = UNSPECIFIED — add an explicit case in converter.go", k)
		}
	}
	// The zero value is intentionally unspecified.
	if got := convertSpanKind(schemas.SpanKindUnspecified); got != tracepb.Span_SPAN_KIND_UNSPECIFIED {
		t.Errorf("convertSpanKind(unspecified) = %v, want UNSPECIFIED", got)
	}
	// A few representative mappings pinned so a wrong reassignment is caught.
	if convertSpanKind(schemas.SpanKindLLMCall) != tracepb.Span_SPAN_KIND_CLIENT {
		t.Error("llm.call must map to CLIENT")
	}
	if convertSpanKind(schemas.SpanKindHTTPRequest) != tracepb.Span_SPAN_KIND_SERVER {
		t.Error("http.request must map to SERVER")
	}
	if convertSpanKind(schemas.SpanKindPlugin) != tracepb.Span_SPAN_KIND_INTERNAL {
		t.Error("plugin must map to INTERNAL")
	}
}

// TestConvertSpanStatus asserts the status-code mapping and that the error message is carried
// only on the error status.
func TestConvertSpanStatus(t *testing.T) {
	if s := convertSpanStatus(schemas.SpanStatusOk, "ignored"); s.Code != tracepb.Status_STATUS_CODE_OK {
		t.Errorf("ok: code = %v", s.Code)
	}
	errStatus := convertSpanStatus(schemas.SpanStatusError, "boom")
	if errStatus.Code != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("error: code = %v", errStatus.Code)
	}
	if errStatus.Message != "boom" {
		t.Errorf("error: message = %q, want boom", errStatus.Message)
	}
	if s := convertSpanStatus(schemas.SpanStatus(""), "x"); s.Code != tracepb.Status_STATUS_CODE_UNSET {
		t.Errorf("unset: code = %v", s.Code)
	}
}

// TestConvertSpanEventsStripContent asserts events convert with their attributes and that the
// content filter applies inside event attributes too, not just span attributes.
func TestConvertSpanEventsStripContent(t *testing.T) {
	ts := time.Unix(1700000000, 0).UTC()
	events := []schemas.SpanEvent{{
		Name:      "gen_ai.content.completion",
		Timestamp: ts,
		Attributes: map[string]any{
			schemas.AttrOutputMessages: "secret completion",
			schemas.AttrRequestModel:   "gpt-4o-mini",
		},
	}}

	if got := convertSpanEvents(nil, false); got != nil {
		t.Errorf("nil events: got %#v, want nil", got)
	}

	kept := convertSpanEvents(events, false)
	if len(kept) != 1 || kept[0].Name != "gen_ai.content.completion" {
		t.Fatalf("events not converted: %#v", kept)
	}
	if uint64(ts.UnixNano()) != kept[0].TimeUnixNano {
		t.Errorf("event timestamp = %d, want %d", kept[0].TimeUnixNano, uint64(ts.UnixNano()))
	}
	keptAttrs := kvMap(kept[0].Attributes)
	if _, ok := keptAttrs[schemas.AttrOutputMessages]; !ok {
		t.Error("with content enabled, event output content should be present")
	}

	stripped := convertSpanEvents(events, true)
	strippedAttrs := kvMap(stripped[0].Attributes)
	if _, ok := strippedAttrs[schemas.AttrOutputMessages]; ok {
		t.Error("event content attribute survived disableContentLogging")
	}
	if _, ok := strippedAttrs[schemas.AttrRequestModel]; !ok {
		t.Error("event metadata attribute was dropped by disableContentLogging")
	}
}

// TestConvertTraceContentFidelity is the OTEL analog of the Kafka/PubSub harness
// assertPayloadComplete: it builds a realistic root + llm.call trace carrying the same
// gen_ai.* attributes the framework's llmspan producer emits (provider/model, JSON-string
// input/output messages, []string finish reasons, int token counts) and asserts the *actual
// values* survive conversion onto the correct (llm.call) exported span — not just that the keys
// exist. This is the content-present counterpart to TestConvertAttributesStripsContentAllSpans.
func TestConvertTraceContentFidelity(t *testing.T) {
	p := &OtelPlugin{pluginSpanFilter: &PluginSpanFilter{}}

	root := makeSpan("aaaa", "", "request", schemas.SpanKindInternal)
	child := makeSpan("bbbb", "aaaa", "chat", schemas.SpanKindLLMCall)
	// Mirror the shapes framework/tracing/llmspan.go actually stores: messages are JSON
	// strings (MarshalString), finish reasons are []string, token counts are ints.
	child.Attributes = map[string]any{
		schemas.AttrProviderName:   "openai",
		schemas.AttrRequestModel:   "gpt-4o-mini",
		schemas.AttrResponseModel:  "gpt-4o-mini-2024-07-18",
		schemas.AttrInputMessages:  `[{"role":"user","content":"hello world"}]`,
		schemas.AttrOutputMessages: `[{"role":"assistant","content":"hello world"}]`,
		schemas.AttrFinishReasons:  []string{"stop"},
		schemas.AttrInputTokens:    2,
		schemas.AttrOutputTokens:   2,
		schemas.AttrTotalTokens:    4,
	}
	trace := &schemas.Trace{
		TraceID:  "00000000000000000000000000000077",
		RootSpan: root,
		Spans:    []*schemas.Span{root, child},
	}

	// Content logging enabled (disableContentLogging=false, disableRootSpanContent=false).
	rs := p.convertTraceToResourceSpan("svc", trace, convertOptions{})

	// Find the fixture's llm.call span by its span ID, not by kind/position — other span
	// kinds (MCP tool/client, embedding, speech, transcription) also map to CLIENT, so a
	// kind-based scan would drift onto the wrong span if the fixture ever grew one.
	var llm *Span
	for _, s := range rs.ScopeSpans[0].Spans {
		if bytes.Equal(s.SpanId, hexToBytes("bbbb", 8)) {
			llm = s
			break
		}
	}
	if llm == nil {
		t.Fatal("no llm.call span found in exported trace")
	}
	attrs := kvMap(llm.Attributes)

	// Scalar metadata: exact string values.
	if got := attrs[schemas.AttrProviderName].GetStringValue(); got != "openai" {
		t.Errorf("provider = %q, want openai", got)
	}
	if got := attrs[schemas.AttrRequestModel].GetStringValue(); got != "gpt-4o-mini" {
		t.Errorf("request model = %q, want gpt-4o-mini", got)
	}
	if got := attrs[schemas.AttrResponseModel].GetStringValue(); got != "gpt-4o-mini-2024-07-18" {
		t.Errorf("response model = %q, want gpt-4o-mini-2024-07-18", got)
	}

	// Message content: the actual "hello world" text must be present in the JSON string.
	if in := attrs[schemas.AttrInputMessages].GetStringValue(); !strings.Contains(in, "hello world") {
		t.Errorf("input messages = %q, want to contain %q", in, "hello world")
	}
	if out := attrs[schemas.AttrOutputMessages].GetStringValue(); !strings.Contains(out, "hello world") {
		t.Errorf("output messages = %q, want to contain %q", out, "hello world")
	}

	// Finish reasons: []string -> ArrayValue of strings.
	if fr := attrs[schemas.AttrFinishReasons].GetArrayValue(); fr == nil || len(fr.Values) != 1 || fr.Values[0].GetStringValue() != "stop" {
		t.Errorf("finish reasons = %#v, want [\"stop\"]", attrs[schemas.AttrFinishReasons].GetArrayValue())
	}

	// Token counts: int -> IntValue, exact values.
	if got := attrs[schemas.AttrInputTokens].GetIntValue(); got != 2 {
		t.Errorf("input tokens = %d, want 2", got)
	}
	if got := attrs[schemas.AttrOutputTokens].GetIntValue(); got != 2 {
		t.Errorf("output tokens = %d, want 2", got)
	}
	if got := attrs[schemas.AttrTotalTokens].GetIntValue(); got != 4 {
		t.Errorf("total tokens = %d, want 4", got)
	}
}

// kvMap indexes a KeyValue slice by key for convenient assertions.
func kvMap(kvs []*KeyValue) map[string]*AnyValue {
	m := make(map[string]*AnyValue, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return m
}

// TestKVMapKeysUnique is a sanity check that convertAttributesToKeyValues does not emit duplicate
// keys for a plain metadata map (kvMap would otherwise silently collapse them in the assertions
// above), keeping the map-based assertions honest.
func TestKVMapKeysUnique(t *testing.T) {
	attrs := map[string]any{schemas.AttrRequestModel: "m", schemas.AttrProviderName: "p"}
	kvs := convertAttributesToKeyValues(attrs, false)
	if len(kvs) != len(kvMap(kvs)) {
		t.Errorf("duplicate keys emitted: %d kvs collapsed to %d unique", len(kvs), len(kvMap(kvs)))
	}
}

// TestExportNoContentLeakWithSharedFixture asserts the serialized ResourceSpan
// carries no content when content logging is disabled. Unlike
// TestConvertAttributesStripsContentAllSpans, which checks one attribute map,
// this covers the whole export against the fixture every connector shares.
func TestExportNoContentLeakWithSharedFixture(t *testing.T) {
	trace := schemas.NewExportFixtureTrace(schemas.ExportFixtureOptions{})
	p := &OtelPlugin{}

	resourceSpan := p.convertTraceToResourceSpan("svc", trace, convertOptions{disableContentLogging: true})
	payload, err := sonic.Marshal(resourceSpan)
	if err != nil {
		t.Fatalf("marshal ResourceSpan: %v", err)
	}
	for _, problem := range schemas.AssertNoContentLeak(payload) {
		t.Error(problem)
	}
}

// TestExportContentPresentWhenEnabled is the negative control: without it the
// test above could pass on an empty payload.
func TestExportContentPresentWhenEnabled(t *testing.T) {
	trace := schemas.NewExportFixtureTrace(schemas.ExportFixtureOptions{})
	p := &OtelPlugin{}

	resourceSpan := p.convertTraceToResourceSpan("svc", trace, convertOptions{})
	payload, err := sonic.Marshal(resourceSpan)
	if err != nil {
		t.Fatalf("marshal ResourceSpan: %v", err)
	}
	if !strings.Contains(string(payload), schemas.ExportFixtureSecret) {
		t.Error("content sentinel absent with content logging enabled; the leak test proves nothing")
	}
	for _, problem := range schemas.AssertRedactionApplied(payload) {
		t.Error(problem)
	}
}

// TestExportSpanFilterDropsExcludedPlugins asserts no filtered span reaches the
// serialized payload, in either filter mode.
func TestExportSpanFilterDropsExcludedPlugins(t *testing.T) {
	names := []string{"governance", "semanticcache", "logging"}
	trace := schemas.NewExportFixtureTrace(schemas.ExportFixtureOptions{PluginNames: names})

	for _, tc := range []struct {
		name          string
		filter        *schemas.PluginSpanFilter
		dropped, kept []string
	}{
		{
			name:    "exclude one plugin",
			filter:  &schemas.PluginSpanFilter{Mode: schemas.PluginSpanFilterModeExclude, Plugins: []string{"governance"}},
			dropped: schemas.ExportFixturePluginSpanNames("governance"),
			kept: append(schemas.ExportFixturePluginSpanNames("semanticcache"),
				schemas.ExportFixturePluginSpanNames("logging")...),
		},
		{
			name:   "include one plugin",
			filter: &schemas.PluginSpanFilter{Mode: schemas.PluginSpanFilterModeInclude, Plugins: []string{"logging"}},
			dropped: append(schemas.ExportFixturePluginSpanNames("governance"),
				schemas.ExportFixturePluginSpanNames("semanticcache")...),
			kept: schemas.ExportFixturePluginSpanNames("logging"),
		},
		{
			name:   "exclude all plugins",
			filter: &schemas.PluginSpanFilter{Mode: schemas.PluginSpanFilterModeExclude, Plugins: names},
			dropped: append(append(schemas.ExportFixturePluginSpanNames("governance"),
				schemas.ExportFixturePluginSpanNames("semanticcache")...),
				schemas.ExportFixturePluginSpanNames("logging")...),
			kept: []string{"chat gpt-4o"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &OtelPlugin{pluginSpanFilter: tc.filter}
			resourceSpan := p.convertTraceToResourceSpan("svc", trace, convertOptions{})
			payload, err := sonic.Marshal(resourceSpan)
			if err != nil {
				t.Fatalf("marshal ResourceSpan: %v", err)
			}
			for _, problem := range schemas.AssertSpanFilterApplied(payload, tc.dropped, tc.kept) {
				t.Error(problem)
			}
		})
	}
}

// TestExportWithholdsOverheadSpans asserts internal phase spans stay out of the
// payload unless the connector opts in via OverheadSpanConsumer.
func TestExportWithholdsOverheadSpans(t *testing.T) {
	trace := schemas.NewExportFixtureTrace(schemas.ExportFixtureOptions{IncludeOverheadSpans: true})
	p := &OtelPlugin{}

	resourceSpan := p.convertTraceToResourceSpan("svc", trace, convertOptions{})
	payload, err := sonic.Marshal(resourceSpan)
	if err != nil {
		t.Fatalf("marshal ResourceSpan: %v", err)
	}
	overhead := []string{"queue-wait", "request-marshal", "response-parse"}
	for _, problem := range schemas.AssertSpanFilterApplied(payload, overhead, []string{"chat gpt-4o"}) {
		t.Error(problem)
	}
}

// TestExportCarriesCostBreakdown holds OTEL to the shared cost contract: the
// exported span must carry every category with the right value, and the sums
// must reconcile.
func TestExportCarriesCostBreakdown(t *testing.T) {
	trace := schemas.NewExportFixtureTrace(schemas.ExportFixtureOptions{})
	p := &OtelPlugin{}
	resourceSpan := p.convertTraceToResourceSpan("svc", trace, convertOptions{})

	// Read the cost attributes off the LLM span specifically. Merging every span
	// would accept cost split across spans, or attached to the wrong one.
	var llmSpanID string
	for _, sp := range trace.Spans {
		if sp.Kind == schemas.SpanKindLLMCall {
			llmSpanID = sp.SpanID
			break
		}
	}
	if llmSpanID == "" {
		t.Fatal("fixture has no LLM span")
	}

	exported := map[string]any{}
	var strays []string
	for _, span := range resourceSpan.ScopeSpans[0].Spans {
		isLLM := string(span.SpanId) == string(hexToBytes(llmSpanID, 8))
		for _, kv := range span.Attributes {
			dv, ok := kv.Value.Value.(*DoubleValue)
			if !ok {
				continue
			}
			if isLLM {
				exported[kv.Key] = dv.DoubleValue
				continue
			}
			if kv.Key == schemas.AttrUsageCost || strings.HasPrefix(kv.Key, "bifrost.cost.") {
				strays = append(strays, fmt.Sprintf("%s on span %q", kv.Key, span.Name))
			}
		}
	}
	for _, stray := range strays {
		t.Errorf("cost attribute on a non-LLM span: %s", stray)
	}
	for _, problem := range schemas.AssertCostBreakdown(schemas.CostAttributeLookup(exported)) {
		t.Error(problem)
	}
}

// A profile that did not opt in cannot emit raw, even when another caused it to be built.
func TestOtelRawPayloadsAreOptIn(t *testing.T) {
	newSpan := func() *schemas.Span {
		return &schemas.Span{
			SpanID: "aaaaaaaaaaaaaaaa", Kind: schemas.SpanKindLLMCall,
			Attributes: map[string]any{schemas.AttrProviderName: "openai"},
			LLM: &schemas.LLMSpanData{
				RawRequest:  `{"prompt":"RAW-REQ-SENTINEL"}`,
				RawResponse: `{"text":"RAW-RESP-SENTINEL"}`,
			},
		}
	}
	raw := []string{schemas.AttrBifrostRawRequest, schemas.AttrBifrostRawResponse}

	for _, tc := range []struct {
		name                      string
		disableContent, exportRaw bool
		want                      bool
	}{
		{"not opted in", false, false, false},
		{"opted in", false, true, true},
		{"content disabled wins", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := kvMap(convertSpanToOTELSpan("t1", newSpan(), tc.disableContent, tc.exportRaw).Attributes)
			for _, k := range raw {
				if _, ok := got[k]; ok != tc.want {
					t.Errorf("%s present = %v, want %v", k, ok, tc.want)
				}
			}
			if _, ok := got[schemas.AttrProviderName]; !ok {
				t.Error("non-raw attributes were dropped")
			}
		})
	}
}

// Raw must never reach span.Attributes — attribute-copying connectors would ship it.
func TestRawPayloadsNeverEnterSpanAttributes(t *testing.T) {
	d := &schemas.LLMSpanData{RawRequest: `{"a":1}`, RawResponse: `{"b":2}`}
	for name, attrs := range map[string]map[string]any{"Attributes": d.Attributes(), "ResponseAttributes": d.ResponseAttributes()} {
		for _, k := range []string{schemas.AttrBifrostRawRequest, schemas.AttrBifrostRawResponse} {
			if _, ok := attrs[k]; ok {
				t.Errorf("%s(): %s leaked into span attributes", name, k)
			}
		}
	}
}

// The demand declaration must respect disable_content_logging, not just the
// emit path: otherwise the tracer builds raw bodies this profile then drops.
// stubOtelClient stands in for a built trace client; only its presence matters.
type stubOtelClient struct{}

// captureOtelClient records what Emit would have shipped.
type captureOtelClient struct{ emitted []*ResourceSpan }

func (c *captureOtelClient) Emit(_ context.Context, rs []*ResourceSpan) error {
	c.emitted = append(c.emitted, rs...)
	return nil
}
func (c *captureOtelClient) Close() error { return nil }

func (stubOtelClient) Emit(context.Context, []*ResourceSpan) error { return nil }
func (stubOtelClient) Close() error                                { return nil }

func TestOtelRawDemandRespectsContentLogging(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		exportRaw, disableContent bool
		want                      bool
	}{
		{"raw on, content on", true, false, true},
		{"raw on, content disabled", true, true, false},
		{"raw off", false, false, false},
		{"both off", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &OtelPlugin{targets: []*otelTarget{{
				client:                stubOtelClient{},
				exportRawPayloads:     tc.exportRaw,
				disableContentLogging: tc.disableContent,
			}}}
			if got := p.ConsumesRawPayloads(); got != tc.want {
				t.Errorf("ConsumesRawPayloads() = %v, want %v", got, tc.want)
			}
		})
	}

	// One profile wanting raw is enough, but only if it also keeps content.
	mixed := &OtelPlugin{targets: []*otelTarget{
		{client: stubOtelClient{}, exportRawPayloads: true, disableContentLogging: true},
		{client: stubOtelClient{}, exportRawPayloads: true, disableContentLogging: false},
	}}
	if !mixed.ConsumesRawPayloads() {
		t.Error("a content-keeping profile wanting raw should demand it")
	}
	allStripped := &OtelPlugin{targets: []*otelTarget{
		{client: stubOtelClient{}, exportRawPayloads: true, disableContentLogging: true},
		{client: stubOtelClient{}, exportRawPayloads: true, disableContentLogging: true},
	}}
	if allStripped.ConsumesRawPayloads() {
		t.Error("every profile strips content; raw must not be built")
	}

	// Metrics-only profiles (traces_enabled false) export no spans.
	metricsOnly := &OtelPlugin{targets: []*otelTarget{
		{client: nil, exportRawPayloads: true, disableContentLogging: false},
	}}
	if metricsOnly.ConsumesRawPayloads() {
		t.Error("metrics-only profile demanded raw payloads it cannot export")
	}
}

// profileForStorage mirrors Profile by hand, so a field added to one and not the
// other is dropped on save — export_raw_payloads regressed this way.
func TestProfileStorageKeepsEveryConfigField(t *testing.T) {
	jsonTags := func(v any) []string {
		rt := reflect.TypeOf(v)
		var out []string
		for i := 0; i < rt.NumField(); i++ {
			tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if tag != "" && tag != "-" {
				out = append(out, tag)
			}
		}
		return out
	}
	stored := map[string]bool{}
	for _, tag := range jsonTags(profileForStorage{}) {
		stored[tag] = true
	}
	for _, tag := range jsonTags(Profile{}) {
		if !stored[tag] {
			t.Errorf("Profile field %q is missing from profileForStorage and will be dropped on save", tag)
		}
	}
}

// Attributes named in excluded_attributes must not reach the collector.
func TestExcludedAttributesAreStripped(t *testing.T) {
	trace := &schemas.Trace{
		TraceID: "t1",
		Spans: []*schemas.Span{{
			SpanID:     "s1",
			Attributes: map[string]any{schemas.AttrTools: "big", schemas.AttrRequestModel: "m"},
		}},
	}
	out := schemas.StripTraceAttributes(trace, []string{schemas.AttrTools})
	if _, ok := out.Spans[0].Attributes[schemas.AttrTools]; ok {
		t.Error("excluded attribute survived")
	}
	if out.Spans[0].Attributes[schemas.AttrRequestModel] != "m" {
		t.Error("unrelated attribute dropped")
	}
	if _, ok := trace.Spans[0].Attributes[schemas.AttrTools]; !ok {
		t.Error("source trace mutated")
	}
}

// The helper test covers the strip; this covers the export path, where the raw
// fields actually become attributes.
func TestExcludedAttributesClearRawPayloads(t *testing.T) {
	newTrace := func() *schemas.Trace {
		return &schemas.Trace{TraceID: "t1", Spans: []*schemas.Span{{
			SpanID:     "s1",
			Attributes: map[string]any{schemas.AttrProviderName: "openai"},
			LLM: &schemas.LLMSpanData{
				RawRequest:  `{"prompt":"RAW-REQ-SENTINEL"}`,
				RawResponse: `{"text":"RAW-RESP-SENTINEL"}`,
			},
		}}}
	}
	for _, tc := range []struct {
		name             string
		deny             []string
		wantReq, wantRsp bool
	}{
		{"no denylist", nil, true, true},
		{"request excluded", []string{schemas.AttrBifrostRawRequest}, false, true},
		{"both excluded", []string{schemas.AttrBifrostRawRequest, schemas.AttrBifrostRawResponse}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stripped := schemas.StripTraceAttributes(newTrace(), tc.deny)
			got := kvMap(convertSpanToOTELSpan("t1", stripped.Spans[0], false, true).Attributes)
			if _, ok := got[schemas.AttrBifrostRawRequest]; ok != tc.wantReq {
				t.Errorf("raw_request exported = %v, want %v", ok, tc.wantReq)
			}
			if _, ok := got[schemas.AttrBifrostRawResponse]; ok != tc.wantRsp {
				t.Errorf("raw_response exported = %v, want %v", ok, tc.wantRsp)
			}
			if _, ok := got[schemas.AttrProviderName]; !ok {
				t.Error("unrelated attributes were dropped")
			}
		})
	}
}

// The trace-level strip cannot reach attributes conversion adds afterwards.
func TestExcludedAttributesDropConverterAddedKeys(t *testing.T) {
	p := &OtelPlugin{}
	trace := &schemas.Trace{
		TraceID:        "t1",
		RequestID:      "req-1",
		Attributes:     map[string]any{schemas.TraceAttrSessionID: "sess-1"},
		RequestHeaders: map[string]string{"Authorization": "Bearer secret"},
	}
	root := &schemas.Span{
		SpanID:     "s1",
		Attributes: map[string]any{schemas.AttrProviderName: "openai"},
	}
	trace.Spans = []*schemas.Span{root}
	trace.RootSpan = root

	rs := p.convertTraceToResourceSpan("svc", trace, convertOptions{requestHeaders: []string{"*"}})
	got := kvMap(rs.ScopeSpans[0].Spans[0].Attributes)
	for _, k := range []string{"session.id", schemas.AttrBifrostRequestID, "http.request.header.Authorization"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("baseline: converter did not add %s; test would prove nothing", k)
		}
	}

	// Through Inject: covers the call site, not just the helper.
	cap := &captureOtelClient{}
	injected := &OtelPlugin{targets: []*otelTarget{{
		serviceName:        "svc",
		client:             cap,
		requestHeaders:     []string{"*"},
		exportTimeout:      5 * time.Second,
		excludedAttributes: []string{"session.id", "http.request.header.Authorization"},
	}}}
	if err := injected.Inject(context.Background(), trace); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	if len(cap.emitted) != 1 {
		t.Fatalf("expected 1 emitted ResourceSpan, got %d", len(cap.emitted))
	}
	got = kvMap(cap.emitted[0].ScopeSpans[0].Spans[0].Attributes)
	for _, k := range []string{"session.id", "http.request.header.Authorization"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s survived the denylist", k)
		}
	}
	if _, ok := got[schemas.AttrBifrostRequestID]; !ok {
		t.Error("an undenied converter attribute was dropped")
	}
	if _, ok := got[schemas.AttrProviderName]; !ok {
		t.Error("an undenied span attribute was dropped")
	}
}

// streamThroughPlugins sends one stream attempt through the plugins' hooks and the core
// code that completes its LLM span, the way a provider goroutine does.
func streamThroughPlugins(t testing.TB, tracer *tracing.Tracer, traceID string, requestType schemas.RequestType, plugins []schemas.LLMPlugin, chunks []*schemas.BifrostResponse, streamErr *schemas.BifrostError) *schemas.Span {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)

	for _, plugin := range plugins {
		if _, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: requestType}); err != nil {
			t.Fatalf("PreLLMHook: %v", err)
		}
	}
	_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
	span := tracer.SpanFromHandle(handle)
	if span == nil {
		t.Fatal("no llm span")
	}
	tracer.StoreDeferredSpan(traceID, handle)

	postHooks := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		for i := len(plugins) - 1; i >= 0; i-- {
			resp, bifrostErr, _ = plugins[i].PostLLMHook(ctx, resp, bifrostErr)
		}
		return resp, bifrostErr
	}
	out := make(chan *schemas.BifrostStreamChunk, len(chunks)+1)
	for i, chunk := range chunks {
		if streamErr == nil && i == len(chunks)-1 {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		}
		providerUtils.ProcessAndSendResponse(ctx, postHooks, chunk, out, nil)
	}
	if streamErr != nil {
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		providerUtils.ProcessAndSendBifrostError(ctx, postHooks, streamErr, out, bifrost.NewNoOpLogger(), nil)
	}
	return span
}

func chatStreamChunks(texts ...string) []*schemas.BifrostResponse {
	chunks := make([]*schemas.BifrostResponse, len(texts))
	for i, text := range texts {
		chunk := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
				Delta: &schemas.ChatStreamResponseChoiceDelta{Content: schemas.Ptr(text)},
			}}},
		}}
		chunk.PopulateExtraFields(schemas.ChatCompletionStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
		chunk.ChatResponse.ExtraFields.ChunkIndex = i
		chunks[i] = chunk
	}
	return chunks
}

func textStreamChunks(texts ...string) []*schemas.BifrostResponse {
	chunks := make([]*schemas.BifrostResponse, len(texts))
	for i, text := range texts {
		chunk := &schemas.BifrostResponse{TextCompletionResponse: &schemas.BifrostTextCompletionResponse{
			Choices: []schemas.BifrostResponseChoice{{TextCompletionResponseChoice: &schemas.TextCompletionResponseChoice{Text: schemas.Ptr(text)}}},
		}}
		chunk.PopulateExtraFields(schemas.TextCompletionStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
		chunk.TextCompletionResponse.ExtraFields.ChunkIndex = i
		chunks[i] = chunk
	}
	return chunks
}

func responsesStreamChunks(texts ...string) []*schemas.BifrostResponse {
	message := schemas.ResponsesMessageTypeMessage
	role := schemas.ResponsesInputMessageRoleAssistant
	events := []*schemas.BifrostResponsesStreamResponse{{
		Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("msg_1"),
		Item: &schemas.ResponsesMessage{ID: schemas.Ptr("msg_1"), Type: &message, Role: &role},
	}}
	for _, text := range texts {
		events = append(events, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0),
			ItemID: schemas.Ptr("msg_1"), Delta: schemas.Ptr(text),
		})
	}
	events = append(events, &schemas.BifrostResponsesStreamResponse{
		Type:     schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}},
	})
	chunks := make([]*schemas.BifrostResponse, len(events))
	for i, event := range events {
		event.SequenceNumber = i
		chunk := &schemas.BifrostResponse{ResponsesStreamResponse: event}
		chunk.PopulateExtraFields(schemas.ResponsesStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
		event.ExtraFields.ChunkIndex = i
		chunks[i] = chunk
	}
	return chunks
}

func newStreamTracer(t testing.TB) (*tracing.Tracer, string) {
	t.Helper()
	log := bifrost.NewNoOpLogger()
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, log), nil, log)
	t.Cleanup(tracer.Stop)
	traceID := tracer.CreateTrace("")
	t.Cleanup(func() { tracer.ForceCleanupStreamAccumulator(traceID) })
	return tracer, traceID
}

// spanOutput is the exported output of a span, empty when it carries none.
func spanOutput(span *schemas.Span) string {
	value, _ := span.GetAttribute(schemas.AttrOutputMessages)
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

// A streamed reply reaches the exported span when the plugin is the only one installed,
// as a unary reply does.
func TestStreamedOutputReachesSpan(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requestType schemas.RequestType
		chunks      []*schemas.BifrostResponse
	}{
		{"chat", schemas.ChatCompletionStreamRequest, chatStreamChunks("hello ", "streamed ", "world")},
		{"text", schemas.TextCompletionStreamRequest, textStreamChunks("hello ", "streamed ", "world")},
		{"responses", schemas.ResponsesStreamRequest, responsesStreamChunks("hello ", "streamed ", "world")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, traceID := newStreamTracer(t)
			p := &OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}
			span := streamThroughPlugins(t, tracer, traceID, tc.requestType, []schemas.LLMPlugin{p}, tc.chunks, nil)
			if got := spanOutput(span); !strings.Contains(got, "hello streamed world") {
				t.Fatalf("%s = %q, want the whole streamed reply", schemas.AttrOutputMessages, got)
			}
		})
	}
}

// The text received before a stream failed is exported with the failed span.
func TestStreamedOutputReachesSpanOnError(t *testing.T) {
	tracer, traceID := newStreamTracer(t)
	p := &OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}
	span := streamThroughPlugins(t, tracer, traceID, schemas.ChatCompletionStreamRequest, []schemas.LLMPlugin{p}, chatStreamChunks("partial ", "reply"), chatStreamError())
	if got := spanOutput(span); !strings.Contains(got, "partial reply") {
		t.Fatalf("%s = %q, want the partial reply", schemas.AttrOutputMessages, got)
	}
}

func chatStreamError() *schemas.BifrostError {
	streamErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream reset"}}
	streamErr.PopulateExtraFields(schemas.ChatCompletionStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
	return streamErr
}

// A fallback shares the failed attempt's trace, and its chunk indexes start over. Its
// span must carry its own reply, whole.
func TestStreamedOutputAfterFallback(t *testing.T) {
	tracer, traceID := newStreamTracer(t)
	plugins := []schemas.LLMPlugin{&OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}}
	streamThroughPlugins(t, tracer, traceID, schemas.ChatCompletionStreamRequest, plugins, chatStreamChunks("failed ", "attempt"), chatStreamError())
	span := streamThroughPlugins(t, tracer, traceID, schemas.ChatCompletionStreamRequest, plugins, chatStreamChunks("hello ", "from ", "fallback"), nil)
	got := spanOutput(span)
	if !strings.Contains(got, "hello from fallback") || strings.Contains(got, "failed") {
		t.Fatalf("%s = %q, want only the fallback's reply", schemas.AttrOutputMessages, got)
	}
}

// sdkAccount serves one OpenAI key pointed at a local upstream.
type sdkAccount struct {
	schemas.Account
	baseURL string
}

func (a sdkAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI}, nil
}

func (a sdkAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{ID: "key", Name: "key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}}, nil
}

func (a sdkAccount) GetConfigForProvider(schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	return &schemas.ProviderConfig{
		NetworkConfig:            schemas.NetworkConfig{BaseURL: a.baseURL, AllowPrivateNetwork: true, DefaultRequestTimeoutInSeconds: 5},
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
	}, nil
}

// A Go SDK stream has no HTTP transport to reap its accumulator, so completing the
// stream's span must release it.
func TestStreamedOutputReleasedWithoutTransport(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, text := range []string{"hello ", "sdk ", "world"} {
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", text)
		}
		fmt.Fprint(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	tracer, traceID := newStreamTracer(t)
	p := &OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: sdkAccount{baseURL: upstream.URL}, LLMPlugins: []schemas.LLMPlugin{p}, Tracer: tracer, Logger: bifrost.NewNoOpLogger(),
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
	stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI, Model: "gpt-4o",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	})
	if bifrostErr != nil {
		t.Fatalf("stream: %s", bifrostErr.GetErrorString())
	}
	for range stream {
	}

	if left := tracer.GetAccumulatedResponse(traceID); left != nil {
		t.Errorf("the accumulator outlived its stream: %+v", left)
	}
	trace := tracer.EndTrace(traceID)
	if trace == nil {
		t.Fatal("no trace")
	}
	t.Cleanup(func() { tracer.ReleaseTrace(trace) })
	for _, span := range trace.Spans {
		if span.Kind == schemas.SpanKindLLMCall && strings.Contains(spanOutput(span), "hello sdk world") {
			return
		}
	}
	t.Error("no LLM span carries the streamed reply")
}

// accumulatingPlugin reads the shared accumulator and releases it on the final chunk,
// as the logging plugin does.
type accumulatingPlugin struct {
	schemas.LLMPlugin
	output string
}

func (a *accumulatingPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

func (a *accumulatingPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	tracer, traceID, err := bifrost.GetTracerFromContext(ctx)
	if err != nil {
		return resp, bifrostErr, err
	}
	final := bifrost.IsFinalChunk(ctx)
	result := tracer.ProcessStreamingChunk(ctx, traceID, final, resp, bifrostErr)
	if final {
		if result != nil && result.OutputMessage != nil && result.OutputMessage.Content != nil && result.OutputMessage.Content.ContentStr != nil {
			a.output = *result.OutputMessage.Content.ContentStr
		}
		tracer.CleanupStreamAccumulator(traceID)
	}
	return resp, bifrostErr, nil
}

// The accumulator is shared: another plugin reading it still gets the whole reply once.
func TestStreamedOutputSharedWithAnotherPlugin(t *testing.T) {
	tracer, traceID := newStreamTracer(t)
	other := &accumulatingPlugin{}
	p := &OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}
	span := streamThroughPlugins(t, tracer, traceID, schemas.ChatCompletionStreamRequest, []schemas.LLMPlugin{other, p}, chatStreamChunks("hello ", "shared ", "world"), nil)
	if other.output != "hello shared world" {
		t.Errorf("the other plugin read %q, want the whole reply once", other.output)
	}
	if got := spanOutput(span); !strings.Contains(got, "hello shared world") {
		t.Errorf("%s = %q, want the whole reply", schemas.AttrOutputMessages, got)
	}
}

// Nothing is accumulated for a profile that exports no content, for a stream whose span
// carries no output text, or for one answered without an LLM span (a cache hit).
func TestStreamedOutputNotAccumulatedWhenUnused(t *testing.T) {
	content := &otelTarget{client: stubOtelClient{}}
	speech := &schemas.BifrostResponse{SpeechStreamResponse: &schemas.BifrostSpeechStreamResponse{Audio: []byte("audio")}}
	speech.PopulateExtraFields(schemas.SpeechStreamRequest, schemas.OpenAI, "tts-1", "tts-1")
	for _, tc := range []struct {
		name        string
		target      *otelTarget
		requestType schemas.RequestType
		chunk       *schemas.BifrostResponse
		spanID      string
	}{
		{"content disabled", &otelTarget{client: stubOtelClient{}, disableContentLogging: true}, schemas.ChatCompletionStreamRequest, chatStreamChunks("hi")[0], "span-1"},
		{"metrics only", &otelTarget{}, schemas.ChatCompletionStreamRequest, chatStreamChunks("hi")[0], "span-1"},
		{"speech", content, schemas.SpeechStreamRequest, speech, "span-1"},
		{"no llm span", content, schemas.ChatCompletionStreamRequest, chatStreamChunks("hi")[0], ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := &accumulationCountingTracer{spanID: tc.spanID}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			t.Cleanup(ctx.Cancel)
			ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
			ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
			p := &OtelPlugin{targets: []*otelTarget{tc.target}}
			_, _, _ = p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: tc.requestType})
			_, _, _ = p.PostLLMHook(ctx, tc.chunk, nil)
			if tracer.calls != 0 {
				t.Fatalf("the accumulator was used %d times, want 0", tracer.calls)
			}
		})
	}
}

type accumulationCountingTracer struct {
	schemas.NoOpTracer
	spanID string
	calls  int
}

func (c *accumulationCountingTracer) GetDeferredSpanID(string) string { return c.spanID }

func (c *accumulationCountingTracer) ProcessStreamingChunk(*schemas.BifrostContext, string, bool, *schemas.BifrostResponse, *schemas.BifrostError) *schemas.StreamAccumulatorResult {
	c.calls++
	return nil
}

// BenchmarkPostLLMHookStream is the plugin's cost for a 200-chunk chat stream.
func BenchmarkPostLLMHookStream(b *testing.B) {
	texts := make([]string, 200)
	for i := range texts {
		texts[i] = "token "
	}
	chunks := chatStreamChunks(texts...)
	content := &OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}}}}
	for _, bc := range []struct {
		name    string
		plugins []schemas.LLMPlugin
	}{
		{"content_disabled", []schemas.LLMPlugin{&OtelPlugin{targets: []*otelTarget{{client: stubOtelClient{}, disableContentLogging: true}}}}},
		{"content", []schemas.LLMPlugin{content}},
		{"other_accumulator_only", []schemas.LLMPlugin{&accumulatingPlugin{}}},
		{"content_with_other_accumulator", []schemas.LLMPlugin{&accumulatingPlugin{}, content}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			tracer, traceID := newStreamTracer(b)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
			ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
			_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
			tracer.StoreDeferredSpan(traceID, handle)
			b.ReportAllocs()
			for b.Loop() {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				for i, chunk := range chunks {
					if i == len(chunks)-1 {
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					}
					for j := len(bc.plugins) - 1; j >= 0; j-- {
						_, _, _ = bc.plugins[j].PostLLMHook(ctx, chunk, nil)
					}
				}
				tracer.ForceCleanupStreamAccumulator(traceID)
			}
		})
	}
}
