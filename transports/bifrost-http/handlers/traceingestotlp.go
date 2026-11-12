package handlers

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func init() {
	traceIngestAdapters = append(traceIngestAdapters, func(h *TraceIngestHandler, rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		// Arize AX and Phoenix. Their exporters post to the endpoint as given or append /v1/traces.
		arize := lib.ChainMiddlewares(func(ctx *fasthttp.RequestCtx) { h.receiveOTLP(ctx, logstore.TraceSourceArize, true) }, middlewares...)
		rt.POST(tracingPrefix+"/arize", arize)
		rt.POST(tracingPrefix+"/arize/v1/traces", arize)
		// Any other OTLP/HTTP exporter: OpenLLMetry, the Vercel AI SDK, MLflow, LangSmith's OTel export.
		otel := lib.ChainMiddlewares(func(ctx *fasthttp.RequestCtx) { h.receiveOTLP(ctx, logstore.TraceSourceOTel, true) }, middlewares...)
		rt.POST(tracingPrefix+"/otel", otel)
		rt.POST(tracingPrefix+"/otel/v1/traces", otel)
	})
}

// otlpResource is the spans of one OTLP resource, decoded.
type otlpResource struct {
	Attributes map[string]any
	Spans      []*traceingest.OTelSpan
}

// otlpCredential reads the tracing key from the headers OTLP exporters are configured with:
// Authorization (bare or Bearer), Arize's api_key, Phoenix's and Arize's alternatives.
func otlpCredential(ctx *fasthttp.RequestCtx) string {
	if credential := bearerCredential(string(ctx.Request.Header.Peek("Authorization"))); credential != "" {
		return credential
	}
	for _, name := range []string{"api_key", "arize-api-key", "x-api-key", "x-bf-tracing-key"} {
		if value := strings.TrimSpace(string(ctx.Request.Header.Peek(name))); value != "" {
			return value
		}
	}
	return ""
}

// receiveOTLP handles an OTLP/HTTP trace export, protobuf or JSON, for the given source. Every
// failure is answered as an OTLP Status message in the request's encoding. resourceNamesProject
// says whether a resource attribute may pick the project. It may for Arize and generic OTLP. It may
// not for Langfuse, whose key alone decides the project.
func (h *TraceIngestHandler) receiveOTLP(ctx *fasthttp.RequestCtx, source string, resourceNamesProject bool) {
	isJSON := strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "application/json")
	principal, err := h.authenticatePrincipal(ctx, otlpCredential(ctx))
	if err != nil {
		h.failOTLP(ctx, isJSON, err)
		return
	}
	resources, rejected, err := decodeOTLP(ctx.PostBody(), isJSON)
	if err != nil {
		// Only a body that cannot be decoded is refused. A span the mappers do not understand is
		// stored as it is; only a span with no trace or span id is left out, and the success
		// answer counts it in partial_success.rejected_spans.
		writeOTLPError(ctx, isJSON, fasthttp.StatusBadRequest, "malformed OTLP trace export: "+err.Error(), "")
		return
	}
	// A route whose resources name the project (Arize, generic OTel) also takes the project header.
	// The Langfuse route stores into the key's default project, as every other Langfuse route does.
	projectHeader := ""
	if resourceNamesProject {
		projectHeader = string(ctx.Request.Header.Peek("x-project-name"))
	}
	projects, err := h.ingestOTLP(ctx, principal, source, resources, projectHeader, resourceNamesProject)
	if err != nil {
		h.failOTLP(ctx, isJSON, err)
		return
	}
	h.forward(ctx, source, otlpForwardPath(source), projects...)
	writeOTLPTraceSuccess(ctx, isJSON, rejected)
}

