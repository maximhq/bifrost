package ollama_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/ollama"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestOllama(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("OLLAMA_BASE_URL")) == "" {
		t.Skip("Skipping Ollama tests because OLLAMA_BASE_URL is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.Ollama,
		ChatModel:      "llama3.1:latest",
		TextModel:      "", // Ollama doesn't support text completion in newer models
		EmbeddingModel: "", // Ollama doesn't support embedding
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             false, // Not supported
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   false,
			ImageBase64:                false,
			MultipleImages:             false,
			FileBase64:                 false,
			FileURL:                    false,
			CompleteEnd2End:            true,
			Embedding:                  false,
			ListModels:                 true,
		},
	}

	t.Run("OllamaTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// A retrieve must use the key's own Ollama URL over the provider-level one, keep a
// tagged model name ("llama3.2:3b") in one path segment, and refuse a path-shaping id.
func TestOllamaModelRetrieve(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var gotPath string
	keyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"llama3.2:3b","object":"model","created":1727740800,"owned_by":"library"}`))
	}))
	defer keyServer.Close()
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the provider-level base URL instead of the key's: %s", r.URL.Path)
	}))
	defer providerServer.Close()

	provider, err := ollama.NewOllamaProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: providerServer.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{OllamaKeyConfig: &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(keyServer.URL)}}

	response, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "llama3.2:3b"})
	require.Nil(t, bifrostErr)

	mu.Lock()
	path := gotPath
	mu.Unlock()
	require.Equal(t, "/v1/models/llama3.2:3b", path)
	require.Equal(t, "ollama/llama3.2:3b", response.ID)
	require.Equal(t, schemas.Ptr("library"), response.OwnedBy)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "../api/tags"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusBadRequest), bifrostErr.StatusCode)
}

const ollamaTagsResponseBody = `{
	"models": [
		{
			"name": "qwen3.8:27b",
			"model": "qwen3.8:27b",
			"modified_at": "2026-12-03T14:12:21.286071123Z",
			"size": 17741872154,
			"digest": "aaee06c39dcf2437cde036998d960e1fc1494b8191be7cc9657d01e509097813",
			"details": {
				"parent_model": "qwen3.8:27b-q4_K_M",
				"format": "gguf",
				"family": "qwen35",
				"families": ["qwen35"],
				"parameter_size": "27.3B",
				"quantization_level": "Q4_K_M",
				"context_length": 262144,
				"embedding_length": 5120,
				"runner": "llamacpp"
			},
			"capabilities": ["completion", "vision", "tools", "thinking"]
		},
		{
			"name": "gemma4:26b",
			"model": "gemma4:26b",
			"modified_at": "2026-12-03T13:55:13.291231496Z",
			"size": 18731025629,
			"digest": "001e5dafc3c77684c2307ebc6ab8e336e10c9b18eca52acf547d72fc83c3ca8c",
			"details": {
				"parent_model": "c4-targeted-20260929-26b/model-q4_K_M.gguf",
				"format": "gguf",
				"family": "gemma4",
				"families": ["gemma4"],
				"parameter_size": "25.2B",
				"quantization_level": "Q4_K_M",
				"context_length": 262144,
				"embedding_length": 2816,
				"runner": "llamacpp"
			},
			"capabilities": ["completion", "vision", "tools", "thinking"]
		}
	]
}`

const ollamaOpenAIModelsResponseBody = `{"object":"list","data":[{"id":"qwen3.8:27b","object":"model","created":1796307141,"owned_by":"library"},{"id":"gemma4:26b","object":"model","created":1796306113,"owned_by":"library"}]}`

type ollamaListModelsRequestLog struct {
	Path  string
	Auth  string
	Extra string
}

func listModelsRequestLog(log *[]ollamaListModelsRequestLog, mu *sync.Mutex, r *http.Request) {
	mu.Lock()
	*log = append(*log, ollamaListModelsRequestLog{
		Path:  r.URL.Path,
		Auth:  r.Header.Get("Authorization"),
		Extra: r.Header.Get("X-Ollama-Test"),
	})
	mu.Unlock()
}

func newOllamaListModelsProvider(t *testing.T, baseURL string) *ollama.OllamaProvider {
	t.Helper()
	provider, err := ollama.NewOllamaProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        baseURL,
			DefaultRequestTimeoutInSeconds: 30,
			ExtraHeaders:                   map[string]schemas.SecretVar{"X-Ollama-Test": *schemas.NewSecretVar("present")},
		},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	return provider
}

func ollamaListModelsKey() schemas.Key {
	return schemas.Key{
		ID:     "ollama-key",
		Value:  *schemas.NewSecretVar("ollama-token"),
		Models: schemas.WhiteList{"*"},
	}
}

func modelsByID(response *schemas.BifrostListModelsResponse) map[string]schemas.Model {
	models := make(map[string]schemas.Model, len(response.Data))
	for _, model := range response.Data {
		models[model.ID] = model
	}
	return models
}

func TestOllamaListModelsUsesNativeTags(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requests []ollamaListModelsRequestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModelsRequestLog(&requests, &mu, r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = fmt.Fprint(w, ollamaTagsResponseBody)
		case "/v1/models":
			_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the provider-level base URL instead of the key's: %s", r.URL.Path)
	}))
	defer providerServer.Close()

	provider := newOllamaListModelsProvider(t, providerServer.URL)
	key := ollamaListModelsKey()
	key.OllamaKeyConfig = &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(server.URL)}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response, bifrostErr := provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.Nil(t, bifrostErr)

	mu.Lock()
	gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
	mu.Unlock()
	require.Equal(t, []ollamaListModelsRequestLog{{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"}}, gotRequests)

	require.Len(t, response.Data, 2)
	models := modelsByID(response)
	qwen, ok := models["ollama/qwen3.8:27b"]
	require.True(t, ok, "response missing qwen3.8:27b: %#v", response.Data)
	_, ok = models["ollama/gemma4:26b"]
	require.True(t, ok, "response missing gemma4:26b: %#v", response.Data)

	modifiedAt, err := time.Parse(time.RFC3339Nano, "2026-12-03T14:12:21.286071123Z")
	require.NoError(t, err)
	require.NotNil(t, qwen.Created)
	require.Equal(t, modifiedAt.Unix(), *qwen.Created)
	require.NotNil(t, qwen.ContextLength)
	require.Equal(t, 262144, *qwen.ContextLength)
	require.NotNil(t, qwen.OwnedBy)
	require.Equal(t, "library", *qwen.OwnedBy)
	require.NotNil(t, qwen.Name)
	require.Equal(t, "qwen3.8:27b", *qwen.Name)
	require.ElementsMatch(t, []string{"chat_completion", "chat_completion_stream", "responses", "responses_stream", "text_completion", "text_completion_stream"}, qwen.SupportedMethods)
	require.Equal(t, []string{"tools", "thinking"}, qwen.SupportedParameters)
	require.NotNil(t, qwen.Architecture)
	require.Equal(t, []string{"text", "image"}, qwen.Architecture.InputModalities)
}

func TestOllamaListModelsFallsBackToOpenAIModelsWhenTagsMissing(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requests []ollamaListModelsRequestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModelsRequestLog(&requests, &mu, r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":"not found"}`)
		case "/v1/models":
			_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider := newOllamaListModelsProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.Nil(t, bifrostErr)

	mu.Lock()
	gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
	mu.Unlock()
	require.Equal(t, []ollamaListModelsRequestLog{
		{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"},
		{Path: "/v1/models", Auth: "Bearer ollama-token", Extra: "present"},
	}, gotRequests)

	models := modelsByID(response)
	qwen, ok := models["ollama/qwen3.8:27b"]
	require.True(t, ok, "response missing qwen3.8:27b: %#v", response.Data)
	require.NotNil(t, qwen.Created)
	require.Equal(t, int64(1796307141), *qwen.Created)
	require.NotNil(t, qwen.OwnedBy)
	require.Equal(t, "library", *qwen.OwnedBy)
}

