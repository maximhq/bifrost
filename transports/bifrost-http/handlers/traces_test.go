package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type tracesAPITestEnv struct {
	ingest  *TraceIngestHandler
	router  *router.Router
	store   logstore.LogStore
	config  configstore.ConfigStore
	service *traceingest.Service
}

// newTracesAPITestEnv builds the dashboard API and the ingest handler over real SQLite stores, the
// way the server wires them.
func newTracesAPITestEnv(t *testing.T) *tracesAPITestEnv {
	t.Helper()
	return newTracesAPITestEnvWith(t, nil)
}

// newTracesAPITestEnvWith is newTracesAPITestEnv with the log store wrapped by wrap, when set.
func newTracesAPITestEnvWith(t *testing.T, wrap func(logstore.LogStore) logstore.LogStore) *tracesAPITestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(dir, "logs.db")}}, logger)
	require.NoError(t, err)
	if wrap != nil {
		store = wrap(store)
	}
	config, err := configstore.NewConfigStore(ctx, &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")}}, logger)
	require.NoError(t, err)
	service := traceingest.NewService(store, config, traceingest.Config{}, logger)
	t.Cleanup(func() {
		service.Close()
		_ = store.Close(ctx)
		_ = config.Close(ctx)
	})
	ingest, err := NewTraceIngestHandler(service, nil, logger)
	require.NoError(t, err)
	rt := router.New()
	ingest.RegisterRoutes(rt)
	tracesHandler, err := NewTracesHandler(store, config, ingest, logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	return &tracesAPITestEnv{ingest: ingest, router: rt, store: store, config: config, service: service}
}

func (e *tracesAPITestEnv) call(t *testing.T, method, uri string, body any, out any) int {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	ctx.Request.Header.SetHost("bifrost.test")
	if body != nil {
		data, err := schemas.MarshalSorted(body)
		require.NoError(t, err)
		ctx.Request.SetBody(data)
	}
	e.router.Handler(ctx)
	if out != nil && ctx.Response.StatusCode() == fasthttp.StatusOK {
		require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), out), string(ctx.Response.Body()))
	}
	return ctx.Response.StatusCode()
}

