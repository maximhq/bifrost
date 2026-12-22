package opencode

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// Compile-time check that opencodeProvider satisfies the full Provider interface.
var _ schemas.Provider = (*opencodeProvider)(nil)

func TestOpencodeProviderConstructors(t *testing.T) {
	t.Parallel()

	t.Run("Zen constructor defaults", func(t *testing.T) {
		zenConfig := &schemas.ProviderConfig{}
		zenConfig.CheckAndSetDefaults()
		provider, err := NewOpencodeZenProvider(zenConfig, nil)
		if err != nil {
			t.Fatalf("NewOpencodeZenProvider failed: %v", err)
		}
		if provider.GetProviderKey() != schemas.OpencodeZen {
			t.Errorf("expected provider key %s, got %s", schemas.OpencodeZen, provider.GetProviderKey())
		}
		if provider.networkConfig.BaseURL != "https://opencode.ai/inference" {
			t.Errorf("expected base URL https://opencode.ai/inference, got %s", provider.networkConfig.BaseURL)
		}
		if provider.paths != defaultOpencodePaths {
			t.Errorf("expected canonical path layout, got %+v", provider.paths)
		}
	})

	t.Run("Go constructor defaults", func(t *testing.T) {
		goConfig := &schemas.ProviderConfig{}
		goConfig.CheckAndSetDefaults()
		provider, err := NewOpencodeGoProvider(goConfig, nil)
		if err != nil {
			t.Fatalf("NewOpencodeGoProvider failed: %v", err)
		}
		if provider.GetProviderKey() != schemas.OpencodeGo {
			t.Errorf("expected provider key %s, got %s", schemas.OpencodeGo, provider.GetProviderKey())
		}
		if provider.networkConfig.BaseURL != "https://opencode.ai/inference/go" {
			t.Errorf("expected base URL https://opencode.ai/inference/go, got %s", provider.networkConfig.BaseURL)
		}
		if provider.paths != defaultOpencodePaths {
			t.Errorf("expected canonical path layout, got %+v", provider.paths)
		}
	})

	t.Run("custom base URL ending in /inference uses canonical paths", func(t *testing.T) {
		config := &schemas.ProviderConfig{
			NetworkConfig: schemas.NetworkConfig{BaseURL: "https://gateway.example.com/inference/"},
		}
		config.CheckAndSetDefaults()
		provider, err := NewOpencodeZenProvider(config, nil)
		if err != nil {
			t.Fatalf("NewOpencodeZenProvider failed: %v", err)
		}
		if provider.networkConfig.BaseURL != "https://gateway.example.com/inference" {
			t.Errorf("expected trimmed custom base URL, got %s", provider.networkConfig.BaseURL)
		}
		if provider.paths != defaultOpencodePaths {
			t.Errorf("expected canonical path layout for /inference custom base URL, got %+v", provider.paths)
		}
	})

	t.Run("arbitrary custom proxy base URL keeps legacy paths", func(t *testing.T) {
		config := &schemas.ProviderConfig{
			NetworkConfig: schemas.NetworkConfig{BaseURL: "https://gateway.example.com/custom/"},
		}
		config.CheckAndSetDefaults()
		provider, err := NewOpencodeZenProvider(config, nil)
		if err != nil {
			t.Fatalf("NewOpencodeZenProvider failed: %v", err)
		}
		if provider.networkConfig.BaseURL != "https://gateway.example.com/custom" {
			t.Errorf("expected trimmed custom base URL, got %s", provider.networkConfig.BaseURL)
		}
		if provider.paths != legacyOpencodePaths {
			t.Errorf("expected legacy path layout for arbitrary custom base URL, got %+v", provider.paths)
		}
	})
}

func TestOpencodeBaseURLNormalizationAndPaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		baseURL     string
		wantBaseURL string
		wantPaths   opencodePaths
	}{
		{name: "canonical console with trailing slash", baseURL: "https://opencode.ai/inference/", wantBaseURL: "https://opencode.ai/inference", wantPaths: defaultOpencodePaths},
		{name: "canonical go with trailing slash", baseURL: "https://opencode.ai/inference/go/", wantBaseURL: "https://opencode.ai/inference/go", wantPaths: defaultOpencodePaths},
		{name: "custom base ending in inference", baseURL: "https://gateway.example.com/inference/", wantBaseURL: "https://gateway.example.com/inference", wantPaths: defaultOpencodePaths},
		{name: "custom base ending in inference/go", baseURL: "https://gateway.example.com/inference/go/", wantBaseURL: "https://gateway.example.com/inference/go", wantPaths: defaultOpencodePaths},
		{name: "legacy zen with trailing slash", baseURL: "https://opencode.ai/zen/", wantBaseURL: "https://opencode.ai/zen", wantPaths: legacyOpencodePaths},
		{name: "legacy go with trailing slash", baseURL: "https://opencode.ai/zen/go/", wantBaseURL: "https://opencode.ai/zen/go", wantPaths: legacyGoOpencodePaths},
		{name: "arbitrary custom proxy prefix with trailing slash", baseURL: "https://gateway.example.com/custom/", wantBaseURL: "https://gateway.example.com/custom", wantPaths: legacyOpencodePaths},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveOpencodePaths(tc.baseURL); got != tc.wantPaths {
				t.Errorf("resolveOpencodePaths(%q) = %+v, want %+v", tc.baseURL, got, tc.wantPaths)
			}
			config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: tc.baseURL}}
			config.CheckAndSetDefaults()
			provider, err := NewOpencodeZenProvider(config, nil)
			if err != nil {
				t.Fatalf("NewOpencodeZenProvider failed: %v", err)
			}
			if provider.networkConfig.BaseURL != tc.wantBaseURL {
				t.Errorf("base URL = %q, want %q", provider.networkConfig.BaseURL, tc.wantBaseURL)
			}
			if provider.paths != tc.wantPaths {
				t.Errorf("paths = %+v, want %+v", provider.paths, tc.wantPaths)
			}
		})
	}

	t.Run("legacy go embeddings use canonical go base", func(t *testing.T) {
		provider := &opencodeProvider{paths: legacyGoOpencodePaths}
		if provider.paths.embeddingsBaseURL != opencodeGoInferenceBaseURL {
			t.Errorf("embeddings base URL = %q, want %q", provider.paths.embeddingsBaseURL, opencodeGoInferenceBaseURL)
		}
		if got := provider.embeddingURL(newTestOpencodeCtx(t, nil)); got != "https://opencode.ai/inference/go/openai/v1/embeddings" {
			t.Errorf("embeddingURL() = %q, want canonical Go embeddings URL", got)
		}
	})

	t.Run("legacy messages auth uses x-api-key", func(t *testing.T) {
		for name, paths := range map[string]opencodePaths{
			"legacy zen": legacyOpencodePaths,
			"legacy go":  legacyGoOpencodePaths,
		} {
			t.Run(name, func(t *testing.T) {
				provider := &opencodeProvider{paths: paths}
				key := schemas.Key{Value: *schemas.NewSecretVar("opencode-test-key")}
				headers := provider.anthropicHeaders(newTestOpencodeCtx(t, nil), key)
				if headers["x-api-key"] != "opencode-test-key" {
					t.Errorf("x-api-key = %q, want legacy key header", headers["x-api-key"])
				}
				if headers["anthropic-version"] != "2023-06-01" {
					t.Errorf("anthropic-version = %q, want 2023-06-01", headers["anthropic-version"])
				}
			})
		}
	})

	t.Run("canonical messages auth uses bearer only", func(t *testing.T) {
		provider := &opencodeProvider{paths: defaultOpencodePaths}
		key := schemas.Key{Value: *schemas.NewSecretVar("opencode-test-key")}
		headers := provider.anthropicHeaders(newTestOpencodeCtx(t, nil), key)
		if headers["Authorization"] != "Bearer opencode-test-key" {
			t.Errorf("Authorization = %q, want bearer key header", headers["Authorization"])
		}
		if _, hasLegacyKey := headers["x-api-key"]; hasLegacyKey {
			t.Error("canonical Messages request unexpectedly carried x-api-key")
		}
	})
}

// unsupportedOp represents an operation that opencodeProvider should reject.
type unsupportedOp struct {
	name        string
	requestType schemas.RequestType
	invoke      func(p *opencodeProvider) *schemas.BifrostError
}

