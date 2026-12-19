package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/canonical/starlark/starlark"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/starlarkrt"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadStarlark(t testing.TB, src string, config any) *StarlarkPlugin {
	t.Helper()
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "test", Source: &src, Config: config})
	require.NoError(t, err)
	return p
}

func newChatRequest(content string) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(content)},
			}},
			Params: &schemas.ChatParameters{Temperature: schemas.Ptr(0.5)},
		},
	}
}

func newTestContext() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

// scopedTestContext returns a context scoped to the plugin, as the transport calls hooks with,
// and a function returning what the hook wrote to the plugin log.
func scopedTestContext() (*schemas.BifrostContext, func() string) {
	root := newTestContext()
	name := "test"
	scoped := root.WithPluginScope(&name)
	return scoped, func() string {
		var lines []string
		for _, entry := range root.GetPluginLogs() {
			lines = append(lines, entry.Message)
		}
		return strings.Join(lines, "\n")
	}
}

func TestStarlarkPreLLMHookEditsTheRequest(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    req.model = req.model + "-mini"
    req.params.temperature = 0.1
    req.input.append({"role": "system", "content": "be brief"})
`, nil)
	req := newChatRequest("hello")
	got, sc, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	require.Nil(t, sc)
	require.Same(t, req, got)
	assert.Equal(t, "gpt-4o-mini", req.ChatRequest.Model)
	assert.Equal(t, 0.1, *req.ChatRequest.Params.Temperature)
	require.Len(t, req.ChatRequest.Input, 2)
	assert.Equal(t, schemas.ChatMessageRoleSystem, req.ChatRequest.Input[1].Role)
	assert.Equal(t, "be brief", *req.ChatRequest.Input[1].Content.ContentStr)
}

func TestStarlarkFailedHookLeavesTheRequestUntouched(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    req.model = "changed"
    req.params.temperature = 2.0
    req.input.append({"role": "system", "content": "x"})
    fail("boom")
`, nil)
	req := newChatRequest("hello")
	params := req.ChatRequest.Params
	_, sc, err := p.PreLLMHook(newTestContext(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
	require.NotNil(t, sc)
	assert.NotNil(t, sc.Error)
	assert.Equal(t, "gpt-4o", req.ChatRequest.Model)
	assert.Same(t, params, req.ChatRequest.Params)
	assert.Equal(t, 0.5, *params.Temperature, "the shared params struct must not be written")
	assert.Len(t, req.ChatRequest.Input, 1)
}

func TestStarlarkEditsNeverWriteSharedContainers(t *testing.T) {
	p := loadStarlark(t, `
def pre_mcp_connection_hook(ctx, req):
    req.headers["X-Tenant"] = "acme"
    req.stdio_args.append("--verbose")
`, nil)
	shared := map[string]string{"Authorization": "Bearer configured"}
	args := make([]string, 1, 4) // spare capacity: an append in place would write the shared array
	args[0] = "serve"
	req := &schemas.BifrostMCPConnectRequest{ClientName: "c", Headers: shared, StdioArgs: args}
	_, _, err := p.PreMCPConnectionHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Authorization": "Bearer configured"}, shared, "the client configuration's header map was written")
	assert.Equal(t, "acme", req.Headers["X-Tenant"])
	assert.Equal(t, "Bearer configured", req.Headers["Authorization"])
	assert.Equal(t, []string{"serve", "--verbose"}, req.StdioArgs)
	assert.Equal(t, "", args[:2][1], "the configured argv's backing array was written")
}

func TestStarlarkShortCircuits(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    if req.model == "blocked":
        return bifrost.short_circuit(error=bifrost.error("model not allowed", status=403, allow_fallbacks=False))
    return bifrost.short_circuit(response={
        "id": "cached-1",
        "object": "chat.completion",
        "model": req.model,
        "choices": [{"index": 0, "message": {"role": "assistant", "content": "from the script"}, "finish_reason": "stop"}],
    })
`, nil)
	req := newChatRequest("hi")
	_, sc, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	require.NotNil(t, sc)
	require.NotNil(t, sc.Response)
	require.NotNil(t, sc.Response.ChatResponse)
	assert.Equal(t, "cached-1", sc.Response.ChatResponse.ID)
	require.Len(t, sc.Response.ChatResponse.Choices, 1)

	req.ChatRequest.Model = "blocked"
	_, sc, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	require.NotNil(t, sc)
	require.NotNil(t, sc.Error)
	assert.Equal(t, 403, *sc.Error.StatusCode)
	assert.Equal(t, "model not allowed", sc.Error.Error.Message)
	assert.False(t, *sc.Error.AllowFallbacks)
}

func TestStarlarkPostLLMHookEditsAndInvalidates(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if resp == None:
        return
    if resp.model == "forbidden":
        return bifrost.invalidate(error=bifrost.error("filtered", status=451))
    resp.system_fingerprint = "edited"
`, nil)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "r", Model: "gpt-4o"}}
	gotResp, gotErr, err := p.PostLLMHook(newTestContext(), resp, nil)
	require.NoError(t, err)
	require.Nil(t, gotErr)
	assert.Equal(t, "edited", gotResp.ChatResponse.SystemFingerprint)

	resp.ChatResponse.Model = "forbidden"
	gotResp, gotErr, err = p.PostLLMHook(newTestContext(), resp, nil)
	require.NoError(t, err)
	assert.Nil(t, gotResp)
	require.NotNil(t, gotErr)
	assert.Equal(t, 451, *gotErr.StatusCode)

	upstream := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream"}}
	gotResp, gotErr, err = p.PostLLMHook(newTestContext(), nil, upstream)
	require.NoError(t, err)
	assert.Nil(t, gotResp)
	assert.Same(t, upstream, gotErr)
}

func TestStarlarkPostLLMHookRecovers(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if err != None:
        return bifrost.recover(response={"id": "fallback", "object": "chat.completion", "model": "local", "choices": []})
`, nil)
	upstream := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream"}, ExtraFields: schemas.BifrostErrorExtraFields{RequestType: schemas.ChatCompletionRequest}}
	gotResp, gotErr, err := p.PostLLMHook(newTestContext(), nil, upstream)
	require.NoError(t, err)
	assert.Nil(t, gotErr)
	require.NotNil(t, gotResp)
	assert.Equal(t, "fallback", gotResp.ChatResponse.ID)
}

func TestStarlarkHidesFieldsAndContextSecrets(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    for name in ["raw_request_body", "custom_tool_names"]:
        if hasattr(req, name):
            fail("exposed " + name)
    if hasattr(req.params, "extra_params"):
        fail("exposed extra_params")
    for name in dir(ctx):
        if name in ["virtual_key", "api_key", "selected_key"]:
            fail("ctx exposed " + name)
    if ctx.virtual_key_id != "vk-1":
        fail("virtual key id missing")
`, nil)
	ctx := newTestContext()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-secret")
	g := grant.New()
	require.True(t, g.SetIdentity(grant.NewIdentity(schemas.Credential{}, nil, &schemas.EntityRef{ID: "vk-1"}, nil, nil, nil, nil)))
	require.True(t, ctx.SetGrant(g))
	req := newChatRequest("hi")
	req.ChatRequest.RawRequestBody = []byte(`{"secret":true}`)
	_, _, err := p.PreLLMHook(ctx, req)
	require.NoError(t, err)
}

func TestStarlarkDeclaresOnlyTheHooksItDefines(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    req.model = "x"

def post_llm_hook(ctx, resp, err):
    pass

def http_pre_hook(ctx, req):
    return None

def pre_mcp_hook(ctx, req):
    """Does nothing."""
    return req
`, nil)
	assert.True(t, p.DeclaresPluginType(schemas.PluginTypeLLM))
	assert.False(t, p.DeclaresPluginType(schemas.PluginTypeHTTP), "a hook that only returns None is never called")
	assert.False(t, p.DeclaresPluginType(schemas.PluginTypeMCP), "a hook that returns its argument is never called")
	assert.False(t, p.DeclaresPluginType(schemas.PluginTypeObservability))
	assert.Equal(t, []string{"pre_llm_hook"}, p.Hooks())
	_, ok := schemas.AsHTTPTransportPlugin(p)
	assert.False(t, ok)
	_, ok = schemas.AsLLMPlugin(p)
	assert.True(t, ok)
}

func TestStarlarkMatchSkipsTheInterpreter(t *testing.T) {
	p := loadStarlark(t, `
MATCH = {"providers": ["anthropic"], "models": ["claude-*"], "streaming": False}

def pre_llm_hook(ctx, req):
    fail("ran for " + req.model)
`, nil)
	_, _, err := p.PreLLMHook(newTestContext(), newChatRequest("hi"))
	require.NoError(t, err, "a request outside MATCH must not run the hook")

	req := newChatRequest("hi")
	req.ChatRequest.Provider = schemas.Anthropic
	req.ChatRequest.Model = "claude-sonnet"
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.ErrorContains(t, err, "ran for claude-sonnet")

	req.RequestType = schemas.ChatCompletionStreamRequest
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err, "streaming: False must skip a stream request")
}

func TestStarlarkMatchPerHookAndUnknownKeys(t *testing.T) {
	p := loadStarlark(t, `
MATCH = {"http_pre_hook": {"paths": ["/v1/chat"]}}

def http_pre_hook(ctx, req):
    req.set_header("X-Seen", "1")
`, nil)
	req := &schemas.HTTPRequest{Path: "/v1/embeddings", Headers: map[string]string{}}
	_, err := p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Empty(t, req.Headers)
	req.Path = "/v1/chat/completions"
	_, err = p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "1", req.Headers["X-Seen"])

	src := "MATCH = {\"colours\": [\"red\"]}\ndef pre_llm_hook(ctx, req):\n    req.model = 'x'\n"
	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "bad", Source: &src})
	require.ErrorContains(t, err, `unknown key "colours"`)
}

func TestStarlarkLimitsStopARunawayHook(t *testing.T) {
	src := `
def pre_llm_hook(ctx, req):
    if req.model == "spin":
        while True:
            pass
    req.model = "ok"
`
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "spin", Source: &src, Limits: &schemas.StarlarkPluginLimits{MaxSteps: 10_000}})
	require.NoError(t, err)
	req := newChatRequest("hi")
	req.ChatRequest.Model = "spin"
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.ErrorContains(t, err, "too many steps")
	assert.Equal(t, "spin", req.ChatRequest.Model)
	// The next call gets a fresh budget on a thread that did not hit a limit.
	req.ChatRequest.Model = "fine"
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "ok", req.ChatRequest.Model)
}

func TestStarlarkRejectsRecursionAndStashingState(t *testing.T) {
	p := loadStarlark(t, `
SEEN = []

def walk(n):
    return walk(n + 1)

def pre_llm_hook(ctx, req):
    if req.model == "recurse":
        walk(0)
    SEEN.append(req.model)
`, nil)
	req := newChatRequest("hi")
	req.ChatRequest.Model = "recurse"
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.ErrorContains(t, err, "called recursively")
	req.ChatRequest.Model = "secret"
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.ErrorContains(t, err, "frozen", "request data must not survive into module state")
}

func TestStarlarkHTTPHooks(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    if req.header("x-block") == "yes":
        return bifrost.http_response(status=429, body={"error": "slow down"}, headers={"Retry-After": "1"})
    req.set_header("X-Plugin", "starlark")
    req.delete_header("x-remove")
    if req.json_get("model") == "gpt-4o":
        req.json_set("model", "gpt-4o-mini")
        req.json_delete("user")

def http_post_hook(ctx, req, resp):
    resp.headers["X-Status"] = str(resp.status_code)
`, nil)
	body := []byte(`{"model":"gpt-4o","user":"u1","messages":[]}`)
	req := &schemas.HTTPRequest{Path: "/v1/chat/completions", Headers: map[string]string{"X-Remove": "1"}, Body: body}
	resp, err := p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Nil(t, resp)
	assert.Equal(t, map[string]string{"X-Plugin": "starlark"}, req.Headers)
	assert.JSONEq(t, `{"model":"gpt-4o-mini","messages":[]}`, string(req.Body))
	assert.JSONEq(t, `{"model":"gpt-4o","user":"u1","messages":[]}`, string(body), "the original body buffer was written")

	req.Headers = map[string]string{"X-Block": "yes"}
	resp, err = p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 429, resp.StatusCode)
	assert.Equal(t, "1", resp.Headers["Retry-After"])
	assert.JSONEq(t, `{"error":"slow down"}`, string(resp.Body))

	httpResp := &schemas.HTTPResponse{StatusCode: 200, Headers: map[string]string{}}
	require.NoError(t, p.HTTPTransportPostHook(newTestContext(), req, httpResp))
	assert.Equal(t, "200", httpResp.Headers["X-Status"])
}

