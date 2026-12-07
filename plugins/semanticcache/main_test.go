package semanticcache

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/stretchr/testify/require"
)

// TestResolveCacheKey pins that the cache key is the caller's own value. Tenant isolation is
// carried by the identity scope folded into the request hash, never by rewriting the key, so the
// stored cache_key stays the raw value and DELETE /api/cache/clear-by-key/{key} reaches every
// identity's entries under it. Pure-logic test - no vector store needed.
func TestResolveCacheKey(t *testing.T) {
	plugin := &Plugin{config: &Config{DefaultCacheKey: "shared-default-bucket"}}

	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}

	t.Run("no header falls back to default_cache_key", func(t *testing.T) {
		key, ok := plugin.resolveCacheKey(newCtx())
		if !ok || key != "shared-default-bucket" {
			t.Fatalf("got (%q, %v), want (\"shared-default-bucket\", true)", key, ok)
		}
	})

	t.Run("explicit header wins over default_cache_key", func(t *testing.T) {
		ctx := newCtx()
		ctx.SetValue(CacheKey, "tenant-x")
		key, ok := plugin.resolveCacheKey(ctx)
		if !ok || key != "tenant-x" {
			t.Fatalf("got (%q, %v), want (\"tenant-x\", true)", key, ok)
		}
	})

	t.Run("no cache key configured or supplied, caching skipped", func(t *testing.T) {
		bare := &Plugin{config: &Config{}}
		if _, ok := bare.resolveCacheKey(newCtx()); ok {
			t.Fatal("expected caching to be skipped with no cache key available")
		}
	})

	t.Run("a virtual key on the request leaves the key unchanged", func(t *testing.T) {
		ctx := newCtx()
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-A")
		ctx.SetValue(CacheKey, "session-1")
		key, ok := plugin.resolveCacheKey(ctx)
		if !ok || key != "session-1" {
			t.Fatalf("got (%q, %v), want (\"session-1\", true)", key, ok)
		}
	})

	t.Run("a key shaped like vk:<id>:<key> is an ordinary key", func(t *testing.T) {
		ctx := newCtx()
		ctx.SetValue(CacheKey, "vk:vk-A:shared-default-bucket")
		key, ok := plugin.resolveCacheKey(ctx)
		if !ok || key != "vk:vk-A:shared-default-bucket" {
			t.Fatalf("got (%q, %v), want the key unchanged", key, ok)
		}
	})
}

// TestResolveCacheThreshold covers the floor: a caller may raise the similarity bar but
// never lower it below the operator's configured value.
func TestResolveCacheThreshold(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	plugin := &Plugin{config: &Config{Threshold: 0.8}, logger: logger}

	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}

	tests := []struct {
		name      string
		override  any
		wantValue float64
	}{
		{"no override, uses configured threshold", nil, 0.8},
		{"override of 0 (defeat attempt) is floored at configured threshold", 0.0, 0.8},
		{"override below configured is floored at configured threshold", 0.5, 0.8},
		{"override above configured raises the bar", 0.95, 0.95},
		{"override exactly at configured threshold is a no-op", 0.8, 0.8},
		{"non-float override falls back to configured threshold", "not-a-float", 0.8},
		{"override above 1 is capped at 1", 1.7, 1.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newCtx()
			if tt.override != nil {
				ctx.SetValue(CacheThresholdKey, tt.override)
			}
			got := plugin.resolveCacheThreshold(ctx)
			if got != tt.wantValue {
				t.Errorf("resolveCacheThreshold() = %v, want %v", got, tt.wantValue)
			}
		})
	}
}

// TestResponseHasToolCalls_ShellAndApplyPatch pins that shell and apply_patch calls
// count as client-executed tool calls, so cache_tool_call_responses=false skips them.
func TestResponseHasToolCalls_ShellAndApplyPatch(t *testing.T) {
	for _, itemType := range []schemas.ResponsesMessageType{
		schemas.ResponsesMessageTypeShellCall,
		schemas.ResponsesMessageTypeApplyPatchCall,
	} {
		t.Run(string(itemType), func(t *testing.T) {
			item := schemas.ResponsesMessage{Type: schemas.Ptr(itemType)}
			if !responseHasToolCalls(&schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{item}}}) {
				t.Errorf("non-stream %s not treated as a tool call", itemType)
			}
			if !responseHasToolCalls(&schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Item: &item}}) {
				t.Errorf("stream %s not treated as a tool call", itemType)
			}
		})
	}
}

// identityScopeTestPlugin builds a direct-only plugin over store. configJSON is decoded over the
// defaults the way the plugins API decodes a saved config, so a test can toggle settings by their
// wire names.
func identityScopeTestPlugin(t testing.TB, store vectorstore.VectorStore, configJSON string) *Plugin {
	t.Helper()
	config := &Config{
		Dimension:                    1,
		TTL:                          5 * time.Minute,
		Threshold:                    DefaultCacheThreshold,
		ConversationHistoryThreshold: DefaultConversationHistoryThreshold,
	}
	if configJSON != "" {
		if err := json.Unmarshal([]byte(configJSON), config); err != nil {
			t.Fatalf("decode config %s: %v", configJSON, err)
		}
	}
	return &Plugin{
		store:  store,
		config: config,
		logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		stopCh: make(chan struct{}),
	}
}

// identityRef names who a test request is made by. Empty fields mean "not known".
type identityRef struct {
	vk   string
	user string
}

// identityContext builds a request context the way the HTTP transport and governance leave it, with
// the identity on the request's grant. A zero identityRef is a request with no identity at all.
func identityContext(t *testing.T, cacheKey string, who identityRef) *schemas.BifrostContext {
	t.Helper()
	ctx := withTestRequestID(schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline, CacheKey, cacheKey))
	var vk *schemas.EntityRef
	if who.vk != "" {
		vk = &schemas.EntityRef{ID: who.vk, Name: who.vk}
	}
	var user *schemas.UserRef
	if who.user != "" {
		user = &schemas.UserRef{ID: who.user}
	}
	g := grant.New()
	g.SetIdentity(grant.NewIdentity(schemas.Credential{}, user, vk, nil, nil, nil, nil))
	if !ctx.SetGrant(g) {
		t.Fatal("SetGrant refused the test grant")
	}
	return ctx
}

func identityTestChatRequest(prompt string, extraParams map[string]interface{}) *schemas.BifrostRequest {
	req := newCrossProviderChatRequest(schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, prompt)
	if extraParams != nil {
		req.ChatRequest.Params = &schemas.ChatParameters{ExtraParams: extraParams}
	}
	return req
}

