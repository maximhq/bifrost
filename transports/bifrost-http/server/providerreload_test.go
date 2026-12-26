package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// reloadTestProvider is the custom provider the reload tests write, with list_models disallowed so
// no reload reaches the network.
const reloadTestProvider schemas.ModelProvider = "custom-provider"

// reloadTestKey returns an enabled key of the reload test provider.
func reloadTestKey(id string, weight float64) schemas.Key {
	return schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}, Weight: weight}
}

// heldKeyWeight returns the weight of the key memory holds, and whether it holds it.
func heldKeyWeight(server *BifrostHTTPServer, id string) (float64, bool) {
	rec, ok := server.Config.LiveStore.Collections.ProviderKeys.Get(id)
	if !ok {
		return 0, false
	}
	return rec.Key.Weight, true
}

// TestProviderKeyReloadsBringTheirWriteIntoMemory checks the key manager calls the key routes make
// after their write: each re-reads the key the write committed, so memory holds the row as written,
// and a delete drops the key.
func TestProviderKeyReloadsBringTheirWriteIntoMemory(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, []schemas.Key{reloadTestKey("k1", 1)}, false)
	store := server.Config.ConfigStore

	added := reloadTestKey("k2", 1)
	require.NoError(t, store.CreateProviderKey(ctx, reloadTestProvider, added))
	require.NoError(t, server.ReloadProviderKey(ctx, reloadTestProvider, added))
	rec, ok := server.Config.LiveStore.Collections.ProviderKeys.Get("k2")
	require.True(t, ok, "the added key is in memory")
	require.Equal(t, "sk-k2", rec.Key.Value.GetValue())

	updated := reloadTestKey("k2", 3)
	require.NoError(t, store.UpdateProviderKey(ctx, reloadTestProvider, "k2", updated))
	require.NoError(t, server.ReloadProviderKey(ctx, reloadTestProvider, updated))
	weight, _ := heldKeyWeight(server, "k2")
	require.Equal(t, 3.0, weight, "memory holds the update as written")

	require.NoError(t, store.DeleteProviderKey(ctx, reloadTestProvider, "k2"))
	require.NoError(t, server.RemoveProviderKey(ctx, reloadTestProvider, "k2"))
	_, ok = heldKeyWeight(server, "k2")
	require.False(t, ok, "the deleted key is gone from memory")
	keys, err := lib.NewBaseAccount(server.Config).GetKeysForProvider(ctx, reloadTestProvider)
	require.NoError(t, err)
	require.Len(t, keys, 1, "only the remaining key is served")
}

// TestProviderKeyReloadsRetryAFailedReread checks a key reload re-reads its row with RefreshRetry: a
// read that fails once is retried and the reload succeeds, and when the deadline leaves no time for
// a retry the reload reports the saved write as not applied and memory keeps the previous record.
func TestProviderKeyReloadsRetryAFailedReread(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, []schemas.Key{reloadTestKey("k1", 1)}, false)
	store := server.Config.ConfigStore
	reads := &readFailures{}
	reads.install(t, store.DB())

	added := reloadTestKey("k2", 1)
	require.NoError(t, store.CreateProviderKey(ctx, reloadTestProvider, added))
	reads.left.Store(1)
	require.NoError(t, server.ReloadProviderKey(ctx, reloadTestProvider, added), "the retry reads the key")
	_, ok := heldKeyWeight(server, "k2")
	require.True(t, ok, "the retried read is published")

	updated := reloadTestKey("k2", 5)
	require.NoError(t, store.UpdateProviderKey(ctx, reloadTestProvider, "k2", updated))
	reads.left.Store(-1)
	err := server.ReloadProviderKey(shortDeadline(t), reloadTestProvider, updated)
	reads.left.Store(0)
	require.Error(t, err)
	require.True(t, lib.IsSavedNotApplied(err), "the update is saved but not loaded: %v", err)
	weight, _ := heldKeyWeight(server, "k2")
	require.Equal(t, 1.0, weight, "the previous record stays")
}