func TestStarlarkStreamChunkHookNeverEndsTheStream(t *testing.T) {
	p := loadStarlark(t, `
def http_stream_chunk_hook(ctx, req, chunk):
    if chunk.id == "drop":
        return bifrost.skip()
    if chunk.id == "broken":
        fail("bad chunk")
    chunk.model = "rewritten"
`, nil)
	req := &schemas.HTTPRequest{Path: "/v1/chat/completions"}
	chunk := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "c1", Model: "gpt-4o"}}
	got, err := p.HTTPTransportStreamChunkHook(newTestContext(), req, chunk)
	require.NoError(t, err)
	assert.Equal(t, "rewritten", got.BifrostChatResponse.Model)

	chunk.BifrostChatResponse.ID = "drop"
	got, err = p.HTTPTransportStreamChunkHook(newTestContext(), req, chunk)
	require.NoError(t, err)
	assert.Nil(t, got)

	chunk.BifrostChatResponse.ID = "broken"
	got, err = p.HTTPTransportStreamChunkHook(newTestContext(), req, chunk)
	require.Error(t, err)
	assert.Same(t, chunk, got, "a failing script must hand the chunk back, or the stream ends")
}

func TestStarlarkContextCarriesPluginStateBetweenHooks(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    ctx.set("original_model", req.model)
    req.model = "routed"

def post_llm_hook(ctx, resp, err):
    resp.system_fingerprint = ctx.get("original_model", "unset")
`, nil)
	ctx := newTestContext()
	_, _, err := p.PreLLMHook(ctx, newChatRequest("hi"))
	require.NoError(t, err)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	_, _, err = p.PostLLMHook(ctx, resp, nil)
	require.NoError(t, err)
	assert.Equal(t, "gpt-4o", resp.ChatResponse.SystemFingerprint)
	for k := range ctx.GetUserValues() {
		switch key := k.(type) {
		case string:
			assert.NotEqual(t, "original_model", key, "a script key landed in Bifrost's own key space")
		case starlark.String:
			assert.NotEqual(t, starlark.String("original_model"), key, "a script key landed in Bifrost's own key space")
		}
	}
}

func TestStarlarkConfigInitAndCleanup(t *testing.T) {
	p := loadStarlark(t, `
LIMITS = {}

def init(config):
    LIMITS["max"] = config["max_tokens"]

def pre_llm_hook(ctx, req):
    req.params.max_completion_tokens = LIMITS["max"]

def cleanup():
    fail("cleanup ran with max " + str(LIMITS["max"]))
`, map[string]any{"max_tokens": float64(256)})
	req := newChatRequest("hi")
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	require.NotNil(t, req.ChatRequest.Params.MaxCompletionTokens)
	assert.Equal(t, 256, *req.ChatRequest.Params.MaxCompletionTokens)
	err = p.Cleanup()
	require.Error(t, err, "the script's cleanup runs on the first Cleanup")
	assert.ErrorContains(t, err, "cleanup ran with max 256")
	require.NoError(t, p.Cleanup(), "the script's cleanup runs once: a second Cleanup does not run it again")
}

func TestStarlarkInjectReceivesTheTrace(t *testing.T) {
	p := loadStarlark(t, `
def inject(trace):
    if trace["RequestID"] != "req-1":
        fail("wrong trace: " + str(trace["RequestID"]))
`, nil)
	assert.True(t, p.DeclaresPluginType(schemas.PluginTypeObservability))
	require.NoError(t, p.Inject(context.Background(), &schemas.Trace{RequestID: "req-1"}))
	require.ErrorContains(t, p.Inject(context.Background(), &schemas.Trace{RequestID: "other"}), "wrong trace")
}

func TestStarlarkConcurrentCallsShareNothing(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    req.model = req.model + "-" + ctx.request_id
`, nil)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				ctx := newTestContext()
				id := fmt.Sprintf("%d-%d", g, i)
				ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
				req := newChatRequest("hi")
				if _, _, err := p.PreLLMHook(ctx, req); err != nil {
					t.Error(err)
					return
				}
				if want := "gpt-4o-" + id; req.ChatRequest.Model != want {
					t.Errorf("model = %q, want %q", req.ChatRequest.Model, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStarlarkMessagesAreReadOnlyDicts(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    first = req.input[0]
    if first["content"] != "hello":
        fail("content " + str(first["content"]))
    if req.model == "mutate":
        first["content"] = "changed"
    req.input[0] = {"role": "user", "content": first["content"].upper()}
`, nil)
	req := newChatRequest("hello")
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "HELLO", *req.ChatRequest.Input[0].Content.ContentStr)

	req = newChatRequest("hello")
	req.ChatRequest.Model = "mutate"
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "frozen"), err.Error())
}

func BenchmarkStarlarkPreLLMHook(b *testing.B) {
	cases := []struct {
		name string
		src  string
		req  func() *schemas.BifrostRequest
	}{
		{"defined_noop", "def pre_llm_hook(ctx, req):\n    if req.model == 'never':\n        req.model = 'x'\n", func() *schemas.BifrostRequest { return newChatRequest("hi") }},
		{"match_miss", "MATCH = {'providers': ['anthropic']}\ndef pre_llm_hook(ctx, req):\n    req.model = 'x'\n", func() *schemas.BifrostRequest { return newChatRequest("hi") }},
		{"rewrite_model_1KB", "def pre_llm_hook(ctx, req):\n    req.model = 'gpt-4o-mini'\n", func() *schemas.BifrostRequest { return newChatRequest(strings.Repeat("x", 1<<10)) }},
		{"rewrite_model_1MB", "def pre_llm_hook(ctx, req):\n    req.model = 'gpt-4o-mini'\n", func() *schemas.BifrostRequest { return newChatRequest(strings.Repeat("x", 1<<20)) }},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			p := loadStarlark(b, tc.src, nil)
			ctx := newTestContext()
			req := tc.req()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req.ChatRequest.Model = "gpt-4o"
				if _, _, err := p.PreLLMHook(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkStarlarkHTTPPreHookSetHeader(b *testing.B) {
	p := loadStarlark(b, "def http_pre_hook(ctx, req):\n    req.set_header('X-Plugin', '1')\n", nil)
	ctx := newTestContext()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		req := &schemas.HTTPRequest{Path: "/v1/chat/completions", Headers: map[string]string{"Content-Type": "application/json"}}
		if _, err := p.HTTPTransportPreHook(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func loadStarlarkWithLimits(t testing.TB, src string, limits schemas.StarlarkPluginLimits) *StarlarkPlugin {
	t.Helper()
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "test", Source: &src, Limits: &limits})
	require.NoError(t, err)
	return p
}

func TestStarlarkCallResetClearsEveryField(t *testing.T) {
	call := &proxyCall{thread: starlarkrt.NewThread("t", 0, 0), limits: schemas.StarlarkPluginLimits{MaxSteps: 5, MaxValueBytes: 7}}
	// Fill every field a hook can leave behind.
	call.markOwned(unsafe.Pointer(call))
	call.roots = append(call.roots, &proxyRoot{})
	call.slots[0].root = proxyRoot{orig: reflect.ValueOf(&schemas.HTTPRequest{})}
	call.used = 2
	call.ctx = ctxProxy{plugin: "p", staged: map[string]starlark.Value{"k": starlark.String("v")}}
	call.args = [3]starlark.Value{starlark.None, starlark.None, starlark.None}
	call.err = errors.New("failed")
	call.accepted = true
	call.epoch = 3
	call.shifts = map[string][]listShift{"r1": {{from: 0, epoch: 3}}}
	call.iterating = map[string]int{"r1": 1}
	call.replaced = map[string]int{"r1/0": 3}
	call.reset()

	assert.Zero(t, call.limits, "a pooled call must not carry the previous plugin's limits")
	assert.Nil(t, call.thread)
	assert.Empty(t, call.owned, "owned containers belong to the previous call's request")
	assert.Empty(t, call.roots, "roots hold the previous call's request")
	assert.Equal(t, cap(call.roots), 1, "the roots slice keeps its storage for the next call")
	for i, root := range call.roots[:cap(call.roots)] {
		assert.Nil(t, root, "the kept storage still holds the previous call's root %d", i)
	}
	assert.Zero(t, call.slots)
	assert.Zero(t, call.used)
	assert.Zero(t, call.ctx, "staged context values must not publish into the next request")
	assert.Zero(t, call.args)
	assert.NoError(t, call.err)
	assert.False(t, call.accepted, "an accepted result must not publish the next call's writes")
	assert.Zero(t, call.epoch)
	assert.Nil(t, call.shifts, "list shifts name the previous call's roots")
	assert.Nil(t, call.iterating, "running loops belong to the previous call")
	assert.Nil(t, call.replaced, "replaced elements name the previous call's roots")
	// Every field this test fills is listed above; a new field needs a line in both places.
	assert.Equal(t, 14, reflect.TypeOf(proxyCall{}).NumField(), "proxyCall gained a field: reset it and check it here")
}

func TestStarlarkPostMCPConnectionHookHonoursMatch(t *testing.T) {
	p := loadStarlark(t, `
MATCH = {"mcp_clients": ["target"]}

def post_mcp_connection_hook(ctx, resp, err):
    return bifrost.invalidate(error="refused")
`, nil)
	for _, tc := range []struct {
		client      string
		invalidated bool
	}{{"target", true}, {"other", false}} {
		resp := &schemas.BifrostMCPConnectResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{ClientName: tc.client}}
		gotResp, gotErr, err := p.PostMCPConnectionHook(newTestContext(), resp, nil)
		require.NoError(t, err)
		if tc.invalidated {
			assert.Nil(t, gotResp, tc.client)
			require.NotNil(t, gotErr, tc.client)
		} else {
			assert.Same(t, resp, gotResp, "a connection to another client is left alone")
			assert.Nil(t, gotErr)
		}
	}
	failed := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial failed"}}
	failed.ExtraFields.MCPClientName = "other"
	_, gotErr, err := p.PostMCPConnectionHook(newTestContext(), nil, failed)
	require.NoError(t, err)
	assert.Same(t, failed, gotErr, "a failed connection to another client is left alone")
}

func TestStarlarkEditsResponsesFields(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if hasattr(resp, "sequence_number"):
        resp.sequence_number = 7
    else:
        resp.model = "edited"
`, nil)
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Model: "m"}}
	_, _, err := p.PostLLMHook(newTestContext(), resp, nil)
	require.NoError(t, err)
	assert.Equal(t, "edited", resp.ResponsesResponse.Model)
	chunk := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{SequenceNumber: 1}}
	_, _, err = p.PostLLMHook(newTestContext(), chunk, nil)
	require.NoError(t, err)
	assert.Equal(t, 7, chunk.ResponsesStreamResponse.SequenceNumber)
}

