package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	dynamicPlugins "github.com/maximhq/bifrost/framework/plugins"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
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

// declaringDynamicPlugin is a .so adapter, which has every hook method, that declares only kinds.
type declaringDynamicPlugin struct {
	*dynamicPlugins.DynamicPlugin
	name  string
	kinds []schemas.PluginType
}

func (p *declaringDynamicPlugin) GetName() string { return p.name }
func (p *declaringDynamicPlugin) Cleanup() error  { return nil }
func (p *declaringDynamicPlugin) DeclaresPluginType(t schemas.PluginType) bool {
	return slices.Contains(p.kinds, t)
}

func TestInferPluginTypesHonoursDeclaredKinds(t *testing.T) {
	plain := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "all"}
	// Without a declarer every interface the Go type has counts.
	all := InferPluginTypes(struct{ *dynamicPlugins.DynamicPlugin }{plain.DynamicPlugin})
	want := []schemas.PluginType{schemas.PluginTypeLLM, schemas.PluginTypeMCP, schemas.PluginTypeA2A, schemas.PluginTypeHTTP}
	if !slices.Equal(all, want) {
		t.Fatalf("InferPluginTypes(.so adapter) = %v, want %v", all, want)
	}
	plain.kinds = []schemas.PluginType{schemas.PluginTypeHTTP}
	if got := InferPluginTypes(plain); !slices.Equal(got, []schemas.PluginType{schemas.PluginTypeHTTP}) {
		t.Fatalf("InferPluginTypes(HTTP only) = %v", got)
	}
	plain.kinds = nil
	if got := InferPluginTypes(plain); len(got) != 0 {
		t.Fatalf("InferPluginTypes(no hooks) = %v, want none", got)
	}
}

func TestTouchesObservabilityCoversTheReplacedInstance(t *testing.T) {
	observing := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "p", kinds: []schemas.PluginType{schemas.PluginTypeObservability}}
	silent := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "p", kinds: []schemas.PluginType{schemas.PluginTypeLLM}}
	for _, tc := range []struct {
		name             string
		previous, plugin schemas.BasePlugin
		want             bool
	}{
		{"new instance observes", nil, observing, true},
		{"replaced instance observed", observing, silent, true},
		{"neither observes", silent, silent, false},
		{"first load without Inject", nil, silent, false},
	} {
		if got := touchesObservability(tc.previous, tc.plugin); got != tc.want {
			t.Errorf("%s: touchesObservability = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestCollectObservabilityPluginsIncludesObserversWithoutRequestHooks(t *testing.T) {
	config := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	observerOnly := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "observer-only", kinds: []schemas.PluginType{schemas.PluginTypeObservability}}
	everything := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "everything", kinds: []schemas.PluginType{schemas.PluginTypeLLM, schemas.PluginTypeMCP, schemas.PluginTypeObservability}}
	silent := &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "silent", kinds: []schemas.PluginType{schemas.PluginTypeLLM}}
	for _, p := range []schemas.BasePlugin{observerOnly, everything, silent} {
		if err := config.ReloadPlugin(p); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for _, p := range (&BifrostHTTPServer{Config: config}).CollectObservabilityPlugins() {
		names = append(names, p.GetName())
	}
	// Each observer appears once, whatever other kinds it declares.
	if want := []string{"observer-only", "everything"}; !slices.Equal(names, want) {
		t.Fatalf("CollectObservabilityPlugins = %v, want %v", names, want)
	}
}

// countingPlugin declares kinds and counts the Cleanup calls it receives.
type countingPlugin struct {
	*declaringDynamicPlugin
	cleanups atomic.Int32
}

func (p *countingPlugin) Cleanup() error {
	p.cleanups.Add(1)
	return nil
}

func newCountingPlugin(name string, kinds ...schemas.PluginType) *countingPlugin {
	return &countingPlugin{declaringDynamicPlugin: &declaringDynamicPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: name, kinds: kinds}}
}

