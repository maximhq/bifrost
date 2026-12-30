package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type testNoopLogger struct{}

func (testNoopLogger) Debug(string, ...any)                   {}
func (testNoopLogger) Info(string, ...any)                    {}
func (testNoopLogger) Warn(string, ...any)                    {}
func (testNoopLogger) Error(string, ...any)                   {}
func (testNoopLogger) Fatal(string, ...any)                   {}
func (testNoopLogger) SetLevel(schemas.LogLevel)              {}
func (testNoopLogger) SetOutputType(schemas.LoggerOutputType) {}
func (testNoopLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func TestListModelsByKey_ParsesSingleModelPayload(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/models/gemini-2.5-pro" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","description":"test","inputTokenLimit":1048576,"outputTokenLimit":8192,"supportedGenerationMethods":["generateContent"]}`))
	}))
	defer ts.Close()

	provider := NewGeminiProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: ts.URL},
	}, testNoopLogger{})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/models/gemini-2.5-pro")

	key := schemas.Key{Value: *schemas.NewSecretVar("dummy-key")}
	// Unfiltered=true bypasses the allowed/alias/blacklist filter pipeline so
	// this test can focus on the single-model-payload parsing code path in
	// listModelsByKey (gemini.go:215-220).
	resp, err := provider.listModelsByKey(ctx, key, &schemas.BifrostListModelsRequest{Provider: schemas.Gemini, Unfiltered: true})
	require.Nil(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, "gemini/gemini-2.5-pro", resp.Data[0].ID)
	require.NotNil(t, resp.Data[0].Name)
	assert.Equal(t, "Gemini 2.5 Pro", *resp.Data[0].Name)
}

const stripAuthSingleModelPayload = `{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","description":"test","inputTokenLimit":1048576,"outputTokenLimit":8192,"supportedGenerationMethods":["generateContent"]}`

// TestStripsForwardedAuthorizationWhenAPIKeySet verifies the Vertex Express fix:
// when the provider authenticates with x-goog-api-key, an Authorization header
// injected by SetExtraHeaders (the same path a forwarded x-bf-eh-authorization
// context header takes) must be stripped before the request reaches upstream —
// otherwise Vertex Express rejects the dual-credential request. When no API key
// is present, Authorization must be left intact, since it may be the only auth.
func TestStripsForwardedAuthorizationWhenAPIKeySet(t *testing.T) {
	cases := []struct {
		name           string
		apiKey         string
		configKey      string // x-goog-api-key supplied through network-config extra headers
		wantGoogAPIKey string
		wantAuth       string // expected upstream Authorization ("" => stripped)
	}{
		{name: "api_key_set_strips_authorization", apiKey: "dummy-key", wantGoogAPIKey: "dummy-key", wantAuth: ""},
		{name: "no_api_key_keeps_authorization", apiKey: "", wantGoogAPIKey: "", wantAuth: "Bearer leaked-token"},
		// No provider key, but an API key arrives via extra headers: still strip Authorization.
		{name: "extra_header_api_key_strips_authorization", apiKey: "", configKey: "config-key", wantGoogAPIKey: "config-key", wantAuth: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotHeaders := make(chan http.Header, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case gotHeaders <- r.Header.Clone():
				default:
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(stripAuthSingleModelPayload))
			}))
			defer ts.Close()

			extra := map[string]string{"Authorization": "Bearer leaked-token"}
			if tc.configKey != "" {
				extra["X-Goog-Api-Key"] = tc.configKey
			}
			provider := NewGeminiProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{
					BaseURL:      ts.URL,
					ExtraHeaders: schemas.NewSecretVarMap(extra),
				},
			}, testNoopLogger{})

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyURLPath, "/models/gemini-2.5-pro")

			key := schemas.Key{Value: *schemas.NewSecretVar(tc.apiKey)}
			_, bifrostErr := provider.listModelsByKey(ctx, key, &schemas.BifrostListModelsRequest{
				Provider:   schemas.Gemini,
				Unfiltered: true,
			})
			require.Nil(t, bifrostErr)

			var headers http.Header
			select {
			case headers = <-gotHeaders:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream request was never received")
			}
			assert.Equal(t, tc.wantGoogAPIKey, headers.Get("x-goog-api-key"), "x-goog-api-key header")
			assert.Equal(t, tc.wantAuth, headers.Get("Authorization"), "forwarded Authorization header")
		})
	}
}

