package traceingest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testLogger struct{}

func (testLogger) Debug(string, ...any)                   {}
func (testLogger) Info(string, ...any)                    {}
func (testLogger) Warn(string, ...any)                    {}
func (testLogger) Error(string, ...any)                   {}
func (testLogger) Fatal(string, ...any)                   {}
func (testLogger) SetLevel(schemas.LogLevel)              {}
func (testLogger) SetOutputType(schemas.LoggerOutputType) {}
func (testLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// fakeConfig is an in-memory tracing config store.
type fakeConfig struct {
	mu              sync.Mutex
	projects        map[string]*tables.TableTraceProject
	lookups         int
	failGet         bool // GetTraceProject fails, as a config store outage would
	failAfterCreate bool // GetTraceProject fails once a project was created, as a lagging read would
	created         bool
}

func newFakeConfig() *fakeConfig {
	return &fakeConfig{projects: map[string]*tables.TableTraceProject{}}
}

func (f *fakeConfig) GetTraceProject(_ context.Context, id string) (*tables.TableTraceProject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGet || (f.failAfterCreate && f.created) {
		return nil, errors.New("config store unavailable")
	}
	if project, ok := f.projects[id]; ok {
		return project, nil
	}
	return nil, configstore.ErrNotFound
}

func (f *fakeConfig) GetTraceProjectByName(_ context.Context, name string) (*tables.TableTraceProject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, project := range f.projects {
		if project.Name == name {
			return project, nil
		}
	}
	return nil, configstore.ErrNotFound
}

func (f *fakeConfig) CreateTraceProject(_ context.Context, project *tables.TableTraceProject) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.projects {
		if existing.Name == project.Name {
			return configstore.ErrTraceProjectExists
		}
	}
	if project.ID == "" {
		project.ID = "proj-" + project.Name
	}
	f.projects[project.ID] = project
	f.created = true
	return nil
}

type testEnv struct {
	service *Service
	store   logstore.LogStore
	config  *fakeConfig
	project *tables.TableTraceProject
	key     *Principal
}

func newTestEnv(t testing.TB, cfg Config) *testEnv {
	t.Helper()
	return newTestEnvWithStore(t, cfg, nil)
}

// newTestEnvWithStore is newTestEnv with the service's store wrapped before the service starts
// its workers, so a test that needs a decorated store never replaces the field while a worker can
// read it. wrap receives the real store; env.store stays the real one. A nil wrap changes nothing.
func newTestEnvWithStore(t testing.TB, cfg Config, wrap func(logstore.LogStore) logstore.TraceStore) *testEnv {
	t.Helper()
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	if cfg.DefaultProjectName == "" {
		cfg.DefaultProjectName = project.Name
	}
	var serviceStore logstore.TraceStore = store
	if wrap != nil {
		serviceStore = wrap(store)
	}
	service := NewService(serviceStore, config, cfg, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = store.Close(ctx)
	})
	return &testEnv{service: service, store: store, config: config, project: project, key: AdminPrincipal()}
}

// retentionLive is a live store whose client settings keep logs for days.
func retentionLive(t *testing.T, days int) *livestore.Store {
	t.Helper()
	return livestoretest.WithClientSettings(t, configstore.ClientConfig{LogRetentionDays: days})
}

func at(ms int) *time.Time {
	return new(time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC).Add(time.Duration(ms) * time.Millisecond))
}

// TestIngestStoresSpansBeforeItReturns pins the ack rule: when Ingest returns nil the parts and the
// folded spans are already in the store, and the trace is listed once its rollup runs.
func TestIngestStoresSpansBeforeItReturns(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	spans := []*SpanPart{
		{TraceID: "t1", SpanID: "root", Name: "agent", Kind: logstore.TraceSpanKindTask, StartTime: at(0), EndTime: at(900), Input: "hi", Output: "bye"},
		{TraceID: "t1", SpanID: "llm", ParentSpanIDs: []string{"root"}, Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: at(100), EndTime: at(800), PromptTokens: 10, CompletionTokens: 5, Scores: map[string]float64{"accuracy": 1}, Comments: []string{"looks right"}},
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, spans))

	stored, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, stored, 2, "both spans are stored when the ack is sent")
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "llm")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.NotNil(t, parts[0].ExpiresAt, "parts are kept for refolds only, not forever")

	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, "agent", trace.Name)
	assert.Equal(t, 15, trace.TotalTokens)
	assert.Equal(t, map[string]float64{"accuracy": 1}, trace.ScoresParsed, "a score sent on the span row becomes a score row")
	comments, err := env.store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, comments, 1)

	// A retried batch stores nothing twice.
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "t1", SpanID: "llm", ParentSpanIDs: []string{"root"}, Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: at(100), EndTime: at(800), PromptTokens: 10, CompletionTokens: 5, Scores: map[string]float64{"accuracy": 1}, Comments: []string{"looks right"}},
	}))
	parts, err = env.store.ListTraceSpanParts(ctx, "p1", "t1", "llm")
	require.NoError(t, err)
	assert.Len(t, parts, 1)
	scores, err := env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, scores, 1)
}

// scoreFailingStore fails every score write, as a store that stored the spans and then lost its
// connection does.
type scoreFailingStore struct {
	logstore.LogStore
}

// UpsertTraceScores always fails.
func (scoreFailingStore) UpsertTraceScores(context.Context, []*logstore.TraceScore) error {
	return errors.New("score store is down")
}

// TestIngestQueuesTheRollupOfSpansStoredBeforeALaterWriteFails pins that a trace whose spans are
// stored is queued for a recompute even when a later write of the same commit fails, so the SDK's
// retry is not the only thing that can bring its rollup up to date.
func TestIngestQueuesTheRollupOfSpansStoredBeforeALaterWriteFails(t *testing.T) {
	ctx := context.Background()
	env := newTestEnvWithStore(t, Config{RollupInterval: time.Hour}, func(store logstore.LogStore) logstore.TraceStore { return scoreFailingStore{store} })
	err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "t1", SpanID: "llm", Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: at(0), EndTime: at(100), Scores: map[string]float64{"accuracy": 1}},
	})
	require.Error(t, err, "the failed score write is reported so the SDK retries")
	stored, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, stored, 1, "the span was stored before the score write failed")
	dirty, err := env.store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1, "the trace of the stored span is queued")
	assert.Equal(t, logstore.TraceKey{ProjectID: "p1", TraceID: "t1"}, dirty[0].TraceKey)
}

// TestIngestRefusesIDsWiderThanTheStoredColumns pins that a part with an ID over the width the
// trace store keeps it in is refused before it is queued, and one at the limit is stored.
func TestIngestRefusesIDsWiderThanTheStoredColumns(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	long := func(n int) string { return strings.Repeat("é", n) } // counted in characters, not bytes
	cases := []struct {
		name string
		part SpanPart
		ok   bool
	}{
		{"trace id at the limit", SpanPart{TraceID: long(128), SpanID: "s"}, true},
		{"trace id over the limit", SpanPart{TraceID: long(129), SpanID: "s"}, false},
		{"span id at the limit", SpanPart{TraceID: "t", SpanID: long(128)}, true},
		{"span id over the limit", SpanPart{TraceID: "t", SpanID: long(129)}, false},
		{"parent span id over the limit", SpanPart{TraceID: "t", SpanID: "s", ParentSpanIDs: []string{long(129)}}, false},
		{"row id at the limit", SpanPart{TraceID: "t", SpanID: "kept", RowID: long(255)}, true},
		{"row id over the limit", SpanPart{TraceID: "t", SpanID: "s", RowID: long(256)}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			part := c.part
			part.StartTime = at(0)
			err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{&part})
			if c.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
	// A refused part queues nothing, so it cannot fail the requests it would share a commit with.
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t", "s")
	require.NoError(t, err)
	assert.Empty(t, parts, "no part of a refused request is stored")
}

// TestSpanPartValidateRefusesOverlongFields pins that each bounded string field is accepted at the
// width of its column and refused one character past it, counted in characters.
func TestSpanPartValidateRefusesOverlongFields(t *testing.T) {
	fields := []struct {
		name  string
		limit int
		set   func(*SpanPart, string)
	}{
		{"model", 255, func(p *SpanPart, v string) { p.Model = v }},
		{"provider", 128, func(p *SpanPart, v string) { p.Provider = v }},
		{"session id", 255, func(p *SpanPart, v string) { p.SessionID = v }},
		{"user id", 255, func(p *SpanPart, v string) { p.UserID = v }},
		{"environment", 128, func(p *SpanPart, v string) { p.Environment = v }},
		{"experiment id", 128, func(p *SpanPart, v string) { p.ExperimentID = v }},
		{"dataset id", 128, func(p *SpanPart, v string) { p.DatasetID = v }},
		{"provider response id", 255, func(p *SpanPart, v string) { p.ProviderResponseID = v }},
		{"kind", 32, func(p *SpanPart, v string) { p.Kind = v }},
		{"status", 16, func(p *SpanPart, v string) { p.Status = v }},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			part := &SpanPart{TraceID: "t", SpanID: "s"}
			f.set(part, strings.Repeat("é", f.limit))
			require.NoError(t, part.Validate())
			f.set(part, strings.Repeat("é", f.limit+1))
			require.Error(t, part.Validate())
		})
	}
}

// TestIngestRefusesAnOverlongFieldWithoutFailingTheValidRequestOfItsCommit pins that a request
// with a field wider than its column is refused on its own and a valid request is still stored.
func TestIngestRefusesAnOverlongFieldWithoutFailingTheValidRequestOfItsCommit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	bad := &SpanPart{TraceID: "bad", SpanID: "s", Model: strings.Repeat("m", 256), StartTime: at(0)}
	good := &SpanPart{TraceID: "good", SpanID: "s", Model: strings.Repeat("m", 255), StartTime: at(0)}
	require.Error(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{bad}))
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{good}))
	badParts, err := env.store.ListTraceSpanParts(ctx, "p1", "bad", "s")
	require.NoError(t, err)
	assert.Empty(t, badParts)
	goodParts, err := env.store.ListTraceSpanParts(ctx, "p1", "good", "s")
	require.NoError(t, err)
	assert.Len(t, goodParts, 1)
}

// TestIngestDropsRequestsForADeletedProject pins the delete fence: a request that resolved its
// project before the row was deleted and reaches the committer afterwards writes nothing and is
// refused, not acknowledged, so a project delete that already waited for the queue leaves no late
// rows behind and the SDK does not believe its spans were stored.
func TestIngestDropsRequestsForADeletedProject(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.config.mu.Lock()
	delete(env.config.projects, "p1")
	env.config.mu.Unlock()
	err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "late", SpanID: "root", Name: "run", StartTime: at(0)}})
	require.ErrorIs(t, err, ErrProjectGone, "a dropped request is not acknowledged")
	spans, err := env.store.ListTraceSpans(ctx, "p1", "late")
	require.NoError(t, err)
	assert.Empty(t, spans, "nothing is written under a deleted project")

	// A failed lookup is not a delete: the request is kept and written.
	env.config.mu.Lock()
	env.config.projects["p1"] = env.project
	env.config.failGet = true
	env.config.mu.Unlock()
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t2", SpanID: "root", Name: "run", StartTime: at(0)}}))
	spans, err = env.store.ListTraceSpans(ctx, "p1", "t2")
	require.NoError(t, err)
	assert.Len(t, spans, 1)
}

// TestCommitAnswersEachRequestOfAMixedBatch pins that a batch holding a request of a deleted
// project and one of a live project refuses only the first: the live request is written and acknowledged.
func TestCommitAnswersEachRequestOfAMixedBatch(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	gone := &tables.TableTraceProject{ID: "gone", Name: "gone"}
	request := func(project *tables.TableTraceProject, traceID string) *commitRequest {
		part := &SpanPart{TraceID: traceID, SpanID: "root", Name: "run", StartTime: at(0)}
		stored, err := part.toStoredPart(project.ID, logstore.TraceSourceOTel, time.Now().UTC(), nil)
		require.NoError(t, err)
		return &commitRequest{
			parts: []*logstore.TraceSpanPart{stored}, spans: []*SpanPart{part},
			project: project, result: make(chan error, 1),
		}
	}
	live, dead := request(env.project, "live"), request(gone, "dead")
	env.service.commit([]*commitRequest{dead, live})
	assert.ErrorIs(t, <-dead.result, ErrProjectGone)
	assert.NoError(t, <-live.result)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "live")
	require.NoError(t, err)
	assert.Len(t, spans, 1)
}

// TestIngestFoldsPartsAcrossRequestsInAnyOrder pins the cross-request fold: a merge row committed
// before its base still ends up in the one whole span.
func TestIngestFoldsPartsAcrossRequestsInAnyOrder(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	merge := &SpanPart{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "done", EndTime: at(500), Metadata: map[string]any{"b": 2.0}}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{merge}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.True(t, spans[0].Partial, "the base has not arrived")

	base := &SpanPart{TraceID: "t1", SpanID: "s", Name: "tool", Kind: logstore.TraceSpanKindTool, StartTime: at(0), Input: "q", Output: "pending", Metadata: map[string]any{"a": 1.0}}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{base}))
	spans, err = env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.False(t, spans[0].Partial)
	assert.Equal(t, "tool", spans[0].Name)
	assert.Equal(t, "done", spans[0].Output, "the merge row wins over the base that arrived after it")
	assert.Equal(t, map[string]any{"a": 1.0, "b": 2.0}, spans[0].MetadataParsed)
	assert.Equal(t, *at(0), spans[0].StartTime.UTC())
}

// gatedStore holds the first span-part write until release is closed and records how many parts
// each write carried, so a test can queue requests behind a commit in progress.
type gatedStore struct {
	logstore.LogStore
	release chan struct{}
	started chan struct{}
	once    sync.Once
	mu      sync.Mutex
	writes  []int
}

// BatchCreateTraceSpanParts records the write, and blocks the first one until release is closed.
func (g *gatedStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	g.mu.Lock()
	g.writes = append(g.writes, len(parts))
	g.mu.Unlock()
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	return g.LogStore.BatchCreateTraceSpanParts(ctx, parts)
}

// partWrites returns the part counts of the writes so far.
func (g *gatedStore) partWrites() []int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int(nil), g.writes...)
}

// TestIngestGroupsConcurrentRequestsIntoFewCommits pins the group commit: requests queued while a
// commit is in progress are written together by the next one, and every request is acknowledged
// and lands.
func TestIngestGroupsConcurrentRequestsIntoFewCommits(t *testing.T) {
	ctx := context.Background()
	var gate *gatedStore
	env := newTestEnvWithStore(t, Config{CommitWindow: 20 * time.Millisecond}, func(store logstore.LogStore) logstore.TraceStore {
		gate = &gatedStore{LogStore: store, release: make(chan struct{}), started: make(chan struct{})}
		return gate
	})
	const requests = 3
	errs := make(chan error, requests)
	ingest := func(i int) {
		errs <- env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
			{TraceID: "t1", SpanID: fmt.Sprintf("span-%d", i), Name: "work", StartTime: at(i)},
		})
	}
	// The release runs before the fixture's cleanup closes the service, so a failed assertion
	// cannot leave the commit worker blocked on the gate.
	var releaseGate sync.Once
	release := func() { releaseGate.Do(func() { close(gate.release) }) }
	t.Cleanup(release)
	go ingest(0)
	<-gate.started // the first commit is in progress and holds the worker
	go ingest(1)
	go ingest(2)
	require.Eventually(t, func() bool { return len(env.service.requests) == 2 }, 5*time.Second, time.Millisecond, "both requests queue behind the commit")
	release()
	for range requests {
		require.NoError(t, <-errs)
	}
	assert.Equal(t, []int{1, 2}, gate.partWrites(), "the two queued requests share one write")
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, spans, requests)
}

