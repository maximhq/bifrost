package logging

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

func errorWithRawPayloads() *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: false,
		Error:          &schemas.ErrorField{Message: "provider rejected request"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawRequest:  map[string]any{"messages": "RAW_REQUEST_MARKER"},
			RawResponse: map[string]any{"body": "RAW_RESPONSE_MARKER"},
		},
	}
}

// Regression test: logstore's SerializeFields serializes ErrorDetailsParsed
// into ErrorDetails on write. If the parsed field holds the unsanitized error,
// raw request/response payloads reach the store even when content logging is
// disabled.
func TestSanitizedErrorDetailsSurviveSerializeFields(t *testing.T) {
	entry := &logstore.Log{ID: "req-1"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), false, false)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest != nil ||
		entry.ErrorDetailsParsed.ExtraFields.RawResponse != nil {
		t.Error("ErrorDetailsParsed should not retain raw payloads when content logging is disabled")
	}

	// Simulate the DB write path (BeforeCreate calls SerializeFields).
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") ||
		strings.Contains(entry.ErrorDetails, "RAW_RESPONSE_MARKER") {
		t.Error("serialized ErrorDetails must not contain raw payloads when content logging is disabled")
	}
	if !strings.Contains(entry.ErrorDetails, "provider rejected request") {
		t.Error("serialized ErrorDetails should still contain the error message")
	}
}

// When content logging and raw storage are both enabled, raw payloads are
// intentionally preserved.
func TestRawErrorDetailsPreservedWhenEnabled(t *testing.T) {
	entry := &logstore.Log{ID: "req-2"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), true, true)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest == nil {
		t.Error("raw payloads should be preserved when content logging and raw storage are enabled")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if !strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") {
		t.Error("serialized ErrorDetails should contain raw payloads when explicitly enabled")
	}
}

