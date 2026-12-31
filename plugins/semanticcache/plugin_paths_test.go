package semanticcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/vectorstore"
	mocker "github.com/maximhq/bifrost/plugins/mocker"
)

// -----------------------------------------------------------------------------
// PostLLMHook error path
// -----------------------------------------------------------------------------

func TestPostLLMHook_SkipsOnBifrostError(t *testing.T) {
	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	ctx := newBaseTestContext()
	ctx.SetValue(CacheKey, keyForTest(t, ""))

	// Drive a normal PreLLMHook so cacheState exists.
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hello", 0.7, 50),
	}
	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}

	// Pass a non-nil bifrost error to PostLLMHook.
	bifrostErr := &schemas.BifrostError{
		Error: &schemas.ErrorField{Message: "upstream blew up"},
	}
	res := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
		},
	}
	if _, _, err := plugin.PostLLMHook(ctx, res, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.addIDs) != 0 {
		t.Fatalf("expected zero cache writes on error response, got %d", len(store.addIDs))
	}
}

// -----------------------------------------------------------------------------
// shouldSkipCacheWrite paths
//
// shouldSkipCacheWrite gates only the cache WRITE — cache_debug telemetry is
// stamped before this is consulted (see PostLLMHook). The cache-hit replay
// case is handled separately as an early return in PostLLMHook and is not
// exercised here.
// -----------------------------------------------------------------------------

func TestShouldSkipCacheWrite_LargePayloadMode(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())

	ctx := newBaseTestContext()
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)

	if !plugin.shouldSkipCacheWrite(ctx) {
		t.Fatal("expected LargePayloadMode to skip the cache write")
	}
}

func TestShouldSkipCacheWrite_LargeResponseMode(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())

	ctx := newBaseTestContext()
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)

	if !plugin.shouldSkipCacheWrite(ctx) {
		t.Fatal("expected LargeResponseMode to skip the cache write")
	}
}

func TestShouldSkipCacheWrite_NoStoreFlag(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())

	ctx := newBaseTestContext()
	ctx.SetValue(CacheNoStoreKey, true)

	if !plugin.shouldSkipCacheWrite(ctx) {
		t.Fatal("expected CacheNoStoreKey=true to skip the cache write")
	}
}

func TestShouldSkipCacheWrite_DefaultIsFalse(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	if plugin.shouldSkipCacheWrite(newBaseTestContext()) {
		t.Fatal("expected default context to allow the cache write")
	}
}

// -----------------------------------------------------------------------------
// Init validation
// -----------------------------------------------------------------------------

func TestInit_RejectsNilConfig(t *testing.T) {
	if _, err := Init(context.Background(), nil, bifrost.NewDefaultLogger(schemas.LogLevelError), newObservableStore()); err == nil {
		t.Fatal("expected error for nil config")
	}
}

func TestInit_RejectsNilStore(t *testing.T) {
	cfg := &Config{Provider: schemas.OpenAI, EmbeddingModel: "text-embedding-3-small", Dimension: 1536}
	if _, err := Init(context.Background(), cfg, bifrost.NewDefaultLogger(schemas.LogLevelError), nil); err == nil {
		t.Fatal("expected error for nil store")
	}
}

func TestInit_RejectsNegativeDimension(t *testing.T) {
	cfg := &Config{Dimension: -1}
	if _, err := Init(context.Background(), cfg, bifrost.NewDefaultLogger(schemas.LogLevelError), newObservableStore()); err == nil || !strings.Contains(err.Error(), "dimension") {
		t.Fatalf("expected dimension error, got %v", err)
	}
}

func TestInit_RejectsZeroDimensionWithProvider(t *testing.T) {
	cfg := &Config{Provider: schemas.OpenAI, EmbeddingModel: "text-embedding-3-small", Dimension: 0}
	if _, err := Init(context.Background(), cfg, bifrost.NewDefaultLogger(schemas.LogLevelError), newObservableStore()); err == nil || !strings.Contains(err.Error(), "dimension") {
		t.Fatalf("expected dimension error when provider set with zero dimension, got %v", err)
	}
}

func TestInit_AllowsDirectOnlyMode(t *testing.T) {
	// Provider="" + Dimension=1 is the documented direct-only mode.
	cfg := &Config{Dimension: 1}
	plugin, err := Init(context.Background(), cfg, bifrost.NewDefaultLogger(schemas.LogLevelError), newObservableStore())
	if err != nil {
		t.Fatalf("expected direct-only mode to init successfully, got %v", err)
	}
	if plugin == nil {
		t.Fatal("expected non-nil plugin in direct-only mode")
	}
	_ = plugin.Cleanup()
}

// -----------------------------------------------------------------------------
// PreLLMHook fallback when embedding executor missing
// -----------------------------------------------------------------------------

func TestPreLLMHook_FallsBackToDirectWhenExecutorMissing(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	// Intentionally do NOT set plugin.embeddingRequestExecutor.

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hello", 0.7, 50),
	}
	ctx := CreateContextWithCacheKey(t, "")

	// PreLLMHook should not error, should not panic, and direct search should
	// still populate state.DirectCacheID.
	_, sc, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if sc != nil {
		t.Fatalf("expected miss (empty store), got short-circuit %+v", sc)
	}

	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	state := plugin.getCacheState(requestID)
	if state == nil || state.DirectCacheID == "" {
		t.Fatal("expected DirectCacheID populated even without embedding executor")
	}
	if state.Embeddings != nil {
		t.Fatalf("expected no embedding generated when executor missing, got %v", state.Embeddings)
	}
}

// -----------------------------------------------------------------------------
// Expired-entry full lifecycle
// -----------------------------------------------------------------------------

func TestIsExpiredEntry_AtDeadline(t *testing.T) {
	// Avoid relying on a wall-clock second transition to exercise equality.
	for range 10 {
		now := time.Now().Unix()
		expired, invalid := isExpiredEntry(map[string]interface{}{"expires_at": now})
		if time.Now().Unix() != now {
			continue
		}
		if invalid || !expired {
			t.Fatalf("entry must expire at its deadline: expired=%t, invalid=%t", expired, invalid)
		}
		return
	}
	t.Fatal("could not check expiry within one wall-clock second")
}

func TestExpiredEntry_DetectedAndDeleted(t *testing.T) {
	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	// Plant an already-expired entry under a deterministic ID.
	expiredID := "expired-id-1"
	chunkJSON, _ := json.Marshal(&schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{},
	})
	store.chunks[expiredID] = vectorstore.SearchResult{
		ID: expiredID,
		Properties: map[string]interface{}{
			"response":   string(chunkJSON),
			"expires_at": time.Now().Add(-1 * time.Minute).Unix(),
		},
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hi", 0.7, 50),
	}
	ctx := newBaseTestContext()
	state := &cacheState{}

	sc, err := plugin.buildResponseFromResult(
		ctx, state, req,
		store.chunks[expiredID],
		CacheTypeDirect, nil, nil,
	)
	if err != nil {
		t.Fatalf("buildResponseFromResult failed: %v", err)
	}
	if sc != nil {
		t.Fatal("expected expired entry to surface as a miss (nil short-circuit)")
	}

	// The async delete is tracked on writersWg, so this drain must observe it.
	plugin.WaitForPendingOperations()

	store.mu.Lock()
	defer store.mu.Unlock()
	found := false
	for _, id := range store.deleteIDs {
		if id == expiredID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected expired entry %q to be deleted, got delete log %v", expiredID, store.deleteIDs)
	}
}

// -----------------------------------------------------------------------------
// WebSocketResponsesRequest support
// -----------------------------------------------------------------------------

func TestIsSemanticCacheSupportedRequestType_WebSocket(t *testing.T) {
	if !isSemanticCacheSupportedRequestType(schemas.WebSocketResponsesRequest) {
		t.Fatal("WebSocketResponsesRequest should be supported")
	}
}

// -----------------------------------------------------------------------------
// UnmarshalJSON rejection paths
// -----------------------------------------------------------------------------

func TestUnmarshalJSON_RejectsUnsupportedTTLType(t *testing.T) {
	var c Config
	if err := c.UnmarshalJSON([]byte(`{"provider":"openai","ttl":true}`)); err == nil {
		t.Fatal("expected error for boolean TTL")
	}
}

func TestUnmarshalJSON_RejectsNegativeTTL(t *testing.T) {
	var c Config
	if err := c.UnmarshalJSON([]byte(`{"provider":"openai","ttl":-5}`)); err == nil || !strings.Contains(err.Error(), "non-negative") {
		t.Fatalf("expected non-negative TTL error, got %v", err)
	}
}

func TestUnmarshalJSON_RejectsMalformedJSON(t *testing.T) {
	var c Config
	if err := c.UnmarshalJSON([]byte(`{not valid json`)); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestUnmarshalJSON_RejectsBadDurationString(t *testing.T) {
	var c Config
	if err := c.UnmarshalJSON([]byte(`{"provider":"openai","ttl":"forever"}`)); err == nil {
		t.Fatal("expected error for unparseable duration string")
	}
}

// -----------------------------------------------------------------------------
// Stream replay cancellation variants
// -----------------------------------------------------------------------------

func TestStreamReplay_CancelImmediately(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	chunk := `{"chat_response":{"choices":[]}}`
	streamArray := []string{chunk, chunk, chunk}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("hi", 0.7, 50),
	}
	ctx := newBaseTestContext()
	state := &cacheState{}

	sc, err := plugin.buildStreamingResponseFromResult(
		ctx, state, req,
		vectorstore.SearchResult{ID: "stream-1"},
		streamArray, CacheTypeSemantic, nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("buildStreamingResponseFromResult failed: %v", err)
	}
	ctx.Cancel() // cancel before reading any chunks

	// Channel must close within a short window.
	timeout := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-sc.Stream:
			if !ok {
				return // channel closed cleanly
			}
		case <-timeout:
			t.Fatal("replay goroutine did not exit after immediate cancel")
		}
	}
}

func TestStreamReplay_FullDrain(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	chunk := `{"chat_response":{"choices":[]}}`
	streamArray := []string{chunk, chunk, chunk}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("hi", 0.7, 50),
	}
	ctx := newBaseTestContext()
	state := &cacheState{}

	sc, err := plugin.buildStreamingResponseFromResult(
		ctx, state, req,
		vectorstore.SearchResult{ID: "stream-2"},
		streamArray, CacheTypeSemantic, nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("buildStreamingResponseFromResult failed: %v", err)
	}

	count := 0
	for chunk := range sc.Stream {
		if chunk == nil {
			t.Fatal("received nil chunk")
		}
		count++
	}
	if count != len(streamArray) {
		t.Fatalf("expected %d chunks, got %d", len(streamArray), count)
	}
}

// -----------------------------------------------------------------------------
// Plugin-log emission on failure paths (ctx.Log)
// -----------------------------------------------------------------------------

// scopedTestContext returns a plugin-scoped BifrostContext so ctx.Log entries
// land on the per-request log store and can be inspected via GetPluginLogs.
// In production the framework wraps every plugin hook this way.
func scopedTestContext(t testing.TB, suffix string) *schemas.BifrostContext {
	t.Helper()
	root := CreateContextWithCacheKey(t, suffix)
	name := PluginName
	return root.WithPluginScope(&name)
}

func TestPreLLMHook_EmitsPluginLogOnEmbeddingFailure(t *testing.T) {
	store := newObservableStore()
	plugin := newTestPlugin(t, store)
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "rate limit exceeded"}}
	})

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("test prompt", 0.7, 50),
	}
	ctx := scopedTestContext(t, "")

	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	logs := ctx.GetPluginLogs()
	if len(logs) == 0 {
		t.Fatal("expected at least one plugin log entry on embedding failure, got none")
	}
	var found bool
	for _, l := range logs {
		if l.PluginName != PluginName {
			continue
		}
		if strings.Contains(l.Message, "semantic search skipped") && strings.Contains(l.Message, "rate limit") {
			if l.Level != schemas.LogLevelWarn {
				t.Errorf("expected Warn level for embedding failure, got %s", l.Level)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a Warn plugin log mentioning semantic search skipped and the rate limit category, got %+v", logs)
	}
}

// embeddingFailureSentinel is upstream-controlled text that must never reach
// the semantic cache warning in either log destination.
const embeddingFailureSentinel = "UPSTREAM-ECHO-7f3a91"

// upstreamEmbeddingError builds a provider error whose message, param, raw
// response and error type all carry embeddingFailureSentinel next to the
// given status code and safe error type.
func upstreamEmbeddingError(status int, errType string) *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(status),
		Type:       schemas.Ptr("bad type " + embeddingFailureSentinel),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr(errType),
			Code:    schemas.Ptr("code with spaces " + embeddingFailureSentinel),
			Message: "request rejected, echoing input: " + embeddingFailureSentinel,
			Param:   map[string]any{"input": embeddingFailureSentinel},
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawResponse: json.RawMessage(`{"error":{"message":"` + embeddingFailureSentinel + `"}}`),
			RawRequest:  json.RawMessage(`{"input":"` + embeddingFailureSentinel + `"}`),
		},
	}
}

