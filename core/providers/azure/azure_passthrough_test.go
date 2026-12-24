package azure

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

func TestBuildPassthroughURL(t *testing.T) {
	t.Parallel()

	provider := &AzureProvider{}
	endpoint := "https://my-resource.openai.azure.com"

	makeKey := func(endpoint string) schemas.Key {
		return schemas.Key{
			AzureKeyConfig: &schemas.AzureKeyConfig{
				Endpoint: *schemas.NewSecretVar(endpoint),
			},
		}
	}

	tests := []struct {
		name     string
		path     string
		rawQuery string
		want     string
	}{
		// --- Path normalisation ---
		{
			name: "normalise /openai/responses to /openai/v1/responses",
			path: "/openai/responses",
			want: endpoint + "/openai/v1/responses",
		},
		{
			name: "normalise /openai/videos to /openai/v1/videos",
			path: "/openai/videos",
			want: endpoint + "/openai/v1/videos",
		},

		// --- /openai/deployments/ — inject default api-version when absent ---
		{
			name: "deployments route: inject default api-version when missing",
			path: "/openai/deployments/gpt-4o/chat/completions",
			want: endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=" + DefaultAzureAPIVersion,
		},
		{
			name:     "deployments route: preserve caller-supplied api-version",
			path:     "/openai/deployments/gpt-4o/chat/completions",
			rawQuery: "api-version=2024-10-21",
			want:     endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=2024-10-21",
		},
		{
			name:     "deployments route: preserve caller api-version alongside other params",
			path:     "/openai/deployments/gpt-4o/chat/completions",
			rawQuery: "api-version=2024-06-01&foo=bar",
			want:     endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=2024-06-01&foo=bar",
		},

		// --- /openai/v1/responses — no api-version injected by default ---
		{
			name: "responses route: no api-version injected when missing and no override configured",
			path: "/openai/v1/responses",
			want: endpoint + "/openai/v1/responses",
		},
		{
			name:     "responses route: preserve caller-supplied api-version",
			path:     "/openai/v1/responses",
			rawQuery: "api-version=2025-01-01-preview",
			want:     endpoint + "/openai/v1/responses?api-version=2025-01-01-preview",
		},
		{
			name: "responses/compact route: no api-version injected when missing",
			path: "/openai/v1/responses/compact",
			want: endpoint + "/openai/v1/responses/compact",
		},

		// --- Anthropic routes — strip api-version ---
		{
			name:     "anthropic route: strip api-version",
			path:     "/anthropic/v1/messages",
			rawQuery: "api-version=2024-10-21",
			want:     endpoint + "/anthropic/v1/messages",
		},
		{
			name:     "anthropic route: preserve other query params after strip",
			path:     "/anthropic/v1/messages",
			rawQuery: "api-version=preview&foo=bar",
			want:     endpoint + "/anthropic/v1/messages?foo=bar",
		},

		// --- /openai/v1/videos — strip api-version ---
		{
			name:     "videos route: strip api-version",
			path:     "/openai/v1/videos",
			rawQuery: "api-version=2024-10-21",
			want:     endpoint + "/openai/v1/videos",
		},

		// --- Other v1 routes — pass through unchanged ---
		{
			name: "v1 chat completions: no api-version injected",
			path: "/openai/v1/chat/completions",
			want: endpoint + "/openai/v1/chat/completions",
		},
		{
			name:     "v1 chat completions: caller params passed through unchanged",
			path:     "/openai/v1/chat/completions",
			rawQuery: "foo=bar",
			want:     endpoint + "/openai/v1/chat/completions?foo=bar",
		},
		{
			name: "v1 embeddings: no api-version injected",
			path: "/openai/v1/embeddings",
			want: endpoint + "/openai/v1/embeddings",
		},
		{
			name: "v1 audio transcriptions: no api-version injected",
			path: "/openai/v1/audio/transcriptions",
			want: endpoint + "/openai/v1/audio/transcriptions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, _ := provider.buildPassthroughURL(nil, makeKey(endpoint), tt.path, tt.rawQuery)
			if got != tt.want {
				t.Errorf("\ngot:  %s\nwant: %s", got, tt.want)
			}
		})
	}
}

