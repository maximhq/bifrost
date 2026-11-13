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
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	if cfg.DefaultProjectName == "" {
		cfg.DefaultProjectName = project.Name
	}
	service := NewService(store, config, cfg, testLogger{})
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

// TestIngestDropsRequestsForADeletedProject pins the delete fence: a request that resolved its
// project before the row was deleted and reaches the committer afterwards writes nothing, so a
// project delete that already waited for the queue leaves no late rows behind.
func TestIngestDropsRequestsForADeletedProject(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.config.mu.Lock()
	delete(env.config.projects, "p1")
	env.config.mu.Unlock()
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "late", SpanID: "root", Name: "run", StartTime: at(0)}}))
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

// TestIngestGroupsConcurrentRequestsIntoFewCommits pins the group commit: many single-span requests
// in flight at once all succeed and all land.
func TestIngestGroupsConcurrentRequestsIntoFewCommits(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{CommitWindow: 20 * time.Millisecond})
	const requests = 60
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
				{TraceID: "t1", SpanID: "span-" + string(rune('A'+i%26)) + string(rune('a'+i/26)), Name: "work", StartTime: at(i)},
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, spans, requests)
}

// TestIngestAppliesContentSwitchAndMasking pins content control: a key with content off stores no
// input or output, in the span and in the kept part alike, and masking rules rewrite stored text.
func TestIngestAppliesContentSwitchAndMasking(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.project.MaskingRules = []tables.TraceMaskingRule{{Name: "email", Pattern: `[\w.]+@[\w.]+`, Replacement: "[email]"}}
	env.project.UpdatedAt = time.Now()
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t1", SpanID: "s", Name: "x", StartTime: at(0), Input: map[string]any{"messages": []any{"mail a@b.co now"}}, Output: "sent to a@b.co", Metadata: map[string]any{"owner": "a@b.co"}},
	}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, `{"messages":["mail [email] now"]}`, spans[0].Input)
	assert.Equal(t, "sent to [email]", spans[0].Output)
	assert.Equal(t, "[email]", spans[0].MetadataParsed["owner"])
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	assert.NotContains(t, parts[0].Payload, "a@b.co", "the kept part is masked too")

	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{
		{TraceID: "t2", SpanID: "s", Name: "x", StartTime: at(0), Input: "secret", Output: "secret", PromptTokens: 3},
	}))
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
	// Both ingests land in one rate window.
	for time.Now().Nanosecond() > 200_000_000 {
		time.Sleep(10 * time.Millisecond)
	}
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}, {TraceID: "t1", SpanID: "b", StartTime: at(0)}}))
	assert.ErrorIs(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "c", StartTime: at(0)}}), ErrRateLimited)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 2)
	require.NotNil(t, spans[0].ExpiresAt)
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 90), *spans[0].ExpiresAt, time.Minute, "a project with no retention of its own takes the global one")

	short := newTestEnv(t, Config{Live: retentionLive(t, 90)})
	short.project.RetentionDays = new(7)
	require.NoError(t, short.service.Ingest(ctx, short.key, short.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "a", StartTime: at(0)}}))
	spans, err = short.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 7), *spans[0].ExpiresAt, time.Minute)

	require.NoError(t, short.service.AddScores(ctx, short.key, short.project, []*logstore.TraceScore{{TraceID: "never-sent", Name: "quality", Value: new(1.0)}}))
	scores, err := short.store.ListTraceScores(ctx, "p1", "never-sent")
	require.NoError(t, err)
	require.Len(t, scores, 1)
	require.NotNil(t, scores[0].ExpiresAt, "a score expires with its project even when its trace never arrives")
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 7), *scores[0].ExpiresAt, time.Minute)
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
		Events: []OTelEvent{{Name: "gen_ai.user.message", Time: *at(1), Attributes: map[string]any{"content": "secret event"}}},
	})
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{part}))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	parts, err := env.store.ListTraceSpanParts(ctx, "p1", "t1", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	for _, stored := range []string{spans[0].Input, spans[0].Output, fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
		assert.NotContains(t, stored, "secret")
	}
	events, _ := spans[0].AttributesParsed["events"].([]any)
	require.Len(t, events, 1, "the event itself is kept")
	assert.Equal(t, "gen_ai.user.message", events[0].(map[string]any)["name"])
}

