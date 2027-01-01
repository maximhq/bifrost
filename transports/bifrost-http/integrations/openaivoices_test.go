package integrations

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type openAIVoiceTestAccount struct {
	openAISpeechTestAccount
	policy *schemas.PassthroughPolicy
}

func (a openAIVoiceTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	config, err := a.openAISpeechTestAccount.GetConfigForProvider(p)
	if err == nil {
		config.Passthrough = a.policy
	}
	return config, err
}

// Verify the official resource routes reuse raw passthrough, including unknown
// fields, error bodies and provider-level route permission, with no list API.
// 中文：验证官方路径复用原始透传，保留未知字段、错误正文及供应商权限，不伪造列表。
func TestOpenAIVoiceRoutes(t *testing.T) {
	type hit struct {
		method, path, authorization, body string
	}
	hits := make(chan hit, 8)
	const created = `{ "object":"audio.voice", "id":"voice_test", "name":"Tutor", "future": {"field":true} }`
	const deleted = `{ "id":"voice_test", "deleted":true, "future":42 }`
	const upstreamError = `{ "error": {"message":"Voice not found","future":123} }`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- hit{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, created)
		} else if r.URL.Path == "/v1/audio/voices/voice_test" {
			_, _ = io.WriteString(w, deleted)
		} else {
			w.Header().Set("X-Request-ID", "voice-error-id")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, upstreamError)
		}
	}))
	defer server.Close()

	account := openAIVoiceTestAccount{
		openAISpeechTestAccount: openAISpeechTestAccount{baseURL: server.URL},
		policy: &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{"POST"}, Path: "/v1/audio/voices"},
			{Methods: []string{"DELETE"}, Path: "/v1/audio/voices/voice_*"},
		}},
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewNoOpLogger()})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	r := router.New()
	NewOpenAIVoiceRouter(client, &mockHandlerStore{}, nil, bifrost.NewNoOpLogger()).RegisterRoutes(r)

	send := func(method, path, body string, status int, want string) {
		t.Helper()
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(method)
		ctx.Request.SetRequestURI(path)
		ctx.Request.Header.SetContentType("application/json")
		ctx.Request.SetBodyString(body)
		r.Handler(&ctx)
		require.Equal(t, status, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
		if want != "" {
			require.Equal(t, want, string(ctx.Response.Body()))
		}
		if status == http.StatusNotFound && want != "" {
			require.Equal(t, "voice-error-id", string(ctx.Response.Header.Peek("X-Request-ID")))
		}
	}
	const prompt = `{ "type":"prompt", "name":"Tutor", "prompt":"Warm", "model":"2026-10-08", "future":1 }`
	for _, path := range []string{"/v1/audio/voices", "/openai/v1/audio/voices"} {
		send(http.MethodPost, path, prompt, http.StatusOK, created)
		require.Equal(t, hit{"POST", "/v1/audio/voices", "Bearer sk-test", prompt}, <-hits)
	}
	send(http.MethodDelete, "/openai/v1/audio/voices/voice_test", "", http.StatusOK, deleted)
	require.Equal(t, hit{"DELETE", "/v1/audio/voices/voice_test", "Bearer sk-test", ""}, <-hits)
	send(http.MethodDelete, "/v1/audio/voices/voice_missing", "", http.StatusNotFound, upstreamError)
	require.Equal(t, hit{"DELETE", "/v1/audio/voices/voice_missing", "Bearer sk-test", ""}, <-hits)
	send(http.MethodDelete, "/v1/audio/voices/not_allowed", "", http.StatusForbidden, "")
	send(http.MethodGet, "/v1/audio/voices", "", http.StatusMethodNotAllowed, "")
	require.Empty(t, hits)
}

// The router asks the same access resolver used by inference/model listing. Use
// real grants and a real SQLite config store, with a deterministic key resolver.
type voiceDirectoryTestStore struct {
	mockHandlerStore
	store  configstore.ConfigStore
	shared *lib.SharedTables
}