// TestHandleGeminiStreams_StripsForwardedAuthorization covers the streaming map
// paths (chat + responses) flagged by review (Greptile P2): the headers map only
// ever holds x-goog-api-key/Accept/Cache-Control, so deleting "Authorization"
// from that map was a no-op. SetExtraHeaders injects Authorization onto the real
// request, so the strip must happen on req *after* the headers are applied.
func TestHandleGeminiStreams_StripsForwardedAuthorization(t *testing.T) {
	noopPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	handlers := []struct {
		name  string
		start func(ctx *schemas.BifrostContext, url string, headers, extra map[string]string) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError)
	}{
		{name: "chat", start: func(ctx *schemas.BifrostContext, url string, headers, extra map[string]string) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return HandleGeminiChatCompletionStream(ctx, &fasthttp.Client{}, url, []byte(`{}`), headers, schemas.NewSecretVarMap(extra), 30, false, false, schemas.Gemini, "gemini-2.5-pro", noopPostHook, nil, testNoopLogger{}, func(context.Context) {})
		}},
		{name: "responses", start: func(ctx *schemas.BifrostContext, url string, headers, extra map[string]string) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return HandleGeminiResponsesStream(ctx, &fasthttp.Client{}, url, []byte(`{}`), headers, schemas.NewSecretVarMap(extra), 30, false, false, schemas.Gemini, "gemini-2.5-pro", noopPostHook, nil, testNoopLogger{}, func(context.Context) {})
		}},
	}
	cases := []struct {
		name      string
		apiKey    string // value in the headers map; omitted when omitKey is set
		omitKey   bool   // provider key empty: callers leave x-goog-api-key out of the map
		configKey string // x-goog-api-key supplied through network-config extra headers
		wantKey   string
		wantAuth  string
	}{
		{name: "api_key_set_strips_authorization", apiKey: "dummy-key", wantKey: "dummy-key", wantAuth: ""},
		// An empty x-goog-api-key must not cost the request its only credential.
		{name: "empty_api_key_keeps_authorization", apiKey: "", wantKey: "", wantAuth: "Bearer leaked-token"},
		// The strip keys off the header actually applied to the request, so an API key
		// arriving through extra headers still drops the forwarded Authorization.
		{name: "extra_header_api_key_strips_authorization", omitKey: true, configKey: "config-key", wantKey: "config-key", wantAuth: ""},
	}
	for _, hd := range handlers {
		for _, tc := range cases {
			t.Run(hd.name+"/"+tc.name, func(t *testing.T) {
				gotHeaders := make(chan http.Header, 1)
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					select {
					case gotHeaders <- r.Header.Clone():
					default:
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					_, _ = w.Write([]byte("data: {}\n\n"))
				}))
				defer ts.Close()

				reqHeaders := map[string]string{
					"Accept":        "text/event-stream",
					"Cache-Control": "no-cache",
				}
				if !tc.omitKey {
					reqHeaders["x-goog-api-key"] = tc.apiKey
				}
				extra := map[string]string{"Authorization": "Bearer leaked-token"} // injected via SetExtraHeaders
				if tc.configKey != "" {
					extra["X-Goog-Api-Key"] = tc.configKey
				}
				stream, bifrostErr := hd.start(
					schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
					ts.URL+"/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
					reqHeaders,
					extra,
				)
				require.Nil(t, bifrostErr)
				require.NotNil(t, stream)

				// Drain so the request completes and streaming resources are released.
				drained := make(chan struct{})
				go func() {
					for range stream {
					}
					close(drained)
				}()

				var headers http.Header
				select {
				case headers = <-gotHeaders:
				case <-time.After(5 * time.Second):
					t.Fatal("upstream request was never received")
				}
				select {
				case <-drained:
				case <-time.After(5 * time.Second):
					t.Fatal("stream did not close")
				}

				assert.Equal(t, tc.wantKey, headers.Get("x-goog-api-key"), "x-goog-api-key header")
				assert.Equal(t, tc.wantAuth, headers.Get("Authorization"), "Authorization header")
			})
		}
	}
}