// TestPreLLMHook_EmbeddingFailureWarningIsBounded checks that an embedding
// failure is reported in the process log and the response log with the
// status code, Bifrost's own error type and a fixed category, never with
// upstream text, and that the request still falls through to the provider.
func TestPreLLMHook_EmbeddingFailureWarningIsBounded(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		errType  string
		category string
		wantType string
	}{
		{name: "rate limit", status: 429, errType: "rate_limit_error", category: "rate limit", wantType: "provider_rate_limited"},
		{name: "authentication", status: 401, errType: "invalid_request_error", category: "authentication failed", wantType: "provider_auth_failed"},
		{name: "permission", status: 403, errType: "permission_error", category: "permission denied", wantType: "provider_auth_failed"},
		{name: "upstream unavailable", status: 503, errType: "overloaded_error", category: "upstream unavailable", wantType: "provider_overloaded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newObservableStore()
			plugin := newTestPlugin(t, store)
			logger := &capturingLogger{}
			plugin.logger = logger
			plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
				return nil, upstreamEmbeddingError(tc.status, tc.errType)
			})

			req := &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: CreateBasicChatRequest("test prompt", 0.7, 50),
			}
			ctx := scopedTestContext(t, "")
			_, sc, err := plugin.PreLLMHook(ctx, req)
			if err != nil {
				t.Fatalf("PreLLMHook failed: %v", err)
			}
			if sc != nil {
				t.Fatalf("expected the request to fall through to the provider, got short-circuit %+v", sc)
			}
			requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
			if state := plugin.getCacheState(requestID); state == nil {
				t.Fatal("expected cache state to exist so the response is still written")
			} else if len(state.Embeddings) != 0 {
				t.Fatalf("expected no embedding after a failed embedding call, got %v", state.Embeddings)
			}

			wantParts := []string{
				"semantic search skipped",
				"failed to generate embedding",
				tc.category,
				fmt.Sprintf("status=%d", tc.status),
				"type=" + tc.wantType,
			}
			warnings, _ := logger.snapshot()
			var processWarn string
			for _, w := range warnings {
				if strings.Contains(w, "semantic search skipped") {
					processWarn = w
				}
			}
			if processWarn == "" {
				t.Fatalf("expected a process log warning for the embedding failure, got %q", warnings)
			}
			var responseWarn string
			for _, l := range ctx.GetPluginLogs() {
				if l.PluginName == PluginName && l.Level == schemas.LogLevelWarn && strings.Contains(l.Message, "semantic search skipped") {
					responseWarn = l.Message
				}
			}
			if responseWarn == "" {
				t.Fatalf("expected a Warn response log for the embedding failure, got %+v", ctx.GetPluginLogs())
			}
			for dest, msg := range map[string]string{"process log": processWarn, "response log": responseWarn} {
				if strings.Contains(msg, embeddingFailureSentinel) {
					t.Errorf("%s carries upstream-controlled text: %q", dest, msg)
				}
				for _, part := range wantParts {
					if !strings.Contains(msg, part) {
						t.Errorf("%s %q is missing %q", dest, msg, part)
					}
				}
			}
		})
	}
}

// gatewayErrorFromMessage builds the error core returns for a Go error it
// raised itself, with no status code or type.
func gatewayErrorFromMessage(message string) *schemas.BifrostError {
	return &schemas.BifrostError{Error: &schemas.ErrorField{Message: message, Error: errors.New(message)}}
}

// privateIdentifierEmbeddingError builds a provider error with an
// identifier-shaped private value in exactly one of the top-level type, the
// nested type or the nested code.
func privateIdentifierEmbeddingError(field, value string) *schemas.BifrostError {
	err := &schemas.BifrostError{StatusCode: schemas.Ptr(429), Error: &schemas.ErrorField{Message: "slow down"}}
	switch field {
	case "type":
		err.Type = schemas.Ptr(value)
	case "error.type":
		err.Error.Type = schemas.Ptr(value)
	case "error.code":
		err.Error.Code = schemas.Ptr(value)
	}
	return err
}

// TestPreLLMHook_EmbeddingFailureWarningOmitsProviderIdentifiers checks that a
// provider error type or code is never copied into either log, even when it
// is shaped like an identifier: the warning names only Bifrost's own error
// type, from a closed vocabulary.
func TestPreLLMHook_EmbeddingFailureWarningOmitsProviderIdentifiers(t *testing.T) {
	for _, field := range []string{"type", "error.type", "error.code"} {
		t.Run(field, func(t *testing.T) {
			const private = "customer_42_private"
			plugin := newTestPlugin(t, newObservableStore())
			logger := &capturingLogger{}
			plugin.logger = logger
			plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
				return nil, privateIdentifierEmbeddingError(field, private)
			})
			ctx := scopedTestContext(t, "")
			req := &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: CreateBasicChatRequest("test prompt", 0.7, 50),
			}
			if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
				t.Fatalf("expected a fall-through miss, got short-circuit %+v err %v", sc, err)
			}
			const want = "semantic search skipped: failed to generate embedding: rate limit (status=429 type=provider_rate_limited)"
			warnings, _ := logger.snapshot()
			if len(warnings) != 1 || warnings[0] != want {
				t.Fatalf("expected the process warning %q, got %q", want, warnings)
			}
			var responseWarn string
			for _, l := range ctx.GetPluginLogs() {
				if l.PluginName == PluginName && l.Level == schemas.LogLevelWarn {
					responseWarn = l.Message
				}
			}
			if responseWarn != want {
				t.Fatalf("expected the response log warning %q, got %+v", want, ctx.GetPluginLogs())
			}
			if strings.Contains(warnings[0], private) || strings.Contains(responseWarn, private) {
				t.Fatalf("a provider identifier reached the logs: %q / %q", warnings[0], responseWarn)
			}
		})
	}
}

// TestPreLLMHook_EmbeddingFailureWarningKeepsGatewayErrorCategory checks that
// a gateway-side embedding failure (no key for the model, a missing or deleted
// embedding provider, a cancelled or unconnected request) is reported with a
// fixed category ahead of any generic status reading, and never with its
// message text.
func TestPreLLMHook_EmbeddingFailureWarningKeepsGatewayErrorCategory(t *testing.T) {
	cases := []struct {
		name     string
		err      *schemas.BifrostError
		category string
		exact    bool // the whole warning, so no identifier follows the status
	}{
		{name: "no keys", err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no keys found for provider " + embeddingFailureSentinel}}, category: "provider or key not configured"},
		{name: "empty key pool without a declared error type", err: &schemas.BifrostError{
			Type:       schemas.Ptr(schemas.NoKeySupportsModel),
			StatusCode: schemas.Ptr(400),
			Error:      &schemas.ErrorField{Message: embeddingFailureSentinel, Type: schemas.Ptr(schemas.NoKeySupportsModel)},
		}, category: "provider or key not configured (status=400)", exact: true},
		{name: "empty key pool", err: &schemas.BifrostError{
			Type:       schemas.Ptr(schemas.NoKeySupportsModel),
			StatusCode: schemas.Ptr(400),
			Error: &schemas.ErrorField{
				Message: "no keys found that support model: " + embeddingFailureSentinel,
				Error:   errors.New("no keys found that support model: " + embeddingFailureSentinel),
				Type:    schemas.Ptr(schemas.NoKeySupportsModel),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypeCallerModelNotAvailable},
		}, category: "provider or key not configured (status=400 type=caller_model_not_available)"},
		{name: "no eligible key", err: &schemas.BifrostError{
			StatusCode: schemas.Ptr(503),
			Type:       schemas.Ptr("no_eligible_keys"),
			Error:      &schemas.ErrorField{Type: schemas.Ptr("no_eligible_keys"), Message: "all keys filtered: " + embeddingFailureSentinel},
		}, category: "no eligible key (status=503)", exact: true},
		{name: "provider config missing", err: gatewayErrorFromMessage("failed to get config for provider " + embeddingFailureSentinel + ": not found"), category: "provider or key not configured"},
		{name: "unsupported provider", err: gatewayErrorFromMessage("unsupported provider: " + embeddingFailureSentinel), category: "provider or key not configured"},
		{name: "request queue missing", err: gatewayErrorFromMessage("request queue not found for provider " + embeddingFailureSentinel), category: "provider or key not configured"},
		{name: "upstream connection failed", err: &schemas.BifrostError{
			StatusCode: schemas.Ptr(502),
			Error:      &schemas.ErrorField{Message: embeddingFailureSentinel, Type: schemas.Ptr(schemas.ProviderConnectionFailed)},
		}, category: "connection failed (status=502 type=provider_connection_failed)"},
		{name: "dial error without status", err: &schemas.BifrostError{Error: &schemas.ErrorField{
			Message: embeddingFailureSentinel,
			Error:   &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")},
		}}, category: "connection failed"},
		{name: "connection refused text", err: gatewayErrorFromMessage("dial tcp " + embeddingFailureSentinel + ": connect: connection refused"), category: "connection failed"},
		{name: "keyword past the read bound", err: gatewayErrorFromMessage(strings.Repeat("x", 300) + " rate limit"), category: "upstream error"},
		{name: "deadline", err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: embeddingFailureSentinel, Error: context.DeadlineExceeded}}, category: "timeout"},
		{name: "cancelled", err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: embeddingFailureSentinel, Error: context.Canceled}}, category: "request cancelled"},
		{name: "unknown", err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: embeddingFailureSentinel}}, category: "upstream error"},
		{name: "nil error field", err: &schemas.BifrostError{}, category: "upstream error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugin := newTestPlugin(t, newObservableStore())
			logger := &capturingLogger{}
			plugin.logger = logger
			plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
				return nil, tc.err
			})
			ctx := scopedTestContext(t, "")
			req := &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: CreateBasicChatRequest("test prompt", 0.7, 50),
			}
			if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
				t.Fatalf("expected a fall-through miss, got short-circuit %+v err %v", sc, err)
			}
			want := "semantic search skipped: failed to generate embedding: " + tc.category
			warnings, _ := logger.snapshot()
			if len(warnings) != 1 || !strings.HasPrefix(warnings[0], want) || strings.Contains(warnings[0], embeddingFailureSentinel) {
				t.Fatalf("expected one process warning starting with %q and no upstream text, got %q", want, warnings)
			}
			if tc.exact {
				if warnings[0] != want {
					t.Fatalf("expected the process warning %q, got %q", want, warnings[0])
				}
				var responseWarn string
				for _, l := range ctx.GetPluginLogs() {
					if l.PluginName == PluginName && l.Level == schemas.LogLevelWarn {
						responseWarn = l.Message
					}
				}
				if responseWarn != want {
					t.Fatalf("expected the response log warning %q, got %+v", want, ctx.GetPluginLogs())
				}
			}
			if !pluginLogContains(ctx.GetPluginLogs(), schemas.LogLevelWarn, want) {
				t.Fatalf("expected a Warn response log starting with %q, got %+v", want, ctx.GetPluginLogs())
			}
			for _, l := range ctx.GetPluginLogs() {
				if strings.Contains(l.Message, embeddingFailureSentinel) {
					t.Fatalf("response log carries upstream-controlled text: %q", l.Message)
				}
			}
		})
	}
}

// pluginLogContains is a small assertion helper: returns true if any log
// entry from PluginName matches the substring at the given level (or any
// level if level is "").
func pluginLogContains(logs []schemas.PluginLogEntry, level schemas.LogLevel, substr string) bool {
	for _, l := range logs {
		if l.PluginName != PluginName {
			continue
		}
		if level != "" && l.Level != level {
			continue
		}
		if strings.Contains(l.Message, substr) {
			return true
		}
	}
	return false
}

func TestPreLLMHook_NoDebugLogsOnFlow(t *testing.T) {
	// We deliberately do not emit Debug-level plugin logs for normal cache
	// flow (hit/miss). cache_debug already conveys that. Only Warn-level
	// failure logs should appear on the response.
	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("first request", 0.7, 50),
	}
	ctx := scopedTestContext(t, "")
	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	logs := ctx.GetPluginLogs()
	for _, l := range logs {
		if l.PluginName != PluginName {
			continue
		}
		if l.Level == schemas.LogLevelDebug {
			t.Fatalf("expected no Debug plugin logs on normal flow, got %+v", l)
		}
	}
}

// TestPreLLMHookStoresEmbeddingMetadata verifies a successful semantic lookup remains billable if the main request later fails.
func TestPreLLMHookStoresEmbeddingMetadata(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{
				Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}},
			}},
			Usage: &schemas.BifrostLLMUsage{TotalTokens: 12},
		}, nil
	})
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("first request", 0.7, 50),
	}
	ctx := scopedTestContext(t, "")

	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	cacheMetadata, ok := schemas.CacheMetadataFromContext(ctx)
	if !ok {
		t.Fatal("expected semantic embedding metadata on request context")
	}
	if cacheMetadata.ProviderUsed == nil || *cacheMetadata.ProviderUsed != string(plugin.config.Provider) {
		t.Fatalf("cache metadata provider = %v, want %q", cacheMetadata.ProviderUsed, plugin.config.Provider)
	}
	if cacheMetadata.ModelUsed == nil || *cacheMetadata.ModelUsed != plugin.config.EmbeddingModel {
		t.Fatalf("cache metadata model = %v, want %q", cacheMetadata.ModelUsed, plugin.config.EmbeddingModel)
	}
	if cacheMetadata.InputTokens == nil || *cacheMetadata.InputTokens != 12 {
		t.Fatalf("cache metadata input tokens = %v, want 12", cacheMetadata.InputTokens)
	}
}

func TestResolveCacheTypes_EmitsPluginLogOnInvalidValue(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	ctx := scopedTestContext(t, "")
	ctx.SetValue(CacheTypeKey, "not-a-cache-type") // wrong type

	plugin.resolveCacheTypes(ctx)

	logs := ctx.GetPluginLogs()
	var found bool
	for _, l := range logs {
		if l.PluginName == PluginName && strings.Contains(l.Message, "CacheTypeKey is not a CacheType") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected plugin log warning about invalid CacheTypeKey, got %+v", logs)
	}
}

// -----------------------------------------------------------------------------
// generateEmbedding handles all EmbeddingStruct representations
// -----------------------------------------------------------------------------

func TestGenerateEmbedding_AcceptsInt8Array(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{
				Embedding: schemas.EmbeddingStruct{
					EmbeddingInt8Array: []int8{-128, -1, 0, 1, 127},
				},
			}},
		}, nil
	})

	ctx := scopedTestContext(t, "")
	emb, _, err := plugin.generateEmbedding(ctx, "anything")
	if err != nil {
		t.Fatalf("generateEmbedding failed for int8 input: %v", err)
	}
	want := []float32{-128, -1, 0, 1, 127}
	if !reflect.DeepEqual(emb, want) {
		t.Fatalf("int8 → float32 conversion: want %v, got %v", want, emb)
	}
}

func TestGenerateEmbedding_AcceptsInt32Array(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{
				Embedding: schemas.EmbeddingStruct{
					EmbeddingInt32Array: []int32{0, 255, 128},
				},
			}},
		}, nil
	})

	ctx := scopedTestContext(t, "")
	emb, _, err := plugin.generateEmbedding(ctx, "anything")
	if err != nil {
		t.Fatalf("generateEmbedding failed for int32 input: %v", err)
	}
	want := []float32{0, 255, 128}
	if !reflect.DeepEqual(emb, want) {
		t.Fatalf("int32 → float32 conversion: want %v, got %v", want, emb)
	}
}