// writeOTLPTraceSuccess answers an accepted trace export with 200. When spans were dropped for
// lacking an id, the response carries partial_success.rejected_spans with their count, in the
// request's encoding; with none dropped it is the empty success response.
func writeOTLPTraceSuccess(ctx *fasthttp.RequestCtx, isJSON bool, rejected int) {
	if rejected == 0 {
		writeOTLPSuccess(ctx, isJSON)
		return
	}
	response := &collectortrace.ExportTraceServiceResponse{PartialSuccess: &collectortrace.ExportTracePartialSuccess{RejectedSpans: int64(rejected)}}
	var body []byte
	var err error
	if isJSON {
		body, err = protojson.Marshal(response)
		ctx.SetContentType("application/json")
	} else {
		body, err = proto.Marshal(response)
		ctx.SetContentType("application/x-protobuf")
	}
	if err != nil {
		// The count is a plain integer, so encoding cannot fail; answer plain success if it does.
		writeOTLPSuccess(ctx, isJSON)
		return
	}
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBody(body)
}

// failOTLP answers an ingest error on an OTLP route with the status fail would send, as an OTLP
// Status message.
func (h *TraceIngestHandler) failOTLP(ctx *fasthttp.RequestCtx, isJSON bool, err error) {
	code, message, retryAfter := h.ingestErrorStatus(err)
	writeOTLPError(ctx, isJSON, code, message, retryAfter)
}

// writeOTLPError writes a failed OTLP/HTTP export's answer: the HTTP status with a
// google.rpc.Status body in the request's encoding (protobuf, or JSON for a JSON export) and the
// matching Content-Type, as the OTLP/HTTP specification requires of an error response.
func writeOTLPError(ctx *fasthttp.RequestCtx, isJSON bool, code int, message, retryAfter string) {
	status := &spb.Status{Code: int32(otlpGRPCCode(code)), Message: message}
	var body []byte
	var err error
	contentType := "application/x-protobuf"
	if isJSON {
		contentType = "application/json"
		body, err = protojson.Marshal(status)
	} else {
		body, err = proto.Marshal(status)
	}
	if err != nil {
		// A Status of a code and a string always marshals; answer the status alone if it does not.
		body = nil
	}
	if retryAfter != "" {
		ctx.Response.Header.Set("Retry-After", retryAfter)
	}
	ctx.SetStatusCode(code)
	ctx.SetContentType(contentType)
	ctx.SetBody(body)
}

// otlpGRPCCode is the gRPC status code that matches an HTTP status, for the code field of an OTLP
// error's Status message.
func otlpGRPCCode(httpStatus int) codes.Code {
	switch httpStatus {
	case fasthttp.StatusBadRequest:
		return codes.InvalidArgument
	case fasthttp.StatusUnauthorized:
		return codes.Unauthenticated
	case fasthttp.StatusForbidden:
		return codes.PermissionDenied
	case fasthttp.StatusNotFound:
		return codes.NotFound
	case fasthttp.StatusRequestEntityTooLarge:
		return codes.InvalidArgument
	case fasthttp.StatusTooManyRequests:
		return codes.ResourceExhausted
	case fasthttp.StatusNotImplemented:
		return codes.Unimplemented
	case fasthttp.StatusServiceUnavailable:
		return codes.Unavailable
	default:
		return codes.Unknown
	}
}

// otlpForwardPath is the path an OTLP export of this source is replayed to, below the upstream's
// base URL: the path the vendor's own SDK posts to.
func otlpForwardPath(source string) string {
	if source == logstore.TraceSourceLangfuse {
		return "/api/public/otel/v1/traces"
	}
	return "/v1/traces"
}

// otlpProjectAttributes are the resource attributes that name a project, strongest first.
var otlpProjectAttributes = []string{"openinference.project.name", "arize.project.name", "model_id", "service.name"}