// TestTracingKeysAndProjectsAPI pins the management API: a key's value is returned once and never
// again, a key must be bound to real projects, an edit reaches the ingest path at once, and
// deleting a project removes its traces and the bindings keys held to it.
func TestTracingKeysAndProjectsAPI(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)

	var created struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent", "retention_days": 30}, &created))
	projectID := created.Project.ID
	require.NotEmpty(t, projectID)
	assert.Equal(t, fasthttp.StatusConflict, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, nil))
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": " "}, nil))
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "x", "retention_days": 0}, nil))

	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "ci"}, nil), "a key with no project and no create permission can write nowhere")
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "ci", "project_ids": []string{"missing"}}, nil))
	var keyResponse struct {
		Key   map[string]any `json:"key"`
		Value string         `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "ci", "project_ids": []string{projectID}, "default_project_id": projectID}, &keyResponse))
	require.Contains(t, keyResponse.Value, tables.TracingKeyPrefix)
	assert.NotContains(t, keyResponse.Key, "key_hash", "the hash is never sent to the dashboard")
	keyID, _ := keyResponse.Key["id"].(string)

	var listed struct {
		Keys []map[string]any `json:"keys"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/keys", nil, &listed))
	require.Len(t, listed.Keys, 1)
	raw, err := schemas.MarshalSorted(listed)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), keyResponse.Value, "the value is shown once, at creation")
	assert.Equal(t, true, listed.Keys[0]["log_content"], "content is stored unless the key says otherwise")

	principal, err := env.service.Authenticate(ctx, keyResponse.Value)
	require.NoError(t, err)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(time.Second)
	require.NoError(t, env.service.Ingest(ctx, principal, &created.Project, logstore.TraceSourceOTel, []*traceingest.SpanPart{
		{TraceID: "t1", SpanID: "root", Name: "agent run", Kind: logstore.TraceSpanKindTask, StartTime: &start, EndTime: &end, SessionID: "s1"},
		{TraceID: "t1", SpanID: "llm", ParentSpanIDs: []string{"root"}, Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: &start, EndTime: &end, PromptTokens: 5, CompletionTokens: 2},
	}))

	// The trace opens before its first rollup has run.
	var detail struct {
		Trace logstore.Trace        `json:"trace"`
		Spans []*logstore.TraceSpan `json:"spans"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/trace/"+projectID+"/t1", nil, &detail))
	assert.Equal(t, "agent run", detail.Trace.Name)
	assert.Len(t, detail.Spans, 2)
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "GET", "/api/traces/trace/"+projectID+"/absent", nil, nil))

	require.NoError(t, env.service.FlushRollups(ctx))
	var page logstore.TraceSearchResult
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces?project_ids="+projectID+"&search=agent&limit=10", nil, &page))
	require.Len(t, page.Traces, 1)
	assert.Equal(t, 7, page.Traces[0].TotalTokens)
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces?start_time=yesterday", nil, nil), "a time bound that does not parse is refused, not dropped")
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces?limit=100000", nil, nil))
	var overview struct {
		Stats     logstore.TraceStats          `json:"stats"`
		ByProject []logstore.TraceBreakdownRow `json:"by_project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/stats", nil, &overview))
	assert.Equal(t, int64(1), overview.Stats.TraceCount)
	require.Len(t, overview.ByProject, 1)
	for _, uri := range []string{"/api/traces/spans?kinds=llm", "/api/traces/histogram?bucket_size_seconds=60", "/api/traces/sessions", "/api/traces/filterdata", "/api/traces/connect", "/api/traces/projects"} {
		assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", uri, nil, nil), uri)
	}
	var connect struct {
		Endpoints map[string]string `json:"endpoints"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/connect", nil, &connect))
	assert.Equal(t, "http://bifrost.test/tracing/braintrust", connect.Endpoints["braintrust"])

	// Disabling the key in the dashboard stops ingest on the next request.
	require.Equal(t, fasthttp.StatusOK, env.call(t, "PUT", "/api/traces/keys/"+keyID, map[string]any{"name": "ci", "project_ids": []string{projectID}, "enabled": false}, nil))
	_, err = env.service.Authenticate(ctx, keyResponse.Value)
	assert.ErrorIs(t, err, traceingest.ErrUnauthorized)

	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: "upload-1", ProjectID: projectID, Source: logstore.TraceSourceBraintrust}))
	require.NoError(t, env.store.RegisterTraceExperiment(ctx, &logstore.TraceExperiment{ProjectID: projectID, ID: "exp-1", Name: "baseline", Source: logstore.TraceSourceBraintrust}))
	require.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", "/api/traces/projects/"+projectID, nil, nil))
	_, err = env.store.FindTraceUpload(ctx, "upload-1")
	assert.ErrorIs(t, err, logstore.ErrNotFound, "the project's uploads go with it")
	spans, err := env.store.ListTraceSpans(ctx, projectID, "t1")
	require.NoError(t, err)
	assert.Empty(t, spans, "the project's traces go with it")
	experiments, err := env.store.ListTraceExperiments(ctx, []string{projectID}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, experiments, "the project's experiments go with it")
	key, err := env.config.GetTracingKey(ctx, keyID)
	require.NoError(t, err)
	assert.Empty(t, key.ProjectIDs, "the key no longer points at the deleted project")
	assert.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", "/api/traces/keys/"+keyID, nil, nil))
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "DELETE", "/api/traces/keys/"+keyID, nil, nil))
}

// failingDeleteStore fails the first DeleteTraces, as a database that drops mid-delete would.
type failingDeleteStore struct {
	logstore.LogStore
	failed *atomic.Bool
}

func (s failingDeleteStore) DeleteTraces(ctx context.Context, keys []logstore.TraceKey) error {
	if s.failed.CompareAndSwap(false, true) {
		return errors.New("database went away")
	}
	return s.LogStore.DeleteTraces(ctx, keys)
}

// A project delete that fails partway can be retried. The project row is gone after the first
// attempt, so the retry finds the leftover traces instead of answering 404 and leaving them.
func TestDeleteProjectCanBeRetriedAfterAFailure(t *testing.T) {
	env := newTracesAPITestEnv(t)
	ctx := context.Background()
	project := &tables.TableTraceProject{Name: "retried"}
	require.NoError(t, env.config.CreateTraceProject(ctx, project))
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: project.ID, TraceID: "t1", SpanID: "s", Source: logstore.TraceSourceOTel, StartTime: time.Now()}}))
	_, err := env.store.RecomputeTraceRollup(ctx, project.ID, "t1")
	require.NoError(t, err)

	rt := router.New()
	tracesHandler, err := NewTracesHandler(failingDeleteStore{LogStore: env.store, failed: &atomic.Bool{}}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	retry := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}
	assert.Equal(t, fasthttp.StatusInternalServerError, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil))
	assert.Equal(t, fasthttp.StatusOK, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil), "the retry finishes the delete")
	keys, err := env.store.ListProjectTraceKeys(ctx, project.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, keys)
	assert.Equal(t, fasthttp.StatusNotFound, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil), "with nothing left it is not found")
}

// failingExperimentDeleteStore fails the first DeleteTraceExperiments, after the project's traces
// are gone.
type failingExperimentDeleteStore struct {
	logstore.LogStore
	failed *atomic.Bool
}

func (s failingExperimentDeleteStore) DeleteTraceExperiments(ctx context.Context, projectID string) error {
	if s.failed.CompareAndSwap(false, true) {
		return errors.New("database went away")
	}
	return s.LogStore.DeleteTraceExperiments(ctx, projectID)
}

// A delete that fails on the project's experiments, with its traces already gone, can be retried:
// the retry finds the leftover experiments and removes them instead of answering 404.
func TestDeleteProjectRetryRemovesLeftoverExperiments(t *testing.T) {
	env := newTracesAPITestEnv(t)
	ctx := context.Background()
	project := &tables.TableTraceProject{Name: "experiments-left"}
	require.NoError(t, env.config.CreateTraceProject(ctx, project))
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: project.ID, TraceID: "t1", SpanID: "s", Source: logstore.TraceSourceOTel, StartTime: time.Now()}}))
	require.NoError(t, env.store.RegisterTraceExperiment(ctx, &logstore.TraceExperiment{ProjectID: project.ID, ID: "exp-1", Name: "baseline", Source: logstore.TraceSourceBraintrust}))

	rt := router.New()
	tracesHandler, err := NewTracesHandler(failingExperimentDeleteStore{LogStore: env.store, failed: &atomic.Bool{}}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	retry := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}
	assert.Equal(t, fasthttp.StatusInternalServerError, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil))
	assert.Equal(t, fasthttp.StatusOK, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil), "the retry finishes the experiments")
	experiments, err := env.store.ListTraceExperiments(ctx, []string{project.ID}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, experiments)
	assert.Equal(t, fasthttp.StatusNotFound, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil), "with nothing left it is not found")
}

// overflowingHistogramStore answers every histogram the way a store does when the bucket size splits
// unbounded data into too many buckets.
type overflowingHistogramStore struct {
	logstore.LogStore
}

func (overflowingHistogramStore) GetTraceHistogram(context.Context, logstore.TraceFilters, int64) (*logstore.TraceHistogramResult, error) {
	return nil, logstore.ErrTooManyHistogramBuckets
}

// A histogram with no time range that would return too many buckets is the caller's mistake, the
// same 400 a bounded range gets, not a server error.
func TestHistogramWithTooManyBucketsIsABadRequest(t *testing.T) {
	env := newTracesAPITestEnv(t)
	rt := router.New()
	tracesHandler, err := NewTracesHandler(overflowingHistogramStore{LogStore: env.store}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	overflow := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}
	assert.Equal(t, fasthttp.StatusBadRequest, overflow.call(t, "GET", "/api/traces/histogram?bucket_size_seconds=1", nil, nil))
}

// A large bucket over a long range needs few buckets and is answered, however large the bucket:
// the range check does not overflow.
func TestHistogramAcceptsALargeBucket(t *testing.T) {
	env := newTracesAPITestEnv(t)
	assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/histogram?start_time=2026-01-01T00:00:00Z&end_time=2026-01-02T00:00:00Z&bucket_size_seconds=3600", nil, nil), "hourly buckets over a day")
	for _, bucket := range []string{"5000000", "7776000"} {
		assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/histogram?start_time=2026-01-01T00:00:00Z&end_time=2026-12-31T00:00:00Z&bucket_size_seconds="+bucket, nil, nil), bucket)
	}
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces/histogram?start_time=2026-01-01T00:00:00Z&end_time=2026-12-31T00:00:00Z&bucket_size_seconds=60", nil, nil), "a range of more than the bucket cap is refused")
}

// A bucket size that aligns the range outside the encodable years is a bad request, not a 500
// from the response encoder.
func TestHistogramRefusesAnUnencodableAlignedRange(t *testing.T) {
	env := newTracesAPITestEnv(t)
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces/histogram?start_time=1969-12-31T23:59:30Z&end_time=1969-12-31T23:59:50Z&bucket_size_seconds=100000000000", nil, nil))
}

// A bounded range is counted in Unix seconds, so bounds far enough apart to saturate a duration are
// refused instead of building a zero-filled list of every bucket between them.
func TestHistogramRefusesARangeTooLongForADuration(t *testing.T) {
	env := newTracesAPITestEnv(t)
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces/histogram?start_time=0001-01-01T00:00:00Z&end_time=9999-12-31T00:00:00Z&bucket_size_seconds=31536000", nil, nil))
}

// blockingSpanStore holds span writes until released, so a commit stays pending.
type blockingSpanStore struct {
	logstore.LogStore
	entered chan struct{}
	release chan struct{}
	once    atomic.Bool
}

func (b *blockingSpanStore) UpsertTraceSpans(ctx context.Context, spans []*logstore.TraceSpan) error {
	if b.once.CompareAndSwap(false, true) {
		close(b.entered)
		<-b.release
	}
	return b.LogStore.UpsertTraceSpans(ctx, spans)
}

// A retried project delete (the row is already gone) waits for commits still pending before it
// lists and removes the project's traces, so a commit that lands late leaves nothing behind.
func TestDeleteProjectRetryWaitsForPendingCommits(t *testing.T) {
	ctx := context.Background()
	blocking := &blockingSpanStore{entered: make(chan struct{}), release: make(chan struct{})}
	env := newTracesAPITestEnvWith(t, func(store logstore.LogStore) logstore.LogStore {
		blocking.LogStore = store
		return blocking
	})
	var created struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &created))
	var keyResponse struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "ci", "project_ids": []string{created.Project.ID}, "default_project_id": created.Project.ID}, &keyResponse))
	principal, err := env.service.Authenticate(ctx, keyResponse.Value)
	require.NoError(t, err)

	// The writer is released on every exit, before the service closes, so a failed step does not
	// leave the committer waiting.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocking.release) }) }
	t.Cleanup(release)

	start := time.Now().UTC().Add(-time.Minute)
	ingested := make(chan error, 1)
	go func() {
		ingested <- env.service.Ingest(ctx, principal, &created.Project, logstore.TraceSourceOTel, []*traceingest.SpanPart{{TraceID: "late", SpanID: "root", Name: "run", StartTime: &start}})
	}()
	select {
	case <-blocking.entered:
	case err := <-ingested:
		t.Fatalf("the ingest ended before its write reached the blocker: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the ingest's write never reached the blocker")
	}
	// A first delete removed the row and failed before its barrier returned.
	require.NoError(t, env.config.DeleteTraceProject(ctx, created.Project.ID))
	deleted := make(chan int, 1)
	go func() {
		deleted <- env.call(t, "DELETE", "/api/traces/projects/"+created.Project.ID, nil, nil)
	}()
	select {
	case code := <-deleted:
		t.Fatalf("the delete answered %d while a commit was still pending", code)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case code := <-deleted:
		assert.Equal(t, fasthttp.StatusOK, code)
	case <-time.After(10 * time.Second):
		t.Fatal("the delete did not answer once the commit was released")
	}
	require.NoError(t, <-ingested)
	keys, err := env.store.ListProjectTraceKeys(ctx, created.Project.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, keys, "the late commit's spans are removed too")
}

// failingListStore fails every ListProjectTraceKeys.
type failingListStore struct {
	logstore.LogStore
}

func (failingListStore) ListProjectTraceKeys(context.Context, string, int) ([]logstore.TraceKey, error) {
	return nil, errors.New("database went away")
}

// When the project row is gone and the lookup for its leftover traces fails, the delete answers a
// server error: whether traces are left is unknown, so it is not a 404.
func TestDeleteProjectReportsAFailedLeftoverLookup(t *testing.T) {
	env := newTracesAPITestEnv(t)
	rt := router.New()
	tracesHandler, err := NewTracesHandler(failingListStore{LogStore: env.store}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	failing := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}
	assert.Equal(t, fasthttp.StatusInternalServerError, failing.call(t, "DELETE", "/api/traces/projects/gone", nil, nil))
}

// callForAudit runs one request and returns the audit events it recorded.
func (e *tracesAPITestEnv) callForAudit(t *testing.T, method, uri string, body any, out any) []string {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	if body != nil {
		data, err := schemas.MarshalSorted(body)
		require.NoError(t, err)
		ctx.Request.SetBody(data)
	}
	e.router.Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	if out != nil {
		require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), out))
	}
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	var events []string
	for _, change := range changes {
		events = append(events, change.EventName)
		assert.NotContains(t, string(change.After)+string(change.Before), "key_hash", "a snapshot never carries the key hash")
	}
	return events
}

// Every write to tracing projects and keys records its audit event once the write commits,
// including the key bindings a project delete removes.
func TestTracingConfigWritesAreAudited(t *testing.T) {
	env := newTracesAPITestEnv(t)
	var created struct {
		Project tables.TableTraceProject `json:"project"`
	}
	assert.Equal(t, []string{"trace_project.created"}, env.callForAudit(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &created))
	projectID := created.Project.ID
	assert.Equal(t, []string{"trace_project.updated"}, env.callForAudit(t, "PUT", "/api/traces/projects/"+projectID, map[string]any{"name": "agent 2"}, nil))

	var key struct {
		Key map[string]any `json:"key"`
	}
	assert.Equal(t, []string{"tracing_key.created"}, env.callForAudit(t, "POST", "/api/traces/keys", map[string]any{"name": "ci", "project_ids": []string{projectID}}, &key))
	keyID, _ := key.Key["id"].(string)
	assert.Equal(t, []string{"tracing_key.updated"}, env.callForAudit(t, "PUT", "/api/traces/keys/"+keyID, map[string]any{"name": "ci 2", "project_ids": []string{projectID}}, nil))
	assert.Equal(t, []string{"tracing_key.updated", "trace_project.deleted"}, env.callForAudit(t, "DELETE", "/api/traces/projects/"+projectID, nil, nil), "the key's binding to the project is removed first")
	assert.Equal(t, []string{"tracing_key.deleted"}, env.callForAudit(t, "DELETE", "/api/traces/keys/"+keyID, nil, nil))
}

// The constructor refuses a missing store or config store, and accepts a missing ingest handler.
func TestNewTracesHandlerRefusesMissingDependencies(t *testing.T) {
	env := newTracesAPITestEnv(t)
	_, err := NewTracesHandler(nil, env.config, nil, logger)
	assert.ErrorIs(t, err, ErrMissingDependency)
	_, err = NewTracesHandler(env.store, nil, nil, logger)
	assert.ErrorIs(t, err, ErrMissingDependency)
	_, err = NewTracesHandler(env.store, env.config, nil, logger)
	assert.NoError(t, err)
}

// mustTraceIngestHandler builds the ingest handler a traces handler test passes along.
func mustTraceIngestHandler(t *testing.T, service *traceingest.Service) *TraceIngestHandler {
	t.Helper()
	h, err := NewTraceIngestHandler(service, nil, logger)
	require.NoError(t, err)
	return h
}

// TestTraceReviewScoresAndComments pins human review: a reviewer's score lands on the trace and in
// its rollup at once, an edit replaces it, a score from an SDK cannot be overwritten through the
// review route, the author is never taken from the request body, and comments round-trip.
func TestTraceReviewScoresAndComments(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(time.Second)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", Kind: logstore.TraceSpanKindTask, StartTime: start, EndTime: &end}}))
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{{ID: "sdk-score", ProjectID: "p1", TraceID: "t1", Name: "auto", Value: new(0.1), Source: logstore.TraceAuthorSDK}}))
	base := "/api/traces/trace/p1/t1"

	var created struct {
		Score logstore.TraceScore `json:"score"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/scores", map[string]any{"name": "correctness", "value": 0.5, "span_id": "root", "author": "someone-else"}, &created))
	assert.Equal(t, logstore.TraceAuthorHuman, created.Score.Source)
	assert.Empty(t, created.Score.Author, "the author comes from the signed-in user, never from the body")
	trace, err := env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 0.5, trace.ScoresParsed["correctness"], "the rollup is rebuilt with the review")

	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/scores", map[string]any{"id": created.Score.ID, "name": "correctness", "value": 1}, nil))
	scores, err := env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, scores, 2, "an edit replaces the score")
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "POST", base+"/scores", map[string]any{"id": "sdk-score", "name": "auto", "value": 1}, nil), "an SDK's score is not editable through review")

	for name, body := range map[string]map[string]any{
		"no name":      {"value": 1},
		"no value":     {"name": "x"},
		"foreign span": {"name": "x", "value": 1, "span_id": "not-in-this-trace"},
	} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", base+"/scores", body, nil), name)
	}
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "POST", "/api/traces/trace/p1/absent/scores", map[string]any{"name": "x", "value": 1}, nil))
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/scores", map[string]any{"name": "tone", "string_value": "formal"}, nil))

	var comment struct {
		Comment logstore.TraceComment `json:"comment"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/comments", map[string]any{"text": "  check the tool call  ", "span_id": "root"}, &comment))
	assert.Equal(t, "check the tool call", comment.Comment.Text)
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", base+"/comments", map[string]any{"text": " "}, nil))
	require.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", base+"/comments/"+comment.Comment.ID, nil, nil))
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "DELETE", base+"/comments/"+comment.Comment.ID, nil, nil))

	// Review deletes only what a reviewer wrote: SDK and evaluator rows are the client's record.
	require.NoError(t, env.store.CreateTraceComment(ctx, &logstore.TraceComment{ID: "sdk-comment", ProjectID: "p1", TraceID: "t1", Text: "from the SDK", Source: logstore.TraceAuthorSDK}))
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "DELETE", base+"/comments/sdk-comment", nil, nil), "an SDK's comment is not deletable through review")
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "DELETE", base+"/scores/sdk-score", nil, nil), "an SDK's score is not deletable through review")
	scores, err = env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(scores, func(s *logstore.TraceScore) bool { return s.ID == "sdk-score" }), "the SDK score is still stored")

	require.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", base+"/scores/"+created.Score.ID, nil, nil))
	trace, err = env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.NotContains(t, trace.ScoresParsed, "correctness")
}

// failingRollupStore fails every immediate rollup rebuild, as a database that drops for a moment would.
type failingRollupStore struct {
	logstore.LogStore
}

func (failingRollupStore) RecomputeTraceRollup(context.Context, string, string) (*logstore.Trace, error) {
	return nil, errors.New("database went away")
}

// slowRollupStore runs every immediate rollup rebuild until its context's deadline passes.
type slowRollupStore struct {
	logstore.LogStore
}

func (slowRollupStore) RecomputeTraceRollup(ctx context.Context, _, _ string) (*logstore.Trace, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A rebuild that runs out its deadline still queues the trace: the fallback gets a deadline of its
// own instead of the one the rebuild used up.
func TestTraceReviewQueuesTheTraceWhenTheRollupTimesOut(t *testing.T) {
	ctx := context.Background()
	previous := traceStoreTimeout
	traceStoreTimeout = 50 * time.Millisecond
	t.Cleanup(func() { traceStoreTimeout = previous })
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(time.Second)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: start, EndTime: &end}}))
	_, err := env.store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	rt := router.New()
	tracesHandler, err := NewTracesHandler(slowRollupStore{LogStore: env.store}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	slow := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}

	require.Equal(t, fasthttp.StatusOK, slow.call(t, "POST", "/api/traces/trace/p1/t1/scores", map[string]any{"name": "correctness", "value": 0.5}, nil))
	dirty, err := env.store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1, "the trace is queued for the rollup worker")
	assert.Equal(t, "t1", dirty[0].TraceID)
}

// A review whose immediate rollup rebuild fails queues the trace, so the rollup worker rebuilds it
// and the list shows the score.
func TestTraceReviewQueuesTheTraceWhenTheRollupFails(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(time.Second)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: start, EndTime: &end}}))
	_, err := env.store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	rt := router.New()
	tracesHandler, err := NewTracesHandler(failingRollupStore{LogStore: env.store}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	failing := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}

	var created struct {
		Score logstore.TraceScore `json:"score"`
	}
	require.Equal(t, fasthttp.StatusOK, failing.call(t, "POST", "/api/traces/trace/p1/t1/scores", map[string]any{"name": "correctness", "value": 0.5}, &created))
	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 0.5, trace.ScoresParsed["correctness"], "the queued rebuild picked up the score")

	require.Equal(t, fasthttp.StatusOK, failing.call(t, "DELETE", "/api/traces/trace/p1/t1/scores/"+created.Score.ID, nil, nil))
	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err = env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.NotContains(t, trace.ScoresParsed, "correctness", "the queued rebuild dropped the deleted score")
}

// callAs sends a request as a signed-in dashboard user with an email.
func (e *tracesAPITestEnv) callAs(t *testing.T, user, method, uri string, body any) int {
	t.Helper()
	return e.callWithIdentity(t, map[schemas.BifrostContextKey]string{schemas.BifrostContextKeyUserID: "id-" + user, schemas.BifrostContextKeyUserEmail: user}, method, uri, body)
}

// callWithIdentity sends a request with the user keys the auth middleware stamps on it.
func (e *tracesAPITestEnv) callWithIdentity(t *testing.T, identity map[schemas.BifrostContextKey]string, method, uri string, body any) int {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	ctx.Request.Header.SetHost("bifrost.test")
	for key, value := range identity {
		ctx.SetUserValue(key, value)
	}
	if body != nil {
		data, err := schemas.MarshalSorted(body)
		require.NoError(t, err)
		ctx.Request.SetBody(data)
	}
	e.router.Handler(ctx)
	return ctx.Response.StatusCode()
}

// The reviewer is the user on the request's grant: one with no email is told apart by id, so two
// signed-in users of a deployment without emails cannot edit each other's reviews.
func TestTraceReviewAuthorComesFromTheGrant(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: time.Now().UTC().Add(-time.Minute)}}))
	as := func(id string) map[schemas.BifrostContextKey]string {
		return map[schemas.BifrostContextKey]string{schemas.BifrostContextKeyUserID: id}
	}
	base := "/api/traces/trace/p1/t1"
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{{ID: "s1", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(1.0), Source: logstore.TraceAuthorHuman, Author: "u-alice"}}))
	assert.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice"), "POST", base+"/scores", map[string]any{"id": "s1", "name": "q", "value": 2}))
	assert.Equal(t, fasthttp.StatusForbidden, env.callWithIdentity(t, as("u-bob"), "POST", base+"/scores", map[string]any{"id": "s1", "name": "q", "value": 0}))
	assert.Equal(t, fasthttp.StatusForbidden, env.callWithIdentity(t, as("u-bob"), "DELETE", base+"/scores/s1", nil))
	assert.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice"), "DELETE", base+"/scores/s1", nil))
}

// A reviewer edits and deletes only their own scores and comments, never another reviewer's.
func TestTraceReviewChangesOnlyTheCallersOwnReviews(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: start}}))
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{{ID: "alice-score", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(1.0), Source: logstore.TraceAuthorHuman, Author: "alice@example.com"}}))
	require.NoError(t, env.store.CreateTraceComment(ctx, &logstore.TraceComment{ID: "alice-comment", ProjectID: "p1", TraceID: "t1", Text: "mine", Source: logstore.TraceAuthorHuman, Author: "alice@example.com"}))
	base := "/api/traces/trace/p1/t1"

	assert.Equal(t, fasthttp.StatusForbidden, env.callAs(t, "bob@example.com", "POST", base+"/scores", map[string]any{"id": "alice-score", "name": "q", "value": 0}))
	assert.Equal(t, fasthttp.StatusForbidden, env.callAs(t, "bob@example.com", "DELETE", base+"/scores/alice-score", nil))
	assert.Equal(t, fasthttp.StatusForbidden, env.callAs(t, "bob@example.com", "DELETE", base+"/comments/alice-comment", nil))
	scores, err := env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, "alice@example.com", scores[0].Author)
	assert.Equal(t, 1.0, *scores[0].Value)

	assert.Equal(t, fasthttp.StatusOK, env.callAs(t, "alice@example.com", "POST", base+"/scores", map[string]any{"id": "alice-score", "name": "q", "value": 0}))
	assert.Equal(t, fasthttp.StatusOK, env.callAs(t, "alice@example.com", "DELETE", base+"/scores/alice-score", nil))
	assert.Equal(t, fasthttp.StatusOK, env.callAs(t, "alice@example.com", "DELETE", base+"/comments/alice-comment", nil))
}

// TestTraceProjectSettingsForwardAndDelete pins the project settings and what they drive: a
// masking rule that does not compile is refused, the forward target's credential is never sent
// back to the dashboard and survives an edit that leaves it masked, a stored request is replayed
// to the upstream with that credential, and a deleted trace is gone.
func TestTraceProjectSettingsForwardAndDelete(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	var mu sync.Mutex
	var upstreamAuth, upstreamPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamAuth, upstreamPath = r.Header.Get("Authorization"), r.URL.Path
		mu.Unlock()
	}))
	defer upstream.Close()

	var created struct {
		Project tables.TableTraceProject `json:"project"`
	}
	body := map[string]any{
		"name": "agent", "retention_days": 14,
		"masking_rules": []map[string]any{{"name": "email", "pattern": `[\w.]+@[\w.]+`, "replacement": "[email]"}},
		"forward":       map[string]any{"vendor": "otel", "base_url": upstream.URL, "headers": map[string]string{"Authorization": "Bearer upstream-secret"}, "enabled": true},
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", body, &created))
	projectID := created.Project.ID
	assert.Equal(t, traceForwardSecretMask, created.Project.Forward.Headers["Authorization"], "the upstream credential is never sent back")

	for name, bad := range map[string]map[string]any{
		"pattern does not compile": {"name": "agent", "masking_rules": []map[string]any{{"pattern": "("}}},
		"pattern matches nothing":  {"name": "agent", "masking_rules": []map[string]any{{"pattern": "a*"}}},
		"unknown vendor":           {"name": "agent", "forward": map[string]any{"vendor": "datadog", "base_url": "https://x.test"}},
		"relative url":             {"name": "agent", "forward": map[string]any{"vendor": "otel", "base_url": "/v1/traces"}},
	} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "PUT", "/api/traces/projects/"+projectID, bad, nil), name)
	}

	// Evaluator rules: refused when malformed, stored when valid, left alone by an edit that omits them.
	for name, bad := range map[string][]map[string]any{
		"no evaluator":   {{"sample_rate": 1}},
		"rate above one": {{"evaluator_id": "ev-1", "sample_rate": 1.5}},
		"listed twice":   {{"evaluator_id": "ev-1", "sample_rate": 1}, {"evaluator_id": "ev-1", "sample_rate": 0.5}},
		"negative cap":   {{"evaluator_id": "ev-1", "sample_rate": 1, "daily_cap": -1}},
	} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "PUT", "/api/traces/projects/"+projectID, map[string]any{"name": "agent", "evaluators": bad}, nil), name)
	}
	body["evaluators"] = []map[string]any{{"evaluator_id": "ev-1", "name": "faithfulness", "sample_rate": 0.25, "daily_cap": 100, "enabled": true}}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "PUT", "/api/traces/projects/"+projectID, body, nil))
	delete(body, "evaluators")

	// An edit that sends the mask back keeps the stored credential.
	body["description"] = "edited"
	body["forward"].(map[string]any)["headers"] = map[string]string{"Authorization": traceForwardSecretMask}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "PUT", "/api/traces/projects/"+projectID, body, nil))
	stored, err := env.config.GetTraceProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, "Bearer upstream-secret", stored.Forward.Headers["Authorization"])
	assert.Equal(t, "edited", stored.Description)
	require.Len(t, stored.Evaluators, 1, "an edit that does not send evaluators leaves the rules in place")
	assert.Equal(t, 0.25, stored.Evaluators[0].SampleRate)

	var key struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "ci", "project_ids": []string{projectID}, "default_project_id": projectID}, &key))
	forwarder := traceingest.NewForwarder(nil, logger)
	defer forwarder.Close()
	env.ingest.SetForwarder(forwarder)
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Request.Header.SetMethod(fasthttp.MethodPost)
	reqCtx.Request.SetRequestURI("/tracing/otel/v1/traces")
	reqCtx.Request.Header.Set("Authorization", key.Value)
	reqCtx.Request.Header.SetContentType("application/x-protobuf")
	reqCtx.Request.SetBody(otlpTestExport(t))
	env.router.Handler(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return upstreamPath == "/v1/traces"
	}, 3*time.Second, 10*time.Millisecond, "the stored request is replayed to the project's upstream")
	mu.Lock()
	assert.Equal(t, "Bearer upstream-secret", upstreamAuth, "with the upstream's credential, not the Bifrost tracing key")
	mu.Unlock()

	spans, err := env.store.ListTraceSpans(ctx, projectID, otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 3)
	require.NotNil(t, spans[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 14), *spans[0].ExpiresAt, time.Minute, "the project's retention sets each span's expiry")

	require.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", "/api/traces/trace/"+projectID+"/"+otlpTestTrace, nil, nil))
	assert.Equal(t, fasthttp.StatusNotFound, env.call(t, "DELETE", "/api/traces/trace/"+projectID+"/"+otlpTestTrace, nil, nil))
	spans, err = env.store.ListTraceSpans(ctx, projectID, otlpTestTrace)
	require.NoError(t, err)
	assert.Empty(t, spans)
	parts, err := env.store.ListTraceSpanParts(ctx, projectID, otlpTestTrace, otlpTestLLM)
	require.NoError(t, err)
	assert.Empty(t, parts, "the received parts go with the trace")
}

// TestSDKPromptFetchesAreServedFromThePromptRepository pins prompt fetches: a key reads prompts only
// when it was given that permission, Langfuse's get_prompt and Braintrust's load_prompt both get
// the prompt repository's messages and model settings, a version can be pinned, and a tracing key
// never creates a prompt.
func TestSDKPromptFetchesAreServedFromThePromptRepository(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	env.ingest.SetPromptStore(env.config)

	prompt := &tables.TablePrompt{ID: "prompt-1", Name: "Support Reply"}
	require.NoError(t, env.config.CreatePrompt(ctx, prompt))
	message := func(role, content string) tables.TablePromptVersionMessage {
		raw, err := schemas.MarshalSorted(map[string]any{"id": role, "index": 0, "originalType": "completion_request", "currentType": "completion_request", "payload": map[string]any{"role": role, "content": content}})
		require.NoError(t, err)
		return tables.TablePromptVersionMessage{Message: raw}
	}
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: prompt.ID, CommitMessage: "first", Model: "gpt-4o", Provider: "openai",
		Messages: []tables.TablePromptVersionMessage{message("system", "Be brief."), message("user", "{{question}}")}}))
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: prompt.ID, CommitMessage: "second", Model: "gpt-4o-mini", Provider: "openai",
		ModelParams: tables.ModelParams{"temperature": 0.2}, Messages: []tables.TablePromptVersionMessage{message("system", "Be kind."), message("user", "{{question}}")}}))

	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &project))
	newKey := func(canRead bool) map[string]string {
		var key struct {
			Value string `json:"value"`
		}
		require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "k", "project_ids": []string{project.Project.ID}, "can_read_prompts": canRead}, &key))
		return map[string]string{"Authorization": "Bearer " + key.Value}
	}
	get := func(uri string, headers map[string]string) (int, map[string]any) {
		reqCtx := &fasthttp.RequestCtx{}
		reqCtx.Request.Header.SetMethod(fasthttp.MethodGet)
		reqCtx.Request.SetRequestURI(uri)
		for name, value := range headers {
			reqCtx.Request.Header.Set(name, value)
		}
		env.router.Handler(reqCtx)
		var body map[string]any
		_ = sonic.Unmarshal(reqCtx.Response.Body(), &body)
		return reqCtx.Response.StatusCode(), body
	}

	status, _ := get("/tracing/langfuse/api/public/v2/prompts/Support%20Reply", newKey(false))
	assert.Equal(t, fasthttp.StatusForbidden, status, "a tracing key reads prompts only when given that permission")
	status, _ = get("/tracing/langfuse/api/public/v2/prompts/Support%20Reply", nil)
	assert.Equal(t, fasthttp.StatusUnauthorized, status)

	reader := newKey(true)
	status, latest := get("/tracing/langfuse/api/public/v2/prompts/Support%20Reply", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, "chat", latest["type"])
	assert.EqualValues(t, 2, latest["version"])
	assert.Equal(t, []any{"production", "latest"}, latest["labels"], "the newest version is what a fetch with no label gets")
	assert.Equal(t, []any{
		map[string]any{"type": "chatmessage", "role": "system", "content": "Be kind."},
		map[string]any{"type": "chatmessage", "role": "user", "content": "{{question}}"},
	}, latest["prompt"])
	assert.Equal(t, map[string]any{"model": "gpt-4o-mini", "provider": "openai", "temperature": 0.2}, latest["config"])
	for _, required := range []string{"name", "version", "config", "labels", "tags", "prompt", "type"} {
		assert.Contains(t, latest, required)
	}
	status, pinned := get("/tracing/langfuse/api/public/v2/prompts/Support%20Reply?version=1", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []any{}, pinned["labels"])
	assert.Equal(t, "Be brief.", pinned["prompt"].([]any)[0].(map[string]any)["content"])
	status, _ = get("/tracing/langfuse/api/public/v2/prompts/Support%20Reply?version=9", reader)
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, _ = get("/tracing/langfuse/api/public/v2/prompts/absent", reader)
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, list := get("/tracing/langfuse/api/public/v2/prompts", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	require.Len(t, list["data"].([]any), 1)
	assert.Equal(t, []any{2.0, 1.0}, list["data"].([]any)[0].(map[string]any)["versions"])

	status, loaded := get("/tracing/braintrust/v1/prompt?project_name=agent&slug=support-reply", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	objects := loaded["objects"].([]any)
	require.Len(t, objects, 1)
	object := objects[0].(map[string]any)
	assert.Equal(t, "support-reply", object["slug"])
	assert.Equal(t, "2", object["_xact_id"])
	data := object["prompt_data"].(map[string]any)
	assert.Equal(t, "gpt-4o-mini", data["options"].(map[string]any)["model"])
	assert.Equal(t, map[string]any{"role": "system", "content": "Be kind."}, data["prompt"].(map[string]any)["messages"].([]any)[0])
	status, none := get("/tracing/braintrust/v1/prompt?project_name=agent&slug=absent", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Empty(t, none["objects"], "an unknown slug is an empty list, which the SDK reports as not found")

	write := &fasthttp.RequestCtx{}
	write.Request.Header.SetMethod(fasthttp.MethodPost)
	write.Request.SetRequestURI("/tracing/langfuse/api/public/v2/prompts")
	write.Request.Header.Set("Authorization", reader["Authorization"])
	write.Request.SetBody([]byte(`{"name":"x","prompt":"y"}`))
	env.router.Handler(write)
	assert.Equal(t, fasthttp.StatusForbidden, write.Response.StatusCode(), "a tracing key never writes a prompt, even one that may read them")
}

// sdkPromptReader returns the headers of a caller allowed to read prompts through the SDK routes.
func sdkPromptReader(t *testing.T, env *tracesAPITestEnv) map[string]string {
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "prompt-readers"}, &project))
	var key struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "reader", "project_ids": []string{project.Project.ID}, "can_read_prompts": true}, &key))
	return map[string]string{"Authorization": "Bearer " + key.Value}
}

// sdkPromptGet calls an SDK prompt route and decodes the JSON answer.
func sdkPromptGet(env *tracesAPITestEnv, uri string, headers map[string]string) (int, map[string]any) {
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Request.Header.SetMethod(fasthttp.MethodGet)
	reqCtx.Request.SetRequestURI(uri)
	for name, value := range headers {
		reqCtx.Request.Header.Set(name, value)
	}
	env.router.Handler(reqCtx)
	var body map[string]any
	_ = sonic.Unmarshal(reqCtx.Response.Body(), &body)
	return reqCtx.Response.StatusCode(), body
}

// storedPromptMessage is a prompt message in the dashboard's serialized form.
func storedPromptMessage(t *testing.T, role string, content any) tables.TablePromptVersionMessage {
	raw, err := schemas.MarshalSorted(map[string]any{"id": role, "index": 0, "originalType": "completion_request", "currentType": "completion_request", "payload": map[string]any{"role": role, "content": content}})
	require.NoError(t, err)
	return tables.TablePromptVersionMessage{Message: raw}
}

// countingPromptStore counts the whole-repository reads a prompt fetch must not need.
type countingPromptStore struct {
	*configstore.RDBConfigStore
	allPrompts, allVersions int
}

func (c *countingPromptStore) GetPrompts(ctx context.Context, folderID *string) ([]tables.TablePrompt, error) {
	c.allPrompts++
	return c.RDBConfigStore.GetPrompts(ctx, folderID)
}

func (c *countingPromptStore) GetPromptVersions(ctx context.Context, promptID string) ([]tables.TablePromptVersion, error) {
	c.allVersions++
	return c.RDBConfigStore.GetPromptVersions(ctx, promptID)
}

// An exact name wins over a slug alias, an alias two prompts share is refused, image parts are
// kept or refused (never dropped), and a fetch reads one version instead of the whole repository.
func TestSDKPromptLookupNamesImagesAndBoundedReads(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	counting := &countingPromptStore{RDBConfigStore: env.config.(*configstore.RDBConfigStore)}
	env.ingest.SetPromptStore(counting)
	reader := sdkPromptReader(t, env)

	exact := &tables.TablePrompt{ID: "exact", Name: "Support Reply"}
	require.NoError(t, env.config.CreatePrompt(ctx, exact))
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: exact.ID, Model: "gpt-4o", Messages: []tables.TablePromptVersionMessage{storedPromptMessage(t, "system", "exact one")}}))
	// Created later, so it is listed first; its slug is the same.
	alias := &tables.TablePrompt{ID: "alias", Name: "Support-Reply"}
	require.NoError(t, env.config.CreatePrompt(ctx, alias))
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: alias.ID, Model: "gpt-4o", Messages: []tables.TablePromptVersionMessage{storedPromptMessage(t, "system", "alias one")}}))

	status, got := sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts/Support%20Reply", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, "exact one", got["prompt"].([]any)[0].(map[string]any)["content"], "the exact name wins over a slug alias")
	status, _ = sdkPromptGet(env, "/tracing/braintrust/v1/prompt?slug=support-reply", reader)
	assert.Equal(t, fasthttp.StatusConflict, status, "a slug two prompts share is ambiguous")
	assert.Zero(t, counting.allPrompts, "a fetch does not load every prompt's latest version")
	assert.Zero(t, counting.allVersions, "a fetch does not load every version's messages")

	status, list := sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Len(t, list["data"].([]any), 2)
	assert.Zero(t, counting.allPrompts+counting.allVersions, "the list reads metadata only")

	// The list is paged: page counts from 1, limit is the page size, and the meta counts every match.
	status, second := sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts?page=2&limit=1", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	require.Len(t, second["data"].([]any), 1)
	assert.Equal(t, "Support Reply", second["data"].([]any)[0].(map[string]any)["name"], "the second page holds the older prompt")
	assert.Equal(t, map[string]any{"page": 2.0, "limit": 1.0, "totalItems": 2.0, "totalPages": 2.0}, second["meta"])
	status, beyond := sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts?page=3&limit=1", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Empty(t, beyond["data"])
	status, _ = sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts?limit=0", reader)
	assert.Equal(t, fasthttp.StatusBadRequest, status)

	// A Langfuse chat message is a role and text, so a prompt with tool calls is refused, not stripped;
	// Braintrust gets the calls.
	tools := &tables.TablePrompt{ID: "tools", Name: "Weather"}
	require.NoError(t, env.config.CreatePrompt(ctx, tools))
	call, err := schemas.MarshalSorted(map[string]any{"originalType": "completion_result", "currentType": "completion_result", "payload": map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": nil,
		"tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "weather", "arguments": "{}"}}}}}}}})
	require.NoError(t, err)
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: tools.ID, Model: "gpt-4o", Messages: []tables.TablePromptVersionMessage{storedPromptMessage(t, "user", "weather?"), {Message: call}}}))
	status, _ = sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts/Weather", reader)
	assert.Equal(t, fasthttp.StatusUnprocessableEntity, status)
	status, withCalls := sdkPromptGet(env, "/tracing/braintrust/v1/prompt?slug=weather", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	callMessages := withCalls["objects"].([]any)[0].(map[string]any)["prompt_data"].(map[string]any)["prompt"].(map[string]any)["messages"].([]any)
	require.Len(t, callMessages, 2)
	assert.NotEmpty(t, callMessages[1].(map[string]any)["tool_calls"])

	image := &tables.TablePrompt{ID: "image", Name: "Describe"}
	require.NoError(t, env.config.CreatePrompt(ctx, image))
	parts := []any{map[string]any{"type": "text", "text": "What is this?"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/a.png"}}}
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: image.ID, Model: "gpt-4o", Messages: []tables.TablePromptVersionMessage{storedPromptMessage(t, "user", parts)}}))
	status, _ = sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts/Describe", reader)
	assert.Equal(t, fasthttp.StatusUnprocessableEntity, status, "a Langfuse chat message holds text only, so an image prompt is refused, not flattened")
	status, loaded := sdkPromptGet(env, "/tracing/braintrust/v1/prompt?slug=describe", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	messages := loaded["objects"].([]any)[0].(map[string]any)["prompt_data"].(map[string]any)["prompt"].(map[string]any)["messages"].([]any)
	assert.Equal(t, parts, messages[0].(map[string]any)["content"], "Braintrust gets the content parts, image included")
}

// Two prompts with the same exact name are refused as ambiguous, as a shared slug is: a fetch never
// serves whichever is listed first. A unique exact name still wins over a slug alias.
func TestMatchPromptRefusesASharedExactName(t *testing.T) {
	prompts := []tables.TablePrompt{{ID: "newer", Name: "Support Reply"}, {ID: "older", Name: "Support Reply"}, {ID: "alias", Name: "Support-Reply"}}
	_, err := matchPrompt(prompts, "Support Reply")
	require.ErrorIs(t, err, errPromptAmbiguous)
	assert.Contains(t, err.Error(), "exact name")

	match, err := matchPrompt(prompts[1:], "Support Reply")
	require.NoError(t, err)
	assert.Equal(t, "older", match.ID, "a unique exact name wins over a slug alias")
	_, err = matchPrompt([]tables.TablePrompt{{ID: "a", Name: "Support Reply"}, {ID: "b", Name: "support reply"}}, "support-reply")
	require.ErrorIs(t, err, errPromptAmbiguous)
	assert.Contains(t, err.Error(), "slug")
}

// A version's saved assistant replies and tool replies are part of the prompt, as the prompts
// plugin sends them: an assistant reply is read from its completion, keeps its tool calls, and a
// tool reply keeps the ID of the call it answers. An error entry is not a message.
func TestPromptVersionMessagesKeepRepliesAndToolCalls(t *testing.T) {
	stored := func(kind string, payload any) tables.TablePromptVersionMessage {
		raw, err := schemas.MarshalSorted(map[string]any{"originalType": kind, "currentType": kind, "payload": payload})
		require.NoError(t, err)
		return tables.TablePromptVersionMessage{Message: raw}
	}
	calls := []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`}}}
	version := &tables.TablePromptVersion{Messages: []tables.TablePromptVersionMessage{
		stored("completion_request", map[string]any{"role": "user", "content": "weather in Paris?"}),
		stored("completion_result", map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": nil, "tool_calls": calls}}}}),
		stored("tool_result", map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "sunny"}),
		stored("completion_result", map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "It is sunny."}}}}),
		stored("error", map[string]any{"message": "rate limited"}),
	}}
	messages, shape := promptVersionMessages(version)
	assert.True(t, shape.toolCalls)
	assert.False(t, shape.multimodal)
	encoded, err := sonic.Marshal(messages)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"role":"user","content":"weather in Paris?"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Paris\"}"}}]},
		{"role":"tool","content":"sunny","tool_call_id":"call_1"},
		{"role":"assistant","content":"It is sunny."}]`, string(encoded))

	_, plain := promptVersionMessages(&tables.TablePromptVersion{Messages: version.Messages[3:4]})
	assert.False(t, plain.toolCalls, "a text reply carries no tool calls")
}

// A message stored without the dashboard's {currentType, payload} form is the chat message itself,
// and a saved reply whose role was changed keeps its completion form, so its message is read from
// the first choice whatever type it now has.
func TestPromptVersionMessagesReadDirectMessagesAndChangedReplies(t *testing.T) {
	changed, err := schemas.MarshalSorted(map[string]any{"originalType": "completion_result", "currentType": "completion_request",
		"payload": map[string]any{"id": "x", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "system", "content": "Be kind."}}}}})
	require.NoError(t, err)
	version := &tables.TablePromptVersion{Messages: []tables.TablePromptVersionMessage{
		{Message: tables.PromptMessage(`{"role":"system","content":"Be brief."}`)},
		{Message: changed},
		{Message: tables.PromptMessage(`{"id":"e","originalType":"error","currentType":"error","error":{"message":"rate limited"}}`)},
	}}
	messages, _ := promptVersionMessages(version)
	encoded, err := sonic.Marshal(messages)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"system","content":"Be brief."},{"role":"system","content":"Be kind."}]`, string(encoded))
}