func TestStarlarkBuildsResponsesForStreamingRequests(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    return bifrost.short_circuit(response={"id": "cached", "object": "chat.completion", "choices": []})

def post_llm_hook(ctx, resp, err):
    if err != None:
        return bifrost.recover(response={"id": "fallback", "object": "chat.completion.chunk", "choices": []})
`, nil)
	req := newChatRequest("hi")
	req.RequestType = schemas.ChatCompletionStreamRequest
	_, sc, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	require.NotNil(t, sc)
	require.NotNil(t, sc.Response)
	assert.Equal(t, "cached", sc.Response.ChatResponse.ID)

	failed := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}}
	failed.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
	got, gotErr, err := p.PostLLMHook(newTestContext(), nil, failed)
	require.NoError(t, err)
	assert.Nil(t, gotErr)
	require.NotNil(t, got)
	assert.Equal(t, "fallback", got.ChatResponse.ID)
}

func TestStarlarkInvalidationKeepsTheRequestIdentity(t *testing.T) {
	invalidating := loadStarlark(t, "def post_llm_hook(ctx, resp, err):\n    return bifrost.invalidate(error='blocked')\n", nil)
	recovering := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if err != None:
        return bifrost.recover(response={"id": "recovered", "object": "chat.completion", "choices": []})
`, nil)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "orig"}}
	resp.ChatResponse.ExtraFields.RequestType = schemas.ChatCompletionRequest
	resp.ChatResponse.ExtraFields.Provider = schemas.OpenAI
	resp.ChatResponse.ExtraFields.OriginalModelRequested = "gpt-4o"
	_, invalidated, err := invalidating.PostLLMHook(newTestContext(), resp, nil)
	require.NoError(t, err)
	require.NotNil(t, invalidated)
	assert.Equal(t, schemas.ChatCompletionRequest, invalidated.ExtraFields.RequestType)
	assert.Equal(t, schemas.OpenAI, invalidated.ExtraFields.Provider)
	assert.Equal(t, "gpt-4o", invalidated.ExtraFields.OriginalModelRequested)
	got, gotErr, err := recovering.PostLLMHook(newTestContext(), nil, invalidated)
	require.NoError(t, err)
	assert.Nil(t, gotErr)
	require.NotNil(t, got)
	assert.Equal(t, "recovered", got.ChatResponse.ID)
}

func TestStarlarkContextReadsTheVirtualKeyFromTheGrant(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    req.model = str(ctx.virtual_key_id) + "/" + str(ctx.virtual_key_name)
`, nil)
	governed := newTestContext()
	g := grant.New()
	require.True(t, g.SetIdentity(grant.NewIdentity(schemas.Credential{}, nil, &schemas.EntityRef{ID: "vk-1", Name: "team-key"}, nil, nil, nil, nil)))
	require.True(t, governed.SetGrant(g))
	req := newChatRequest("hi")
	_, _, err := p.PreLLMHook(governed, req)
	require.NoError(t, err)
	assert.Equal(t, "vk-1/team-key", req.ChatRequest.Model)

	req = newChatRequest("hi")
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "None/None", req.ChatRequest.Model, "an ungoverned request has no virtual key")
}

func TestStarlarkContextSetIsBoundedPerRequest(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    for i in range(config["keys"]):
        ctx.set("k" + str(i), i)
    for i in range(100):
        ctx.set("k0", i)
`, map[string]any{"keys": 32})
	_, _, err := p.PreLLMHook(newTestContext(), newChatRequest("hi"))
	require.NoError(t, err, "32 keys and any number of overwrites fit")

	ctx := newTestContext()
	_, _, err = p.PreLLMHook(ctx, newChatRequest("hi"))
	require.NoError(t, err)
	other := "def pre_llm_hook(ctx, req):\n    ctx.set('one_more', 1)\n"
	second, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "second", Source: &other})
	require.NoError(t, err)
	_, _, err = second.PreLLMHook(ctx, newChatRequest("hi"))
	require.NoError(t, err, "the bound is per plugin")
	// Keys an earlier hook of the same plugin committed count against a later one.
	_, _, err = loadStarlark(t, "def pre_llm_hook(ctx, req):\n    ctx.set('k0', 'again')\n", nil).PreLLMHook(ctx, newChatRequest("hi"))
	require.NoError(t, err, "overwriting a key an earlier hook set fits")
	_, _, err = loadStarlark(t, "def pre_llm_hook(ctx, req):\n    ctx.set('k32', 1)\n", nil).PreLLMHook(ctx, newChatRequest("hi"))
	require.ErrorContains(t, err, "at most 32 context keys", "a later hook of the plugin added a 33rd key")
	over := loadStarlark(t, "def pre_llm_hook(ctx, req):\n    for i in range(33):\n        ctx.set('k' + str(i), i)\n", nil)
	_, _, err = over.PreLLMHook(newTestContext(), newChatRequest("hi"))
	require.ErrorContains(t, err, "at most 32 context keys")
}

func TestStarlarkJSONEditsChargeMemory(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    for i in range(10):
        req.json_set("n", i)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	body := []byte(`{"n":0,"pad":"` + strings.Repeat("x", 300<<10) + `"}`)
	_, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/v1/x", Body: body})
	require.Error(t, err, "ten rewrites of a 300 KiB body exceed a 1 MiB memory budget")
	small := &schemas.HTTPRequest{Path: "/v1/x", Body: []byte(`{"n":0}`)}
	_, err = p.HTTPTransportPreHook(newTestContext(), small)
	require.NoError(t, err)
	assert.JSONEq(t, `{"n":9}`, string(small.Body))
}

func TestStarlarkRawResponseBodiesRespectMaxValueBytes(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    body = "x" * int(req.header("x-size"))
    if req.header("x-bytes") == "yes":
        body = bytes(body)
    return bifrost.http_response(status=200, body=body)
`, schemas.StarlarkPluginLimits{MaxValueBytes: 1024})
	for _, raw := range []string{"no", "yes"} {
		resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-size": "512", "x-bytes": raw}})
		require.NoError(t, err, raw)
		require.NotNil(t, resp)
		assert.Len(t, resp.Body, 512)
		ctx, logged := scopedTestContext()
		_, err = p.HTTPTransportPreHook(ctx, &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-size": "2048", "x-bytes": raw}})
		require.Error(t, err, raw)
		assert.Contains(t, logged(), "response body exceeds max_value_bytes", raw)
	}
}

func TestStarlarkInjectStopsWhenTheTraceDoesNotConvert(t *testing.T) {
	p := loadStarlarkWithLimits(t, "def inject(trace):\n    fail('script ran')\n", schemas.StarlarkPluginLimits{MaxNestingDepth: 1})
	trace := &schemas.Trace{RequestID: "req-1", Attributes: map[string]any{"a": map[string]any{"b": 1}}}
	err := p.Inject(context.Background(), trace)
	require.ErrorContains(t, err, "nesting limit")
	assert.NotContains(t, err.Error(), "script ran")
}

// twoMessageRequest has a short first message and a second one larger than maxValueBytes allows
// a script to read.
func twoMessageRequest(secondBytes int) *schemas.BifrostRequest {
	req := newChatRequest("short")
	req.ChatRequest.Input = append(req.ChatRequest.Input, schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(strings.Repeat("x", secondBytes))},
	})
	return req
}

func TestStarlarkListIterationSeesOnlyTheElementsItStartedWith(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    if req.model == "extend":
        req.input.extend(req.input)
    else:
        msgs = req.input
        for m in req.input:
            msgs.append({"role": "user", "content": "added"})
`, nil)
	for _, model := range []string{"extend", "loop"} {
		req := newChatRequest("hi")
		req.ChatRequest.Model = model
		_, _, err := p.PreLLMHook(newTestContext(), req)
		require.NoError(t, err, model)
		assert.Len(t, req.ChatRequest.Input, 2, model)
	}
}

func TestStarlarkListReadFailuresFailTheHook(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def pre_llm_hook(ctx, req):
    if req.model == "extend":
        req.input.extend(req.input)
    else:
        copy = req.input[:]
`, schemas.StarlarkPluginLimits{MaxValueBytes: 4096})
	for _, model := range []string{"extend", "slice"} {
		req := twoMessageRequest(8192)
		req.ChatRequest.Model = model
		_, _, err := p.PreLLMHook(newTestContext(), req)
		require.ErrorContains(t, err, "exceeds size limit", model)
		assert.Len(t, req.ChatRequest.Input, 2, "%s: a failed hook leaves the request as it was", model)
	}
}

func TestStarlarkMapKeysChargeTheirSize(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    n = len(req.headers.keys())
`, schemas.StarlarkPluginLimits{MaxSteps: 10_000})
	headers := make(map[string]string, 50_000)
	for i := 0; i < 50_000; i++ {
		headers[fmt.Sprintf("h-%d", i)] = "v"
	}
	_, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x", Headers: headers})
	require.Error(t, err, "listing 50,000 keys costs more than 10,000 steps")
	_, err = p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"a": "b"}})
	require.NoError(t, err)
}

func TestStarlarkHostValuesRespectTheNestingLimit(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    if req.path == "/flat":
        return bifrost.http_response(status=200, body=req.headers)
    return bifrost.http_response(status=200, body={"h": req.headers})
`, schemas.StarlarkPluginLimits{MaxNestingDepth: 1})
	resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/flat", Headers: map[string]string{"a": "b"}})
	require.NoError(t, err, "a flat headers proxy at depth 0 converts")
	assert.JSONEq(t, `{"a":"b"}`, string(resp.Body))
	ctx, logged := scopedTestContext()
	_, err = p.HTTPTransportPreHook(ctx, &schemas.HTTPRequest{Path: "/nested", Headers: map[string]string{"a": "b"}})
	require.Error(t, err)
	assert.Contains(t, logged(), "nesting limit")
}

// failingSequence yields its first element, then stops with an error, as a proxy does when an
// element is too large to read.
type failingSequence struct{ starlark.Tuple }

func (s failingSequence) Iterate() starlark.Iterator { return &failingIterator{} }

type failingIterator struct {
	done bool
	err  error
}

func (it *failingIterator) Next(out *starlark.Value) bool {
	if it.done {
		it.err = fmt.Errorf("element too large")
		return false
	}
	it.done = true
	*out = starlark.String("first")
	return true
}
func (it *failingIterator) Done()      {}
func (it *failingIterator) Err() error { return it.err }

func TestStarlarkSliceAssignmentRefusesAFailedIteration(t *testing.T) {
	call := &proxyCall{thread: starlarkrt.NewThread("assign", 0, 0), limits: schemas.StarlarkPluginLimits{}.WithDefaults()}
	var target []string
	slot := reflect.ValueOf(&target).Elem()
	vt := (&proxyTypeBuilder{structs: map[reflect.Type]*structType{}}).classify(slot.Type())
	err := call.assign(slot, vt, failingSequence{starlark.Tuple{starlark.String("first"), starlark.String("second")}})
	require.ErrorContains(t, err, "element too large")
	assert.Nil(t, target, "a failed iteration stores nothing")
}

// requireFailClosed checks that a pre hook whose script failed refuses the request with a
// gateway error that names the plugin, blocks fallbacks and carries no script traceback.
func requireFailClosed(t *testing.T, err error, refusal *schemas.BifrostError) {
	t.Helper()
	require.Error(t, err)
	require.NotNil(t, refusal, "a failed pre hook must refuse the request")
	require.NotNil(t, refusal.StatusCode)
	assert.Equal(t, 500, *refusal.StatusCode)
	require.NotNil(t, refusal.AllowFallbacks)
	assert.False(t, *refusal.AllowFallbacks)
	require.NotNil(t, refusal.Error)
	assert.Equal(t, `starlark plugin "test" failed to check this request`, refusal.Error.Message)
	assert.NotContains(t, refusal.Error.Message, "Traceback")
}

func TestStarlarkPreHooksFailClosed(t *testing.T) {
	t.Run("pre_llm_hook script error", func(t *testing.T) {
		p := loadStarlark(t, "def pre_llm_hook(ctx, req):\n    fail(\"boom\")\n", nil)
		_, sc, err := p.PreLLMHook(newTestContext(), newChatRequest("hello"))
		require.NotNil(t, sc)
		assert.Nil(t, sc.Response)
		requireFailClosed(t, err, sc.Error)
	})
	t.Run("pre_llm_hook input over the value limit", func(t *testing.T) {
		p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    if "forbidden" in req.input[0]["content"]:
        return bifrost.short_circuit(error=bifrost.error(message="blocked", status=403))
`, nil)
		// The script itself works: a small message it can read is refused with its own error.
		_, sc, err := p.PreLLMHook(newTestContext(), newChatRequest("forbidden"))
		require.NoError(t, err)
		require.NotNil(t, sc)
		require.NotNil(t, sc.Error.StatusCode)
		assert.Equal(t, 403, *sc.Error.StatusCode)

		_, sc, err = p.PreLLMHook(newTestContext(), newChatRequest(strings.Repeat("x", 2<<20)+"forbidden"))
		require.NotNil(t, sc)
		requireFailClosed(t, err, sc.Error)
		assert.ErrorContains(t, err, "exceeds size limit", "the refusal comes from the value limit, not from the script")
	})
	t.Run("pre_llm_hook bad return value", func(t *testing.T) {
		p := loadStarlark(t, "def pre_llm_hook(ctx, req):\n    return 1\n", nil)
		_, sc, err := p.PreLLMHook(newTestContext(), newChatRequest("hello"))
		require.NotNil(t, sc)
		requireFailClosed(t, err, sc.Error)
	})
	t.Run("pre_mcp_hook", func(t *testing.T) {
		p := loadStarlark(t, "def pre_mcp_hook(ctx, req):\n    fail(\"boom\")\n", nil)
		_, sc, err := p.PreMCPHook(newTestContext(), &schemas.BifrostMCPRequest{ClientName: "c"})
		require.NotNil(t, sc)
		assert.Nil(t, sc.Response)
		requireFailClosed(t, err, sc.Error)
	})
	t.Run("pre_mcp_connection_hook", func(t *testing.T) {
		p := loadStarlark(t, "def pre_mcp_connection_hook(ctx, req):\n    fail(\"boom\")\n", nil)
		_, sc, err := p.PreMCPConnectionHook(newTestContext(), &schemas.BifrostMCPConnectRequest{ClientName: "c"})
		require.NotNil(t, sc)
		assert.Nil(t, sc.Response)
		requireFailClosed(t, err, sc.Error)
	})
	t.Run("pre_a2a_hook", func(t *testing.T) {
		p := loadStarlark(t, "def pre_a2a_hook(ctx, req):\n    fail(\"boom\")\n", nil)
		_, sc, err := p.PreA2AHook(newTestContext(), &schemas.BifrostA2ARequest{AgentName: "a"})
		require.NotNil(t, sc)
		assert.Nil(t, sc.Response)
		requireFailClosed(t, err, sc.Error)
	})
}