// ingestOTLP stores decoded resources. Each resource goes to the project it names. explicitProject,
// from a request header, overrides every resource and must resolve. A name taken from a resource
// attribute is a hint: when the key cannot use it, the next hint is tried, then the key's default.
//
// attach, when given, is where Braintrust's x-bt-parent attaches the spans. Its experiment is set
// on every span that names none of its own, and the project it names is only looked up, never
// created; with ExistingOnly set the lookup matches the project's exact id only. Its trace and
// span ids, when it names an existing span, move every span of the export into that span's trace
// and its root spans under that span.
func (h *TraceIngestHandler) ingestOTLP(ctx *fasthttp.RequestCtx, principal *traceingest.Principal, source string, resources []otlpResource, explicitProject string, resourceNamesProject bool, attachTo ...otlpAttach) ([]*tables.TableTraceProject, error) {
	var attach otlpAttach
	if len(attachTo) > 0 {
		attach = attachTo[0]
	}
	experiment := attach.ExperimentID
	moved := attach.movedSpans(resources)
	storeCtx, cancel := ingestContext()
	defer cancel()
	byProject := make(map[string][]*traceingest.SpanPart)
	// The project each resource was admitted to, kept so the store step never resolves a project
	// again by its id: a project deleted in between would be recreated under that id as its name.
	admitted := make(map[string]*tables.TableTraceProject)
	for _, resource := range resources {
		if len(resource.Spans) == 0 {
			continue
		}
		candidates := []string{strings.TrimSpace(explicitProject)}
		if candidates[0] == "" {
			candidates = candidates[:0]
			for _, name := range otlpProjectAttributes {
				if !resourceNamesProject {
					break
				}
				if value, ok := resource.Attributes[name].(string); ok && strings.TrimSpace(value) != "" {
					candidates = append(candidates, value)
				}
			}
			candidates = append(candidates, "")
		}
		var projectID string
		var lastErr error
		for _, candidate := range candidates {
			var project *tables.TableTraceProject
			var err error
			if experiment != "" || attach.ExistingOnly {
				project, err = h.runtime.FindProject(storeCtx, principal, candidate)
				if err == nil && attach.ExistingOnly && project.ID != strings.TrimSpace(candidate) {
					// FindProject also matches a project's name; an id selector names an id.
					err = fmt.Errorf("%w: %q", traceingest.ErrProjectNotFound, candidate)
				}
			} else {
				project, err = h.resolveProject(ctx, storeCtx, principal, candidate)
			}
			if err == nil {
				projectID = project.ID
				admitted[projectID] = project
				break
			}
			if !errors.Is(err, traceingest.ErrForbidden) {
				// An operational failure, not a project this key cannot use: the exporter retries
				// instead of the spans landing in the next candidate project.
				return nil, err
			}
			lastErr = err
		}
		if projectID == "" {
			return nil, lastErr
		}
		attach.applyTo(resource.Spans, moved)
		for _, span := range resource.Spans {
			span.Resource = resource.Attributes
			part := traceingest.MapOTelSpan(span)
			if part.ExperimentID == "" {
				part.ExperimentID = experiment
			}
			byProject[projectID] = append(byProject[projectID], part)
		}
	}
	// The whole export is charged once against the rate limit, then stored project by project.
	total := 0
	for _, parts := range byProject {
		for _, part := range parts {
			// A part the store cannot hold is refused before it is charged to the key's cap.
			if err := part.Validate(); err != nil {
				return nil, err
			}
		}
		total += len(parts)
	}
	if err := h.runtime.Admit(principal, total); err != nil {
		return nil, err
	}
	projects := make([]*tables.TableTraceProject, 0, len(byProject))
	for projectID, parts := range byProject {
		project := admitted[projectID]
		if err := h.runtime.IngestAdmitted(storeCtx, principal, project, source, parts); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, nil
}

// otlpAttach says where an OTLP export attaches, from a Braintrust x-bt-parent. The header is set
// per exporter, so it covers every span that exporter sends, in whichever export each one arrives.
type otlpAttach struct {
	ExperimentID string // set on spans that name no experiment of their own
	ExistingOnly bool   // the project is looked up by this exact id, never by name and never created
	TraceID      string // the trace of an exported parent span; with SpanID, every span joins it
	SpanID       string // the exported parent span the export's root spans hang under
}

// otlpSpanKey names a span by its trace and span ids as the exporter sent them.
type otlpSpanKey struct{ traceID, spanID string }

// movedSpans lists, before any span is rewritten, the spans of every resource of the export that
// join the exported parent's trace, so a link between them can be told apart from one to a span
// that stays where it was. It is empty when the parent names no span.
func (a otlpAttach) movedSpans(resources []otlpResource) map[otlpSpanKey]bool {
	moved := make(map[otlpSpanKey]bool)
	if a.TraceID == "" || a.SpanID == "" {
		return moved
	}
	for _, resource := range resources {
		for _, span := range resource.Spans {
			moved[otlpSpanKey{span.TraceID, span.SpanID}] = true
		}
	}
	return moved
}

// applyTo moves every span of one resource into the exported parent's trace, and its root spans
// under the parent span. Parent links between exported spans are kept, so a child exported before
// its root (as a batch exporter does when the child ends first) joins the same trace and points at
// the root that arrives in a later export. A parent that names no span (an object only) leaves the
// ids alone. A link follows its target into the parent's trace when the target is one of the moved
// spans, in this resource or another, or when it names the span's own original trace; a link to
// anything else is left as sent.
func (a otlpAttach) applyTo(spans []*traceingest.OTelSpan, moved map[otlpSpanKey]bool) {
	if a.TraceID == "" || a.SpanID == "" {
		return
	}
	for _, span := range spans {
		if span.ParentSpanID == "" {
			span.ParentSpanID = a.SpanID
		}
		originalTrace := span.TraceID
		span.TraceID = a.TraceID
		for i := range span.Links {
			if span.Links[i].TraceID == originalTrace || moved[otlpSpanKey{span.Links[i].TraceID, span.Links[i].SpanID}] {
				span.Links[i].TraceID = a.TraceID
			}
		}
	}
}

// decodeOTLP decodes an ExportTraceServiceRequest. OTLP/JSON is not plain protobuf JSON: ids are
// hex, not base64, and enums may be numbers, so it is decoded by hand. The count is the spans left
// out for lacking a trace or span id, or holding an ID wider than the trace store keeps.
func decodeOTLP(body []byte, isJSON bool) ([]otlpResource, int, error) {
	if isJSON {
		return decodeOTLPJSON(body)
	}
	var request collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &request); err != nil {
		return nil, 0, err
	}
	resources, rejected := otlpResourcesOf(&request)
	return resources, rejected, nil
}

