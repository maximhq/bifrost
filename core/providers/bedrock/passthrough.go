package bedrock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// bedrockPassthroughSegment is one path segment of an allow-listed operation: either a literal that must
// match exactly, or a caller-supplied identifier checked by its own rule.
type bedrockPassthroughSegment struct {
	literal  string
	validate func(string) bool
}

// bedrockPassthroughRoute is one operation the Bedrock passthrough will forward.
type bedrockPassthroughRoute struct {
	method    string
	operation string
	service   bedrockService
	segments  []bedrockPassthroughSegment
	streaming bool // AWS answers with an event stream, so the response is forwarded as it arrives
}

func literal(s string) bedrockPassthroughSegment { return bedrockPassthroughSegment{literal: s} }

func param(validate func(string) bool) bedrockPassthroughSegment {
	return bedrockPassthroughSegment{validate: validate}
}

// Each identifier follows the character set AWS documents for that parameter. Length is capped
// generously and not at AWS's own maxima: AWS validates length itself, so the gateway cannot wrongly
// refuse an id if AWS ever lengthens them, while the character sets, which carry the safety, match.
var (
	// agentId, agentAliasId, knowledgeBaseId and guardrailIdentifier: [0-9a-zA-Z]+
	bedrockPassthroughAlnumRe = regexp.MustCompile(`^[0-9a-zA-Z]{1,128}$`)
	// sessionId: [0-9a-zA-Z._:-]+
	bedrockPassthroughSessionRe = regexp.MustCompile(`^[0-9a-zA-Z._:-]{1,128}$`)
	// guardrailVersion: ([1-9][0-9]{0,7})|DRAFT
	bedrockPassthroughVersionRe = regexp.MustCompile(`^(DRAFT|[1-9][0-9]{0,7})$`)
	// inferenceProfileIdentifier and modelIdentifier, in their id form: [a-zA-Z0-9-:.]+, starting with an
	// alphanumeric as AWS's ids do (e.g. "us.anthropic.claude-sonnet-4-6", "anthropic.claude-3-haiku-20240307-v1:0").
	// The anchor also refuses dot-only segments ("..") and ids such as ".:" that AWS never issues.
	bedrockPassthroughResourceIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.:-]*$`)
)

func isBedrockPassthroughAlnum(s string) bool { return bedrockPassthroughAlnumRe.MatchString(s) }

// A session id may contain dots, and a pattern that admits dots also admits "..", so a segment made
// only of dots is refused explicitly: it must never be able to climb out of the operation's path.
func isBedrockPassthroughSessionID(s string) bool {
	return bedrockPassthroughSessionRe.MatchString(s) && strings.Trim(s, ".") != ""
}

func isBedrockPassthroughGuardrailVersion(s string) bool {
	return bedrockPassthroughVersionRe.MatchString(s)
}

// isBedrockPassthroughResourceID accepts an inference profile or foundation model id.
func isBedrockPassthroughResourceID(s string) bool {
	// AWS caps these identifiers at 2048 characters, above Go's regexp repeat limit, so length is checked here.
	return len(s) <= 2048 && bedrockPassthroughResourceIDRe.MatchString(s)
}

// The passthrough is deliberately not a general AWS proxy: it forwards exactly the Bedrock
// operations Bifrost has no native route for, to the service host derived from the key's region.
// Anything else is refused before a request is built. Knowledge-base and guardrail ARNs are not
// accepted in place of an id: an ARN contains "/", which would change the shape of the path.
var bedrockPassthroughRoutes = []bedrockPassthroughRoute{
	{method: http.MethodPost, operation: "InvokeAgent", service: bedrockServiceAgentRuntime, streaming: true, segments: []bedrockPassthroughSegment{literal("agents"), param(isBedrockPassthroughAlnum), literal("agentAliases"), param(isBedrockPassthroughAlnum), literal("sessions"), param(isBedrockPassthroughSessionID), literal("text")}},
	{method: http.MethodPost, operation: "Retrieve", service: bedrockServiceAgentRuntime, segments: []bedrockPassthroughSegment{literal("knowledgebases"), param(isBedrockPassthroughAlnum), literal("retrieve")}},
	{method: http.MethodPost, operation: "ApplyGuardrail", service: bedrockServiceRuntime, segments: []bedrockPassthroughSegment{literal("guardrail"), param(isBedrockPassthroughAlnum), literal("version"), param(isBedrockPassthroughGuardrailVersion), literal("apply")}},
}

// The read-only control-plane operations (ListInferenceProfiles, GetInferenceProfile, ListFoundationModels,
// GetFoundationModel) are allow-listed too: AWS SDK clients pointed at the /bedrock integration call them on
// the same base URL as the runtime APIs to discover which models they can use. They are the only GET operations, and are matched by matchBedrockControlPlaneRoute without
// splitting the path. A Get identifier is one path segment: ARNs, which contain "/", are not accepted, the
// same as the knowledge-base and guardrail rule above.
var (
	bedrockListInferenceProfilesRoute = bedrockPassthroughRoute{method: http.MethodGet, operation: "ListInferenceProfiles", service: bedrockServiceControlPlane}
	bedrockGetInferenceProfileRoute   = bedrockPassthroughRoute{method: http.MethodGet, operation: "GetInferenceProfile", service: bedrockServiceControlPlane}
	bedrockListFoundationModelsRoute  = bedrockPassthroughRoute{method: http.MethodGet, operation: "ListFoundationModels", service: bedrockServiceControlPlane}
	bedrockGetFoundationModelRoute    = bedrockPassthroughRoute{method: http.MethodGet, operation: "GetFoundationModel", service: bedrockServiceControlPlane}
)

// matchBedrockControlPlaneRoute returns the control-plane operation a request is, and for a Get the
// identifier it addresses. Anything but a GET is answered before the path
// is read, and nothing is allocated, so the hooks that ask it on every passthrough request cost nothing on the
// POST operations.
func matchBedrockControlPlaneRoute(method, path string) (route bedrockPassthroughRoute, id string, ok bool) {
	if method != http.MethodGet || !strings.HasPrefix(path, "/") {
		return bedrockPassthroughRoute{}, "", false
	}
	collection, id, hasID := strings.Cut(path[1:], "/")
	var list, get bedrockPassthroughRoute
	switch collection {
	case "inference-profiles":
		list, get = bedrockListInferenceProfilesRoute, bedrockGetInferenceProfileRoute
	case "foundation-models":
		list, get = bedrockListFoundationModelsRoute, bedrockGetFoundationModelRoute
	default:
		return bedrockPassthroughRoute{}, "", false
	}
	if !hasID {
		return list, "", true
	}
	if strings.IndexByte(id, '/') >= 0 || !isBedrockPassthroughResourceID(id) {
		return bedrockPassthroughRoute{}, "", false
	}
	return get, id, true
}

// matchBedrockPassthroughRoute returns the allow-listed route for a method and stripped path.
func matchBedrockPassthroughRoute(method, path string) (bedrockPassthroughRoute, bool) {
	if method == http.MethodGet {
		route, _, ok := matchBedrockControlPlaneRoute(method, path)
		return route, ok
	}
	// Every other allow-listed operation is a POST; any other method is refused before the path is split.
	if path == "" || method != http.MethodPost {
		return bedrockPassthroughRoute{}, false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for _, route := range bedrockPassthroughRoutes {
		if len(parts) != len(route.segments) {
			continue
		}
		matched := true
		for i, seg := range route.segments {
			if seg.validate != nil {
				if !seg.validate(parts[i]) {
					matched = false
					break
				}
				continue
			}
			if parts[i] != seg.literal {
				matched = false
				break
			}
		}
		if matched {
			return route, true
		}
	}
	return bedrockPassthroughRoute{}, false
}

// bedrockPassthroughMaxResponseBytes bounds a response the unary passthrough will buffer. A package
// variable so tests can lower it; the streaming passthrough never buffers a body.
var bedrockPassthroughMaxResponseBytes int64 = 64 << 20

// hasBedrockSigningCredentials reports whether a key carries AWS credentials it can SigV4-sign with:
// an access key and secret key, or a role to assume.
func hasBedrockSigningCredentials(cfg *schemas.BedrockKeyConfig) bool {
	if cfg == nil {
		return false
	}
	if cfg.AccessKey.GetValue() != "" && cfg.SecretKey.GetValue() != "" {
		return true
	}
	return cfg.RoleARN != nil && cfg.RoleARN.GetValue() != ""
}

// bedrockPassthroughForwardedHeaders are the only client headers that reach AWS. Credentials,
// Host and x-amz-* names are never forwarded, so the request is authenticated and signed by Bifrost alone.
var bedrockPassthroughForwardedHeaders = []string{"Content-Type", "Accept"}

// IsPassthroughRoute reports whether a request is one of the allow-listed passthrough operations.
// The HTTP route policy uses it so the gateway and the provider accept exactly the same list.
func IsPassthroughRoute(method, path string) bool {
	_, ok := matchBedrockPassthroughRoute(method, path)
	return ok
}

// IsControlPlaneListingPath reports whether a request is one of the read-only control-plane operations
// (list or get an inference profile or a foundation model). No model is named by their path or body,
// so the HTTP router does not parse one from either.
func IsControlPlaneListingPath(method, path string) bool {
	_, _, ok := matchBedrockControlPlaneRoute(method, path)
	return ok
}

// IsControlPlaneListPath reports whether a request is ListInferenceProfiles or ListFoundationModels.
// A list runs no model, so the HTTP router skips model allowlists for it and trims its response to the
// caller's access instead (see ControlPlaneListFilter).
func IsControlPlaneListPath(method, path string) bool {
	_, id, ok := matchBedrockControlPlaneRoute(method, path)
	return ok && id == ""
}

// ControlPlaneResourceModel returns the inference profile or foundation model a GetInferenceProfile or
// GetFoundationModel request addresses, and "" for any other request. The HTTP router uses it as the
// request's model, so a caller can describe only what its access lets it run.
func ControlPlaneResourceModel(method, path string) string {
	_, id, _ := matchBedrockControlPlaneRoute(method, path)
	return id
}

// ControlPlaneListFilter returns the filter that trims a ListInferenceProfiles or ListFoundationModels
// response to the entries the caller's access allows, and nil for any other request. An entry is kept
// when the access allows either name a caller can invoke it by: a profile's inferenceProfileId or
// inferenceProfileArn, a foundation model's modelId or modelArn.
func ControlPlaneListFilter(method, path string) schemas.PassthroughModelListFilter {
	route, id, ok := matchBedrockControlPlaneRoute(method, path)
	if !ok || id != "" {
		return nil
	}
	switch route.operation {
	case "ListInferenceProfiles":
		return func(body []byte, keep func(model string) bool) ([]byte, error) {
			return filterBedrockListing(body, "inferenceProfileSummaries", "inferenceProfileId", "inferenceProfileArn", keep)
		}
	case "ListFoundationModels":
		return func(body []byte, keep func(model string) bool) ([]byte, error) {
			return filterBedrockListing(body, "modelSummaries", "modelId", "modelArn", keep)
		}
	}
	return nil
}

// filterBedrockListing keeps the entries of the array field listField whose idField or arnField keep
// accepts. The rest of the body (nextToken included) is left as AWS sent it, so pagination keeps working.
//
// It fails closed: a body it cannot read is answered with an empty listing rather than passed on, since the
// account's full listing carries every application inference profile and the account id in its ARNs. A
// listField that is there but is not an array is emptied the same way.
func filterBedrockListing(body []byte, listField, idField, arnField string, keep func(model string) bool) ([]byte, error) {
	if !gjson.ValidBytes(body) {
		return []byte(`{"` + listField + `":[]}`), nil
	}
	entries := providerUtils.GetJSONField(body, listField)
	if !entries.Exists() {
		return body, nil
	}
	if !entries.IsArray() {
		return providerUtils.SetRawJSONField(body, listField, []byte("[]"))
	}
	var kept bytes.Buffer
	kept.WriteByte('[')
	n := 0
	for _, entry := range entries.Array() {
		if !keepBedrockListingEntry(entry, idField, arnField, keep) {
			continue
		}
		if n > 0 {
			kept.WriteByte(',')
		}
		kept.WriteString(entry.Raw)
		n++
	}
	kept.WriteByte(']')
	return providerUtils.SetRawJSONField(body, listField, kept.Bytes())
}

// keepBedrockListingEntry reports whether keep accepts an entry's id or, failing that, its ARN. An entry
// that is not an object, or names neither, is dropped: an empty name would pass any access that allows the
// provider at all.
func keepBedrockListingEntry(entry gjson.Result, idField, arnField string, keep func(model string) bool) bool {
	if !entry.IsObject() {
		return false
	}
	if id := entry.Get(idField).String(); id != "" && keep(id) {
		return true
	}
	arn := entry.Get(arnField).String()
	return arn != "" && keep(arn)
}

// IsPassthroughStreamPath reports whether a request is an allow-listed operation whose AWS response is an
// event stream (InvokeAgent). The HTTP router uses it to pick the streaming passthrough for exactly those
// requests: the path and body of an InvokeAgent call carry no "stream" marker of their own.
func IsPassthroughStreamPath(method, path string) bool {
	route, ok := matchBedrockPassthroughRoute(method, path)
	return ok && route.streaming
}

// IsPassthroughAgentPath reports whether a passthrough request is InvokeAgent, the one forwarded operation that runs a
// conversation turn.
func IsPassthroughAgentPath(method, path string) bool {
	route, ok := matchBedrockPassthroughRoute(method, path)
	return ok && route.operation == "InvokeAgent"
}

// buildPassthroughRequest checks the request against the allow-list, resolves the service host from the
// key's region (or its endpoint overrides), and authenticates it.
func (provider *BedrockProvider) buildPassthroughRequest(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostPassthroughRequest) (*http.Request, bedrockPassthroughRoute, *schemas.BifrostError) {
	route, ok := matchBedrockPassthroughRoute(req.Method, req.Path)
	if !ok {
		return nil, route, providerUtils.NewBifrostBadRequestError("bedrock passthrough only forwards POST InvokeAgent, Retrieve and ApplyGuardrail, and GET ListInferenceProfiles, GetInferenceProfile, ListFoundationModels and GetFoundationModel requests")
	}
	// InvokeAgent files name s3Location sources AWS reads on the caller's behalf, and the body
	// is forwarded as the caller wrote it. The control-plane operations are bodyless GETs that read no
	// storage location: nothing is checked for them, and no body is forwarded, so none can be smuggled.
	body := req.Body
	if route.service == bedrockServiceControlPlane {
		body = nil
	} else if bifrostErr := checkCallerBodyS3Locations(ctx, key, body); bifrostErr != nil {
		return nil, route, bifrostErr
	}

	config := key.BedrockKeyConfig
	region := resolveBedrockRegion(ctx, key, "")
	if route.service == bedrockServiceControlPlane {
		// A control-plane id is forwarded as written and is never resolved through a key alias, so an alias
		// that happens to share its name does not move the request to the alias's region either: the
		// lookup stays in the selected key's own region.
		region = bedrockKeyRegion(key)
	}
	requestURL := fmt.Sprintf("https://%s%s", provider.serviceHost(bedrockEndpoints(config), route.service, region), req.Path)
	if req.RawQuery != "" {
		requestURL += "?" + req.RawQuery
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.Method, requestURL, bytes.NewReader(body))
	if err != nil {
		return nil, route, providerUtils.NewBifrostOperationError("error creating request", err)
	}

	providerUtils.SetExtraHeadersHTTP(ctx, httpReq, provider.networkConfig.ExtraHeaders, nil)
	for _, name := range bedrockPassthroughForwardedHeaders {
		for k, v := range req.SafeHeaders {
			if strings.EqualFold(k, name) && v != "" {
				httpReq.Header.Set(name, v)
			}
		}
	}
	if httpReq.Header.Get("Content-Type") == "" && len(body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	// A Bedrock API key authenticates a bedrock-runtime operation with a bearer token. AWS documents
	// that API keys cannot be used with Agents for Amazon Bedrock Runtime operations, so InvokeAgent
	// and Retrieve are always SigV4-signed: with the key's AWS credentials when it has them, and the
	// request is refused when the key holds only an API key. A key with neither (an IAM role from
	// the default credential chain) is signed as well.
	apiKey := key.Value.GetValue()
	if apiKey != "" && route.service == bedrockServiceAgentRuntime && !hasBedrockSigningCredentials(config) {
		return nil, route, providerUtils.NewBifrostBadRequestError("bedrock " + route.operation + " cannot be called with a Bedrock API key; select a key that has AWS credentials (an access key and secret key, or a role)")
	}
	if apiKey != "" && route.service != bedrockServiceAgentRuntime {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	} else if bifrostErr := signAWSRequest(ctx, httpReq, config, region, bedrockSigningService); bifrostErr != nil {
		return nil, route, bifrostErr
	}
	return httpReq, route, nil
}

// passthroughTransportError maps a failure to reach AWS onto the error the caller sees.
func passthroughTransportError(err error, latency time.Duration) *schemas.BifrostError {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return providerUtils.SetErrorLatency(&schemas.BifrostError{
			Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled), Message: schemas.ErrRequestCancelled, Error: err},
		}, latency)
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
	case errors.As(err, new(*providerUtils.DialBlockedError)):
		return providerUtils.SetErrorLatency(providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), latency)
	}
	return providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderDoRequest, err), latency)
}

// Passthrough forwards InvokeAgent, knowledge-base Retrieve, ApplyGuardrail and the read-only
// control-plane operations (ListInferenceProfiles, GetInferenceProfile, ListFoundationModels,
// GetFoundationModel) to AWS, authenticated with the key, and returns the upstream status, headers and
// body verbatim.
//
// This is the buffered entry point. The HTTP router sends InvokeAgent to PassthroughStream, so it is
// forwarded as AWS produces it; an SDK caller that uses Passthrough for InvokeAgent still gets a
// bounded read: the streaming client (no whole-response timeout, so a long agent run is not cut off),
// the idle timeout, and a cap on the buffered body. Retrieve, ApplyGuardrail and the control-plane
// operations are plain request/response operations and keep the unary client's timeout.
func (provider *BedrockProvider) Passthrough(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostPassthroughRequest) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Bedrock, provider.customProviderConfig, schemas.PassthroughRequest); err != nil {
		return nil, err
	}
	httpReq, route, bifrostErr := provider.buildPassthroughRequest(ctx, key, req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	client := provider.client
	if route.streaming {
		client = provider.streamingClient
	}
	startTime := time.Now()
	resp, err := providerUtils.DoHTTPRequest(client, httpReq)
	latency := time.Since(startTime)
	if err != nil {
		return nil, passthroughTransportError(err, latency)
	}
	defer resp.Body.Close()

	headers := providerUtils.ExtractPassthroughProviderResponseHeadersFromHTTP(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	var reader io.Reader = resp.Body
	if route.streaming {
		providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)
		idleReader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(resp.Body, resp.Body, providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()
		reader = idleReader
	}
	body, err := io.ReadAll(io.LimitReader(reader, bedrockPassthroughMaxResponseBytes+1))
	if err != nil {
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError("error reading response body", err), latency)
	}
	if int64(len(body)) > bedrockPassthroughMaxResponseBytes {
		tooLarge := providerUtils.NewBifrostOperationError(fmt.Sprintf("bedrock passthrough response is too large to buffer (limit %d bytes); use the streaming passthrough", bedrockPassthroughMaxResponseBytes), nil)
		tooLarge.StatusCode = schemas.Ptr(http.StatusBadGateway)
		return nil, providerUtils.SetErrorLatency(tooLarge, latency)
	}

	return &schemas.BifrostPassthroughResponse{
		StatusCode: resp.StatusCode,
		Headers:    headers,
		Body:       body,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: headers,
			PassthroughPath:         req.Path,
		},
	}, nil
}

// PassthroughStream forwards an allow-listed operation and relays the AWS response to the caller as it
// arrives, byte for byte. It uses the streaming client, which has no whole-response timeout, so only
// a connection that goes quiet for the idle timeout ends a long agent run. Nothing is buffered.
func (provider *BedrockProvider) PassthroughStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, req *schemas.BifrostPassthroughRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Bedrock, provider.customProviderConfig, schemas.PassthroughStreamRequest); err != nil {
		return nil, err
	}
	httpReq, _, bifrostErr := provider.buildPassthroughRequest(ctx, key, req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	startTime := time.Now()
	resp, err := providerUtils.DoHTTPRequest(provider.streamingClient, httpReq)
	if err != nil {
		return nil, passthroughTransportError(err, time.Since(startTime))
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeadersFromHTTP(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)
	return providerUtils.StreamPassthroughHTTP(ctx, postHookRunner, postHookSpanFinalizer, resp.Body, providerUtils.PassthroughStreamParams{
		StatusCode:       resp.StatusCode,
		Headers:          headers,
		Path:             req.Path,
		RawRequest:       req.Body,
		CancellationBody: req.Body,
		StartTime:        startTime,
		// An AWS event stream is binary, not SSE: there is no usage to observe and nothing to frame.
		SkipFraming: true,
		Logger:      provider.logger,
	}), nil
}
