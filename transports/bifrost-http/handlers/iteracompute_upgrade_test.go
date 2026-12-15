package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func extraHeaderValue(t *testing.T, nc *schemas.NetworkConfig, key string) string {
	t.Helper()
	require.NotNil(t, nc)
	v, ok := nc.ExtraHeaders[key]
	require.True(t, ok, "missing extra header %q", key)
	return v.GetValue()
}

func setupLegacyCustomIteraComputeHandler(t *testing.T, dir string, storedBaseURL string) (*ProviderHandler, string) {
	t.Helper()
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	ctx := context.Background()
	raw := `{
		"source_of_truth": "split",
		"client": {"initial_pool_size": 10, "allowed_origins": ["*"]},
		"config_store": {"enabled": true, "type": "sqlite", "config": {"path": ` + fmt.Sprintf("%q", filepath.Join(dir, "config.db")) + `}},
		"providers": {}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(raw), 0o644))

	cfg, err := lib.LoadConfig(ctx, dir)
	require.NoError(t, err)

	legacyCfg := configstore.ProviderConfig{
		NetworkConfig: &schemas.NetworkConfig{
			BaseURL:                        storedBaseURL,
			DefaultRequestTimeoutInSeconds: 1,
			ExtraHeaders: map[string]schemas.SecretVar{
				"X-Custom-Header": *schemas.NewSecretVar("secret-header-value"),
			},
		},
		ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{
			Concurrency: 10,
			BufferSize:  50,
		},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
		},
	}
	hash, err := legacyCfg.GenerateConfigHash(string(schemas.IteraCompute))
	require.NoError(t, err)
	legacyCfg.ConfigHash = hash

	require.NoError(t, cfg.ConfigStore.UpdateProvidersConfig(
		ctx,
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.IteraCompute: legacyCfg},
		map[schemas.ModelProvider][]schemas.Key{
			schemas.IteraCompute: {
				{
					ID:     "ic-key-preserved",
					Name:   "iteracompute-primary",
					Value:  *schemas.NewSecretVar("sk-ic-preserved-key"),
					Models: []string{"*"},
					Weight: 1.0,
				},
			},
		},
	))
	cfg.Close(ctx)

	// Re-open so LiveStore and boot state mirror a real upgraded server loading the legacy DB row.
	cfg, err = lib.LoadConfig(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { cfg.Close(context.Background()) })

	client, err := bifrost.Init(ctx, schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	cfg.SetBifrostClient(client)

	h, err := NewProviderHandler(&mockProviderManager{}, cfg, client)
	require.NoError(t, err)

	// Read the redacted placeholder from GET /api/providers/iteracompute as documented.
	getCtx := newBareRequestCtx()
	getCtx.Request.Header.SetMethod(fasthttp.MethodGet)
	getCtx.Request.SetRequestURI("/api/providers/iteracompute")
	getCtx.SetUserValue("provider", string(schemas.IteraCompute))
	h.getProvider(getCtx)
	require.Equal(t, fasthttp.StatusOK, getCtx.Response.StatusCode(), "GET provider body=%s", getCtx.Response.Body())

	var getResp struct {
		NetworkConfig struct {
			ExtraHeaders map[string]string `json:"extra_headers"`
		} `json:"network_config"`
	}
	require.NoError(t, sonic.Unmarshal(getCtx.Response.Body(), &getResp))
	redactedHeader := getResp.NetworkConfig.ExtraHeaders["X-Custom-Header"]
	require.NotEmpty(t, redactedHeader)
	require.NotEqual(t, "secret-header-value", redactedHeader)

	return h, redactedHeader
}

// TestUpdateProvider_IteraComputeNullConfigUpgrade verifies converting a legacy custom
// "iteracompute" provider in place via PUT /api/providers/iteracompute:
//   - With dashboard auth bypassed, changing base_url from a stored /v1 URL to a different
//     non-empty explicit URL returns 403 and leaves stored config unchanged.
//   - Omitting custom_provider_config leaves the stored custom block intact (and fails standard
//     provider validation rather than clearing it).
//   - Sending explicit "custom_provider_config": null with base_url: "" (and redacted existing
//     extra_headers) succeeds even when auth is bypassed, preserves stored extra headers and
//     API keys, and survives a server restart.
//   - With an authenticated admin session, sending explicit non-empty base_url alongside
//     "custom_provider_config": null succeeds and preserves keys.
func TestUpdateProvider_IteraComputeNullConfigUpgrade(t *testing.T) {
	t.Run("auth bypassed rejects explicit new base_url and succeeds with empty base_url across restart", func(t *testing.T) {
		dir := t.TempDir()
		// IP literal avoids DNS lookups in ValidateExternalURL during offline test runs.
		h, redactedHeader := setupLegacyCustomIteraComputeHandler(t, dir, "https://1.1.1.1/v1")

		// 1. Auth bypassed + explicit different non-empty base_url => 403 Forbidden.
		putBody403 := fmt.Sprintf(`{
			"custom_provider_config": null,
			"network_config": {
				"base_url": "https://1.1.1.1",
				"default_request_timeout_in_seconds": 1,
				"extra_headers": {"X-Custom-Header": %q}
			},
			"concurrency_and_buffer_size": {"concurrency": 10, "buffer_size": 50}
		}`, redactedHeader)
		ctx403 := newBareRequestCtx()
		ctx403.Request.Header.SetMethod(fasthttp.MethodPut)
		ctx403.Request.SetRequestURI("/api/providers/iteracompute")
		ctx403.Request.SetBodyString(putBody403)
		ctx403.SetUserValue("provider", string(schemas.IteraCompute))
		ctx403.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateProvider(ctx403)

		require.Equal(t, fasthttp.StatusForbidden, ctx403.Response.StatusCode(), "body=%s", ctx403.Response.Body())
		after403, err := h.config.ConfigStore.GetProviderConfig(context.Background(), schemas.IteraCompute)
		require.NoError(t, err)
		require.NotNil(t, after403.CustomProviderConfig, "403 must not persist conversion")
		assert.Equal(t, "https://1.1.1.1/v1", after403.NetworkConfig.BaseURL)

		// 2. Omitting custom_provider_config leaves the stored custom block intact, which fails
		// UpdateProviderConfig standard-provider validation rather than clearing it.
		putBodyOmitted := fmt.Sprintf(`{
			"network_config": {
				"base_url": "",
				"default_request_timeout_in_seconds": 1,
				"extra_headers": {"X-Custom-Header": %q}
			},
			"concurrency_and_buffer_size": {"concurrency": 10, "buffer_size": 50}
		}`, redactedHeader)
		ctxOmit := newBareRequestCtx()
		ctxOmit.Request.Header.SetMethod(fasthttp.MethodPut)
		ctxOmit.Request.SetRequestURI("/api/providers/iteracompute")
		ctxOmit.Request.SetBodyString(putBodyOmitted)
		ctxOmit.SetUserValue("provider", string(schemas.IteraCompute))
		ctxOmit.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateProvider(ctxOmit)

		require.Equal(t, fasthttp.StatusInternalServerError, ctxOmit.Response.StatusCode(), "body=%s", ctxOmit.Response.Body())
		assert.Contains(t, string(ctxOmit.Response.Body()), "cannot be created on standard providers")
		afterOmit, err := h.config.ConfigStore.GetProviderConfig(context.Background(), schemas.IteraCompute)
		require.NoError(t, err)
		require.NotNil(t, afterOmit.CustomProviderConfig, "omitting custom_provider_config must leave stored block unchanged")

		// 3. Explicit "custom_provider_config": null with base_url: "" converts in place cleanly.
		putBodyOK := fmt.Sprintf(`{
			"custom_provider_config": null,
			"network_config": {
				"base_url": "",
				"default_request_timeout_in_seconds": 1,
				"extra_headers": {"X-Custom-Header": %q}
			},
			"concurrency_and_buffer_size": {"concurrency": 10, "buffer_size": 50}
		}`, redactedHeader)
		ctxOK := newBareRequestCtx()
		ctxOK.Request.Header.SetMethod(fasthttp.MethodPut)
		ctxOK.Request.SetRequestURI("/api/providers/iteracompute")
		ctxOK.Request.SetBodyString(putBodyOK)
		ctxOK.SetUserValue("provider", string(schemas.IteraCompute))
		ctxOK.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateProvider(ctxOK)

		require.Equal(t, fasthttp.StatusOK, ctxOK.Response.StatusCode(), "body=%s", ctxOK.Response.Body())

		stored, err := h.config.ConfigStore.GetProviderConfig(context.Background(), schemas.IteraCompute)
		require.NoError(t, err)
		assert.Nil(t, stored.CustomProviderConfig, "explicit null must clear custom_provider_config")
		require.NotNil(t, stored.NetworkConfig)
		assert.Equal(t, "", stored.NetworkConfig.BaseURL, "empty base_url selects built-in default")
		assert.Equal(t, "secret-header-value", extraHeaderValue(t, stored.NetworkConfig, "X-Custom-Header"), "redacted extra_headers placeholder must restore stored secret")

		liveKeys := h.config.GetProviderKeys(schemas.IteraCompute)
		require.Len(t, liveKeys, 1)
		assert.Equal(t, "iteracompute-primary", liveKeys[0].Name)
		assert.Equal(t, "sk-ic-preserved-key", liveKeys[0].Value.GetValue())

		// 4. Simulate restart in split mode (even if config.json still has the old custom block,
		// split-mode validation skips the invalid custom entry and preserves the converted DB row + keys).
		staleFile := `{
			"source_of_truth": "split",
			"client": {"initial_pool_size": 10, "allowed_origins": ["*"]},
			"config_store": {"enabled": true, "type": "sqlite", "config": {"path": ` + fmt.Sprintf("%q", filepath.Join(dir, "config.db")) + `}},
			"providers": {
				"iteracompute": {
					"network_config": {"base_url": "https://1.1.1.1/v1"},
					"custom_provider_config": {"base_provider_type": "openai"},
					"keys": [{"id": "ic-key-preserved", "name": "iteracompute-primary", "value": "sk-old-file-value", "models": ["*"], "weight": 1.0}]
				}
			}
		}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(staleFile), 0o644))

		restarted, err := lib.LoadConfig(context.Background(), dir)
		require.NoError(t, err)
		defer restarted.Close(context.Background())

		restartedStored, err := restarted.ConfigStore.GetProviderConfig(context.Background(), schemas.IteraCompute)
		require.NoError(t, err)
		assert.Nil(t, restartedStored.CustomProviderConfig, "converted built-in provider must survive restart")
		assert.Equal(t, "", restartedStored.NetworkConfig.BaseURL)
		assert.Equal(t, "secret-header-value", extraHeaderValue(t, restartedStored.NetworkConfig, "X-Custom-Header"))

		restartedKeys := restarted.GetProviderKeys(schemas.IteraCompute)
		require.Len(t, restartedKeys, 1)
		assert.Equal(t, "sk-ic-preserved-key", restartedKeys[0].Value.GetValue(), "preserved DB key must survive restart")
	})

	t.Run("authenticated admin can set explicit base_url while clearing custom_provider_config", func(t *testing.T) {
		dir := t.TempDir()
		h, redactedHeader := setupLegacyCustomIteraComputeHandler(t, dir, "https://1.1.1.1/v1")

		putBodyAuth := fmt.Sprintf(`{
			"custom_provider_config": null,
			"network_config": {
				"base_url": "https://1.1.1.1",
				"default_request_timeout_in_seconds": 1,
				"extra_headers": {"X-Custom-Header": %q}
			},
			"concurrency_and_buffer_size": {"concurrency": 10, "buffer_size": 50}
		}`, redactedHeader)
		ctx := newBareRequestCtx()
		ctx.Request.Header.SetMethod(fasthttp.MethodPut)
		ctx.Request.SetRequestURI("/api/providers/iteracompute")
		ctx.Request.SetBodyString(putBodyAuth)
		ctx.SetUserValue("provider", string(schemas.IteraCompute))
		// Authenticated request: BifrostContextKeyAuthBypassed is NOT set.
		h.updateProvider(ctx)

		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
		stored, err := h.config.ConfigStore.GetProviderConfig(context.Background(), schemas.IteraCompute)
		require.NoError(t, err)
		assert.Nil(t, stored.CustomProviderConfig)
		require.NotNil(t, stored.NetworkConfig)
		assert.Equal(t, "https://1.1.1.1", stored.NetworkConfig.BaseURL)
		assert.Equal(t, "secret-header-value", extraHeaderValue(t, stored.NetworkConfig, "X-Custom-Header"))

		keys := h.config.GetProviderKeys(schemas.IteraCompute)
		require.Len(t, keys, 1)
		assert.Equal(t, "sk-ic-preserved-key", keys[0].Value.GetValue())
	})
}
