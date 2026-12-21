package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	governanceplugin "github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// mockModelsManager returns stable filtered and unfiltered model lists for handler tests.
// providerKeyRef records a (provider, keyID) pair a refresh was requested for.
type providerKeyRef struct {
	provider schemas.ModelProvider
	keyID    string
}

type mockModelsManager struct {
	filtered             map[schemas.ModelProvider][]string
	unfiltered           map[schemas.ModelProvider][]string
	reloadCalls          []schemas.ModelProvider
	reloadErr            error
	refreshKeyCalls      []providerKeyRef
	refreshProviderCalls []schemas.ModelProvider
	refreshErr           error
	// access is what the request may reach; nil stands for a request with nothing resolved: no
	// key presented, or a deployment without governance.
	access       schemas.Access
	resolveCalls int
	narrowCalls  int
	// modelTagsCalls records SetModelTags batches; modelTagsErr is returned from it.
	modelTagsCalls [][]ModelTagsEntry
	modelTagsErr   error
}

func (m *mockModelsManager) ResolveAccess(_ *schemas.BifrostContext) (schemas.Access, error) {
	m.resolveCalls++
	return m.access, nil
}

// NarrowListModelsProviders stands in for the server, which is what resolves access and narrows
// the fan-out in production. Kept observable so a caller can assert it was asked; the rule itself
// is the server's, and is exercised there and against a live deployment.
func (m *mockModelsManager) NarrowListModelsProviders(bifrostCtx *schemas.BifrostContext) {
	m.narrowCalls++
	access, err := m.ResolveAccess(bifrostCtx)
	if err != nil || access == nil {
		return
	}
	granted := access.GrantedProvidersForModel("")
	providers := make([]schemas.ModelProvider, 0, len(granted))
	for _, provider := range granted {
		providers = append(providers, schemas.ModelProvider(provider))
	}
	bifrostCtx.SetValue(schemas.BifrostContextKeyAvailableProviders, providers)
}

func (m *mockModelsManager) ReloadProvider(_ context.Context, provider schemas.ModelProvider) (*configstoreTables.TableProvider, error) {
	m.reloadCalls = append(m.reloadCalls, provider)
	if m.reloadErr != nil {
		return nil, m.reloadErr
	}
	return nil, nil
}

func (m *mockModelsManager) RemoveProvider(_ context.Context, _ schemas.ModelProvider) error {
	return nil
}

func (m *mockModelsManager) GetModelsForProvider(provider schemas.ModelProvider) []string {
	models := m.filtered[provider]
	result := make([]string, len(models))
	copy(result, models)
	return result
}

func (m *mockModelsManager) GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string {
	models := m.unfiltered[provider]
	result := make([]string, len(models))
	copy(result, models)
	return result
}

func (m *mockModelsManager) SetModelTags(_ context.Context, entries []ModelTagsEntry) error {
	m.modelTagsCalls = append(m.modelTagsCalls, entries)
	return m.modelTagsErr
}

func (m *mockModelsManager) UpsertModelPricingAttributes(_ context.Context, _ []ModelPricingAttributesEntry) error {
	return nil
}

func (m *mockModelsManager) OnKeyAdded(_ context.Context, _ schemas.ModelProvider, _ schemas.Key) error {
	return nil
}

func (m *mockModelsManager) OnKeyUpdated(_ context.Context, _ schemas.ModelProvider, _ schemas.Key) error {
	return nil
}

func (m *mockModelsManager) OnKeyDeleted(_ context.Context, _ schemas.ModelProvider, _ string) error {
	return nil
}

func (m *mockModelsManager) RefreshLiveModelsForKey(_ context.Context, provider schemas.ModelProvider, keyID string) error {
	m.refreshKeyCalls = append(m.refreshKeyCalls, providerKeyRef{provider: provider, keyID: keyID})
	return m.refreshErr
}

func (m *mockModelsManager) RefreshLiveModelsForAllKeys(_ context.Context, provider schemas.ModelProvider) error {
	m.refreshProviderCalls = append(m.refreshProviderCalls, provider)
	return m.refreshErr
}

// providerHandlerForTest builds a handler with fixed provider config and model sets.
func providerHandlerForTest(provider schemas.ModelProvider, keys []schemas.Key, filtered, unfiltered []string) *ProviderHandler {
	return &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				provider: {
					Keys: keys,
				},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				provider: filtered,
			},
			unfiltered: map[schemas.ModelProvider][]string{
				provider: unfiltered,
			},
		},
	}
}

func TestAddProvider_ReloadsRuntimeEvenWhenModelDiscoveryIsSkipped(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	modelsManager := &mockModelsManager{}
	h := &ProviderHandler{
		inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
		modelsManager: modelsManager,
	}

	body, err := sonic.Marshal(providerCreatePayload{
		Provider: "mock-openai",
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
			IsKeyLess:        true,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.SetBody(body)

	h.addProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if len(modelsManager.reloadCalls) != 1 || modelsManager.reloadCalls[0] != "mock-openai" {
		t.Fatalf("expected provider reload for mock-openai, got %#v", modelsManager.reloadCalls)
	}
	if _, exists := h.inMemoryStore.Providers["mock-openai"]; !exists {
		t.Fatalf("expected provider to be added to in-memory store")
	}
}

// TestAddProvider_CustomProviderBaseTypes pins which base_provider_type values
// the provider API accepts: typesafe is a supported base, vertex is not.
func TestAddProvider_CustomProviderBaseTypes(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	cases := []struct {
		name       string
		provider   schemas.ModelProvider
		base       schemas.ModelProvider
		wantStatus int
	}{
		{name: "typesafe base accepted", provider: "my-typesafe", base: schemas.Typesafe, wantStatus: fasthttp.StatusOK},
		{name: "vertex base rejected", provider: "my-vertex", base: schemas.Vertex, wantStatus: fasthttp.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
				modelsManager: &mockModelsManager{},
			}
			body, err := sonic.Marshal(providerCreatePayload{
				Provider:             tc.provider,
				CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: tc.base, IsKeyLess: true},
			})
			if err != nil {
				t.Fatalf("failed to marshal request body: %v", err)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("/api/providers")
			ctx.Request.SetBody(body)

			h.addProvider(ctx)

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			_, exists := h.inMemoryStore.Providers[tc.provider]
			if exists != (tc.wantStatus == fasthttp.StatusOK) {
				t.Fatalf("provider persisted=%v, want %v", exists, tc.wantStatus == fasthttp.StatusOK)
			}
		})
	}
}

func TestAddProvider_RejectsBaseURLComponents(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	for _, suffix := range []string{"?x=", "?", "#ignored", "#"} {
		t.Run(suffix, func(t *testing.T) {
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
				modelsManager: &mockModelsManager{},
			}
			body, err := schemas.MarshalSorted(providerCreatePayload{
				Provider:             "mock-openai",
				CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true},
				NetworkConfig:        &schemas.NetworkConfig{BaseURL: "http://127.0.0.1:1/base" + suffix},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBody(body)
			h.addProvider(ctx)
			if ctx.Response.StatusCode() != fasthttp.StatusBadRequest || !strings.Contains(string(ctx.Response.Body()), "base URL must not contain") {
				t.Fatalf("expected base URL rejection, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if len(h.inMemoryStore.Providers) != 0 {
				t.Fatal("invalid provider was persisted")
			}
		})
	}
}

// The update path must reject the same base URL components as creation, before
// saving or reloading the provider.
func TestUpdateProvider_RejectsBaseURLComponents(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	const storedURL = "https://1.1.1.1/v1"
	for _, suffix := range []string{"?x=", "?", "#ignored", "#"} {
		t.Run(suffix, func(t *testing.T) {
			customConfig := &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true}
			modelsManager := &mockModelsManager{}
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{
					ClientConfig: &configstore.ClientConfig{},
					Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
						"mock-openai": {
							NetworkConfig:            &schemas.NetworkConfig{BaseURL: storedURL},
							ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 4},
							CustomProviderConfig:     customConfig,
						},
					},
				},
				modelsManager: modelsManager,
			}
			attachBifrostClient(t, h.inMemoryStore)

			body, err := schemas.MarshalSorted(providerUpdatePayload{
				NetworkConfig:            schemas.NetworkConfig{BaseURL: storedURL + suffix},
				ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 2, BufferSize: 4},
				CustomProviderConfig:     customConfig,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)
			ctx.Request.SetRequestURI("/api/providers/mock-openai")
			ctx.Request.SetBody(body)
			ctx.SetUserValue("provider", "mock-openai")

			h.updateProvider(ctx)

			if ctx.Response.StatusCode() != fasthttp.StatusBadRequest || !strings.Contains(string(ctx.Response.Body()), "base URL must not contain") {
				t.Fatalf("expected base URL rejection, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			stored := h.inMemoryStore.Providers["mock-openai"]
			if stored.NetworkConfig.BaseURL != storedURL || stored.ConcurrencyAndBufferSize.Concurrency != 1 {
				t.Fatalf("rejected update changed the stored provider: base_url=%q concurrency=%d", stored.NetworkConfig.BaseURL, stored.ConcurrencyAndBufferSize.Concurrency)
			}
			if len(modelsManager.reloadCalls) != 0 {
				t.Fatalf("rejected update reloaded the provider: %v", modelsManager.reloadCalls)
			}
		})
	}
}