// -----------------------------------------------------------------------------
// Concurrent PreLLMHook on same requestID — last writer wins, no panic
// -----------------------------------------------------------------------------

func TestPreLLMHook_ConcurrentSameRequestID(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hi", 0.7, 50),
	}

	requestID := "shared-request-id"
	const N = 8
	var wg sync.WaitGroup
	var panics atomic.Int32
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panics.Add(1)
				}
			}()
			ctx := newBaseTestContext()
			ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
			ctx.SetValue(CacheKey, keyForTest(t, ""))
			_, _, _ = plugin.PreLLMHook(ctx, req)
		}()
	}
	wg.Wait()

	if panics.Load() != 0 {
		t.Fatalf("expected zero panics under concurrent PreLLMHook, got %d", panics.Load())
	}
	// State for the shared requestID should exist (one of them won).
	if state := plugin.getCacheState(requestID); state == nil {
		t.Fatal("expected cache state to exist after concurrent PreLLMHook")
	}
}

// -----------------------------------------------------------------------------
// Internal embedding request must not inherit the caller's key-routing state
// (issue #4756) or body-transport state. Otherwise governance/key-selection
// context resolved for the caller's chat provider leaks into the embedding
// request and rejects every embedding-provider key ("no keys found for
// provider"), and raw-body/large-payload passthrough state makes providers
// build the embedding request from the caller's body instead of embeddingReq.
// -----------------------------------------------------------------------------

// vectorRequiringStore is an observableStore that reports RequiresVectors()=true,
// mirroring dedicated vector DBs (Qdrant, Pinecone) that reject empty-vector
// upserts. All other behavior is inherited from observableStore.
type vectorRequiringStore struct {
	*observableStore
}

func (s *vectorRequiringStore) RequiresVectors() bool { return true }

func TestGenerateEmbedding_ClearsInheritedKeyRoutingState(t *testing.T) {
	plugin := newTestPlugin(t, newObservableStore())

	var captured *schemas.BifrostContext
	plugin.SetEmbeddingRequestExecutor(func(ctx *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		captured = ctx
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{
				Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}},
			}},
		}, nil
	})

	// Simulate the caller's request context after governance resolved key
	// routing for the CALLER's (chat) provider — none of these keys belong to
	// the embedding provider.
	ctx := scopedTestContext(t, "")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys, []string{"chat-provider-key-id"})
	ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "chat-provider-key-id")
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "chat-provider-key-id")
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "chat-provider-key-name")
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct-key-id"})
	ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
	// Body-transport state from the caller's request. Inherited raw-body
	// passthrough makes providers send the internal request's (absent) raw
	// body instead of converting it; inherited large-payload mode streams the
	// caller's original body to the embedding endpoint; inherited extra
	// headers and URL path ride along to the embedding provider.
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	ctx.SetValue(schemas.BifrostContextKeySendBackRawRequest, true)
	ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	ctx.SetValue(schemas.BifrostContextKeyStoreRawRequestResponse, true)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, true)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-custom": {"v"}})
	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/v1/chat/completions")

	emb, _, err := plugin.generateEmbedding(ctx, "some text")
	if err != nil {
		t.Fatalf("generateEmbedding failed: %v", err)
	}
	if len(emb) == 0 {
		t.Fatal("expected non-empty embedding")
	}
	if captured == nil {
		t.Fatal("embedding executor was not invoked")
	}

	// The internal embedding context must not carry the caller's key-routing
	// or body-transport state, so key selection resolves against the embedding
	// provider's own keys and providers build the request body from
	// embeddingReq rather than the caller's raw/streamed body.
	for _, key := range []schemas.BifrostContextKey{
		schemas.BifrostContextKeyGovernanceIncludeOnlyKeys,
		schemas.BifrostContextKeyRoutingPinnedAPIKeyID,
		schemas.BifrostContextKeyAPIKeyID,
		schemas.BifrostContextKeyAPIKeyName,
		schemas.BifrostContextKeyDirectKey,
		schemas.BifrostContextKeySkipKeySelection,
		schemas.BifrostContextKeyUseRawRequestBody,
		schemas.BifrostContextKeyPassthroughOverridesPresent,
		schemas.BifrostContextKeyLargePayloadMode,
		schemas.BifrostContextKeyLargeResponseMode,
		schemas.BifrostContextKeyExtraHeaders,
		schemas.BifrostContextKeyURLPath,
	} {
		if v := captured.Value(key); v != nil {
			t.Fatalf("expected %q cleared on internal embedding context, got %v", key, v)
		}
	}

	// Raw capture is deliberately false, rather than absent: these values
	// override provider-level raw-capture configuration for internal embeddings.
	for _, key := range []schemas.BifrostContextKey{
		schemas.BifrostContextKeySendBackRawRequest,
		schemas.BifrostContextKeySendBackRawResponse,
		schemas.BifrostContextKeyStoreRawRequestResponse,
	} {
		if enabled, _ := captured.Value(key).(bool); enabled {
			t.Fatalf("expected %q disabled on internal embedding context", key)
		}
	}

	// SkipPluginPipeline must remain set — the internal embedding still bypasses
	// the plugin pipeline; only the leaked key-routing state is cleared.
	if skip, _ := captured.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); !skip {
		t.Fatal("expected SkipPluginPipeline to remain set on internal embedding context")
	}
}

// -----------------------------------------------------------------------------
// A failed embedding must not produce an empty-vector upsert on a store that
// requires vectors (issue #4756: Qdrant "Expected some vectors"). Like a store
// that needs no vector, it still writes the entry, under the placeholder
// vector, so the direct path keeps serving it; the embedding failure itself is
// reported once as a plugin warning.
// -----------------------------------------------------------------------------

func TestPostLLMHook_WritesPlaceholderWhenVectorRequiredButEmbeddingMissing(t *testing.T) {
	base := newObservableStore()
	plugin := newTestPlugin(t, &vectorRequiringStore{observableStore: base})
	plugin.config.TTL = 5 * time.Minute
	// Embedding executor fails, mirroring the "no keys found" resolution error
	// that leaves state.Embeddings unset.
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no keys found for provider"}}
	})

	ctx := scopedTestContext(t, "")
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hello", 0.7, 50),
	}
	if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	} else if sc != nil {
		t.Fatalf("expected miss, got short-circuit %+v", sc)
	}

	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	state := plugin.getCacheState(requestID)
	if state == nil {
		t.Fatal("expected cache state to exist")
	}
	if len(state.Embeddings) != 0 {
		t.Fatalf("expected no embedding after failed generation, got %v", state.Embeddings)
	}

	res := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
		},
	}
	if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()

	if !pluginLogContains(ctx.GetPluginLogs(), schemas.LogLevelWarn, "failed to generate embedding") {
		t.Fatalf("expected the embedding failure as a Warn plugin log, got %+v", ctx.GetPluginLogs())
	}

	base.mu.Lock()
	if len(base.addIDs) != 1 {
		base.mu.Unlock()
		t.Fatalf("expected one cache write under the placeholder vector when embedding is missing on a vector-requiring store, got %d", len(base.addIDs))
	}
	written := base.addEmbeddings[0]
	base.mu.Unlock()
	if len(written) != plugin.config.Dimension || written[0] != 1 {
		t.Fatalf("expected the %d-dimension placeholder vector (first element 1), got len=%d", plugin.config.Dimension, len(written))
	}

	// The entry serves the same request again through the direct path, exactly
	// as it would on a store that needs no vector.
	repeat := scopedTestContext(t, "")
	if _, sc, err := plugin.PreLLMHook(repeat, req); err != nil {
		t.Fatalf("repeat PreLLMHook failed: %v", err)
	} else if sc == nil || sc.Response == nil {
		t.Fatal("expected the repeat to be served from the entry written under the placeholder vector")
	}
}

// The placeholder vector says nothing about the prompt it was written for, so an entry stored
// under it must never be a semantic candidate. Without that, a later and different prompt under
// the same key, params and identity, whose embedding happens to lean toward the placeholder's
// direction, would be served the earlier prompt's response.
func TestSemanticSearchNeverMatchesAPlaceholderEntry(t *testing.T) {
	store, err := vectorstore.NewVectorStore(context.Background(), &vectorstore.Config{
		Enabled: true,
		Type:    vectorstore.VectorStoreTypeChromem,
		Config:  vectorstore.ChromemConfig{},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("failed to create chromem store: %v", err)
	}
	plugin := newTestPlugin(t, store)
	plugin.config.Dimension = 3
	plugin.config.TTL = 5 * time.Minute
	plugin.config.VectorStoreNamespace = "PlaceholderSearchTest"
	if err := store.CreateNamespace(context.Background(), plugin.config.VectorStoreNamespace, plugin.config.Dimension, nil); err != nil {
		t.Fatalf("CreateNamespace failed: %v", err)
	}

	// The first prompt cannot be embedded, so its response is written under the placeholder.
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no keys found for provider"}}
	})
	first := scopedTestContext(t, "")
	firstReq := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest("first prompt", 0.7, 50)}
	if _, sc, err := plugin.PreLLMHook(first, firstReq); err != nil || sc != nil {
		t.Fatalf("expected the first request to miss, got short-circuit=%v err=%v", sc, err)
	}
	firstRes := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
	}}
	if _, _, err := plugin.PostLLMHook(first, firstRes, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()

	// A different prompt embeds to a vector at cosine 0.9 from the placeholder (1, 0, 0), above
	// the configured 0.8 threshold.
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.9, 0.43589, 0}}}},
		}, nil
	})
	second := scopedTestContext(t, "")
	secondReq := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest("an unrelated second prompt", 0.7, 50)}
	_, sc, err := plugin.PreLLMHook(second, secondReq)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if sc != nil {
		t.Fatal("a different prompt was served the response stored under the placeholder vector")
	}
}

// A semantic-only request skips the direct lookup, so it has no direct cache ID and its entry would
// be stored under its own request ID, which no lookup reads. When its embedding also fails, no
// semantic search can find the entry either, so it must not be written at all, on any store.
func TestPostLLMHook_SkipsWriteWhenSemanticOnlyEmbeddingFails(t *testing.T) {
	stores := []struct {
		name  string
		build func(*observableStore) vectorstore.VectorStore
	}{
		{"store requiring vectors", func(base *observableStore) vectorstore.VectorStore {
			return &vectorRequiringStore{observableStore: base}
		}},
		{"store without vectors", func(base *observableStore) vectorstore.VectorStore { return base }},
	}
	for _, s := range stores {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", s.name, stream), func(t *testing.T) {
				base := newObservableStore()
				plugin := newTestPlugin(t, s.build(base))
				plugin.config.TTL = 5 * time.Minute
				plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
					return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no keys found for provider"}}
				})

				ctx := CreateContextWithCacheKeyAndType(t, "", CacheTypeSemantic)
				requestType := schemas.ChatCompletionRequest
				if stream {
					requestType = schemas.ChatCompletionStreamRequest
				}
				req := &schemas.BifrostRequest{RequestType: requestType, ChatRequest: CreateBasicChatRequest("hello", 0.7, 50)}
				if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
					t.Fatalf("expected a miss, got short-circuit=%v err=%v", sc, err)
				}
				requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)

				if stream {
					for i := 0; i < 2; i++ {
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, i == 1)
						if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(i, "chunk", nil), nil); err != nil {
							t.Fatalf("PostLLMHook failed for chunk %d: %v", i, err)
						}
					}
				} else {
					res := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
						ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
					}}
					if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
						t.Fatalf("PostLLMHook failed: %v", err)
					}
				}
				plugin.WaitForPendingOperations()

				base.mu.Lock()
				written := append([]string(nil), base.addIDs...)
				base.mu.Unlock()
				if len(written) != 0 {
					t.Fatalf("expected no cache write for a semantic-only request whose embedding failed, got writes under %v (request id %s)", written, requestID)
				}
				assertNoStreamAccumulator(t, plugin, ctx)
			})
		}
	}
}

func TestPostLLMHook_WritesWhenVectorRequiredAndEmbeddingPresent(t *testing.T) {
	base := newObservableStore()
	plugin := newTestPlugin(t, &vectorRequiringStore{observableStore: base})
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{
				Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}},
			}},
		}, nil
	})

	ctx := CreateContextWithCacheKey(t, "")
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("hello", 0.7, 50),
	}
	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}

	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	state := plugin.getCacheState(requestID)
	if state == nil || len(state.Embeddings) == 0 {
		t.Fatalf("expected embedding populated after successful generation, got %+v", state)
	}

	res := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
		},
	}
	if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()

	base.mu.Lock()
	defer base.mu.Unlock()
	if len(base.addIDs) != 1 {
		t.Fatalf("expected one cache write when embedding is present, got %d", len(base.addIDs))
	}
}

// -----------------------------------------------------------------------------
// PostLLMHook response ownership (issue #7233)
// -----------------------------------------------------------------------------

// TestPostLLMHook_ResponseOwnershipAfterReturn reproduces issue #7233: the
// async cache writer marshals the caller-owned *BifrostResponse after
// PostLLMHook returns, racing with core's raw-field cleanup (core/bifrost.go
// nils ExtraFields.RawRequest/RawResponse right after RunPostLLMHooks). The
// cache write must snapshot the response before PostLLMHook returns; the
// stored payload must contain the raw_response value that was present at
// hook time.
func TestPostLLMHook_ResponseOwnershipAfterReturn(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	ctx := CreateContextWithCacheKeyAndType(t, "ownership-unary", CacheTypeDirect)
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("ownership check", 0.7, 50),
	}
	if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	} else if sc != nil {
		t.Fatalf("expected miss, got short-circuit %+v", sc)
	}

	content := "stable snapshot"
	res := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role:    schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{ContentStr: &content},
						},
					},
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RawResponse: json.RawMessage(`{"synthetic":true}`),
			},
		},
	}
	if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}

	// Core performs this cleanup after RunPostLLMHooks returns (core/bifrost.go
	// onResult: extraField.RawResponse = nil when drop-raw is set). The async
	// writer must not observe it.
	res.ChatResponse.ExtraFields.RawResponse = nil

	plugin.WaitForPendingOperations()

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.addIDs) != 1 {
		t.Fatalf("expected one cache write, got %d", len(store.addIDs))
	}
	payload, _ := store.chunks[store.addIDs[0]].Properties["response"].(string)
	if !strings.Contains(payload, `"raw_response":{"synthetic":true}`) {
		t.Fatalf("async cache writer read the caller's response after raw-field cleanup; stored payload: %s", payload)
	}
}

