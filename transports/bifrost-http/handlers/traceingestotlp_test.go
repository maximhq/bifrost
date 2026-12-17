package handlers

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func otlpString(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

func otlpInt(key string, value int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: value}}}
}

func hexBytes(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

const (
	otlpTestTrace = "0af7651916cd43dd8448eb211c80319c"
	otlpTestRoot  = "00f067aa0ba902b7"
	otlpTestLLM   = "b7ad6b7169203331"
)

// otlpTestExport is what an OpenInference-instrumented app exports: an agent span, a model call
// under it, and a span no LLM convention explains.
func otlpTestExport(t testing.TB, resourceAttributes ...*commonpb.KeyValue) []byte {
	t.Helper()
	request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: resourceAttributes},
		ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: "openinference.instrumentation.openai"},
			Spans: []*tracepb.Span{
				{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestRoot), Name: "agent", StartTimeUnixNano: 1_700_000_000_000_000_000, EndTimeUnixNano: 1_700_000_002_000_000_000,
					Attributes: []*commonpb.KeyValue{otlpString("openinference.span.kind", "AGENT"), otlpString("input.value", "hi"), otlpString("output.value", "bye")}},
				{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), ParentSpanId: hexBytes(t, otlpTestRoot), Name: "ChatCompletion", Kind: tracepb.Span_SPAN_KIND_CLIENT,
					StartTimeUnixNano: 1_700_000_000_500_000_000, EndTimeUnixNano: 1_700_000_001_500_000_000,
					Attributes: []*commonpb.KeyValue{otlpString("openinference.span.kind", "LLM"), otlpString("llm.model_name", "gpt-4o"), otlpInt("llm.token_count.prompt", 12), otlpInt("llm.token_count.completion", 5)},
					Status:     &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "rate limited"}},
				{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, "1111111111111111"), ParentSpanId: hexBytes(t, otlpTestRoot), Name: "SELECT users", StartTimeUnixNano: 1_700_000_000_100_000_000, EndTimeUnixNano: 1_700_000_000_200_000_000,
					Attributes: []*commonpb.KeyValue{otlpString("db.system", "postgresql")}},
			},
		}},
	}}}
	body, err := proto.Marshal(request)
	require.NoError(t, err)
	return body
}

// otlpTestSplitExport is an export whose root span and its child sit in two resources.
func otlpTestSplitExport(t *testing.T) []byte {
	t.Helper()
	resource := func(span *tracepb.Span) *tracepb.ResourceSpans {
		return &tracepb.ResourceSpans{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{span}}}}
	}
	request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{
		resource(&tracepb.Span{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestRoot), Name: "agent", StartTimeUnixNano: 1_700_000_000_000_000_000, EndTimeUnixNano: 1_700_000_002_000_000_000}),
		resource(&tracepb.Span{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), ParentSpanId: hexBytes(t, otlpTestRoot), Name: "child", StartTimeUnixNano: 1_700_000_000_500_000_000, EndTimeUnixNano: 1_700_000_001_500_000_000}),
	}}
	body, err := proto.Marshal(request)
	require.NoError(t, err)
	return body
}

// TestOTLPProtobufExportIsStoredAndAcknowledged pins the OTLP wire for Arize, Phoenix and generic
// exporters: a protobuf export answers with an empty protobuf ExportTraceServiceResponse, every
// span is stored, including one no LLM convention explains, and the trace rolls up.
func TestOTLPProtobufExportIsStoredAndAcknowledged(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	headers := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}
	for _, path := range []string{"/tracing/arize/v1/traces", "/tracing/arize", "/tracing/otel/v1/traces", "/tracing/otel"} {
		resp := env.do(fasthttp.MethodPost, path, headers, otlpTestExport(t))
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), "%s: %s", path, resp.Response.Body())
		assert.Equal(t, "application/x-protobuf", string(resp.Response.Header.ContentType()))
		var ack collectortrace.ExportTraceServiceResponse
		require.NoError(t, proto.Unmarshal(resp.Response.Body(), &ack))
		assert.Nil(t, ack.PartialSuccess, "nothing decodable is ever rejected")
	}

	spans, err := env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 3, "a repeated export stores each span once")
	byID := map[string]*logstore.TraceSpan{}
	for _, span := range spans {
		byID[span.SpanID] = span
	}
	llm := byID[otlpTestLLM]
	assert.Equal(t, logstore.TraceSpanKindLLM, llm.Kind)
	assert.Equal(t, otlpTestRoot, llm.ParentSpanID)
	assert.Equal(t, 17, llm.TotalTokens)
	assert.Equal(t, logstore.TraceSpanStatusError, llm.Status)
	assert.Equal(t, "rate limited", llm.Error)
	assert.Equal(t, "client", llm.AttributesParsed["otel.span.kind"])
	assert.Equal(t, logstore.TraceSourceArize, llm.Source, "the first route a span arrived on names its source")
	unknown := byID["1111111111111111"]
	assert.Equal(t, logstore.TraceSpanKindUnknown, unknown.Kind, "a span no convention explains is stored, not dropped")
	assert.Equal(t, "postgresql", unknown.AttributesParsed["db.system"])

	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Equal(t, "agent", trace.Name)
	assert.False(t, trace.InProgress)
	assert.Equal(t, 1, trace.ErrorCount)
}