func identityTestChatResponse(content string) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ID: "identity-scope-test",
			Choices: []schemas.BifrostResponseChoice{{
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						Role:    schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr(content)},
					},
				},
			}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o-mini",
				ResolvedModelUsed:      "gpt-4o-mini",
				RequestType:            schemas.ChatCompletionRequest,
			},
		},
	}
}

// writeThroughCache runs one request through PreLLMHook (which must miss) and PostLLMHook, then
// waits for the async store write, so the next lookup sees the entry.
func writeThroughCache(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext, req *schemas.BifrostRequest) {
	t.Helper()
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("write PreLLMHook: %v", err)
	}
	if shortCircuit != nil {
		t.Fatal("write request unexpectedly hit the cache")
	}
	if _, _, err := plugin.PostLLMHook(ctx, identityTestChatResponse("cached answer"), nil); err != nil {
		t.Fatalf("write PostLLMHook: %v", err)
	}
	plugin.WaitForPendingOperations()
}

// cacheHits reports whether a lookup for req under ctx is served from the cache.
func cacheHits(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext, req *schemas.BifrostRequest) bool {
	t.Helper()
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("read PreLLMHook: %v", err)
	}
	plugin.clearCacheState(ctx.Value(schemas.BifrostContextKeyRequestID).(string))
	return shortCircuit != nil && shortCircuit.Response != nil
}

// TestCacheWriteKeepsDefaultEncoding pins that cache writes keep the pre-fix
// sonic.Marshal bytes: only Chat/Text responses with an explicit zero go through the
// usage wrapper, and even that keeps sonic's default (no HTML escaping) encoding.
func TestCacheWriteKeepsDefaultEncoding(t *testing.T) {
	const model = "fixture<b>&</b>"
	usage := &schemas.BifrostLLMUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}
	for _, tc := range []struct {
		name string
		res  *schemas.BifrostResponse
	}{
		{"nonzero chat", &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "c", Model: model, Usage: usage}}},
		{"nonzero text", &schemas.BifrostResponse{TextCompletionResponse: &schemas.BifrostTextCompletionResponse{ID: "t", Model: model, Usage: usage}}},
		{"responses", &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Model: model}}},
		{"embedding", &schemas.BifrostResponse{EmbeddingResponse: &schemas.BifrostEmbeddingResponse{Model: model}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := sonic.Marshal(tc.res)
			require.NoError(t, err)
			got, err := marshalCachedResponse(tc.res)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		})
	}
	t.Run("explicit zero chat", func(t *testing.T) {
		zero := &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}
		got, err := marshalCachedResponse(&schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "z", Model: model, Usage: zero}})
		require.NoError(t, err)
		require.Contains(t, string(got), `"model":"`+model+`"`, "wrapper keeps default encoding")
		require.Contains(t, string(got), `"prompt_tokens":0`)
		require.Contains(t, string(got), `"completion_tokens":0`)
	})
}

