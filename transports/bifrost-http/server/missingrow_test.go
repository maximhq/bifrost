package server

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
)

// TestReloadOfARowDeletedMeanwhileDropsItsRecord checks the rule for a write's own refresh when
// the row is gone by the time it is read: the row was deleted meanwhile, so the record is dropped
// and the reload answers configstore.ErrNotFound.
func TestReloadOfARowDeletedMeanwhileDropsItsRecord(t *testing.T) {
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	config.ModelCatalog = catalogForTest(t, nil)
	server := &BifrostHTTPServer{Config: config}

	provider := "openai"
	override := &tables.TablePricingOverride{
		ID: "o1", Name: "o1", ScopeKind: "provider", ProviderID: &provider, MatchType: "exact", Pattern: "gpt-4o",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest}, PricingPatchJSON: `{"input_cost_per_token":11}`,
	}
	require.NoError(t, config.ConfigStore.CreatePricingOverride(ctx, override))
	require.NoError(t, server.ReloadPricingOverride(ctx, override.ID))
	require.NoError(t, config.ConfigStore.DeletePricingOverride(ctx, "o1"))
	require.ErrorIs(t, server.ReloadPricingOverride(ctx, override.ID), configstore.ErrNotFound)
	_, held := config.LiveStore.Collections.PricingOverrides.Get("o1")
	require.False(t, held, "a pricing override whose row is gone is dropped")
}