// TestOTLPJSONExportUsesHexIDs pins OTLP/JSON, which is not plain protobuf JSON: ids are hex,
// 64-bit integers are strings, enums may be names. The answer is JSON.
func TestOTLPJSONExportUsesHexIDs(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	body := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"api"}}]},"scopeSpans":[{"scope":{"name":"ai"},"spans":[
		{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"ai.generateText.doGenerate","kind":"SPAN_KIND_CLIENT",
		 "startTimeUnixNano":"1700000000000000000","endTimeUnixNano":1700000001000000000,
		 "attributes":[{"key":"ai.operationId","value":{"stringValue":"ai.generateText.doGenerate"}},{"key":"ai.model.id","value":{"stringValue":"gpt-4o"}},
		   {"key":"ai.usage.promptTokens","value":{"intValue":"9"}},{"key":"ai.usage.completionTokens","value":{"intValue":3}},
		   {"key":"ai.response.msToFirstChunk","value":{"doubleValue":120.5}},{"key":"tags","value":{"arrayValue":{"values":[{"stringValue":"a"}]}}}],
		 "status":{"code":"STATUS_CODE_ERROR","message":"boom"},
		 "events":[{"name":"exception","timeUnixNano":"1700000000500000000","attributes":[{"key":"exception.message","value":{"stringValue":"boom"}}]}]}
	]}]}]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + traceTestKey}, []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	assert.Equal(t, "{}", string(resp.Response.Body()))
	assert.Equal(t, "application/json", string(resp.Response.Header.ContentType()))

	// The test key may create projects, so the resource's service.name becomes the project.
	project, err := env.config.GetTraceProjectByName(context.Background(), "api")
	require.NoError(t, err)
	spans, err := env.store.ListTraceSpans(context.Background(), project.ID, otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal(t, otlpTestLLM, span.SpanID)
	assert.Equal(t, logstore.TraceSpanKindLLM, span.Kind)
	assert.Equal(t, 12, span.TotalTokens)
	assert.InDelta(t, 1000, *span.DurationMs, 1e-6)
	assert.InDelta(t, 120.5, *span.TimeToFirstTokenMs, 1e-9)
	assert.Equal(t, logstore.TraceSpanStatusError, span.Status)
	assert.Equal(t, logstore.TraceSourceOTel, span.Source)
}

// TestOTLPSkipsSpansWithAllZeroIDs pins that an all-zero trace or span ID, which OTLP defines as
// invalid, is dropped like an empty one in both decoders, and that an all-zero parent is no parent.
func TestOTLPSkipsSpansWithAllZeroIDs(t *testing.T) {
	zeroTrace, zeroSpan := make([]byte, 16), make([]byte, 8)
	request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{TraceId: zeroTrace, SpanId: hexBytes(t, otlpTestRoot), Name: "zero trace"},
		{TraceId: hexBytes(t, otlpTestTrace), SpanId: zeroSpan, Name: "zero span"},
		{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), ParentSpanId: zeroSpan, Name: "kept"},
	}}}}}}
	resources, rejected := otlpResourcesOf(request)
	spans := resources[0].Spans
	require.Len(t, spans, 1)
	assert.Equal(t, 2, rejected, "spans with an all-zero trace or span id are counted as rejected")
	assert.Equal(t, "kept", spans[0].Name)
	assert.Empty(t, spans[0].ParentSpanID, "an all-zero parent is not a parent")

	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[
		{"traceId":"00000000000000000000000000000000","spanId":"` + otlpTestRoot + `","name":"zero trace"},
		{"traceId":"` + otlpTestTrace + `","spanId":"0000000000000000","name":"zero span"},
		{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","parentSpanId":"0000000000000000","name":"kept"}]}]}]}`
	resources, rejected, err := decodeOTLPJSON([]byte(body))
	require.NoError(t, err)
	require.Len(t, resources[0].Spans, 1)
	assert.Equal(t, 2, rejected)
	assert.Equal(t, "kept", resources[0].Spans[0].Name)
	assert.Empty(t, resources[0].Spans[0].ParentSpanID)
}

// TestOTLPAuthAndProjectRouting pins auth and project routing: no credential is a 401, the
// dashboard credentials in any header SDKs use are accepted, a malformed body is a 400, and the
// project comes from the request header, then the resource, then the default project.
func TestOTLPAuthAndProjectRouting(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	proto := map[string]string{"Content-Type": "application/x-protobuf"}

	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodPost, "/tracing/arize/v1/traces", proto, otlpTestExport(t)).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodPost, "/tracing/arize/v1/traces", map[string]string{"Authorization": "bf-tr-wrong"}, otlpTestExport(t)).Response.StatusCode())
	for _, header := range []string{"api_key", "arize-api-key", "x-api-key"} {
		resp := env.do(fasthttp.MethodPost, "/tracing/arize/v1/traces", map[string]string{"Content-Type": "application/x-protobuf", header: traceTestKey}, otlpTestExport(t))
		assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), header)
	}
	withKey := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", withKey, []byte{0xff, 0xff, 0xff}).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte("{not json")).Response.StatusCode())

	// A project the SDK names is made on first use.
	named := env.do(fasthttp.MethodPost, "/tracing/arize/v1/traces", withKey, otlpTestExport(t, otlpString("openinference.project.name", "support-bot"), otlpString("service.name", "api")))
	require.Equal(t, fasthttp.StatusOK, named.Response.StatusCode())
	project, err := env.config.GetTraceProjectByName(ctx, "support-bot")
	require.NoError(t, err)
	spans, err := env.store.ListTraceSpans(ctx, project.ID, otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, spans, 3)

	// An explicit project header wins over every resource attribute.
	explicit := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey, "x-project-name": "from-header"}
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", explicit, otlpTestExport(t, otlpString("service.name", "api"))).Response.StatusCode())
	headerProject, err := env.config.GetTraceProjectByName(ctx, "from-header")
	require.NoError(t, err)
	spans, err = env.store.ListTraceSpans(ctx, headerProject.ID, otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, spans, 3)
	// With no project named anywhere, spans go to the default project.
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", withKey, otlpTestExport(t)).Response.StatusCode())
	spans, err = env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, spans, 3)
}

