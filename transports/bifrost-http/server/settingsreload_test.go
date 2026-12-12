package server

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
)

// TestReloadClientConfigRebuildsTheHeaderMatcher checks that re-reading the client settings, as
// every node does after a save, rebuilds the compiled header matcher from the stored header
// filter, with nothing but the stored row to go on.
func TestReloadClientConfigRebuildsTheHeaderMatcher(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	ctx := context.Background()
	cfg := libtest.WithSettings(t, libtest.Config(t, nil, nil), libtest.Settings{Client: &configstore.ClientConfig{}})
	require.True(t, cfg.GetHeaderMatcher().ShouldAllow("x-tenant"))

	require.NoError(t, cfg.ConfigStore.UpdateClientConfig(ctx, &configstore.ClientConfig{
		HeaderFilterConfig: &configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-tenant"}},
	}))
	server := &BifrostHTTPServer{Config: cfg}
	require.NoError(t, server.ReloadClientConfigFromConfigStore(ctx))

	require.False(t, cfg.GetHeaderMatcher().ShouldAllow("x-tenant"), "the matcher follows the stored header filter")
	require.Equal(t, []string{"x-tenant"}, cfg.ClientSettings().HeaderFilterConfig.Denylist)
}

// TestUpdateSyncConfigReadsTheStoredFrameworkSettings checks that applying a framework settings
// change re-reads the stored settings rather than using the copy this node held, so the node that
// did not take the save follows it too.
func TestUpdateSyncConfigReadsTheStoredFrameworkSettings(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	ctx := context.Background()
	cfg := libtest.Config(t, nil, nil)
	server := &BifrostHTTPServer{Config: cfg}
	interval := int64(7200)
	require.NoError(t, cfg.ConfigStore.UpdateFrameworkConfig(ctx, &configstoreTables.TableFrameworkConfig{LiveModelsSyncInterval: &interval}))

	// No model catalog runs in this test, so the call ends there, after the re-read.
	require.ErrorContains(t, server.UpdateSyncConfig(ctx), "pricing manager not found")
	require.Equal(t, 2*time.Hour, server.LiveModelsSyncInterval(), "the stored interval is the one in effect")
}
