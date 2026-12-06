package handlers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// stubConfigManager is a ConfigManager for exercising the settings handlers' persistence path
// without a live runtime behind it. With a config, its reloads re-read the settings records, as
// the server's do, so memory follows a save; without one they do nothing.
type stubConfigManager struct{ config *lib.Config }

// ReloadAuthConfig re-reads the auth settings record when the stub has a config.
func (m stubConfigManager) ReloadAuthConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.config == nil {
		return nil
	}
	return m.config.RefreshAuthSettings(ctx, opts...)
}

// ValidateSetupToken accepts every token.
func (stubConfigManager) ValidateSetupToken(string) bool { return true }

// ValidateConfiguredSetupToken accepts no token.
func (stubConfigManager) ValidateConfiguredSetupToken(string) bool { return false }

// ReloadClientConfigFromConfigStore re-reads the client settings record when the stub has a config.
func (m stubConfigManager) ReloadClientConfigFromConfigStore(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.config == nil {
		return nil
	}
	return m.config.RefreshClientSettings(ctx, opts...)
}

// UpdateSyncConfig re-reads the framework settings record when the stub has a config.
func (m stubConfigManager) UpdateSyncConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.config == nil {
		return nil
	}
	return m.config.RefreshFrameworkSettings(ctx, opts...)
}

// ForceReloadPricing does nothing.
func (stubConfigManager) ForceReloadPricing(context.Context) error { return nil }

// ReloadProxyConfig re-reads the global proxy settings record when the stub has a config.
func (m stubConfigManager) ReloadProxyConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.config == nil {
		return nil
	}
	return m.config.RefreshGlobalProxySettings(ctx, opts...)
}

// TestUpdateConfig_PersistsVKRotationCooldown pins the regression where PUT
// /api/config validated vk_rotation_cooldown but never copied it into the
// persisted config, so saves from the security settings UI silently dropped
// the value and it snapped back on the next fetch.
func TestUpdateConfig_PersistsVKRotationCooldown(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	save := func(t *testing.T, cooldownJSON string) {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{"vk_rotation_cooldown":` + cooldownJSON + `,"log_retention_days":7}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	t.Run("duration string is persisted and applied in memory", func(t *testing.T) {
		save(t, `"5m"`)
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, 5*time.Minute, persisted.VKRotationCooldown.D(), "vk_rotation_cooldown must survive a config save")
		assert.Equal(t, 5*time.Minute, cfg.ClientSettings().VKRotationCooldown.D(), "in-memory client config must carry the new cooldown")
	})

	t.Run("zero clears a previously stored cooldown", func(t *testing.T) {
		// Self-contained: store a non-zero cooldown first so this subtest
		// exercises the clear transition even when run in isolation.
		save(t, `"5m"`)
		save(t, `0`)
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), persisted.VKRotationCooldown.D(), "clearing the cooldown must persist 0")
		assert.Equal(t, time.Duration(0), cfg.ClientSettings().VKRotationCooldown.D())
	})

	// An empty duration string is what a cleared UI field or a config file with
	// "vk_rotation_cooldown": "" sends. It means "no cooldown" - the same as 0 -
	// so it must clear the stored value instead of failing validation.
	t.Run("empty string clears a previously stored cooldown", func(t *testing.T) {
		save(t, `"5m"`)
		save(t, `""`)
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), persisted.VKRotationCooldown.D(), "an empty cooldown must persist 0")
		assert.Equal(t, time.Duration(0), cfg.ClientSettings().VKRotationCooldown.D())
	})
}