// TestProviderKeyDeleteDropsTheKeyWithoutReadingTheDatabase checks a key delete's manager call drops
// the key from memory without a read: when the database becomes unreadable right after the delete
// commits, the deleted key still stops being served.
func TestProviderKeyDeleteDropsTheKeyWithoutReadingTheDatabase(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, []schemas.Key{reloadTestKey("k1", 1), reloadTestKey("k2", 1)}, false)
	store := server.Config.ConfigStore
	require.NoError(t, store.DeleteProviderKey(ctx, reloadTestProvider, "k2"))
	var failed atomic.Int32
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:unreadable", func(tx *gorm.DB) {
		failed.Add(1)
		_ = tx.AddError(errors.New("database unreachable"))
	}))

	require.NoError(t, server.RemoveProviderKey(ctx, reloadTestProvider, "k2"))
	require.Zero(t, failed.Load(), "the removal read nothing")
	keys, err := lib.NewBaseAccount(server.Config).GetKeysForProvider(ctx, reloadTestProvider)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, "k1", keys[0].ID, "the deleted key is no longer served")
}

// TestAProviderCreatedAgainUnderItsNameReadsTheKeysGrantingItAgain checks a provider deleted and
// created again under its name, which a node hears only as the new provider's save: its reload reads
// the provider on its new row and reads again the virtual keys that granted it, so no key keeps the
// grant the delete removed from its rows.
func TestAProviderCreatedAgainUnderItsNameReadsTheKeysGrantingItAgain(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, []schemas.Key{reloadTestKey("k1", 1)}, false)
	store := server.Config.ConfigStore
	require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true)}))
	require.NoError(t, store.CreateVirtualKeyProviderConfig(ctx, &configstoreTables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-1", Provider: string(reloadTestProvider), AllowedModels: schemas.WhiteList{"*"}}))
	require.NoError(t, server.Config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1"}}))
	granted := func() bool {
		t.Helper()
		vk, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
		require.True(t, ok, "the key is in memory")
		return vk.Grants != nil && slices.ContainsFunc(vk.Grants.Providers, func(g registry.ProviderGrant) bool { return g.Provider == string(reloadTestProvider) })
	}
	require.True(t, granted(), "the key grants the provider")

	cfg, err := store.GetProviderConfig(ctx, reloadTestProvider)
	require.NoError(t, err)
	require.NoError(t, store.DeleteProvider(ctx, reloadTestProvider))
	require.NoError(t, store.AddProvider(ctx, reloadTestProvider, *cfg))
	require.NoError(t, server.ReloadProvider(ctx, reloadTestProvider))
	require.False(t, granted(), "the key no longer grants the provider, as its rows do not")
}

// rearmRecorder is a base plugin that records each provider the complexity classifier is re-armed
// for.
type rearmRecorder struct {
	rearmed []schemas.ModelProvider
}

// GetName names the recorder.
func (r *rearmRecorder) GetName() string { return "rearm-recorder" }

// Cleanup does nothing.
func (r *rearmRecorder) Cleanup() error { return nil }

// RearmComplexitySemanticClassifier records provider.
func (r *rearmRecorder) RearmComplexitySemanticClassifier(provider schemas.ModelProvider) {
	r.rearmed = append(r.rearmed, provider)
}

// TestProviderAndKeyReloadsRearmTheComplexityClassifier checks every provider and key reload
// re-arms the complexity router's semantic classifier for the provider once memory followed the
// write, so the node that took the request and any node applying the same reload re-arm alike.
func TestProviderAndKeyReloadsRearmTheComplexityClassifier(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, []schemas.Key{reloadTestKey("k1", 1)}, false)
	recorder := &rearmRecorder{}
	server.Config.BasePlugins.Store(&[]schemas.BasePlugin{recorder})
	store := server.Config.ConfigStore

	require.NoError(t, server.ReloadProvider(ctx, reloadTestProvider))
	added := reloadTestKey("k2", 1)
	require.NoError(t, store.CreateProviderKey(ctx, reloadTestProvider, added))
	require.NoError(t, server.ReloadProviderKey(ctx, reloadTestProvider, added))
	require.NoError(t, store.DeleteProviderKey(ctx, reloadTestProvider, "k2"))
	require.NoError(t, server.RemoveProviderKey(ctx, reloadTestProvider, "k2"))

	require.Equal(t, []schemas.ModelProvider{reloadTestProvider, reloadTestProvider, reloadTestProvider}, recorder.rearmed)
}

// TestReloadProviderBuildsAnAddedOrEditedProvider checks the provider reload builds the provider's
// instance whether the write added or edited it, and answers an instance the client cannot build as
// not applied, which is saved but not applied, with the record in memory.
func TestReloadProviderBuildsAnAddedOrEditedProvider(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, nil, true)
	require.NoError(t, server.Client.RemoveProvider(reloadTestProvider))

	require.NoError(t, server.ReloadProvider(ctx, reloadTestProvider))
	require.Contains(t, runningProviders(t, server), reloadTestProvider, "an added provider is built at once")

	// A client that is shutting down refuses every build.
	server.Client.Shutdown()
	err := server.ReloadProvider(ctx, reloadTestProvider)
	require.True(t, lib.IsNotApplied(err), "a refused build is not applied: %v", err)
	require.True(t, lib.IsSavedNotApplied(err), "the route answers it as saved but not applied: %v", err)
	require.Contains(t, err.Error(), "shutting down")
	require.True(t, server.Config.IsProviderConfigured(reloadTestProvider), "memory holds the write")
}

