// Package providers implements various LLM providers and their utility functions.
// This file contains common utility functions used across different provider implementations.
package utils

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cespare/xxhash/v2"
	ws "github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpproxy"
)

// ThoughtSignatureSeparator delimits a tool call's base ID from a provider reasoning
// signature embedded in the call_id (e.g. Gemini thoughtSignatures), formatted as
// "<baseID>_ts_<signature>".
const ThoughtSignatureSeparator = "_ts_"

// ThoughtSignatureCallMarker prefixes a reasoning item's encrypted_content that carries one
// function call's Gemini thoughtSignature, formatted as "<marker><callID>:<base64 signature>".
const ThoughtSignatureCallMarker = "bfts_"

// anthropicUnsafeToolUseIDCharRegex matches any character outside Anthropic's
// required tool_use/tool_result id charset (^[a-zA-Z0-9_-]+$).
var anthropicUnsafeToolUseIDCharRegex = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// maxSanitizedAnthropicToolUseIDLen bounds the sanitized id length, matching the
// 64-char cap this codebase already applies to tool identifiers elsewhere (e.g.
// OpenAI's call_id, Bedrock's tool-name aliasing) so a long, non-conforming
// upstream id can't sanitize into something Anthropic still rejects for length.
const maxSanitizedAnthropicToolUseIDLen = 64

// SanitizeAnthropicToolUseID rewrites a tool_use/tool_result id to satisfy Anthropic's
// ^[a-zA-Z0-9_-]+$ requirement. Some upstream providers (e.g. Kimi/Gemini-compatible
// backends) emit ids containing ':' or '.', which Anthropic's API rejects with a 400
// when such a conversation is replayed through the Anthropic provider. The mapping is
// deterministic (hash of the original id) so a tool_use id and its matching tool_result
// id always sanitize to the same value within a request, matching the alias pattern
// used for Bedrock tool names (see bedrockAliasToolName).
func SanitizeAnthropicToolUseID(id string) string {
	// The empty string doesn't match Anthropic's pattern either (it requires at
	// least one character), so it needs the same hash-based rewrite as ids with
	// disallowed characters rather than being passed through unchanged.
	if id != "" && !anthropicUnsafeToolUseIDCharRegex.MatchString(id) {
		return id
	}
	// Use the full 64-bit hash (not a 32-bit truncation) to keep collisions
	// between distinct ids astronomically unlikely, since two tool_use blocks
	// sharing an id would make Anthropic's replies ambiguous or rejected.
	hash := fmt.Sprintf("%016x", xxhash.Sum64String(id))
	semantic := strings.Trim(anthropicUnsafeToolUseIDCharRegex.ReplaceAllString(id, "_"), "_")
	if semantic == "" {
		return hash
	}
	if maxSemanticLen := maxSanitizedAnthropicToolUseIDLen - len(hash) - 1; len(semantic) > maxSemanticLen {
		semantic = strings.Trim(semantic[:maxSemanticLen], "_")
	}
	if semantic == "" {
		return hash
	}
	return hash + "_" + semantic
}

// SanitizeAnthropicToolUseIDPtr is SanitizeAnthropicToolUseID for an optional id.
// Returns nil unchanged.
func SanitizeAnthropicToolUseIDPtr(id *string) *string {
	if id == nil {
		return nil
	}
	sanitized := SanitizeAnthropicToolUseID(*id)
	return &sanitized
}

// StripThoughtSignature returns the base tool-call ID without any embedded provider
// reasoning signature. It is deterministic, so a tool call and its matching output strip
// to the same ID. Providers that cannot use the signature (e.g. OpenAI, which caps call_id
// at 64 chars) call this before sending the ID upstream.
func StripThoughtSignature(callID string) string {
	if base, _, found := strings.Cut(callID, ThoughtSignatureSeparator); found {
		return base
	}
	return callID
}

// ReasoningItemIDMarker prefixes an OpenAI-issued reasoning item id onto the
// payload it's smuggled inside -- an Anthropic thinking block's signature, or a
// redacted_thinking block's data -- so the id survives a round trip through
// Anthropic's wire format. Anthropic's thinking/redacted_thinking content blocks
// have no id field (id is valid only on tool_use/server_tool_use/mcp_tool_use),
// but OpenAI cryptographically binds encrypted_content to the id it was issued
// with and rejects a replay whose id doesn't match. Without this, the id is
// dropped on the way to the client and a fresh random one is minted when the
// client echoes the block back, producing a fake-id/real-ciphertext pair that
// OpenAI rejects with "Encrypted content item_id did not match the target item id."
//
// A fixed prefix marker (checked at byte offset 0), not an infix separator like
// ThoughtSignatureSeparator, is deliberate: encrypted_content/signature payloads
// are long opaque blobs, so an infix search has a small but nonzero chance of
// matching inside genuine Anthropic-issued data. A false positive there would
// corrupt a real signature/data value forwarded to Anthropic's own API
// (Anthropic-to-Anthropic or Anthropic-to-Bedrock-Anthropic replay), not just a
// benign same-provider replay, so the extra collision-safety matters more here.
const ReasoningItemIDMarker = "brid_"

// ReasoningItemIDSeparator delimits the embedded id from the real payload that
// follows it: "<ReasoningItemIDMarker><id><ReasoningItemIDSeparator><payload>".
const ReasoningItemIDSeparator = ":"

// ShouldEmbedReasoningItemID reports whether provider/model represents a genuine
// OpenAI-issued reasoning response that needs EmbedReasoningItemID's id-smuggling
// treatment. True unconditionally only for the literal OpenAI provider, which by
// definition only ever serves OpenAI models. Azure, Bedrock Mantle, and Vertex
// each also route real OpenAI models (Azure AI Foundry, Bedrock Mantle, and
// Vertex Model Garden all host OpenAI's gpt-oss alongside third-party model
// families -- Llama/Mistral/DeepSeek on Azure, Claude on Bedrock Mantle,
// Gemini/Claude on Vertex), so for all three the check additionally requires the
// resolved model itself to be OpenAI-family -- stamping a Bifrost-synthetic id
// onto a non-OpenAI reasoning item's signature/data would mark data that never
// needed it and was never bound to any id in the first place.
//
// provider is matched after schemas.ResolveBaseProvider, so a custom provider
// (which reports its own key, e.g. "my-openai") is gated by the built-in
// provider it wraps. A custom provider on base type OpenAI therefore qualifies
// unconditionally like native OpenAI: OpenAI-compatible endpoints are commonly
// configured with deployment-style model names that no OpenAI-family check would
// match, and embedding stays a no-op anyway unless the upstream issued a real
// reasoning item id for EmbedReasoningItemID to carry.
func ShouldEmbedReasoningItemID(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) bool {
	switch schemas.ResolveBaseProvider(ctx, provider) {
	case schemas.OpenAI:
		return true
	case schemas.Azure, schemas.BedrockMantle, schemas.Vertex:
		return schemas.IsOpenAIModel(model)
	default:
		return false
	}
}

// EmbedReasoningItemID prepends id onto payload so it survives a round trip
// through a wire format with no field to carry it. Returns payload unchanged if
// id is nil or empty: there is nothing worth preserving, and this keeps the
// function a no-op for reasoning content that never had a real upstream id
// (e.g. content converted from a Chat Completions reasoning bridge).
func EmbedReasoningItemID(id *string, payload string) string {
	if id == nil || *id == "" {
		return payload
	}
	return ReasoningItemIDMarker + *id + ReasoningItemIDSeparator + payload
}

// ExtractReasoningItemID reverses EmbedReasoningItemID. Returns the embedded id
// and the original payload with ok=true if payload carries the marker; otherwise
// returns (nil, payload, false) unchanged -- notably including the case where
// payload is a genuine Anthropic-issued signature/data value, which is never
// marked this way, so real signatures/data pass through byte-for-byte untouched.
func ExtractReasoningItemID(payload string) (id *string, rest string, ok bool) {
	if !strings.HasPrefix(payload, ReasoningItemIDMarker) {
		return nil, payload, false
	}
	body := strings.TrimPrefix(payload, ReasoningItemIDMarker)
	extracted, remaining, found := strings.Cut(body, ReasoningItemIDSeparator)
	if !found || extracted == "" {
		// Malformed marker (shouldn't happen -- we always write the separator,
		// and EmbedReasoningItemID never embeds an empty id).
		// Treat conservatively as unmarked rather than guessing.
		return nil, payload, false
	}
	return &extracted, remaining, true
}

// sortedAPI is a sonic encoder/decoder that sorts map keys during marshaling.
// This ensures deterministic JSON output for map[string]interface{} values,
// which is critical for LLM prompt caching (e.g., Anthropic cache keying).
var sortedAPI = sonic.Config{SortMapKeys: true}.Froze()

// MarshalSorted marshals v to JSON with map keys sorted alphabetically.
func MarshalSorted(v interface{}) ([]byte, error) {
	return sortedAPI.Marshal(v)
}

// MarshalProviderRequest marshals a converted provider request body to wire JSON.
// Typed provider requests implement json.Marshaler (they strip Bifrost-only fields
// and already emit sorted, minified JSON), so we call MarshalJSON directly. Wrapping
// that in MarshalSorted would only make sonic re-compact the whole body a second time
// through its slow marshaler path, and SortMapKeys does not reorder a marshaler's
// opaque output anyway. Plain structs fall back to MarshalSorted. Output is identical.
func MarshalProviderRequest(v interface{}) ([]byte, error) {
	if m, ok := v.(json.Marshaler); ok {
		return m.MarshalJSON()
	}
	return MarshalSorted(v)
}

// MarshalSortedIndent marshals v to indented JSON with map keys sorted alphabetically.
func MarshalSortedIndent(v interface{}, prefix, indent string) ([]byte, error) {
	return sortedAPI.MarshalIndent(v, prefix, indent)
}

// SetJSONField sets a field in JSON bytes without disturbing other fields' ordering.
// Uses in-place byte manipulation for minimal allocations and preserves nested structure.
func SetJSONField(data []byte, path string, value interface{}) ([]byte, error) {
	return sjson.SetBytes(data, path, value)
}

// setJSONStringFieldInPlaceOptions enables SJSON's owned-buffer fast path.
// Keep this immutable because provider requests can be rewritten concurrently.
var setJSONStringFieldInPlaceOptions = sjson.Options{
	// Optimistic tells SJSON that the path already exists, enabling its faster
	// direct search-and-replace path; it does not permit mutation by itself.
	Optimistic: true,
	// ReplaceInPlace permits SJSON to reuse and mutate caller-owned bytes when
	// the replacement fits; otherwise SJSON returns a newly allocated buffer.
	ReplaceInPlace: true,
}

// SetJSONStringFieldInPlace updates an existing JSON string in caller-owned bytes.
// It is currently used only for native raw-request redaction on passthrough
// integrations such as Claude Code/Anthropic and Gemini GenAI. Callers must use
// the returned slice because SJSON may reuse the input or allocate a new buffer.
// This reduces allocations and GC pressure, but each field still requires a path
// search and may shift trailing bytes; this is not a bulk update.
func SetJSONStringFieldInPlace(data []byte, path string, value string) ([]byte, error) {
	encodedValue, err := sonic.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("marshal JSON string field: %w", err)
	}
	return sjson.SetRawBytesOptions(data, path, encodedValue, &setJSONStringFieldInPlaceOptions)
}

// SetRawJSONField sets a field in JSON bytes to an already-encoded JSON document,
// inserting it verbatim instead of re-marshaling it.
func SetRawJSONField(data []byte, path string, value []byte) ([]byte, error) {
	return sjson.SetRawBytes(data, path, value)
}

// DeleteJSONField deletes a field from JSON bytes without disturbing other fields' ordering.
// Uses in-place byte manipulation for minimal allocations and preserves nested structure.
func DeleteJSONField(data []byte, path string) ([]byte, error) {
	return sjson.DeleteBytes(data, path)
}

// JSONFieldExists checks if a field exists in JSON bytes.
func JSONFieldExists(data []byte, path string) bool {
	return gjson.GetBytes(data, path).Exists()
}

// GetJSONField retrieves a field value from JSON bytes without parsing the entire document.
func GetJSONField(data []byte, path string) gjson.Result {
	return gjson.GetBytes(data, path)
}

// GetJSONSubtree extracts a JSON sub-tree as raw bytes by gjson path, without parsing the
// entire document. Returns nil if the path does not exist. The returned slice is a copy
// of the matched sub-tree bytes — safe to retain after the input is mutated or released.
func GetJSONSubtree(data []byte, path string) []byte {
	res := gjson.GetBytes(data, path)
	if !res.Exists() {
		return nil
	}
	raw := res.Raw
	if raw == "" {
		return nil
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out
}

// MergeJSONObjects lays patch over base the way OpenAI applies a session.update: a key the patch leaves
// out keeps its value, an object is merged key by key, and anything else, an array or a null included,
// replaces the value, since a null can be a setting. An empty patch returns base and an empty base
// returns patch, both as they came; a merge returns its keys sorted. The error is the decoder's, for the
// caller to name the document it was reading.
func MergeJSONObjects(base, patch []byte) ([]byte, error) {
	if len(patch) == 0 {
		return base, nil
	}
	if len(base) == 0 {
		return patch, nil
	}
	var merged, overlay map[string]json.RawMessage
	if err := schemas.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	if err := schemas.Unmarshal(patch, &overlay); err != nil {
		return nil, err
	}
	if merged == nil {
		merged = make(map[string]json.RawMessage, len(overlay))
	}
	for key, value := range overlay {
		if previous, ok := merged[key]; ok && gjson.ParseBytes(previous).IsObject() && gjson.ParseBytes(value).IsObject() {
			nested, err := MergeJSONObjects(previous, value)
			if err != nil {
				return nil, err
			}
			value = nested
		}
		merged[key] = value
	}
	return MarshalSorted(merged)
}

// UnmarshalOrdered decodes JSON bytes into a *schemas.OrderedMap, preserving the key order
// of the source document. Use this in preference to sonic.Unmarshal into a map[string]any
// whenever the caller cares about field order (e.g., LLM prompt-cache keying or property
// ordering surfaced to users).
//
// Note: the decoder under the hood is encoding/json (not sonic), because token-by-token
// decoding is required to preserve key order. Outer dispatch goes through sonic, which
// invokes OrderedMap's custom UnmarshalJSON.
func UnmarshalOrdered(data []byte) (*schemas.OrderedMap, error) {
	om := schemas.NewOrderedMap()
	if err := sonic.Unmarshal(data, om); err != nil {
		return nil, err
	}
	return om, nil
}

// logger is the global logger for the provider utils (thread-safe via atomic.Pointer).
var logger atomic.Pointer[schemas.Logger]

// noopLogger is a no-op implementation of schemas.Logger.
type noopLogger struct{}

func (noopLogger) Debug(string, ...any)                   {}
func (noopLogger) Info(string, ...any)                    {}
func (noopLogger) Warn(string, ...any)                    {}
func (noopLogger) Error(string, ...any)                   {}
func (noopLogger) Fatal(string, ...any)                   {}
func (noopLogger) SetLevel(schemas.LogLevel)              {}
func (noopLogger) SetOutputType(schemas.LoggerOutputType) {}
func (noopLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// Initialize with noop logger
func init() {
	var noop schemas.Logger = &noopLogger{}
	logger.Store(&noop)
}

// SetLogger sets the logger for the provider utils (thread-safe).
func SetLogger(l schemas.Logger) {
	logger.Store(&l)
}

// getLogger returns the current logger (thread-safe).
func getLogger() schemas.Logger {
	return *logger.Load()
}

var UnsupportedSpeechStreamModels = []string{"tts-1", "tts-1-hd"}

// noop is a reusable no-op function returned by MakeRequestWithContext on the normal path.
var noop = func() {}

// SetErrorLatency stamps provider/request latency onto an error so downstream
// logging and client-facing error details can show timing even without a response.
func SetErrorLatency(bifrostErr *schemas.BifrostError, latency time.Duration) *schemas.BifrostError {
	if bifrostErr != nil {
		bifrostErr.ExtraFields.Latency = latency.Milliseconds()
	}
	return bifrostErr
}

// makeRequestWithDoFunc is the shared core behind MakeRequestWithContext and
// MakeRequestWithContextFollowRedirects. It runs do() in a goroutine and handles
// context cancellation, latency tracking, and error classification uniformly.
//
// Cancellation reaches the socket: the callers bind ctx to the request
// (bindRequestContext) and the client's contextTransport closes the upstream
// connection when ctx ends, so the fasthttp call in the goroutine returns
// promptly instead of running on until its own ReadTimeout. This function
// still returns as soon as ctx is done rather than waiting for that.
//
// The wait function MUST be called (typically via defer) before releasing the request or
// response objects. On the normal path it is a no-op. On the context-cancellation path it
// blocks until the background goroutine finishes, preventing a data race between the
// still-running goroutine and the caller's release of req/resp.
func makeRequestWithDoFunc(ctx context.Context, do func() error) (time.Duration, *schemas.BifrostError, func()) {
	startTime := time.Now()
	errChan := make(chan error, 1)

	go func() {
		// do is a blocking call.
		// It will send an error (or nil for success) to errChan when it completes.
		errChan <- do()
	}()

	select {
	case <-ctx.Done():
		// Context was cancelled (e.g., deadline exceeded or manual cancellation).
		// Calculate latency even for cancelled requests.
		latency := time.Since(startTime)
		// Socket wait is upstream even when it ends in cancellation.
		schemas.AddUpstreamLatency(ctx, latency)
		// Return a wait function that blocks until the background goroutine finishes.
		// The caller MUST invoke this (via defer) before releasing req/resp to avoid
		// a data race with the still-running goroutine.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			statusCode := 504
			errorType := schemas.RequestTimedOut
			return latency, &schemas.BifrostError{
				IsBifrostError: true,
				StatusCode:     &statusCode,
				Error: &schemas.ErrorField{
					Type:    &errorType,
					Message: fmt.Sprintf("Request timed out by context: %v", ctx.Err()),
					Error:   ctx.Err(),
				},
				ExtraFields: schemas.BifrostErrorExtraFields{Latency: latency.Milliseconds()},
			}, func() { <-errChan }
		}
		statusCode := 499
		errorType := schemas.RequestCancelled
		return latency, &schemas.BifrostError{
			IsBifrostError: true,
			StatusCode:     &statusCode,
			Error: &schemas.ErrorField{
				Type:    &errorType,
				Message: fmt.Sprintf("Request cancelled by context: %v", ctx.Err()),
				Error:   ctx.Err(),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{Latency: latency.Milliseconds()},
		}, func() { <-errChan }
	case err := <-errChan:
		// The do() call completed.
		// Calculate latency for both successful and failed requests.
		latency := time.Since(startTime)
		// Single accumulation point for every unary provider call.
		schemas.AddUpstreamLatency(ctx, latency)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return latency, &schemas.BifrostError{
					IsBifrostError: false,
					Error: &schemas.ErrorField{
						Type:    schemas.Ptr(schemas.RequestCancelled),
						Message: schemas.ErrRequestCancelled,
						Error:   err,
					},
					ExtraFields: schemas.BifrostErrorExtraFields{Latency: latency.Milliseconds()},
				}, noop
			}
			// Check for timeout errors first before checking net.OpError to avoid misclassification.
			if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
				return latency, SetErrorLatency(NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency), noop
			}
			// Check if error implements net.Error and has Timeout() == true.
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return latency, SetErrorLatency(NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency), noop
			}
			// Check for DNS lookup and network errors after timeout checks.
			var opErr *net.OpError
			var dnsErr *net.DNSError
			if errors.As(err, &opErr) || errors.As(err, &dnsErr) {
				return latency, SetErrorLatency(NewBifrostUpstreamConnectionError(schemas.ErrProviderNetworkError, err), latency), noop
			}
			// The HTTP request itself failed (e.g., connection error, fasthttp timeout).
			return latency, SetErrorLatency(NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), latency), noop
		}
		// HTTP request was successful from fasthttp's perspective (err is nil).
		// The caller should check resp.StatusCode() for HTTP-level errors (4xx, 5xx).
		return latency, nil, noop
	}
}

// MakeRequestWithContext makes a request with a context and returns the latency, error, and a
// wait function. The wait function MUST be called (typically via defer) before releasing the
// request or response objects. On the normal path it is a no-op. On the context-cancellation
// path it blocks until the background client.Do goroutine finishes, preventing a data race
// between the still-running goroutine and the caller's release of req/resp.
func MakeRequestWithContext(ctx context.Context, client *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response) (time.Duration, *schemas.BifrostError, func()) {
	// Bound to the goroutine that runs client.Do: the binding must outlive a
	// ctx-cancelled return of makeRequestWithDoFunc and be gone before the
	// caller's wait() returns, since req is pooled.
	unbind := bindRequestContext(req, ctx)
	latency, bifrostErr, wait := makeRequestWithDoFunc(ctx, func() error {
		defer unbind()
		return client.Do(req, resp)
	})
	return latency, bifrostErr, wait
}

// MakeRequestWithContextFollowRedirects is like MakeRequestWithContext but follows up to
// maxRedirects HTTP redirects automatically (equivalent to curl's -L flag).
func MakeRequestWithContextFollowRedirects(ctx context.Context, client *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, maxRedirects int) (time.Duration, *schemas.BifrostError, func()) {
	unbind := bindRequestContext(req, ctx)
	latency, bifrostErr, wait := makeRequestWithDoFunc(ctx, func() error {
		defer unbind()
		return client.DoRedirects(req, resp, maxRedirects)
	})
	return latency, bifrostErr, wait
}

// DoStreamingRequest performs the initial client.Do for a streaming request and
// records the wait as upstream latency.
//
// Streaming cannot use MakeRequestWithContext: for a streamed response fasthttp
// returns as soon as the headers arrive, and the body is consumed lazily
// afterwards. So this measures time-to-first-byte only — the generation window
// is measured separately, inside idleTimeoutReader.Read. Both are needed;
// counting only one attributes the other to Bifrost.
//
// The wait for headers is bounded: ctx is bound to req for the duration of the
// call, and the client's contextTransport applies the client's ReadTimeout
// (default_request_timeout_in_seconds) and the ctx deadline to the header wait,
// closes the socket when ctx is cancelled, and lifts the deadline once headers
// arrive so the body is governed only by the stream idle timeout
// (maximhq/bifrost#7034). A silent upstream therefore fails with
// fasthttp.ErrTimeout instead of pinning the worker until it closes.
//
// Returns client.Do's error untouched so callers keep their own error
// classification and latency bookkeeping.
func DoStreamingRequest(ctx context.Context, client *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response) error {
	unbind := bindRequestContext(req, ctx)
	startTime := time.Now()
	err := client.Do(req, resp)
	unbind()
	schemas.AddUpstreamLatency(ctx, time.Since(startTime))
	return err
}

// upstreamTimingBody wraps a response body so time blocked reading it counts as
// upstream latency. net/http's client.Do returns at response headers; the body
// still streams from the provider's socket, and an untimed io.ReadAll would
// misattribute that wait to Bifrost overhead.
type upstreamTimingBody struct {
	inner io.ReadCloser
	ctx   context.Context
}

func (b *upstreamTimingBody) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := b.inner.Read(p)
	schemas.AddUpstreamLatency(b.ctx, time.Since(start))
	return n, err
}

func (b *upstreamTimingBody) Close() error { return b.inner.Close() }

// DoHTTPRequest performs a net/http request and records the wait as upstream
// latency. Used by the paths that don't go through fasthttp — Bedrock, which
// builds and signs its own requests, and the media fetcher.
//
// The duration is attributed via req.Context() rather than an explicit ctx
// parameter, so callers that no longer hold the context (Bedrock's
// executeBedrockRequest) need no signature change. Every such request is built
// with http.NewRequestWithContext, so the accumulator is always reachable.
//
// client.Do covers headers only, so the returned body is wrapped to time the
// reads that drain it. Streamed responses consumed through NewIdleTimeoutReader
// are unwrapped there — the idle reader does its own per-chunk timing.
//
// A stream attempt with a first-token deadline (AttemptAbort on the context)
// runs on a child context that the abort cancels, so a missed deadline ends
// both the header wait and the body read without cancelling the request.
func DoHTTPRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	SetUserAgentHTTP(req)
	if abort := AttemptAbortFromContext(req.Context()); abort != nil {
		if abort.Fired() {
			return nil, ErrStreamFirstTokenTimeout
		}
		attemptCtx, cancel := context.WithCancelCause(req.Context())
		go func() {
			select {
			case <-abort.Done():
				cancel(ErrStreamFirstTokenTimeout)
			case <-abort.Stopped():
			case <-attemptCtx.Done():
			}
		}()
		req = req.WithContext(attemptCtx)
	}
	startTime := time.Now()
	resp, err := client.Do(req)
	schemas.AddUpstreamLatency(req.Context(), time.Since(startTime))
	if err == nil && resp != nil && resp.Body != nil {
		resp.Body = &upstreamTimingBody{inner: resp.Body, ctx: req.Context()}
	}
	return resp, err
}

// Deprecated: ConfigureRetry is now handled internally by ConfigureDialer.
// This function is kept for backward compatibility but is no longer needed.
func ConfigureRetry(client *fasthttp.Client) *fasthttp.Client {
	client.RetryIfErr = network.StaleConnectionRetryIfErr
	return client
}

// ConfigureDialer configures the client's connection behavior:
//  1. Sets up the stale-connection retry policy (see network.StaleConnectionRetryIfErr).
//  2. Wraps the Dial function to enable TCP keepalive on all connections,
//     proactively detecting dead connections before fasthttp tries to reuse them.
//  3. Sets client.Name to the Bifrost User-Agent (see network.ApplyBifrostUserAgent).
//
// Must be called AFTER ConfigureProxy (which may set client.Dial to a proxy
// dialer), so the keepalive wrapper composes on top of the proxy connection.
//
// Keepalive parameters:
//   - Idle 10s: first probe after 10s of inactivity (well under the 30s MaxIdleConnDuration)
//   - Interval 5s: subsequent probes every 5s
//   - Count 3: close after 3 failed probes
//
// Dead connections are detected within ~25s (10 + 5*3), before the 30s
// MaxIdleConnDuration expires and the connection is reused.
func ConfigureDialer(client *fasthttp.Client, allowPrivateNetwork bool) *fasthttp.Client {
	// A factory client forwards each request to an inner client that already carries
	// the factory's proxy, dialer and retry policy; it is left as it is.
	if network.IsLiveFasthttpClient(client) {
		return client
	}
	// Set once here rather than per request: fasthttp sends Name only when a request
	// has no User-Agent of its own.
	network.ApplyBifrostUserAgent(client)

	return configureDialer(client, allowPrivateNetwork, func(ctx context.Context, network, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, network, host)
	}, (*net.Dialer).Dial)
}

// Reasons a DialBlockedError carries.
const (
	DialBlockedUnspecified = "unspecified"
	DialBlockedLinkLocal   = "link-local"
	DialBlockedPrivate     = "private"
)

// DialBlockedError reports a resolved address the provider network policy refused to dial.
// Its message names the fix, and NewBifrostUpstreamConnectionError surfaces it to the client.
type DialBlockedError struct {
	IP     net.IP
	Reason string // DialBlockedUnspecified, DialBlockedLinkLocal or DialBlockedPrivate
}

func (e *DialBlockedError) Error() string {
	switch e.Reason {
	case DialBlockedPrivate:
		return fmt.Sprintf("connection to private IP %s is not allowed: set network_config.allow_private_network to true on this provider to reach private endpoints (VPC/PrivateLink endpoints, private DNS, internal gateways)", e.IP)
	case DialBlockedLinkLocal:
		return fmt.Sprintf("connection to link-local IP %s is not allowed: link-local and cloud metadata addresses are always blocked", e.IP)
	default:
		return fmt.Sprintf("connection to unspecified IP %s is not allowed", e.IP)
	}
}

// checkDialIP applies the provider network policy to one resolved address. Unspecified
// (0.0.0.0, ::) and link-local (169.254.x.x, fe80::, which includes cloud metadata) addresses
// are always refused; loopback is always allowed; RFC 1918 and other private addresses are
// refused unless the operator set allow_private_network.
func checkDialIP(ip net.IP, allowPrivateNetwork bool) error {
	if ip.IsUnspecified() {
		return &DialBlockedError{IP: ip, Reason: DialBlockedUnspecified}
	}
	if network.IsLinkLocal(ip) {
		return &DialBlockedError{IP: ip, Reason: DialBlockedLinkLocal}
	}
	if !ip.IsLoopback() && !allowPrivateNetwork && network.IsPrivateIP(ip) {
		return &DialBlockedError{IP: ip, Reason: DialBlockedPrivate}
	}
	return nil
}

// ConfigureNetHTTPDialer applies ConfigureDialer's address policy to a net/http transport, for
// providers whose inference client is net/http (Bedrock's HTTP/2 runtime client). Call it after
// transport.Proxy is set and before network.DialHTTPSProxyWithHopTLS, which dials https proxies
// through the DialContext installed here.
//
// A direct connection resolves the host once, refuses it if any resolved address fails
// checkDialIP, and dials the checked IP literal, so a second DNS answer cannot swap in another
// address (DNS rebinding). IPv4 addresses are tried before IPv6 ones because dialing literals
// gives up net.Dialer's dual-stack racing. TLS still verifies and sends SNI for the request's
// hostname. A connection to a proxy picked by transport.Proxy is dialed as is, matching
// ConfigureDialer, which skips its checks when a proxy dialer is configured: the proxy is
// operator configuration, and it is the proxy that connects to the target.
func ConfigureNetHTTPDialer(transport *http.Transport, allowPrivateNetwork bool) {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	configureNetHTTPDialer(transport, allowPrivateNetwork, net.DefaultResolver.LookupIP, dialer.DialContext)
}