// TestPostLLMHook_StreamChunkOwnershipAfterReturn is the streaming variant of
// issue #7233: the accumulator retains caller-owned chunk pointers across the
// whole stream and marshals them on the final chunk, so core's post-hook
// mutation of any earlier chunk corrupts (or races with) the cached entry.
func TestPostLLMHook_StreamChunkOwnershipAfterReturn(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	ctx := CreateContextWithCacheKeyAndType(t, "ownership-stream", CacheTypeDirect)
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("ownership stream check", 0.7, 50),
	}
	if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	} else if sc != nil {
		t.Fatalf("expected miss, got short-circuit %+v", sc)
	}

	first := newChatStreamChunk(0, "chunk zero", json.RawMessage(`{"chunk":0}`))
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
	if _, _, err := plugin.PostLLMHook(ctx, first, nil); err != nil {
		t.Fatalf("PostLLMHook failed for chunk 0: %v", err)
	}
	plugin.WaitForPendingOperations()

	// Core mutates the delivered chunk after the post-hook chain returns
	// (raw-field strip / PopulateExtraFields). The accumulator still holds
	// this pointer until the final chunk flushes.
	first.ChatResponse.ExtraFields.RawResponse = nil

	final := newChatStreamChunk(1, "chunk one", json.RawMessage(`{"chunk":1}`))
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, _, err := plugin.PostLLMHook(ctx, final, nil); err != nil {
		t.Fatalf("PostLLMHook failed for final chunk: %v", err)
	}
	// Same post-return cleanup on the final chunk, racing the async flush.
	final.ChatResponse.ExtraFields.RawResponse = nil

	plugin.WaitForPendingOperations()

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.addIDs) != 1 {
		t.Fatalf("expected one cache write for the flushed stream, got %d", len(store.addIDs))
	}
	chunks, ok := store.chunks[store.addIDs[0]].Properties["stream_chunks"].([]string)
	if !ok || len(chunks) != 2 {
		t.Fatalf("expected 2 cached stream chunks, got %v", store.chunks[store.addIDs[0]].Properties["stream_chunks"])
	}
	if !strings.Contains(chunks[0], `"raw_response":{"chunk":0}`) {
		t.Fatalf("cached chunk 0 lost raw_response after core's post-hook cleanup; cached: %s", chunks[0])
	}
	if !strings.Contains(chunks[1], `"raw_response":{"chunk":1}`) {
		t.Fatalf("cached final chunk lost raw_response after core's post-hook cleanup; cached: %s", chunks[1])
	}
}

// newChatStreamChunk builds one chat-completion stream chunk carrying the
// given delta text and chunk index. raw, when non-nil, is stamped as
// ExtraFields.RawResponse so tests can watch it survive (or not) into the
// cached payload.
func newChatStreamChunk(chunkIndex int, text string, raw json.RawMessage) *schemas.BifrostResponse {
	res := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
						Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &text},
					},
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionStreamRequest,
				ChunkIndex:  chunkIndex,
			},
		},
	}
	if raw != nil {
		res.ChatResponse.ExtraFields.RawResponse = raw
	}
	return res
}

// -----------------------------------------------------------------------------
// PostLLMHook write failure modes (issue #7450)
// -----------------------------------------------------------------------------

// capturingLogger records Warn and Error lines so tests can assert on what
// the plugin reports when a cache write is skipped or a panic is recovered.
type capturingLogger struct {
	mu       sync.Mutex
	warnings []string
	errors   []string
}

func (l *capturingLogger) Debug(string, ...any) {}
func (l *capturingLogger) Info(string, ...any)  {}
func (l *capturingLogger) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}
func (l *capturingLogger) Error(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprintf(msg, args...))
}
func (l *capturingLogger) Fatal(string, ...any)                   {}
func (l *capturingLogger) SetLevel(schemas.LogLevel)              {}
func (l *capturingLogger) SetOutputType(schemas.LoggerOutputType) {}
func (l *capturingLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func (l *capturingLogger) snapshot() (warnings, errors []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warnings...), append([]string(nil), l.errors...)
}

// panickingAddStore fails the async writer the way a broken cache backend
// would: Add panics instead of returning an error.
type panickingAddStore struct {
	*observableStore
}

func (s *panickingAddStore) Add(context.Context, string, string, []float32, map[string]interface{}) error {
	panic("cache store exploded")
}

// newLoggedTestPlugin wires a capturingLogger into a test plugin.
func newLoggedTestPlugin(t *testing.T, store vectorstore.VectorStore) (*Plugin, *capturingLogger) {
	t.Helper()
	logger := &capturingLogger{}
	plugin := newTestPlugin(t, store)
	plugin.logger = logger
	return plugin, logger
}

// newResponsesCacheResponse builds a minimal non-streaming Responses API
// response that PostLLMHook will try to cache.
func newResponsesCacheResponse(text string) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Object: "response",
			Model:  "gpt-4o",
			Output: []schemas.ResponsesMessage{{
				Content: &schemas.ResponsesMessageContent{ContentStr: &text},
			}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ResponsesRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
			},
		},
	}
}

// mustPreLLMHookMiss runs PreLLMHook and fails the test unless it was a
// clean cache miss, which is what the PostLLMHook write path expects.
func mustPreLLMHookMiss(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext, req *schemas.BifrostRequest) {
	t.Helper()
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if shortCircuit != nil {
		t.Fatalf("expected cache miss, got short-circuit %+v", shortCircuit)
	}
}

// waitForWriters drains the async writers with a deadline. An unrecovered
// panic aborts the whole test binary, so this cannot observe it directly;
// the deadline guards the other failure shape, a writer that never returns.
func waitForWriters(t *testing.T, plugin *Plugin) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		plugin.WaitForPendingOperations()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("async cache writer did not finish")
	}
}

func assertRecoveredWritePanicLogged(t *testing.T, logger *capturingLogger) {
	t.Helper()
	_, errors := logger.snapshot()
	if len(errors) != 1 {
		t.Fatalf("expected exactly one recovered-panic error log, got %v", errors)
	}
	if !strings.Contains(errors[0], "Semantic cache write panicked") || !strings.Contains(errors[0], "cache store exploded") {
		t.Fatalf("recovered panic was not reported: %s", errors[0])
	}
}

func assertNoCacheWrites(t *testing.T, store *observableStore) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.addIDs) != 0 {
		t.Fatalf("expected zero cache writes, got %d", len(store.addIDs))
	}
}

// TestPostLLMHook_SkipsWriteWhenResponseCannotBeMarshaled: a response that
// cannot be serialized is returned to the caller untouched, the write is
// skipped with a single warning, and cache_debug stays stamped so the miss
// remains observable.
func TestPostLLMHook_SkipsWriteWhenResponseCannotBeMarshaled(t *testing.T) {
	store := newObservableStore()
	plugin, logger := newLoggedTestPlugin(t, store)
	ctx := CreateContextWithCacheKey(t, "marshal-failure-unary")
	mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: CreateBasicResponsesRequest("What is Bifrost?", 0.1, 32),
	})

	res := newResponsesCacheResponse("should not be cached")
	// A channel has no JSON encoding, so serialization fails deterministically.
	res.ResponsesResponse.ExtraFields.RawResponse = make(chan int)

	got, bifrostErr, err := plugin.PostLLMHook(ctx, res, nil)
	if err != nil || bifrostErr != nil {
		t.Fatalf("PostLLMHook failed: err=%v bifrostErr=%v", err, bifrostErr)
	}
	if got != res {
		t.Fatal("serialization failure changed the response returned to the caller")
	}
	plugin.WaitForPendingOperations()

	assertNoCacheWrites(t, store)
	warnings, errors := logger.snapshot()
	if len(errors) != 0 {
		t.Fatalf("expected no error log, got %v", errors)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "failed to marshal response") {
		t.Fatalf("expected exactly one marshal warning, got %v", warnings)
	}
	if res.ResponsesResponse.ExtraFields.CacheDebug == nil {
		t.Fatal("expected cache_debug to stay stamped when the write is skipped")
	}
}

// TestPostLLMHook_StreamMarshalFailureWarnsOnceAndSkipsWrite: PostLLMHook
// runs once per chunk, so a stream whose chunks cannot be serialized must
// warn once, on the first failure, never reach the store, and leave no
// accumulator behind for the reaper.
func TestPostLLMHook_StreamMarshalFailureWarnsOnceAndSkipsWrite(t *testing.T) {
	store := newObservableStore()
	plugin, logger := newLoggedTestPlugin(t, store)
	ctx := CreateContextWithCacheKeyAndType(t, "marshal-failure-stream", CacheTypeDirect)
	mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("marshal failure stream", 0.7, 50),
	})

	for i, final := range []bool{false, true} {
		chunk := newChatStreamChunk(i, "unserializable", nil)
		chunk.ChatResponse.ExtraFields.RawResponse = make(chan int)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, final)
		if _, _, err := plugin.PostLLMHook(ctx, chunk, nil); err != nil {
			t.Fatalf("PostLLMHook failed for chunk %d: %v", i, err)
		}
	}
	plugin.WaitForPendingOperations()

	assertNoCacheWrites(t, store)
	assertNoStreamAccumulator(t, plugin, ctx)
	warnings, errors := logger.snapshot()
	if len(errors) != 0 {
		t.Fatalf("expected no error log, got %v", errors)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "failed to marshal response") {
		t.Fatalf("expected exactly one marshal warning (first failure only), got %v", warnings)
	}
}

// assertNoStreamAccumulator fails if the plugin still holds an accumulator
// for the request: a stream that will never be flushed must not linger for
// the reaper.
func assertNoStreamAccumulator(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext) {
	t.Helper()
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if state := plugin.resolveAttemptCacheState(ctx, requestID); state != nil {
		if key := state.accumulatorKey(requestID); key != "" {
			if _, ok := plugin.streamAccumulators.Load(key); ok {
				t.Fatalf("stream accumulator for request %s (%s) was not dropped", requestID, key)
			}
		}
		return
	}
	prefix := requestID + "#"
	plugin.streamAccumulators.Range(func(key, _ interface{}) bool {
		k, _ := key.(string)
		if k == requestID || strings.HasPrefix(k, prefix) {
			t.Fatalf("stream accumulator for request %s (%s) was not dropped", requestID, k)
		}
		return true
	})
}

// TestPostLLMHook_StreamWithUnserializableMiddleChunkIsNotCached: one lost
// chunk makes the whole replay wrong, so a stream in which any chunk fails
// to serialize must never be flushed, even when every other chunk (including
// the final one) serializes fine. The failure is reported once, with the
// failing chunk's error, and the accumulator is dropped on the final chunk.
func TestPostLLMHook_StreamWithUnserializableMiddleChunkIsNotCached(t *testing.T) {
	store := newObservableStore()
	plugin, logger := newLoggedTestPlugin(t, store)
	ctx := CreateContextWithCacheKeyAndType(t, "marshal-failure-middle-chunk", CacheTypeDirect)
	mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("middle chunk failure", 0.7, 50),
	})

	texts := []string{"chunk zero", "unserializable", "chunk two"}
	for i, text := range texts {
		chunk := newChatStreamChunk(i, text, nil)
		if i == 1 {
			chunk.ChatResponse.ExtraFields.RawResponse = make(chan int)
		}
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, i == len(texts)-1)
		if _, _, err := plugin.PostLLMHook(ctx, chunk, nil); err != nil {
			t.Fatalf("PostLLMHook failed for chunk %d: %v", i, err)
		}
	}
	plugin.WaitForPendingOperations()

	assertNoCacheWrites(t, store)
	assertNoStreamAccumulator(t, plugin, ctx)
	warnings, errors := logger.snapshot()
	if len(errors) != 0 {
		t.Fatalf("expected no error log, got %v", errors)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "failed to marshal response") {
		t.Fatalf("expected exactly one marshal warning for the failed chunk, got %v", warnings)
	}
}

// TestPostLLMHook_RecoversUnaryWriterPanic reproduces issue #7450's stated
// expectation: a cache write failure is logged and skipped, never fatal. A
// store that panics inside the async writer must not take the process down
// and must not leave writersWg hanging.
func TestPostLLMHook_RecoversUnaryWriterPanic(t *testing.T) {
	store := &panickingAddStore{observableStore: newObservableStore()}
	plugin, logger := newLoggedTestPlugin(t, store)
	ctx := CreateContextWithCacheKey(t, "writer-panic-unary")
	mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: CreateBasicResponsesRequest("What is Bifrost?", 0.1, 32),
	})

	res := newResponsesCacheResponse("writer panic")
	got, bifrostErr, err := plugin.PostLLMHook(ctx, res, nil)
	if err != nil || bifrostErr != nil {
		t.Fatalf("PostLLMHook failed: err=%v bifrostErr=%v", err, bifrostErr)
	}
	if got != res {
		t.Fatal("PostLLMHook returned a different response")
	}
	waitForWriters(t, plugin)

	assertRecoveredWritePanicLogged(t, logger)
}

// TestPostLLMHook_RecoversStreamFlushPanic is the streaming counterpart: the
// final-chunk flush runs on its own writer goroutine and gets the same
// recovery.
func TestPostLLMHook_RecoversStreamFlushPanic(t *testing.T) {
	store := &panickingAddStore{observableStore: newObservableStore()}
	plugin, logger := newLoggedTestPlugin(t, store)
	ctx := CreateContextWithCacheKeyAndType(t, "writer-panic-stream", CacheTypeDirect)
	mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("writer panic stream", 0.7, 50),
	})

	for i, final := range []bool{false, true} {
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, final)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(i, "chunk", nil), nil); err != nil {
			t.Fatalf("PostLLMHook failed for chunk %d: %v", i, err)
		}
	}
	waitForWriters(t, plugin)

	assertRecoveredWritePanicLogged(t, logger)
}

// backdateStreamAccumulator makes the request's accumulator look idle for
// longer than streamAccumulatorMaxAge, so the next reaper pass evicts it
// unless a chunk arrival has refreshed LastSeenAt since.
func backdateStreamAccumulator(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext) {
	t.Helper()
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	accKey := plugin.resolveAttemptCacheState(ctx, requestID).accumulatorKey(requestID)
	value, ok := plugin.streamAccumulators.Load(accKey)
	if !ok {
		t.Fatalf("no stream accumulator for request %s (%s) to backdate", requestID, accKey)
	}
	accumulator := value.(*StreamAccumulator)
	accumulator.mu.Lock()
	accumulator.LastSeenAt = time.Now().Add(-2 * streamAccumulatorMaxAge)
	accumulator.mu.Unlock()
}