// runningProviders lists the providers the client runs an instance of, without preparing any.
func runningProviders(t *testing.T, server *BifrostHTTPServer) []schemas.ModelProvider {
	t.Helper()
	running, err := server.Client.GetConfiguredProviders()
	if err != nil {
		return nil
	}
	return running
}

// TestReloadProviderStopsAProviderWhoseRowIsGone checks that a reload whose refresh finds the
// provider's row gone drops the record and stops the provider's instance with it, so the runtime
// never serves a provider memory no longer holds, and answers not found.
func TestReloadProviderStopsAProviderWhoseRowIsGone(t *testing.T) {
	ctx := context.Background()
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, nil, true)
	configured, err := server.Client.GetConfiguredProviders()
	require.NoError(t, err)
	require.Contains(t, configured, reloadTestProvider, "fixture check: the client runs the provider")

	require.NoError(t, server.Config.ConfigStore.DeleteProvider(ctx, reloadTestProvider))
	require.ErrorIs(t, server.ReloadProvider(ctx, reloadTestProvider), lib.ErrNotFound)
	require.False(t, server.Config.IsProviderConfigured(reloadTestProvider), "the record leaves memory")
	configured, err = server.Client.GetConfiguredProviders()
	require.NoError(t, err)
	require.NotContains(t, configured, reloadTestProvider, "and the instance is stopped")
}

// TestProviderUpdateReadsTheProviderOnceAfterItsWrite checks the provider update route reads the
// provider's row once after its write: the manager's re-read, which memory and the rebuilt
// instance both take the row from.
func TestProviderUpdateReadsTheProviderOnceAfterItsWrite(t *testing.T) {
	server := newReloadProviderServer(t, catalogForTest(t, nil), reloadTestProvider, nil, true)
	providerHandler, err := handlers.NewProviderHandler(server, server.Config, server.Client)
	require.NoError(t, err)
	r := router.New()
	providerHandler.RegisterRoutes(r)
	table := configstoreTables.TableProvider{}.TableName()
	var written atomic.Bool
	var reads atomic.Int32
	db := server.Config.ConfigStore.DB()
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:provider_written", func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			written.Store(true)
		}
	}))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:provider_reads", func(tx *gorm.DB) {
		if written.Load() && tx.Statement.Table == table {
			reads.Add(1)
		}
	}))

	status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/providers/"+string(reloadTestProvider),
		`{"concurrency_and_buffer_size":{"concurrency":2,"buffer_size":4},"custom_provider_config":{"base_provider_type":"openai","is_key_less":true,"allowed_requests":{"list_models":false}}}`)

	require.Equal(t, fasthttp.StatusOK, status, body)
	require.True(t, written.Load(), "fixture check: the update wrote the provider")
	require.Equal(t, int32(1), reads.Load(), "reads of the provider's row after its write")
	rec, ok := server.Config.LiveStore.Collections.Providers.Get(string(reloadTestProvider))
	require.True(t, ok)
	require.Equal(t, 2, rec.Config.ConcurrencyAndBufferSize.Concurrency, "memory holds the update")
}