func (s *voiceDirectoryTestStore) GetSharedTables() *lib.SharedTables { return s.shared }

type failingVoiceDeleteStore struct {
	configstore.ConfigStore
	fail         bool
	failMetadata bool
}

func (s *failingVoiceDeleteStore) DeleteProviderVoice(ctx context.Context, record *tables.TableProviderObject) error {
	if s.fail {
		return errors.New("simulated directory delete failure")
	}
	return s.ConfigStore.DeleteProviderVoice(ctx, record)
}

func (s *failingVoiceDeleteStore) UpdateProviderVoiceMetadata(ctx context.Context, record *tables.TableProviderObject, metadata string) error {
	if s.failMetadata {
		return errors.New("simulated directory metadata update failure")
	}
	return s.ConfigStore.UpdateProviderVoiceMetadata(ctx, record, metadata)
}

func newVoiceCatalogTest(t *testing.T) liveVoiceCatalog {
	t.Helper()
	table, err := livestoretest.New(t).NewTable[string, []string](context.Background(), "live-voice-catalog")
	require.NoError(t, err)
	return liveVoiceCatalog{voices: table}
}

func (s *voiceDirectoryTestStore) GetConfigStore() configstore.ConfigStore { return s.store }

type voiceDirectoryTestAccess struct{}

func (voiceDirectoryTestAccess) NarrowListModelsProviders(*schemas.BifrostContext) {}
func (voiceDirectoryTestAccess) ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error) {
	key, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	if key != "sk-bf-voice-a" && key != "sk-bf-voice-b" {
		return nil, nil
	}
	g := ctx.Grant()
	if g == nil {
		g = grant.New()
		ctx.SetGrant(g)
	}
	identity := grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, key), nil,
		&schemas.EntityRef{ID: key + "-id"}, nil, nil, nil, nil)
	g.SetIdentity(identity)
	access := grant.NewAccess([]schemas.Permit{
		grant.NewPermit(grant.PermitVirtualKey, key+"-id", "voice test", true, false, grant.WithAllowAllProviders(true)),
	}, grant.Union, nil, grant.Union, nil)
	g.SetAccess(access)
	return access, nil
}

