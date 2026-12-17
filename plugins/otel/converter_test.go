package otel

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func makeSpan(id, parentID, name string, kind schemas.SpanKind) *schemas.Span {
	return &schemas.Span{
		SpanID:    id,
		ParentID:  parentID,
		Name:      name,
		Kind:      kind,
		StartTime: time.Now(),
		EndTime:   time.Now(),
	}
}

// TestConvertTraceToResourceSpan_PluginSpanFilter exercises the OTEL converter's end-to-end
// filtering behavior (the parts unique to this package; the filter/reparent logic itself is
// covered by core/schemas/span_filter_test.go). It asserts that filtered plugin spans are
// dropped from the exported ResourceSpan and that an exported child whose direct parent was
// filtered is re-parented to the nearest exported ancestor.
func TestConvertTraceToResourceSpan_PluginSpanFilter(t *testing.T) {
	p := &OtelPlugin{pluginSpanFilter: &PluginSpanFilter{
		Mode:    PluginSpanFilterModeExclude,
		Plugins: []string{"logging"},
	}}

	// Span tree: root (internal) -> logging.prehook (filtered) -> governance.prehook (kept).
	root := makeSpan("aaaa", "", "request", schemas.SpanKindInternal)
	trace := &schemas.Trace{
		TraceID:  "00000000000000000000000000000001",
		RootSpan: root,
		Spans: []*schemas.Span{
			root,
			makeSpan("bbbb", "aaaa", "plugin.logging.prehook", schemas.SpanKindPlugin),
			makeSpan("cccc", "bbbb", "plugin.governance.prehook", schemas.SpanKindPlugin),
		},
	}

	rs := p.convertTraceToResourceSpan("svc", trace, convertOptions{})
	spans := rs.ScopeSpans[0].Spans

	// The filtered logging span is dropped; root + governance remain.
	if len(spans) != 2 {
		t.Fatalf("expected 2 exported spans (logging dropped), got %d", len(spans))
	}
	byID := make(map[string]*Span, len(spans))
	for _, s := range spans {
		byID[string(s.SpanId)] = s
	}
	if _, ok := byID[string(hexToBytes("bbbb", 8))]; ok {
		t.Error("filtered logging span should not be exported")
	}
	gov, ok := byID[string(hexToBytes("cccc", 8))]
	if !ok {
		t.Fatal("governance span should be exported")
	}
	// governance's direct parent (logging) was filtered, so its parent must be rewritten to
	// the nearest exported ancestor (root), not left dangling at the dropped logging span.
	if !bytes.Equal(gov.ParentSpanId, hexToBytes("aaaa", 8)) {
		t.Errorf("governance ParentSpanId = %x, want %x (reparented to root)", gov.ParentSpanId, hexToBytes("aaaa", 8))
	}
}