// A project lookup that fails for an operational reason is retried by the exporter, not routed to
// another project: the export answers 503 and nothing lands in the default project.
func TestOTLPProjectLookupFailureIsRetried(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	env.config.lookupErr = map[string]error{"broken": errors.New("database went away")}
	headers := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, otlpTestExport(t, otlpString("openinference.project.name", "broken")))
	assert.Equal(t, fasthttp.StatusServiceUnavailable, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Empty(t, spans, "the spans did not fall through to the default project")
}

// The span rate is charged once for a whole export. Charged per project group, a retry would store
// the first group again and be refused on the second, every time. With a cap of three, a two-span
// export split across two projects leaves room for exactly one more span in the same second.
func TestOTLPRateIsChargedOncePerExport(t *testing.T) {
	clock := &fixedClock{at: time.Unix(1700000000, 0)}
	env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 3, Now: clock.Now})
	span := func(id string) string {
		return `{"traceId":"` + otlpTestTrace + `","spanId":"` + id + `","name":"step","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000"}`
	}
	resource := func(project, id string) string {
		return `{"resource":{"attributes":[{"key":"openinference.project.name","value":{"stringValue":"` + project + `"}}]},"scopeSpans":[{"spans":[` + span(id) + `]}]}`
	}
	headers := map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}
	body := `{"resourceSpans":[` + resource("alpha", "aaaaaaaaaaaaaaaa") + `,` + resource("beta", "bbbbbbbbbbbbbbbb") + `]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	one := func(id string) string { return `{"resourceSpans":[` + resource("alpha", id) + `]}` }
	resp = env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, []byte(one("cccccccccccccccc")))
	assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), "the export was charged two spans, not more: "+string(resp.Response.Body()))
	resp = env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, []byte(one("dddddddddddddddd")))
	assert.Equal(t, fasthttp.StatusTooManyRequests, resp.Response.StatusCode(), "the export was charged two spans, not fewer: "+string(resp.Response.Body()))
	for _, name := range []string{"alpha", "beta"} {
		project, err := env.config.GetTraceProjectByName(context.Background(), name)
		require.NoError(t, err, name)
		spans, err := env.store.ListTraceSpans(context.Background(), project.ID, otlpTestTrace)
		require.NoError(t, err)
		assert.NotEmpty(t, spans, name)
	}
}

// OTLP/JSON may send 64-bit integers as numbers. They are read exactly: a nanosecond timestamp is
// above 2^53, where a float64 would round it.
func TestOTLPJSONReadsLargeNumbersExactly(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"step",
		"startTimeUnixNano":1700000000000000001,"endTimeUnixNano":1700000001000000003}]}]}]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, int64(1700000000000000001), spans[0].StartTime.UnixNano())
	require.NotNil(t, spans[0].EndTime)
	assert.Equal(t, int64(1700000001000000003), spans[0].EndTime.UnixNano())
}

// OTLP/JSON follows ProtoJSON: a double may be a quoted number or "NaN", "Infinity" or "-Infinity",
// and a 64-bit integer may use exponent notation. Every form is read, and a value JSON cannot hold
// is stored as its ProtoJSON string, so the export is accepted whole.
func TestOTLPJSONReadsEveryProtoJSONNumberForm(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"step",
		"startTimeUnixNano":1.7e18,"endTimeUnixNano":"1.7000000015e18","attributes":[
		{"key":"quoted","value":{"doubleValue":"1.5"}},
		{"key":"nan","value":{"doubleValue":"NaN"}},
		{"key":"inf","value":{"doubleValue":"Infinity"}},
		{"key":"neg_inf","value":{"doubleValue":"-Infinity"}},
		{"key":"plain","value":{"doubleValue":2.25}},
		{"key":"exp_int","value":{"intValue":1e2}},
		{"key":"exp_int_string","value":{"intValue":"1e2"}}]}]}]}]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, int64(1_700_000_000_000_000_000), spans[0].StartTime.UnixNano())
	require.NotNil(t, spans[0].EndTime)
	assert.Equal(t, int64(1_700_000_001_500_000_000), spans[0].EndTime.UnixNano())
	attributes := spans[0].AttributesParsed
	assert.EqualValues(t, 1.5, attributes["quoted"])
	assert.Equal(t, "NaN", attributes["nan"])
	assert.Equal(t, "Infinity", attributes["inf"])
	assert.Equal(t, "-Infinity", attributes["neg_inf"])
	assert.EqualValues(t, 2.25, attributes["plain"])
	assert.EqualValues(t, 100, attributes["exp_int"])
	assert.EqualValues(t, 100, attributes["exp_int_string"])
}

// An integer in exponent form whose exponent no 64-bit value can need is refused before it is
// expanded, so a short value cannot make the parser build a huge number. Exact values in range are
// still read.
func TestOTLPJSONUintRefusesAHugeExponentCheaply(t *testing.T) {
	assert.Equal(t, uint64(1_700_000_000_000_000_000), otlpJSONUint("1.7e18"))
	assert.Equal(t, uint64(100), otlpJSONUint(json.Number("1e2")))
	// A long spelling of a small value is still that value; only the text that stays long once
	// insignificant zeros are dropped is refused.
	assert.Equal(t, uint64(100), otlpJSONUint("1."+strings.Repeat("0", 70)+"e2"))
	assert.Equal(t, uint64(100), otlpJSONUint(strings.Repeat("0", 70)+"1e2"))
	assert.Zero(t, otlpJSONUint("1."+strings.Repeat("0", 70)+"1e2"))
	// Out-of-range values are refused without expanding them: expanding 1e1000000 allocates
	// hundreds of kilobytes, so a small constant bound separates the two without a clock.
	outOfRange := []string{"1e1000000", "1e-1000000", "1p1000000", "1p-1000000", "0x1p1000000"}
	for _, input := range outOfRange {
		assert.Zero(t, otlpJSONUint(input), input)
	}
	allocations := testing.AllocsPerRun(10, func() {
		for _, input := range outOfRange {
			otlpJSONUint(input)
		}
	})
	assert.Less(t, allocations, 30.0, "out-of-range values are refused without expanding them")
}

// TestOTLPTimeKeepsTheFullUnsignedRange pins that a nanosecond timestamp above the signed 64-bit
// range stays positive instead of wrapping to a pre-epoch time.
func TestOTLPTimeKeepsTheFullUnsignedRange(t *testing.T) {
	assert.True(t, otlpTime(0).IsZero())
	assert.Equal(t, time.Unix(1_700_000_000, 5).UTC(), otlpTime(1_700_000_000_000_000_005))
	for _, nano := range []uint64{1 << 63, math.MaxUint64} {
		assert.Equal(t, time.Unix(int64(nano/1e9), int64(nano%1e9)).UTC(), otlpTime(nano), nano)
		assert.True(t, otlpTime(nano).After(time.Unix(0, 0)), "%d is after the epoch", nano)
	}
	assert.True(t, otlpTime(otlpJSONUint("18446744073709551615")).After(time.Unix(0, 0)), "the JSON path reads the same boundary")
}

// BenchmarkOTLPJSONUint measures reading 64-bit integers in the forms ProtoJSON allows, and the cost
// of refusing one with an exponent far out of range.
func BenchmarkOTLPJSONUint(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"plain", "1700000000000000000"},
		{"exponent", "1.7e18"},
		{"huge_exponent", "1e100000"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				otlpJSONUint(tc.text)
			}
		})
	}
}

// A protobuf double that JSON cannot hold, at any depth, is stored as its ProtoJSON string rather
// than failing the whole export.
func TestOTLPProtobufKeepsNonFiniteDoubles(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	double := func(v float64) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v}}
	}
	request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
		TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), Name: "step", StartTimeUnixNano: 1_700_000_000_000_000_000,
		Attributes: []*commonpb.KeyValue{
			{Key: "nan", Value: double(math.NaN())},
			{Key: "nested", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{double(math.Inf(-1)), double(0.5)}}}}},
		},
	}}}}}}}
	body, err := proto.Marshal(request)
	require.NoError(t, err)
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}, body)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "NaN", spans[0].AttributesParsed["nan"])
	assert.Equal(t, []any{"-Infinity", 0.5}, spans[0].AttributesParsed["nested"])
}

// Span links, which connect a span to spans of other traces, are kept on the span with their ids
// and attributes, from both the protobuf and the JSON encoding.
func TestOTLPKeepsSpanLinks(t *testing.T) {
	const linkedTrace, linkedSpan = "11111111111111111111111111111111", "2222222222222222"
	want := []any{map[string]any{"trace_id": linkedTrace, "span_id": linkedSpan, "attributes": map[string]any{"batch.index": "3"}}}

	t.Run("protobuf", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), Name: "worker", StartTimeUnixNano: 1_700_000_000_000_000_000,
			Links: []*tracepb.Span_Link{{TraceId: hexBytes(t, linkedTrace), SpanId: hexBytes(t, linkedSpan), Attributes: []*commonpb.KeyValue{otlpString("batch.index", "3")}}},
		}}}}}}}
		body, err := proto.Marshal(request)
		require.NoError(t, err)
		resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}, body)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		assert.Equal(t, want, spans[0].AttributesParsed["links"])
	})

	t.Run("json", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"worker","startTimeUnixNano":"1700000000000000000",
			"links":[{"traceId":"` + linkedTrace + `","spanId":"` + linkedSpan + `","attributes":[{"key":"batch.index","value":{"stringValue":"3"}}]}]}]}]}]}`
		resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		assert.Equal(t, want, spans[0].AttributesParsed["links"])
	})
}