// configureNetHTTPDialer is ConfigureNetHTTPDialer with injectable DNS resolution and dialing.
func configureNetHTTPDialer(
	transport *http.Transport,
	allowPrivateNetwork bool,
	lookupIP func(ctx context.Context, network, host string) ([]net.IP, error),
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
) {
	// Proxy host:port values transport.Proxy has returned. Bounded by the configured proxy and
	// the environment proxies, so it stays a handful of entries for the transport's lifetime.
	var proxyAddrs sync.Map
	if proxy := transport.Proxy; proxy != nil {
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			proxyURL, err := proxy(req)
			if err == nil && proxyURL != nil {
				addr := netHTTPProxyAddr(proxyURL)
				if _, seen := proxyAddrs.Load(addr); !seen {
					proxyAddrs.Store(addr, struct{}{})
				}
			}
			return proxyURL, err
		}
	}
	transport.DialContext = func(ctx context.Context, netw, addr string) (net.Conn, error) {
		if _, isProxy := proxyAddrs.Load(addr); isProxy {
			return dial(ctx, netw, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no usable address resolved for %s", host)
		}
		for _, ip := range ips {
			if blockErr := checkDialIP(ip, allowPrivateNetwork); blockErr != nil {
				return nil, blockErr
			}
		}
		ordered := make([]net.IP, 0, len(ips))
		for _, ip := range ips {
			if ip.To4() != nil {
				ordered = append(ordered, ip)
			}
		}
		for _, ip := range ips {
			if ip.To4() == nil {
				ordered = append(ordered, ip)
			}
		}
		var lastErr error
		for _, ip := range ordered {
			conn, dialErr := dial(ctx, netw, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// netHTTPProxyAddr is the host:port net/http dials for proxyURL, with the scheme's default port.
func netHTTPProxyAddr(proxyURL *url.URL) string {
	if proxyURL.Port() != "" {
		return proxyURL.Host
	}
	port := "80"
	switch proxyURL.Scheme {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}
	return net.JoinHostPort(proxyURL.Hostname(), port)
}

// configureDialer allows tests to control DNS resolution and TCP dialing without
// changing global network state. The dial callback receives the configured dialer.
func configureDialer(
	client *fasthttp.Client,
	allowPrivateNetwork bool,
	lookupIP func(context.Context, string, string) ([]net.IP, error),
	dial func(*net.Dialer, string, string) (net.Conn, error),
) *fasthttp.Client {
	// Configure stale-connection retry policy
	client.RetryIfErr = network.StaleConnectionRetryIfErr

	// Every Bifrost client goes through the context-aware transport: it applies
	// the client's timeouts to the header phase only on streamed responses and
	// closes the socket when the request context ends (see roundtripper.go).
	client.Transport = NewContextTransport()

	existingDial := client.Dial
	existingDialTimeout := client.DialTimeout

	keepAliveCfg := net.KeepAliveConfig{
		Enable:   true,
		Idle:     10 * time.Second,
		Interval: 5 * time.Second,
		Count:    3,
	}

	client.Dial = func(addr string) (net.Conn, error) {
		var conn net.Conn
		var err error

		viaExistingDial := existingDial != nil
		bypassed := false
		if viaExistingDial {
			// Proxy or custom dial function is set — use it, then enable keepalive
			conn, err = existingDial(addr)
			// A no_proxy match on the proxy dialer: connect directly instead,
			// through the same checked path as a client with no proxy at all.
			if errors.Is(err, errBypassProxy) {
				viaExistingDial = false
				bypassed = true
				conn, err = nil, nil
			}
		}

		switch {
		case viaExistingDial:
		case existingDialTimeout != nil && !bypassed:
			// A bypassed target never takes this callback: it has no IP checks.
			// Preserve dial-timeout behavior
			conn, err = existingDialTimeout(addr, client.ReadTimeout)
		default:
			// resolve DNS ourselves, reject private IPs, then dial
			// the IP literal directly — closes the DNS rebinding window that exists
			// between ValidateExternalURL (save time) and this connection.
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			// Bound DNS resolution with the same timeout that governs the TCP
			resolveCtx := context.Background()
			if client.ReadTimeout > 0 {
				var cancel context.CancelFunc
				resolveCtx, cancel = context.WithTimeout(resolveCtx, client.ReadTimeout)
				defer cancel()
			}
			ips, resolveErr := lookupIP(resolveCtx, "ip", host)
			if resolveErr != nil {
				return nil, resolveErr
			}
			dialer := &net.Dialer{
				Timeout:         client.ReadTimeout,
				KeepAliveConfig: keepAliveCfg,
			}
			var lastErr error
			for _, ip := range ips {
				if blockErr := checkDialIP(ip, allowPrivateNetwork); blockErr != nil {
					return nil, blockErr
				}
				conn, err = dial(dialer, "tcp", net.JoinHostPort(ip.String(), port))
				if err == nil {
					break
				}
				lastErr = err
			}
			if conn == nil {
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, fmt.Errorf("no usable address resolved for %s", host)
			}
		}
		if err != nil {
			return nil, err
		}

		// Enable TCP keepalive on the connection
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetKeepAliveConfig(keepAliveCfg)
		}
		return conn, nil
	}

	return client
}

// ConfigureProxy sets up a proxy for the fasthttp client based on the provided configuration.
// It supports HTTP, SOCKS5, and environment-based proxy configurations.
// Returns the configured client or the original client if proxy configuration is invalid.
func ConfigureProxy(client *fasthttp.Client, proxyConfig *schemas.ProxyConfig, logger schemas.Logger) *fasthttp.Client {
	return configureProxy(client, proxyConfig, logger, nil)
}

// configureProxy is ConfigureProxy with schemeFor, which tells the environment dialer a
// target's scheme (nil chooses it by port, see envProxyDialFunc).
func configureProxy(client *fasthttp.Client, proxyConfig *schemas.ProxyConfig, logger schemas.Logger, schemeFor func(addr string) string) *fasthttp.Client {
	if proxyConfig == nil {
		return client
	}

	if proxyConfig.Type == schemas.NoProxy {
		return client
	}

	// The proxy CA is trusted for TLS through the proxy (a TLS-inspecting proxy re-signs
	// targets with it) and, for an https:// proxy URL, for the TLS session with the proxy
	// itself. skip_tls_verify covers only that proxy session: targets are verified.
	if proxyConfig.CACertPEM != nil && proxyConfig.CACertPEM.IsFromSecret() && proxyConfig.CACertPEM.GetValue() == "" {
		errMsg := fmt.Sprintf("invalid proxy configuration: %s references %q but it resolved to an empty value", "proxy.ca_cert_pem", proxyConfig.CACertPEM.GetRawRef())
		getLogger().Error(errMsg)
		client.Dial = dialErrorFunc(errMsg)
		return client
	}
	var caTLS *tls.Config
	if proxyCACertPEM := proxyConfig.CACertPEM.GetValue(); proxyCACertPEM != "" {
		tlsConfig, err := createTLSConfigWithCA(proxyCACertPEM)
		if err != nil {
			getLogger().Warn("Failed to configure custom CA certificate: %v", err)
		} else {
			caTLS = tlsConfig
		}
	}
	proxyTLS := proxyHopTLS(caTLS, proxyConfig.SkipTLSVerify)

	var dialFunc fasthttp.DialFunc
	// Create the appropriate proxy based on type
	switch proxyConfig.Type {
	case schemas.HTTPProxy:
		if proxyConfig.URL != nil && proxyConfig.URL.IsFromSecret() && proxyConfig.URL.GetValue() == "" {
			errMsg := fmt.Sprintf("invalid proxy configuration: %s references %q but it resolved to an empty value", "proxy.url", proxyConfig.URL.GetRawRef())
			getLogger().Error(errMsg)
			client.Dial = dialErrorFunc(errMsg)
			return client
		}
		proxyURLValue := proxyConfig.URL.GetValue()
		if proxyURLValue == "" {
			getLogger().Warn("Warning: HTTP proxy URL is required for setting up proxy")
			return client
		}
		proxyURLValue = proxyURLWithScheme(proxyURLValue, "http")
		proxyURL := proxyURLValue
		proxyUsername := proxyConfig.Username.GetValue()
		proxyPassword := proxyConfig.Password.GetValue()
		if proxyUsername != "" && proxyPassword != "" {
			parsedURL, err := url.Parse(proxyURLValue)
			if err != nil {
				getLogger().Warn("Invalid proxy configuration: invalid HTTP proxy URL")
				return client
			}
			// Set user and password in the parsed URL
			parsedURL.User = url.UserPassword(proxyUsername, proxyPassword)
			proxyURL = parsedURL.String()
		}
		dialFunc = proxyDialFunc(proxyURL, "http", proxyTLS)
	case schemas.Socks5Proxy:
		if proxyConfig.URL != nil && proxyConfig.URL.IsFromSecret() && proxyConfig.URL.GetValue() == "" {
			errMsg := fmt.Sprintf("invalid proxy configuration: %s references %q but it resolved to an empty value", "proxy.url", proxyConfig.URL.GetRawRef())
			getLogger().Error(errMsg)
			client.Dial = dialErrorFunc(errMsg)
			return client
		}
		proxyURLValue := proxyConfig.URL.GetValue()
		if proxyURLValue == "" {
			getLogger().Warn("Warning: SOCKS5 proxy URL is required for setting up proxy")
			return client
		}
		proxyURLValue = proxyURLWithScheme(proxyURLValue, "socks5")
		proxyURL := proxyURLValue
		// Add authentication if provided
		proxyUsername := proxyConfig.Username.GetValue()
		proxyPassword := proxyConfig.Password.GetValue()
		if proxyUsername != "" && proxyPassword != "" {
			parsedURL, err := url.Parse(proxyURLValue)
			if err != nil {
				getLogger().Warn("Invalid proxy configuration: invalid SOCKS5 proxy URL")
				return client
			}
			// Set user and password in the parsed URL
			parsedURL.User = url.UserPassword(proxyUsername, proxyPassword)
			proxyURL = parsedURL.String()
		}
		dialFunc = proxyDialFunc(proxyURL, "socks5", proxyTLS)
	case schemas.EnvProxy:
		// Use environment variables for proxy configuration
		dialFunc = envProxyDialFunc(proxyTLS, schemeFor)
	default:
		getLogger().Warn("Invalid proxy configuration: unsupported proxy type: %s", proxyConfig.Type)
		return client
	}

	if dialFunc != nil {
		if noProxy := proxyConfig.NoProxy; noProxy != "" {
			proxyDial := dialFunc
			dialFunc = func(addr string) (net.Conn, error) {
				if network.MatchesNoProxy(network.DialAddrHost(addr), noProxy) {
					// ConfigureDialer turns this into its own direct dial, so a
					// bypassed host still gets the private-network checks.
					return nil, errBypassProxy
				}
				return proxyDial(addr)
			}
		}
		client.Dial = dialFunc
	}

	if caTLS != nil {
		// The dialers above use proxyTLS for the hop to an https:// proxy; the client's
		// TLS to its targets trusts the proxy CA and never skips verification.
		client.TLSConfig = caTLS
	}

	return client
}

// NetHTTPProxy resolves a ProxyConfig into what a net/http transport needs: the
// Proxy func and, when the proxy carries a CA, a TLS config that trusts it. It is
// the net/http counterpart of ConfigureProxy, so every stack a provider uses reads
// proxy_config by the same rules.
//
// A nil config, type "none", or an http/socks5 config with no URL returns a nil
// Proxy func: the caller keeps its own default. The UI saves "none" when the proxy
// form is left alone, so "none" must mean "not configured", not "force direct".
//
// net/http dispatches on the proxy URL's scheme (HTTP CONNECT for "http", SOCKS5
// for "socks5"), so both types share one path.
func NetHTTPProxy(proxyConfig *schemas.ProxyConfig) (func(*http.Request) (*url.URL, error), *tls.Config, error) {
	proxy, targetTLS, _, err := NetHTTPProxyWithHopTLS(proxyConfig)
	return proxy, targetTLS, err
}

// NetHTTPProxyWithHopTLS is NetHTTPProxy that also returns hopTLS, the TLS config for
// the connection to an https:// proxy itself: its CA and skip_tls_verify. targetTLS
// trusts the same CA (a TLS-inspecting proxy re-signs targets with it) and always
// verifies, so the skip never reaches a target. hopTLS is a separate copy.
func NetHTTPProxyWithHopTLS(proxyConfig *schemas.ProxyConfig) (proxy func(*http.Request) (*url.URL, error), targetTLS, hopTLS *tls.Config, err error) {
	if proxyConfig == nil {
		return nil, nil, nil, nil
	}

	switch proxyConfig.Type {
	case schemas.NoProxy:
		return nil, nil, nil, nil
	case schemas.HTTPProxy, schemas.Socks5Proxy:
		if proxyConfig.URL != nil && proxyConfig.URL.IsFromSecret() && proxyConfig.URL.GetValue() == "" {
			return nil, nil, nil, fmt.Errorf("invalid proxy configuration: %s references %q but it resolved to an empty value", "proxy.url", proxyConfig.URL.GetRawRef())
		}
		proxyURLValue := proxyConfig.URL.GetValue()
		if proxyURLValue == "" {
			getLogger().Warn("Warning: proxy URL is required for setting up proxy")
			return nil, nil, nil, nil
		}
		defaultScheme := "http"
		if proxyConfig.Type == schemas.Socks5Proxy {
			defaultScheme = "socks5"
		}
		parsedURL, err := url.Parse(proxyURLWithScheme(proxyURLValue, defaultScheme))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("invalid proxy configuration: invalid proxy URL: %w", err)
		}
		proxyUsername := proxyConfig.Username.GetValue()
		proxyPassword := proxyConfig.Password.GetValue()
		if proxyUsername != "" && proxyPassword != "" {
			parsedURL.User = url.UserPassword(proxyUsername, proxyPassword)
		}
		proxy = http.ProxyURL(parsedURL)
	case schemas.EnvProxy:
		proxy = EnvProxyFunc()
	default:
		return nil, nil, nil, fmt.Errorf("invalid proxy configuration: unsupported proxy type: %s", proxyConfig.Type)
	}
	if noProxy := proxyConfig.NoProxy; noProxy != "" {
		configured := proxy
		proxy = func(req *http.Request) (*url.URL, error) {
			if network.MatchesNoProxy(req.URL.Hostname(), noProxy) {
				return nil, nil
			}
			return configured(req)
		}
	}

	if proxyConfig.CACertPEM != nil && proxyConfig.CACertPEM.IsFromSecret() && proxyConfig.CACertPEM.GetValue() == "" {
		return nil, nil, nil, fmt.Errorf("invalid proxy configuration: %s references %q but it resolved to an empty value", "proxy.ca_cert_pem", proxyConfig.CACertPEM.GetRawRef())
	}
	var tlsConfig *tls.Config
	if proxyCACertPEM := proxyConfig.CACertPEM.GetValue(); proxyCACertPEM != "" {
		var err error
		tlsConfig, err = createTLSConfigWithCA(proxyCACertPEM)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("invalid proxy configuration: invalid proxy CA certificate: %w", err)
		}
	}

	// targetTLS trusts the proxy CA and never skips verification; skip_tls_verify covers
	// only hopTLS, the https:// proxy's own certificate (see DialHTTPSProxyWithHopTLS).
	return proxy, tlsConfig, proxyHopTLS(tlsConfig, proxyConfig.SkipTLSVerify), nil
}

// proxyHopTLS is the TLS config for the hop to an https:// proxy: a copy of caTLS (the
// proxy CA on the system roots, or nil for the system roots), with verification off when
// skip is set. nil when there is neither a CA nor a skip. caTLS is never modified.
func proxyHopTLS(caTLS *tls.Config, skip bool) *tls.Config {
	var hop *tls.Config
	if caTLS != nil {
		hop = caTLS.Clone()
	}
	return withProxySkipVerify(hop, skip)
}

// withProxySkipVerify turns certificate verification off on the proxy TLS config when
// skip is set (an inherited global proxy with skip_tls_verify), creating one if needed.
func withProxySkipVerify(tlsConfig *tls.Config, skip bool) *tls.Config {
	if !skip {
		return tlsConfig
	}
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tlsConfig.InsecureSkipVerify = true
	return tlsConfig
}

// EnvProxyFunc returns a net/http Proxy func for HTTP_PROXY, HTTPS_PROXY and
// NO_PROXY (upper- or lower-case), read when EnvProxyFunc is called.
//
// http.ProxyFromEnvironment reads the environment once per process and caches it,
// while fasthttp's env dialer (envProxyDialFunc, used by
// ConfigureProxy for type "environment") reads it each time a client is built.
// Reading at client build here keeps a provider's net/http and fasthttp stacks on
// the same values across provider rebuilds.
//
// Like http.ProxyFromEnvironment it picks the variable by request scheme (https ->
// HTTPS_PROXY, http -> HTTP_PROXY) and never proxies localhost or loopback targets.
// One difference: when both spellings of a variable are set, golang.org/x/net's
// httpproxy (used here and by fasthttpproxy) prefers the lowercase one, while the
// copy vendored in net/http prefers the uppercase one. Using x/net everywhere keeps
// every provider stack on the same answer.
func EnvProxyFunc() func(*http.Request) (*url.URL, error) {
	proxyFunc := httpproxy.FromEnvironment().ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		return proxyFunc(req.URL)
	}
}

// ConfigureWebSocketProxy sets up a proxy for a WebSocket dialer from the provider's
// proxy configuration, using the same rules as NetHTTPProxy.
// Unlike ConfigureProxy (which fails fast by swapping in an always-erroring fasthttp.DialFunc on a
// client that's built once and reused silently), this returns an error directly: callers resolve proxy
// configuration fresh on every dial, so a returned error surfaces immediately instead of on first use.
func ConfigureWebSocketProxy(dialer *ws.Dialer, proxyConfig *schemas.ProxyConfig) (*ws.Dialer, error) {
	proxy, tlsConfig, hopTLS, err := NetHTTPProxyWithHopTLS(proxyConfig)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil {
		dialer.TLSClientConfig = tlsConfig
	}
	if proxy == nil {
		return dialer, nil
	}
	// The websocket library's own proxy support knows http and socks5 but not https
	// proxies, so the dialer reaches the proxy through network.DialViaProxyTLS, as
	// every other provider stack does. The library calls NetDialTLSContext only for
	// wss:// and then skips its own TLS, and NetDialContext for ws://, so the scheme
	// the proxy is chosen by is still the request's.
	dialer.Proxy = nil
	dialer.NetDialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialWebSocketUpstream(ctx, proxy, "http", addr, hopTLS)
	}
	dialer.NetDialTLSContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		conn, err := dialWebSocketUpstream(ctx, proxy, "https", addr, hopTLS)
		if err != nil {
			return nil, err
		}
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if dialer.TLSClientConfig != nil {
			cfg = dialer.TLSClientConfig.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = network.DialAddrHost(addr)
		}
		// The upgrade is an HTTP/1.1 request: never let the upstream pick h2.
		cfg.NextProtos = []string{"http/1.1"}
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return dialer, nil
}

// DialHTTPSProxyWithHopTLS makes transport reach an https:// proxy with hopTLS (see
// NetHTTPProxyWithHopTLS) instead of TLSClientConfig; see network.DialHTTPSProxyWithHopTLS.
func DialHTTPSProxyWithHopTLS(transport *http.Transport, hopTLS *tls.Config) {
	network.DialHTTPSProxyWithHopTLS(transport, hopTLS)
}

// dialWebSocketUpstream opens the TCP stream to a WebSocket upstream: through the proxy
// that proxy picks for scheme://addr, or directly when it picks none.
func dialWebSocketUpstream(ctx context.Context, proxy func(*http.Request) (*url.URL, error), scheme, addr string, proxyTLS *tls.Config) (net.Conn, error) {
	proxyURL, err := proxy(&http.Request{URL: &url.URL{Scheme: scheme, Host: addr}})
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	return network.DialViaProxyTLS(ctx, proxyURL, addr, proxyTLS)
}

// NewProviderHTTPClient builds the *http.Client a provider hands to libraries that
// only accept one, for calls that do not go to its inference endpoint: OAuth token
// exchange and refresh (golang.org/x/oauth2 for Vertex and Databricks, azidentity for
// Azure). Only the API is net/http. Requests run on fasthttp through
// fasthttpRoundTripper, over a client whose proxy comes from the same ConfigureProxy
// the inference clients use, so there is one proxy implementation for every
// provider call except Bedrock's HTTP/2 runtime client.
//
// When proxy_config names a proxy, it is used. Otherwise the client proxies from the
// environment (HTTP_PROXY, HTTPS_PROXY, NO_PROXY), as http.DefaultTransport did for
// these calls before, so a deployment that relied on HTTPS_PROXY sees no change.
//
// Local and instance-metadata targets always connect directly (see
// network.IsLocalOrMetadataHost), and direct connections are not held to ConfigureDialer's
// private-network rules: managed identity must reach IMDS at 169.254.169.254, and a
// token endpoint behind private link resolves to a private address. That is the
// reach these calls had on http.DefaultTransport.
//
// TLS follows network_config (custom CA, insecure_skip_verify) layered on the proxy's
// CA, via ConfigureTLS. An invalid proxy or TLS config does not fail provider
// construction: every request returns the configuration error instead.
func NewProviderHTTPClient(proxyConfig *schemas.ProxyConfig, networkConfig schemas.NetworkConfig, logger schemas.Logger) *http.Client {
	timeout := time.Duration(networkConfig.DefaultRequestTimeoutInSeconds) * time.Second
	client := &fasthttp.Client{
		ReadTimeout:              timeout,
		WriteTimeout:             timeout,
		MaxIdleConnDuration:      30 * time.Second,
		MaxResponseBodySize:      maxAuthResponseBytes,
		NoDefaultUserAgentHeader: true,
	}
	effective := proxyConfig
	if !namesProxy(proxyConfig) {
		effective = &schemas.ProxyConfig{Type: schemas.EnvProxy}
	}
	schemes := &sync.Map{} // dial address -> request scheme, for the environment dialer
	client = configureProxy(client, effective, logger, func(addr string) string {
		if scheme, ok := schemes.Load(addr); ok {
			return scheme.(string)
		}
		return ""
	})
	client = ConfigureTLS(client, networkConfig, logger)
	client.Dial = directForLocalTargets(client.Dial, timeout)
	client.Transport = NewContextTransport()
	return &http.Client{Transport: &fasthttpRoundTripper{client: client, schemes: schemes}, Timeout: timeout}
}

// NewHTTPClientOn returns an *http.Client that sends its requests on client, for a call that
// must keep the inference client's ConfigureProxy, ConfigureDialer and ConfigureTLS setup but
// goes through a library or helper that only takes an *http.Client.
func NewHTTPClientOn(client *fasthttp.Client, timeout time.Duration) *http.Client {
	return &http.Client{Transport: &fasthttpRoundTripper{client: client}, Timeout: timeout}
}

// namesProxy reports whether proxyConfig names a proxy. nil, an empty type and the
// UI's default "none" all mean "not configured".
func namesProxy(proxyConfig *schemas.ProxyConfig) bool {
	return proxyConfig != nil && proxyConfig.Type != "" && proxyConfig.Type != schemas.NoProxy
}

// directForLocalTargets wraps a proxy dialer for the auth client. Local and
// instance-metadata targets, no_proxy matches (errBypassProxy) and a client with no
// proxy dialer at all connect directly with a plain dial.
func directForLocalTargets(proxyDial fasthttp.DialFunc, timeout time.Duration) fasthttp.DialFunc {
	dialer := &net.Dialer{Timeout: timeout}
	direct := func(addr string) (net.Conn, error) {
		return dialer.Dial("tcp", addr)
	}
	if proxyDial == nil {
		return direct
	}
	return func(addr string) (net.Conn, error) {
		if network.IsLocalOrMetadataHost(network.DialAddrHost(addr)) {
			return direct(addr)
		}
		conn, err := proxyDial(addr)
		if errors.Is(err, errBypassProxy) {
			return direct(addr)
		}
		return conn, err
	}
}

// fasthttpRoundTripper implements http.RoundTripper on a fasthttp.Client, so
// libraries that require an *http.Client run on the same dialer, proxy and TLS
// setup as the rest of the provider. http.Client calls RoundTrip once per redirect
// hop, so redirect handling and CheckRedirect keep working above it.
//
// The response body is buffered: these calls (token exchange, bounded URL fetches)
// are small, and fasthttp returns the body in a pooled buffer that must be copied
// out before the response is released anyway.
//
// The request context is honoured the way net/http honours it: the context
// transport (NewContextTransport) closes the socket once the request is on the
// wire, and RoundTrip itself returns ctx.Err() as soon as the context ends, even
// while fasthttp is still dialing, which fasthttp cannot interrupt.
type fasthttpRoundTripper struct {
	client  *fasthttp.Client
	schemes *sync.Map // non-nil: record each request's scheme under its dial address
}

// maxAuthResponseBytes caps a token or credential response on the auth client:
// fasthttpRoundTripper buffers the whole body, so an unbounded one would be held twice.
const maxAuthResponseBytes = 4 << 20

// dialAddr is the host:port fasthttp dials for u, the port defaulted by scheme.
func dialAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (rt *fasthttpRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}

	freq := fasthttp.AcquireRequest()
	fresp := fasthttp.AcquireResponse()
	release := func() {
		fasthttp.ReleaseRequest(freq)
		fasthttp.ReleaseResponse(fresp)
	}
	if rt.schemes != nil {
		rt.schemes.Store(dialAddr(req.URL), req.URL.Scheme)
	}
	freq.SetRequestURI(req.URL.String())
	freq.Header.SetMethod(req.Method)
	for name, values := range req.Header {
		for _, value := range values {
			freq.Header.Add(name, value)
		}
	}
	if req.Host != "" && req.Host != req.URL.Host {
		freq.UseHostHeader = true
		freq.Header.SetHost(req.Host)
	}
	if body != nil {
		freq.SetBody(body)
	}

	ctx := req.Context()
	unbind := bindRequestContext(freq, ctx)
	done := make(chan error, 1)
	go func() {
		done <- rt.client.Do(freq, fresp)
	}()

	var err error
	select {
	case err = <-done:
		unbind()
	case <-ctx.Done():
		// fasthttp may still be dialing; let it finish in the background and
		// release the pooled objects only once it has.
		go func() {
			<-done
			unbind()
			release()
		}()
		return nil, ctx.Err()
	}
	defer release()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}

	statusCode := fresp.StatusCode()
	resp := &http.Response{
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		StatusCode: statusCode,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Request:    req,
	}
	for name, value := range fresp.Header.All() {
		resp.Header.Add(string(name), string(value))
	}
	respBody := append([]byte(nil), fresp.Body()...)
	resp.Body = io.NopCloser(bytes.NewReader(respBody))
	resp.ContentLength = int64(len(respBody))
	return resp, nil
}

// createTLSConfigWithCA creates a TLS configuration with a custom CA certificate
// appended to the system root CA pool.
func createTLSConfigWithCA(caCertPEM string) (*tls.Config, error) {
	// Get the system root CA pool
	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		// If we can't get system certs, create a new pool
		rootCAs = x509.NewCertPool()
	}

	// Append the custom CA certificate
	if !rootCAs.AppendCertsFromPEM([]byte(caCertPEM)) {
		return nil, fmt.Errorf("failed to parse CA certificate PEM")
	}

	return &tls.Config{
		RootCAs:    rootCAs,
		MinVersion: tls.VersionTLS12,
	}, nil
}

// ConfigureTLS applies TLS settings from NetworkConfig to the fasthttp client.
// It merges with any existing TLSConfig (e.g., from ConfigureProxy).
func ConfigureTLS(client *fasthttp.Client, networkConfig schemas.NetworkConfig, logger schemas.Logger) *fasthttp.Client {
	tlsConfig, err := networkTLSConfig(client.TLSConfig, networkConfig, logger)
	if err != nil {
		logger.Error(err.Error())
		client.Dial = dialErrorFunc(err.Error())
		return client
	}
	client.TLSConfig = tlsConfig
	return client
}

// networkTLSConfig layers NetworkConfig's TLS settings (insecure_skip_verify, a
// custom CA) onto base, which may already trust a proxy CA. base is returned
// unchanged when neither setting is present, and never mutated otherwise.
func networkTLSConfig(base *tls.Config, networkConfig schemas.NetworkConfig, logger schemas.Logger) (*tls.Config, error) {
	if networkConfig.CACertPEM != nil && networkConfig.CACertPEM.IsFromSecret() && networkConfig.CACertPEM.GetValue() == "" {
		return nil, fmt.Errorf("invalid provider configuration: %s references %q but it resolved to an empty value", "network_config.ca_cert_pem", networkConfig.CACertPEM.GetRawRef())
	}

	caCertPEM := networkConfig.CACertPEM.GetValue()
	if !networkConfig.InsecureSkipVerify && caCertPEM == "" {
		return base, nil
	}

	tlsConfig := base
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsConfig = tlsConfig.Clone()
	}

	if networkConfig.InsecureSkipVerify {
		logger.Warn("insecure_skip_verify is enabled for provider — TLS certificate verification is disabled. Not recommended for production.")
		tlsConfig.InsecureSkipVerify = true
	}

	if caCertPEM != "" {
		caTLSConfig, err := createTLSConfigWithCA(caCertPEM)
		if err != nil {
			logger.Warn("Failed to configure custom CA certificate for provider: %v", err)
		} else {
			if tlsConfig.RootCAs != nil {
				tlsConfig.RootCAs = tlsConfig.RootCAs.Clone()
				// Merge: append network CA to existing pool (e.g. from proxy)
				if !tlsConfig.RootCAs.AppendCertsFromPEM([]byte(caCertPEM)) {
					logger.Warn("Failed to append CA certificate to existing TLS config")
				}
			} else {
				tlsConfig.RootCAs = caTLSConfig.RootCAs
			}
		}
	}

	return tlsConfig, nil
}

// proxyDialFunc returns a fasthttp dialer that reaches each target through rawURL with
// network.DialViaProxy: dual-stack, and bounded by network.ProxyHandshakeTimeout for the
// dial and the CONNECT or SOCKS5 handshake. fasthttp calls a Dial func without any
// deadline, and fasthttpproxy's dialers wait for the handshake indefinitely, so a proxy
// that accepts connections and never answers used to hang every request. A URL without
// a scheme takes defaultScheme. proxyTLS verifies an https:// proxy (nil: system roots).
func proxyDialFunc(rawURL, defaultScheme string, proxyTLS *tls.Config) fasthttp.DialFunc {
	proxyURL, err := url.Parse(proxyURLWithScheme(rawURL, defaultScheme))
	if err != nil {
		return dialErrorFunc("invalid proxy configuration: invalid proxy URL")
	}
	return func(addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), proxyHandshakeTimeout)
		defer cancel()
		return network.DialViaProxyTLS(ctx, proxyURL, addr, proxyTLS)
	}
}

// proxyURLWithScheme prefixes a proxy URL written without a scheme (host:port) with
// defaultScheme, the scheme of its proxy type. It must run before url.Parse, which reads
// "proxy.corp:3128" as scheme "proxy.corp" and refuses "127.0.0.1:3128", so every stack
// (fasthttp, net/http, WebSocket) reads a bare proxy_config URL the same way.
func proxyURLWithScheme(rawURL, defaultScheme string) string {
	if strings.Contains(rawURL, "://") {
		return rawURL
	}
	return defaultScheme + "://" + rawURL
}

// proxyHandshakeTimeout bounds the dial and handshake of provider proxy dialers. A
// variable so tests can shorten it.
var proxyHandshakeTimeout = network.ProxyHandshakeTimeout