func TestOllamaListModelsFallsBackWhenNativeCatalogIsUnsupported(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"method not allowed":    {status: http.StatusMethodNotAllowed, body: `{"error":"method not allowed"}`},
		"not implemented":       {status: http.StatusNotImplemented, body: `{"error":"not implemented"}`},
		"empty object":          {status: http.StatusOK, body: `{}`},
		"object without models": {status: http.StatusOK, body: `{"object":"list"}`},
		"array catalog":         {status: http.StatusOK, body: `[]`},
		"models is null":        {status: http.StatusOK, body: `{"models":null}`},
		"models is an object":   {status: http.StatusOK, body: `{"models":{"qwen3.8:27b":{}}}`},
		"bare null":             {status: http.StatusOK, body: `null`},
		"whitespace bare null":  {status: http.StatusOK, body: " \r\n\tnull\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []ollamaListModelsRequestLog
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				listModelsRequestLog(&requests, &mu, r)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/tags":
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				case "/v1/models":
					_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			provider := newOllamaListModelsProvider(t, server.URL)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			response, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
				Provider:   schemas.Ollama,
				Unfiltered: true,
			})
			require.Nil(t, bifrostErr)
			require.Len(t, response.Data, 2)

			mu.Lock()
			gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
			mu.Unlock()
			require.Equal(t, []ollamaListModelsRequestLog{
				{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"},
				{Path: "/v1/models", Auth: "Bearer ollama-token", Extra: "present"},
			}, gotRequests)
		})
	}
}