// TestPluginsOutsideCorePipelinesAreCleanedUp pins that a plugin no core pipeline holds, such as
// an HTTP-only one, is cleaned up exactly once when it is replaced, removed or shut down, and that
// a plugin core holds is still cleaned up by core alone.
func TestPluginsOutsideCorePipelinesAreCleanedUp(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	cfg := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	server := &BifrostHTTPServer{Config: cfg, Client: client, Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)}
	ctx := context.Background()

	first := newCountingPlugin("http-only", schemas.PluginTypeHTTP)
	require.NoError(t, server.SyncLoadedPlugin(ctx, "http-only", first, nil, nil))
	second := newCountingPlugin("http-only", schemas.PluginTypeHTTP)
	require.NoError(t, server.SyncLoadedPlugin(ctx, "http-only", second, nil, nil))
	require.EqualValues(t, 1, first.cleanups.Load(), "the replaced HTTP-only instance was not cleaned up")
	require.EqualValues(t, 0, second.cleanups.Load(), "the live instance was cleaned up")

	require.NoError(t, server.RemovePlugin(ctx, "http-only"))
	require.EqualValues(t, 1, second.cleanups.Load(), "the removed HTTP-only instance was not cleaned up")

	// An instance core holds is cleaned up by core when replaced, and only once.
	llm := newCountingPlugin("llm", schemas.PluginTypeLLM, schemas.PluginTypeHTTP)
	require.NoError(t, server.SyncLoadedPlugin(ctx, "llm", llm, nil, nil))
	require.NoError(t, server.SyncLoadedPlugin(ctx, "llm", newCountingPlugin("llm", schemas.PluginTypeHTTP), nil, nil))
	require.EqualValues(t, 1, llm.cleanups.Load(), "an instance leaving core's LLM pipeline must be cleaned up once")

	// At shutdown, everything core does not clean up itself.
	remaining := newCountingPlugin("http-at-shutdown", schemas.PluginTypeHTTP)
	coreHeld := newCountingPlugin("core-held", schemas.PluginTypeMCP)
	require.NoError(t, server.SyncLoadedPlugin(ctx, "http-at-shutdown", remaining, nil, nil))
	require.NoError(t, server.SyncLoadedPlugin(ctx, "core-held", coreHeld, nil, nil))
	a2aHeld := newCountingPlugin("a2a-held", schemas.PluginTypeA2A)
	require.NoError(t, server.SyncLoadedPlugin(ctx, "a2a-held", a2aHeld, nil, nil))
	server.cleanupPluginsOutsideCore()
	require.EqualValues(t, 0, a2aHeld.cleanups.Load(), "a plugin in core's A2A pipeline, which core cleans up at shutdown, was cleaned up twice")
	require.EqualValues(t, 1, remaining.cleanups.Load(), "a plugin outside core was not cleaned up at shutdown")
	require.EqualValues(t, 0, coreHeld.cleanups.Load(), "a plugin core cleans up at shutdown was cleaned up twice")
}

// valueHTTPPlugin is an HTTP-only plugin with value receivers that holds a map, so two values
// of it cannot be compared with ==.
type valueHTTPPlugin struct {
	*dynamicPlugins.DynamicPlugin
	name     string
	labels   map[string]string
	cleanups *atomic.Int32
}

func (p valueHTTPPlugin) GetName() string { return p.name }
func (p valueHTTPPlugin) Cleanup() error {
	p.cleanups.Add(1)
	return nil
}
func (p valueHTTPPlugin) DeclaresPluginType(t schemas.PluginType) bool {
	return t == schemas.PluginTypeHTTP
}

func TestReplacingAValueHTTPPluginCleansItUpWithoutComparingIt(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	cfg := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	server := &BifrostHTTPServer{Config: cfg, Client: client, Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)}
	ctx := context.Background()

	var firstCleanups, secondCleanups atomic.Int32
	first := valueHTTPPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "valued", labels: map[string]string{"v": "1"}, cleanups: &firstCleanups}
	second := valueHTTPPlugin{DynamicPlugin: &dynamicPlugins.DynamicPlugin{}, name: "valued", labels: map[string]string{"v": "2"}, cleanups: &secondCleanups}
	require.NoError(t, server.SyncLoadedPlugin(ctx, "valued", first, nil, nil))
	var reloadErr error
	require.NotPanics(t, func() { reloadErr = server.SyncLoadedPlugin(ctx, "valued", second, nil, nil) }, "replacing a value plugin compared it with ==")
	require.NoError(t, reloadErr)
	held := cfg.GetLoadedHTTPTransportPlugins()
	require.Len(t, held, 1)
	require.True(t, schemas.SamePluginInstance(held[0], second), "the HTTP pipeline does not hold the replacement")
	require.EqualValues(t, 1, firstCleanups.Load(), "the replaced value plugin was not cleaned up")
	require.EqualValues(t, 0, secondCleanups.Load(), "the live value plugin was cleaned up")
}