// envProxyDialFunc is the fasthttp dialer for proxy_config type "environment". It
// reads HTTP_PROXY, HTTPS_PROXY and NO_PROXY (either case) once, when the client is
// built, and reaches each proxy through network.DialViaProxy (dual-stack, bounded
// handshake).
//
// It replaces fasthttpproxy.FasthttpProxyHTTPDialer. That dialer connects to the proxy
// over tcp4 only, waits for the handshake indefinitely, and for a target it should not
// proxy (a NO_PROXY match, localhost, no variable set) dials the target itself, which
// skips the checks the caller's direct dial applies: ConfigureDialer's private-network
// rules for inference, the SSRF dialer for URL fetches. This one returns errBypassProxy
// instead, so every direct connection goes through the caller.
//
// A fasthttp dialer sees only host:port, not the scheme. schemeFor supplies it when the
// caller knows it (the auth client records each request's scheme); with nil, or when it
// returns "", the variable is chosen by port the way fasthttpproxy chooses it: 443 uses
// HTTPS_PROXY, any other port uses HTTP_PROXY.
// proxyTLS verifies an https:// proxy the variables name (nil: system roots).
func envProxyDialFunc(proxyTLS *tls.Config, schemeFor func(addr string) string) fasthttp.DialFunc {
	proxyFunc := httpproxy.FromEnvironment().ProxyFunc()
	return func(addr string) (net.Conn, error) {
		scheme := ""
		if schemeFor != nil {
			scheme = schemeFor(addr)
		}
		if scheme == "" {
			scheme = "http"
			if strings.HasSuffix(addr, ":443") {
				scheme = "https"
			}
		}
		proxyURL, err := proxyFunc(&url.URL{Scheme: scheme, Host: addr})
		if err != nil {
			return nil, fmt.Errorf("invalid proxy configuration: %w", err)
		}
		if proxyURL == nil {
			return nil, errBypassProxy
		}
		ctx, cancel := context.WithTimeout(context.Background(), proxyHandshakeTimeout)
		defer cancel()
		return network.DialViaProxyTLS(ctx, proxyURL, addr, proxyTLS)
	}
}

// errBypassProxy is returned by the proxy dialers ConfigureProxy installs when the
// target should not be proxied (a no_proxy or NO_PROXY match, or no environment
// proxy for it). The caller's direct dial catches it: ConfigureDialer for inference
// clients, the SSRF dialer for URL fetches, directForLocalTargets for auth clients.
var errBypassProxy = errors.New("target matches no_proxy: dial directly")

func dialErrorFunc(message string) fasthttp.DialFunc {
	return func(_ string) (net.Conn, error) {
		return nil, fmt.Errorf("%s", message)
	}
}

// hopByHopHeaders are HTTP/1.1 headers that must not be forwarded by proxies.
var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"proxy-connection":    true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// filterHeaders filters out hop-by-hop headers and returns only the allowed headers.
func filterHeaders(headers map[string][]string) map[string][]string {
	filtered := make(map[string][]string, len(headers))
	for k, v := range headers {
		if !hopByHopHeaders[strings.ToLower(k)] {
			filtered[k] = v
		}
	}
	return filtered
}

// providerResponseFilterHeaders are headers to exclude when forwarding provider response headers.
// These are transport-level headers that don't apply when re-serving the response, plus the
// exact credential names from the /genai_passthrough leak (#3954). It is one of the two rules
// applied by shouldFilterProviderResponseHeader; the other catches credential names this list
// does not enumerate.
var providerResponseFilterHeaders = map[string]bool{
	"content-length":                   true,
	"content-encoding":                 true,
	"content-type":                     true,
	"transfer-encoding":                true,
	"connection":                       true,
	"keep-alive":                       true,
	"proxy-connection":                 true,
	"proxy-authenticate":               true,
	"proxy-authorization":              true,
	"authorization":                    true,
	"x-goog-api-key":                   true,
	"x-api-key":                        true,
	"api-key":                          true,
	"cookie":                           true,
	"set-cookie":                       true,
	"set-cookie2":                      true,
	"www-authenticate":                 true,
	"te":                               true,
	"trailer":                          true,
	"upgrade":                          true,
	"host":                             true,
	"date":                             true,
	"server":                           true,
	"alt-svc":                          true,
	"strict-transport-security":        true,
	"access-control-allow-origin":      true,
	"access-control-allow-methods":     true,
	"access-control-allow-headers":     true,
	"access-control-expose-headers":    true,
	"access-control-allow-credentials": true,
	"access-control-max-age":           true,
}

// shouldFilterProviderResponseHeader reports whether a provider response header must not be
// re-served to the caller. The name is expected to already be lowercased.
//
// Two rules apply. A header is dropped when it is a transport-level or known-credential name in
// providerResponseFilterHeaders, or when schemas.IsSensitiveHeader classifies its name as
// credential-bearing. The second rule exists because a name-by-name denylist necessarily lags:
// network_config.extra_headers supports arbitrary custom authentication headers, and some
// upstreams echo request headers back (e.g. Google's file-download 302), so the set of credential
// names that can appear in a provider response is open-ended. Sharing the classifier already used
// by the telemetry redaction path keeps the two definitions of "credential" from diverging.
func shouldFilterProviderResponseHeader(nameLower string) bool {
	return providerResponseFilterHeaders[nameLower] || schemas.IsSensitiveHeader(nameLower)
}

// ExtractProviderResponseHeaders extracts and filters response headers from a
// fasthttp response. Transport-level and credential-bearing headers are excluded.
func ExtractProviderResponseHeaders(resp *fasthttp.Response) map[string]string {
	if resp == nil {
		return nil
	}
	headers := make(map[string]string)
	resp.Header.VisitAll(func(key, value []byte) {
		k := string(key)
		if shouldFilterProviderResponseHeader(strings.ToLower(k)) {
			return
		}
		v := string(value)
		if existing, ok := headers[k]; ok && existing != "" {
			headers[k] = existing + ", " + v
		} else {
			headers[k] = v
		}
	})
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// ExtractPassthroughProviderResponseHeaders extracts and filters response headers from a
// fasthttp response. Transport-level and credential-bearing headers are excluded, except
// content-type, which the passthrough response must retain. A content-type the upstream did
// not send stays absent: fasthttp otherwise reports text/plain for it, which mislabels streams.
func ExtractPassthroughProviderResponseHeaders(resp *fasthttp.Response) map[string]string {
	if resp == nil {
		return nil
	}
	resp.Header.SetNoDefaultContentType(true)
	headers := make(map[string]string)
	resp.Header.VisitAll(func(key, value []byte) {
		k := string(key)
		kLower := strings.ToLower(k)
		if shouldFilterProviderResponseHeader(kLower) && kLower != "content-type" {
			return
		}
		v := string(value)
		if existing, ok := headers[k]; ok && existing != "" {
			headers[k] = existing + ", " + v
		} else {
			headers[k] = v
		}
	})
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// ExtractProviderResponseHeadersFromHTTP extracts and filters response headers
// from a standard net/http response. Transport-level and credential-bearing headers
// are excluded. Used by providers like Bedrock that use net/http instead of fasthttp.
func ExtractProviderResponseHeadersFromHTTP(resp *http.Response) map[string]string {
	if resp == nil {
		return nil
	}
	headers := make(map[string]string)
	for k, values := range resp.Header {
		if !shouldFilterProviderResponseHeader(strings.ToLower(k)) && len(values) > 0 {
			headers[k] = strings.Join(values, ", ")
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// ExtractPassthroughProviderResponseHeadersFromHTTP is the net/http twin of
// ExtractPassthroughProviderResponseHeaders: a passthrough caller decodes the body by the upstream
// Content-Type, so it is kept even though the generic provider-header filter drops it.
func ExtractPassthroughProviderResponseHeadersFromHTTP(resp *http.Response) map[string]string {
	if resp == nil {
		return nil
	}
	headers := make(map[string]string)
	for k, values := range resp.Header {
		kLower := strings.ToLower(k)
		if shouldFilterProviderResponseHeader(kLower) && kLower != "content-type" {
			continue
		}
		if len(values) > 0 {
			headers[k] = strings.Join(values, ", ")
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// SetExtraHeaders sets additional headers from NetworkConfig to the fasthttp request.
// This allows users to configure custom headers for their provider requests.
// Header keys are canonicalized using textproto.CanonicalMIMEHeaderKey to avoid duplicates.
// It accepts a list of headers (all canonicalized) to skip for security reasons.
// Headers are only set if they don't already exist on the request to avoid overwriting important headers.
func SetExtraHeaders(ctx context.Context, req *fasthttp.Request, extraHeaders map[string]schemas.SecretVar, skipHeaders []string) {
	for key, value := range extraHeaders {
		canonicalKey := textproto.CanonicalMIMEHeaderKey(key)
		if skipHeaders != nil {
			if slices.Contains(skipHeaders, key) {
				continue
			}
		}
		// Only set the header if it doesn't already exist to avoid overwriting important headers
		if len(req.Header.Peek(canonicalKey)) == 0 {
			req.Header.Set(canonicalKey, value.GetValue())
		}
	}
	// Give priority to extra headers in the context
	if extraHeaders, ok := (ctx).Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
		for k, values := range filterHeaders(extraHeaders) {
			if skipHeaders != nil && slices.Contains(skipHeaders, strings.ToLower(k)) {
				continue
			}
			for i, v := range values {
				if i == 0 {
					req.Header.Set(k, v)
				} else {
					req.Header.Add(k, v)
				}
			}
		}
	}
}

// internalHeaderPrefix marks Bifrost's own request headers (x-bf-vk and friends). They carry
// gateway credentials and must never be forwarded to a provider.
const internalHeaderPrefix = "x-bf-"

// netHTTPDefaultUserAgent is what net/http sends when a request sets no User-Agent.
const netHTTPDefaultUserAgent = "Go-http-client/1.1"

// SetUserAgentHTTP sets the Bifrost User-Agent (network.BifrostUserAgent) on a net/http
// request, the net/http counterpart of the Name ConfigureDialer gives fasthttp clients.
// Only the library default is replaced: net/http omits the header when the value is
// empty, so a present key other than the default is a deliberate choice and is kept.
// When the Bifrost User-Agent is turned off, the request is left untouched.
func SetUserAgentHTTP(req *http.Request) {
	ua := network.BifrostUserAgent()
	if ua == "" {
		return
	}
	// A struct-literal request can carry a nil Header, which http.Client would
	// initialize later. DoHTTPRequest is exported, so initialize it here before
	// the write below.
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	if values, ok := req.Header["User-Agent"]; ok {
		if len(values) == 0 || values[0] != netHTTPDefaultUserAgent {
			return
		}
	}
	req.Header.Set("User-Agent", ua)
}

// supportedBufferedContentEncodings are the response codings handled by
// CheckAndDecodeBody. Accept-Encoding passthrough is intersected with this set
// so Bifrost never advertises an upstream response format it cannot parse.
var supportedBufferedContentEncodings = map[string]struct{}{
	"identity": {},
	"gzip":     {},
	"x-gzip":   {},
	"deflate":  {},
	"br":       {},
	"zstd":     {},
}

// supportedStreamingContentEncodings are the codings handled incrementally by
// DecompressStreamBody. Keep this separate from the buffered set: advertising
// Brotli or zstd on an SSE request would be unsafe until the stream reader can
// decode those formats without buffering the whole response.
var supportedStreamingContentEncodings = map[string]struct{}{
	"identity": {},
	"gzip":     {},
	"x-gzip":   {},
}

func filterSupportedAcceptEncodings(values []string, supportedEncodings map[string]struct{}) []string {
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}

			coding := item
			if separator := strings.IndexByte(coding, ';'); separator >= 0 {
				coding = coding[:separator]
			}
			coding = strings.ToLower(strings.TrimSpace(coding))
			if _, ok := supportedEncodings[coding]; ok {
				// Preserve parameters such as q-values while normalizing the list into
				// one header value below.
				filtered = append(filtered, item)
			}
		}
	}
	return filtered
}

// SetPassthroughHeaders applies the caller's raw request headers captured for Anthropic OAuth
// passthrough, where the caller's token is the upstream credential. ONLY the Anthropic provider
// may call this: every other provider authenticates with its own configured credentials, so
// forwarding these would leak x-bf-* upstream and, on Bedrock, break SigV4 when a hop rewrites
// x-forwarded-for. Hop-by-hop headers are dropped by filterHeaders, x-bf-* never leaves the gateway.
func SetPassthroughHeaders(ctx context.Context, req *fasthttp.Request, provider schemas.ModelProvider, skipHeaders []string) {
	setPassthroughHeaders(ctx, req, provider, skipHeaders, supportedBufferedContentEncodings)
}

// SetPassthroughHeadersForStreaming applies OAuth passthrough headers while
// advertising only response codings that Bifrost can decode incrementally.
func SetPassthroughHeadersForStreaming(ctx context.Context, req *fasthttp.Request, provider schemas.ModelProvider, skipHeaders []string) {
	setPassthroughHeaders(ctx, req, provider, skipHeaders, supportedStreamingContentEncodings)
}

func setPassthroughHeaders(ctx context.Context, req *fasthttp.Request, provider schemas.ModelProvider, skipHeaders []string, supportedEncodings map[string]struct{}) {
	// Gate on the provider here rather than at the call sites: the Anthropic request handlers
	// are shared with azure, vertex, bedrockmantle, vllm, sgl, deepseek and fireworks, so a
	// call-site check would silently forward the caller's credential to all of them.
	if provider != schemas.Anthropic {
		return
	}
	headers, ok := (ctx).Value(schemas.BifrostContextKeyPassthroughHeaders).(map[string][]string)
	if !ok {
		return
	}
	for k, values := range filterHeaders(headers) {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, internalHeaderPrefix) {
			continue
		}
		if skipHeaders != nil && slices.Contains(skipHeaders, lower) {
			continue
		}
		// Bifrost owns the body it sends, so a caller cannot override its content type.
		if lower == "content-type" {
			continue
		}
		if lower == "accept-encoding" {
			// Filtering must never widen what the upstream may send: an omitted
			// Accept-Encoding means any coding is acceptable (RFC 9110 12.5.3), so a
			// caller list that filters down to nothing pins identity instead of
			// dropping the header. Without this, a streaming caller asking for br
			// alone would let the upstream answer in br, which DecompressStreamBody
			// cannot decode, and the SSE parser would see raw compressed bytes.
			if supported := filterSupportedAcceptEncodings(values, supportedEncodings); len(supported) > 0 {
				req.Header.Set(k, strings.Join(supported, ", "))
			} else {
				req.Header.Set(k, "identity")
			}
			continue
		}
		for i, v := range values {
			if i == 0 {
				req.Header.Set(k, v)
			} else {
				req.Header.Add(k, v)
			}
		}
	}
}

// StripCallerAuthForInsecureURL removes a forwarded caller Authorization header from
// passthrough safe headers when the resolved upstream URL is neither HTTPS nor a
// loopback address (RFC 6750 section 5.3; loopback is exempt per the RFC 8252
// section 8.3 rationale - the bytes never leave the machine). The transport vets
// which providers may receive caller auth, but the provider BaseURL is resolved in
// core, so this is the last place that sees the final scheme. Stripping fails
// closed: key selection was skipped for caller-auth requests, so an insecure
// upstream sees an unauthenticated request instead of a cleartext token.
func StripCallerAuthForInsecureURL(requestURL string, safeHeaders map[string]string) {
	if len(safeHeaders) == 0 {
		return
	}
	u, err := url.Parse(requestURL)
	if err == nil && (strings.EqualFold(u.Scheme, "https") || isLoopbackHost(u.Hostname())) {
		return
	}
	for k := range safeHeaders {
		if strings.EqualFold(k, "authorization") {
			delete(safeHeaders, k)
		}
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// passthroughPathDelimiters restores the bytes a client sent for a decoded passthrough path
// before it is joined onto the base URL: a literal % can only have arrived as %25 and is
// re-encoded first (the replacer is single-pass, so the %3F/%23 it emits are not touched),
// and ? and # would otherwise end the path as a query or fragment.
var passthroughPathDelimiters = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// BuildPassthroughURL joins a provider base URL with a caller-supplied passthrough path and
// raw query, and refuses any combination whose resolved authority differs from the base URL.
// The path arrives percent-decoded from the transport and is sent on as received, except
// that %, ? and # are re-encoded (see passthroughPathDelimiters) so the upstream sees the
// bytes the client sent; nothing is cleaned or normalised. It must already be a rooted path:
// empty, or starting with exactly one "/". A remainder such as "@host/x" or "//host/x"
// appended to a bare origin would otherwise turn the base host into userinfo or a
// scheme-relative authority and send the operator's credential to a caller-chosen host. The
// transport validates the path before dispatch; this is the last check before the dial.
func BuildPassthroughURL(baseURL, path, rawQuery string) (string, error) {
	base := strings.TrimRight(baseURL, "/")
	baseParsed, err := url.Parse(base)
	if err != nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return "", fmt.Errorf("invalid provider base url %q", baseURL)
	}
	if path != "" && (!strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//")) {
		return "", fmt.Errorf("invalid passthrough path %q: must be a rooted path", path)
	}
	// The transport hands over the decoded path, so a client's %25, %3F or %23 arrives as a
	// literal %, ? or #. Joined as-is the upstream would decode % once more or see the path
	// end at the ? or #; re-encode them so the path stays exactly what was sent. The real
	// query arrives separately in rawQuery.
	path = passthroughPathDelimiters.Replace(path)
	full := base + path
	if rawQuery != "" {
		full += "?" + rawQuery
	}
	resolved, err := url.Parse(full)
	if err != nil {
		return "", fmt.Errorf("invalid passthrough url: %w", err)
	}
	if resolved.Scheme != baseParsed.Scheme || resolved.Host != baseParsed.Host || resolved.User.String() != baseParsed.User.String() {
		return "", fmt.Errorf("passthrough url does not stay on provider host %q", baseParsed.Host)
	}
	return full, nil
}

// GetPathFromContext gets the path from the context, if it exists, otherwise returns the default path.
func GetPathFromContext(ctx context.Context, defaultPath string) string {
	if pathInContext, ok := ctx.Value(schemas.BifrostContextKeyURLPath).(string); ok {
		return pathInContext
	}
	return defaultPath
}

// IsAbsoluteRequestURL reports whether a request-path override is a full URL (scheme and host)
// that GetRequestPath sends requests to directly, rather than a path on the provider's base URL.
func IsAbsoluteRequestURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	return err == nil && u != nil && u.IsAbs() && u.Host != ""
}

// GetRequestPath gets the request path from the context, if it exists, checking for path overrides in the custom provider config.
// It returns the resolved value and a boolean indicating whether the value is a full absolute URL.
// If the boolean is false, the returned string is a path (leading slash ensured).
func GetRequestPath(ctx context.Context, defaultPath string, customProviderConfig *schemas.CustomProviderConfig, requestType schemas.RequestType) (string, bool) {
	// If path/url set in context, return it.
	if pathInContext, ok := ctx.Value(schemas.BifrostContextKeyURLPath).(string); ok {
		trimmed := strings.TrimSpace(pathInContext)
		if u, err := url.Parse(trimmed); err == nil && u != nil && u.IsAbs() && u.Host != "" {
			return trimmed, true
		}
		return trimmed, false
	}

	// If path override set in custom provider config, return it.
	if customProviderConfig != nil && customProviderConfig.RequestPathOverrides != nil {
		if raw, ok := customProviderConfig.RequestPathOverrides[requestType]; ok {
			override := strings.TrimSpace(raw)
			if override == "" {
				return defaultPath, false
			}

			// Treat absolute URLs with scheme+host as full URLs.
			if IsAbsoluteRequestURL(override) {
				return override, true
			}

			// Otherwise treat as a path override (ensure leading slash).
			if !strings.HasPrefix(override, "/") {
				override = "/" + override
			}
			return override, false
		}
	}

	// Return default path.
	return defaultPath, false
}

type RequestBodyGetter interface {
	GetRawRequestBody() []byte
}

// CheckAndGetRawRequestBody checks if the raw request body should be used, and returns it if it exists.
func CheckAndGetRawRequestBody(ctx context.Context, request RequestBodyGetter) ([]byte, bool) {
	if rawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && rawBody {
		return request.GetRawRequestBody(), true
	}
	return nil, false
}

type RequestBodyWithExtraParams interface {
	GetExtraParams() map[string]interface{}
}

// IsLargePayloadPassthroughEnabled returns true when large payload mode has already
// prepared an upstream body reader in context.
func IsLargePayloadPassthroughEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
	if !ok || !isLargePayload {
		return false
	}
	reader, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadReader).(io.Reader)
	return ok && reader != nil
}

// ApplyLargePayloadRequestBody applies the request body reader from context to the
// outgoing provider request. Returns true when a streaming body was applied.
func ApplyLargePayloadRequestBody(ctx context.Context, req *fasthttp.Request) bool {
	return ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, "")
}

const largePayloadModelRewriteScanBytes = 256 * 1024

// ApplyLargePayloadRequestBodyWithModelNormalization applies the streaming body
// reader from context and optionally rewrites prefixed model values for JSON
// passthrough requests (for example "openai/gpt-5" -> "gpt-5").
// This preserves low-memory streaming while keeping large-payload behavior
// aligned with the normal parsed path that strips provider prefixes.
func ApplyLargePayloadRequestBodyWithModelNormalization(
	ctx context.Context,
	req *fasthttp.Request,
	defaultProvider schemas.ModelProvider,
) bool {
	if req == nil || !IsLargePayloadPassthroughEnabled(ctx) {
		return false
	}

	bodyReader, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadReader).(io.Reader)
	bodySize := -1
	if contentLength, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadContentLength).(int); ok {
		bodySize = contentLength
	}

	contentType, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadContentType).(string)
	if contentType != "" {
		ctLower := strings.ToLower(contentType)
		if metadata, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMetadata).(*schemas.LargePayloadMetadata); ok && metadata != nil {
			if rawModel := strings.TrimSpace(metadata.Model); rawModel != "" && defaultProvider != "" {
				_, normalizedModel := schemas.ParseModelString(rawModel, defaultProvider)
				if normalizedModel != "" && normalizedModel != rawModel {
					if strings.Contains(ctLower, "application/json") {
						rewrittenReader, sizeDelta := RewriteLargePayloadModelInJSONPrefix(bodyReader, rawModel, normalizedModel)
						bodyReader = rewrittenReader
						if bodySize >= 0 {
							bodySize += sizeDelta
						}
					} else if strings.Contains(ctLower, "multipart/form-data") {
						rewrittenReader, sizeDelta := RewriteLargePayloadModelInMultipartPrefix(bodyReader, rawModel, normalizedModel)
						bodyReader = rewrittenReader
						if bodySize >= 0 {
							bodySize += sizeDelta
						}
					}
				}
			}
		}
		req.Header.SetContentType(contentType)
	}
	// disable_store (set by the provider for its attempt) holds on a body streamed as is too. A
	// body without a content type is sent as JSON by the OpenAI-compatible handlers.
	if ctx.Value(schemas.BifrostContextKeyDisableStore) == true &&
		(contentType == "" || strings.Contains(strings.ToLower(contentType), "application/json")) {
		bodyReader = newLargePayloadStoreFalseReader(bodyReader)
		if bodySize >= 0 {
			bodySize += largePayloadStoreFalseGrowth
		}
	}
	req.SetBodyStream(bodyReader, bodySize)
	return true
}

// RewriteLargePayloadModelInJSONPrefix reads the first 256KB of a streaming body,
// rewrites the "model" JSON value from fromModel to toModel, and returns a
// combined reader (rewritten prefix + remaining stream) with the size delta.
func RewriteLargePayloadModelInJSONPrefix(reader io.Reader, fromModel, toModel string) (io.Reader, int) {
	if reader == nil || fromModel == "" || toModel == "" || fromModel == toModel {
		return reader, 0
	}
	prefix := make([]byte, largePayloadModelRewriteScanBytes)
	n, err := io.ReadFull(reader, prefix)
	if n == 0 && err != nil {
		return reader, 0
	}
	prefix = prefix[:n]

	rewrittenPrefix, changed := rewriteJSONModelValue(prefix, fromModel, toModel)
	if !changed {
		return io.MultiReader(bytes.NewReader(prefix), reader), 0
	}
	return io.MultiReader(bytes.NewReader(rewrittenPrefix), reader), len(rewrittenPrefix) - len(prefix)
}

func rewriteJSONModelValue(data []byte, fromModel, toModel string) ([]byte, bool) {
	if len(data) == 0 || fromModel == "" || toModel == "" || fromModel == toModel {
		return data, false
	}
	pattern := []byte(`"model"`)
	searchFrom := 0
	for {
		match := bytes.Index(data[searchFrom:], pattern)
		if match < 0 {
			return data, false
		}
		idx := searchFrom + match + len(pattern)

		for idx < len(data) && (data[idx] == ' ' || data[idx] == '\t' || data[idx] == '\r' || data[idx] == '\n') {
			idx++
		}
		if idx >= len(data) || data[idx] != ':' {
			searchFrom += match + len(pattern)
			continue
		}
		idx++
		for idx < len(data) && (data[idx] == ' ' || data[idx] == '\t' || data[idx] == '\r' || data[idx] == '\n') {
			idx++
		}
		if idx >= len(data) || data[idx] != '"' {
			searchFrom += match + len(pattern)
			continue
		}

		valueStart := idx + 1
		valueEnd := valueStart
		escaped := false
		for valueEnd < len(data) {
			ch := data[valueEnd]
			if escaped {
				escaped = false
				valueEnd++
				continue
			}
			if ch == '\\' {
				escaped = true
				valueEnd++
				continue
			}
			if ch == '"' {
				break
			}
			valueEnd++
		}
		if valueEnd >= len(data) {
			return data, false
		}

		if string(data[valueStart:valueEnd]) != fromModel {
			searchFrom = valueEnd + 1
			continue
		}

		rewritten := make([]byte, 0, len(data)-len(fromModel)+len(toModel))
		rewritten = append(rewritten, data[:valueStart]...)
		rewritten = append(rewritten, toModel...)
		rewritten = append(rewritten, data[valueEnd:]...)
		return rewritten, true
	}
}

// RewriteLargePayloadModelInMultipartPrefix reads the first 256KB of a streaming
// multipart body, finds the model form field value, and rewrites it from fromModel
// to toModel. The model field appears early in multipart bodies (typically the first
// form field), so scanning the prefix is sufficient.
func RewriteLargePayloadModelInMultipartPrefix(reader io.Reader, fromModel, toModel string) (io.Reader, int) {
	if reader == nil || fromModel == "" || toModel == "" || fromModel == toModel {
		return reader, 0
	}
	prefix := make([]byte, largePayloadModelRewriteScanBytes)
	n, err := io.ReadFull(reader, prefix)
	if n == 0 && err != nil {
		return reader, 0
	}
	prefix = prefix[:n]

	// In multipart, the model value appears as:
	//   ...name="model"\r\n\r\nopenai/whisper-1\r\n--boundary...
	// A direct byte replacement of fromModel→toModel in the prefix is safe because
	// the model string (e.g. "openai/whisper-1") is unique within the form metadata.
	from := []byte(fromModel)
	to := []byte(toModel)
	if idx := bytes.Index(prefix, from); idx >= 0 {
		rewritten := make([]byte, 0, len(prefix)-len(from)+len(to))
		rewritten = append(rewritten, prefix[:idx]...)
		rewritten = append(rewritten, to...)
		rewritten = append(rewritten, prefix[idx+len(from):]...)
		return io.MultiReader(bytes.NewReader(rewritten), reader), len(rewritten) - len(prefix)
	}
	return io.MultiReader(bytes.NewReader(prefix), reader), 0
}

// largePayloadStoreFalseGrowth is the number of bytes largePayloadStoreFalseReader adds to every
// body, whatever store the client sent, so the upstream Content-Length is known before the body
// is read: len(`,"store":false`).
const largePayloadStoreFalseGrowth = 14

// Top-level JSON object positions tracked by largePayloadStoreFalseReader outside strings.
const (
	storeScanBeforeObject = iota // before the top-level '{'
	storeScanKey                 // after '{' or ',': a key or the closing '}'
	storeScanColon               // after a key: ':'
	storeScanValue               // after ':': the value
	storeScanAfterValue          // after a value: ',' or the closing '}'
	storeScanDone                // top-level object closed, or the body is not an object
)

// largePayloadStoreFalseReader streams a JSON object body unchanged except for its top-level
// store: a true or null value is rewritten to false in place, and when no top-level store holds
// a literal, `,"store":false` is added before the closing '}'. Whatever the body held, the
// output is exactly largePayloadStoreFalseGrowth bytes longer: the shortfall is made up with
// whitespace before the closing '}' (or at the end of a body that is not a JSON object), so
// the streamed body keeps a Content-Length set before it is read. Nested objects and strings
// are copied as is; only the top-level object is parsed, a byte at a time, while string
// contents and nested values are skipped with IndexByte/IndexAny.
type largePayloadStoreFalseReader struct {
	src    io.Reader
	srcErr error
	buf    []byte
	pos    int
	end    int

	ins    [largePayloadStoreFalseGrowth]byte // bytes to emit before resuming buf
	insPos int
	insEnd int

	drop  int // input bytes of a rewritten literal still to skip
	grown int // bytes added so far

	state      int
	depth      int
	inString   bool
	escaped    bool // the next string byte is escaped
	inKey      bool
	key        [32]byte
	keyLen     int
	keyEscaped bool
	keyLong    bool
	isStore    bool // the value being read belongs to a top-level store key
	storeSet   bool // a top-level store literal was seen (and rewritten to false if needed)
	members    bool
	notObject  bool // the body is not a JSON object: copied as is, padded once at EOF
}

func newLargePayloadStoreFalseReader(src io.Reader) io.Reader {
	return &largePayloadStoreFalseReader{src: src, buf: make([]byte, 32*1024)}
}

func (r *largePayloadStoreFalseReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.insPos < r.insEnd {
			n := copy(p, r.ins[r.insPos:r.insEnd])
			r.insPos += n
			return n, nil
		}
		if r.pos == r.end {
			if r.srcErr != nil {
				if r.srcErr == io.EOF && (r.state != storeScanDone || r.notObject) {
					// The body ended without closing a top-level object, or is not an object at all;
					// pad to the declared length, once.
					r.state, r.notObject = storeScanDone, false
					r.pad(largePayloadStoreFalseGrowth - r.grown)
					continue
				}
				return 0, r.srcErr
			}
			n, err := r.src.Read(r.buf)
			r.pos, r.end, r.srcErr = 0, n, err
			continue
		}
		if r.drop > 0 {
			d := min(r.drop, r.end-r.pos)
			r.pos += d
			r.drop -= d
			continue
		}
		seg := r.buf[r.pos:min(r.end, r.pos+len(p))]
		i, err := r.scan(seg)
		if err != nil {
			return 0, err
		}
		n := copy(p, seg[:i])
		r.pos += n
		if n > 0 {
			return n, nil
		}
	}
}

// pad queues n spaces to be emitted next.
func (r *largePayloadStoreFalseReader) pad(n int) {
	r.insPos, r.insEnd = 0, n
	for i := range n {
		r.ins[i] = ' '
	}
}