// TestBuildPassthroughURL_AliasAPIVersionOverride verifies that when the
// resolved alias carries an AzureAliasCfg.APIVersion override, it is attached
// to the request — as the route default for /deployments/ (DefaultAzureAPIVersion),
// or as an explicit opt-in for /openai/v1/responses (which otherwise omits
// api-version entirely) — only in the path where the caller did NOT supply
// api-version themselves. Caller-supplied wins over alias override; alias
// override wins over route default.
func TestBuildPassthroughURL_AliasAPIVersionOverride(t *testing.T) {
	t.Parallel()

	provider := &AzureProvider{}
	endpoint := "https://my-resource.openai.azure.com"
	makeKey := schemas.Key{
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *schemas.NewSecretVar(endpoint),
		},
	}

	// Build a ctx carrying an alias with APIVersion override.
	overrideVer := "2024-10-21"
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-model",
		Config: &schemas.AliasConfig{
			ModelID: "gpt-4o-deployment",
			AzureAliasCfg: &schemas.AzureAliasCfg{
				APIVersion: &overrideVer,
			},
		},
	})

	t.Run("deployments route: alias APIVersion overrides default", func(t *testing.T) {
		got, _ := provider.buildPassthroughURL(ctx, makeKey, "/openai/deployments/gpt-4o/chat/completions", "")
		want := endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=" + overrideVer
		if got != want {
			t.Errorf("\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("responses route: alias APIVersion is attached as explicit opt-in", func(t *testing.T) {
		got, _ := provider.buildPassthroughURL(ctx, makeKey, "/openai/v1/responses", "")
		want := endpoint + "/openai/v1/responses?api-version=" + overrideVer
		if got != want {
			t.Errorf("\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("caller-supplied api-version wins over alias override", func(t *testing.T) {
		got, _ := provider.buildPassthroughURL(ctx, makeKey, "/openai/deployments/gpt-4o/chat/completions", "api-version=2023-01-01")
		want := endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=2023-01-01"
		if got != want {
			t.Errorf("\ngot:  %s\nwant: %s", got, want)
		}
	})
}

// TestResolveAPIVersion_NoAlias verifies the helper returns the route default
// when no resolved alias is in ctx (covers the legacy code path).
func TestResolveAPIVersion_NoAlias(t *testing.T) {
	if got := resolveAPIVersion(nil, DefaultAzureAPIVersion); got != DefaultAzureAPIVersion {
		t.Errorf("got %q, want %q", got, DefaultAzureAPIVersion)
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveAPIVersion(ctx, AzureAPIVersionPreview); got != AzureAPIVersionPreview {
		t.Errorf("got %q, want %q", got, AzureAPIVersionPreview)
	}
}

// TestResolveAzureEndpoint_AliasOverride verifies the Endpoint override path.
// Lets one Azure credential cover deployments hosted on multiple cognitive-
// services resources.
func TestResolveAzureEndpoint_AliasOverride(t *testing.T) {
	keyEndpoint := "https://primary.openai.azure.com"
	aliasEndpoint := "https://anthropic-resource.openai.azure.com"
	key := schemas.Key{
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *schemas.NewSecretVar(keyEndpoint),
		},
	}

	// No alias: falls back to key-level endpoint.
	if got := resolveAzureEndpoint(nil, key); got != keyEndpoint {
		t.Errorf("nil ctx: got %q, want key-level %q", got, keyEndpoint)
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveAzureEndpoint(ctx, key); got != keyEndpoint {
		t.Errorf("empty ctx: got %q, want key-level %q", got, keyEndpoint)
	}

	// With alias-level Endpoint override, alias wins.
	override := schemas.NewSecretVar(aliasEndpoint)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "claude-deployment",
			AzureAliasCfg: &schemas.AzureAliasCfg{
				Endpoint: override,
			},
		},
	})
	if got := resolveAzureEndpoint(ctx, key); got != aliasEndpoint {
		t.Errorf("alias override: got %q, want %q", got, aliasEndpoint)
	}

	// Alias with empty Endpoint value falls through to key-level — guards against
	// a misconfigured alias accidentally erasing the endpoint.
	emptyOverride := schemas.NewSecretVar("")
	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			AzureAliasCfg: &schemas.AzureAliasCfg{
				Endpoint: emptyOverride,
			},
		},
	})
	if got := resolveAzureEndpoint(ctx2, key); got != keyEndpoint {
		t.Errorf("empty alias endpoint should fall through: got %q, want %q", got, keyEndpoint)
	}
}

