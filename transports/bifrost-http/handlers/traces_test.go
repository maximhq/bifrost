package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", "/api/traces?status=errors", nil, nil), "an unknown status is refused, not ignored")
	for _, status := range []string{"error", "ok", "in_progress"} {
		assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", "/api/traces?status="+status, nil, nil), status)
	}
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
	require.Equal(t, fasthttp.StatusOK, env.call(t, "DELETE", "/api/traces/projects/"+projectID, nil, nil))
	_, err = env.store.FindTraceUpload(ctx, "upload-1")
	assert.ErrorIs(t, err, logstore.ErrNotFound, "the project's uploads go with it")
	spans, err := env.store.ListTraceSpans(ctx, projectID, "t1")
	require.NoError(t, err)
	assert.Empty(t, spans, "the project's traces go with it")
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

// A search term longer than the cap is a bad request: on SQLite the case-insensitive pattern is
// several times the term's length and a long one passes the engine's pattern limit, which would
// answer 500. A term at the cap is answered, with tags held to the same cap.
func TestTraceSearchTermLengthIsCapped(t *testing.T) {
	env := newTracesAPITestEnv(t)
	long := strings.Repeat("a", logstore.MaxTraceSearchRunes+1)
	atCap := strings.Repeat("a", logstore.MaxTraceSearchRunes)
	for _, route := range []string{"/api/traces", "/api/traces/spans", "/api/traces/sessions"} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", route+"?search="+long, nil, nil), route)
		assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "GET", route+"?tags="+long, nil, nil), route)
		assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", route+"?search="+atCap, nil, nil), route)
		assert.Equal(t, fasthttp.StatusOK, env.call(t, "GET", route+"?tags="+atCap, nil, nil), route)
	}
}

// failingUploadDeleteStore fails the first DeleteProjectTraceUploads, as an object store that
// drops mid-delete would.
type failingUploadDeleteStore struct {
	logstore.LogStore
	failed *atomic.Bool
}

func (s failingUploadDeleteStore) DeleteProjectTraceUploads(ctx context.Context, projectID string) error {
	if s.failed.CompareAndSwap(false, true) {
		return errors.New("object store went away")
	}
	return s.LogStore.DeleteProjectTraceUploads(ctx, projectID)
}

// A project delete whose traces are gone but whose upload cleanup failed can be retried: the
// project row and the traces are gone, so the retry finds the leftover uploads instead of
// answering 404 and leaving them.
func TestDeleteProjectRetriesAFailedUploadCleanup(t *testing.T) {
	env := newTracesAPITestEnv(t)
	ctx := context.Background()
	project := &tables.TableTraceProject{Name: "uploads-retried"}
	require.NoError(t, env.config.CreateTraceProject(ctx, project))
	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: "retry-upload", ProjectID: project.ID, Source: logstore.TraceSourceBraintrust}))

	rt := router.New()
	tracesHandler, err := NewTracesHandler(failingUploadDeleteStore{LogStore: env.store, failed: &atomic.Bool{}}, env.config, mustTraceIngestHandler(t, env.service), logger)
	require.NoError(t, err)
	tracesHandler.RegisterRoutes(rt)
	retry := &tracesAPITestEnv{router: rt, store: env.store, config: env.config, service: env.service}
	assert.Equal(t, fasthttp.StatusInternalServerError, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil))
	assert.Equal(t, fasthttp.StatusOK, retry.call(t, "DELETE", "/api/traces/projects/"+project.ID, nil, nil), "the retry removes the leftover uploads")
	_, err = env.store.FindTraceUpload(ctx, "retry-upload")
	assert.Error(t, err, "the upload is gone")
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
	entered     chan struct{}
	release     chan struct{}
	once        atomic.Bool
	releaseOnce sync.Once
}

// unblock releases the held write; it is safe to call more than once.
func (b *blockingSpanStore) unblock() { b.releaseOnce.Do(func() { close(b.release) }) }

// awaitBlocked waits until a request is held in the store, failing at once when the request ended
// first (so it never reached the store) or nothing arrives in time. It also registers an unblock
// on cleanup, so a failed assertion cannot leave a writer blocked.
func (b *blockingSpanStore) awaitBlocked(t *testing.T, requestDone <-chan int) {
	t.Helper()
	t.Cleanup(b.unblock)
	select {
	case <-b.entered:
	case status := <-requestDone:
		t.Fatalf("the request ended with status %d before it reached the store", status)
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the store")
	}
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

// TestTraceReviewWritesAreAudited pins that each review write records its event as the write commits.
func TestTraceReviewWritesAreAudited(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	end := start.Add(time.Second)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", Kind: logstore.TraceSpanKindTask, StartTime: start, EndTime: &end}}))
	base := "/api/traces/trace/p1/t1"
	var score struct {
		Score logstore.TraceScore `json:"score"`
	}
	assert.Equal(t, []string{"trace_score.created"}, env.callForAudit(t, "POST", base+"/scores", map[string]any{"name": "correctness", "value": 0.5}, &score))
	assert.Equal(t, []string{"trace_score.updated"}, env.callForAudit(t, "POST", base+"/scores", map[string]any{"id": score.Score.ID, "name": "correctness", "value": 1}, nil))
	var comment struct {
		Comment logstore.TraceComment `json:"comment"`
	}
	assert.Equal(t, []string{"trace_comment.created"}, env.callForAudit(t, "POST", base+"/comments", map[string]any{"text": "check the tool call"}, &comment))
	assert.Equal(t, []string{"trace_comment.deleted"}, env.callForAudit(t, "DELETE", base+"/comments/"+comment.Comment.ID, nil, nil))
	assert.Equal(t, []string{"trace_score.deleted"}, env.callForAudit(t, "DELETE", base+"/scores/"+score.Score.ID, nil, nil))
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
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{{ID: "s1", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(1.0), Source: logstore.TraceAuthorHuman, Author: "u-alice", AuthorID: "u-alice"}}))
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
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{{ID: "alice-score", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(1.0), Source: logstore.TraceAuthorHuman, Author: "alice@example.com", AuthorID: "id-alice@example.com"}}))
	require.NoError(t, env.store.CreateTraceComment(ctx, &logstore.TraceComment{ID: "alice-comment", ProjectID: "p1", TraceID: "t1", Text: "mine", Source: logstore.TraceAuthorHuman, Author: "alice@example.com", AuthorID: "id-alice@example.com"}))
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