// TestOpencodeUnsupportedOperations verifies that all unsupported operations return
// errors with the correct request type and provider key in the error details.
// Tests against both Zen and Go provider keys to ensure GetProviderKey() is used consistently.
func TestOpencodeUnsupportedOperations(t *testing.T) {
	providers := []struct {
		name string
		key  schemas.ModelProvider
	}{
		{name: "Zen", key: schemas.OpencodeZen},
		{name: "Go", key: schemas.OpencodeGo},
	}

	cases := []unsupportedOp{
		{name: "TextCompletion", requestType: schemas.TextCompletionRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.TextCompletion(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "TextCompletionStream", requestType: schemas.TextCompletionStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.TextCompletionStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "Rerank", requestType: schemas.RerankRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.Rerank(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "OCR", requestType: schemas.OCRRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.OCR(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "Speech", requestType: schemas.SpeechRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.Speech(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "SpeechStream", requestType: schemas.SpeechStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.SpeechStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "Transcription", requestType: schemas.TranscriptionRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.Transcription(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "TranscriptionStream", requestType: schemas.TranscriptionStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.TranscriptionStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ImageGeneration", requestType: schemas.ImageGenerationRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ImageGeneration(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ImageGenerationStream", requestType: schemas.ImageGenerationStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ImageGenerationStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ImageEdit", requestType: schemas.ImageEditRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ImageEdit(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ImageEditStream", requestType: schemas.ImageEditStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ImageEditStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ImageVariation", requestType: schemas.ImageVariationRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ImageVariation(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoGeneration", requestType: schemas.VideoGenerationRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoGeneration(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoRetrieve", requestType: schemas.VideoRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoRetrieve(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoDownload", requestType: schemas.VideoDownloadRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoDownload(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoDelete", requestType: schemas.VideoDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoDelete(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoList", requestType: schemas.VideoListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoList(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "VideoRemix", requestType: schemas.VideoRemixRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.VideoRemix(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "CountTokens", requestType: schemas.CountTokensRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CountTokens(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "Compaction", requestType: schemas.CompactionRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.Compaction(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "BatchCreate", requestType: schemas.BatchCreateRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchCreate(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "BatchList", requestType: schemas.BatchListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchList(nil, nil, nil)
			return err
		}},
		{name: "BatchRetrieve", requestType: schemas.BatchRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchRetrieve(nil, nil, nil)
			return err
		}},
		{name: "BatchCancel", requestType: schemas.BatchCancelRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchCancel(nil, nil, nil)
			return err
		}},
		{name: "BatchDelete", requestType: schemas.BatchDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchDelete(nil, nil, nil)
			return err
		}},
		{name: "BatchResults", requestType: schemas.BatchResultsRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.BatchResults(nil, nil, nil)
			return err
		}},
		{name: "FileUpload", requestType: schemas.FileUploadRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.FileUpload(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "FileList", requestType: schemas.FileListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.FileList(nil, nil, nil)
			return err
		}},
		{name: "FileRetrieve", requestType: schemas.FileRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.FileRetrieve(nil, nil, nil)
			return err
		}},
		{name: "FileDelete", requestType: schemas.FileDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.FileDelete(nil, nil, nil)
			return err
		}},
		{name: "FileContent", requestType: schemas.FileContentRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.FileContent(nil, nil, nil)
			return err
		}},
		{name: "ContainerCreate", requestType: schemas.ContainerCreateRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerCreate(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ContainerList", requestType: schemas.ContainerListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerList(nil, nil, nil)
			return err
		}},
		{name: "ContainerRetrieve", requestType: schemas.ContainerRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerRetrieve(nil, nil, nil)
			return err
		}},
		{name: "ContainerDelete", requestType: schemas.ContainerDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerDelete(nil, nil, nil)
			return err
		}},
		{name: "ContainerFileCreate", requestType: schemas.ContainerFileCreateRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerFileCreate(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "ContainerFileList", requestType: schemas.ContainerFileListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerFileList(nil, nil, nil)
			return err
		}},
		{name: "ContainerFileRetrieve", requestType: schemas.ContainerFileRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerFileRetrieve(nil, nil, nil)
			return err
		}},
		{name: "ContainerFileContent", requestType: schemas.ContainerFileContentRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerFileContent(nil, nil, nil)
			return err
		}},
		{name: "ContainerFileDelete", requestType: schemas.ContainerFileDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.ContainerFileDelete(nil, nil, nil)
			return err
		}},
		{name: "Passthrough", requestType: schemas.PassthroughRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.Passthrough(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "PassthroughStream", requestType: schemas.PassthroughStreamRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.PassthroughStream(nil, nil, nil, schemas.Key{}, nil)
			return err
		}},
		{name: "CachedContentCreate", requestType: schemas.CachedContentCreateRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CachedContentCreate(nil, schemas.Key{}, nil)
			return err
		}},
		{name: "CachedContentList", requestType: schemas.CachedContentListRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CachedContentList(nil, nil, nil)
			return err
		}},
		{name: "CachedContentRetrieve", requestType: schemas.CachedContentRetrieveRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CachedContentRetrieve(nil, nil, nil)
			return err
		}},
		{name: "CachedContentUpdate", requestType: schemas.CachedContentUpdateRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CachedContentUpdate(nil, nil, nil)
			return err
		}},
		{name: "CachedContentDelete", requestType: schemas.CachedContentDeleteRequest, invoke: func(p *opencodeProvider) *schemas.BifrostError {
			_, err := p.CachedContentDelete(nil, nil, nil)
			return err
		}},
	}

	for _, provider := range providers {
		p := &opencodeProvider{providerKey: provider.key}

		for _, tc := range cases {
			t.Run(provider.name+"/"+tc.name, func(t *testing.T) {
				err := tc.invoke(p)
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if err.Error == nil {
					t.Fatal("expected Error field, got nil")
				}
				wantMsg := string(tc.requestType) + " is not supported by " + string(provider.key) + " provider"
				if err.Error.Message != wantMsg {
					t.Errorf("Error.Message = %q, want %q", err.Error.Message, wantMsg)
				}
				if err.ExtraFields.Provider != provider.key {
					t.Errorf("ExtraFields.Provider = %q, want %q", err.ExtraFields.Provider, provider.key)
				}
				if err.ExtraFields.RequestType != tc.requestType {
					t.Errorf("ExtraFields.RequestType = %q, want %q", err.ExtraFields.RequestType, tc.requestType)
				}
			})
		}
	}
}