// PUT /api/config sets the global MCP max protocol version; omitting it keeps the stored cap, so a
// caller unaware of the field never lifts the upgrade pin, and an unsupported value is rejected.
func TestUpdateConfig_MCPMaxProtocolVersion(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	save := func(t *testing.T, body string) int {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{` + body + `"log_retention_days":7}}`)
		h.updateConfig(ctx)
		return ctx.Response.StatusCode()
	}
	stored := func(t *testing.T) string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.MCPMaxProtocolVersion
	}

	require.Equal(t, fasthttp.StatusOK, save(t, `"mcp_max_protocol_version":"2025-06-18",`))
	assert.Equal(t, "2025-06-18", stored(t))

	require.Equal(t, fasthttp.StatusOK, save(t, ``))
	assert.Equal(t, "2025-06-18", stored(t), "omitted keeps the cap")

	require.Equal(t, fasthttp.StatusBadRequest, save(t, `"mcp_max_protocol_version":"latest",`))
	assert.Equal(t, "2025-06-18", stored(t))

	require.Equal(t, fasthttp.StatusOK, save(t, `"mcp_max_protocol_version":"auto",`))
	assert.Equal(t, "auto", stored(t))

	// The /mcp cap is a separate field with the same rules.
	storedServer := func(t *testing.T) string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.MCPServerMaxProtocolVersion
	}
	require.Equal(t, fasthttp.StatusOK, save(t, `"mcp_server_max_protocol_version":"2025-06-18",`))
	assert.Equal(t, "2025-06-18", storedServer(t))
	assert.Equal(t, "auto", stored(t), "the upstream cap is untouched")
	require.Equal(t, fasthttp.StatusOK, save(t, ``))
	assert.Equal(t, "2025-06-18", storedServer(t), "omitted keeps the cap")
	require.Equal(t, fasthttp.StatusBadRequest, save(t, `"mcp_server_max_protocol_version":"latest",`))
	require.Equal(t, fasthttp.StatusOK, save(t, `"mcp_server_max_protocol_version":"auto",`))
	assert.Equal(t, "auto", storedServer(t))

	// A refused cap changes nothing live: drop_excess_requests in the same request is not applied.
	recorder := &dropExcessRecorder{stubConfigManager: stubConfigManager{config: cfg}}
	h.manager = recorder
	require.Equal(t, fasthttp.StatusBadRequest, save(t, `"drop_excess_requests":true,"mcp_server_max_protocol_version":"latest",`))
	assert.Empty(t, recorder.applied, "drop_excess_requests was applied before the cap was refused")
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	assert.False(t, persisted.DropExcessRequests)
}

// dropExcessRecorder records the drop_excess_requests value each post-save reload applies, read
// from the re-read client settings record as the server's reload reads it.
type dropExcessRecorder struct {
	stubConfigManager
	applied []bool
}

// ReloadClientConfigFromConfigStore re-reads the client settings record, then records the
// drop_excess_requests value it holds.
func (r *dropExcessRecorder) ReloadClientConfigFromConfigStore(ctx context.Context, opts ...livestore.RefreshOption) error {
	if err := r.stubConfigManager.ReloadClientConfigFromConfigStore(ctx, opts...); err != nil {
		return err
	}
	r.applied = append(r.applied, r.config.ClientSettings().DropExcessRequests)
	return nil
}

// tokenizerRecorder records the tokenizer families each post-save reload hands to the
// running client. Like the server's reload, it reads the stored list.
type tokenizerRecorder struct {
	stubConfigManager
	stored  func() []string
	applied [][]string
}

// ReloadClientConfigFromConfigStore records the stored tokenizer families, then re-reads the client
// settings record as the stub does.
func (r *tokenizerRecorder) ReloadClientConfigFromConfigStore(ctx context.Context, opts ...livestore.RefreshOption) error {
	r.applied = append(r.applied, r.stored())
	return r.stubConfigManager.ReloadClientConfigFromConfigStore(ctx, opts...)
}

// PUT /api/config sets usage_estimation_tokenizers: names are normalized and persisted, and
// the running client gets the stored list from the reload that follows a successful save.
// Omitting the field keeps the stored list, and a rejected request applies nothing.
func TestUpdateConfig_UsageEstimationTokenizers(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	recorder := &tokenizerRecorder{stubConfigManager: stubConfigManager{config: cfg}}
	h := &ConfigHandler{store: cfg, manager: recorder}
	recorder.stored = func() []string {
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.UsageEstimationTokenizers
	}
	save := func(t *testing.T, body string) int {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{` + body + `"log_retention_days":7}}`)
		h.updateConfig(ctx)
		return ctx.Response.StatusCode()
	}
	stored := func(t *testing.T) []string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.UsageEstimationTokenizers
	}

	require.Equal(t, fasthttp.StatusOK, save(t, `"usage_estimation_tokenizers":[" Anthropic ","llama3","anthropic"],`))
	assert.Equal(t, []string{"anthropic", "llama3"}, stored(t))
	assert.Equal(t, []string{"anthropic", "llama3"}, cfg.ClientSettings().UsageEstimationTokenizers)
	require.Len(t, recorder.applied, 1)
	assert.Equal(t, []string{"anthropic", "llama3"}, recorder.applied[0])

	require.Equal(t, fasthttp.StatusOK, save(t, ``))
	assert.Equal(t, []string{"anthropic", "llama3"}, stored(t), "omitted keeps the stored list")
	require.Len(t, recorder.applied, 2)
	assert.Equal(t, []string{"anthropic", "llama3"}, recorder.applied[1], "the reload re-applies the stored list")

	require.Equal(t, fasthttp.StatusBadRequest, save(t, `"usage_estimation_tokenizers":["gpt2"],`))
	assert.Equal(t, []string{"anthropic", "llama3"}, stored(t))
	assert.Len(t, recorder.applied, 2, "a rejected list is never applied")

	// A valid list on a request that a later check rejects must not reach the runtime.
	require.Equal(t, fasthttp.StatusBadRequest, save(t, `"usage_estimation_tokenizers":["deepseek"],"mcp_code_mode_binding_level":"bogus",`))
	assert.Equal(t, []string{"anthropic", "llama3"}, stored(t))
	assert.Len(t, recorder.applied, 2, "a list on a rejected request is never applied")

	require.Equal(t, fasthttp.StatusOK, save(t, `"usage_estimation_tokenizers":[],`))
	assert.Empty(t, stored(t), "an empty list returns to the base encodings")
	require.Len(t, recorder.applied, 3)
	assert.Empty(t, recorder.applied[2])
}

