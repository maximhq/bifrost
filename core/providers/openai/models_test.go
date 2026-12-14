package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestListModelsByKeyResponseShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		body          string
		wantID        string
		wantOwnedBy   string
		wantContext   int
		wantMaxOutput *int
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
		{
			name:          "Alchemy max_context and max_output",
			body:          `{"object":"list","data":[{"id":"zai-org/GLM-5.3","object":"model","created":0,"owned_by":"alchemy","max_context":262144,"max_output":32768}]}`,
			wantID:        "test/zai-org/GLM-5.3",
			wantOwnedBy:   "alchemy",
			wantContext:   262144,
			wantMaxOutput: schemas.Ptr(32768),
		},
		{
			name:          "context_window wins over max_context",
			body:          `{"object":"list","data":[{"id":"zai-org/GLM-5.3","owned_by":"alchemy","context_window":131072,"max_context":262144,"max_output":32768}]}`,
			wantID:        "test/zai-org/GLM-5.3",
			wantOwnedBy:   "alchemy",
			wantContext:   131072,
			wantMaxOutput: schemas.Ptr(32768),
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
			require.Equal(t, test.wantMaxOutput, response.Data[0].MaxOutputTokens)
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

func TestModelRetrieveMaxContextAndMaxOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		wantContext int
	}{
		{
			name:        "max_context fills a missing context_window",
			body:        `{"id":"zai-org/GLM-5.3","object":"model","owned_by":"alchemy","max_context":262144,"max_output":32768}`,
			wantContext: 262144,
		},
		{
			name:        "context_window wins over max_context",
			body:        `{"id":"zai-org/GLM-5.3","object":"model","owned_by":"alchemy","context_window":131072,"max_context":262144,"max_output":32768}`,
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

			response, bifrostErr := HandleOpenAIModelRetrieveRequest(
				schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
				&fasthttp.Client{},
				server.URL+"/v1/models/zai-org/GLM-5.3",
				schemas.Key{},
				nil,
				schemas.ModelProvider("test"),
				false,
				false,
			)

			require.Nil(t, bifrostErr)
			require.Equal(t, schemas.Ptr(test.wantContext), response.ContextLength)
			require.Equal(t, schemas.Ptr(32768), response.MaxOutputTokens)
		})
	}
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