func TestOllamaListModelsKeepsMalformedNativeJSONAsError(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []ollamaListModelsRequestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModelsRequestLog(&requests, &mu, r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/tags" {
			_, _ = fmt.Fprint(w, `{"models":`)
			return
		}
		_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
	}))
	defer server.Close()

	provider := newOllamaListModelsProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.NotNil(t, bifrostErr)

	mu.Lock()
	gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
	mu.Unlock()
	require.Equal(t, []ollamaListModelsRequestLog{{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"}}, gotRequests)
}

func TestOllamaListModelsKeepsNBSPPaddedNullAsMalformedJSON(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []ollamaListModelsRequestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModelsRequestLog(&requests, &mu, r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/tags" {
			_, _ = fmt.Fprint(w, "\u00a0null")
			return
		}
		_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
	}))
	defer server.Close()

	provider := newOllamaListModelsProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.NotNil(t, bifrostErr)

	mu.Lock()
	gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
	mu.Unlock()
	require.Equal(t, []ollamaListModelsRequestLog{{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"}}, gotRequests)
}

func TestOllamaListModelsKeepsNativeEmptyCatalog(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("empty native catalog fell back to %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":[]}`)
	}))
	defer server.Close()

	provider := newOllamaListModelsProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.Nil(t, bifrostErr)
	require.NotNil(t, response)
	require.Empty(t, response.Data)
}

func TestOllamaListModelsDoesNotFallBackOnAuthErrors(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status  int
		message string
	}{
		"unauthorized": {status: http.StatusUnauthorized, message: "unauthorized"},
		"forbidden":    {status: http.StatusForbidden, message: "forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []ollamaListModelsRequestLog
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				listModelsRequestLog(&requests, &mu, r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":%q}`, tc.message)
			}))
			defer server.Close()

			provider := newOllamaListModelsProvider(t, server.URL)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
				Provider:   schemas.Ollama,
				Unfiltered: true,
			})
			require.NotNil(t, bifrostErr)
			require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode)
			require.NotNil(t, bifrostErr.Error)
			require.Equal(t, tc.message, bifrostErr.Error.Message)

			mu.Lock()
			gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
			mu.Unlock()
			require.Equal(t, []ollamaListModelsRequestLog{{Path: "/api/tags", Auth: "Bearer ollama-token", Extra: "present"}}, gotRequests)
		})
	}
}