// vanishingPromptStore answers a version read as if the version was deleted after its summary was
// listed.
type vanishingPromptStore struct {
	*configstore.RDBConfigStore
}

func (v *vanishingPromptStore) GetPromptVersionByID(context.Context, uint) (*tables.TablePromptVersion, error) {
	return nil, configstore.ErrNotFound
}

// A version deleted between the summary read and the version read is a missing version: Langfuse
// answers 404 and Braintrust an empty list, as when it was deleted before the summary read.
func TestSDKPromptFetchOfAVersionDeletedMidReadIsNotFound(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	env.ingest.SetPromptStore(&vanishingPromptStore{RDBConfigStore: env.config.(*configstore.RDBConfigStore)})
	reader := sdkPromptReader(t, env)
	prompt := &tables.TablePrompt{ID: "gone", Name: "Gone"}
	require.NoError(t, env.config.CreatePrompt(ctx, prompt))
	require.NoError(t, env.config.CreatePromptVersion(ctx, &tables.TablePromptVersion{PromptID: prompt.ID, Model: "gpt-4o", Messages: []tables.TablePromptVersionMessage{storedPromptMessage(t, "system", "hi")}}))

	status, _ := sdkPromptGet(env, "/tracing/langfuse/api/public/v2/prompts/Gone", reader)
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, loaded := sdkPromptGet(env, "/tracing/braintrust/v1/prompt?slug=gone", reader)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Empty(t, loaded["objects"])
}

