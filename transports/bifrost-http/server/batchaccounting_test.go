package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The sweeper skips the plugin pipeline, so nothing upstream resolves a key for it.
// Pinning to the key that created the job is what stops core from polling with an
// arbitrary one — which for a video is not a preference but a correctness matter:
// OpenAI scopes a video id to its creating key.
func TestInternalJobContextPinsTheCreatingKey(t *testing.T) {
	ctx := internalJobContext(context.Background(), "key-abc")

	keyID, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string)
	if !ok || keyID != "key-abc" {
		t.Fatalf("api key id = %q (ok=%v), want key-abc", keyID, ok)
	}
}

// BifrostContextKeyAPIKeyID is a reserved key: writes to it are dropped while the
// plugin pipeline holds restricted writes. This context never enters that phase, so
// the write must land — if that ever changes, the pin silently stops working and
// the sweeper goes back to polling with whatever key core picks.
func TestInternalJobContextReservedWriteIsNotDropped(t *testing.T) {
	ctx := internalJobContext(context.Background(), "key-reserved")
	if _, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); !ok {
		t.Fatal("a reserved-key write on a fresh sweeper context must not be dropped")
	}
	// Same reasoning as the skip flags this context has always set.
	if skip, ok := ctx.Value(schemas.BifrostContextKeySkipBudgetAndRateLimits).(bool); !ok || !skip {
		t.Fatal("expected the sweeper context to keep skipping budgets")
	}
}

// A job row written before the key was recorded, or by a path that never had one,
// must still poll rather than pin to the empty string and match nothing.
func TestInternalJobContextWithoutKeyLeavesSelectionOpen(t *testing.T) {
	for _, selectedKeyID := range []string{"", "   "} {
		ctx := internalJobContext(context.Background(), selectedKeyID)
		if _, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); ok {
			t.Fatalf("selectedKeyID %q must leave key selection unpinned", selectedKeyID)
		}
	}
}

// The sweeper's own invariants must survive the pin.
func TestInternalJobContextKeepsSweeperInvariants(t *testing.T) {
	ctx := internalJobContext(context.Background(), "key-abc")

	if skip, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); !ok || !skip {
		t.Fatal("the sweeper must not re-enter the plugin pipeline")
	}
	if requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok || requestID == "" {
		t.Fatal("every sweeper call needs its own request id")
	}
}

// Both job kinds poll through the same pinned context. An earlier revision gave
// batch an unpinned retry on failure, on the theory that a batch id is org-scoped
// so any key could rescue it. That fires on every transient error — an outage, a
// rate limit — doubling load on an upstream already failing, to cover only a key
// deleted mid-flight; and that case is already answered by the job parking as
// unpriceable and by /v1/batches/{id}/results settling inline with the caller's own
// key. One code path, no retry.
func TestInternalJobContextIsTheOnlySweeperContext(t *testing.T) {
	batchCtx := internalJobContext(context.Background(), "key-batch")
	videoCtx := internalJobContext(context.Background(), "key-video")

	for name, ctx := range map[string]*schemas.BifrostContext{"batch": batchCtx, "video": videoCtx} {
		if _, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); !ok {
			t.Fatalf("%s: both kinds must poll pinned to their creating key", name)
		}
	}
}