func TestOllamaListModelsPathOverrideUsesOnlyOverridePath(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []ollamaListModelsRequestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModelsRequestLog(&requests, &mu, r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/custom-models" {
			_, _ = fmt.Fprint(w, ollamaOpenAIModelsResponseBody)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `{"error":"wrong path"}`)
	}))
	defer server.Close()

	provider := newOllamaListModelsProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/custom-models")
	response, bifrostErr := provider.ListModels(ctx, []schemas.Key{ollamaListModelsKey()}, &schemas.BifrostListModelsRequest{
		Provider:   schemas.Ollama,
		Unfiltered: true,
	})
	require.Nil(t, bifrostErr)
	require.Len(t, response.Data, 2)

	mu.Lock()
	gotRequests := append([]ollamaListModelsRequestLog(nil), requests...)
	mu.Unlock()
	require.Equal(t, []ollamaListModelsRequestLog{{Path: "/custom-models", Auth: "Bearer ollama-token", Extra: "present"}}, gotRequests)
}

func TestOllamaListModelsMapsCapabilitiesToCallableMetadata(t *testing.T) {
	t.Parallel()
	native := &ollama.OllamaListModelsResponse{Models: []ollama.OllamaListModel{{
		Name:         "capable:latest",
		Model:        "capable:latest",
		Capabilities: []string{"completion", "embedding", "vision", "tools", "thinking"},
	}}}

	response := native.ToBifrostListModelsResponse(schemas.Ollama, schemas.WhiteList{"*"}, nil, nil, true)
	require.Len(t, response.Data, 1)
	model := response.Data[0]
	require.ElementsMatch(t, []string{"chat_completion", "chat_completion_stream", "responses", "responses_stream", "text_completion", "text_completion_stream", "embedding"}, model.SupportedMethods)
	require.NotContains(t, model.SupportedMethods, "vision")
	require.NotContains(t, model.SupportedMethods, "tools")
	require.NotContains(t, model.SupportedMethods, "thinking")
	require.ElementsMatch(t, []string{"tools", "thinking"}, model.SupportedParameters)
	require.NotNil(t, model.Architecture)
	require.ElementsMatch(t, []string{"text", "image"}, model.Architecture.InputModalities)

	genaiResponse := gemini.ToGeminiListModelsResponse(response)
	require.Len(t, genaiResponse.Models, 1)
	require.ElementsMatch(t, []string{"generateContent", "streamGenerateContent", "embedContent"}, genaiResponse.Models[0].SupportedGenerationMethods)
	require.NotContains(t, genaiResponse.Models[0].SupportedGenerationMethods, "vision")
	require.NotContains(t, genaiResponse.Models[0].SupportedGenerationMethods, "tools")
	require.NotContains(t, genaiResponse.Models[0].SupportedGenerationMethods, "thinking")
}

// A decision model is listed with the decisions method only, and the GenAI list,
// which has no decision method, shows no methods for it.
func TestOllamaListModelsMapsDecisionCapability(t *testing.T) {
	t.Parallel()
	native := &ollama.OllamaListModelsResponse{Models: []ollama.OllamaListModel{{
		Name:         "tev1:0.8b-q8_0",
		Model:        "tev1:0.8b-q8_0",
		Capabilities: []string{"decision"},
	}}}

	response := native.ToBifrostListModelsResponse(schemas.Ollama, schemas.WhiteList{"*"}, nil, nil, true)
	require.Len(t, response.Data, 1)
	require.Equal(t, []string{"decisions"}, response.Data[0].SupportedMethods)
	require.Empty(t, response.Data[0].SupportedParameters)

	genaiResponse := gemini.ToGeminiListModelsResponse(response)
	require.Len(t, genaiResponse.Models, 1)
	require.Empty(t, genaiResponse.Models[0].SupportedGenerationMethods)
	require.Equal(t, []string{"decisions"}, response.Data[0].SupportedMethods)
}

var benchmarkOllamaListModelsResult *schemas.BifrostListModelsResponse

func BenchmarkOllamaListModelsNativeRequest(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, ollamaTagsResponseBody)
	}))
	defer server.Close()

	provider, err := ollama.NewOllamaProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL,
			DefaultRequestTimeoutInSeconds: 30,
			ExtraHeaders:                   map[string]schemas.SecretVar{"X-Ollama-Test": *schemas.NewSecretVar("present")},
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		b.Fatal(err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	keys := []schemas.Key{ollamaListModelsKey()}
	request := &schemas.BifrostListModelsRequest{Provider: schemas.Ollama, Unfiltered: true}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		response, bifrostErr := provider.ListModels(ctx, keys, request)
		if bifrostErr != nil {
			b.Fatalf("list models failed: %v", bifrostErr)
		}
		benchmarkOllamaListModelsResult = response
	}
}