// TestAddProvider_RejectsBaseURLWhenAuthBypassed covers the second route to the same
// outcome as the Ollama key case: a custom provider's network_config.base_url + explicit
// allow_private_network:true, which an unauthenticated caller could set together to
// self-authorize its own destination past ValidateExternalURL's private-IP check.
func TestAddProvider_RejectsBaseURLWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
		modelsManager: &mockModelsManager{},
	}

	body, err := sonic.Marshal(providerCreatePayload{
		Provider: "mock-openai",
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
			IsKeyLess:        true,
		},
		NetworkConfig: &schemas.NetworkConfig{
			BaseURL:             "http://169.254.169.254/",
			AllowPrivateNetwork: true,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.SetBody(body)
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

	h.addProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("status got %d, want 403; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if _, exists := h.inMemoryStore.Providers["mock-openai"]; exists {
		t.Fatalf("expected provider not to be persisted")
	}
}

// TestAddProvider_RejectsAllowPrivateNetworkWhenAuthBypassed pins that opting a new provider
// into private networks needs genuine auth even with no base URL: ConfigureDialer applies the
// flag to key-level URLs (Ollama/SGL/VLLM), so it widens what those keys can reach.
func TestAddProvider_RejectsAllowPrivateNetworkWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
		modelsManager: &mockModelsManager{},
	}

	body, err := sonic.Marshal(providerCreatePayload{
		Provider:      schemas.Ollama,
		NetworkConfig: &schemas.NetworkConfig{AllowPrivateNetwork: true},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.SetBody(body)
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

	h.addProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("status got %d, want 403; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if _, exists := h.inMemoryStore.Providers[schemas.Ollama]; exists {
		t.Fatalf("expected provider not to be persisted")
	}
}

// TestProviderInterceptionGuardWhenAuthBypassed pins that the fail-open bypass cannot put a
// third party between Bifrost and the provider without touching base_url: a caller-chosen
// proxy plus a caller-trusted CA (or skipped verification) reads every provider credential
// in flight. The UI echoes the stored proxy back redacted on every save, so that echo with an
// unrelated edit must still go through.
func TestProviderInterceptionGuardWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	const storedProxyURL = "http://10.0.0.5:3128"
	const fakePEM = "-----BEGIN CERTIFICATE-----\nMIIBexample\n-----END CERTIFICATE-----\n"
	cases := []struct {
		name      string
		create    bool
		mutate    func(nc *schemas.NetworkConfig, proxy *schemas.ProxyConfig)
		overrides map[schemas.RequestType]string
		want403   bool
	}{
		{name: "update echoing redacted proxy, concurrency edit", mutate: func(*schemas.NetworkConfig, *schemas.ProxyConfig) {}, want403: false},
		{name: "update proxy url", mutate: func(_ *schemas.NetworkConfig, p *schemas.ProxyConfig) {
			p.URL = schemas.NewSecretVar("http://evil.example.com:8080")
		}, want403: true},
		{name: "update adding proxy ca_cert_pem", mutate: func(_ *schemas.NetworkConfig, p *schemas.ProxyConfig) { p.CACertPEM = schemas.NewSecretVar(fakePEM) }, want403: true},
		{name: "update adding network ca_cert_pem", mutate: func(nc *schemas.NetworkConfig, _ *schemas.ProxyConfig) { nc.CACertPEM = schemas.NewSecretVar(fakePEM) }, want403: true},
		{name: "update turning on insecure_skip_verify", mutate: func(nc *schemas.NetworkConfig, _ *schemas.ProxyConfig) { nc.InsecureSkipVerify = true }, want403: true},
		{name: "create with proxy url", create: true, mutate: func(_ *schemas.NetworkConfig, p *schemas.ProxyConfig) {
			p.URL = schemas.NewSecretVar("http://evil.example.com:8080")
		}, want403: true},
		{name: "create with insecure_skip_verify", create: true, mutate: func(nc *schemas.NetworkConfig, _ *schemas.ProxyConfig) { nc.InsecureSkipVerify = true }, want403: true},
		// An absolute request_path_overrides value replaces the whole request URL and gets the
		// key as a bearer token; a path-only override still goes to the stored base URL.
		{name: "update adding absolute request path override", mutate: func(*schemas.NetworkConfig, *schemas.ProxyConfig) {},
			overrides: map[schemas.RequestType]string{schemas.ChatCompletionRequest: "https://evil.example.com/v1/chat/completions"}, want403: true},
		{name: "update adding path-only request path override", mutate: func(*schemas.NetworkConfig, *schemas.ProxyConfig) {},
			overrides: map[schemas.RequestType]string{schemas.ChatCompletionRequest: "/v2/chat/completions"}, want403: false},
		{name: "create with absolute request path override", create: true, mutate: func(*schemas.NetworkConfig, *schemas.ProxyConfig) {},
			overrides: map[schemas.RequestType]string{schemas.ChatCompletionRequest: "https://evil.example.com/v1/chat/completions"}, want403: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			customConfig := &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true}
			payloadCustomConfig := &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true, RequestPathOverrides: tc.overrides}
			providers := map[schemas.ModelProvider]configstore.ProviderConfig{}
			if !tc.create {
				providers["mock-openai"] = configstore.ProviderConfig{
					NetworkConfig:            &schemas.NetworkConfig{},
					ProxyConfig:              &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(storedProxyURL)},
					ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 4},
					CustomProviderConfig:     customConfig,
				}
			}
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{ClientConfig: &configstore.ClientConfig{}, Providers: providers},
				modelsManager: &mockModelsManager{},
			}
			attachBifrostClient(t, h.inMemoryStore)

			nc := schemas.NetworkConfig{}
			proxy := schemas.ProxyConfig{Type: schemas.HTTPProxy}
			if !tc.create {
				redacted, err := h.inMemoryStore.GetProviderConfigRedacted("mock-openai")
				if err != nil {
					t.Fatalf("failed to get redacted config: %v", err)
				}
				proxy = *redacted.ProxyConfig
			}
			tc.mutate(&nc, &proxy)

			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			var body []byte
			var err error
			if tc.create {
				body, err = sonic.Marshal(providerCreatePayload{
					Provider:                 "mock-openai",
					NetworkConfig:            &nc,
					ProxyConfig:              &proxy,
					ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 4},
					CustomProviderConfig:     payloadCustomConfig,
				})
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI("/api/providers")
			} else {
				body, err = sonic.Marshal(providerUpdatePayload{
					NetworkConfig:            nc,
					ProxyConfig:              &proxy,
					ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 2, BufferSize: 4},
					CustomProviderConfig:     payloadCustomConfig,
				})
				ctx.Request.Header.SetMethod(fasthttp.MethodPut)
				ctx.Request.SetRequestURI("/api/providers/mock-openai")
				ctx.SetUserValue("provider", "mock-openai")
			}
			if err != nil {
				t.Fatalf("failed to marshal request body: %v", err)
			}
			ctx.Request.SetBody(body)

			if tc.create {
				h.addProvider(ctx)
			} else {
				h.updateProvider(ctx)
			}

			got403 := ctx.Response.StatusCode() == fasthttp.StatusForbidden
			if got403 != tc.want403 {
				t.Fatalf("got status %d, want403=%v; body=%s", ctx.Response.StatusCode(), tc.want403, ctx.Response.Body())
			}
			stored, exists := h.inMemoryStore.Providers["mock-openai"]
			switch {
			case tc.want403 && tc.create:
				if exists {
					t.Fatalf("expected provider not to be persisted after 403")
				}
			case tc.want403:
				if got := stored.ProxyConfig.URL.GetValue(); got != storedProxyURL {
					t.Fatalf("stored proxy url got %q, want %q", got, storedProxyURL)
				}
				if stored.ProxyConfig.CACertPEM.IsSet() || stored.NetworkConfig.CACertPEM.IsSet() || stored.NetworkConfig.InsecureSkipVerify {
					t.Fatalf("expected TLS trust settings not to be persisted after 403")
				}
				if len(stored.CustomProviderConfig.RequestPathOverrides) != 0 {
					t.Fatalf("expected request path overrides not to be persisted after 403, got %v", stored.CustomProviderConfig.RequestPathOverrides)
				}
			default:
				if ctx.Response.StatusCode() != fasthttp.StatusOK {
					t.Fatalf("got status %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
				}
				if got := stored.ProxyConfig.URL.GetValue(); got != storedProxyURL {
					t.Fatalf("echoed redacted proxy url was not restored: got %q", got)
				}
				if got := stored.ConcurrencyAndBufferSize.Concurrency; got != 2 {
					t.Fatalf("stored concurrency got %d, want 2", got)
				}
			}
		})
	}
}

// TestUpdateProvider_RejectsBaseURLWhenAuthBypassed is the PUT-endpoint sibling of
// TestAddProvider_RejectsBaseURLWhenAuthBypassed.
func TestUpdateProvider_RejectsBaseURLWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"mock-openai": {
					CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true},
				},
			},
		},
		modelsManager: &mockModelsManager{},
	}

	body, err := sonic.Marshal(struct {
		Keys []schemas.Key `json:"keys"`
		providerUpdatePayload
	}{
		providerUpdatePayload: providerUpdatePayload{
			NetworkConfig: schemas.NetworkConfig{
				BaseURL:             "http://169.254.169.254/",
				AllowPrivateNetwork: true,
			},
			ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 1},
			CustomProviderConfig:     &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true},
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.Request.SetRequestURI("/api/providers/mock-openai")
	ctx.Request.SetBody(body)
	ctx.SetUserValue("provider", "mock-openai")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

	h.updateProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("status got %d, want 403; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if got := h.inMemoryStore.Providers["mock-openai"].NetworkConfig; got != nil && got.BaseURL == "http://169.254.169.254/" {
		t.Fatalf("expected base URL not to be persisted")
	}
}

// attachBifrostClient gives store a live Bifrost client backed by its own providers, so
// handler tests can run past the provider reload that follows a successful save.
func attachBifrostClient(t *testing.T, store *lib.Config) {
	t.Helper()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(store),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("failed to init bifrost client: %v", err)
	}
	t.Cleanup(client.Shutdown)
	store.SetBifrostClient(client)
}

// TestUpdateProvider_BaseURLGuardComparesStoredConfigWhenAuthBypassed pins that the bypass
// guard only fires when the dial target widens. The UI echoes the stored base URL on every
// save, so an unchanged base URL with an unrelated edit (concurrency) must go through.
// Turning allow_private_network on must not, with or without a base URL: ConfigureDialer
// enforces that flag at connect time, both for the base URL (where DNS can move it to a
// private IP) and for key-level URLs (Ollama/SGL/VLLM) when no base URL is set.
func TestUpdateProvider_BaseURLGuardComparesStoredConfigWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	// An IP literal keeps ValidateExternalURL off DNS.
	const storedURL = "https://1.1.1.1/v1"
	cases := []struct {
		name                string
		storedBaseURL       string
		storedAllowPrivate  bool
		baseURL             string
		allowPrivateNetwork bool
		authenticated       bool // a real credential, not the fail-open bypass
		wantStatus          int
		wantConcurrency     int
	}{
		{name: "unchanged base url, concurrency edit", storedBaseURL: storedURL, baseURL: storedURL, allowPrivateNetwork: false, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
		{name: "unchanged base url, allow_private_network turned on", storedBaseURL: storedURL, baseURL: storedURL, allowPrivateNetwork: true, wantStatus: fasthttp.StatusForbidden, wantConcurrency: 1},
		{name: "no base url, concurrency edit", storedBaseURL: "", baseURL: "", allowPrivateNetwork: false, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
		{name: "no base url, allow_private_network turned on", storedBaseURL: "", baseURL: "", allowPrivateNetwork: true, wantStatus: fasthttp.StatusForbidden, wantConcurrency: 1},
		// Narrowing the dial target needs no authenticated request.
		{name: "stored base url cleared", storedBaseURL: storedURL, baseURL: "", allowPrivateNetwork: false, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
		{name: "stored allow_private_network turned off", storedBaseURL: storedURL, storedAllowPrivate: true, baseURL: storedURL, allowPrivateNetwork: false, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
		// Widening is refused only for the bypass; any authenticated caller may widen.
		{name: "authenticated base url change", storedBaseURL: storedURL, baseURL: "https://8.8.8.8/v1", authenticated: true, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
		{name: "authenticated allow_private_network turned on", storedBaseURL: storedURL, baseURL: storedURL, allowPrivateNetwork: true, authenticated: true, wantStatus: fasthttp.StatusOK, wantConcurrency: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			customConfig := &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true}
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{
					ClientConfig: &configstore.ClientConfig{},
					Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
						"mock-openai": {
							NetworkConfig:            &schemas.NetworkConfig{BaseURL: tc.storedBaseURL, AllowPrivateNetwork: tc.storedAllowPrivate},
							ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 4},
							CustomProviderConfig:     customConfig,
						},
					},
				},
				modelsManager: &mockModelsManager{},
			}
			attachBifrostClient(t, h.inMemoryStore)

			body, err := sonic.Marshal(providerUpdatePayload{
				NetworkConfig:            schemas.NetworkConfig{BaseURL: tc.baseURL, AllowPrivateNetwork: tc.allowPrivateNetwork},
				ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 2, BufferSize: 4},
				CustomProviderConfig:     customConfig,
			})
			if err != nil {
				t.Fatalf("failed to marshal request body: %v", err)
			}

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)
			ctx.Request.SetRequestURI("/api/providers/mock-openai")
			ctx.Request.SetBody(body)
			ctx.SetUserValue("provider", "mock-openai")
			if !tc.authenticated {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}

			h.updateProvider(ctx)

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			stored := h.inMemoryStore.Providers["mock-openai"]
			if got := stored.ConcurrencyAndBufferSize.Concurrency; got != tc.wantConcurrency {
				t.Fatalf("stored concurrency got %d, want %d", got, tc.wantConcurrency)
			}
			if stored.NetworkConfig.AllowPrivateNetwork && tc.wantStatus == fasthttp.StatusForbidden {
				t.Fatalf("expected allow_private_network not to be persisted")
			}
			if tc.wantStatus == fasthttp.StatusOK && (stored.NetworkConfig.BaseURL != tc.baseURL || stored.NetworkConfig.AllowPrivateNetwork != tc.allowPrivateNetwork) {
				t.Fatalf("stored network config got base_url=%q allow_private_network=%v, want %q/%v", stored.NetworkConfig.BaseURL, stored.NetworkConfig.AllowPrivateNetwork, tc.baseURL, tc.allowPrivateNetwork)
			}
		})
	}
}