// TestConvertTraceToResourceSpan_VirtualKeyContentLoggingOff asserts that a request whose virtual
// key turned content logging off (AttrBifrostContentLoggingDisabled on the root span) is exported
// without content on every span and without raw payloads, exactly as the profile's own
// disable_content_logging would do, while the profile flag itself stays untouched for other traces.
// The key can only tighten: the attribute is never false, and a profile that already disables
// content stays disabled whatever the key says.
func TestConvertTraceToResourceSpan_VirtualKeyContentLoggingOff(t *testing.T) {
	p := &OtelPlugin{pluginSpanFilter: &PluginSpanFilter{}}

	makeTrace := func(keyDisabled bool) *schemas.Trace {
		root := makeSpan("aaaa", "", "request", schemas.SpanKindInternal)
		root.Attributes = map[string]any{
			schemas.AttrInputMessages:  "hello",
			schemas.AttrOutputMessages: "hi there",
			schemas.AttrRequestModel:   "gpt-4o-mini",
		}
		if keyDisabled {
			root.Attributes[schemas.AttrBifrostContentLoggingDisabled] = true
		}
		child := makeSpan("bbbb", "aaaa", "chat", schemas.SpanKindLLMCall)
		child.Attributes = map[string]any{
			schemas.AttrInputMessages:  `[{"role":"user","content":"hello"}]`,
			schemas.AttrOutputMessages: `[{"role":"assistant","content":"hi there"}]`,
			// Text-completion suffix is caller-supplied prompt text; stop sequences are a parameter.
			schemas.AttrSuffix:        "and they lived happily",
			schemas.AttrStopSequences: []string{"END"},
		}
		child.LLM = &schemas.LLMSpanData{RawRequest: `{"raw":"request"}`, RawResponse: `{"raw":"response"}`}
		return &schemas.Trace{
			TraceID:  "00000000000000000000000000000003",
			RootSpan: root,
			Spans:    []*schemas.Span{root, child},
		}
	}
	childSpan := func(spans []*Span) *Span {
		for _, s := range spans {
			if bytes.Equal(s.SpanId, hexToBytes("bbbb", 8)) {
				return s
			}
		}
		return nil
	}

	// Profile exports content and raw payloads; the key turned content off: nothing content-shaped
	// leaves, on the root or the child, and the raw payloads stay home too.
	off := p.convertTraceToResourceSpan("svc", makeTrace(true), convertOptions{exportRawPayloads: true})
	root := findRoot(off.ScopeSpans[0].Spans)
	child := childSpan(off.ScopeSpans[0].Spans)
	if got := attrString(root, schemas.AttrInputMessages); got != "" {
		t.Errorf("root input content = %q, want empty when the key disabled content", got)
	}
	if got := attrString(child, schemas.AttrInputMessages); got != "" {
		t.Errorf("child input content = %q, want empty when the key disabled content", got)
	}
	if got := attrString(child, schemas.AttrOutputMessages); got != "" {
		t.Errorf("child output content = %q, want empty when the key disabled content", got)
	}
	if got := attrString(child, schemas.AttrBifrostRawRequest); got != "" {
		t.Errorf("raw request = %q, want empty when the key disabled content", got)
	}
	if got := attrString(child, schemas.AttrBifrostRawResponse); got != "" {
		t.Errorf("raw response = %q, want empty when the key disabled content", got)
	}
	if got := attrString(child, schemas.AttrSuffix); got != "" {
		t.Errorf("suffix = %q, want empty when the key disabled content (it is prompt text)", got)
	}
	if !hasAttr(child, schemas.AttrStopSequences) {
		t.Error("stop sequences are a request parameter and must still export when the key disabled content")
	}
	if got := attrString(root, schemas.AttrRequestModel); got != "gpt-4o-mini" {
		t.Errorf("root request model = %q, want retained (not content)", got)
	}

	// Same profile, a trace whose key said nothing: content and raw payloads export as configured.
	on := p.convertTraceToResourceSpan("svc", makeTrace(false), convertOptions{exportRawPayloads: true})
	child = childSpan(on.ScopeSpans[0].Spans)
	if got := attrString(child, schemas.AttrInputMessages); got == "" {
		t.Error("without the key attribute, child content should export as the profile allows")
	}
	if got := attrString(child, schemas.AttrBifrostRawRequest); got == "" {
		t.Error("without the key attribute, raw payloads should export as the profile allows")
	}
	if got := attrString(child, schemas.AttrSuffix); got == "" {
		t.Error("without the key attribute, the suffix should export as the profile allows")
	}

	// A profile that disables content stays disabled with or without the key attribute.
	for _, keyDisabled := range []bool{true, false} {
		strict := p.convertTraceToResourceSpan("svc", makeTrace(keyDisabled), convertOptions{disableContentLogging: true, exportRawPayloads: true})
		if got := attrString(childSpan(strict.ScopeSpans[0].Spans), schemas.AttrInputMessages); got != "" {
			t.Errorf("profile disable_content_logging with keyDisabled=%v: child content = %q, want empty", keyDisabled, got)
		}
	}
}