// TestOpencodeResponsesRouting verifies that OpenAI Responses requests on both
// gateways use the canonical native /openai/v1/responses endpoint for
// non-streaming and streaming calls.
func TestOpencodeResponsesRouting(t *testing.T) {
	const (
		model     = "opencode-test-model"
		apiKey    = "opencode-test-key"
		inputText = "exercise responses routing"
	)

	for _, tc := range []struct {
		name        string
		providerKey schemas.ModelProvider
		basePath    string
		newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error)
	}{
		{name: "Zen", providerKey: schemas.OpencodeZen, basePath: "/inference", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeZenProvider(config, nil)
		}},
		{name: "Go", providerKey: schemas.OpencodeGo, basePath: "/inference/go", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeGoProvider(config, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectedPath := tc.basePath + "/openai/v1/responses"

			type capturedRequest struct {
				method        string
				path          string
				authorization string
				body          map[string]any
			}

			var (
				mu       sync.Mutex
				captures []capturedRequest
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				captures = append(captures, capturedRequest{
					method:        r.Method,
					path:          r.URL.Path,
					authorization: r.Header.Get("Authorization"),
					body:          payload,
				})
				mu.Unlock()

				if streaming, _ := payload["stream"].(bool); streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, wireResponsesSSE)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, wireResponsesJSON)
			}))
			defer server.Close()

			provider, err := tc.newProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{
					BaseURL:                        server.URL + tc.basePath,
					DefaultRequestTimeoutInSeconds: 10,
				},
			})
			if err != nil {
				t.Fatalf("new provider: %v", err)
			}

			newRequest := func() *schemas.BifrostResponsesRequest {
				return &schemas.BifrostResponsesRequest{
					Provider: tc.providerKey,
					Model:    model,
					Input: []schemas.ResponsesMessage{{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(inputText)},
					}},
				}
			}
			key := schemas.Key{Value: *schemas.NewSecretVar(apiKey)}

			ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")
			response, bifrostErr := provider.Responses(ctx, key, newRequest())
			if bifrostErr != nil {
				t.Fatalf("Responses: %v", bifrostErr)
			}
			if response == nil || response.ID == nil || *response.ID == "" {
				t.Fatalf("Responses returned %#v, want a response id", response)
			}

			streamCtx, streamCancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
			defer streamCancel()
			streamCtx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")
			stream, bifrostErr := provider.ResponsesStream(streamCtx, passthroughPostHookRunner, nil, key, newRequest())
			if bifrostErr != nil {
				t.Fatalf("ResponsesStream: %v", bifrostErr)
			}
			assertResponsesStreamCompleted(t, drainStream(t, stream), "resp_stream")

			mu.Lock()
			defer mu.Unlock()
			if len(captures) != 2 {
				t.Fatalf("upstream request count = %d, want 2", len(captures))
			}
			seenRegular, seenStreaming := false, false
			for _, capture := range captures {
				if capture.method != http.MethodPost {
					t.Errorf("request method = %q, want %q", capture.method, http.MethodPost)
				}
				if capture.path != expectedPath {
					t.Errorf("request path = %q, want %q", capture.path, expectedPath)
				}
				if capture.authorization != "Bearer "+apiKey {
					t.Errorf("Authorization = %q, want %q", capture.authorization, "Bearer "+apiKey)
				}
				if gotModel, _ := capture.body["model"].(string); gotModel != model {
					t.Errorf("request model = %q, want %q", gotModel, model)
				}
				input, ok := capture.body["input"].([]any)
				if !ok || len(input) != 1 {
					t.Errorf("request input = %#v, want one input item", capture.body["input"])
				}
				if _, hasMessages := capture.body["messages"]; hasMessages {
					t.Errorf("request unexpectedly carried chat-completions messages: %#v", capture.body)
				}
				if streaming, _ := capture.body["stream"].(bool); streaming {
					seenStreaming = true
				} else {
					seenRegular = true
				}
			}
			if !seenRegular || !seenStreaming {
				t.Errorf("saw regular=%t streaming=%t requests, want both", seenRegular, seenStreaming)
			}
		})
	}
}

// TestOpencodeAnthropicMessagesRouting verifies that requests arriving through
// Bifrost's Anthropic Messages integration use the native upstream
// /anthropic/v1/messages endpoint, including streaming, auth, session, and API
// version headers.
func TestOpencodeAnthropicMessagesRouting(t *testing.T) {
	const (
		model     = "opencode-test-model"
		apiKey    = "opencode-test-key"
		inputText = "exercise anthropic messages routing"
	)

	for _, tc := range []struct {
		name        string
		providerKey schemas.ModelProvider
		basePath    string
		newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error)
	}{
		{name: "Zen", providerKey: schemas.OpencodeZen, basePath: "/inference", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeZenProvider(config, nil)
		}},
		{name: "Go", providerKey: schemas.OpencodeGo, basePath: "/inference/go", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeGoProvider(config, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectedPath := tc.basePath + "/anthropic/v1/messages"

			type capturedRequest struct {
				method           string
				path             string
				authorization    string
				xAPIKey          string
				anthropicVersion string
				opencodeSession  string
				body             map[string]any
			}

			var (
				mu       sync.Mutex
				captures []capturedRequest
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				captures = append(captures, capturedRequest{
					method:           r.Method,
					path:             r.URL.Path,
					authorization:    r.Header.Get("Authorization"),
					xAPIKey:          r.Header.Get("x-api-key"),
					anthropicVersion: r.Header.Get("anthropic-version"),
					opencodeSession:  r.Header.Get(OpencodeSessionHeader),
					body:             payload,
				})
				mu.Unlock()

				if streaming, _ := payload["stream"].(bool); streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, wireAnthropicSSE)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, wireAnthropicJSON)
			}))
			defer server.Close()

			provider, err := tc.newProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{
					BaseURL:                        server.URL + tc.basePath,
					DefaultRequestTimeoutInSeconds: 10,
				},
			})
			if err != nil {
				t.Fatalf("new provider: %v", err)
			}

			newRequest := func() *schemas.BifrostResponsesRequest {
				return &schemas.BifrostResponsesRequest{
					Provider: tc.providerKey,
					Model:    model,
					Input: []schemas.ResponsesMessage{{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(inputText)},
					}},
					Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(16)},
				}
			}
			key := schemas.Key{Value: *schemas.NewSecretVar(apiKey)}
			newCtx := func() *schemas.BifrostContext {
				ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
				t.Cleanup(cancel)
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, string(schemas.Anthropic))
				ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
				setOpencodeVirtualKey(ctx, "vk-1")
				return ctx
			}

			response, bifrostErr := provider.Responses(newCtx(), key, newRequest())
			if bifrostErr != nil {
				t.Fatalf("Responses: %v", bifrostErr)
			}
			if response == nil || response.ID == nil || *response.ID != wireAnthropicResponseID {
				t.Fatalf("Responses returned %#v, want response id %s", response, wireAnthropicResponseID)
			}

			stream, bifrostErr := provider.ResponsesStream(newCtx(), passthroughPostHookRunner, nil, key, newRequest())
			if bifrostErr != nil {
				t.Fatalf("ResponsesStream: %v", bifrostErr)
			}
			assertMessagesStreamCompleted(t, drainStream(t, stream), wireAnthropicStreamID, wireAnthropicText)

			mu.Lock()
			defer mu.Unlock()
			if len(captures) != 2 {
				t.Fatalf("upstream request count = %d, want 2", len(captures))
			}
			seenRegular, seenStreaming := false, false
			for _, capture := range captures {
				if capture.method != http.MethodPost {
					t.Errorf("request method = %q, want %q", capture.method, http.MethodPost)
				}
				if capture.path != expectedPath {
					t.Errorf("request path = %q, want %q", capture.path, expectedPath)
				}
				if capture.authorization != "Bearer "+apiKey {
					t.Errorf("Authorization = %q, want %q", capture.authorization, "Bearer "+apiKey)
				}
				if capture.xAPIKey != "" {
					t.Errorf("canonical Messages request carried x-api-key = %q, want none", capture.xAPIKey)
				}
				if capture.anthropicVersion != "2023-06-01" {
					t.Errorf("anthropic-version = %q, want %q", capture.anthropicVersion, "2023-06-01")
				}
				if capture.opencodeSession != "vk-1:client-sess-abc" {
					t.Errorf("x-opencode-session = %q, want %q", capture.opencodeSession, "vk-1:client-sess-abc")
				}
				if gotModel, _ := capture.body["model"].(string); gotModel != model {
					t.Errorf("request model = %q, want %q", gotModel, model)
				}
				if gotMaxTokens, _ := capture.body["max_tokens"].(float64); gotMaxTokens != 16 {
					t.Errorf("request max_tokens = %v, want 16", capture.body["max_tokens"])
				}
				messages, ok := capture.body["messages"].([]any)
				if !ok || len(messages) != 1 {
					t.Errorf("request messages = %#v, want one message", capture.body["messages"])
				}
				if streaming, _ := capture.body["stream"].(bool); streaming {
					seenStreaming = true
				} else {
					seenRegular = true
				}
			}
			if !seenRegular || !seenStreaming {
				t.Errorf("saw regular=%t streaming=%t requests, want both", seenRegular, seenStreaming)
			}
		})
	}
}

