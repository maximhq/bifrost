package cohere

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToBifrostListModelsResponse_PartialWhenPagesRemain marks a listing incomplete when Cohere has further pages.
func TestToBifrostListModelsResponse_PartialWhenPagesRemain(t *testing.T) {
	for token, wantPartial := range map[string]bool{"": false, "next": true} {
		response := (&CohereListModelsResponse{Models: []CohereModel{{Name: "listed"}}, NextPageToken: token}).
			ToBifrostListModelsResponse(schemas.Cohere, schemas.WhiteList{"*"}, nil, nil, true)
		require.Len(t, response.Data, 1)
		assert.Equal(t, wantPartial, response.IsPartial, "token %q", token)
		assert.Empty(t, response.NextPageToken, "a client pages with Bifrost's own tokens")
	}
}