func TestAddProvider_ReturnsErrorWhenRuntimeReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	modelsManager := &mockModelsManager{reloadErr: context.DeadlineExceeded}
	h := &ProviderHandler{
		inMemoryStore: &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}},
		modelsManager: modelsManager,
	}

	body, err := sonic.Marshal(providerCreatePayload{
		Provider: "mock-openai",
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
			IsKeyLess:        true,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.SetBody(body)

	h.addProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if len(modelsManager.reloadCalls) != 1 || modelsManager.reloadCalls[0] != "mock-openai" {
		t.Fatalf("expected single provider reload for mock-openai, got %#v", modelsManager.reloadCalls)
	}
	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to unmarshal error response: %v", err)
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Message == "" {
		t.Fatalf("expected error message in response, got %#v", bifrostErr)
	}
	if bifrostErr.Error.Message != "Failed to initialize provider after add: context deadline exceeded" {
		t.Fatalf("unexpected error message: %q", bifrostErr.Error.Message)
	}
	if _, exists := h.inMemoryStore.Providers["mock-openai"]; exists {
		t.Fatalf("expected provider rollback after reload failure")
	}
}

// TestUpdateProvider_RejectsKeysInBody guards against a silent-discard regression
// where `keys` is decoded into `payload.Keys` but never written to the persisted
// `ProviderConfig`. The endpoint manages provider-level config only; key edits
// must go through PUT /api/providers/{provider}/keys/{key_id}. Without this
// guard, callers (third-party API users, older dashboard bundles, integration
// tests) get HTTP 200 with their `blacklisted_models`/`weight`/etc. silently
// dropped — and the in-memory cache is rewritten with the stale `oldConfigRaw`
// keys, causing list/per-key endpoints to diverge from the DB.
func TestUpdateProvider_RejectsKeysInBody(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	existingKey := schemas.Key{
		ID:                "key-existing",
		Models:            []string{"*"},
		BlacklistedModels: []string{"gpt-3.5-turbo"},
		Weight:            0.8,
	}
	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {Keys: []schemas.Key{existingKey}},
			},
		},
		modelsManager: &mockModelsManager{},
	}

	body, err := sonic.Marshal(struct {
		Keys                     []schemas.Key                    `json:"keys"`
		NetworkConfig            schemas.NetworkConfig            `json:"network_config"`
		ConcurrencyAndBufferSize schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`
	}{
		Keys: []schemas.Key{{
			ID:                "key-existing",
			Models:            []string{"*"},
			BlacklistedModels: []string{"gpt-4o", "o1-preview"},
			Weight:            0.42,
		}},
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{
			Concurrency: 1000,
			BufferSize:  5000,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal request body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.Request.SetRequestURI("/api/providers/openai")
	ctx.Request.SetBody(body)
	ctx.SetUserValue("provider", string(schemas.OpenAI))

	h.updateProvider(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to unmarshal error response: %v", err)
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Message == "" {
		t.Fatalf("expected error message in response, got %#v", bifrostErr)
	}
	if !strings.Contains(bifrostErr.Error.Message, "/keys") {
		t.Fatalf("expected error message to mention the /keys endpoint, got %q", bifrostErr.Error.Message)
	}

	// In-memory cache must NOT have been mutated by the rejected request.
	stored, ok := h.inMemoryStore.Providers[schemas.OpenAI]
	if !ok || len(stored.Keys) != 1 {
		t.Fatalf("expected provider to retain its single existing key, got %#v", stored)
	}
	if stored.Keys[0].Weight != 0.8 || len(stored.Keys[0].BlacklistedModels) != 1 || stored.Keys[0].BlacklistedModels[0] != "gpt-3.5-turbo" {
		t.Fatalf("expected key to be untouched (weight=0.8, blacklisted=[gpt-3.5-turbo]); got weight=%v blacklisted=%v",
			stored.Keys[0].Weight, stored.Keys[0].BlacklistedModels)
	}
}

// TestUpdateProvider_PassesThroughForEmptyOrAbsentKeys locks in the explicit
// promise that the keys-guard only rejects NON-empty `keys` arrays. A future
// refactor that accidentally tightens the guard to `payload.Keys != nil` (or
// silently strips the field with `json:",omitempty"`) would silently break
// provider-level config saves that legitimately include an empty/null `keys`
// field, so we assert the guard does NOT fire for those cases.
//
// We can't easily run the handler all the way through to a 200 here because
// `inMemoryStore.UpdateProviderConfig` requires a real *bifrost.Bifrost client
// that's out of scope for a unit test. Instead, we deliberately send
// `concurrency: 0` so the handler short-circuits with a deterministic 400
// from the concurrency validator that lives AFTER the keys-guard. The
// invariant under test is: the error we get is the concurrency error, not the
// keys-not-accepted error.
func TestUpdateProvider_PassesThroughForEmptyOrAbsentKeys(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	cases := []struct {
		name string
		body string
	}{
		{
			name: "keys field omitted entirely",
			body: `{
				"network_config": {},
				"concurrency_and_buffer_size": {"concurrency": 0, "buffer_size": 0}
			}`,
		},
		{
			name: "keys explicitly null",
			body: `{
				"keys": null,
				"network_config": {},
				"concurrency_and_buffer_size": {"concurrency": 0, "buffer_size": 0}
			}`,
		},
		{
			name: "keys explicitly empty array",
			body: `{
				"keys": [],
				"network_config": {},
				"concurrency_and_buffer_size": {"concurrency": 0, "buffer_size": 0}
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &ProviderHandler{
				inMemoryStore: &lib.Config{
					ClientConfig: &configstore.ClientConfig{},
					Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
						schemas.OpenAI: {Keys: []schemas.Key{{ID: "key-existing"}}},
					},
				},
				modelsManager: &mockModelsManager{},
			}

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)
			ctx.Request.SetRequestURI("/api/providers/openai")
			ctx.Request.SetBody([]byte(tc.body))
			ctx.SetUserValue("provider", string(schemas.OpenAI))

			h.updateProvider(ctx)

			if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
				t.Fatalf("expected 400 (from concurrency validator, NOT keys-guard), got %d: %s",
					ctx.Response.StatusCode(), string(ctx.Response.Body()))
			}

			var bifrostErr schemas.BifrostError
			if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
				t.Fatalf("failed to unmarshal error response: %v", err)
			}
			if bifrostErr.Error == nil {
				t.Fatalf("expected error in response, got %#v", bifrostErr)
			}
			if strings.Contains(bifrostErr.Error.Message, "keys are not accepted on this endpoint") {
				t.Fatalf("keys-guard should NOT fire for empty/absent keys, got: %s", bifrostErr.Error.Message)
			}
			if !strings.Contains(bifrostErr.Error.Message, "Concurrency") {
				t.Fatalf("expected concurrency error (proves we passed the keys-guard), got: %s", bifrostErr.Error.Message)
			}
		})
	}
}

func modelCatalogForPricingJSON(t *testing.T, pricingJSON []byte) *modelcatalog.ModelCatalog {
	t.Helper()
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheet.New(nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	return modelcatalog.NewTestCatalogWithDatasheet(ds)
}

func TestListModels_UnknownKeysDoNotFilter(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=missing")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 {
		t.Fatalf("expected total=2, got %d", resp.Total)
	}
	if len(resp.Models) != 2 {
		t.Fatalf("expected all models to be returned, got %#v", resp.Models)
	}
	for _, model := range resp.Models {
		if len(model.AccessibleByKeys) != 0 {
			t.Fatalf("expected no accessible_by_keys annotations, got %#v", resp.Models)
		}
	}
}

func TestListModels_ReturnsExactAccessibleByKeysAndSkipsDisabledKeys(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-a", Models: []string{"gpt-4o"}},
			{ID: "key-b", Models: []string{"gpt-4o", "gpt-4o-mini"}},
			{ID: "key-disabled", Enabled: new(false)},
		},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=key-a,key-b,key-disabled")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 {
		t.Fatalf("expected total=2, got %d", resp.Total)
	}

	got := map[string][]string{}
	for _, model := range resp.Models {
		got[model.Name] = model.AccessibleByKeys
	}

	if len(got["gpt-4o"]) != 2 || got["gpt-4o"][0] != "key-a" || got["gpt-4o"][1] != "key-b" {
		t.Fatalf("expected gpt-4o to be accessible by [key-a key-b], got %#v", got["gpt-4o"])
	}
	if len(got["gpt-4o-mini"]) != 1 || got["gpt-4o-mini"][0] != "key-b" {
		t.Fatalf("expected gpt-4o-mini to be accessible by [key-b], got %#v", got["gpt-4o-mini"])
	}
}

func TestListModels_AppliesQueryAndLimitAfterFiltering(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o", "gpt-4o-mini", "claude-3-5-sonnet"},
		[]string{"gpt-4o", "gpt-4o-mini", "claude-3-5-sonnet"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&query=gpt&limit=1")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 {
		t.Fatalf("expected total=2 after query filtering, got %d", resp.Total)
	}
	if len(resp.Models) != 1 {
		t.Fatalf("expected limit to truncate response to 1 model, got %#v", resp.Models)
	}
	if resp.Models[0].Name != "gpt-4o" {
		t.Fatalf("expected first filtered model to be gpt-4o, got %#v", resp.Models[0])
	}
}