// TestConvertTraceToResourceSpan_DisableRootSpanContent asserts that the disableRootSpanContent
// flag drops content attributes from the root span only, leaving child (llm.call) spans with
// their full input/output content intact. This is the storage-saving knob that stops the
// framework's input/output duplication onto the root span from reaching the collector (BF-1512).
func TestConvertTraceToResourceSpan_DisableRootSpanContent(t *testing.T) {
	p := &OtelPlugin{pluginSpanFilter: &PluginSpanFilter{}}

	makeContentTrace := func() *schemas.Trace {
		root := makeSpan("aaaa", "", "request", schemas.SpanKindInternal)
		root.Attributes = map[string]any{
			schemas.AttrInputMessages:  "hello",
			schemas.AttrOutputMessages: "hi there",
			schemas.AttrRequestModel:   "gpt-4o-mini",
		}
		child := makeSpan("bbbb", "aaaa", "chat", schemas.SpanKindLLMCall)
		child.Attributes = map[string]any{
			schemas.AttrInputMessages:  `[{"role":"user","content":"hello"}]`,
			schemas.AttrOutputMessages: `[{"role":"assistant","content":"hi there"}]`,
		}
		return &schemas.Trace{
			TraceID:  "00000000000000000000000000000002",
			RootSpan: root,
			Spans:    []*schemas.Span{root, child},
		}
	}

	childSpan := func(spans []*Span) *Span {
		for _, s := range spans {
			if bytes.Equal(s.SpanId, hexToBytes("bbbb", 8)) {
				return s
			}
		}
		return nil
	}

	// Flag off: root keeps its content (current default behavior).
	off := p.convertTraceToResourceSpan("svc", makeContentTrace(), convertOptions{})
	if root := findRoot(off.ScopeSpans[0].Spans); attrString(root, schemas.AttrInputMessages) == "" {
		t.Error("with flag off, root span should retain input content")
	}

	// Flag on: root content dropped, request model retained, child content untouched.
	on := p.convertTraceToResourceSpan("svc", makeContentTrace(), convertOptions{disableRootSpanContent: true})
	root := findRoot(on.ScopeSpans[0].Spans)
	if got := attrString(root, schemas.AttrInputMessages); got != "" {
		t.Errorf("root input content = %q, want empty when disableRootSpanContent is set", got)
	}
	if got := attrString(root, schemas.AttrOutputMessages); got != "" {
		t.Errorf("root output content = %q, want empty when disableRootSpanContent is set", got)
	}
	if got := attrString(root, schemas.AttrRequestModel); got != "gpt-4o-mini" {
		t.Errorf("root model = %q, want non-content metadata preserved", got)
	}
	child := childSpan(on.ScopeSpans[0].Spans)
	if attrString(child, schemas.AttrInputMessages) == "" {
		t.Error("child llm.call span should retain full input content")
	}
	if attrString(child, schemas.AttrOutputMessages) == "" {
		t.Error("child llm.call span should retain full output content")
	}
}

// TestSessionDerivedIDsAreDeterministicAndValid asserts the session-derived trace and parent
// span IDs are stable across calls and have the byte widths OTEL requires (16-byte trace,
// 8-byte span).
func TestSessionDerivedIDsAreDeterministicAndValid(t *testing.T) {
	const sess = "session-abc-123"
	if got := sessionTraceID(sess); got != sessionTraceID(sess) {
		t.Fatal("sessionTraceID is not deterministic")
	}
	if got := sessionParentSpanID(sess); got != sessionParentSpanID(sess) {
		t.Fatal("sessionParentSpanID is not deterministic")
	}
	if sessionTraceID(sess) == sessionTraceID("other-session") {
		t.Error("distinct sessions produced the same trace ID")
	}
	if n := len(sessionTraceID(sess)); n != 32 { // 16 bytes in hex
		t.Errorf("session trace ID hex length = %d, want 32", n)
	}
	if n := len(sessionParentSpanID(sess)); n != 16 { // 8 bytes in hex
		t.Errorf("session parent span ID hex length = %d, want 16", n)
	}
}

// attrString returns the string value of the named attribute on a span, or "" if absent.
// hasAttr reports whether the span carries key at all, whatever its value type.
func hasAttr(s *Span, key string) bool {
	if s == nil {
		return false
	}
	for _, kv := range s.Attributes {
		if kv.Key == key {
			return true
		}
	}
	return false
}

func attrString(s *Span, key string) string {
	for _, kv := range s.Attributes {
		if kv.Key == key {
			return kv.Value.GetStringValue()
		}
	}
	return ""
}

// findRoot returns the exported root span (SpanID "aaaa") from a converted span slice.
func findRoot(spans []*Span) *Span {
	for _, s := range spans {
		if bytes.Equal(s.SpanId, hexToBytes("aaaa", 8)) {
			return s
		}
	}
	return nil
}

// makeSessionTrace builds a single-request trace (root + one LLM child) optionally carrying an
// x-bf-session-id attribute and an inbound traceparent parent on the root span.
func makeSessionTrace(traceID, sessionID, rootParentID string) *schemas.Trace {
	// The HTTP request span is the trace root in production (never an internal span).
	root := makeSpan("aaaa", rootParentID, "request", schemas.SpanKindHTTPRequest)
	child := makeSpan("bbbb", "aaaa", "chat", schemas.SpanKindLLMCall)
	tr := &schemas.Trace{
		TraceID:  traceID,
		RootSpan: root,
		Spans:    []*schemas.Span{root, child},
	}
	if sessionID != "" {
		tr.Attributes = map[string]any{"x-bf-session-id": sessionID}
	}
	return tr
}