// otlpResourcesOf converts a decoded OTLP export into Bifrost's span shape. The count is the spans
// left out for lacking a trace or span id.
func otlpResourcesOf(request *collectortrace.ExportTraceServiceRequest) ([]otlpResource, int) {
	rejected := 0
	resources := make([]otlpResource, 0, len(request.ResourceSpans))
	for _, resourceSpans := range request.ResourceSpans {
		resource := otlpResource{Attributes: otlpAttributes(resourceSpans.GetResource().GetAttributes())}
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			scope := scopeSpans.GetScope().GetName()
			for _, span := range scopeSpans.Spans {
				if len(span.TraceId) == 0 || len(span.SpanId) == 0 {
					rejected++
					continue
				}
				decoded := &traceingest.OTelSpan{
					TraceID: hex.EncodeToString(span.TraceId), SpanID: hex.EncodeToString(span.SpanId), ParentSpanID: hex.EncodeToString(span.ParentSpanId),
					Name: span.Name, Kind: otlpSpanKind(int(span.Kind)), Scope: scope, Attributes: otlpAttributes(span.Attributes),
					StartTime: otlpTime(span.StartTimeUnixNano), EndTime: otlpTime(span.EndTimeUnixNano),
					StatusError: span.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR, StatusMessage: span.GetStatus().GetMessage(),
				}
				if !decoded.IDsFit() {
					rejected++
					continue
				}
				for _, event := range span.Events {
					decoded.Events = append(decoded.Events, traceingest.OTelEvent{Name: event.Name, Time: otlpTime(event.TimeUnixNano), Attributes: otlpAttributes(event.Attributes)})
				}
				for _, link := range span.Links {
					decoded.Links = append(decoded.Links, traceingest.OTelLink{TraceID: hex.EncodeToString(link.TraceId), SpanID: hex.EncodeToString(link.SpanId), Attributes: otlpAttributes(link.Attributes)})
				}
				resource.Spans = append(resource.Spans, decoded)
			}
		}
		resources = append(resources, resource)
	}
	return resources, rejected
}

func otlpTime(unixNano uint64) time.Time {
	if unixNano == 0 {
		return time.Time{}
	}
	// Split before converting: int64(unixNano) wraps negative above the signed range.
	return time.Unix(int64(unixNano/1e9), int64(unixNano%1e9)).UTC()
}