// headerObserver is an observability-only plugin that asks the tracer to capture one header,
// and records, when cleaned up, which header patterns the tracer still had.
type headerObserver struct {
	*countingPlugin
	header       string
	tracer       *tracing.Tracer
	atCleanupHas atomic.Bool
}

func (p *headerObserver) RequestHeaderPatterns() []string { return []string{p.header} }
func (p *headerObserver) Cleanup() error {
	p.atCleanupHas.Store(slices.Contains(p.tracer.CollectRequestHeaderPatterns(), p.header))
	return p.countingPlugin.Cleanup()
}

// TestObservabilityPluginLeavesTheTracerBeforeCleanup pins that a replaced or removed
// observability plugin is out of the tracer's plugin list before its Cleanup runs, so no new
// trace export reaches an instance that is closing.
func TestObservabilityPluginLeavesTheTracerBeforeCleanup(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	cfg := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, noopTestLogger{}), nil, noopTestLogger{})
	server := &BifrostHTTPServer{
		Config:            cfg,
		Client:            client,
		Ctx:               schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		TracingMiddleware: handlers.NewTracingMiddleware(tracer),
	}
	ctx := context.Background()
	// Core cleans up an instance its LLM pipeline holds; the server cleans up the rest.
	for _, kinds := range [][]schemas.PluginType{
		{schemas.PluginTypeObservability},
		{schemas.PluginTypeLLM, schemas.PluginTypeObservability},
	} {
		observer := func(header string) *headerObserver {
			return &headerObserver{countingPlugin: newCountingPlugin("observer", kinds...), header: header, tracer: tracer}
		}
		first := observer("x-first")
		require.NoError(t, server.SyncLoadedPlugin(ctx, "observer", first, nil, nil))
		require.Contains(t, tracer.CollectRequestHeaderPatterns(), "x-first")
		second := observer("x-second")
		require.NoError(t, server.SyncLoadedPlugin(ctx, "observer", second, nil, nil))
		require.EqualValues(t, 1, first.cleanups.Load(), "kinds %v", kinds)
		require.False(t, first.atCleanupHas.Load(), "kinds %v: the replaced observer was still in the tracer when it was cleaned up", kinds)

		require.NoError(t, server.RemovePlugin(ctx, "observer"))
		require.EqualValues(t, 1, second.cleanups.Load(), "kinds %v", kinds)
		require.False(t, second.atCleanupHas.Load(), "kinds %v: the removed observer was still in the tracer when it was cleaned up", kinds)
	}
}

func TestConcurrentObservabilityChangesNeverRepublishARemovedObserver(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	cfg := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, noopTestLogger{}), nil, noopTestLogger{})
	server := &BifrostHTTPServer{
		Config:            cfg,
		Client:            client,
		Ctx:               schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		TracingMiddleware: handlers.NewTracingMiddleware(tracer),
	}
	ctx := context.Background()
	observer := func(name, header string) *headerObserver {
		return &headerObserver{countingPlugin: newCountingPlugin(name, schemas.PluginTypeObservability), header: header, tracer: tracer}
	}
	for i := 0; i < 500; i++ {
		require.NoError(t, server.SyncLoadedPlugin(ctx, "removed", observer("removed", "x-removed"), nil, nil))
		require.NoError(t, server.SyncLoadedPlugin(ctx, "kept", observer("kept", "x-kept"), nil, nil))
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		var removeErr, reloadErr error
		go func() { defer wg.Done(); <-start; removeErr = server.RemovePlugin(ctx, "removed") }()
		go func() {
			defer wg.Done()
			<-start
			reloadErr = server.SyncLoadedPlugin(ctx, "kept", observer("kept", "x-kept-new"), nil, nil)
		}()
		close(start)
		wg.Wait()
		require.NoError(t, removeErr, "iteration %d", i)
		require.NoError(t, reloadErr, "iteration %d", i)
		patterns := tracer.CollectRequestHeaderPatterns()
		require.NotContains(t, patterns, "x-removed",
			"iteration %d: a reload published its older set after the removal took the observer out", i)
		require.Contains(t, patterns, "x-kept-new", "iteration %d: the reloaded observer is not the one published", i)
		require.NotContains(t, patterns, "x-kept", "iteration %d: the replaced observer is still published", i)
		require.NoError(t, server.RemovePlugin(ctx, "kept"))
	}
}

