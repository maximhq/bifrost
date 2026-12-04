package vllm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// newTestVLLMProvider creates a VLLMProvider suitable for unit tests.
// It uses a short timeout and no base URL (per-key URLs are expected).
func newTestVLLMProvider() *VLLMProvider {
	return &VLLMProvider{
		client: &fasthttp.Client{
			ReadTimeout:  5 * time.Second,
			WriteTimeout: 5 * time.Second,
		},
		networkConfig: schemas.NetworkConfig{},
	}
}

// modelsJSON returns a minimal OpenAI-compatible /v1/models response listing the given model IDs.
func modelsJSON(ids ...string) string {
	data := ""
	for i, id := range ids {
		if i > 0 {
			data += ","
		}
		data += fmt.Sprintf(`{"id":%q,"object":"model","owned_by":"vllm"}`, id)
	}
	return fmt.Sprintf(`{"object":"list","data":[%s]}`, data)
}

func TestListModels_ConfiguredModelName(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("request path = %q, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelsJSON("alias-a", "alias-b"))
	}))
	defer server.Close()

	tests := []struct {
		name        string
		modelName   string
		models      schemas.WhiteList
		blacklisted schemas.BlackList
		aliases     schemas.KeyAliases
		unfiltered  bool
		wantIDs     []string
	}{
		{
			name:      "wildcard lists only the configured upstream name",
			modelName: "alias-a",
			models:    schemas.WhiteList{"*"},
			wantIDs:   []string{"vllm/alias-a"},
		},
		{
			name:      "explicit allowlist still applies",
			modelName: "alias-a",
			models:    schemas.WhiteList{"alias-a"},
			wantIDs:   []string{"vllm/alias-a"},
		},
		{
			name:      "allowlist cannot admit another served name",
			modelName: "alias-a",
			models:    schemas.WhiteList{"alias-b"},
		},
		{
			name:      "empty allowlist admits no models",
			modelName: "alias-a",
			models:    schemas.WhiteList{},
		},
		{
			name:        "blacklist can exclude the configured name",
			modelName:   "alias-a",
			models:      schemas.WhiteList{"*"},
			blacklisted: schemas.BlackList{"alias-a"},
		},
		{
			name:      "key aliases resolve to the configured name",
			modelName: "alias-a",
			models:    schemas.WhiteList{"friendly", "other"},
			aliases: schemas.KeyAliases{
				"friendly": {ModelID: "alias-a"},
				"other":    {ModelID: "alias-b"},
			},
			wantIDs: []string{"vllm/friendly"},
		},
		{
			name:       "unfiltered discovery lists both upstream names",
			modelName:  "alias-a",
			models:     schemas.WhiteList{"*"},
			unfiltered: true,
			wantIDs:    []string{"vllm/alias-a", "vllm/alias-b"},
		},
		{
			name:    "keys without a model name retain upstream discovery",
			models:  schemas.WhiteList{"*"},
			wantIDs: []string{"vllm/alias-a", "vllm/alias-b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := schemas.Key{
				ID:                "configured-key",
				Models:            tt.models,
				BlacklistedModels: tt.blacklisted,
				Aliases:           tt.aliases,
				VLLMKeyConfig: &schemas.VLLMKeyConfig{
					URL:       schemas.SecretVar{Val: server.URL},
					ModelName: tt.modelName,
				},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			response, bifrostErr := newTestVLLMProvider().ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{
				Provider:   schemas.VLLM,
				Unfiltered: tt.unfiltered,
			})
			if bifrostErr != nil {
				t.Fatalf("ListModels returned error: %v", bifrostErr.Error)
			}
			got := make(map[string]bool, len(response.Data))
			for _, model := range response.Data {
				got[model.ID] = true
			}
			if len(response.Data) != len(tt.wantIDs) {
				t.Errorf("model IDs = %v, want %v", got, tt.wantIDs)
			}
			for _, id := range tt.wantIDs {
				if !got[id] {
					t.Errorf("missing model %q in %v", id, got)
				}
			}
			if len(response.KeyStatuses) != 1 || response.KeyStatuses[0].Status != schemas.KeyStatusSuccess {
				t.Errorf("key statuses = %v, want one success", response.KeyStatuses)
			}
		})
	}
}