func TestStarlarkHTTPPreHookFailuresHideTheScriptError(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_auth_hook(ctx, req):
    if req.path == "/bad-result":
        return 5
    fail("secret-detail")

def http_pre_hook(ctx, req):
    fail("secret-detail")
`, nil)
	for _, tc := range []struct {
		name string
		run  func(*schemas.BifrostContext, *schemas.HTTPRequest) (*schemas.HTTPResponse, error)
		path string
		diag string
	}{
		{"pre auth script error", func(ctx *schemas.BifrostContext, r *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			return p.HTTPTransportPreAuthHook(ctx, r)
		}, "/x", "Error: fail: secret-detail"},
		{"pre auth bad result", func(ctx *schemas.BifrostContext, r *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			return p.HTTPTransportPreAuthHook(ctx, r)
		}, "/bad-result", "http_pre_auth_hook: this hook returns None, got int"},
		{"pre hook script error", func(ctx *schemas.BifrostContext, r *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			return p.HTTPTransportPreHook(ctx, r)
		}, "/x", "in http_pre_hook\nError: fail: secret-detail"},
	} {
		ctx, logged := scopedTestContext()
		resp, err := tc.run(ctx, &schemas.HTTPRequest{Path: tc.path})
		assert.Nil(t, resp, tc.name)
		require.Error(t, err, tc.name)
		assert.Equal(t, `starlark plugin "test" failed to handle this request`, err.Error(), tc.name)
		assert.Contains(t, logged(), tc.diag, "%s: the script's own error goes to the plugin log", tc.name)
	}
}

func TestStarlarkBodyAssignmentsAreBoundedAndCharged(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    if req.path == "/big":
        req.body = "x" * 2048
        return
    s = "x" * (200 * 1024)
    b = bytes(s)
    for i in range(20):
        if req.path == "/bytes":
            req.body = b
        else:
            req.body = s
`, schemas.StarlarkPluginLimits{MaxValueBytes: 1024 * 1024, MaxMemoryBytes: 2 << 20})
	// The script itself builds one 200 KiB string and one 200 KiB bytes value, well inside the
	// budget; only the twenty body copies the host makes can exceed it.
	for _, path := range []string{"/strings", "/bytes"} {
		ctx, logged := scopedTestContext()
		_, err := p.HTTPTransportPreHook(ctx, &schemas.HTTPRequest{Path: path})
		require.Error(t, err, "%s: twenty 200 KiB body copies exceed a 2 MiB memory budget", path)
		assert.Contains(t, logged(), ".body: exceeded memory allocation limits", "%s: the hook must fail on the body copy's memory charge", path)
	}
	under := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    s = "x" * (200 * 1024)
    b = bytes(s)
`, schemas.StarlarkPluginLimits{MaxValueBytes: 1024 * 1024, MaxMemoryBytes: 2 << 20})
	_, err := under.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x"})
	require.NoError(t, err, "building the script's own values stays inside the budget")

	small := loadStarlarkWithLimits(t, "def http_pre_hook(ctx, req):\n    req.body = \"x\" * 2048\n", schemas.StarlarkPluginLimits{MaxValueBytes: 1024})
	req := &schemas.HTTPRequest{Path: "/big", Body: []byte("orig")}
	_, err = small.HTTPTransportPreHook(newTestContext(), req)
	require.Error(t, err)
	assert.Equal(t, "orig", string(req.Body))
	ok := loadStarlarkWithLimits(t, "def http_pre_hook(ctx, req):\n    req.body = \"x\" * 512\n", schemas.StarlarkPluginLimits{MaxValueBytes: 1024})
	req = &schemas.HTTPRequest{Path: "/ok"}
	_, err = ok.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Len(t, req.Body, 512)
}

func TestStarlarkMapReadsNeverDropEntries(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    if req.path == "/values":
        n = len(req.headers.values())
    elif req.path == "/items":
        n = len(req.headers.items())
    else:
        return bifrost.http_response(status=200, body="x", headers=req.headers)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 64 << 10})
	// Listing the keys fits the budget; reading every value does not.
	headers := func() map[string]string {
		h := make(map[string]string, 2000)
		for i := 0; i < 2000; i++ {
			h[fmt.Sprintf("h-%04d", i)] = "v"
		}
		return h
	}
	for _, path := range []string{"/values", "/items", "/response"} {
		resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: path, Headers: headers()})
		assert.Nil(t, resp, path)
		require.Error(t, err, "%s: a value the budget cannot read must fail the hook, not vanish from the map", path)
	}
	resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/response", Headers: map[string]string{"a": "1", "b": "2"}})
	require.NoError(t, err)
	assert.Equal(t, "1", resp.Headers["a"])
	assert.Equal(t, "2", resp.Headers["b"])
}

func TestStarlarkHTTPResponseContentTypeOverrideIsCaseInsensitive(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    return bifrost.http_response(status=400, body={"e": 1}, headers={"content-type": "application/problem+json"})
`, nil)
	resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x"})
	require.NoError(t, err)
	var values []string
	for k, v := range resp.Headers {
		if strings.EqualFold(k, "Content-Type") {
			values = append(values, v)
		}
	}
	assert.Equal(t, []string{"application/problem+json"}, values)

	def := loadStarlark(t, "def http_pre_hook(ctx, req):\n    return bifrost.http_response(status=200, body={\"e\": 1})\n", nil)
	resp, err = def.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x"})
	require.NoError(t, err)
	assert.Equal(t, "application/json", resp.Headers["Content-Type"])
}

func TestStarlarkResponseMetadataStatusIsReadOnly(t *testing.T) {
	p := loadStarlark(t, `
def http_response_headers_hook(ctx, req, resp):
    resp.headers["X-Seen"] = str(resp.status_code)
    if req.path == "/set":
        resp.status_code = 404
`, nil)
	meta := &schemas.HTTPResponseMetadata{StatusCode: 200, Headers: map[string]string{}}
	require.NoError(t, p.HTTPTransportResponseHeadersHook(newTestContext(), &schemas.HTTPRequest{Path: "/read"}, meta))
	assert.Equal(t, "200", meta.Headers["X-Seen"])
	meta = &schemas.HTTPResponseMetadata{StatusCode: 200, Headers: map[string]string{}}
	err := p.HTTPTransportResponseHeadersHook(newTestContext(), &schemas.HTTPRequest{Path: "/set"}, meta)
	require.ErrorContains(t, err, "status_code")
	assert.Equal(t, 200, meta.StatusCode)
}