// TestSDKDatasetCallsFillEvalsDatasets pins the SDK dataset routes: a key uses datasets only when
// given that permission, Braintrust's init_dataset() and its rows land in an evals dataset, and
// Langfuse's create_dataset(), create_dataset_item() and get_dataset() read and write the same kind.
func TestSDKDatasetCallsFillEvalsDatasets(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	service := datasets.NewService(env.config, nil)
	env.ingest.SetDatasetService(service)
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &project))
	newKey := func(allowed bool) string {
		var key struct {
			Value string `json:"value"`
		}
		require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "k", "project_ids": []string{project.Project.ID}, "default_project_id": project.Project.ID, "can_use_datasets": allowed}, &key))
		return key.Value
	}
	send := func(method, uri, auth, body string) (int, map[string]any) {
		reqCtx := &fasthttp.RequestCtx{}
		reqCtx.Request.Header.SetMethod(method)
		reqCtx.Request.SetRequestURI(uri)
		reqCtx.Request.Header.Set("Authorization", auth)
		reqCtx.Request.SetBody([]byte(body))
		env.router.Handler(reqCtx)
		var decoded map[string]any
		_ = sonic.Unmarshal(reqCtx.Response.Body(), &decoded)
		return reqCtx.Response.StatusCode(), decoded
	}

	status, _ := send("POST", "/tracing/braintrust/api/dataset/register", "Bearer "+newKey(false), `{"project_name":"agent","dataset_name":"golden"}`)
	assert.Equal(t, fasthttp.StatusForbidden, status, "a tracing key uses datasets only when given that permission")

	auth := "Bearer " + newKey(true)
	status, registered := send("POST", "/tracing/braintrust/api/dataset/register", auth, `{"project_name":"agent","dataset_name":"golden","description":"regression set"}`)
	require.Equal(t, fasthttp.StatusOK, status)
	datasetID := registered["dataset"].(map[string]any)["id"].(string)
	_, again := send("POST", "/tracing/braintrust/api/dataset/register", auth, `{"project_name":"agent","dataset_name":"golden"}`)
	assert.Equal(t, datasetID, again["dataset"].(map[string]any)["id"], "registering the same name returns the same dataset")

	flush := `{"rows":[
		{"id":"rec-1","dataset_id":"` + datasetID + `","project_id":"` + project.Project.ID + `","span_id":"rec-1","root_span_id":"rec-1","input":{"question":"2+2"},"expected":"4","metadata":{"difficulty":"easy"},"created":"2026-11-12T10:00:00Z"},
		{"id":"rec-2","dataset_id":"` + datasetID + `","span_id":"rec-2","root_span_id":"rec-2","input":"capital of France?","expected":"Paris"}
	],"api_version":2}`
	status, _ = send("POST", "/tracing/braintrust/logs3", auth, flush)
	require.Equal(t, fasthttp.StatusOK, status)
	page, err := service.Rows(ctx, datasetID, datasets.RowQuery{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), page.Total)
	spans, err := env.store.ListTraceSpans(ctx, project.Project.ID, "rec-1")
	require.NoError(t, err)
	assert.Empty(t, spans, "a dataset record is not stored as a trace")

	lf := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:"+strings.TrimPrefix(auth, "Bearer ")))
	status, created := send("POST", "/tracing/langfuse/api/public/v2/datasets", lf, `{"name":"support cases","description":"from tickets"}`)
	require.Equal(t, fasthttp.StatusOK, status)
	for _, required := range []string{"id", "name", "projectId", "createdAt", "updatedAt"} {
		assert.Contains(t, created, required)
	}
	status, item := send("POST", "/tracing/langfuse/api/public/dataset-items", lf, `{"datasetName":"support cases","input":{"ticket":"refund"},"expectedOutput":"Refund issued","metadata":{"tier":"gold"}}`)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.NotEmpty(t, item["id"])
	assert.Equal(t, map[string]any{"ticket": "refund"}, item["input"], "structured input comes back as the JSON it was sent as")
	status, fetched := send("GET", "/tracing/langfuse/api/public/v2/datasets/support%20cases", lf, "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, created["id"], fetched["id"])
	status, items := send("GET", "/tracing/langfuse/api/public/dataset-items?datasetName=support%20cases&page=1&limit=10", lf, "")
	require.Equal(t, fasthttp.StatusOK, status)
	require.Len(t, items["data"].([]any), 1)
	listed := items["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "Refund issued", listed["expectedOutput"])
	assert.Equal(t, map[string]any{"tier": "gold"}, listed["metadata"])
	assert.Equal(t, "ACTIVE", listed["status"])
	assert.EqualValues(t, 1, items["meta"].(map[string]any)["totalItems"])
	status, _ = send("GET", "/tracing/langfuse/api/public/v2/datasets/absent", lf, "")
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, all := send("GET", "/tracing/langfuse/api/public/v2/datasets", lf, "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Len(t, all["data"].([]any), 2)
}

// An SDK names a dataset exactly, so the lookup finds it however many newer datasets share its text.
func TestSDKDatasetLookupMatchesTheExactName(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	service := datasets.NewService(env.config, nil)
	env.ingest.SetDatasetService(service)
	golden, err := service.Create(ctx, datasets.DatasetInput{Name: "golden", Template: "qa"})
	require.NoError(t, err)
	for i := range 201 {
		_, err := service.Create(ctx, datasets.DatasetInput{Name: fmt.Sprintf("golden copy %d", i), Template: "qa"})
		require.NoError(t, err)
	}
	found, err := env.ingest.findDataset(ctx, "golden")
	require.NoError(t, err)
	require.NotNil(t, found, "the exact name is found past a page of newer near-matches")
	assert.Equal(t, golden.ID, found.ID)
}

// The SDK dataset routes refuse what they cannot serve whole: an items list without a dataset
// name, an existing dataset without the SDK columns (named in the answer), and a page larger than
// a rows page, whose offset and count follow the size actually read. A flush larger than one row
// write is written in batches, and a dataset an SDK creates is recorded as the dashboard's are.
func TestSDKDatasetCallsRefuseWhatTheyCannotServeWhole(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	service := datasets.NewService(env.config, nil)
	env.ingest.SetDatasetService(service)
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &project))
	var key struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "k", "project_ids": []string{project.Project.ID}, "default_project_id": project.Project.ID, "can_use_datasets": true}, &key))
	auth := "Bearer " + key.Value
	lf := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:"+key.Value))
	send := func(method, uri, auth, body string) (int, map[string]any, *fasthttp.RequestCtx) {
		reqCtx := &fasthttp.RequestCtx{}
		reqCtx.Request.Header.SetMethod(method)
		reqCtx.Request.SetRequestURI(uri)
		reqCtx.Request.Header.Set("Authorization", auth)
		reqCtx.Request.SetBody([]byte(body))
		env.router.Handler(reqCtx)
		var decoded map[string]any
		_ = sonic.Unmarshal(reqCtx.Response.Body(), &decoded)
		return reqCtx.Response.StatusCode(), decoded, reqCtx
	}

	status, _, _ := send("GET", "/tracing/langfuse/api/public/dataset-items", lf, "")
	assert.Equal(t, fasthttp.StatusBadRequest, status, "no dataset name names no dataset")

	_, err := service.Create(ctx, datasets.DatasetInput{Name: "dashboard set", Template: "qa"})
	require.NoError(t, err)
	status, refused, _ := send("POST", "/tracing/braintrust/api/dataset/register", auth, `{"project_name":"agent","dataset_name":"dashboard set"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Contains(t, fmt.Sprint(refused), "sdk_row_id", "the answer names the missing columns")
	status, _, _ = send("POST", "/tracing/langfuse/api/public/dataset-items", lf, `{"datasetName":"dashboard set","input":"q"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status)

	status, registered, registerCtx := send("POST", "/tracing/braintrust/api/dataset/register", auth, `{"project_name":"agent","dataset_name":" golden "}`)
	require.Equal(t, fasthttp.StatusOK, status)
	changes := liveAuditChanges(registerCtx)
	require.Len(t, changes, 1)
	assert.Equal(t, "dataset.created", changes[0].EventName)
	datasetID := registered["dataset"].(map[string]any)["id"].(string)
	_, _, againCtx := send("POST", "/tracing/braintrust/api/dataset/register", auth, `{"project_name":"agent","dataset_name":"golden"}`)
	assert.Empty(t, liveAuditChanges(againCtx), "registering an existing dataset writes nothing")
	found, err := env.ingest.findDataset(ctx, "  golden ")
	require.NoError(t, err)
	require.NotNil(t, found, "a lookup trims the name as creation does")
	assert.Equal(t, datasetID, found.ID)

	var rows strings.Builder
	rows.WriteString(`{"rows":[`)
	for i := range datasets.MaxRowsPerRequest + 1 {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `{"id":"rec-%d","dataset_id":"%s","span_id":"rec-%d","root_span_id":"rec-%d","input":"q%d","expected":"a"}`, i, datasetID, i, i, i)
	}
	rows.WriteString(`],"api_version":2}`)
	status, _, _ = send("POST", "/tracing/braintrust/logs3", auth, rows.String())
	require.Equal(t, fasthttp.StatusOK, status, "a flush larger than one row write is written in batches")
	page, err := service.Rows(ctx, datasetID, datasets.RowQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, datasets.MaxRowsPerRequest+1, page.Total)

	status, items, _ := send("GET", "/tracing/langfuse/api/public/dataset-items?datasetName=golden&page=2&limit=500", lf, "")
	require.Equal(t, fasthttp.StatusOK, status)
	meta := items["meta"].(map[string]any)
	assert.EqualValues(t, datasets.MaxRowPageSize, meta["limit"], "the page size is the size read")
	assert.EqualValues(t, (datasets.MaxRowsPerRequest+1+datasets.MaxRowPageSize-1)/datasets.MaxRowPageSize, meta["totalPages"])
	require.Len(t, items["data"].([]any), datasets.MaxRowPageSize)
	assert.Equal(t, fmt.Sprintf("q%d", datasets.MaxRowPageSize), items["data"].([]any)[0].(map[string]any)["input"], "page 2 starts right after page 1")
}

