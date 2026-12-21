package azure_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/providers/azure"
	"github.com/maximhq/bifrost/core/schemas"
)

func newAzureCountTokensBaseURLProvider(t *testing.T, baseURL string) *azure.AzureProvider {
	t.Helper()
	provider, err := azure.NewAzureProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        baseURL,
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, routingTestLogger{})
	if err != nil {
		t.Fatalf("NewAzureProvider: %v", err)
	}
	return provider
}

func newAzureCountTokensTestContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(azure.AzureAuthorizationTokenKey, "test-token")
	return ctx
}

func newAzureCountTokensTestRequest() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Azure,
		Model:    "claude-sonnet-4-5",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
		}},
	}
}

func TestAzureCountTokensUsesNetworkBaseURLWithoutKey(t *testing.T) {
	gotPath := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotPath <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":13}`)
	}))
	defer server.Close()

	provider := newAzureCountTokensBaseURLProvider(t, server.URL+"/")
	resp, bifrostErr := provider.CountTokens(newAzureCountTokensTestContext(), schemas.Key{}, newAzureCountTokensTestRequest())
	if bifrostErr != nil {
		t.Fatalf("CountTokens: %+v", bifrostErr.Error)
	}
	if got := <-gotPath; got != "/anthropic/v1/messages/count_tokens" {
		t.Errorf("path = %q, want /anthropic/v1/messages/count_tokens", got)
	}
	if resp.InputTokens != 13 {
		t.Errorf("input_tokens = %d, want 13", resp.InputTokens)
	}
}

func TestAzureCountTokensPrefersKeyEndpointOverNetworkBaseURL(t *testing.T) {
	var baseHits atomic.Int32
	baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		baseHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer baseServer.Close()

	gotPath := make(chan string, 1)
	endpointServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotPath <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":13}`)
	}))
	defer endpointServer.Close()

	provider := newAzureCountTokensBaseURLProvider(t, baseServer.URL+"/")
	key := schemas.Key{
		Value: *schemas.NewSecretVar("test-key"),
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *schemas.NewSecretVar(" " + endpointServer.URL + "/ "),
		},
	}
	resp, bifrostErr := provider.CountTokens(newAzureCountTokensTestContext(), key, newAzureCountTokensTestRequest())
	if bifrostErr != nil {
		t.Fatalf("CountTokens: %+v", bifrostErr.Error)
	}
	if got := <-gotPath; got != "/anthropic/v1/messages/count_tokens" {
		t.Errorf("path = %q, want /anthropic/v1/messages/count_tokens", got)
	}
	if baseHits.Load() != 0 {
		t.Errorf("NetworkConfig.BaseURL received %d requests, want 0", baseHits.Load())
	}
	if resp.InputTokens != 13 {
		t.Errorf("input_tokens = %d, want 13", resp.InputTokens)
	}
}

func TestAzureCountTokensWithoutEndpointOrBaseURL(t *testing.T) {
	provider := newAzureCountTokensBaseURLProvider(t, "")
	resp, bifrostErr := provider.CountTokens(newAzureCountTokensTestContext(), schemas.Key{}, newAzureCountTokensTestRequest())
	if resp != nil {
		t.Fatalf("response = %+v, want nil", resp)
	}
	if bifrostErr == nil || bifrostErr.Error == nil {
		t.Fatal("expected endpoint configuration error")
	}
	if bifrostErr.Error.Message != "endpoint not set" {
		t.Errorf("error message = %q, want endpoint not set", bifrostErr.Error.Message)
	}
	if bifrostErr.StatusCode != nil {
		t.Errorf("status code = %d, want nil", *bifrostErr.StatusCode)
	}
}