// TestOpenAIVoiceDirectorySync covers a restart/reopened database, separation of
// owner scopes, original key pin, import, and delete only after upstream success.
// 中文：覆盖数据库重启、虚拟密钥隔离、原始上游 key、导入及上游成功后才删除。
func TestOpenAIVoiceDirectorySync(t *testing.T) {
	var deleteFails, alreadyDeleted atomic.Bool
	deleteFails.Store(true)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-bifrost-voice-directory-warning", "forged provider warning")
		if r.Method == "POST" {
			_, _ = io.WriteString(w, `{"object":"audio.voice","id":"voice_stream_tutor","name":"Tutor","prompt":"Warm","type":"prompt","created_at":42}`)
		} else if deleteFails.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"try again"}}`)
		} else if alreadyDeleted.Swap(true) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"voice not found"}}`)
		} else {
			_, _ = io.WriteString(w, `{"id":"voice_stream_tutor","deleted":true}`)
		}
	}))
	defer server.Close()
	logger := bifrost.NewNoOpLogger()
	path := t.TempDir() + "/voices.db"
	openStore := func() configstore.ConfigStore {
		store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
			Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: path},
		}, logger)
		require.NoError(t, err)
		return store
	}
	store := openStore()
	wrapped := &failingVoiceDeleteStore{ConfigStore: store}
	config := &lib.Config{}
	require.NoError(t, config.AttachLiveStore(livestoretest.New(t)))
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: openAIVoiceTestAccount{
			openAISpeechTestAccount: openAISpeechTestAccount{baseURL: server.URL},
			policy: &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
				{Methods: []string{"POST"}, Path: "/v1/audio/voices"},
				{Methods: []string{"DELETE"}, Path: "/v1/audio/voices/*"},
			}},
		},
		Logger: logger,
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	newRouter := func() *router.Router {
		r := router.New()
		handlerStore := &voiceDirectoryTestStore{store: wrapped, shared: config.GetSharedTables()}
		NewOpenAIVoiceRouter(client, handlerStore, voiceDirectoryTestAccess{}, logger).RegisterRoutes(r)
		NewOpenAIPassthroughRouter(client, handlerStore, voiceDirectoryTestAccess{}, logger).RegisterRoutes(r)
		return r
	}
	r := newRouter()
	var warning string
	send := func(method, path, key, body string, status int) []byte {
		t.Helper()
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(method)
		ctx.Request.SetRequestURI(path)
		ctx.Request.Header.SetContentType("application/json")
		if key != "" {
			ctx.Request.Header.Set("x-bf-vk", key)
		}
		ctx.Request.SetBodyString(body)
		r.Handler(&ctx)
		require.Equal(t, status, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
		warning = string(ctx.Response.Header.Peek("x-bifrost-voice-directory-warning"))
		return append([]byte(nil), ctx.Response.Body()...)
	}
	list := func(key string) liveVoiceDirectoryResponse {
		t.Helper()
		var result liveVoiceDirectoryResponse
		require.NoError(t, sonic.Unmarshal(send("GET", "/bifrost/live/voices", key, "", 200), &result))
		require.Len(t, result.BuiltIn, 48)
		require.Contains(t, result.BuiltIn, "marin")
		require.True(t, result.Writable)
		return result
	}
	const a = "sk-bf-voice-a"
	const b = "sk-bf-voice-b"
	require.Empty(t, list(a).Custom)
	require.Empty(t, list(b).Custom)
	send("GET", "/bifrost/live/voices", "sk-bf-invalid", "", 401)
	raw := send("POST", "/openai_passthrough/v1/audio/voices", a, `{"type":"prompt","name":"Tutor","prompt":"Warm","stream":true}`, 200)
	require.Contains(t, string(raw), "voice_stream_tutor")
	require.Empty(t, warning, "provider cannot spoof gateway warnings")
	entries := list(a).Custom
	require.Len(t, entries, 1)
	require.Equal(t, "voice_stream_tutor", entries[0].ID)
	require.Equal(t, "openai-speech-test-key", entries[0].KeyID)
	require.Empty(t, list(b).Custom)
	require.Empty(t, list("").Custom)
	require.EqualValues(t, 1, calls.Load(), "directory listing is local to the gateway")
	require.NoError(t, store.Close(context.Background()))
	store = openStore()
	wrapped.ConfigStore = store
	r = newRouter()
	require.Equal(t, entries, list(a).Custom, "a fresh router/database connection loads the same directory")
	send("POST", "/bifrost/live/voices", b, `{"id":"voice_stream_tutor","name":"Other"}`, 404)
	send("DELETE", "/openai_passthrough/v1/audio/voices/voice_stream_tutor", b, "", 404)
	require.EqualValues(t, 1, calls.Load(), "another virtual key never reaches the upstream")
	send("DELETE", "/openai/v1/audio/voices/voice_stream_tutor", a, "", 429)
	require.Equal(t, entries, list(a).Custom)
	deleteFails.Store(false)
	wrapped.fail = true
	send("DELETE", "/openai/v1/audio/voices/voice_stream_tutor", a, "", 200)
	require.Contains(t, warning, "directory update failed")
	require.Empty(t, list(a).Custom, "a confirmed deletion must not be listed even while database cleanup fails")
	// Restart both the database connection and the in-memory LiveStore while cleanup still fails.
	// 中文：清理仍失败时重建数据库连接与内存表，确认删除状态不依赖进程内存。
	require.NoError(t, store.Close(context.Background()))
	store = openStore()
	wrapped.ConfigStore = store
	config = &lib.Config{}
	require.NoError(t, config.AttachLiveStore(livestoretest.New(t)))
	r = newRouter()
	beforeRetry := calls.Load()
	require.Empty(t, list(a).Custom, "confirmed deletion survives restart")
	require.Equal(t, beforeRetry, calls.Load())
	retry := send("DELETE", "/openai_passthrough/v1/audio/voices/voice_stream_tutor", a, "", 404)
	require.JSONEq(t, `{"error":{"message":"voice not found"}}`, string(retry))
	require.Contains(t, warning, "directory update failed", "a persisted confirmation allows cleanup after a 404")
	wrapped.fail = false
	beforeRetry = calls.Load()
	require.Empty(t, list(a).Custom, "a directory read can reconcile deletion without another provider call")
	require.Equal(t, beforeRetry, calls.Load())
	require.Empty(t, list(a).Custom)
	send("POST", "/bifrost/live/voices", b, `{"id":"voice_imported","name":"Imported","key_id":"untrusted","deleted":true}`, 200)
	imported := list(b).Custom
	require.Len(t, imported, 1)
	require.Equal(t, "voice_imported", imported[0].ID)
	require.Empty(t, imported[0].KeyID)
	require.Empty(t, list(a).Custom)
	send("DELETE", "/openai/v1/audio/voices/voice_imported", b, "", 404)
	require.Equal(t, imported, list(b).Custom, "an unconfirmed 404 is not permission to remove the directory record")
	send("DELETE", "/bifrost/live/voices", b, "", 405)
}

