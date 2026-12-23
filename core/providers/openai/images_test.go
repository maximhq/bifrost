package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pngBytes is enough of a PNG header for http.DetectContentType to report image/png.
var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

type capturedImageEdit struct {
	contentType string
	body        []byte
}

func newImageEditCaptureServer(t *testing.T, status int, respBody string) (*httptest.Server, *capturedImageEdit) {
	t.Helper()
	got := &capturedImageEdit{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.contentType = r.Header.Get("Content-Type")
		got.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(server.Close)
	return server, got
}

type imageEditJSONBody struct {
	Model              string `json:"model"`
	Prompt             string `json:"prompt"`
	Stream             *bool  `json:"stream"`
	Size               string `json:"size"`
	Quality            string `json:"quality"`
	EncryptedEditState string `json:"encrypted_edit_state"`
	Images             []struct {
		ImageURL string `json:"image_url"`
	} `json:"images"`
	Mask *struct {
		ImageURL string `json:"image_url"`
	} `json:"mask"`
}

// Multipart has no field for a URL, so a URL reference must switch the request to OpenAI's JSON
// form (images[].image_url) rather than upload an empty image[] part.
func TestImageEditURLReferenceSendsJSONBody(t *testing.T) {
	server, got := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk="}]}`)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	resp, bifrostErr := provider.ImageEdit(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{
			Prompt: "make it frosted",
			Images: []schemas.ImageInput{{URL: "https://example.com/scones.jpg"}, {Image: pngBytes}},
		},
		Params: &schemas.ImageEditParameters{Size: new("1024x1024"), Quality: new("low"), Mask: pngBytes},
	})
	require.Nil(t, bifrostErr)
	require.NotNil(t, resp)

	assert.True(t, strings.HasPrefix(got.contentType, "application/json"), "content-type = %q", got.contentType)
	var body imageEditJSONBody
	require.NoError(t, json.Unmarshal(got.body, &body), string(got.body))
	assert.Equal(t, "gpt-image-2", body.Model)
	assert.Equal(t, "make it frosted", body.Prompt)
	assert.Equal(t, "1024x1024", body.Size)
	assert.Equal(t, "low", body.Quality)
	require.Len(t, body.Images, 2)
	assert.Equal(t, "https://example.com/scones.jpg", body.Images[0].ImageURL)
	assert.True(t, strings.HasPrefix(body.Images[1].ImageURL, "data:image/png;base64,"), "bytes image = %q", body.Images[1].ImageURL)
	require.NotNil(t, body.Mask)
	assert.True(t, strings.HasPrefix(body.Mask.ImageURL, "data:image/png;base64,"), "mask = %q", body.Mask.ImageURL)
	assert.Nil(t, body.Stream)
}

// Byte-only edits keep the multipart upload they have always used.
func TestImageEditBytesOnlyStaysMultipart(t *testing.T) {
	server, got := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk="}]}`)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bifrostErr := provider.ImageEdit(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
	})
	require.Nil(t, bifrostErr)
	assert.True(t, strings.HasPrefix(got.contentType, "multipart/form-data"), "content-type = %q", got.contentType)
}

func TestImageEditMultipartForwardsModerationAndComplexity(t *testing.T) {
	server, got := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk="}]}`)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bifrostErr := provider.ImageEdit(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
		Params: &schemas.ImageEditParameters{ExtraParams: map[string]any{
			"moderation": "low",
			"complexity": "medium",
			"unrelated":  "not forwarded",
		}},
	})
	require.Nil(t, bifrostErr)
	require.True(t, strings.HasPrefix(got.contentType, "multipart/form-data"), "content-type = %q", got.contentType)
	assert.Equal(t, "low", multipartFieldValue(t, got.contentType, got.body, "moderation"))
	assert.Equal(t, "medium", multipartFieldValue(t, got.contentType, got.body, "complexity"))
	assert.Empty(t, multipartFieldValue(t, got.contentType, got.body, "unrelated"))

	t.Run("ignores non-string and empty values and leaves non-OpenAI providers unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider schemas.ModelProvider
			extra    map[string]any
		}{
			{
				name:     "non-string and empty on openai",
				provider: schemas.OpenAI,
				extra:    map[string]any{"moderation": "", "complexity": 3},
			},
			{
				name:     "azure unchanged",
				provider: schemas.Azure,
				extra:    map[string]any{"moderation": "low", "complexity": "medium"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := &OpenAIImageEditRequest{
					Model:       "gpt-image-2",
					Input:       &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
					ExtraParams: tc.extra,
				}
				body, contentType, err := buildImageEditBody(ctx, req, tc.provider)
				require.Nil(t, err)
				assert.Empty(t, multipartFieldValue(t, contentType, body, "moderation"))
				assert.Empty(t, multipartFieldValue(t, contentType, body, "complexity"))
			})
		}
	})
}