// TestOpencodeEmbeddingRouting verifies that embeddings on both gateways use
// the canonical native /openai/v1/embeddings endpoint with auth and session
// headers attached.
func TestOpencodeEmbeddingRouting(t *testing.T) {
	const (
		model  = "opencode-test-model"
		apiKey = "opencode-test-key"
	)
	for _, tc := range []struct {
		name        string
		providerKey schemas.ModelProvider
		basePath    string
		newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error)
	}{
		{name: "Zen", providerKey: schemas.OpencodeZen, basePath: "/inference", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeZenProvider(config, nil)
		}},
		{name: "Go", providerKey: schemas.OpencodeGo, basePath: "/inference/go", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeGoProvider(config, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectedPath := tc.basePath + "/openai/v1/embeddings"

			type capturedRequest struct {
				method          string
				path            string
				authorization   string
				opencodeSession string
				body            map[string]any
			}
			var (
				mu       sync.Mutex
				captures []capturedRequest
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				captures = append(captures, capturedRequest{
					method:          r.Method,
					path:            r.URL.Path,
					authorization:   r.Header.Get("Authorization"),
					opencodeSession: r.Header.Get(OpencodeSessionHeader),
					body:            payload,
				})
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, wireEmbeddingJSON)
			}))
			defer server.Close()

			provider, err := tc.newProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{
					BaseURL:                        server.URL + tc.basePath,
					DefaultRequestTimeoutInSeconds: 10,
				},
			})
			if err != nil {
				t.Fatalf("new provider: %v", err)
			}

			ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
			setOpencodeVirtualKey(ctx, "vk-1")

			key := schemas.Key{Value: *schemas.NewSecretVar(apiKey)}
			request := &schemas.BifrostEmbeddingRequest{
				Provider: tc.providerKey,
				Model:    model,
				Input: []schemas.EmbeddingInputItem{{
					Content: schemas.EmbeddingContent{{
						Type: schemas.EmbeddingContentPartTypeText,
						Text: schemas.Ptr("hello"),
					}},
				}},
			}
			response, bifrostErr := provider.Embedding(ctx, key, request)
			if bifrostErr != nil {
				t.Fatalf("Embedding: %v", bifrostErr)
			}
			if response == nil || len(response.Data) != 1 {
				t.Fatalf("Embedding returned %#v, want one embedding", response)
			}
			if got := len(response.Data[0].Embedding.EmbeddingArray); got != 2 {
				t.Errorf("embedding vector length = %d, want 2", got)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(captures) != 1 {
				t.Fatalf("upstream request count = %d, want 1", len(captures))
			}
			capture := captures[0]
			if capture.method != http.MethodPost {
				t.Errorf("request method = %q, want %q", capture.method, http.MethodPost)
			}
			if capture.path != expectedPath {
				t.Errorf("request path = %q, want %q", capture.path, expectedPath)
			}
			if capture.authorization != "Bearer "+apiKey {
				t.Errorf("Authorization = %q, want %q", capture.authorization, "Bearer "+apiKey)
			}
			if capture.opencodeSession != "vk-1:client-sess-abc" {
				t.Errorf("x-opencode-session = %q, want %q", capture.opencodeSession, "vk-1:client-sess-abc")
			}
			if gotModel, _ := capture.body["model"].(string); gotModel != model {
				t.Errorf("request model = %q, want %q", gotModel, model)
			}
			if _, ok := capture.body["input"]; !ok {
				t.Errorf("request body missing input: %#v", capture.body)
			}
		})
	}
}

const (
	wireTestModel           = "opencode-test-model"
	wireTestAPIKey          = "opencode-test-key"
	wireAnthropicResponseID = "msg_regular"
	wireAnthropicStreamID   = "msg_stream"
	wireAnthropicText       = "hi"
)

// passthroughPostHookRunner is a no-op PostHookRunner used by streaming wire
// tests; the real pipeline is not exercised here.
func passthroughPostHookRunner(_ *schemas.BifrostContext, result *schemas.BifrostResponse, _ *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, nil
}

// opencodeOp identifies one provider operation to drive against the mock
// upstream.
type opencodeOp string

const (
	opChat            opencodeOp = "chat"
	opResponses       opencodeOp = "responses"
	opMessages        opencodeOp = "messages"
	opEmbedding       opencodeOp = "embedding"
	opChatStream      opencodeOp = "chat-stream"
	opResponsesStream opencodeOp = "responses-stream"
	opMessagesStream  opencodeOp = "messages-stream"
	opListModels      opencodeOp = "list-models"
)

var (
	wireChatJSON = `{"id":"chatcmpl-test","object":"chat.completion","model":"` + wireTestModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	wireChatSSE  = "data: " + `{"id":"chatcmpl-stream","object":"chat.completion.chunk","model":"` + wireTestModel + `","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}` + "\n\n" +
		"data: " + `{"id":"chatcmpl-stream","object":"chat.completion.chunk","model":"` + wireTestModel + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: " + `{"id":"chatcmpl-stream","object":"chat.completion.chunk","model":"` + wireTestModel + `","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n"
	wireResponsesJSON = `{"id":"resp_regular","object":"response","model":"` + wireTestModel + `","output":[]}`
	wireResponsesSSE  = "data: " + `{"type":"response.completed","sequence_number":1,"response":{"id":"resp_stream","object":"response","model":"` + wireTestModel + `","output":[]}}` + "\n\n"
	wireEmbeddingJSON = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"` + wireTestModel + `","usage":{"prompt_tokens":2,"total_tokens":2}}`
	wireAnthropicJSON = wireAnthropicResponseJSON(wireAnthropicResponseID, wireTestModel, wireAnthropicText)
	wireAnthropicSSE  = wireAnthropicSSEFixture(wireAnthropicStreamID, wireTestModel, wireAnthropicText)
)

func wireAnthropicResponseJSON(id, model, text string) string {
	return fmt.Sprintf(`{"id":%q,"type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`, id, model, text)
}

func wireAnthropicSSEFixture(id, model, text string) string {
	return "event: message_start\n" +
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":%q,"type":"message","role":"assistant","model":%q,"content":[],"stop_reason":null,"usage":{"input_tokens":2,"output_tokens":0}}}`, id, model) + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text) + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

// wireCapture is a single request observed by the mock upstream.
type wireCapture struct {
	method          string
	path            string
	opencodeSession string
	staticProbe     string
}

// newOpencodeWireCtx builds a BifrostContext carrying the request headers the
// HTTP transport would have captured under BifrostContextKeyRequestHeaders.
func newOpencodeWireCtx(t *testing.T, requestHeaders map[string]string) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	if len(requestHeaders) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, requestHeaders)
	}
	return ctx
}

// setOpencodeVirtualKey mimics a governed request: the transport stores the
// virtual key secret under BifrostContextKeyVirtualKey and the governance plugin
// resolves its ID onto the request's Grant identity. The secret is derived from
// the ID so tests can assert it never reaches the wire.
func setOpencodeVirtualKey(ctx *schemas.BifrostContext, id string) {
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, opencodeVirtualKeySecret(id))
	ctx.SetGrant(&opencodeStubGrant{identity: &opencodeStubIdentity{virtualKeyID: id}})
}

// opencodeStubIdentity settles only which virtual key the request is attributed
// to; everything else answers as unknown.
type opencodeStubIdentity struct {
	virtualKeyID string
}

func (i *opencodeStubIdentity) Credential() schemas.Credential { return schemas.Credential{} }
func (i *opencodeStubIdentity) Presented() bool                { return i.virtualKeyID != "" }
func (i *opencodeStubIdentity) User() *schemas.UserRef         { return nil }
func (i *opencodeStubIdentity) VirtualKey() *schemas.EntityRef {
	if i.virtualKeyID == "" {
		return nil
	}
	return &schemas.EntityRef{ID: i.virtualKeyID}
}
func (i *opencodeStubIdentity) Teams() []schemas.EntityRef         { return nil }
func (i *opencodeStubIdentity) Customers() []schemas.EntityRef     { return nil }
func (i *opencodeStubIdentity) BusinessUnits() []schemas.EntityRef { return nil }
func (i *opencodeStubIdentity) Project() *schemas.EntityRef        { return nil }

// opencodeStubGrant carries only an identity, which is all session namespacing reads.
type opencodeStubGrant struct {
	identity schemas.Identity
}

func (g *opencodeStubGrant) Identity() schemas.Identity          { return g.identity }
func (g *opencodeStubGrant) Access() schemas.Access              { return nil }
func (g *opencodeStubGrant) Limits() schemas.Limits              { return nil }
func (g *opencodeStubGrant) SetIdentity(i schemas.Identity) bool { g.identity = i; return i != nil }
func (g *opencodeStubGrant) SetAccess(schemas.Access) bool       { return false }
func (g *opencodeStubGrant) SetLimits(schemas.Limits) bool       { return false }

// opencodeVirtualKeySecret is the fake virtual key value paired with id.
func opencodeVirtualKeySecret(id string) string {
	return "sk-bf-secret-" + id
}