// flushingScoreStore runs a rollup flush just before the scores of a commit are written, as the
// background worker can between the commit's writes.
type flushingScoreStore struct {
	logstore.LogStore
	flush func() error
}

// UpsertTraceScores flushes the rollups, then stores the scores. A failed flush is returned, so
// the commit reports it to its caller instead of ending the commit worker.
func (f flushingScoreStore) UpsertTraceScores(ctx context.Context, scores []*logstore.TraceScore) error {
	if err := f.flush(); err != nil {
		return err
	}
	return f.LogStore.UpsertTraceScores(ctx, scores)
}

// TestIngestRollupCountsScoresWrittenAfterAFlush pins that a rollup flush between the spans' write
// and the scores' write does not leave the trace's rollup without the scores: the trace is queued
// again once the scores are stored.
func TestIngestRollupCountsScoresWrittenAfterAFlush(t *testing.T) {
	ctx := context.Background()
	var env *testEnv
	// The flush reads the service through env, which is set before any ingest runs.
	env = newTestEnvWithStore(t, Config{}, func(store logstore.LogStore) logstore.TraceStore {
		return flushingScoreStore{LogStore: store, flush: func() error { return env.service.FlushRollups(ctx) }}
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "work", StartTime: at(0), Scores: map[string]float64{"accuracy": 1}},
	}))

	require.NoError(t, env.service.FlushRollups(ctx))
	stored, err := env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 1.0, stored.ScoresParsed["accuracy"], "the rollup holds the score the commit stored after the flush")
}

// TestIngestRefusesAScoreNameWiderThanItsColumn pins that a score name over the column width is
// refused when the request is received, so it cannot fail the commit it would share with other
// requests, and a name at the width is stored.
func TestIngestRefusesAScoreNameWiderThanItsColumn(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{CommitWindow: 20 * time.Millisecond})
	exact, wide := strings.Repeat("n", 255), strings.Repeat("n", 256)
	results := make(chan error, 2)
	go func() {
		results <- env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
			{TraceID: "t1", SpanID: "wide", Name: "work", StartTime: at(0), Scores: map[string]float64{wide: 1}},
		})
	}()
	go func() {
		results <- env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
			{TraceID: "t2", SpanID: "exact", Name: "work", StartTime: at(0), Scores: map[string]float64{exact: 1}},
		})
	}()
	var failed, stored int
	for range 2 {
		if err := <-results; err != nil {
			failed++
			assert.Contains(t, err.Error(), "score name")
		} else {
			stored++
		}
	}
	assert.Equal(t, 1, failed, "the 256-character name is refused")
	assert.Equal(t, 1, stored, "the 255-character name is accepted and its request is not failed by the other")
	scores, err := env.store.ListTraceScores(ctx, "p1", "t2")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, exact, scores[0].Name)
}

// TestIngestRunsPartHooksAndAppliesTheContentSwitch pins the two content controls of ingest. A part
// hook (enterprise masking registers one) rewrites a part before anything is stored, the kept part
// included. A principal with content off stores no input or output; the hooks still run on what is
// kept, after the content is cleared.
func TestIngestRunsPartHooksAndAppliesTheContentSwitch(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	var seen []string
	env.service.AddPartHook(func(_ context.Context, project *tables.TableTraceProject, part *SpanPart) {
		seen = append(seen, project.ID+"/"+part.SpanID)
		if text, ok := part.Output.(string); ok {
			part.Output = strings.ReplaceAll(text, "a@b.co", "[email]")
		}
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "x", StartTime: at(0), Output: "sent to a@b.co"},
	}))
	assert.Equal(t, []string{"p1/s"}, seen)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, "sent to [email]", spans[0].Output)
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	assert.NotContains(t, parts[0].Payload, "a@b.co", "the kept part is rewritten too")

	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t2", SpanID: "s", Name: "x", StartTime: at(0), Input: "secret", Output: "secret", PromptTokens: 3},
	}))
	assert.Len(t, seen, 2, "hooks run on a request whose content is not stored, after it is cleared")
	spans, err = env.store.ListTraceSpans(ctx, "p1", "t2")
	require.NoError(t, err)
	assert.Empty(t, spans[0].Input)
	assert.Empty(t, spans[0].Output)
	assert.True(t, spans[0].ContentHidden)
	assert.Equal(t, 3, spans[0].PromptTokens, "usage is kept when content is not")
	parts, err = env.store.ListTraceSpanParts(ctx, "p1", "t2", "s")
	require.NoError(t, err)
	assert.NotContains(t, parts[0].Payload, "secret")
}

// TestPartHookCannotRestoreContentOnARequestThatHidesIt pins that a part hook which writes content
// into a field after it was cleared does not reach the stored part or the folded span.
func TestPartHookCannotRestoreContentOnARequestThatHidesIt(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.service.AddPartHook(func(_ context.Context, _ *tables.TableTraceProject, part *SpanPart) {
		if _, ok := part.Metadata["copy"]; ok {
			part.Input, part.Output, part.Expected = "leaked", "leaked", "leaked"
		}
	})
	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "x", StartTime: at(0), Metadata: map[string]any{"copy": true}},
	}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Empty(t, spans[0].Input)
	assert.Empty(t, spans[0].Output)
	assert.Empty(t, spans[0].Expected)
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.NotContains(t, parts[0].Payload, "leaked", "the kept part holds no content the hook wrote")
}

// TestProjectsResolveByNameAndScopedPrincipals pins project resolution: a request that names no
// project goes to the default one, a name is created on first use, and a scoped principal (an
// enterprise API key) writes only to its own projects.
func TestProjectsResolveByNameAndScopedPrincipals(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	admin := AdminPrincipal()

	project, err := env.service.ResolveProject(ctx, admin, "")
	require.NoError(t, err)
	assert.Equal(t, "p1", project.ID, "no project named means the default project")
	byName, err := env.service.ResolveProject(ctx, admin, "agent")
	require.NoError(t, err)
	assert.Equal(t, "p1", byName.ID)
	created, err := env.service.ResolveProject(ctx, admin, "brand-new")
	require.NoError(t, err)
	assert.Equal(t, "brand-new", created.Name, "a project an SDK names is created on first use")
	again, err := env.service.ResolveProject(ctx, admin, "brand-new")
	require.NoError(t, err)
	assert.Equal(t, created.ID, again.ID)

	fresh := newTestEnv(t, Config{DefaultProjectName: DefaultProjectName})
	defaulted, err := fresh.service.ResolveProject(ctx, admin, "")
	require.NoError(t, err)
	assert.Equal(t, DefaultProjectName, defaulted.Name, "the default project is created on first use")

	scoped := &Principal{ProjectIDs: []string{"p1"}, LogContent: true}
	_, err = env.service.ResolveProject(ctx, scoped, "brand-new")
	assert.ErrorIs(t, err, ErrForbidden, "a scoped principal cannot write to another project")
	_, err = env.service.ResolveProject(ctx, scoped, "never-made")
	assert.ErrorIs(t, err, ErrForbidden, "a scoped principal cannot create projects")
	assert.ErrorIs(t, env.service.Ingest(ctx, scoped, created, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t", SpanID: "s"}}), ErrForbidden)
	own, err := env.service.ResolveProject(ctx, scoped, "")
	require.NoError(t, err)
	assert.Equal(t, "p1", own.ID, "a principal scoped to one project defaults to it")

	// A scoped principal could never use a project it creates, so it is refused before any write.
	scopedCreator := &Principal{ProjectIDs: []string{"p1"}, LogContent: true, CanCreateProjects: true}
	_, err = env.service.ResolveProject(ctx, scopedCreator, "orphan")
	assert.ErrorIs(t, err, ErrForbidden)
	_, err = env.config.GetTraceProjectByName(ctx, "orphan")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "a refused creation leaves no project behind")
}

// The hook on the context hears of a project the moment its row is committed.
func TestResolveProjectReportsACreatedProject(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	var created []string
	hooked := WithProjectCreatedHook(ctx, func(project *tables.TableTraceProject) { created = append(created, project.Name) })
	_, err := env.service.ResolveProject(hooked, AdminPrincipal(), "brand-new")
	require.NoError(t, err)
	assert.Equal(t, []string{"brand-new"}, created)
	_, err = env.service.ResolveProject(hooked, AdminPrincipal(), "brand-new")
	require.NoError(t, err)
	assert.Equal(t, []string{"brand-new"}, created, "an existing project is not reported again")
}

// gatedConfig holds a project read until the test releases it.
type gatedConfig struct {
	*fakeConfig
	entered chan struct{}
	release chan struct{}
}

func (g *gatedConfig) GetTraceProject(ctx context.Context, id string) (*tables.TableTraceProject, error) {
	g.entered <- struct{}{}
	<-g.release
	return g.fakeConfig.GetTraceProject(ctx, id)
}

// TestProjectReadBeforeAnInvalidationIsNotCached pins the project cache against an edit: a read that
// started before InvalidateProjects must not publish its older copy after it.
func TestProjectReadBeforeAnInvalidationIsNotCached(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	gated := &gatedConfig{fakeConfig: env.config, entered: make(chan struct{}), release: make(chan struct{})}
	service := NewService(env.store, gated, Config{DefaultProjectName: env.project.Name}, testLogger{})
	defer service.Close()

	for name, load := range map[string]func() error{
		"by id": func() error { _, err := service.cachedProject(ctx, "p1"); return err },
		"resolve": func() error {
			_, err := service.ResolveProject(ctx, AdminPrincipal(), "p1")
			return err
		},
	} {
		service.InvalidateProjects()
		done := make(chan error, 1)
		go func() { done <- load() }()
		<-gated.entered
		service.InvalidateProjects()
		gated.release <- struct{}{}
		require.NoError(t, <-done, name)
		_, cached := service.projects.Get("p1")
		assert.False(t, cached, "%s: a copy read before the invalidation stays out of the cache", name)
	}
}

// TestIngestRefusesAnInvalidSpanBeforeCountingItsRate pins that a span with an ID over its column
// width is refused as invalid, an error no retry fixes, and spends none of the span cap.
func TestIngestRefusesAnInvalidSpanBeforeCountingItsRate(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{MaxSpansPerSecond: 1})
	env.service.now = newFakeClock().Now // every request counts in one second
	for name, part := range map[string]*SpanPart{
		"trace id":  {TraceID: strings.Repeat("t", 129), SpanID: "a", StartTime: at(0)},
		"span id":   {TraceID: "t1", SpanID: strings.Repeat("s", 129), StartTime: at(0)},
		"parent id": {TraceID: "t1", SpanID: "a", ParentSpanIDs: []string{strings.Repeat("p", 129)}, StartTime: at(0)},
	} {
		err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{part})
		assert.ErrorIs(t, err, ErrInvalidSpan, name)
		assert.NotErrorIs(t, err, ErrRateLimited, name)
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "ok", StartTime: at(0)}}),
		"the refused requests did not use the cap")
}

// scoreRecorder records each batch of scores handed to the store.
type scoreRecorder struct {
	logstore.LogStore
	batches [][]*logstore.TraceScore
}

func (r *scoreRecorder) UpsertTraceScores(ctx context.Context, scores []*logstore.TraceScore) error {
	r.batches = append(r.batches, scores)
	return r.LogStore.UpsertTraceScores(ctx, scores)
}

// TestAddScoresWritesOneRowPerID pins that a batch naming one score id twice reaches the store once,
// with the later copy: PostgreSQL refuses a multi-row upsert that touches the same row twice. Scores
// sent without ids are never collapsed: each gets its own id.
func TestAddScoresWritesOneRowPerID(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	recorder := &scoreRecorder{LogStore: env.store}
	service := NewService(recorder, env.config, Config{DefaultProjectName: env.project.Name}, testLogger{})
	defer service.Close()

	require.NoError(t, service.AddScores(ctx, env.key, env.project, []*logstore.TraceScore{
		{ID: "dup", TraceID: "t1", Name: "quality", Value: new(1.0), Source: logstore.TraceAuthorSDK},
		{ID: "other", TraceID: "t1", Name: "quality", Value: new(5.0), Source: logstore.TraceAuthorSDK},
		{ID: "dup", TraceID: "t1", Name: "quality", Value: new(2.0), Source: logstore.TraceAuthorSDK},
		{TraceID: "t2", Name: "derived", Value: new(3.0), Source: logstore.TraceAuthorSDK},
		{TraceID: "t2", Name: "derived", Value: new(4.0), Source: logstore.TraceAuthorSDK},
	}))
	require.Len(t, recorder.batches, 1)
	values := map[string]float64{}
	for _, score := range recorder.batches[0] {
		_, seen := values[score.ID]
		require.False(t, seen, "score %s is written twice in one batch", score.ID)
		values[score.ID] = *score.Value
	}
	assert.Len(t, values, 4, "the two id-less scores are both kept")
	assert.Equal(t, 2.0, values["dup"], "the later copy wins")
	assert.Equal(t, 5.0, values["other"])
	var idless []float64
	for id, value := range values {
		if id != "dup" && id != "other" {
			idless = append(idless, value)
		}
	}
	assert.ElementsMatch(t, []float64{3.0, 4.0}, idless)
}

// TestRetentionAndRateLimit pins per-project retention and the span rate cap.
func TestRetentionAndRateLimit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{MaxSpansPerSecond: 2, Live: retentionLive(t, 90)})
	env.service.now = newFakeClock().Now // both requests count in one second
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}, {TraceID: "t1", SpanID: "b", StartTime: at(0)}}))
	assert.ErrorIs(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "c", StartTime: at(0)}}), ErrRateLimited)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 2)
	require.NotNil(t, spans[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 90), *spans[0].ExpiresAt, time.Minute, "a project with no retention of its own takes the global one")

	short := newTestEnv(t, Config{Live: retentionLive(t, 90)})
	short.project.RetentionDays = new(7)
	require.NoError(t, short.service.Ingest(ctx, short.key, short.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}}))
	spans, err = short.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 7), *spans[0].ExpiresAt, time.Minute)

	require.NoError(t, short.service.AddScores(ctx, short.key, short.project, []*logstore.TraceScore{{TraceID: "never-sent", Name: "quality", Value: new(1.0)}}))
	scores, err := short.store.ListTraceScores(ctx, "p1", "never-sent")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	require.NotNil(t, scores[0].ExpiresAt, "a score expires with its project even when its trace never arrives")
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 7), *scores[0].ExpiresAt, time.Minute)

	oneDay := newTestEnv(t, Config{Live: retentionLive(t, 90)})
	oneDay.project.RetentionDays = new(1)
	require.NoError(t, oneDay.service.Ingest(ctx, oneDay.key, oneDay.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}}))
	parts, err := oneDay.store.ListTraceSpanParts(ctx, "p1", "t1", "a")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.NotNil(t, parts[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 1), *parts[0].ExpiresAt, time.Minute, "a part does not outlive its project's retention")
}

// fakeClock is a clock a test moves by hand; it counts its reads so a test can see when one happens.
type fakeClock struct {
	mu    sync.Mutex
	at    time.Time
	reads int
}

// newFakeClock returns a clock stopped at the start of a second.
func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)}
}

// Now returns the clock's time and counts the read.
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return c.at
}