// TestSessionGroupingOverridesTraceID asserts that, with grouping enabled and a session ID
// present (and no inbound traceparent), every span adopts the session-derived trace ID, two
// requests in the same session share that trace ID, and each root span is parented to the
// synthetic session span so they render as siblings.
func TestSessionGroupingOverridesTraceID(t *testing.T) {
	p := &OtelPlugin{}
	const sess = "user-42"
	wantTrace := hexToBytes(sessionTraceID(sess), 16)
	wantParent := hexToBytes(sessionParentSpanID(sess), 8)

	for _, original := range []string{"00000000000000000000000000000001", "00000000000000000000000000000002"} {
		rs := p.convertTraceToResourceSpan("svc", makeSessionTrace(original, sess, ""), convertOptions{groupTracesBySession: true})
		spans := rs.ScopeSpans[0].Spans
		if len(spans) != 2 {
			t.Fatalf("expected 2 spans, got %d", len(spans))
		}
		for _, s := range spans {
			if !bytes.Equal(s.TraceId, wantTrace) {
				t.Errorf("span %q TraceId = %x, want session trace %x", s.Name, s.TraceId, wantTrace)
			}
		}
		root := findRoot(spans)
		if root == nil {
			t.Fatal("root span not found")
		}
		if !bytes.Equal(root.ParentSpanId, wantParent) {
			t.Errorf("root ParentSpanId = %x, want session parent %x", root.ParentSpanId, wantParent)
		}
		if got := attrString(root, "session.id"); got != sess {
			t.Errorf("root session.id = %q, want %q", got, sess)
		}
	}
}

// TestSessionGroupingSkipsSDKTraces asserts that a trace received from an observability SDK keeps
// its own trace id with grouping on: a session id that reaches the trace after its root was first
// exported must not move the later batches to the session trace.
func TestSessionGroupingSkipsSDKTraces(t *testing.T) {
	p := &OtelPlugin{}
	const original = "0000000000000000000000000000000b"
	tr := makeSessionTrace(original, "user-42", "")
	tr.Attributes[schemas.TraceAttrOrigin] = schemas.TraceOriginSDK
	rs := p.convertTraceToResourceSpan("svc", tr, convertOptions{groupTracesBySession: true})
	spans := rs.ScopeSpans[0].Spans

	wantTrace := hexToBytes(original, 16)
	for _, s := range spans {
		if !bytes.Equal(s.TraceId, wantTrace) {
			t.Errorf("span %q TraceId = %x, want original %x", s.Name, s.TraceId, wantTrace)
		}
	}
	root := findRoot(spans)
	if root == nil {
		t.Fatal("root span not found")
	}
	if root.ParentSpanId != nil {
		t.Errorf("root ParentSpanId = %x, want nil (an SDK trace is not grouped)", root.ParentSpanId)
	}
	if got := attrString(root, "session.id"); got != "user-42" {
		t.Errorf("root session.id = %q, want %q (still tagged)", got, "user-42")
	}
}

// recordingOtelClient keeps what a target emits.
type recordingOtelClient struct{ emitted []*ResourceSpan }

func (c *recordingOtelClient) Emit(_ context.Context, rs []*ResourceSpan) error {
	c.emitted = append(c.emitted, rs...)
	return nil
}

func (c *recordingOtelClient) Close() error { return nil }

// TestSessionGroupingSkipsSDKTracesWhenTheOriginIsExcluded asserts that excluding the origin
// attribute from the export does not make an SDK trace look like gateway traffic: whether a trace
// is grouped by session is decided on the trace as received, before the exclusion.
func TestSessionGroupingSkipsSDKTracesWhenTheOriginIsExcluded(t *testing.T) {
	const original = "0000000000000000000000000000000c"
	client := &recordingOtelClient{}
	p := &OtelPlugin{targets: []*otelTarget{{
		client: client, serviceName: "svc", exportTimeout: time.Second, groupTracesBySession: true,
		excludedAttributes: []string{schemas.TraceAttrOrigin},
	}}}
	tr := makeSessionTrace(original, "user-42", "")
	tr.Attributes[schemas.TraceAttrOrigin] = schemas.TraceOriginSDK
	if err := p.Inject(context.Background(), tr); err != nil {
		t.Fatal(err)
	}
	if len(client.emitted) != 1 {
		t.Fatalf("emitted %d resource spans, want 1", len(client.emitted))
	}
	wantTrace := hexToBytes(original, 16)
	for _, s := range client.emitted[0].ScopeSpans[0].Spans {
		if !bytes.Equal(s.TraceId, wantTrace) {
			t.Errorf("span %q TraceId = %x, want original %x", s.Name, s.TraceId, wantTrace)
		}
	}
}

