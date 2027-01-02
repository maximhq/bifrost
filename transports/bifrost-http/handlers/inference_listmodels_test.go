package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet/datasheettest"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Real catalog, governance and provider code; only ElevenLabs' HTTP responses
// are mocked. The live model response deliberately omits all Scribe models.
func newElevenlabsScribeHandler(tb testing.TB, keys []schemas.Key, virtualKeys []configtables.TableVirtualKey) (*CompletionHandler, *modelcatalog.ModelCatalog, *atomic.Int32) {
	tb.Helper()
	return newElevenlabsScribeHandlerWithClient(tb, keys, virtualKeys, &configstore.ClientConfig{}, bifrost.NewNoOpLogger())
}

func newElevenlabsScribeHandlerWithClient(tb testing.TB, keys []schemas.Key, virtualKeys []configtables.TableVirtualKey, clientConfig *configstore.ClientConfig, log schemas.Logger) (*CompletionHandler, *modelcatalog.ModelCatalog, *atomic.Int32) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "pricing.json")
	require.NoError(tb, os.WriteFile(path, []byte(`{
		"elevenlabs/scribe_v1": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v1"},
		"elevenlabs/scribe_v1_experimental": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v1_experimental"},
		"elevenlabs/scribe_v2": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v2"},
		"elevenlabs/eleven_turbo_v2_5": {"provider":"elevenlabs","mode":"audio_speech","base_model":"eleven_turbo_v2_5"},
		"openai/gpt-4o-mini": {"provider":"openai","mode":"chat","base_model":"gpt-4o-mini"}
	}`), 0o600))
	ds := datasheetForTest(tb, nil, nil, datasheet.Config{URL: "file://" + path})
	require.NoError(tb, ds.LoadFromURLIntoMemory(tb.Context()))
	catalog := catalogWithDatasheetForTest(tb, ds)
	catalog.SetKeyConfigForProvider(schemas.Elevenlabs, keys)
	// Seed the same per-key filtered responses that a pre-fix refresh cached.
	models := elevenlabs.ElevenlabsListModelsResponse{{ModelID: "eleven_turbo_v2_5", Name: "Upstream Turbo"}}
	for _, key := range keys {
		for _, unfiltered := range []bool{false, true} {
			catalog.UpsertLiveFromResponse(schemas.Elevenlabs, key.ID, unfiltered,
				models.ToBifrostListModelsResponse(schemas.Elevenlabs, key.Models, key.BlacklistedModels, key.Aliases, unfiltered))
		}
	}
	calls := &atomic.Int32{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("Authorization") != "" {
				fmt.Fprint(w, `{"data":[{"id":"gpt-4o-mini","owned_by":"openai"}]}`)
			} else {
				fmt.Fprint(w, `[{"model_id":"eleven_turbo_v2_5","name":"Upstream Turbo"}]`)
			}
		case "/v1/speech-to-text":
			calls.Add(1)
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				tb.Errorf("upstream multipart: %v", err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			if r.FormValue("model_id") != "scribe_v1" && r.FormValue("model_id") != "scribe_v2" {
				tb.Errorf("unexpected upstream model_id %q", r.FormValue("model_id"))
			}
			if r.Header.Get("xi-api-key") != "scribe-provider-key" {
				tb.Errorf("unexpected provider credential %q", r.Header.Get("xi-api-key"))
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				tb.Errorf("upstream file: %v", err)
				w.WriteHeader(400)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || string(data) != "mock audio" || header.Filename != "sample.wav" {
				tb.Errorf("audio changed: filename=%q, body=%q, err=%v", header.Filename, data, err)
			}
			fmt.Fprint(w, `{"language_code":"en","text":"mock scribe transcription","words":[]}`)
		default:
			tb.Errorf("unexpected upstream request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	tb.Cleanup(upstream.Close)
	SetLogger(log)
	config := libtest.FileOnlyGovernance(tb, libtest.WithSettings(tb, &lib.Config{ModelCatalog: catalog}, libtest.Settings{Client: clientConfig}), map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Elevenlabs: {
			NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true},
			ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
		},
		schemas.OpenAI: {
			NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true},
			ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
		},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Elevenlabs: keys,
		schemas.OpenAI:     {{ID: "openai-key", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("openai-provider-key"), Weight: 1}},
	}, &configstore.GovernanceConfig{VirtualKeys: virtualKeys})
	catalog.SetKeyConfigForProvider(schemas.OpenAI, config.GetProviderKeys(schemas.OpenAI))
	plugin, err := governance.Init(tb.Context(), nil, log, nil, config.LiveStore, catalog, nil)
	require.NoError(tb, err)
	client, err := bifrost.Init(tb.Context(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(config), Logger: log, ModelCatalog: catalog,
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	require.NoError(tb, err)
	tb.Cleanup(client.Shutdown)
	h, err := NewInferenceHandler(nil, client, config)
	require.NoError(tb, err)
	return h, catalog, calls
}

func scribeVirtualKey(name string, allowed schemas.WhiteList, blocked schemas.BlackList, allProviders bool) configtables.TableVirtualKey {
	return configtables.TableVirtualKey{
		ID: name, Name: name, Value: *schemas.NewSecretVar("sk-bf-" + name), IsActive: new(true), AllowAllProviders: allProviders,
		ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{
			Provider: "elevenlabs", AllowedModels: allowed, BlacklistedModels: blocked, AllowAllKeys: true,
		}},
	}
}

func scribeProviderKey() schemas.Key {
	return schemas.Key{
		ID: "scribe-key", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("scribe-provider-key"), Weight: 1,
		Aliases: schemas.KeyAliases{"dictation": {ModelID: "scribe_v2"}},
	}
}

func scribeTranscriptionContext(t *testing.T, model, vk string) *fasthttp.RequestCtx {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("model", model))
	file, err := writer.CreateFormFile("file", "sample.wav")
	require.NoError(t, err)
	_, err = file.Write([]byte("mock audio"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/audio/transcriptions")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.SetContentType(writer.FormDataContentType())
	ctx.Request.Header.Set("x-bf-vk", vk)
	ctx.Request.SetBody(body.Bytes())
	t.Cleanup(ctx.Request.RemoveMultipartFormFiles)
	return ctx
}

func TestElevenlabsScribeTranscriptionVirtualKey(t *testing.T) {
	cases := []struct {
		name  string
		model string
		vk    configtables.TableVirtualKey
		allow bool
	}{
		{"wildcard v2", "elevenlabs/scribe_v2", scribeVirtualKey("wildcard", schemas.WhiteList{"*"}, nil, true), true},
		{"wildcard v1", "elevenlabs/scribe_v1", scribeVirtualKey("wildcard-v1", schemas.WhiteList{"*"}, nil, false), true},
		{"exact v2", "elevenlabs/scribe_v2", scribeVirtualKey("exact", schemas.WhiteList{"scribe_v2"}, nil, false), true},
		{"case insensitive exact permission", "elevenlabs/scribe_v2", scribeVirtualKey("case", schemas.WhiteList{"SCRIBE_V2"}, nil, false), true},
		{"wildcard alias", "elevenlabs/dictation", scribeVirtualKey("alias-wildcard", schemas.WhiteList{"*"}, nil, false), true},
		{"exact alias", "elevenlabs/dictation", scribeVirtualKey("alias-exact", schemas.WhiteList{"dictation"}, nil, false), true},
		{"regex scribe", "elevenlabs/scribe_v2", scribeVirtualKey("regex", schemas.WhiteList{"regex:^scribe_v[12]$"}, nil, false), true},
		{"regex excludes sibling", "elevenlabs/scribe_v1", scribeVirtualKey("regex-denied", schemas.WhiteList{"regex:^scribe_v2$"}, nil, false), false},
		{"exact excludes sibling", "elevenlabs/scribe_v1", scribeVirtualKey("sibling", schemas.WhiteList{"scribe_v2"}, nil, false), false},
		{"tts only despite allow all providers", "elevenlabs/scribe_v2", scribeVirtualKey("tts", schemas.WhiteList{"eleven_turbo_v2_5"}, nil, true), false},
		{"empty denies all", "elevenlabs/scribe_v2", scribeVirtualKey("empty", schemas.WhiteList{}, nil, true), false},
		{"blacklist wins", "elevenlabs/scribe_v2", scribeVirtualKey("blocked", schemas.WhiteList{"*"}, schemas.BlackList{"scribe_v2"}, true), false},
		{"blocked alias", "elevenlabs/dictation", scribeVirtualKey("alias-blocked", schemas.WhiteList{"*"}, schemas.BlackList{"dictation"}, false), false},
		{"unknown model", "elevenlabs/nonexistent-scribe", scribeVirtualKey("unknown", schemas.WhiteList{"*"}, nil, false), false},
		{"unrelated provider", "openai/scribe_v2", scribeVirtualKey("provider", schemas.WhiteList{"*"}, nil, false), false},
		{"unrelated provider under allow all", "openai/scribe_v2", scribeVirtualKey("provider-all", schemas.WhiteList{"*"}, nil, true), false},
	}
	vks := make([]configtables.TableVirtualKey, 0, len(cases))
	for _, tc := range cases {
		vks = append(vks, tc.vk)
	}
	handler, catalog, calls := newElevenlabsScribeHandler(t, []schemas.Key{scribeProviderKey()}, vks)
	require.Contains(t, catalog.GetUnfilteredModelsForProvider(schemas.Elevenlabs), "scribe_v2")
	openaiRouter := router.New()
	integrations.NewOpenAIRouter(handler.client, handler.config, nil, bifrost.NewNoOpLogger()).RegisterRoutes(openaiRouter)
	for _, tc := range cases {
		for _, route := range []string{"native", "openai drop-in"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				ctx := scribeTranscriptionContext(t, tc.model, tc.vk.Value.GetValue())
				before := calls.Load()
				if route == "native" {
					handler.transcription(ctx)
				} else {
					ctx.Request.SetRequestURI("/openai/v1/audio/transcriptions")
					openaiRouter.Handler(ctx)
				}
				if tc.allow {
					require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
					require.Contains(t, string(ctx.Response.Body()), "mock scribe transcription")
					require.Equal(t, before+1, calls.Load())
				} else {
					require.Equal(t, 403, ctx.Response.StatusCode(), string(ctx.Response.Body()))
					var failure schemas.BifrostError
					require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &failure))
					wantType := "model_blocked"
					if strings.HasPrefix(tc.model, "openai/") && !tc.vk.AllowAllProviders {
						wantType = "provider_blocked"
					}
					require.NotNil(t, failure.Type)
					require.Equal(t, wantType, *failure.Type)
					require.Equal(t, before, calls.Load(), "denied requests must not reach ElevenLabs")
				}
			})
		}
	}
	// Granting a supported model does not implement unrelated operations.
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, vks[0].Value.GetValue())
	lib.SettleIdentity(ctx)
	before := calls.Load()
	_, failure := handler.client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Elevenlabs, Model: "scribe_v2",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hello")}}},
	})
	require.NotNil(t, failure)
	require.Contains(t, failure.GetErrorString(), "not supported")
	require.Equal(t, before, calls.Load())
}