// The interaction sweeper reads a stored run through passthrough, pinned to the key that created
// it: a Gemini interaction lives in the creating key's project, so another key is told it does not
// exist. The poll must hit the run's stored path under its stored version, report the run back on
// ProviderJob, and turn a provider error, which passthrough returns as a response, into a
// ProviderCallError the settler can classify.
func TestInteractionPollerReadsTheRunWithTheCreatingKey(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	var mu sync.Mutex
	var seenKeys, seenPaths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("x-goog-api-key"))
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1beta/interactions/int_srv" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"interaction not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"int_srv","agent":"deep-research-preview-04-2026","status":"completed","usage":{"total_input_tokens":1000,"total_output_tokens":50,"total_tokens":1050}}`))
	}))
	defer upstream.Close()

	cfg := libtest.FileOnly(t, &lib.Config{
		ModelCatalog: catalogForTest(t, nil),
	}, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Gemini: {
			NetworkConfig: &schemas.NetworkConfig{
				BaseURL:                        upstream.URL + "/v1beta",
				AllowPrivateNetwork:            true,
				DefaultRequestTimeoutInSeconds: 5,
			},
		},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Gemini: {
			{ID: "key-other", Value: *schemas.NewSecretVar("gk-other"), Models: schemas.WhiteList{"*"}, Weight: 1},
			{ID: "key-creator", Value: *schemas.NewSecretVar("gk-creator"), Models: schemas.WhiteList{"*"}, Weight: 1},
		},
	})
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	params, err := jobaccounting.MarshalInteractionParams(jobaccounting.InteractionJobParams{APIVersion: "v1beta"})
	require.NoError(t, err)
	job := func(id string) *cstables.TableProviderJob {
		return &cstables.TableProviderJob{
			Kind:          cstables.ProviderJobKindInteraction,
			Provider:      string(schemas.Gemini),
			JobID:         id,
			Model:         "deep-research-preview-04-2026",
			Endpoint:      "/interactions/" + id,
			Params:        params,
			SelectedKeyID: "key-creator",
		}
	}
	poller := &bifrostInteractionPoller{client: client}

	// Several polls, so a key picked by weight rather than by the pin would show up.
	for range 4 {
		resp, err := poller.PollInteraction(context.Background(), job("int_srv"))
		require.NoError(t, err)
		require.NotNil(t, resp.ProviderJob)
		assert.Equal(t, "int_srv", resp.ProviderJob.ID)
		assert.True(t, resp.ProviderJob.Terminal)
		require.NotNil(t, resp.ProviderJob.Usage)
		assert.Equal(t, 1050, resp.ProviderJob.Usage.LLMUsage.TotalTokens)
		assert.Nil(t, resp.PassthroughUsage, "the sweeper's read bills nothing on its own")
	}
	mu.Lock()
	assert.Equal(t, []string{"gk-creator", "gk-creator", "gk-creator", "gk-creator"}, seenKeys, "every poll uses the key that created the run")
	assert.Equal(t, "GET /v1beta/interactions/int_srv", seenPaths[0])
	mu.Unlock()

	_, err = poller.PollInteraction(context.Background(), job("int_gone"))
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, jobaccounting.ProviderCallStatus(err), "a 404 answered as a passthrough response becomes a provider call error")
	assert.Equal(t, jobaccounting.ProviderCallGone, jobaccounting.ClassifyProviderCall(err))
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// A governance reload must replace the relay sweeper's reporter even with the logging plugin off.
func TestWireBatchAccountingRestartsRelaySweeperWithoutLogging(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer bifrostCtx.Cancel()
	s := &BifrostHTTPServer{Ctx: bifrostCtx, Config: &lib.Config{}, Client: &bifrost.Bifrost{}}
	running, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.endpointSweeperCancel = cancel

	s.WireBatchAccountingSweeper()

	assert.ErrorIs(t, running.Err(), context.Canceled, "the sweeper holding the old reporter is stopped")
}

// Embeds the interface so it counts as governance; only these methods are ever called.
type removableGovernancePlugin struct {
	governance.BaseGovernancePlugin
}

func (removableGovernancePlugin) GetName() string { return governance.PluginName }
func (removableGovernancePlugin) Cleanup() error  { return nil }
func (removableGovernancePlugin) ReportUsage(context.Context, jobaccounting.UsageReport) error {
	return nil
}
func (removableGovernancePlugin) ReportRelayUsage(context.Context, jobaccounting.RelayUsageReport) error {
	return nil
}

// Removing governance must not leave the relay sweeper charging through the removed plugin.
func TestRemoveGovernanceRestartsRelaySweeper(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	loggerPlugin := &logging.LoggerPlugin{}
	loggerPlugin.SetBatchUsageReporter(removableGovernancePlugin{})
	cfg := &lib.Config{LiveStore: liveStoreForTest(t), SharedTables: &lib.SharedTables{}, ConfigStore: cs, LogsStore: ls}
	cfg.BasePlugins.Store(&[]schemas.BasePlugin{removableGovernancePlugin{}, loggerPlugin})
	cfg.UpdatePluginOverallStatus(governance.PluginName, governance.PluginName, schemas.PluginStatusActive, nil, nil)
	client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: lib.NewBaseAccount(cfg), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	require.NoError(t, err)
	defer client.Shutdown()
	bifrostCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	defer bifrostCtx.Cancel()
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, noopTestLogger{}), nil, noopTestLogger{})
	t.Cleanup(tracer.Stop)
	s := &BifrostHTTPServer{
		Ctx:               bifrostCtx,
		Config:            cfg,
		Client:            client,
		relays:            relay.NewManager(nil, nil),
		TracingMiddleware: handlers.NewTracingMiddleware(tracer),
	}
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	s.endpointSweeperCancel = cancel
	require.NotNil(t, s.endpointUsageReporter(), "governance reports usage before it is removed")

	require.NoError(t, s.RemovePlugin(ctx, governance.PluginName))

	assert.ErrorIs(t, running.Err(), context.Canceled, "the sweeper holding the removed plugin is stopped")
	assert.NotNil(t, s.endpointSweeperCancel, "a replacement sweeper is started")
	assert.True(t, s.relays.HasJobLookup(), "the replacement sweeper wired the relay job lookup")
	assert.Nil(t, s.endpointUsageReporter(), "and no reporter is left for a new one")
	assert.True(t, reflect.ValueOf(loggerPlugin).Elem().FieldByName("batchUsageReporter").IsNil(), "logging plugin batch reporter is cleared after governance removal")
}

// The response sweeper retrieves a background response through the Responses retrieve call, pinned
// to the key that created it: a stored response belongs to the account of its creating key. A
// provider error keeps its status so the settler can tell a deleted response from an outage, and a
// provider with no retrieve at all is a final answer, not something to keep asking.
func TestResponsePollerRetrievesTheResponseWithTheCreatingKey(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	var mu sync.Mutex
	var seenKeys, seenPaths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses/resp_srv" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Response with id 'resp_gone' not found.","type":"invalid_request_error","code":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp_srv","object":"response","background":true,"status":"completed","model":"gpt-4o-2024-08-06","output":[],"usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050}}`))
	}))
	defer upstream.Close()

	cfg := libtest.FileOnly(t, &lib.Config{
		ModelCatalog: catalogForTest(t, nil),
	}, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {
			NetworkConfig: &schemas.NetworkConfig{
				BaseURL:                        upstream.URL,
				AllowPrivateNetwork:            true,
				DefaultRequestTimeoutInSeconds: 5,
			},
		},
		schemas.Anthropic: {},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {
			{ID: "key-other", Value: *schemas.NewSecretVar("sk-other"), Models: schemas.WhiteList{"*"}, Weight: 1},
			{ID: "key-creator", Value: *schemas.NewSecretVar("sk-creator"), Models: schemas.WhiteList{"*"}, Weight: 1},
		},
		schemas.Anthropic: {{ID: "key-anthropic", Value: *schemas.NewSecretVar("sk-ant"), Models: schemas.WhiteList{"*"}, Weight: 1}},
	})
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	job := func(provider schemas.ModelProvider, id, keyID string) *cstables.TableProviderJob {
		return &cstables.TableProviderJob{
			Kind:          cstables.ProviderJobKindResponse,
			Provider:      string(provider),
			JobID:         id,
			Model:         "gpt-4o",
			SelectedKeyID: keyID,
		}
	}
	poller := &bifrostResponsePoller{client: client}

	// Several polls, so a key picked by weight rather than by the pin would show up.
	for range 4 {
		resp, err := poller.RetrieveResponse(context.Background(), job(schemas.OpenAI, "resp_srv", "key-creator"))
		require.NoError(t, err)
		require.NotNil(t, resp.ID)
		assert.Equal(t, "resp_srv", *resp.ID)
		require.NotNil(t, resp.Status)
		assert.Equal(t, "completed", *resp.Status)
		require.NotNil(t, resp.Usage)
		assert.Equal(t, 1050, resp.Usage.TotalTokens)
	}
	mu.Lock()
	assert.Equal(t, []string{"Bearer sk-creator", "Bearer sk-creator", "Bearer sk-creator", "Bearer sk-creator"}, seenKeys, "every poll uses the key that created the response")
	assert.Equal(t, "GET /v1/responses/resp_srv", seenPaths[0])
	mu.Unlock()

	_, err = poller.RetrieveResponse(context.Background(), job(schemas.OpenAI, "resp_gone", "key-creator"))
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, jobaccounting.ProviderCallStatus(err))
	assert.Equal(t, jobaccounting.ProviderCallGone, jobaccounting.ClassifyProviderCall(err))

	_, err = poller.RetrieveResponse(context.Background(), job(schemas.Anthropic, "resp_elsewhere", "key-anthropic"))
	require.Error(t, err)
	assert.Equal(t, jobaccounting.ProviderCallRejected, jobaccounting.ClassifyProviderCall(err), "a provider with no retrieve is not asked again")
}