// TestSessionGroupingTraceparentWins asserts that an inbound W3C traceparent (root span has a
// ParentID) takes precedence: the request keeps its original trace ID and root parent even when
// grouping is enabled and a session ID is present.
func TestSessionGroupingTraceparentWins(t *testing.T) {
	p := &OtelPlugin{}
	const original = "0123456789abcdef0123456789abcdef"
	const inboundParent = "fedcba9876543210"
	rs := p.convertTraceToResourceSpan("svc", makeSessionTrace(original, "user-42", inboundParent), convertOptions{groupTracesBySession: true})
	spans := rs.ScopeSpans[0].Spans

	wantTrace := hexToBytes(original, 16)
	for _, s := range spans {
		if !bytes.Equal(s.TraceId, wantTrace) {
			t.Errorf("span %q TraceId = %x, want original %x (traceparent wins)", s.Name, s.TraceId, wantTrace)
		}
	}
	root := findRoot(spans)
	if root == nil {
		t.Fatal("root span not found")
	}
	if !bytes.Equal(root.ParentSpanId, hexToBytes(inboundParent, 8)) {
		t.Errorf("root ParentSpanId = %x, want inbound traceparent %x", root.ParentSpanId, hexToBytes(inboundParent, 8))
	}
	// session.id is still tagged even though grouping was skipped (traceparent wins).
	if got := attrString(root, "session.id"); got != "user-42" {
		t.Errorf("root session.id = %q, want %q", got, "user-42")
	}
}

// TestSessionGroupingDisabled asserts that with grouping off the original trace ID is kept and
// the root span has no parent, but the session ID is still tagged on the root as session.id.
func TestSessionGroupingDisabled(t *testing.T) {
	p := &OtelPlugin{}
	const original = "00000000000000000000000000000009"
	rs := p.convertTraceToResourceSpan("svc", makeSessionTrace(original, "user-42", ""), convertOptions{})
	spans := rs.ScopeSpans[0].Spans

	wantTrace := hexToBytes(original, 16)
	for _, s := range spans {
		if !bytes.Equal(s.TraceId, wantTrace) {
			t.Errorf("span %q TraceId = %x, want original %x", s.Name, s.TraceId, wantTrace)
		}
	}
	root := findRoot(spans)
	if root == nil {
		t.Fatal("root span not found")
	}
	if root.ParentSpanId != nil {
		t.Errorf("root ParentSpanId = %x, want nil (grouping disabled)", root.ParentSpanId)
	}
	if got := attrString(root, "session.id"); got != "user-42" {
		t.Errorf("root session.id = %q, want %q (always tagged)", got, "user-42")
	}
}

// TestNoSessionIDNoTag asserts that when no x-bf-session-id is present the root span carries no
// session.id attribute.
func TestNoSessionIDNoTag(t *testing.T) {
	p := &OtelPlugin{}
	const original = "0000000000000000000000000000000a"
	rs := p.convertTraceToResourceSpan("svc", makeSessionTrace(original, "", ""), convertOptions{groupTracesBySession: true})
	root := findRoot(rs.ScopeSpans[0].Spans)
	if root == nil {
		t.Fatal("root span not found")
	}
	if got := attrString(root, "session.id"); got != "" {
		t.Errorf("root session.id = %q, want empty (no session header)", got)
	}
	// With no session ID, grouping cannot apply: trace ID stays original.
	if !bytes.Equal(root.TraceId, hexToBytes(original, 16)) {
		t.Errorf("root TraceId = %x, want original %x", root.TraceId, hexToBytes(original, 16))
	}
}

// findAttr returns the OTEL KeyValue with the given key from a span, or nil if
// not present. Used by trace-attribute propagation tests below.
func findAttr(span *Span, key string) *KeyValue {
	for _, kv := range span.Attributes {
		if kv.Key == key {
			return kv
		}
	}
	return nil
}