func BenchmarkOllamaListModelsResponseToBifrost(b *testing.B) {
	var response ollama.OllamaListModelsResponse
	if err := json.Unmarshal([]byte(ollamaTagsResponseBody), &response); err != nil {
		b.Fatal(err)
	}
	if len(response.Models) == 0 {
		b.Fatal("benchmark catalog is empty")
	}

	baseModel := response.Models[0]
	response.Models = make([]ollama.OllamaListModel, 100)
	for i := range response.Models {
		response.Models[i] = baseModel
		modelID := fmt.Sprintf("bench-%d:latest", i)
		response.Models[i].Name = modelID
		response.Models[i].Model = modelID
	}
	allowedModels := schemas.WhiteList{"*"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkOllamaListModelsResult = response.ToBifrostListModelsResponse(schemas.Ollama, allowedModels, nil, nil, true)
	}
}

const ollamaDecisionResponseBody = `{"model":"nimble","answers":{"is_red":{"type":"noul","noul":0.91}},"usage":{"input_tokens":42,"output_tokens":0}}`

func newOllamaDecisionRequest(input schemas.DecisionInput) *schemas.BifrostDecisionRequest {
	return &schemas.BifrostDecisionRequest{
		Provider: schemas.Ollama,
		Model:    "nimble",
		Input:    input,
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_red"), Instructions: schemas.NewDecisionText("Is the image mostly red?")},
		},
	}
}

func ollamaUserMessage(parts ...schemas.DecisionInputPart) schemas.DecisionInputMessage {
	return schemas.DecisionInputMessage{Role: "user", Content: schemas.DecisionInputContent{Parts: parts}}
}

func ollamaTextPart(text string) schemas.DecisionInputPart {
	return schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText(text)}
}

func ollamaImagePart(url string) schemas.DecisionInputPart {
	return schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr(url)}
}

func encodeOllamaDecision(t *testing.T, request *schemas.BifrostDecisionRequest) map[string]json.RawMessage {
	t.Helper()
	native, err := ollama.ToOllamaDecisionRequest(request)
	require.NoError(t, err)
	data, err := providerUtils.MarshalProviderRequest(native)
	require.NoError(t, err)
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &top))
	return top
}

// An input without images or Ollama params sends exactly Typesafe's body, so
// questions and state validate as they do there.
func TestToOllamaDecisionRequest_MatchesTypesafeWithoutImages(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]schemas.DecisionInput{
		"text":       {Text: schemas.Ptr("The sky is blue.")},
		"structured": {Structured: map[string]any{"ticket": "A-4021"}},
		"messages":   {Messages: []schemas.DecisionInputMessage{ollamaUserMessage(ollamaTextPart("hi"))}},
	} {
		request := newOllamaDecisionRequest(input)
		native, err := ollama.ToOllamaDecisionRequest(request)
		require.NoError(t, err, name)
		got, err := providerUtils.MarshalProviderRequest(native)
		require.NoError(t, err, name)
		typesafeNative, err := typesafe.ToTypesafeDecisionRequest(request)
		require.NoError(t, err, name)
		want, err := providerUtils.MarshalProviderRequest(typesafeNative)
		require.NoError(t, err, name)
		require.JSONEq(t, string(want), string(got), name)
	}
}

// Image parts move, in order, into the top-level images array: a base64 data
// URL is sent as its raw payload, and anything else (an https URL) is sent
// unchanged for Ollama to judge. The text stays in the state.
func TestToOllamaDecisionRequest_MovesImagesToImagesArray(t *testing.T) {
	t.Parallel()
	top := encodeOllamaDecision(t, newOllamaDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
		ollamaUserMessage(ollamaTextPart("Look at these"), ollamaImagePart("data:image/png;base64,iVBORw0KGgo=")),
		ollamaUserMessage(ollamaImagePart("https://example.com/red.png")),
	}}))
	require.JSONEq(t, `["iVBORw0KGgo=","https://example.com/red.png"]`, string(top["images"]))
	require.Contains(t, string(top["state"]), "Look at these")
	require.NotContains(t, string(top["state"]), "iVBORw0KGgo=")
	require.NotContains(t, string(top["state"]), "example.com")
}