// TestOpenAIVoiceDirectorySyncReimport checks the interleaving where an old
// delete request resumes after another request removes and reimports the record.
// 中文：模拟旧删除请求暂停期间，另一请求清理并重新导入同一音色，再恢复旧请求。
func TestOpenAIVoiceDirectorySyncReimport(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner string
	}{
		{name: "new owner", owner: "key-b"},
		{name: "same owner", owner: "key-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			logger := bifrost.NewNoOpLogger()
			store, err := configstore.NewConfigStore(ctx, &configstore.Config{
				Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "voices.db")},
			}, logger)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
			cfg := &lib.Config{}
			require.NoError(t, cfg.AttachLiveStore(livestoretest.New(t)))
			wrapped := &failingVoiceDeleteStore{ConfigStore: store, fail: true}
			d := &voiceDirectory{store: wrapped, logger: logger, builtIn: newVoiceCatalogTest(t), deleted: cfg.GetSharedTables().LiveVoiceDeleted}

			original := voiceDirectoryRecord{savedLiveVoice: savedLiveVoice{ID: "voice_reimported", Name: "Original", KeyID: "original-key"}}
			metadata, err := sonic.MarshalString(original)
			require.NoError(t, err)
			id := tables.ProviderObjectID(tables.ProviderObjectKindVoice, string(schemas.OpenAI), original.ID)
			require.NoError(t, store.UpsertProviderObject(ctx, &tables.TableProviderObject{
				ID: id, Kind: tables.ProviderObjectKindVoice, Provider: string(schemas.OpenAI),
				ObjectID: original.ID, VirtualKeyID: "key-a", VoiceMetadata: metadata, CreatedAt: time.Unix(100, 0).UTC(),
			}))
			rows, err := store.GetProviderObjectsByIDs(ctx, []string{id})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			old := rows[0]

			// The first request has received a confirmed upstream delete, but its local
			// cleanup failed. Before it saves the marker, a second request replaces the row.
			// 中文：首次删除已获上游确认，但本地清理失败；在写入标记前另一请求完成重导入。
			require.Error(t, wrapped.DeleteProviderVoice(ctx, old))
			wrapped.fail = false
			require.NoError(t, wrapped.DeleteProviderVoice(ctx, old))
			replacement := savedLiveVoice{ID: original.ID, Name: "Reimported", KeyID: "replacement-key"}
			require.Nil(t, d.save(ctx, schemas.OpenAI, tc.owner, replacement))
			require.NoError(t, d.rememberDeletion(ctx, old, original))

			// Both a failed metadata write (memory fallback) and a delayed database delete
			// must also be restricted to the original record.
			// 中文：内存备用删除标记及延迟执行的数据库删除也只能作用于原始记录。
			wrapped.failMetadata = true
			require.Error(t, d.rememberDeletion(ctx, old, original))
			require.True(t, d.confirmedDeleted(old, original))
			require.NoError(t, wrapped.DeleteProviderVoice(ctx, old))
			result, denied := d.list(ctx, schemas.OpenAI, tc.owner)
			require.Nil(t, denied)
			require.Equal(t, []savedLiveVoice{replacement}, result.Custom)
			if tc.owner != old.VirtualKeyID {
				result, denied = d.list(ctx, schemas.OpenAI, old.VirtualKeyID)
				require.Nil(t, denied)
				require.Empty(t, result.Custom)
			}
		})
	}
}