// TestPostLLMHook_FailedStreamOutlivesReaperUntilFinalChunk: the reaper
// evicts accumulators idle for streamAccumulatorMaxAge, judged by
// LastSeenAt. A failed stream must keep refreshing that timestamp on every
// chunk arrival — the failing chunk itself and the good chunks after it —
// or a long stream loses its Failed marker mid-flight, the next chunk starts
// a clean accumulator, and the final chunk flushes a partial entry.
func TestPostLLMHook_FailedStreamOutlivesReaperUntilFinalChunk(t *testing.T) {
	const failingChunk = 1
	cases := []struct {
		name string
		// refreshingChunk is the chunk whose arrival alone must keep the
		// accumulator alive: LastSeenAt is backdated just before it and the
		// reaper runs right after it.
		refreshingChunk int
	}{
		{name: "FailingChunkRefreshes", refreshingChunk: failingChunk},
		{name: "LaterGoodChunkRefreshes", refreshingChunk: failingChunk + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newObservableStore()
			plugin, logger := newLoggedTestPlugin(t, store)
			ctx := CreateContextWithCacheKeyAndType(t, "failed-stream-reaper-"+tc.name, CacheTypeDirect)
			mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionStreamRequest,
				ChatRequest: CreateBasicChatRequest("failed stream outlives reaper", 0.7, 50),
			})

			texts := []string{"chunk zero", "unserializable", "chunk two", "chunk three"}
			for i, text := range texts {
				if i == tc.refreshingChunk {
					backdateStreamAccumulator(t, plugin, ctx)
				}
				chunk := newChatStreamChunk(i, text, nil)
				if i == failingChunk {
					chunk.ChatResponse.ExtraFields.RawResponse = make(chan int)
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, i == len(texts)-1)
				if _, _, err := plugin.PostLLMHook(ctx, chunk, nil); err != nil {
					t.Fatalf("PostLLMHook failed for chunk %d: %v", i, err)
				}
				if i == tc.refreshingChunk {
					plugin.cleanupOldStreamAccumulators()
				}
			}
			plugin.WaitForPendingOperations()

			assertNoCacheWrites(t, store)
			assertNoStreamAccumulator(t, plugin, ctx)
			warnings, errors := logger.snapshot()
			if len(errors) != 0 {
				t.Fatalf("expected no error log, got %v", errors)
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], "failed to marshal response") {
				t.Fatalf("expected exactly one marshal warning, got %v", warnings)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// CacheSkipKey (Go SDK / plugin zero-read, zero-embed, zero-write bypass)
// -----------------------------------------------------------------------------

type failingSkipStore struct {
	*observableStore
	getCalls     atomic.Int32
	nearestCalls atomic.Int32
	addCalls     atomic.Int32
}

func newFailingSkipStore() *failingSkipStore {
	return &failingSkipStore{observableStore: newObservableStore()}
}

func (s *failingSkipStore) GetChunk(ctx context.Context, ns string, id string) (vectorstore.SearchResult, error) {
	s.getCalls.Add(1)
	return vectorstore.SearchResult{}, errors.New("store GetChunk must not be called when skipped")
}

func (s *failingSkipStore) GetNearest(ctx context.Context, ns string, v []float32, q []vectorstore.Query, sf []string, th float64, lim int64) ([]vectorstore.SearchResult, error) {
	s.nearestCalls.Add(1)
	return nil, errors.New("store GetNearest must not be called when skipped")
}

func (s *failingSkipStore) Add(ctx context.Context, ns string, id string, e []float32, m map[string]interface{}) error {
	s.addCalls.Add(1)
	return errors.New("store Add must not be called when skipped")
}

func newDefaultKeySkipTestPlugin(t testing.TB, store vectorstore.VectorStore, embedCalls *atomic.Int32) *Plugin {
	t.Helper()
	cfg := getDefaultTestConfig()
	cfg.DefaultCacheKey = "default-shared-key"
	p := &Plugin{
		store:  store,
		config: cfg,
		logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		stopCh: make(chan struct{}),
	}
	p.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		if embedCalls != nil {
			embedCalls.Add(1)
		}
		return &schemas.BifrostEmbeddingResponse{
			Data:  []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
			Usage: &schemas.BifrostLLMUsage{TotalTokens: 9},
		}, nil
	})
	return p
}

func allSupportedSkipTestRequests() []struct {
	name string
	req  *schemas.BifrostRequest
	res  *schemas.BifrostResponse
} {
	prompt := "What is Bifrost?"
	speechReq := &schemas.BifrostSpeechRequest{
		Provider: schemas.OpenAI,
		Model:    "tts-1",
		Input:    &schemas.SpeechInput{Input: "hello"},
	}
	embedReq := CreateEmbeddingRequest([]string{"embed me"})
	transReq := &schemas.BifrostTranscriptionRequest{
		Provider: schemas.OpenAI,
		Model:    "whisper-1",
		Input:    &schemas.TranscriptionInput{File: []byte("audio-bytes")},
	}
	imgReq := &schemas.BifrostImageGenerationRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-image-1",
		Input:    &schemas.ImageGenerationInput{Prompt: "a lighthouse"},
	}
	textReq := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-3.5-turbo-instruct",
		Input:    &schemas.TextCompletionInput{PromptStr: bifrost.Ptr(prompt)},
	}
	chatReq := CreateBasicChatRequest(prompt, 0.7, 50)
	respReq := CreateBasicResponsesRequest(prompt, 0.7, 50)

	makeRes := func(rt schemas.RequestType) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType:            rt,
					Provider:               schemas.OpenAI,
					OriginalModelRequested: "gpt-4o-mini",
				},
			},
		}
	}

	return []struct {
		name string
		req  *schemas.BifrostRequest
		res  *schemas.BifrostResponse
	}{
		{"TextCompletionRequest", &schemas.BifrostRequest{RequestType: schemas.TextCompletionRequest, TextCompletionRequest: textReq}, makeRes(schemas.TextCompletionRequest)},
		{"TextCompletionStreamRequest", &schemas.BifrostRequest{RequestType: schemas.TextCompletionStreamRequest, TextCompletionRequest: textReq}, makeRes(schemas.TextCompletionStreamRequest)},
		{"ChatCompletionRequest", &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: chatReq}, makeRes(schemas.ChatCompletionRequest)},
		{"ChatCompletionStreamRequest", &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: chatReq}, makeRes(schemas.ChatCompletionStreamRequest)},
		{"ResponsesRequest", &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: respReq}, makeRes(schemas.ResponsesRequest)},
		{"ResponsesStreamRequest", &schemas.BifrostRequest{RequestType: schemas.ResponsesStreamRequest, ResponsesRequest: respReq}, makeRes(schemas.ResponsesStreamRequest)},
		{"WebSocketResponsesRequest", &schemas.BifrostRequest{RequestType: schemas.WebSocketResponsesRequest, ResponsesRequest: respReq}, makeRes(schemas.WebSocketResponsesRequest)},
		{"SpeechRequest", &schemas.BifrostRequest{RequestType: schemas.SpeechRequest, SpeechRequest: speechReq}, makeRes(schemas.SpeechRequest)},
		{"SpeechStreamRequest", &schemas.BifrostRequest{RequestType: schemas.SpeechStreamRequest, SpeechRequest: speechReq}, makeRes(schemas.SpeechStreamRequest)},
		{"EmbeddingRequest", &schemas.BifrostRequest{RequestType: schemas.EmbeddingRequest, EmbeddingRequest: embedReq}, makeRes(schemas.EmbeddingRequest)},
		{"TranscriptionRequest", &schemas.BifrostRequest{RequestType: schemas.TranscriptionRequest, TranscriptionRequest: transReq}, makeRes(schemas.TranscriptionRequest)},
		{"TranscriptionStreamRequest", &schemas.BifrostRequest{RequestType: schemas.TranscriptionStreamRequest, TranscriptionRequest: transReq}, makeRes(schemas.TranscriptionStreamRequest)},
		{"ImageGenerationRequest", &schemas.BifrostRequest{RequestType: schemas.ImageGenerationRequest, ImageGenerationRequest: imgReq}, makeRes(schemas.ImageGenerationRequest)},
		{"ImageGenerationStreamRequest", &schemas.BifrostRequest{RequestType: schemas.ImageGenerationStreamRequest, ImageGenerationRequest: imgReq}, makeRes(schemas.ImageGenerationStreamRequest)},
	}
}

func TestCacheSkipKey_SkipsAllSupportedRequestTypes(t *testing.T) {
	cases := allSupportedSkipTestRequests()
	if len(cases) != 14 {
		t.Fatalf("expected 14 supported request types, got %d", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !isSemanticCacheSupportedRequestType(tc.req.RequestType) {
				t.Fatalf("request type %s must be supported", tc.req.RequestType)
			}
			store := newFailingSkipStore()
			var embedCalls atomic.Int32
			plugin := newDefaultKeySkipTestPlugin(t, store, &embedCalls)

			ctx := newBaseTestContext()
			ctx.SetValue(CacheSkipKey, true)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)

			gotReq, sc, err := plugin.PreLLMHook(ctx, tc.req)
			if err != nil || sc != nil || gotReq != tc.req {
				t.Fatalf("PreLLMHook unexpected result: sc=%v err=%v", sc, err)
			}
			if _, ok := schemas.CacheLookupFromContext(ctx); ok {
				t.Fatal("expected no CacheLookup recorded when CacheSkipKey is true")
			}
			reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
			if plugin.getCacheState(reqID) != nil {
				t.Fatal("expected no cacheState created when CacheSkipKey is true")
			}

			gotRes, bifrostErr, err := plugin.PostLLMHook(ctx, tc.res, nil)
			if err != nil || bifrostErr != nil || gotRes != tc.res {
				t.Fatalf("PostLLMHook unexpected result: bifrostErr=%v err=%v", bifrostErr, err)
			}
			plugin.WaitForPendingOperations()

			if got := tc.res.GetExtraFields().CacheDebug; got != nil {
				t.Fatalf("expected nil CacheDebug on skipped request, got %+v", got)
			}
			if store.getCalls.Load() != 0 || store.nearestCalls.Load() != 0 || store.addCalls.Load() != 0 || embedCalls.Load() != 0 {
				t.Fatalf("expected zero store/embedding calls, got get=%d nearest=%d add=%d embed=%d",
					store.getCalls.Load(), store.nearestCalls.Load(), store.addCalls.Load(), embedCalls.Load())
			}
		})
	}
}

func TestCacheSkipKey_FreshContextLeavesUserValuesUntouched(t *testing.T) {
	store := newFailingSkipStore()
	plugin := newDefaultKeySkipTestPlugin(t, store, nil)
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("fresh ctx skip", 0.7, 50),
	}
	parent := context.WithValue(context.Background(), CacheSkipKey, true)
	parent = context.WithValue(parent, schemas.BifrostContextKeyRequestID, "bench-req-skip")
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
		t.Fatalf("PreLLMHook failed: sc=%v err=%v", sc, err)
	}
	if len(ctx.GetUserValues()) != 0 {
		t.Fatalf("expected fresh BifrostContext userValues to remain untouched, got %v", ctx.GetUserValues())
	}
	if store.getCalls.Load() != 0 || store.nearestCalls.Load() != 0 {
		t.Fatalf("expected zero store reads, got get=%d nearest=%d", store.getCalls.Load(), store.nearestCalls.Load())
	}
}

func TestCacheSkipKey_NonTrueValuesDoNotSkip(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  any
	}{
		{"false", false},
		{"string_true", "true"},
		{"int_one", 1},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newObservableStore()
			var embedCalls atomic.Int32
			plugin := newDefaultKeySkipTestPlugin(t, store, &embedCalls)

			ctx := newBaseTestContext()
			if tc.val != nil {
				ctx.SetValue(CacheSkipKey, tc.val)
			}
			req := &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: CreateBasicChatRequest("non-true skip value", 0.7, 50),
			}
			if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
				t.Fatalf("PreLLMHook failed: %v", err)
			}
			reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
			if plugin.getCacheState(reqID) == nil {
				t.Fatalf("expected caching to engage for CacheSkipKey=%v", tc.val)
			}
			if _, ok := schemas.CacheLookupFromContext(ctx); !ok {
				t.Fatalf("expected CacheLookup recorded for CacheSkipKey=%v", tc.val)
			}
			if plugin.shouldSkipCacheWrite(ctx) {
				t.Fatalf("expected shouldSkipCacheWrite=false for CacheSkipKey=%v", tc.val)
			}
		})
	}
}