// Exercise actual writes and hits, including SSE replay, after a JSON round trip.
func TestCompletionUsageSurvivesCache(t *testing.T) {
	for _, text := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			for _, tc := range []struct {
				name  string
				usage *schemas.BifrostLLMUsage
				want  string
			}{
				{"zero", &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`},
				{"partial", &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, TotalTokens: 12}, `{"prompt_tokens":0,"total_tokens":12}`},
				{"missing", &schemas.BifrostLLMUsage{TotalTokens: 12}, `{"total_tokens":12}`},
			} {
				name := fmt.Sprintf("text=%t/stream=%t/%s", text, streaming, tc.name)
				t.Run(name, func(t *testing.T) {
					plugin := identityScopeTestPlugin(t, newObservableStore(), "")
					key := keyForTest(t, "")
					req := identityTestChatRequest("cache explicit zero counts", nil)
					response := identityTestChatResponse("answer")
					if streaming {
						req.RequestType = schemas.ChatCompletionStreamRequest
						response = newChatStreamChunk(0, "answer", nil)
					}
					response.ChatResponse.Usage = tc.usage
					if text {
						req = &schemas.BifrostRequest{RequestType: schemas.TextCompletionRequest, TextCompletionRequest: &schemas.BifrostTextCompletionRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini", Input: &schemas.TextCompletionInput{PromptStr: schemas.Ptr("cache explicit zero counts")}}}
						if streaming {
							req.RequestType = schemas.TextCompletionStreamRequest
						}
						response = &schemas.BifrostResponse{TextCompletionResponse: response.ChatResponse.ToTextCompletionResponse()}
						response.TextCompletionResponse.ExtraFields.RequestType = req.RequestType
					}
					seed := identityContext(t, key, identityRef{})
					_, sc, err := plugin.PreLLMHook(seed, req)
					require.Nil(t, err)
					require.Nil(t, sc, "expected cache miss")
					if streaming {
						seed.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					}
					_, _, err = plugin.PostLLMHook(seed, response, nil)
					require.Nil(t, err)
					plugin.WaitForPendingOperations()
					_, sc, err = plugin.PreLLMHook(identityContext(t, key, identityRef{}), req)
					require.Nil(t, err)
					require.NotNil(t, sc, "expected cache hit")
					check := func(view any) {
						t.Helper()
						wire, err := schemas.MarshalSorted(view)
						require.NoError(t, err)
						var body struct{ Usage json.RawMessage }
						require.NoError(t, json.Unmarshal(wire, &body))
						require.JSONEq(t, tc.want, string(body.Usage))
					}
					if streaming {
						require.NotNil(t, sc.Stream)
						count := 0
						for chunk := range sc.Stream {
							count++
							check(chunk)
						}
						require.Equal(t, 1, count)
					} else {
						require.NotNil(t, sc.Response)
						if text {
							require.NotNil(t, sc.Response.TextCompletionResponse)
							check(sc.Response.TextCompletionResponse.WithPreservedUsage())
						} else {
							require.NotNil(t, sc.Response.ChatResponse)
							check(sc.Response.ChatResponse.WithPreservedUsage())
						}
					}
				})
			}
		}
	}
}

func BenchmarkCachedCompletionUsage(b *testing.B) {
	for _, tc := range []struct {
		name  string
		usage *schemas.BifrostLLMUsage
	}{
		{"nonzero", &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}},
		{"zero", &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}},
		{"missing", &schemas.BifrostLLMUsage{TotalTokens: 12}},
		{"responses", nil},
		{"embedding", nil},
	} {
		response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "bench", Model: "fixture", Usage: tc.usage}}
		if tc.name == "responses" {
			response = &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{ID: schemas.Ptr("bench"), Model: "fixture", Usage: &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}}}
		}
		if tc.name == "embedding" {
			response = &schemas.BifrostResponse{EmbeddingResponse: &schemas.BifrostEmbeddingResponse{Model: "fixture", Usage: &schemas.BifrostLLMUsage{PromptTokens: 10, TotalTokens: 10}, Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}}}}}}
		}
		body, err := marshalCachedResponse(response)
		if err != nil {
			b.Fatal(err)
		}
		for _, after := range []bool{false, true} {
			version := "before"
			if after {
				version = "after"
			}
			b.Run(tc.name+"/write/"+version, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var err error
					if after {
						_, err = marshalCachedResponse(response)
					} else {
						_, err = sonic.Marshal(response)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(tc.name+"/read/"+version, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var response schemas.BifrostResponse
					var err error
					if after {
						err = unmarshalCachedResponse(body, &response)
					} else {
						err = json.Unmarshal(body, &response)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// TestIdentityScopedDirectCache pins identity isolation on the direct path with scoping on (the
// default): an entry is only ever served to the identity the request's grant names, and the stored
// cache_key stays the caller's raw key.
func TestIdentityScopedDirectCache(t *testing.T) {
	const prompt = "Name the largest moon of Saturn."
	vkA := identityRef{vk: "vk-A"}
	vkB := identityRef{vk: "vk-B"}
	anonymous := identityRef{}

	t.Run("same virtual key hits, other identities miss", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil)) {
			t.Fatal("same virtual key should hit its own entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, vkB), identityTestChatRequest(prompt, nil)) {
			t.Fatal("another virtual key must not be served vk-A's entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a request with no identity must not be served vk-A's entry")
		}
	})

	// The grant is the only source of identity. The deprecated per-field context keys are not
	// read, so a request that carries only those is a request with no identity.
	t.Run("legacy context keys alone carry no identity", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		legacyOnly := func(vk, user string) *schemas.BifrostContext {
			ctx := withTestRequestID(schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline, CacheKey, key))
			ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, vk)
			ctx.SetValue(schemas.BifrostContextKeyUserID, user)
			return ctx
		}
		writeThroughCache(t, plugin, legacyOnly("vk-A", "user-1"), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, legacyOnly("vk-B", "user-2"), identityTestChatRequest(prompt, nil)) {
			t.Fatal("legacy keys alone must not scope the entry: both requests carry no identity on their grant")
		}
		if cacheHits(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a request whose grant names vk-A must not be served an entry written with no identity")
		}
	})

	t.Run("user identity scopes the entry", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, identityContext(t, key, identityRef{user: "user-1"}), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, identityContext(t, key, identityRef{user: "user-1"}), identityTestChatRequest(prompt, nil)) {
			t.Fatal("same user should hit their own entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, identityRef{user: "user-2"}), identityTestChatRequest(prompt, nil)) {
			t.Fatal("another user must not be served user-1's entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a request with no identity must not be served user-1's entry")
		}
	})

	t.Run("virtual key and user together form one identity", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		both := identityRef{vk: "vk-A", user: "user-1"}
		writeThroughCache(t, plugin, identityContext(t, key, both), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, identityContext(t, key, both), identityTestChatRequest(prompt, nil)) {
			t.Fatal("same virtual key and user should hit their own entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same virtual key under no user must not be served the user's entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, identityRef{vk: "vk-A", user: "user-2"}), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same virtual key under another user must not be served the user's entry")
		}
	})

	t.Run("stored cache_key is the raw key for every identity", func(t *testing.T) {
		store := newObservableStore()
		plugin := identityScopeTestPlugin(t, store, "")
		key := keyForTest(t, "")
		for _, who := range []identityRef{vkA, vkB, anonymous} {
			writeThroughCache(t, plugin, identityContext(t, key, who), identityTestChatRequest(prompt, nil))
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if len(store.chunks) != 3 {
			t.Fatalf("expected one entry per identity, got %d", len(store.chunks))
		}
		for id, chunk := range store.chunks {
			if got := chunk.Properties["cache_key"]; got != key {
				t.Fatalf("entry %s stored cache_key %v, want the raw key %q so clear-by-key reaches it", id, got, key)
			}
		}
	})

	t.Run("a request body field named identity_scope cannot borrow another identity's entry", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil))
		forged := identityTestChatRequest(prompt, map[string]interface{}{"identity_scope": map[string]interface{}{"vk": "vk-A"}})
		if cacheHits(t, plugin, identityContext(t, key, vkB), forged) {
			t.Fatal("vk-B claimed vk-A's scope through a body field and was served vk-A's entry")
		}
		if cacheHits(t, plugin, identityContext(t, key, anonymous), forged) {
			t.Fatal("an anonymous caller claimed vk-A's scope through a body field and was served vk-A's entry")
		}
	})
}

// TestIdentityScopingDisabledSharesEntries pins the opt-out: with disable_identity_scoping set,
// every identity shares entries by cache key again, and entries written in that mode are never
// served once scoping is back on.
func TestIdentityScopingDisabledSharesEntries(t *testing.T) {
	const prompt = "Name the largest moon of Jupiter."
	vkA := identityRef{vk: "vk-A"}
	vkB := identityRef{vk: "vk-B"}
	anonymous := identityRef{}

	t.Run("every identity shares an entry", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), `{"disable_identity_scoping": true}`)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, identityContext(t, key, vkA), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, identityContext(t, key, vkB), identityTestChatRequest(prompt, nil)) {
			t.Fatal("with identity scoping disabled, vk-B should be served vk-A's entry")
		}
		if !cacheHits(t, plugin, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil)) {
			t.Fatal("with identity scoping disabled, a request with no identity should be served vk-A's entry")
		}
	})

	t.Run("shared entries are not served once scoping is back on", func(t *testing.T) {
		store := newObservableStore()
		shared := identityScopeTestPlugin(t, store, `{"disable_identity_scoping": true}`)
		scoped := identityScopeTestPlugin(t, store, "")
		key := keyForTest(t, "")
		writeThroughCache(t, shared, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil))
		if cacheHits(t, scoped, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil)) {
			t.Fatal("an entry written while sharing must not be served to an anonymous request once scoping is on")
		}
		if cacheHits(t, scoped, identityContext(t, key, vkB), identityTestChatRequest(prompt, nil)) {
			t.Fatal("an entry written while sharing must not be served to vk-B once scoping is on")
		}
	})
}

// semanticFilterStore records the filters of every similarity search and reports no match, so a
// test can see what a semantic lookup would be scoped by.
type semanticFilterStore struct {
	*observableStore
	searches [][]vectorstore.Query
}

func (s *semanticFilterStore) GetNearest(ctx context.Context, ns string, v []float32, q []vectorstore.Query, sf []string, th float64, lim int64) ([]vectorstore.SearchResult, error) {
	s.mu.Lock()
	s.searches = append(s.searches, append([]vectorstore.Query(nil), q...))
	s.mu.Unlock()
	return nil, nil
}

func filterValue(queries []vectorstore.Query, field string) (interface{}, bool) {
	for _, q := range queries {
		if q.Field == field {
			return q.Value, true
		}
	}
	return nil, false
}

// TestIdentityScopeSemanticSearchFilters pins identity isolation on the semantic path: a
// similarity search is filtered by the raw cache key and by a params hash that differs per
// identity, so a paraphrase from one identity can never match another identity's entry.
func TestIdentityScopeSemanticSearchFilters(t *testing.T) {
	store := &semanticFilterStore{observableStore: newObservableStore()}
	plugin := identityScopeTestPlugin(t, store, `{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 3}`)
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
		}, nil
	})
	key := keyForTest(t, "")
	const prompt = "Name the tallest mountain in Africa."

	for _, who := range []identityRef{{vk: "vk-A"}, {vk: "vk-A"}, {vk: "vk-B"}} {
		ctx := identityContext(t, key, who)
		ctx.SetValue(CacheTypeKey, CacheTypeSemantic)
		if cacheHits(t, plugin, ctx, identityTestChatRequest(prompt, nil)) {
			t.Fatal("the recording store never matches, so no lookup should hit")
		}
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.searches) != 3 {
		t.Fatalf("expected 3 similarity searches, got %d", len(store.searches))
	}
	for i, search := range store.searches {
		if got, _ := filterValue(search, "cache_key"); got != key {
			t.Fatalf("search %d filtered cache_key on %v, want the raw key %q", i, got, key)
		}
	}
	hashA1, _ := filterValue(store.searches[0], "params_hash")
	hashA2, _ := filterValue(store.searches[1], "params_hash")
	hashB, _ := filterValue(store.searches[2], "params_hash")
	if hashA1 != hashA2 {
		t.Fatalf("the same identity must search the same params hash, got %v and %v", hashA1, hashA2)
	}
	if hashA1 == hashB {
		t.Fatalf("vk-A and vk-B searched the same params hash %v, so a paraphrase could cross identities", hashA1)
	}
}

// User-Agents of real clients, two per app where the version or platform differs.
const (
	uaClaudeCode      = "claude-cli/2.0.14 (external, cli)"
	uaClaudeCodeLinux = "claude-cli/2.1.3 (external, cli) linux x64"
	uaCursor          = "Cursor/1.4.2"
	uaUnknown         = "my-internal-agent/1.0"
)

// byAgent is the plugin config that scopes entries by the client app.
const byAgent = `{"cache_by_agent": true}`

// agentContext is identityContext sent with the User-Agent ua ("" sends none), set under
// BifrostContextKeyUserAgent as the HTTP transport sets it on every request.
func agentContext(t *testing.T, cacheKey string, who identityRef, ua string) *schemas.BifrostContext {
	t.Helper()
	ctx := identityContext(t, cacheKey, who)
	if ua != "" {
		ctx.SetValue(schemas.BifrostContextKeyUserAgent, ua)
	}
	return ctx
}

// TestAgentScopedDirectCache pins scoping by client app on the direct path: with cache_by_agent on,
// within one cache key an entry is served only to requests from the app that wrote it, whatever
// that app's version or platform; the scope adds to the caller's identity rather than replacing
// it; and the app's key is stored on the entry for clear-by-agent. With it off, the User-Agent
// changes nothing.
func TestAgentScopedDirectCache(t *testing.T) {
	const prompt = "Summarise the release notes."
	anonymous := identityRef{}

	t.Run("the same app hits, other apps, unknown and missing User-Agents miss", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same app should hit its own entry")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaCursor), identityTestChatRequest(prompt, nil)) {
			t.Fatal("another app must not be served Claude Code's entry")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaUnknown), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a User-Agent naming no known app must not be served Claude Code's entry")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, ""), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a request with no User-Agent must not be served Claude Code's entry")
		}
	})

	t.Run("one app keeps one scope across its versions and platforms", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, agentContext(t, key, anonymous, uaClaudeCodeLinux), identityTestChatRequest(prompt, nil)) {
			t.Fatal("another version of the same app on another platform should hit its entry")
		}
	})

	t.Run("unknown and missing User-Agents share the unscoped entries", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, ""), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, agentContext(t, key, anonymous, uaUnknown), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a User-Agent naming no known app scopes nothing, so it should hit the unscoped entry")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil)) {
			t.Fatal("a known app must not be served an unscoped entry")
		}
	})

	t.Run("with cache_by_agent off the User-Agent changes nothing", func(t *testing.T) {
		for _, config := range []string{"", `{"cache_by_agent": false}`} {
			plugin := identityScopeTestPlugin(t, newObservableStore(), config)
			key := keyForTest(t, "")
			writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil))
			for _, ua := range []string{uaCursor, uaUnknown, ""} {
				if !cacheHits(t, plugin, agentContext(t, key, anonymous, ua), identityTestChatRequest(prompt, nil)) {
					t.Fatalf("config %q: a request with User-Agent %q should share Claude Code's entry", config, ua)
				}
			}
		}
	})

	t.Run("only the User-Agent key names the app, not the raw headers", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, ""), identityTestChatRequest(prompt, nil))
		ctx := agentContext(t, key, anonymous, "")
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"user-agent": uaClaudeCode})
		if !cacheHits(t, plugin, ctx, identityTestChatRequest(prompt, nil)) {
			t.Fatal("a User-Agent only in the header map should leave the request unscoped")
		}
	})

	t.Run("the agent adds to the caller's identity", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		vkA := identityRef{vk: "vk-A"}
		writeThroughCache(t, plugin, agentContext(t, key, vkA, uaClaudeCode), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, agentContext(t, key, vkA, uaClaudeCode), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same virtual key and app should hit")
		}
		if cacheHits(t, plugin, agentContext(t, key, identityRef{vk: "vk-B"}, uaClaudeCode), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same app under another virtual key must not be served vk-A's entry")
		}
	})

	t.Run("the agent adds to default_cache_key", func(t *testing.T) {
		key := keyForTest(t, "default")
		plugin := identityScopeTestPlugin(t, newObservableStore(), `{"cache_by_agent": true, "default_cache_key": "`+key+`"}`)
		noKey := func(ua string) *schemas.BifrostContext {
			ctx := withTestRequestID(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			ctx.SetValue(schemas.BifrostContextKeyUserAgent, ua)
			return ctx
		}
		writeThroughCache(t, plugin, noKey(uaClaudeCode), identityTestChatRequest(prompt, nil))
		if !cacheHits(t, plugin, noKey(uaClaudeCode), identityTestChatRequest(prompt, nil)) {
			t.Fatal("the same app under the default key should hit")
		}
		if cacheHits(t, plugin, noKey(uaCursor), identityTestChatRequest(prompt, nil)) {
			t.Fatal("another app under the default key must not be served Claude Code's entry")
		}
	})

	t.Run("an agent shares its entry across models when cache_by_model is off", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), `{"cache_by_agent": true, "cache_by_model": false}`)
		key := keyForTest(t, "")
		onModel := func(model string) *schemas.BifrostRequest {
			return newCrossProviderChatRequest(schemas.OpenAI, model, schemas.ChatCompletionRequest, prompt)
		}
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), onModel("gpt-4o-mini"))
		if !cacheHits(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), onModel("gpt-4o")) {
			t.Fatal("with cache_by_model off, the app should be served its entry on another model")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaCursor), onModel("gpt-4o")) {
			t.Fatal("with cache_by_model off, another app must still not be served Claude Code's entry")
		}
	})

	t.Run("cache_by_model on keeps an agent's entries per model", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), `{"cache_by_agent": true, "cache_by_model": true}`)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), newCrossProviderChatRequest(schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, prompt))
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), newCrossProviderChatRequest(schemas.OpenAI, "gpt-4o", schemas.ChatCompletionRequest, prompt)) {
			t.Fatal("with cache_by_model on, the app must not be served its entry on another model")
		}
	})

	t.Run("the stored entry carries the app's key and the raw cache key", func(t *testing.T) {
		store := newObservableStore()
		plugin := identityScopeTestPlugin(t, store, byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil))
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, ""), identityTestChatRequest(prompt, nil))
		store.mu.Lock()
		defer store.mu.Unlock()
		if len(store.chunks) != 2 {
			t.Fatalf("expected one entry per agent scope, got %d", len(store.chunks))
		}
		var scoped, unscoped int
		for id, chunk := range store.chunks {
			if got := chunk.Properties["cache_key"]; got != key {
				t.Fatalf("entry %s stored cache_key %v, want the raw key %q", id, got, key)
			}
			agent, ok := chunk.Properties["agent"]
			switch {
			case !ok:
				unscoped++
			case agent == "claude-code":
				scoped++
			default:
				t.Fatalf("entry %s stored agent %v, want the app key claude-code", id, agent)
			}
		}
		if scoped != 1 || unscoped != 1 {
			t.Fatalf("expected one entry with agent=claude-code and one with no agent field, got %d and %d", scoped, unscoped)
		}
	})

	t.Run("a request body field named agent_scope cannot borrow another app's entry", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), byAgent)
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, agentContext(t, key, anonymous, uaClaudeCode), identityTestChatRequest(prompt, nil))
		forged := identityTestChatRequest(prompt, map[string]interface{}{"agent_scope": "claude-code"})
		if cacheHits(t, plugin, agentContext(t, key, anonymous, ""), forged) {
			t.Fatal("a request with no app claimed Claude Code's scope through a body field")
		}
		if cacheHits(t, plugin, agentContext(t, key, anonymous, uaCursor), forged) {
			t.Fatal("Cursor claimed Claude Code's scope through a body field")
		}
	})
}

// TestNoAgentKeepsTheParamsHash pins that a request scoped to no app adds nothing to the params
// hash, so entries written before apps were told apart are still found.
func TestNoAgentKeepsTheParamsHash(t *testing.T) {
	plugin := identityScopeTestPlugin(t, newObservableStore(), "")
	req := identityTestChatRequest("Name the largest moon of Neptune.", nil)
	metadata, err := plugin.buildRequestMetadataForCaching(&cacheState{IdentityScope: map[string]interface{}{}}, req)
	if err != nil {
		t.Fatalf("build metadata: %v", err)
	}
	if _, ok := metadata["agent_scope"]; ok {
		t.Fatalf("a request with no agent must add no agent_scope, got %+v", metadata)
	}
	scoped, err := plugin.buildRequestMetadataForCaching(&cacheState{IdentityScope: map[string]interface{}{}, Agent: "claude-code"}, req)
	if err != nil {
		t.Fatalf("build metadata: %v", err)
	}
	if scoped["agent_scope"] != "claude-code" {
		t.Fatalf("expected agent_scope=claude-code, got %+v", scoped)
	}
}

// TestAgentScopeSemanticSearchFilters pins app scoping on the semantic path: the similarity search
// is filtered by a params hash that differs per app, so a paraphrase from one app can never match
// another app's entry, while two versions of one app search the same hash.
func TestAgentScopeSemanticSearchFilters(t *testing.T) {
	store := &semanticFilterStore{observableStore: newObservableStore()}
	plugin := identityScopeTestPlugin(t, store, `{"cache_by_agent": true, "provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 3}`)
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
		}, nil
	})
	key := keyForTest(t, "")
	const prompt = "Name the tallest mountain in Asia."

	for _, ua := range []string{uaClaudeCode, uaClaudeCodeLinux, uaCursor, ""} {
		ctx := agentContext(t, key, identityRef{}, ua)
		ctx.SetValue(CacheTypeKey, CacheTypeSemantic)
		if cacheHits(t, plugin, ctx, identityTestChatRequest(prompt, nil)) {
			t.Fatal("the recording store never matches, so no lookup should hit")
		}
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.searches) != 4 {
		t.Fatalf("expected 4 similarity searches, got %d", len(store.searches))
	}
	hashes := make([]interface{}, len(store.searches))
	for i, search := range store.searches {
		hashes[i], _ = filterValue(search, "params_hash")
	}
	if hashes[0] != hashes[1] {
		t.Fatalf("two versions of the same app must search the same params hash, got %v and %v", hashes[0], hashes[1])
	}
	if hashes[0] == hashes[2] || hashes[0] == hashes[3] || hashes[2] == hashes[3] {
		t.Fatalf("Claude Code, Cursor and no app must each search their own params hash, got %v", hashes)
	}
}