// TestAStatusUpdateServesAnEditItsNodeMissed checks that writing a model discovery status, which
// re-reads the whole row, also rebuilds a provider whose settings changed in the row and were never
// followed here: from then on the record shows the edit as followed, so nothing later would. A
// status that changed alone rebuilds nothing, so it asks the upstream for no models.
func TestAStatusUpdateServesAnEditItsNodeMissed(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	const provider = schemas.ModelProvider("status-local")
	key := schemas.Key{ID: "key-1", Name: "key-1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}

	for _, tc := range []struct {
		name    string
		keyless bool
		missed  func(t *testing.T, store configstore.ConfigStore, config configstore.ProviderConfig, url string)
		rebuilt bool
	}{
		{name: "status alone, keyless", keyless: true},
		{name: "status alone, keyed"},
		{name: "a missed base URL", keyless: true, rebuilt: true, missed: func(t *testing.T, store configstore.ConfigStore, config configstore.ProviderConfig, url string) {
			config.NetworkConfig = &schemas.NetworkConfig{BaseURL: url, AllowPrivateNetwork: true}
			require.NoError(t, store.UpdateProvider(context.Background(), provider, config))
		}},
		{name: "a missed key edit", rebuilt: true, missed: func(t *testing.T, store configstore.ConfigStore, _ configstore.ProviderConfig, _ string) {
			edited := key
			edited.Models = schemas.WhiteList{"gpt-4o"}
			require.NoError(t, store.UpdateProviderKey(context.Background(), provider, key.ID, edited))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits [2]atomic.Int64 // chat requests and model lists answered by the old and the new upstream
			var lists atomic.Int64
			upstream := func(i int) string {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodGet {
						lists.Add(1)
						fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o","object":"model"}]}`)
						return
					}
					hits[i].Add(1)
					fmt.Fprint(w, `{"id":"1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
				}))
				t.Cleanup(ts.Close)
				return ts.URL
			}
			before, after := upstream(0), upstream(1)
			config := configstore.ProviderConfig{
				NetworkConfig:        &schemas.NetworkConfig{BaseURL: before, AllowPrivateNetwork: true},
				CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: tc.keyless},
			}
			keys := map[schemas.ModelProvider][]schemas.Key{}
			status := schemas.KeyStatus{Provider: provider, Status: schemas.KeyStatusListModelsFailed}
			if !tc.keyless {
				keys[provider] = []schemas.Key{key}
				status.KeyID = key.ID
			}
			cfg := libtest.WithProviders(t, &lib.Config{ModelCatalog: catalogForTest(t, nil)}, map[schemas.ModelProvider]configstore.ProviderConfig{provider: config}, keys)
			server := &BifrostHTTPServer{Config: cfg, Client: newProviderClient(t, cfg)}
			t.Cleanup(func() { schemas.UnregisterKnownProvider(provider) })
			if tc.missed != nil {
				tc.missed(t, cfg.ConfigStore, config, after)
			}

			server.updateKeyStatus(context.Background(), []schemas.KeyStatus{status})

			require.Equal(t, tc.rebuilt, lists.Load() > 0, "a rebuilt provider lists its models again")
			_, bifrostErr := server.Client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.BifrostChatRequest{
				Provider: provider, Model: "gpt-4o",
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
			})
			require.Nil(t, bifrostErr)
			serving := 0
			if tc.rebuilt && tc.keyless {
				serving = 1
			}
			require.EqualValues(t, 1, hits[serving].Load(), "the upstream the row names answers")
		})
	}
}

// TestAStatusUpdateWhoseRereadFailsKeepsTheRecord checks a model discovery status whose row is
// written and then cannot be read again: the row holds the status, memory keeps the whole previous
// record and the provider is not rebuilt. The status still differs from the record, so its next
// report reads the row and serves what changed in it.
func TestAStatusUpdateWhoseRereadFailsKeepsTheRecord(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	const provider = schemas.ModelProvider("status-unread")
	key := schemas.Key{ID: "key-1", Name: "key-1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}

	for _, keyless := range []bool{true, false} {
		t.Run(fmt.Sprintf("keyless=%t", keyless), func(t *testing.T) {
			var lists atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				lists.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o","object":"model"}]}`)
			}))
			t.Cleanup(ts.Close)
			config := configstore.ProviderConfig{
				NetworkConfig:        &schemas.NetworkConfig{BaseURL: ts.URL, AllowPrivateNetwork: true},
				CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: keyless},
			}
			keys := map[schemas.ModelProvider][]schemas.Key{}
			status := schemas.KeyStatus{Provider: provider, Status: schemas.KeyStatusListModelsFailed}
			ref := livestore.Ref{Kind: livestore.KindProvider, ID: string(provider)}
			if !keyless {
				keys[provider] = []schemas.Key{key}
				status.KeyID = key.ID
				ref = livestore.Ref{Kind: livestore.KindProviderKey, ID: key.ID}
			}
			cfg := libtest.WithProviders(t, &lib.Config{ModelCatalog: catalogForTest(t, nil)}, map[schemas.ModelProvider]configstore.ProviderConfig{provider: config}, keys)
			server := &BifrostHTTPServer{Config: cfg, Client: newProviderClient(t, cfg)}
			t.Cleanup(func() { schemas.UnregisterKnownProvider(provider) })
			store := cfg.ConfigStore
			if keyless {
				missed := config
				missed.NetworkConfig = &schemas.NetworkConfig{BaseURL: ts.URL + "/v2", AllowPrivateNetwork: true}
				require.NoError(t, store.UpdateProvider(context.Background(), provider, missed))
			} else {
				missed := key
				missed.Models = schemas.WhiteList{"gpt-4o"}
				require.NoError(t, store.UpdateProviderKey(context.Background(), provider, key.ID, missed))
			}

			// Every read fails from the status write on, and the retries end shortly after it.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := &readFailures{}
			reads.install(t, store.DB())
			require.NoError(t, store.DB().Callback().Update().After("gorm:update").Register("test:reads_fail_after_the_write", func(*gorm.DB) {
				reads.left.Store(-1)
				time.AfterFunc(100*time.Millisecond, cancel)
			}))
			settings := server.providerSettings(ref)
			server.updateKeyStatus(ctx, []schemas.KeyStatus{status})
			reads.left.Store(0)
			require.NoError(t, store.DB().Callback().Update().Remove("test:reads_fail_after_the_write"))

			var stored string
			if keyless {
				require.NoError(t, store.DB().Model(&configstoreTables.TableProvider{}).Where("name = ?", string(provider)).Pluck("status", &stored).Error)
			} else {
				require.NoError(t, store.DB().Model(&configstoreTables.TableKey{}).Where("key_id = ?", key.ID).Pluck("status", &stored).Error)
			}
			require.Equal(t, string(status.Status), stored, "the row holds the status")
			held, _, found := server.currentKeyStatus(status)
			require.True(t, found)
			require.NotEqual(t, stored, held, "memory keeps the previous status")
			require.Equal(t, settings, server.providerSettings(ref), "memory keeps the previous settings")
			require.Zero(t, lists.Load(), "nothing was rebuilt")

			server.updateKeyStatus(context.Background(), []schemas.KeyStatus{status})
			held, _, _ = server.currentKeyStatus(status)
			require.NotEqual(t, settings, server.providerSettings(ref), "the next report reads the row, with the edit in it")
			require.NotZero(t, lists.Load(), "and the provider is rebuilt from it")
			require.Equal(t, string(schemas.KeyStatusSuccess), held, "the rebuilt provider listed its models, which reports its own status")
		})
	}
}