// TestConcurrentChangesToOnePluginCleanEachInstanceOnce pins that overlapping reloads and a
// removal of one plugin name, for a plugin no core pipeline holds, clean up every instance that
// left the registry exactly once.
func TestConcurrentChangesToOnePluginCleanEachInstanceOnce(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	cfg := libtest.FileOnly(t, &lib.Config{}, nil, nil)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	server := &BifrostHTTPServer{Config: cfg, Client: client, Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)}
	ctx := context.Background()
	for i := 0; i < 2000; i++ {
		instances := []*countingPlugin{
			newCountingPlugin("http-only", schemas.PluginTypeHTTP),
			newCountingPlugin("http-only", schemas.PluginTypeHTTP),
			newCountingPlugin("http-only", schemas.PluginTypeHTTP),
		}
		require.NoError(t, server.SyncLoadedPlugin(ctx, "http-only", instances[0], nil, nil))
		var wg sync.WaitGroup
		start := make(chan struct{})
		reloadErrs := make([]error, len(instances)-1)
		for n, instance := range instances[1:] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				reloadErrs[n] = server.SyncLoadedPlugin(ctx, "http-only", instance, nil, nil)
			}()
		}
		close(start)
		wg.Wait()
		for n, reloadErr := range reloadErrs {
			require.NoError(t, reloadErr, "iteration %d: concurrent reload %d", i, n+1)
		}
		require.NoError(t, server.RemovePlugin(ctx, "http-only"))
		for n, instance := range instances {
			require.EqualValues(t, 1, instance.cleanups.Load(), "iteration %d: instance %d was not cleaned up exactly once", i, n)
		}
	}
}

const serverTestStarlarkScript = "def pre_llm_hook(ctx, req):\n    req.model = 'gpt-4o-mini'\n"