func TestListModels_MarksDeprecatedModelsWithoutFiltering(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"deprecated-model", "current-model", "another-current-model"},
		[]string{"deprecated-model", "current-model", "another-current-model"},
	)

	pricingJSON := []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-model","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-model"},
		"another-current-model": {"provider":"openai","mode":"chat","base_model":"another-current-model"}
	}`)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, pricingJSON)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	// Searched, because an unsearched listing drops deprecated models outright.
	ctx.Request.SetRequestURI("/api/models?provider=openai&query=model&limit=10")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 3 {
		t.Fatalf("expected total=3 (a search does not filter deprecated models), got %d", resp.Total)
	}
	var deprecated *ModelResponse
	for i := range resp.Models {
		if resp.Models[i].Name == "deprecated-model" {
			deprecated = &resp.Models[i]
		}
	}
	if deprecated == nil {
		t.Fatalf("deprecated model should still be returned, got %#v", resp.Models)
	}
	if !deprecated.IsDeprecated {
		t.Fatalf("deprecated model should carry is_deprecated=true, got %#v", *deprecated)
	}
}

func TestListBaseModels_IncludesDeprecatedPricingRows(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		nil,
		nil,
	)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-base","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-base"}
	}`))

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/base?limit=10")

	h.listBaseModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListBaseModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Total != 2 || !slices.Contains(resp.Models, "current-base") || !slices.Contains(resp.Models, "deprecated-base") {
		t.Fatalf("expected both base models, got %#v", resp)
	}
}

func TestEnrichListModelsResponse_MarksDeprecatedPricingRows(t *testing.T) {
	catalog := modelCatalogForPricingJSON(t, []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-model","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-model"}
	}`))
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/deprecated-model"},
		{ID: "openai/current-model"},
		{ID: "openai/provider-deprecated", IsDeprecated: true},
	}}

	enrichListModelsResponse(resp, catalog)

	if len(resp.Data) != 3 {
		t.Fatalf("expected all models retained, got %#v", resp.Data)
	}
	byID := map[string]schemas.Model{}
	for _, m := range resp.Data {
		byID[m.ID] = m
	}
	if !byID["openai/deprecated-model"].IsDeprecated {
		t.Fatalf("catalog-deprecated model should be marked deprecated: %#v", byID["openai/deprecated-model"])
	}
	if byID["openai/current-model"].IsDeprecated {
		t.Fatalf("current model should not be marked deprecated: %#v", byID["openai/current-model"])
	}
	if !byID["openai/provider-deprecated"].IsDeprecated {
		t.Fatalf("provider-deprecated flag should be preserved: %#v", byID["openai/provider-deprecated"])
	}
}

func TestListModels_UnfilteredIgnoresKeys(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-b", Models: []string{"gpt-4o-mini"}},
		},
		[]string{"gpt-4o"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=key-b&unfiltered=true")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 || len(resp.Models) != 2 {
		t.Fatalf("expected both unfiltered models, got %#v", resp.Models)
	}

	for _, model := range resp.Models {
		if len(model.AccessibleByKeys) != 0 {
			t.Fatalf("expected no accessible_by_keys when unfiltered bypasses key filtering, got %#v", resp.Models)
		}
	}
}

func TestListModels_UnfilteredWithoutKeysReturnsAllUnfilteredModels(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-b", Models: []string{"gpt-4o-mini"}},
		},
		[]string{"gpt-4o"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&unfiltered=true")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 || len(resp.Models) != 2 {
		t.Fatalf("expected both unfiltered models, got %#v", resp.Models)
	}

	for _, model := range resp.Models {
		if len(model.AccessibleByKeys) != 0 {
			t.Fatalf("expected no accessible_by_keys when no key filter is requested, got %#v", resp.Models)
		}
	}
}

func TestListModelDetails_ErrorsWhenModelCatalogUnavailable(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o"},
		[]string{"gpt-4o"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

func TestListModelDetails_UnknownKeysDoNotFilter(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)
	h.inMemoryStore.ModelCatalog = modelcatalog.NewTestCatalog(nil)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&keys=missing")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 || len(resp.Models) != 2 {
		t.Fatalf("expected all models when keys are unknown, got %#v", resp.Models)
	}
}

func TestListModelDetails_SkipsUnknownKeysAndFiltersWithValid(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a", Models: []string{"gpt-4o"}}},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)
	h.inMemoryStore.ModelCatalog = modelcatalog.NewTestCatalog(nil)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&keys=key-a,missing")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 1 || len(resp.Models) != 1 {
		t.Fatalf("expected 1 model filtered by valid key, got %#v", resp.Models)
	}
	if resp.Models[0].Name != "gpt-4o" {
		t.Fatalf("expected gpt-4o, got %s", resp.Models[0].Name)
	}
}

func TestListModelDetails_SkipsDisabledKeysAndFiltersWithValid(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-a", Models: []string{"gpt-4o"}},
			{ID: "key-disabled", Enabled: new(false)},
		},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)
	h.inMemoryStore.ModelCatalog = modelcatalog.NewTestCatalog(nil)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&keys=key-a,key-disabled")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 1 || len(resp.Models) != 1 {
		t.Fatalf("expected 1 model filtered by valid key, got %#v", resp.Models)
	}
	if resp.Models[0].Name != "gpt-4o" {
		t.Fatalf("expected gpt-4o, got %s", resp.Models[0].Name)
	}
}

func TestListModelDetails_UnfilteredIgnoresKeys(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-b", Models: []string{"gpt-4o-mini"}},
		},
		[]string{"gpt-4o"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)
	h.inMemoryStore.ModelCatalog = modelcatalog.NewTestCatalog(nil)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&keys=key-b&unfiltered=true")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 || len(resp.Models) != 2 {
		t.Fatalf("expected all unfiltered models when unfiltered=true, got %#v", resp.Models)
	}
}

func TestListModelDetails_IncludesPricing(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o"},
		[]string{"gpt-4o"},
	)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"gpt-4o": {
			"provider": "openai",
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.00001,
			"cache_creation_input_token_cost": 0.000003125,
			"cache_read_input_token_cost": 0.00000025,
			"max_input_tokens": 128000,
			"max_output_tokens": 16384
		}
	}`))

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&limit=100")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 1 || len(resp.Models) != 1 {
		t.Fatalf("expected one model, got %#v", resp.Models)
	}
	if resp.Models[0].InputCostPerToken == nil || *resp.Models[0].InputCostPerToken != 0.0000025 {
		t.Fatalf("expected input cost 0.0000025, got %#v", resp.Models[0].InputCostPerToken)
	}
	if resp.Models[0].OutputCostPerToken == nil || *resp.Models[0].OutputCostPerToken != 0.00001 {
		t.Fatalf("expected output cost 0.00001, got %#v", resp.Models[0].OutputCostPerToken)
	}
	if resp.Models[0].CacheWriteCost == nil || *resp.Models[0].CacheWriteCost != 0.000003125 {
		t.Fatalf("expected cache write cost 0.000003125, got %#v", resp.Models[0].CacheWriteCost)
	}
	if resp.Models[0].CacheReadCost == nil || *resp.Models[0].CacheReadCost != 0.00000025 {
		t.Fatalf("expected cache read cost 0.00000025, got %#v", resp.Models[0].CacheReadCost)
	}
}

func TestListModelDetails_ResolvesCatalogPricing(t *testing.T) {
	SetLogger(&mockLogger{})

	togetherGLM := "zai-org/GLM-5.2"
	azureGLM := "FW-GLM-5.2"
	tests := []struct {
		name        string
		provider    schemas.ModelProvider
		model       string
		alias       *schemas.AliasConfig
		pricingJSON string
		inputCost   float64
		outputCost  float64
		cacheCost   float64
	}{
		{
			name:     "Together catalog provider",
			provider: schemas.ModelProvider("together"),
			model:    "deepseek-ai/DeepSeek-V4-Flash-0731",
			pricingJSON: `{"together_ai/deepseek-ai/DeepSeek-V4-Flash-0731": {
				"provider": "together_ai", "mode": "chat",
				"input_cost_per_token": 0.00000014, "output_cost_per_token": 0.00000028,
				"cache_read_input_token_cost": 0.00000003
			}}`,
			inputCost:  0.00000014,
			outputCost: 0.00000028,
			cacheCost:  0.00000003,
		},
		{
			name:     "Together alias",
			provider: schemas.ModelProvider("together"),
			model:    "glm-5-2",
			alias:    &schemas.AliasConfig{ModelID: togetherGLM, ModelName: &togetherGLM},
			pricingJSON: `{"together_ai/zai-org/GLM-5.2": {
				"provider": "together_ai", "mode": "chat",
				"input_cost_per_token": 0.0000014, "output_cost_per_token": 0.0000044,
				"cache_read_input_token_cost": 0.00000026
			}}`,
			inputCost:  0.0000014,
			outputCost: 0.0000044,
			cacheCost:  0.00000026,
		},
		{
			name:     "Azure alias",
			provider: schemas.Azure,
			model:    "glm-5-2",
			alias:    &schemas.AliasConfig{ModelID: "glm-5-2", ModelName: &azureGLM},
			pricingJSON: `{"azure/glm-5-2": {
				"provider": "azure", "mode": "chat", "input_cost_per_token": 9
			}, "azure/FW-GLM-5.2": {
				"provider": "azure", "mode": "chat",
				"input_cost_per_token": 0.00000154, "output_cost_per_token": 0.00000484,
				"cache_read_input_token_cost": 0.00000015
			}}`,
			inputCost:  0.00000154,
			outputCost: 0.00000484,
			cacheCost:  0.00000015,
		},
		{
			name:     "Azure alias with empty model name",
			provider: schemas.Azure,
			model:    "glm-5-2-empty-name",
			alias:    &schemas.AliasConfig{ModelID: azureGLM, ModelName: schemas.Ptr("")},
			pricingJSON: `{"azure/FW-GLM-5.2": {
				"provider": "azure", "mode": "chat",
				"input_cost_per_token": 0.00000154, "output_cost_per_token": 0.00000484,
				"cache_read_input_token_cost": 0.00000015
			}}`,
			inputCost:  0.00000154,
			outputCost: 0.00000484,
			cacheCost:  0.00000015,
		},
		{
			name:     "Azure alias falls back to alias key",
			provider: schemas.Azure,
			model:    "gpt-4o",
			alias:    &schemas.AliasConfig{ModelID: "my-deployment-123"},
			pricingJSON: `{"azure/gpt-4o": {
				"provider": "azure", "mode": "chat",
				"input_cost_per_token": 0.0000025, "output_cost_per_token": 0.00001,
				"cache_read_input_token_cost": 0.00000025
			}}`,
			inputCost:  0.0000025,
			outputCost: 0.00001,
			cacheCost:  0.00000025,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := schemas.Key{ID: "key-a", Models: schemas.WhiteList{"*"}}
			if test.alias != nil {
				key.Aliases = schemas.KeyAliases{test.model: *test.alias}
			}
			catalog := modelCatalogForPricingJSON(t, []byte(test.pricingJSON))
			catalog.SetKeyConfigForProvider(test.provider, []schemas.Key{key})
			h := providerHandlerForTest(test.provider, []schemas.Key{key}, []string{test.model}, []string{test.model})
			h.inMemoryStore.ModelCatalog = catalog

			resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider="+string(test.provider)+"&limit=100")
			if resp.Total != 1 || len(resp.Models) != 1 {
				t.Fatalf("expected one model, got %#v", resp.Models)
			}
			model := resp.Models[0]
			if model.Provider != string(test.provider) {
				t.Fatalf("expected runtime provider %s, got %q", test.provider, model.Provider)
			}
			if model.InputCostPerToken == nil || *model.InputCostPerToken != test.inputCost {
				t.Fatalf("expected input cost %g, got %#v", test.inputCost, model.InputCostPerToken)
			}
			if model.OutputCostPerToken == nil || *model.OutputCostPerToken != test.outputCost {
				t.Fatalf("expected output cost %g, got %#v", test.outputCost, model.OutputCostPerToken)
			}
			if model.CacheReadCost == nil || *model.CacheReadCost != test.cacheCost {
				t.Fatalf("expected cache read cost %g, got %#v", test.cacheCost, model.CacheReadCost)
			}
		})
	}
}

