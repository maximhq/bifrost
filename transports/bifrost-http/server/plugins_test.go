package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
)

// TestTelemetryPluginTakesVirtualKeyLabelsFromStoredConfig pins that the stored
// virtual_key_labels_enabled reaches the plugin, and that without it the labels stay off.
func TestTelemetryPluginTakesVirtualKeyLabelsFromStoredConfig(t *testing.T) {
	if logger == nil {
		SetLogger(bifrost.NewNoOpLogger())
	}
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})
	for _, tc := range []struct {
		stored map[string]any
		want   bool
	}{
		{map[string]any{}, false},
		{map[string]any{"virtual_key_labels_enabled": false}, false},
		{map[string]any{"virtual_key_labels_enabled": true}, true},
	} {
		loaded, err := loadBuiltinPlugin(context.Background(), telemetry.PluginName, tc.stored, config)
		if err != nil {
			t.Fatalf("loadBuiltinPlugin(%v): %v", tc.stored, err)
		}
		p := loaded.(*telemetry.PrometheusPlugin)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
		resp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{
			MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "ctx7", ToolName: "query-docs", Latency: 250,
		}}
		if _, _, err := p.PostMCPHook(ctx, resp, nil); err != nil {
			t.Fatalf("PostMCPHook: %v", err)
		}
		mfs, err := p.GetRegistry().Gather()
		if err != nil {
			t.Fatalf("Gather: %v", err)
		}
		got, found, series := "", false, 0
		for _, mf := range mfs {
			if mf.GetName() != "bifrost_mcp_client_operation_duration_seconds" {
				continue
			}
			series = len(mf.GetMetric())
			for _, l := range mf.GetMetric()[0].GetLabel() {
				if l.GetName() == "virtual_key_id" {
					got, found = l.GetValue(), true
				}
			}
		}
		if series != 1 {
			t.Fatalf("stored %v: the tool call left %d duration series, want 1", tc.stored, series)
		}
		if found != tc.want || (tc.want && got != "vk-1") {
			t.Errorf("stored %v: virtual_key_id label present=%t value=%q, want present=%t", tc.stored, found, got, tc.want)
		}
		_ = p.Cleanup()
	}
}