// newWireChatRequest builds a minimal user chat completion request for the given
// provider, used by the wire tests to drive inference against the mock upstream.
func newWireChatRequest(providerKey schemas.ModelProvider) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: providerKey,
		Model:    wireTestModel,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
	}
}

// newWireResponsesRequest builds a minimal user Responses API request for the
// given provider, used by the wire tests to drive inference against the mock
// upstream.
func newWireResponsesRequest(providerKey schemas.ModelProvider) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: providerKey,
		Model:    wireTestModel,
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
	}
}

// newWireMessagesRequest builds a minimal Anthropic Messages request shape for
// the wire tests; max_tokens is required by the Anthropic Messages endpoint.
func newWireMessagesRequest(providerKey schemas.ModelProvider) *schemas.BifrostResponsesRequest {
	request := newWireResponsesRequest(providerKey)
	request.Params = &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(16)}
	return request
}

// newWireEmbeddingRequest builds a minimal user embedding request for the wire
// tests.
func newWireEmbeddingRequest(providerKey schemas.ModelProvider) *schemas.BifrostEmbeddingRequest {
	return &schemas.BifrostEmbeddingRequest{
		Provider: providerKey,
		Model:    wireTestModel,
		Input: []schemas.EmbeddingInputItem{{
			Content: schemas.EmbeddingContent{{
				Type: schemas.EmbeddingContentPartTypeText,
				Text: schemas.Ptr("hello"),
			}},
		}},
	}
}

// drainStream consumes a stream channel to completion, failing the test on
// any error chunk, and returns the chunks for assertions.
func drainStream(t *testing.T, ch chan *schemas.BifrostStreamChunk) []*schemas.BifrostStreamChunk {
	t.Helper()
	var chunks []*schemas.BifrostStreamChunk
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			t.Fatalf("stream emitted error chunk: %s", chunk.BifrostError.GetErrorString())
		}
		chunks = append(chunks, chunk)
	}
	if len(chunks) == 0 {
		t.Fatal("stream completed without emitting any chunks")
	}
	return chunks
}

func assertResponsesStreamCompleted(t *testing.T, chunks []*schemas.BifrostStreamChunk, wantID string) {
	t.Helper()
	var (
		gotID    string
		terminal bool
	)
	for _, chunk := range chunks {
		event := chunk.BifrostResponsesStreamResponse
		if event == nil || event.Type != schemas.ResponsesStreamResponseTypeCompleted {
			continue
		}
		terminal = true
		if event.Response != nil && event.Response.ID != nil {
			gotID = *event.Response.ID
		}
	}
	if !terminal {
		t.Fatalf("stream emitted no %s terminal event", schemas.ResponsesStreamResponseTypeCompleted)
	}
	if gotID != wantID {
		t.Errorf("completed response ID = %q, want %q", gotID, wantID)
	}
}

func assertMessagesStreamCompleted(t *testing.T, chunks []*schemas.BifrostStreamChunk, wantID, wantText string) {
	t.Helper()
	var (
		gotID        string
		terminal     bool
		messageDelta bool
		text         strings.Builder
	)
	for _, chunk := range chunks {
		event := chunk.BifrostResponsesStreamResponse
		if event == nil {
			continue
		}
		switch event.Type {
		case schemas.ResponsesStreamResponseTypeOutputTextDelta:
			if event.Delta != nil {
				text.WriteString(*event.Delta)
			}
		case schemas.ResponsesStreamResponseType("message_delta"):
			messageDelta = true
		case schemas.ResponsesStreamResponseTypeCompleted:
			terminal = true
			if event.Response != nil && event.Response.ID != nil {
				gotID = *event.Response.ID
			}
		}
	}
	if !messageDelta {
		t.Error("stream emitted no message_delta event")
	}
	if !terminal {
		t.Fatal("stream emitted no response.completed terminal event")
	}
	if gotID != wantID {
		t.Errorf("completed response ID = %q, want %q", gotID, wantID)
	}
	if text.String() != wantText {
		t.Errorf("streamed text deltas = %q, want %q", text.String(), wantText)
	}
}

// runOpencodeOp drives a single provider operation against the mock upstream
// and fails the test if it errors or produces no response.
func runOpencodeOp(t *testing.T, provider *opencodeProvider, ctx *schemas.BifrostContext, key schemas.Key, op opencodeOp) {
	t.Helper()
	switch op {
	case opChat:
		response, bifrostErr := provider.ChatCompletion(ctx, key, newWireChatRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("ChatCompletion: %v", bifrostErr)
		}
		if response == nil || response.ID != "chatcmpl-test" {
			t.Fatalf("ChatCompletion returned %#v, want response id chatcmpl-test", response)
		}
	case opResponses:
		response, bifrostErr := provider.Responses(ctx, key, newWireResponsesRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("Responses: %v", bifrostErr)
		}
		if response == nil || response.ID == nil || *response.ID != "resp_regular" {
			t.Fatalf("Responses returned %#v, want response id resp_regular", response)
		}
	case opMessages:
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, string(schemas.Anthropic))
		response, bifrostErr := provider.Responses(ctx, key, newWireMessagesRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("Responses (messages): %v", bifrostErr)
		}
		if response == nil || response.ID == nil || *response.ID != "msg_regular" {
			t.Fatalf("Responses (messages) returned %#v, want response id msg_regular", response)
		}
	case opEmbedding:
		response, bifrostErr := provider.Embedding(ctx, key, newWireEmbeddingRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("Embedding: %v", bifrostErr)
		}
		if response == nil || len(response.Data) != 1 {
			t.Fatalf("Embedding returned %#v, want one embedding", response)
		}
	case opChatStream:
		ch, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHookRunner, nil, key, newWireChatRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %v", bifrostErr)
		}
		drainStream(t, ch)
	case opResponsesStream:
		ch, bifrostErr := provider.ResponsesStream(ctx, passthroughPostHookRunner, nil, key, newWireResponsesRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("ResponsesStream: %v", bifrostErr)
		}
		assertResponsesStreamCompleted(t, drainStream(t, ch), "resp_stream")
	case opMessagesStream:
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, string(schemas.Anthropic))
		ch, bifrostErr := provider.ResponsesStream(ctx, passthroughPostHookRunner, nil, key, newWireMessagesRequest(provider.providerKey))
		if bifrostErr != nil {
			t.Fatalf("ResponsesStream (messages): %v", bifrostErr)
		}
		assertMessagesStreamCompleted(t, drainStream(t, ch), wireAnthropicStreamID, wireAnthropicText)
	case opListModels:
		response, bifrostErr := provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
		if bifrostErr != nil {
			t.Fatalf("ListModels: %v", bifrostErr)
		}
		if response == nil {
			t.Fatal("ListModels returned nil response")
		}
	default:
		t.Fatalf("unknown op %q", op)
	}
}

// newOpencodeWireProvider starts a mock upstream and returns a provider
// pointed at it plus a capture function the test can read after driving ops.
// configMutate, when given, is applied to the provider config before the
// provider is constructed (used to inject static ExtraHeaders).
func newOpencodeWireProvider(t *testing.T, newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error), configMutate ...func(*schemas.ProviderConfig)) (*opencodeProvider, func() []wireCapture) {
	t.Helper()

	var (
		mu       sync.Mutex
		captures []wireCapture
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// GET requests (ListModels) carry no body.
		var payload map[string]any
		if len(body) > 0 {
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		mu.Lock()
		captures = append(captures, wireCapture{
			method:          r.Method,
			path:            r.URL.Path,
			opencodeSession: r.Header.Get(OpencodeSessionHeader),
			staticProbe:     r.Header.Get("X-Static-Probe"),
		})
		mu.Unlock()

		switch requestPath := strings.TrimPrefix(r.URL.Path, "/inference"); {
		case requestPath == "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[]}`)
		case requestPath == "/openai/v1/chat/completions":
			if streaming, _ := payload["stream"].(bool); streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireChatSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireChatJSON)
		case requestPath == "/openai/v1/responses":
			if streaming, _ := payload["stream"].(bool); streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireResponsesSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireResponsesJSON)
		case requestPath == "/anthropic/v1/messages":
			if streaming, _ := payload["stream"].(bool); streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireAnthropicSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireAnthropicJSON)
		case requestPath == "/openai/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireEmbeddingJSON)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	config := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/inference",
			DefaultRequestTimeoutInSeconds: 10,
		},
	}
	if len(configMutate) > 0 && configMutate[0] != nil {
		configMutate[0](config)
	}
	provider, err := newProvider(config)
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	return provider, func() []wireCapture {
		mu.Lock()
		defer mu.Unlock()
		return append([]wireCapture(nil), captures...)
	}
}

