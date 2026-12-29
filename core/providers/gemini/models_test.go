package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToGeminiModelResourceName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "already native", input: "models/gemini-2.5-pro", want: "models/gemini-2.5-pro"},
		{name: "provider prefixed", input: "gemini/gemini-2.5-pro", want: "models/gemini-2.5-pro"},
		{name: "bare model", input: "gemini-2.5-pro", want: "models/gemini-2.5-pro"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, toGeminiModelResourceName(tc.input))
		})
	}
}

func TestToGeminiListModelsResponse_UsesNativeModelResourceName(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "gemini/gemini-2.5-pro"},
			{ID: "models/gemini-2.5-flash"},
		},
	}

	converted := ToGeminiListModelsResponse(resp)
	if assert.Len(t, converted.Models, 2) {
		assert.Equal(t, "models/gemini-2.5-pro", converted.Models[0].Name)
		assert.Equal(t, "models/gemini-2.5-flash", converted.Models[1].Name)
	}
}

func TestGeminiGenerationMethodsPreserveNativeLists(t *testing.T) {
	native := []string{"generateContent", "countTokens"}
	assert.Equal(t, []string{"generateContent", "countTokens"}, toGeminiGenerationMethods(native))
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		toGeminiGenerationMethods(native)
	}))
	mixed := []string{"countTokens", "chat_completion", "generateContent", "countTokens", "embedding"}
	assert.Equal(t, []string{"countTokens", "generateContent", "embedContent"}, toGeminiGenerationMethods(mixed))
	assert.Equal(t, []string{"countTokens", "chat_completion", "generateContent", "countTokens", "embedding"}, mixed)
}

func TestGeminiGenerationMethodsOmitDecisions(t *testing.T) {
	assert.Equal(t, []string{}, toGeminiGenerationMethods([]string{"decisions"}))

	mixed := []string{"countTokens", "decisions", "chat_completion", "embedding"}
	assert.Equal(t, []string{"countTokens", "generateContent", "embedContent"}, toGeminiGenerationMethods(mixed))
	assert.Equal(t, []string{"countTokens", "decisions", "chat_completion", "embedding"}, mixed)

	native := []string{"generateContent", "decisions", "countTokens"}
	assert.Equal(t, []string{"generateContent", "countTokens"}, toGeminiGenerationMethods(native))
	assert.Equal(t, []string{"generateContent", "decisions", "countTokens"}, native)
}

func BenchmarkToGeminiListModelsResponse(b *testing.B) {
	for _, tc := range []struct {
		name    string
		methods []string
	}{
		{"native", []string{"generateContent", "streamGenerateContent", "countTokens"}},
		{"mapped", []string{"chat_completion", "chat_completion_stream", "responses", "responses_stream", "text_completion", "text_completion_stream", "embedding"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			resp := &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, 100)}
			for i := range resp.Data {
				resp.Data[i] = schemas.Model{ID: "models/example", SupportedMethods: tc.methods}
			}
			b.ReportAllocs()
			for b.Loop() {
				ToGeminiListModelsResponse(resp)
			}
		})
	}
}