// BenchmarkStarlarkAbsentPreRequestHook measures PreRequestHook for a script that has no
// pre_request_hook: the call must return before reading anything from the request.
func BenchmarkStarlarkAbsentPreRequestHook(b *testing.B) {
	p := loadStarlark(b, "def pre_llm_hook(ctx, req):\n    pass\n", nil)
	req := &schemas.BifrostRequest{RequestType: schemas.EmbeddingRequest, EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Provider: schemas.OpenAI, Model: "m"}}
	ctx := newTestContext()
	b.ReportAllocs()
	for b.Loop() {
		if err := p.PreRequestHook(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func TestStarlarkReplacementsKeepTheRequestIdentity(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if err != None:
        return bifrost.recover(response={"id": "fallback", "object": "chat.completion", "model": "local", "choices": []})

def post_mcp_hook(ctx, resp, err):
    return bifrost.invalidate(error="refused")

def post_mcp_connection_hook(ctx, resp, err):
    return bifrost.invalidate(error="refused")
`, nil)
	upstream := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream"}, ExtraFields: schemas.BifrostErrorExtraFields{
		RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o"}}
	recovered, _, err := p.PostLLMHook(newTestContext(), nil, upstream)
	require.NoError(t, err)
	require.NotNil(t, recovered)
	extra := recovered.GetExtraFields()
	assert.Equal(t, schemas.ChatCompletionRequest, extra.RequestType)
	assert.Equal(t, schemas.OpenAI, extra.Provider)
	assert.Equal(t, "gpt-4o", extra.OriginalModelRequested)

	mcpResp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{ClientName: "alpha"}}
	_, invalidated, err := p.PostMCPHook(newTestContext(), mcpResp, nil)
	require.NoError(t, err)
	require.NotNil(t, invalidated)
	assert.Equal(t, "alpha", invalidated.ExtraFields.MCPClientName)
	failed := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "tool failed"}}
	failed.ExtraFields.MCPClientName = "beta"
	_, invalidated, err = p.PostMCPHook(newTestContext(), nil, failed)
	require.NoError(t, err)
	assert.Equal(t, "beta", invalidated.ExtraFields.MCPClientName)

	connResp := &schemas.BifrostMCPConnectResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{ClientName: "gamma"}}
	_, invalidated, err = p.PostMCPConnectionHook(newTestContext(), connResp, nil)
	require.NoError(t, err)
	assert.Equal(t, "gamma", invalidated.ExtraFields.MCPClientName)
}

func TestStarlarkMCPShortCircuitFollowsTheRequestType(t *testing.T) {
	p := loadStarlark(t, `
def pre_mcp_hook(ctx, req):
    if req.request_type == "responses_tool_call":
        return bifrost.short_circuit(response={"type": "function_call_output", "call_id": "c1", "output": "done"})
    return bifrost.short_circuit(response={"role": "tool", "content": "done"})
`, nil)
	_, sc, err := p.PreMCPHook(newTestContext(), &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "c"})
	require.NoError(t, err)
	require.NotNil(t, sc.Response)
	require.NotNil(t, sc.Response.ChatMessage)
	assert.Nil(t, sc.Response.ResponsesMessage)

	_, sc, err = p.PreMCPHook(newTestContext(), &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeResponsesToolCall, ClientName: "c"})
	require.NoError(t, err)
	require.NotNil(t, sc.Response)
	require.NotNil(t, sc.Response.ResponsesMessage, "a Responses tool call is answered with a Responses message")
	assert.Nil(t, sc.Response.ChatMessage)
	require.NotNil(t, sc.Response.ResponsesMessage.Type)
	assert.Equal(t, schemas.ResponsesMessageType("function_call_output"), *sc.Response.ResponsesMessage.Type)

	_, sc, err = p.PreMCPHook(newTestContext(), &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeListTools, ClientName: "c"})
	require.Error(t, err, "a message cannot answer a tool listing")
	requireFailClosed(t, err, sc.Error)
}

func TestStarlarkListSlicesChargeEveryElement(t *testing.T) {
	p := loadStarlarkWithLimits(t, "def pre_llm_hook(ctx, req):\n    copy = req.fallbacks[:]\n", schemas.StarlarkPluginLimits{MaxSteps: 1000})
	req := newChatRequest("first")
	for i := 0; i < 5000; i++ {
		req.ChatRequest.Fallbacks = append(req.ChatRequest.Fallbacks, schemas.Fallback{Provider: schemas.OpenAI, Model: "m"})
	}
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.Error(t, err, "slicing 5,000 fallbacks costs more than 1,000 steps")
	small := newChatRequest("one")
	small.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "m"}}
	_, _, err = p.PreLLMHook(newTestContext(), small)
	require.NoError(t, err)
}

func TestStarlarkContextSetBoundsKeysAndIntegers(t *testing.T) {
	p := loadStarlark(t, `
def pre_request_hook(ctx, req):
    if req.model == "long-key":
        ctx.set("k" * 1000, 1)
    elif req.model == "big-int":
        ctx.set("k", 1 << 100)
    else:
        ctx.set("k", 1 << 40)
`, nil)
	for _, model := range []string{"long-key", "big-int"} {
		req := newChatRequest("x")
		req.ChatRequest.Model = model
		require.Error(t, p.PreRequestHook(newTestContext(), req), model)
	}
	require.NoError(t, p.PreRequestHook(newTestContext(), newChatRequest("x")))
}

func TestStarlarkContextWritesCommitWithTheHook(t *testing.T) {
	p := loadStarlark(t, `
def pre_request_hook(ctx, req):
    ctx.set("phase", "ready")
    if req.model == "fail":
        fail("boom")

def pre_llm_hook(ctx, req):
    req.model = ctx.get("phase", "none")
    if req.input[0]["content"] == "stop":
        ctx.set("stopped", True)
        return bifrost.short_circuit(error=bifrost.error(message="stopped", status=400))
`, nil)
	ctx := newTestContext()
	failing := newChatRequest("x")
	failing.ChatRequest.Model = "fail"
	require.Error(t, p.PreRequestHook(ctx, failing))
	next := newChatRequest("x")
	_, _, err := p.PreLLMHook(ctx, next)
	require.NoError(t, err)
	assert.Equal(t, "none", next.ChatRequest.Model, "a failed hook's context writes must not reach later hooks")

	ctx = newTestContext()
	require.NoError(t, p.PreRequestHook(ctx, newChatRequest("x")))
	next = newChatRequest("x")
	_, _, err = p.PreLLMHook(ctx, next)
	require.NoError(t, err)
	assert.Equal(t, "ready", next.ChatRequest.Model, "a successful hook's context writes reach later hooks")

	ctx = newTestContext()
	_, sc, err := p.PreLLMHook(ctx, newChatRequest("stop"))
	require.NoError(t, err)
	require.NotNil(t, sc)
	assert.Equal(t, starlark.True, ctx.Value(pluginContextKey{plugin: "test", key: "stopped"}), "an accepted short circuit keeps its context writes")
}

func TestStarlarkHeaderHelpersChargeEveryScan(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    if req.path == "/read":
        v = req.header("x-missing")
        return
    req.set_header("x-a", "1")
    for i in range(20):
        req.delete_header("x-missing")
`, schemas.StarlarkPluginLimits{MaxSteps: 10_000})
	big := func(n int) map[string]string {
		h := make(map[string]string, n)
		for i := 0; i < n; i++ {
			h[fmt.Sprintf("h-%d", i)] = "v"
		}
		return h
	}
	_, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/read", Headers: big(50_000)})
	require.Error(t, err, "scanning 50,000 headers costs more than 10,000 steps")
	_, err = p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/edit", Headers: big(2000)})
	require.Error(t, err, "twenty scans of 2,000 headers cost more than 10,000 steps")
	req := &schemas.HTTPRequest{Path: "/edit", Headers: big(10)}
	_, err = p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "1", req.Headers["x-a"])
}

func TestStarlarkShadowedNoneIsNotATrivialReturn(t *testing.T) {
	p := loadStarlark(t, `
None = bifrost.http_response(status=418, body="teapot")

def http_pre_hook(ctx, req):
    return None
`, nil)
	assert.True(t, p.DeclaresPluginType(schemas.PluginTypeHTTP))
	resp, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 418, resp.StatusCode)
}

// heapBytesDuring reports the bytes the Go heap allocated while fn ran.
func heapBytesDuring(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestStarlarkOversizedValuesAreRefusedBeforeEncoding(t *testing.T) {
	limits := schemas.StarlarkPluginLimits{MaxValueBytes: 4096}.WithDefaults()
	huge := strings.Repeat("x", 16<<20)

	call := &proxyCall{thread: starlarkrt.NewThread("convert", 0, 0), limits: limits}
	proxy := call.newRoot(reflect.ValueOf(&schemas.HTTPRequest{Path: "/x", Body: []byte(huge)}))
	conv := call.conversion()
	var err error
	allocated := heapBytesDuring(func() { _, err = conv.ToGo(starlark.NewList([]starlark.Value{proxy}), 0) })
	require.ErrorContains(t, err, "exceeds size limit")
	assert.Less(t, allocated, uint64(1<<20), "a proxy over max_value_bytes was encoded before it was refused")

	p := loadStarlarkWithLimits(t, "def pre_llm_hook(ctx, req):\n    m = req.input[0]\n", schemas.StarlarkPluginLimits{MaxValueBytes: 4096})
	allocated = heapBytesDuring(func() { _, _, err = p.PreLLMHook(newTestContext(), newChatRequest(huge)) })
	require.Error(t, err)
	assert.Less(t, allocated, uint64(1<<20), "a message over max_value_bytes was encoded before it was refused")

	inject := loadStarlarkWithLimits(t, "def inject(trace):\n    fail('script ran')\n", schemas.StarlarkPluginLimits{MaxValueBytes: 4096})
	trace := &schemas.Trace{RequestID: "req-1", Attributes: map[string]any{"big": huge}}
	allocated = heapBytesDuring(func() { err = inject.Inject(context.Background(), trace) })
	require.ErrorContains(t, err, "trace exceeds max_value_bytes")
	assert.Less(t, allocated, uint64(1<<20), "a trace over max_value_bytes was encoded before it was refused")
}

func TestStarlarkDecodedProxyValuesChargeTheirContainers(t *testing.T) {
	limits := schemas.StarlarkPluginLimits{MaxValueBytes: 8 << 20}.WithDefaults()
	thread := starlarkrt.NewThread("convert", 0, 0)
	call := &proxyCall{thread: thread, limits: limits}
	headers := make(map[string]string, 20_000)
	for i := 0; i < 20_000; i++ {
		headers[fmt.Sprintf("%d", i)] = ""
	}
	proxy := call.newRoot(reflect.ValueOf(&schemas.HTTPRequest{Headers: headers}))
	conv := call.conversion()
	_, err := conv.ToGo(starlark.NewList([]starlark.Value{proxy}), 0)
	require.NoError(t, err)
	used, _ := thread.Allocs()
	assert.GreaterOrEqual(t, used, int64(20_000*32), "the decoded map's entries are charged, not only its JSON length")
}

func TestStarlarkHeaderInsertsChargeTheMapEntries(t *testing.T) {
	// Each hook builds 20,000 distinct keys; building them alone costs about 1.8 MB. A map entry
	// of a map[string]string holds two string headers (32 bytes), so 20,000 new entries add about
	// 640 KB on top, through either way of inserting a header.
	src := `
def http_pre_hook(ctx, req):
    mode = req.header("x-mode")
    for i in range(20000):
        k = "k" + str(i)
        if mode == "index":
            req.headers[k] = ""
        elif mode == "set":
            req.set_header(k, "")
`
	run := func(mode string, memory int) error {
		p := loadStarlarkWithLimits(t, src, schemas.StarlarkPluginLimits{MaxMemoryBytes: memory, MaxSteps: 1 << 30})
		_, err := p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-mode": mode}})
		return err
	}
	require.NoError(t, run("keys", 2_100_000), "building the keys alone fits")
	require.Error(t, run("index", 2_100_000), "20,000 req.headers inserts were not charged for their map entries")
	// set_header also pays per call for its arguments, so its bound sits higher.
	require.Error(t, run("set", 2_900_000), "20,000 set_header inserts were not charged for their map entries")
	for _, mode := range []string{"index", "set"} {
		require.NoError(t, run(mode, 8<<20), mode)
	}
}

func TestStarlarkVectorsOverMaxValueBytesAreRefusedBeforeEncoding(t *testing.T) {
	p := loadStarlarkWithLimits(t, "def post_llm_hook(ctx, resp, err):\n    v = resp.data[0].embedding\n", schemas.StarlarkPluginLimits{MaxValueBytes: 4096})
	for name, value := range map[string]float64{"zeros": 0, "long floats": 0.12345678912345678} {
		vector := make([]float64, 1<<20)
		for i := range vector {
			vector[i] = value
		}
		resp := &schemas.BifrostResponse{EmbeddingResponse: &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{Object: "embedding", Embedding: schemas.EmbeddingStruct{EmbeddingArray: vector}}},
		}}
		var err error
		allocated := heapBytesDuring(func() { _, _, err = p.PostLLMHook(newTestContext(), resp, nil) })
		require.Error(t, err, name)
		assert.Less(t, allocated, uint64(1<<20), "%s: a vector over max_value_bytes was encoded before it was refused", name)
	}
}

func TestStarlarkJSONGetRefusesAnOversizedValueBeforeDecodingIt(t *testing.T) {
	p := loadStarlarkWithLimits(t, "def http_pre_hook(ctx, req):\n    v = req.json_get(\"big\")\n", schemas.StarlarkPluginLimits{MaxValueBytes: 4096})
	body := []byte(`{"big":[0` + strings.Repeat(",0", 1<<19) + `]}`)
	var err error
	allocated := heapBytesDuring(func() {
		_, err = p.HTTPTransportPreHook(newTestContext(), &schemas.HTTPRequest{Path: "/x", Body: body})
	})
	require.Error(t, err)
	assert.Less(t, allocated, uint64(1<<20), "a JSON value over max_value_bytes was decoded before it was refused")

	small := &schemas.HTTPRequest{Path: "/x", Body: []byte(`{"big":[1,2]}`)}
	_, err = p.HTTPTransportPreHook(newTestContext(), small)
	require.NoError(t, err)
}

