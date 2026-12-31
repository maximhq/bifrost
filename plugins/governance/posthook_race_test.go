package governance

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPostLLMHookDoesNotRaceWithPostReturnResponseMutation verifies that once
// PostLLMHook returns, governance no longer reads the caller's BifrostResponse
// or BifrostError. Core continues mutating ExtraFields (PopulateRoutingInfo,
// SetFallbackRoutingInfo) and MCP usage fields after PostLLMHook completes
// (issue #11525).
func TestPostLLMHookDoesNotRaceWithPostReturnResponseMutation(t *testing.T) {
	logger := NewMockLogger()
	catalog := catalogForTest(t, map[string]string{"gpt-4o": "gpt-4o"})

	keyRL := buildRateLimitWithUsage("rl-race", 1_000_000, 0, 1_000_000, 0)
	vk := buildVirtualKeyWithRateLimit("vk-race", "sk-bf-race", "Race VK", keyRL)
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*keyRL},
	}, catalog, nil)
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, catalog, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	const iterations = 64
	for range iterations {
		ctx := resolverCtx(store, "sk-bf-race")
		_, shortCircuit, err := plugin.PreLLMHook(ctx, newChatRequest())
		require.NoError(t, err)
		require.Nil(t, shortCircuit)

		resp := countableResponse()
		_, _, err = plugin.PostLLMHook(ctx, resp, nil)
		require.NoError(t, err)

		// Immediately mutate fields that core updates after PostLLMHook returns.
		resp.PopulateRoutingInfo(schemas.RoutingInfo{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
		})
		resp.SetFallbackRoutingInfo(schemas.Anthropic, "claude-sonnet-4")
		resp.ChatResponse.Usage.TotalTokens += 42
		resp.ChatResponse.Usage.PromptTokens += 20
		resp.ChatResponse.Usage.CompletionTokens += 22
	}

	// Also exercise the error-with-BilledUsage path where core/callers may mutate
	// BifrostError.ExtraFields after PostLLMHook returns.
	for range 16 {
		ctx := resolverCtx(store, "sk-bf-race")
		_, shortCircuit, err := plugin.PreLLMHook(ctx, newChatRequest())
		require.NoError(t, err)
		require.Nil(t, shortCircuit)

		bifrostErr := &schemas.BifrostError{
			IsBifrostError: true,
			Error:          &schemas.ErrorField{Message: "cancelled"},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
				RoutingInfo: schemas.RoutingInfo{
					Provider: schemas.OpenAI,
					Model:    "gpt-4o",
				},
				BilledUsage: &schemas.BifrostLLMUsage{
					PromptTokens:     100,
					CompletionTokens: 50,
					TotalTokens:      150,
				},
			},
		}
		_, _, err = plugin.PostLLMHook(ctx, nil, bifrostErr)
		require.NoError(t, err)

		bifrostErr.ExtraFields.RoutingInfo = schemas.RoutingInfo{
			Provider: schemas.Anthropic,
			Model:    "claude-sonnet-4",
		}
		bifrostErr.ExtraFields.BilledUsage.TotalTokens += 99
	}

	plugin.wg.Wait()

	// Post-return mutations must not bleed into accounted usage.
	rl := store.GetGovernanceData(context.Background()).RateLimits["rl-race"]
	require.NotNil(t, rl)
	assert.Equal(t, int64(iterations*1000+16*150), rl.TokenCurrentUsage)
	assert.Equal(t, int64(iterations), rl.RequestCurrentUsage)
}