func listModelsKey(id string) schemas.Key {
	return schemas.Key{ID: id, Value: *schemas.NewSecretVar(id), Models: schemas.WhiteList{"*"}}
}

func modelIDs(resp *schemas.BifrostListModelsResponse) []string {
	ids := make([]string, len(resp.Data))
	for i, m := range resp.Data {
		ids[i] = m.ID
	}
	return ids
}

func TestGeminiListModelsPagination(t *testing.T) {
	for _, tc := range []struct {
		name  string
		failA bool
	}{
		{"complete", false}, {"second page failure", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := map[string][]string{}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key, q := r.Header.Get("x-goog-api-key"), r.URL.Query()
				token := q.Get("pageToken")
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/v1beta/models", r.URL.Path)
				assert.Equal(t, []string{"1000"}, q["pageSize"])
				assert.Equal(t, token != "", q.Has("pageToken"))
				mu.Lock()
				calls[key] = append(calls[key], token)
				mu.Unlock()
				switch key + ":" + token {
				case "A:":
					fmt.Fprint(w, `{"models":[{"name":"models/alpha"},{"name":"models/shared"}],"nextPageToken":"A+/=&?"}`)
				case "A:A+/=&?":
					if tc.failA {
						w.WriteHeader(http.StatusServiceUnavailable)
						fmt.Fprint(w, `{"error":{"code":503,"message":"unavailable"}}`)
						return
					}
					fmt.Fprint(w, `{"models":[{"name":"models/delta"}]}`)
				case "B:":
					fmt.Fprint(w, `{"models":[{"name":"models/beta"}],"nextPageToken":"B-1"}`)
				case "B:B-1":
					fmt.Fprint(w, `{"models":[],"nextPageToken":"B-2"}`)
				case "B:B-2":
					fmt.Fprint(w, `{"models":[{"name":"models/shared"},{"name":"models/gamma"}]}`)
				default:
					t.Errorf("unexpected key/token %q/%q", key, token)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer ts.Close()
			p := NewGeminiProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: ts.URL + "/v1beta"}}, testNoopLogger{})
			keys := []schemas.Key{listModelsKey("A"), listModelsKey("B")}
			req := schemas.BifrostListModelsRequest{Provider: schemas.Gemini, PageSize: 2}
			want := []string{"gemini/alpha", "gemini/beta", "gemini/delta", "gemini/gamma", "gemini/shared"}
			if tc.failA {
				want = []string{"gemini/beta", "gemini/gamma", "gemini/shared"}
			}
			for offset := 0; offset < len(want); offset += req.PageSize {
				before := req
				resp, err := p.ListModels(schemas.NewBifrostContext(t.Context(), schemas.NoDeadline), keys, &req)
				require.Nil(t, err)
				require.Equal(t, before, req)
				mu.Lock()
				assert.Equal(t, map[string][]string{"A": {"", "A+/=&?"}, "B": {"", "B-1", "B-2"}}, calls)
				clear(calls)
				mu.Unlock()
				end := min(offset+req.PageSize, len(want))
				require.Equal(t, want[offset:end], modelIDs(resp))
				require.Equal(t, end < len(want), resp.NextPageToken != "")
				req.PageToken = resp.NextPageToken
				require.Len(t, resp.KeyStatuses, 2)
				statuses := map[string]schemas.KeyStatus{}
				for _, status := range resp.KeyStatuses {
					statuses[status.KeyID] = status
				}
				require.Equal(t, schemas.KeyStatusSuccess, statuses["B"].Status)
				if tc.failA {
					require.Equal(t, schemas.KeyStatusListModelsFailed, statuses["A"].Status)
					require.Equal(t, http.StatusServiceUnavailable, statuses["A"].Error.EffectiveHTTPStatus())
				} else {
					require.Equal(t, schemas.KeyStatusSuccess, statuses["A"].Status)
				}
			}
		})
	}
}

func TestGeminiListModelsPaginationBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tokens    []string
		wantCalls int
		failed    bool
	}{
		{"one page", nil, 1, false},
		{"empty terminal page", []string{"one"}, 2, false},
		{"repeated", []string{"one", "one"}, 2, true},
		{"cycle", []string{"one", "two", "one"}, 3, true},
		{"at limit", make([]string, schemas.MaxPaginationRequests-1), schemas.MaxPaginationRequests, false},
		{"over limit", make([]string, schemas.MaxPaginationRequests), schemas.MaxPaginationRequests, true},
		{"malformed", []string{"bad"}, 2, true},
		{"cancelled", []string{"cancel"}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			defer ctx.Cancel()
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				switch r.URL.Query().Get("pageToken") {
				case "bad":
					fmt.Fprint(w, "{")
					return
				case "cancel":
					ctx.Cancel()
					select {
					case <-r.Context().Done():
					case <-time.After(3 * time.Second):
						t.Error("request still running after cancellation")
					}
					return
				}
				if i >= len(tc.tokens) {
					fmt.Fprint(w, `{"models":[]}`)
					return
				}
				next := tc.tokens[i]
				if next == "" {
					next = fmt.Sprint(i + 1)
				}
				fmt.Fprintf(w, `{"models":[{"name":"models/a"}],"nextPageToken":%q}`, next)
			}))
			defer ts.Close()
			p := NewGeminiProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: ts.URL}}, testNoopLogger{})
			resp, err := p.ListModels(ctx, []schemas.Key{listModelsKey("A")}, &schemas.BifrostListModelsRequest{Provider: schemas.Gemini})
			require.Equal(t, tc.wantCalls, int(calls.Load()))
			if tc.failed {
				require.Nil(t, resp)
				require.NotNil(t, err)
				require.Len(t, err.ExtraFields.KeyStatuses, 1)
				assert.Equal(t, schemas.KeyStatusListModelsFailed, err.ExtraFields.KeyStatuses[0].Status)
				if tc.name == "cancelled" {
					require.ErrorIs(t, err.Error.Error, context.Canceled)
				}
				return
			}
			require.Nil(t, err)
			if tc.wantCalls > 1 {
				require.Equal(t, []string{"gemini/a"}, modelIDs(resp))
			}
			require.Empty(t, resp.NextPageToken)
		})
	}
}

func TestGeminiListModelsPaginationFiltering(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") == "" {
			fmt.Fprint(w, `{"models":[{"name":"models/denied"}],"nextPageToken":"next"}`)
		} else {
			fmt.Fprint(w, `{"models":[{"name":"models/real","displayName":"Real metadata"}]}`)
		}
	}))
	defer ts.Close()
	p := NewGeminiProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: ts.URL}}, testNoopLogger{})
	k := listModelsKey("A")
	k.Models = schemas.WhiteList{"alias", "denied"}
	k.BlacklistedModels = schemas.BlackList{"denied"}
	k.Aliases = schemas.KeyAliases{"alias": {ModelID: "real"}}
	for _, unfiltered := range []bool{false, true} {
		resp, err := p.ListModels(schemas.NewBifrostContext(t.Context(), schemas.NoDeadline), []schemas.Key{k}, &schemas.BifrostListModelsRequest{Provider: schemas.Gemini, Unfiltered: unfiltered})
		require.Nil(t, err)
		want := []string{"gemini/alias"}
		if unfiltered {
			want = append(want, "gemini/denied", "gemini/real")
		}
		require.Equal(t, want, modelIDs(resp))
		require.Equal(t, "Real metadata", *resp.Data[0].Name)
		require.Equal(t, "real", *resp.Data[0].Alias)
	}
}