func TestStarlarkJSONViewsUseThePointerMarshaler(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    got = err.error.get("error")
    if got != "upstream broke":
        fail("err.error['error'] = %r" % got)
`, nil)
	upstream := &schemas.BifrostError{
		Error:       &schemas.ErrorField{Message: "upstream", Error: errors.New("upstream broke")},
		ExtraFields: schemas.BifrostErrorExtraFields{RequestType: schemas.ChatCompletionRequest},
	}
	_, _, err := p.PostLLMHook(newTestContext(), nil, upstream)
	require.NoError(t, err)
}

func TestStarlarkContextSetCopiesSlicedStrings(t *testing.T) {
	p := loadStarlark(t, `
def pre_request_hook(ctx, req):
    ctx.set(req.model[:8], req.model[:10])
`, nil)
	req := newChatRequest("x")
	model := strings.Repeat("m", 64<<10)
	req.ChatRequest.Model = model
	ctx := newTestContext()
	require.NoError(t, p.PreRequestHook(ctx, req))
	start := uintptr(unsafe.Pointer(unsafe.StringData(model)))
	inModel := func(s string) bool {
		at := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		return at >= start && at < start+uintptr(len(model))
	}
	found := false
	for k, v := range ctx.GetUserValues() {
		key, ok := k.(pluginContextKey)
		if !ok {
			continue
		}
		found = true
		assert.Equal(t, strings.Repeat("m", 8), key.key)
		assert.False(t, inModel(key.key), "the stored key keeps the whole request string alive")
		value, _ := v.(starlark.String)
		assert.Equal(t, starlark.String(strings.Repeat("m", 10)), value)
		assert.False(t, inModel(string(value)), "the stored value keeps the whole request string alive")
	}
	require.True(t, found, "ctx.set stored nothing")
}

func TestStarlarkJSONGetKeepsIntegersExact(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    req.json_set("id_copy", req.json_get("id"))
    req.json_set("nested_copy", req.json_get("nested"))
    req.json_set("ratio_copy", req.json_get("ratio"))
`, nil)
	req := &schemas.HTTPRequest{Path: "/x", Body: []byte(`{"id":9007199254740993,"nested":[{"n":-9007199254740993}],"ratio":1.5}`)}
	_, err := p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	body := string(req.Body)
	assert.Contains(t, body, `"id_copy":9007199254740993`, body)
	assert.Contains(t, body, `"nested_copy":[{"n":-9007199254740993}]`, body)
	assert.Contains(t, body, `"ratio_copy":1.5`, body)
}

func TestStarlarkJSONSetChargesTheArrayPadding(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    req.json_set(req.header("x-path"), 1)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	run := func(path, body string) (string, error) {
		req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-path": path}, Body: []byte(body)}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		return string(req.Body), err
	}
	// An escaped digit is still an index to the setter, and so is a number that wraps past 64 bits.
	for _, path := range []string{"a.5000000", "missing.5000000", "a.0.b.5000000", `a.\5\0\0\0\0\0\0`, `missing.\5000000`, "a.18446744073714551616"} {
		var err error
		allocated := heapBytesDuring(func() { _, err = run(path, `{"a":[]}`) })
		require.Error(t, err, "%s pads millions of nulls past a 1 MiB budget", path)
		assert.Less(t, allocated, uint64(4<<20), "%s: the padding was built before it was refused", path)
	}
	for path, want := range map[string]string{
		"a.1":  `{"a":[0,1]}`,
		"a.-1": `{"a":[0,1]}`,
		"a.0":  `{"a":[1]}`,
		"a.3":  `{"a":[0,null,null,1]}`,
		"b.2":  `{"a":[0],"b":[null,null,1]}`,
	} {
		got, err := run(path, `{"a":[0]}`)
		require.NoError(t, err, path)
		assert.JSONEq(t, want, got, path)
	}
}

func TestStarlarkAssigningAMapCopiesIt(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    if req.path == "/written":
        req.headers["x-a"] = "1"
    req.query = req.headers
    req.query["q"] = "2"
`, nil)
	for _, path := range []string{"/written", "/untouched"} {
		req := &schemas.HTTPRequest{Path: path, Headers: map[string]string{"x-a": "1"}, Query: map[string]string{}}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		require.NoError(t, err, path)
		assert.Equal(t, map[string]string{"x-a": "1"}, req.Headers, "%s: a write to the assigned query changed the headers", path)
		assert.Equal(t, map[string]string{"x-a": "1", "q": "2"}, req.Query, path)
	}
}

func TestStarlarkListPopChargesTheElementsItMoves(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def pre_llm_hook(ctx, req):
    for i in range(len(req.fallbacks)):
        req.fallbacks.pop(0)
`, schemas.StarlarkPluginLimits{MaxSteps: 1_000_000})
	req := newChatRequest("x")
	for i := 0; i < 5000; i++ {
		req.ChatRequest.Fallbacks = append(req.ChatRequest.Fallbacks, schemas.Fallback{Provider: schemas.OpenAI, Model: "m"})
	}
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.Error(t, err, "popping 5,000 fallbacks from the front moves about 12.5 million elements")
	small := newChatRequest("x")
	small.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}}
	_, _, err = p.PreLLMHook(newTestContext(), small)
	require.NoError(t, err)
	assert.Empty(t, small.ChatRequest.Fallbacks)
}

func TestStarlarkContextSetChargesTheCopiesItMakes(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def pre_request_hook(ctx, req):
    s = "v" * 4096
    for i in range(2000):
        ctx.set("k", s)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	err := p.PreRequestHook(newTestContext(), newChatRequest("x"))
	require.Error(t, err, "2,000 copies of a 4 KiB string exceed a 1 MiB budget")
	assert.Contains(t, err.Error(), "exceeded memory allocation limits")
	small := loadStarlarkWithLimits(t, "def pre_request_hook(ctx, req):\n    ctx.set(\"k\", \"v\" * 4096)\n", schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	require.NoError(t, small.PreRequestHook(newTestContext(), newChatRequest("x")))
}

func TestStarlarkJSONGetRefusesIntegersItCannotKeepExact(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    req.json_set("copy", req.json_get(req.header("x-path")))
`, nil)
	run := func(path, body string) (string, error) {
		req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-path": path}, Body: []byte(body)}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		return string(req.Body), err
	}
	for _, body := range []string{`{"v":18446744073709551616}`, `{"v":-9223372036854775809}`, `{"v":[1,18446744073709551617]}`} {
		got, err := run("v", body)
		require.Error(t, err, "%s: json_get returned a value that is not the integer in the body", body)
		assert.Equal(t, body, got, "a refused hook leaves the body as it was")
	}
	for body, want := range map[string]string{
		`{"v":18446744073709551615}`:      `18446744073709551615`,
		`{"v":-9223372036854775808}`:      `-9223372036854775808`,
		`{"v":12345678901234567890123.5}`: `1.2345678901234568e+22`,
	} {
		got, err := run("v", body)
		require.NoError(t, err, body)
		assert.Contains(t, got, `"copy":`+want, body)
	}
}

func TestStarlarkJSONSetChargesPaddingThatReplacesAScalar(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    req.json_set(req.header("x-path"), 1)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	run := func(path, body string) (string, error) {
		req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-path": path}, Body: []byte(body)}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		return string(req.Body), err
	}
	for _, parent := range []string{`null`, `5`, `"s"`, `true`} {
		body := `{"a":` + parent + `}`
		var err error
		allocated := heapBytesDuring(func() { _, err = run("a.5000000", body) })
		require.Error(t, err, "%s: replacing the scalar pads millions of nulls past a 1 MiB budget", body)
		assert.Less(t, allocated, uint64(4<<20), "%s: the padding was built before it was refused", body)
		got, err := run("a.3", body)
		require.NoError(t, err, body)
		assert.JSONEq(t, `{"a":[null,null,null,1]}`, got, body)
	}
	got, err := run("a.5000000", `{"a":{}}`)
	require.NoError(t, err, "an index into an object is a key and pads nothing")
	assert.JSONEq(t, `{"a":{"5000000":1}}`, got)
}

func TestStarlarkAssigningAStructGivesEachCopyItsOwnNestedFields(t *testing.T) {
	for _, writeFirst := range []bool{true, false} {
		src := "def post_llm_hook(ctx, resp, err):\n"
		if writeFirst {
			src += "    resp.data[0].video_segment.start_offset_sec = 5\n"
		}
		src += "    resp.data.append(resp.data[0])\n    resp.data[1].video_segment.start_offset_sec = 9\n"
		p := loadStarlark(t, src, nil)
		original := &schemas.EmbeddingVideoSegment{StartOffsetSec: 1}
		resp := &schemas.BifrostResponse{EmbeddingResponse: &schemas.BifrostEmbeddingResponse{Data: []schemas.EmbeddingData{{VideoSegment: original}}}}
		out, _, err := p.PostLLMHook(newTestContext(), resp, nil)
		require.NoError(t, err)
		data := out.EmbeddingResponse.Data
		require.Len(t, data, 2)
		want := 1
		if writeFirst {
			want = 5
		}
		assert.Equal(t, want, data[0].VideoSegment.StartOffsetSec, "writeFirst=%v: a write to the appended copy reached the original row", writeFirst)
		assert.Equal(t, 9, data[1].VideoSegment.StartOffsetSec, "writeFirst=%v", writeFirst)
		assert.Equal(t, 1, original.StartOffsetSec, "the response the hook received must not be written")
	}
}

// TestStarlarkJSONSetRefusesPaddingThatOverflows pins that indexes whose padding does not fit an
// int are refused, so their sum never wraps into a total that is not charged.
func TestStarlarkJSONSetRefusesPaddingThatOverflows(t *testing.T) {
	free := func(int) error { return nil }
	for _, path := range []string{
		"a.9223372036854775807.9223372036854775807",
		"a.4611686018427387904.4611686018427387904",
		"a" + strings.Repeat(".999999999999999999", 10),
	} {
		padding, err := jsonSetPadding([]byte(`{}`), path, free)
		require.Error(t, err, "%s: padding %d", path, padding)
	}
	padding, err := jsonSetPadding([]byte(`{}`), "a.999999999999999999", free)
	require.NoError(t, err)
	assert.Equal(t, 999999999999999999, padding)
}

// TestStarlarkJSONSetPaddingPreflightCopiesNoParent pins that looking up each index's parent
// reads the body in place.
func TestStarlarkJSONSetPaddingPreflightCopiesNoParent(t *testing.T) {
	body := []byte(`{"a":[{"b":[{"c":[],"big":"` + strings.Repeat("x", 4<<20) + `"}]}]}`)
	for _, path := range []string{"a.0.b.0.c.3", "0.0.0.0"} {
		var padding int
		var err error
		allocated := heapBytesDuring(func() { padding, err = jsonSetPadding(body, path, func(int) error { return nil }) })
		require.NoError(t, err, path)
		assert.Less(t, allocated, uint64(len(body)/2), "%s: the preflight copied the body or a parent", path)
		if path == "a.0.b.0.c.3" {
			assert.Equal(t, 3, padding)
		}
	}
}

// TestStarlarkJSONPathsNameKeysAndIndexesOnly pins that the JSON helpers take a path of keys and
// indexes: a projection, wildcard, modifier, pipe or multipath, whose result or rewrite can be
// many times the body, is refused before any work, and an escaped character is a key's own.
func TestStarlarkJSONPathsNameKeysAndIndexesOnly(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    op, path = req.header("x-op"), req.header("x-path")
    if op == "get":
        req.json_set("got", req.json_get(path))
    elif op == "set":
        req.json_set(path, "v" * 2000)
    else:
        req.json_delete(path)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20, MaxValueBytes: 4096})
	run := func(op, path, body string) (string, error) {
		req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-op": op, "x-path": path}, Body: []byte(body)}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		return string(req.Body), err
	}
	items := `{"items":[` + strings.TrimSuffix(strings.Repeat(`{"name":0},`, 3000), ",") + `]}`
	multipath := "[" + strings.TrimSuffix(strings.Repeat("items,", 200), ",") + "]"
	for _, tc := range []struct{ op, path string }{
		{"get", "items.#.name"}, {"get", "items.#"}, {"get", "@pretty"}, {"get", "items.@reverse"}, {"get", multipath},
		{"get", "{items,items}"}, {"get", "it*"}, {"get", "item?"}, {"get", "items|0"}, {"get", "!true"},
		{"set", "items.#.name"}, {"set", "it*"}, {"set", "items|0"}, {"set", "@this"},
		{"delete", "items.#.name"}, {"delete", "item?"},
	} {
		var body string
		var err error
		allocated := heapBytesDuring(func() { body, err = run(tc.op, tc.path, items) })
		require.Error(t, err, "%s %s", tc.op, tc.path)
		assert.ErrorContains(t, checkJSONPath("json_"+tc.op, tc.path), "names keys and indexes only", "%s %s", tc.op, tc.path)
		assert.Equal(t, items, body, "%s %s: a refused path changes nothing", tc.op, tc.path)
		assert.Less(t, allocated, uint64(1<<20), "%s %s: the path was evaluated before it was refused", tc.op, tc.path)
	}
	body, err := run("get", `a\#b.c\*`, `{"a#b":{"c*":7}}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"a#b":{"c*":7},"got":7}`, body)
	body, err = run("delete", `a\.b`, `{"a.b":1,"a":{"b":2}}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":{"b":2}}`, body)
}

// TestStarlarkJSONViewsKeepIntegersExact pins that a value a script sees in its JSON form keeps
// every integer exact, read and written back.
func TestStarlarkJSONViewsKeepIntegersExact(t *testing.T) {
	p := loadStarlark(t, `
def post_llm_hook(ctx, resp, err):
    if resp.prompt_filter_results["id"] != 9007199254740993:
        fail("id read as %r" % resp.prompt_filter_results["id"])
    resp.prompt_filter_results = {"copy": resp.prompt_filter_results, "created": resp.created}
`, nil)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "r", Created: 9007199254740993, PromptFilterResults: json.RawMessage(`{"id":9007199254740993,"ratio":1.5}`)}}
	out, _, err := p.PostLLMHook(newTestContext(), resp, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"copy":{"id":9007199254740993,"ratio":1.5},"created":9007199254740993}`, string(out.ChatResponse.PromptFilterResults))
	// JSONEq compares numbers as float64, which cannot tell this integer from its neighbour.
	var written struct {
		Copy    struct{ ID json.Number } `json:"copy"`
		Created json.Number              `json:"created"`
	}
	decoder := json.NewDecoder(bytes.NewReader(out.ChatResponse.PromptFilterResults))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&written))
	assert.Equal(t, "9007199254740993", written.Copy.ID.String())
	assert.Equal(t, "9007199254740993", written.Created.String())

	call := &proxyCall{thread: starlarkrt.NewThread("t", 0, 0), limits: schemas.StarlarkPluginLimits{}.WithDefaults()}
	decoded, _, isProxy, err := proxyToGo(call.thread, call.newRoot(reflect.ValueOf(resp.ChatResponse)), 1<<20)
	require.NoError(t, err)
	require.True(t, isProxy)
	assert.Equal(t, int64(9007199254740993), decoded.(map[string]interface{})["created"])
}

// TestStarlarkListViewsFailOnceTheirElementIsReplaced pins that assigning to a list index ends
// the views read from that index before: they would otherwise read and write the new element.
// Views of other indexes and a fresh lookup of the same index keep working.
func TestStarlarkListViewsFailOnceTheirElementIsReplaced(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    path = ctx.get("path")
    first = req.fallbacks[0]
    second = req.fallbacks[1]
    req.fallbacks[0] = {"provider": "openai", "model": "n"}
    if path == "write":
        first.model = "z"
    elif path == "read":
        req.model = first.model
    elif path == "other":
        second.model = "z"
        req.model = second.model
    elif path == "fresh":
        req.fallbacks[0].model = "z"
        req.model = req.fallbacks[0].model
`, nil)
	run := func(path string) (string, []schemas.Fallback, error) {
		req := newChatRequest("x")
		req.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}}
		ctx := newTestContext()
		ctx.SetValue(pluginContextKey{plugin: "test", key: "path"}, starlark.String(path))
		_, _, err := p.PreLLMHook(ctx, req)
		return req.ChatRequest.Model, req.ChatRequest.Fallbacks, err
	}
	for _, path := range []string{"write", "read"} {
		model, fallbacks, err := run(path)
		require.Error(t, err, "%s: a view of a replaced element reached the new one", path)
		assert.ErrorContains(t, err, "read before a pop, clear or replacement of its list moved it", path)
		assert.Equal(t, "gpt-4o", model, "%s: a failed hook changes nothing", path)
		assert.Equal(t, "a", fallbacks[0].Model, "%s: a failed hook changes nothing", path)
	}
	model, fallbacks, err := run("other")
	require.NoError(t, err, "a view of another index is untouched")
	assert.Equal(t, "z", model)
	assert.Equal(t, []string{"n", "z"}, []string{fallbacks[0].Model, fallbacks[1].Model})
	model, fallbacks, err = run("fresh")
	require.NoError(t, err, "a lookup made after the assignment reads the new element")
	assert.Equal(t, "z", model)
	assert.Equal(t, "z", fallbacks[0].Model)
}