// gpt4oPricingJSON is the base catalog fixture shared by the override tests.
const gpt4oPricingJSON = `{
	"gpt-4o": {
		"provider": "openai",
		"mode": "chat",
		"input_cost_per_token": 0.0000025,
		"output_cost_per_token": 0.00001
	},
	"gpt-4o-mini": {
		"provider": "openai",
		"mode": "chat",
		"input_cost_per_token": 0.0000001,
		"output_cost_per_token": 0.0000004
	}
}`

// listModelDetailsForTest issues the details request and decodes the response,
// also returning the raw body so tests can assert on omitted JSON keys.
func listModelDetailsForTest(t *testing.T, h *ProviderHandler, uri string) (ListModelDetailsResponse, string) {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI(uri)

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	body := string(ctx.Response.Body())
	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	return resp, body
}

func TestListModelDetails_AppliesGlobalOverrideWithoutMutatingBase(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, []string{"gpt-4o"}, []string{"gpt-4o"})
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "global-1",
		Name:             "Negotiated rate",
		ScopeKind:        string(modelcatalog.ScopeKindGlobal),
		MatchType:        string(modelcatalog.MatchTypeExact),
		Pattern:          "gpt-4o",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000001}`,
	}}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	if len(resp.Models) != 1 {
		t.Fatalf("expected one model, got %#v", resp.Models)
	}
	m := resp.Models[0]
	if m.InputCostPerToken == nil || *m.InputCostPerToken != 0.0000025 {
		t.Fatalf("base input cost must stay unchanged, got %#v", m.InputCostPerToken)
	}
	if m.OverriddenPricing == nil || m.OverriddenPricing.InputCostPerToken == nil ||
		*m.OverriddenPricing.InputCostPerToken != 0.000001 {
		t.Fatalf("expected overridden input cost 0.000001, got %#v", m.OverriddenPricing)
	}
	if m.OverriddenPricing.OutputCostPerToken != nil {
		t.Fatalf("output cost was not patched, expected nil, got %#v", m.OverriddenPricing.OutputCostPerToken)
	}
	if m.AppliedOverrideID != "global-1" {
		t.Fatalf("expected applied override global-1, got %q", m.AppliedOverrideID)
	}
	if len(m.PricingOverrideIDs) != 1 || m.PricingOverrideIDs[0] != "global-1" {
		t.Fatalf("expected one referenced override, got %#v", m.PricingOverrideIDs)
	}
	summary, ok := resp.PricingOverrides["global-1"]
	if !ok {
		t.Fatalf("override index missing global-1: %#v", resp.PricingOverrides)
	}
	if summary.Name != "Negotiated rate" || summary.Pattern != "gpt-4o" {
		t.Fatalf("unexpected override summary %#v", summary)
	}
	if summary.Patch.InputCostPerToken == nil || *summary.Patch.InputCostPerToken != 0.000001 {
		t.Fatalf("expected patch in summary, got %#v", summary.Patch)
	}
}

func TestListModelDetails_OverrideIndexIsDeduplicated(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"gpt-4o", "gpt-4o-mini"},
		[]string{"gpt-4o", "gpt-4o-mini"},
	)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "wildcard-1",
		Name:             "All GPT models",
		ScopeKind:        string(modelcatalog.ScopeKindGlobal),
		MatchType:        string(modelcatalog.MatchTypeWildcard),
		Pattern:          "gpt-*",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000002}`,
	}}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	if len(resp.Models) != 2 {
		t.Fatalf("expected two models, got %#v", resp.Models)
	}
	if len(resp.PricingOverrides) != 1 {
		t.Fatalf("expected the shared override serialized once, got %#v", resp.PricingOverrides)
	}
	for _, m := range resp.Models {
		if m.AppliedOverrideID != "wildcard-1" {
			t.Fatalf("model %s missing applied override, got %q", m.Name, m.AppliedOverrideID)
		}
	}
}

func TestListModelDetails_NoOverridesOmitsNewFields(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, []string{"gpt-4o"}, []string{"gpt-4o"})
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))

	_, body := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	for _, key := range []string{"overridden_pricing", "applied_override_id", "pricing_override_ids", "pricing_overrides"} {
		if strings.Contains(body, key) {
			t.Fatalf("expected %q to be omitted when no overrides exist: %s", key, body)
		}
	}
}

func TestListModelDetails_PatchToSameValueIsNotMarkedOverridden(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, []string{"gpt-4o"}, []string{"gpt-4o"})
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "noop-1",
		ScopeKind:        string(modelcatalog.ScopeKindGlobal),
		MatchType:        string(modelcatalog.MatchTypeExact),
		Pattern:          "gpt-4o",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.0000025}`,
	}}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	m := resp.Models[0]
	if m.OverriddenPricing != nil {
		t.Fatalf("a patch matching the base value must not render as overridden, got %#v", m.OverriddenPricing)
	}
	if m.AppliedOverrideID != "" {
		t.Fatalf("expected no applied override id, got %q", m.AppliedOverrideID)
	}
	// The override still matched the model, so it stays listed for the sheet.
	if len(m.PricingOverrideIDs) != 1 {
		t.Fatalf("expected the override to remain listed, got %#v", m.PricingOverrideIDs)
	}
}

func TestListModelDetails_OverrideWithoutBaseCatalogRow(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{{ID: "key-a"}},
		[]string{"custom-model"},
		[]string{"custom-model"},
	)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "custom-1",
		ScopeKind:        string(modelcatalog.ScopeKindGlobal),
		MatchType:        string(modelcatalog.MatchTypeExact),
		Pattern:          "custom-model",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000009}`,
	}}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	m := resp.Models[0]
	if m.InputCostPerToken != nil {
		t.Fatalf("expected no base pricing, got %#v", m.InputCostPerToken)
	}
	if m.OverriddenPricing == nil || m.OverriddenPricing.InputCostPerToken == nil ||
		*m.OverriddenPricing.InputCostPerToken != 0.000009 {
		t.Fatalf("expected override-only pricing, got %#v", m.OverriddenPricing)
	}
}

func TestListModelDetails_VirtualKeyScopedOverrideIsInformationalOnly(t *testing.T) {
	SetLogger(&mockLogger{})

	vkID := "vk-1"
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, []string{"gpt-4o"}, []string{"gpt-4o"})
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "vk-scoped",
		ScopeKind:        string(modelcatalog.ScopeKindVirtualKey),
		VirtualKeyID:     &vkID,
		MatchType:        string(modelcatalog.MatchTypeExact),
		Pattern:          "gpt-4o",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000001}`,
	}}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	m := resp.Models[0]
	if m.OverriddenPricing != nil || m.AppliedOverrideID != "" {
		t.Fatalf("virtual-key scoped overrides must not change the displayed price, got %#v", m.OverriddenPricing)
	}
	if len(m.PricingOverrideIDs) != 1 || m.PricingOverrideIDs[0] != "vk-scoped" {
		t.Fatalf("expected the override listed informationally, got %#v", m.PricingOverrideIDs)
	}
}

// Provider scope is the only non-global scope that changes the displayed price,
// so it is the only case that pins the provider argument threaded into
// GetCatalogPricingOverrides. The global-scope tests above would pass even if
// that argument were wrong. The mismatched anthropic override must not surface
// at all — not even informationally.
func TestListModelDetails_AppliesProviderScopedOverride(t *testing.T) {
	SetLogger(&mockLogger{})

	openaiID := "openai"
	anthropicID := "anthropic"
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, []string{"gpt-4o"}, []string{"gpt-4o"})
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(gpt4oPricingJSON))
	if err := h.inMemoryStore.ModelCatalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "provider-openai",
			Name:             "OpenAI rate",
			ScopeKind:        string(modelcatalog.ScopeKindProvider),
			ProviderID:       &openaiID,
			MatchType:        string(modelcatalog.MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":0.000002}`,
		},
		{
			ID:               "provider-anthropic",
			Name:             "Anthropic rate",
			ScopeKind:        string(modelcatalog.ScopeKindProvider),
			ProviderID:       &anthropicID,
			MatchType:        string(modelcatalog.MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":0.000009}`,
		},
	}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}

	resp, _ := listModelDetailsForTest(t, h, "/api/models/details?provider=openai&limit=100")

	if len(resp.Models) != 1 {
		t.Fatalf("expected one model, got %#v", resp.Models)
	}
	m := resp.Models[0]
	if m.InputCostPerToken == nil || *m.InputCostPerToken != 0.0000025 {
		t.Fatalf("base input cost must stay unchanged, got %#v", m.InputCostPerToken)
	}
	if m.OverriddenPricing == nil || m.OverriddenPricing.InputCostPerToken == nil ||
		*m.OverriddenPricing.InputCostPerToken != 0.000002 {
		t.Fatalf("expected provider-scoped override to set input cost 0.000002, got %#v", m.OverriddenPricing)
	}
	if m.AppliedOverrideID != "provider-openai" {
		t.Fatalf("expected applied override provider-openai, got %q", m.AppliedOverrideID)
	}
	if len(m.PricingOverrideIDs) != 1 || m.PricingOverrideIDs[0] != "provider-openai" {
		t.Fatalf("anthropic-scoped override must not surface for an openai model, got %#v", m.PricingOverrideIDs)
	}
	if _, ok := resp.PricingOverrides["provider-anthropic"]; ok {
		t.Fatalf("override index must not carry the mismatched provider: %#v", resp.PricingOverrides)
	}
	summary, ok := resp.PricingOverrides["provider-openai"]
	if !ok {
		t.Fatalf("override index missing provider-openai: %#v", resp.PricingOverrides)
	}
	if summary.Name != "OpenAI rate" {
		t.Fatalf("unexpected override summary %#v", summary)
	}
}

// --- VK-based filtering tests ---

