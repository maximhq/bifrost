package server

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggestrun"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Request text comes back as the router embedded it, and never for a log
// that is gone or hides its content.
func TestComplexitySuggestionTextsReadsWhatTheRouterEmbedded(t *testing.T) {
	ctx := context.Background()
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })

	text := func(s string) *schemas.ChatMessageContent { return &schemas.ChatMessageContent{ContentStr: &s} }
	claude := schemas.ClaudeCLI.String()
	at := time.Now().UTC()
	for _, entry := range []*logstore.Log{
		{ID: "plain", Timestamp: at, CreatedAt: at, Object: "chat.completion", Status: "success",
			InputHistoryParsed: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: text("Explain vector clocks")},
				{Role: schemas.ChatMessageRoleUser, Content: text("Compare them to Lamport clocks")},
			}},
		{ID: "harness", Timestamp: at, CreatedAt: at, Object: "chat.completion", Status: "success", UserAgent: &claude,
			InputHistoryParsed: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: text("Fix the flaky test")},
				{Role: schemas.ChatMessageRoleUser, Content: text("<system-reminder>Use the repository instructions</system-reminder>")},
			}},
		{ID: "hidden", Timestamp: at, CreatedAt: at, Object: "chat.completion", Status: "success", ContentHidden: true,
			InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: text("secret")}}},
	} {
		require.NoError(t, ls.Create(ctx, entry))
	}

	texts, err := complexitySuggestionTexts(ls)(ctx, []string{"plain", "harness", "hidden", "deleted"}, 2)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"plain":   "Explain vector clocks\nCompare them to Lamport clocks",
		"harness": "Fix the flaky test",
	}, texts)
}

// The server hands the config store to the routing plugin as its schedule
// store through the ConfigStore interface, so a store that wraps the RDB one
// (as enterprise's does, by embedding the interface) still shares the
// schedule instead of each node running every slot.
var _ routing.ComplexitySuggestionScheduleStore = configstore.ConfigStore(nil)

// A report can show more examples than one text read opens: the server reads
// them in batches, once each, so every readable example keeps its text.
func TestComplexitySuggestionTextsReadsEveryExampleOnce(t *testing.T) {
	ctx := context.Background()
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	at := time.Now().UTC()
	var ids []string
	for i := range routing.ComplexitySuggestionTextsPerRead + 10 {
		id := fmt.Sprintf("log-%d", i)
		content := fmt.Sprintf("question %d", i)
		require.NoError(t, ls.Create(ctx, &logstore.Log{ID: id, Timestamp: at, CreatedAt: at, Object: "chat.completion", Status: "success",
			InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}}}}))
		ids = append(ids, id)
	}
	// The changed requests' examples, then an attention example that repeats one.
	ids = append(ids, "log-0")

	s := &BifrostHTTPServer{Config: &lib.Config{LogsStore: ls}}
	texts, err := s.ComplexitySuggestionTexts(ctx, "default", ids)
	require.NoError(t, err)
	assert.Len(t, texts, routing.ComplexitySuggestionTextsPerRead+10)
	assert.Equal(t, fmt.Sprintf("question %d", routing.ComplexitySuggestionTextsPerRead+9), texts[fmt.Sprintf("log-%d", routing.ComplexitySuggestionTextsPerRead+9)])
}

// impactRouterStore answers one router read for complexityImpactModels.
type impactRouterStore struct {
	router *configstore.ModelRouter
	err    error
}

func (s impactRouterStore) GetModelRouter(context.Context, string) (*configstore.ModelRouter, error) {
	return s.router, s.err
}