// scan advances the parser over seg and returns how many of its bytes to emit before the next
// queued insertion; it stops at a byte the output changes at, after queuing the change.
func (r *largePayloadStoreFalseReader) scan(seg []byte) (int, error) {
	i := 0
	for i < len(seg) {
		if r.state == storeScanDone {
			return len(seg), nil
		}
		if r.inString {
			if r.inKey {
				i = r.scanKey(seg, i)
				continue
			}
			j, escaped := largePayloadStringEnd(seg[i:], r.escaped)
			if j < 0 {
				r.escaped = escaped
				return len(seg), nil
			}
			r.escaped = false
			r.inString = false
			i += j + 1
			continue
		}
		if r.depth > 1 {
			j := bytes.IndexAny(seg[i:], `"{}[]`)
			if j < 0 {
				return len(seg), nil
			}
			i += j
			switch seg[i] {
			case '"':
				r.inString = true
			case '{', '[':
				r.depth++
			default:
				r.depth--
			}
			i++
			continue
		}

		b := seg[i]
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
			i++
			continue
		}
		switch r.state {
		case storeScanBeforeObject:
			if b != '{' {
				r.state, r.notObject = storeScanDone, true // not an object: copied as is, padded at EOF
				continue
			}
			r.depth = 1
			r.state = storeScanKey
		case storeScanKey:
			switch b {
			case '"':
				r.inString, r.inKey, r.members = true, true, true
				r.keyLen, r.keyEscaped, r.keyLong = 0, false, false
			case '}':
				return i, r.closeObject()
			}
		case storeScanColon:
			if b == ':' {
				r.state = storeScanValue
			}
		case storeScanValue:
			r.state = storeScanAfterValue
			if r.isStore {
				r.isStore = false
				switch b {
				case 't', 'n':
					if r.grown+1 > largePayloadStoreFalseGrowth {
						return 0, errors.New("large payload has too many top-level store keys to rewrite")
					}
					r.storeSet = true
					r.grown++
					// Emit seg[:i], then false in place of the 4-byte true or null.
					r.insPos, r.insEnd = 0, copy(r.ins[:], "false")
					r.drop = 4
					return i, nil
				case 'f':
					r.storeSet = true
				}
			}
			switch b {
			case '"':
				r.inString = true
			case '{', '[':
				r.depth++
			}
		case storeScanAfterValue:
			switch b {
			case ',':
				r.state = storeScanKey
			case '}':
				return i, r.closeObject()
			}
		}
		i++
	}
	return len(seg), nil
}

// scanKey reads a top-level key from seg[i:] and returns where scanning resumes.
func (r *largePayloadStoreFalseReader) scanKey(seg []byte, i int) int {
	for ; i < len(seg); i++ {
		b := seg[i]
		if r.escaped {
			r.escaped = false
		} else if b == '\\' {
			r.escaped, r.keyEscaped = true, true
		} else if b == '"' {
			r.inString, r.inKey = false, false
			r.isStore = !r.keyLong && r.keyIs("store")
			r.state = storeScanColon
			return i + 1
		}
		if r.keyLen == len(r.key) {
			r.keyLong = true
		} else {
			r.key[r.keyLen] = b
			r.keyLen++
		}
	}
	return i
}

// keyIs reports whether the key just read decodes to name.
func (r *largePayloadStoreFalseReader) keyIs(name string) bool {
	raw := r.key[:r.keyLen]
	if !r.keyEscaped {
		return string(raw) == name
	}
	quoted := make([]byte, 0, len(raw)+2)
	quoted = append(append(append(quoted, '"'), raw...), '"')
	var decoded string
	return json.Unmarshal(quoted, &decoded) == nil && decoded == name
}

// closeObject queues what goes before the top-level '}': `,"store":false` when no top-level
// store literal was seen, then whitespace up to largePayloadStoreFalseGrowth bytes in all.
func (r *largePayloadStoreFalseReader) closeObject() error {
	r.state, r.depth = storeScanDone, 0
	n := 0
	if !r.storeSet {
		field := `,"store":false`
		if !r.members {
			field = field[1:]
		}
		n = copy(r.ins[:], field)
	}
	for ; n < largePayloadStoreFalseGrowth-r.grown; n++ {
		r.ins[n] = ' '
	}
	r.insPos, r.insEnd = 0, n
	return nil
}

// largePayloadStringEnd returns the index of the '"' that closes the JSON string seg continues,
// or -1 and whether seg's last byte leaves the next one escaped. escaped reports that seg[0] is
// escaped by a backslash before seg.
func largePayloadStringEnd(seg []byte, escaped bool) (int, bool) {
	start := 0
	if escaped {
		if len(seg) == 0 {
			return -1, true
		}
		start = 1
	}
	for {
		j := bytes.IndexByte(seg[start:], '"')
		if j < 0 {
			k := len(seg)
			for k > start && seg[k-1] == '\\' {
				k--
			}
			return -1, (len(seg)-k)%2 == 1
		}
		j += start
		k := j
		for k > start && seg[k-1] == '\\' {
			k--
		}
		if (j-k)%2 == 0 {
			return j, false
		}
		start = j + 1
	}
}

// DrainLargePayloadRemainder drains any unread bytes from the large payload reader.
// This is useful for request types that may receive an upstream response before the
// incoming client upload is fully consumed (for example, lightweight preflight APIs).
// Example failure this prevents: fronting proxy returns 502/broken-pipe when backend
// responds early while client is still uploading a large body.
func DrainLargePayloadRemainder(ctx context.Context) {
	if !IsLargePayloadPassthroughEnabled(ctx) {
		return
	}
	bodyReader, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadReader).(io.Reader)
	if bodyReader == nil {
		return
	}
	_, _ = io.Copy(io.Discard, bodyReader)
}

// CloneFastHTTPClientConfig creates a fresh fasthttp.Client by copying only
// config fields from base.
// Never copy fasthttp.Client by value: it contains internal pools and locks.
// Example failure this prevents: parallel load regressions with unexpected buffering
// behavior after `cloned := *base` copies of active clients.
func CloneFastHTTPClientConfig(base *fasthttp.Client) *fasthttp.Client {
	if base == nil {
		return &fasthttp.Client{}
	}

	return &fasthttp.Client{
		Transport:                     base.Transport,
		DialTimeout:                   base.DialTimeout,
		Dial:                          base.Dial,
		TLSConfig:                     base.TLSConfig,
		RetryIfErr:                    base.RetryIfErr,
		ConfigureClient:               base.ConfigureClient,
		Name:                          base.Name,
		MaxConnsPerHost:               base.MaxConnsPerHost,
		MaxIdleConnDuration:           base.MaxIdleConnDuration,
		MaxConnDuration:               base.MaxConnDuration,
		MaxIdemponentCallAttempts:     base.MaxIdemponentCallAttempts,
		ReadBufferSize:                base.ReadBufferSize,
		WriteBufferSize:               base.WriteBufferSize,
		ReadTimeout:                   base.ReadTimeout,
		WriteTimeout:                  base.WriteTimeout,
		MaxResponseBodySize:           base.MaxResponseBodySize,
		MaxConnWaitTimeout:            base.MaxConnWaitTimeout,
		ConnPoolStrategy:              base.ConnPoolStrategy,
		NoDefaultUserAgentHeader:      base.NoDefaultUserAgentHeader,
		DialDualStack:                 base.DialDualStack,
		DisableHeaderNamesNormalizing: base.DisableHeaderNamesNormalizing,
		DisablePathNormalizing:        base.DisablePathNormalizing,
		StreamResponseBody:            base.StreamResponseBody,
	}
}

// BuildStreamingClient returns a fasthttp.Client suitable for long-lived SSE
// or EventStream responses. It clones base's dialer/proxy/TLS/pool settings and
// forces StreamResponseBody on.
//
// ReadTimeout and WriteTimeout are kept from base (default_request_timeout_in_seconds).
// On a streaming client they bound only dial, TLS handshake, request write and
// the wait for response headers: contextTransport clears the socket deadline as
// soon as headers are parsed, so a healthy stream is never pre-empted, while an
// upstream that accepts the connection and never answers fails with
// fasthttp.ErrTimeout instead of hanging (maximhq/bifrost#7034). Streaming
// clients must be driven through DoStreamingRequest, which binds the request
// context the transport honors; a bare client.Do gets the same header bound but
// no cancellation.
//
// MaxConnDuration is deliberately preserved. It is checked once per request
// before the request is written (fasthttp client.go:3110) and only sets
// Connection: close on the outgoing request, so it cannot cut a live stream.
// What it does do is force an over-age connection to be closed rather than
// returned to HostClient.conns. That is the streaming pool's only age-based
// eviction: the idle cleaner evicts on lastUseTime alone, so a connection that
// keeps being handed out never goes idle and never leaves the pool. Zeroing this
// is what turned a transient connection fault into one that persisted until the
// process was restarted.
//
// Per-chunk idle detection is enforced at the application layer via
// NewIdleTimeoutReader (see GetStreamIdleTimeout / StreamIdleTimeoutInSeconds).
func BuildStreamingClient(base *fasthttp.Client) *fasthttp.Client {
	c := CloneFastHTTPClientConfig(base)
	c.StreamResponseBody = true
	if c.Transport == nil {
		c.Transport = NewContextTransport()
	}
	return c
}

// BuildStreamingHTTPClient returns an *http.Client for long-lived streaming
// responses over net/http (e.g. Bedrock EventStream). It reuses the base's
// Transport (safe for concurrent use by multiple clients) and sets Timeout=0
// so Client.Timeout does not cap the entire request lifecycle including body
// reads. The transport's ResponseHeaderTimeout still bounds the initial
// response-headers wait; per-chunk idle is enforced by NewIdleTimeoutReader.
func BuildStreamingHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{}
	}
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
	}
}

// decompressBodyStreamIfGzip checks Content-Encoding for gzip and wraps the stream
// with on-the-fly decompression using a pooled gzip.Reader. Clears Content-Encoding
// header so downstream consumers don't double-decompress. Returns original reader
// unchanged if not gzip-encoded or if gzip reader creation fails.
func decompressBodyStreamIfGzip(resp *fasthttp.Response, stream io.Reader) (*gzip.Reader, io.Reader, bool) {
	ce := strings.ToLower(strings.TrimSpace(string(resp.Header.Peek("Content-Encoding"))))
	if !strings.Contains(ce, "gzip") {
		return nil, stream, false
	}
	gz, err := AcquireGzipReader(stream)
	if err != nil {
		ReleaseGzipReader(gz)
		return nil, stream, false
	}
	resp.Header.Del("Content-Encoding")
	return gz, gz, true
}

// DecompressStreamBody returns a reader for consuming the response body, with
// on-the-fly gzip decompression when Content-Encoding indicates gzip. The response
// object is NOT modified (no SetBodyStream call), so the original requestStream
// remains live for proper cleanup by ReleaseStreamingResponse. Clears the
// Content-Encoding header to prevent double-decompression.
//
// Returns:
//   - io.Reader: the reader to use for scanning (gzip reader if gzip-encoded,
//     original body stream otherwise).
//   - func(): cleanup function that releases the gzip reader back to the pool.
//     Must be called (typically via defer) after streaming is complete.
func DecompressStreamBody(resp *fasthttp.Response) (io.Reader, func()) {
	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		// Return an empty reader instead of nil to prevent panics in callers
		// that pass the reader to bufio.NewScanner without nil checks.
		return bytes.NewReader(nil), func() {}
	}
	gz, decompressed, wasGzip := decompressBodyStreamIfGzip(resp, bodyStream)
	if !wasGzip {
		return bodyStream, func() {}
	}
	return decompressed, func() {
		ReleaseGzipReader(gz)
	}
}

// nonSSESampleLimit bounds how much of an unusable body is retained for
// diagnostics. Large enough to hold a provider error envelope whole, small
// enough to sit on an error object and in a log line.
const nonSSESampleLimit = 8 * 1024

// nonSSEMessageLimit bounds how much of the sample is inlined into the error
// message. The full sample still travels on RawResponse.
const nonSSEMessageLimit = 512

// sseProbeWindow is how many leading bytes are inspected when looking for an SSE
// field name. Enough for a UTF-8 BOM, a little whitespace, and "retry:".
const sseProbeWindow = 16

// StreamBodyKind classifies why a 200 response could not be consumed as SSE.
// These are genuinely different failures and were previously all reported as
// "provider returned non-SSE response", which sent operators looking for a
// malformed provider body when the stream had in fact timed out or been closed.
type StreamBodyKind int

const (
	// StreamBodyNonSSE: the body was readable but is not SSE (e.g. a JSON error
	// envelope returned with a 200).
	StreamBodyNonSSE StreamBodyKind = iota
	// StreamBodyEmpty: a 200 with no body at all.
	StreamBodyEmpty
	// StreamBodyIdleTimeout: no first byte arrived within the idle window.
	StreamBodyIdleTimeout
	// StreamBodyClosed: the stream was closed before the first byte arrived.
	StreamBodyClosed
	// StreamBodyReadError: the first read failed for some other reason.
	StreamBodyReadError
)

func (k StreamBodyKind) String() string {
	switch k {
	case StreamBodyNonSSE:
		return "non-sse"
	case StreamBodyEmpty:
		return "empty"
	case StreamBodyIdleTimeout:
		return "idle-timeout"
	case StreamBodyClosed:
		return "closed"
	case StreamBodyReadError:
		return "read-error"
	default:
		return "unknown"
	}
}

// NonSSEStreamBody describes a 200 response that could not be consumed as SSE,
// carrying the evidence needed to diagnose it: the provider Content-Type, a
// bounded sample of what actually arrived, and the underlying read error.
type NonSSEStreamBody struct {
	Kind        StreamBodyKind
	ContentType string
	Sample      []byte
	ReadErr     error
}

// Err renders the failure as an error. The non-SSE wording is deliberately
// preserved verbatim so existing log searches keep matching.
func (b *NonSSEStreamBody) Err() error {
	switch b.Kind {
	case StreamBodyIdleTimeout:
		return fmt.Errorf("no data received on the stream before the idle timeout (content-type %q): %w", b.ContentType, ErrStreamIdleTimeout)
	case StreamBodyClosed:
		return fmt.Errorf("stream closed before the first byte arrived (content-type %q): %w", b.ContentType, ErrStreamClosed)
	case StreamBodyEmpty:
		return fmt.Errorf("provider returned an empty body for streaming request (content-type %q)", b.ContentType)
	case StreamBodyReadError:
		return fmt.Errorf("failed to read the streaming response body (content-type %q): %w", b.ContentType, b.ReadErr)
	default:
		excerpt := b.Sample
		if len(excerpt) > nonSSEMessageLimit {
			excerpt = excerpt[:nonSSEMessageLimit]
		}
		return fmt.Errorf("provider returned non-SSE response for streaming request (content-type %q): %s", b.ContentType, excerpt)
	}
}

// DrainNonSSEStreamReader decides whether a 200 body can be handed to the SSE
// parser. Some OpenAI-compatible backends return valid SSE frames without a
// text/event-stream Content-Type, so the first field prefix is peeked without
// consuming it and the full stream still reaches the parser.
//
// Returns (reader, nil) when the body is usable. Otherwise it returns
// (nil, info): the body is drained so the connection can be released cleanly,
// and info carries a bounded sample of it. Discarding that sample outright is
// what previously left this failure with no raw response to inspect.
func DrainNonSSEStreamReader(resp *fasthttp.Response, reader io.Reader) (io.Reader, *NonSSEStreamBody) {
	ct := strings.ToLower(string(resp.Header.ContentType()))
	// The provider declared SSE: hand the stream over untouched, exactly as
	// before. Probing here would swallow a stream truncated before its first
	// byte, which the SSE loop reports as a connection failure the retry loop
	// can act on (see TestChatStreamTruncatedPreFirstByte). This guard only
	// exists for bodies whose Content-Type does not say SSE, which is where the
	// old code produced a misleading "non-SSE" verdict.
	if strings.Contains(ct, "text/event-stream") {
		return reader, nil
	}
	if reader == nil {
		return nil, &NonSSEStreamBody{Kind: StreamBodyEmpty, ContentType: ct}
	}

	br := bufio.NewReaderSize(reader, sseInitialBufSize)
	looksSSE, readErr := hasSSEPrefix(br)
	if looksSSE {
		return br, nil
	}

	info := &NonSSEStreamBody{ContentType: ct, ReadErr: readErr}
	switch {
	case readErr == nil:
		info.Kind = StreamBodyNonSSE
		info.Sample = drainWithSample(br)
	case errors.Is(readErr, ErrStreamIdleTimeout):
		info.Kind = StreamBodyIdleTimeout
	case errors.Is(readErr, ErrStreamClosed):
		info.Kind = StreamBodyClosed
	case errors.Is(readErr, io.EOF):
		info.Kind = StreamBodyEmpty
	default:
		info.Kind = StreamBodyReadError
	}
	return nil, info
}

// drainWithSample consumes the body, keeping the first nonSSESampleLimit bytes.
// The remainder is discarded rather than buffered: the point is to leave the
// connection drained without letting an arbitrarily large body into memory.
func drainWithSample(r io.Reader) []byte {
	var sample bytes.Buffer
	if _, err := io.Copy(&sample, io.LimitReader(r, nonSSESampleLimit)); err != nil {
		return sample.Bytes()
	}
	_, _ = io.Copy(io.Discard, r)
	return sample.Bytes()
}

// hasSSEPrefix reports whether the buffered stream opens with an SSE field name,
// and returns the read error when the first byte could not be obtained so the
// caller can tell a timeout apart from a genuinely non-SSE body.
//
// It blocks only for the first byte. Everything after that is inspected from
// whatever has already been buffered, so a slow but valid stream still starts.
func hasSSEPrefix(reader *bufio.Reader) (bool, error) {
	first, err := reader.Peek(1)
	if err != nil {
		return false, err
	}
	if len(first) == 0 {
		return false, nil
	}

	n := min(reader.Buffered(), sseProbeWindow)
	window, err := reader.Peek(n)
	if err != nil {
		return false, err
	}
	// A UTF-8 BOM and leading horizontal whitespace are both things real
	// upstreams emit, and neither makes the stream unreadable. Skipped by
	// reslicing the peeked window so no byte is consumed.
	//
	// Either can also arrive split across reads, leaving a window that says
	// nothing about the stream: all trimmable, or ending part-way through the
	// BOM, which trimSSELeading cannot strip until all three bytes are here.
	// Peek one more byte at a time rather than write a valid SSE body off as
	// non-SSE. sseProbeWindow bounds how far this goes, and the idle-timeout
	// reader bounds the wait, so a stalled upstream surfaces as
	// StreamBodyIdleTimeout instead of a wrong verdict.
	trimmed := trimSSELeading(window)
	for inconclusiveSSELeading(trimmed) {
		if n >= sseProbeWindow {
			return false, nil
		}
		n++
		if window, err = reader.Peek(n); err != nil {
			return false, err
		}
		trimmed = trimSSELeading(window)
	}
	window = trimmed
	switch window[0] {
	case ':', '\n', '\r':
		return true, nil
	}
	for _, name := range sseFieldNames {
		if hasFoldedPrefix(window, name) {
			return true, nil
		}
	}
	return false, nil
}

var sseFieldNames = [][]byte{
	[]byte("data:"),
	[]byte("event:"),
	[]byte("id:"),
	[]byte("retry:"),
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// trimSSELeading reslices b past a UTF-8 BOM and any leading spaces or tabs.
// Newlines are left alone: they are valid SSE openings in their own right.
func trimSSELeading(b []byte) []byte {
	b = bytes.TrimPrefix(b, utf8BOM)
	return bytes.TrimLeft(b, " \t")
}

// inconclusiveSSELeading reports whether b - already past trimSSELeading - still
// says nothing about what the stream is. Two cases: nothing survived the trim,
// or what survived is a strict prefix of the BOM, which trimSSELeading leaves
// alone because it cannot know yet whether the remaining bytes complete a BOM or
// begin some other content.
func inconclusiveSSELeading(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	return len(b) < len(utf8BOM) && bytes.HasPrefix(utf8BOM, b)
}

// hasFoldedPrefix compares case-insensitively over as much of name as b holds,
// so a short first read still identifies the field rather than being written off
// as non-SSE.
func hasFoldedPrefix(b, name []byte) bool {
	n := min(len(b), len(name))
	if n == 0 {
		return false
	}
	return bytes.EqualFold(b[:n], name[:n])
}

// MergeExtraParams merges extraParams into jsonMap, handling nested maps recursively.
func MergeExtraParams(jsonMap map[string]interface{}, extraParams map[string]interface{}) {
	for k, v := range extraParams {
		if existingVal, exists := jsonMap[k]; exists {
			if existingMap, ok := existingVal.(map[string]interface{}); ok {
				if newMap, ok := v.(map[string]interface{}); ok {
					MergeExtraParams(existingMap, newMap)
					continue
				}
			}
		}
		jsonMap[k] = v
	}
}

// MergeExtraParamsIntoJSON merges extra params into serialized JSON while preserving
// the original key ordering. This avoids the order-destroying roundtrip through
// map[string]interface{} that would lose key ordering in tool schemas and other
// order-sensitive JSON structures.
func MergeExtraParamsIntoJSON(jsonBody []byte, extraParams map[string]interface{}) ([]byte, error) {
	trimmed := bytes.TrimSpace(jsonBody)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return jsonBody, nil // not a JSON object, return as-is
	}

	// Parse existing JSON into ordered key-value pairs using encoding/json
	// (not sonic) to preserve document key order via token-by-token parsing.
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	if _, err := dec.Token(); err != nil { // '{'
		return jsonBody, nil
	}

	type kvPair struct {
		key string
		val json.RawMessage
	}
	var pairs []kvPair
	seen := make(map[string]int)

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return jsonBody, nil
		}
		key, ok := tok.(string)
		if !ok {
			return jsonBody, nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return jsonBody, nil
		}
		seen[key] = len(pairs)
		pairs = append(pairs, kvPair{key, val})
	}

	// Add/merge extra params (deterministic order for new keys)
	extraKeys := make([]string, 0, len(extraParams))
	for k := range extraParams {
		extraKeys = append(extraKeys, k)
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		v := extraParams[k]
		newValBytes, err := MarshalSorted(v)
		if err != nil {
			continue
		}
		if idx, exists := seen[k]; exists {
			// If both existing and new are JSON objects, merge recursively
			existingTrimmed := bytes.TrimSpace(pairs[idx].val)
			newTrimmed := bytes.TrimSpace(newValBytes)
			if len(existingTrimmed) > 0 && existingTrimmed[0] == '{' &&
				len(newTrimmed) > 0 && newTrimmed[0] == '{' {
				var existingMap, newMap map[string]interface{}
				existingDec := json.NewDecoder(bytes.NewReader(existingTrimmed))
				existingDec.UseNumber()
				newDec := json.NewDecoder(bytes.NewReader(newTrimmed))
				newDec.UseNumber()
				if existingDec.Decode(&existingMap) == nil {
					if newDec.Decode(&newMap) == nil {
						MergeExtraParams(existingMap, newMap)
						if merged, err := MarshalSorted(existingMap); err == nil {
							pairs[idx].val = merged
							continue
						}
					}
				}
			}
			// Non-object or merge failed: overwrite in place (preserving position)
			pairs[idx].val = newValBytes
		} else {
			// New key: append at end
			pairs = append(pairs, kvPair{k, newValBytes})
		}
	}

	// Rebuild compact JSON in the original key order
	var compact bytes.Buffer
	compact.WriteByte('{')
	for i, kv := range pairs {
		if i > 0 {
			compact.WriteByte(',')
		}
		keyBytes, err := sonic.Marshal(kv.key)
		if err != nil {
			return jsonBody, err
		}
		compact.Write(keyBytes)
		compact.WriteByte(':')
		// Use trimmed value to remove any existing indentation
		compact.Write(bytes.TrimSpace(kv.val))
	}
	compact.WriteByte('}')

	return compact.Bytes(), nil
}

// startPhaseSpan opens a nil-safe internal child span marking a Bifrost overhead
// phase (request marshalling, response parsing) so the log detail view can attribute
// core overhead. Both returns are nil when no trace is active; EndSpan is nil-safe,
// so callers guard only on the tracer. StartSpanID avoids a per-span context alloc.
func startPhaseSpan(ctx context.Context, name string) (schemas.Tracer, schemas.SpanHandle) {
	t, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || t == nil {
		return nil, nil
	}
	_, h := t.StartSpanID(ctx, name, schemas.SpanKindInternal)
	return t, h
}

// StartResponseConvertorSpan opens a nil-safe "convertor" span for the provider->Bifrost
// response mapping (ToBifrost*Response). It shares the "convertor" bucket with the
// request-side conversion so total conversion time is attributed together, instead of
// the response half folding into provider-internal. Symmetric to the request path:
// response-parse times the JSON decode, this times the struct->unified mapping. Wrapped
// at the primary response call sites; secondary paths fold into provider-internal. EndSpan is nil-safe.
func StartResponseConvertorSpan(ctx context.Context) (schemas.Tracer, schemas.SpanHandle) {
	return startPhaseSpan(ctx, "convertor")
}

// StartResponseParseSpan opens the "response-parse" overhead phase span for providers
// that unmarshal the response body directly (e.g. Bedrock Converse) rather than through
// HandleProviderResponseCtx. Nil-safe: returns a nil tracer when no trace is active.
func StartResponseParseSpan(ctx context.Context) (schemas.Tracer, schemas.SpanHandle) {
	return startPhaseSpan(ctx, "response-parse")
}

// StartPhaseSpan opens a nil-safe internal overhead phase span with an arbitrary name,
// so provider/auth code outside this package can carve its own work out of the overhead
// residual. name becomes the breakdown bucket; keep it stable and descriptive
// (e.g. "request-sign", "credentials-fetch", "response-finalize"). EndSpan is nil-safe.
func StartPhaseSpan(ctx context.Context, name string) (schemas.Tracer, schemas.SpanHandle) {
	return startPhaseSpan(ctx, name)
}

// StartScopedPhaseSpan opens a phase span like StartPhaseSpan and additionally installs
// it as the ACTIVE parent on ctx, so phase spans opened afterward with the same ctx nest
// as its children. The overhead breakdown subtracts direct children from a span's
// self-time, so a nested span opened without this would be a sibling and its time would
// be counted in BOTH buckets. The returned restore func MUST be called when the phase
// ends (before EndSpan) to reinstate the prior parent. Nil-safe: returns a nil
// tracer/handle and a no-op restore when no trace is active.
func StartScopedPhaseSpan(ctx *schemas.BifrostContext, name string) (schemas.Tracer, schemas.SpanHandle, func()) {
	t, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || t == nil {
		return nil, nil, func() {}
	}
	prev := ctx.Value(schemas.BifrostContextKeySpanID)
	id, h := t.StartSpanID(ctx, name, schemas.SpanKindInternal)
	if h == nil {
		return nil, nil, func() {}
	}
	ctx.SetValue(schemas.BifrostContextKeySpanID, id)
	return t, h, func() { ctx.SetValue(schemas.BifrostContextKeySpanID, prev) }
}

// CheckContextAndGetRequestBody returns the raw request body when the context asks for it,
// and otherwise converts the request with requestConverter and marshals the result.
//
// The converter returns its concrete body pointer (P), not the RequestBodyWithExtraParams
// interface. Converters return nil for a request they cannot build, and a nil pointer
// returned as the interface is a non-nil interface value: it would pass a nil check and
// then panic in MarshalJSON on the nil receiver. Keeping the pointer type makes the nil
// check a plain pointer comparison, enforced at every call site by the compiler. Every
// pointer type shares one GC shape, so this is a single instantiation, and passing the
// pointer on as an interface does not allocate.
func CheckContextAndGetRequestBody[B any, P interface {
	*B
	RequestBodyWithExtraParams
}](ctx context.Context, request RequestBodyGetter, requestConverter func() (P, error)) ([]byte, *schemas.BifrostError) {
	if IsLargePayloadPassthroughEnabled(ctx) {
		return nil, nil
	}
	if rawBody, ok := CheckAndGetRawRequestBody(ctx, request); ok {
		return rawBody, nil
	}
	// The converting path splits into two non-overlapping overhead phases so their costs are
	// attributed separately (and never double-counted): "convertor" for the Bifrost->provider
	// format conversion, then "request-marshal" for the JSON encode. The raw-body passthrough
	// branch does neither.
	ct, chdl := startPhaseSpan(ctx, "convertor")
	convertedBody, err := requestConverter()
	if bifrostErr := endConvertorPhase(ct, chdl, err); bifrostErr != nil {
		return nil, bifrostErr
	}
	if convertedBody == nil {
		return nil, NewBifrostOperationError("request body is not provided", nil)
	}
	return marshalConvertedRequestBody(ctx, convertedBody)
}

// CheckContextAndGetRequestBodyFromInterface is CheckContextAndGetRequestBody for a
// converter that can return more than one concrete body type, such as the custom request
// converters the OpenAI-compatible handlers accept, so its result can only be the
// interface. Its nil check sees an untyped nil only: a converter used here must return a
// literal nil, never a nil concrete pointer, when it has no body. Prefer the generic
// CheckContextAndGetRequestBody wherever the converter has a single concrete type.
func CheckContextAndGetRequestBodyFromInterface(ctx context.Context, request RequestBodyGetter, requestConverter func() (RequestBodyWithExtraParams, error)) ([]byte, *schemas.BifrostError) {
	if IsLargePayloadPassthroughEnabled(ctx) {
		return nil, nil
	}
	if rawBody, ok := CheckAndGetRawRequestBody(ctx, request); ok {
		return rawBody, nil
	}
	ct, chdl := startPhaseSpan(ctx, "convertor")
	convertedBody, err := requestConverter()
	if bifrostErr := endConvertorPhase(ct, chdl, err); bifrostErr != nil {
		return nil, bifrostErr
	}
	if convertedBody == nil {
		return nil, NewBifrostOperationError("request body is not provided", nil)
	}
	return marshalConvertedRequestBody(ctx, convertedBody)
}

// endConvertorPhase closes the "convertor" phase span and maps a converter error to the
// client error: caller-fault refusals carry their own 400, everything else is a
// conversion bug on our side and keeps the 500 default.
func endConvertorPhase(ct schemas.Tracer, chdl schemas.SpanHandle, err error) *schemas.BifrostError {
	if err != nil {
		if ct != nil {
			ct.EndSpan(chdl, schemas.SpanStatusError, err.Error())
		}
		if badRequest, ok := AsBifrostBadRequestError(err); ok {
			return badRequest
		}
		return NewBifrostOperationError(schemas.ErrRequestBodyConversion, err)
	}
	if ct != nil {
		ct.EndSpan(chdl, schemas.SpanStatusOk, "")
	}
	return nil
}