type opencodeWireRequest struct {
	method           string
	path             string
	host             string
	authorization    string
	xAPIKey          string
	anthropicVersion string
	opencodeSession  string
	body             map[string]any
}

// newOpencodeMockServer starts a local upstream that responds with the wire
// fixtures based on the request path suffix and records the full request path,
// host, headers, and JSON body. useTLS lets tests intercept official https
// base URLs through a custom dialer.
func newOpencodeMockServer(t *testing.T, useTLS bool) (*httptest.Server, func() []opencodeWireRequest) {
	t.Helper()
	var (
		mu       sync.Mutex
		captures []opencodeWireRequest
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var payload map[string]any
		if len(body) > 0 {
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		mu.Lock()
		captures = append(captures, opencodeWireRequest{
			method:           r.Method,
			path:             r.URL.Path,
			host:             r.Host,
			authorization:    r.Header.Get("Authorization"),
			xAPIKey:          r.Header.Get("x-api-key"),
			anthropicVersion: r.Header.Get("anthropic-version"),
			opencodeSession:  r.Header.Get(OpencodeSessionHeader),
			body:             payload,
		})
		mu.Unlock()

		streaming, _ := payload["stream"].(bool)
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[]}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			if streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireChatSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireChatJSON)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			if streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireResponsesSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireResponsesJSON)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			if streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, wireAnthropicSSE)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireAnthropicJSON)
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, wireEmbeddingJSON)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	})
	var server *httptest.Server
	if useTLS {
		server = httptest.NewTLSServer(handler)
	} else {
		server = httptest.NewServer(handler)
	}
	t.Cleanup(server.Close)
	return server, func() []opencodeWireRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]opencodeWireRequest(nil), captures...)
	}
}

// newOpencodeProviderWithBaseURL constructs a provider with baseURL (or the
// provider default when empty). When tlsServer is non-nil, requests to an
// official https host are dialed to the local TLS mock server instead.
func newOpencodeProviderWithBaseURL(t *testing.T, newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error), baseURL string, tlsServer *httptest.Server) *opencodeProvider {
	t.Helper()
	config := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        baseURL,
			DefaultRequestTimeoutInSeconds: 10,
		},
	}
	provider, err := newProvider(config)
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	if tlsServer != nil {
		dial := func(string) (net.Conn, error) {
			return net.Dial("tcp", tlsServer.Listener.Addr().String())
		}
		provider.client = &fasthttp.Client{Dial: dial, TLSConfig: &tls.Config{InsecureSkipVerify: true}}
		provider.streamingClient = &fasthttp.Client{Dial: dial, TLSConfig: &tls.Config{InsecureSkipVerify: true}}
	}
	return provider
}

// TestOpencodeArbitraryCustomProxyPrefixWire verifies that an arbitrary custom
// proxy base URL keeps the legacy /v1/... path layout rather than switching to
// the canonical /openai/v1 and /anthropic/v1 prefixes.
func TestOpencodeArbitraryCustomProxyPrefixWire(t *testing.T) {
	server, captures := newOpencodeMockServer(t, false)
	provider := newOpencodeProviderWithBaseURL(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
		return NewOpencodeZenProvider(config, nil)
	}, server.URL+"/custom/", nil)

	if provider.networkConfig.BaseURL != server.URL+"/custom" {
		t.Fatalf("base URL = %q, want %q", provider.networkConfig.BaseURL, server.URL+"/custom")
	}
	if provider.paths != legacyOpencodePaths {
		t.Fatalf("paths = %+v, want legacy paths", provider.paths)
	}

	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	for _, op := range []opencodeOp{opChat, opResponses, opMessages, opEmbedding} {
		ctx := newOpencodeWireCtx(t, nil)
		runOpencodeOp(t, provider, ctx, key, op)
	}

	wantPaths := []string{
		"/custom/v1/chat/completions",
		"/custom/v1/responses",
		"/custom/v1/messages",
		"/custom/v1/embeddings",
	}
	got := captures()
	if len(got) != len(wantPaths) {
		t.Fatalf("upstream request count = %d, want %d (captures: %+v)", len(got), len(wantPaths), got)
	}
	for i, wantPath := range wantPaths {
		req := got[i]
		if req.method != http.MethodPost {
			t.Errorf("request %d method = %q, want %q", i, req.method, http.MethodPost)
		}
		if req.path != wantPath {
			t.Errorf("request %d path = %q, want %q", i, req.path, wantPath)
		}
		if req.authorization != "Bearer "+wireTestAPIKey {
			t.Errorf("request %d Authorization = %q, want bearer key", i, req.authorization)
		}
		if strings.HasSuffix(wantPath, "/messages") && req.xAPIKey != wireTestAPIKey {
			t.Errorf("request %d x-api-key = %q, want legacy key header", i, req.xAPIKey)
		}
	}
}

// TestOpencodeLegacyGoTrailingSlashWire verifies that the legacy Go base URL
// with a trailing slash is normalized and keeps the legacy /zen/go/v1 paths.
func TestOpencodeLegacyGoTrailingSlashWire(t *testing.T) {
	server, captures := newOpencodeMockServer(t, true)
	provider := newOpencodeProviderWithBaseURL(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
		return NewOpencodeGoProvider(config, nil)
	}, "https://opencode.ai/zen/go/", server)

	if provider.networkConfig.BaseURL != "https://opencode.ai/zen/go" {
		t.Fatalf("base URL = %q, want trailing slash trimmed", provider.networkConfig.BaseURL)
	}
	if provider.paths != legacyGoOpencodePaths {
		t.Fatalf("paths = %+v, want legacy Go paths", provider.paths)
	}

	ctx := newOpencodeWireCtx(t, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	response, bifrostErr := provider.ChatCompletion(ctx, key, newWireChatRequest(schemas.OpencodeGo))
	if bifrostErr != nil {
		t.Fatalf("ChatCompletion: %v", bifrostErr)
	}
	if response == nil || response.ID != "chatcmpl-test" {
		t.Fatalf("ChatCompletion returned %#v, want response id chatcmpl-test", response)
	}

	got := captures()
	if len(got) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(got))
	}
	if got[0].path != "/zen/go/v1/chat/completions" {
		t.Errorf("request path = %q, want /zen/go/v1/chat/completions", got[0].path)
	}
	if got[0].host != "opencode.ai" {
		t.Errorf("request host = %q, want opencode.ai", got[0].host)
	}
	if got[0].authorization != "Bearer "+wireTestAPIKey {
		t.Errorf("Authorization = %q, want %q", got[0].authorization, "Bearer "+wireTestAPIKey)
	}
}

// TestOpencodeLegacyGoEmbeddingWire verifies the legacy Go base URL override
// routes embeddings to the valid canonical Go embeddings endpoint instead of
// the 404ing legacy /zen/go/v1/embeddings path.
func TestOpencodeLegacyGoEmbeddingWire(t *testing.T) {
	server, captures := newOpencodeMockServer(t, true)
	provider := newOpencodeProviderWithBaseURL(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
		return NewOpencodeGoProvider(config, nil)
	}, "https://opencode.ai/zen/go/", server)

	ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
	setOpencodeVirtualKey(ctx, "vk-1")
	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	response, bifrostErr := provider.Embedding(ctx, key, newWireEmbeddingRequest(schemas.OpencodeGo))
	if bifrostErr != nil {
		t.Fatalf("Embedding: %v", bifrostErr)
	}
	if response == nil || len(response.Data) != 1 {
		t.Fatalf("Embedding returned %#v, want one embedding", response)
	}

	got := captures()
	if len(got) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(got))
	}
	if got[0].path != "/inference/go/openai/v1/embeddings" {
		t.Errorf("request path = %q, want /inference/go/openai/v1/embeddings", got[0].path)
	}
	if got[0].host != "opencode.ai" {
		t.Errorf("request host = %q, want opencode.ai", got[0].host)
	}
	if got[0].authorization != "Bearer "+wireTestAPIKey {
		t.Errorf("Authorization = %q, want %q", got[0].authorization, "Bearer "+wireTestAPIKey)
	}
	if got[0].opencodeSession != "vk-1:client-sess-abc" {
		t.Errorf("x-opencode-session = %q, want %q", got[0].opencodeSession, "vk-1:client-sess-abc")
	}
}

