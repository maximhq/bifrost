package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestEveryPartialUpdateMergesOntoTheDatabase changes a row in the database behind memory's back,
// then sends an update that leaves that change out, and checks the saved row keeps the database's
// value: an update merges onto a database read of the row, so memory's stale copy never reaches
// the database.
func TestEveryPartialUpdateMergesOntoTheDatabase(t *testing.T) {
	SetLogger(&mockLogger{})

	t.Run("mcp client", func(t *testing.T) {
		h, _ := newOpenAPITestHandler(t)
		ctx := context.Background()
		status, body := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
			`{"name":"merge_base","connection_type":"http","connection_string":"http://127.0.0.1:1/mcp","auth_type":"none","tools_to_execute":["*"]}`, "", false)
		require.Equal(t, fasthttp.StatusOK, status, body)
		created, err := h.store.ConfigStore.GetMCPClientByName(ctx, "merge_base")
		require.NoError(t, err)

		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, created.ClientID)
		require.NoError(t, err)
		row.MaxInstructionsLength = 1234
		require.NoError(t, h.store.ConfigStore.UpdateMCPClientConfig(ctx, created.ClientID, row))
		require.Zero(t, findMCPClientConfig(h.store, created.ClientID).MaxInstructionsLength, "memory still holds the earlier row")

		status, body = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"allowed_extra_headers":["x-tenant"]}`, created.ClientID, false)
		require.Equal(t, fasthttp.StatusOK, status, body)
		saved, err := h.store.ConfigStore.GetMCPClientByID(ctx, created.ClientID)
		require.NoError(t, err)
		assert.Equal(t, 1234, saved.MaxInstructionsLength, "the field the request left out keeps the database's value")
		assert.Equal(t, []string{"x-tenant"}, []string(saved.AllowedExtraHeaders), "the field the request sent is saved")
	})

	t.Run("webhook endpoint masked header", func(t *testing.T) {
		h, config := newWebhookTestHandler(t)
		ctx := context.Background()
		create := newWebhookRequestCtx(`{"name":"merge-base","url":"https://93.184.216.34/hook","events":["async_job.completed"],"headers":{"Authorization":"Bearer first"}}`, nil)
		h.createWebhookEndpoint(create)
		require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), "body: %s", create.Response.Body())
		id := decodeJSONResponse(t, create)["endpoint"].(map[string]any)["id"].(string)

		row, err := config.ConfigStore.GetWebhookEndpointByID(ctx, id)
		require.NoError(t, err)
		row.Headers = map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer second")}
		require.NoError(t, config.ConfigStore.UpdateWebhookEndpoint(ctx, row))

		update := newWebhookRequestCtx(`{"name":"merge-base-renamed","url":"https://93.184.216.34/hook","events":["async_job.completed"],"headers":{"Authorization":"<REDACTED>"}}`, map[string]string{"id": id})
		h.updateWebhookEndpoint(update)
		require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "body: %s", update.Response.Body())
		saved, err := config.ConfigStore.GetWebhookEndpointByID(ctx, id)
		require.NoError(t, err)
		authorization := saved.Headers["Authorization"]
		assert.Equal(t, "Bearer second", authorization.GetValue(), "a masked header keeps the database's value, not memory's")
		assert.Equal(t, "merge-base-renamed", saved.Name)
	})

	t.Run("webhook endpoint config hash", func(t *testing.T) {
		h, config := newWebhookTestHandler(t)
		ctx := context.Background()
		stored := &configstoreTables.TableWebhookEndpoint{
			Name: "from-file", URL: "https://93.184.216.34/hook",
			Events: []configstoreTables.WebhookEvent{"async_job.completed"}, ConfigHash: "file-hash",
		}
		require.NoError(t, config.ConfigStore.CreateWebhookEndpoint(ctx, stored))

		update := newWebhookRequestCtx(`{"name":"edited","url":"https://93.184.216.34/hook","events":["async_job.completed"]}`, map[string]string{"id": stored.ID})
		h.updateWebhookEndpoint(update)
		require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "body: %s", update.Response.Body())
		saved, err := config.ConfigStore.GetWebhookEndpointByID(ctx, stored.ID)
		require.NoError(t, err)
		assert.Equal(t, "edited", saved.Name)
		assert.Equal(t, "file-hash", saved.ConfigHash, "the stored config hash is kept, so the next boot does not write the file's endpoint over the edit")
	})

	t.Run("webhook endpoint memory does not hold", func(t *testing.T) {
		h, config := newWebhookTestHandler(t)
		ctx := context.Background()
		stored := &configstoreTables.TableWebhookEndpoint{
			Name: "not-in-memory", URL: "https://93.184.216.34/hook",
			Events:  []configstoreTables.WebhookEvent{"async_job.completed"},
			Headers: map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer stored")},
		}
		require.NoError(t, config.ConfigStore.CreateWebhookEndpoint(ctx, stored))
		_, inMemory := config.WebhookEndpointByID(stored.ID)
		require.False(t, inMemory, "memory has not loaded the endpoint")

		update := newWebhookRequestCtx(`{"name":"not-in-memory","url":"https://93.184.216.34/hook","events":["async_job.completed"],"headers":{"Authorization":"<REDACTED>"}}`, map[string]string{"id": stored.ID})
		h.updateWebhookEndpoint(update)
		require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "body: %s", update.Response.Body())
		saved, err := config.ConfigStore.GetWebhookEndpointByID(ctx, stored.ID)
		require.NoError(t, err)
		authorization := saved.Headers["Authorization"]
		assert.Equal(t, "Bearer stored", authorization.GetValue(), "the placeholder never reaches the database")
	})

	t.Run("datasheet override", func(t *testing.T) {
		h := datasheetHandlerForTest(t)
		ctx := context.Background()
		require.NoError(t, h.configStore.UpsertDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{
			ID: "stored", Provider: "OpenAI", Model: "GPT-4o", Mode: "chat",
			PricingPatch: json.RawMessage(`{"context_length":64000}`), ConfigHash: "file-hash",
		}))

		save := datasheetRequest("PUT", "/api/models/datasheet/overrides", `{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":32000}}`)
		h.saveDatasheetOverride(save)
		require.Equal(t, fasthttp.StatusOK, save.Response.StatusCode(), "body: %s", save.Response.Body())
		rows, err := h.configStore.GetDatasheetOverrides(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1, "the save updates the stored override for the target, not a second one")
		assert.Equal(t, "stored", rows[0].ID)
		assert.Equal(t, []string{"OpenAI", "GPT-4o"}, []string{rows[0].Provider, rows[0].Model}, "the stored spelling is kept")
		assert.Equal(t, "file-hash", rows[0].ConfigHash, "the stored config hash is kept")
		assert.JSONEq(t, `{"context_length":32000}`, string(rows[0].PricingPatch))
	})

	t.Run("datasheet override reset", func(t *testing.T) {
		h := datasheetHandlerForTest(t)
		ctx := context.Background()
		require.NoError(t, h.configStore.UpsertDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{
			ID: "stored", Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: json.RawMessage(`{"context_length":64000}`),
		}))

		reset := datasheetRequest("PUT", "/api/models/datasheet/overrides", `{"provider":"openai","model":"gpt-4o","mode":"chat"}`)
		h.saveDatasheetOverride(reset)
		require.Equal(t, fasthttp.StatusOK, reset.Response.StatusCode(), "body: %s", reset.Response.Body())
		rows, err := h.configStore.GetDatasheetOverrides(ctx)
		require.NoError(t, err)
		assert.Empty(t, rows, "a reset removes the stored override memory does not hold")
	})

	t.Run("client config", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
		require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		stored.MCPOpenAPIMaxSpecMB = 16
		require.NoError(t, store.UpdateClientConfig(bgCtx(), stored))
		h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}, pluginManager: noopPluginManager{}}

		save := putConfigCtx(`{"client_config":{"log_retention_days":7}}`)
		h.updateConfig(save)
		require.Equal(t, fasthttp.StatusOK, save.Response.StatusCode(), string(save.Response.Body()))
		saved, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, 16, saved.MCPOpenAPIMaxSpecMB, "the field the request left out keeps the database's value")
		assert.Equal(t, 7, saved.LogRetentionDays)
	})

	t.Run("client config with no stored row", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.MCPOpenAPIMaxSpecMB = 16 })
		require.NoError(t, store.DB().Where("1 = 1").Delete(&configstoreTables.TableClientConfig{}).Error)
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		require.Nil(t, stored, "the fixture's row is gone")
		h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}, pluginManager: noopPluginManager{}}

		save := putConfigCtx(`{"client_config":{"log_retention_days":7}}`)
		h.updateConfig(save)
		require.Equal(t, fasthttp.StatusOK, save.Response.StatusCode(), string(save.Response.Body()))
		saved, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		require.NotNil(t, saved)
		assert.Zero(t, saved.MCPOpenAPIMaxSpecMB, "the update merges onto the defaults, not onto memory")
		assert.Equal(t, 7, saved.LogRetentionDays)
	})
}