// TestExperimentsAreListedWithTheirSummaries pins experiments end to end: a Langfuse dataset run
// tags its traces and is recorded by name, a repeat run item does not duplicate it, and the
// dashboard lists each experiment with the scores, tokens and cost of its own traces.
func TestExperimentsListPagesPastTheFirstFifty(t *testing.T) {
	env := newTracesAPITestEnv(t)
	ctx := context.Background()
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "many-experiments"}, &project))
	for i := range 52 {
		require.NoError(t, env.store.RegisterTraceExperiment(ctx, &logstore.TraceExperiment{
			ProjectID: project.Project.ID, ID: fmt.Sprintf("exp-%02d", i), Name: fmt.Sprintf("run %02d", i), Source: logstore.TraceSourceBraintrust,
		}))
	}
	type page struct {
		Experiments []struct {
			ID string `json:"id"`
		} `json:"experiments"`
		HasMore bool `json:"has_more"`
	}
	var first, second page
	uri := "/api/traces/experiments?project_ids=" + project.Project.ID
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", uri, nil, &first))
	assert.Len(t, first.Experiments, 50)
	assert.True(t, first.HasMore)
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", uri+"&offset=50", nil, &second))
	assert.Len(t, second.Experiments, 2, "the oldest experiments are reachable")
	assert.False(t, second.HasMore)
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", uri+"&offset=-1", nil, nil))
}