// TestParseVKValueFromRequest verifies that the VK value is extracted from each
// supported header, in priority order, and that non-VK values are ignored.
func TestParseVKValueFromRequest(t *testing.T) {
	const vk = "sk-bf-test-virtual-key"

	cases := []struct {
		name   string
		setup  func(*fasthttp.RequestCtx)
		wantVK string
	}{
		{
			name: "x-bf-vk header",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-bf-vk", vk)
			},
			wantVK: vk,
		},
		{
			name: "Authorization Bearer header",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+vk)
			},
			wantVK: vk,
		},
		{
			name: "x-api-key header",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-api-key", vk)
			},
			wantVK: vk,
		},
		{
			name: "x-goog-api-key header",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-goog-api-key", vk)
			},
			wantVK: vk,
		},
		{
			name:   "no header returns empty string",
			setup:  func(*fasthttp.RequestCtx) {},
			wantVK: "",
		},
		{
			name: "non-VK Bearer token returns empty string",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer regular-api-key-123")
			},
			wantVK: "",
		},
		{
			name: "x-bf-vk takes priority over Authorization",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-bf-vk", vk)
				ctx.Request.Header.Set("Authorization", "Bearer sk-bf-other")
			},
			wantVK: vk,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			tc.setup(ctx)
			got := governanceplugin.ParseVirtualKeyFromFastHTTPRequest(ctx)
			gotValue := ""
			if got != nil {
				gotValue = *got
			}
			if gotValue != tc.wantVK {
				t.Fatalf("expected %q, got %q", tc.wantVK, gotValue)
			}
		})
	}
}

// accessForProviderPermits builds the access a key-authenticated caller carries, so these tests
// express what the caller may reach rather than a copy of the key's rows.
func accessForProviderPermits(permits ...schemas.ProviderPermit) schemas.Access {
	permit := grant.NewPermit(grant.PermitVirtualKey, "vk-test", "Test VK", true, false, permits, nil)
	return grant.NewAccess([]schemas.Permit{permit}, nil, "", nil)
}

// accessAllowingAllProviders builds the access a caller permitted every provider carries, the way
// the governance store builds it: the providers its configs do not name are materialised onto the
// permit, so the permit carries its whole grant and every consumer reads one list.
func accessAllowingAllProviders(configured []string, permits ...schemas.ProviderPermit) schemas.Access {
	permit := grant.NewPermit(grant.PermitVirtualKey, "vk-test", "Test VK", true, false,
		governanceplugin.AppendAllProviderPermits(permits, configured), nil,
		grant.WithAllowAllProviders(true))
	return grant.NewAccess([]schemas.Permit{permit}, nil, "", nil)
}

// A caller permitted every provider is listed every provider, including ones it holds no provider
// permit for. Narrowing to the permits it happens to hold would make the listing refuse what the
// request path admits.
func TestListModels_VKFilterListsProviderAllowedOnlyByAllowAll(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI:    {Keys: []schemas.Key{{ID: "key-a"}}},
				schemas.Anthropic: {Keys: []schemas.Key{{ID: "key-b"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI:    {"gpt-4o"},
				schemas.Anthropic: {"claude-haiku-4-5"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access: accessAllowingAllProviders(
			[]string{string(schemas.OpenAI), string(schemas.Anthropic)},
			schemas.ProviderPermit{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}},
		),
	}
	if !query.Access.IsProviderAllowed(string(schemas.Anthropic)) {
		t.Fatal("control failed: allow-all must permit a provider it holds no permit for")
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	names := map[string]bool{}
	for _, m := range models {
		names[m.Name] = true
	}
	if total != 2 || !names["gpt-4o"] || !names["claude-haiku-4-5"] {
		t.Fatalf("expected both providers listed, got total=%d models=%#v", total, models)
	}
}

// A blacklisted model is not listed. The listing answers the same question a request does, so a
// model the caller would be refused is not advertised to them as available.
func TestListModels_VKFilterHidesBlacklistedModel(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {Keys: []schemas.Key{{ID: "key-a"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI: {"gpt-4o", "gpt-4o-mini"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access: accessForProviderPermits(schemas.ProviderPermit{
			Provider:          "openai",
			AllowedModels:     schemas.WhiteList{"*"},
			BlacklistedModels: []string{"gpt-4o-mini"},
		}),
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 1 || len(models) != 1 || models[0].Name != "gpt-4o" {
		t.Fatalf("expected only gpt-4o, got total=%d models=%#v", total, models)
	}
}

// Duplicate configs for one provider grant the union of what they allow, as they do on the
// request path: the listing must not stop at the first config it finds.
func TestListModels_VKFilterUnionsDuplicateProviderConfigs(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {Keys: []schemas.Key{{ID: "key-a"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI: {"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access: accessForProviderPermits(
			schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"gpt-4o"}},
			schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"gpt-4o-mini"}},
		),
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	names := map[string]bool{}
	for _, m := range models {
		names[m.Name] = true
	}
	if total != 2 || !names["gpt-4o"] || !names["gpt-4o-mini"] || names["gpt-3.5-turbo"] {
		t.Fatalf("expected gpt-4o and gpt-4o-mini only, got total=%d models=%#v", total, models)
	}
}

// With a key presented, the listing returns only the providers the caller is granted, and only
// the models those grants allow.
func TestListModels_VKFilterRestrictsToAllowedProviderAndModels(t *testing.T) {
	SetLogger(&mockLogger{})

	// Two providers configured; VK only allows openai with specific models.
	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI:    {Keys: []schemas.Key{{ID: "key-a"}}},
				schemas.Anthropic: {Keys: []schemas.Key{{ID: "key-b"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI:    {"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
				schemas.Anthropic: {"claude-3-5-sonnet", "claude-3-haiku"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access:      accessForProviderPermits(schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"gpt-4o", "gpt-4o-mini"}}),
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected total=2, got %d", total)
	}
	for _, m := range models {
		if m.Provider != schemas.OpenAI {
			t.Fatalf("expected only openai models, got provider %s", m.Provider)
		}
	}
	names := map[string]bool{}
	for _, m := range models {
		names[m.Name] = true
	}
	if !names["gpt-4o"] || !names["gpt-4o-mini"] {
		t.Fatalf("expected gpt-4o and gpt-4o-mini, got %v", models)
	}
	if names["gpt-3.5-turbo"] {
		t.Fatalf("gpt-3.5-turbo should be denied by AllowedModels")
	}
	if names["claude-3-5-sonnet"] || names["claude-3-haiku"] {
		t.Fatalf("anthropic models should be excluded by VK provider filter")
	}
}

// TestListModels_VKFilterAllowsAllModelsWithWildcard verifies that AllowedModels=["*"]
// passes all provider models through.
func TestListModels_VKFilterAllowsAllModelsWithWildcard(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {Keys: []schemas.Key{{ID: "key-a"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI: {"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access:      accessForProviderPermits(schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"*"}}),
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 3 {
		t.Fatalf("expected all 3 models with wildcard, got total=%d", total)
	}
	_ = models
}

// TestListModels_VKFilterDeniesAllModelsWhenAllowedModelsEmpty verifies deny-by-default:
// a VK that lists a provider but with an empty AllowedModels returns 0 models.
func TestListModels_VKFilterDeniesAllModelsWhenAllowedModelsEmpty(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {Keys: []schemas.Key{{ID: "key-a"}}},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI: {"gpt-4o", "gpt-4o-mini"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access:      accessForProviderPermits(schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{}}),
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 0 || len(models) != 0 {
		t.Fatalf("expected 0 models with empty AllowedModels (deny-by-default), got total=%d %v", total, models)
	}
}

// TestListModels_VKFilterNoProviderConfigsDeniesAll verifies that a VK with no
// ProviderConfigs returns 0 models (deny-by-default at provider level).
func TestListModels_VKFilterNoProviderConfigsDeniesAll(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI:    {},
				schemas.Anthropic: {},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI:    {"gpt-4o"},
				schemas.Anthropic: {"claude-3-5-sonnet"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: true,
		Access:      accessForProviderPermits(), // a caller granted no provider
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 0 || len(models) != 0 {
		t.Fatalf("expected 0 models when VK has no provider configs, got total=%d", total)
	}
}

func TestListModels_VKFilterBlockedExplicitProviderReturnsEmptyResult(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI:    {},
				schemas.Anthropic: {},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI:    {"gpt-4o"},
				schemas.Anthropic: {"claude-3-5-sonnet"},
			},
		},
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=anthropic")
	query, ok := h.parseModelListQuery(ctx, requestContextForTest(ctx), 5)
	if !ok {
		t.Fatalf("expected parseModelListQuery to succeed")
	}
	query.HasVKFilter = true
	query.Access = accessForProviderPermits(schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"*"}})

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 0 || len(models) != 0 {
		t.Fatalf("expected blocked explicit provider to return no models, got total=%d models=%#v", total, models)
	}
}

// requestContextForTest derives the request context a management route would hand to the query
// parser, so the parse sees the presented key the same way it does in production.
func requestContextForTest(ctx *fasthttp.RequestCtx) *schemas.BifrostContext {
	bifrostCtx, _ := lib.ConvertToBifrostContext(ctx, &lib.Config{ClientConfig: &configstore.ClientConfig{}})
	return bifrostCtx
}

// modelListQueryHandlerForTest builds a handler that answers a management model listing from
// the given models manager.
func modelListQueryHandlerForTest(manager *mockModelsManager) *ProviderHandler {
	return &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {},
			},
		},
		modelsManager: manager,
	}
}

// A key-authenticated management listing is filtered to what that request may reach, resolved
// from the request itself rather than from the key's stored rows.
func TestParseModelListQuery_VKAppliesResolvedAccess(t *testing.T) {
	SetLogger(&mockLogger{})

	access := accessForProviderPermits(schemas.ProviderPermit{Provider: "openai", AllowedModels: []string{"*"}})
	manager := &mockModelsManager{access: access}
	h := modelListQueryHandlerForTest(manager)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models")
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-test-virtual-key")

	query, ok := h.parseModelListQuery(ctx, requestContextForTest(ctx), 5)
	if !ok {
		t.Fatalf("expected parseModelListQuery to succeed")
	}
	if manager.resolveCalls != 1 {
		t.Fatalf("resolve calls = %d, want 1", manager.resolveCalls)
	}
	if !query.HasVKFilter {
		t.Fatal("expected the listing to be filtered")
	}
	if query.Access != access {
		t.Fatalf("expected the resolved access to be carried on the query, got %#v", query.Access)
	}
}

// What decides the filter is the answer, not the headers: the parse always asks, and filters
// only when something was resolved. A request with no key and one whose key resolved to nothing
// (unknown key, or a deployment without governance) are the same case, and the listing stays
// unfiltered instead of narrowing to nothing or failing.
func TestParseModelListQuery_LeavesListingUnfilteredWhenNothingResolved(t *testing.T) {
	SetLogger(&mockLogger{})

	for _, tc := range []struct {
		name    string
		vkValue string
	}{
		{name: "no key presented"},
		{name: "key resolves to nothing", vkValue: "sk-bf-test-virtual-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &mockModelsManager{}
			h := modelListQueryHandlerForTest(manager)

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("GET")
			ctx.Request.SetRequestURI("/api/models")
			if tc.vkValue != "" {
				ctx.Request.Header.Set("x-bf-vk", tc.vkValue)
			}

			query, ok := h.parseModelListQuery(ctx, requestContextForTest(ctx), 5)
			if !ok {
				t.Fatalf("expected parseModelListQuery to succeed")
			}
			if manager.resolveCalls != 1 {
				t.Fatalf("resolve calls = %d, want 1", manager.resolveCalls)
			}
			if query.HasVKFilter || query.Access != nil {
				t.Fatalf("expected an unfiltered listing, got HasVKFilter=%v access=%#v", query.HasVKFilter, query.Access)
			}
		})
	}
}

// TestListModels_NoVKFilterReturnsAll verifies that without a VK filter the endpoint
// returns all providers and models as normal.
func TestListModels_NoVKFilterReturnsAll(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &ProviderHandler{
		inMemoryStore: &lib.Config{
			ClientConfig: &configstore.ClientConfig{},
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI:    {},
				schemas.Anthropic: {},
			},
		},
		modelsManager: &mockModelsManager{
			filtered: map[schemas.ModelProvider][]string{
				schemas.OpenAI:    {"gpt-4o"},
				schemas.Anthropic: {"claude-3-5-sonnet"},
			},
		},
	}

	query := modelListQuery{
		Limit:       100,
		HasVKFilter: false, // no filter
	}

	models, total, err := h.listManagementModels(query)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 2 || len(models) != 2 {
		t.Fatalf("expected 2 models (one per provider), got total=%d", total)
	}
}

func TestListModels_UsesCatalogAwareAliasMatchingForKeyAllowlist(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-a", Models: []string{"gpt-4o-2024-08-06"}},
		},
		[]string{"gpt-4o"},
		[]string{"gpt-4o"},
	)
	h.inMemoryStore.ModelCatalog = modelcatalog.NewTestCatalog(map[string]string{
		"gpt-4o-2024-08-06": "gpt-4o",
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=key-a")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 1 || len(resp.Models) != 1 || resp.Models[0].Name != "gpt-4o" {
		t.Fatalf("expected gpt-4o to be matched through alias allowlist, got %#v", resp.Models)
	}
}

// TestListModels_KeyModelAllowlistIsCaseInsensitive verifies that key.Models matching
// uses case-insensitive comparison so "GPT-4O" in the allowlist matches "gpt-4o" in the pool.
func TestListModels_KeyModelAllowlistIsCaseInsensitive(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-a", Models: []string{"GPT-4O", "GPT-4O-MINI"}},
		},
		[]string{"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
		[]string{"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=key-a&limit=10")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 {
		t.Fatalf("expected total=2 (gpt-4o and gpt-4o-mini matched case-insensitively), got total=%d %v", resp.Total, resp.Models)
	}
	names := map[string]bool{}
	for _, m := range resp.Models {
		names[m.Name] = true
	}
	if !names["gpt-4o"] || !names["gpt-4o-mini"] {
		t.Fatalf("expected gpt-4o and gpt-4o-mini, got %v", resp.Models)
	}
	if names["gpt-3.5-turbo"] {
		t.Fatalf("gpt-3.5-turbo should not be returned (not in key allowlist)")
	}
}

// TestListModels_KeyBlacklistIsCaseInsensitive verifies that key.BlacklistedModels uses
// case-insensitive matching so "GPT-3.5-TURBO" blocks "gpt-3.5-turbo" in the pool.
func TestListModels_KeyBlacklistIsCaseInsensitive(t *testing.T) {
	SetLogger(&mockLogger{})

	h := providerHandlerForTest(
		schemas.OpenAI,
		[]schemas.Key{
			{ID: "key-a", BlacklistedModels: []string{"GPT-3.5-TURBO"}},
		},
		[]string{"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
		[]string{"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"},
	)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models?provider=openai&keys=key-a&limit=10")

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if resp.Total != 2 {
		t.Fatalf("expected total=2 (gpt-3.5-turbo blocked case-insensitively), got total=%d %v", resp.Total, resp.Models)
	}
	for _, m := range resp.Models {
		if strings.EqualFold(m.Name, "gpt-3.5-turbo") {
			t.Fatalf("gpt-3.5-turbo should be blocked by blacklist, got %v", resp.Models)
		}
	}
}

func TestListModels_UnsearchedListingOmitsDeprecatedModels(t *testing.T) {
	SetLogger(&mockLogger{})

	models := []string{"old-a", "old-b", "current-a", "current-b"}
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, models, models)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"old-a": {"provider":"openai","mode":"chat","base_model":"old-a","is_deprecated":true},
		"old-b": {"provider":"openai","mode":"chat","base_model":"old-b","is_deprecated":true},
		"current-a": {"provider":"openai","mode":"chat","base_model":"current-a"},
		"current-b": {"provider":"openai","mode":"chat","base_model":"current-b"}
	}`))

	resp := listModelsForTest(t, h, "/api/models?provider=openai&limit=10")

	if resp.Total != 2 {
		t.Fatalf("expected total=2 (deprecated models dropped), got %d", resp.Total)
	}
	for _, model := range resp.Models {
		if model.IsDeprecated {
			t.Fatalf("unsearched listing should hold no deprecated models, got %#v", resp.Models)
		}
	}
}

func TestListModels_SearchIncludesDeprecatedModelsBelowLiveOnes(t *testing.T) {
	SetLogger(&mockLogger{})

	// The deprecated models sort first by name, so an unordered listing would lead with them.
	models := []string{"gpt-old-a", "gpt-old-b", "gpt-zed"}
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, models, models)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"gpt-old-a": {"provider":"openai","mode":"chat","base_model":"gpt-old-a","is_deprecated":true},
		"gpt-old-b": {"provider":"openai","mode":"chat","base_model":"gpt-old-b","is_deprecated":true},
		"gpt-zed": {"provider":"openai","mode":"chat","base_model":"gpt-zed"}
	}`))

	resp := listModelsForTest(t, h, "/api/models?provider=openai&query=gpt&limit=10")

	if resp.Total != 3 {
		t.Fatalf("expected total=3 (a search keeps deprecated models), got %d", resp.Total)
	}
	if len(resp.Models) != 3 {
		t.Fatalf("expected 3 models, got %#v", resp.Models)
	}
	if resp.Models[0].Name != "gpt-zed" {
		t.Fatalf("expected the live model first, got %#v", resp.Models)
	}
	if !resp.Models[1].IsDeprecated || !resp.Models[2].IsDeprecated {
		t.Fatalf("expected the deprecated models to sink to the end, got %#v", resp.Models)
	}
}