func TestToOllamaDecisionRequest_RejectsImageWithoutURL(t *testing.T) {
	t.Parallel()
	_, err := ollama.ToOllamaDecisionRequest(newOllamaDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
		ollamaUserMessage(ollamaTextPart("hi"), schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeImage}),
	}}))
	require.Error(t, err)
}

// keep_alive and native images are Ollama's own fields, so they are lifted out
// of extra params into typed fields without the passthrough flag, and native
// images follow the ones taken from image parts. Raw JSON values, as the
// Typesafe route captures them, decode the same way.
func TestToOllamaDecisionRequest_LiftsKeepAliveAndImages(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		keepAlive interface{}
		want      string
	}{
		"duration":     {keepAlive: "10m", want: `"10m"`},
		"seconds":      {keepAlive: float64(300), want: `300`},
		"negative":     {keepAlive: float64(-1), want: `-1`},
		"raw duration": {keepAlive: json.RawMessage(`"1h"`), want: `"1h"`},
		"raw seconds":  {keepAlive: json.RawMessage(`0`), want: `0`},
	} {
		request := newOllamaDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
			ollamaUserMessage(ollamaTextPart("hi"), ollamaImagePart("data:image/png;base64,AAAA")),
		}})
		request.ExtraParams = map[string]interface{}{"keep_alive": tc.keepAlive, "images": []interface{}{"BBBB"}, "other": true}
		native, err := ollama.ToOllamaDecisionRequest(request)
		require.NoError(t, err, name)
		require.Equal(t, []string{"AAAA", "BBBB"}, native.Images, name)
		require.Equal(t, map[string]interface{}{"other": true}, native.GetExtraParams(), name)
		require.Contains(t, request.ExtraParams, "keep_alive", "%s: the request's extra params must not be modified", name)
		data, err := providerUtils.MarshalProviderRequest(native)
		require.NoError(t, err, name)
		var top map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &top), name)
		require.JSONEq(t, tc.want, string(top["keep_alive"]), name)
	}
}

// A keep_alive that is neither a string nor a number, or images that are not
// strings, is a local 400.
func TestToOllamaDecisionRequest_RejectsMistypedOllamaParams(t *testing.T) {
	t.Parallel()
	for name, extra := range map[string]map[string]interface{}{
		"bool keep_alive":   {"keep_alive": true},
		"object keep_alive": {"keep_alive": map[string]interface{}{"m": 5}},
		"numeric images":    {"images": []interface{}{1, 2}},
	} {
		request := newOllamaDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
		request.ExtraParams = extra
		_, err := ollama.ToOllamaDecisionRequest(request)
		require.Error(t, err, name)
		_, isBadRequest := providerUtils.AsBifrostBadRequestError(err)
		require.True(t, isBadRequest, "%s: want a 400, got %v", name, err)
	}
}

func TestOllamaKeepAlive_JSON(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]ollama.OllamaKeepAlive{
		`"5m"`: {Duration: schemas.Ptr("5m")},
		`300`:  {Seconds: schemas.Ptr(300.0)},
		`-1`:   {Seconds: schemas.Ptr(-1.0)},
		`null`: {},
	} {
		var got ollama.OllamaKeepAlive
		require.NoError(t, json.Unmarshal([]byte(input), &got), input)
		require.Equal(t, want, got, input)
		data, err := json.Marshal(got)
		require.NoError(t, err, input)
		require.JSONEq(t, input, string(data), input)
	}
	for _, input := range []string{`true`, `{}`, `[1]`} {
		var got ollama.OllamaKeepAlive
		require.Error(t, json.Unmarshal([]byte(input), &got), input)
	}
	_, err := json.Marshal(ollama.OllamaKeepAlive{Duration: schemas.Ptr("5m"), Seconds: schemas.Ptr(1.0)})
	require.Error(t, err)
}