// TestStarlarkListViewsFailOnceAnEnclosingFieldIsReplaced pins that assigning a struct field ends
// the views of list elements read below it before, at any depth: they would otherwise read and
// write the new value's elements. A view of the field itself and lookups made after the
// assignment keep working, and the assignment is refused while a loop runs over a list below it.
func TestStarlarkListViewsFailOnceAnEnclosingFieldIsReplaced(t *testing.T) {
	p := loadStarlark(t, `
NEW = [{"type": "url", "url": "u", "name": "new0"}, {"type": "url", "url": "u", "name": "new1"}]

def pre_llm_hook(ctx, req):
    path = ctx.get("path")
    params = req.params
    saved = req.params.mcp_servers[0]
    if path == "loop":
        for server in req.params.mcp_servers:
            req.params = {"mcp_servers": NEW}
        return
    if path == "same value":
        req.params = req.params
    elif path == "none":
        req.params = None
    else:
        req.params = {"mcp_servers": NEW}
    if path in ("write", "same value"):
        saved.name = "z"
    elif path in ("read", "none"):
        req.model = saved.name
    elif path == "field view":
        params.mcp_servers[0].name = "z"
        req.model = params.mcp_servers[0].name
    elif path == "fresh":
        req.params.mcp_servers[0].name = "z"
        req.model = req.params.mcp_servers[0].name

def post_llm_hook(ctx, resp, err):
    saved = resp.extra_fields.routing_metadata.calls[0]
    if ctx.get("path") == "two up":
        resp.extra_fields = {"routing_metadata": {"calls": [{"provider_used": "new"}]}}
    else:
        resp.extra_fields.routing_metadata = {"calls": [{"provider_used": "new"}]}
    saved.provider_used = "z"
`, nil)
	withPath := func(path string) *schemas.BifrostContext {
		ctx := newTestContext()
		ctx.SetValue(pluginContextKey{plugin: "test", key: "path"}, starlark.String(path))
		return ctx
	}
	const staleView = "read before a pop, clear or replacement of its list moved it"
	run := func(path string) (string, *schemas.ChatParameters, error) {
		req := newChatRequest("x")
		req.ChatRequest.Params = &schemas.ChatParameters{MCPServers: []schemas.ChatMCPServer{{Name: "old0"}, {Name: "old1"}}}
		_, _, err := p.PreLLMHook(withPath(path), req)
		return req.ChatRequest.Model, req.ChatRequest.Params, err
	}
	for _, path := range []string{"write", "read", "same value", "none"} {
		model, params, err := run(path)
		require.Error(t, err, "%s: a view of an element below a replaced field was still usable", path)
		assert.ErrorContains(t, err, staleView, path)
		assert.Equal(t, "gpt-4o", model, "%s: a failed hook changes nothing", path)
		require.NotNil(t, params, path)
		assert.Equal(t, "old0", params.MCPServers[0].Name, "%s: a failed hook changes nothing", path)
	}
	for _, path := range []string{"field view", "fresh"} {
		model, params, err := run(path)
		require.NoError(t, err, "%s: a lookup made after the assignment reads the new value", path)
		assert.Equal(t, "z", model, path)
		assert.Equal(t, []string{"z", "new1"}, []string{params.MCPServers[0].Name, params.MCPServers[1].Name}, path)
	}
	_, params, err := run("loop")
	require.ErrorContains(t, err, "while a loop iterates over it")
	assert.Equal(t, "old0", params.MCPServers[0].Name, "a failed hook changes nothing")

	for _, path := range []string{"one up", "two up"} {
		resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "r"}}
		resp.ChatResponse.ExtraFields.RoutingMetadata = &schemas.BifrostRoutingMetadata{Calls: []schemas.BifrostRoutingCall{{ProviderUsed: schemas.Ptr("old")}}}
		_, _, err := p.PostLLMHook(withPath(path), resp, nil)
		require.Error(t, err, "%s: a view below a replaced ancestor was still usable", path)
		assert.ErrorContains(t, err, staleView, path)
	}
}

// TestStarlarkMapMembershipIgnoresValueConversion pins that "in" answers whether the key is in
// the map, whatever converting its value would do, while reading the value still fails.
func TestStarlarkMapMembershipIgnoresValueConversion(t *testing.T) {
	description := strings.Repeat("d", 4096)
	newResp := func() *schemas.BifrostMCPResponse {
		return &schemas.BifrostMCPResponse{BifrostMCPListToolsResponse: &schemas.BifrostMCPListToolsResponse{Tools: map[string]schemas.ChatTool{
			"tool": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "tool", Description: &description}},
		}}}
	}
	limits := schemas.StarlarkPluginLimits{MaxValueBytes: 1024}
	p := loadStarlarkWithLimits(t, `
def post_mcp_hook(ctx, resp, err):
    if "tool" not in resp.tools:
        fail("tool reported absent")
    if "nope" in resp.tools:
        fail("nope reported present")
`, limits)
	_, _, err := p.PostMCPHook(newTestContext(), newResp(), nil)
	require.NoError(t, err)

	p = loadStarlarkWithLimits(t, "def post_mcp_hook(ctx, resp, err):\n    v = resp.tools[\"tool\"]\n", limits)
	_, _, err = p.PostMCPHook(newTestContext(), newResp(), nil)
	require.ErrorContains(t, err, "exceeds size limit")
}