// TestContentAttributesFollowTheContentSwitchAndMasks pins that every content attribute a span
// keeps unused is treated as content: a second key of the same field is dropped when content is
// not stored, and a kept fallback and event attributes are masked when it is.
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

	env.project.MaskingRules = []tables.TraceMaskingRule{{Name: "email", Pattern: `[\w.]+@[\w.]+`, Replacement: "[email]"}}
	env.project.UpdatedAt = time.Now()
	fallback := MapOTelSpan(&OTelSpan{TraceID: "t2", SpanID: "s", Name: "chat", StartTime: *at(0),
		Attributes: map[string]any{
			"openinference.span.kind":              "LLM",
			"llm.input_messages.0.message.role":    "user",
			"llm.input_messages.0.message.content": "hi",
			"input.value":                          "mail a@b.co",
		},
		Events: []OTelEvent{{Name: "gen_ai.user.message", Time: *at(1), Attributes: map[string]any{"content": "from a@b.co"}}},
	})
	require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{fallback}))
	spans, err = env.store.ListTraceSpans(ctx, "p1", "t2")
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "mail [email]", spans[0].AttributesParsed["input.value"], "the kept fallback is masked")
	parts, err = env.store.ListTraceSpanParts(ctx, "p1", "t2", "s")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	for _, stored := range []string{fmt.Sprint(spans[0].AttributesParsed), parts[0].Payload} {
		assert.NotContains(t, stored, "a@b.co")
	}
}

// TestEventContentFollowsTheContentSwitchUnderAnyKey pins that the content controls reach the
// span events also when a span attribute named events moves them to otel.events, and leave
// that attribute as the span sent it.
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

	env.project.MaskingRules = []tables.TraceMaskingRule{{Name: "email", Pattern: `[\w.]+@[\w.]+`, Replacement: "[email]"}}
	env.project.UpdatedAt = time.Now()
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
			}}},
		})
	}
	quiet := *env.key
	quiet.LogContent = false
	require.NoError(t, env.service.Ingest(ctx, &quiet, env.project, logstore.TraceSourceOTel, []*SpanPart{linked("t1")}))
	env.project.MaskingRules = []tables.TraceMaskingRule{{Name: "email", Pattern: `[\w.]+@[\w.]+`, Replacement: "[email]"}}
	env.project.UpdatedAt = time.Now()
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
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 7), *spans[0].ExpiresAt, time.Minute, "the project's own retention, not the global one")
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
	inject func()
}

func (s *racingPartsStore) ListTraceSpanPartHeadersForSpans(ctx context.Context, projectID, traceID string, spanIDs []string) ([]*logstore.TraceSpanPart, error) {
	parts, err := s.LogStore.ListTraceSpanPartHeadersForSpans(ctx, projectID, traceID, spanIDs)
	s.once.Do(s.inject)
	return parts, err
}