// An export that holds a span without an id is answered 200 with partial_success.rejected_spans set
// to the number of spans dropped, in the request's encoding; the valid span is stored. An export
// whose spans are all accepted carries no partial_success.
func TestOTLPExportReportsTheSpansItRejects(t *testing.T) {
	t.Run("protobuf", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		headers := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}
		mixed, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), Name: "kept", StartTimeUnixNano: 1_700_000_000_000_000_000},
			{TraceId: hexBytes(t, otlpTestTrace), Name: "no span id", StartTimeUnixNano: 1_700_000_000_000_000_000},
		}}}}}})
		require.NoError(t, err)
		resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, mixed)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var answer collectortrace.ExportTraceServiceResponse
		require.NoError(t, proto.Unmarshal(resp.Response.Body(), &answer))
		require.NotNil(t, answer.PartialSuccess, "the dropped span is reported")
		assert.Equal(t, int64(1), answer.PartialSuccess.RejectedSpans)
		spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
		require.NoError(t, err)
		assert.Len(t, spans, 1, "the valid span is stored")

		resp = env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, otlpTestExport(t))
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		assert.Empty(t, resp.Response.Body(), "an export that lost nothing carries no partial_success")
	})

	t.Run("json", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		headers := map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}
		body := `{"resourceSpans":[{"scopeSpans":[{"spans":[
			{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"kept","startTimeUnixNano":"1700000000000000000"},
			{"traceId":"` + otlpTestTrace + `","name":"no span id","startTimeUnixNano":"1700000000000000000"}]}]}]}`
		resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, []byte(body))
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var answer map[string]any
		require.NoError(t, json.Unmarshal(resp.Response.Body(), &answer))
		partial, _ := answer["partialSuccess"].(map[string]any)
		require.NotNil(t, partial, "the dropped span is reported: "+string(resp.Response.Body()))
		assert.EqualValues(t, "1", partial["rejectedSpans"], "int64 fields are JSON strings")
		spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
		require.NoError(t, err)
		assert.Len(t, spans, 1, "the valid span is stored")

		resp = env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, otlpTestJSONExport())
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		assert.Equal(t, "{}", string(resp.Response.Body()), "an export that lost nothing carries no partial_success")
	})
}

