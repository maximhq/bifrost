package utils

import "testing"

func TestConvertSizeToAspectRatioAndResolution(t *testing.T) {
	cases := []struct {
		size            string
		wantAspectRatio string
		wantImageSize   string
	}{
		{size: "1024x1024", wantAspectRatio: "1:1", wantImageSize: "1K"},
		{size: "2048x2048", wantAspectRatio: "1:1", wantImageSize: "2K"},
		{size: "4096x4096", wantAspectRatio: "1:1", wantImageSize: "4K"},
		{size: "1536x2048", wantAspectRatio: "3:4", wantImageSize: "2K"},
		{size: "2048x1536", wantAspectRatio: "4:3", wantImageSize: "2K"},
		{size: "576x1024", wantAspectRatio: "9:16", wantImageSize: "1K"},
		{size: "1024x576", wantAspectRatio: "16:9", wantImageSize: "1K"},
		{size: "1280x720", wantAspectRatio: "16:9", wantImageSize: "2K"},
		// OpenAI's DALL-E 3 landscape and portrait sizes are 7:4 and 4:7, close to but not
		// exactly 16:9 and 9:16; they should still map to the nearest supported ratio.
		{size: "1792x1024", wantAspectRatio: "16:9", wantImageSize: "2K"},
		{size: "1024x1792", wantAspectRatio: "9:16", wantImageSize: "2K"},
		// Sizes exactly 3% off 16:9 still match; one pixel further out does not.
		{size: "1648x900", wantAspectRatio: "16:9", wantImageSize: "2K"},
		{size: "1552x900", wantAspectRatio: "16:9", wantImageSize: "2K"},
		{size: "1649x900", wantAspectRatio: "", wantImageSize: "2K"},
		{size: "1551x900", wantAspectRatio: "", wantImageSize: "2K"},
		// 3:2, 2:3, 5:4 and 4:5 are not in the supported set and must not be pulled into a
		// neighbouring ratio.
		{size: "1536x1024", wantAspectRatio: "", wantImageSize: "2K"},
		{size: "1024x1536", wantAspectRatio: "", wantImageSize: "2K"},
		{size: "1280x1024", wantAspectRatio: "", wantImageSize: "2K"},
		{size: "1024x1280", wantAspectRatio: "", wantImageSize: "2K"},
		{size: "8192x8192", wantAspectRatio: "1:1", wantImageSize: ""},
		{size: "auto"},
		{size: "1024"},
		{size: "0x1024"},
		{size: "widexhigh"},
	}
	for _, tc := range cases {
		t.Run(tc.size, func(t *testing.T) {
			aspectRatio, imageSize := ConvertSizeToAspectRatioAndResolution(tc.size)
			if aspectRatio != tc.wantAspectRatio || imageSize != tc.wantImageSize {
				t.Errorf("ConvertSizeToAspectRatioAndResolution(%q) = (%q, %q), want (%q, %q)",
					tc.size, aspectRatio, imageSize, tc.wantAspectRatio, tc.wantImageSize)
			}
		})
	}
}
