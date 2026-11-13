package traceingest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	keys            map[string]*tables.TableTracingKey
	lookups         int
	failGet         bool // GetTraceProject fails, as a config store outage would
	failAfterCreate bool // GetTraceProject fails once a project was created, as a lagging read would
	created         bool
	onKeyRead       func() // runs once when a key is read for a grant, as a concurrent request would
}

func newFakeConfig() *fakeConfig {
	return &fakeConfig{projects: map[string]*tables.TableTraceProject{}, keys: map[string]*tables.TableTracingKey{}}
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

// GetTracingKey returns a copy of the key, as the config store reads a row.
func (f *fakeConfig) GetTracingKey(_ context.Context, id string) (*tables.TableTracingKey, error) {
	f.mu.Lock()
	var found *tables.TableTracingKey
	for _, key := range f.keys {
		if key.ID == id {
			copied := *key
			copied.ProjectIDs = slices.Clone(key.ProjectIDs)
			found = &copied
		}
	}
	hook := f.onKeyRead
	f.onKeyRead = nil
	f.mu.Unlock()
	if found == nil {
		return nil, configstore.ErrNotFound
	}
	if hook != nil {
		hook()
	}
	return found, nil
}

func (f *fakeConfig) GetTracingKeyByHash(_ context.Context, hash string) (*tables.TableTracingKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if key, ok := f.keys[hash]; ok {
		return key, nil
	}
	return nil, configstore.ErrNotFound
}

func (f *fakeConfig) UpdateTracingKey(_ context.Context, key *tables.TableTracingKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[key.KeyHash] = key
	return nil
}

func (f *fakeConfig) TouchTracingKey(context.Context, string, time.Time) error { return nil }

func (f *fakeConfig) GrantTracingKeyProject(_ context.Context, keyID, projectID string) error {
	f.mu.Lock()
	hook := f.onKeyRead
	f.onKeyRead = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range f.keys {
		if key.ID == keyID {
			if !key.AllowsProject(projectID) {
				key.ProjectIDs = append(slices.Clone(key.ProjectIDs), projectID)
			}
			return nil
		}
	}
	return configstore.ErrNotFound
}

func (f *fakeConfig) addKey(value string, key *tables.TableTracingKey) {
	key.SetValue(value)
	if key.ID == "" {
		key.ID = "key-" + key.Name
	}
	f.keys[key.KeyHash] = key
}

type testEnv struct {
	service *Service
	store   logstore.LogStore
	config  *fakeConfig
	project *tables.TableTraceProject
	key     *Principal
}

func newTestEnv(t *testing.T, cfg Config) *testEnv {
	t.Helper()
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, testLogger{})
	require.NoError(t, err)
	config := newFakeConfig()
	project := &tables.TableTraceProject{ID: "p1", Name: "agent"}
	config.projects[project.ID] = project
	config.addKey("bf-tr-test", &tables.TableTracingKey{Name: "ci", ProjectIDs: []string{"p1"}, DefaultProjectID: "p1", LogContent: true, Enabled: true})
	service := NewService(store, config, cfg, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = store.Close(ctx)
	})
	principal, err := service.Authenticate(ctx, "bf-tr-test")
	require.NoError(t, err)
	return &testEnv{service: service, store: store, config: config, project: project, key: principal}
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
	assert.Equal(t, "key-ci", stored[0].TracingKeyID)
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

// TestKeysAreBoundToProjects pins isolation: no key is rejected, a disabled key is rejected, a key
// cannot write outside its projects, and only a key allowed to create projects makes a new one.
func TestKeysAreBoundToProjects(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	_, err := env.service.Authenticate(ctx, "")
	assert.ErrorIs(t, err, ErrUnauthorized)
	_, err = env.service.Authenticate(ctx, "bf-tr-unknown")
	assert.ErrorIs(t, err, ErrUnauthorized)
	env.config.addKey("bf-tr-off", &tables.TableTracingKey{Name: "off", ProjectIDs: []string{"p1"}, Enabled: false})
	_, err = env.service.Authenticate(ctx, "bf-tr-off")
	assert.ErrorIs(t, err, ErrUnauthorized)

	lookups := env.config.lookups
	_, err = env.service.Authenticate(ctx, "bf-tr-test")
	require.NoError(t, err)
	assert.Equal(t, lookups, env.config.lookups, "a verified key is served from the cache")

	other := &tables.TableTraceProject{ID: "p2", Name: "billing"}
	env.config.projects["p2"] = other
	_, err = env.service.ResolveProject(ctx, env.key, "billing")
	assert.ErrorIs(t, err, ErrForbidden)
	assert.ErrorIs(t, env.service.Ingest(ctx, env.key, other, logstore.TraceSourceOTel, []*SpanPart{{TraceID: "t", SpanID: "s"}}), ErrForbidden)
	_, err = env.service.ResolveProject(ctx, env.key, "brand-new")
	assert.ErrorIs(t, err, ErrForbidden, "this key may not create projects")

	project, err := env.service.ResolveProject(ctx, env.key, "")
	require.NoError(t, err)
	assert.Equal(t, "p1", project.ID, "no project named means the key's default")
	byName, err := env.service.ResolveProject(ctx, env.key, "agent")
	require.NoError(t, err)
	assert.Equal(t, "p1", byName.ID)

	env.config.addKey("bf-tr-maker", &tables.TableTracingKey{Name: "maker", CanCreateProjects: true, LogContent: true, Enabled: true})
	maker, err := env.service.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)
	created, err := env.service.ResolveProject(ctx, maker, "brand-new")
	require.NoError(t, err)
	assert.Equal(t, "brand-new", created.Name)
	require.NoError(t, env.service.Ingest(ctx, maker, created, logstore.TraceSourceBraintrust, []*SpanPart{{TraceID: "t", SpanID: "s", StartTime: at(0)}}))
	again, err := env.service.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)
	assert.Contains(t, again.ProjectIDs, created.ID, "the key is bound to the project it created")
}

