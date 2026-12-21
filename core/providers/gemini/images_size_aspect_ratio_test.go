package gemini

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// OpenAI's 1792x1024 and 1024x1792 are close to, but not exactly, 16:9 and 9:16. Both
// image converters must send the nearest supported ratio instead of leaving it out, and an
// explicit aspect_ratio still wins over the size-derived one.
func TestImageGenerationSizeMapsToNearestAspectRatio(t *testing.T) {
	cases := []struct {
		size        string
		aspectRatio *string
		want        string
	}{
		{size: "1792x1024", want: "16:9"},
		{size: "1024x1792", want: "9:16"},
		{size: "1792x1024", aspectRatio: schemas.Ptr("1:1"), want: "1:1"},
	}
	for _, tc := range cases {
		req := &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Gemini,
			Input:    &schemas.ImageGenerationInput{Prompt: "a red apple"},
			Params:   &schemas.ImageGenerationParameters{Size: schemas.Ptr(tc.size), AspectRatio: tc.aspectRatio},
		}

		req.Model = "gemini-3.1-flash-image"
		gemini := ToGeminiImageGenerationRequest(req)
		require.NotNil(t, gemini)
		require.NotNil(t, gemini.GenerationConfig.ImageConfig, tc.size)
		assert.Equal(t, tc.want, gemini.GenerationConfig.ImageConfig.AspectRatio, "gemini %s", tc.size)
		assert.Equal(t, "2K", gemini.GenerationConfig.ImageConfig.ImageSize, "gemini %s", tc.size)

		req.Model = "imagen-4.0-generate-001"
		imagen := ToImagenImageGenerationRequest(req)
		require.NotNil(t, imagen)
		require.NotNil(t, imagen.Parameters.AspectRatio, "imagen %s", tc.size)
		assert.Equal(t, tc.want, *imagen.Parameters.AspectRatio, "imagen %s", tc.size)
	}
}