func newOllamaDecisionProvider(t *testing.T, baseURL string) *ollama.OllamaProvider {
	t.Helper()
	provider, err := ollama.NewOllamaProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	return provider
}

// A decision posts to the key's Ollama URL at /v1/systemone, sends Bearer auth
// only when the key has a value, and maps Ollama's answers and usage.
func TestOllamaDecision_PostsToSystemOne(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotAuth string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, ollamaDecisionResponseBody)
	}))
	defer server.Close()

	provider := newOllamaDecisionProvider(t, "")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{OllamaKeyConfig: &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(server.URL)}}
	request := newOllamaDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
	request.ExtraParams = map[string]interface{}{"keep_alive": "10m"}

	resp, bifrostErr := provider.Decision(ctx, key, request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, auth, body := gotPath, gotAuth, gotBody
	mu.Unlock()
	require.Equal(t, "/v1/systemone", path)
	require.Empty(t, auth, "a keyless Ollama must not get an Authorization header")
	require.Contains(t, string(body), `"keep_alive":"10m"`)
	require.Len(t, resp.Answers, 1)
	require.NotNil(t, resp.Answers[0].Probability)
	require.Equal(t, 0.91, *resp.Answers[0].Probability)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 42, resp.Usage.PromptTokens)

	key.Value = *schemas.NewSecretVar("ollama-token")
	_, bifrostErr = provider.Decision(ctx, key, newOllamaDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
	require.Nil(t, bifrostErr)
	mu.Lock()
	auth = gotAuth
	mu.Unlock()
	require.Equal(t, "Bearer ollama-token", auth)
}

// With passthrough on, keep_alive is still sent once, from the typed field.
func TestOllamaDecision_PassthroughSendsKeepAliveOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, ollamaDecisionResponseBody)
	}))
	defer server.Close()

	provider := newOllamaDecisionProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request := newOllamaDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
	request.ExtraParams = map[string]interface{}{"keep_alive": float64(0), "think": false}

	_, bifrostErr := provider.Decision(ctx, schemas.Key{}, request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	body := string(gotBody)
	mu.Unlock()
	require.Equal(t, 1, strings.Count(body, `"keep_alive"`), body)
	require.Contains(t, body, `"keep_alive":0`)
	require.Contains(t, body, `"think":false`)
}

// Ollama's own errors reach the caller with their status and message, in both
// the native {"error":"..."} shape and the OpenAI-shaped one.
func TestOllamaDecision_PassesOllamaErrorsThrough(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"native not pulled":  {status: http.StatusNotFound, body: `{"error":"model 'nimble' not found"}`, want: "model 'nimble' not found"},
		"native bad request": {status: http.StatusBadRequest, body: `{"error":"images must be base64-encoded"}`, want: "images must be base64-encoded"},
		"openai shaped":      {status: http.StatusBadRequest, body: `{"error":{"message":"model does not support scoring","type":"invalid_request_error"}}`, want: "model does not support scoring"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		provider := newOllamaDecisionProvider(t, server.URL)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, bifrostErr := provider.Decision(ctx, schemas.Key{}, newOllamaDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
			ollamaUserMessage(ollamaTextPart("hi"), ollamaImagePart("https://example.com/red.png")),
		}}))
		server.Close()
		require.NotNil(t, bifrostErr, name)
		require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode, name)
		require.NotNil(t, bifrostErr.Error, name)
		require.Equal(t, tc.want, bifrostErr.Error.Message, name)
	}
}

func TestOllamaListModelsSelfAlias(t *testing.T) {
	t.Parallel()
	native := &ollama.OllamaListModelsResponse{Models: []ollama.OllamaListModel{{Name: "local"}, {Name: "local"}}}
	response := native.ToBifrostListModelsResponse(schemas.Ollama, schemas.WhiteList{"*"}, nil, schemas.KeyAliases{"local": {ModelID: "local"}}, false)
	require.Len(t, response.Data, 1)
	require.Equal(t, "ollama/local", response.Data[0].ID)
	require.Equal(t, schemas.Ptr("local"), response.Data[0].Alias)
}
