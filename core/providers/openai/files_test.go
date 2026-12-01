package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertRequestsToJSONLRequiresCustomID(t *testing.T) {
	for _, customID := range []string{"", "   "} {
		_, err := ConvertRequestsToJSONL([]schemas.BatchRequestItem{{
			CustomID: customID,
			Method:   "POST",
			URL:      string(schemas.BatchEndpointChatCompletions),
			Body:     map[string]interface{}{"model": "gpt-4o-mini"},
		}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "batch request item 0: custom_id is required")
	}
}

func TestConvertRequestsToJSONLPreservesCustomID(t *testing.T) {
	data, err := ConvertRequestsToJSONL([]schemas.BatchRequestItem{{
		CustomID: "request-1",
		Method:   "POST",
		URL:      string(schemas.BatchEndpointEmbeddings),
		Body:     map[string]interface{}{"model": "text-embedding-3-small", "input": "hello"},
	}})
	require.NoError(t, err)

	line := strings.TrimSpace(string(data))
	var decoded schemas.BatchRequestItem
	require.NoError(t, sonic.UnmarshalString(line, &decoded))
	assert.Equal(t, "request-1", decoded.CustomID)
}

// BenchmarkOpenAIFileUpload measures what FileUpload allocates to send a 17 MB file. Before the
// file was streamed, the provider wrote the whole multipart body into a bytes.Buffer and copied it
// into the request, ~3x the file per upload. The upstream drains the body without keeping it.
func BenchmarkOpenAIFileUpload(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"file-abc","object":"file","bytes":1,"created_at":1,"filename":"batch.jsonl","purpose":"batch"}`))
	}))
	b.Cleanup(upstream.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: upstream.URL, DefaultRequestTimeoutInSeconds: 60, AllowPrivateNetwork: true},
	}, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}
	request := &schemas.BifrostFileUploadRequest{
		Provider: schemas.OpenAI,
		File:     []byte(strings.Repeat("a", 17<<20)),
		Filename: "batch.jsonl",
		Purpose:  "batch",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if _, bErr := provider.FileUpload(ctx, key, request); bErr != nil {
			b.Fatal(bErr.Error.Message)
		}
	}
}

// OpenAI reports expires_at on a file uploaded with expires_after, and on retrieve and list. The
// provider's file response type had no such field, so every Files API response dropped it.
func TestOpenAIFileResponsesCarryExpiresAt(t *testing.T) {
	const fileJSON = `{"id":"file-abc","object":"file","bytes":1,"created_at":1700000000,"expires_at":1700003600,"filename":"doc.pdf","purpose":"user_data","status":"processed"}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/files" {
			_, _ = w.Write([]byte(`{"object":"list","data":[` + fileJSON + `],"has_more":false}`))
			return
		}
		_, _ = w.Write([]byte(fileJSON))
	}))
	t.Cleanup(upstream.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: upstream.URL, DefaultRequestTimeoutInSeconds: 30, AllowPrivateNetwork: true},
	}, nil)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	uploaded, bErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
		Provider: schemas.OpenAI, File: []byte("%PDF"), Filename: "doc.pdf", Purpose: "user_data",
		ExpiresAfter: &schemas.FileExpiresAfter{Anchor: "created_at", Seconds: 3600},
	})
	require.Nil(t, bErr)
	require.NotNil(t, uploaded.ExpiresAt, "upload response dropped expires_at")
	assert.Equal(t, int64(1700003600), *uploaded.ExpiresAt)

	retrieved, bErr := provider.FileRetrieve(ctx, []schemas.Key{key}, &schemas.BifrostFileRetrieveRequest{Provider: schemas.OpenAI, FileID: "file-abc"})
	require.Nil(t, bErr)
	require.NotNil(t, retrieved.ExpiresAt, "retrieve response dropped expires_at")
	assert.Equal(t, int64(1700003600), *retrieved.ExpiresAt)

	listed, bErr := provider.FileList(ctx, []schemas.Key{key}, &schemas.BifrostFileListRequest{Provider: schemas.OpenAI})
	require.Nil(t, bErr)
	require.Len(t, listed.Data, 1)
	require.NotNil(t, listed.Data[0].ExpiresAt, "list entry dropped expires_at")
	assert.Equal(t, int64(1700003600), *listed.Data[0].ExpiresAt)
}

// FileUpload and BatchCreate treat every 2xx status as success, since an upstream may answer a
// successful create with 201 Created instead of 200.
func TestOpenAIFileUploadAndBatchCreateAcceptSuccessStatuses(t *testing.T) {
	const (
		fileJSON  = `{"id":"file-abc","object":"file","bytes":1,"created_at":1700000000,"filename":"batch.jsonl","purpose":"batch"}`
		batchJSON = `{"id":"batch_abc","object":"batch","endpoint":"/v1/chat/completions","input_file_id":"file-abc","completion_window":"24h","status":"validating","created_at":1700000000}`
	)
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusAccepted} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if r.URL.Path == "/v1/batches" {
					_, _ = w.Write([]byte(batchJSON))
					return
				}
				_, _ = w.Write([]byte(fileJSON))
			}))
			t.Cleanup(upstream.Close)
			provider := NewOpenAIProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: upstream.URL, DefaultRequestTimeoutInSeconds: 30, AllowPrivateNetwork: true},
			}, testNoopLogger{})
			key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()

			t.Run("FileUpload", func(t *testing.T) {
				uploaded, bErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
					Provider: schemas.OpenAI, File: []byte("{}"), Filename: "batch.jsonl", Purpose: "batch",
				})
				require.Nil(t, bErr)
				assert.Equal(t, "file-abc", uploaded.ID)
			})
			t.Run("BatchCreate", func(t *testing.T) {
				batch, bErr := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
					Provider: schemas.OpenAI, InputFileID: "file-abc", Endpoint: schemas.BatchEndpointChatCompletions,
				})
				require.Nil(t, bErr)
				assert.Equal(t, "batch_abc", batch.ID)
			})
		})
	}
}

// A non-2xx status is still an error for both calls.
func TestOpenAIFileUploadAndBatchCreateRejectErrorStatuses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad request","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(upstream.Close)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: upstream.URL, DefaultRequestTimeoutInSeconds: 30, AllowPrivateNetwork: true},
	}, testNoopLogger{})
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-test"), Models: []string{"*"}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	_, bErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
		Provider: schemas.OpenAI, File: []byte("{}"), Filename: "batch.jsonl", Purpose: "batch",
	})
	require.NotNil(t, bErr)

	_, bErr = provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
		Provider: schemas.OpenAI, InputFileID: "file-abc", Endpoint: schemas.BatchEndpointChatCompletions,
	})
	require.NotNil(t, bErr)
}