func TestStarlarkListViewsFailOnceAPopShiftsTheirElement(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    path = ctx.get("path")
    first = req.fallbacks[0]
    sliced = req.fallbacks[:1]
    last = req.fallbacks[2]
    if path == "slice":
        req.fallbacks.pop(0)
        req.model = sliced[0].model
    elif path == "index":
        req.fallbacks.pop(0)
        req.model = first.model
    elif path == "write":
        req.fallbacks.pop(0)
        first.model = "z"
    elif path == "clear":
        req.fallbacks.clear()
        req.fallbacks.append({"provider": "openai", "model": "n"})
        req.model = first.model
    elif path == "popped-last":
        req.fallbacks.pop()
        req.model = first.model
    elif path == "before-pop":
        req.fallbacks.pop(1)
        req.model = first.model
    elif path == "fresh":
        req.fallbacks.pop(0)
        req.model = req.fallbacks[0].model
`, nil)
	run := func(path string) (string, []schemas.Fallback, error) {
		req := newChatRequest("x")
		req.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}, {Provider: schemas.OpenAI, Model: "c"}}
		ctx := newTestContext()
		ctx.SetValue(pluginContextKey{plugin: "test", key: "path"}, starlark.String(path))
		_, _, err := p.PreLLMHook(ctx, req)
		return req.ChatRequest.Model, req.ChatRequest.Fallbacks, err
	}
	for _, path := range []string{"slice", "index", "write", "clear"} {
		model, fallbacks, err := run(path)
		require.Error(t, err, "%s: a view whose element was shifted read or wrote another element", path)
		assert.ErrorContains(t, err, "read before a pop, clear or replacement of its list moved it", path)
		assert.Equal(t, "gpt-4o", model, "%s: a failed hook changes nothing", path)
		assert.Len(t, fallbacks, 3, "%s: a failed hook changes nothing", path)
	}
	for path, want := range map[string]string{"popped-last": "a", "before-pop": "a", "fresh": "b"} {
		model, _, err := run(path)
		require.NoError(t, err, "%s: the view's element did not move", path)
		assert.Equal(t, want, model, path)
	}
}

func TestStarlarkRecoverRefusesAMissingResponse(t *testing.T) {
	p := loadStarlark(t, "def post_llm_hook(ctx, resp, err):\n    return bifrost.recover(response=None)\n", nil)
	upstream := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream failed"}}
	upstream.ExtraFields.RequestType = schemas.ChatCompletionRequest
	upstream.ExtraFields.Provider = schemas.OpenAI
	got, gotErr, err := p.PostLLMHook(newTestContext(), nil, upstream)
	require.Error(t, err, "recover without a response must not turn the upstream error into a success")
	assert.ErrorContains(t, err, "recover: response must not be None")
	assert.Nil(t, got, "no response replaces the error")
	assert.Same(t, upstream, gotErr, "the upstream error is kept")
}

func TestStarlarkHeaderLookupIsDeterministicAcrossCaseVariants(t *testing.T) {
	p := loadStarlark(t, `
def http_pre_hook(ctx, req):
    req.set_header("x-got", "%s,%s,%s" % (req.header("X-Mode"), req.header("x-mode"), req.header("X-MODE")))
`, nil)
	for i := 0; i < 50; i++ {
		req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"X-Mode": "A", "x-mode": "B"}}
		_, err := p.HTTPTransportPreHook(newTestContext(), req)
		require.NoError(t, err)
		require.Equal(t, "A,B,A", req.Headers["x-got"], "run %d: an exact match wins, otherwise the first key in byte order", i)
	}
}

func TestStarlarkJSONSetDoesNotPadAForcedKeyParent(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    req.json_set(req.header("x-path"), 1)
`, schemas.StarlarkPluginLimits{MaxMemoryBytes: 1 << 20})
	req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-path": ":a.5000000"}, Body: []byte(`{"a":{}}`)}
	_, err := p.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err, "the forced key names the existing object, so the index is a key and pads nothing")
	assert.JSONEq(t, `{"a":{"5000000":1}}`, string(req.Body))
}

func TestStarlarkListShiftHistoryStaysBoundedForTailPops(t *testing.T) {
	call := &proxyCall{}
	list := &node{call: call, root: &proxyRoot{}, member: -1}
	first := list.child(nil, 0, nil)
	const n = 5000
	for i := n - 1; i > 0; i-- {
		list.recordShift(i)
		require.False(t, first.stale(), "a pop of index %d moves nothing before it", i)
	}
	var buf [64]byte
	assert.LessOrEqual(t, len(call.shifts[string(list.pathKey(buf[:0]))]), 1, "a pop at or after an earlier one's index adds nothing a view check must scan")
	later := list.child(nil, 3, nil)
	list.recordShift(0)
	assert.True(t, first.stale(), "a pop of index 0 moves the first element")
	assert.True(t, later.stale(), "a pop of index 0 moves every element")
	list.recordShift(7)
	fresh := list.child(nil, 2, nil)
	list.recordShift(5)
	assert.False(t, fresh.stale(), "a pop after index 2 moves nothing before it")
}

func TestStarlarkJSONSetChargesThePaddingPreflightBeforeItsWork(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    req.json_set(req.header("x-path"), 1)
`, schemas.StarlarkPluginLimits{MaxSteps: 20000, MaxMemoryBytes: 4 << 20})
	path := strings.TrimSuffix(strings.Repeat("0.", 10000), ".")
	req := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"x-path": path}, Body: []byte(`{}`)}
	var err error
	allocated := heapBytesDuring(func() { _, err = p.HTTPTransportPreHook(newTestContext(), req) })
	require.Error(t, err, "a path of 10,000 indexes costs more than 20,000 steps to look up")
	assert.Less(t, allocated, uint64(8<<20), "the preflight built every parent path before charging for them")
	assert.Equal(t, `{}`, string(req.Body))

	ok := loadStarlarkWithLimits(t, `
def http_pre_hook(ctx, req):
    req.json_set("a.b.2.c", 1)
`, schemas.StarlarkPluginLimits{MaxSteps: 20000, MaxMemoryBytes: 4 << 20})
	req = &schemas.HTTPRequest{Path: "/x", Body: []byte(`{"a":{"b":[]}}`)}
	_, err = ok.HTTPTransportPreHook(newTestContext(), req)
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":{"b":[null,null,{"c":1}]}}`, string(req.Body))
}

func TestStarlarkListViewsFailOnceTheListIsReplaced(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    path = ctx.get("path")
    first = req.fallbacks[0]
    req.fallbacks = [{"provider": "openai", "model": "n"}]
    if path == "read":
        req.model = first.model
    elif path == "write":
        first.model = "z"
    elif path == "fresh":
        req.model = req.fallbacks[0].model
`, nil)
	run := func(path string) (string, []schemas.Fallback, error) {
		req := newChatRequest("x")
		req.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}}
		ctx := newTestContext()
		ctx.SetValue(pluginContextKey{plugin: "test", key: "path"}, starlark.String(path))
		_, _, err := p.PreLLMHook(ctx, req)
		return req.ChatRequest.Model, req.ChatRequest.Fallbacks, err
	}
	for _, path := range []string{"read", "write"} {
		model, fallbacks, err := run(path)
		require.Error(t, err, "%s: a view of the replaced list reached the new list", path)
		assert.ErrorContains(t, err, "read before a pop, clear or replacement of its list moved it", path)
		assert.Equal(t, "gpt-4o", model, "%s: a failed hook changes nothing", path)
		assert.Equal(t, "a", fallbacks[0].Model, "%s: a failed hook changes nothing", path)
	}
	model, fallbacks, err := run("fresh")
	require.NoError(t, err, "a read after the replacement sees the new list")
	assert.Equal(t, "n", model)
	assert.Equal(t, []schemas.Fallback{{Provider: schemas.OpenAI, Model: "n"}}, fallbacks)
}

func TestStarlarkListCannotShrinkWhileALoopIteratesIt(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    op = ctx.get("op")
    seen = []
    for f in req.fallbacks:
        seen.append(f.model)
        if op == "pop" and f.model == "a":
            req.fallbacks.pop(0)
        elif op == "clear" and f.model == "a":
            req.fallbacks.clear()
        elif op == "assign" and f.model == "a":
            req.fallbacks[1] = {"provider": "openai", "model": "z"}
        elif op == "append" and f.model == "a":
            req.fallbacks.append({"provider": "openai", "model": "d"})
    if op == "after":
        req.fallbacks.pop(0)
    if op == "assign after":
        req.fallbacks[1] = {"provider": "openai", "model": "z"}
    req.model = ",".join(seen)
`, nil)
	run := func(op string) (string, int, error) {
		req := newChatRequest("x")
		req.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}, {Provider: schemas.OpenAI, Model: "c"}}
		ctx := newTestContext()
		ctx.SetValue(pluginContextKey{plugin: "test", key: "op"}, starlark.String(op))
		_, _, err := p.PreLLMHook(ctx, req)
		return req.ChatRequest.Model, len(req.ChatRequest.Fallbacks), err
	}
	for _, op := range []string{"pop", "clear"} {
		_, n, err := run(op)
		require.Error(t, err, "%s inside the loop would make it skip an element", op)
		assert.ErrorContains(t, err, op+": cannot change a list while a loop iterates over it")
		assert.Equal(t, 3, n, "%s: a failed hook changes nothing", op)
	}
	model, n, err := run("append")
	require.NoError(t, err, "an append does not change the elements the loop visits")
	assert.Equal(t, "a,b,c", model)
	assert.Equal(t, 4, n)
	model, n, err = run("after")
	require.NoError(t, err, "a pop after the loop ends is allowed")
	assert.Equal(t, "a,b,c", model)
	assert.Equal(t, 2, n)

	_, n, err = run("assign")
	require.Error(t, err, "replacing an element inside the loop would make it visit a value the list did not start with")
	assert.ErrorContains(t, err, "cannot change a list while a loop iterates over it")
	assert.Equal(t, 3, n, "a failed hook changes nothing")
	model, _, err = run("assign after")
	require.NoError(t, err, "replacing an element after the loop ends is allowed")
	assert.Equal(t, "a,b,c", model)
}

// TestStarlarkProxyMethodsRefuseArgumentsTheyDoNotTake pins that every method a list or map view
// has refuses a call with more arguments than it takes, before it changes anything, so no call
// succeeds while ignoring what the script passed.
func TestStarlarkProxyMethodsRefuseArgumentsTheyDoNotTake(t *testing.T) {
	most := map[string]int{
		"list.append": 1, "list.clear": 0, "list.extend": 1, "list.pop": 1,
		"map.get": 2, "map.items": 0, "map.keys": 0, "map.pop": 2, "map.values": 0,
	}
	listNames := (&listProxy{}).AttrNames()
	mapNames := (&mapProxy{}).AttrNames()
	require.Len(t, most, len(listNames)+len(mapNames), "a method was added or removed: give it a row with the most arguments it takes")
	check := func(kind, target, hook string, names []string, run func(p *StarlarkPlugin) error) {
		for _, name := range names {
			takes, ok := most[kind+"."+name]
			require.True(t, ok, "%s.%s has no row", kind, name)
			args := strings.TrimSuffix(strings.Repeat("0, ", takes+1), ", ")
			p := loadStarlark(t, fmt.Sprintf("def %s(ctx, req):\n    %s.%s(%s)\n", hook, target, name, args), nil)
			err := run(p)
			require.Error(t, err, "%s.%s(%s) takes at most %d arguments", kind, name, args, takes)
			assert.ErrorContains(t, err, "argument", "%s.%s(%s)", kind, name, args)
		}
	}
	check("list", "req.fallbacks", "pre_llm_hook", listNames, func(p *StarlarkPlugin) error {
		req := newChatRequest("x")
		req.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}, {Provider: schemas.OpenAI, Model: "b"}}
		_, _, err := p.PreLLMHook(newTestContext(), req)
		assert.Len(t, req.ChatRequest.Fallbacks, 2, "a refused call changes nothing")
		return err
	})
	check("map", "req.headers", "http_pre_hook", mapNames, func(p *StarlarkPlugin) error {
		ctx, logged := scopedTestContext()
		r := &schemas.HTTPRequest{Path: "/x", Headers: map[string]string{"a": "b"}}
		if _, err := p.HTTPTransportPreHook(ctx, r); err == nil {
			return nil
		}
		assert.Len(t, r.Headers, 1, "a refused call changes nothing")
		return errors.New(logged())
	})
}

func TestStarlarkListAppendChargesTheElementsAGrowingListCopies(t *testing.T) {
	p := loadStarlarkWithLimits(t, `
def pre_llm_hook(ctx, req):
    req.fallbacks.append({"provider": "openai", "model": "last"})
`, schemas.StarlarkPluginLimits{MaxSteps: 150_000})
	req := newChatRequest("x")
	for i := 0; i < 100_000; i++ {
		req.ChatRequest.Fallbacks = append(req.ChatRequest.Fallbacks, schemas.Fallback{Provider: schemas.OpenAI, Model: "m"})
	}
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.Error(t, err, "the first append to a 100,000-element list copies it twice: once to own it, once to grow it")
	assert.Len(t, req.ChatRequest.Fallbacks, 100_000, "a failed hook changes nothing")
	small := newChatRequest("x")
	small.ChatRequest.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "a"}}
	_, _, err = p.PreLLMHook(newTestContext(), small)
	require.NoError(t, err)
	assert.Len(t, small.ChatRequest.Fallbacks, 2)
}
