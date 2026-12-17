package jsonparser

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestDeepCopyChoicePreservesOriginalFinishReason(t *testing.T) {
	choice := schemas.BifrostResponseChoice{
		FinishReason: schemas.Ptr("stop"), OriginalFinishReason: schemas.Ptr("pause_turn"),
	}
	copy := (&JsonParserPlugin{}).deepCopyBifrostResponseChoice(choice)
	if copy.OriginalFinishReason == nil || *copy.OriginalFinishReason != "pause_turn" {
		t.Fatalf("original finish reason lost: %+v", copy.OriginalFinishReason)
	}
}