// marshalConvertedRequestBody encodes a converted, non-nil body under the
// "request-marshal" phase and merges its extra params when passthrough is enabled.
func marshalConvertedRequestBody(ctx context.Context, convertedBody RequestBodyWithExtraParams) ([]byte, *schemas.BifrostError) {
	mt, mhdl := startPhaseSpan(ctx, "request-marshal")
	// Indenting is removed to reduce data on wire
	jsonBody, err := MarshalProviderRequest(convertedBody)
	if err != nil {
		if mt != nil {
			mt.EndSpan(mhdl, schemas.SpanStatusError, err.Error())
		}
		return nil, NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
	}
	// Merge ExtraParams into the JSON if passthrough is enabled
	if ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) != nil && ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
		extraParams := convertedBody.GetExtraParams()
		if len(extraParams) > 0 {
			// Use order-preserving merge to avoid destroying key ordering in
			// tool schemas and other order-sensitive JSON structures.
			jsonBody, err = MergeExtraParamsIntoJSON(jsonBody, extraParams)
			if err != nil {
				if mt != nil {
					mt.EndSpan(mhdl, schemas.SpanStatusError, err.Error())
				}
				return nil, NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
			}
		}
	}
	if mt != nil {
		mt.EndSpan(mhdl, schemas.SpanStatusOk, "")
	}
	return jsonBody, nil
}

// SetExtraHeadersHTTP sets additional headers from NetworkConfig to the standard HTTP request.
// This allows users to configure custom headers for their provider requests.
// Header keys are canonicalized using textproto.CanonicalMIMEHeaderKey to avoid duplicates.
// It accepts a list of headers (all canonicalized) to skip for security reasons.
// Headers are only set if they don't already exist on the request to avoid overwriting important headers.
func SetExtraHeadersHTTP(ctx context.Context, req *http.Request, extraHeaders map[string]schemas.SecretVar, skipHeaders []string) {
	for key, value := range extraHeaders {
		canonicalKey := textproto.CanonicalMIMEHeaderKey(key)
		if skipHeaders != nil {
			if slices.Contains(skipHeaders, key) {
				continue
			}
		}
		// Only set the header if it doesn't already exist to avoid overwriting important headers
		if req.Header.Get(canonicalKey) == "" {
			req.Header.Set(canonicalKey, value.GetValue())
		}
	}

	// Give priority to extra headers in the context
	if extraHeaders, ok := (ctx).Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
		for k, values := range filterHeaders(extraHeaders) {
			if skipHeaders != nil && slices.Contains(skipHeaders, strings.ToLower(k)) {
				continue
			}
			for i, v := range values {
				if i == 0 {
					req.Header.Set(k, v)
				} else {
					req.Header.Add(k, v)
				}
			}
		}
	}
}

// rootErrorMessage returns a root-level "message" or "detail" string from a parsed
// provider error body, or "" when the body carries neither. AWS uses a flat "message"
// for every Bedrock error (the exception name travels separately, in "__type" or the
// X-Amzn-Errortype header) and FastAPI-based gateways use a flat string "detail", while
// providers whose errors nest the message under "error" simply have neither root key.
func rootErrorMessage(raw interface{}) string {
	body, ok := raw.(map[string]interface{})
	if !ok {
		return ""
	}
	if message, ok := body["message"].(string); ok {
		if trimmed := strings.TrimSpace(message); trimmed != "" {
			return trimmed
		}
	}
	if detail, ok := body["detail"].(string); ok {
		return strings.TrimSpace(detail)
	}
	return ""
}

// HandleProviderAPIError processes error responses from provider APIs.
// It attempts to unmarshal the error response and returns a BifrostError
// with the appropriate status code and error information, and the retry hint and the
// provider's request IDs from the response headers (see ApplyRetryAfter, ApplyProviderRequestIDs).
// HTML detection only runs if JSON parsing fails to avoid expensive regex operations
// on responses that are almost certainly valid JSON. errorResp must be a pointer to
// the target struct for unmarshaling.
func HandleProviderAPIError(resp *fasthttp.Response, errorResp any) *schemas.BifrostError {
	bifrostErr := handleProviderAPIError(resp, errorResp)
	ApplyRetryAfter(bifrostErr, &resp.Header)
	ApplyProviderRequestIDs(bifrostErr, &resp.Header)
	return bifrostErr
}

// handleProviderAPIError builds the error from the response, leaving the retry hint to its
// caller so every branch below picks it up.
func handleProviderAPIError(resp *fasthttp.Response, errorResp any) *schemas.BifrostError {
	statusCode := resp.StatusCode()

	// Decode body
	decodedBody, err := CheckAndDecodeBody(resp)
	if err != nil {
		// Decode failed - still capture raw body for RawResponse
		rawBody := resp.Body()
		var rawErrorResponse interface{}
		if len(rawBody) > 0 {
			// Try to unmarshal, but if that fails, store as string
			if unmarshalErr := sonic.Unmarshal(rawBody, &rawErrorResponse); unmarshalErr != nil {
				rawErrorResponse = string(rawBody)
			}
		}

		return &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &statusCode,
			Error: &schemas.ErrorField{
				Message: err.Error(),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RawResponse: rawErrorResponse,
			},
		}
	}

	// Try to unmarshal decoded body for RawResponse
	var rawErrorResponse interface{}
	if err := sonic.Unmarshal(decodedBody, &rawErrorResponse); err != nil {
		// Store raw body as string for RawResponse when JSON parsing fails
		// Continue to HTML detection and proper error handling below
		rawErrorResponse = string(decodedBody)
	}

	// Check for empty response
	trimmed := strings.TrimSpace(string(decodedBody))
	if len(trimmed) == 0 {
		// Provide a more descriptive error message based on HTTP status code
		var errorMessage string
		switch statusCode {
		case 401:
			errorMessage = "authentication failed: unauthorized (401) - check your API key"
		case 403:
			errorMessage = "access forbidden (403) - your API key may not have permission for this operation"
		case 404:
			errorMessage = "resource not found (404)"
		case 429:
			errorMessage = "rate limit exceeded (429)"
		case 500, 502, 503, 504:
			errorMessage = fmt.Sprintf("provider server error (%d)", statusCode)
		default:
			errorMessage = fmt.Sprintf("%s (HTTP %d)", schemas.ErrProviderResponseEmpty, statusCode)
		}
		return &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &statusCode,
			Error: &schemas.ErrorField{
				Message: errorMessage,
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RawResponse: rawErrorResponse,
			},
		}
	}

	// Try JSON parsing first
	if err := sonic.Unmarshal(decodedBody, errorResp); err == nil {
		// JSON parsing succeeded, return success. The message is seeded from a
		// root-level "message" so a body the caller's own error shape cannot
		// describe still reports a reason: AWS answers every Bedrock surface
		// (bedrock-runtime and Mantle) with a flat {"message":"..."}, which
		// neither the Anthropic error envelope nor the OpenAI one matches, and
		// those surfaces are served by the shared Anthropic/OpenAI handlers.
		// Callers overwrite this as soon as their own parse finds a message.
		return &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &statusCode,
			Error:          &schemas.ErrorField{Message: rootErrorMessage(rawErrorResponse)},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RawResponse: rawErrorResponse,
			},
		}
	}

	// JSON parsing failed - now check if it's an HTML response (expensive operation)
	if IsHTMLResponse(resp, decodedBody) {
		return &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &statusCode,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseHTML,
				Error:   errors.New(string(decodedBody)),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RawResponse: rawErrorResponse,
			},
		}
	}

	// Not HTML either - return raw response as error message
	message := fmt.Sprintf("provider API error: %s", string(decodedBody))
	return &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: message,
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawResponse: rawErrorResponse,
		},
	}
}

// EnrichError attaches the raw request and response to a BifrostError.
// Returns the request and response from provider embedded in BifrostError.ExtraFields.
func EnrichError(
	ctx *schemas.BifrostContext,
	bifrostErr *schemas.BifrostError,
	requestBody []byte,
	responseBody []byte,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	latency ...time.Duration,
) *schemas.BifrostError {
	if bifrostErr == nil {
		return bifrostErr
	}

	if len(latency) > 0 {
		SetErrorLatency(bifrostErr, latency[0])
	}

	if ShouldCaptureRawRequestOnError(ctx, sendBackRawRequest) && len(requestBody) > 0 {
		// Store as json.RawMessage to preserve exact JSON bytes (including key ordering).
		// Compact to remove insignificant whitespace that would break SSE framing.
		bifrostErr.ExtraFields.RawRequest = compactRawJSON(requestBody)
	} else {
		bifrostErr.ExtraFields.RawRequest = nil
	}

	if ShouldCaptureRawResponseOnError(ctx, sendBackRawResponse) {
		if len(responseBody) > 0 {
			bifrostErr.ExtraFields.RawResponse = compactRawJSON(responseBody)
		}
	} else {
		bifrostErr.ExtraFields.RawResponse = nil
	}

	return bifrostErr
}

// HandleProviderResponseCtx is HandleProviderResponse with a context, so the JSON
// parse is timed as the "response-parse" overhead phase for the log detail view.
// Used at the primary completion call sites (chat / responses / text) where parse
// time is on the latency hot path; the ctx-less HandleProviderResponse remains for
// the many secondary sites (files, batches, containers) whose parse time is not
// worth a span and simply folds into provider-internal.
func HandleProviderResponseCtx[T any](ctx context.Context, responseBody []byte, response *T, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError) {
	if t, h := startPhaseSpan(ctx, "response-parse"); t != nil {
		// Inspect the named bifrostErr so a failed parse ends the span as an error
		// instead of appearing as successful overhead work.
		defer func() {
			if bifrostErr != nil {
				msg := "response parse failed"
				if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
					msg = bifrostErr.Error.Message
				}
				t.EndSpan(h, schemas.SpanStatusError, msg)
				return
			}
			t.EndSpan(h, schemas.SpanStatusOk, "")
		}()
	}
	return HandleProviderResponse(responseBody, response, requestBody, sendBackRawRequest, sendBackRawResponse)
}

// HandleProviderResponse handles common response parsing logic for provider responses.
// It attempts to parse the response body into the provided response type
// and returns either the parsed response or a BifrostError if parsing fails.
// If sendBackRawResponse is true, it returns the raw response interface, otherwise nil.
// HTML detection only runs if JSON parsing fails to avoid expensive regex operations
// on responses that are almost certainly valid JSON.
func HandleProviderResponse[T any](responseBody []byte, response *T, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError) {
	// Check for empty response
	if len(bytes.TrimSpace(responseBody)) == 0 {
		return nil, nil, &schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseEmpty,
			},
		}
	}

	// Skip raw request capture if requestBody is nil (e.g., for GET requests)
	shouldCaptureRawRequest := sendBackRawRequest && requestBody != nil

	if shouldCaptureRawRequest {
		// Store as json.RawMessage to preserve the exact JSON bytes (including key ordering).
		// Previously this used sonic.Unmarshal into interface{} which created map[string]interface{}
		// and destroyed key ordering in tool schemas and other order-sensitive structures.
		// Compact to remove insignificant whitespace that would break SSE framing.
		rawRequest = compactRawJSON(requestBody)
	}

	if sendBackRawResponse {
		rawResponse = compactRawJSON(responseBody)
	}

	// Unmarshal the structured response
	structuredErr := sonic.Unmarshal(responseBody, response)
	if structuredErr != nil {
		// JSON parsing failed - check if it's an HTML response (expensive operation)
		if IsHTMLResponse(nil, responseBody) {
			return nil, nil, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: schemas.ErrProviderResponseHTML,
					Error:   errors.New(string(responseBody)),
				},
			}
		}

		return nil, nil, &schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseUnmarshal,
				Error:   structuredErr,
			},
		}
	}

	if shouldCaptureRawRequest || sendBackRawResponse {
		return rawRequest, rawResponse, nil
	}

	return nil, nil, nil
}

// compactRawJSON removes insignificant whitespace from JSON bytes, returning a
// json.RawMessage safe for SSE streaming (no literal newlines). Falls back to
// the original bytes if compaction fails (e.g., invalid JSON).
func compactRawJSON(data []byte) json.RawMessage {
	var buf bytes.Buffer
	if err := schemas.Compact(&buf, data); err == nil {
		return json.RawMessage(buf.Bytes())
	}
	return json.RawMessage(data)
}

// ParseAndSetRawRequest stores the raw request body in the extra fields.
// Uses json.RawMessage to preserve the exact JSON bytes (including key ordering).
// The body is compacted to remove insignificant whitespace, which prevents
// literal newlines from breaking SSE data-line framing during streaming.
func ParseAndSetRawRequest(extraFields *schemas.BifrostResponseExtraFields, jsonBody []byte) {
	if len(jsonBody) > 0 {
		extraFields.RawRequest = compactRawJSON(jsonBody)
	}
}

// ParseAndSetRawRequestIfJSON parses the request body if it's JSON and sets the raw request in the extra fields.
func ParseAndSetRawRequestIfJSON(fasthttpReq *fasthttp.Request, extraFields *schemas.BifrostResponseExtraFields) {
	extraFields.RawRequest = nil
	contentType := strings.ToLower(string(fasthttpReq.Header.ContentType()))
	if strings.Contains(contentType, "application/json") {
		body := append([]byte(nil), fasthttpReq.Body()...)
		ParseAndSetRawRequest(extraFields, body)
	}
}

// PassthroughJSONBody returns body only when the passthrough request carries a
// JSON Content-Type. Pass the return value into HandleStreamCancellation /
// HandleStreamTimeout so non-JSON passthrough payloads (multipart, binary, etc.)
// are not wrapped as json.RawMessage in error responses.
func PassthroughJSONBody(fasthttpReq *fasthttp.Request, body []byte) []byte {
	if strings.Contains(strings.ToLower(string(fasthttpReq.Header.ContentType())), "application/json") {
		return body
	}
	return nil
}

// NewUnsupportedOperationError creates a standardized error for unsupported operations.
// This helper reduces code duplication across providers that don't support certain operations.
func NewUnsupportedOperationError(requestType schemas.RequestType, providerName schemas.ModelProvider) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: false,
		Error: &schemas.ErrorField{
			Message: fmt.Sprintf("%s is not supported by %s provider", requestType, providerName),
			Code:    schemas.Ptr("unsupported_operation"),
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			Provider:    providerName,
			RequestType: requestType,
		},
	}
}

// CheckOperationAllowed enforces per-op gating using schemas.Operation.
// Behavior:
// - If no gating is configured (config == nil or AllowedRequests == nil), the operation is allowed.
// - If gating is configured, returns an error when the operation is not explicitly allowed.
func CheckOperationAllowed(defaultProvider schemas.ModelProvider, config *schemas.CustomProviderConfig, operation schemas.RequestType) *schemas.BifrostError {
	// No gating configured => allowed
	if config == nil || config.AllowedRequests == nil {
		return nil
	}
	// Explicitly allowed?
	if config.IsOperationAllowed(operation) {
		return nil
	}
	// Gated and not allowed
	resolved := GetProviderName(defaultProvider, config)
	return NewUnsupportedOperationError(operation, resolved)
}

// CheckAndDecodeBody checks the content encoding and decodes the body accordingly.
// It returns an owned body to avoid races when the response is released back to
// fasthttp's buffer pool. Content codings are decoded in reverse application order,
// as required by RFC 9110, using the shared pooled readers.
func CheckAndDecodeBody(resp *fasthttp.Response) ([]byte, error) {
	body := resp.Body()
	if len(body) == 0 {
		return nil, nil
	}

	result := append([]byte(nil), body...)
	contentEncoding := strings.ToLower(strings.TrimSpace(string(resp.Header.Peek("Content-Encoding"))))
	if contentEncoding == "" || contentEncoding == "identity" {
		return result, nil
	}

	encodings := strings.Split(contentEncoding, ",")
	for i := len(encodings) - 1; i >= 0; i-- {
		encoding := strings.TrimSpace(encodings[i])
		reader := bytes.NewReader(result)

		// Release on the Acquire error paths too: zstd.NewReader's contract is to
		// return the decoder alongside its error, so a bare return could drop one
		// from the pool. The gzip and deflate constructors return nil there, where
		// Release is a no-op.
		switch encoding {
		case "", "identity":
			continue
		case "gzip", "x-gzip":
			gz, err := AcquireGzipReader(reader)
			if err != nil {
				ReleaseGzipReader(gz)
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
			result, err = io.ReadAll(gz)
			ReleaseGzipReader(gz)
			if err != nil {
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
		case "deflate":
			fr, err := AcquireFlateReader(reader)
			if err != nil {
				ReleaseFlateReader(fr)
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
			result, err = io.ReadAll(fr)
			ReleaseFlateReader(fr)
			if err != nil {
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
		case "br":
			br := AcquireBrotliReader(reader)
			var err error
			result, err = io.ReadAll(br)
			ReleaseBrotliReader(br)
			if err != nil {
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
		case "zstd":
			dec, err := AcquireZstdDecoder(reader)
			if err != nil {
				ReleaseZstdDecoder(dec)
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
			result, err = io.ReadAll(dec)
			ReleaseZstdDecoder(dec)
			if err != nil {
				return nil, fmt.Errorf("decode %s response body: %w", encoding, err)
			}
		default:
			return nil, fmt.Errorf("unsupported Content-Encoding %q", encoding)
		}
	}

	return result, nil
}

// IsHTMLResponse checks if the response is HTML by examining the Content-Type header
// and/or the response body for HTML indicators.
func IsHTMLResponse(resp *fasthttp.Response, body []byte) bool {
	// Check Content-Type header first (most reliable indicator)
	if resp != nil {
		contentType := strings.ToLower(string(resp.Header.Peek("Content-Type")))
		if strings.Contains(contentType, "text/html") {
			return true
		}
	}

	// If body is small, it's unlikely to be HTML
	if len(body) < 20 {
		return false
	}

	// Check for HTML indicators in body
	bodyLower := strings.ToLower(string(body))

	// Look for common HTML tags or DOCTYPE
	htmlIndicators := []string{
		"<!doctype html",
		"<html",
		"<head",
		"<body",
		"<title>",
		"<h1>",
		"<h2>",
		"<h3>",
		"<p>",
		"<div",
	}

	for _, indicator := range htmlIndicators {
		if strings.Contains(bodyLower, indicator) {
			return true
		}
	}

	return false
}

// Limit body size to prevent ReDoS on very large malicious responses
const maxBodySize = 32 * 1024 // 32KB

// ExtractHTMLErrorMessage extracts meaningful error information from an HTML response.
// It attempts to find error messages from title tags, headers, and visible text.
// UNUSED for now but could be useful in the future
func ExtractHTMLErrorMessage(body []byte) string {
	if len(body) > maxBodySize {
		body = body[:maxBodySize]
	}

	bodyStr := string(body)
	bodyLower := strings.ToLower(bodyStr)

	// Try to extract title first
	if idx := strings.Index(bodyLower, "<title>"); idx != -1 {
		endIdx := strings.Index(bodyLower[idx:], "</title>")
		if endIdx != -1 {
			title := strings.TrimSpace(bodyStr[idx+7 : idx+endIdx])
			if title != "" && title != "Error" {
				return title
			}
		}
	}

	// Try to extract from h1, h2, h3 tags (common for error pages)
	for _, tag := range []string{"h1", "h2", "h3"} {
		pattern := fmt.Sprintf("<%s[^>]*>([^<]+)</%s>", tag, tag)
		re := regexp.MustCompile("(?i)" + pattern)
		if matches := re.FindStringSubmatch(bodyStr); len(matches) > 1 {
			msg := strings.TrimSpace(matches[1])
			if msg != "" {
				return msg
			}
		}
	}

	// Try to extract from meta description
	pattern := `<meta\s+name="description"\s+content="([^"]+)"`
	re := regexp.MustCompile("(?i)" + pattern)
	if matches := re.FindStringSubmatch(bodyStr); len(matches) > 1 {
		msg := strings.TrimSpace(matches[1])
		if msg != "" {
			return msg
		}
	}

	// Extract visible text: remove script and style tags, then extract text
	// Remove script and style tags and their content
	re = regexp.MustCompile(`(?i)<script[^>]*>.*?</script>|<style[^>]*>.*?</style>`)
	cleaned := re.ReplaceAllString(bodyStr, "")

	// Remove HTML tags
	re = regexp.MustCompile(`<[^>]+>`)
	cleaned = re.ReplaceAllString(cleaned, " ")

	// Clean up whitespace and get first meaningful sentence
	sentences := strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == '\n' || r == '\r'
	})

	for _, sentence := range sentences {
		trimmed := strings.TrimSpace(sentence)
		if len(trimmed) > 10 && len(trimmed) < 500 {
			// Limit to first 200 chars to avoid very long messages
			if len(trimmed) > 200 {
				trimmed = trimmed[:200] + "..."
			}
			return trimmed
		}
	}

	// If all else fails, return a generic message with status code context
	return "HTML error response received from provider"
}

// JSONLParseResult holds parsed items and any line-level errors encountered during parsing.
type JSONLParseResult struct {
	Errors []schemas.BatchError
}

// ParseJSONL parses JSONL data line by line, calling the provided callback for each line.
// It collects parse errors with line numbers rather than silently skipping failed lines.
// The callback receives the line bytes and returns an error if parsing fails.
// This function operates directly on byte slices to avoid unnecessary string conversions.
func ParseJSONL(data []byte, parseLine func(line []byte) error) JSONLParseResult {
	result := JSONLParseResult{}

	lineNum := 0
	start := 0

	for i := 0; i <= len(data); i++ {
		// Check for newline or end of data
		if i == len(data) || data[i] == '\n' {
			lineNum++

			// Extract the line (excluding the newline character)
			end := i
			if end > start {
				line := data[start:end]

				// Trim trailing carriage return for Windows-style line endings
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}

				// Skip empty lines
				if len(line) > 0 {
					if err := parseLine(line); err != nil {
						lineNumCopy := lineNum
						result.Errors = append(result.Errors, schemas.BatchError{
							Code:    "parse_error",
							Message: err.Error(),
							Line:    &lineNumCopy,
						})
					}
				}
			}

			start = i + 1
		}
	}

	return result
}

// NewConfigurationError creates a standardized error for configuration errors.
// This helper reduces code duplication across providers that have configuration errors.
func NewConfigurationError(message string) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: false,
		Error: &schemas.ErrorField{
			Message: message,
		},
	}
}

// NewBifrostOperationError creates a standardized error for bifrost operation errors.
// This helper reduces code duplication across providers that have bifrost operation errors.
func NewBifrostOperationError(message string, err error) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: true,
		Error: &schemas.ErrorField{
			Message: message,
			Error:   err,
		},
	}
}

// NewBifrostTimeoutError creates a standardized error for provider request timeout errors.
// Sets StatusCode to 504 (Gateway Timeout) and Error.Type to RequestTimedOut,
// consistent with HandleStreamTimeout for streaming requests.
func NewBifrostTimeoutError(message string, err error) *schemas.BifrostError {
	statusCode := 504
	errorType := schemas.RequestTimedOut
	return &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: message,
			Type:    &errorType,
			Error:   err,
		},
	}
}

// NewBifrostBadRequestError creates a standardized error for client-input validation
// failures surfaced during request conversion (e.g. an unsatisfiable reasoning/thinking
// + max_tokens combination). Sets StatusCode to 400, distinguishing these from
// NewBifrostOperationError's genuinely-internal conversion failures, which the HTTP
// layer defaults to 500 when StatusCode is unset.
func NewBifrostBadRequestError(message string) *schemas.BifrostError {
	statusCode := 400
	errorType := "invalid_request_error"
	return &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: message,
			Type:    &errorType,
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			ErrorType: schemas.ErrorTypeCallerInvalidRequest,
		},
	}
}

// invalidRequestError marks a converter failure as caller input rather than an internal
// Bifrost fault. Converters return a plain error (see the note on ResolveChatFileURLs for
// why), and CheckContextAndGetRequestBody wraps whatever comes back as
// ErrRequestBodyConversion, which the HTTP layer defaults to 500. That default is right for
// a genuine conversion bug and wrong for a request that can never succeed as written: the
// caller cannot fix a 5xx by retrying, and 5xx is what infrastructure alerting pages on.
type invalidRequestError struct {
	msg   string
	code  string // optional error.code, for a rejection that mirrors the upstream's own
	param string // optional error.param, the request field at fault
}

func (e *invalidRequestError) Error() string { return e.msg }

// InvalidRequestErrorf builds the error a request converter returns when the caller's own
// input is the problem. CheckContextAndGetRequestBody promotes it to a 400; anything the
// converter wraps it in with %w still promotes, so intermediate context lines are free.
func InvalidRequestErrorf(format string, args ...any) error {
	return &invalidRequestError{msg: fmt.Sprintf(format, args...)}
}

// InvalidParamErrorf is InvalidRequestErrorf with the error.code and error.param the upstream
// would return for the same request, so a client that branches on them sees no difference
// between the gateway refusing the request and the provider refusing it.
func InvalidParamErrorf(code, param, format string, args ...any) error {
	return &invalidRequestError{msg: fmt.Sprintf(format, args...), code: code, param: param}
}

// AsBifrostBadRequestError converts a converter error into a 400 when it (or anything it
// wraps) was built by InvalidRequestErrorf. The BifrostError carries the converter's own
// message rather than the wrapped chain, because the outer "failed to convert messages:"
// prefixes describe Bifrost's call stack, not the caller's mistake.
func AsBifrostBadRequestError(err error) (*schemas.BifrostError, bool) {
	var invalid *invalidRequestError
	if errors.As(err, &invalid) {
		bifrostErr := NewBifrostBadRequestError(invalid.msg)
		if invalid.code != "" {
			bifrostErr.Error.Code = &invalid.code
		}
		if invalid.param != "" {
			bifrostErr.Error.Param = invalid.param
		}
		return bifrostErr, true
	}
	return nil, false
}

// IsInvalidRequestError reports whether err, or anything it wraps, was built by
// InvalidRequestErrorf. It answers the same question as AsBifrostBadRequestError without
// building a BifrostError, for converters that are still deep in the conversion path and
// want to keep returning a plain error up their own call chain. Use it to tell a caller
// mistake apart from a transient fault at a site that otherwise tolerates failure.
func IsInvalidRequestError(err error) bool {
	var invalid *invalidRequestError
	return errors.As(err, &invalid)
}

// NewBifrostUpstreamConnectionError creates a standardized error for upstream
// connectivity failures where Bifrost successfully dispatched to the provider
// but the provider failed to return a response body (DNS lookup failure,
// connection refused, connection reset before the first response byte, etc.).
// Sets StatusCode to 502 (Bad Gateway) and Error.Type to ProviderConnectionFailed,
// distinguishing these retriable upstream failures from genuine HTTP 400
// client-side bad-request errors. Mirrors NewBifrostTimeoutError; IsBifrostError
// is false because the upstream provider is the cause.
func NewBifrostUpstreamConnectionError(message string, err error) *schemas.BifrostError {
	// A dial the network policy refused is a configuration problem the operator can fix, so
	// its message (which names the setting) replaces the generic one.
	var blocked *DialBlockedError
	if errors.As(err, &blocked) {
		message = blocked.Error()
	}
	statusCode := 502
	errorType := schemas.ProviderConnectionFailed
	return &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: message,
			Type:    &errorType,
			Error:   err,
		},
	}
}

// NewProviderAPIError creates a standardized error for provider API errors.
// This helper reduces code duplication across providers that have provider API errors.
func NewProviderAPIError(message string, err error, statusCode int, errorType *string, eventID *string) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &statusCode,
		Type:           errorType,
		EventID:        eventID,
		Error: &schemas.ErrorField{
			Message: message,
			Error:   err,
			Type:    errorType,
		},
	}
}

// ShouldSendBackRawRequest checks if raw request bytes should be captured.
// bifrost.go always writes BifrostContextKeyCaptureRawRequest before provider dispatch,
// combining provider config, per-request overrides, and store_raw_request_response.
// The default parameter is a fallback for callers outside the normal bifrost dispatch path.
// Under raw_request_response_mode errors_only it captures only a side the request asked for.
func ShouldSendBackRawRequest(ctx context.Context, defaultSendBackRawRequest bool) bool {
	if capture, ok := ctx.Value(schemas.BifrostContextKeyCaptureRawRequest).(bool); ok {
		if capture && rawErrorsOnly(ctx) {
			return rawSideRequested(ctx, false)
		}
		return capture
	}
	return defaultSendBackRawRequest
}

// ShouldSendBackRawResponse checks if raw response bytes should be captured.
// bifrost.go always writes BifrostContextKeyCaptureRawResponse before provider dispatch,
// combining provider config, per-request overrides, and store_raw_request_response.
// The default parameter is a fallback for callers outside the normal bifrost dispatch path.
// Under raw_request_response_mode errors_only it captures only a side the request asked for.
func ShouldSendBackRawResponse(ctx context.Context, defaultSendBackRawResponse bool) bool {
	if capture, ok := ctx.Value(schemas.BifrostContextKeyCaptureRawResponse).(bool); ok {
		if capture && rawErrorsOnly(ctx) {
			return rawSideRequested(ctx, true)
		}
		return capture
	}
	return defaultSendBackRawResponse
}

// ShouldCaptureRawRequestOnError is ShouldSendBackRawRequest for error paths: it ignores
// raw_request_response_mode, so errors_only still captures on a failed attempt.
func ShouldCaptureRawRequestOnError(ctx context.Context, defaultSendBackRawRequest bool) bool {
	if capture, ok := ctx.Value(schemas.BifrostContextKeyCaptureRawRequest).(bool); ok {
		return capture
	}
	return defaultSendBackRawRequest
}

// ShouldCaptureRawResponseOnError is ShouldSendBackRawResponse for error paths: it ignores
// raw_request_response_mode, so errors_only still captures on a failed attempt.
func ShouldCaptureRawResponseOnError(ctx context.Context, defaultSendBackRawResponse bool) bool {
	if capture, ok := ctx.Value(schemas.BifrostContextKeyCaptureRawResponse).(bool); ok {
		return capture
	}
	return defaultSendBackRawResponse
}

// rawErrorsOnly reports whether the serving provider's raw_request_response_mode is errors_only.
func rawErrorsOnly(ctx context.Context) bool {
	errorsOnly, _ := ctx.Value(schemas.BifrostContextKeyCaptureRawErrorsOnly).(bool)
	return errorsOnly
}

// rawSideRequested reports whether the request itself asked for a raw side, through a
// per-request header or a passthrough route. Mirrors the override check in applyRawCaptureSignals.
func rawSideRequested(ctx context.Context, response bool) bool {
	allowed, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestRawOverride).(bool)
	if !allowed {
		allowed, _ = ctx.Value(schemas.BifrostContextKeyPassthroughOverridesPresent).(bool)
	}
	if !allowed {
		return false
	}
	// Constant keys: a key passed as a parameter allocates on every lookup.
	if response {
		requested, _ := ctx.Value(schemas.BifrostContextKeySendBackRawResponse).(bool)
		return requested
	}
	requested, _ := ctx.Value(schemas.BifrostContextKeySendBackRawRequest).(bool)
	return requested
}