// Advance moves the clock forward by d.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// Reads returns how many times the clock was read.
func (c *fakeClock) Reads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// TestRateWindowIsReadUnderItsLock pins the per-second counter: a request that waited on the lock
// counts in the second it ran in, not the one it was admitted in.
func TestRateWindowIsReadUnderItsLock(t *testing.T) {
	env := newTestEnv(t, Config{MaxSpansPerSecond: 10})
	service := env.service
	clock := newFakeClock()
	service.now = clock.Now

	// Hold the lock across a second boundary, as a request paused before it would.
	service.rateMu.Lock()
	reads := clock.Reads()
	done := make(chan error, 1)
	go func() { done <- service.allowRate(1) }()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, reads, clock.Reads(), "the clock is not read while another request holds the lock")
	clock.Advance(time.Second)
	service.rateMu.Unlock()
	require.NoError(t, <-done)
	service.rateMu.Lock()
	second := service.rate.second
	service.rateMu.Unlock()
	assert.Equal(t, clock.at.Unix(), second, "the window carries the second the request ran in")
}

// TestRateWindowAdmitsAgainInTheNextSecond pins that the cap refuses spans for the rest of the
// second and admits them once the next second starts.
func TestRateWindowAdmitsAgainInTheNextSecond(t *testing.T) {
	env := newTestEnv(t, Config{MaxSpansPerSecond: 3})
	clock := newFakeClock()
	env.service.now = clock.Now
	require.NoError(t, env.service.allowRate(2))
	require.NoError(t, env.service.allowRate(1))
	assert.ErrorIs(t, env.service.allowRate(1), ErrRateLimited, "the window is full")
	clock.Advance(time.Second)
	assert.NoError(t, env.service.allowRate(1), "a new second starts a new window")
}

// TestInvalidScoreBatchDoesNotSpendTheSpanCap pins that a score-bearing batch with a span that can
// never be stored is refused before it is charged, so the same second still admits a valid batch.
func TestInvalidScoreBatchDoesNotSpendTheSpanCap(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{MaxSpansPerSecond: 2})
	env.service.now = newFakeClock().Now
	score := func(id string) []*logstore.TraceScore {
		return []*logstore.TraceScore{{ID: id, TraceID: "t1", Name: "quality", Value: new(1.0), Source: logstore.TraceAuthorSDK}}
	}
	invalid := []*SpanPart{{TraceID: "t1", SpanID: "s1", Name: "work", StartTime: at(0)}, {TraceID: "t1", Name: "no span id", StartTime: at(0)}}
	require.Error(t, invalid[1].Validate(), "the second span can never be stored")
	err := env.service.IngestWithScores(ctx, env.key, env.project, logstore.TraceSourceOTel, invalid, score("sc-1"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRateLimited)

	valid := []*SpanPart{{TraceID: "t1", SpanID: "s1", Name: "work", StartTime: at(0)}, {TraceID: "t1", SpanID: "s2", Name: "work", StartTime: at(0)}}
	assert.NoError(t, env.service.IngestWithScores(ctx, env.key, env.project, logstore.TraceSourceOTel, valid, score("sc-2")), "the refused batch spent nothing")
}

// TestHiddenContentDropsEventAndAttributeContent pins the content switch on OTel spans: the
// message events and the content attributes a span keeps unused are not stored either.
func TestHiddenContentDropsEventAndAttributeContent(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	quiet := *env.key
	quiet.LogContent = false
	part := MapOTelSpan(&OTelSpan{
		TraceID: "t1", SpanID: "s", Name: "chat", StartTime: *at(0),
		Attributes: map[string]any{
			"gen_ai.operation.name":                "chat",
			"llm.input_messages.0.message.role":    "user",
			"llm.input_messages.0.message.content": "secret question",
			"input.value":                          "secret raw",
		},
		Events: []OTelEvent{
			{Name: "gen_ai.user.message", Time: *at(1), Attributes: map[string]any{"content": "secret event"}},
			{Name: "exception", Time: *at(2), Attributes: map[string]any{"exception.message": "secret failure"}},
		},
	})
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{part}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	for _, stored := range []string{spans[0].Input, spans[0].Output, spans[0].Error, fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
		assert.NotContains(t, stored, "secret")
	}
	assert.Equal(t, logstore.TraceSpanStatusError, spans[0].Status, "the span still reports its error")
	events, _ := spans[0].AttributesParsed["events"].([]any)
	require.Len(t, events, 2, "the events themselves are kept")
	assert.Equal(t, "gen_ai.user.message", events[0].(map[string]any)["name"])
}

// TestHiddenContentKeepsTheErrorStatusOfAnErrorMessage pins that a part carrying an error message
// with no status of its own still reports an error once the message is removed.
func TestHiddenContentKeepsTheErrorStatusOfAnErrorMessage(t *testing.T) {
	part := &SpanPart{TraceID: "t1", SpanID: "s", Error: "secret failure"}
	part.hideContent()
	assert.Empty(t, part.Error)
	assert.Equal(t, logstore.TraceSpanStatusError, part.Status)

	ok := &SpanPart{TraceID: "t1", SpanID: "s", Status: logstore.TraceSpanStatusOK, Error: "secret failure"}
	ok.hideContent()
	assert.Empty(t, ok.Error)
	assert.Equal(t, logstore.TraceSpanStatusOK, ok.Status, "a status the part sent is kept")
}

// TestContentAttributesFollowTheContentSwitchAndMasks pins that every content attribute a span
// keeps unused is treated as content: a second key of the same field is dropped when content is
// not stored, and a part hook that masks with MaskContent reaches a kept fallback and event
// attributes when it is.
func TestContentAttributesFollowTheContentSwitchAndMasks(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	quiet := *env.key
	quiet.LogContent = false
	both := MapOTelSpan(&OTelSpan{TraceID: "t1", SpanID: "s", Name: "generation", StartTime: *at(0), Attributes: map[string]any{
		"langfuse.observation.input": "secret observation",
		"langfuse.trace.input":       "secret trace",
	}})
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{both}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
		assert.NotContains(t, stored, "secret", "the key the field did not take is content too")
	}

	env.service.AddPartHook(func(_ context.Context, _ *tables.TableTraceProject, part *SpanPart) {
		part.MaskContent(maskTestEmail)
	})
	fallback := MapOTelSpan(&OTelSpan{TraceID: "t2", SpanID: "s", Name: "chat", StartTime: *at(0),
		Attributes: map[string]any{
			"openinference.span.kind":              "LLM",
			"llm.input_messages.0.message.role":    "user",
			"llm.input_messages.0.message.content": "hi",
			"input.value":                          "mail a@b.co",
		},
		Events: []OTelEvent{
			{Name: "gen_ai.user.message", Time: *at(1), Attributes: map[string]any{"content": "from a@b.co"}},
			{Name: "exception", Time: *at(2), Attributes: map[string]any{"exception.message": "failed for a@b.co"}},
		},
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{fallback}))
	spans, err = env.store.ListTraceSpans(ctx, "p1", "t2")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "mail [email]", spans[0].AttributesParsed["input.value"], "the kept fallback is masked")
	assert.Equal(t, "failed for [email]", spans[0].Error, "the error message is masked")
	parts, err = env.store.ListTraceSpanParts(ctx, "p1", "t2", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
		assert.NotContains(t, stored, "a@b.co")
	}
}

// TestHiddenContentStaysClassifiedWhenAPartHookRestoresAnAttribute pins that a content attribute a
// part hook writes back is removed again before storage on a request that hides content, kept on
// one that stores it, and that ordinary attributes survive both.
func TestHiddenContentStaysClassifiedWhenAPartHookRestoresAnAttribute(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.service.AddPartHook(func(_ context.Context, _ *tables.TableTraceProject, part *SpanPart) {
		part.Attributes["langfuse.trace.input"] = "restored secret"
		part.Attributes["tag"] = "kept"
	})
	build := func(traceID string) *SpanPart {
		return MapOTelSpan(&OTelSpan{TraceID: traceID, SpanID: "s", Name: "generation", StartTime: *at(0), Attributes: map[string]any{
			"langfuse.observation.input": "secret observation",
			"langfuse.trace.input":       "secret trace",
		}})
	}
	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{build("hidden")}))
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{build("visible")}))

	for traceID, wantContent := range map[string]bool{"hidden": false, "visible": true} {
		spans, err := env.store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		parts, err := env.store.ListTraceSpanParts(ctx, "p1", traceID, "s")
		require.NoError(t, err)
		require.Len(t, parts, 1)
		assert.Equal(t, "kept", spans[0].AttributesParsed["tag"], "%s: ordinary metadata survives", traceID)
		for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
			if wantContent {
				assert.Contains(t, stored, "restored secret", traceID)
			} else {
				assert.NotContains(t, stored, "secret", "%s: a restored content attribute is removed again", traceID)
			}
		}
	}
}

// TestEventContentFollowsTheContentSwitchUnderAnyKey pins that the content controls reach the
// span events also when a span attribute named events moves them to otel.events (hidden content,
// and a masking part hook calling MaskContent), and leave that attribute as the span sent it.
func TestEventContentFollowsTheContentSwitchUnderAnyKey(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	clash := func(traceID string) *SpanPart {
		return MapOTelSpan(&OTelSpan{TraceID: traceID, SpanID: "s", Name: "chat", StartTime: *at(0),
			Attributes: map[string]any{"events": "tag"},
			Events:     []OTelEvent{{Name: "gen_ai.user.message", Time: *at(1), Attributes: map[string]any{"content": "secret from a@b.co"}}},
		})
	}
	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{clash("t1")}))

	env.service.AddPartHook(func(_ context.Context, _ *tables.TableTraceProject, part *SpanPart) {
		part.MaskContent(maskTestEmail)
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{clash("t2")}))

	for traceID, hidden := range map[string]string{"t1": "secret", "t2": "a@b.co"} {
		spans, err := env.store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		parts, err := env.store.ListTraceSpanParts(ctx, "p1", traceID, "s")
		require.NoError(t, err)
		require.Len(t, parts, 1)
		for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
			assert.NotContains(t, stored, hidden, "trace %s", traceID)
		}
		assert.Equal(t, "tag", spans[0].AttributesParsed["events"], "trace %s keeps the span's own attribute", traceID)
		events, _ := spans[0].AttributesParsed["otel.events"].([]any)
		require.Len(t, events, 1, "trace %s keeps the event", traceID)
		assert.Equal(t, "gen_ai.user.message", events[0].(map[string]any)["name"])
	}
}

// TestLinkAttributesFollowTheContentSwitchAndMasks pins that a content key in a span link's
// attributes is hidden and masked like the same key on the span, under any key the links are stored
// under, while a link's other attributes stay as sent.
func TestLinkAttributesFollowTheContentSwitchAndMasks(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	linked := func(traceID string) *SpanPart {
		return MapOTelSpan(&OTelSpan{TraceID: traceID, SpanID: "s", Name: "chat", StartTime: *at(0),
			Attributes: map[string]any{"links": "tag"},
			Links: []OTelLink{{TraceID: "other", SpanID: "o", Attributes: map[string]any{
				"gen_ai.input.messages": "secret from a@b.co", "retry.count": "3",
				// Content families count on a link whether or not the span itself has the family.
				"llm.input_messages.0.message.content": "secret from a@b.co", "gen_ai.completion.0.content": "secret from a@b.co",
				"gen_ai.system_instructions": "secret from a@b.co", "input.value": "secret from a@b.co",
			}}},
		})
	}
	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{linked("t1")}))
	env.service.AddPartHook(func(_ context.Context, _ *tables.TableTraceProject, part *SpanPart) {
		part.MaskContent(maskTestEmail)
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{linked("t2")}))

	for traceID, hidden := range map[string]string{"t1": "secret", "t2": "a@b.co"} {
		spans, err := env.store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		parts, err := env.store.ListTraceSpanParts(ctx, "p1", traceID, "s")
		require.NoError(t, err)
		require.Len(t, parts, 1)
		for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
			assert.NotContains(t, stored, hidden, "trace %s", traceID)
		}
		assert.Equal(t, "tag", spans[0].AttributesParsed["links"], "trace %s keeps the span's own attribute", traceID)
		links, _ := spans[0].AttributesParsed["otel.links"].([]any)
		require.Len(t, links, 1, "trace %s keeps the link", traceID)
		attributes, _ := links[0].(map[string]any)["attributes"].(map[string]any)
		assert.Equal(t, "3", attributes["retry.count"], "trace %s keeps the link's metadata", traceID)
	}
}

// maskTestEmail replaces the address a@b.co in every string of a value, as a masking part hook would.
func maskTestEmail(value any) any {
	switch typed := value.(type) {
	case string:
		return strings.ReplaceAll(typed, "a@b.co", "[email]")
	case map[string]any:
		masked := make(map[string]any, len(typed))
		for key, item := range typed {
			masked[key] = maskTestEmail(item)
		}
		return masked
	case []any:
		masked := make([]any, len(typed))
		for i, item := range typed {
			masked[i] = maskTestEmail(item)
		}
		return masked
	}
	return value
}

// TestIngestKeepsRequestOrderForOneSpan pins that updates to one span sent in one request are
// folded in the order the request lists them.
func TestIngestKeepsRequestOrderForOneSpan(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	var batch []*SpanPart
	for i := range 8 {
		spanID := fmt.Sprintf("s%d", i)
		batch = append(batch, &SpanPart{TraceID: "t1", SpanID: spanID, Name: "tool", StartTime: at(0), Output: "pending"})
		batch = append(batch,
			&SpanPart{TraceID: "t1", SpanID: spanID, IsMerge: true, Output: fmt.Sprintf("early-%d", i)},
			&SpanPart{TraceID: "t1", SpanID: spanID, IsMerge: true, Output: fmt.Sprintf("done-%d", i)})
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, batch))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 8)
	for _, span := range spans {
		assert.Equal(t, "done-"+strings.TrimPrefix(span.SpanID, "s"), span.Output, "span %s takes the last update of the request", span.SpanID)
	}
}

// TestRetriedMergeDoesNotUndoANewerOne pins that a retried merge, already stored, is not laid again
// over a span a newer merge updated, when the span has no base part.
func TestRetriedMergeDoesNotUndoANewerOne(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	early := func() *SpanPart { return &SpanPart{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "early"} }
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{early()}))
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "done"}}))
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{early()}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "done", spans[0].Output, "the retry is a no-op")
}

// TestNewSpanTakesTheRequestProjectsRetention pins that a new span's expiry comes from the project
// the request was resolved against, so a failing project lookup cannot change it.
func TestNewSpanTakesTheRequestProjectsRetention(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{Live: retentionLive(t, 90)})
	env.project.RetentionDays = new(7)
	env.config.failGet = true
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	require.NotNil(t, spans[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 7), *spans[0].ExpiresAt, time.Minute, "the project's own retention, not the global one")
}

// retentionChangingStore runs change right before the first parts are stored, so a test can change
// retention between a request's admission and its fold.
type retentionChangingStore struct {
	logstore.LogStore
	once   sync.Once
	change func() error
}

// BatchCreateTraceSpanParts runs on the commit worker, so a failed change is returned to the caller
// of Ingest, where the test asserts it, and never fails the test from the worker.
func (s *retentionChangingStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	var changeErr error
	s.once.Do(func() { changeErr = s.change() })
	if changeErr != nil {
		return 0, changeErr
	}
	return s.LogStore.BatchCreateTraceSpanParts(ctx, parts)
}