func TestSanitizeErrorForLoggingNilError(t *testing.T) {
	entry := &logstore.Log{ID: "req-3"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(nil, false, false)
	if entry.ErrorDetailsParsed != nil {
		t.Error("nil error should leave ErrorDetailsParsed nil")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if entry.ErrorDetails != "" {
		t.Error("nil error should leave ErrorDetails empty")
	}
}

// MCPToolLog counterpart: same sanitization semantics through its own
// SerializeFields.
func TestSanitizedMCPErrorDetailsSurviveSerializeFields(t *testing.T) {
	entry := &logstore.MCPToolLog{ID: "mcp-1"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), false, false)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest != nil ||
		entry.ErrorDetailsParsed.ExtraFields.RawResponse != nil {
		t.Error("ErrorDetailsParsed should not retain raw payloads when content logging is disabled")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") {
		t.Error("serialized ErrorDetails must not contain raw payloads when content logging is disabled")
	}
	if !strings.Contains(entry.ErrorDetails, "provider rejected request") {
		t.Error("serialized ErrorDetails should still contain the error message")
	}
}

// Update-path regression: updateLogEntry must sanitize UpdateLogData.ErrorDetails
// before SerializeFields copies it into the error_details column update.
func TestUpdateLogEntrySanitizesErrorDetails(t *testing.T) {
	store := newTestStore(t)
	plugin := &LoggerPlugin{
		store:  store,
		logger: testLogger{},
	}

	requestID := "req-err-update"
	initial := &InitialLogData{
		Object:   "chat_completion",
		Provider: "openai",
		Model:    "gpt-4o-mini",
	}
	if err := plugin.insertInitialLogEntry(context.Background(), requestID, "", time.Now().UTC(), 0, nil, initial); err != nil {
		t.Fatalf("insertInitialLogEntry() error = %v", err)
	}

	update := &UpdateLogData{
		Status:       "error",
		ErrorDetails: errorWithRawPayloads(),
	}
	if err := plugin.updateLogEntry(context.Background(), requestID, "", "", 10, "", "", "", "", 0, nil, "", update, false); err != nil {
		t.Fatalf("updateLogEntry() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), requestID)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if strings.Contains(logEntry.ErrorDetails, "RAW_REQUEST_MARKER") ||
		strings.Contains(logEntry.ErrorDetails, "RAW_RESPONSE_MARKER") {
		t.Errorf("stored error_details must not contain raw payloads when content logging is disabled, got %q", logEntry.ErrorDetails)
	}
	if !strings.Contains(logEntry.ErrorDetails, "provider rejected request") {
		t.Errorf("stored error_details should still contain the error message, got %q", logEntry.ErrorDetails)
	}
}

// TestSanitizedErrorCopiesFallbackRoutingStrings: a logged error keeps copies
// of the fallback routing strings (primary provider and model, server-side
// fallback model), never the caller's strings, which can point into the
// decoded request or response body.
func TestSanitizedErrorCopiesFallbackRoutingStrings(t *testing.T) {
	body := "openai gpt-4o claude-fallback"
	primaryProvider, primaryModel := schemas.ModelProvider(body[:6]), body[7:13]
	err := errorWithRawPayloads()
	err.ExtraFields.RoutingInfo.PrimaryProvider = &primaryProvider
	err.ExtraFields.RoutingInfo.PrimaryModel = &primaryModel
	fallback := body[14:]
	err.ExtraFields.RoutingInfo.ServerSideFallbackModel = &fallback
	got := sanitizeErrorForLogging(err, false, false).ExtraFields.RoutingInfo
	if got.PrimaryProvider == nil || *got.PrimaryProvider != primaryProvider || unsafe.StringData(string(*got.PrimaryProvider)) == unsafe.StringData(body) {
		t.Fatalf("primary provider %v must be a copy", got.PrimaryProvider)
	}
	if got.PrimaryModel == nil || *got.PrimaryModel != primaryModel || unsafe.StringData(*got.PrimaryModel) == unsafe.StringData(primaryModel) {
		t.Fatalf("primary model %v must be a copy", got.PrimaryModel)
	}
	if got.ServerSideFallbackModel == nil || *got.ServerSideFallbackModel != fallback || unsafe.StringData(*got.ServerSideFallbackModel) == unsafe.StringData(fallback) {
		t.Fatal("the server-side fallback model must be a copy")
	}
	if *err.ExtraFields.RoutingInfo.PrimaryModel != primaryModel {
		t.Fatal("the caller's error must be left as it was")
	}
}

// TestOwnUsageStringsCopiesIterationStrings: the per-pass usage of a row keeps
// copies of each pass's type and model, so a queued row does not keep the
// decoded response body alive.
func TestOwnUsageStringsCopiesIterationStrings(t *testing.T) {
	body := "message claude-fallback"
	kind, model := body[:7], body[8:]
	iterations := []schemas.ResponsesResponseUsage{{Type: &kind, Model: &model}, {}}
	usage := ownUsageStrings(&schemas.BifrostLLMUsage{Iterations: iterations})
	got := usage.Iterations[0]
	if got.Type == nil || *got.Type != kind || unsafe.StringData(*got.Type) == unsafe.StringData(body) {
		t.Fatal("the iteration type must be a copy")
	}
	if got.Model == nil || *got.Model != model || unsafe.StringData(*got.Model) == unsafe.StringData(model) {
		t.Fatal("the iteration model must be a copy")
	}
	if iterations[0].Type != &kind || iterations[0].Model != &model {
		t.Fatal("the caller's iterations must be left as they were")
	}
	if usage.Iterations[1].Type != nil || usage.Iterations[1].Model != nil {
		t.Fatal("an iteration without strings must stay without them")
	}
}

// pointsInto reports whether s's bytes lie inside buf's.
func pointsInto(s, buf string) bool {
	if len(s) == 0 || len(buf) == 0 {
		return false
	}
	start, end := uintptr(unsafe.Pointer(unsafe.StringData(buf))), uintptr(unsafe.Pointer(unsafe.StringData(buf)))+uintptr(len(buf))
	at := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return at >= start && at < end
}

// TestSanitizedErrorCopiesItsDecodedStrings: a logged error keeps copies of the
// strings decoded from the provider's error body (the outer type, a string
// param) and of its billed usage, so a short value does not keep a large
// decoded response alive.
func TestSanitizedErrorCopiesItsDecodedStrings(t *testing.T) {
	body := "invalid_request messages[0].content claude-billed " + strings.Repeat("x", 1<<20)
	kind, param, model := body[:15], body[16:35], body[36:49]
	err := errorWithRawPayloads()
	err.Type = &kind
	err.Error.Param = param
	err.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{Iterations: []schemas.ResponsesResponseUsage{{Model: &model}}}
	got := sanitizeErrorForLogging(err, false, false)
	if got.Type == nil || *got.Type != kind || pointsInto(*got.Type, body) {
		t.Fatal("the error type must be a copy")
	}
	if p, ok := got.Error.Param.(string); !ok || p != param || pointsInto(p, body) {
		t.Fatalf("the error param %v must be a copy", got.Error.Param)
	}
	billed := got.ExtraFields.BilledUsage
	if billed == nil || billed == err.ExtraFields.BilledUsage || *billed.Iterations[0].Model != model || pointsInto(*billed.Iterations[0].Model, body) {
		t.Fatal("the billed usage must be an owned copy")
	}
	if err.Error.Param != param || *err.ExtraFields.BilledUsage.Iterations[0].Model != model {
		t.Fatal("the caller's error must be left as it was")
	}
}

// TestOwnUsageStringsCopiesNestedUsage: nested passes and the tool usage of a
// pass keep copies of their model and container names.
func TestOwnUsageStringsCopiesNestedUsage(t *testing.T) {
	body := "inner-model image-model container-a " + strings.Repeat("x", 1<<20)
	inner, image, container := body[:11], body[12:23], body[24:35]
	usage := ownUsageStrings(&schemas.BifrostLLMUsage{Iterations: []schemas.ResponsesResponseUsage{{
		Iterations: []schemas.ResponsesResponseUsage{{Model: &inner}},
		ToolUsage:  &schemas.ToolUsage{ImageGenModel: image, ContainerSessions: map[string]int{container: 1}},
	}}})
	pass := usage.Iterations[0]
	if m := pass.Iterations[0].Model; m == nil || *m != inner || pointsInto(*m, body) {
		t.Fatal("a nested pass's model must be a copy")
	}
	if pass.ToolUsage.ImageGenModel != image || pointsInto(pass.ToolUsage.ImageGenModel, body) {
		t.Fatal("a pass's image model must be a copy")
	}
	if pass.ToolUsage.ContainerSessions[container] != 1 || len(pass.ToolUsage.ContainerSessions) != 1 {
		t.Fatalf("a pass's container sessions must be kept: %v", pass.ToolUsage.ContainerSessions)
	}
	for name := range pass.ToolUsage.ContainerSessions {
		if pointsInto(name, body) {
			t.Fatal("a pass's container names must be copies")
		}
	}
}

// TestToolCallNamesDoNotKeepTheResponseAlive: with content logging off a row
// still records the tool call names; they are copies, so rows built from
// large tool-calling responses retain about what they are charged, not the
// decoded responses.
func TestToolCallNamesDoNotKeepTheResponseAlive(t *testing.T) {
	const rows = 50
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"` + strings.Repeat("a", 500<<10) + `"}}]}}]}`)
	before := retainedHeap()
	keep := make([]*logstore.Log, 0, rows)
	charged := 0
	for i := 0; i < rows; i++ {
		var resp schemas.BifrostChatResponse
		if err := sonic.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		entry := &logstore.Log{ID: fmt.Sprint(i)}
		applyToolCallsToEntry(entry, collectToolCalls(resp.Choices[0].Message, nil), false)
		charged += chargeOf(&writeQueueEntry{log: entry})
		keep = append(keep, entry)
	}
	retained := int64(retainedHeap()) - int64(before)
	if keep[0].ToolCallNames[0] != "lookup" {
		t.Fatalf("names %v", keep[0].ToolCallNames)
	}
	if retained > int64(4*charged)+(1<<20) {
		t.Fatalf("%d rows charged %d bytes retain %d: the names keep the decoded responses alive", rows, charged, retained)
	}
	runtime.KeepAlive(keep)
}

// TestContentDisabledHooksCopyBodyStrings: with content logging off, the rows
// the real hooks queue hold copies of every string taken from a request,
// response or error body (the served fallback model, fallback attempts, the
// agent name, the attempt trail's fail reason, the MCP tool name and server
// label), so a queued row keeps no body alive.
func TestContentDisabledHooksCopyBodyStrings(t *testing.T) {
	body := "claude-fallback openai gpt-4o provider-said key-1 too-many-requests agent-x client-y lookup client-search " + strings.Repeat("x", 1<<20)
	slice := func(sub string) string {
		i := strings.Index(body, sub)
		return body[i : i+len(sub)]
	}
	newPlugin := func(t *testing.T) *LoggerPlugin {
		p := policyTestPlugin(t, boolPtr(true), nil, false)
		p.writerConfig = (&logstore.WriterConfig{}).WithDefaults()
		p.writeQueue = make(chan *writeQueueEntry, 4)
		p.ctx = context.Background()
		return p
	}
	text := "hello"
	chat := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI, Model: "gpt-4o", Params: &schemas.ChatParameters{},
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
	}}
	t.Run("response", func(t *testing.T) {
		p := newPlugin(t)
		ctx := policyCtx(false, nil)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "copies-response")
		if _, _, err := p.PreLLMHook(ctx, chat); err != nil {
			t.Fatal(err)
		}
		served := slice("claude-fallback")
		resp := &schemas.BifrostChatResponse{ID: "r", Model: "gpt-4o"}
		resp.ExtraFields.RequestType, resp.ExtraFields.Provider = schemas.ChatCompletionRequest, schemas.OpenAI
		resp.ExtraFields.RoutingInfo.ServerSideFallbackModel = &served
		requested, hit := slice("gpt-4o"), "direct"
		resp.ExtraFields.CacheDebug = &schemas.BifrostCacheMetadata{CacheHit: true, HitType: &hit, RequestedModel: &requested}
		if _, _, err := p.PostLLMHook(ctx, &schemas.BifrostResponse{ChatResponse: resp}, nil); err != nil {
			t.Fatal(err)
		}
		entry := <-p.writeQueue
		if m := entry.log.ServerSideFallbackModel; m == nil || *m != served || pointsInto(*m, body) {
			t.Fatal("the served fallback model must be a copy")
		}
		if c := entry.log.CacheDebugParsed; c == nil || !c.CacheHit || c.RequestedModel == nil || *c.RequestedModel != requested || pointsInto(*c.RequestedModel, body) || c == resp.ExtraFields.CacheDebug {
			t.Fatal("the cache hit's metadata must be a copy of the response's")
		}
	})
	t.Run("error", func(t *testing.T) {
		p := newPlugin(t)
		ctx := policyCtx(false, nil)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "copies-error")
		reason := slice("too-many-requests")
		ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{{Attempt: 1, KeyID: "key-1", FailReason: &reason}})
		if _, _, err := p.PreLLMHook(ctx, chat); err != nil {
			t.Fatal(err)
		}
		status := 429
		bifrostErr := &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "failed"}, ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI,
			FallbackAttempts: []schemas.FallbackAttempt{{Provider: schemas.ModelProvider(slice("openai")), Model: slice("gpt-4o"), Message: slice("provider-said")}},
			A2AAgentName:     slice("agent-x"), MCPClientName: slice("client-y"), MCPToolName: slice("lookup"),
			NativeErrorResponse: []byte(body),
		}}
		if _, _, err := p.PostLLMHook(ctx, nil, bifrostErr); err != nil {
			t.Fatal(err)
		}
		entry := <-p.writeQueue
		logged := entry.log.ErrorDetailsParsed
		if logged == nil || len(logged.ExtraFields.FallbackAttempts) != 1 {
			t.Fatal("the logged error must keep its fallback attempts")
		}
		a := logged.ExtraFields.FallbackAttempts[0]
		for name, v := range map[string][2]string{"attempt provider": {string(a.Provider), "openai"}, "attempt model": {a.Model, "gpt-4o"}, "attempt message": {a.Message, "provider-said"}, "agent name": {logged.ExtraFields.A2AAgentName, "agent-x"}} {
			if v[0] != v[1] {
				t.Errorf("the %s is %q, want %q", name, v[0], v[1])
			}
			if pointsInto(v[0], body) {
				t.Errorf("the %s points into the body", name)
			}
		}
		if logged.ExtraFields.NativeErrorResponse != nil || len(bifrostErr.ExtraFields.NativeErrorResponse) != len(body) {
			t.Error("the logged error must shed the provider's native body, the original keep it")
		}
		if logged.ExtraFields.MCPToolName != "" || logged.ExtraFields.MCPClientName != "" {
			t.Error("the unserialized MCP names must not be kept on the logged error")
		}
		if bifrostErr.ExtraFields.FallbackAttempts[0].Message != slice("provider-said") || bifrostErr.ExtraFields.MCPToolName == "" {
			t.Error("the caller's error must be left as it was")
		}
		if trail := entry.log.AttemptTrailParsed; len(trail) != 1 || trail[0].FailReason == nil || *trail[0].FailReason != "too-many-requests" || pointsInto(*trail[0].FailReason, body) {
			t.Error("the attempt trail must hold copies")
		}
	})
	t.Run("MCP", func(t *testing.T) {
		p := newPlugin(t)
		ctx := policyCtx(false, nil)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "copies-mcp-request")
		ctx.SetValue(schemas.BifrostContextKeyMCPLogID, "copies-mcp")
		tool := slice("client-search") // the client label and the tool name are split from it
		if _, _, err := p.PreMCPHook(ctx, &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall,
			ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &tool, Arguments: "{}"}}}); err != nil {
			t.Fatal(err)
		}
		out := "done"
		if _, _, err := p.PostMCPHook(ctx, &schemas.BifrostMCPResponse{
			ChatMessage: &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: &out}},
			ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "client-y", ToolName: "lookup"},
		}, nil); err != nil {
			t.Fatal(err)
		}
		var mcp *logstore.MCPToolLog
		for len(p.writeQueue) > 0 {
			if e := <-p.writeQueue; e.mcpLog != nil {
				mcp = e.mcpLog
			}
		}
		if mcp == nil {
			t.Fatal("no MCP row was queued")
		}
		if mcp.ServerLabel != "client" || mcp.ToolName != "search" {
			t.Fatalf("server label %q and tool name %q, want client and search", mcp.ServerLabel, mcp.ToolName)
		}
		if pointsInto(mcp.ToolName, body) || pointsInto(mcp.ServerLabel, body) {
			t.Fatalf("the MCP tool name %q and server label %q must be copies", mcp.ToolName, mcp.ServerLabel)
		}
	})
}

// TestOwnedIterationsIsBounded: nested passes are followed to a fixed depth,
// so a cyclic or very deep in-process usage value returns at once instead of
// recursing without end.
func TestOwnedIterationsIsBounded(t *testing.T) {
	cyclic := make([]schemas.ResponsesResponseUsage, 1)
	cyclic[0].Iterations = cyclic
	deep := []schemas.ResponsesResponseUsage{{}}
	for i := 0; i < 10000; i++ {
		deep = []schemas.ResponsesResponseUsage{{Iterations: deep}}
	}
	for name, iterations := range map[string][]schemas.ResponsesResponseUsage{"cyclic": cyclic, "deep": deep} {
		usage := ownUsageStrings(&schemas.BifrostLLMUsage{PromptTokens: 7, Iterations: iterations})
		depth := 0
		for level := usage.Iterations; len(level) > 0; level = level[0].Iterations {
			depth++
		}
		if depth > maxOwnedIterationDepth || usage.PromptTokens != 7 {
			t.Fatalf("%s: copied %d levels, want at most %d with the token counts kept", name, depth, maxOwnedIterationDepth)
		}
	}
}

// BenchmarkContentDisabledErrorHooks measures the content-off hooks of a
// request that fails after fallbacks, with an attempt trail: the path whose
// body strings are copied onto the logged row.
func BenchmarkContentDisabledErrorHooks(b *testing.B) {
	p := policyTestPlugin(b, boolPtr(true), nil, false)
	p.writerConfig = (&logstore.WriterConfig{}).WithDefaults()
	p.writeQueue = make(chan *writeQueueEntry, 4)
	p.ctx = context.Background()
	text := "hello"
	req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI, Model: "gpt-4o", Params: &schemas.ChatParameters{},
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
	}}
	status, reason := 429, "too many requests"
	trail := []schemas.KeyAttemptRecord{{Attempt: 1, KeyID: "key-1", KeyName: "primary", FailReason: &reason}}
	bifrostErr := &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "failed"}, ExtraFields: schemas.BifrostErrorExtraFields{
		RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, A2AAgentName: "agent",
		FallbackAttempts: []schemas.FallbackAttempt{{Provider: schemas.Anthropic, Model: "claude", Message: "overloaded"}},
	}}
	b.ReportAllocs()
	for b.Loop() {
		ctx := policyCtx(false, nil)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "bench-error")
		ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
		if _, _, err := p.PreLLMHook(ctx, req); err != nil {
			b.Fatal(err)
		}
		if _, _, err := p.PostLLMHook(ctx, nil, bifrostErr); err != nil {
			b.Fatal(err)
		}
		for len(p.writeQueue) > 0 {
			e := <-p.writeQueue
			p.release(int64(e.charge))
		}
	}
}

// TestOwnedIterationsSharesOneBudget: a usage whose levels share one slice is
// copied up to one element budget for the whole copy, not once per path, and
// each pass's estimation and avatar are copies.
func TestOwnedIterationsSharesOneBudget(t *testing.T) {
	body := "tiktoken premium " + strings.Repeat("x", 1<<10)
	level := make([]schemas.ResponsesResponseUsage, 8)
	for i := range level {
		level[i].Estimation = &schemas.TokenUsageEstimation{Tokenizer: body[:8]}
		level[i].Avatar = &schemas.AvatarUsage{Seconds: 1, Tier: schemas.AvatarTier(body[9:16])}
		level[i].Iterations = level // every level shares the same slice
	}
	usage := ownUsageStrings(&schemas.BifrostLLMUsage{PromptTokens: 9, Iterations: level})
	var count func([]schemas.ResponsesResponseUsage) int
	count = func(passes []schemas.ResponsesResponseUsage) int {
		n := len(passes)
		for _, pass := range passes {
			n += count(pass.Iterations)
		}
		return n
	}
	if n := count(usage.Iterations); n > maxOwnedIterationElements || usage.PromptTokens != 9 {
		t.Fatalf("copied %d passes, want at most %d with the token counts kept", n, maxOwnedIterationElements)
	}
	pass := usage.Iterations[0]
	if pass.Estimation == nil || pass.Avatar == nil || pass.Estimation.Tokenizer != "tiktoken" || pass.Avatar.Tier != "premium" || pass.Avatar.Seconds != 1 {
		t.Fatalf("a pass's estimation and avatar must be kept: %+v %+v", pass.Estimation, pass.Avatar)
	}
	if pass.Estimation == level[0].Estimation || pointsInto(pass.Estimation.Tokenizer, body) || pass.Avatar == level[0].Avatar || pointsInto(string(pass.Avatar.Tier), body) {
		t.Fatal("a pass's estimation and avatar must be copies")
	}
}

// TestVideoRowKeepsOnlyBoundedPricingExtras: a video request's unknown
// top-level fields reach its row through the real hooks only as the short
// scalars its job's pricing dimensions record, cloned: a large or nested
// field is not kept, the pricing dimensions are those of the request without
// it, and the row's charge counts what it keeps.
func TestVideoRowKeepsOnlyBoundedPricingExtras(t *testing.T) {
	body := "medium " + strings.Repeat("p", 4<<20)
	queued := func(t *testing.T, extra map[string]any) *writeQueueEntry {
		t.Helper()
		p := policyTestPlugin(t, boolPtr(false), nil, false)
		p.writerConfig = (&logstore.WriterConfig{}).WithDefaults()
		p.writeQueue = make(chan *writeQueueEntry, 4)
		p.ctx = context.Background()
		ctx := policyCtx(false, nil)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "video-extras")
		seconds, prompt := "8", "a cat"
		if _, _, err := p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: schemas.VideoGenerationRequest, VideoGenerationRequest: &schemas.BifrostVideoGenerationRequest{
			Provider: schemas.OpenAI, Model: "sora-2", Input: &schemas.VideoGenerationInput{Prompt: prompt},
			Params: &schemas.VideoGenerationParameters{Seconds: &seconds, Size: "1280x720", ExtraParams: extra},
		}}); err != nil {
			t.Fatal(err)
		}
		resp := &schemas.BifrostVideoGenerationResponse{ID: "vid_1", Status: schemas.VideoStatusQueued}
		resp.ExtraFields.RequestType, resp.ExtraFields.Provider = schemas.VideoGenerationRequest, schemas.OpenAI
		if _, _, err := p.PostLLMHook(ctx, &schemas.BifrostResponse{VideoGenerationResponse: resp}, nil); err != nil {
			t.Fatal(err)
		}
		return <-p.writeQueue
	}
	quality := body[:6]
	padded := queued(t, map[string]any{"quality": quality, "loop": true, "pad": body, "nested": map[string]any{"x": body}})
	plain := queued(t, map[string]any{"quality": "medium", "loop": true})
	params := padded.log.ParamsParsed.(*schemas.VideoGenerationParameters)
	if len(params.ExtraParams) != 2 || params.ExtraParams["quality"] != "medium" || params.ExtraParams["loop"] != true {
		t.Fatalf("kept %v, want only the short scalars", params.ExtraParams)
	}
	if pointsInto(params.ExtraParams["quality"].(string), body) {
		t.Fatal("a kept string points into the request body")
	}
	got := videoDimensionsFromEntryParams(padded.log, schemas.VideoGenerationRequest)
	want := videoDimensionsFromEntryParams(plain.log, schemas.VideoGenerationRequest)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pricing dimensions %+v, want %+v as without the padding", got, want)
	}
	bare := *padded.log
	bareParams := *params
	bareParams.ExtraParams = nil
	bare.ParamsParsed = &bareParams
	without, _ := chargeWriteQueueEntry(&writeQueueEntry{log: &bare})
	if padded.charge <= without || padded.charge > without+(1<<10) || padded.charge != plain.charge {
		t.Fatalf("charged %d, %d without the kept fields, %d for the same fields unpadded: want the kept fields charged and nothing of the padding", padded.charge, without, plain.charge)
	}
}

// TestVideoPricingExtrasKeepTheSameEntries: with more eligible extras than it
// keeps, videoPricingExtras keeps the first ones in key order, so identical
// requests store identical extras whatever the map's iteration order.
func TestVideoPricingExtrasKeepTheSameEntries(t *testing.T) {
	extra := map[string]any{}
	for i := 0; i < 3*maxVideoPricingExtras; i++ {
		extra[fmt.Sprintf("k%02d", i)] = float64(i)
	}
	first := videoPricingExtras(extra)
	for i := 0; i < 20; i++ {
		if got := videoPricingExtras(extra); !reflect.DeepEqual(got, first) {
			t.Fatalf("kept %v, then %v", first, got)
		}
	}
	if len(first) != maxVideoPricingExtras || first["k00"] == nil || first[fmt.Sprintf("k%02d", maxVideoPricingExtras-1)] == nil {
		t.Fatalf("kept %v, want the first %d keys in order", first, maxVideoPricingExtras)
	}
}

// BenchmarkVideoPricingExtras measures the bounded copy a video row keeps of
// its request's unknown fields: none, sixteen kept short scalars, and a large
// map whose values are all rejected.
func BenchmarkVideoPricingExtras(b *testing.B) {
	sixteen, rejected := map[string]any{}, map[string]any{}
	for i := 0; i < maxVideoPricingExtras; i++ {
		sixteen[fmt.Sprintf("quality_%02d", i)] = "medium"
	}
	for i := 0; i < 1000; i++ {
		rejected[fmt.Sprintf("nested_%04d", i)] = map[string]any{"x": i}
	}
	for name, extra := range map[string]map[string]any{"empty": nil, "sixteen kept": sixteen, "1000 rejected": rejected} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = videoPricingExtras(extra)
			}
		})
	}
}