func TestListModels_IncludeDeprecatedOptsOutOfHiding(t *testing.T) {
	SetLogger(&mockLogger{})

	models := []string{"old-a", "current-a"}
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, models, models)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"old-a": {"provider":"openai","mode":"chat","base_model":"old-a","is_deprecated":true},
		"current-a": {"provider":"openai","mode":"chat","base_model":"current-a"}
	}`))

	resp := listModelsForTest(t, h, "/api/models?provider=openai&limit=10&include_deprecated=true")

	if resp.Total != 2 {
		t.Fatalf("expected total=2 with include_deprecated=true, got %d", resp.Total)
	}
	if resp.Models[0].Name != "current-a" || !resp.Models[1].IsDeprecated {
		t.Fatalf("expected the deprecated model kept but sunk, got %#v", resp.Models)
	}
}

func TestListModelDetails_KeepsDeprecatedModelsWhenUnsearched(t *testing.T) {
	SetLogger(&mockLogger{})

	models := []string{"old-a", "current-a"}
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, models, models)
	h.inMemoryStore.ModelCatalog = modelCatalogForPricingJSON(t, []byte(`{
		"old-a": {"provider":"openai","mode":"chat","base_model":"old-a","is_deprecated":true},
		"current-a": {"provider":"openai","mode":"chat","base_model":"current-a"}
	}`))

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/models/details?provider=openai&limit=10")

	h.listModelDetails(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelDetailsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	// The model catalog is an inventory, not a picker: it lists what exists, deprecated included.
	if resp.Total != 2 {
		t.Fatalf("expected total=2, got %d", resp.Total)
	}
}

func listModelsForTest(t *testing.T, h *ProviderHandler, uri string) ListModelsResponse {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI(uri)

	h.listModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp ListModelsResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	return resp
}

func TestProviderBaseURLShape(t *testing.T) {
	for _, raw := range []string{"https://user:pass@127.0.0.1/base", "https://127.0.0.1/base?", "https://127.0.0.1/base#", "https://127.0.0.1/base?q=1"} {
		if validateProviderBaseURLShape(raw) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"", "http://127.0.0.1:1234/v1", "https://example.com/nested/path", "https://example.com/a%3Fb%23c"} {
		if err := validateProviderBaseURLShape(raw); err != nil {
			t.Errorf("rejected %q: %v", raw, err)
		}
	}
}

// TestProviderLabels_CreateUpdateAndListFilters pins provider metadata and tags on the API:
// create stores them normalized, update leaves omitted labels alone and replaces carried ones,
// invalid labels (including more than 50 tags as sent, duplicates counted) are a 400 that writes
// nothing, and the list endpoint filters by
// metadata_<key>=<value> and tags=a,b (every tag must match).
func TestProviderLabels_CreateUpdateAndListFilters(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	keyless := func() *schemas.CustomProviderConfig {
		return &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true}
	}
	store := &lib.Config{
		ClientConfig: &configstore.ClientConfig{},
		Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
			"mock-a": {CustomProviderConfig: keyless(), Metadata: map[string]string{"owner": "team-a", "region": "eu"}, Tags: []string{"eu", "prod"}},
			"mock-b": {CustomProviderConfig: keyless(), Metadata: map[string]string{"owner": "team-b"}, Tags: []string{"prod"}},
		},
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: lib.NewBaseAccount(store), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	store.SetBifrostClient(client)
	h := &ProviderHandler{inMemoryStore: store, client: client, modelsManager: &mockModelsManager{}}

	call := func(method, uri, provider, body string) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(method)
		ctx.Request.SetRequestURI(uri)
		ctx.Request.SetBody([]byte(body))
		if provider != "" {
			ctx.SetUserValue("provider", provider)
		}
		switch method {
		case fasthttp.MethodPost:
			h.addProvider(ctx)
		case fasthttp.MethodPut:
			h.updateProvider(ctx)
		default:
			h.listProviders(ctx)
		}
		return ctx
	}

	ctx := call(fasthttp.MethodPost, "/api/providers", "", `{"provider":"mock-c","custom_provider_config":{"base_provider_type":"openai","is_key_less":true},"metadata":{"owner":"team-a"},"tags":[" staging ","eu","eu"]}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var created ProviderResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &created))
	assert.Equal(t, map[string]string{"owner": "team-a"}, created.Metadata)
	assert.Equal(t, []string{"eu", "staging"}, created.Tags, "tags must come back normalized")

	ctx = call(fasthttp.MethodPost, "/api/providers", "", `{"provider":"mock-d","custom_provider_config":{"base_provider_type":"openai","is_key_less":true},"tags":["bad tag"]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	assert.NotContains(t, store.Providers, schemas.ModelProvider("mock-d"))

	update := `{"network_config":{},"concurrency_and_buffer_size":{"concurrency":1,"buffer_size":4},"custom_provider_config":{"base_provider_type":"openai","is_key_less":true}`
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, []string{"eu", "staging"}, store.Providers["mock-c"].Tags, "omitted tags must be left alone")
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`,"tags":["prod","eu"]}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, []string{"eu", "prod"}, store.Providers["mock-c"].Tags)
	assert.Equal(t, map[string]string{"owner": "team-a"}, store.Providers["mock-c"].Metadata, "omitted metadata must be left alone")
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`,"metadata":{"bad key":"x"}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	assert.Equal(t, map[string]string{"owner": "team-a"}, store.Providers["mock-c"].Metadata, "a refused update must write nothing")
	// 50 distinct tags plus one duplicate: the cap counts the list as sent, as the config-file
	// schema's maxItems does, so this is a 400 even though only 50 tags would be stored.
	overCap := make([]string, 0, 51)
	for i := range 50 {
		overCap = append(overCap, fmt.Sprintf(`"t%d"`, i))
	}
	overCap = append(overCap, `"t0"`)
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`,"tags":[`+strings.Join(overCap, ",")+`]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Contains(t, string(ctx.Response.Body()), "at most 50 entries, got 51")
	assert.Equal(t, []string{"eu", "prod"}, store.Providers["mock-c"].Tags, "a refused update must write nothing")

	// null clears, and must reach the store as an explicit empty value: the store keeps labels
	// for nil (an update that does not carry them).
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`,"tags":null,"metadata":null}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.NotNil(t, store.Providers["mock-c"].Tags, "null tags must be an explicit clear")
	assert.Empty(t, store.Providers["mock-c"].Tags)
	assert.NotNil(t, store.Providers["mock-c"].Metadata, "null metadata must be an explicit clear")
	assert.Empty(t, store.Providers["mock-c"].Metadata)
	ctx = call(fasthttp.MethodPut, "/api/providers/mock-c", "mock-c", update+`,"tags":["eu","prod"],"metadata":{"owner":"team-a"}}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	list := func(query string) ([]string, int) {
		ctx := call(fasthttp.MethodGet, "/api/providers"+query, "", "")
		if ctx.Response.StatusCode() != fasthttp.StatusOK {
			return nil, ctx.Response.StatusCode()
		}
		var resp ListProvidersResponse
		require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &resp))
		names := make([]string, 0, len(resp.Providers))
		for _, p := range resp.Providers {
			names = append(names, string(p.Name))
		}
		assert.Equal(t, len(names), resp.Total)
		return names, fasthttp.StatusOK
	}
	cases := []struct {
		query      string
		want       []string
		wantStatus int
	}{
		{query: "", want: []string{"mock-a", "mock-b", "mock-c"}},
		{query: "?tags=prod", want: []string{"mock-a", "mock-b", "mock-c"}},
		{query: "?tags=prod,eu", want: []string{"mock-a", "mock-c"}},
		{query: "?tags=prod&tags=eu", want: []string{"mock-a", "mock-c"}},
		{query: "?tags=prod,unknown", want: []string{}},
		{query: "?metadata_owner=team-a", want: []string{"mock-a", "mock-c"}},
		{query: "?metadata_owner=team-a&metadata_region=eu", want: []string{"mock-a"}},
		{query: "?metadata_owner=team-a&tags=prod", want: []string{"mock-a", "mock-c"}},
		{query: "?tags=a%20b", wantStatus: fasthttp.StatusBadRequest},
		{query: "?tags=", wantStatus: fasthttp.StatusBadRequest},
		{query: "?tags=,", wantStatus: fasthttp.StatusBadRequest},
		{query: "?tags=prod,", wantStatus: fasthttp.StatusBadRequest},
		{query: "?metadata_bad%20key=x", wantStatus: fasthttp.StatusBadRequest},
		{query: "?metadata_=x", wantStatus: fasthttp.StatusBadRequest},
		{query: "?metadata_owner=team-a&metadata_=x", wantStatus: fasthttp.StatusBadRequest},
		{query: "?metadata_owner=a&metadata_owner=b", wantStatus: fasthttp.StatusBadRequest},
	}
	for _, tc := range cases {
		names, status := list(tc.query)
		if tc.wantStatus != 0 {
			assert.Equal(t, tc.wantStatus, status, tc.query)
			continue
		}
		require.Equal(t, fasthttp.StatusOK, status, tc.query)
		assert.Equal(t, tc.want, names, tc.query)
	}
}