// TestNewSpanExpiresWhenItsPartsDo pins that a new span takes the expiry computed at admission, the
// one that caps its parts, so a retention change between admission and fold cannot leave a raw part
// alive past its span.
func TestNewSpanExpiresWhenItsPartsDo(t *testing.T) {
	ctx := context.Background()
	inner, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	// The request is admitted with a one-day retention, raised to thirty days before its fold. The
	// copy is held by the request alone, so only the fold could read the raised value.
	admitted := &tables.TableTraceProject{ID: "p1", Name: "agent", RetentionDays: new(1)}
	store := &retentionChangingStore{LogStore: inner, change: func() error {
		admitted.RetentionDays = new(30)
		return nil
	}}
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	service := NewService(store, config, Config{}, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = inner.Close(ctx)
	})
	require.NoError(t, service.Ingest(ctx, AdminPrincipal(), admitted, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}}))
	require.Equal(t, 30, *admitted.RetentionDays, "retention changed before the fold")
	spans, err := inner.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	parts, err := inner.ListTraceSpanParts(ctx, "p1", "t1", "a")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.NotNil(t, spans[0].ExpiresAt)
	require.NotNil(t, parts[0].ExpiresAt)
	assert.True(t, spans[0].ExpiresAt.Equal(*parts[0].ExpiresAt), "span %s, part %s", spans[0].ExpiresAt, parts[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 1), *spans[0].ExpiresAt, time.Minute, "the span keeps the retention read at admission")
	assert.WithinDuration(t, time.Now().UTC().AddDate(0, 0, 1), *parts[0].ExpiresAt, time.Minute, "the part keeps the retention read at admission")
}

// TestIngestAfterCloseNeverHangs pins shutdown: a request that arrives after Close is refused, never
// queued where no worker reads it.
func TestIngestAfterCloseNeverHangs(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.service.Close()
	for i := range 50 {
		done := make(chan error, 1)
		go func() {
			done <- env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: fmt.Sprintf("late-%d", i), StartTime: at(0)}})
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrClosed)
		case <-time.After(2 * time.Second):
			t.Fatalf("request %d after Close never returned", i)
		}
	}
}

// TestOversizedBatchIsRefusedUnderTheCap pins that a batch larger than the per-second cap is refused
// even when nothing else was sent that second.
func TestOversizedBatchIsRefusedUnderTheCap(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{MaxSpansPerSecond: 2})
	err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "a", StartTime: at(0)}, {TraceID: "t1", SpanID: "b", StartTime: at(0)}, {TraceID: "t1", SpanID: "c", StartTime: at(0)},
	})
	assert.ErrorIs(t, err, ErrBatchOverRateLimit)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Empty(t, spans)
}

// TestCreatedProjectIsReadBackBeforeItIsUsed pins that a project the service just created is read
// back from the store and cached, and that a read-back that keeps failing reports the project as
// saved but not loaded, leaving the cache as it was.
func TestCreatedProjectIsReadBackBeforeItIsUsed(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	maker := AdminPrincipal()

	env.config.failAfterCreate = true
	_, err := env.service.ResolveProject(ctx, maker, "lagging")
	require.ErrorIs(t, err, ErrProjectNotLoaded)
	_, cached := env.service.projects.Get("lagging")
	assert.False(t, cached, "a project that could not be read back is not cached")

	env.config.failAfterCreate = false
	project, err := env.service.ResolveProject(ctx, maker, "second")
	require.NoError(t, err)
	byID, ok := env.service.projects.Get(project.ID)
	require.True(t, ok, "the read-back project is cached under its id")
	assert.Equal(t, project.ID, byID.ID)
	byName, ok := env.service.projects.Get("second")
	require.True(t, ok, "and under its name")
	assert.Equal(t, project.ID, byName.ID)
}

// TestIngestKeepsRepeatedValuesOfOneRequestInOrder pins the order of updates inside one request: a
// merge that restates an earlier value after another update still wins, and a retry of the request
// stores nothing twice.
func TestIngestKeepsRepeatedValuesOfOneRequestInOrder(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	request := func() []*SpanPart {
		return []*SpanPart{
			{TraceID: "t1", SpanID: "s", Name: "tool", StartTime: at(0), Output: "base"},
			{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "A"},
			{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "B"},
			{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "A"},
		}
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, request()))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "A", spans[0].Output, "the last update of the request wins")

	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, request()))
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	assert.Len(t, parts, 4, "a retried request reuses the rows it stored")
}

// racingPartsStore stores a part of another writer right after the first read of a span's parts, as a
// second server sharing the log store would between this one's read and its write.
type racingPartsStore struct {
	logstore.LogStore
	once   sync.Once
	inject func() error
}

// ListTraceSpanPartHeadersForSpans runs on the commit worker, so a failed injection is returned to the
// caller of Ingest, where the test asserts it, and never fails the test from the worker.
func (s *racingPartsStore) ListTraceSpanPartHeadersForSpans(ctx context.Context, projectID, traceID string, spanIDs []string) ([]*logstore.TraceSpanPart, error) {
	parts, err := s.LogStore.ListTraceSpanPartHeadersForSpans(ctx, projectID, traceID, spanIDs)
	if err != nil {
		return nil, err
	}
	var injectErr error
	s.once.Do(func() { injectErr = s.inject() })
	return parts, injectErr
}

// TestIngestRefoldsWhenAnotherWriterStoredPartsMeanWhile pins the cross-server fold: a fold that read
// the parts before another writer stored one is not left as the span's final state.
func TestIngestRefoldsWhenAnotherWriterStoredPartsMeanWhile(t *testing.T) {
	ctx := context.Background()
	inner, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	store := &racingPartsStore{LogStore: inner}
	store.inject = func() error {
		other := &SpanPart{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "from the other server"}
		stored, err := other.toStoredPart("p1", logstore.TraceSourceBraintrust, time.Now().UTC().Add(time.Second), nil)
		if err != nil {
			return err
		}
		_, err = inner.BatchCreateTraceSpanParts(ctx, []*logstore.TraceSpanPart{stored})
		return err
	}
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	service := NewService(store, config, Config{}, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = inner.Close(ctx)
	})
	principal := AdminPrincipal()
	require.NoError(t, service.Ingest(ctx, principal, project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "tool", StartTime: at(0), Output: "mine"},
	}))
	spans, err := inner.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "from the other server", spans[0].Output, "the span holds the part stored while this server folded")
}

// TestSpanHookEditsDoNotReachHeldPartsOnRefold pins that a hook edits its own copy of the parsed
// maps. A refold after another writer's merge folds the held part again, and it must not carry the
// first pass's edit into the second.
func TestSpanHookEditsDoNotReachHeldPartsOnRefold(t *testing.T) {
	ctx := context.Background()
	inner, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	store := &racingPartsStore{LogStore: inner}
	store.inject = func() error {
		other := &SpanPart{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "other"}
		stored, err := other.toStoredPart("p1", logstore.TraceSourceBraintrust, time.Now().UTC().Add(time.Second), nil)
		if err != nil {
			return err
		}
		_, err = inner.BatchCreateTraceSpanParts(ctx, []*logstore.TraceSpanPart{stored})
		return err
	}
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	service := NewService(store, config, Config{}, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = inner.Close(ctx)
	})
	service.AddSpanHook(func(_ context.Context, span *logstore.TraceSpan) {
		span.MetadataParsed["x"] = span.MetadataParsed["x"].(string) + "!"
		span.AttributesParsed["a"] = span.AttributesParsed["a"].(string) + "!"
		span.TagsParsed[0] += "!"
		if span.EndTime != nil {
			*span.EndTime = span.EndTime.Add(time.Second)
		}
		if span.Cost != nil {
			*span.Cost += 1
		}
		if span.TimeToFirstTokenMs != nil {
			*span.TimeToFirstTokenMs += 1
		}
	})
	require.NoError(t, service.Ingest(ctx, AdminPrincipal(), project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "tool", StartTime: at(0), EndTime: at(10), Cost: new(2.0), TimeToFirstToken: new(5.0), Metadata: map[string]any{"x": "v"}, Attributes: map[string]any{"a": "v"}, Tags: []string{"t"}},
	}))
	spans, err := inner.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "other", spans[0].Output, "the refold ran")
	assert.Equal(t, "v!", spans[0].MetadataParsed["x"])
	assert.Equal(t, "v!", spans[0].AttributesParsed["a"])
	assert.Equal(t, []string{"t!"}, spans[0].TagsParsed)
	require.NotNil(t, spans[0].EndTime)
	assert.True(t, spans[0].EndTime.Equal(at(10).Add(time.Second)), "the hook moved the end time once, not once per pass: %v", spans[0].EndTime)
	require.NotNil(t, spans[0].Cost)
	assert.InDelta(t, 3.0, *spans[0].Cost, 1e-9)
	require.NotNil(t, spans[0].TimeToFirstTokenMs)
	assert.InDelta(t, 6.0, *spans[0].TimeToFirstTokenMs, 1e-9)
}

// discardScoreStore accepts score writes and dirty marks without storing them, so a benchmark
// measures the service's own work on a score request and not the database.
type discardScoreStore struct {
	logstore.LogStore
}

// UpsertTraceScores drops the scores.
func (discardScoreStore) UpsertTraceScores(context.Context, []*logstore.TraceScore) error { return nil }

// MarkTracesDirty drops the marks.
func (discardScoreStore) MarkTracesDirty(context.Context, []logstore.TraceKey) error { return nil }

// BenchmarkAddScores measures what the service does for one score request of eight scores, two of
// which repeat an id: the permission check, the expiry, the per-batch dedupe and the trace keys.
// The store discards the writes. Run with -benchmem.
func BenchmarkAddScores(b *testing.B) {
	ctx := context.Background()
	env := newTestEnvWithStore(b, Config{}, func(store logstore.LogStore) logstore.TraceStore { return discardScoreStore{LogStore: store} })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scores := make([]*logstore.TraceScore, 8)
		for j := range scores {
			scores[j] = &logstore.TraceScore{ID: fmt.Sprintf("b%d-%d", i, j%6), TraceID: fmt.Sprintf("t%d", i), Name: "quality", Value: new(float64(j)), Source: logstore.TraceAuthorSDK}
		}
		if err := env.service.AddScores(ctx, env.key, env.project, scores); err != nil {
			b.Fatal(err)
		}
	}
}

// A span that a content-off request and a content-on request update in the same commit is
// hidden whichever of the two comes last.
func TestWriteKeepsTheHiddenFlagOfEveryRequestInTheBatch(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	request := func(hidden bool, span *SpanPart, received time.Time) *commitRequest {
		stored, err := span.toStoredPart("p1", logstore.TraceSourceOTel, received, nil)
		require.NoError(t, err)
		span.ReceivedAt, span.ID = received, stored.ID
		return &commitRequest{project: env.project, hidden: hidden, parts: []*logstore.TraceSpanPart{stored}, spans: []*SpanPart{span}, result: make(chan error, 1)}
	}
	for i, hiddenFirst := range []bool{true, false} {
		traceID := fmt.Sprintf("t%d", i)
		first := request(hiddenFirst, &SpanPart{TraceID: traceID, SpanID: "s", Name: "x", StartTime: at(0), Input: "a"}, *at(1))
		second := request(!hiddenFirst, &SpanPart{TraceID: traceID, SpanID: "s", Name: "x", StartTime: at(0), Input: "b"}, *at(2))
		require.NoError(t, env.service.write(ctx, []*commitRequest{first, second}))
		spans, err := env.store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		assert.True(t, spans[0].ContentHidden, "hidden request first: %v", hiddenFirst)
	}
}

// TestNewSpanOfSeveralRequestsInABatchOutlivesNoneOfItsParts pins that a new span two requests of
// one batch touch, admitted under different retentions, takes the earlier expiry and no part of it
// is kept past that, whichever request comes first.
func TestNewSpanOfSeveralRequestsInABatchOutlivesNoneOfItsParts(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	now := time.Now().UTC()
	short, long := now.AddDate(0, 0, 1), now.AddDate(0, 0, 3)
	request := func(expiry time.Time, span *SpanPart, received time.Time) *commitRequest {
		stored, err := span.toStoredPart("p1", logstore.TraceSourceOTel, received, &expiry)
		require.NoError(t, err)
		span.ReceivedAt, span.ID = received, stored.ID
		return &commitRequest{project: env.project, spanExpiry: new(expiry), parts: []*logstore.TraceSpanPart{stored}, spans: []*SpanPart{span}, result: make(chan error, 1)}
	}
	for i, longFirst := range []bool{true, false} {
		traceID := fmt.Sprintf("t%d", i)
		firstExpiry, secondExpiry := long, short
		if !longFirst {
			firstExpiry, secondExpiry = short, long
		}
		first := request(firstExpiry, &SpanPart{TraceID: traceID, SpanID: "s", Name: "x", StartTime: at(0), Input: "a"}, *at(1))
		second := request(secondExpiry, &SpanPart{TraceID: traceID, SpanID: "s", Name: "x", StartTime: at(0), Input: "b"}, *at(2))
		require.NoError(t, env.service.write(ctx, []*commitRequest{first, second}))
		spans, err := env.store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		require.Len(t, spans, 1)
		require.NotNil(t, spans[0].ExpiresAt)
		assert.WithinDuration(t, short, *spans[0].ExpiresAt, time.Second, "long first: %v", longFirst)
		parts, err := env.store.ListTraceSpanParts(ctx, "p1", traceID, "s")
		require.NoError(t, err)
		require.Len(t, parts, 2)
		for _, part := range parts {
			require.NotNil(t, part.ExpiresAt)
			assert.False(t, part.ExpiresAt.After(*spans[0].ExpiresAt), "long first: %v: part %s outlives span %s", longFirst, part.ExpiresAt, spans[0].ExpiresAt)
		}
	}
}

// blockingEnrichStore holds an enrichment write until release is closed, and reports when a
// commit starts storing parts.
type blockingEnrichStore struct {
	logstore.TraceStore
	entered       chan struct{}
	release       chan struct{}
	commitStarted chan struct{}
	enterOnce     sync.Once
	commitOnce    sync.Once
}

// UpdateTraceSpanEnrichment signals that the enrichment write runs and waits for release.
func (s *blockingEnrichStore) UpdateTraceSpanEnrichment(ctx context.Context, projectID, traceID, spanID string, enrichment logstore.TraceSpanEnrichment) error {
	s.enterOnce.Do(func() { close(s.entered) })
	<-s.release
	return s.TraceStore.UpdateTraceSpanEnrichment(ctx, projectID, traceID, spanID, enrichment)
}

// BatchCreateTraceSpanParts signals that a commit started writing.
func (s *blockingEnrichStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	s.commitOnce.Do(func() { close(s.commitStarted) })
	return s.TraceStore.BatchCreateTraceSpanParts(ctx, parts)
}

// The fold commit and enrichment write spans one at a time. On ClickHouse an enrichment reads a
// span, patches it and inserts it again; a commit in between would be replaced by the stale copy.
func TestCommitWaitsForAnEnrichmentWrite(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	store := &blockingEnrichStore{TraceStore: env.store, entered: make(chan struct{}), release: make(chan struct{}), commitStarted: make(chan struct{})}
	service := NewService(store, env.config, Config{RollupInterval: time.Hour}, testLogger{})
	t.Cleanup(service.Close)
	principal := AdminPrincipal()

	enriched := make(chan error, 1)
	go func() {
		enriched <- service.updateEnrichment(ctx, "p1", "t1", "s", logstore.TraceSpanEnrichment{LinkMethod: new(LinkMethodHeader)})
	}()
	<-store.entered
	ingested := make(chan error, 1)
	go func() {
		ingested <- service.Ingest(ctx, principal, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "s", Kind: logstore.TraceSpanKindLLM, StartTime: at(0)}})
	}()
	select {
	case <-store.commitStarted:
		close(store.release)
		t.Fatal("the commit wrote while an enrichment write was running")
	case <-time.After(200 * time.Millisecond):
	}
	close(store.release)
	<-enriched
	select {
	case <-store.commitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the commit did not run once the enrichment write finished")
	}
	require.NoError(t, <-ingested)
}

// blockingPartsStore holds the first commit inside its write until released. Its entered channel
// closes once the committer has taken that commit off the queue.
type blockingPartsStore struct {
	logstore.TraceStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingPartsStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.TraceStore.BatchCreateTraceSpanParts(ctx, parts)
}