// A replay is priced at the router's heaviest full target per tier; a router
// the store does not hold has no models, and a store that cannot be read fails
// the report rather than pricing every change as unpriced.
func TestComplexityImpactModels(t *testing.T) {
	ctx := context.Background()
	str := func(s string) *string { return &s }
	router := &configstore.ModelRouter{Targets: []tables.TableModelRouterTarget{
		{Tier: "SIMPLE", Provider: str("openai"), Model: str("gpt-small"), Weight: 0.7},
		{Tier: "SIMPLE", Provider: str("openai"), Model: str("gpt-other"), Weight: 0.3},
		{Tier: "MEDIUM", Model: str("no-provider"), Weight: 1},
	}}
	models, err := complexityImpactModels(ctx, impactRouterStore{router: router}, "support")
	require.NoError(t, err)
	assert.Equal(t, map[string]handlers.ComplexityImpactModel{"SIMPLE": {Provider: "openai", Model: "gpt-small"}}, models)

	models, err = complexityImpactModels(ctx, impactRouterStore{err: configstore.ErrNotFound}, "default")
	require.NoError(t, err)
	assert.Empty(t, models, "the Complexity Router page's router has no targets")

	_, err = complexityImpactModels(ctx, impactRouterStore{err: fmt.Errorf("db down")}, "support")
	require.ErrorContains(t, err, "db down")
}

// The impact check job kind is registered beside the suggestion runs', its
// ended jobs kept for the check's retention. A check the runner starts with
// no routing plugin loaded fails, keeping what it was asked to check.
func TestComplexityImpactCheckJobIsRegistered(t *testing.T) {
	s := &BifrostHTTPServer{Config: libtest.FileOnly(t, &lib.Config{}, nil, nil)}
	store := &impactJobStore{jobs: map[string]tables.TableSidekiqJob{}}
	runner := sidekiq.New(store, bifrost.NewDefaultLogger(schemas.LogLevelError), 1, "")
	s.registerComplexitySuggestionsJob(runner)
	keep, ok := runner.Retention(routing.ComplexityImpactCheckJobKind)
	require.True(t, ok)
	assert.Equal(t, routing.ComplexityImpactCheckRetention, keep)

	metadata := `{"router_id":"decision","max_requests":80}`
	require.NoError(t, runner.Enqueue(context.Background(), "check-1", routing.ComplexityImpactCheckJobKind, metadata, ""))
	defer runner.Shutdown()
	var job tables.TableSidekiqJob
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		job = store.jobs["check-1"]
		return job.Status == tables.SidekiqStatusFailed || job.Status == tables.SidekiqStatusCompleted
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, tables.SidekiqStatusFailed, job.Status)
	assert.Contains(t, job.LastError, "routing plugin was not loaded")
	assert.Equal(t, metadata, job.Metadata)
}

// impactJobStore is a job store in memory, enough for a runner to claim one
// job, run it and record how it ended.
type impactJobStore struct {
	sidekiq.Store
	mu   sync.Mutex
	jobs map[string]tables.TableSidekiqJob
}

func (s *impactJobStore) CreateSidekiqJob(_ context.Context, job *tables.TableSidekiqJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = *job
	return nil
}

func (s *impactJobStore) GetSidekiqJob(_ context.Context, id string) (*tables.TableSidekiqJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, nil
	}
	return &job, nil
}

func (s *impactJobStore) ClaimSidekiqJob(_ context.Context, id, _ string, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[id]
	job.Status = tables.SidekiqStatusRunning
	s.jobs[id] = job
	return true, nil
}

func (s *impactJobStore) HeartbeatSidekiqJob(context.Context, string, string) (bool, error) {
	return true, nil
}

func (s *impactJobStore) UpdateSidekiqJobProgress(_ context.Context, id, _, metadata string) error {
	return s.end(id, tables.SidekiqStatusRunning, metadata, "")
}

func (s *impactJobStore) CompleteSidekiqJob(_ context.Context, id, _, metadata string) error {
	return s.end(id, tables.SidekiqStatusCompleted, metadata, "")
}

func (s *impactJobStore) FailSidekiqJob(_ context.Context, id, _, metadata, lastErr string) error {
	return s.end(id, tables.SidekiqStatusFailed, metadata, lastErr)
}

func (s *impactJobStore) end(id, status, metadata, lastErr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[id]
	job.Status, job.Metadata, job.LastError = status, metadata, lastErr
	s.jobs[id] = job
	return nil
}