// TestOpencodeLegacyMessagesWireAPIKeyAuth verifies that legacy Messages
// requests send x-api-key and anthropic-version on the wire alongside the
// resolved session header.
func TestOpencodeLegacyMessagesWireAPIKeyAuth(t *testing.T) {
	server, captures := newOpencodeMockServer(t, true)
	provider := newOpencodeProviderWithBaseURL(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
		return NewOpencodeZenProvider(config, nil)
	}, "https://opencode.ai/zen/", server)

	ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, string(schemas.Anthropic))
	setOpencodeVirtualKey(ctx, "vk-1")
	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	response, bifrostErr := provider.Responses(ctx, key, newWireMessagesRequest(schemas.OpencodeZen))
	if bifrostErr != nil {
		t.Fatalf("Responses: %v", bifrostErr)
	}
	if response == nil || response.ID == nil || *response.ID != wireAnthropicResponseID {
		t.Fatalf("Responses returned %#v, want response id %s", response, wireAnthropicResponseID)
	}

	got := captures()
	if len(got) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(got))
	}
	req := got[0]
	if req.path != "/zen/v1/messages" {
		t.Errorf("request path = %q, want /zen/v1/messages", req.path)
	}
	if req.host != "opencode.ai" {
		t.Errorf("request host = %q, want opencode.ai", req.host)
	}
	if req.xAPIKey != wireTestAPIKey {
		t.Errorf("x-api-key = %q, want %q", req.xAPIKey, wireTestAPIKey)
	}
	if req.anthropicVersion != "2023-06-01" {
		t.Errorf("anthropic-version = %q, want 2023-06-01", req.anthropicVersion)
	}
	if req.authorization != "Bearer "+wireTestAPIKey {
		t.Errorf("Authorization = %q, want %q", req.authorization, "Bearer "+wireTestAPIKey)
	}
	if req.opencodeSession != "vk-1:client-sess-abc" {
		t.Errorf("x-opencode-session = %q, want %q", req.opencodeSession, "vk-1:client-sess-abc")
	}
}

// TestOpencodeProviderPrefixedModelThroughAnthropicConversion verifies a
// provider-prefixed model sent through Bifrost's Anthropic Messages conversion
// resolves to the provider and keeps the unprefixed model on the native
// Messages wire request.
func TestOpencodeProviderPrefixedModelThroughAnthropicConversion(t *testing.T) {
	server, captures := newOpencodeMockServer(t, true)
	provider := newOpencodeProviderWithBaseURL(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
		return NewOpencodeZenProvider(config, nil)
	}, "", server)

	ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, string(schemas.Anthropic))
	setOpencodeVirtualKey(ctx, "vk-1")

	anthropicRequest := &anthropic.AnthropicMessageRequest{
		Model:     "opencode-zen/claude-sonnet-4-6",
		MaxTokens: 16,
		Messages: []anthropic.AnthropicMessage{{
			Role:    anthropic.AnthropicMessageRoleUser,
			Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hello from anthropic")},
		}},
	}
	bifrostRequest := anthropicRequest.ToBifrostResponsesRequest(ctx)
	if bifrostRequest.Provider != schemas.OpencodeZen {
		t.Fatalf("converted provider = %q, want %q", bifrostRequest.Provider, schemas.OpencodeZen)
	}
	if bifrostRequest.Model != "claude-sonnet-4-6" {
		t.Fatalf("converted model = %q, want claude-sonnet-4-6", bifrostRequest.Model)
	}

	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	response, bifrostErr := provider.Responses(ctx, key, bifrostRequest)
	if bifrostErr != nil {
		t.Fatalf("Responses: %v", bifrostErr)
	}
	if response == nil || response.ID == nil || *response.ID != wireAnthropicResponseID {
		t.Fatalf("Responses returned %#v, want response id %s", response, wireAnthropicResponseID)
	}

	got := captures()
	if len(got) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(got))
	}
	req := got[0]
	if req.path != "/inference/anthropic/v1/messages" {
		t.Errorf("request path = %q, want /inference/anthropic/v1/messages", req.path)
	}
	if req.host != "opencode.ai" {
		t.Errorf("request host = %q, want opencode.ai", req.host)
	}
	if req.authorization != "Bearer "+wireTestAPIKey {
		t.Errorf("Authorization = %q, want %q", req.authorization, "Bearer "+wireTestAPIKey)
	}
	if req.xAPIKey != "" {
		t.Errorf("canonical Messages request carried x-api-key = %q, want none", req.xAPIKey)
	}
	if req.anthropicVersion != "2023-06-01" {
		t.Errorf("anthropic-version = %q, want 2023-06-01", req.anthropicVersion)
	}
	if req.opencodeSession != "vk-1:client-sess-abc" {
		t.Errorf("x-opencode-session = %q, want %q", req.opencodeSession, "vk-1:client-sess-abc")
	}
	if gotModel, _ := req.body["model"].(string); gotModel != "claude-sonnet-4-6" {
		t.Errorf("request model = %q, want claude-sonnet-4-6", gotModel)
	}
	if gotMaxTokens, _ := req.body["max_tokens"].(float64); gotMaxTokens != 16 {
		t.Errorf("request max_tokens = %v, want 16", req.body["max_tokens"])
	}
	if messages, ok := req.body["messages"].([]any); !ok || len(messages) != 1 {
		t.Errorf("request messages = %#v, want one message", req.body["messages"])
	}
}

var wireUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TestOpencodeSessionHeaderOnWire pins the upstream-visible x-opencode-session
// header for the OpenCode provider family across every inference path.
func TestOpencodeSessionHeaderOnWire(t *testing.T) {
	for _, tc := range []struct {
		name        string
		newProvider func(*schemas.ProviderConfig) (*opencodeProvider, error)
	}{
		{name: "Zen", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeZenProvider(config, nil)
		}},
		{name: "Go", newProvider: func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
			return NewOpencodeGoProvider(config, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// wantHeader is expected verbatim; when wantUUID is set the captured
			// value must be exactly "<wantHeader>:<UUID>".
			tests := []struct {
				name             string
				ops              []opencodeOp
				setupCtx         func(t *testing.T) *schemas.BifrostContext
				wantHeader       string
				wantHeaders      []string // per-op expectation, overrides wantHeader when set
				wantUUID         bool
				switchVirtualKey bool // re-set the virtual key to vk-2 for the second op
				configMutate     func(*schemas.ProviderConfig)
			}{
				{
					name: "client-sent header forwarded on every inference op",
					ops:  []opencodeOp{opChat, opResponses, opMessages, opEmbedding, opChatStream, opResponsesStream, opMessagesStream},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:client-sess-abc",
				},
				{
					name: "x-bf-session-id used when client header absent",
					ops:  []opencodeOp{opChat, opResponses, opChatStream, opResponsesStream},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, nil)
						ctx.SetValue(schemas.BifrostContextKeySessionID, "bf-sess-123")
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:bf-sess-123",
				},
				{
					name: "harness session id used when neither client header nor x-bf-session-id present",
					ops:  []opencodeOp{opChat, opResponses},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, nil)
						ctx.SetValue(schemas.BifrostContextKeySessionID, "harness-sess-42")
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:harness-sess-42",
				},
				{
					name: "synthesized UUID when no signal at all",
					ops:  []opencodeOp{opChat, opResponses, opMessages, opEmbedding, opChatStream, opResponsesStream, opMessagesStream},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, nil)
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1",
					wantUUID:   true,
				},
				{
					name: "poisoned client header never reaches the wire; fallback applies",
					ops:  []opencodeOp{opChat, opResponses},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "evil\r\nInjected: x"})
						ctx.SetValue(schemas.BifrostContextKeySessionID, "bf-sess-123")
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:bf-sess-123",
				},
				{
					name: "poisoned client header without fallback synthesizes a UUID",
					ops:  []opencodeOp{opChat},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "abc\x01def"})
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1",
					wantUUID:   true,
				},
				{
					name: "sessions from different virtual keys do not collide",
					ops:  []opencodeOp{opChat, opChat},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "shared-session"})
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeaders:      []string{"vk-1:shared-session", "vk-2:shared-session"},
					switchVirtualKey: true,
				},
				{
					name: "client x-bf-eh- forwarded session header cannot override the resolved one",
					ops:  []opencodeOp{opChat, opResponses, opChatStream, opResponsesStream},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
						ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{OpencodeSessionHeader: {"forged-unnamespaced"}})
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:client-sess-abc",
				},
				{
					name: "oversized client header is treated as absent",
					ops:  []opencodeOp{opChat},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: strings.Repeat("a", schemas.MaxSessionIDLength+1)})
						ctx.SetValue(schemas.BifrostContextKeySessionID, "bf-sess-123")
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:bf-sess-123",
				},
				{
					name: "virtual key value without a governance ID leaves the session unqualified",
					ops:  []opencodeOp{opChat, opChatStream},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
						ctx.SetValue(schemas.BifrostContextKeyVirtualKey, opencodeVirtualKeySecret("vk-1"))
						return ctx
					},
					wantHeader: "client-sess-abc",
				},
				{
					name: "resolved session beats case-variant static config header",
					ops:  []opencodeOp{opChat, opResponses, opChatStream, opResponsesStream},
					configMutate: func(config *schemas.ProviderConfig) {
						config.NetworkConfig.ExtraHeaders = schemas.NewSecretVarMap(map[string]string{
							"X-Opencode-Session": "static-sess",
							"Accept":             "application/json",
						})
					},
					setupCtx: func(t *testing.T) *schemas.BifrostContext {
						ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
						setOpencodeVirtualKey(ctx, "vk-1")
						return ctx
					},
					wantHeader: "vk-1:client-sess-abc",
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					provider, captures := newOpencodeWireProvider(t, tc.newProvider, tt.configMutate)
					key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}

					for i, op := range tt.ops {
						// A fresh context per op: the shared streaming handlers keep
						// per-stream state on the context, so reusing one context
						// across stream ops misbehaves (the existing
						// TestOpencodeResponsesRouting uses separate contexts too).
						ctx := tt.setupCtx(t)
						// Alternate the virtual key for the collision case: the
						// first call uses vk-1, the second vk-2.
						if i == 1 && tt.switchVirtualKey {
							setOpencodeVirtualKey(ctx, "vk-2")
						}
						runOpencodeOp(t, provider, ctx, key, op)
					}

					got := captures()
					if len(got) != len(tt.ops) {
						t.Fatalf("upstream request count = %d, want %d (captures: %+v)", len(got), len(tt.ops), got)
					}
					for i, capture := range got {
						if strings.HasSuffix(capture.path, "/v1/models") {
							t.Errorf("unexpected models request among inference ops: %+v", capture)
						}
						if strings.Contains(capture.opencodeSession, "sk-bf-") {
							t.Errorf("request %d x-opencode-session = %q leaks the virtual key value", i, capture.opencodeSession)
						}
						want := tt.wantHeader
						if len(tt.wantHeaders) > 0 {
							want = tt.wantHeaders[i]
						}
						if tt.wantUUID {
							wantPrefix := want + ":"
							if !strings.HasPrefix(capture.opencodeSession, wantPrefix) {
								t.Errorf("request %d x-opencode-session = %q, want %q prefix", i, capture.opencodeSession, wantPrefix)
							}
							if !wireUUIDRe.MatchString(strings.TrimPrefix(capture.opencodeSession, wantPrefix)) {
								t.Errorf("request %d x-opencode-session = %q, want a UUID after the namespace prefix", i, capture.opencodeSession)
							}
							continue
						}
						if capture.opencodeSession != want {
							t.Errorf("request %d x-opencode-session = %q, want %q", i, capture.opencodeSession, want)
						}
					}
				})
			}
		})
	}
}

// TestOpencodeSessionHeaderNotOnListModels pins that ListModels requests never
// carry the header, whether the client sent one or the provider config sets one
// statically under any case variant, while other static headers still go out.
func TestOpencodeSessionHeaderNotOnListModels(t *testing.T) {
	tests := []struct {
		name         string
		configMutate func(*schemas.ProviderConfig)
	}{
		{name: "client header only"},
		{
			name: "case-variant static config header",
			configMutate: func(config *schemas.ProviderConfig) {
				config.NetworkConfig.ExtraHeaders = schemas.NewSecretVarMap(map[string]string{
					"X-Opencode-Session": "static-sess",
					"x-opencode-session": "static-sess-lower",
					"X-Static-Probe":     "kept",
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mutators []func(*schemas.ProviderConfig)
			if tt.configMutate != nil {
				mutators = append(mutators, tt.configMutate)
			}
			provider, captures := newOpencodeWireProvider(t, func(config *schemas.ProviderConfig) (*opencodeProvider, error) {
				return NewOpencodeGoProvider(config, nil)
			}, mutators...)
			ctx := newOpencodeWireCtx(t, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
			setOpencodeVirtualKey(ctx, "vk-1")

			runOpencodeOp(t, provider, ctx, schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}, opListModels)

			got := captures()
			if len(got) != 1 {
				t.Fatalf("upstream request count = %d, want 1", len(got))
			}
			if got[0].path != "/inference/v1/models" {
				t.Fatalf("request path = %q, want /inference/v1/models", got[0].path)
			}
			if got[0].opencodeSession != "" {
				t.Errorf("ListModels request carried x-opencode-session = %q, want none", got[0].opencodeSession)
			}
			if tt.configMutate != nil && got[0].staticProbe != "kept" {
				t.Errorf("ListModels request carried X-Static-Probe = %q, want other static headers kept", got[0].staticProbe)
			}
		})
	}
}

// TestOpencodeSessionHeaderNeverLeaksToOtherProviders pins that the shared
// OpenAI-compatible handlers (used by 9+ providers) do not emit the header:
// only the OpenCode provider attaches it.
func TestOpencodeSessionHeaderNeverLeaksToOtherProviders(t *testing.T) {
	var (
		mu           sync.Mutex
		seenSessions []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenSessions = append(seenSessions, r.Header.Get(OpencodeSessionHeader))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, wireChatJSON)
	}))
	defer server.Close()

	openAIProvider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL,
			DefaultRequestTimeoutInSeconds: 10,
		},
	}, nil)

	// The client sent x-opencode-session AND a session id; neither may leak.
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{OpencodeSessionHeader: "client-sess-abc"})
	ctx.SetValue(schemas.BifrostContextKeySessionID, "bf-sess-123")
	setOpencodeVirtualKey(ctx, "vk-1")

	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	request := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    wireTestModel,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
	}
	response, bifrostErr := openAIProvider.ChatCompletion(ctx, key, request)
	if bifrostErr != nil {
		t.Fatalf("ChatCompletion via OpenAI provider: %v", bifrostErr)
	}
	if response == nil {
		t.Fatal("ChatCompletion via OpenAI provider returned nil response")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenSessions) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(seenSessions))
	}
	if seenSessions[0] != "" {
		t.Errorf("non-OpenCode provider received x-opencode-session = %q, want none", seenSessions[0])
	}
}

// BenchmarkOpencodeInferenceAuthHeaders measures the per-call cost of building
// the auth headers with the resolved session, against the plain bearer header
// every OpenAI-compatible provider already builds.
func BenchmarkOpencodeInferenceAuthHeaders(b *testing.B) {
	provider := &opencodeProvider{}
	key := schemas.Key{Value: *schemas.NewSecretVar(wireTestAPIKey)}
	newCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeySessionID, "bf-sess-123")
		setOpencodeVirtualKey(ctx, "vk-1")
		return ctx
	}
	b.Run("baseline_bearer_only", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx := newCtx()
			_ = openai.BearerAuthHeader(key)
			ctx.Cancel()
		}
	})
	b.Run("with_session", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx := newCtx()
			_ = provider.inferenceAuthHeaders(ctx, key)
			ctx.Cancel()
		}
	})
	b.Run("with_session_cached", func(b *testing.B) {
		ctx := newCtx()
		defer ctx.Cancel()
		_ = provider.inferenceAuthHeaders(ctx, key)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = provider.inferenceAuthHeaders(ctx, key)
		}
	})
}