var otlpSpanKinds = map[int]string{1: "internal", 2: "server", 3: "client", 4: "producer", 5: "consumer"}

func otlpSpanKind(kind int) string { return otlpSpanKinds[kind] }

func otlpAttributes(attributes []*commonpb.KeyValue) map[string]any {
	if len(attributes) == 0 {
		return nil
	}
	values := make(map[string]any, len(attributes))
	for _, attribute := range attributes {
		values[attribute.Key] = otlpValue(attribute.Value)
	}
	return values
}

func otlpValue(value *commonpb.AnyValue) any {
	switch v := value.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return v.StringValue
	case *commonpb.AnyValue_BoolValue:
		return v.BoolValue
	case *commonpb.AnyValue_IntValue:
		return v.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return otlpDouble(v.DoubleValue)
	case *commonpb.AnyValue_ArrayValue:
		list := make([]any, len(v.ArrayValue.GetValues()))
		for i, item := range v.ArrayValue.GetValues() {
			list[i] = otlpValue(item)
		}
		return list
	case *commonpb.AnyValue_KvlistValue:
		return otlpAttributes(v.KvlistValue.GetValues())
	case *commonpb.AnyValue_BytesValue:
		return base64.StdEncoding.EncodeToString(v.BytesValue)
	}
	return nil
}

// otlpDouble returns a double as stored: a finite value as it is, NaN and the infinities as their
// ProtoJSON strings, since JSON has no number for them.
func otlpDouble(value float64) any {
	switch {
	case math.IsNaN(value):
		return "NaN"
	case math.IsInf(value, 1):
		return "Infinity"
	case math.IsInf(value, -1):
		return "-Infinity"
	}
	return value
}

// OTLP/JSON shapes. Field names are lowerCamelCase per the OTLP spec; 64-bit integers arrive as
// strings or numbers, and enums as numbers or names.
type otlpJSONRequest struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []otlpJSONKeyValue `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Spans []otlpJSONSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

type otlpJSONSpan struct {
	TraceID           string             `json:"traceId"`
	SpanID            string             `json:"spanId"`
	ParentSpanID      string             `json:"parentSpanId"`
	Name              string             `json:"name"`
	Kind              any                `json:"kind"`
	StartTimeUnixNano any                `json:"startTimeUnixNano"`
	EndTimeUnixNano   any                `json:"endTimeUnixNano"`
	Attributes        []otlpJSONKeyValue `json:"attributes"`
	Status            struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"status"`
	Events []struct {
		Name         string             `json:"name"`
		TimeUnixNano any                `json:"timeUnixNano"`
		Attributes   []otlpJSONKeyValue `json:"attributes"`
	} `json:"events"`
	Links []struct {
		TraceID    string             `json:"traceId"`
		SpanID     string             `json:"spanId"`
		Attributes []otlpJSONKeyValue `json:"attributes"`
	} `json:"links"`
}

type otlpJSONKeyValue struct {
	Key   string        `json:"key"`
	Value otlpJSONValue `json:"value"`
}

type otlpJSONValue struct {
	StringValue *string `json:"stringValue"`
	BoolValue   *bool   `json:"boolValue"`
	IntValue    any     `json:"intValue"`
	DoubleValue any     `json:"doubleValue"`
	BytesValue  *string `json:"bytesValue"`
	ArrayValue  *struct {
		Values []otlpJSONValue `json:"values"`
	} `json:"arrayValue"`
	KvlistValue *struct {
		Values []otlpJSONKeyValue `json:"values"`
	} `json:"kvlistValue"`
}

func (v otlpJSONValue) value() any {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.BoolValue != nil:
		return *v.BoolValue
	case v.IntValue != nil:
		return int64(otlpJSONUint(v.IntValue))
	case v.DoubleValue != nil:
		return otlpJSONDouble(v.DoubleValue)
	case v.BytesValue != nil:
		return *v.BytesValue
	case v.ArrayValue != nil:
		list := make([]any, len(v.ArrayValue.Values))
		for i, item := range v.ArrayValue.Values {
			list[i] = item.value()
		}
		return list
	case v.KvlistValue != nil:
		return otlpJSONAttributes(v.KvlistValue.Values)
	}
	return nil
}