// compatReloads is a plugin manager that records the configs the compat plugin is reloaded with.
type compatReloads struct {
	noopPluginManager
	configs []any
}

// ReloadPlugin records the compat plugin's config.
func (m *compatReloads) ReloadPlugin(_ context.Context, name string, _ *string, config any, _ *schemas.PluginPlacement, _ *int) error {
	if name == compat.PluginName {
		m.configs = append(m.configs, config)
	}
	return nil
}

// TestAConfigSaveReloadsTheCompatPluginWhenItRunsOtherSettings: whether a save reloads the compat
// plugin is decided by the settings the plugin runs, so a save whose values the database already
// holds still reaches a plugin that runs others.
func TestAConfigSaveReloadsTheCompatPluginWhenItRunsOtherSettings(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	stored, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	stored.Compat = configstore.CompatConfig{ConvertTextToChat: true}
	require.NoError(t, store.UpdateClientConfig(bgCtx(), stored))
	plugins := &compatReloads{}
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{}, pluginManager: plugins}

	sent, err := json.Marshal(map[string]any{"client_config": map[string]any{"log_retention_days": 7, "compat": stored.Compat}})
	require.NoError(t, err)
	save := putConfigCtx(string(sent))
	h.updateConfig(save)
	require.Equal(t, fasthttp.StatusOK, save.Response.StatusCode(), string(save.Response.Body()))
	require.Len(t, plugins.configs, 1, "the plugin runs the settings memory holds, not the stored ones")
	assert.True(t, plugins.configs[0].(*compat.Config).ConvertTextToChat)
}

