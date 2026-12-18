package utils

import (
	"strconv"
	"strings"
)

// ConvertSizeToAspectRatioAndResolution converts a standard size string (e.g., "1024x1024")
// to an aspect ratio and image size tier.
// aspectRatio is one of "1:1", "3:4", "4:3", "9:16", "16:9" (empty if unrecognised).
// imageSize is one of "1K", "2K", "4K" (empty if out of range).
func ConvertSizeToAspectRatioAndResolution(size string) (aspectRatio, imageSize string) {
	parts := strings.Split(size, "x")
	if len(parts) != 2 {
		return "", ""
	}

	width, err1 := strconv.Atoi(parts[0])
	height, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return "", ""
	}

	if width <= 0 || height <= 0 {
		return "", ""
	}

	if width <= 1024 && height <= 1024 {
		imageSize = "1K"
	} else if width <= 2048 && height <= 2048 {
		imageSize = "2K"
	} else if width <= 4096 && height <= 4096 {
		imageSize = "4K"
	}

	// Compare in integers so a size exactly at the tolerance is not lost to float rounding:
	// |w/h ÷ num/den - 1| <= pct/100  ⇔  100*|w*den - h*num| <= pct*h*num.
	w, h := int64(width), int64(height)
	for _, supported := range sizeAspectRatios {
		diff := w*supported.den - h*supported.num
		if diff < 0 {
			diff = -diff
		}
		if 100*diff <= aspectRatioTolerancePercent*h*supported.num {
			aspectRatio = supported.name
			break
		}
	}

	return aspectRatio, imageSize
}

// sizeAspectRatios are the aspect ratios ConvertSizeToAspectRatioAndResolution can return.
var sizeAspectRatios = []struct {
	name     string
	num, den int64
}{
	{"1:1", 1, 1},
	{"3:4", 3, 4},
	{"4:3", 4, 3},
	{"9:16", 9, 16},
	{"16:9", 16, 9},
}

// aspectRatioTolerancePercent is how far, in percent and relative to a supported ratio, a size's width/height may be
// and still map to it. Common sizes are not exact: OpenAI's 1792x1024 is 1.75, about 1.6% off
// 16:9. The nearest unsupported ratios (5:4, 4:5, 3:2, 2:3) are more than 6% away from any
// supported one, so they still map to none.
const aspectRatioTolerancePercent = 3