// ResponsesStreamRawIndex picks the one response of a provider event's Responses expansion that carries the event's
// raw payload: the response streaming the event's text or arguments (its delta), so the raw text travels with the
// normalized text it backs and is never sent ahead of it, otherwise fallback.
func ResponsesStreamRawIndex(responses []*schemas.BifrostResponsesStreamResponse, fallback int) int {
	for i := len(responses) - 1; i >= 0; i-- {
		if responses[i] != nil && responses[i].Delta != nil {
			return i
		}
	}
	return fallback
}

// HeldStreamRaw keeps the raw payloads of upstream stream events that produced no chunk of their
// own (Converse messageStop and metadata, Anthropic message_delta off the /anthropic route), so each
// rides on a later chunk instead of being dropped from the raw record. It lives in the stream
// goroutine, is used only when raw responses are captured, and holds a few small events at most.
//
// A chunk that carries its own event takes held ones only as the stream's last chunk, ahead of its
// own: raw text plugins edit a single-event payload in place, and a second event in it would leave
// the chunk's text unsynced. A held event that meets no chunk without a payload before the stream
// ends goes out on the stream's last chunk, so it can land after events that arrived later.
type HeldStreamRaw struct {
	Format   schemas.RawResponseFormat // Format of one held event riding alone on a chunk
	payloads []string
}

// Hold keeps payload for a later chunk.
func (h *HeldStreamRaw) Hold(payload string) {
	if h.payloads == nil {
		h.payloads = make([]string, 0, 4) // a stream's end holds about three
	}
	h.payloads = append(h.payloads, payload)
}

// Attach gives extra the oldest held payload; with last set it gives it every remaining one, a
// blank line apart and ahead of any payload extra already carries. Several events in one chunk are
// not a single stream event, so the chunk then declares no raw format and raw text plugins leave it
// alone.
func (h *HeldStreamRaw) Attach(extra *schemas.BifrostResponseExtraFields, last bool) {
	if len(h.payloads) == 0 {
		return
	}
	if extra.RawResponse != nil {
		own, ok := extra.RawResponse.(string)
		if !last || !ok {
			return
		}
		extra.RawResponse = strings.Join(append(h.payloads, own), "\n\n")
		extra.RawResponseFormat = ""
		h.payloads = nil
		return
	}
	n := 1
	if last {
		n = len(h.payloads)
	}
	if n == 1 {
		extra.RawResponse = h.payloads[0]
		extra.RawResponseFormat = h.Format
	} else {
		extra.RawResponse = strings.Join(h.payloads[:n], "\n\n")
	}
	h.payloads = h.payloads[n:]
}

// SendCreatedEventResponsesChunk sends a ResponsesStreamResponseTypeCreated event.
func SendCreatedEventResponsesChunk(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, startTime time.Time, responseChan chan *schemas.BifrostStreamChunk, postHookSpanFinalizer func(context.Context)) {
	firstChunk := &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeCreated,
		SequenceNumber: 0,
		Response:       &schemas.BifrostResponsesResponse{},
		ExtraFields: schemas.BifrostResponseExtraFields{
			ChunkIndex: 0,
			Latency:    time.Since(startTime).Milliseconds(),
		},
	}
	// TODO add bifrost response pooling here
	bifrostResponse := &schemas.BifrostResponse{
		ResponsesStreamResponse: firstChunk,
	}
	ProcessAndSendResponse(ctx, postHookRunner, bifrostResponse, responseChan, postHookSpanFinalizer)
}

// SendInProgressEventResponsesChunk sends a ResponsesStreamResponseTypeInProgress event
func SendInProgressEventResponsesChunk(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, startTime time.Time, responseChan chan *schemas.BifrostStreamChunk, postHookSpanFinalizer func(context.Context)) {
	chunk := &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeInProgress,
		SequenceNumber: 1,
		Response:       &schemas.BifrostResponsesResponse{},
		ExtraFields: schemas.BifrostResponseExtraFields{
			ChunkIndex: 1,
			Latency:    time.Since(startTime).Milliseconds(),
		},
	}
	// TODO add bifrost response pooling here
	bifrostResponse := &schemas.BifrostResponse{
		ResponsesStreamResponse: chunk,
	}
	ProcessAndSendResponse(ctx, postHookRunner, bifrostResponse, responseChan, postHookSpanFinalizer)
}

// BuildClientStreamChunk constructs a BifrostStreamChunk from post-hook results.
// It never mutates the shared processedResponse or processedError objects — when raw fields
// need to be stripped (captured for storage but not for send-back), it shallow-copies each
// inner response struct and nils only the appropriate per-side field on those copies.
// This is safe for concurrent PostLLMHook goroutines that still hold references to the originals.
func BuildClientStreamChunk(ctx context.Context, processedResponse *schemas.BifrostResponse, processedError *schemas.BifrostError) *schemas.BifrostStreamChunk {
	dropReq, _ := ctx.Value(schemas.BifrostContextKeyDropRawRequestFromClient).(bool)
	dropResp, _ := ctx.Value(schemas.BifrostContextKeyDropRawResponseFromClient).(bool)
	drop := dropReq || dropResp
	streamResponse := &schemas.BifrostStreamChunk{}
	if processedResponse != nil {
		streamResponse.BifrostTextCompletionResponse = processedResponse.TextCompletionResponse
		streamResponse.BifrostChatResponse = processedResponse.ChatResponse
		streamResponse.BifrostResponsesStreamResponse = processedResponse.ResponsesStreamResponse
		streamResponse.BifrostSpeechStreamResponse = processedResponse.SpeechStreamResponse
		streamResponse.BifrostTranscriptionStreamResponse = processedResponse.TranscriptionStreamResponse
		streamResponse.BifrostImageGenerationStreamResponse = processedResponse.ImageGenerationStreamResponse
		streamResponse.BifrostPassthroughResponse = processedResponse.PassthroughResponse
		// Strip raw fields from client-facing copies without mutating the shared objects
		// that PostLLMHook goroutines may still be reading.
		if drop {
			if streamResponse.BifrostTextCompletionResponse != nil {
				cp := *streamResponse.BifrostTextCompletionResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostTextCompletionResponse = &cp
			}
			if streamResponse.BifrostChatResponse != nil {
				cp := *streamResponse.BifrostChatResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostChatResponse = &cp
			}
			if streamResponse.BifrostResponsesStreamResponse != nil {
				cp := *streamResponse.BifrostResponsesStreamResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostResponsesStreamResponse = &cp
			}
			if streamResponse.BifrostSpeechStreamResponse != nil {
				cp := *streamResponse.BifrostSpeechStreamResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostSpeechStreamResponse = &cp
			}
			if streamResponse.BifrostTranscriptionStreamResponse != nil {
				cp := *streamResponse.BifrostTranscriptionStreamResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostTranscriptionStreamResponse = &cp
			}
			if streamResponse.BifrostImageGenerationStreamResponse != nil {
				cp := *streamResponse.BifrostImageGenerationStreamResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostImageGenerationStreamResponse = &cp
			}
			if streamResponse.BifrostPassthroughResponse != nil {
				cp := *streamResponse.BifrostPassthroughResponse
				if dropReq {
					cp.ExtraFields.RawRequest = nil
				}
				if dropResp {
					cp.ExtraFields.RawResponse = nil
				}
				streamResponse.BifrostPassthroughResponse = &cp
			}
		}
	}
	if processedError != nil {
		if drop {
			// Strip raw fields from a client-facing copy without mutating the shared error object.
			errCopy := *processedError
			if dropReq {
				errCopy.ExtraFields.RawRequest = nil
			}
			if dropResp {
				errCopy.ExtraFields.RawResponse = nil
			}
			streamResponse.BifrostError = &errCopy
		} else {
			streamResponse.BifrostError = processedError
		}
	}
	return streamResponse
}

// GateSendChunk routes a stream chunk through the tracer's pause/resume/end
// gate ONLY when a plugin has engaged the gate for this stream (via
// ctx.PauseStream/ResumeStream/EndStream, which sets BifrostContextKeyStreamGated).
// Streams that never engage the gate (the overwhelmingly common case) take the
// fast path: a direct channel send with ctx.Done() guard — same code as before
// the gate was introduced, no extra lookups or locks.
func GateSendChunk(ctx *schemas.BifrostContext, chunk *schemas.BifrostStreamChunk, responseChan chan *schemas.BifrostStreamChunk) (ok bool) {
	if gated, _ := ctx.Value(schemas.BifrostContextKeyStreamGated).(bool); gated {
		isFinal := false
		if v := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); v != nil {
			if b, ok := v.(bool); ok {
				isFinal = b
			}
		}
		isHardErr := chunk != nil && chunk.BifrostError != nil && chunk.BifrostError.IsBifrostError
		if tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok && tracer != nil {
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
				return tracer.GateSend(traceID, chunk, isFinal, isHardErr, responseChan, ctx)
			}
		}
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	select {
	case responseChan <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

// CloseStream closes a provider's response channel, coordinating with the
// pause/resume gate when one has been engaged for this stream. If gating is
// active, the close blocks on the tracer's WaitForFlusher so any chunks
// buffered while paused (including a terminal chunk that arrived during
// pause) reach the consumer before EOS.
//
// It also completes a deferred LLM span the terminal path left open, before the
// close: once the channel closes, the retry loop may register the next attempt's
// span under the same trace ID, so a provider goroutine does no span work after it.
//
// Provider streaming goroutines should `defer providerUtils.CloseStream(ctx,
// responseChan)` instead of `defer close(responseChan)`.
func CloseStream(ctx *schemas.BifrostContext, ch chan *schemas.BifrostStreamChunk) {
	if gated, _ := ctx.Value(schemas.BifrostContextKeyStreamGated).(bool); gated {
		if tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok && tracer != nil {
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
				// Force-end so a still-paused gate transitions and the flusher exits.
				// End is idempotent; flusher (if any) drains buffered chunks before returning.
				tracer.EndStream(traceID, nil)
				tracer.WaitForFlusher(traceID)
			}
		}
	}
	completeUnfinishedStreamSpan(ctx)
	close(ch)
}

// completeUnfinishedStreamSpan completes a deferred span the stream's terminal path
// left open, so a goroutine that died before completing it cannot leak the span, or
// the accumulated response it pins. The stream-end indicator sets the status: an
// unended stream is marked failed, an ended one (its final send failed) keeps OK.
// An unended stream that produced no chunk is left to the retry loop, which ends an
// empty stream's span itself. A noop when the terminal path already cleared it.
func completeUnfinishedStreamSpan(ctx *schemas.BifrostContext) {
	var streamErr *schemas.BifrostError
	if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended {
		tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
		traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
		if tracer == nil || traceID == "" {
			return
		}
		if _, _, chunks := tracer.GetAccumulatedChunks(traceID); chunks == 0 {
			return
		}
		streamErr = &schemas.BifrostError{
			Error: &schemas.ErrorField{Message: "stream ended before completion"},
		}
	}
	completeDeferredSpan(ctx, nil, streamErr, nil)
}

// ProcessAndSendResponse handles post-hook processing and sends the response to the channel.
// This utility reduces code duplication across streaming implementations by encapsulating
// the common pattern of running post hooks, handling errors, and sending responses with
// proper context cancellation handling.
// It also completes the deferred LLM span when the final chunk is sent (StreamEndIndicator is true).
func ProcessAndSendResponse(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	response *schemas.BifrostResponse,
	responseChan chan *schemas.BifrostStreamChunk,
	postHookSpanFinalizer func(context.Context),
) {
	// Accumulate chunk for tracing (common for all providers)
	if tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok && tracer != nil {
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
			tracer.AddStreamingChunk(traceID, response)
		}
	}

	// Final chunk: the stream has drained, so upstream is complete. Stamp the body
	// before post-hooks persist it (completeDeferredSpan handles the trace span).
	if isFinalChunk := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); isFinalChunk != nil {
		if final, ok := isFinalChunk.(bool); ok && final && response != nil {
			response.PopulateUpstreamLatency(ctx)
			if ef := response.GetExtraFields(); ef != nil && ef.Latency > 0 {
				response.PopulateOverheadLatency(ctx, time.Duration(ef.Latency)*time.Millisecond)
			}
		}
	}

	// Run post hooks on the response (note: accumulated chunks above contain pre-hook data)
	processedResponse, processedError := postHookRunner(ctx, response, nil)

	if HandleStreamControlSkip(processedError) {
		// Even if skipping, complete the deferred span if this is the final chunk
		if isFinalChunk := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); isFinalChunk != nil {
			if final, ok := isFinalChunk.(bool); ok && final {
				markStreamTerminalHandled(ctx)
				completeDeferredSpan(ctx, processedResponse, processedError, postHookSpanFinalizer)
			}
		}
		return
	}

	streamResponse := BuildClientStreamChunk(ctx, processedResponse, processedError)

	// Complete the final-chunk span even if the client send fails, so a dropped connection can't strand it.
	// Time the send: a block here is the transport/client failing to drain (downstream
	// backpressure), which the overhead breakdown attributes separately from Bifrost CPU.
	sendStart := time.Now()
	GateSendChunk(ctx, streamResponse, responseChan)
	schemas.AddStreamBackpressure(ctx, time.Since(sendStart))

	// Check if this is the final chunk and complete deferred span with post-processed data
	if isFinalChunk := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); isFinalChunk != nil {
		if final, ok := isFinalChunk.(bool); ok && final {
			markStreamTerminalHandled(ctx)
			completeDeferredSpan(ctx, processedResponse, processedError, postHookSpanFinalizer)
		}
	}
}

// ProcessAndSendBifrostError handles post-hook processing and sends the bifrost error to the channel.
// This utility reduces code duplication across streaming implementations by encapsulating
// the common pattern of running post hooks, handling errors, and sending responses with
// proper context cancellation handling.
// It also completes the deferred LLM span when the final chunk is sent (StreamEndIndicator is true).
// An error that names no stored run is handed the one its stream started, if any, so an error the
// provider sends as an event reports it as every other terminal error does.
func ProcessAndSendBifrostError(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	bifrostErr *schemas.BifrostError,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) {
	if bifrostErr != nil && bifrostErr.ExtraFields.ProviderJob == nil {
		attachStoredRunFromContext(ctx, bifrostErr)
	}
	// Run post hooks first so span reflects post-processed data
	processedResponse, processedError := postHookRunner(ctx, nil, bifrostErr)

	if HandleStreamControlSkip(processedError) {
		// Even if skipping, complete the deferred span if this is the final chunk
		if isFinalChunk := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); isFinalChunk != nil {
			if final, ok := isFinalChunk.(bool); ok && final {
				markStreamTerminalHandled(ctx)
				completeDeferredSpan(ctx, processedResponse, processedError, postHookSpanFinalizer)
			}
		}
		return
	}

	streamResponse := BuildClientStreamChunk(ctx, processedResponse, processedError)

	GateSendChunk(ctx, streamResponse, responseChan)

	// Check if this is the final chunk and complete deferred span with post-processed data
	if isFinalChunk := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator); isFinalChunk != nil {
		if final, ok := isFinalChunk.(bool); ok && final {
			markStreamTerminalHandled(ctx)
			completeDeferredSpan(ctx, processedResponse, processedError, postHookSpanFinalizer)
		}
	}
}

// ErrStreamPanicMessage is the client-facing message of the terminal error chunk a
// provider stream emits after RecoverStreamPanic catches a panic on its goroutine.
const ErrStreamPanicMessage = "internal error while streaming the provider response"

// streamTerminalHandledKey marks, on a provider stream's context, that its final chunk
// went through a send helper: delivered to the client, or deliberately dropped by a
// plugin's stream-control skip. StreamEndIndicator cannot carry this: providers set it
// before the final chunk is traced and post-hooked, so a panic there would otherwise
// look like a stream that already ended.
type streamTerminalHandledKey struct{}

// markStreamTerminalHandled records that the client's final chunk was handled. While a
// provider-injected tool loop has another turn pending, this stream's final chunk is not
// the client's (the loop sets the flag before handing the chunk back as a skip), so the
// marker is left unset for the turn that really ends the client stream.
func markStreamTerminalHandled(ctx *schemas.BifrostContext) {
	if pending, _ := ctx.Value(schemas.BifrostContextKeyStreamTurnPending).(bool); pending {
		return
	}
	ctx.SetValue(streamTerminalHandledKey{}, true)
}

// ResetStreamAttemptState clears the stream state one attempt leaves on a context that the
// next attempt reuses, so the new attempt's end markers and terminal are its own. Call it
// only once the previous attempt's stream has drained.
func ResetStreamAttemptState(ctx *schemas.BifrostContext) {
	ctx.ClearValue(schemas.BifrostContextKeyStreamEndIndicator)
	ctx.ClearValue(schemas.BifrostContextKeyStreamBodyExhausted)
	ctx.ClearValue(schemas.BifrostContextKeyStreamParkedAfterFinish)
	ctx.ClearValue(schemas.BifrostContextKeyStreamProviderJob)
	ctx.ClearValue(streamTerminalHandledKey{})
	ctx.ClearValue(streamHoldsOutputKey{})
}

// streamHoldsOutputKey marks, on a stream's context, that a chat stream converted
// from a Responses upstream is holding text it has not written to a chunk yet (a
// phase "commentary" message waiting for the next item). The converter sets it
// while it holds such text and clears it once the text is written or dropped.
type streamHoldsOutputKey struct{}

// SetStreamHoldsOutput records whether the stream on ctx is holding unwritten text.
func SetStreamHoldsOutput(ctx *schemas.BifrostContext, holds bool) {
	if ctx == nil {
		return
	}
	if holds {
		ctx.SetValue(streamHoldsOutputKey{}, true)
	} else {
		ctx.ClearValue(streamHoldsOutputKey{})
	}
}

// SendHeldStreamOutput ends a Responses stream whose body closed cleanly on
// [DONE] without a terminal event while a converted chat stream on ctx still
// holds text. Such a close calls no post-hook, so without this the held text
// never reaches the client and no error says why. It sends one final chunk, an
// empty output_text delta, through the post-hooks: the converter writes the
// held text on it. A stream that holds nothing gets no extra chunk, so a plain
// Responses client sees the same output as before. elapsed is the stream's
// duration so far; it stamps the closing chunk's latency as a terminal event's
// would be.
func SendHeldStreamOutput(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	responseChan chan *schemas.BifrostStreamChunk,
	postHookSpanFinalizer func(context.Context),
	elapsed time.Duration,
) {
	if ctx == nil || postHookRunner == nil {
		return
	}
	if holds, _ := ctx.Value(streamHoldsOutputKey{}).(bool); !holds {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	event := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta}
	event.ExtraFields.Latency = elapsed.Milliseconds()
	ProcessAndSendResponse(ctx, postHookRunner, GetBifrostResponseForStreamResponse(nil, nil, event, nil, nil, nil), responseChan, postHookSpanFinalizer)
}

func streamTerminalHandled(ctx *schemas.BifrostContext) bool {
	handled, _ := ctx.Value(streamTerminalHandledKey{}).(bool)
	return handled
}

// PanicSummary describes a recovered panic value without echoing arbitrary content.
// Runtime errors keep their message (runtime-generated, no request data); any other
// value is reduced to its type, since a panic value can wrap request content or secrets.
func PanicSummary(r any) string {
	if rerr, ok := r.(runtime.Error); ok {
		return rerr.Error()
	}
	return fmt.Sprintf("%T", r)
}

// RecoverStreamPanic is deferred by every provider streaming goroutine, directly after
// the defer that closes responseChan, so it runs first while the channel is still open.
// Nothing above that goroutine can catch a panic in it (a chunk converter, a decoder, or
// the post-hook runner), so without this a single bad chunk ends the whole process.
//
// It logs the panic and, unless the stream is already cancelled or its final chunk was
// already handled by a send helper (see streamTerminalHandledKey), sends one terminal 500 error chunk through the post-hooks, the same path
// HandleStreamCancellation uses, so logging and billing record the failure and the client
// sees an error instead of a silently truncated stream. A second panic while sending is
// logged and dropped; the close defer that runs next still ends the stream.
func RecoverStreamPanic(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) {
	r := recover()
	if r == nil {
		return
	}
	if logger == nil {
		logger = getLogger()
	}
	logger.Error("recovered from panic in provider stream goroutine: %s\n%s", PanicSummary(r), debug.Stack())
	// A cancelled or timed-out stream gets its terminal chunk from the cancellation defer.
	if ctx == nil || ctx.Err() != nil || postHookRunner == nil {
		return
	}
	if streamTerminalHandled(ctx) {
		return // the final chunk already went out
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	defer func() {
		if r2 := recover(); r2 != nil {
			logger.Error("recovered from panic while sending the stream panic error: %s", PanicSummary(r2))
		}
	}()
	panicErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     schemas.Ptr(500),
		Error: &schemas.ErrorField{
			Message: ErrStreamPanicMessage,
			Type:    schemas.Ptr("server_error"),
		},
	}
	attachBilledUsageFromContext(ctx, panicErr)
	ProcessAndSendBifrostError(ctx, postHookRunner, panicErr, responseChan, logger, postHookSpanFinalizer)
}

// EnsureStreamFinalizerCalled invokes the post-hook span finalizer registered
// on ctx, if any. Designed to be deferred as the last line of defence in a
// provider's streaming goroutine (next to SetupStreamCancellation's cleanup):
//
//	defer providerUtils.EnsureStreamFinalizerCalled(ctx)
//
// On a normal stream end the finalizer is already invoked when the final chunk
// is processed (via completeDeferredSpan). The registration wraps the closure
// in sync.Once, so this safety-net call is a noop in that case. It only does
// real work when the streaming goroutine exits without reaching the final-chunk
// path — e.g. a panic mid-stream — which would otherwise leak the plugin
// pipeline back-reference held by the finalizer closure.
//
// A span the terminal path left open is completed by CloseStream, which runs
// before this: after the close, the trace's deferred span may be the next attempt's.
//
// Panics inside the finalizer are recovered and logged so they never mask an
// in-flight panic that triggered the defer.
func EnsureStreamFinalizerCalled(ctx context.Context, finalizer func(context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			getLogger().Debug("recovered panic in deferred stream finalizer: %v", r)
		}
	}()

	if finalizer == nil {
		return
	}
	finalizer(ctx)
}

// SetupStreamCancellation spawns a goroutine that closes the body stream when
// the context is cancelled or deadline exceeded, unblocking any blocked Read/Scan operations.
// Returns a cleanup function that MUST be called when streaming is done to
// prevent the goroutine from closing the stream during normal operation.
// Works with both fasthttp's BodyStream() (io.Reader) and net/http's resp.Body (io.ReadCloser).
func SetupStreamCancellation(ctx *schemas.BifrostContext, bodyStream io.Reader, logger schemas.Logger) (cleanup func()) {
	done := make(chan struct{})
	closed := make(chan struct{})

	go func() {
		defer close(closed)
		// closeBodyStream can panic when the connection is already gone: fasthttp's
		// CloseWithError nil-derefs in (*HostClient).CloseConn. The ownership claim
		// below makes that ordering unlikely, but this runs in its own goroutine,
		// so an unrecovered panic takes the whole process down instead of ending
		// one stream (same reasoning as the idle-timeout timer path in
		// NewIdleTimeoutReader). Log the value so an unrelated panic leaves a trace.
		defer func() {
			if rec := recover(); rec != nil {
				if logger == nil {
					logger = getLogger()
				}
				logger.Debug("recovered panic in stream cancellation closeBodyStream: %v", rec)
			}
		}()
		abort := AttemptAbortFromContext(ctx)
		abortDone, abortStopped := abort.Done(), abort.Stopped()
		for {
			select {
			case <-abortDone:
				// The attempt missed its first-token deadline. The request itself is
				// still live (a fallback follows), so close only this attempt's body.
				if prev, _ := ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); prev {
					return
				}
				closeBodyStream(bodyStream, ErrStreamFirstTokenTimeout)
			case <-abortStopped:
				// The attempt produced output; keep watching ctx only.
				abortDone, abortStopped = nil, nil
				continue
			case <-ctx.Done():
				// Claim the close so only one owner (this goroutine, the idle-timeout
				// timer, or ReleaseStreamingResponse) drives it. The claim orders the
				// close against ReleaseStreamingResponse's drain; fasthttp itself is
				// idempotent here (clientStreamBody.CloseWithError is guarded by a
				// sync.Once), so a lost race is no longer destructive.
				if prev, _ := ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); prev {
					return
				}
				// Closing here interrupts a read that is still in flight. That is safe
				// only on a fasthttp carrying upstream commit fb3b29e ("wait for
				// streaming reads before releasing pooled resources", #2353), where
				// clientStreamBody interrupts the connection and then waits on its
				// readLock before returning the *requestStream and the connection's
				// *bufio.Reader to their pools.
				//
				// On fasthttp v1.71.0 through v1.73.0 this close pooled both objects
				// underneath an active reader, so a later request acquired an aliased
				// object and read another request's bytes. That is maximhq/bifrost#6143,
				// and TestStreamCloseUnderActiveReaderIsSafe is the guard: it fails
				// under -race on any fasthttp without that fix.
				closeBodyStream(bodyStream, ctx.Err())
			case <-done:
				// The streaming goroutine reached its defer chain and ctx is also
				// cancelled. Claim and close so ReleaseStreamingResponse does not drain
				// a body nobody wants, and so a half-read connection is closed rather
				// than returned to the idle pool.
				if ctx.Err() != nil {
					if prev, _ := ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); prev {
						return
					}
					closeBodyStream(bodyStream, ctx.Err())
				}
			}
			return
		}
	}()
	return func() {
		close(done)
		<-closed // Wait for the close to finish before ReleaseStreamingResponse runs.
	}
}

// DefaultStreamIdleTimeout is how long a stream read can block with zero data
// before bifrost considers the connection stalled and closes it. This protects
// against providers that stop sending data but keep the TCP connection open
// (e.g., Azure TPM throttling).
const DefaultStreamIdleTimeout = 120 * time.Second

// SetStreamIdleTimeoutIfEmpty sets the stream idle timeout on the context from
// the provider's network config, but only if no valid timeout is already present.
// This allows upstream layers (transport, headers) to set the timeout first,
// with the provider config acting as a fallback.
func SetStreamIdleTimeoutIfEmpty(ctx *schemas.BifrostContext, configSeconds int) {
	if existing, ok := ctx.Value(schemas.BifrostContextKeyStreamIdleTimeout).(time.Duration); ok && existing > 0 {
		return // already set from upstream (transport/header), respect it
	}
	if configSeconds > 0 {
		ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, time.Duration(configSeconds)*time.Second)
	}
}

// GetStreamIdleTimeout reads the per-chunk idle timeout from context,
// falling back to DefaultStreamIdleTimeout if not set.
func GetStreamIdleTimeout(ctx *schemas.BifrostContext) time.Duration {
	if timeout, ok := ctx.Value(schemas.BifrostContextKeyStreamIdleTimeout).(time.Duration); ok && timeout > 0 {
		return timeout
	}
	return DefaultStreamIdleTimeout
}

// streamCloserWithError is implemented by fasthttp's streaming body reader.
// Calling CloseWithError with a non-nil error closes the underlying TCP
// connection, interrupting any blocked Read.
type streamCloserWithError interface {
	CloseWithError(err error) error
}

// closeBodyStream closes bodyStream using whatever interface it supports:
// io.Closer for net/http responses, streamCloserWithError for fasthttp.
func closeBodyStream(bodyStream io.Reader, err error) {
	if closer, ok := bodyStream.(io.Closer); ok {
		closer.Close()
	} else if wce, ok := bodyStream.(streamCloserWithError); ok {
		wce.CloseWithError(err)
	}
}

// idleTimeoutReader wraps an io.Reader and closes the underlying body stream
// if a Read blocks beyond the configured timeout, unblocking that Read.
// The timer is disarmed while the consumer processes returned data.
type idleTimeoutReader struct {
	ctx        *schemas.BifrostContext
	reader     io.Reader
	bodyStream io.Reader
	timeout    time.Duration
	mu         sync.Mutex // serializes timer state and body closure with cleanup
	timer      *time.Timer
	deadline   time.Time
	reading    bool
	stopped    bool
	fired      atomic.Bool
}

// NewIdleTimeoutReader wraps reader with idle detection. Only time spent waiting
// in Read counts toward the timeout; processing between reads does not. A blocked
// Read exceeding timeout closes bodyStream to unblock it. Reads must be sequential.
// Supports both io.Closer and fasthttp's CloseWithError interface — the latter
// closes the underlying TCP connection when called with a non-nil error, which is
// required to interrupt a blocked Read on fasthttp streaming responses.
// When the timer fires, any subsequent error from Read is translated to
// ErrStreamIdleTimeout so callers do not need per-handler error checks.
// Returns the wrapped reader and a cleanup function that MUST be called (via defer)
// when streaming is complete, to stop the timer and prevent premature closure.
//
// ctx is used to set BifrostContextKeyConnectionClosed when the timer fires.
// This prevents ReleaseStreamingResponse from calling fasthttp.ReleaseResponse a
// second time after the idle-timeout callback already invoked closeFunc via
// CloseWithError — a double invocation that would call hc.ReleaseConn on a
// zeroed clientConn, placing a nil net.Conn into the HostClient pool and
// causing a nil-pointer panic in the next request's ParseNetConn call.
func NewIdleTimeoutReader(reader io.Reader, bodyStream io.Reader, timeout time.Duration, ctx *schemas.BifrostContext) (io.Reader, func()) {
	if timeout <= 0 {
		timeout = DefaultStreamIdleTimeout
	}
	// A body wrapped by DoHTTPRequest times its own reads; unwrap so the
	// per-chunk timing in Read below isn't counted twice.
	if tb, ok := reader.(*upstreamTimingBody); ok {
		reader = tb.inner
	}
	if tb, ok := bodyStream.(*upstreamTimingBody); ok {
		bodyStream = tb.inner
	}
	r := &idleTimeoutReader{
		ctx:        ctx,
		reader:     reader,
		bodyStream: bodyStream,
		timeout:    timeout,
	}
	return r, r.cleanup
}

func (r *idleTimeoutReader) startRead() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.connectionClosed() {
		return false
	}
	r.reading = true
	r.deadline = time.Now().Add(r.timeout)
	if r.timer == nil {
		r.timer = time.AfterFunc(r.timeout, r.onTimeout)
	} else {
		r.timer.Reset(r.timeout)
	}
	return true
}

func (r *idleTimeoutReader) finishRead() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reading = false
	r.timer.Stop()
}

