package vllm_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/vllm"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A large-payload transcription streams the staged multipart body to vLLM and decodes
// the reply through HandleVLLMResponse, as the buffered path does: an error inside a
// 200 is returned as an error, and a transcript fills the raw response when asked.
func TestTranscriptionLargePayloadUsesVLLMResponseHandler(t *testing.T) {
	t.Parallel()

	staged := "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nwhisper\r\n" +
		"--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF\x00\x00\x00\x00WAVEfake\r\n--b--\r\n"
	cases := []struct {
		name, body, wantErr, wantText string
	}{
		{"error inside 200", `{"error":{"message":"model overloaded","type":"server_error"}}`, "model overloaded", ""},
		{"transcript", `{"text":"hello there"}`, "", "hello there"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			provider, err := vllm.NewVLLMProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 30}}, bifrost.NewNoOpLogger())
			require.NoError(t, err)
			key := schemas.Key{ID: "k", Value: schemas.SecretVar{Val: "test"}, VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: schemas.SecretVar{Val: server.URL}}}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, io.Reader(strings.NewReader(staged)))
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, len(staged))
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, "multipart/form-data; boundary=b")
			ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, true)

			resp, bifrostErr := provider.Transcription(ctx, key, &schemas.BifrostTranscriptionRequest{Model: "whisper"})
			if tc.wantErr != "" {
				require.Nil(t, resp)
				require.NotNil(t, bifrostErr)
				assert.Equal(t, tc.wantErr, bifrostErr.Error.Message)
				return
			}
			require.Nil(t, bifrostErr)
			assert.Equal(t, tc.wantText, resp.Text)
			raw, err := sonic.Marshal(resp.ExtraFields.RawResponse)
			require.NoError(t, err)
			assert.JSONEq(t, tc.body, string(raw), "raw response should be the vLLM body")
		})
	}
}