// TestConvertTraceToResourceSpan_PropagatesTraceAttributesToChildSpans verifies
// that x-bf-dim-* dimensions stored on TraceAttrDimensions are merged onto every
// exported span when applyTraceDimensionsToChildSpans is enabled, including the root and
// all child kinds (llm.call, plugin, retry).
func TestConvertTraceToResourceSpan_PropagatesTraceAttributesToChildSpans(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	llm := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	plugin := makeSpan("plug", "root", "plugin.governance.prehook", schemas.SpanKindPlugin)
	retry := makeSpan("retry", "llm", "retry", schemas.SpanKindRetry)

	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, llm, plugin, retry},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{
				"customer_id": "acme",
				"environment": "prod",
			},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	if rs == nil || len(rs.ScopeSpans) == 0 {
		t.Fatal("convertTraceToResourceSpan returned nil/empty result")
	}
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 4 {
		t.Fatalf("expected 4 exported spans, got %d", len(spans))
	}

	for _, sp := range spans {
		cust := findAttr(sp, "customer_id")
		if cust == nil {
			t.Errorf("span %q missing customer_id", sp.Name)
			continue
		}
		if got := cust.Value.GetStringValue(); got != "acme" {
			t.Errorf("span %q customer_id = %q, want %q", sp.Name, got, "acme")
		}
		env := findAttr(sp, "environment")
		if env == nil {
			t.Errorf("span %q missing environment", sp.Name)
			continue
		}
		if got := env.Value.GetStringValue(); got != "prod" {
			t.Errorf("span %q environment = %q, want %q", sp.Name, got, "prod")
		}
	}
}

// TestConvertTraceToResourceSpan_SpanAttributePrecedence verifies that when a
// trace-level attribute and a span-level attribute share the same key, the
// span-level value wins. Trace attributes are background context; explicit
// per-span values are authoritative.
func TestConvertTraceToResourceSpan_SpanAttributePrecedence(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	root.Attributes = map[string]any{"foo": "span-level"}

	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{"foo": "trace-level"},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 1 {
		t.Fatalf("expected 1 exported span, got %d", len(spans))
	}

	foo := findAttr(spans[0], "foo")
	if foo == nil {
		t.Fatal("missing foo attribute")
	}
	if got := foo.Value.GetStringValue(); got != "span-level" {
		t.Errorf("foo = %q, want %q (span-level should override trace-level)", got, "span-level")
	}

	// Sanity: only one entry for the key — we did not append a duplicate.
	count := 0
	for _, kv := range spans[0].Attributes {
		if kv.Key == "foo" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly one 'foo' entry on the span, got %d", count)
	}
}

// TestConvertTraceToResourceSpan_NoTraceAttributes_NoRegression verifies that a
// trace with empty/nil Attributes adds zero merged key-values — the existing
// behavior before this feature is preserved.
func TestConvertTraceToResourceSpan_NoTraceAttributes_NoRegression(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	root.Attributes = map[string]any{"http.method": "POST"}

	t.Run("nil Attributes", func(t *testing.T) {
		trace := &schemas.Trace{
			TraceID:  "0123456789abcdef0123456789abcdef",
			RootSpan: root,
			Spans:    []*schemas.Span{root},
		}
		rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
		spans := rs.ScopeSpans[0].Spans
		// One attribute: http.method (no AttrRequestID because RequestID is unset).
		if len(spans[0].Attributes) != 1 {
			t.Errorf("expected 1 attribute, got %d (%v)", len(spans[0].Attributes), spans[0].Attributes)
		}
	})

	t.Run("empty Attributes", func(t *testing.T) {
		trace := &schemas.Trace{
			TraceID:    "0123456789abcdef0123456789abcdef",
			RootSpan:   root,
			Spans:      []*schemas.Span{root},
			Attributes: map[string]any{},
		}
		rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
		spans := rs.ScopeSpans[0].Spans
		if len(spans[0].Attributes) != 1 {
			t.Errorf("expected 1 attribute, got %d (%v)", len(spans[0].Attributes), spans[0].Attributes)
		}
	})
}

// TestConvertTraceToResourceSpan_EmptyStringDimValue_NoCrash verifies that a
// trace attribute with an empty-string value is silently dropped (anyToKeyValue
// returns nil for ""). Without the nil-check in the merge loop, appending a nil
// *KeyValue here would crash OTLP marshaling downstream.
func TestConvertTraceToResourceSpan_EmptyStringDimValue_NoCrash(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{
				"foo":         "", // empty string — anyToKeyValue returns nil
				"customer_id": "acme",
			},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 1 {
		t.Fatalf("expected 1 exported span, got %d", len(spans))
	}

	if findAttr(spans[0], "foo") != nil {
		t.Error("empty-string dim 'foo' should have been dropped")
	}
	cust := findAttr(spans[0], "customer_id")
	if cust == nil {
		t.Fatal("non-empty dim 'customer_id' should still be present")
	}
	if got := cust.Value.GetStringValue(); got != "acme" {
		t.Errorf("customer_id = %q, want %q", got, "acme")
	}
	// Guard against nil entries sneaking into the slice — they would crash
	// OTLP marshaling.
	for i, kv := range spans[0].Attributes {
		if kv == nil {
			t.Errorf("Attributes[%d] is nil — would crash OTLP marshaling", i)
		}
	}
}