// PUT /api/config accepts both booleans, keeps the stored value on omission, and rejects null.
func TestUpdateConfig_DisableUsageEstimation(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	save := func(t *testing.T, body string) int {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{` + body + `"log_retention_days":7}}`)
		h.updateConfig(ctx)
		return ctx.Response.StatusCode()
	}
	stored := func(t *testing.T) bool {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.DisableUsageEstimation
	}

	require.Equal(t, fasthttp.StatusOK, save(t, ``))
	assert.False(t, stored(t), "estimation stays on by default")

	require.Equal(t, fasthttp.StatusOK, save(t, `"disable_usage_estimation":true,`))
	assert.True(t, stored(t))
	assert.True(t, cfg.ClientSettings().DisableUsageEstimation, "the live config follows the save")

	require.Equal(t, fasthttp.StatusOK, save(t, ``))
	assert.True(t, stored(t), "omitted keeps the stored value")
	assert.True(t, cfg.ClientSettings().DisableUsageEstimation, "omitted keeps the live value")

	ctx := putConfigCtx(`{"client_config":{"disable_usage_estimation": null,"log_retention_days":14}}`)
	h.updateConfig(ctx)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	assert.Contains(t, string(ctx.Response.Body()), "disable_usage_estimation must be true or false")
	assert.True(t, stored(t), "a rejected null leaves the stored value unchanged")
	assert.True(t, cfg.ClientSettings().DisableUsageEstimation, "a rejected null leaves the live value unchanged")
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	assert.EqualValues(t, 7, persisted.LogRetentionDays, "no part of the rejected save is persisted")

	// A Go client can marshal ClientConfig to clear a previously set opt-out.
	persisted.DisableUsageEstimation = false
	body, err := json.Marshal(map[string]any{"client_config": persisted})
	require.NoError(t, err)
	ctx = putConfigCtx(string(body))
	h.updateConfig(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.False(t, stored(t), "serialized false clears the stored setting")
	assert.False(t, cfg.ClientSettings().DisableUsageEstimation, "serialized false clears the live setting")
}