// BenchmarkAgentScope measures the lookup of a Claude Code request with cache_by_agent off and on.
func BenchmarkAgentScope(b *testing.B) {
	for _, config := range []struct{ name, json string }{{"off", ""}, {"on", byAgent}} {
		b.Run(config.name, func(b *testing.B) {
			plugin := identityScopeTestPlugin(b, newObservableStore(), config.json)
			key := keyForTest(b, "")
			req := identityTestChatRequest("Name the largest moon of Uranus.", nil)
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline, CacheKey, key)
				ctx.SetValue(schemas.BifrostContextKeyRequestID, "bench-request")
				ctx.SetValue(schemas.BifrostContextKeyUserAgent, uaClaudeCode)
				if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
					b.Fatal(err)
				}
				plugin.clearCacheState("bench-request")
			}
		})
	}
}

// TestPreLLMHookRecordsCacheLookup pins the lookup outcome the plugin records for response
// headers. It is recorded during the lookup, before any response exists, because a stream's
// headers are sent before any chunk carries cache metadata; and it must agree with what
// cache_debug reports for the same request.
func TestPreLLMHookRecordsCacheLookup(t *testing.T) {
	const prompt = "Name the smallest planet in the solar system."
	anonymous := identityRef{}

	t.Run("a miss records the id the entry will be written under", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		ctx := identityContext(t, keyForTest(t, ""), anonymous)
		if _, sc, err := plugin.PreLLMHook(ctx, identityTestChatRequest(prompt, nil)); err != nil || sc != nil {
			t.Fatalf("expected a miss, got short-circuit %v err %v", sc, err)
		}
		lookup, ok := schemas.CacheLookupFromContext(ctx)
		if !ok {
			t.Fatal("expected the lookup outcome recorded during PreLLMHook")
		}
		if lookup.CacheHit || lookup.HitType != nil || lookup.CacheID == nil {
			t.Fatalf("expected a miss with a cache id and no hit type, got %+v", lookup)
		}

		res := identityTestChatResponse("answer")
		if _, _, err := plugin.PostLLMHook(ctx, res, nil); err != nil {
			t.Fatalf("PostLLMHook: %v", err)
		}
		plugin.WaitForPendingOperations()
		debug := res.ChatResponse.ExtraFields.CacheDebug
		if debug == nil || debug.CacheHit || debug.CacheID == nil || *debug.CacheID != *lookup.CacheID {
			t.Fatalf("cache_debug %+v does not name the entry the lookup recorded (%s)", debug, *lookup.CacheID)
		}
	})

	t.Run("a hit records what cache_debug reports", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		key := keyForTest(t, "")
		writeThroughCache(t, plugin, identityContext(t, key, anonymous), identityTestChatRequest(prompt, nil))

		ctx := identityContext(t, key, anonymous)
		_, sc, err := plugin.PreLLMHook(ctx, identityTestChatRequest(prompt, nil))
		if err != nil || sc == nil || sc.Response == nil {
			t.Fatalf("expected a hit, got short-circuit %v err %v", sc, err)
		}
		lookup, ok := schemas.CacheLookupFromContext(ctx)
		if !ok {
			t.Fatal("expected the lookup outcome recorded during PreLLMHook")
		}
		debug := sc.Response.ChatResponse.ExtraFields.CacheDebug
		if !lookup.CacheHit || lookup.HitType == nil || *lookup.HitType != string(CacheTypeDirect) {
			t.Fatalf("expected a direct hit, got %+v", lookup)
		}
		if *lookup.CacheID != *debug.CacheID || *lookup.RequestedProvider != *debug.RequestedProvider || *lookup.RequestedModel != *debug.RequestedModel {
			t.Fatalf("lookup %+v disagrees with cache_debug %+v", lookup, debug)
		}
		if lookup.CacheHitLatency == nil {
			t.Fatal("expected the hit latency recorded")
		}
	})

	t.Run("a stream hit is recorded before any chunk is read", func(t *testing.T) {
		store := newObservableStore()
		plugin := identityScopeTestPlugin(t, store, "")
		key := keyForTest(t, "")
		streamRequest := func() *schemas.BifrostRequest {
			return newCrossProviderChatRequest(schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionStreamRequest, prompt)
		}

		seed := identityContext(t, key, anonymous)
		if _, sc, err := plugin.PreLLMHook(seed, streamRequest()); err != nil || sc != nil {
			t.Fatalf("expected a miss, got short-circuit %v err %v", sc, err)
		}
		entryID := plugin.getCacheState(seed.Value(schemas.BifrostContextKeyRequestID).(string)).DirectCacheID
		chunk, err := json.Marshal(identityTestChatResponse("streamed answer"))
		if err != nil {
			t.Fatalf("marshal chunk: %v", err)
		}
		store.mu.Lock()
		store.chunks[entryID] = vectorstore.SearchResult{ID: entryID, Properties: map[string]interface{}{
			"stream_chunks": []interface{}{string(chunk)},
			"expires_at":    time.Now().Add(time.Hour).Unix(),
		}}
		store.mu.Unlock()

		ctx := identityContext(t, key, anonymous)
		_, sc, err := plugin.PreLLMHook(ctx, streamRequest())
		if err != nil || sc == nil || sc.Stream == nil {
			t.Fatalf("expected a stream replay, got short-circuit %v err %v", sc, err)
		}
		lookup, ok := schemas.CacheLookupFromContext(ctx)
		for range sc.Stream {
		}
		if !ok || !lookup.CacheHit || lookup.HitType == nil || *lookup.HitType != string(CacheTypeDirect) || *lookup.CacheID != entryID {
			t.Fatalf("expected a direct hit on %s recorded before the replay was read, got %+v (recorded=%v)", entryID, lookup, ok)
		}
	})

	t.Run("a semantic search records its embedding usage", func(t *testing.T) {
		store := &semanticFilterStore{observableStore: newObservableStore()}
		plugin := identityScopeTestPlugin(t, store, `{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 3}`)
		plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
			return &schemas.BifrostEmbeddingResponse{
				Data:  []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
				Usage: &schemas.BifrostLLMUsage{TotalTokens: 7},
			}, nil
		})
		ctx := identityContext(t, keyForTest(t, ""), anonymous)
		if _, sc, err := plugin.PreLLMHook(ctx, identityTestChatRequest(prompt, nil)); err != nil || sc != nil {
			t.Fatalf("expected a miss, got short-circuit %v err %v", sc, err)
		}
		lookup, ok := schemas.CacheLookupFromContext(ctx)
		if !ok || lookup.ProviderUsed == nil || *lookup.ProviderUsed != "openai" || lookup.ModelUsed == nil || lookup.InputTokens == nil || *lookup.InputTokens != 7 {
			t.Fatalf("expected the embedding provider, model and tokens recorded, got %+v (recorded=%v)", lookup, ok)
		}
	})

	t.Run("no lookup, nothing recorded", func(t *testing.T) {
		plugin := identityScopeTestPlugin(t, newObservableStore(), "")
		ctx := withTestRequestID(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
		if _, sc, err := plugin.PreLLMHook(ctx, identityTestChatRequest(prompt, nil)); err != nil || sc != nil {
			t.Fatalf("expected the cache to be skipped, got short-circuit %v err %v", sc, err)
		}
		if _, ok := schemas.CacheLookupFromContext(ctx); ok {
			t.Fatal("a request without a cache key ran no lookup, so none should be recorded")
		}
	})
}