// TestConvertTraceToResourceSpan_FilteredSpansDoNotReceiveAttrs verifies that
// spans filtered out by pluginSpanFilter never appear in the exported output
// (and therefore can't carry the trace-level dims at all). This guards against
// a hypothetical regression where the merge loop accidentally exports a
// filtered span.
func TestConvertTraceToResourceSpan_FilteredSpansDoNotReceiveAttrs(t *testing.T) {
	p := &OtelPlugin{
		pluginSpanFilter: &PluginSpanFilter{
			Mode:    PluginSpanFilterModeExclude,
			Plugins: []string{"logging"},
		},
	}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	loggingPre := makeSpan("log-pre", "root", "plugin.logging.prehook", schemas.SpanKindPlugin)
	govPre := makeSpan("gov-pre", "root", "plugin.governance.prehook", schemas.SpanKindPlugin)

	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, loggingPre, govPre},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{"customer_id": "acme"},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("expected 2 exported spans (root + gov-pre), got %d", len(spans))
	}

	for _, sp := range spans {
		if sp.Name == "plugin.logging.prehook" {
			t.Errorf("filtered span %q was exported", sp.Name)
		}
		if findAttr(sp, "customer_id") == nil {
			t.Errorf("exported span %q missing customer_id", sp.Name)
		}
	}
}

// TestConvertTraceToResourceSpan_SkipsReservedAndInternalTraceAttrs verifies that
// reserved dim suffixes (path/method) and other trace-level keys (session id,
// the nested dimensions map itself) are not copied onto exported spans.
func TestConvertTraceToResourceSpan_SkipsReservedAndInternalTraceAttrs(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	child := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, child},
		Attributes: map[string]any{
			schemas.TraceAttrSessionID: "sess-1",
			schemas.TraceAttrDimensions: map[string]string{
				"customer_id": "acme",
				"path":        "/foo",
				"method":      "DELETE",
			},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("expected 2 exported spans, got %d", len(spans))
	}
	for _, sp := range spans {
		if findAttr(sp, "customer_id") == nil {
			t.Errorf("span %q missing customer_id", sp.Name)
		}
		if findAttr(sp, "path") != nil {
			t.Errorf("span %q leaked reserved dim 'path'", sp.Name)
		}
		if findAttr(sp, "method") != nil {
			t.Errorf("span %q leaked reserved dim 'method'", sp.Name)
		}
		if findAttr(sp, schemas.TraceAttrSessionID) != nil {
			t.Errorf("span %q leaked internal %s", sp.Name, schemas.TraceAttrSessionID)
		}
		if findAttr(sp, schemas.TraceAttrDimensions) != nil {
			t.Errorf("span %q leaked nested %s map", sp.Name, schemas.TraceAttrDimensions)
		}
	}
}

// TestConvertTraceToResourceSpan_PropagationDisabled_NoChildDims verifies the
// default (flag off) keeps dimensions off child spans.
func TestConvertTraceToResourceSpan_PropagationDisabled_NoChildDims(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	child := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, child},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{"customer_id": "acme"},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{})
	spans := rs.ScopeSpans[0].Spans
	for _, sp := range spans {
		if findAttr(sp, "customer_id") != nil {
			t.Errorf("span %q got customer_id with applyTraceDimensionsToChildSpans=false", sp.Name)
		}
	}
}

// TestConvertTraceToResourceSpan_DecodedDimensionsPropagate verifies that dimensions
// held as map[string]any (the shape a trace decoded from JSON carries) still reach
// child spans, matching what schemas.TraceDimensions returns to other connectors.
func TestConvertTraceToResourceSpan_DecodedDimensionsPropagate(t *testing.T) {
	p := &OtelPlugin{}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	llm := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, llm},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]any{"customer_id": "acme", "not_a_string": 42},
		},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	for _, sp := range rs.ScopeSpans[0].Spans {
		kv := findAttr(sp, "customer_id")
		if kv == nil || kv.Value.GetStringValue() != "acme" {
			t.Errorf("span %q customer_id = %v, want acme", sp.Name, kv)
		}
		if findAttr(sp, "not_a_string") != nil {
			t.Errorf("span %q carries a non-string dimension", sp.Name)
		}
	}
}