func TestVLLMConfiguredServedNameListing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected upstream path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"alias-a"},{"id":"alias-b"}]}`)
	}))
	defer upstream.Close()
	catalog := catalogForTest(t, nil)
	key := schemas.Key{
		ID: "vllm-key", Models: schemas.WhiteList{"*"}, Weight: 1,
		VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: *schemas.NewSecretVar(upstream.URL), ModelName: "alias-a"},
	}
	catalog.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{key})
	log := bifrost.NewNoOpLogger()
	SetLogger(log)
	config := libtest.WithSettings(t, &lib.Config{ModelCatalog: catalog}, libtest.Settings{Client: &configstore.ClientConfig{}})
	config = libtest.FileOnlyGovernance(t, config, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.VLLM: {
			NetworkConfig:            &schemas.NetworkConfig{AllowPrivateNetwork: true},
			ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
		},
	}, map[schemas.ModelProvider][]schemas.Key{schemas.VLLM: {key}}, nil)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(config), Logger: log, ModelCatalog: catalog,
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	handler, err := NewInferenceHandler(nil, client, config)
	require.NoError(t, err)
	openaiRouter := router.New()
	integrations.NewOpenAIRouter(client, config, nil, log).RegisterRoutes(openaiRouter)
	for _, path := range []string{"/v1/models?provider=vllm", "/v1/models", "/openai/v1/models?provider=vllm"} {
		t.Run(path, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(path)
			if strings.HasPrefix(path, "/openai/") {
				openaiRouter.Handler(ctx)
			} else {
				handler.listModels(ctx)
			}
			require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var response schemas.BifrostListModelsResponse
			require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
			require.Len(t, response.Data, 1)
			require.Equal(t, "vllm/alias-a", response.Data[0].ID)
		})
	}
}

// A catalog-known Scribe model is authorized separately from upstream inventory.
// Provider ListModels must not synthesize catalog entries, even with a catalog wired.
func TestElevenlabsProviderListingDoesNotSynthesizeCatalog(t *testing.T) {
	key := scribeProviderKey()
	key.Aliases = nil
	vk := scribeVirtualKey("provider-inventory", schemas.WhiteList{"*"}, nil, false)
	handler, catalog, _ := newElevenlabsScribeHandler(t, []schemas.Key{key}, []configtables.TableVirtualKey{vk})
	require.Contains(t, catalog.GetModelsForProvider(schemas.Elevenlabs), "scribe_v2")
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
	ctx.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
	handler.listModels(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var response schemas.BifrostListModelsResponse
	require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
	require.Len(t, response.Data, 1)
	require.Equal(t, "elevenlabs/eleven_turbo_v2_5", response.Data[0].ID)
	require.Equal(t, "Upstream Turbo", *response.Data[0].Name)
}

// Management catalog queries use the same catalog-backed model matcher as governance.
func scribeCatalogAccess(catalog *modelcatalog.ModelCatalog, vk configtables.TableVirtualKey) schemas.Access {
	config := vk.ProviderConfigs[0]
	permit := grant.NewPermit(grant.PermitVirtualKey, vk.ID, vk.Name, true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
		Provider: config.Provider, AllowedModels: config.AllowedModels,
		BlacklistedModels: config.BlacklistedModels, KeyIDs: config.KeyIDs(),
	}}))
	return grant.NewAccess([]schemas.Permit{permit}, "", nil, "", func(provider, model string, allowed []string) bool {
		return catalog.IsModelAllowedForProvider(schemas.ModelProvider(provider), model, nil, nil, schemas.WhiteList(allowed))
	})
}

// Provider inventory and management-catalog discovery are deliberately different:
// catalog-known Scribe remains authorized without being invented in /v1/models.
func TestElevenlabsScribeDiscoveryVirtualKey(t *testing.T) {
	vks := []configtables.TableVirtualKey{
		scribeVirtualKey("discovery-all", schemas.WhiteList{"*"}, nil, true),
		scribeVirtualKey("discovery-exact", schemas.WhiteList{"scribe_v2"}, nil, false),
		scribeVirtualKey("discovery-tts", schemas.WhiteList{"eleven_turbo_v2_5"}, nil, false),
		scribeVirtualKey("discovery-empty", schemas.WhiteList{}, nil, true),
		scribeVirtualKey("discovery-blocked", schemas.WhiteList{"*"}, schemas.BlackList{"scribe_v2"}, true),
	}
	handler, catalog, _ := newElevenlabsScribeHandler(t, []schemas.Key{scribeProviderKey()}, vks)
	manager := &mockProviderManager{
		filtered:   map[schemas.ModelProvider][]string{schemas.Elevenlabs: catalog.GetModelsForProvider(schemas.Elevenlabs)},
		unfiltered: map[schemas.ModelProvider][]string{schemas.Elevenlabs: catalog.GetUnfilteredModelsForProvider(schemas.Elevenlabs)},
	}
	management := &ProviderHandler{manager: manager, config: handler.config}
	providerModels := [][]string{
		{"elevenlabs/eleven_turbo_v2_5", "elevenlabs/dictation"},
		{"elevenlabs/dictation"},
		{"elevenlabs/eleven_turbo_v2_5"},
		{},
		{"elevenlabs/eleven_turbo_v2_5"},
	}
	for i, want := range [][]string{
		{"elevenlabs/eleven_turbo_v2_5", "elevenlabs/scribe_v1", "elevenlabs/scribe_v1_experimental", "elevenlabs/scribe_v2", "elevenlabs/dictation"},
		{"elevenlabs/scribe_v2"},
		{"elevenlabs/eleven_turbo_v2_5"},
		{},
		{"elevenlabs/eleven_turbo_v2_5", "elevenlabs/scribe_v1", "elevenlabs/scribe_v1_experimental", "elevenlabs/dictation"},
	} {
		t.Run(vks[i].Name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
			ctx.Request.Header.Set("x-bf-vk", vks[i].Value.GetValue())
			handler.listModels(ctx)
			require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var response schemas.BifrostListModelsResponse
			require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
			ids := make([]string, 0, len(response.Data))
			for _, model := range response.Data {
				ids = append(ids, model.ID)
				if model.ID == "elevenlabs/eleven_turbo_v2_5" {
					require.Equal(t, "Upstream Turbo", *model.Name, "upstream metadata must be preserved")
				}
				if model.ID == "elevenlabs/dictation" {
					require.Equal(t, "scribe_v2", *model.Alias)
				}
			}
			require.ElementsMatch(t, providerModels[i], ids, "provider listing must preserve upstream inventory and configured alias backfill")
			rows, err := management.listManagementModelsForProvider(context.Background(), schemas.Elevenlabs, modelListQuery{
				HasVKFilter: true, Access: scribeCatalogAccess(catalog, vks[i]),
			})
			require.NoError(t, err)
			ids = ids[:0]
			for _, row := range rows {
				ids = append(ids, string(row.Provider)+"/"+row.Name)
			}
			require.ElementsMatch(t, want, ids, "management catalog must reconcile supported models separately")
		})
	}
	// The aggregate route still discovers an unrelated allowed provider normally.
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/models")
	ctx.Request.Header.Set("x-bf-vk", vks[0].Value.GetValue())
	handler.listModels(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var response schemas.BifrostListModelsResponse
	require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
	require.True(t, slices.ContainsFunc(response.Data, func(model schemas.Model) bool { return model.ID == "openai/gpt-4o-mini" }), "%s", ctx.Response.Body())
	require.False(t, slices.ContainsFunc(response.Data, func(model schemas.Model) bool { return model.ID == "elevenlabs/scribe_v2" }), "%s", ctx.Response.Body())
}

// listModelsWarnCounter counts the per-provider failure warnings a models fan-out logs.
type listModelsWarnCounter struct {
	schemas.Logger
	providerFailures atomic.Int32
}

func (l *listModelsWarnCounter) Warn(msg string, args ...any) {
	if strings.HasPrefix(msg, "failed to list models for provider") {
		l.providerFailures.Add(1)
	}
}

// With auth enforced, an anonymous GET /v1/models is refused once with governance's own 401 instead
// of being fanned out to every provider and refused per provider; a keyed listing is unchanged.
func TestListModelsRefusesAnonymousCallerOnceWhenAuthEnforced(t *testing.T) {
	vk := scribeVirtualKey("listing", schemas.WhiteList{"*"}, nil, true)
	log := &listModelsWarnCounter{Logger: bifrost.NewNoOpLogger()}
	handler, _, _ := newElevenlabsScribeHandlerWithClient(t, []schemas.Key{scribeProviderKey()}, []configtables.TableVirtualKey{vk}, &configstore.ClientConfig{EnforceAuthOnInference: true}, log)

	anonymous := &fasthttp.RequestCtx{}
	anonymous.Request.SetRequestURI("/v1/models")
	handler.listModels(anonymous)
	require.Equal(t, fasthttp.StatusUnauthorized, anonymous.Response.StatusCode(), string(anonymous.Response.Body()))
	var refusal schemas.BifrostError
	require.NoError(t, schemas.Unmarshal(anonymous.Response.Body(), &refusal))
	require.NotNil(t, refusal.Type)
	require.Equal(t, "virtual_key_required", *refusal.Type)
	require.Zero(t, log.providerFailures.Load(), "an anonymous listing must not be asked of each provider")

	keyed := &fasthttp.RequestCtx{}
	keyed.Request.SetRequestURI("/v1/models")
	keyed.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
	handler.listModels(keyed)
	require.Equal(t, fasthttp.StatusOK, keyed.Response.StatusCode(), string(keyed.Response.Body()))
	var listing schemas.BifrostListModelsResponse
	require.NoError(t, schemas.Unmarshal(keyed.Response.Body(), &listing))
	require.True(t, slices.ContainsFunc(listing.Data, func(model schemas.Model) bool { return model.ID == "openai/gpt-4o-mini" }), "%s", keyed.Response.Body())
}

func TestElevenlabsScribeProviderKeyRestrictions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed schemas.WhiteList
		blocked schemas.BlackList
	}{
		{"tts-only key", schemas.WhiteList{"eleven_turbo_v2_5"}, nil},
		{"blacklisted scribe", schemas.WhiteList{"*"}, schemas.BlackList{"scribe_v2"}},
		{"empty key allowlist", schemas.WhiteList{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := schemas.Key{ID: "restricted-key", Models: tc.allowed, BlacklistedModels: tc.blocked, Value: *schemas.NewSecretVar("restricted-provider-key"), Weight: 1}
			vk := scribeVirtualKey("restricted", schemas.WhiteList{"*"}, nil, true)
			vk.ProviderConfigs[0].AllowAllKeys = false
			vk.ProviderConfigs[0].Keys = []configtables.TableKey{{KeyID: key.ID}}
			// A second key permits Scribe provider-wide, but the VK cannot use it.
			handler, _, calls := newElevenlabsScribeHandler(t, []schemas.Key{key, scribeProviderKey()}, []configtables.TableVirtualKey{vk})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
			ctx.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
			handler.listModels(ctx)
			require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var response schemas.BifrostListModelsResponse
			require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
			require.False(t, slices.ContainsFunc(response.Data, func(model schemas.Model) bool { return model.ID == "elevenlabs/scribe_v2" }))
			ctx = scribeTranscriptionContext(t, "elevenlabs/scribe_v2", vk.Value.GetValue())
			handler.transcription(ctx)
			require.GreaterOrEqual(t, ctx.Response.StatusCode(), 400, string(ctx.Response.Body()))
			require.Contains(t, string(ctx.Response.Body()), "no keys found")
			require.Equal(t, int32(0), calls.Load(), "the inaccessible Scribe key must never be used")
		})
	}
}

// Another key's cached aliases and catalog records must not enter provider inventory.
func TestElevenlabsScribeDiscoveryDoesNotCopyOtherKeyAliases(t *testing.T) {
	key := scribeProviderKey()
	key.Aliases = nil
	other := scribeProviderKey()
	other.ID = "other-key"
	alias := "scribe_v2-2024-08-06"
	other.Aliases = schemas.KeyAliases{alias: {ModelID: "scribe_v2"}}
	vk := scribeVirtualKey("key-scoped-discovery", schemas.WhiteList{"*"}, nil, false)
	vk.ProviderConfigs[0].AllowAllKeys = false
	vk.ProviderConfigs[0].Keys = []configtables.TableKey{{KeyID: key.ID}}
	handler, catalog, _ := newElevenlabsScribeHandler(t, []schemas.Key{key, other}, []configtables.TableVirtualKey{vk})
	catalog.UpsertLive(schemas.Elevenlabs, other.ID, true, []string{alias})
	require.NotNil(t, catalog.GetModelInfo(schemas.Elevenlabs, alias), "metadata lookup resolves model families too")
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
	ctx.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
	handler.listModels(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var response schemas.BifrostListModelsResponse
	require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
	ids := make([]string, 0, len(response.Data))
	for _, model := range response.Data {
		ids = append(ids, model.ID)
	}
	require.ElementsMatch(t, []string{"elevenlabs/eleven_turbo_v2_5"}, ids)
}

func TestElevenlabsScribeDiscoveryPreservesAliasOverride(t *testing.T) {
	for _, tc := range []struct{ alias, target string }{{"scribe_v1", "scribe_v2"}, {"scribe_v2", "scribe_v1"}} {
		t.Run(tc.alias, func(t *testing.T) {
			key := scribeProviderKey()
			key.Aliases = schemas.KeyAliases{tc.alias: {ModelID: tc.target}}
			vk := scribeVirtualKey("alias-override", schemas.WhiteList{tc.alias}, nil, false)
			handler, _, _ := newElevenlabsScribeHandler(t, []schemas.Key{key}, []configtables.TableVirtualKey{vk})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
			ctx.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
			handler.listModels(ctx)
			require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var response schemas.BifrostListModelsResponse
			require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
			require.Len(t, response.Data, 1)
			require.Equal(t, "elevenlabs/"+tc.alias, response.Data[0].ID)
			require.NotNil(t, response.Data[0].Alias)
			require.Equal(t, tc.target, *response.Data[0].Alias)
			ctx = scribeTranscriptionContext(t, "elevenlabs/"+tc.alias, vk.Value.GetValue())
			handler.transcription(ctx)
			require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		})
	}
}

func BenchmarkElevenlabsScribeDiscovery(b *testing.B) {
	vk := scribeVirtualKey("bench", schemas.WhiteList{"*"}, nil, true)
	handler, _, _ := newElevenlabsScribeHandler(b, []schemas.Key{scribeProviderKey()}, []configtables.TableVirtualKey{vk})
	ctx := schemas.NewBifrostContext(b.Context(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, vk.Value.GetValue())
	lib.SettleIdentity(ctx)
	req := &schemas.BifrostListModelsRequest{Provider: schemas.Elevenlabs}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, failure := handler.client.ListModelsRequest(ctx, req)
		if failure != nil {
			b.Fatal(failure.GetErrorString())
		}
	}
}

// BenchmarkListModelsAuthGuard runs GET /v1/models through the handler: an anonymous listing with
// auth off (the fan-out), an anonymous listing with auth on (refused by the guard) and a keyed
// listing with auth on (the guard's predicate, then the fan-out).
func BenchmarkListModelsAuthGuard(b *testing.B) {
	vk := scribeVirtualKey("bench", schemas.WhiteList{"*"}, nil, true)
	open, _, _ := newElevenlabsScribeHandlerWithClient(b, []schemas.Key{scribeProviderKey()}, []configtables.TableVirtualKey{vk}, &configstore.ClientConfig{}, bifrost.NewNoOpLogger())
	enforced, _, _ := newElevenlabsScribeHandlerWithClient(b, []schemas.Key{scribeProviderKey()}, []configtables.TableVirtualKey{vk}, &configstore.ClientConfig{EnforceAuthOnInference: true}, bifrost.NewNoOpLogger())
	for _, tc := range []struct {
		name    string
		handler *CompletionHandler
		vk      string
		status  int
	}{
		{name: "auth-off-anonymous", handler: open, status: fasthttp.StatusOK},
		{name: "auth-on-anonymous", handler: enforced, status: fasthttp.StatusUnauthorized},
		{name: "auth-on-keyed", handler: enforced, vk: vk.Value.GetValue(), status: fasthttp.StatusOK},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.SetRequestURI("/v1/models")
				if tc.vk != "" {
					ctx.Request.Header.Set("x-bf-vk", tc.vk)
				}
				tc.handler.listModels(ctx)
				if ctx.Response.StatusCode() != tc.status {
					b.Fatalf("status %d, want %d: %s", ctx.Response.StatusCode(), tc.status, ctx.Response.Body())
				}
			}
		})
	}
}

// The listing hands the narrowing to whoever can answer what the request may reach, so the
// providers it publishes are the ones that answer grants.
func TestApplyListModelsProviderFilterDelegatesToTheModelsManager(t *testing.T) {
	permit := grant.NewPermit(grant.PermitVirtualKey, "vk-test", "Test VK", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{
		{Provider: "openai", AllowedModels: []string{"gpt-4o"}},
		// A provider granted no model at all is still asked: the fan-out decides who can
		// serve the request, and the response is filtered per model afterwards.
		{Provider: "anthropic"},
	}))
	manager := &mockProviderManager{access: grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil)}
	h := &CompletionHandler{accessResolver: manager}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), time.Time{})

	h.applyListModelsProviderFilter(bifrostCtx)

	if manager.narrowCalls != 1 {
		t.Fatalf("narrow calls = %d, want 1", manager.narrowCalls)
	}
	got, ok := bifrostCtx.Value(schemas.BifrostContextKeyAvailableProviders).([]schemas.ModelProvider)
	if !ok {
		t.Fatalf("expected available providers to be published as []schemas.ModelProvider, got %#v",
			bifrostCtx.Value(schemas.BifrostContextKeyAvailableProviders))
	}
	want := []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic}
	if len(got) != len(want) {
		t.Fatalf("expected providers %#v, got %#v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected providers %#v, got %#v", want, got)
		}
	}
}

// Nothing resolved must leave the fan-out alone. Publishing an empty list here would mean "no
// provider may serve this", turning an unrestricted request into one that lists nothing.
func TestApplyListModelsProviderFilterLeavesFanOutAloneWhenNothingResolved(t *testing.T) {
	manager := &mockProviderManager{}
	h := &CompletionHandler{accessResolver: manager}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), time.Time{})

	h.applyListModelsProviderFilter(bifrostCtx)

	if manager.narrowCalls != 1 {
		t.Fatalf("narrow calls = %d, want 1", manager.narrowCalls)
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeyAvailableProviders); got != nil {
		t.Fatalf("expected nothing to be published, got %#v", got)
	}
}

// Narrowing is an optimization, not a permission check, so a handler wired without a models
// manager falls through instead of panicking on the request path.
func TestApplyListModelsProviderFilterWithoutModelsManager(t *testing.T) {
	h := &CompletionHandler{}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), time.Time{})

	h.applyListModelsProviderFilter(bifrostCtx)

	if got := bifrostCtx.Value(schemas.BifrostContextKeyAvailableProviders); got != nil {
		t.Fatalf("expected nothing to be published, got %#v", got)
	}
}

// OpenAI SDKs percent-encode the id ("openai%2Fgpt-4o-mini") and the router hands the
// catch-all over still encoded, so the target must be read after decoding it once.
func TestModelRetrieveTarget(t *testing.T) {
	for _, test := range []struct {
		name         string
		pathModel    string
		query        string
		wantProvider schemas.ModelProvider
		wantModel    string
		wantErr      string
	}{
		{name: "literal provider/model", pathModel: "openai/gpt-4o-mini", wantProvider: schemas.OpenAI, wantModel: "gpt-4o-mini"},
		{name: "encoded provider/model", pathModel: "openai%2Fgpt-4o-mini", wantProvider: schemas.OpenAI, wantModel: "gpt-4o-mini"},
		{name: "encoded namespaced id", pathModel: "groq%2Fopenai%2Fgpt-oss-120b", wantProvider: schemas.Groq, wantModel: "openai/gpt-oss-120b"},
		{name: "encoded id under ?provider=", pathModel: "openai%2Fgpt-oss-120b", query: "provider=groq", wantProvider: schemas.Groq, wantModel: "openai/gpt-oss-120b"},
		{name: "bare model without a provider", pathModel: "gpt-4o-mini", wantErr: "provider is required"},
		{name: "no model", pathModel: "%2F", wantErr: "model is required"},
		{name: "malformed encoding", pathModel: "openai%2", wantErr: "invalid model encoding"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/v1/models/x?" + test.query)
			ctx.SetUserValue("model", test.pathModel)

			provider, model, err := modelRetrieveTarget(ctx)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if provider != test.wantProvider || model != test.wantModel {
				t.Errorf("got (%q, %q), want (%q, %q)", provider, model, test.wantProvider, test.wantModel)
			}
		})
	}
}

// Provider pagination runs before governance filters each page, so a page can come back empty
// while more pages remain. Listing must keep following NextPageToken past such pages.
func TestListAllModels_ContinuesAfterAuthorizationFilteredEmptyPages(t *testing.T) {
	// Pages 1, 2 and 4 hold only denied models; the two permitted models land on pages 3 and 5.
	models := make([]openai.OpenAIModel, 4*schemas.DefaultPageSize+1)
	for i := range models {
		models[i] = openai.OpenAIModel{ID: fmt.Sprintf("model-%04d", i), Object: "model", OwnedBy: "test"}
	}
	allowedModels := schemas.WhiteList{
		models[2*schemas.DefaultPageSize].ID,
		models[4*schemas.DefaultPageSize].ID,
	}
	body, err := providerUtils.MarshalSorted(openai.OpenAIListModelsResponse{Object: "list", Data: models})
	require.NoError(t, err)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer upstream.Close()

	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	config := libtest.FileOnlyGovernance(t, &lib.Config{}, nil, nil,
		&configstore.GovernanceConfig{VirtualKeys: []configtables.TableVirtualKey{{
			ID: "pagination-vk", Name: "pagination-vk", Value: *schemas.NewSecretVar("sk-bf-pagination"), IsActive: new(true),
			ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{
				Provider: "openai", AllowedModels: allowedModels, AllowAllKeys: true,
			}},
		}}})
	plugin, err := governance.Init(t.Context(), nil, logger, nil, config.LiveStore, nil, nil)
	require.NoError(t, err)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account: inferenceSetupAccount{url: upstream.URL}, Logger: logger, LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	require.NoError(t, err)
	defer client.Shutdown()

	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-pagination")
	lib.SettleIdentity(ctx)
	response, bifrostErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	require.NotNil(t, response)

	ids := make([]string, 0, len(response.Data))
	for _, model := range response.Data {
		ids = append(ids, model.ID)
	}
	require.Equal(t, []string{"openai/" + allowedModels[0], "openai/" + allowedModels[1]}, ids,
		"every permitted model must survive pagination without leaking denied models")
}

// TestTagDecisionModels pins which /v1/models rows carry the decisions output
// modality: a model its provider serves on the decisions endpoint and on nothing
// else, by the strict rule lib.Config.ServesOnlyDecisions documents. A model that also serves chat
// and a row that already reports the modality are left as they are, and the
// architecture a row arrived with is never written through.
func TestTagDecisionModels(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if (provider == schemas.Cloudflare && model == "clef-retired") || (provider == "my-gemini" && model == "gemini-decision-retired") {
			return &schemas.ModelCapabilities{SupportsDecisions: schemas.Ptr(false)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	decisionsAllowed := &schemas.AllowedRequests{ListModels: true, Decision: true}
	config := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Typesafe: {}, schemas.Gemini: {}, schemas.OpenAI: {}, schemas.OpenRouter: {}, schemas.Cloudflare: {}, schemas.VLLM: {}, schemas.Fireworks: {},
		"my-gemini": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Gemini, AllowedRequests: decisionsAllowed}},
		"my-openai": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, AllowedRequests: decisionsAllowed}},
	}, nil)
	// Spare capacity, so an append written through would land in this backing array.
	shared := &schemas.Architecture{OutputModalities: append(make([]string, 0, 4), "text")}
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "typesafe/jev-1.13"},
		{ID: "gemini/gemini-decision-1", Architecture: shared},
		{ID: "gemini/gemini-3-flash", Architecture: shared},
		{ID: "openai/gpt-6-luna"},
		{ID: "openrouter/openai/gpt-6-luna-decisions", Architecture: &schemas.Architecture{OutputModalities: []string{"decisions"}}},
		{ID: "cloudflare/clef-flash"},
		{ID: "cloudflare/clef-retired"},
		{ID: "vllm/qwen3-8b"},
		{ID: "fireworks/accounts/fireworks/models/rune"},
		{ID: "fireworks/accounts/fireworks/models/glm-5p3-flash"},
		{ID: "my-gemini/gemini-decision-1"},
		{ID: "my-gemini/gemini-3-flash"},
		{ID: "my-gemini/gemini-decision-retired"},
		{ID: "my-openai/gpt-4o"},
	}}

	tagDecisionModels(config, resp)

	want := map[string][]string{
		"typesafe/jev-1.13":                                 {"decisions"},
		"gemini/gemini-decision-1":                          {"text", "decisions"},
		"gemini/gemini-3-flash":                             {"text"},
		"openai/gpt-6-luna":                                 nil,
		"openrouter/openai/gpt-6-luna-decisions":            {"decisions"},
		"cloudflare/clef-flash":                             {"decisions"},
		"cloudflare/clef-retired":                           nil,
		"vllm/qwen3-8b":                                     nil,
		"fireworks/accounts/fireworks/models/rune":          {"decisions"},
		"fireworks/accounts/fireworks/models/glm-5p3-flash": nil,
		"my-gemini/gemini-decision-1":                       {"decisions"},
		"my-gemini/gemini-3-flash":                          nil,
		"my-gemini/gemini-decision-retired":                 nil,
		"my-openai/gpt-4o":                                  nil,
	}
	for _, row := range resp.Data {
		var got []string
		if row.Architecture != nil {
			got = row.Architecture.OutputModalities
		}
		require.Equal(t, want[row.ID], got, row.ID)
	}
	require.Equal(t, []string{"text"}, shared.OutputModalities)
	require.Equal(t, "", shared.OutputModalities[:2][1], "the shared slice's backing array was written through")
	require.Same(t, shared, resp.Data[2].Architecture, "an untagged row keeps the architecture it arrived with")
}

// TestTagDecisionModelsChecksEveryKeysAlias pins that a key alias is tagged by
// what each key that may serve it sends, not by the one target the catalog's
// alias index keeps: two keys mapping "judge" to a decision model and to a chat
// model leave it untagged in either key order, since key selection may route a
// request through the chat key. An alias every serving key maps to a decision
// model is tagged, and a key that blacklists the alias does not count.
func TestTagDecisionModelsChecksEveryKeysAlias(t *testing.T) {
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities { return nil })
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	decisionKey := schemas.Key{ID: "decision-key", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{
		"judge":         {ModelID: "gemini-decision-1"},
		"shared-judge":  {ModelID: "gemini-decision-1"},
		"blocked-judge": {ModelID: "gemini-decision-1"},
	}}
	chatKey := schemas.Key{ID: "chat-key", Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"blocked-judge"}, Aliases: schemas.KeyAliases{
		"judge":         {ModelID: "gemini-3-flash"},
		"shared-judge":  {ModelID: "gemini-decision-2"},
		"blocked-judge": {ModelID: "gemini-3-flash"},
	}}
	for name, keys := range map[string][]schemas.Key{
		"decision key first": {decisionKey, chatKey},
		"chat key first":     {chatKey, decisionKey},
	} {
		t.Run(name, func(t *testing.T) {
			config := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Gemini: {}}, nil)
			catalog := catalogForTest(t, nil)
			catalog.SetKeyConfigForProvider(schemas.Gemini, keys)
			config.ModelCatalog = catalog
			resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
				{ID: "gemini/judge"}, {ID: "gemini/shared-judge"}, {ID: "gemini/blocked-judge"}, {ID: "gemini/gemini-decision-1"},
			}}

			tagDecisionModels(config, resp)

			want := map[string][]string{
				"gemini/judge":             nil,
				"gemini/shared-judge":      {"decisions"},
				"gemini/blocked-judge":     {"decisions"},
				"gemini/gemini-decision-1": {"decisions"},
			}
			for _, row := range resp.Data {
				var got []string
				if row.Architecture != nil {
					got = row.Architecture.OutputModalities
				}
				require.Equal(t, want[row.ID], got, row.ID)
			}
		})
	}
}

// TestTagDecisionModelsAzureAliasFollowsModelName pins that an Azure alias named as a
// Microsoft decision model is tagged by its alias name only when its target is an
// opaque deployment: a ModelName in the gpt-6-luna family sends it to the OpenAI
// decisions route, whose models also serve chat, so it stays untagged.
func TestTagDecisionModelsAzureAliasFollowsModelName(t *testing.T) {
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities { return nil })
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	config := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Azure: {}}, nil)
	catalog := catalogForTest(t, nil)
	catalog.SetKeyConfigForProvider(schemas.Azure, []schemas.Key{{ID: "azure-key", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{
		"Microsoft-Decision-1": {ModelID: "luna-deployment", ModelName: schemas.Ptr("gpt-6-luna")},
		"Microsoft-Decision-2": {ModelID: "opaque-deployment"},
	}}})
	config.ModelCatalog = catalog
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "azure/Microsoft-Decision-1"}, {ID: "azure/Microsoft-Decision-2"},
	}}

	tagDecisionModels(config, resp)

	want := map[string][]string{
		"azure/Microsoft-Decision-1": nil,
		"azure/Microsoft-Decision-2": {"decisions"},
	}
	for _, row := range resp.Data {
		var got []string
		if row.Architecture != nil {
			got = row.Architecture.OutputModalities
		}
		require.Equal(t, want[row.ID], got, row.ID)
	}
}

// BenchmarkTagDecisionModels measures the tagging pass GET /v1/models runs after
// catalog enrichment, over a listing of ordinary chat rows (rejected by name
// without a datasheet lookup), decision candidates (one capability lookup each),
// and key aliases (resolved through each serving key).
func BenchmarkTagDecisionModels(b *testing.B) {
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities { return nil })
	b.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	config := libtest.Config(b, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Gemini: {}, schemas.OpenAI: {}, schemas.Typesafe: {}}, nil)
	catalog := catalogForTest(b, nil)
	catalog.SetKeyConfigForProvider(schemas.Gemini, []schemas.Key{
		{ID: "key-a", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"judge": {ModelID: "gemini-decision-1"}}},
		{ID: "key-b", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"judge": {ModelID: "gemini-decision-1"}}},
	})
	config.ModelCatalog = catalog

	for _, bench := range []struct {
		name string
		ids  []string
	}{
		{name: "chat rows", ids: []string{"openai/gpt-4o", "openai/gpt-4o-mini", "gemini/gemini-3-flash", "gemini/gemini-3-pro"}},
		{name: "decision candidates", ids: []string{"typesafe/jev-1.13", "gemini/gemini-decision-1", "openai/gpt-6-luna", "gemini/judge"}},
	} {
		rows := make([]schemas.Model, 0, 100)
		for len(rows) < 100 {
			for _, id := range bench.ids {
				rows = append(rows, schemas.Model{ID: id})
			}
		}
		resp := &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, len(rows))}
		b.Run(bench.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				copy(resp.Data, rows)
				tagDecisionModels(config, resp)
			}
		})
	}
}

// TestModelRetrieveTagsDecisionModels pins that GET /v1/models/{model} marks a
// decision-only model as the listing does, and leaves a chat model unmarked.
func TestModelRetrieveTagsDecisionModels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"name":"models/%s","displayName":"x"}`, strings.TrimPrefix(r.URL.Path, "/models/"))
	}))
	t.Cleanup(upstream.Close)
	log := bifrost.NewNoOpLogger()
	SetLogger(log)
	config := libtest.FileOnly(t, &lib.Config{}, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Gemini: {
			NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true},
			ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
		},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Gemini: {{ID: "gemini-key", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("gemini-provider-key"), Weight: 1}},
	})
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: lib.NewBaseAccount(config), Logger: log})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	handler, err := NewInferenceHandler(nil, client, config)
	require.NoError(t, err)

	for model, want := range map[string][]string{
		"gemini-decision-1": {"decisions"},
		"gemini-3-flash":    nil,
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/v1/models/gemini/" + model)
		ctx.SetUserValue("model", "gemini/"+model)
		handler.modelRetrieve(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var response schemas.BifrostModelRetrieveResponse
		require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
		require.Equal(t, "gemini/"+model, response.ID)
		var got []string
		if response.Architecture != nil {
			got = response.Architecture.OutputModalities
		}
		require.Equal(t, want, got, model)
	}
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// datasheetForTest returns a datasheet over a new live store closed when the test ends.
var datasheetForTest = datasheettest.New

// TestResponsesRetrieveForwardsLastEventID pins that GET /v1/responses/{id}?stream=true resumes a
// Gemini Interactions stream at the caller's last_event_id rather than replaying it from the start.
func TestResponsesRetrieveForwardsLastEventID(t *testing.T) {
	query := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case query <- r.URL.RawQuery:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"v1_r\",\"status\":\"completed\",\"model\":\"gemini-3.8-flash\"}}\n\n")
	}))
	defer upstream.Close()
	log := bifrost.NewNoOpLogger()
	SetLogger(log)
	config := libtest.FileOnlyGovernance(t, &lib.Config{},
		map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Gemini: {
				NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL + "/v1beta", AllowPrivateNetwork: true},
				ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
			},
		},
		map[schemas.ModelProvider][]schemas.Key{
			schemas.Gemini: {{ID: "gemini-key", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("k"), Weight: 1}},
		},
		nil,
	)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: lib.NewBaseAccount(config), Logger: log})
	require.NoError(t, err)
	defer client.Shutdown()
	h, err := NewInferenceHandler(nil, client, config)
	require.NoError(t, err)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/v1/responses/v1_r?provider=gemini&stream=true&last_event_id=evt_1")
	ctx.SetUserValue("response_id", "v1_r")
	h.responsesRetrieve(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())
	_, _ = io.ReadAll(ctx.Response.BodyStream())
	select {
	case got := <-query:
		require.Contains(t, got, "last_event_id=evt_1")
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream was never called")
	}
}