type impactUsageStore struct {
	usage []logstore.ComplexityReplayUsage
	err   error
}

func (s impactUsageStore) ListComplexityReplayUsage(context.Context, []string) ([]logstore.ComplexityReplayUsage, error) {
	return s.usage, s.err
}

// A check is priced at the targets it recorded when it started, not at what
// the router holds when it ends; a usage read that fails keeps the comparison
// the check paid for, with the reason and every change unpriced.
func TestComplexityImpactCheckIsPricedAtTheTargetsItStartedWith(t *testing.T) {
	ctx := context.Background()
	str := func(s string) *string { return &s }
	edited := impactRouterStore{router: &configstore.ModelRouter{Targets: []tables.TableModelRouterTarget{
		{Tier: "SIMPLE", Provider: str("openai"), Model: str("edited"), Weight: 1},
		{Tier: "COMPLEX", Provider: str("openai"), Model: str("large"), Weight: 1},
	}}}
	meta := routing.ComplexityImpactCheckMeta{RouterID: "support", PriceModels: map[string]routing.ComplexityImpactPriceModel{
		"SIMPLE": {Provider: "openai", Model: "small"}, "COMPLEX": {Provider: "openai", Model: "large"},
	}}
	impact := suggestrun.ExamplesImpact{
		Impact: suggestrun.Impact{Requests: 2, Total: 2, Live: map[string]int{"COMPLEX": 2}, Draft: map[string]int{"SIMPLE": 1, "COMPLEX": 1},
			Changed: []suggestrun.ImpactChange{{LogID: "log-a", From: "COMPLEX", To: "SIMPLE"}}},
		Focus: []suggestrun.TestedRequest{{LogID: "log-f", Text: "a request"}},
		Cost:  0.01,
	}
	perCall := map[string]float64{"small": 1, "large": 10, "edited": 100}
	price := func(_, model string, _, _ int64) (float64, bool) {
		cost, ok := perCall[model]
		return cost, ok
	}
	usage := impactUsageStore{usage: []logstore.ComplexityReplayUsage{{ID: "log-a", Provider: "openai", Model: "large", PromptTokens: 100, CompletionTokens: 10}}}

	report := priceComplexityImpactCheck(ctx, usage, impact, time.Hour, meta, price)
	require.NotNil(t, report.Tiers[0].Model)
	assert.Equal(t, "small", report.Tiers[0].Model.Model, "the target checked, not the one saved since")
	assert.Equal(t, 1, report.Priced)
	assert.InDelta(t, 9.0, report.Savings, 1e-9)
	assert.Empty(t, report.PricingError)
	assert.Empty(t, report.Focus[0].Text, "no request text is stored")

	// A failed usage read keeps the comparison.
	report = priceComplexityImpactCheck(ctx, impactUsageStore{err: fmt.Errorf("logs down")}, impact, time.Hour, meta, price)
	assert.Contains(t, report.PricingError, "logs down")
	assert.Equal(t, 1, report.Unpriced)
	assert.Zero(t, report.Priced)
	assert.Equal(t, 1, report.ChangedCount)
	require.Len(t, report.Focus, 1)
	assert.InDelta(t, 0.01, report.TestCost, 1e-9)

	// The models are read from the router when the check starts, and a
	// router that cannot be read refuses the start.
	started, err := withComplexityImpactPriceModels(ctx, edited, routing.ComplexityImpactCheckMeta{RouterID: "support"})
	require.NoError(t, err)
	assert.Equal(t, map[string]routing.ComplexityImpactPriceModel{"SIMPLE": {Provider: "openai", Model: "edited"}, "COMPLEX": {Provider: "openai", Model: "large"}}, started.PriceModels)
	_, err = withComplexityImpactPriceModels(ctx, impactRouterStore{err: fmt.Errorf("db down")}, routing.ComplexityImpactCheckMeta{RouterID: "support"})
	require.ErrorContains(t, err, "db down")
}