// TestResolveAnthropicVersion_AliasOverride verifies the AnthropicVersion
// override path mirrors the APIVersion behavior.
func TestResolveAnthropicVersion_AliasOverride(t *testing.T) {
	if got := resolveAnthropicVersion(nil); got != AzureAnthropicAPIVersionDefault {
		t.Errorf("nil ctx: got %q, want default", got)
	}
	override := "2024-10-22"
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "claude-deployment",
			AzureAliasCfg: &schemas.AzureAliasCfg{
				AnthropicVersion: &override,
			},
		},
	})
	if got := resolveAnthropicVersion(ctx); got != override {
		t.Errorf("got %q, want %q", got, override)
	}
}

// TestPassthroughAuthHeaderFollowsUpstreamSurface pins which API-key header the Azure passthrough
// sends. Foundry's Claude surface (/anthropic/...) accepts only x-api-key on its file routes and
// answers api-key with 401; the Azure OpenAI surface takes api-key. A file call carries no model,
// so the /anthropic/ path alone must select x-api-key, while a model-free /openai/ call keeps api-key.
func TestPassthroughAuthHeaderFollowsUpstreamSurface(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stream     bool
		method     string
		path       string
		model      string
		wantHeader string
	}{
		{name: "anthropic file content without a model", method: http.MethodGet, path: "/anthropic/v1/files/file_01abc/content", wantHeader: "x-api-key"},
		{name: "anthropic file metadata without a model", method: http.MethodGet, path: "/anthropic/v1/files/file_01abc", wantHeader: "x-api-key"},
		{name: "anthropic file delete without a model", method: http.MethodDelete, path: "/anthropic/v1/files/file_01abc", wantHeader: "x-api-key"},
		{name: "anthropic messages with a Claude model", method: http.MethodPost, path: "/anthropic/v1/messages", model: "claude-sonnet-4-5", wantHeader: "x-api-key"},
		{name: "anthropic messages with a deployment name outside the Claude family", method: http.MethodPost, path: "/anthropic/v1/messages", model: "my-deployment", wantHeader: "x-api-key"},
		{name: "openai file content without a model", method: http.MethodGet, path: "/openai/v1/files/file-abc/content", wantHeader: "api-key"},
		{name: "openai chat with a GPT model", method: http.MethodPost, path: "/openai/v1/chat/completions", model: "gpt-4o", wantHeader: "api-key"},
		{name: "openai deployment chat with a GPT model", method: http.MethodPost, path: "/openai/deployments/gpt-4o/chat/completions", model: "gpt-4o", wantHeader: "api-key"},
		{name: "stream: anthropic messages without a model", stream: true, method: http.MethodPost, path: "/anthropic/v1/messages", wantHeader: "x-api-key"},
		{name: "stream: anthropic messages with a Claude model", stream: true, method: http.MethodPost, path: "/anthropic/v1/messages", model: "claude-sonnet-4-5", wantHeader: "x-api-key"},
		{name: "stream: openai chat with a GPT model", stream: true, method: http.MethodPost, path: "/openai/v1/chat/completions", model: "gpt-4o", wantHeader: "api-key"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var called bool
			var gotAPIKey, gotXAPIKey string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				called = true
				gotAPIKey = r.Header.Get("api-key")
				gotXAPIKey = r.Header.Get("x-api-key")
				mu.Unlock()
				if tt.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
			}))
			defer server.Close()

			provider, err := NewAzureProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
			}, &authTestLogger{})
			if err != nil {
				t.Fatalf("NewAzureProvider: %v", err)
			}
			key := schemas.Key{
				Models:         []string{"*"},
				Value:          *schemas.NewSecretVar("test-key"),
				AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(server.URL)},
			}
			ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			req := &schemas.BifrostPassthroughRequest{Method: tt.method, Path: tt.path, Model: tt.model}
			if tt.method == http.MethodPost {
				req.Body = []byte(`{"stream":true}`)
			}
			if tt.stream {
				noHooks := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return resp, bErr
				}
				ch, bErr := provider.PassthroughStream(ctx, noHooks, nil, key, req)
				if bErr != nil {
					t.Fatalf("PassthroughStream: %+v", bErr)
				}
				timeout := time.After(10 * time.Second)
			drain:
				for {
					select {
					case _, ok := <-ch:
						if !ok {
							break drain
						}
					case <-timeout:
						t.Fatal("stream did not close")
					}
				}
			} else if _, bErr := provider.Passthrough(ctx, key, req); bErr != nil {
				t.Fatalf("Passthrough: %+v", bErr)
			}

			mu.Lock()
			defer mu.Unlock()
			if !called {
				t.Fatal("upstream never received the request")
			}
			got := map[string]string{"api-key": gotAPIKey, "x-api-key": gotXAPIKey}
			for header, value := range got {
				want := ""
				if header == tt.wantHeader {
					want = "test-key"
				}
				if value != want {
					t.Errorf("%s header: got %q, want %q", header, value, want)
				}
			}
		})
	}
}