func TestCacheSkipKey_FallbackClearsStaleStateLookupAndMetadata(t *testing.T) {
	t.Run("skipped fallback clears primary lookup, metadata, state, and accumulator", func(t *testing.T) {
		store := &semanticFilterStore{observableStore: newObservableStore()}
		var embedCalls atomic.Int32
		plugin := newDefaultKeySkipTestPlugin(t, store, &embedCalls)
		plugin.config.Dimension = 3

		ctx := newBaseTestContext()
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		req := &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("fallback isolation", 0.7, 50),
		}

		// Attempt 1 runs semantic lookup, populates state + CacheLookup + CacheMetadata, buffers chunk 0, then fails.
		if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
			t.Fatalf("attempt 1 PreLLMHook failed: sc=%v err=%v", sc, err)
		}
		if embedCalls.Load() != 1 {
			t.Fatalf("expected 1 embedding call on attempt 1, got %d", embedCalls.Load())
		}
		ctx.SetValue(schemas.BifrostContextKeyCacheMetadata, &schemas.BifrostCacheMetadata{
			CacheHit:     false,
			ProviderUsed: bifrost.Ptr("openai"),
			ModelUsed:    bifrost.Ptr("text-embedding-3-small"),
			InputTokens:  bifrost.Ptr(9),
		})
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "preamble", nil), nil); err != nil {
			t.Fatalf("attempt 1 chunk 0 PostLLMHook failed: %v", err)
		}
		if _, _, err := plugin.PostLLMHook(ctx, nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "attempt 1 failed"}}); err != nil {
			t.Fatalf("attempt 1 error PostLLMHook failed: %v", err)
		}
		if _, ok := schemas.CacheLookupFromContext(ctx); !ok {
			t.Fatal("expected CacheLookup present from attempt 1 before fallback")
		}

		// Attempt 2 sets CacheSkipKey=true on the same fallback context.
		ctx.SetValue(CacheSkipKey, true)
		if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
			t.Fatalf("attempt 2 PreLLMHook failed: sc=%v err=%v", sc, err)
		}
		if embedCalls.Load() != 1 {
			t.Fatalf("expected no additional embedding call on skipped fallback, got %d", embedCalls.Load())
		}
		if _, ok := schemas.CacheLookupFromContext(ctx); ok {
			t.Fatal("expected CacheLookup cleared on skipped fallback")
		}
		if ctx.Value(schemas.BifrostContextKeyCacheMetadata) != nil {
			t.Fatal("expected CacheMetadata cleared on skipped fallback")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared on skipped fallback")
		}
		assertNoStreamAccumulator(t, plugin, ctx)

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		finalChunk := newChatStreamChunk(1, "fallback answer", nil)
		if _, _, err := plugin.PostLLMHook(ctx, finalChunk, nil); err != nil {
			t.Fatalf("attempt 2 PostLLMHook failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if finalChunk.GetExtraFields().CacheDebug != nil {
			t.Fatalf("expected nil CacheDebug on skipped fallback response, got %+v", finalChunk.GetExtraFields().CacheDebug)
		}
		assertNoCacheWrites(t, store.observableStore)
	})

	t.Run("fallback that drops CacheKey without DefaultCacheKey does not stamp primary embedding metadata", func(t *testing.T) {
		store := &semanticFilterStore{observableStore: newObservableStore()}
		var embedCalls atomic.Int32
		plugin := newDefaultKeySkipTestPlugin(t, store, &embedCalls)
		plugin.config.DefaultCacheKey = ""
		plugin.config.Dimension = 3

		ctx := newBaseTestContext()
		ctx.SetValue(CacheKey, "primary-key")
		req := &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: CreateBasicChatRequest("fallback drops key", 0.7, 50),
		}
		if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
			t.Fatalf("attempt 1 PreLLMHook failed: sc=%v err=%v", sc, err)
		}
		ctx.ClearValue(CacheKey)
		if _, sc, err := plugin.PreLLMHook(ctx, req); err != nil || sc != nil {
			t.Fatalf("attempt 2 PreLLMHook failed: sc=%v err=%v", sc, err)
		}
		if _, ok := schemas.CacheLookupFromContext(ctx); ok {
			t.Fatal("expected CacheLookup cleared when fallback drops CacheKey")
		}
		res := newResponsesCacheResponse("fallback ok")
		res.ResponsesResponse.ExtraFields.RequestType = schemas.ChatCompletionRequest
		if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
			t.Fatalf("attempt 2 PostLLMHook failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if res.GetExtraFields().CacheDebug != nil {
			t.Fatalf("expected nil CacheDebug when fallback dropped CacheKey, got %+v", res.GetExtraFields().CacheDebug)
		}
		assertNoCacheWrites(t, store.observableStore)
	})
}

func TestCacheSkipKey_LateMidStreamAndErrorPaths(t *testing.T) {
	t.Run("unary late skip stamps cache_debug, skips write, clears state", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "late-unary", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType:      schemas.ResponsesRequest,
			ResponsesRequest: CreateBasicResponsesRequest("late unary", 0.1, 32),
		})
		ctx.SetValue(CacheSkipKey, true)
		res := newResponsesCacheResponse("late unary reply")
		if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
			t.Fatalf("PostLLMHook failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if res.GetExtraFields().CacheDebug == nil || res.GetExtraFields().CacheDebug.CacheHit {
			t.Fatalf("expected cache_debug miss telemetry preserved on late skip, got %+v", res.GetExtraFields().CacheDebug)
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared after unary PostLLMHook")
		}
		assertNoCacheWrites(t, store)
	})

	t.Run("stream skip before chunk 0 then cleared on chunk 1 never creates accumulator or writes", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "late-stream-toggle-0", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("stream toggle 0", 0.7, 50),
		})

		ctx.SetValue(CacheSkipKey, true)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}
		assertNoStreamAccumulator(t, plugin, ctx)

		ctx.ClearValue(CacheSkipKey)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(1, "c1", nil), nil); err != nil {
			t.Fatalf("chunk 1 failed: %v", err)
		}
		assertNoStreamAccumulator(t, plugin, ctx)

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		finalChunk := newChatStreamChunk(2, "c2", nil)
		if _, _, err := plugin.PostLLMHook(ctx, finalChunk, nil); err != nil {
			t.Fatalf("chunk 2 failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if finalChunk.GetExtraFields().CacheDebug == nil {
			t.Fatal("expected cache_debug stamped on final chunk")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared on final chunk")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("stream skip mid-stream after buffered chunks then cleared drops accumulator immediately", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "late-stream-mid", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("stream mid", 0.7, 50),
		})

		for i := 0; i < 2; i++ {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
			if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(i, fmt.Sprintf("c%d", i), nil), nil); err != nil {
				t.Fatalf("chunk %d failed: %v", i, err)
			}
		}
		accKey := plugin.resolveAttemptCacheState(ctx, reqID).accumulatorKey(reqID)
		if _, exists := plugin.streamAccumulators.Load(accKey); !exists {
			t.Fatal("expected accumulator after buffering chunks 0..1")
		}

		ctx.SetValue(CacheSkipKey, true)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(2, "c2", nil), nil); err != nil {
			t.Fatalf("chunk 2 failed: %v", err)
		}
		assertNoStreamAccumulator(t, plugin, ctx)

		ctx.ClearValue(CacheSkipKey)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(3, "c3", nil), nil); err != nil {
			t.Fatalf("chunk 3 failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared on final chunk")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("stream skip only on final chunk deletes buffered accumulator and skips write", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "late-stream-final", CacheTypeDirect)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("stream final", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}
		ctx.SetValue(CacheSkipKey, true)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(1, "c1", nil), nil); err != nil {
			t.Fatalf("chunk 1 failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("StreamControl.SkipStream chunk with CacheSkipKey stays sticky for subsequent chunks", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "skip-stream-ctrl", CacheTypeDirect)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("skip stream ctrl", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}
		ctx.SetValue(CacheSkipKey, true)
		skipErr := &schemas.BifrostError{
			StreamControl: &schemas.StreamControl{SkipStream: bifrost.Ptr(true)},
		}
		if _, _, err := plugin.PostLLMHook(ctx, nil, skipErr); err != nil {
			t.Fatalf("skip-stream chunk failed: %v", err)
		}
		assertNoStreamAccumulator(t, plugin, ctx)

		ctx.ClearValue(CacheSkipKey)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(1, "c1", nil), nil); err != nil {
			t.Fatalf("final chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("final StreamControl.SkipStream chunk with CacheSkipKey releases attempt state immediately", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "final-skip-stream-with-flag", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("final skip stream flag", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}

		ctx.SetValue(CacheSkipKey, true)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		skipErr := &schemas.BifrostError{
			StreamControl: &schemas.StreamControl{SkipStream: bifrost.Ptr(true)},
		}
		if _, _, err := plugin.PostLLMHook(ctx, nil, skipErr); err != nil {
			t.Fatalf("final skip-stream chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if plugin.getBoundCacheState(ctx) != nil {
			t.Fatal("expected bound cacheState cleared on final skipped chunk")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheStates entry cleared on final skipped chunk")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("final StreamControl.SkipStream chunk without CacheSkipKey releases attempt state and buffered chunks", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "final-skip-stream-no-flag", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("final skip stream no flag", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		skipErr := &schemas.BifrostError{
			StreamControl: &schemas.StreamControl{SkipStream: bifrost.Ptr(true)},
		}
		if _, _, err := plugin.PostLLMHook(ctx, nil, skipErr); err != nil {
			t.Fatalf("final skip-stream chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if plugin.getBoundCacheState(ctx) != nil {
			t.Fatal("expected bound cacheState cleared on final skipped chunk")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheStates entry cleared on final skipped chunk")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("terminal stream error clears cacheState and buffered accumulator immediately", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		ctx := CreateContextWithCacheKeyAndType(t, "terminal-err-cleanup", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("terminal err", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}
		termErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "stream reset"}}
		if _, _, err := plugin.PostLLMHook(ctx, nil, termErr); err != nil {
			t.Fatalf("terminal error hook failed: %v", err)
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared on terminal error")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})

	t.Run("removing CacheKey mid-stream without CacheSkipKey still stamps telemetry and cleans state", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		plugin.config.DefaultCacheKey = ""
		ctx := CreateContextWithCacheKeyAndType(t, "dropped-key-mid-stream", CacheTypeDirect)
		reqID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		mustPreLLMHookMiss(t, plugin, ctx, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("dropped key", 0.7, 50),
		})

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctx, newChatStreamChunk(0, "c0", nil), nil); err != nil {
			t.Fatalf("chunk 0 failed: %v", err)
		}
		ctx.ClearValue(CacheKey)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		finalChunk := newChatStreamChunk(1, "c1", nil)
		if _, _, err := plugin.PostLLMHook(ctx, finalChunk, nil); err != nil {
			t.Fatalf("chunk 1 failed: %v", err)
		}
		plugin.WaitForPendingOperations()
		if finalChunk.GetExtraFields().CacheDebug == nil {
			t.Fatal("expected cache_debug stamped even when CacheKey was removed before PostLLMHook")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected cacheState cleared on final chunk")
		}
		assertNoStreamAccumulator(t, plugin, ctx)
		assertNoCacheWrites(t, store)
	})
}

func TestCacheSkipKey_ConcurrentSameRequestID(t *testing.T) {
	store := newObservableStore()
	plugin := newTestPlugin(t, store)
	const sharedID = "caller-supplied-duplicate-id"

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyRequestID, sharedID)
				ctx.SetValue(CacheKey, "shared-id-key")
				ctx.SetValue(CacheTypeKey, CacheTypeDirect)
				req := &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionStreamRequest,
					ChatRequest: CreateBasicChatRequest(fmt.Sprintf("concurrent-%d-%d", id, i), 0.7, 50),
				}
				_, _, _ = plugin.PreLLMHook(ctx, req)
				if (id+i)%2 == 0 {
					ctx.SetValue(CacheSkipKey, true)
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				_, _, _ = plugin.PostLLMHook(ctx, newChatStreamChunk(0, "a", nil), nil)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				_, _, _ = plugin.PostLLMHook(ctx, newChatStreamChunk(1, "b", nil), nil)
			}
		}(g)
	}
	wg.Wait()
	plugin.WaitForPendingOperations()
}