// TestConvertTraceToResourceSpan_ReservedDimensionNamespacesSkipped verifies that a
// client-supplied dimension can never write into the attribute namespaces backends
// aggregate on (cost, usage, model, request id, session, captured headers, instance
// identity), and that the check ignores case.
func TestConvertTraceToResourceSpan_ReservedDimensionNamespacesSkipped(t *testing.T) {
	p := &OtelPlugin{instanceAttrs: []*KeyValue{kvStr("service.instance.id", "host-a")}}

	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	llm := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	plugin := makeSpan("plug", "root", "plugin.governance.prehook", schemas.SpanKindPlugin)
	reserved := []string{
		"gen_ai.usage.cost", "GEN_AI.request.model", "llm.model_name", schemas.AttrBifrostRequestID,
		"session.id", "http.request.header.authorization", "url.full", "service.instance.id",
		"k8s.pod.name", "langfuse.observation.type", "openinference.span.kind", "otel.status_code",
		"Path", "METHOD",
	}
	dims := map[string]string{"customer_id": "acme"}
	for _, k := range reserved {
		dims[k] = "spoofed"
	}
	trace := &schemas.Trace{
		TraceID:    "0123456789abcdef0123456789abcdef",
		RequestID:  "req-1",
		RootSpan:   root,
		Spans:      []*schemas.Span{root, llm, plugin},
		Attributes: map[string]any{schemas.TraceAttrDimensions: dims, schemas.TraceAttrSessionID: "sess-1"},
	}

	rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
	for _, sp := range rs.ScopeSpans[0].Spans {
		if findAttr(sp, "customer_id") == nil {
			t.Errorf("span %q missing customer_id", sp.Name)
		}
		seen := map[string]int{}
		for _, kv := range sp.Attributes {
			seen[kv.Key]++
			if kv.Value.GetStringValue() == "spoofed" {
				t.Errorf("span %q carries reserved dimension %q", sp.Name, kv.Key)
			}
		}
		for k, n := range seen {
			if n > 1 {
				t.Errorf("span %q has %d entries for %q", sp.Name, n, k)
			}
		}
	}
}

// TestConvertTraceToResourceSpan_DimensionOrderDeterministic verifies merged dimensions
// are appended in key order, so repeated exports of one trace are byte-identical.
func TestConvertTraceToResourceSpan_DimensionOrderDeterministic(t *testing.T) {
	p := &OtelPlugin{}

	llm := makeSpan("llm", "", "llm.call", schemas.SpanKindLLMCall)
	trace := &schemas.Trace{
		TraceID: "0123456789abcdef0123456789abcdef",
		Spans:   []*schemas.Span{llm},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{"zeta": "1", "alpha": "2", "mid": "3", "beta": "4"},
		},
	}

	for i := 0; i < 20; i++ {
		rs := p.convertTraceToResourceSpan("", trace, convertOptions{applyTraceDimensionsToChildSpans: true})
		var keys []string
		for _, kv := range rs.ScopeSpans[0].Spans[0].Attributes {
			keys = append(keys, kv.Key)
		}
		if got, want := strings.Join(keys, ","), "alpha,beta,mid,zeta"; !strings.HasSuffix(got, want) {
			t.Fatalf("attribute order = %q, want suffix %q", got, want)
		}
	}
}

// BenchmarkConvertTraceDimensions measures the export cost of the dimension merge on a
// four-span trace with three dimensions, with the flag off (the default) and on.
func BenchmarkConvertTraceDimensions(b *testing.B) {
	p := &OtelPlugin{}
	root := makeSpan("root", "", "POST /chat", schemas.SpanKindHTTPRequest)
	root.Attributes = map[string]any{"http.method": "POST", "customer_id": "acme"}
	llm := makeSpan("llm", "root", "llm.call", schemas.SpanKindLLMCall)
	llm.Attributes = map[string]any{"gen_ai.request.model": "gpt-4o", "gen_ai.usage.input_tokens": 12}
	plugin := makeSpan("plug", "root", "plugin.governance.prehook", schemas.SpanKindPlugin)
	retry := makeSpan("retry", "llm", "retry", schemas.SpanKindRetry)
	trace := &schemas.Trace{
		TraceID:  "0123456789abcdef0123456789abcdef",
		RootSpan: root,
		Spans:    []*schemas.Span{root, llm, plugin, retry},
		Attributes: map[string]any{
			schemas.TraceAttrDimensions: map[string]string{"customer_id": "acme", "environment": "prod", "agent_name": "support"},
		},
	}
	for _, tc := range []struct {
		name string
		opts convertOptions
	}{
		{"off", convertOptions{}},
		{"on", convertOptions{applyTraceDimensionsToChildSpans: true}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = p.convertTraceToResourceSpan("svc", trace, tc.opts)
			}
		})
	}
}