// newBlockedCommit starts one ingest on a service whose first commit blocks in its write, and
// returns once the committer holds it.
func newBlockedCommit(t *testing.T) (*Service, *blockingPartsStore, *testEnv, chan error) {
	t.Helper()
	env := newTestEnv(t, Config{})
	store := &blockingPartsStore{TraceStore: env.store, entered: make(chan struct{}), release: make(chan struct{})}
	service := NewService(store, env.config, Config{}, testLogger{})
	principal := env.key
	ingested := make(chan error, 1)
	go func() {
		ingested <- service.Ingest(context.Background(), principal, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "s", Kind: logstore.TraceSpanKindLLM, StartTime: at(0)}})
	}()
	<-store.entered
	return service, store, env, ingested
}

// Barrier returns only once every request queued before it is written. A project delete waits on
// it, so a commit already queued when the project row goes is written before the traces are
// listed. A request that resolved the project but had not queued yet is not covered.
func TestBarrierWaitsForEarlierCommits(t *testing.T) {
	service, store, env, ingested := newBlockedCommit(t)
	t.Cleanup(service.Close)
	barrier := make(chan error, 1)
	go func() { barrier <- service.Barrier(context.Background()) }()
	select {
	case <-barrier:
		close(store.release)
		t.Fatal("the barrier returned while an earlier commit was still being written")
	case <-time.After(100 * time.Millisecond):
	}
	close(store.release)
	require.NoError(t, <-ingested)
	require.NoError(t, <-barrier)
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, spans, 1, "the earlier commit is stored when the barrier returns")
}

// A barrier that meets a closing service does not return before the requests queued ahead of it
// are written, and every request the service accepted is answered: a caller can treat ErrClosed as
// "everything earlier is written".
func TestBarrierDuringCloseWaitsForTheDrain(t *testing.T) {
	service, store, env, ingested := newBlockedCommit(t)
	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	// Wait until Close has started refusing new requests.
	require.Eventually(t, func() bool {
		service.admitMu.Lock()
		defer service.admitMu.Unlock()
		return service.closed
	}, 5*time.Second, time.Millisecond)
	const barriers = 20
	results := make(chan error, barriers)
	for range barriers {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results <- service.Barrier(ctx)
		}()
	}
	select {
	case <-results:
		close(store.release)
		t.Fatal("a barrier returned while an earlier commit was still being written")
	case <-time.After(100 * time.Millisecond):
	}
	close(store.release)
	require.NoError(t, <-ingested)
	for range barriers {
		err := <-results
		assert.True(t, err == nil || errors.Is(err, ErrClosed), "a barrier is answered, not left to time out: %v", err)
	}
	<-closed
	assert.ErrorIs(t, service.Barrier(context.Background()), ErrClosed)
	principal := env.key
	assert.ErrorIs(t, service.Ingest(context.Background(), principal, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t2", SpanID: "s", Kind: logstore.TraceSpanKindLLM, StartTime: at(0)}}), ErrClosed)
}

// A barrier on a closing service honours its context even while a sender is blocked on a full
// queue: Close refuses new requests at once, so the barrier is not stuck behind that sender.
func TestBarrierContextCancellationDuringSaturatedClose(t *testing.T) {
	service, store, _, ingested := newBlockedCommit(t)
	// Fill the queue behind the held commit, then park one more sender on the full queue.
	for len(service.requests) < cap(service.requests) {
		service.requests <- &commitRequest{result: make(chan error, 1)}
	}
	blocked := make(chan error, 1)
	// The sender is admitted here, before Close starts, so Close always finds it registered.
	require.NoError(t, service.admit())
	go func() { blocked <- service.send(context.Background(), &commitRequest{result: make(chan error, 1)}) }()
	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	require.Eventually(t, func() bool {
		service.admitMu.Lock()
		defer service.admitMu.Unlock()
		return service.closed
	}, 5*time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	barrier := make(chan error, 1)
	go func() { barrier <- service.Barrier(ctx) }()
	select {
	case err := <-barrier:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		close(store.release)
		t.Fatal("the barrier did not return when its context ended")
	}
	close(store.release)
	require.NoError(t, <-ingested)
	require.NoError(t, <-blocked, "a sender admitted before Close still lands")
	<-closed
}

// A span hook's edits to the parsed fields reach the stored row: a hook that empties metadata,
// tags or attributes leaves those columns empty, not holding the values the fold serialized.
func TestSpanHookThatClearsFieldsClearsTheirColumns(t *testing.T) {
	env := newTestEnv(t, Config{})
	env.service.AddSpanHook(func(_ context.Context, span *logstore.TraceSpan) {
		span.MetadataParsed, span.TagsParsed, span.AttributesParsed = nil, nil, nil
	})
	require.NoError(t, env.service.Ingest(context.Background(), env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{
		TraceID: "t1", SpanID: "s", Kind: logstore.TraceSpanKindTask, StartTime: at(0),
		Metadata: map[string]any{"secret": "v"}, Tags: []string{"prod"}, Attributes: map[string]any{"k": "v"},
	}}))
	span := env.span(t, "t1", "s")
	assert.Empty(t, span.MetadataParsed)
	assert.Empty(t, span.TagsParsed)
	assert.Empty(t, span.AttributesParsed)
}

// A comment stored on its own expires with its project, as a score does: it takes the project's
// retention, else the global one, and keeps an expiry it was given.
func TestAddCommentsTakeTheProjectsRetention(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{Live: retentionLive(t, 90)})
	require.NoError(t, env.service.AddComments(ctx, env.key, env.project, []*logstore.TraceComment{{TraceID: "never-sent", Text: "global"}}))
	env.project.RetentionDays = new(7)
	given := time.Now().UTC().AddDate(0, 0, 2).Truncate(time.Second)
	require.NoError(t, env.service.AddComments(ctx, env.key, env.project, []*logstore.TraceComment{{TraceID: "never-sent", Text: "own"}, {TraceID: "never-sent", Text: "given", ExpiresAt: &given}}))
	comments, err := env.store.ListTraceComments(ctx, "p1", "never-sent")
	require.NoError(t, err)
	require.Len(t, comments, 3)
	want := map[string]time.Time{"global": time.Now().UTC().AddDate(0, 0, 90), "own": time.Now().UTC().AddDate(0, 0, 7), "given": given}
	for _, comment := range comments {
		require.NotNil(t, comment.ExpiresAt, comment.Text)
		assert.WithinDuration(t, want[comment.Text], *comment.ExpiresAt, time.Minute, comment.Text)
	}
}

// enrichmentHoldingStore reads a span, then stops before writing the enrichment until released, as
// a ClickHouse read-patch-insert does between its read and its insert.
type enrichmentHoldingStore struct {
	logstore.LogStore
	reading chan struct{}
	release chan struct{}
}

// UpdateTraceSpanEnrichment copies the stored span, waits to be released and writes the copy back.
func (h enrichmentHoldingStore) UpdateTraceSpanEnrichment(ctx context.Context, projectID, traceID, spanID string, _ logstore.TraceSpanEnrichment) error {
	spans, err := h.LogStore.ListTraceSpans(ctx, projectID, traceID)
	close(h.reading)
	if err != nil {
		return err
	}
	<-h.release
	return h.LogStore.UpsertTraceSpans(ctx, spans)
}

// TestDeleteTracesWaitsForTheEnrichmentWriteHoldingASpanCopy pins that a delete issued while an
// enrichment write holds a copy of a span runs after that write, so the span is gone afterwards
// instead of being written back by the copy.
func TestDeleteTracesWaitsForTheEnrichmentWriteHoldingASpanCopy(t *testing.T) {
	ctx := context.Background()
	reading, release := make(chan struct{}), make(chan struct{})
	// The hold is lifted before the fixture closes the service, so a failed assertion cannot leave
	// the enrichment write blocked.
	var lift sync.Once
	liftHold := func() { lift.Do(func() { close(release) }) }
	env := newTestEnvWithStore(t, Config{}, func(store logstore.LogStore) logstore.TraceStore {
		return enrichmentHoldingStore{LogStore: store, reading: reading, release: release}
	})
	t.Cleanup(liftHold)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "t1", SpanID: "s1", Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: at(0), EndTime: at(100)},
	}))

	enriched := make(chan error, 1)
	go func() {
		enriched <- env.service.updateEnrichment(ctx, "p1", "t1", "s1", logstore.TraceSpanEnrichment{})
	}()
	select {
	case <-reading:
	case err := <-enriched:
		t.Fatalf("the enrichment write ended before it held a copy of the span: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the enrichment write never read the span")
	}
	deleted := make(chan error, 1)
	go func() {
		deleted <- env.service.DeleteTraces(ctx, []logstore.TraceKey{{ProjectID: "p1", TraceID: "t1"}})
	}()
	select {
	case <-deleted:
		t.Fatal("the delete ran while an enrichment write held a copy of the span")
	case <-time.After(100 * time.Millisecond):
	}
	liftHold()
	for _, result := range []chan error{enriched, deleted} {
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("a write did not finish after the hold was lifted")
		}
	}
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Empty(t, spans, "the enrichment copy did not bring the deleted span back")
}

// fakeEvaluator scores every trace 0.9 and counts its calls.
type fakeEvaluator struct {
	mu    sync.Mutex
	calls []map[string]string
}

// fakeExporter records what is handed to the connectors.
type fakeExporter struct {
	mu     sync.Mutex
	traces []*schemas.Trace
	refuse bool // answer every export with errExporterNotReady
}

var errExporterNotReady = errors.New("connectors are not ready")

func (f *fakeExporter) ExportTrace(_ context.Context, trace *schemas.Trace) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse {
		return errExporterNotReady
	}
	f.traces = append(f.traces, trace)
	return nil
}

func (f *fakeExporter) take() []*schemas.Trace {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken := f.traces
	f.traces = nil
	return taken
}

// TestCompletedTracesAreHookedAndExportedToConnectors pins what happens when a trace's rollup is
// rebuilt. Trace hooks (enterprise evaluators register one) see every completed trace, and never one
// still arriving. The connectors receive a completed trace's spans once: a later rollup sends only
// spans they have not seen.
func TestCompletedTracesAreHookedAndExportedToConnectors(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	var hooked []string
	env.service.AddTraceHook(func(_ context.Context, trace *logstore.Trace) { hooked = append(hooked, trace.TraceID) })
	cost := 0.002
	ingest := func(parts ...*SpanPart) {
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, parts))
		require.NoError(t, env.service.FlushRollups(ctx))
		env.service.waitForExports()
	}

	// A child alone: the trace is still arriving, so nothing is hooked or exported.
	ingest(&SpanPart{TraceID: "trace-1", SpanID: "llm-1", ParentSpanIDs: []string{"root-span"}, Name: "chat", Kind: logstore.TraceSpanKindLLM,
		StartTime: at(10), EndTime: at(500), Model: "gpt-4o", Provider: "openai", PromptTokens: 12, CompletionTokens: 3, Cost: &cost,
		Input: []any{map[string]any{"role": "user", "content": "hi"}}, Output: "hello", SessionID: "sess-1"})
	assert.Empty(t, hooked)
	assert.Empty(t, exporter.take())

	ingest(&SpanPart{TraceID: "trace-1", SpanID: "root-span", Name: "agent", Kind: logstore.TraceSpanKindAgent, StartTime: at(0), EndTime: at(900)})
	assert.Equal(t, []string{"trace-1"}, hooked)
	exported := exporter.take()
	require.Len(t, exported, 1)
	trace := exported[0]
	require.Len(t, trace.Spans, 2)
	assert.Len(t, trace.TraceID, 32, "a non-hex trace id is turned into a W3C-sized hex id")
	assert.Equal(t, "trace-1", trace.Attributes[AttrTraceOriginalID])
	assert.Equal(t, TraceOriginSDK, trace.Attributes[AttrTraceOrigin])
	assert.Equal(t, logstore.TraceSourceBraintrust, trace.Attributes[AttrTraceSource])
	assert.Equal(t, "p1", trace.Attributes[AttrTraceProjectID])
	assert.Equal(t, "sess-1", trace.Attributes[schemas.TraceAttrSessionID])
	require.NotNil(t, trace.RootSpan)
	assert.Equal(t, "agent", trace.RootSpan.Name)
	var llm *schemas.Span
	for _, span := range trace.Spans {
		if span.Name == "chat" {
			llm = span
		}
	}
	require.NotNil(t, llm)
	assert.Len(t, llm.SpanID, 16)
	assert.Equal(t, trace.RootSpan.SpanID, llm.ParentID, "parents follow the normalized ids")
	assert.Equal(t, schemas.SpanKindLLMCall, llm.Kind)
	assert.Equal(t, "gpt-4o", llm.Attributes[schemas.AttrRequestModel])
	assert.Equal(t, "openai", llm.Attributes[schemas.AttrProviderName])
	assert.Equal(t, 12, llm.Attributes[schemas.AttrInputTokens])
	assert.Equal(t, 3, llm.Attributes[schemas.AttrOutputTokens])
	assert.Equal(t, cost, llm.Attributes[schemas.AttrUsageCost])
	assert.Equal(t, `[{"content":"hi","role":"user"}]`, llm.Attributes[schemas.AttrInputMessages])
	assert.Equal(t, "llm-1", llm.Attributes[AttrSpanOriginalID])

	// Nothing new: no second export. A late span: only it is sent.
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	assert.Empty(t, exporter.take())
	ingest(&SpanPart{TraceID: "trace-1", SpanID: "tool-1", ParentSpanIDs: []string{"root-span"}, Name: "search", Kind: logstore.TraceSpanKindTool,
		StartTime: at(600), EndTime: at(700), Status: logstore.TraceSpanStatusError, Error: "timeout"})
	exported = exporter.take()
	require.Len(t, exported, 1)
	require.Len(t, exported[0].Spans, 1)
	tool := exported[0].Spans[0]
	assert.Equal(t, "search", tool.Name)
	assert.Equal(t, schemas.SpanStatusError, tool.Status)
	assert.Equal(t, "timeout", tool.StatusMsg)
	assert.Equal(t, trace.TraceID, exported[0].TraceID, "a late span joins the same connector trace")
}

// TestConnectorIDs pins the id rule of the export: a hex id of the right size is kept, anything else
// becomes a stable hex hash of its project and it, so every connector gets a valid W3C id, the same
// span maps to the same id each time, and the same id in two projects maps to two.
func TestConnectorIDs(t *testing.T) {
	assert.Equal(t, "0af7651916cd43dd8448eb211c80319c", connectorID("p1", "0af7651916cd43dd8448eb211c80319c", 32))
	assert.Equal(t, "b7ad6b7169203331", connectorID("p1", "b7ad6b7169203331", 16))
	uuid := connectorID("p1", "3dd99e2c-8219-4246-b3b3-a0e6b7d24283", 32)
	assert.Len(t, uuid, 32)
	assert.Equal(t, uuid, connectorID("p1", "3dd99e2c-8219-4246-b3b3-a0e6b7d24283", 32))
	assert.NotEqual(t, uuid, connectorID("p2", "3dd99e2c-8219-4246-b3b3-a0e6b7d24283", 32))
	assert.NotEqual(t, connectorID("p1", "span-root", 16), connectorID("p1", "span-rooT", 16))
	assert.Regexp(t, `^[0-9a-f]{16}$`, connectorID("p1", "span-root", 16))
	assert.Equal(t, "", connectorID("p1", "", 16))
	langfuseTrace, langfuseSpan := strings.Repeat("1", 32), strings.Repeat("2", 16)
	assert.NotEqual(t, connectorIDFor(logstore.TraceSourceLangfuse, "p1", langfuseTrace, 32), connectorIDFor(logstore.TraceSourceLangfuse, "p2", langfuseTrace, 32))
	assert.NotEqual(t, connectorIDFor(logstore.TraceSourceBraintrust, "p1", langfuseSpan, 16), connectorIDFor(logstore.TraceSourceBraintrust, "p2", langfuseSpan, 16))
	assert.Equal(t, langfuseTrace, connectorIDFor(logstore.TraceSourceOTel, "p1", langfuseTrace, 32), "an OTLP id is kept")
	assert.Equal(t, langfuseSpan, connectorIDFor(logstore.TraceSourceArize, "p1", langfuseSpan, 16), "an OTLP id is kept")
}

