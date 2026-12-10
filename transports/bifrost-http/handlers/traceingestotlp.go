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

// receiveOTLP handles an OTLP/HTTP trace export, protobuf or JSON, for the given source.
// resourceNamesProject says whether a resource attribute may pick the project. It may for Arize
// and generic OTLP. It may not for Langfuse, whose key alone decides the project.
func (h *TraceIngestHandler) receiveOTLP(ctx *fasthttp.RequestCtx, source string, resourceNamesProject bool) {
	principal, ok := h.authenticate(ctx, otlpCredential(ctx))
	if !ok {
		return
	}
	isJSON := strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "application/json")
	resources, err := decodeOTLP(ctx.PostBody(), isJSON)
	if err != nil {
		// Only a body that cannot be decoded is refused. A span the mappers do not understand is
		// stored as it is: a client must not retry after a partial success, so nothing decodable
		// is ever rejected.
		SendError(ctx, fasthttp.StatusBadRequest, "malformed OTLP trace export: "+err.Error())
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
		h.fail(ctx, err)
		return
	}
	h.forward(ctx, source, otlpForwardPath(source), projects...)
	writeOTLPSuccess(ctx, isJSON)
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
// experimentID, when given, is the experiment the spans were logged to (Braintrust's x-bt-parent).
// It is set on every span that names none of its own.
func (h *TraceIngestHandler) ingestOTLP(ctx *fasthttp.RequestCtx, principal *traceingest.Principal, source string, resources []otlpResource, explicitProject string, resourceNamesProject bool, experimentID ...string) ([]*tables.TableTraceProject, error) {
	experiment := ""
	if len(experimentID) > 0 {
		experiment = experimentID[0]
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	byProject := make(map[string][]*traceingest.SpanPart)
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
			project, err := h.resolveProject(ctx, storeCtx, principal, candidate)
			if err == nil {
				projectID = project.ID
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
		total += len(parts)
	}
	if err := h.runtime.Admit(principal, total); err != nil {
		return nil, err
	}
	projects := make([]*tables.TableTraceProject, 0, len(byProject))
	for projectID, parts := range byProject {
		project, err := h.resolveProject(ctx, storeCtx, principal, projectID)
		if err != nil {
			return nil, err
		}
		if err := h.runtime.IngestAdmitted(storeCtx, principal, project, source, parts); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, nil
}

// decodeOTLP decodes an ExportTraceServiceRequest. OTLP/JSON is not plain protobuf JSON: ids are
// hex, not base64, and enums may be numbers, so it is decoded by hand.
func decodeOTLP(body []byte, isJSON bool) ([]otlpResource, error) {
	if isJSON {
		return decodeOTLPJSON(body)
	}
	var request collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	return otlpResourcesOf(&request), nil
}

// otlpResourcesOf converts a decoded OTLP export into Bifrost's span shape.
func otlpResourcesOf(request *collectortrace.ExportTraceServiceRequest) []otlpResource {
	resources := make([]otlpResource, 0, len(request.ResourceSpans))
	for _, resourceSpans := range request.ResourceSpans {
		resource := otlpResource{Attributes: otlpAttributes(resourceSpans.GetResource().GetAttributes())}
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			scope := scopeSpans.GetScope().GetName()
			for _, span := range scopeSpans.Spans {
				if len(span.TraceId) == 0 || len(span.SpanId) == 0 {
					continue
				}
				decoded := &traceingest.OTelSpan{
					TraceID: hex.EncodeToString(span.TraceId), SpanID: hex.EncodeToString(span.SpanId), ParentSpanID: hex.EncodeToString(span.ParentSpanId),
					Name: span.Name, Kind: otlpSpanKind(int(span.Kind)), Scope: scope, Attributes: otlpAttributes(span.Attributes),
					StartTime: otlpTime(span.StartTimeUnixNano), EndTime: otlpTime(span.EndTimeUnixNano),
					StatusError: span.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR, StatusMessage: span.GetStatus().GetMessage(),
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
	return resources
}

func otlpTime(unixNano uint64) time.Time {
	if unixNano == 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(unixNano)).UTC()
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
	if len(text) > maxOTLPIntegerText {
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

// otlpJSONEnum reads an enum sent as a number or as its name ("SPAN_KIND_CLIENT", "STATUS_CODE_ERROR").
func otlpJSONEnum(value any, names map[string]int) int {
	switch v := value.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case float64:
		return int(v)
	case string:
		return names[v]
	}
	return 0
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

func decodeOTLPJSON(body []byte) ([]otlpResource, error) {
	var request otlpJSONRequest
	if err := otlpJSON.Unmarshal(body, &request); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	resources := make([]otlpResource, 0, len(request.ResourceSpans))
	for _, resourceSpans := range request.ResourceSpans {
		resource := otlpResource{Attributes: otlpJSONAttributes(resourceSpans.Resource.Attributes)}
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			for _, span := range scopeSpans.Spans {
				traceID, spanID := otlpJSONID(span.TraceID), otlpJSONID(span.SpanID)
				if traceID == "" || spanID == "" {
					continue
				}
				decoded := &traceingest.OTelSpan{
					TraceID: traceID, SpanID: spanID, ParentSpanID: otlpJSONID(span.ParentSpanID), Name: span.Name, Scope: scopeSpans.Scope.Name,
					Kind: otlpSpanKind(otlpJSONEnum(span.Kind, otlpJSONSpanKindNames)), Attributes: otlpJSONAttributes(span.Attributes),
					StartTime: otlpTime(otlpJSONUint(span.StartTimeUnixNano)), EndTime: otlpTime(otlpJSONUint(span.EndTimeUnixNano)),
					StatusError: otlpJSONEnum(span.Status.Code, otlpJSONStatusCodeNames) == 2, StatusMessage: span.Status.Message,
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
	return resources, nil
}