func (r *idleTimeoutReader) onTimeout() {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Stop cannot retract a callback that is already queued. Ignore callbacks
	// between reads and callbacks from an earlier read whose timer was reset.
	if r.stopped || !r.reading || time.Now().Before(r.deadline) {
		return
	}
	r.stopped = true
	// Cancellation and response release share this atomic ownership claim.
	// Only the winner may close the body or classify the error as idle timeout.
	if r.ctx != nil {
		if prev, _ := r.ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); prev {
			return
		}
	}
	r.fired.Store(true)
	defer func() {
		if rec := recover(); rec != nil {
			getLogger().Debug("recovered panic in idle-timeout timer closeBodyStream: %v", rec)
		}
	}()
	// Hold mu through close: cleanup must wait for the callback to finish
	// touching the body before the caller can release/reuse the response.
	closeBodyStream(r.bodyStream, ErrStreamIdleTimeout)
}

func (r *idleTimeoutReader) cleanup() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (r *idleTimeoutReader) connectionClosed() bool {
	if r.ctx == nil {
		return false
	}
	closed, ok := r.ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool)
	return ok && closed
}

func (r *idleTimeoutReader) closedReadError() error {
	if r.fired.Load() {
		return ErrStreamIdleTimeout
	}
	return ErrStreamClosed
}

func (r *idleTimeoutReader) Read(p []byte) (n int, err error) {
	if !r.startRead() {
		return 0, r.closedReadError()
	}
	readStart := time.Now()
	defer func() {
		elapsed := time.Since(readStart)
		r.finishRead()
		if recovered := recover(); recovered != nil {
			if r.fired.Load() || r.connectionClosed() {
				n = 0
				err = r.closedReadError()
				return
			}
			panic(recovered)
		}
		if r.ctx != nil {
			schemas.AddUpstreamLatency(r.ctx, elapsed)
		}
		if err != nil && err != io.EOF && r.fired.Load() {
			err = ErrStreamIdleTimeout
		}
	}()

	return r.reader.Read(p)
}

// ErrStreamIdleTimeout is returned when no data is received within the configured
// stream_idle_timeout_in_seconds window.
var ErrStreamIdleTimeout = errors.New("stream idle timeout: no data received within configured window")

// errStreamParkedAfterFinish closes a body stream that ended on finish_reason while the
// upstream kept the connection open. Internal to ReleaseStreamingResponse; never surfaced.
var errStreamParkedAfterFinish = errors.New("stream ended on finish_reason with the connection still open")

// ErrStreamClosed is returned when a stream has already been closed by
// cancellation or cleanup before the next read starts.
var ErrStreamClosed = errors.New("stream closed")

// HandleStreamCancellation should be called when a streaming goroutine exits
// due to context cancellation. It ensures proper cleanup by:
// 1. Checking if StreamEndIndicator was already set (to avoid duplicate handling)
// 2. Setting StreamEndIndicator to true
// 3. Sending a cancellation error through PostHook chain
//
// This is critical for the logging plugin to update log status from "processing" to "error"
// when a client disconnects mid-stream.
func HandleStreamCancellation(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
	jsonBody []byte,
) {
	// Check if already handled (StreamEndIndicator already set)
	if indicator := ctx.GetAndSetValue(schemas.BifrostContextKeyStreamEndIndicator, true); indicator != nil {
		if set, ok := indicator.(bool); ok && set {
			return // Already handled
		}
	}
	// Create cancellation error
	cancelErr := &schemas.BifrostError{
		StatusCode: new(499), // Client Closed Request
		Error: &schemas.ErrorField{
			Message: "Request cancelled: client disconnected",
			Type:    schemas.Ptr(schemas.RequestCancelled),
		},
	}

	if ShouldCaptureRawRequestOnError(ctx, false) && len(jsonBody) > 0 {
		cancelErr.ExtraFields.RawRequest = compactRawJSON(jsonBody)
	}

	// Bill for tokens the provider already processed before the client
	// disconnected.
	attachBilledUsageFromContext(ctx, cancelErr)

	// Send through PostHook chain - this updates the log to "error" status
	ProcessAndSendBifrostError(ctx, postHookRunner, cancelErr, responseChan, logger, postHookSpanFinalizer)
}

// attachBilledUsageFromContext copies a streaming provider's in-place
// accumulated usage handle (BifrostContextKeyStreamAccumulatedUsage), if any,
// onto the error's BilledUsage so downstream post-hooks (governance billing,
// logging cost) can charge for tokens the provider already processed. It is
// called only where Bifrost ended the stream (a client cancellation, the request
// deadline, an idle timeout, a panic in the stream goroutine): the provider bills
// a turn its caller walked away from. A turn the provider failed itself (a 5xx,
// an exception frame, a truncated or dropped stream) is not billed by it, so
// those paths call attachStoredRunFromContext instead. No-op when nothing
// measurable was accumulated, so failures that consumed no tokens bill nothing.
func attachBilledUsageFromContext(ctx *schemas.BifrostContext, bifrostErr *schemas.BifrostError) {
	if ctx == nil || bifrostErr == nil {
		return
	}
	// A stored run the stream started goes on without it and is settled once, so nothing is billed here.
	if attachStoredRunFromContext(ctx, bifrostErr) {
		return
	}
	usage, ok := ctx.Value(schemas.BifrostContextKeyStreamAccumulatedUsage).(*schemas.BifrostLLMUsage)
	if !ok || usage == nil {
		return
	}
	if usage.PromptTokens == 0 &&
		usage.CompletionTokens == 0 &&
		usage.TotalTokens == 0 &&
		usage.PromptTokensDetails == nil &&
		usage.CompletionTokensDetails == nil &&
		usage.Cost == nil {
		return
	}
	// Snapshot the handle so the billed usage is fully decoupled from the
	// in-context accumulator, which may still be mutated by the provider
	// goroutine. A shallow copy leaves nested pointers aliased, so clone them too.
	usageCopy := *usage
	if usage.PromptTokensDetails != nil {
		promptDetailsCopy := *usage.PromptTokensDetails
		if usage.PromptTokensDetails.CachedWriteTokenDetails != nil {
			cachedWriteDetailsCopy := *usage.PromptTokensDetails.CachedWriteTokenDetails
			promptDetailsCopy.CachedWriteTokenDetails = &cachedWriteDetailsCopy
		}
		usageCopy.PromptTokensDetails = &promptDetailsCopy
	}
	if usage.CompletionTokensDetails != nil {
		completionDetailsCopy := *usage.CompletionTokensDetails
		usageCopy.CompletionTokensDetails = &completionDetailsCopy
	}
	if usage.Cost != nil {
		costCopy := *usage.Cost
		usageCopy.Cost = &costCopy
	}
	usageCopy.Iterations = slices.Clone(usage.Iterations)
	bifrostErr.ExtraFields.BilledUsage = &usageCopy
}

// attachStoredRunFromContext hands the stored run a background create started
// (BifrostContextKeyStreamProviderJob), if any, to the error that ends its stream.
// The run goes on without the stream and job accounting settles it once, whoever
// ended the stream, so every terminal error carries it. It reports whether a run
// was attached.
func attachStoredRunFromContext(ctx *schemas.BifrostContext, bifrostErr *schemas.BifrostError) bool {
	if ctx == nil || bifrostErr == nil {
		return false
	}
	job, ok := ctx.Value(schemas.BifrostContextKeyStreamProviderJob).(*schemas.BifrostPassthroughJob)
	if !ok || job == nil {
		return false
	}
	bifrostErr.ExtraFields.ProviderJob = job
	return true
}

// bifrostStoppedReading reports whether a stream read error means Bifrost stopped
// reading a healthy stream: it went silent past the idle timeout, or sent a line
// over the reader's size limit. The provider bills such a turn as one its caller
// walked away from.
func bifrostStoppedReading(err error) bool {
	return errors.Is(err, ErrStreamIdleTimeout) || errors.Is(err, bufio.ErrTooLong)
}

// HandleStreamTimeout should be called when a streaming goroutine exits
// due to context deadline exceeded. It ensures proper cleanup by:
// 1. Checking if StreamEndIndicator was already set (to avoid duplicate handling)
// 2. Setting StreamEndIndicator to true
// 3. Sending a timeout error through PostHook chain
//
// This is critical for the logging plugin to update log status from "processing" to "error"
// when a request times out mid-stream.
func HandleStreamTimeout(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
	jsonBody []byte,
) {
	// Check if already handled (StreamEndIndicator already set)
	if indicator := ctx.GetAndSetValue(schemas.BifrostContextKeyStreamEndIndicator, true); indicator != nil {
		if set, ok := indicator.(bool); ok && set {
			return // Already handled
		}
	}
	// Create timeout error
	timeoutErr := &schemas.BifrostError{
		StatusCode: schemas.Ptr(504), // Gateway Timeout
		Error: &schemas.ErrorField{
			Message: "Request timed out: deadline exceeded",
			Type:    schemas.Ptr(schemas.RequestTimedOut),
		},
	}

	if ShouldCaptureRawRequestOnError(ctx, false) && len(jsonBody) > 0 {
		timeoutErr.ExtraFields.RawRequest = compactRawJSON(jsonBody)
	}

	// Bill for tokens the provider already processed before the deadline.
	attachBilledUsageFromContext(ctx, timeoutErr)

	// Send through PostHook chain - this updates the log to "error" status
	ProcessAndSendBifrostError(ctx, postHookRunner, timeoutErr, responseChan, logger, postHookSpanFinalizer)
}

// ProcessAndSendNonSSEStreamError reports a 200 response that could not be read
// as SSE. Unlike ProcessAndSendError it preserves the evidence: the captured
// body sample travels on RawResponse when raw capture is enabled, and the
// provider Content-Type is named in the message. Without this the failure
// reached operators with no body and no raw response to look at.
func ProcessAndSendNonSSEStreamError(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	info *NonSSEStreamBody,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) {
	err := info.Err()
	// This is an upstream failure, not a Bifrost one: executeRequestWithRetries
	// peeks at the first stream chunk and halts before retry classification when
	// IsBifrostError is set, so leaving it false lets the 502 take the transient
	// retry path and lets a rate-limit envelope in the message rotate keys.
	bifrostError := &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     schemas.Ptr(fasthttp.StatusBadGateway),
		Error: &schemas.ErrorField{
			Message: err.Error(),
			Error:   err,
		},
	}
	if len(info.Sample) > 0 && ShouldCaptureRawResponseOnError(ctx, false) {
		bifrostError.ExtraFields.RawResponse = string(info.Sample)
	}
	// A body that never became SSE is the provider failing the turn and bills
	// nothing; a stream that stayed silent was ended by Bifrost and bills what was reported.
	if bifrostStoppedReading(err) {
		attachBilledUsageFromContext(ctx, bifrostError)
	} else {
		attachStoredRunFromContext(ctx, bifrostError)
	}
	ProcessAndSendBifrostError(ctx, postHookRunner, bifrostError, responseChan, logger, postHookSpanFinalizer)
}

// ProcessAndSendError handles post-hook processing and sends the error to the channel.
// This utility reduces code duplication across streaming implementations by encapsulating
// the common pattern of running post hooks, handling errors, and sending responses with
// proper context cancellation handling.
// BifrostErrorCarrier is implemented by stream-reader errors that already carry
// a fully classified *schemas.BifrostError (retryability, status code, upstream
// error type). ProcessAndSendError forwards such an error unchanged instead of
// wrapping it in a terminal "Error reading stream" error, so a reader plugged
// into a shared stream loop through SSEReaderFactory (e.g. the Bedrock
// InvokeModel event-stream reader) keeps the same retry semantics as a provider
// loop that calls ProcessAndSendBifrostError directly.
type BifrostErrorCarrier interface {
	error
	BifrostError() *schemas.BifrostError
}

func ProcessAndSendError(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	err error,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) {
	var carrier BifrostErrorCarrier
	if errors.As(err, &carrier) {
		if typed := carrier.BifrostError(); typed != nil {
			// A classified reader error (a Bedrock InvokeModel exception frame) is the
			// provider failing the turn, so the reported usage is not billed; usage
			// the error already carries is kept, and a stored run is handed over.
			if typed.ExtraFields.ProviderJob == nil {
				attachStoredRunFromContext(ctx, typed)
			}
			ProcessAndSendBifrostError(ctx, postHookRunner, typed, responseChan, logger, postHookSpanFinalizer)
			return
		}
	}
	// Send scanner error through channel
	bifrostError := &schemas.BifrostError{
		IsBifrostError: true,
		Error: &schemas.ErrorField{
			Message: fmt.Sprintf("Error reading stream: %v", err),
			Error:   err,
		},
	}
	// An idle timeout or a line over the reader's limit ends the stream like a cancel
	// does, so it bills the usage the provider already reported. Any other read error
	// (a dropped connection) is the provider failing the turn and bills nothing.
	if bifrostStoppedReading(err) {
		attachBilledUsageFromContext(ctx, bifrostError)
	} else {
		attachStoredRunFromContext(ctx, bifrostError)
	}
	// Completes the span as failed before CloseStream, whose safety net would end it OK.
	ProcessAndSendBifrostError(ctx, postHookRunner, bifrostError, responseChan, logger, postHookSpanFinalizer)
}

// SendStreamTruncatedError surfaces an upstream stream that ended without a
// terminal marker (no "data: [DONE]", no finish_reason / completion event) as a
// client-visible error instead of letting the caller synthesize a clean final
// chunk. A dying upstream typically closes the connection on a chunk boundary,
// which fasthttp reports as a plain io.EOF — indistinguishable at the transport
// layer from a properly terminated body — so truncation can only be detected
// semantically, by the absence of a terminal marker.
//
// The error is deliberately built as a retryable upstream connection failure
// (502, IsBifrostError=false): when nothing has been forwarded yet this becomes
// the stream's first chunk, so CheckFirstStreamChunkForError converts it into a
// synchronous error and executeRequestWithRetries can retry or fall back. An
// IsBifrostError=true error would break that retry loop instead (see #4496).
func SendStreamTruncatedError(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	responseChan chan *schemas.BifrostStreamChunk,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
	jsonBody []byte,
) {
	if logger != nil {
		logger.Warn("Stream ended without a terminal marker; treating as truncated upstream stream")
	}

	truncatedErr := NewBifrostUpstreamConnectionError(schemas.ErrProviderStreamTruncated, io.ErrUnexpectedEOF)

	if ShouldCaptureRawRequestOnError(ctx, false) && len(jsonBody) > 0 {
		truncatedErr.ExtraFields.RawRequest = compactRawJSON(jsonBody)
	}

	// The provider ended the turn early, so the usage it reported is not billed.
	attachStoredRunFromContext(ctx, truncatedErr)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	ProcessAndSendBifrostError(ctx, postHookRunner, truncatedErr, responseChan, logger, postHookSpanFinalizer)
}

// CreateBifrostTextCompletionChunkResponse creates a bifrost text completion chunk response.
func CreateBifrostTextCompletionChunkResponse(
	id string,
	usage *schemas.BifrostLLMUsage,
	finishReason *string,
	currentChunkIndex int,
	requestType schemas.RequestType,
	model string,
	created int,
) *schemas.BifrostTextCompletionResponse {
	response := &schemas.BifrostTextCompletionResponse{
		ID:      id,
		Model:   model,
		Created: created,
		Object:  "text_completion",
		Usage:   usage,
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason:                 finishReason,
				TextCompletionResponseChoice: &schemas.TextCompletionResponseChoice{}, // empty delta
			},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			ChunkIndex: currentChunkIndex + 1,
		},
	}
	return response
}

// CreateBifrostChatCompletionChunkResponse creates a bifrost chat completion chunk response.
func CreateBifrostChatCompletionChunkResponse(
	id string,
	usage *schemas.BifrostLLMUsage,
	finishReason *string,
	currentChunkIndex int,
	model string,
	created int,
) *schemas.BifrostChatResponse {
	response := &schemas.BifrostChatResponse{
		ID:      id,
		Model:   model,
		Created: created,
		Object:  "chat.completion.chunk",
		Usage:   usage,
		Choices: []schemas.BifrostResponseChoice{
			{
				FinishReason: finishReason,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{}, // empty delta
				},
			},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			ChunkIndex: currentChunkIndex + 1,
		},
	}
	return response
}

// HandleStreamControlSkip checks if the stream control should be skipped.
func HandleStreamControlSkip(bifrostErr *schemas.BifrostError) bool {
	if !isStreamControlSkip(bifrostErr) {
		return false
	}
	if bifrostErr.StreamControl.LogError != nil && *bifrostErr.StreamControl.LogError {
		getLogger().Warn("Error in stream: " + bifrostErr.Error.Message)
	}
	return true
}

// isStreamControlSkip reports whether a plugin asked for this chunk to be dropped from the stream.
func isStreamControlSkip(bifrostErr *schemas.BifrostError) bool {
	return bifrostErr != nil && bifrostErr.StreamControl != nil &&
		bifrostErr.StreamControl.SkipStream != nil && *bifrostErr.StreamControl.SkipStream
}

// GetProviderName extracts the provider name from custom provider configuration.
// If a custom provider key is specified, it returns that; otherwise, it returns the default provider.
// Note: CustomProviderKey is internally set by Bifrost and should always match the provider name.
func GetProviderName(defaultProvider schemas.ModelProvider, customConfig *schemas.CustomProviderConfig) schemas.ModelProvider {
	if customConfig != nil {
		if key := strings.TrimSpace(customConfig.CustomProviderKey); key != "" {
			return schemas.ModelProvider(key)
		}
	}
	return defaultProvider
}

// ProviderSendsDoneMarker returns true if the provider sends the [DONE] marker in streaming responses.
// Some OpenAI-compatible providers (like Cerebras) don't send [DONE] and instead end the stream
// after sending the finish_reason. This function helps determine the correct stream termination logic.
// A custom provider can opt into the same treatment via custom_provider_config.does_not_send_done_marker,
// which only ever ends the read loop earlier - it cannot make a provider wait for a marker it never sends.
func ProviderSendsDoneMarker(ctx *schemas.BifrostContext, providerName schemas.ModelProvider) bool {
	if ctx != nil {
		if doesNotSendDoneMarker, ok := ctx.Value(schemas.BifrostContextKeyDoesNotSendDoneMarker).(bool); ok && doesNotSendDoneMarker {
			return false
		}
	}
	switch providerName {
	case schemas.Cerebras, schemas.Perplexity:
		// Cerebras and Perplexity don't send [DONE] marker, ends stream after finish_reason.
		// Bedrock Mantle (the bedrock_mantle provider and the legacy Mantle route under the
		// bedrock key) does send [DONE]. With include_usage it sends the usage-only chunk after
		// the finish_reason chunk, so breaking on finish_reason drops usage and cost (#7065).
		return false
	default:
		// Default to expecting [DONE] marker for safety
		return true
	}
}

// WaitForStreamUsage reports whether custom_provider_config.wait_for_usage is set.
// It only has meaning alongside a provider that ends on finish_reason (see
// ProviderSendsDoneMarker): the read loop then keeps reading past finish_reason so the
// trailing usage-only chunk - which Bifrost always asks for via stream_options.include_usage -
// is collected instead of dropped (#7143). Termination is still bounded: the usage chunk,
// two post-finish heartbeat comments, EOF, or network_config.stream_idle_timeout_in_seconds.
func WaitForStreamUsage(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	waitForUsage, ok := ctx.Value(schemas.BifrostContextKeyWaitForUsage).(bool)
	return ok && waitForUsage
}

func ProviderIsResponsesAPINative(providerName schemas.ModelProvider) bool {
	switch providerName {
	case schemas.OpenAI, schemas.OpenRouter, schemas.Azure:
		return true
	default:
		return false
	}
}

// ReleaseStreamingResponse releases a streaming response by draining the body stream and releasing the response.
func ReleaseStreamingResponse(ctx *schemas.BifrostContext, resp *fasthttp.Response) {
	if resp == nil {
		return
	}
	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		fasthttp.ReleaseResponse(resp)
		return
	}
	// Atomically claim the close. If a cancel/timeout owner already closed the
	// stream, skip drain + ReleaseResponse: fasthttp.ReleaseResponse would
	// re-Close and double-release the pooled requestStream/conn (poisoning
	// another request, or nil-derefing the TCP conn). Leaking to GC is the
	// intentional trade-off, so keep the defer below this check. GetAndSetValue
	// is a single locked compare-and-swap, closing the race the previous
	// Value-only check left open against a concurrent timer/cancellation close.
	if prev, _ := ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); prev {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			getLogger().Debug("stream already closed before drain in ReleaseStreamingResponse: %v\n", r)
		}
	}()
	// Cancelled or timed out: abandon the connection instead of draining it.
	// Draining here would read the rest of an upstream response nobody wants,
	// holding the connection for the remainder of the stream. Closing with a
	// non-nil error makes fasthttp's callback take CloseConn rather than
	// ReleaseConn (client.go:3176), so a half-read connection is never returned
	// to the idle pool. The response itself is left to GC for the same reason as
	// the early return above: fasthttp.ReleaseResponse would Reset and fire the
	// close callback a second time.
	if ctx.Err() != nil {
		closeBodyStream(bodyStream, ctx.Err())
		return
	}
	// Drain any remaining data from the body stream before releasing.
	// This prevents "whitespace in header" errors when the connection is reused
	// (see: https://github.com/valyala/fasthttp/issues/1743).
	//
	// Skipped when the reader already consumed the body to EOF: there is nothing
	// left to drain, and on a keep-alive connection io.Copy blocks in
	// parseChunkSize waiting for a chunk the upstream will never send, which
	// deadlocks this deferred cleanup and stops the stream channel from closing.
	if exhausted, _ := ctx.Value(schemas.BifrostContextKeyStreamBodyExhausted).(bool); !exhausted {
		// An upstream declared via custom_provider_config.does_not_send_done_marker ends on
		// finish_reason and may then park the connection, heartbeating instead of closing.
		// Draining that blocks here forever, so abandon the connection: closing with a
		// non-nil error takes fasthttp's CloseConn path and keeps the half-read stream
		// out of the idle pool. The response is left to GC as in the branches above.
		// The same applies when the read loop itself stopped on a post-finish heartbeat.
		parked, _ := ctx.Value(schemas.BifrostContextKeyStreamParkedAfterFinish).(bool)
		doesNotSendDoneMarker, _ := ctx.Value(schemas.BifrostContextKeyDoesNotSendDoneMarker).(bool)
		if parked || doesNotSendDoneMarker {
			closeBodyStream(bodyStream, errStreamParkedAfterFinish)
			return
		}
		// Synchronous before CloseStream by design: on well-behaved upstreams 0\r\n\r\n
		// drains immediately so the socket is back in HostClient's pool before the
		// caller starts its next sequential stream, and before the caller's deferred
		// ctx cancel runs on EOS. An upstream that sends [DONE]/message_stop without
		// closing its chunked body pays at most min(250ms, stream_idle_timeout) here
		// before the socket is closed and discarded.
		drainTimeout := defaultStreamDrainTimeout
		if idleTimeout := GetStreamIdleTimeout(ctx); idleTimeout > 0 && idleTimeout < drainTimeout {
			drainTimeout = idleTimeout
		}
		var stdCtx context.Context = context.Background()
		if ctx != nil {
			stdCtx = ctx
		}
		abandoned, err := drainStreamingBody(stdCtx, drainTimeout, bodyStream)
		if err != nil {
			getLogger().Debug("failed to drain streaming response body before release (discarding connection): %v", err)
		}
		if abandoned {
			return
		}
	}
	// Close the body-stream wrapper exactly once HERE and detach it from resp
	// (CloseBodyStream sets resp.bodyStream = nil). fasthttp's streaming close
	// callback releases the pooled *bufio.Reader and *requestStream with NO
	// idempotency guard (client.go: hc.ReleaseReader(br) + releaseRequestStream
	// are bare sync.Pool.Put). Without detaching, the fasthttp.ReleaseResponse
	// below runs Reset -> closeBodyStream and fires that callback a SECOND time,
	// double-Putting the reader; two later requests then acquire and Reset the
	// same *bufio.Reader and race on it, producing the
	// "slice bounds out of range [:N] with capacity 4096" panic in
	// mustPeekBuffered. Detaching makes ReleaseResponse's Reset a no-op
	// (closeBodyStream short-circuits on nil). The CAS above already serializes
	// this against the cancellation / idle-timeout closers.
	resp.CloseBodyStream()
	fasthttp.ReleaseResponse(resp)
}

// GetBifrostResponseForStreamResponse converts the provided responses to a bifrost response.
func GetBifrostResponseForStreamResponse(
	textCompletionResponse *schemas.BifrostTextCompletionResponse,
	chatResponse *schemas.BifrostChatResponse,
	responsesStreamResponse *schemas.BifrostResponsesStreamResponse,
	speechStreamResponse *schemas.BifrostSpeechStreamResponse,
	transcriptionStreamResponse *schemas.BifrostTranscriptionStreamResponse,
	imageGenerationStreamResponse *schemas.BifrostImageGenerationStreamResponse,
) *schemas.BifrostResponse {
	// TODO add bifrost response pooling here
	bifrostResponse := &schemas.BifrostResponse{}

	switch {
	case textCompletionResponse != nil:
		bifrostResponse.TextCompletionResponse = textCompletionResponse
		return bifrostResponse
	case chatResponse != nil:
		bifrostResponse.ChatResponse = chatResponse
		return bifrostResponse
	case responsesStreamResponse != nil:
		bifrostResponse.ResponsesStreamResponse = responsesStreamResponse
		return bifrostResponse
	case speechStreamResponse != nil:
		bifrostResponse.SpeechStreamResponse = speechStreamResponse
		return bifrostResponse
	case transcriptionStreamResponse != nil:
		bifrostResponse.TranscriptionStreamResponse = transcriptionStreamResponse
		return bifrostResponse
	case imageGenerationStreamResponse != nil:
		bifrostResponse.ImageGenerationStreamResponse = imageGenerationStreamResponse
		return bifrostResponse
	}
	return nil
}

// aggregateListModelsResponses merges multiple BifrostListModelsResponse objects into a single response.
// It concatenates all model arrays, deduplicates based on model ID, sums up latencies across all responses,
// and concatenates raw responses into an array.
// When duplicate IDs are found, the first occurrence is kept to maintain the original ordering.
func aggregateListModelsResponses(responses []*schemas.BifrostListModelsResponse) *schemas.BifrostListModelsResponse {
	if len(responses) == 0 {
		return &schemas.BifrostListModelsResponse{
			Data: []schemas.Model{},
		}
	}

	// Always apply deduplication, even for single responses

	// Use a map to track unique model IDs for efficient deduplication
	seenIDs := make(map[string]struct{})
	aggregated := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0),
	}

	// Aggregate all models with deduplication, and collect raw responses
	var rawResponses []interface{}

	for _, response := range responses {
		if response == nil {
			continue
		}

		// Add models, skipping duplicates based on ID
		for _, model := range response.Data {
			if _, exists := seenIDs[model.ID]; !exists {
				seenIDs[model.ID] = struct{}{}
				aggregated.Data = append(aggregated.Data, model)
			}
		}

		// Collect raw response if present
		if response.ExtraFields.RawResponse != nil {
			rawResponses = append(rawResponses, response.ExtraFields.RawResponse)
		}
	}

	// Sort models alphabetically by ID
	sort.Slice(aggregated.Data, func(i, j int) bool {
		return aggregated.Data[i].ID < aggregated.Data[j].ID
	})

	if len(rawResponses) > 0 {
		aggregated.ExtraFields.RawResponse = rawResponses
	}

	return aggregated
}

// extractSuccessfulListModelsResponses extracts successful responses from a results channel
// and tracks per-key status information. This utility reduces code duplication across providers
// for handling multi-key ListModels requests.
func extractSuccessfulListModelsResponses(results chan schemas.ListModelsByKeyResult, provider schemas.ModelProvider) ([]*schemas.BifrostListModelsResponse, []schemas.KeyStatus, *schemas.BifrostError) {
	var successfulResponses []*schemas.BifrostListModelsResponse
	var keyStatuses []schemas.KeyStatus
	var lastError *schemas.BifrostError

	for result := range results {
		if result.Err != nil {
			errMsg := "unknown error"
			if errorField := result.Err.Error; errorField != nil {
				if errorField.Message != "" {
					errMsg = errorField.Message
				} else if errorField.Error != nil {
					errMsg = errorField.Error.Error()
				}
			}
			getLogger().Warn(fmt.Sprintf("failed to list models with key %s: %s", result.KeyID, errMsg))
			keyStatuses = append(keyStatuses, schemas.KeyStatus{
				KeyID:    result.KeyID,
				Provider: provider,
				Status:   schemas.KeyStatusListModelsFailed,
				Error:    result.Err,
			})
			lastError = result.Err
			continue
		}

		keyStatuses = append(keyStatuses, schemas.KeyStatus{
			KeyID:    result.KeyID,
			Provider: provider,
			Status:   schemas.KeyStatusSuccess,
		})
		successfulResponses = append(successfulResponses, result.Response)
	}

	if len(successfulResponses) == 0 {
		if lastError != nil {
			return nil, keyStatuses, lastError
		}
		return nil, keyStatuses, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "all keys failed to list models",
			},
		}
	}

	return successfulResponses, keyStatuses, nil
}

// HandleKeylessListModelsRequest wraps a list models request for keyless providers
// and automatically populates the KeyStatuses field with provider-level status tracking.
// This centralizes the status tracking logic for keyless providers.
func HandleKeylessListModelsRequest(
	provider schemas.ModelProvider,
	listFunc func() (*schemas.BifrostListModelsResponse, *schemas.BifrostError),
) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	resp, bifrostErr := listFunc()

	keyStatus := schemas.KeyStatus{
		KeyID:    "", // Empty for keyless providers
		Provider: provider,
	}

	// If request failed, attach status to error
	if bifrostErr != nil {
		keyStatus.Status = schemas.KeyStatusListModelsFailed
		keyStatus.Error = bifrostErr
		bifrostErr.ExtraFields.KeyStatuses = []schemas.KeyStatus{keyStatus}
		return nil, bifrostErr
	}

	// Success case
	if resp != nil {
		keyStatus.Status = schemas.KeyStatusSuccess
		resp.KeyStatuses = []schemas.KeyStatus{keyStatus}
		return resp, nil
	}

	return resp, bifrostErr
}