// flagWriteLog records, in order, a feature flag's database writes and its announcements to peers.
type flagWriteLog struct {
	mu     sync.Mutex
	events []string
}

// add appends one event.
func (l *flagWriteLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

// list returns the events so far.
func (l *flagWriteLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// flagWriteStore is a config store whose feature flag writes are logged, or fail when fail is set.
type flagWriteStore struct {
	configstore.ConfigStore
	log  *flagWriteLog
	fail bool
}

// UpsertFeatureFlag logs the write, then fails or writes it.
func (s flagWriteStore) UpsertFeatureFlag(ctx context.Context, id string, enabled bool, updatedAt int64) error {
	if s.fail {
		s.log.add("database write failed")
		return errors.New("feature flag table unavailable")
	}
	s.log.add("database write")
	return s.ConfigStore.UpsertFeatureFlag(ctx, id, enabled, updatedAt)
}

// flagAnnouncements logs each toggle the flag store hands to its sync delegate.
type flagAnnouncements struct{ log *flagWriteLog }

// OnSet logs the announcement.
func (d flagAnnouncements) OnSet(string, bool, int64) { d.log.add("announce") }

// TestFeatureFlagToggleWritesTheDatabaseBeforeMemoryAndPeers: a toggle reaches the database first;
// only then does memory take it and the sync delegate announce it, so a failed database write
// leaves memory unchanged and announces nothing.
func TestFeatureFlagToggleWritesTheDatabaseBeforeMemoryAndPeers(t *testing.T) {
	SetLogger(&mockLogger{})
	const flagID = "contract.merge-base"
	if err := featureflags.Register(featureflags.FlagDef{ID: flagID, Default: false}); err != nil && !errors.Is(err, featureflags.ErrFlagAlreadyRegistered) {
		require.NoError(t, err)
	}
	toggle := func(t *testing.T, fail bool) (*featureflags.Store, *flagWriteLog, *fasthttp.RequestCtx) {
		t.Helper()
		flags, err := featureflags.New(liveStoreForTest(t), featureflags.Config{})
		require.NoError(t, err)
		log := &flagWriteLog{}
		flags.SetDelegate(flagAnnouncements{log: log})
		h, err := NewFeatureFlagsHandler(flags, flagWriteStore{ConfigStore: newRealOAuth2Store(t), log: log, fail: fail})
		require.NoError(t, err)
		ctx := putConfigCtx(`{"enabled":true}`)
		ctx.SetUserValue("id", flagID)
		h.updateFlag(ctx)
		return flags, log, ctx
	}

	t.Run("failed database write", func(t *testing.T) {
		flags, log, ctx := toggle(t, true)
		require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.False(t, flags.IsEnabled(flagID), "memory keeps the flag's value")
		status, err := flags.Status(flagID)
		require.NoError(t, err)
		assert.Equal(t, featureflags.SourceDefault, status.Source, "memory holds no override")
		assert.Equal(t, []string{"database write failed"}, log.list(), "nothing is announced")
	})

	t.Run("successful write", func(t *testing.T) {
		flags, log, ctx := toggle(t, false)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.True(t, flags.IsEnabled(flagID))
		assert.Equal(t, []string{"database write", "announce"}, log.list(), "the announcement follows the database write")
	})
}