// TestMain drops the shared test namespace BEFORE the run starts (in case a
// previous run was interrupted and left stale entries) AND once after — both
// matter: tests share one namespace + one cache_key prefix per t.Name(),
// so stale writes from a prior interrupted run would surface as spurious
// cache hits on the first request of the next run.
func TestMain(m *testing.M) {
	dropSharedTestNamespace() // pre-run sweep
	code := m.Run()
	dropSharedTestNamespace() // post-run sweep
	os.Exit(code)
}

// dropSharedTestNamespace removes the shared test namespace from EVERY vector
// store backend the suite exercises - not just Weaviate. Redis, Qdrant, and
// Pinecone are persistent external services, so a deterministic per-t.Name()
// cache_key written by one run is still present on the next run (within TTL)
// and surfaces as a spurious cache hit on the first request. Sweeping all
// backends here is the suite's only cleanup, since clearTestKeysWithStore is a
// no-op. Stores that aren't configured/reachable in this environment are
// skipped silently.
func dropSharedTestNamespace() {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	for _, tc := range getVectorStoreTestCases() {
		storeConfig, ok := storeConfigForType(tc.StoreType)
		if !ok {
			continue
		}
		func() {
			store, err := vectorstore.NewVectorStore(context.Background(), &vectorstore.Config{
				Type:    tc.StoreType,
				Config:  storeConfig,
				Enabled: true,
			}, logger)
			if err != nil {
				return // backend not configured/available in this environment
			}
			defer store.Close(context.Background(), SharedTestNamespace)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = store.DeleteNamespace(ctx, SharedTestNamespace)
		}()
	}
}

