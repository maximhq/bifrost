package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The OpenAI-compatible list keeps OpenAI's shape: Bifrost-only fields such as reasoning.supported stay off it.
func TestToOpenAIListModelsResponse_OmitsThinking(t *testing.T) {
	resp := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "gemini/gemini-2.5-pro", Reasoning: &schemas.ModelReasoning{Supported: schemas.Ptr(true)}},
	}})
	body, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NotContains(t, string(body), "reasoning")
}

func TestListModelsByKeyResponseShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		wantID      string
		wantOwnedBy string
		wantContext int
	}{
		{
			name:        "OpenAI envelope",
			body:        `{"object":"list","data":[{"id":"gpt-5","owned_by":"openai","context_window":128000}]}`,
			wantID:      "test/gpt-5",
			wantOwnedBy: "openai",
			wantContext: 128000,
		},
		{
			name:        "Together array",
			body:        `[{"id":"zai-org/GLM-5.2","organization":"Z.ai","context_length":131072}]`,
			wantID:      "test/zai-org/GLM-5.2",
			wantOwnedBy: "Z.ai",
			wantContext: 131072,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			response, bifrostErr := ListModelsByKey(
				schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
				&fasthttp.Client{},
				server.URL,
				schemas.Key{Models: schemas.WhiteList{"*"}},
				false,
				nil,
				schemas.ModelProvider("test"),
				false,
				false,
			)

			require.Nil(t, bifrostErr)
			require.Len(t, response.Data, 1)
			require.Equal(t, test.wantID, response.Data[0].ID)
			require.Equal(t, schemas.Ptr(test.wantOwnedBy), response.Data[0].OwnedBy)
			require.Equal(t, schemas.Ptr(test.wantContext), response.Data[0].ContextLength)
		})
	}
}

func TestModelRetrieveResponseShape(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"gpt-6-astra","object":"model","created":1686935002,"owned_by":"openai","shutdown_date":"2026-10-23"}`))
	}))
	defer server.Close()

	response, bifrostErr := HandleOpenAIModelRetrieveRequest(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{},
		server.URL+"/v1/models/gpt-6-astra",
		schemas.Key{},
		nil,
		schemas.ModelProvider("test"),
		false,
		false,
	)

	require.Nil(t, bifrostErr)
	require.Equal(t, "test/gpt-6-astra", response.ID)
	require.Equal(t, schemas.Ptr("openai"), response.OwnedBy)
	require.Equal(t, schemas.Ptr(int64(1686935002)), response.Created)
	require.Equal(t, schemas.Ptr("2026-10-23"), response.ShutdownDate)
}

func TestModelRetrieveUpstreamErrorIsPropagated(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"The model 'nope' does not exist","type":"invalid_request_error","code":"model_not_found"}}`))
	}))
	defer server.Close()

	response, bifrostErr := HandleOpenAIModelRetrieveRequest(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{},
		server.URL+"/v1/models/nope",
		schemas.Key{},
		nil,
		schemas.ModelProvider("test"),
		false,
		false,
	)

	require.Nil(t, response)
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusNotFound), bifrostErr.StatusCode)
	require.Contains(t, bifrostErr.Error.Message, "does not exist")
}

// A provider built with a proxy pool sends its requests through the pool's exits, built
// through the same constructor the gateway uses.
func TestProviderProxyPoolSendsRequestsThroughExits(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
	}
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin}
	for _, r := range exits {
		pool.Exits = append(pool.Exits, schemas.PoolExit{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:" + r.Port())})
	}
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "http://pool-target.example", DefaultRequestTimeoutInSeconds: 5},
		ProxyConfig:   pool,
	}, testNoopLogger{})

	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key"), Models: []string{"*"}}
	for range 4 {
		// The recorders answer with an empty body, so the listing itself fails to parse;
		// only the route each request took is under test.
		_, _ = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.OpenAI})
	}

	for _, r := range exits {
		if n := len(r.Seen()); n != 2 {
			t.Fatalf("exit %s saw %d requests, want 2 (round robin over 4 requests)", r.Name, n)
		}
	}
}

func TestToOpenAIListModelsResponseObject(t *testing.T) {
	t.Parallel()

	empty := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{})
	require.Equal(t, "list", empty.Object)
	require.NotNil(t, empty.Data)
	require.Empty(t, empty.Data)

	response := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{
		Data: []schemas.Model{{ID: "openai/gpt-4o"}},
	})
	require.Equal(t, "list", response.Object)
	require.Len(t, response.Data, 1)
	require.Equal(t, "model", response.Data[0].Object)
	require.Equal(t, "openai/gpt-4o", response.Data[0].ID)
}