func otlpJSONAttributes(attributes []otlpJSONKeyValue) map[string]any {
	if len(attributes) == 0 {
		return nil
	}
	values := make(map[string]any, len(attributes))
	for _, attribute := range attributes {
		values[attribute.Key] = attribute.Value.value()
	}
	return values
}

// otlpJSONDouble reads a double in any ProtoJSON form: a JSON number, a quoted number, or "NaN",
// "Infinity" or "-Infinity". An unreadable value is nil.
func otlpJSONDouble(value any) any {
	var text string
	switch v := value.(type) {
	case json.Number:
		text = string(v)
	case string:
		text = strings.TrimSpace(v)
	case float64:
		return otlpDouble(v)
	default:
		return nil
	}
	switch text {
	case "NaN", "Infinity", "-Infinity":
		return text
	}
	parsed, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil
	}
	return otlpDouble(parsed)
}

const (
	maxOTLPIntegerText     = 64 // longest integer text read in exponent or decimal form
	maxOTLPIntegerExponent = 64 // largest exponent magnitude read
)

// otlpJSONUint reads a 64-bit integer sent as a JSON string or number, in plain or exponent
// notation ("1.7e18"), without passing it through a float64. Negative ints wrap, which int64() of
// the result undoes.
func otlpJSONUint(value any) uint64 {
	var text string
	switch v := value.(type) {
	case string:
		text = strings.TrimSpace(v)
	case json.Number:
		text = string(v)
	case float64:
		return uint64(int64(v))
	default:
		return 0
	}
	if n, err := strconv.ParseUint(text, 10, 64); err == nil {
		return n
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return uint64(n)
	}
	// Exponent or decimal notation of an integral value, read exactly. A uint64 has 20 digits, so an
	// exponent far past that, or a text far longer, cannot be a value in range: it is refused before
	// big.Rat expands it, which would cost time and memory that grow with the exponent.
	text = trimInsignificantZeros(text)
	if len(text) > maxOTLPIntegerText {
		return 0
	}
	// big.Rat also reads binary exponents ("1p1000000") and other bases, which the exponent guard
	// below does not see. ProtoJSON numbers use digits, a sign, a point and e or E only.
	if strings.ContainsFunc(text, func(r rune) bool { return !strings.ContainsRune("0123456789+-.eE", r) }) {
		return 0
	}
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(text[i+1:])
		if err != nil || exponent > maxOTLPIntegerExponent || exponent < -maxOTLPIntegerExponent {
			return 0
		}
	}
	exact, ok := new(big.Rat).SetString(text)
	if !ok || !exact.IsInt() {
		return 0
	}
	n := exact.Num()
	if n.IsUint64() {
		return n.Uint64()
	}
	if n.IsInt64() {
		return uint64(n.Int64())
	}
	return 0
}