func TestInstantiatePluginFromSourceLoadsStarlark(t *testing.T) {
	prev := logger
	logger = noopTestLogger{}
	defer func() { logger = prev }()
	cfg := libtest.FileOnly(t, &lib.Config{StarlarkLoader: dynamicPlugins.NewStarlarkPluginLoader(nil)}, nil, nil)
	src := serverTestStarlarkScript
	plugin, err := InstantiatePluginFromSource(context.Background(), "rewrite", &schemas.PluginSource{Source: &src}, map[string]any{"n": 1}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plugin.(*dynamicPlugins.StarlarkPlugin); !ok {
		t.Fatalf("plugin = %T, want a Starlark plugin", plugin)
	}
	if plugin.GetName() != "rewrite" {
		t.Errorf("name = %q, want the configured one", plugin.GetName())
	}
	if got := InferPluginTypes(plugin); !slices.Equal(got, []schemas.PluginType{schemas.PluginTypeLLM}) {
		t.Errorf("types = %v, want only llm", got)
	}
}

func TestInstantiatePluginFromSourceRefusesAnInvalidSource(t *testing.T) {
	prev := logger
	logger = noopTestLogger{}
	defer func() { logger = prev }()
	cfg := libtest.FileOnly(t, &lib.Config{StarlarkLoader: dynamicPlugins.NewStarlarkPluginLoader(nil)}, nil, nil)
	goType := schemas.CustomPluginTypeGo
	_, err := InstantiatePluginFromSource(context.Background(), "bad", &schemas.PluginSource{Type: &goType}, nil, cfg)
	if !errors.Is(err, lib.ErrInvalidPluginConfig) {
		t.Fatalf("err = %v, want an invalid plugin config error", err)
	}
	src := serverTestStarlarkScript
	_, err = InstantiatePluginFromSource(context.Background(), "nostar", &schemas.PluginSource{Source: &src}, nil, libtest.FileOnly(t, &lib.Config{}, nil, nil))
	if err == nil || !strings.Contains(err.Error(), "starlark plugins are not available") {
		t.Fatalf("err = %v, want starlark unavailable", err)
	}
}

// TestLoadCustomPluginsStarlark pins boot loading: an enabled script is loaded under its
// configured name, and a disabled one is reported disabled without being fetched or run.
func TestLoadCustomPluginsStarlark(t *testing.T) {
	prev := logger
	logger = noopTestLogger{}
	defer func() { logger = prev }()
	enabled, disabled, broken := serverTestStarlarkScript, "fail('must not run')\n", "def pre_llm_hook(ctx, req:\n"
	ctx := context.Background()
	cfg := libtest.Config(t, nil, nil)
	cfg.StarlarkLoader = dynamicPlugins.NewStarlarkPluginLoader(nil)
	for _, row := range []*configstoreTables.TablePlugin{
		{Name: "script-on", Enabled: true, IsCustom: true, Source: &enabled},
		{Name: "script-off", Enabled: false, IsCustom: true, Source: &disabled},
		{Name: "script-broken", Enabled: true, IsCustom: true, Source: &broken},
	} {
		require.NoError(t, cfg.ConfigStore.CreatePlugin(ctx, row))
	}
	require.NoError(t, cfg.LiveStore.RefreshKind(ctx, livestore.KindPlugin))
	s := &BifrostHTTPServer{Config: cfg}
	if err := s.loadCustomPlugins(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.FindPluginByName("script-on"); err != nil {
		t.Errorf("enabled script not loaded: %v", err)
	}
	if _, err := cfg.FindPluginByName("script-off"); err == nil {
		t.Error("a disabled script must not be loaded")
	}
	statuses := map[string]schemas.PluginStatus{}
	for _, st := range cfg.GetPluginStatus() {
		statuses[st.Name] = st
	}
	if statuses["script-on"].Status != schemas.PluginStatusActive {
		t.Errorf("script-on status = %+v, want active", statuses["script-on"])
	}
	if statuses["script-off"].Status != schemas.PluginStatusDisabled {
		t.Errorf("script-off status = %+v, want disabled", statuses["script-off"])
	}
	// A stored script that does not compile is skipped with its error, and the rest still load.
	if _, err := cfg.FindPluginByName("script-broken"); err == nil {
		t.Error("a script that does not compile must not be loaded")
	}
	if st := statuses["script-broken"]; st.Status != schemas.PluginStatusError || len(st.Logs) == 0 || !strings.Contains(st.Logs[0], "error loading plugin script-broken") {
		t.Errorf("script-broken status = %+v, want error with the load failure", st)
	}
}

// recordingTestLogger keeps every line logged at Info or Error.
type recordingTestLogger struct {
	noopTestLogger
	lines *[]string
}

func (l recordingTestLogger) Info(format string, args ...any) {
	*l.lines = append(*l.lines, fmt.Sprintf(format, args...))
}
func (l recordingTestLogger) Error(format string, args ...any) {
	*l.lines = append(*l.lines, fmt.Sprintf(format, args...))
}

// urlRecordingLoader is a Go plugin loader that fails every load.
type urlRecordingLoader struct{}

func (urlRecordingLoader) LoadPlugin(string, any) (schemas.BasePlugin, error) {
	return nil, errors.New("not loadable")
}
func (urlRecordingLoader) VerifyBasePlugin(string) (string, error) {
	return "", errors.New("not loadable")
}

// TestLoadingAPluginLogsNoURLCredentials pins that loading a custom plugin of either kind from
// a URL logs the URL without its userinfo and query, which may hold a token.
func TestLoadingAPluginLogsNoURLCredentials(t *testing.T) {
	var lines []string
	prev := logger
	logger = recordingTestLogger{lines: &lines}
	defer func() { logger = prev }()
	cfg := libtest.FileOnly(t, &lib.Config{StarlarkLoader: dynamicPlugins.NewStarlarkPluginLoader(nil), PluginLoader: urlRecordingLoader{}}, nil, nil)
	for kind, path := range map[schemas.CustomPluginType]string{
		schemas.CustomPluginTypeStarlark: "https://user:hunter2@plugins.example/plugin.star?token=hunter2",
		schemas.CustomPluginTypeGo:       "https://user:hunter2@plugins.example/plugin.so?token=hunter2",
	} {
		lines = lines[:0]
		source := &schemas.PluginSource{Type: &kind, Path: &path}
		_, err := InstantiatePluginFromSource(context.Background(), "remote", source, nil, cfg)
		require.Error(t, err, kind)
		require.NotContains(t, err.Error(), "hunter2", kind)
		require.NotEmpty(t, lines, "%s: loading logged nothing", kind)
		for _, line := range lines {
			require.NotContains(t, line, "hunter2", kind)
			require.Contains(t, line, "https://plugins.example/plugin.", "%s: the log names where the plugin comes from", kind)
		}
	}
}