func TestListModels_QueriesAllBackends(t *testing.T) {
	t.Parallel()

	// Spin up two mock vLLM servers, each serving a different model.
	var hits1, hits2 atomic.Int32

	server1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelsJSON("model-from-backend-1"))
	}))
	defer server1.Close()

	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelsJSON("model-from-backend-2"))
	}))
	defer server2.Close()

	provider := newTestVLLMProvider()

	keys := []schemas.Key{
		{
			ID:    "key-1",
			Value: schemas.SecretVar{Val: "test-api-key-1"},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL: schemas.SecretVar{Val: server1.URL},
			},
		},
		{
			ID:    "key-2",
			Value: schemas.SecretVar{Val: "test-api-key-2"},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL: schemas.SecretVar{Val: server2.URL},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostListModelsRequest{
		Provider:   schemas.VLLM,
		Unfiltered: true,
	}

	resp, bifrostErr := provider.ListModels(ctx, keys, request)
	if bifrostErr != nil {
		t.Fatalf("ListModels returned error: %v", bifrostErr.Error)
	}

	// Both backends must have been queried.
	if hits1.Load() != 1 {
		t.Errorf("expected backend 1 to be queried once, got %d", hits1.Load())
	}
	if hits2.Load() != 1 {
		t.Errorf("expected backend 2 to be queried once, got %d", hits2.Load())
	}

	// Response must contain models from both backends.
	found := map[string]bool{}
	for _, m := range resp.Data {
		found[m.ID] = true
	}
	// Model IDs are prefixed with "vllm/" by ToBifrostListModelsResponse.
	if !found["vllm/model-from-backend-1"] {
		t.Errorf("response missing vllm/model-from-backend-1, got models: %v", resp.Data)
	}
	if !found["vllm/model-from-backend-2"] {
		t.Errorf("response missing vllm/model-from-backend-2, got models: %v", resp.Data)
	}

	// KeyStatuses should report success for both keys.
	if len(resp.KeyStatuses) != 2 {
		t.Fatalf("expected 2 key statuses, got %d", len(resp.KeyStatuses))
	}
	for _, ks := range resp.KeyStatuses {
		if ks.Status != schemas.KeyStatusSuccess {
			t.Errorf("key %s status = %s, want success", ks.KeyID, ks.Status)
		}
	}
}

func TestListModels_SingleBackendFailure(t *testing.T) {
	t.Parallel()

	// One healthy backend, one that returns 500.
	server1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelsJSON("healthy-model"))
	}))
	defer server1.Close()

	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"message":"internal error","type":"server_error"}}`)
	}))
	defer server2.Close()

	provider := newTestVLLMProvider()

	keys := []schemas.Key{
		{
			ID:    "good-key",
			Value: schemas.SecretVar{Val: "key1"},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL: schemas.SecretVar{Val: server1.URL},
			},
		},
		{
			ID:    "bad-key",
			Value: schemas.SecretVar{Val: "key2"},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL: schemas.SecretVar{Val: server2.URL},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostListModelsRequest{
		Provider:   schemas.VLLM,
		Unfiltered: true,
	}

	resp, bifrostErr := provider.ListModels(ctx, keys, request)
	if bifrostErr != nil {
		t.Fatalf("ListModels should not return a top-level error when one backend succeeds, got: %v", bifrostErr.Error)
	}

	// Models from the healthy backend should still appear.
	found := false
	for _, m := range resp.Data {
		if m.ID == "vllm/healthy-model" {
			found = true
		}
	}
	if !found {
		t.Error("response missing healthy-model from the working backend")
	}

	// KeyStatuses should reflect partial success.
	statusByKey := map[string]schemas.KeyStatusType{}
	for _, ks := range resp.KeyStatuses {
		statusByKey[ks.KeyID] = ks.Status
	}
	if statusByKey["good-key"] != schemas.KeyStatusSuccess {
		t.Errorf("good-key status = %s, want success", statusByKey["good-key"])
	}
	if statusByKey["bad-key"] == schemas.KeyStatusSuccess {
		t.Errorf("bad-key should not have success status, got %s", statusByKey["bad-key"])
	}
}

func TestListModels_ErrorsWithoutPerKeyURL(t *testing.T) {
	t.Parallel()

	// Keys without VLLMKeyConfig should error — there is no provider-level fallback.
	provider := newTestVLLMProvider()

	keys := []schemas.Key{
		{
			ID:    "no-config-key",
			Value: schemas.SecretVar{Val: "api-key"},
			// No VLLMKeyConfig — should produce an error.
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostListModelsRequest{
		Provider:   schemas.VLLM,
		Unfiltered: true,
	}

	_, bifrostErr := provider.ListModels(ctx, keys, request)
	if bifrostErr == nil {
		t.Fatal("expected error for key without vllm_key_config.url, got nil")
	}
}