// TestAgentTurnsUseExactMatchOnly checks that a request offering tools, or carrying tool calls or tool
// results, never runs a similarity search, while a plain chat request still does.
func TestAgentTurnsUseExactMatchOnly(t *testing.T) {
	// Every builder takes the subtest's t, so a fixture that fails to build fails only its own case.
	plainChat := func(_ *testing.T) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest("Name the tallest mountain in Africa.", 0.7, 50)}
	}
	withTools := func(t *testing.T) *schemas.BifrostRequest {
		req := plainChat(t)
		req.ChatRequest.Params.Tools = []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "read_file"}}}
		return req
	}
	withWebSearch := func(t *testing.T) *schemas.BifrostRequest {
		req := plainChat(t)
		req.ChatRequest.Params.WebSearchOptions = &schemas.ChatWebSearchOptions{}
		return req
	}
	withMCPServers := func(t *testing.T) *schemas.BifrostRequest {
		req := plainChat(t)
		req.ChatRequest.Params.MCPServers = []schemas.ChatMCPServer{{}}
		return req
	}
	withToolResult := func(t *testing.T) *schemas.BifrostRequest {
		req := plainChat(t)
		req.ChatRequest.Input = append(req.ChatRequest.Input, schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleTool,
			Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr("file contents")},
		})
		return req
	}
	responsesToolOutput := func(t *testing.T) *schemas.BifrostRequest {
		req := responsesTurn("Name the tallest mountain in Africa.")
		req.ResponsesRequest.Input = append(req.ResponsesRequest.Input, schemas.ResponsesMessage{
			Type: bifrost.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: bifrost.Ptr("call-1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: bifrost.Ptr("Kilimanjaro")},
			},
		})
		return req
	}

	// responsesItem puts one input item, decoded from its wire form, ahead of the user message of a
	// plain Responses request.
	responsesItem := func(raw string) func(t *testing.T) *schemas.BifrostRequest {
		return func(t *testing.T) *schemas.BifrostRequest {
			var item schemas.ResponsesMessage
			if err := sonic.Unmarshal([]byte(raw), &item); err != nil {
				t.Fatalf("decode input item: %v", err)
			}
			req := responsesTurn("Name the tallest mountain in Africa.")
			req.ResponsesRequest.Input = append([]schemas.ResponsesMessage{item}, req.ResponsesRequest.Input...)
			return req
		}
	}

	cases := []struct {
		name     string
		build    func(t *testing.T) *schemas.BifrostRequest
		semantic bool
	}{
		{"plain chat", plainChat, true},
		{"plain responses", func(_ *testing.T) *schemas.BifrostRequest {
			return responsesTurn("Name the tallest mountain in Africa.")
		}, true},
		{"responses with a reasoning item", responsesItem(`{"type":"reasoning","id":"rs_1","summary":[]}`), true},
		{"chat offering tools", withTools, false},
		{"chat with web search enabled", withWebSearch, false},
		{"chat with mcp servers", withMCPServers, false},
		{"chat with a tool result", withToolResult, false},
		{"responses with a tool output", responsesToolOutput, false},
		{"responses declaring tools in an input item", responsesItem(`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"read_file","parameters":{"type":"object"}}]}`), false},
		{"responses with a tool search call", responsesItem(`{"type":"tool_search_call","id":"ts_1","status":"completed","arguments":{"query":"files"}}`), false},
		{"responses with a tool search output", responsesItem(`{"type":"tool_search_output","id":"tso_1","status":"completed","tools":[{"type":"function","name":"read_file"}]}`), false},
		{"responses with a web search call", responsesItem(`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"kilimanjaro"}}`), false},
		{"responses with a web fetch call", responsesItem(`{"type":"web_fetch_call","id":"wf_1","status":"completed"}`), false},
		{"responses with a file search call", responsesItem(`{"type":"file_search_call","id":"fs_1","status":"completed","queries":["kilimanjaro"]}`), false},
		{"responses with a code interpreter call", responsesItem(`{"type":"code_interpreter_call","id":"ci_1","status":"completed","container_id":"c_1","code":"1+1"}`), false},
		{"responses with an image generation call", responsesItem(`{"type":"image_generation_call","id":"ig_1","status":"completed","result":"aGk="}`), false},
		{"responses with an mcp tool list", responsesItem(`{"type":"mcp_list_tools","id":"ml_1","server_label":"files","tools":[{"name":"read_file","input_schema":{"type":"object"}}]}`), false},
		{"responses with an mcp approval response", responsesItem(`{"type":"mcp_approval_response","approval_request_id":"mar_1","approve":true}`), false},
		{"responses with an advisor call", responsesItem(`{"type":"advisor_call","id":"ad_1","status":"completed"}`), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &semanticFilterStore{observableStore: newObservableStore()}
			plugin := identityScopeTestPlugin(t, store, `{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 3}`)
			embedded := 0
			plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
				embedded++
				return &schemas.BifrostEmbeddingResponse{
					Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
				}, nil
			})
			cacheHits(t, plugin, CreateContextWithCacheKey(t, ""), c.build(t))
			store.mu.Lock()
			searched := len(store.searches) > 0
			store.mu.Unlock()
			if searched != c.semantic || (embedded > 0) != c.semantic {
				t.Fatalf("similarity search ran = %t, embedding requested = %t, want both %t", searched, embedded > 0, c.semantic)
			}
		})
	}
}