func TestCacheSkipKey_OverlappingStreamsWithSharedRequestID(t *testing.T) {
	t.Run("mid-stream skip stays sticky when overlapping stream reuses request ID", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		const sharedID = "shared-overlap-id"

		newSharedCtx := func() *schemas.BifrostContext {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, sharedID)
			ctx.SetValue(CacheKey, "overlap-key")
			ctx.SetValue(CacheTypeKey, CacheTypeDirect)
			return ctx
		}

		ctxA := newSharedCtx()
		mustPreLLMHookMiss(t, plugin, ctxA, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("overlap prompt A", 0.7, 50),
		})
		stateA := plugin.getCacheState(sharedID)
		if stateA == nil || stateA.DirectCacheID == "" {
			t.Fatal("expected stream A DirectCacheID")
		}
		directIDA := stateA.DirectCacheID

		// Stream A buffers an initial chunk, then skips mid-stream.
		ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctxA, newChatStreamChunk(0, "a0", nil), nil); err != nil {
			t.Fatalf("stream A chunk 0 failed: %v", err)
		}
		ctxA.SetValue(CacheSkipKey, true)
		if _, _, err := plugin.PostLLMHook(ctxA, newChatStreamChunk(1, "a1", nil), nil); err != nil {
			t.Fatalf("stream A chunk 1 failed: %v", err)
		}

		// Stream B starts with the same caller-supplied request ID and buffers chunk 0.
		ctxB := newSharedCtx()
		mustPreLLMHookMiss(t, plugin, ctxB, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("overlap prompt B", 0.7, 50),
		})
		stateB := plugin.getCacheState(sharedID)
		if stateB == nil || stateB.DirectCacheID == "" || stateB.DirectCacheID == directIDA {
			t.Fatalf("expected distinct stream B DirectCacheID, got %v vs %s", stateB, directIDA)
		}
		directIDB := stateB.DirectCacheID

		ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctxB, newChatStreamChunk(0, "b0", nil), nil); err != nil {
			t.Fatalf("stream B chunk 0 failed: %v", err)
		}

		// Stream A clears CacheSkipKey before its final chunk; its sticky skip must still hold
		// and must not flush or disturb stream B.
		ctxA.ClearValue(CacheSkipKey)
		ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctxA, newChatStreamChunk(2, "a2", nil), nil); err != nil {
			t.Fatalf("stream A final chunk failed: %v", err)
		}

		// Stream B finishes and must persist its own intact 2-chunk entry.
		ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctxB, newChatStreamChunk(1, "b1", nil), nil); err != nil {
			t.Fatalf("stream B final chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()

		store.mu.Lock()
		writtenIDs := append([]string(nil), store.addIDs...)
		entryB, hasB := store.chunks[directIDB]
		store.mu.Unlock()

		if len(writtenIDs) != 1 || writtenIDs[0] != directIDB {
			t.Fatalf("expected only stream B (%s) to be stored, got writes %v (stream A=%s)", directIDB, writtenIDs, directIDA)
		}
		if !hasB {
			t.Fatalf("expected stored entry for stream B (%s)", directIDB)
		}
		rawChunks, ok := entryB.Properties["stream_chunks"].([]string)
		if !ok || len(rawChunks) != 2 {
			t.Fatalf("expected stream B to have 2 chunks, got %T %v", entryB.Properties["stream_chunks"], entryB.Properties["stream_chunks"])
		}
		for i, raw := range rawChunks {
			if strings.Contains(raw, `"a0"`) || strings.Contains(raw, `"a1"`) || strings.Contains(raw, `"a2"`) {
				t.Fatalf("stream B chunk %d was polluted with stream A content: %s", i, raw)
			}
		}
		if !strings.Contains(rawChunks[0], `"b0"`) || !strings.Contains(rawChunks[1], `"b1"`) {
			t.Fatalf("expected stream B chunks b0 and b1, got %v", rawChunks)
		}
		assertNoStreamAccumulator(t, plugin, ctxA)
		if plugin.getCacheState(sharedID) != nil {
			t.Fatal("expected cacheState to be cleared after both streams completed")
		}
	})

	t.Run("PreLLMHook skip does not steal or disturb overlapping stream with same request ID", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		const sharedID = "shared-overlap-preskip-id"

		newSharedCtx := func() *schemas.BifrostContext {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, sharedID)
			ctx.SetValue(CacheKey, "overlap-key")
			ctx.SetValue(CacheTypeKey, CacheTypeDirect)
			return ctx
		}

		ctxB := newSharedCtx()
		mustPreLLMHookMiss(t, plugin, ctxB, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("overlap preskip B", 0.7, 50),
		})
		directIDB := plugin.getCacheState(sharedID).DirectCacheID

		ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctxB, newChatStreamChunk(0, "b0", nil), nil); err != nil {
			t.Fatalf("stream B chunk 0 failed: %v", err)
		}

		// Stream A skips in PreLLMHook while Stream B is in flight with the same request ID.
		ctxA := newSharedCtx()
		ctxA.SetValue(CacheSkipKey, true)
		if _, sc, err := plugin.PreLLMHook(ctxA, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("overlap preskip A", 0.7, 50),
		}); err != nil || sc != nil {
			t.Fatalf("stream A PreLLMHook unexpected result: sc=%v err=%v", sc, err)
		}
		ctxA.ClearValue(CacheSkipKey)
		ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		chunkA := newChatStreamChunk(0, "a0", nil)
		if _, _, err := plugin.PostLLMHook(ctxA, chunkA, nil); err != nil {
			t.Fatalf("stream A PostLLMHook failed: %v", err)
		}
		if chunkA.GetExtraFields().CacheDebug != nil {
			t.Fatalf("expected skipped stream A to have nil CacheDebug, got %+v", chunkA.GetExtraFields().CacheDebug)
		}

		// Stream B finishes and must still persist its intact 2-chunk entry.
		ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctxB, newChatStreamChunk(1, "b1", nil), nil); err != nil {
			t.Fatalf("stream B final chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()

		store.mu.Lock()
		writtenIDs := append([]string(nil), store.addIDs...)
		entryB, hasB := store.chunks[directIDB]
		store.mu.Unlock()

		if len(writtenIDs) != 1 || writtenIDs[0] != directIDB || !hasB {
			t.Fatalf("expected only stream B (%s) stored, got %v", directIDB, writtenIDs)
		}
		rawChunks, ok := entryB.Properties["stream_chunks"].([]string)
		if !ok || len(rawChunks) != 2 || !strings.Contains(rawChunks[0], `"b0"`) || !strings.Contains(rawChunks[1], `"b1"`) {
			t.Fatalf("expected intact stream B chunks [b0, b1], got %v", rawChunks)
		}
		assertNoStreamAccumulator(t, plugin, ctxB)
		if plugin.getCacheState(sharedID) != nil {
			t.Fatal("expected cacheState to be cleared after stream B completed")
		}
	})

	t.Run("skipped stream A final chunk stores nothing when stream B completes lookup before A finishes", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)
		const sharedID = "shared-overlap-no-b-chunks-id"

		newSharedCtx := func() *schemas.BifrostContext {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, sharedID)
			ctx.SetValue(CacheKey, "overlap-key")
			ctx.SetValue(CacheTypeKey, CacheTypeDirect)
			return ctx
		}

		// 1. Stream A completes lookup and sets CacheSkipKey=true on chunk 0.
		ctxA := newSharedCtx()
		mustPreLLMHookMiss(t, plugin, ctxA, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("coderabbit step 1 A", 0.7, 50),
		})
		ctxA.SetValue(CacheSkipKey, true)
		ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(ctxA, newChatStreamChunk(0, "a0", nil), nil); err != nil {
			t.Fatalf("stream A chunk 0 failed: %v", err)
		}

		// 2. Stream B completes a cache miss with the same request ID (no chunks yet).
		ctxB := newSharedCtx()
		mustPreLLMHookMiss(t, plugin, ctxB, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("coderabbit step 2 B", 0.7, 50),
		})

		// 3. Stream A clears CacheSkipKey before its final chunk.
		ctxA.ClearValue(CacheSkipKey)
		ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if _, _, err := plugin.PostLLMHook(ctxA, newChatStreamChunk(1, "a1", nil), nil); err != nil {
			t.Fatalf("stream A final chunk failed: %v", err)
		}
		plugin.WaitForPendingOperations()

		// 4. Stream A must have stored nothing at all, and stream B's state stays intact.
		assertNoCacheWrites(t, store)
		assertNoStreamAccumulator(t, plugin, ctxA)
		if plugin.getCacheState(sharedID) == nil {
			t.Fatal("expected stream B cacheState to remain intact while B is still in flight")
		}
	})

	t.Run("overlapping non-skipped streams sharing request ID replay intact chunks in direct and semantic mode", func(t *testing.T) {
		for _, mode := range []string{"direct", "semantic"} {
			t.Run(mode, func(t *testing.T) {
				store := &inMemorySemanticStore{observableStore: newObservableStore()}
				cfg := &Config{Dimension: 2, TTL: 5 * time.Minute, VectorStoreNamespace: "overlap-" + mode}
				if mode == "semantic" {
					cfg.Provider = schemas.OpenAI
					cfg.EmbeddingModel = "text-embedding-3-small"
					cfg.Threshold = 0.85
				}
				rawPlugin, err := Init(context.Background(), cfg, bifrost.NewDefaultLogger(schemas.LogLevelError), store)
				if err != nil {
					t.Fatalf("Init failed: %v", err)
				}
				plugin := rawPlugin.(*Plugin)
				t.Cleanup(func() { _ = plugin.Cleanup() })
				if mode == "semantic" {
					plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
						text := ""
						if req != nil && len(req.Input) > 0 && len(req.Input[0].Content) > 0 && req.Input[0].Content[0].Text != nil {
							text = *req.Input[0].Content[0].Text
						}
						vec := []float64{1, 0}
						if strings.Contains(text, "beta") {
							vec = []float64{0, 1}
						}
						return &schemas.BifrostEmbeddingResponse{
							Data:  []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: vec}}},
							Usage: &schemas.BifrostLLMUsage{TotalTokens: 3},
						}, nil
					})
				}

				const sharedID = "shared-http-overlap-id"
				newCtx := func(reqID string) *schemas.BifrostContext {
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					ctx.SetValue(schemas.BifrostContextKeyRequestID, reqID)
					ctx.SetValue(CacheKey, "overlap-non-skipped-"+mode)
					if mode == "direct" {
						ctx.SetValue(CacheTypeKey, CacheTypeDirect)
					}
					return ctx
				}

				reqA := &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionStreamRequest,
					ChatRequest: CreateBasicChatRequest("alpha prompt", 0.7, 50),
				}
				reqB := &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionStreamRequest,
					ChatRequest: CreateBasicChatRequest("beta prompt", 0.7, 50),
				}

				ctxA := newCtx(sharedID)
				mustPreLLMHookMiss(t, plugin, ctxA, reqA)
				ctxB := newCtx(sharedID)
				mustPreLLMHookMiss(t, plugin, ctxB, reqB)

				makeChunk := func(req *schemas.BifrostRequest, idx int, text string) *schemas.BifrostResponse {
					chunk := newChatStreamChunk(idx, text, nil)
					chunk.ChatResponse.ExtraFields.Provider = req.ChatRequest.Provider
					chunk.ChatResponse.ExtraFields.OriginalModelRequested = req.ChatRequest.Model
					return chunk
				}

				// Interleave chunks from both non-skipped streams sharing the same request ID.
				ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				if _, _, err := plugin.PostLLMHook(ctxA, makeChunk(reqA, 0, "a0"), nil); err != nil {
					t.Fatalf("stream A chunk 0 failed: %v", err)
				}
				ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				if _, _, err := plugin.PostLLMHook(ctxB, makeChunk(reqB, 0, "b0"), nil); err != nil {
					t.Fatalf("stream B chunk 0 failed: %v", err)
				}
				ctxA.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				if _, _, err := plugin.PostLLMHook(ctxA, makeChunk(reqA, 1, "a1"), nil); err != nil {
					t.Fatalf("stream A final chunk failed: %v", err)
				}
				ctxB.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				if _, _, err := plugin.PostLLMHook(ctxB, makeChunk(reqB, 1, "b1"), nil); err != nil {
					t.Fatalf("stream B final chunk failed: %v", err)
				}
				plugin.WaitForPendingOperations()

				collectReplay := func(req *schemas.BifrostRequest, wantHitType CacheType) []string {
					rctx := newCtx("replay-" + mode + "-" + string(wantHitType))
					_, sc, err := plugin.PreLLMHook(rctx, req)
					if err != nil {
						t.Fatalf("replay PreLLMHook failed: %v", err)
					}
					if sc == nil || sc.Stream == nil {
						t.Fatalf("expected cached stream replay (%s), got %+v", wantHitType, sc)
					}
					var got []string
					var lastHitType *string
					for chunk := range sc.Stream {
						if chunk.BifrostChatResponse != nil && len(chunk.BifrostChatResponse.Choices) > 0 && chunk.BifrostChatResponse.Choices[0].ChatStreamResponseChoice != nil && chunk.BifrostChatResponse.Choices[0].ChatStreamResponseChoice.Delta != nil && chunk.BifrostChatResponse.Choices[0].ChatStreamResponseChoice.Delta.Content != nil {
							got = append(got, *chunk.BifrostChatResponse.Choices[0].ChatStreamResponseChoice.Delta.Content)
						}
						if chunk.BifrostChatResponse != nil && chunk.BifrostChatResponse.ExtraFields.CacheDebug != nil {
							lastHitType = chunk.BifrostChatResponse.ExtraFields.CacheDebug.HitType
						}
					}
					if lastHitType == nil || *lastHitType != string(wantHitType) {
						t.Fatalf("expected hit_type=%s, got %v", wantHitType, lastHitType)
					}
					return got
				}

				wantType := CacheTypeDirect
				replayReqA := reqA
				replayReqB := reqB
				if mode == "semantic" {
					wantType = CacheTypeSemantic
					replayReqA = &schemas.BifrostRequest{
						RequestType: schemas.ChatCompletionStreamRequest,
						ChatRequest: CreateBasicChatRequest("alpha paraphrase", 0.7, 50),
					}
					replayReqB = &schemas.BifrostRequest{
						RequestType: schemas.ChatCompletionStreamRequest,
						ChatRequest: CreateBasicChatRequest("beta paraphrase", 0.7, 50),
					}
				}

				if gotA := collectReplay(replayReqA, wantType); !reflect.DeepEqual(gotA, []string{"a0", "a1"}) {
					t.Fatalf("stream A replay chunks = %v, want [a0 a1]", gotA)
				}
				if gotB := collectReplay(replayReqB, wantType); !reflect.DeepEqual(gotB, []string{"b0", "b1"}) {
					t.Fatalf("stream B replay chunks = %v, want [b0 b1]", gotB)
				}
			})
		}
	})

	t.Run("child context derived from live parent stream does not disturb parent state or accumulator", func(t *testing.T) {
		for _, childMode := range []string{"child_miss", "child_skip", "child_post_only"} {
			t.Run(childMode, func(t *testing.T) {
				store := newObservableStore()
				plugin := newTestPlugin(t, store)

				parentCtx := CreateContextWithCacheKeyAndType(t, "parent-child-isolation", CacheTypeDirect)
				parentReq := &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionStreamRequest,
					ChatRequest: CreateBasicChatRequest("parent live stream "+childMode, 0.7, 50),
				}
				mustPreLLMHookMiss(t, plugin, parentCtx, parentReq)
				parentState := plugin.getBoundCacheState(parentCtx)
				if parentState == nil || parentState.DirectCacheID == "" {
					t.Fatal("expected parent DirectCacheID")
				}
				parentDirectID := parentState.DirectCacheID

				// Parent stream buffers chunk 0 and stays in flight.
				parentCtx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				if _, _, err := plugin.PostLLMHook(parentCtx, newChatStreamChunk(0, "p0", nil), nil); err != nil {
					t.Fatalf("parent chunk 0 failed: %v", err)
				}

				// Derive a child BifrostContext from the live parent streaming context.
				childCtx := schemas.NewBifrostContext(parentCtx, schemas.NoDeadline)
				childCtx.SetValue(schemas.BifrostContextKeyRequestID, "child-req-"+childMode)
				childReq := &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionRequest,
					ChatRequest: CreateBasicChatRequest("child nested request "+childMode, 0.7, 50),
				}
				childRes := &schemas.BifrostResponse{
					ChatResponse: &schemas.BifrostChatResponse{
						Choices:     []schemas.BifrostResponseChoice{{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr("child-ok")}}}}},
						ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o-mini"},
					},
				}

				switch childMode {
				case "child_miss":
					mustPreLLMHookMiss(t, plugin, childCtx, childReq)
					if _, _, err := plugin.PostLLMHook(childCtx, childRes, nil); err != nil {
						t.Fatalf("child PostLLMHook failed: %v", err)
					}
				case "child_skip":
					childCtx.SetValue(CacheSkipKey, true)
					if _, sc, err := plugin.PreLLMHook(childCtx, childReq); err != nil || sc != nil {
						t.Fatalf("child skip PreLLMHook unexpected result: sc=%v err=%v", sc, err)
					}
					if _, _, err := plugin.PostLLMHook(childCtx, childRes, nil); err != nil {
						t.Fatalf("child skip PostLLMHook failed: %v", err)
					}
					if childRes.GetExtraFields().CacheDebug != nil {
						t.Fatalf("expected nil CacheDebug on skipped child, got %+v", childRes.GetExtraFields().CacheDebug)
					}
				case "child_post_only":
					// Simulates an earlier plugin short-circuiting child before semanticcache.PreLLMHook.
					if _, _, err := plugin.PostLLMHook(childCtx, childRes, nil); err != nil {
						t.Fatalf("child post-only PostLLMHook failed: %v", err)
					}
					if childRes.GetExtraFields().CacheDebug != nil {
						t.Fatalf("expected nil CacheDebug when child never ran PreLLMHook, got %+v", childRes.GetExtraFields().CacheDebug)
					}
				}

				// Parent stream finishes via a plugin-scoped context delegating to parentCtx.
				scopeName := "semantic_cache"
				parentScoped := parentCtx.WithPluginScope(&scopeName)
				defer parentScoped.ReleasePluginScope()
				parentScoped.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				if _, _, err := plugin.PostLLMHook(parentScoped, newChatStreamChunk(1, "p1", nil), nil); err != nil {
					t.Fatalf("parent final chunk failed: %v", err)
				}
				plugin.WaitForPendingOperations()

				// Parent's cached entry must contain BOTH p0 and p1 (p0 must not have been deleted by child).
				store.mu.Lock()
				entry, ok := store.chunks[parentDirectID]
				store.mu.Unlock()
				if !ok {
					t.Fatalf("expected parent stream entry %s to be stored", parentDirectID)
				}
				rawChunks, ok := entry.Properties["stream_chunks"].([]string)
				if !ok || len(rawChunks) != 2 || !strings.Contains(rawChunks[0], `"p0"`) || !strings.Contains(rawChunks[1], `"p1"`) {
					t.Fatalf("expected parent stream chunks [p0, p1], got %v", rawChunks)
				}
			})
		}
	})

	t.Run("same-root plugin-scoped fallback still clears prior attempt state and accumulator", func(t *testing.T) {
		store := newObservableStore()
		plugin := newTestPlugin(t, store)

		rootCtx := CreateContextWithCacheKeyAndType(t, "same-root-scope-fallback", CacheTypeDirect)
		reqID, _ := rootCtx.Value(schemas.BifrostContextKeyRequestID).(string)
		scopeName := "semantic_cache"

		scope1 := rootCtx.WithPluginScope(&scopeName)
		mustPreLLMHookMiss(t, plugin, scope1, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("fallback scoped attempt 1", 0.7, 50),
		})
		scope1.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := plugin.PostLLMHook(scope1, newChatStreamChunk(0, "attempt1", nil), nil); err != nil {
			t.Fatalf("attempt 1 chunk 0 failed: %v", err)
		}
		scope1.ReleasePluginScope()

		scope2 := rootCtx.WithPluginScope(&scopeName)
		defer scope2.ReleasePluginScope()
		scope2.SetValue(CacheSkipKey, true)
		if _, sc, err := plugin.PreLLMHook(scope2, &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionStreamRequest,
			ChatRequest: CreateBasicChatRequest("fallback scoped attempt 2", 0.7, 50),
		}); err != nil || sc != nil {
			t.Fatalf("attempt 2 PreLLMHook unexpected result: sc=%v err=%v", sc, err)
		}

		if plugin.getBoundCacheState(rootCtx) != nil {
			t.Fatal("expected prior bound state cleared by same-root scoped fallback")
		}
		if plugin.getCacheState(reqID) != nil {
			t.Fatal("expected prior cacheStates entry cleared by same-root scoped fallback")
		}
		assertNoStreamAccumulator(t, plugin, rootCtx)
	})
}