// A span whose trace, span or parent ID is wider than the trace store keeps is left out like a span
// with no ID, and counted in partial_success.rejected_spans: the exporter is not told to retry it,
// and it spends none of the key's span cap. The valid span of the export is stored.
func TestOTLPExportRejectsSpansWithOversizedIDs(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	t.Run("protobuf", func(t *testing.T) {
		for name, bad := range map[string]*tracepb.Span{
			"trace id":  {TraceId: bytes.Repeat([]byte{1}, 65), SpanId: hexBytes(t, otlpTestRoot), Name: "bad"},
			"span id":   {TraceId: hexBytes(t, otlpTestTrace), SpanId: bytes.Repeat([]byte{1}, 65), Name: "bad"},
			"parent id": {TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestRoot), ParentSpanId: bytes.Repeat([]byte{1}, 65), Name: "bad"},
		} {
			t.Run(name, func(t *testing.T) {
				env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 1})
				body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
					{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), Name: "kept", StartTimeUnixNano: 1_700_000_000_000_000_000}, bad,
				}}}}}})
				require.NoError(t, err)
				resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}, body)
				require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
				var answer collectortrace.ExportTraceServiceResponse
				require.NoError(t, proto.Unmarshal(resp.Response.Body(), &answer))
				require.NotNil(t, answer.PartialSuccess, "the oversized span is reported")
				assert.Equal(t, int64(1), answer.PartialSuccess.RejectedSpans)
				spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
				require.NoError(t, err)
				assert.Len(t, spans, 1, "the valid span is stored within a cap of one span")
			})
		}
	})
	t.Run("json", func(t *testing.T) {
		for name, bad := range map[string]string{
			"trace id":  `{"traceId":"` + long(129) + `","spanId":"` + otlpTestRoot + `","name":"bad"}`,
			"span id":   `{"traceId":"` + otlpTestTrace + `","spanId":"` + long(129) + `","name":"bad"}`,
			"parent id": `{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestRoot + `","parentSpanId":"` + long(129) + `","name":"bad"}`,
		} {
			t.Run(name, func(t *testing.T) {
				env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 1})
				body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"kept","startTimeUnixNano":"1700000000000000000"},` + bad + `]}]}]}`
				resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
				require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
				var answer map[string]any
				require.NoError(t, json.Unmarshal(resp.Response.Body(), &answer))
				partial, _ := answer["partialSuccess"].(map[string]any)
				require.NotNil(t, partial, "the oversized span is reported: "+string(resp.Response.Body()))
				assert.EqualValues(t, "1", partial["rejectedSpans"])
				spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
				require.NoError(t, err)
				assert.Len(t, spans, 1, "the valid span is stored within a cap of one span")
			})
		}
	})
}

// A numeric enum sent as an integral decimal or exponent number reads as that integer, so
// status.code 2e0 is an error and kind 3.0 is a client span. A number with a fraction, or outside
// the int32 range, reads as unset.
func TestOTLPJSONEnumReadsIntegralDecimalForms(t *testing.T) {
	for number, want := range map[string]int{"2": 2, "2e0": 2, "3.0": 3, "0.3e1": 3, "2.5": 0, "1e12": 0, "-1e12": 0, "4.0000": 4} {
		assert.Equal(t, want, otlpJSONEnum(json.Number(number), otlpJSONSpanKindNames), number)
	}
	env := newTraceIngestTestEnv(t)
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + otlpTestTrace + `","spanId":"` + otlpTestLLM + `","name":"call","kind":3.0,
		"startTimeUnixNano":"1700000000000000000","status":{"code":2e0,"message":"boom"}}]}]}]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, logstore.TraceSpanStatusError, spans[0].Status, "status.code 2e0 is an error")
	assert.Equal(t, "client", spans[0].AttributesParsed["otel.span.kind"], "kind 3.0 is a client span")
}

