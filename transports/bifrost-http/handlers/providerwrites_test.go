package handlers

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// storedPricingAttributes reads the additional attributes the pricing row of (model, provider)
// holds.
func storedPricingAttributes(t *testing.T, h *ProviderHandler, model, provider string) map[string]string {
	t.Helper()
	var row configstoreTables.TableModelPricing
	require.NoError(t, h.configStore.DB().Where("model = ? AND provider = ?", model, provider).First(&row).Error)
	return row.AdditionalAttributes
}

// TestUpsertModelCatalogEntries_WritesThenReloadsPricing checks the catalog attribute route: the
// handler writes every entry in one transaction and records the change, then asks the manager once
// to reload pricing. A missing pricing row writes nothing and reloads nothing; a reload that fails
// after the write answers the saved-but-not-loaded 500 with the write kept and recorded.
func TestUpsertModelCatalogEntries_WritesThenReloadsPricing(t *testing.T) {
	for _, tc := range []struct {
		name         string
		body         string
		reloadErr    error
		wantStatus   int
		wantStored   map[string]string
		wantReloads  int
		wantRecorded bool
	}{
		{
			name:       "the entries are written and pricing reloaded",
			body:       `[{"model":"gpt-4o","provider":"openai","additional_attributes":{"tier":"flagship"}}]`,
			wantStatus: fasthttp.StatusNoContent, wantStored: map[string]string{"tier": "flagship"}, wantReloads: 1, wantRecorded: true,
		},
		{
			name:       "a missing pricing row writes nothing",
			body:       `[{"model":"gpt-4o","provider":"openai","additional_attributes":{"tier":"flagship"}},{"model":"no-such-model","provider":"openai"}]`,
			wantStatus: fasthttp.StatusInternalServerError,
		},
		{
			name:       "a failed reload keeps the write",
			body:       `[{"model":"gpt-4o","provider":"openai","additional_attributes":{"tier":"flagship"}}]`,
			reloadErr:  errCommitPointInjected,
			wantStatus: fasthttp.StatusInternalServerError, wantStored: map[string]string{"tier": "flagship"}, wantReloads: 1, wantRecorded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := datasheetHandlerForTest(t)
			manager := &mockProviderManager{pricingErr: tc.reloadErr}
			h.manager = manager
			ctx := newTestRequestCtx(tc.body)
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)

			h.upsertModelCatalogEntries(ctx)

			if tc.reloadErr != nil {
				requireSavedNotLoaded(t, ctx, "Model catalog updated")
			} else {
				requireStatus(t, ctx, tc.wantStatus)
			}
			require.Equal(t, tc.wantStored, storedPricingAttributes(t, h, "gpt-4o", "openai"))
			require.Equal(t, tc.wantReloads, manager.pricingReloads)
			requireRecordedOrNone(t, liveAuditChanges(ctx), tc.wantRecorded, "model_catalog.updated")
		})
	}
}

// TestAddProvider_AStoredProviderMemoryDoesNotHoldIsAConflictThatChangesNothing checks a create
// whose provider the database already holds while memory does not: it answers 409 and changes
// nothing, memory and the reload included; the update route is what brings such a row in.
func TestAddProvider_AStoredProviderMemoryDoesNotHoldIsAConflictThatChangesNothing(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	const name = schemas.ModelProvider("stored-elsewhere")
	t.Cleanup(func() { schemas.UnregisterKnownProvider(name) })
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{}, nil)
	require.NoError(t, cfg.ConfigStore.AddProvider(context.Background(), name, configstore.ProviderConfig{
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true},
	}))
	manager := &mockProviderManager{}
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: manager})
	ctx := newTestRequestCtx(`{"provider":"stored-elsewhere","custom_provider_config":{"base_provider_type":"openai","is_key_less":true}}`)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)

	h.addProvider(ctx)

	requireStatus(t, ctx, fasthttp.StatusConflict)
	require.False(t, cfg.IsProviderConfigured(name), "a refused create leaves memory as it is")
	require.Empty(t, manager.reloadCalls, "nothing was written, so memory is not asked to follow")
	require.Empty(t, liveAuditChanges(ctx), "nothing was written, so nothing is recorded")
}

// TestUpdateProvider_AnUpsertThatAddsTheProviderRecordsItsCreate checks the update route on a
// provider nothing holds yet: it creates the provider and records one provider.created event, as
// the create route does, and the reload is told the provider is an edit, which rebuilds it.
func TestUpdateProvider_AnUpsertThatAddsTheProviderRecordsItsCreate(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	const name = schemas.ModelProvider("upserted-provider")
	t.Cleanup(func() { schemas.UnregisterKnownProvider(name) })
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{}, nil)
	manager := &mockProviderManager{}
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: manager})
	ctx := newTestRequestCtx(`{"concurrency_and_buffer_size":{"concurrency":1,"buffer_size":10},"custom_provider_config":{"base_provider_type":"openai","is_key_less":true}}`)
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.SetUserValue("provider", string(name))

	h.updateProvider(ctx)

	requireStatus(t, ctx, fasthttp.StatusOK)
	requireRecordedOrNone(t, liveAuditChanges(ctx), true, "provider.created")
	require.Equal(t, []schemas.ModelProvider{name}, manager.reloadCalls)
	require.True(t, cfg.IsProviderConfigured(name), "the reload brought the created provider into memory")
}