// TestAgentTurnSemanticOnlySkipsCache checks that a semantic-only lookup for a request that uses tools
// skips the cache: it runs no lookup, keeps no request state and writes no entry for the response.
func TestAgentTurnSemanticOnlySkipsCache(t *testing.T) {
	offersTools := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest("List the files.", 0.7, 50)}
	offersTools.ChatRequest.Params.Tools = []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "list_files"}}}
	carriesToolResult := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest("List the files.", 0.7, 50)}
	carriesToolResult.ChatRequest.Input = append(carriesToolResult.ChatRequest.Input, schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleTool,
		Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr("main.go")},
	})
	for name, req := range map[string]*schemas.BifrostRequest{"offers tools": offersTools, "carries a tool result": carriesToolResult} {
		t.Run(name, func(t *testing.T) {
			store := &semanticFilterStore{observableStore: newObservableStore()}
			plugin := identityScopeTestPlugin(t, store, `{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 3}`)
			plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
				return &schemas.BifrostEmbeddingResponse{
					Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
				}, nil
			})
			ctx := CreateContextWithCacheKeyAndType(t, "", CacheTypeSemantic)
			requestID := ctx.Value(schemas.BifrostContextKeyRequestID).(string)

			_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
			if err != nil {
				t.Fatalf("PreLLMHook: %v", err)
			}
			if shortCircuit != nil {
				t.Fatal("a semantic-only lookup for a request that uses tools must not hit")
			}
			if lookup, ok := schemas.CacheLookupFromContext(ctx); ok {
				t.Fatalf("expected no lookup to be recorded, got %+v", lookup)
			}
			if state := plugin.getCacheState(requestID); state != nil {
				t.Fatalf("expected no request state to be kept, got %+v", state)
			}

			if _, _, err := plugin.PostLLMHook(ctx, identityTestChatResponse("answer"), nil); err != nil {
				t.Fatalf("PostLLMHook: %v", err)
			}
			plugin.WaitForPendingOperations()
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.searches) != 0 {
				t.Fatalf("expected no similarity search, got %d", len(store.searches))
			}
			if len(store.addIDs) != 0 {
				t.Fatalf("expected no cache write, got entries %v", store.addIDs)
			}
		})
	}
}