// failingGrantConfig fails every key grant.
type failingGrantConfig struct{ *fakeConfig }

func (failingGrantConfig) GrantTracingKeyProject(context.Context, string, string) error {
	return errors.New("database went away")
}

// The hook on the context hears of a project the moment its row is committed, before the key is
// bound to it, so a failed grant does not leave a created project unreported.
func TestResolveProjectReportsACreatedProjectBeforeTheGrant(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.config.addKey("bf-tr-maker", &tables.TableTracingKey{Name: "maker", CanCreateProjects: true, LogContent: true, Enabled: true})
	maker, err := env.service.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)

	var created []string
	hooked := WithProjectCreatedHook(ctx, func(project *tables.TableTraceProject) { created = append(created, project.Name) })
	_, err = env.service.ResolveProject(hooked, maker, "brand-new")
	require.NoError(t, err)
	assert.Equal(t, []string{"brand-new"}, created)
	_, err = env.service.ResolveProject(hooked, maker, "brand-new")
	require.NoError(t, err)
	assert.Equal(t, []string{"brand-new"}, created, "an existing project is not reported again")

	failing := NewService(env.store, failingGrantConfig{env.config}, Config{}, testLogger{})
	t.Cleanup(failing.Close)
	failMaker, err := failing.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)
	created = nil
	_, err = failing.ResolveProject(hooked, failMaker, "second")
	require.Error(t, err, "the grant fails")
	assert.Equal(t, []string{"second"}, created, "the committed project was reported before the grant ran")
}

// Two requests of one key that each create a project both keep their grant: a grant is added to
// the key's current projects, not to a copy read before another request granted one.
func TestConcurrentProjectCreationsKeepEveryGrant(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	env.config.addKey("bf-tr-maker", &tables.TableTracingKey{Name: "maker", ProjectIDs: []string{"p1"}, CanCreateProjects: true, LogContent: true, Enabled: true})
	maker, err := env.service.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)
	var second *tables.TableTraceProject
	env.config.onKeyRead = func() {
		other, err := env.service.Authenticate(ctx, "bf-tr-maker")
		require.NoError(t, err)
		second, err = env.service.ResolveProject(ctx, other, "second")
		require.NoError(t, err)
	}
	first, err := env.service.ResolveProject(ctx, maker, "first")
	require.NoError(t, err)
	require.NotNil(t, second)

	key, err := env.config.GetTracingKey(ctx, maker.KeyID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"p1", first.ID, second.ID}, key.ProjectIDs, "both grants are kept")
}

// TestRetentionAndRateLimit pins per-project retention and the per-key span cap.
func TestRetentionAndRateLimit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{MaxSpansPerSecond: 2, Live: retentionLive(t, 90)})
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
	env.config.addKey("bf-tr-maker", &tables.TableTracingKey{Name: "maker", CanCreateProjects: true, LogContent: true, Enabled: true})
	maker, err := env.service.Authenticate(ctx, "bf-tr-maker")
	require.NoError(t, err)

	env.config.failAfterCreate = true
	_, err = env.service.ResolveProject(ctx, maker, "lagging")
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

// TestUnknownKeysAreNotKeptForever pins that a key hash that matched no key is cached as a miss that
// expires and is bounded by the live store, not kept in a map until a full invalidation.
func TestUnknownKeysAreNotKeptForever(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Config{})
	_, err := env.service.Authenticate(ctx, "bf-tr-unknown")
	require.ErrorIs(t, err, ErrUnauthorized)
	before := env.config.lookups
	_, err = env.service.Authenticate(ctx, "bf-tr-unknown")
	require.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, before, env.config.lookups, "a miss is answered from the cache")
	hash := tables.HashTracingKey("bf-tr-unknown")
	expiry, ok := env.service.keys.Expiry(hash)
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(missCacheTTL), expiry, 2*time.Second, "a miss expires after missCacheTTL")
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

func (s *racingPartsStore) ListTraceSpanPartsForSpans(ctx context.Context, projectID, traceID string, spanIDs []string) ([]*logstore.TraceSpanPart, error) {
	parts, err := s.LogStore.ListTraceSpanPartsForSpans(ctx, projectID, traceID, spanIDs)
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
	config.addKey("bf-tr-test", &tables.TableTracingKey{Name: "ci", ProjectIDs: []string{"p1"}, DefaultProjectID: "p1", LogContent: true, Enabled: true})
	service := NewService(store, config, Config{}, testLogger{})
	t.Cleanup(func() {
		service.Close()
		_ = inner.Close(ctx)
	})
	principal, err := service.Authenticate(ctx, "bf-tr-test")
	require.NoError(t, err)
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
	principal, err := service.Authenticate(context.Background(), "bf-tr-test")
	require.NoError(t, err)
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
	principal, err := env.service.Authenticate(context.Background(), "bf-tr-test")
	require.NoError(t, err)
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
