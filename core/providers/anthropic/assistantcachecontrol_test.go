package anthropic

import (
	"context"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// An assistant text block's cache_control must survive the Anthropic -> Responses
// conversion on both the grouped path (used for Bedrock) and the ordered path, so
// the provider can still emit a cache breakpoint for it.
func TestAssistantTextBlockKeepsCacheControl(t *testing.T) {
	t.Parallel()

	cc := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	messages := []AnthropicMessage{
		{
			Role: AnthropicMessageRoleAssistant,
			Content: AnthropicContent{ContentBlocks: []AnthropicContentBlock{
				{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("first"), CacheControl: cc},
				{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("second")},
			}},
		},
	}

	for _, keepToolsGrouped := range []bool{false, true} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		out := ConvertAnthropicMessagesToBifrostMessages(ctx, messages, nil, false, keepToolsGrouped)

		var blocks []schemas.ResponsesMessageContentBlock
		for _, m := range out {
			if m.Content != nil {
				blocks = append(blocks, m.Content.ContentBlocks...)
			}
		}
		require.Len(t, blocks, 2, "grouped=%v", keepToolsGrouped)
		require.Equal(t, cc, blocks[0].CacheControl, "grouped=%v: marked block must keep its cache_control", keepToolsGrouped)
		require.Nil(t, blocks[1].CacheControl, "grouped=%v: unmarked block must stay unmarked", keepToolsGrouped)
	}
}