// HandleMultipleListModelsRequests handles multiple list models requests concurrently for different keys.
// It launches concurrent requests for all keys and waits for all goroutines to complete.
// It returns the aggregated response with per-key status information or an error if the request fails.
func HandleMultipleListModelsRequests(
	ctx *schemas.BifrostContext,
	keys []schemas.Key,
	request *schemas.BifrostListModelsRequest,
	listModelsByKey func(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError),
) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	startTime := time.Now()

	results := make(chan schemas.ListModelsByKeyResult, len(keys))
	var wg sync.WaitGroup

	// Launch concurrent requests for all keys
	for _, key := range keys {
		wg.Add(1)
		go func(k schemas.Key) {
			defer wg.Done()
			// Should never panic, but if it does, we need to handle it gracefully
			defer func() {
				if r := recover(); r != nil {
					getLogger().Error("panic in listModelsByKey for key %s (%s): %v", k.Name, k.ID, r)
					results <- schemas.ListModelsByKeyResult{
						Err: &schemas.BifrostError{
							IsBifrostError: true,
							Error: &schemas.ErrorField{
								Message: "internal error while listing models for key",
							},
						},
						KeyID: k.ID,
					}
				}
			}()
			resp, bifrostErr := listModelsByKey(ctx, k, request)
			results <- schemas.ListModelsByKeyResult{Response: resp, Err: bifrostErr, KeyID: k.ID}
		}(key)
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(results)

	successfulResponses, keyStatuses, err := extractSuccessfulListModelsResponses(results, request.Provider)
	if err != nil {
		// Attach key statuses to error's ExtraFields
		err.ExtraFields.KeyStatuses = keyStatuses
		return nil, err
	}

	// Aggregate all successful responses
	response := aggregateListModelsResponses(successfulResponses)
	response = response.ApplyPagination(request.PageSize, request.PageToken)

	// Attach key statuses to response
	response.KeyStatuses = keyStatuses

	// Set ExtraFields
	latency := time.Since(startTime)
	response.ExtraFields.Latency = latency.Milliseconds()

	return response, nil
}

// GetReasoningEffortFromBudgetTokens maps a reasoning token budget to OpenAI reasoning effort.
// Valid values: none, low, medium, high
func GetReasoningEffortFromBudgetTokens(
	budgetTokens int,
	minBudgetTokens int,
	maxTokens int,
) string {
	if budgetTokens <= 0 {
		return "none"
	}

	// Defensive defaults
	if maxTokens <= 0 {
		return "medium"
	}

	// Normalize budget
	if budgetTokens < minBudgetTokens {
		budgetTokens = minBudgetTokens
	}
	if budgetTokens > maxTokens {
		budgetTokens = maxTokens
	}

	// Avoid division by zero
	if maxTokens <= minBudgetTokens {
		return "high"
	}

	ratio := float64(budgetTokens-minBudgetTokens) / float64(maxTokens-minBudgetTokens)

	switch {
	case ratio <= 0.25:
		return "low"
	case ratio <= 0.60:
		return "medium"
	default:
		return "high"
	}
}

// GetBudgetTokensFromReasoningEffort converts reasoning effort into a reasoning token budget.
// effort ∈ {"none", "minimal", "low", "medium", "high", "xhigh", "max"}
func GetBudgetTokensFromReasoningEffort(
	effort string,
	minBudgetTokens int,
	maxTokens int,
) (int, error) {
	if effort == "none" {
		return 0, nil
	}

	if minBudgetTokens > maxTokens {
		return 0, fmt.Errorf("max_tokens must be greater than %d for reasoning", minBudgetTokens)
	}

	// Defensive defaults
	if maxTokens <= minBudgetTokens {
		return minBudgetTokens, nil
	}

	var ratio float64

	switch effort {
	case "minimal":
		ratio = 0.025
	case "low":
		ratio = 0.15
	case "medium":
		ratio = 0.425
	case "high":
		ratio = 0.80
	case "xhigh":
		ratio = 0.92
	case "max":
		ratio = 1.0
	default:
		// Unknown effort → safe default
		ratio = 0.425
	}

	budget := minBudgetTokens + int(ratio*float64(maxTokens-minBudgetTokens))

	// Both Anthropic and Bedrock require budget_tokens < max_tokens (strict).
	if budget >= maxTokens {
		budget = maxTokens - 1
	}

	return budget, nil
}

// completeDeferredSpan completes the deferred LLM span for streaming requests.
// This is called when the final chunk is processed (when StreamEndIndicator is true).
// It retrieves the deferred span handle from TraceStore using the trace ID from context,
// populates response attributes from accumulated chunks, and ends the span.
func completeDeferredSpan(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError, postHookSpanFinalizer func(context.Context)) {
	if ctx == nil {
		return
	}
	// A provider-injected tool loop chains several upstream streams into one client
	// stream. While another turn will follow, this stream's end is not the request's,
	// so the request's single LLM span stays open for the final turn to complete.
	if pending, _ := ctx.Value(schemas.BifrostContextKeyStreamTurnPending).(bool); pending {
		return
	}

	// Get the trace ID from context (this IS available in the provider's goroutine)
	traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if !ok || traceID == "" {
		return
	}

	// Get the tracer from context
	tracerVal := ctx.Value(schemas.BifrostContextKeyTracer)
	if tracerVal == nil {
		return
	}
	tracer, ok := tracerVal.(schemas.Tracer)
	if !ok || tracer == nil {
		return
	}

	// Stamp now the stream has drained; the handler returned long ago. Before the
	// guard below so it still runs when there is no deferred span.
	ctx.StampUpstreamLatency()
	ctx.StampStreamOverhead()

	// Get the deferred span handle from TraceStore using trace ID
	handle := tracer.GetDeferredSpanHandle(traceID)
	if handle == nil {
		return
	}

	// Set total latency from the final chunk
	if result != nil {
		extraFields := result.GetExtraFields()
		if extraFields.Latency > 0 {
			tracer.SetAttribute(handle, "gen_ai.response.total_latency_ms", extraFields.Latency)
		}
	}

	// Get accumulated response with full data (content, tool calls, reasoning, etc.)
	// This builds a complete BifrostResponse from all the streaming chunks
	accumulatedResp, ttftNs, chunkCount := tracer.GetAccumulatedChunks(traceID)

	// Set TTFT and chunk count attributes regardless of accumulated response availability
	// (GetAccumulatedChunks may return nil response while still providing valid metrics)
	if ttftNs > 0 {
		tracer.SetAttribute(handle, schemas.AttrTimeToFirstChunk, float64(ttftNs)/1e9) // spec: seconds
	}
	if chunkCount > 0 {
		tracer.SetAttribute(handle, schemas.AttrTotalChunks, chunkCount)
	}

	if accumulatedResp != nil {
		// Use accumulated response for attributes (includes full content, tool calls, etc.)
		tracer.PopulateLLMResponseAttributes(ctx, handle, accumulatedResp, err)
	} else if result != nil {
		// Fall back to final chunk if no accumulated data (shouldn't happen normally)
		tracer.PopulateLLMResponseAttributes(ctx, handle, result, err)
	} else if err != nil {
		// Stream failed before the first chunk — still stamp error attributes.
		tracer.PopulateLLMResponseAttributes(ctx, handle, nil, err)
	}

	// End the per-plugin post-hook spans (opened under this span) before the span itself.
	if postHookSpanFinalizer != nil {
		postHookSpanFinalizer(ctx)
	}

	// Error attributes are stamped by PopulateLLMResponseAttributes above.
	if err != nil {
		tracer.EndSpan(handle, schemas.SpanStatusError, "streaming request failed")
	} else {
		tracer.EndSpan(handle, schemas.SpanStatusOk, "")
	}

	// Clear the deferred span from TraceStore
	tracer.ClearDeferredSpan(traceID)
}

// ModelMatchesDenylist reports whether any of the candidate model IDs matches
// an entry in denylist, using both exact and base-model (SameBaseModel) matching.
// Empty candidates are skipped. Returns false immediately if denylist is empty.
func ModelMatchesDenylist(denylist []string, candidates ...string) bool {
	if len(denylist) == 0 {
		return false
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if slices.Contains(denylist, c) {
			return true
		}
		for _, d := range denylist {
			if schemas.SameBaseModel(d, c) {
				return true
			}
		}
	}
	return false
}

// jsonSchemaPatternKey is the JSON Schema keyword whose value is a regex.
const jsonSchemaPatternKey = "pattern"

// NormalizeRegexNULEscape rewrites the `\0` NUL escape to `\x00`.
//
// The two denote the same character in every engine that accepts both, but some
// model backends reject the `\0` spelling when they validate tool schemas, and
// they fail the whole request rather than reporting a bad pattern. They also fail
// differently: DeepSeek answers 400 `"^[^\0]*$" is not a "regex"`, while
// moonshotai.kimi-k3 on Bedrock answers 200 with an empty event stream and says
// nothing at all. This is those validators' behaviour, not a regex-engine rule:
// Go's own regexp accepts `\0` as a one-digit octal escape, and OpenAI, Anthropic
// and Gemini accept it unchanged. `\x00` is accepted by every backend tested, so
// the rewrite is lossless; which models receive it is decided by the caller (see
// toolSchemaPolicy in core), not here.
//
// Only a `\0` that is not the start of a legacy octal escape is rewritten, so
// `\012` is left alone, and escape pairs are consumed two at a time so the `0` in
// `\\0` (a literal backslash then a zero) is never mistaken for a NUL.
func NormalizeRegexNULEscape(pattern string) string {
	if !strings.Contains(pattern, `\0`) {
		return pattern
	}
	var b strings.Builder
	b.Grow(len(pattern) + 8)
	for i := 0; i < len(pattern); {
		if pattern[i] != '\\' || i+1 >= len(pattern) {
			b.WriteByte(pattern[i])
			i++
			continue
		}
		// Only 0-7 are octal digits: `\012` is a legacy octal escape and stays,
		// but `\08` is a NUL escape followed by a literal 8 and must be rewritten.
		if pattern[i+1] == '0' && (i+2 >= len(pattern) || pattern[i+2] < '0' || pattern[i+2] > '7') {
			b.WriteString(`\x00`)
		} else {
			b.WriteByte(pattern[i])
			b.WriteByte(pattern[i+1])
		}
		i += 2
	}
	return b.String()
}

// jsonSchemaFormatKey is the JSON Schema keyword naming a value's format.
const jsonSchemaFormatKey = "format"

// ToolSchemaPolicy is the tool-schema subset a model's validator accepts. The zero
// value accepts everything, and callers skip the walk for it.
type ToolSchemaPolicy struct {
	NormalizeNULEscape bool     // rewrite `\0` to `\x00` in patterns
	StripLookaround    bool     // remove lookaround assertions from patterns
	DropPattern        bool     // remove the pattern keyword outright
	StringFormats      []string // formats a non-numeric schema may keep; nil keeps every format
}

// IsZero reports whether the policy leaves every schema untouched.
func (p ToolSchemaPolicy) IsZero() bool {
	return !p.NormalizeNULEscape && !p.StripLookaround && !p.DropPattern && p.StringFormats == nil
}

// rewritePattern applies the policy's regex rewrites, returning pattern unchanged
// when none applies.
func (p ToolSchemaPolicy) rewritePattern(pattern string) string {
	if p.NormalizeNULEscape {
		pattern = NormalizeRegexNULEscape(pattern)
	}
	if p.StripLookaround {
		pattern = StripRegexLookaround(pattern)
	}
	return pattern
}

// dropsFormat reports whether a schema of type typ must lose its format. Formats on
// numeric types pass every validator tested, so only string and untyped schemas are
// filtered.
func (p ToolSchemaPolicy) dropsFormat(format string, typ any) bool {
	return p.StringFormats != nil && !slices.Contains(p.StringFormats, format) && !isNumericSchemaType(typ)
}

// isNumericSchemaType reports whether a JSON Schema `type` admits only numbers,
// optionally alongside null.
func isNumericSchemaType(typ any) bool {
	switch t := typ.(type) {
	case string:
		return t == "integer" || t == "number"
	case []any:
		numeric := false
		for _, v := range t {
			switch v {
			case "null":
			case "integer", "number":
				numeric = true
			default:
				return false
			}
		}
		return numeric
	}
	return false
}

// normalizeSchemaEntry normalizes one member of a schema object. names marks a map
// keyed by property or definition names rather than keywords, and typ is the
// enclosing schema's `type`. remove reports that the member must be deleted.
func normalizeSchemaEntry(key string, value, typ any, p ToolSchemaPolicy, names bool) (normalized any, changed, remove bool) {
	if !names {
		switch key {
		case jsonSchemaPatternKey:
			if pattern, ok := value.(string); ok {
				if p.DropPattern {
					return value, false, true
				}
				if rewritten := p.rewritePattern(pattern); rewritten != pattern {
					return rewritten, true, false
				}
				return value, false, false
			}
		case jsonSchemaFormatKey:
			if format, ok := value.(string); ok {
				return value, false, p.dropsFormat(format, typ)
			}
		case "enum", "const", "default", "examples":
			// Instance data, not schema: a "format" key inside is the caller's value.
			return value, false, false
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			normalized, changed = normalizeSchemaValue(value, p, true)
			return normalized, changed, false
		}
	}
	normalized, changed = normalizeSchemaValue(value, p, false)
	return normalized, changed, false
}

// normalizeSchemaValue normalizes any nested JSON Schema value. It returns the
// input untouched, and reports false, when nothing changed -- the common case,
// which must not allocate, so no-change paths hand back value itself: re-boxing a
// slice into any would allocate.
func normalizeSchemaValue(value any, p ToolSchemaPolicy, names bool) (any, bool) {
	switch typed := value.(type) {
	case *schemas.OrderedMap:
		return normalizeSchemaMap(typed, p, names)
	case map[string]any:
		// Nested schemas built in code arrive as plain maps (BuildDecisionSchema
		// stores each question's schema this way inside an OrderedMap), so they
		// need the same handling. Copy-on-write like the other cases: the map is
		// duplicated only when a value changes.
		var typ any
		if !names {
			typ = typed["type"]
		}
		var updated map[string]any
		for key, nested := range typed {
			normalized, changed, remove := normalizeSchemaEntry(key, nested, typ, p, names)
			if !changed && !remove {
				continue
			}
			if updated == nil {
				updated = make(map[string]any, len(typed))
				for k, v := range typed {
					updated[k] = v
				}
			}
			if remove {
				delete(updated, key)
			} else {
				updated[key] = normalized
			}
		}
		if updated == nil {
			return value, false
		}
		return updated, true
	case []any:
		var updated []any
		for i := range typed {
			normalized, changed := normalizeSchemaValue(typed[i], p, false)
			if !changed {
				continue
			}
			if updated == nil {
				updated = make([]any, len(typed))
				copy(updated, typed)
			}
			updated[i] = normalized
		}
		if updated == nil {
			return value, false
		}
		return updated, true
	}
	return value, false
}

// normalizeSchemaMap walks one schema object. OrderedMap.Clone is shallow, so a
// clone is taken only when this level actually changes and untouched subtrees stay
// shared with the caller's schema. Set and Delete leave the remaining key order
// alone, which the prompt cache depends on.
func normalizeSchemaMap(schema *schemas.OrderedMap, p ToolSchemaPolicy, names bool) (*schemas.OrderedMap, bool) {
	if schema == nil || schema.Len() == 0 {
		return schema, false
	}
	var typ any
	if !names {
		typ, _ = schema.Get("type")
	}
	// Range, not Keys: Keys copies the key slice on every visit, and an unchanged
	// schema must not allocate. Edits go to the clone, never the map being ranged.
	var updated *schemas.OrderedMap
	schema.Range(func(key string, value any) bool {
		normalized, changed, remove := normalizeSchemaEntry(key, value, typ, p, names)
		if !changed && !remove {
			return true
		}
		if updated == nil {
			updated = schema.Clone()
		}
		if remove {
			updated.Delete(key)
		} else {
			updated.Set(key, normalized)
		}
		return true
	})
	if updated == nil {
		return schema, false
	}
	return updated, true
}

// ApplyToolSchemaPolicy applies p to a tool parameter schema, copy-on-write: a schema
// with nothing to change is returned as-is and allocates nothing.
func ApplyToolSchemaPolicy(params *schemas.ToolFunctionParameters, p ToolSchemaPolicy) (*schemas.ToolFunctionParameters, bool) {
	if params == nil {
		return params, false
	}

	// The struct is copied on the first change only, so an unchanged schema does not
	// allocate. Struct assignment carries the unexported keyOrder and
	// explicitEmptyObject fields across, so a rewritten schema still serializes in
	// the client's key order and an explicit `{}` stays `{}`.
	var updated *schemas.ToolFunctionParameters
	edit := func() *schemas.ToolFunctionParameters {
		if updated == nil {
			cp := *params
			updated = &cp
		}
		return updated
	}

	if params.Pattern != nil {
		if p.DropPattern {
			edit().Pattern = nil
		} else if rewritten := p.rewritePattern(*params.Pattern); rewritten != *params.Pattern {
			edit().Pattern = &rewritten
		}
	}
	if params.Format != nil && p.dropsFormat(*params.Format, params.Type) {
		edit().Format = nil
	}

	for _, field := range []struct {
		value  *schemas.OrderedMap
		names  bool
		assign func(*schemas.ToolFunctionParameters, *schemas.OrderedMap)
	}{
		{params.Properties, true, func(d *schemas.ToolFunctionParameters, m *schemas.OrderedMap) { d.Properties = m }},
		{params.Items, false, func(d *schemas.ToolFunctionParameters, m *schemas.OrderedMap) { d.Items = m }},
		{params.Defs, true, func(d *schemas.ToolFunctionParameters, m *schemas.OrderedMap) { d.Defs = m }},
		{params.Definitions, true, func(d *schemas.ToolFunctionParameters, m *schemas.OrderedMap) { d.Definitions = m }},
	} {
		if normalized, fieldChanged := normalizeSchemaMap(field.value, p, field.names); fieldChanged {
			field.assign(edit(), normalized)
		}
	}

	// additionalProperties is a schema in its own right, not just a boolean, so a
	// pattern under it must be rewritten too. The struct is copied only when its
	// map changes; the boolean variant is carried through untouched.
	if additional := params.AdditionalProperties; additional != nil && additional.AdditionalPropertiesMap != nil {
		if normalized, fieldChanged := normalizeSchemaMap(additional.AdditionalPropertiesMap, p, false); fieldChanged {
			additionalCopy := *additional
			additionalCopy.AdditionalPropertiesMap = normalized
			edit().AdditionalProperties = &additionalCopy
		}
	}

	for _, composition := range []struct {
		value  []schemas.OrderedMap
		assign func(*schemas.ToolFunctionParameters, []schemas.OrderedMap)
	}{
		{params.AnyOf, func(d *schemas.ToolFunctionParameters, s []schemas.OrderedMap) { d.AnyOf = s }},
		{params.OneOf, func(d *schemas.ToolFunctionParameters, s []schemas.OrderedMap) { d.OneOf = s }},
		{params.AllOf, func(d *schemas.ToolFunctionParameters, s []schemas.OrderedMap) { d.AllOf = s }},
	} {
		var rewritten []schemas.OrderedMap
		for i := range composition.value {
			normalized, elementChanged := normalizeSchemaMap(&composition.value[i], p, false)
			if !elementChanged {
				continue
			}
			if rewritten == nil {
				rewritten = make([]schemas.OrderedMap, len(composition.value))
				copy(rewritten, composition.value)
			}
			rewritten[i] = *normalized
		}
		if rewritten != nil {
			composition.assign(edit(), rewritten)
		}
	}

	if updated == nil {
		return params, false
	}
	return updated, true
}

// ApplyResponsesToolSchemaPolicy applies p to every Responses tool's parameter
// schema, including the members of namespace tools, copy-on-write. Tools with
// nothing to change are shared with the caller's slice rather than copied, and
// ResponsesToolFunction and ResponsesToolNamespace are embedded by pointer, so a
// changed one is replaced rather than written through.
func ApplyResponsesToolSchemaPolicy(tools []schemas.ResponsesTool, p ToolSchemaPolicy) ([]schemas.ResponsesTool, bool) {
	var updated []schemas.ResponsesTool
	for i := range tools {
		function, namespace := tools[i].ResponsesToolFunction, tools[i].ResponsesToolNamespace
		changed := false
		if function != nil && function.Parameters != nil {
			if normalized, ok := ApplyToolSchemaPolicy(function.Parameters, p); ok {
				cp := *function
				cp.Parameters = normalized
				function, changed = &cp, true
			}
		}
		if namespace != nil {
			if members, ok := ApplyResponsesToolSchemaPolicy(namespace.Tools, p); ok {
				cp := *namespace
				cp.Tools = members
				namespace, changed = &cp, true
			}
		}
		if !changed {
			continue
		}
		if updated == nil {
			updated = make([]schemas.ResponsesTool, len(tools))
			copy(updated, tools)
		}
		updated[i].ResponsesToolFunction, updated[i].ResponsesToolNamespace = function, namespace
	}
	if updated == nil {
		return tools, false
	}
	return updated, true
}

// ApplyChatToolSchemaPolicy is the Chat Completions parallel of
// ApplyResponsesToolSchemaPolicy, with the same copy-on-write guarantee.
func ApplyChatToolSchemaPolicy(tools []schemas.ChatTool, p ToolSchemaPolicy) ([]schemas.ChatTool, bool) {
	var updated []schemas.ChatTool
	for i := range tools {
		if tools[i].Function == nil || tools[i].Function.Parameters == nil {
			continue
		}
		normalized, changed := ApplyToolSchemaPolicy(tools[i].Function.Parameters, p)
		if !changed {
			continue
		}
		if updated == nil {
			updated = make([]schemas.ChatTool, len(tools))
			copy(updated, tools)
		}
		function := *tools[i].Function
		function.Parameters = normalized
		updated[i].Function = &function
	}
	if updated == nil {
		return tools, false
	}
	return updated, true
}

// StripRegexLookaround removes every zero-width lookaround assertion, `(?=...)`,
// `(?!...)`, `(?<=...)` and `(?<!...)`, from a regex pattern.
//
// This is a lossy relaxation and is deliberately not applied to every provider.
// Some model backends reject lookaround outright: moonshotai.kimi-k3 on Bedrock
// answers a tool whose schema uses `(?!` with HTTP 200 and an empty event
// stream, and Claude Code's ArtifactData tool ships four such patterns, so every
// Claude Code request to kimi-k3 died. OpenAI and Anthropic accept lookaround,
// and for them the assertion is real guidance, so the rewrite is gated to models
// outside those families (see toolSchemaPolicy in core).
//
// Removing a zero-width assertion can only widen what the pattern matches, never
// narrow it, so the result is always a valid relaxation of the original: the
// character-class and length constraints survive and only the exclusion the
// lookaround expressed is lost. Non-capturing `(?:...)` and named `(?<name>...)`
// groups are not lookaround and are left alone. An unbalanced pattern is
// returned unchanged rather than truncated.
func StripRegexLookaround(pattern string) string {
	if !strings.Contains(pattern, "(?") {
		return pattern
	}
	var b strings.Builder
	b.Grow(len(pattern))
	changed := false
	for i := 0; i < len(pattern); {
		c := pattern[i]
		switch {
		case c == '\\' && i+1 < len(pattern):
			b.WriteByte(c)
			b.WriteByte(pattern[i+1])
			i += 2
		case c == '[':
			end := regexClassEnd(pattern, i)
			b.WriteString(pattern[i:end])
			i = end
		case c == '(' && isRegexLookaroundStart(pattern, i):
			end := regexGroupEnd(pattern, i)
			if end < 0 {
				return pattern
			}
			changed = true
			// A quantifier attached to the removed assertion would otherwise land on
			// the previous atom, or lead the pattern and fail to parse, so it goes too.
			i = regexQuantifierEnd(pattern, end)
		default:
			b.WriteByte(c)
			i++
		}
	}
	if !changed {
		return pattern
	}
	return b.String()
}

// regexQuantifierEnd returns the index just past a quantifier starting at
// pattern[start] (`*`, `+`, `?`, or a well-formed `{n}`, `{n,}`, `{n,m}`), plus an
// optional lazy `?`. Anything else, including a malformed brace, is left in place
// and start is returned unchanged.
func regexQuantifierEnd(pattern string, start int) int {
	if start >= len(pattern) {
		return start
	}
	i := start
	switch pattern[i] {
	case '*', '+', '?':
		i++
	case '{':
		j := i + 1
		digits := func() bool {
			n := j
			for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
				j++
			}
			return j > n
		}
		if !digits() {
			return start
		}
		if j < len(pattern) && pattern[j] == ',' {
			j++
			digits()
		}
		if j >= len(pattern) || pattern[j] != '}' {
			return start
		}
		i = j + 1
	default:
		return start
	}
	if i < len(pattern) && pattern[i] == '?' {
		i++
	}
	return i
}

// isRegexLookaroundStart reports whether pattern[i:] opens a lookaround group.
func isRegexLookaroundStart(pattern string, i int) bool {
	rest := pattern[i:]
	return strings.HasPrefix(rest, "(?=") || strings.HasPrefix(rest, "(?!") ||
		strings.HasPrefix(rest, "(?<=") || strings.HasPrefix(rest, "(?<!")
}

// regexClassEnd returns the index just past the character class opening at
// pattern[start]. A `]` in first position (after an optional `^`) is a literal,
// and escapes are skipped, so a `(` inside the class is never read as a group.
func regexClassEnd(pattern string, start int) int {
	j := start + 1
	if j < len(pattern) && pattern[j] == '^' {
		j++
	}
	if j < len(pattern) && pattern[j] == ']' {
		j++
	}
	for j < len(pattern) {
		switch pattern[j] {
		case '\\':
			j += 2
		case ']':
			return j + 1
		default:
			j++
		}
	}
	return len(pattern)
}

// regexGroupEnd returns the index just past the `)` that closes the group opening
// at pattern[start], honouring escapes, character classes and nesting. It returns
// -1 when the group never closes.
func regexGroupEnd(pattern string, start int) int {
	depth := 0
	for j := start; j < len(pattern); {
		switch pattern[j] {
		case '\\':
			j += 2
		case '[':
			j = regexClassEnd(pattern, j)
		case '(':
			depth++
			j++
		case ')':
			depth--
			j++
			if depth == 0 {
				return j
			}
		default:
			j++
		}
	}
	return -1
}

// DecisionImageURLItem is an image in a decision state array, as Perplexity and OpenRouter
// read it: {"type":"image_url","image_url":{"url":...,"detail":...}}.
type DecisionImageURLItem struct {
	Type     string               `json:"type"` // always "image_url"
	ImageURL DecisionImageURLBody `json:"image_url"`
}

// DecisionImageURLBody is the image of a DecisionImageURLItem.
type DecisionImageURLBody struct {
	URL    string  `json:"url"`
	Detail *string `json:"detail,omitempty"`
}

// ExtractDecisionImages lays out a decision input that carries images for providers whose
// state is not a message list but an array of plain-string text items and
// {"type":"image_url"} image items (Perplexity, OpenRouter). Any other object in that array
// reaches the model as JSON text, so a message object next to an image skews the answer
// (gpt-6-luna on OpenRouter reads a red image as 0.03 red that way, and as 1.0 with plain
// strings). Each message contributes its text and images in their original order; roles are
// dropped, since the format has no place for them. A tool call or output has no place in it
// either, so it is sent as its JSON text, which keeps the call an output answers.
//
// It returns the input without images, which the Typesafe converter validates as usual
// (rejecting any other part type), and the state to send. state is nil when the input
// carries no images, so the caller keeps the state it already builds. Only a missing
// image_url is rejected here; whether a URL or detail is accepted is the provider's call.
// The input is not modified.
func ExtractDecisionImages(input schemas.DecisionInput) (textOnly schemas.DecisionInput, state interface{}, err error) {
	if !hasDecisionImage(input.Messages) {
		return input, nil, nil
	}
	messages := make([]schemas.DecisionInputMessage, 0, len(input.Messages))
	items := make([]interface{}, 0, len(input.Messages))
	for _, message := range input.Messages {
		if message.Content.Parts == nil {
			messages = append(messages, message)
			switch {
			case message.Content.Text != nil:
				items = append(items, *message.Content.Text)
			case message.Type != nil && *message.Type != schemas.DecisionInputItemTypeMessage:
				item, err := schemas.Marshal(message)
				if err != nil {
					return schemas.DecisionInput{}, nil, InvalidRequestErrorf("decision input item could not be encoded as text: %v", err)
				}
				items = append(items, string(item))
			}
			continue
		}
		parts := make([]schemas.DecisionInputPart, 0, len(message.Content.Parts))
		for _, part := range message.Content.Parts {
			switch part.Type {
			case schemas.DecisionInputPartTypeImage:
				if part.ImageURL == nil || *part.ImageURL == "" {
					return schemas.DecisionInput{}, nil, InvalidRequestErrorf("decision input carries an input_image part without an image_url")
				}
				items = append(items, DecisionImageURLItem{
					Type:     "image_url",
					ImageURL: DecisionImageURLBody{URL: *part.ImageURL, Detail: part.Detail},
				})
				continue
			case schemas.DecisionInputPartTypeText, schemas.DecisionInputPartTypeOutputText:
				if part.Text != nil {
					items = append(items, *part.Text)
				}
			case schemas.DecisionInputPartTypeRefusal:
				if part.Refusal != nil {
					items = append(items, *part.Refusal)
				}
			case schemas.DecisionInputPartTypeJSON:
				if part.Data.Structured != nil {
					items = append(items, renderStructuredText(part.Data.Structured))
				}
			}
			parts = append(parts, part)
		}
		if len(parts) > 0 {
			message.Content.Parts = parts
			messages = append(messages, message)
		}
	}
	return schemas.DecisionInput{Messages: messages}, items, nil
}

// SplitDecisionImages removes the input's image parts and returns them, in order, for a
// provider whose request carries one top-level images array shared by every question
// (vLLM, SGLang). URLs are sent as given, so the server decides whether the model reads
// them. A message left with no parts is dropped. Text and structured inputs are returned
// unchanged. The input is not modified.
func SplitDecisionImages(input schemas.DecisionInput) (schemas.DecisionInput, []string, error) {
	if !hasDecisionImage(input.Messages) {
		return input, nil, nil
	}
	messages := make([]schemas.DecisionInputMessage, 0, len(input.Messages))
	var images []string
	for _, message := range input.Messages {
		if message.Content.Parts == nil {
			messages = append(messages, message)
			continue
		}
		parts := make([]schemas.DecisionInputPart, 0, len(message.Content.Parts))
		for _, part := range message.Content.Parts {
			if part.Type != schemas.DecisionInputPartTypeImage {
				parts = append(parts, part)
				continue
			}
			if part.ImageURL == nil || *part.ImageURL == "" {
				return schemas.DecisionInput{}, nil, InvalidRequestErrorf("decision input carries an input_image part without an image_url")
			}
			images = append(images, *part.ImageURL)
		}
		if len(parts) > 0 {
			message.Content.Parts = parts
			messages = append(messages, message)
		}
	}
	return schemas.DecisionInput{Messages: messages}, images, nil
}

// hasDecisionImage reports whether any message carries an input_image part.
func hasDecisionImage(messages []schemas.DecisionInputMessage) bool {
	for _, message := range messages {
		for _, part := range message.Content.Parts {
			if part.Type == schemas.DecisionInputPartTypeImage {
				return true
			}
		}
	}
	return false
}