func TestToGeminiListModelsResponse_SetsThinking(t *testing.T) {
	catalog := map[string]bool{
		"gemini-2.5-pro":               true,
		"gemini-3-flash-preview":       true,
		"gemini-embedding-001":         false,
		"gemini-2.5-flash-preview-tts": false,
		"gemini-2.5-flash-image":       false,
		"gpt-5":                        true,
	}
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		v, ok := catalog[model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{SupportsReasoning: schemas.Ptr(v)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	tests := []struct {
		id   string
		want bool
	}{
		{id: "gemini/gemini-2.5-pro", want: true},
		{id: "models/gemini-3-flash-preview", want: true},
		{id: "gemini/gemini-embedding-001", want: false},
		{id: "gemini/gemini-2.5-flash-preview-tts", want: false},
		{id: "gemini/gemini-2.5-flash-image", want: false},
		{id: "openai/gpt-5", want: true},
		// No catalog row: falls back to the name-based check the request path uses.
		{id: "gemini/gemini-2.5-flash-lite", want: true},
		{id: "gemini/gemini-2.0-flash", want: false},
	}

	data := make([]schemas.Model, 0, len(tests))
	for _, tc := range tests {
		data = append(data, schemas.Model{ID: tc.id})
	}
	converted := ToGeminiListModelsResponse(&schemas.BifrostListModelsResponse{Data: data})
	require.Len(t, converted.Models, len(tests))
	for i, tc := range tests {
		assert.Equal(t, tc.want, converted.Models[i].Thinking, tc.id)
	}
}

// Gemini's own thinking flag survives the round trip and outranks the catalog;
// entries without it (backfilled, other providers) still use the catalog.
func TestGeminiListModels_UpstreamThinkingOverridesCatalog(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		switch model {
		case "gemini-3-pro-image", "gemini-embedding-001":
			return &schemas.ModelCapabilities{SupportsReasoning: schemas.Ptr(false)}
		case "gemini-2.5-pro":
			return &schemas.ModelCapabilities{SupportsReasoning: schemas.Ptr(true)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	upstream := &GeminiListModelsResponse{Models: []GeminiModel{
		{Name: "models/gemini-3-pro-image", Thinking: true},
		{Name: "models/gemini-embedding-001"},
	}}
	bifrostResp := upstream.ToBifrostListModelsResponse(schemas.Gemini, []string{"gemini-3-pro-image", "gemini-embedding-001", "gemini-2.5-pro"}, nil, nil, false)

	byID := map[string]schemas.Model{}
	for _, m := range bifrostResp.Data {
		byID[m.ID] = m
	}
	require.NotNil(t, byID["gemini/gemini-3-pro-image"].Reasoning)
	assert.Equal(t, true, *byID["gemini/gemini-3-pro-image"].Reasoning.Supported)
	require.NotNil(t, byID["gemini/gemini-embedding-001"].Reasoning)
	assert.Equal(t, false, *byID["gemini/gemini-embedding-001"].Reasoning.Supported)

	converted := ToGeminiListModelsResponse(bifrostResp)
	got := map[string]bool{}
	for _, m := range converted.Models {
		got[m.Name] = m.Thinking
	}
	assert.Equal(t, true, got["models/gemini-3-pro-image"], "upstream true beats catalog false")
	assert.Equal(t, false, got["models/gemini-embedding-001"], "upstream omission means false")
	assert.Equal(t, true, got["models/gemini-2.5-pro"], "backfilled entry falls back to catalog")

	body, err := sonic.Marshal(byID["gemini/gemini-embedding-001"])
	require.NoError(t, err)
	assert.Contains(t, string(body), `"reasoning":{"supported":false}`, "/v1/models carries the flag")

	retrieved := (&GeminiModel{Name: "models/gemini-3-pro-image", Thinking: true}).ToBifrostModelRetrieveResponse(schemas.Gemini)
	require.NotNil(t, retrieved.Model.Reasoning)
	assert.Equal(t, true, *retrieved.Model.Reasoning.Supported)
}

func TestNormalizeModelName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "strips google prefix for gemini model",
			input: "google/gemini-2.5-pro",
			want:  "gemini-2.5-pro",
		},
		{
			name:  "strips google prefix for veo model",
			input: "google/veo-3.0-generate-preview",
			want:  "veo-3.0-generate-preview",
		},
		{
			name:  "strips google prefix for imagen model",
			input: "google/imagen-4.0-generate-001",
			want:  "imagen-4.0-generate-001",
		},
		{
			name:  "strips google prefix for gemma model",
			input: "google/gemma-3-27b-it",
			want:  "gemma-3-27b-it",
		},
		{
			name:  "trims spaces before normalizing",
			input: "  google/gemini-2.5-flash  ",
			want:  "gemini-2.5-flash",
		},
		{
			name:  "keeps unknown google model unchanged",
			input: "google/custom-model",
			want:  "google/custom-model",
		},
		{
			name:  "keeps non google prefixed model unchanged",
			input: "openai/gpt-4o",
			want:  "openai/gpt-4o",
		},
		{
			name:  "matches google prefix case-insensitively",
			input: "Google/gemini-2.5-flash",
			want:  "gemini-2.5-flash",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeModelName(tc.input))
		})
	}
}

// A retrieve must call models.get with x-goog-api-key, accept the native "models/{id}"
// resource name, map token limits onto the Bifrost shape, surface an upstream 404, and
// refuse a path-shaping id before anything is dispatched.
func TestModelRetrieve(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotAPIKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotAPIKey = r.URL.Path, r.Header.Get("x-goog-api-key")
		mu.Unlock()
		if r.URL.Path == "/models/nope" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"models/nope is not found","status":"NOT_FOUND"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","description":"test","inputTokenLimit":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent","countTokens"],"thinking":true}`))
	}))
	defer server.Close()

	provider := NewGeminiProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
	}, testNoopLogger{})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("gemini-test")}

	for _, requested := range []string{"gemini-2.5-pro", "models/gemini-2.5-pro"} {
		response, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: requested})
		require.Nil(t, bifrostErr, requested)

		mu.Lock()
		path, apiKey := gotPath, gotAPIKey
		mu.Unlock()
		assert.Equal(t, "/models/gemini-2.5-pro", path, requested)
		assert.Equal(t, "gemini-test", apiKey, requested)

		assert.Equal(t, "gemini/gemini-2.5-pro", response.ID)
		assert.Equal(t, schemas.Ptr("Gemini 2.5 Pro"), response.Name)
		assert.Equal(t, schemas.Ptr(1048576), response.ContextLength, "context window is the input limit, not input+output")
		assert.Equal(t, schemas.Ptr(1048576), response.MaxInputTokens)
		assert.Equal(t, schemas.Ptr(65536), response.MaxOutputTokens)
		assert.Equal(t, []string{"generateContent", "countTokens"}, response.SupportedMethods)
	}

	_, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "nope"})
	require.NotNil(t, bifrostErr)
	assert.Equal(t, schemas.Ptr(http.StatusNotFound), bifrostErr.StatusCode)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "../models"})
	require.NotNil(t, bifrostErr)
	assert.Equal(t, schemas.Ptr(http.StatusBadRequest), bifrostErr.StatusCode)
}