// TestIngestRefoldsWhenAnotherWriterStoredPartsMeanWhile pins the cross-server fold: a fold that read
// the parts before another writer stored one is not left as the span's final state.
func TestIngestRefoldsWhenAnotherWriterStoredPartsMeanWhile(t *testing.T) {
	ctx := context.Background()
	inner, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	store := &racingPartsStore{LogStore: inner}
	store.inject = func() {
		other := &SpanPart{TraceID: "t1", SpanID: "s", IsMerge: true, Output: "from the other server"}
		stored, err := other.toStoredPart("p1", logstore.TraceSourceBraintrust, time.Now().UTC().Add(time.Second), nil)
		require.NoError(t, err)
		_, err = inner.BatchCreateTraceSpanParts(ctx, []*logstore.TraceSpanPart{stored})
		require.NoError(t, err)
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

// The fold commit and enrichment write spans one at a time. On ClickHouse an enrichment reads a
// span, patches it and inserts it again; a commit in between would be replaced by the stale copy.
func TestCommitWaitsForAnEnrichmentWrite(t *testing.T) {
	env := newTestEnv(t, Config{})
	env.service.spanWriteMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- env.service.Ingest(context.Background(), env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t1", SpanID: "s", Kind: logstore.TraceSpanKindLLM, StartTime: at(0)}})
	}()
	select {
	case <-done:
		env.service.spanWriteMu.Unlock()
		t.Fatal("the commit wrote while an enrichment held the span write lock")
	case <-time.After(100 * time.Millisecond):
	}
	env.service.spanWriteMu.Unlock()
	require.NoError(t, <-done)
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
		service.sendMu.RLock()
		defer service.sendMu.RUnlock()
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

// fakeEvaluator scores every trace 0.9 and counts its calls.
type fakeEvaluator struct {
	mu    sync.Mutex
	calls []map[string]string
}

func (f *fakeEvaluator) EvaluateTrace(_ context.Context, _ string, variables map[string]string) (*TraceEvaluation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, variables)
	return &TraceEvaluation{Value: new(0.9), Reasoning: "grounded"}, nil
}

func (f *fakeEvaluator) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// TestEvaluatorRulesScoreACompletedTraceOnce pins online evaluation: a rule scores a trace when it
// completes, never while it is still arriving, never twice, never outside its sample, and never
// past its daily cap. The result is a score on the trace, written by the evaluator.
func TestEvaluatorRulesScoreACompletedTraceOnce(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	evaluator := &fakeEvaluator{}
	env.service.SetTraceEvaluator(evaluator)
	env.project.Evaluators = []tables.TraceEvaluatorRule{
		{EvaluatorID: "ev-faithful", Name: "faithfulness", SampleRate: 1, DailyCap: 2, Enabled: true},
		{EvaluatorID: "ev-off", SampleRate: 1, Enabled: false},
		{EvaluatorID: "ev-never", SampleRate: 0, Enabled: true},
	}
	ingest := func(traceID string, end *time.Time) {
		require.NoError(t, env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{{TraceID: traceID, SpanID: "root", Name: "run", Kind: logstore.TraceSpanKindTask, StartTime: at(0), EndTime: end, Input: "question", Output: "answer", Expected: "answer"}}))
		require.NoError(t, env.service.FlushRollups(ctx))
	}

	ingest("running", nil)
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, evaluator.count(), "a trace that is still arriving is not scored")

	ingest("t1", at(500))
	require.Eventually(t, func() bool {
		scores, _ := env.store.ListTraceScores(ctx, "p1", "t1")
		return len(scores) == 1
	}, 3*time.Second, 10*time.Millisecond)
	scores, err := env.store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, "faithfulness", scores[0].Name)
	assert.Equal(t, logstore.TraceAuthorEvaluator, scores[0].Source)
	assert.Equal(t, 0.9, *scores[0].Value)
	assert.Equal(t, "grounded", scores[0].Comment)
	evaluator.mu.Lock()
	assert.Equal(t, map[string]string{"input": "question", "output": "answer", "expected_output": "answer"}, evaluator.calls[0])
	evaluator.mu.Unlock()

	// The score marks the trace dirty; the rollup that follows must not score it again.
	require.NoError(t, env.service.FlushRollups(ctx))
	require.NoError(t, env.service.FlushRollups(ctx))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, evaluator.count(), "a trace is scored once per rule")
	trace, err := env.store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 0.9, trace.ScoresParsed["faithfulness"])

	ingest("t2", at(500))
	require.Eventually(t, func() bool { return evaluator.count() == 2 }, 3*time.Second, 10*time.Millisecond)
	ingest("t3", at(500))
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 2, evaluator.count(), "the daily cap stops the third trace")

	assert.True(t, sampled("any", "ev", 1))
	assert.False(t, sampled("any", "ev", 0))
	assert.Equal(t, sampled("trace-a", "ev", 0.5), sampled("trace-a", "ev", 0.5), "a trace is in the sample or out of it for good")
	in := 0
	for i := range 2000 {
		if sampled(string(rune('a'+i%26))+string(rune('a'+i/26%26))+string(rune('a'+i/676)), "ev", 0.25) {
			in++
		}
	}
	assert.InDelta(t, 500, in, 120, "the sample is close to its rate")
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
// parts, group commit, fold, store the spans and mark the trace dirty.
func BenchmarkIngest(b *testing.B) {
	for _, size := range []int{1, 10} {
		b.Run(strconv.Itoa(size)+"_spans", func(b *testing.B) {
			env := newTestEnv(b, Config{CommitWindow: time.Microsecond, RollupInterval: time.Hour})
			ctx := context.Background()
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				if err := env.service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, benchTrace("trace-"+strconv.Itoa(i), size)); err != nil {
					b.Fatal(err)
				}
			}
		})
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

	slow := &countingStore{LogStore: env.store, delay: 5 * time.Millisecond}
	service := NewService(slow, env.config, Config{DefaultProjectName: env.project.Name}, testLogger{})
	defer service.Close()
	const concurrent = 60
	var wg sync.WaitGroup
	errs := make(chan error, concurrent)
	for i := range concurrent {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- service.Ingest(ctx, env.key, env.project, logstore.TraceSourceOTel, []*SpanPart{
				{TraceID: "busy", SpanID: "s" + strconv.Itoa(i), Name: "work", StartTime: at(i)},
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	spans, err := env.store.ListTraceSpans(ctx, "p1", "busy")
	require.NoError(t, err)
	assert.Len(t, spans, concurrent)
	assert.LessOrEqual(t, slow.commits.Load(), int64(concurrent/3), "requests in flight during a write share the next one")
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