// benchTrace builds one OTLP-shaped trace of n spans under a fresh trace id.
func benchTrace(traceID string, n int) []*SpanPart {
	start := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	spans := make([]*SpanPart, n)
	for i := range spans {
		spans[i] = &SpanPart{
			TraceID: traceID, SpanID: "s" + strconv.Itoa(i), Name: "chat", Kind: logstore.TraceSpanKindLLM,
			StartTime: &start, EndTime: new(start.Add(time.Second)), Model: "gpt-4o", PromptTokens: 18, CompletionTokens: 4,
			Input:      []any{map[string]any{"role": "user", "content": "Who wrote Dune?"}},
			Output:     "Frank Herbert.",
			Attributes: map[string]any{"llm.provider": "openai", "otel.scope.name": "bench", "resource": map[string]any{"service.name": "bench"}},
		}
		if i > 0 {
			spans[i].ParentSpanIDs = []string{"s0"}
		}
	}
	return spans
}

// BenchmarkIngest measures the whole ingest path on SQLite, acknowledged write included: encode the
// parts, group commit, fold, store the spans and mark the trace dirty. The hooked runs register a
// part hook that changes nothing, so they measure what keyed part ids cost on top.
func BenchmarkIngest(b *testing.B) {
	for _, size := range []int{1, 10} {
		for _, hooked := range []bool{false, true} {
			name := strconv.Itoa(size) + "_spans"
			if hooked {
				name += "_hooked"
			}
			b.Run(name, func(b *testing.B) {
				benchmarkIngest(b, size, hooked)
			})
		}
	}
}

// benchmarkIngest runs one BenchmarkIngest case: traces of size spans, through a no-op part hook
// with a part identity key when hooked.
func benchmarkIngest(b *testing.B, size int, hooked bool) {
	config := Config{CommitWindow: time.Microsecond, RollupInterval: time.Hour}
	if hooked {
		config.PartIdentityKey = []byte("0123456789abcdef0123456789abcdef")
	}
	env := newTestEnv(b, config)
	if hooked {
		env.service.AddPartHook(func(context.Context, *tables.TableTraceProject, *SpanPart) {})
	}
	ctx := context.Background()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		if err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, benchTrace("trace-"+strconv.Itoa(i), size)); err != nil {
			b.Fatal(err)
		}
	}
}

// TestStoredSpanEqualsARefoldFromItsStoredParts pins that the write path, which folds the parts it
// holds in memory, stores the same span a fold of the parts read back from the store gives. The two
// must agree for every value shape an SDK sends: integers, nested maps, lists, plain text.
func TestStoredSpanEqualsARefoldFromItsStoredParts(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	cost := 0.0012
	parts := []*SpanPart{
		{TraceID: "t1", SpanID: "s1", Name: "chat", Kind: logstore.TraceSpanKindLLM, StartTime: at(0), EndTime: at(900),
			Input:    []any{map[string]any{"role": "user", "content": "hi", "n": int64(3)}},
			Output:   map[string]any{"text": "hello", "choices": []any{int64(1), 2.5, "x"}},
			Metadata: map[string]any{"count": int64(7), "nested": map[string]any{"ratio": 0.5}}, Tags: []string{"b", "a"},
			Attributes: map[string]any{"http.response.status_code": int64(200), "flags": []any{true, "y"}, "big": int64(9007199254740993)},
			Model:      "gpt-4o", PromptTokens: 18, CompletionTokens: 4, Cost: &cost, Scores: map[string]float64{"ok": 1}},
		{TraceID: "t1", SpanID: "s2", ParentSpanIDs: []string{"s1"}, Name: "tool", Kind: logstore.TraceSpanKindTool, StartTime: at(100), EndTime: at(200), Output: "done"},
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
	// A merge row in a later request is laid over the stored span.
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "s1", IsMerge: true, Metadata: map[string]any{"late": int64(1)}, Tags: []string{"c"}},
	}))

	stored, err := env.store.ListTraceSpans(ctx, env.project.ID, "t1")
	require.NoError(t, err)
	require.Len(t, stored, 2)
	for _, span := range stored {
		rows, err := env.store.ListTraceSpanParts(ctx, env.project.ID, "t1", span.SpanID)
		require.NoError(t, err)
		decoded := make([]*SpanPart, len(rows))
		for i, row := range rows {
			decoded[i], err = partFromStored(row)
			require.NoError(t, err)
		}
		refolded := Fold(nil, decoded).Span(env.project.ID, logstore.TraceSourceOTel, nil)
		require.NoError(t, refolded.SerializeFields())
		assert.Equal(t, refolded.Input, span.Input, span.SpanID)
		assert.Equal(t, refolded.Output, span.Output, span.SpanID)
		assert.Equal(t, refolded.Metadata, span.Metadata, span.SpanID)
		assert.Equal(t, refolded.Attributes, span.Attributes, span.SpanID)
		assert.Equal(t, refolded.Tags, span.Tags, span.SpanID)
		assert.Equal(t, refolded.ParentSpanID, span.ParentSpanID, span.SpanID)
		assert.Equal(t, refolded.TotalTokens, span.TotalTokens, span.SpanID)
		require.NotNil(t, span.DurationMs)
		assert.InDelta(t, *refolded.DurationMs, *span.DurationMs, 1e-9, span.SpanID)
	}
	assert.Equal(t, `["a","b","c"]`, *stored[0].Tags)
	assert.Equal(t, `{"count":7,"late":1,"nested":{"ratio":0.5}}`, *stored[0].Metadata)
	// An integer past 2^53 keeps its value when a later merge reloads the part it came in.
	require.NotNil(t, stored[0].Attributes)
	assert.Contains(t, *stored[0].Attributes, `"big":9007199254740993`)
}

// countingStore counts the part writes of a slow store, to show how requests share commits.
type countingStore struct {
	logstore.LogStore
	commits atomic.Int64
	delay   time.Duration
}

func (c *countingStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	c.commits.Add(1)
	time.Sleep(c.delay)
	return c.LogStore.BatchCreateTraceSpanParts(ctx, parts)
}

// writeStartStore records when each part write starts.
type writeStartStore struct {
	logstore.LogStore
	started chan time.Time
}

func (w *writeStartStore) BatchCreateTraceSpanParts(ctx context.Context, parts []*logstore.TraceSpanPart) (int, error) {
	select {
	case w.started <- time.Now():
	default:
	}
	return w.LogStore.BatchCreateTraceSpanParts(ctx, parts)
}

// loneWriteDelay returns the longest time, over a few requests sent one at a time, between a
// request arriving and its write starting.
func loneWriteDelay(t *testing.T, env *testEnv, cfg Config, parts func(int) []*SpanPart) time.Duration {
	recorder := &writeStartStore{LogStore: env.store, started: make(chan time.Time, 1)}
	service := NewService(recorder, env.config, cfg, testLogger{})
	defer service.Close()
	var longest time.Duration
	for i := range 5 {
		arrived := time.Now()
		require.NoError(t, service.Ingest(context.Background(), env.key, env.project, logstore.TraceSourceOTel, parts(1000+i)))
		select {
		case started := <-recorder.started:
			longest = max(longest, started.Sub(arrived))
		default:
			t.Fatal("the request was acked without a write")
		}
	}
	return longest
}

// TestCommitWritesALoneRequestAtOnceAndBatchesUnderLoad pins the group commit policy. A request that
// arrives alone is written at once: SDKs that export inline (Phoenix by default) wait for the ack on
// the application's own thread, so a fixed wait per request is latency in the user's app. Requests
// that arrive while a write is in flight queue behind it and share the next write.
func TestCommitWritesALoneRequestAtOnceAndBatchesUnderLoad(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	// The default adds no wait. The timing check below cannot tell a few milliseconds of window from
	// none, so the default itself is pinned.
	assert.Zero(t, env.service.cfg.CommitWindow, "the default commit window must be zero")
	one := func(i int) []*SpanPart {
		return []*SpanPart{{TraceID: "lone", SpanID: "s" + strconv.Itoa(i), Name: "work", StartTime: at(i)}}
	}
	// The time from a lone request to the start of its write leaves out the database work, so it
	// does not depend on disk speed. With a commit window it would be the window, here 0.
	assert.Less(t, loneWriteDelay(t, env, Config{DefaultProjectName: env.project.Name}, one), 100*time.Millisecond, "a lone request must not wait for a commit window")

	// The first write is held, so the rest queue behind it however the goroutines are scheduled.
	counted := &countingStore{LogStore: env.store}
	gate := &blockingPartsStore{TraceStore: counted, entered: make(chan struct{}), release: make(chan struct{})}
	service := NewService(gate, env.config, Config{DefaultProjectName: env.project.Name}, testLogger{})
	defer service.Close()
	// Deferred after Close so it runs before it: a failed assertion below must not leave the held
	// write blocking Close until the test times out.
	var releaseGate sync.Once
	defer releaseGate.Do(func() { close(gate.release) })
	const concurrent = 60
	var wg sync.WaitGroup
	errs := make(chan error, concurrent)
	send := func(i int) {
		defer wg.Done()
		errs <- service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
			{TraceID: "busy", SpanID: "s" + strconv.Itoa(i), Name: "work", StartTime: at(i)},
		})
	}
	wg.Add(1)
	go send(0)
	<-gate.entered
	for i := 1; i < concurrent; i++ {
		wg.Add(1)
		go send(i)
	}
	require.Eventually(t, func() bool { return len(service.requests) == concurrent-1 }, 10*time.Second, time.Millisecond, "the requests queue behind the held write")
	releaseGate.Do(func() { close(gate.release) })
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	spans, err := env.store.ListTraceSpans(ctx, "p1", "busy")
	require.NoError(t, err)
	assert.Len(t, spans, concurrent)
	assert.LessOrEqual(t, counted.commits.Load(), int64(concurrent/3), "requests in flight during a write share the next one")
}

// scoreWriteCounter counts the non-empty score writes a service makes and the largest one. A
// batch of spans alone also calls UpsertTraceScores, with no scores, which is not counted.
type scoreWriteCounter struct {
	logstore.TraceStore
	writes  atomic.Int64
	largest atomic.Int64
}

// UpsertTraceScores counts a write that holds scores and raises largest to its size.
func (c *scoreWriteCounter) UpsertTraceScores(ctx context.Context, scores []*logstore.TraceScore) error {
	if n := int64(len(scores)); n > 0 {
		c.writes.Add(1)
		for {
			current := c.largest.Load()
			if n <= current || c.largest.CompareAndSwap(current, n) {
				break
			}
		}
	}
	return c.TraceStore.UpsertTraceScores(ctx, scores)
}

// TestCommitCapsABatchOfScoreOnlyRequests pins that a request with scores and no spans counts
// toward MaxBatchParts: under sustained score traffic a batch must end at the cap, not grow until
// the queue happens to be empty.
func TestCommitCapsABatchOfScoreOnlyRequests(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	counter := &scoreWriteCounter{TraceStore: env.store}
	gate := &blockingPartsStore{TraceStore: counter, entered: make(chan struct{}), release: make(chan struct{})}
	service := NewService(gate, env.config, Config{DefaultProjectName: env.project.Name, MaxBatchParts: 3}, testLogger{})
	defer service.Close()
	var releaseGate sync.Once
	defer releaseGate.Do(func() { close(gate.release) })
	const scoreRequests = 12
	var wg sync.WaitGroup
	errs := make(chan error, scoreRequests+1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "held", SpanID: "s0", Name: "work", StartTime: at(0)}})
	}()
	<-gate.entered
	for i := range scoreRequests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- service.IngestWithScores(ctx, env.key, env.project, logstore.TraceSourceOTel, nil,
				[]*logstore.TraceScore{{ID: "sc-" + strconv.Itoa(i), TraceID: "held", Name: "quality", Value: new(1.0), Source: logstore.TraceAuthorSDK}})
		}()
	}
	require.Eventually(t, func() bool { return len(service.requests) == scoreRequests }, 10*time.Second, time.Millisecond, "the score requests queue behind the held write")
	releaseGate.Do(func() { close(gate.release) })
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, counter.largest.Load(), int64(3), "a batch holds at most MaxBatchParts scores")
	// Every request is queued before the held write ends, and a batch is cut short only when the
	// queue is empty, so the twelve scores fill exactly four batches of three.
	assert.Equal(t, int64(scoreRequests/3), counter.writes.Load(), "twelve scores fill four batches of three")
}

// Two projects can use one score id: the batch keeps the last copy within each project.
func TestLastScoreCopiesKeepsOneScorePerProjectAndID(t *testing.T) {
	scores := []*logstore.TraceScore{
		{ID: "quality", ProjectID: "p1", Name: "first"},
		{ID: "quality", ProjectID: "p2", Name: "other project"},
		{ID: "quality", ProjectID: "p1", Name: "last"},
	}
	got := lastScoreCopies(scores)
	require.Len(t, got, 2)
	assert.Equal(t, "last", got[0].Name)
	assert.Equal(t, "p2", got[1].ProjectID)
}

// TestIngest_AllocationScaling pins how much memory storing a span costs relative to what it carries.
// A span with an inline image is megabytes. The write path encodes it for the part and for the span
// row and hands both to the driver; it must not also read the part back and decode it again.
func TestIngest_AllocationScaling(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	const size = 1 << 20
	image := strings.Repeat("A", size)
	i := 0
	ingest := func() {
		i++
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{
			TraceID: "big-" + strconv.Itoa(i), SpanID: "s1", Name: "vision", Kind: logstore.TraceSpanKindLLM, StartTime: at(0), EndTime: at(10),
			Input: []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + image}}}}},
		}}))
	}
	ingest()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const runs = 4
	for range runs {
		ingest()
	}
	runtime.ReadMemStats(&after)
	perSpan := (after.TotalAlloc - before.TotalAlloc) / runs
	t.Logf("storing a %d byte span allocated %d bytes (%.1fx)", size, perSpan, float64(perSpan)/size)
	// Two JSON encodes with buffer growth, two driver binds and the test's own input come to about 8x.
	assert.Less(t, perSpan, uint64(10*size), "storing a span allocated %.1f times its size", float64(perSpan)/size)
}

// blockingExporter holds every export until released.
type blockingExporter struct {
	release chan struct{}
	mu      sync.Mutex
	traces  []*schemas.Trace
}

func (b *blockingExporter) ExportTrace(_ context.Context, trace *schemas.Trace) error {
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	b.traces = append(b.traces, trace)
	return nil
}