// TestLoggingPluginConfigTakesCaptureClientIPFromLogsStore pins that every load of the logging plugin, a reload from the
// stored plugin config included, follows logs_store.capture_client_ip rather than whatever the plugin config carries.
func TestLoggingPluginConfigTakesCaptureClientIPFromLogsStore(t *testing.T) {
	for _, capture := range []bool{true, false} {
		bifrostConfig := &lib.Config{LogsStoreConfig: &logstore.Config{CaptureClientIP: capture}}
		// A stored plugin config, as a reload decodes it: no capture_client_ip, or a stale one.
		for _, stored := range []map[string]any{{}, {"capture_client_ip": !capture}} {
			got, err := loggingPluginConfig(stored, bifrostConfig)
			if err != nil {
				t.Fatalf("loggingPluginConfig(%v): %v", stored, err)
			}
			if got.CaptureClientIP != capture {
				t.Errorf("logs_store capture=%t, stored %v: CaptureClientIP = %t, want %t", capture, stored, got.CaptureClientIP, capture)
			}
		}
	}
	got, err := loggingPluginConfig(map[string]any{"capture_client_ip": true}, &lib.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if got.CaptureClientIP {
		t.Error("without a logs_store config, capture stays off")
	}
}

// TestGovernanceLogTimestampPrecisionFollowsTheLogsStore pins that governance compares charges
// with resets at ClickHouse's millisecond timestamps only when a ClickHouse logs store is open.
func TestGovernanceLogTimestampPrecisionFollowsTheLogsStore(t *testing.T) {
	open := struct{ logstore.LogStore }{}
	for _, tc := range []struct {
		name   string
		config *lib.Config
		want   time.Duration
	}{
		{"clickhouse", &lib.Config{LogsStore: open, LogsStoreConfig: &logstore.Config{Type: logstore.LogStoreTypeClickHouse}}, time.Millisecond},
		{"postgres", &lib.Config{LogsStore: open, LogsStoreConfig: &logstore.Config{Type: logstore.LogStoreTypePostgres}}, 0},
		{"clickhouse not open", &lib.Config{LogsStoreConfig: &logstore.Config{Type: logstore.LogStoreTypeClickHouse}}, 0},
		{"no logs store", &lib.Config{}, 0},
	} {
		if got := GovernanceLogTimestampPrecision(tc.config); got != tc.want {
			t.Errorf("%s: precision = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSavedPluginsKeepTheOrderTheyWereSavedIn checks that boot meets custom plugins in the order
// they were saved, not by name, so plugins with the same placement and order run in that order.
func TestSavedPluginsKeepTheOrderTheyWereSavedIn(t *testing.T) {
	ctx := context.Background()
	cfg := libtest.Config(t, nil, nil)
	for _, name := range []string{"zeta", "alpha", "mid"} {
		require.NoError(t, cfg.ConfigStore.CreatePlugin(ctx, &configstoreTables.TablePlugin{Name: name, Enabled: true}))
	}
	require.NoError(t, cfg.LiveStore.RefreshKind(ctx, livestore.KindPlugin))
	var names []string
	for _, p := range (&BifrostHTTPServer{Config: cfg}).SavedPlugins() {
		names = append(names, p.Name)
	}
	require.Equal(t, []string{"zeta", "alpha", "mid"}, names)
}

// dimensionCheckingStore answers CheckNamespaceDimension from the dimensions it holds and records
// each namespace it is asked about. It embeds a nil VectorStore, so any other call, CreateNamespace
// included, panics: the check before a save must only read.
type dimensionCheckingStore struct {
	vectorstore.VectorStore
	dimensions map[string]int
	readErr    error
	asked      []string
}

func (s *dimensionCheckingStore) CheckNamespaceDimension(_ context.Context, namespace string, dimension int) error {
	s.asked = append(s.asked, namespace)
	if s.readErr != nil {
		return s.readErr
	}
	if existing, ok := s.dimensions[namespace]; ok && existing != dimension {
		return fmt.Errorf("%w: namespace %q already exists with dimension %d but config requires %d", vectorstore.ErrDimensionMismatch, namespace, existing, dimension)
	}
	return nil
}

// ValidatePlugin refuses a semantic_cache config whose dimension differs from the one its namespace
// already holds, before the config is saved, and lets every other config through without changing
// the store.
func TestValidatePluginChecksTheSemanticCacheNamespaceDimension(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	directOnly := func(namespace string) map[string]any {
		config := map[string]any{"dimension": 1}
		if namespace != "" {
			config["vector_store_namespace"] = namespace
		}
		return config
	}
	server := func(store vectorstore.VectorStore) *BifrostHTTPServer {
		return &BifrostHTTPServer{Config: &lib.Config{VectorStore: store}}
	}

	t.Run("a namespace holding another dimension is refused", func(t *testing.T) {
		store := &dimensionCheckingStore{dimensions: map[string]int{"held": 1536}}
		err := server(store).ValidatePlugin(semanticcache.PluginName, true, directOnly("held"))
		require.ErrorIs(t, err, lib.ErrInvalidPluginConfig)
		require.ErrorIs(t, err, vectorstore.ErrDimensionMismatch)
		require.Contains(t, err.Error(), "already exists with dimension 1536 but config requires 1")
		require.Equal(t, []string{"held"}, store.asked)
	})

	t.Run("a namespace holding the same dimension passes", func(t *testing.T) {
		store := &dimensionCheckingStore{dimensions: map[string]int{"held": 1}}
		require.NoError(t, server(store).ValidatePlugin(semanticcache.PluginName, true, directOnly("held")))
	})

	t.Run("a namespace that does not exist yet passes", func(t *testing.T) {
		store := &dimensionCheckingStore{dimensions: map[string]int{"held": 1536}}
		require.NoError(t, server(store).ValidatePlugin(semanticcache.PluginName, true, directOnly("fresh")))
		require.Equal(t, []string{"fresh"}, store.asked)
	})

	t.Run("an unset namespace is checked under the plugin's default", func(t *testing.T) {
		store := &dimensionCheckingStore{dimensions: map[string]int{semanticcache.DefaultVectorStoreNamespace: 1536}}
		err := server(store).ValidatePlugin(semanticcache.PluginName, true, directOnly(""))
		require.ErrorIs(t, err, vectorstore.ErrDimensionMismatch)
		require.Equal(t, []string{semanticcache.DefaultVectorStoreNamespace}, store.asked)
	})

	t.Run("a store it cannot read leaves the config to the build", func(t *testing.T) {
		store := &dimensionCheckingStore{readErr: errors.New("connection refused")}
		require.NoError(t, server(store).ValidatePlugin(semanticcache.PluginName, true, directOnly("held")))
	})

	t.Run("a disabled plugin is not checked", func(t *testing.T) {
		store := &dimensionCheckingStore{dimensions: map[string]int{"held": 1536}}
		require.NoError(t, server(store).ValidatePlugin(semanticcache.PluginName, false, directOnly("held")))
		require.Empty(t, store.asked)
	})

	t.Run("no store at all passes", func(t *testing.T) {
		require.NoError(t, server(nil).ValidatePlugin(semanticcache.PluginName, true, directOnly("held")))
	})
}