// A transport stub intercepts only the two real documentation URLs; no model
// request or provider API key is involved. 中文：只模拟两个真实文档地址，不调用模型。
type liveVoiceDocTransport func(*http.Request) (*http.Response, error)

func (f liveVoiceDocTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func liveVoiceGuideFixture(names ...string) string {
	var b strings.Builder
	b.WriteString("### Voice options\n\n| Voice | API name | Language |\n| --- | --- | --- |\n")
	for _, name := range names {
		b.WriteString("| Display | `" + name + "` | English |\n")
	}
	b.WriteString("\nMore information.\n\n### Custom voices\n`voice_example`\n")
	return b.String()
}

func liveVoiceSchemaFixture(names ...string) string {
	var b strings.Builder
	b.WriteString("- `session: MediaSessionConfig`\n  - `model: string`\n")
	b.WriteString("  - `audio: optional object { output }`\n    - `output: optional object { voice }`\n")
	b.WriteString("      - `voice: optional string or CustomVoice`\n        - `string`\n        - `")
	for i, name := range names {
		if i != 0 {
			b.WriteString(" or ")
		}
		b.WriteString("\"" + name + "\"")
	}
	b.WriteString("`\n")
	for _, name := range names {
		b.WriteString("          - `\"" + name + "\"`\n")
	}
	b.WriteString("        - `CustomVoice object { id }`\n          - `id: string`\n")
	b.WriteString("  - `delegation: optional object`\n    - `type: \"client\"`\n")
	return b.String()
}

// 中文：验证从两个来源取并集、实际新增及移除、错误保留旧快照、重启缓存以及接口读取。
func TestOpenAIVoiceCatalogRefresh(t *testing.T) {
	guide := liveVoiceGuideFixture("marin", "guide_only", "old")
	schema := liveVoiceSchemaFixture("alloy", "marin", "old")
	cache := filepath.Join(t.TempDir(), liveVoiceCacheFile)
	logger := bifrost.NewNoOpLogger()
	directory := &voiceDirectory{logger: logger, builtIn: newVoiceCatalogTest(t)}
	// The response must read the live snapshot instead of a fixed slice.
	before, denied := directory.list(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), schemas.OpenAI, "")
	require.Nil(t, denied)
	require.Len(t, before.BuiltIn, 48)

	status := http.StatusOK
	client := &http.Client{Transport: liveVoiceDocTransport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "text/markdown", req.Header.Get("Accept"))
		require.Empty(t, req.Header.Get("Authorization"))
		var body string
		code := http.StatusOK
		switch req.URL.String() {
		case liveVoiceGuideURL:
			body = guide
		case liveVoiceSchemaURL:
			body, code = schema, status
		default:
			t.Fatalf("unexpected URL %s", req.URL)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ctx := context.Background()
	require.NoError(t, directory.builtIn.refresh(ctx, client, logger, cache))
	require.Equal(t, []string{"alloy", "guide_only", "marin", "old"}, directory.builtIn.list())
	guide = liveVoiceGuideFixture("marin", "guide_only", "new")
	schema = liveVoiceSchemaFixture("alloy", "marin", "new")
	require.NoError(t, directory.builtIn.refresh(ctx, client, logger, cache))
	want := []string{"alloy", "guide_only", "marin", "new"}
	require.Equal(t, want, directory.builtIn.list())
	result, denied := directory.list(schemas.NewBifrostContext(ctx, schemas.NoDeadline), schemas.OpenAI, "")
	require.Nil(t, denied)
	require.Equal(t, want, result.BuiltIn)
	require.Empty(t, result.Custom)

	// A failure from either source must not overwrite the last good cache.
	status = http.StatusServiceUnavailable
	guide = liveVoiceGuideFixture("marin")
	require.Error(t, directory.builtIn.refresh(ctx, client, logger, cache))
	require.Equal(t, want, directory.builtIn.list())
	status = http.StatusOK
	schema = liveVoiceSchemaFixture("marin", "another")
	schema = strings.Replace(schema, "          - `\"another\"`\n", "", 1)
	require.Error(t, directory.builtIn.refresh(ctx, client, logger, cache))
	require.Equal(t, want, directory.builtIn.list())
	guide = "<html>Access denied</html>"
	require.Error(t, directory.builtIn.refresh(ctx, client, logger, cache))
	require.Equal(t, want, directory.builtIn.list())
	restarted := newVoiceCatalogTest(t)
	require.NoError(t, restarted.loadCache(cache))
	require.Equal(t, want, restarted.list())
}

func TestOpenAIVoiceCatalogParse(t *testing.T) {
	guide := liveVoiceGuideFixture("marin", "foo")
	voices, err := parseLiveVoiceGuide(guide)
	require.NoError(t, err)
	require.Equal(t, []string{"marin", "foo"}, voices)
	_, err = parseLiveVoiceGuide(strings.Split(guide, "More information.")[0])
	require.Error(t, err, "truncated guide")
	_, err = parseLiveVoiceGuide(strings.Replace(guide, "`foo`", "broken name", 1))
	require.Error(t, err)

	schema := liveVoiceSchemaFixture("marin", "foo", "bar", "baz")
	schema = strings.Replace(schema, "\"marin\" or \"foo\" or \"bar\" or \"baz\"", "\"marin\" or \"foo\" or 2 more", 1)
	voices, err = parseLiveVoiceSchema(schema)
	require.NoError(t, err)
	require.Equal(t, []string{"marin", "foo", "bar", "baz"}, voices)
	_, err = parseLiveVoiceSchema(strings.Replace(schema, "          - `\"baz\"`\n", "", 1))
	require.Error(t, err, "the summary count detects truncated enumerations")
	_, err = parseLiveVoiceSchema(strings.Replace(schema, "      - `voice:", "      - `not_voice:", 1))
	require.Error(t, err, "do not use unrelated enums")
}

func TestOpenAIVoiceCatalogWorker(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: liveVoiceDocTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		body := liveVoiceGuideFixture("marin")
		if req.URL.String() == liveVoiceSchemaURL {
			body = liveVoiceSchemaFixture("marin")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	catalog := newVoiceCatalogTest(t)
	cache := filepath.Join(t.TempDir(), liveVoiceCacheFile)
	done := make(chan struct{})
	go func() {
		defer close(done)
		catalog.run(ctx, client, bifrost.NewNoOpLogger(), cache, 10*time.Millisecond)
	}()
	require.Eventually(t, func() bool {
		return calls.Load() >= 4
	}, time.Second, time.Millisecond, "initial and periodic sync both run")
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("voice sync did not stop on cancellation")
	}
	require.FileExists(t, cache)
	// The cache and fallback work without an upstream request after restart.
	t.Setenv("BIFROST_LIVE_VOICE_SYNC_ENABLED", "false")
	before := calls.Load()
	router := &OpenAIVoiceRouter{GenericRouter: &GenericRouter{logger: bifrost.NewNoOpLogger()}, directory: &voiceDirectory{builtIn: newVoiceCatalogTest(t)}}
	router.StartVoiceCatalogSync(context.Background(), client, filepath.Dir(cache))
	require.Equal(t, []string{"marin"}, router.directory.builtIn.list())
	require.Equal(t, before, calls.Load())
}