// A span still open when its trace completes is not marked delivered: it is exported once it ends,
// with its end time.
func TestExportSendsAnOpenSpanOnceItEnds(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	ingest := func(parts ...*SpanPart) []*schemas.Trace {
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
		require.NoError(t, env.service.FlushRollups(ctx))
		env.service.waitForExports()
		return exporter.take()
	}
	exported := ingest(
		&SpanPart{TraceID: "open", SpanID: "root", Name: "agent", Kind: logstore.TraceSpanKindAgent, StartTime: at(0), EndTime: at(900)},
		&SpanPart{TraceID: "open", SpanID: "child", ParentSpanIDs: []string{"root"}, Name: "tool", Kind: logstore.TraceSpanKindTool, StartTime: at(10)},
	)
	require.Len(t, exported, 1)
	names := []string{}
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.Equal(t, []string{"agent"}, names, "the open span waits")
	exported = ingest(&SpanPart{TraceID: "open", SpanID: "child", IsMerge: true, EndTime: at(400)})
	require.Len(t, exported, 1, "the span is exported once it ends")
	require.Len(t, exported[0].Spans, 1)
	assert.Equal(t, "tool", exported[0].Spans[0].Name)
	assert.False(t, exported[0].Spans[0].EndTime.IsZero(), "with its end time")
}

// Remembered exports are swept on a cadence, not on every trace: one export does not walk an hour
// of history. A trace whose own memory has expired is still sent again.
func TestExportDoesNotWalkItsHistoryForEveryTrace(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	env.service.SetExporter(&fakeExporter{})
	state := env.service.export
	old := time.Now().Add(-2 * exportMemory)
	state.mu.Lock()
	for i := range 100 {
		state.sent[logstore.TraceKey{ProjectID: "p1", TraceID: "stale-" + strconv.Itoa(i)}] = &exportedTrace{spans: map[string]struct{}{"s": {}}, at: old}
	}
	state.mu.Unlock()
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "new", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	state.mu.Lock()
	remembered := len(state.sent)
	state.mu.Unlock()
	assert.Equal(t, 101, remembered, "an export within a minute of the last sweep does not sweep")

	state.mu.Lock()
	state.lastSweep = time.Now().Add(-2 * exportSweepEvery)
	state.mu.Unlock()
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "later", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	state.mu.Lock()
	remembered = len(state.sent)
	state.mu.Unlock()
	assert.Equal(t, 2, remembered, "the next export after the cadence drops what expired")
}

// Pending exports are bounded: past the bound a trace is not converted or queued, and its spans
// are not marked delivered, so a later rollup sends them.
func TestExportBoundsPendingTraces(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &blockingExporter{release: make(chan struct{})}
	// Registered before anything can fail: Close waits for the held exports, so a failed assertion
	// must still release them.
	release := sync.OnceFunc(func() { close(exporter.release) })
	t.Cleanup(release)
	env.service.SetExporter(exporter)
	const traces = 300
	parts := make([]*SpanPart, traces)
	for i := range parts {
		parts[i] = &SpanPart{TraceID: "busy-" + strconv.Itoa(i), SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
	require.NoError(t, env.service.FlushRollups(ctx))
	state := env.service.export
	state.mu.Lock()
	queued := len(state.sent)
	state.mu.Unlock()
	release()
	env.service.waitForExports()
	assert.LessOrEqual(t, queued, 256, "no more than the bound waits on a slow connector")
	assert.Positive(t, queued)
}

// A merge-only span has an end time but no base yet: it is not exported until its base arrives, so
// the connectors never get a span without its name and start, and the completed span is not skipped
// as already sent.
func TestExportSkipsAPartialSpanUntilItsBaseArrives(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	ingest := func(parts ...*SpanPart) []*schemas.Trace {
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, parts))
		require.NoError(t, env.service.FlushRollups(ctx))
		env.service.waitForExports()
		return exporter.take()
	}
	exported := ingest(
		&SpanPart{TraceID: "merge", SpanID: "root", Name: "agent", Kind: logstore.TraceSpanKindAgent, StartTime: at(0), EndTime: at(900)},
		&SpanPart{TraceID: "merge", SpanID: "child", IsMerge: true, EndTime: at(400), Output: "done"},
	)
	require.Len(t, exported, 1)
	names := []string{}
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.Equal(t, []string{"agent"}, names, "the partial span waits for its base")
	exported = ingest(&SpanPart{TraceID: "merge", SpanID: "child", ParentSpanIDs: []string{"root"}, Name: "tool", Kind: logstore.TraceSpanKindTool, StartTime: at(10)})
	require.Len(t, exported, 1, "the span is exported once its base arrives")
	require.Len(t, exported[0].Spans, 1)
	assert.Equal(t, "tool", exported[0].Spans[0].Name)
	assert.False(t, exported[0].Spans[0].StartTime.IsZero(), "with its start time")
}

// fireRetries makes every booked pass due now, as if its delay had passed.
func fireRetries(s *Service) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	var keys []logstore.TraceKey
	var booked []matchRetry
	s.retries.Range(func(key logstore.TraceKey, retry matchRetry) bool {
		keys = append(keys, key)
		booked = append(booked, retry)
		return true
	})
	for i, key := range keys {
		booked[i].at = time.Now().Add(-time.Second)
		s.retries.Put(key, booked[i])
	}
}

// An export refused at the queue limit stays booked, also on the trace's last matching pass, and is
// sent once the queue has room.
func TestARefusedExportIsRetriedUntilItIsAdmitted(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	state := env.service.export
	setPending := func(n int) {
		state.mu.Lock()
		state.pending = n
		state.mu.Unlock()
	}
	setPending(exportQueueLimit)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "full", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	// The last matching pass is refused too.
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	require.Empty(t, exporter.take())

	setPending(0)
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1, "the refused export is retried once the queue has room")
	require.Len(t, exported[0].Spans, 1)
}

// listFailingStore fails ListTraceSpans while fail is set.
type listFailingStore struct {
	logstore.LogStore
	fail atomic.Bool
}

func (s *listFailingStore) ListTraceSpans(ctx context.Context, projectID, traceID string) ([]*logstore.TraceSpan, error) {
	if s.fail.Load() {
		return nil, context.DeadlineExceeded
	}
	return s.LogStore.ListTraceSpans(ctx, projectID, traceID)
}

// A trace whose spans cannot be read for its export stays booked, also on its last matching pass,
// and is exported once the read succeeds.
func TestAFailedSpanListingKeepsTheExportBooked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	failing := &listFailingStore{LogStore: env.store}
	env.service.store = failing
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	failing.fail.Store(true)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "unread", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	require.Empty(t, exporter.take())

	failing.fail.Store(false)
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	require.Len(t, exporter.take(), 1, "the export is retried once the spans can be read")
}

// SetExporter(nil) leaves exporting off: a completed trace rolls up and nothing panics on a nil
// exporter.
func TestSetExporterNilExportsNothing(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	env.service.SetExporter(&fakeExporter{})
	env.service.SetExporter(nil)
	require.Nil(t, env.service.export)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "none", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
}

// An export admitted while every slot is busy still reaches the exporter when the service closes:
// its spans are already marked sent, so dropping it would lose them.
func TestCloseDeliversEveryAdmittedExport(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &blockingExporter{release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(exporter.release) })
	t.Cleanup(release)
	env.service.SetExporter(exporter)
	parts := make([]*SpanPart, exportConcurrency+1)
	for i := range parts {
		parts[i] = &SpanPart{TraceID: "busy-" + strconv.Itoa(i), SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
	require.NoError(t, env.service.FlushRollups(ctx))
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		env.service.Close()
	}()
	<-env.service.done
	// Give an export that would give up on close the moment to do so before the slots free up.
	time.Sleep(50 * time.Millisecond)
	release()
	<-closed
	exporter.mu.Lock()
	defer exporter.mu.Unlock()
	assert.Len(t, exporter.traces, exportConcurrency+1, "every admitted export reaches the exporter")
}

// scriptedExporter blocks every export until the test answers it. A call still waiting when the
// test ends is released by the cleanup newScriptedExporter registers, so a failed assertion cannot
// leave Service.Close waiting on it.
type scriptedExporter struct {
	calls chan *scriptedCall
	stop  chan struct{}
}

func newScriptedExporter(t *testing.T, size int) *scriptedExporter {
	t.Helper()
	exporter := &scriptedExporter{calls: make(chan *scriptedCall, size), stop: make(chan struct{})}
	t.Cleanup(func() { close(exporter.stop) })
	return exporter
}

type scriptedCall struct {
	trace  *schemas.Trace
	answer chan error
}

func (e *scriptedExporter) ExportTrace(_ context.Context, trace *schemas.Trace) error {
	call := &scriptedCall{trace: trace, answer: make(chan error, 1)}
	select {
	case e.calls <- call:
	case <-e.stop:
		return nil
	}
	select {
	case err := <-call.answer:
		return err
	case <-e.stop:
		return nil
	}
}

func (e *scriptedExporter) next(t *testing.T) *scriptedCall {
	t.Helper()
	select {
	case call := <-e.calls:
		return call
	case <-time.After(5 * time.Second):
		t.Fatal("no export reached the exporter")
		return nil
	}
}

// An export that waits for a slot while its span expires does not send the span: expiry is checked
// again when the export gets its slot.
func TestExportRechecksExpiryWhenItGetsASlot(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := newScriptedExporter(t, exportConcurrency+2)
	env.service.SetExporter(exporter)
	// The export reads expiry from its own clock, held still here, so the setup's duration cannot
	// expire the span before it is admitted. The store does not see that clock: the span stays
	// unexpired there for the whole test.
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	env.service.export.now = func() time.Time { return time.Unix(0, clock.Load()) }
	soon := time.Now().UTC().Add(time.Hour)
	spans := make([]*logstore.TraceSpan, 0, exportConcurrency+1)
	for i := 0; i < exportConcurrency; i++ {
		spans = append(spans, &logstore.TraceSpan{ProjectID: "p1", TraceID: "busy-" + strconv.Itoa(i), SpanID: "root", Source: logstore.TraceSourceOTel, Name: "busy", StartTime: *at(0), EndTime: at(10)})
	}
	spans = append(spans, &logstore.TraceSpan{ProjectID: "p1", TraceID: "waiting", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "waiting", StartTime: *at(0), EndTime: at(10), ExpiresAt: &soon})
	require.NoError(t, env.store.UpsertTraceSpans(ctx, spans))
	var held []*scriptedCall
	for i := 0; i < exportConcurrency; i++ {
		require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "busy-" + strconv.Itoa(i), RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(0)}))
		held = append(held, exporter.next(t))
	}
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "waiting", RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(0)}))
	env.service.export.mu.Lock()
	admitted := env.service.export.pending
	env.service.export.mu.Unlock()
	require.Equal(t, exportConcurrency+1, admitted, "the waiting export must be admitted before its span expires")
	clock.Add(int64(2 * time.Hour))
	// Any export that reaches the exporter from here on is answered, so a failure ends the test
	// instead of leaving the service waiting for an answer.
	var late atomic.Int32
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case call := <-exporter.calls:
				late.Add(1)
				call.answer <- nil
			case <-stop:
				return
			}
		}
	}()
	defer close(stop)
	for _, call := range held {
		call.answer <- nil
	}
	env.service.waitForExports()
	assert.Zero(t, late.Load(), "an expired span reached the connectors")
}

// A refusal of an export that was admitted under a history entry since replaced does not clear the
// span marks of the newer entry.
func TestAStaleExportRefusalKeepsTheNewerMarks(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := newScriptedExporter(t, 4)
	env.service.SetExporter(exporter)
	trace := &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(0)}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "agent", StartTime: *at(0), EndTime: at(10)},
	}))
	require.False(t, env.service.exportTrace(ctx, trace))
	first := exporter.next(t)
	key := logstore.TraceKey{ProjectID: "p1", TraceID: "t1"}
	state := env.service.export
	state.mu.Lock()
	state.sent[key].at = time.Now().Add(-2 * exportMemory)
	state.mu.Unlock()
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "late", ParentSpanID: "root", Source: logstore.TraceSourceOTel, Name: "late", StartTime: *at(1), EndTime: at(5)},
	}))
	require.False(t, env.service.exportTrace(ctx, trace))
	second := exporter.next(t)
	second.answer <- nil
	first.answer <- errExporterNotReady
	env.service.waitForExports()
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.Len(t, state.sent[key].spans, 2, "the newer entry keeps its marks")
}

// A span that arrives after its trace was exported is sent with the root it hangs under as the
// trace's root context, so a connector that derives the trace id from the root (session grouping)
// puts it in the same trace. The root itself is not sent again.
func TestALateSpanKeepsItsTracesRootContext(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	ingest := func(parts ...*SpanPart) []*schemas.Trace {
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
		require.NoError(t, env.service.FlushRollups(ctx))
		env.service.waitForExports()
		return exporter.take()
	}
	first := ingest(&SpanPart{TraceID: "sess", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(900), SessionID: "s-1"})
	require.Len(t, first, 1)
	late := ingest(&SpanPart{TraceID: "sess", SpanID: "late", ParentSpanIDs: []string{"root"}, Name: "tool", StartTime: at(10), EndTime: at(20)})
	require.Len(t, late, 1)
	require.Len(t, late[0].Spans, 1, "only the late span is sent")
	require.NotNil(t, late[0].RootSpan, "the late batch carries its root context")
	assert.Equal(t, first[0].RootSpan.SpanID, late[0].RootSpan.SpanID)
	assert.Equal(t, "", late[0].RootSpan.ParentID)
}

// Each exported span carries the SDK trace labels, for connectors that export span attributes
// only.
func TestExportedSpansCarryTheSDKTraceLabels(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceBraintrust, []*SpanPart{
		{TraceID: "labels", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(900)},
		{TraceID: "labels", SpanID: "child", ParentSpanIDs: []string{"root"}, Name: "tool", StartTime: at(10), EndTime: at(20)},
	}))
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	for _, span := range exported[0].Spans {
		assert.Equal(t, TraceOriginSDK, span.Attributes[AttrTraceOrigin], span.Name)
		assert.Equal(t, logstore.TraceSourceBraintrust, span.Attributes[AttrTraceSource], span.Name)
		assert.Equal(t, "p1", span.Attributes[AttrTraceProjectID], span.Name)
		assert.Equal(t, "labels", span.Attributes[AttrTraceOriginalID], span.Name)
	}
}

// Two projects can hold the same SDK trace id. Their exports get different connector trace and span
// ids, so a connector does not merge them into one trace.
func TestExportKeepsProjectsApart(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	other := &tables.TableTraceProject{ID: "p2", Name: "other"}
	env.config.projects[other.ID] = other
	for _, project := range []*tables.TableTraceProject{env.project, other} {
		require.NoError(t, env.service.Ingest(ctx, env.key, project, logstore.TraceSourceLangfuse, []*SpanPart{{TraceID: "shared-id", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(900)}}))
	}
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 2)
	assert.NotEqual(t, exported[0].TraceID, exported[1].TraceID)
	assert.NotEqual(t, exported[0].Spans[0].SpanID, exported[1].Spans[0].SpanID)
}

// A span past its expiry is not exported, also while it is still stored: the expiry sweep or the
// ClickHouse TTL merge can remove it hours later. An expired root is not the trace's root context.
func TestExportLeavesOutExpiredSpans(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	past, future := time.Now().UTC().Add(-time.Minute), time.Now().UTC().Add(time.Hour)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "agent", StartTime: *at(0), EndTime: at(900), ExpiresAt: &past},
		{ProjectID: "p1", TraceID: "t1", SpanID: "old", ParentSpanID: "root", Source: logstore.TraceSourceOTel, Name: "old", StartTime: *at(1), EndTime: at(5), ExpiresAt: &past},
		{ProjectID: "p1", TraceID: "t1", SpanID: "kept", ParentSpanID: "root", Source: logstore.TraceSourceOTel, Name: "kept", StartTime: *at(2), EndTime: at(6), ExpiresAt: &future},
	}))
	pending := env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(0)})
	require.False(t, pending)
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	names := make([]string, 0, len(exported[0].Spans))
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.Equal(t, []string{"kept"}, names)
	assert.Nil(t, exported[0].RootSpan, "an expired root is not sent as root context")
}