func TestGeminiListModelsPaginationKeyless(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("x-goog-api-key"))
		if r.URL.Path == "/custom/models" {
			fmt.Fprint(w, `{"models":[{"name":"models/z"},{"name":"models/a"}]}`)
			return
		}
		assert.Equal(t, "/custom/catalog", r.URL.Path)
		assert.Equal(t, "x", r.URL.Query().Get("tenant"))
		if r.URL.Query().Get("pageToken") == "" {
			fmt.Fprint(w, `{"models":[{"name":"models/z"}],"nextPageToken":"next"}`)
		} else {
			assert.Equal(t, "next", r.URL.Query().Get("pageToken"))
			fmt.Fprint(w, `{"models":[{"name":"models/a"},{"name":"models/z"}]}`)
		}
	}))
	defer ts.Close()
	p := NewGeminiProvider(&schemas.ProviderConfig{
		NetworkConfig:        schemas.NetworkConfig{BaseURL: ts.URL + "/custom"},
		CustomProviderConfig: &schemas.CustomProviderConfig{CustomProviderKey: "local", BaseProviderType: schemas.Gemini, IsKeyLess: true},
		SendBackRawResponse:  true,
	}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	unpaged, err := p.ListModels(ctx, nil, &schemas.BifrostListModelsRequest{Provider: "local"})
	require.Nil(t, err)
	require.Equal(t, []string{"local/z", "local/a"}, modelIDs(unpaged))
	require.JSONEq(t, `{"models":[{"name":"models/z"},{"name":"models/a"}]}`, string(unpaged.ExtraFields.RawResponse.(json.RawMessage)))

	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/catalog?tenant=x")
	req := &schemas.BifrostListModelsRequest{Provider: "local", PageSize: 1}
	for _, id := range []string{"local/a", "local/z"} {
		resp, err := p.ListModels(ctx, nil, req)
		require.Nil(t, err)
		require.Equal(t, []string{id}, modelIDs(resp))
		require.Len(t, resp.ExtraFields.RawResponse, 2)
		require.Equal(t, []schemas.KeyStatus{{Provider: "local", Status: schemas.KeyStatusSuccess}}, resp.KeyStatuses)
		require.Equal(t, id == "local/a", resp.NextPageToken != "")
		req.PageToken = resp.NextPageToken
	}
}

func BenchmarkGeminiListModels(b *testing.B) {
	for _, tc := range []struct {
		name        string
		pages, keys int
	}{{"one", 1, 1}, {"multi", 2, 1}, {"twoKeys", 2, 2}} {
		b.Run(tc.name, func(b *testing.B) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.pages > 1 && r.URL.Query().Get("pageToken") == "" {
					fmt.Fprint(w, `{"models":[{"name":"models/a"}],"nextPageToken":"next"}`)
					return
				}
				fmt.Fprint(w, `{"models":[{"name":"models/b"}]}`)
			}))
			defer ts.Close()
			p := NewGeminiProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: ts.URL}}, testNoopLogger{})
			keys := []schemas.Key{listModelsKey("A"), listModelsKey("B")}[:tc.keys]
			req := &schemas.BifrostListModelsRequest{Provider: schemas.Gemini}
			ctx := schemas.NewBifrostContext(b.Context(), schemas.NoDeadline)
			for b.Loop() {
				if _, err := p.ListModels(ctx, keys, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