// trimInsignificantZeros drops the zeros of a decimal number that do not change its value: the
// leading ones of the integer part and the trailing ones of the fraction ("1.000e2" reads as
// "1e2"), so a long spelling of a small value is not mistaken for an oversized one. An exponent
// is kept as written. Text that is not plain digits around one point is returned unchanged.
func trimInsignificantZeros(text string) string {
	sign := ""
	if text != "" && (text[0] == '+' || text[0] == '-') {
		sign, text = text[:1], text[1:]
	}
	mantissa, exponent := text, ""
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		mantissa, exponent = text[:i], text[i:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	fraction = strings.TrimRight(fraction, "0")
	if fraction != "" {
		whole += "." + fraction
	}
	return sign + whole + exponent
}

// otlpJSONEnum reads an enum sent as a number or as its name ("SPAN_KIND_CLIENT", "STATUS_CODE_ERROR").
func otlpJSONEnum(value any, names map[string]int) int {
	switch v := value.(type) {
	case json.Number:
		return otlpJSONIntegralEnum(v)
	case float64:
		return int(v)
	case string:
		return names[v]
	}
	return 0
}

// otlpJSONIntegralEnum converts a JSON number to an enum value. Plain integers convert exactly;
// decimal and exponent forms (2e0, 3.0) convert when they denote an integer. A number with a
// fraction, or outside the int32 range, is unset (0).
func otlpJSONIntegralEnum(number json.Number) int {
	if n, err := number.Int64(); err == nil {
		if n < math.MinInt32 || n > math.MaxInt32 {
			return 0
		}
		return int(n)
	}
	f, err := strconv.ParseFloat(number.String(), 64)
	if err != nil || f != math.Trunc(f) || f < math.MinInt32 || f > math.MaxInt32 {
		return 0
	}
	return int(f)
}

// otlpJSON decodes OTLP/JSON keeping numbers as json.Number. OTLP sends 64-bit integers (timestamps,
// int attributes) as numbers or strings; decoded into float64, a nanosecond timestamp would round.
var otlpJSON = sonic.Config{UseNumber: true}.Froze()

var (
	otlpJSONSpanKindNames   = map[string]int{"SPAN_KIND_INTERNAL": 1, "SPAN_KIND_SERVER": 2, "SPAN_KIND_CLIENT": 3, "SPAN_KIND_PRODUCER": 4, "SPAN_KIND_CONSUMER": 5}
	otlpJSONStatusCodeNames = map[string]int{"STATUS_CODE_OK": 1, "STATUS_CODE_ERROR": 2}
)

// otlpJSONID normalises a trace or span id. The spec says hex; some exporters send base64, the
// plain protobuf JSON form, so an id that is not hex of a valid length is tried as base64.
func otlpJSONID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if (len(id) == 32 || len(id) == 16) && isHex(id) {
		return strings.ToLower(id)
	}
	if raw, err := base64.StdEncoding.DecodeString(id); err == nil && (len(raw) == 16 || len(raw) == 8) {
		return hex.EncodeToString(raw)
	}
	return id
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// decodeOTLPJSON decodes an OTLP/JSON export and counts the spans left out for lacking a trace or
// span id, or holding an ID wider than the trace store keeps.
func decodeOTLPJSON(body []byte) ([]otlpResource, int, error) {
	var request otlpJSONRequest
	if err := otlpJSON.Unmarshal(body, &request); err != nil {
		return nil, 0, fmt.Errorf("invalid JSON: %w", err)
	}
	rejected := 0
	resources := make([]otlpResource, 0, len(request.ResourceSpans))
	for _, resourceSpans := range request.ResourceSpans {
		resource := otlpResource{Attributes: otlpJSONAttributes(resourceSpans.Resource.Attributes)}
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			for _, span := range scopeSpans.Spans {
				traceID, spanID := otlpJSONID(span.TraceID), otlpJSONID(span.SpanID)
				if traceID == "" || spanID == "" {
					rejected++
					continue
				}
				decoded := &traceingest.OTelSpan{
					TraceID: traceID, SpanID: spanID, ParentSpanID: otlpJSONID(span.ParentSpanID), Name: span.Name, Scope: scopeSpans.Scope.Name,
					Kind: otlpSpanKind(otlpJSONEnum(span.Kind, otlpJSONSpanKindNames)), Attributes: otlpJSONAttributes(span.Attributes),
					StartTime: otlpTime(otlpJSONUint(span.StartTimeUnixNano)), EndTime: otlpTime(otlpJSONUint(span.EndTimeUnixNano)),
					StatusError: otlpJSONEnum(span.Status.Code, otlpJSONStatusCodeNames) == 2, StatusMessage: span.Status.Message,
				}
				if !decoded.IDsFit() {
					rejected++
					continue
				}
				for _, event := range span.Events {
					decoded.Events = append(decoded.Events, traceingest.OTelEvent{Name: event.Name, Time: otlpTime(otlpJSONUint(event.TimeUnixNano)), Attributes: otlpJSONAttributes(event.Attributes)})
				}
				for _, link := range span.Links {
					decoded.Links = append(decoded.Links, traceingest.OTelLink{TraceID: otlpJSONID(link.TraceID), SpanID: otlpJSONID(link.SpanID), Attributes: otlpJSONAttributes(link.Attributes)})
				}
				resource.Spans = append(resource.Spans, decoded)
			}
		}
		resources = append(resources, resource)
	}
	return resources, rejected, nil
}