// A Langfuse trace container has no end time of its own: it is exported with the end the trace's
// rollup gives it once every observation has ended, so the connectors receive the root span too.
func TestExportSendsACompletedLangfuseContainerAsItsRootSpan(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(0)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "obs", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "obs", StartTime: *at(1), EndTime: at(50)},
	}))
	pending := env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(0), EndTime: at(50)})
	require.False(t, pending)
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	names := make([]string, 0, len(exported[0].Spans))
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.ElementsMatch(t, []string{"container", "obs"}, names)
	require.NotNil(t, exported[0].RootSpan)
	assert.False(t, exported[0].RootSpan.EndTime.IsZero(), "the container ends when its observations did")
}

// An observation that commits after the rollup was computed is in the same export, so the
// container ends no earlier than it.
func TestExportContainerEndCoversASpanCommittedAfterTheRollup(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(0)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "obs", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "obs", StartTime: *at(1), EndTime: at(80)},
	}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(0), EndTime: at(50)}))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.NotNil(t, exported[0].RootSpan)
	assert.True(t, exported[0].RootSpan.EndTime.Equal(*at(80)), "the container ends at %v, not before the span in the batch", exported[0].RootSpan.EndTime)
	assert.True(t, exported[0].EndTime.Equal(*at(80)), "the trace ends at %v, not before the span in the batch", exported[0].EndTime)
}

// A container whose own start is later than its observations' ends (a trace-create stamped with its
// event time) ends at its start, never before it.
func TestExportContainerEndsNoEarlierThanItStarts(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(100)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "obs", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "obs", StartTime: *at(10), EndTime: at(50)},
	}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(10), EndTime: at(50)}))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.NotNil(t, exported[0].RootSpan)
	root := exported[0].RootSpan
	assert.True(t, root.EndTime.Equal(*at(100)), "the container ends at %v, not before its start", root.EndTime)
	assert.False(t, root.EndTime.Before(root.StartTime))
	names := make([]string, 0, len(exported[0].Spans))
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.ElementsMatch(t, []string{"container", "obs"}, names, "the container is sent with its observation")
}

// A span committed after the rollup was read can start before the rollup's start: the exported trace
// starts at the earliest span it sends, and keeps the rollup's start when no span is earlier.
func TestExportTraceStartCoversASpanThatStartsBeforeTheRollup(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "root", StartTime: *at(100), EndTime: at(200)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "early", ParentSpanID: "root", Source: logstore.TraceSourceOTel, Name: "early", StartTime: *at(50), EndTime: at(60)},
		{ProjectID: "p1", TraceID: "t2", SpanID: "root", Source: logstore.TraceSourceOTel, Name: "root", StartTime: *at(100), EndTime: at(200)},
		{ProjectID: "p1", TraceID: "t2", SpanID: "later", ParentSpanID: "root", Source: logstore.TraceSourceOTel, Name: "later", StartTime: *at(120), EndTime: at(150)},
	}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(100), EndTime: at(200)}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t2", RootSpanID: "root", Source: logstore.TraceSourceOTel, StartTime: *at(100), EndTime: at(200)}))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 2)
	starts := map[string]time.Time{}
	for _, trace := range exported {
		starts[trace.InternalID] = trace.StartTime
	}
	assert.True(t, starts["p1:t1"].Equal(*at(50)), "the trace starts at %v, with its earliest span", starts["p1:t1"])
	assert.True(t, starts["p1:t2"].Equal(*at(100)), "a batch with no earlier span keeps the rollup's start, got %v", starts["p1:t2"])
}

// A late-only batch leaves the root out, since it was already sent, but the trace still ends no
// earlier than that root: a container whose start is after its observations' ends ends at its start.
func TestExportLateBatchTraceEndCoversTheRootSpan(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	trace := &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(10), EndTime: at(50)}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(100)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "obs", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "obs", StartTime: *at(10), EndTime: at(50)},
	}))
	require.False(t, env.service.exportTrace(ctx, trace))
	env.service.waitForExports()
	require.Len(t, exporter.take(), 1)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "late", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "late", StartTime: *at(20), EndTime: at(30)},
	}))
	require.False(t, env.service.exportTrace(ctx, trace))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.Len(t, exported[0].Spans, 1, "only the late span is sent")
	require.NotNil(t, exported[0].RootSpan)
	assert.False(t, exported[0].EndTime.Before(exported[0].RootSpan.EndTime), "the trace ends at %v, before its root ends at %v", exported[0].EndTime, exported[0].RootSpan.EndTime)
}

// A container is not given an end time while an observation of its trace is still open: the rollup
// said the trace ended, but an observation committed after it is read in the span list. The root is
// sent with the open observation once that ends, not closed early.
func TestExportKeepsAContainerOpenWhileAnObservationIsOpen(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(0)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "done", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "done", StartTime: *at(1), EndTime: at(40)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "open", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "open", StartTime: *at(2)},
	}))
	trace := &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(0), EndTime: at(40)}
	require.False(t, env.service.exportTrace(ctx, trace))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.Len(t, exported[0].Spans, 1, "only the finished observation is sent; the container waits")
	assert.Equal(t, "done", exported[0].Spans[0].Name)
}

// A partial observation (merge rows whose base has not arrived) counts as open, as the rollup counts
// it: the container is not sent closed while it waits for its base, and is sent with its end once the
// base arrives.
func TestExportKeepsAContainerOpenWhileAPartialObservationWaitsForItsBase(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "container", StartTime: *at(0)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "done", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "done", StartTime: *at(1), EndTime: at(40)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "late", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Partial: true, EndTime: at(60)},
	}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(0), EndTime: at(40)}))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.Len(t, exported[0].Spans, 1, "only the finished observation is sent; the container waits for the partial one")
	assert.Equal(t, "done", exported[0].Spans[0].Name)

	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "late", ParentSpanID: "t1", Source: logstore.TraceSourceLangfuse, Name: "late", StartTime: *at(5), EndTime: at(60)},
	}))
	require.False(t, env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "t1", Source: logstore.TraceSourceLangfuse, StartTime: *at(0), EndTime: at(60)}))
	env.service.waitForExports()
	exported = exporter.take()
	require.Len(t, exported, 1)
	names := make([]string, 0, len(exported[0].Spans))
	for _, span := range exported[0].Spans {
		names = append(names, span.Name)
	}
	assert.ElementsMatch(t, []string{"container", "late"}, names)
	require.NotNil(t, exported[0].RootSpan)
	assert.True(t, exported[0].RootSpan.EndTime.Equal(*at(60)), "the container ends with the observation that waited for its base")
}

// Close bounded by a deadline gives up the admitted exports still pending when it passes: it
// returns, the export waiting for a slot never reaches the exporter, and the one being sent has its
// context cancelled.
func TestCloseContextGivesUpPendingExportsAtTheDeadline(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &cancellableExporter{started: make(chan struct{}, exportConcurrency+1)}
	env.service.SetExporter(exporter)
	parts := make([]*SpanPart, exportConcurrency+1)
	for i := range parts {
		parts[i] = &SpanPart{TraceID: "busy-" + strconv.Itoa(i), SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, parts))
	require.NoError(t, env.service.FlushRollups(ctx))
	for range exportConcurrency {
		select {
		case <-exporter.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the exports did not take every slot")
		}
	}
	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		env.service.CloseContext(deadline)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseContext waited past its deadline")
	}
	env.service.waitForExports()
	assert.EqualValues(t, exportConcurrency, exporter.cancelled.Load(), "the exports being sent had their context cancelled")
	assert.EqualValues(t, exportConcurrency, exporter.calls.Load(), "the export waiting for a slot never reached the exporter")
}

// cancellableExporter holds every export until its context ends, counting the calls and the
// cancellations.
type cancellableExporter struct {
	started   chan struct{}
	calls     atomic.Int32
	cancelled atomic.Int32
}

// ExportTrace blocks until ctx is done and reports it.
func (e *cancellableExporter) ExportTrace(ctx context.Context, _ *schemas.Trace) error {
	e.calls.Add(1)
	e.started <- struct{}{}
	<-ctx.Done()
	if errors.Is(ctx.Err(), context.Canceled) {
		e.cancelled.Add(1)
	}
	return ctx.Err()
}

// A direct FlushRollups after Close starts must not export: the connectors and the live store may
// be gone, and the spans would be marked sent without being delivered.
func TestExportIsRefusedOnceTheServiceIsClosed(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "s1", Source: logstore.TraceSourceOTel, Name: "s", StartTime: *at(0), EndTime: at(10)},
	}))
	env.service.Close()
	trace := &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "s1", Source: logstore.TraceSourceOTel, StartTime: *at(0), EndTime: at(10)}
	assert.False(t, env.service.exportTrace(ctx, trace))
	env.service.waitForExports()
	assert.Empty(t, exporter.take())
}

// An export carries the cache-write token count the SDK reported, and keeps the GenAI attributes the
// SDK sent as they were: the operation and model the span stores are used only where it sent none.
func TestExportKeepsSuppliedGenAIAttributesAndCacheWriteTokens(t *testing.T) {
	end := at(10)
	labels := map[string]any{}
	sent := connectorSpan(logstore.TraceSourceOTel, "p1", "trace", &logstore.TraceSpan{
		SpanID: "s1", Kind: logstore.TraceSpanKindLLM, Model: "resolved", StartTime: *at(0), EndTime: end, CachedWriteTokens: 17,
		AttributesParsed: map[string]any{schemas.AttrOperationName: "text_completion", schemas.AttrRequestModel: "alias"},
	}, labels)
	assert.Equal(t, "text_completion", sent.Attributes[schemas.AttrOperationName])
	assert.Equal(t, "alias", sent.Attributes[schemas.AttrRequestModel])
	assert.Equal(t, 17, sent.Attributes[schemas.AttrUsageCacheCreationInputTokens])

	derived := connectorSpan(logstore.TraceSourceOTel, "p1", "trace", &logstore.TraceSpan{
		SpanID: "s2", Kind: logstore.TraceSpanKindLLM, Model: "resolved", StartTime: *at(0), EndTime: end,
	}, labels)
	assert.Equal(t, "chat", derived.Attributes[schemas.AttrOperationName])
	assert.Equal(t, "resolved", derived.Attributes[schemas.AttrRequestModel])
}

// A span whose content a request hid is exported without its messages and without the attributes
// the SDK sent, which can repeat them: a visible part stored before can still hold content. Its
// usage, metadata and trace labels are exported, the root context included.
func TestExportDropsTheContentOfAHiddenSpan(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: logstore.TraceSourceBraintrust, Name: "agent", Kind: logstore.TraceSpanKindLLM,
			StartTime: *at(0), EndTime: at(900), Input: "secret question", Output: "secret answer", PromptTokens: 7, ContentHidden: true,
			MetadataParsed: map[string]any{"team": "search"}, AttributesParsed: map[string]any{"input.value": "secret question"}},
	}))
	pending := env.service.exportTrace(ctx, &logstore.Trace{ProjectID: "p1", TraceID: "t1", RootSpanID: "root", Source: logstore.TraceSourceBraintrust, StartTime: *at(0)})
	require.False(t, pending)
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1)
	require.Len(t, exported[0].Spans, 1)
	for _, span := range []*schemas.Span{exported[0].Spans[0], exported[0].RootSpan} {
		require.NotNil(t, span)
		assert.NotContains(t, span.Attributes, schemas.AttrInputMessages)
		assert.NotContains(t, span.Attributes, schemas.AttrOutputMessages)
		assert.NotContains(t, span.Attributes, "input.value")
		assert.Equal(t, 7, span.Attributes[schemas.AttrInputTokens])
		assert.Equal(t, "search", span.Attributes["metadata.team"])
		assert.Equal(t, "p1", span.Attributes[AttrTraceProjectID])
	}
}

// A hidden span keeps its error status but not its message, which can repeat request content.
func TestConnectorSpanOmitsTheErrorMessageOfAHiddenSpan(t *testing.T) {
	end := at(10)
	labels := map[string]any{}
	visible := connectorSpan(logstore.TraceSourceOTel, "p1", "trace", &logstore.TraceSpan{
		SpanID: "s1", StartTime: *at(0), EndTime: end, Status: logstore.TraceSpanStatusError, Error: "bad input: secret",
	}, labels)
	assert.Equal(t, "bad input: secret", visible.StatusMsg)
	hidden := connectorSpan(logstore.TraceSourceOTel, "p1", "trace", &logstore.TraceSpan{
		SpanID: "s2", StartTime: *at(0), EndTime: end, Status: logstore.TraceSpanStatusError, Error: "bad input: secret", ContentHidden: true,
	}, labels)
	assert.Equal(t, schemas.SpanStatusError, hidden.Status)
	assert.Empty(t, hidden.StatusMsg)
}

// IDs an SDK chooses are project-scoped even when they look like OTLP ids: Langfuse and Braintrust
// let callers pick trace and span ids, so two projects can store the same ones.
func TestExportScopesHexIDsTheSDKChose(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{}
	env.service.SetExporter(exporter)
	other := &tables.TableTraceProject{ID: "p2", Name: "other"}
	env.config.projects[other.ID] = other
	traceID, spanID := strings.Repeat("1", 32), strings.Repeat("2", 16)
	for _, project := range []*tables.TableTraceProject{env.project, other} {
		require.NoError(t, env.service.Ingest(ctx, env.key, project, logstore.TraceSourceLangfuse, []*SpanPart{{TraceID: traceID, SpanID: spanID, Name: "agent", StartTime: at(0), EndTime: at(900)}}))
	}
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 2)
	assert.NotEqual(t, exported[0].TraceID, exported[1].TraceID)
	assert.NotEqual(t, exported[0].Spans[0].SpanID, exported[1].Spans[0].SpanID)
}

// Trace hooks registered after the service is built, before the rollup worker starts, still see the
// traces that were waiting for a rollup when it was built. The worker starts with StartRollups or
// with the first request.
func TestTraceHooksSeeTracesThatWereWaitingAtStart(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "waiting", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))

	restarted := NewService(env.store, env.config, Config{RollupInterval: 10 * time.Millisecond}, testLogger{})
	t.Cleanup(restarted.Close)
	time.Sleep(100 * time.Millisecond)
	var mu sync.Mutex
	hooked := map[string]bool{}
	restarted.AddTraceHook(func(_ context.Context, trace *logstore.Trace) {
		mu.Lock()
		hooked[trace.TraceID] = true
		mu.Unlock()
	})
	restarted.StartRollups()
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return hooked["waiting"]
	}, 5*time.Second, 10*time.Millisecond, "a trace waiting at start reaches a hook registered before the worker starts")
	require.NoError(t, restarted.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "new", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return hooked["new"]
	}, 5*time.Second, 10*time.Millisecond)
}

// An export the connectors refuse (the exporter is not ready yet) leaves its spans unsent and books
// another pass, which sends them once the connectors take them.
func TestARefusedConnectorExportIsSentAgain(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{RollupInterval: time.Hour})
	exporter := &fakeExporter{refuse: true}
	env.service.SetExporter(exporter)
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "early", SpanID: "root", Name: "agent", StartTime: at(0), EndTime: at(10)}}))
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	require.Empty(t, exporter.take())

	exporter.mu.Lock()
	exporter.refuse = false
	exporter.mu.Unlock()
	fireRetries(env.service)
	require.NoError(t, env.service.FlushRollups(ctx))
	env.service.waitForExports()
	exported := exporter.take()
	require.Len(t, exported, 1, "the refused spans are sent once the connectors take them")
	require.Len(t, exported[0].Spans, 1)
}