// otlpTestJSONExport is an OTLP/JSON export of three spans of one trace.
func otlpTestJSONExport() []byte {
	span := func(id string) string {
		return `{"traceId":"` + otlpTestTrace + `","spanId":"` + id + `","name":"step","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000"}`
	}
	return []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[` + span("aaaaaaaaaaaaaaaa") + `,` + span("bbbbbbbbbbbbbbbb") + `,` + span("cccccccccccccccc") + `]}]}]}`)
}

// An OTLP export that fails is answered as the OTLP/HTTP specification requires: the HTTP status,
// a google.rpc.Status body in the request's encoding with the matching Content-Type, and
// Retry-After on a rate-limited export.
func TestOTLPErrorsAreStatusMessages(t *testing.T) {
	encodings := []struct {
		name        string
		contentType string
		export      func(*testing.T) []byte
		malformed   []byte
		decode      func([]byte, *spb.Status) error
	}{
		{"protobuf", "application/x-protobuf", func(t *testing.T) []byte { return otlpTestExport(t) }, []byte{0xff, 0xff, 0xff}, func(b []byte, st *spb.Status) error { return proto.Unmarshal(b, st) }},
		{"json", "application/json", func(*testing.T) []byte { return otlpTestJSONExport() }, []byte("{not json"), func(b []byte, st *spb.Status) error { return protojson.Unmarshal(b, st) }},
	}
	for _, encoding := range encodings {
		t.Run(encoding.name, func(t *testing.T) {
			// The admission clock is fixed, so both exports count in one rate window.
			clock := &fixedClock{at: time.Unix(1700000000, 0)}
			env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 3, Now: clock.Now})
			// check sends one export and asserts the status, the Content-Type and a Status body.
			check := func(name string, headers map[string]string, body []byte, wantHTTP int, wantCode codes.Code) *fasthttp.RequestCtx {
				t.Helper()
				headers["Content-Type"] = encoding.contentType
				resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, body)
				require.Equal(t, wantHTTP, resp.Response.StatusCode(), name+": "+string(resp.Response.Body()))
				assert.Equal(t, encoding.contentType, string(resp.Response.Header.ContentType()), name)
				status := &spb.Status{}
				require.NoError(t, encoding.decode(resp.Response.Body(), status), name+": the body is a Status message")
				assert.Equal(t, int32(wantCode), status.GetCode(), name)
				assert.NotEmpty(t, status.GetMessage(), name)
				return resp
			}
			check("malformed body", map[string]string{"Authorization": traceTestKey}, encoding.malformed, fasthttp.StatusBadRequest, codes.InvalidArgument)
			check("bad credential", map[string]string{"Authorization": "bf-tr-wrong"}, encoding.export(t), fasthttp.StatusUnauthorized, codes.Unauthenticated)
			first := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": encoding.contentType, "Authorization": traceTestKey}, encoding.export(t))
			require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode(), string(first.Response.Body()))
			limited := check("rate limited", map[string]string{"Authorization": traceTestKey}, encoding.export(t), fasthttp.StatusTooManyRequests, codes.ResourceExhausted)
			assert.Equal(t, "1", string(limited.Response.Header.Peek("Retry-After")))
			clock.Advance(time.Second)
			next := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": encoding.contentType, "Authorization": traceTestKey}, encoding.export(t))
			assert.Equal(t, fasthttp.StatusOK, next.Response.StatusCode(), "the next second opens a new rate window: "+string(next.Response.Body()))
		})
	}
}

// fixedClock is a clock a test holds still and moves by hand.
type fixedClock struct {
	mu sync.Mutex
	at time.Time
}

// Now returns the held time.
func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

// Advance moves the held time forward by d.
func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// Every other Langfuse route stores into the key's default project, so the Langfuse OTLP route does
// too: an x-project-name header there would split a trace's spans from its scores.
func TestLangfuseOTLPIgnoresTheProjectHeader(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	headers := langfuseAuth()
	headers["Content-Type"], headers["x-project-name"] = "application/x-protobuf", "elsewhere"
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/otel/v1/traces", headers, otlpTestExport(t))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, spans, 3, "the spans land in the key's default project")
	_, err = env.config.GetTraceProjectByName(context.Background(), "elsewhere")
	assert.Error(t, err, "no project is made from the header")
}

// TestOTLPOverGRPC pins the gRPC transport: an export with the key in call metadata is stored
// through the same path as HTTP, and a missing key is Unauthenticated, which exporters do not retry.
func TestOTLPOverGRPC(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewTraceIngestGRPCServer(env.handler, logger)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	client := collectortrace.NewTraceServiceClient(conn)
	var request collectortrace.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(otlpTestExport(t), &request))

	_, err = client.Export(context.Background(), &request)
	require.Error(t, err)
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	// arize-otel sends the key as api_key metadata, with gzip.
	ctx := metadata.AppendToOutgoingContext(context.Background(), "api_key", traceTestKey, "space_id", "bifrost")
	response, err := client.Export(ctx, &request, grpc.UseCompressor("gzip"))
	require.NoError(t, err)
	assert.Nil(t, response.PartialSuccess)
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, spans, 3)

	bearer := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+traceTestKey, "x-project-name", "grpc-project")
	_, err = client.Export(bearer, &request)
	require.NoError(t, err, "a project named in metadata is made on first use")

	// A span with no span id is left out and counted, as on the HTTP route.
	mixed := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, otlpTestLLM), Name: "kept", StartTimeUnixNano: 1_700_000_000_000_000_000},
		{TraceId: hexBytes(t, otlpTestTrace), Name: "no span id", StartTimeUnixNano: 1_700_000_000_000_000_000},
	}}}}}}
	response, err = client.Export(ctx, mixed)
	require.NoError(t, err)
	require.NotNil(t, response.PartialSuccess, "the dropped span is reported")
	assert.Equal(t, int64(1), response.PartialSuccess.RejectedSpans)
}

// Stop waits for in-flight exports only up to its deadline, then closes them, so a slow export
// cannot hold up shutdown.
func TestTraceIngestGRPCStopForcesAfterDeadline(t *testing.T) {
	started := make(chan struct{})
	grpcServer := grpc.NewServer()
	grpcServer.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Blocking",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Stream",
			ServerStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				close(started)
				<-stream.Context().Done()
				return stream.Context().Err()
			},
		}},
	}, struct{}{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = grpcServer.Serve(listener) }()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	stream, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ServerStreams: true}, "/test.Blocking/Stream")
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(&emptypb.Empty{}))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the export never started")
	}

	server := &TraceIngestGRPCServer{server: grpcServer}
	stopped := make(chan struct{})
	go func() {
		server.stop(10 * time.Millisecond)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not close the in-flight export after its deadline")
	}
}

// A client that connects and never sends the HTTP/2 preface does not hold up shutdown: the server
// gives up on the pending handshake within its connection timeout, so Stop returns inside the
// shutdown budget.
func TestGRPCStopDoesNotWaitForAConnectionThatNeverSendsAPreface(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewTraceIngestGRPCServer(env.handler, logger)
	go func() { _ = server.Serve(listener) }()

	idle, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer idle.Close()
	time.Sleep(200 * time.Millisecond) // the server has accepted the connection and started its handshake

	stopped := make(chan struct{})
	go func() {
		server.stop(10 * time.Millisecond)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("Stop waited on a connection that never sent a preface")
	}
}

// OTLP exporters retry RESOURCE_EXHAUSTED only when the status carries RetryInfo, so a rate-limited
// export says when to come back instead of being dropped.
func TestGRPCRateLimitCarriesRetryInfo(t *testing.T) {
	st := status.Convert(grpcIngestError(traceingest.ErrRateLimited))
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	var retry *errdetails.RetryInfo
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok {
			retry = info
		}
	}
	require.NotNil(t, retry, "RetryInfo makes the exporter retry")
	assert.Positive(t, retry.GetRetryDelay().AsDuration())
}

// Errors an exporter cannot cure by resending are not retryable statuses: an unstorable span is
// invalid, and a missing project is not found. Only the store failures stay Unavailable.
func TestGRPCIngestErrorsThatResendingCannotCureAreNotRetryable(t *testing.T) {
	cases := map[string]struct {
		err  error
		code codes.Code
	}{
		"invalid span":      {fmt.Errorf("%w: span part trace id is too long", traceingest.ErrInvalidSpan), codes.InvalidArgument},
		"project gone":      {traceingest.ErrProjectGone, codes.NotFound},
		"project not found": {fmt.Errorf("%w: %q", traceingest.ErrProjectNotFound, "x"), codes.NotFound},
		"store failure":     {errors.New("database went away"), codes.Unavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.code, status.Code(grpcIngestError(c.err)))
		})
	}
}

// A batch with more spans than the per-second cap is refused as invalid, which exporters do not
// retry, while a batch within the cap is stored.
func TestGRPCBatchOverRateLimitIsNotRetryable(t *testing.T) {
	env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 2})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewTraceIngestGRPCServer(env.handler, logger)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	client := collectortrace.NewTraceServiceClient(conn)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+traceTestKey)
	export := func(ids ...string) error {
		spans := make([]*tracepb.Span, 0, len(ids))
		for _, id := range ids {
			spans = append(spans, &tracepb.Span{TraceId: hexBytes(t, otlpTestTrace), SpanId: hexBytes(t, id), Name: "step", StartTimeUnixNano: 1_700_000_000_000_000_000})
		}
		_, err := client.Export(ctx, &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}})
		return err
	}
	err = export("aaaaaaaaaaaaaaa1", "aaaaaaaaaaaaaaa2", "aaaaaaaaaaaaaaa3")
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.NoError(t, export("bbbbbbbbbbbbbbb1", "bbbbbbbbbbbbbbb2"))
}

// keyedTraceAuthenticator accepts only requests carrying x-bf-api-key: scoped, as a principal
// limited to p1.
type keyedTraceAuthenticator struct{}

func (keyedTraceAuthenticator) AuthenticateTraceIngest(ctx *fasthttp.RequestCtx) (*traceingest.Principal, error) {
	if string(ctx.Request.Header.Peek("x-bf-api-key")) != "scoped" {
		return nil, traceingest.ErrUnauthorized
	}
	return &traceingest.Principal{ProjectIDs: []string{"p1"}, LogContent: true}, nil
}

// An installed authenticator decides gRPC exports too: with dashboard auth off, an export it
// refuses is refused, instead of acting as the admin.
func TestOTLPOverGRPCUsesTheInstalledAuthenticator(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	env.handler.SetCredentials(&fakeDashboardAuth{active: false})
	env.handler.SetAuthenticator(keyedTraceAuthenticator{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewTraceIngestGRPCServer(env.handler, logger)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	client := collectortrace.NewTraceServiceClient(conn)
	var request collectortrace.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(otlpTestExport(t), &request))

	_, err = client.Export(context.Background(), &request)
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "the authenticator refuses a call with no key")
	_, err = client.Export(metadata.AppendToOutgoingContext(context.Background(), "x-bf-api-key", "scoped"), &request)
	require.NoError(t, err)
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.NotEmpty(t, spans)
}

// TestOTLPDecodersCarryTheScopeVersion checks that the instrumentation scope's version reaches the
// mapper from both encodings: a Langfuse v4 metadata value that looks like a number is kept as the
// string it was sent as, while the same value from v5, which JSON-encodes every value, decodes.
func TestOTLPDecodersCarryTheScopeVersion(t *testing.T) {
	const v5Trace = "1f0e2d3c4b5a69788796a5b4c3d2e1f0"
	cases := []struct {
		traceID, version string
		want             any
	}{
		{otlpTestTrace, "4.0.0", "3"},
		{v5Trace, "5.1.0", float64(3)},
	}

	t.Run("protobuf", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		for _, c := range cases {
			request := &collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: "langfuse-sdk", Version: c.version},
				Spans: []*tracepb.Span{{
					TraceId: hexBytes(t, c.traceID), SpanId: hexBytes(t, otlpTestLLM), Name: "step", StartTimeUnixNano: 1_700_000_000_000_000_000,
					Attributes: []*commonpb.KeyValue{otlpString("langfuse.observation.type", "span"), otlpString("langfuse.trace.metadata.retries", "3")},
				}},
			}}}}}
			body, err := proto.Marshal(request)
			require.NoError(t, err)
			resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}, body)
			require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
			spans, err := env.store.ListTraceSpans(context.Background(), "p1", c.traceID)
			require.NoError(t, err)
			require.Len(t, spans, 1)
			assert.Equal(t, c.want, spans[0].MetadataParsed["retries"], "scope version %s", c.version)
		}
	})

	t.Run("json", func(t *testing.T) {
		env := newTraceIngestTestEnv(t)
		for _, c := range cases {
			body := `{"resourceSpans":[{"scopeSpans":[{"scope":{"name":"langfuse-sdk","version":"` + c.version + `"},"spans":[{"traceId":"` + c.traceID + `","spanId":"` + otlpTestLLM + `","name":"step","startTimeUnixNano":"1700000000000000000",
				"attributes":[{"key":"langfuse.observation.type","value":{"stringValue":"span"}},{"key":"langfuse.trace.metadata.retries","value":{"stringValue":"3"}}]}]}]}]}`
			resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", map[string]string{"Content-Type": "application/json", "Authorization": traceTestKey}, []byte(body))
			require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
			spans, err := env.store.ListTraceSpans(context.Background(), "p1", c.traceID)
			require.NoError(t, err)
			require.Len(t, spans, 1)
			assert.Equal(t, c.want, spans[0].MetadataParsed["retries"], "scope version %s", c.version)
		}
	})
}

// benchOTLPExport is a 10-span OpenInference export under traceID: an agent, model calls with
// messages and usage, and tool calls.
func benchOTLPExport(b testing.TB, traceID []byte) []byte {
	spans := make([]*tracepb.Span, 10)
	for i := range spans {
		spanID := []byte{0, 0, 0, 0, 0, 0, 1, byte(i + 1)}
		span := &tracepb.Span{TraceId: traceID, SpanId: spanID, Name: "ChatCompletion", Kind: tracepb.Span_SPAN_KIND_CLIENT,
			StartTimeUnixNano: 1_700_000_000_000_000_000 + uint64(i)*1_000_000, EndTimeUnixNano: 1_700_000_001_000_000_000,
			Attributes: []*commonpb.KeyValue{
				otlpString("openinference.span.kind", "LLM"), otlpString("llm.model_name", "gpt-4o"), otlpString("llm.provider", "openai"),
				otlpString("llm.input_messages.0.message.role", "system"), otlpString("llm.input_messages.0.message.content", "Answer from context."),
				otlpString("llm.input_messages.1.message.role", "user"), otlpString("llm.input_messages.1.message.content", "Who wrote Dune?"),
				otlpString("llm.output_messages.0.message.role", "assistant"), otlpString("llm.output_messages.0.message.content", "Frank Herbert."),
				otlpInt("llm.token_count.prompt", 18), otlpInt("llm.token_count.completion", 4), otlpString("session.id", "s-1"),
			}}
		if i > 0 {
			span.ParentSpanId = []byte{0, 0, 0, 0, 0, 0, 1, 1}
		}
		spans[i] = span
	}
	body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpString("service.name", "bench"), otlpString("telemetry.sdk.language", "python")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: &commonpb.InstrumentationScope{Name: "openinference.instrumentation.openai"}, Spans: spans}},
	}}})
	require.NoError(b, err)
	return body
}

// BenchmarkOTLPDecode measures turning a 10-span protobuf export into spans, with no store.
func BenchmarkOTLPDecode(b *testing.B) {
	body := benchOTLPExport(b, hexBytes(b, otlpTestTrace))
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if _, _, err := decodeOTLP(body, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkOTLPExport measures one acknowledged 10-span export through the router: auth, decode,
// map, group commit, fold and the SQLite writes. Each iteration is a new trace.
func BenchmarkOTLPExport(b *testing.B) {
	env := newTraceIngestTestEnv(b)
	headers := map[string]string{"Content-Type": "application/x-protobuf", "Authorization": traceTestKey}
	traceID := hexBytes(b, otlpTestTrace)
	b.ReportAllocs()
	i := uint64(0)
	for b.Loop() {
		i++
		binary.BigEndian.PutUint64(traceID[8:], i)
		resp := env.do(fasthttp.MethodPost, "/tracing/otel/v1/traces", headers, benchOTLPExport(b, traceID))
		if resp.Response.StatusCode() != fasthttp.StatusOK {
			b.Fatal(string(resp.Response.Body()))
		}
	}
}

// TestOTLPDecodeAllocationBudget fails when decoding an export starts to allocate more per span.
// Most of the count is the generated protobuf structs (three objects per attribute), not this code.
func TestOTLPDecodeAllocationBudget(t *testing.T) {
	body := benchOTLPExport(t, hexBytes(t, otlpTestTrace))
	var decodeErr error
	got := testing.AllocsPerRun(100, func() { _, _, decodeErr = decodeOTLP(body, false) })
	require.NoError(t, decodeErr, "the budget only counts a successful decode")
	assert.LessOrEqual(t, got, 940.0, "decoding a 10-span export allocates %.0f times", got)
}