func TestExperimentsAreListedWithTheirSummaries(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	env.ingest.SetDatasetService(datasets.NewService(env.config, nil))
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "agent"}, &project))
	projectID := project.Project.ID
	var key struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "k", "project_ids": []string{projectID}, "default_project_id": projectID, "can_use_datasets": true}, &key))
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:"+key.Value))
	send := func(method, uri, body string) (int, map[string]any) {
		reqCtx := &fasthttp.RequestCtx{}
		reqCtx.Request.Header.SetMethod(method)
		reqCtx.Request.SetRequestURI(uri)
		reqCtx.Request.Header.Set("Authorization", auth)
		reqCtx.Request.SetBody([]byte(body))
		env.router.Handler(reqCtx)
		var decoded map[string]any
		_ = sonic.Unmarshal(reqCtx.Response.Body(), &decoded)
		return reqCtx.Response.StatusCode(), decoded
	}

	for i, score := range []string{"1", "0.5"} {
		trace := "tr-" + strconv.Itoa(i)
		batch := `{"batch":[
			{"id":"a` + trace + `","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"` + trace + `","name":"case","input":"q","output":"a"}},
			{"id":"b` + trace + `","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"g-` + trace + `","traceId":"` + trace + `","startTime":"2026-11-12T10:00:00Z","endTime":"2026-11-12T10:00:02Z","usage":{"input":8,"output":2,"total":10},"costDetails":{"total":0.001}}},
			{"id":"c` + trace + `","type":"score-create","timestamp":"2026-11-12T10:00:03Z","body":{"traceId":"` + trace + `","name":"exact","value":` + score + `}}
		]}`
		status, _ := send("POST", "/tracing/langfuse/api/public/ingestion", batch)
		require.Equal(t, fasthttp.StatusMultiStatus, status)
		status, item := send("POST", "/tracing/langfuse/api/public/dataset-run-items", `{"runName":"nightly","datasetItemId":"item-`+trace+`","traceId":"`+trace+`","datasetName":"golden"}`)
		require.Equal(t, fasthttp.StatusOK, status)
		assert.Equal(t, "nightly", item["datasetRunName"])
		for _, required := range []string{"id", "datasetRunId", "datasetItemId", "traceId", "createdAt", "updatedAt"} {
			assert.Contains(t, item, required)
		}
	}
	status, _ := send("POST", "/tracing/langfuse/api/public/dataset-run-items", `{"datasetItemId":"x"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	// An observation is found within its trace, so a link that names an observation without its
	// trace is refused rather than acknowledged with no trace tagged.
	status, _ = send("POST", "/tracing/langfuse/api/public/dataset-run-items", `{"runName":"nightly","datasetItemId":"item-tr-0","observationId":"g-tr-0"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	require.NoError(t, env.service.FlushRollups(ctx))

	tagged, err := env.store.SearchTraces(ctx, logstore.TraceFilters{ProjectIDs: []string{projectID}}, logstore.PaginationOptions{})
	require.NoError(t, err)
	require.Len(t, tagged.Traces, 2)
	assert.NotEmpty(t, tagged.Traces[0].ExperimentID, "the run item tagged its trace with the run")
	spans, err := env.store.ListTraceSpans(ctx, projectID, "tr-0")
	require.NoError(t, err)
	assert.Len(t, spans, 2, "tagging a trace adds no span to it")

	var listed struct {
		Experiments []struct {
			ID          string                 `json:"id"`
			Name        string                 `json:"name"`
			Source      string                 `json:"source"`
			DatasetName string                 `json:"dataset_name"`
			Summary     TraceExperimentSummary `json:"summary"`
		} `json:"experiments"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces/experiments?project_ids="+projectID, nil, &listed))
	require.Len(t, listed.Experiments, 1, "two run items of one run are one experiment")
	experiment := listed.Experiments[0]
	assert.Equal(t, "nightly", experiment.Name)
	assert.Equal(t, logstore.TraceSourceLangfuse, experiment.Source)
	assert.Equal(t, "golden", experiment.DatasetName)
	assert.Equal(t, 2, experiment.Summary.TraceCount)
	assert.InDelta(t, 0.75, experiment.Summary.Scores["exact"], 1e-9)
	assert.Equal(t, 20, experiment.Summary.TotalTokens)
	assert.InDelta(t, 0.002, experiment.Summary.TotalCost, 1e-9)
	assert.Equal(t, tagged.Traces[0].ExperimentID, experiment.ID)
}

// sdkDatasetBearer returns a credential allowed to use datasets through the SDK routes.
func sdkDatasetBearer(t *testing.T, env *tracesAPITestEnv) string {
	var project struct {
		Project tables.TableTraceProject `json:"project"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/projects", map[string]any{"name": "dataset-users"}, &project))
	var key struct {
		Value string `json:"value"`
	}
	require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", "/api/traces/keys", map[string]any{"name": "k", "project_ids": []string{project.Project.ID}, "default_project_id": project.Project.ID, "can_use_datasets": true}, &key))
	return key.Value
}

// A Langfuse dataset run belongs to its dataset: the same run name in two datasets is two runs,
// and items of one dataset run under one run id.
func TestLangfuseDatasetRunIDsAreScopedToTheirDataset(t *testing.T) {
	env := newTracesAPITestEnv(t)
	env.ingest.SetDatasetService(datasets.NewService(env.config, nil))
	lf := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:"+sdkDatasetBearer(t, env)))
	send := func(uri, body string) map[string]any {
		reqCtx := &fasthttp.RequestCtx{}
		reqCtx.Request.Header.SetMethod(fasthttp.MethodPost)
		reqCtx.Request.SetRequestURI(uri)
		reqCtx.Request.Header.Set("Authorization", lf)
		reqCtx.Request.SetBody([]byte(body))
		env.router.Handler(reqCtx)
		require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), uri+": "+string(reqCtx.Response.Body()))
		var decoded map[string]any
		require.NoError(t, sonic.Unmarshal(reqCtx.Response.Body(), &decoded))
		return decoded
	}
	item := func(dataset string) string {
		return send("/tracing/langfuse/api/public/dataset-items", `{"datasetName":"`+dataset+`","input":"q"}`)["id"].(string)
	}
	send("/tracing/langfuse/api/public/v2/datasets", `{"name":"first"}`)
	send("/tracing/langfuse/api/public/v2/datasets", `{"name":"second"}`)
	firstA, firstB, second := item("first"), item("first"), item("second")
	run := func(itemID string) string {
		return send("/tracing/langfuse/api/public/dataset-run-items", `{"runName":"baseline","datasetItemId":"`+itemID+`"}`)["datasetRunId"].(string)
	}
	assert.NotEqual(t, run(firstA), run(second), "one run name in two datasets is two runs")
	assert.Equal(t, run(firstA), run(firstB), "items of one dataset share the run")
}