type inMemorySemanticStore struct {
	*observableStore
}

func (s *inMemorySemanticStore) GetNearest(_ context.Context, _ string, v []float32, queries []vectorstore.Query, _ []string, threshold float64, limit int64) ([]vectorstore.SearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var results []vectorstore.SearchResult
	for i, id := range s.addIDs {
		entry, ok := s.chunks[id]
		if !ok || i >= len(s.addEmbeddings) {
			continue
		}
		matched := true
		for _, q := range queries {
			if q.Operator == vectorstore.QueryOperatorEqual && fmt.Sprint(entry.Properties[q.Field]) != fmt.Sprint(q.Value) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		emb := s.addEmbeddings[i]
		if len(emb) != len(v) {
			continue
		}
		var dot float64
		for j := range v {
			dot += float64(v[j]) * float64(emb[j])
		}
		if dot >= threshold {
			score := dot
			res := entry
			res.Score = &score
			results = append(results, res)
			if limit > 0 && int64(len(results)) >= limit {
				break
			}
		}
	}
	return results, nil
}

func TestCacheState_LazyStreamKeyOnlyForStreams(t *testing.T) {
	store := newObservableStore()
	plugin := newTestPlugin(t, store)

	// 1. Ordinary unary miss must not allocate a streamKey.
	unaryReq := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("lazy stream key unary", 0.7, 50),
	}
	ctxMiss := CreateContextWithCacheKeyAndType(t, "lazy-unary", CacheTypeDirect)
	mustPreLLMHookMiss(t, plugin, ctxMiss, unaryReq)
	if state := plugin.getBoundCacheState(ctxMiss); state == nil || state.streamKey != "" {
		t.Fatalf("expected empty streamKey on unary miss before PostLLMHook, got %+v", state)
	}
	if got := plugin.nextAttemptID.Load(); got != 0 {
		t.Fatalf("expected nextAttemptID=0 after unary PreLLMHook miss, got %d", got)
	}
	unaryRes := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices:     []schemas.BifrostResponseChoice{{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr("ok")}}}}},
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o-mini"},
		},
	}
	if _, _, err := plugin.PostLLMHook(ctxMiss, unaryRes, nil); err != nil {
		t.Fatalf("unary PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()
	if got := plugin.nextAttemptID.Load(); got != 0 {
		t.Fatalf("expected nextAttemptID=0 after unary PostLLMHook, got %d", got)
	}

	// 2. Direct cache hit must not allocate a streamKey.
	ctxHit := CreateContextWithCacheKeyAndType(t, "lazy-unary", CacheTypeDirect)
	_, sc, err := plugin.PreLLMHook(ctxHit, unaryReq)
	if err != nil || sc == nil || sc.Response == nil {
		t.Fatalf("expected direct cache hit, got sc=%+v err=%v", sc, err)
	}
	if got := plugin.nextAttemptID.Load(); got != 0 {
		t.Fatalf("expected nextAttemptID=0 on direct cache hit, got %d", got)
	}
	if _, _, err := plugin.PostLLMHook(ctxHit, sc.Response, nil); err != nil {
		t.Fatalf("direct hit PostLLMHook failed: %v", err)
	}
	if got := plugin.nextAttemptID.Load(); got != 0 {
		t.Fatalf("expected nextAttemptID=0 after direct hit PostLLMHook, got %d", got)
	}

	// 3. Stream miss allocates streamKey lazily only when PostLLMHook creates an accumulator,
	//    and reuses that key across subsequent chunks of the same stream.
	ctxStream := CreateContextWithCacheKeyAndType(t, "lazy-stream", CacheTypeDirect)
	mustPreLLMHookMiss(t, plugin, ctxStream, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: CreateBasicChatRequest("lazy stream key stream", 0.7, 50),
	})
	if state := plugin.getBoundCacheState(ctxStream); state == nil || state.streamKey != "" {
		t.Fatalf("expected empty streamKey on stream miss before first chunk, got %+v", state)
	}
	if got := plugin.nextAttemptID.Load(); got != 0 {
		t.Fatalf("expected nextAttemptID=0 before stream buffers a chunk, got %d", got)
	}

	ctxStream.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
	if _, _, err := plugin.PostLLMHook(ctxStream, newChatStreamChunk(0, "c0", nil), nil); err != nil {
		t.Fatalf("stream chunk 0 failed: %v", err)
	}
	state := plugin.getBoundCacheState(ctxStream)
	if state == nil || state.streamKey == "" {
		t.Fatalf("expected non-empty streamKey after first buffered chunk, got %+v", state)
	}
	if got := plugin.nextAttemptID.Load(); got != 1 {
		t.Fatalf("expected nextAttemptID=1 after first buffered chunk, got %d", got)
	}
	firstKey := state.streamKey

	ctxStream.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, _, err := plugin.PostLLMHook(ctxStream, newChatStreamChunk(1, "c1", nil), nil); err != nil {
		t.Fatalf("stream final chunk failed: %v", err)
	}
	if state.streamKey != firstKey || plugin.nextAttemptID.Load() != 1 {
		t.Fatalf("expected final chunk to reuse streamKey %q (attemptID=%d)", firstKey, plugin.nextAttemptID.Load())
	}
	plugin.WaitForPendingOperations()
}

type skipSetterPlugin struct {
	name     string
	setInPre bool // false => set in PreRequestHook; true => set in PreLLMHook
}

func (p *skipSetterPlugin) GetName() string { return p.name }
func (p *skipSetterPlugin) PreRequestHook(ctx *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	if !p.setInPre {
		ctx.SetValue(CacheSkipKey, true)
	}
	return nil
}
func (p *skipSetterPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if p.setInPre {
		ctx.SetValue(CacheSkipKey, true)
	}
	return req, nil, nil
}
func (p *skipSetterPlugin) PostLLMHook(_ *schemas.BifrostContext, res *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return res, err, nil
}
func (p *skipSetterPlugin) Cleanup() error { return nil }

type offlineDummyAccount struct {
	BaseAccount
}

func (a *offlineDummyAccount) GetKeysForProvider(_ context.Context, _ schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{
		ID:     "offline-dummy-key",
		Value:  *schemas.NewSecretVar("sk-offline-test"),
		Models: schemas.WhiteList{"*"},
		Weight: 1.0,
	}}, nil
}

func TestSkipKey_SetByAnotherPlugin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setInPre bool
	}{
		{"PreRequestHook", false},
		{"EarlierPreLLMHook", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFailingSkipStore()
			var embedCalls atomic.Int32
			cachePlugin := newDefaultKeySkipTestPlugin(t, store, &embedCalls)
			defer cachePlugin.Cleanup()

			mockerPlugin, err := mocker.Init(mocker.MockerConfig{
				Enabled: true,
				Rules: []mocker.MockRule{{
					Name:        "offline-chat",
					Enabled:     true,
					Probability: 1.0,
					Conditions:  mocker.Conditions{},
					Responses: []mocker.Response{{
						Type:    mocker.ResponseTypeSuccess,
						Content: &mocker.SuccessResponse{Message: "mocked offline answer"},
					}},
				}},
			})
			if err != nil {
				t.Fatalf("mocker.Init failed: %v", err)
			}

			client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
				Account: &offlineDummyAccount{},
				LLMPlugins: []schemas.LLMPlugin{
					&skipSetterPlugin{name: "skip_setter_" + tc.name, setInPre: tc.setInPre},
					cachePlugin,
					mockerPlugin,
				},
				Logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
			})
			if err != nil {
				t.Fatalf("bifrost.Init failed: %v", err)
			}
			defer client.Shutdown()

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := client.ChatCompletionRequest(ctx, CreateBasicChatRequest("What is Bifrost?", 0.7, 50))
			if bifrostErr != nil {
				t.Fatalf("ChatCompletionRequest failed: %v", bifrostErr)
			}
			if resp == nil || len(resp.Choices) == 0 {
				t.Fatalf("expected non-empty mocked response, got %+v", resp)
			}
			cachePlugin.WaitForPendingOperations()

			if resp.ExtraFields.CacheDebug != nil {
				t.Fatalf("expected nil CacheDebug when skipped by plugin, got %+v", resp.ExtraFields.CacheDebug)
			}
			if store.getCalls.Load() != 0 || store.nearestCalls.Load() != 0 || store.addCalls.Load() != 0 || embedCalls.Load() != 0 {
				t.Fatalf("expected zero store/embedding calls, got get=%d nearest=%d add=%d embed=%d",
					store.getCalls.Load(), store.nearestCalls.Load(), store.addCalls.Load(), embedCalls.Load())
			}
		})
	}
}

func BenchmarkPreLLMHook_CacheSkipKey(b *testing.B) {
	store := newFailingSkipStore()
	plugin := newDefaultKeySkipTestPlugin(b, store, nil)
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("benchmark skip", 0.7, 50),
	}
	parent := context.WithValue(context.Background(), CacheSkipKey, true)
	parent = context.WithValue(parent, schemas.BifrostContextKeyRequestID, "bench-req-skip")
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPostLLMHook_CacheSkipKey(b *testing.B) {
	plugin := newDefaultKeySkipTestPlugin(b, newFailingSkipStore(), nil)
	ctx := newBaseTestContext()
	ctx.SetValue(CacheSkipKey, true)
	res := newResponsesCacheResponse("benchmark post skip")
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPostLLMHook_NoSkipMiss(b *testing.B) {
	store := newObservableStore()
	plugin := newDefaultKeySkipTestPlugin(b, store, nil)
	req := &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: CreateBasicResponsesRequest("benchmark no skip miss", 0.1, 32),
	}
	ctx := newBaseTestContext()
	ctx.SetValue(CacheTypeKey, CacheTypeDirect)
	ctx.SetValue(CacheNoStoreKey, true)
	res := newResponsesCacheResponse("benchmark miss response")
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
			b.Fatal(err)
		}
		if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPrePostLLMHook_DirectHit(b *testing.B) {
	store := newObservableStore()
	plugin := newDefaultKeySkipTestPlugin(b, store, nil)
	plugin.config.TTL = 5 * time.Minute
	req := &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: CreateBasicResponsesRequest("benchmark direct hit", 0.1, 32),
	}
	seedCtx := newBaseTestContext()
	seedCtx.SetValue(CacheTypeKey, CacheTypeDirect)
	if _, _, err := plugin.PreLLMHook(seedCtx, req); err != nil {
		b.Fatal(err)
	}
	if _, _, err := plugin.PostLLMHook(seedCtx, newResponsesCacheResponse("cached answer"), nil); err != nil {
		b.Fatal(err)
	}
	plugin.WaitForPendingOperations()

	ctx := newBaseTestContext()
	ctx.SetValue(CacheTypeKey, CacheTypeDirect)
	b.ReportAllocs()
	for b.Loop() {
		_, sc, err := plugin.PreLLMHook(ctx, req)
		if err != nil || sc == nil || sc.Response == nil {
			b.Fatalf("expected direct hit, got sc=%v err=%v", sc, err)
		}
		if _, _, err := plugin.PostLLMHook(ctx, sc.Response, nil); err != nil {
			b.Fatal(err)
		}
	}
}