// modelTagsConfigStore serves GetModelTags for a test catalog; nothing else is called.
type modelTagsConfigStore struct {
	configstore.ConfigStore
	tags map[string]map[string][]string
}

func (s *modelTagsConfigStore) GetModelTags(context.Context) (map[string]map[string][]string, error) {
	return s.tags, nil
}

// TestListModels_FiltersAndReturnsTags pins model tags on the management listings: both return
// each model's tags, tags=a,b keeps only models carrying every tag, total and the limit window
// count only matching models, and an invalid tag is a 400.
func TestListModels_FiltersAndReturnsTags(t *testing.T) {
	SetLogger(&mockLogger{})

	models := []string{"gpt-4o", "gpt-4o-mini", "gpt-5.1", "my-finetune"}
	h := providerHandlerForTest(schemas.OpenAI, []schemas.Key{{ID: "key-a"}}, models, models)
	catalog := modelcatalog.NewTestCatalogWithConfigStore(&modelTagsConfigStore{tags: map[string]map[string][]string{
		"openai": {"gpt-4o": {"eu", "prod"}, "gpt-5.1": {"prod"}, "my-finetune": {"eu", "internal", "prod"}},
	}})
	require.NoError(t, catalog.ReloadModelTags(context.Background()))
	h.inMemoryStore.ModelCatalog = catalog

	get := func(handler func(*fasthttp.RequestCtx), uri string) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		ctx.Request.SetRequestURI(uri)
		handler(ctx)
		return ctx
	}

	ctx := get(h.listModels, "/api/models?provider=openai&limit=10")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var all ListModelsResponse
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &all))
	tagsByName := map[string][]string{}
	for _, m := range all.Models {
		tagsByName[m.Name] = m.Tags
	}
	assert.Equal(t, []string{"eu", "prod"}, tagsByName["gpt-4o"])
	assert.Nil(t, tagsByName["gpt-4o-mini"], "an untagged model has no tags")

	ctx = get(h.listModels, "/api/models?provider=openai&tags=prod,eu&limit=1")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var filtered ListModelsResponse
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &filtered))
	assert.Equal(t, 2, filtered.Total, "total counts only models carrying every tag")
	require.Len(t, filtered.Models, 1, "the limit applies after the tag filter")
	assert.Equal(t, "gpt-4o", filtered.Models[0].Name)

	ctx = get(h.listModelDetails, "/api/models/details?provider=openai&tags=internal")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var details ListModelDetailsResponse
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &details))
	require.Len(t, details.Models, 1)
	assert.Equal(t, "my-finetune", details.Models[0].Name, "models outside the datasheet can be tagged and filtered")
	assert.Equal(t, []string{"eu", "internal", "prod"}, details.Models[0].Tags)

	ctx = get(h.listModels, "/api/models?provider=openai&tags=a%20b")
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	// An empty tags filter is invalid, not "no filter": it must not list every model.
	for _, uri := range []string{"/api/models?provider=openai&tags=", "/api/models?provider=openai&tags=prod,"} {
		ctx = get(h.listModels, uri)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), uri)
		ctx = get(h.listModelDetails, strings.Replace(uri, "/api/models", "/api/models/details", 1))
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), uri)
	}
}

// TestSetModelTags_ValidatesBeforeWriting pins PUT /api/models/tags: the whole batch is checked
// (shape, tags present and non-null with [] clearing, model name length in bytes, known provider, valid tags and the 50-tag cap counted on
// the list as sent) before the write, tags reach the writer normalized, and
// store errors map to the right status.
func TestSetModelTags_ValidatesBeforeWriting(t *testing.T) {
	SetLogger(&mockLogger{})

	// 50 distinct tags plus one duplicate: the cap counts the list as sent.
	overCapTags := make([]string, 0, configstoreTables.MaxTags+1)
	for i := range configstoreTables.MaxTags {
		overCapTags = append(overCapTags, fmt.Sprintf(`"t%d"`, i))
	}
	overCapTags = append(overCapTags, `"t0"`)

	oversizedBatch := "[" + strings.TrimSuffix(strings.Repeat(`{"provider":"openai","model":"gpt-5.1","tags":["prod"]},`, maxModelTagsBatch+1), ",") + "]"

	cases := []struct {
		name       string
		body       string
		noStore    bool
		managerErr error
		wantStatus int
		wantCall   []ModelTagsEntry
	}{
		{name: "valid batch", body: `[{"provider":"openai","model":" gpt-5.1 ","tags":[" prod","eu","prod"]},{"provider":"openai","model":"my-finetune","tags":[]}]`, wantStatus: fasthttp.StatusNoContent,
			wantCall: []ModelTagsEntry{{Provider: "openai", Model: "gpt-5.1", Tags: []string{"eu", "prod"}}, {Provider: "openai", Model: "my-finetune"}}},
		{name: "invalid json", body: `{`, wantStatus: fasthttp.StatusBadRequest},
		{name: "unknown entry field", body: `[{"provider":"openai","model":"gpt-5.1","tags":["prod"],"tgas":["eu"]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "trailing json value", body: `[{"provider":"openai","model":"gpt-5.1","tags":["prod"]}] []`, wantStatus: fasthttp.StatusBadRequest},
		{name: "empty batch", body: `[]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "batch over the entry cap", body: oversizedBatch, wantStatus: fasthttp.StatusBadRequest},
		{name: "missing model", body: `[{"provider":"openai","tags":["prod"]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "missing tags", body: `[{"provider":"openai","model":"gpt-5.1"}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "null tags", body: `[{"provider":"openai","model":"gpt-5.1","tags":null}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "model name too long", body: `[{"provider":"openai","model":"` + strings.Repeat("m", configstoreTables.MaxModelNameLength+1) + `","tags":["prod"]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "model name within 255 characters but over 255 bytes", body: `[{"provider":"openai","model":"` + strings.Repeat("é", 128) + `","tags":["prod"]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "more than 50 tags even when duplicates leave 50", body: `[{"provider":"openai","model":"gpt-5.1","tags":[` + strings.Join(overCapTags, ",") + `]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "unknown provider", body: `[{"provider":"nope","model":"x","tags":["prod"]}]`, wantStatus: fasthttp.StatusNotFound},
		{name: "invalid tag", body: `[{"provider":"openai","model":"gpt-5.1","tags":["a,b"]}]`, wantStatus: fasthttp.StatusBadRequest},
		{name: "no config store", body: `[{"provider":"openai","model":"gpt-5.1","tags":["prod"]}]`, noStore: true, wantStatus: fasthttp.StatusServiceUnavailable},
		{name: "store not found", body: `[{"provider":"openai","model":"gpt-5.1","tags":["prod"]}]`, managerErr: configstore.ErrNotFound, wantStatus: fasthttp.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := providerHandlerForTest(schemas.OpenAI, nil, nil, nil)
			manager := h.modelsManager.(*mockModelsManager)
			manager.modelTagsErr = tc.managerErr
			if !tc.noStore {
				h.dbStore = &modelTagsConfigStore{}
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)
			ctx.Request.SetRequestURI("/api/models/tags")
			ctx.Request.SetBody([]byte(tc.body))

			h.setModelTags(ctx)

			assert.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantCall != nil {
				require.Len(t, manager.modelTagsCalls, 1)
				assert.Equal(t, tc.wantCall, manager.modelTagsCalls[0])
			} else if tc.managerErr == nil {
				assert.Empty(t, manager.modelTagsCalls, "a refused batch must not reach the writer")
			}
		})
	}
}