func TestImageGenerationPreservesEncryptedEditState(t *testing.T) {
	const state = "v1:opaque/edit+state=="
	server, _ := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk=","encrypted_edit_state":"`+state+`"}]}`)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	resp, bifrostErr := provider.ImageGeneration(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageGenerationRequest{
		Model: "gpt-image-2.6-flare",
		Input: &schemas.ImageGenerationInput{Prompt: "a ceramic mug on wood"},
	})
	require.Nil(t, bifrostErr)
	require.NotNil(t, resp)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, state, resp.Data[0].EncryptedEditState)
}

func TestImageEditEncryptedEditState(t *testing.T) {
	const inState = "v1:opaque/input+state== "
	const outState = "v1:opaque/output+state=="

	t.Run("multipart forwards state to OpenAI and preserves response state", func(t *testing.T) {
		server, got := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk=","encrypted_edit_state":"`+outState+`"}]}`)
		provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		resp, bifrostErr := provider.ImageEdit(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
			Model: "gpt-image-2.6-flare",
			Input: &schemas.ImageEditInput{Prompt: "add a soft shadow", Images: []schemas.ImageInput{{Image: pngBytes}}},
			Params: &schemas.ImageEditParameters{
				EncryptedEditState: schemas.Ptr(inState),
				ExtraParams:        map[string]any{"moderation": "low", "complexity": "medium"},
			},
		})
		require.Nil(t, bifrostErr)
		require.NotNil(t, resp)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, outState, resp.Data[0].EncryptedEditState)
		require.True(t, strings.HasPrefix(got.contentType, "multipart/form-data"), "content-type = %q", got.contentType)
		assert.Equal(t, inState, multipartFieldValue(t, got.contentType, got.body, "encrypted_edit_state"))
		assert.Equal(t, "low", multipartFieldValue(t, got.contentType, got.body, "moderation"))
		assert.Equal(t, "medium", multipartFieldValue(t, got.contentType, got.body, "complexity"))
		order := multipartPartOrder(t, got.contentType, got.body)
		stateIdx := -1
		imageIdx := -1
		for i, name := range order {
			if name == "encrypted_edit_state" {
				stateIdx = i
			}
			if name == "image[]" && imageIdx == -1 {
				imageIdx = i
			}
		}
		assert.NotEqual(t, -1, stateIdx)
		assert.Less(t, stateIdx, imageIdx)
	})

	t.Run("json forwards state to OpenAI and preserves response state", func(t *testing.T) {
		server, got := newImageEditCaptureServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"aGk=","encrypted_edit_state":"`+outState+`"}]}`)
		provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		resp, bifrostErr := provider.ImageEdit(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
			Model:  "gpt-image-2.6-flare",
			Input:  &schemas.ImageEditInput{Prompt: "add a soft shadow", Images: []schemas.ImageInput{{URL: "data:image/png;base64,aGk="}}},
			Params: &schemas.ImageEditParameters{EncryptedEditState: schemas.Ptr(inState)},
		})
		require.Nil(t, bifrostErr)
		require.NotNil(t, resp)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, outState, resp.Data[0].EncryptedEditState)
		require.True(t, strings.HasPrefix(got.contentType, "application/json"), "content-type = %q", got.contentType)
		var body imageEditJSONBody
		require.NoError(t, json.Unmarshal(got.body, &body), string(got.body))
		assert.Equal(t, inState, body.EncryptedEditState)
	})

	t.Run("omits empty state and leaves Azure unchanged on both encodings", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

		for _, tc := range []struct {
			name     string
			provider schemas.ModelProvider
			images   []schemas.ImageInput
			state    string
			isJSON   bool
		}{
			{
				name:     "empty state multipart on openai",
				provider: schemas.OpenAI,
				images:   []schemas.ImageInput{{Image: pngBytes}},
				state:    "",
			},
			{
				name:     "empty state json on openai",
				provider: schemas.OpenAI,
				images:   []schemas.ImageInput{{URL: "data:image/png;base64,aGk="}},
				state:    "",
				isJSON:   true,
			},
			{
				name:     "azure multipart unchanged",
				provider: schemas.Azure,
				images:   []schemas.ImageInput{{Image: pngBytes}},
				state:    inState,
			},
			{
				name:     "azure json unchanged",
				provider: schemas.Azure,
				images:   []schemas.ImageInput{{URL: "data:image/png;base64,aGk="}},
				state:    inState,
				isJSON:   true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := &OpenAIImageEditRequest{
					Model: "gpt-image-2.6-flare",
					Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: tc.images},
					ImageEditParameters: schemas.ImageEditParameters{
						EncryptedEditState: schemas.Ptr(tc.state),
					},
				}
				body, contentType, err := buildImageEditBody(ctx, req, tc.provider)
				require.Nil(t, err)
				if tc.isJSON {
					require.True(t, strings.HasPrefix(contentType, "application/json"), "content-type = %q", contentType)
					var raw map[string]any
					require.NoError(t, json.Unmarshal(body, &raw), string(body))
					_, exists := raw["encrypted_edit_state"]
					assert.False(t, exists, "unexpected encrypted_edit_state in %s", string(body))
				} else {
					require.True(t, strings.HasPrefix(contentType, "multipart/form-data"), "content-type = %q", contentType)
					assert.Empty(t, multipartFieldValue(t, contentType, body, "encrypted_edit_state"))
				}
			})
		}
	})
}

func BenchmarkBuildImageEditBodyMultipart(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	withoutExtra := &OpenAIImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
	}
	withExtra := &OpenAIImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
		ExtraParams: map[string]any{
			"moderation": "low",
			"complexity": "medium",
		},
	}
	withEncryptedEditState := &OpenAIImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it blue", Images: []schemas.ImageInput{{Image: pngBytes}}},
		ImageEditParameters: schemas.ImageEditParameters{
			EncryptedEditState: schemas.Ptr("v1:opaque/edit+state=="),
		},
	}
	for _, tc := range []struct {
		name string
		req  *OpenAIImageEditRequest
	}{
		{name: "without_extra_params", req: withoutExtra},
		{name: "with_moderation_and_complexity", req: withExtra},
		{name: "with_encrypted_edit_state", req: withEncryptedEditState},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := buildImageEditBody(ctx, tc.req, schemas.OpenAI); err != nil {
					b.Fatal(err.Error.Message)
				}
			}
		})
	}
}

// The streaming edit shares the same switch and carries stream:true in the JSON body.
func TestImageEditStreamURLReferenceSendsJSONBody(t *testing.T) {
	server, got := newImageEditCaptureServer(t, http.StatusBadRequest, `{"error":{"message":"stop here","type":"invalid_request_error"}}`)
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL}}, testNoopLogger{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, _ = provider.ImageEditStream(ctx, nil, nil, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostImageEditRequest{
		Model: "gpt-image-2",
		Input: &schemas.ImageEditInput{Prompt: "make it frosted", Images: []schemas.ImageInput{{URL: "https://example.com/scones.jpg"}}},
	})

	assert.True(t, strings.HasPrefix(got.contentType, "application/json"), "content-type = %q", got.contentType)
	var body imageEditJSONBody
	require.NoError(t, json.Unmarshal(got.body, &body), string(got.body))
	require.Len(t, body.Images, 1)
	assert.Equal(t, "https://example.com/scones.jpg", body.Images[0].ImageURL)
	require.NotNil(t, body.Stream)
	assert.True(t, *body.Stream)
}