// BenchmarkAgentTurnCheck measures the tool scan a semantic lookup runs on every request: the scan
// alone over each request shape, and a whole PreLLMHook lookup that includes it.
func BenchmarkAgentTurnCheck(b *testing.B) {
	const prompt = "Name the tallest mountain in Africa."
	chat := func(turns int, tools bool) *schemas.BifrostRequest {
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: CreateBasicChatRequest(prompt, 0.7, 50)}
		for len(req.ChatRequest.Input) < turns {
			role := schemas.ChatMessageRoleAssistant
			if len(req.ChatRequest.Input)%2 == 0 {
				role = schemas.ChatMessageRoleUser
			}
			req.ChatRequest.Input = append(req.ChatRequest.Input, schemas.ChatMessage{Role: role, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr(prompt)}})
		}
		if tools {
			req.ChatRequest.Params.Tools = []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "read_file"}}}
		}
		return req
	}
	responses := func(turns int, declaresTools bool) *schemas.BifrostRequest {
		texts := make([]string, turns)
		for i := range texts {
			texts[i] = prompt
		}
		req := responsesTurn(texts...)
		if declaresTools {
			req.ResponsesRequest.Input = append(req.ResponsesRequest.Input, schemas.ResponsesMessage{Type: bifrost.Ptr(schemas.ResponsesMessageTypeAdditionalTools)})
		}
		return req
	}
	shapes := []struct {
		name string
		req  *schemas.BifrostRequest
	}{
		{"chat/plain", chat(1, false)},
		{"chat/plain-41-turns", chat(41, false)},
		{"chat/tools", chat(1, true)},
		{"responses/plain", responses(1, false)},
		{"responses/plain-41-turns", responses(41, false)},
		{"responses/tools-in-last-item", responses(41, true)},
	}
	for _, shape := range shapes {
		b.Run("scan/"+shape.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				isAgentTurn(shape.req)
			}
		})
	}

	plugin := &Plugin{
		store: newObservableStore(),
		config: &Config{
			Provider:                     schemas.OpenAI,
			EmbeddingModel:               "text-embedding-3-small",
			Dimension:                    3,
			TTL:                          5 * time.Minute,
			Threshold:                    DefaultCacheThreshold,
			ConversationHistoryThreshold: DefaultConversationHistoryThreshold,
		},
		logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		stopCh: make(chan struct{}),
	}
	embedding := &schemas.BifrostEmbeddingResponse{
		Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{0.1, 0.2, 0.3}}}},
	}
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return embedding, nil
	})
	for _, shape := range []int{0, 2} {
		shape := shapes[shape]
		b.Run("hook/"+shape.name, func(b *testing.B) {
			ctx := CreateContextWithCacheKey(b, "")
			requestID := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := plugin.PreLLMHook(ctx, shape.req); err != nil {
					b.Fatal(err)
				}
				plugin.clearCacheState(requestID)
			}
		})
	}
}