// TestPassthroughStreamUsageFollowsAPIVersion pins that Azure's streamed passthrough asks for a
// usage frame (stream_options.include_usage) only when the api-version the request is sent with
// accepts stream_options. Azure added stream_options in 2024-09-01-preview and 2024-10-21; older
// versions answer an unrecognized argument with 400, so their bodies go upstream as written.
func TestPassthroughStreamUsageFollowsAPIVersion(t *testing.T) {
	t.Parallel()

	const streamedChat = `{"messages":[{"role":"user","content":"hi"}],"stream":true}`
	tests := []struct {
		name       string
		path       string
		rawQuery   string
		body       string
		wantInject bool
		wantBody   string // when set, the upstream body must equal it byte for byte
	}{
		{name: "2024-06-01 is sent as written", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-06-01", body: streamedChat, wantBody: streamedChat},
		{name: "2024-08-01-preview is sent as written", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-08-01-preview", body: streamedChat, wantBody: streamedChat},
		{name: "2024-02-01 text completion is sent as written", path: "/openai/deployments/x/completions", rawQuery: "api-version=2024-02-01", body: `{"prompt":"hi","stream":true}`, wantBody: `{"prompt":"hi","stream":true}`},
		{name: "unparsable api-version is sent as written", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=garbage", body: streamedChat, wantBody: streamedChat},
		{name: "dated api-version with an unknown suffix is sent as written", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-10-21-beta", body: streamedChat, wantBody: streamedChat},
		{name: "dated api-version with trailing characters is sent as written", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-10-21x", body: streamedChat, wantBody: streamedChat},
		{name: "preview suffix on a supported date asks for usage", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2025-04-01-preview", body: streamedChat, wantInject: true},
		{name: "2024-09-01-preview asks for usage", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-09-01-preview", body: streamedChat, wantInject: true},
		{name: "2024-10-21 asks for usage", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=2024-10-21", body: streamedChat, wantInject: true},
		{name: "preview asks for usage", path: "/openai/deployments/x/chat/completions", rawQuery: "api-version=preview", body: streamedChat, wantInject: true},
		{name: "Bifrost default api-version asks for usage", path: "/openai/deployments/x/chat/completions", body: streamedChat, wantInject: true},
		{name: "versionless v1 route asks for usage", path: "/openai/v1/chat/completions", body: streamedChat, wantInject: true},
		{
			name:     "caller include_usage true is sent unchanged",
			path:     "/openai/deployments/x/chat/completions",
			rawQuery: "api-version=2024-10-21",
			body:     `{"stream":true, "stream_options":{"include_usage":true}}`,
			wantBody: `{"stream":true, "stream_options":{"include_usage":true}}`,
		},
		{
			// Existing behavior of EnsurePassthroughStreamUsage: a caller's false is turned on so the
			// stream is metered.
			name:     "caller include_usage false is turned on",
			path:     "/openai/deployments/x/chat/completions",
			rawQuery: "api-version=2024-10-21",
			body:     `{"stream":true,"stream_options":{"include_usage":false}}`,
			wantBody: `{"stream":true,"stream_options":{"include_usage":true}}`,
		},
		{
			name:     "caller stream_options on an old api-version is sent unchanged",
			path:     "/openai/deployments/x/chat/completions",
			rawQuery: "api-version=2024-06-01",
			body:     `{"stream":true,"stream_options":{"include_usage":false}}`,
			wantBody: `{"stream":true,"stream_options":{"include_usage":false}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var gotBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				gotBody = b
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer server.Close()

			provider, err := NewAzureProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
			}, &authTestLogger{})
			if err != nil {
				t.Fatalf("NewAzureProvider: %v", err)
			}
			key := schemas.Key{
				Models:         []string{"*"},
				Value:          *schemas.NewSecretVar("test-key"),
				AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(server.URL)},
			}
			ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			noHooks := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return resp, bErr
			}
			ch, bErr := provider.PassthroughStream(ctx, noHooks, nil, key, &schemas.BifrostPassthroughRequest{
				Method:   http.MethodPost,
				Path:     tt.path,
				RawQuery: tt.rawQuery,
				Body:     []byte(tt.body),
			})
			if bErr != nil {
				t.Fatalf("PassthroughStream: %+v", bErr)
			}
			timeout := time.After(10 * time.Second)
		drain:
			for {
				select {
				case _, ok := <-ch:
					if !ok {
						break drain
					}
				case <-timeout:
					t.Fatal("stream did not close")
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if tt.wantBody != "" && string(gotBody) != tt.wantBody {
				t.Errorf("upstream body:\ngot:  %s\nwant: %s", gotBody, tt.wantBody)
			}
			injected := gjson.GetBytes(gotBody, "stream_options.include_usage").Type == gjson.True
			if tt.wantBody == "" && injected != tt.wantInject {
				t.Errorf("stream_options.include_usage injected = %v, want %v; upstream body: %s", injected, tt.wantInject, gotBody)
			}
		})
	}
}

// BenchmarkAzurePassthroughStreamRequest measures the step that decides whether a streamed
// passthrough asks for usage: for a route that does not (embeddings on a dated api-version) it
// must cost nothing, and for a streamed chat on such a version it copies the body once.
func BenchmarkAzurePassthroughStreamRequest(b *testing.B) {
	const base = "https://example.openai.azure.com/openai/deployments/x/"
	for _, tc := range []struct {
		name, path, url, body string
	}{
		{"unrelated dated route", "/openai/deployments/x/embeddings", base + "embeddings?api-version=2024-10-21", `{"input":"hi"}`},
		{"streamed chat on a dated route", "/openai/deployments/x/chat/completions", base + "chat/completions?api-version=2024-10-21", `{"messages":[],"stream":true}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: tc.path, Body: []byte(tc.body)}
			b.ReportAllocs()
			for b.Loop() {
				_ = azurePassthroughStreamRequest(req, tc.url)
			}
		})
	}
}