// noPagingTraceStore fails a test that reads an experiment's traces page by page.
type noPagingTraceStore struct {
	logstore.TraceStore
	t *testing.T
}

func (s noPagingTraceStore) SearchTraces(ctx context.Context, filters logstore.TraceFilters, pagination logstore.PaginationOptions) (*logstore.TraceSearchResult, error) {
	s.t.Error("the summary pages through traces: a trace written between pages is counted twice or missed")
	return s.TraceStore.SearchTraces(ctx, filters, pagination)
}

// An experiment summary is one aggregate over all of its traces, so it is neither sampled nor
// thrown off by a trace written while it is computed.
func TestTraceExperimentSummaryIsOneAggregate(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(2 * time.Second)
	span := func(traceID, experimentID, status string, tokens int) *logstore.TraceSpan {
		return &logstore.TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "root", Source: logstore.TraceSourceBraintrust, Name: "case", Kind: logstore.TraceSpanKindLLM, StartTime: start, EndTime: &end, ExperimentID: experimentID, Status: status, TotalTokens: tokens}
	}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		span("t1", "e1", logstore.TraceSpanStatusOK, 10), span("t2", "e1", logstore.TraceSpanStatusError, 5), span("t3", "e2", logstore.TraceSpanStatusOK, 7),
	}))
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "a", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(1.0), Source: logstore.TraceAuthorSDK},
		{ID: "b", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(0.0), Source: logstore.TraceAuthorSDK},
		{ID: "c", ProjectID: "p1", TraceID: "t2", Name: "acc", Value: new(1.0), Source: logstore.TraceAuthorSDK},
		{ID: "d", ProjectID: "p1", TraceID: "t3", Name: "acc", Value: new(0.0), Source: logstore.TraceAuthorSDK},
		{ID: "e", ProjectID: "p1", TraceID: "t2", Name: "tone", StringValue: "formal", Source: logstore.TraceAuthorSDK},
	}))
	require.NoError(t, env.store.MarkTracesDirty(ctx, []logstore.TraceKey{{ProjectID: "p1", TraceID: "t1"}, {ProjectID: "p1", TraceID: "t2"}, {ProjectID: "p1", TraceID: "t3"}}))
	require.NoError(t, env.service.FlushRollups(ctx))

	summary, err := summarizeTraceExperiment(ctx, noPagingTraceStore{TraceStore: env.store, t: t}, "p1", "e1")
	require.NoError(t, err)
	assert.Equal(t, 2, summary.TraceCount)
	assert.Equal(t, 1, summary.ErrorCount)
	assert.Equal(t, 15, summary.TotalTokens)
	assert.InDelta(t, 2000, summary.AvgDurationMs, 1e-6)
	assert.Equal(t, map[string]float64{"acc": 0.75}, summary.Scores, "the mean of each trace's mean, as the trace rollups show it")
}