// Review ownership follows the signed-in user's id, not the name shown: a reviewer keeps their
// rows when an email is added to their account or changes, and another user who shows the same
// email cannot change them.
func TestTraceReviewOwnershipFollowsTheUserIDNotTheEmail(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: time.Now().UTC().Add(-time.Minute)}}))
	as := func(id, email string) map[schemas.BifrostContextKey]string {
		identity := map[schemas.BifrostContextKey]string{schemas.BifrostContextKeyUserID: id}
		if email != "" {
			identity[schemas.BifrostContextKeyUserEmail] = email
		}
		return identity
	}
	base := "/api/traces/trace/p1/t1"
	require.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice", ""), "POST", base+"/scores", map[string]any{"name": "q", "value": 1}))
	require.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice", ""), "POST", base+"/comments", map[string]any{"text": "mine"}))
	scores, err := env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	comments, err := env.store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	scoreID, commentID := scores[0].ID, comments[0].ID

	assert.Equal(t, fasthttp.StatusForbidden, env.callWithIdentity(t, as("u-bob", "alice@example.com"), "POST", base+"/scores", map[string]any{"id": scoreID, "name": "q", "value": 0}), "another user showing the same email")
	assert.Equal(t, fasthttp.StatusForbidden, env.callWithIdentity(t, as("u-bob", "u-alice"), "DELETE", base+"/scores/"+scoreID, nil), "another user whose email is the author's id")
	assert.Equal(t, fasthttp.StatusForbidden, env.callWithIdentity(t, as("u-bob", "alice@example.com"), "DELETE", base+"/comments/"+commentID, nil))
	assert.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice", "alice@example.com"), "POST", base+"/scores", map[string]any{"id": scoreID, "name": "q", "value": 2}), "an email added to the account")
	scores, err = env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, "alice@example.com", scores[0].Author, "the name shown follows the account")
	assert.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice", "alice@example.com"), "DELETE", base+"/comments/"+commentID, nil))
	assert.Equal(t, fasthttp.StatusOK, env.callWithIdentity(t, as("u-alice", "alice@new.example"), "DELETE", base+"/scores/"+scoreID, nil), "a changed email")
}

// A reviewer's score and comment are kept for the project's retention, like the spans they
// review, and a project that keeps data forever stores them with no expiry.
func TestTraceReviewRowsExpireWithTheProjectsRetention(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	days := 7
	require.NoError(t, env.config.CreateTraceProject(ctx, &tables.TableTraceProject{ID: "p-kept", Name: "kept", RetentionDays: &days}))
	require.NoError(t, env.config.CreateTraceProject(ctx, &tables.TableTraceProject{ID: "p-forever", Name: "forever"}))
	for _, projectID := range []string{"p-kept", "p-forever"} {
		require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: projectID, TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: time.Now().UTC().Add(-time.Minute)}}))
		base := "/api/traces/trace/" + projectID + "/t1"
		require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/scores", map[string]any{"name": "q", "value": 1}, nil))
		require.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/comments", map[string]any{"text": "note"}, nil))
	}

	before := time.Now().UTC()
	scores, err := env.store.ListTraceScores(ctx, "p-kept", "t1")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	require.NotNil(t, scores[0].ExpiresAt, "a review score takes the project's retention")
	assert.WithinDuration(t, before.AddDate(0, 0, days), *scores[0].ExpiresAt, time.Minute)
	comments, err := env.store.ListTraceComments(ctx, "p-kept", "t1")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.NotNil(t, comments[0].ExpiresAt, "a review comment takes the project's retention")
	assert.WithinDuration(t, before.AddDate(0, 0, days), *comments[0].ExpiresAt, time.Minute)

	scores, err = env.store.ListTraceScores(ctx, "p-forever", "t1")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Nil(t, scores[0].ExpiresAt, "a project that keeps data forever")
	comments, err = env.store.ListTraceComments(ctx, "p-forever", "t1")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Nil(t, comments[0].ExpiresAt, "a project that keeps data forever")
}

// The score name and comment text limits are counted in characters, as the errors say, not bytes:
// 255 CJK characters are accepted and 256 are not, likewise 10000 and 10001 for a comment.
func TestTraceReviewLimitsCountCharacters(t *testing.T) {
	ctx := context.Background()
	env := newTracesAPITestEnv(t)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "run", StartTime: time.Now().UTC().Add(-time.Minute)}}))
	base := "/api/traces/trace/p1/t1"
	assert.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/scores", map[string]any{"name": strings.Repeat("評", 255), "value": 1}, nil))
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", base+"/scores", map[string]any{"name": strings.Repeat("評", 256), "value": 1}, nil))
	assert.Equal(t, fasthttp.StatusOK, env.call(t, "POST", base+"/comments", map[string]any{"text": strings.Repeat("評", 10000)}, nil))
	assert.Equal(t, fasthttp.StatusBadRequest, env.call(t, "POST", base+"/comments", map[string]any{"text": strings.Repeat("評", 10001)}, nil))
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
