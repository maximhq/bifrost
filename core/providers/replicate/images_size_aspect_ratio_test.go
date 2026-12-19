package replicate

import (
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// OpenAI's 1792x1024 and 1024x1792 must reach Replicate as 16:9 and 9:16 instead of no
// aspect_ratio, and an explicit aspect_ratio still wins over the size-derived one.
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
		req, err := ToReplicateImageGenerationInput(&schemas.BifrostImageGenerationRequest{
			Provider: schemas.Replicate,
			Model:    "black-forest-labs/flux-kontext-pro",
			Input:    &schemas.ImageGenerationInput{Prompt: "a red apple"},
			Params:   &schemas.ImageGenerationParameters{Size: schemas.Ptr(tc.size), AspectRatio: tc.aspectRatio},
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.size, err)
		}
		if req == nil || req.Input == nil || req.Input.AspectRatio == nil {
			t.Fatalf("%s: aspect_ratio missing from the Replicate input", tc.size)
		}
		if got := *req.Input.AspectRatio; got != tc.want {
			t.Errorf("%s: aspect_ratio = %q, want %q", tc.size, got, tc.want)
		}
	}
}
