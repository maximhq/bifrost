package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggestrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// suggestionManagerFake is a routing manager that keeps suggestions in a real
// log store.
type suggestionManagerFake struct {
	mockRoutingManager
	reloads     map[string]int // ReloadModelRouter calls, by router
	reloadErr   error          // what ReloadModelRouter answers
	store       logstore.LogStore
	texts       map[string]string
	runErr      error
	estimateErr error
	tested      []suggestrun.TestExample
	testErr     error
	runCalls    int
	// pluginMissing is a deployment whose routing plugin is not loaded.
	pluginMissing bool
	testCalls     int
	// windows records the window of each run started; version is what the
	// default router serves.
	windows []time.Duration
	version string
	// cancelled is the run ID cancelled; cancelErr answers the cancel.
	cancelled string
	cancelErr error
	// draft is the bank an impact replay was given; impact and impactErr
	// answer it.
	draft []complexity.SuggestionPhrase
	// draftFloor is the floor the last replay judged the draft at.
	draftFloor   *float64
	impact       ComplexitySuggestionImpactReport
	impactErr    error
	started      *routing.ComplexityImpactCheckMeta  // what an impact check was started with
	check        routing.ComplexityImpactCheckRecord // answers reads and cancels of it
	checkErr     error                               // answers every impact check call
	checkCancels []string
	// textReads counts reads of request text; textsErr fails them.
	textReads int
	textsErr  error
	// validateErr answers ValidateComplexityImpactCheck.
	validateErr error
}

var _ ComplexitySuggestionManager = (*suggestionManagerFake)(nil)

func (m *suggestionManagerFake) CancelComplexitySuggestionRun(_ context.Context, routerID, runID string) (logstore.ComplexitySuggestionRun, error) {
	m.cancelled = runID
	if m.cancelErr != nil {
		return logstore.ComplexitySuggestionRun{}, m.cancelErr
	}
	return logstore.ComplexitySuggestionRun{ID: runID, RouterID: routerID, Status: logstore.ComplexitySuggestionRunCancelled}, nil
}

func (m *suggestionManagerFake) ComplexitySuggestionImpact(_ context.Context, _ string, window time.Duration, draft []complexity.SuggestionPhrase, draftMinSimilarity *float64) (ComplexitySuggestionImpactReport, error) {
	m.draft = draft
	m.draftFloor = draftMinSimilarity
	m.windows = append(m.windows, window)
	return m.impact, m.impactErr
}

func (m *suggestionManagerFake) ComplexitySuggestionRouter(routerID string) (string, bool) {
	return m.version, routerID == "default" || routerID == "decision"
}

// ValidateComplexitySuggestionClassifier serves "decision" as the
// decision-model router and "default" as the semantic one.
func (m *suggestionManagerFake) ValidateComplexitySuggestionClassifier(routerID, classifier string) error {
	if _, ok := m.ComplexitySuggestionRouter(routerID); !ok {
		return routing.ErrUnknownComplexityRouter
	}
	switch isDecision := routerID == "decision"; {
	case classifier == complexity.ClassifierDecision && !isDecision:
		return routing.ErrComplexitySuggestionExamplesOnly
	case classifier == complexity.ClassifierSemantic && isDecision:
		return routing.ErrComplexitySuggestionPhrasesOnly
	}
	return nil
}

func (m *suggestionManagerFake) ValidateComplexityImpactCheck(_ context.Context, _ routing.ComplexityImpactCheckMeta) error {
	return m.validateErr
}

func (m *suggestionManagerFake) StartComplexityImpactCheck(_ context.Context, meta routing.ComplexityImpactCheckMeta) (string, error) {
	m.started = &meta
	if m.checkErr != nil {
		return "", m.checkErr
	}
	return "check-1", nil
}

func (m *suggestionManagerFake) ComplexityImpactCheck(_ context.Context, routerID, checkID string) (routing.ComplexityImpactCheckRecord, error) {
	if m.checkErr != nil {
		return routing.ComplexityImpactCheckRecord{}, m.checkErr
	}
	if checkID != m.check.ID || routerID != m.check.Meta.RouterID {
		return routing.ComplexityImpactCheckRecord{}, routing.ErrImpactCheckNotFound
	}
	return m.check, nil
}

// CancelComplexityImpactCheck stops the check unless it already ended, as the
// job runner does.
func (m *suggestionManagerFake) CancelComplexityImpactCheck(ctx context.Context, routerID, checkID string) (routing.ComplexityImpactCheckRecord, bool, error) {
	m.checkCancels = append(m.checkCancels, checkID)
	record, err := m.ComplexityImpactCheck(ctx, routerID, checkID)
	if err != nil {
		return record, false, err
	}
	switch record.Status {
	case "completed", "failed", "cancelled":
		return record, false, nil
	}
	m.check.Status = "cancelled"
	record.Status = "cancelled"
	return record, true, nil
}

func (m *suggestionManagerFake) EstimateComplexitySuggestionRun(_ context.Context, _ string, window time.Duration) (suggestrun.Estimate, error) {
	if m.estimateErr != nil {
		return suggestrun.Estimate{}, m.estimateErr
	}
	if window > 7*24*time.Hour {
		return suggestrun.Estimate{}, routing.ErrComplexitySuggestionWindow
	}
	return suggestrun.Estimate{Requests: 900, Clustered: 900, MaxModelCalls: 300}, nil
}

func (m *suggestionManagerFake) RoutingPluginLoaded() bool { return !m.pluginMissing }

func (m *suggestionManagerFake) ComplexitySuggestionStore() logstore.ComplexitySuggestionStore {
	if m.store == nil {
		return nil
	}
	return m.store
}

func (m *suggestionManagerFake) ComplexitySuggestionTexts(_ context.Context, _ string, ids []string) (map[string]string, error) {
	m.textReads++
	if m.textsErr != nil {
		return nil, m.textsErr
	}
	out := map[string]string{}
	for _, id := range ids {
		if text, ok := m.texts[id]; ok {
			out[id] = text
		}
	}
	return out, nil
}

func (m *suggestionManagerFake) StartComplexitySuggestionRun(_ context.Context, _ string, window time.Duration) (string, error) {
	m.runCalls++
	m.windows = append(m.windows, window)
	return "run-now", m.runErr
}

func (m *suggestionManagerFake) TestComplexitySuggestionPhrases(_ context.Context, _ string, phrases []complexity.SuggestionPhrase, examples []suggestrun.TestExample) (suggestrun.PhraseTest, error) {
	m.tested = examples
	m.testCalls++
	if m.testErr != nil {
		return suggestrun.PhraseTest{}, m.testErr
	}
	return suggestrun.PhraseTest{Phrases: []suggestrun.TestedPhrase{{Tier: phrases[0].Tier, Text: phrases[0].Text}}, TakenOver: 1}, nil
}

// suggestionsConfigStore is the ConfigStore the suggestion endpoints read: the
// routers they serve and the schedule they report.
type suggestionsConfigStore struct {
	configstore.ConfigStore
	schedule *tables.TableComplexitySuggestionSchedule
	routers  map[string]*configstore.ModelRouter
}

func (s suggestionsConfigStore) GetModelRouter(_ context.Context, id string) (*configstore.ModelRouter, error) {
	router, ok := s.routers[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	copied := *router
	return &copied, nil
}

func (s suggestionsConfigStore) UpdateModelRouter(_ context.Context, router *configstore.ModelRouter, _ ...*gorm.DB) error {
	if _, ok := s.routers[router.ID]; !ok {
		return configstore.ErrNotFound
	}
	saved := *router
	s.routers[router.ID] = &saved
	return nil
}

// EditModelRouter applies edit to a copy of the stored router and keeps it
// when edit changed it, as the store does under the router's row lock.
func (s suggestionsConfigStore) EditModelRouter(_ context.Context, id string, edit func(*configstore.ModelRouter) (bool, error)) (*configstore.ModelRouter, error) {
	router, ok := s.routers[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	copied := *router
	changed, err := edit(&copied)
	if err != nil {
		return nil, err
	}
	if changed {
		s.routers[id] = &copied
	}
	return &copied, nil
}

// suggestionTestRouter is the saved router the suggestion handler tests are
// about: a semantic router with one phrase per tier and suggestions on.
func suggestionTestRouter() *configstore.ModelRouter {
	return &configstore.ModelRouter{ID: "default", Name: "Default", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
		Keywords:    configstore.ComplexityEditableKeywordConfig{SimpleKeywords: []string{"say hello"}, MediumKeywords: []string{"summarize this"}, ComplexKeywords: []string{"design a system"}},
		Semantic:    &configstore.ComplexitySemanticConfig{Provider: "openai", EmbeddingModel: "text-embedding-3-small"},
		Suggestions: &configstore.ComplexitySuggestionsConfig{Enabled: true, Provider: "openai", Model: "gpt-4o-mini"},
	}}
}

// suggestionDecisionRouter is a saved decision-model router with suggestions
// on, its SIMPLE tier's examples edited.
func suggestionDecisionRouter() *configstore.ModelRouter {
	return &configstore.ModelRouter{ID: "decision", Name: "Decision", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
		Classifier: configstore.ComplexityClassifierDecision,
		Keywords:   configstore.ComplexityEditableKeywordConfig{SimpleKeywords: []string{"say hello"}, MediumKeywords: []string{"summarize this"}, ComplexKeywords: []string{"design a system"}},
		Decision: &configstore.ComplexityDecisionConfig{Criteria: map[string]configstore.ComplexityDecisionTierCriteria{
			"SIMPLE": {Examples: []string{"Answer a direct everyday question"}},
		}},
		Suggestions: &configstore.ComplexitySuggestionsConfig{Enabled: true, Provider: "openai", Model: "gpt-4o-mini",
			Embedding: &configstore.ComplexitySuggestionsEmbedding{Provider: "openai", Model: "text-embedding-3-small"}},
	}}
}

func (s suggestionsConfigStore) GetComplexitySuggestionSchedule(context.Context, string) (*tables.TableComplexitySuggestionSchedule, error) {
	return s.schedule, nil
}

// ReloadModelRouter records a router reload.
func (f *suggestionManagerFake) ReloadModelRouter(_ context.Context, id string, opts ...livestore.RefreshOption) error {
	if f.reloads == nil {
		f.reloads = map[string]int{}
	}
	f.reloads[id]++
	return f.reloadErr
}

func suggestionHandler(t *testing.T) (*router.Router, *suggestionManagerFake) {
	t.Helper()
	ctx := context.Background()
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	manager := &suggestionManagerFake{store: ls, texts: map[string]string{"log-1": "where is my refund for order 12"}, version: "bank-v2"}
	h, err := NewRoutingHandler(manager, suggestionsConfigStore{routers: map[string]*configstore.ModelRouter{"default": suggestionTestRouter(), "decision": suggestionDecisionRouter(),
		"flows": {ID: "flows", Name: "flows", Mode: tables.ModelRouterModeConditional}}})
	require.NoError(t, err)
	r := router.New()
	h.RegisterRoutes(r)

	open := logstore.ComplexitySuggestion{ID: "s-open", RouterID: "default", RouterVersion: "bank-v2", Tier: "SIMPLE", Category: "uncovered", RequestCount: 40, Centroid: logstore.EncodeWarpVector([]float32{1, 0}), EmbeddingSignature: "ns"}
	require.NoError(t, open.SetPhrases([]string{"where is my refund"}))
	require.NoError(t, open.SetExampleLogIDs([]string{"log-1", "log-gone"}))
	require.NoError(t, open.SetCurrentRouting(map[string]int64{"none": 31, "MEDIUM": 9}))
	dismissed := logstore.ComplexitySuggestion{ID: "s-dismissed", RouterID: "default", RouterVersion: "bank-v1", Status: logstore.ComplexitySuggestionStatusDismissed, Tier: "COMPLEX", Category: "misrouted", RequestCount: 9, EmbeddingSignature: "ns"}
	superseded := logstore.ComplexitySuggestion{ID: "s-old", RouterID: "default", Status: logstore.ComplexitySuggestionStatusSuperseded, Tier: "MEDIUM", Category: "weak", RequestCount: 3, EmbeddingSignature: "ns"}
	// Another router's suggestion, for checking that nothing here reaches it.
	elsewhere := logstore.ComplexitySuggestion{ID: "s-office", RouterID: "office", Tier: "SIMPLE", Category: "weak", RequestCount: 99, EmbeddingSignature: "ns"}
	require.NoError(t, ls.UpsertComplexitySuggestions(ctx, []logstore.ComplexitySuggestion{open, dismissed, superseded, elsewhere}))
	require.NoError(t, ls.UpsertComplexitySuggestionRun(ctx, &logstore.ComplexitySuggestionRun{ID: "run-office", RouterID: "office", Status: logstore.ComplexitySuggestionRunSucceeded, EmbeddingSignature: "ns", StartedAt: time.Now()}))
	require.NoError(t, ls.UpsertComplexitySuggestionRun(ctx, &logstore.ComplexitySuggestionRun{ID: "run-1", RouterID: "default", Status: logstore.ComplexitySuggestionRunSucceeded, EmbeddingSignature: "ns", StartedAt: time.Now().Add(-time.Hour)}))
	return r, manager
}

// errorText reads the message of an error body serve decoded.
func errorText(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	msg, _ := e["message"].(string)
	return msg
}

func serve(t *testing.T, r *router.Router, method, uri, body string) (int, map[string]any) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.SetRequestURI(uri)
	if body != "" {
		req.SetBodyString(body)
	}
	// Init gives the context fasthttp's stand-in server: a bare RequestCtx
	// panics in Done, which the store's queries call.
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	r.Handler(ctx)
	var decoded map[string]any
	_ = json.Unmarshal(ctx.Response.Body(), &decoded)
	return ctx.Response.StatusCode(), decoded
}

// A router that is not saved is 404 on every suggestion endpoint; one that is
// saved but not loaded (session routing without a KV store, say) is 503, as
// its status and retry endpoints answer.
func TestComplexitySuggestionsRouterNotServed(t *testing.T) {
	SetLogger(&mockLogger{})
	ls, err := logstore.NewLogStore(context.Background(), &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(context.Background()) })
	// The plugin serves only "default"; "unserved" is saved but not loaded.
	manager := &suggestionManagerFake{store: ls, version: "bank-v2"}
	store := suggestionsConfigStore{routers: map[string]*configstore.ModelRouter{"unserved": {ID: "unserved", Name: "Unserved"}}}
	h, err := NewRoutingHandler(manager, store)
	require.NoError(t, err)
	r := router.New()
	h.RegisterRoutes(r)
	for _, tc := range []struct{ method, path, body string }{
		{fasthttp.MethodGet, "/suggestions", ""},
		{fasthttp.MethodGet, "/suggestions/s-1", ""},
		{fasthttp.MethodPut, "/suggestions/s-1/status", `{"status":"dismissed"}`},
		{fasthttp.MethodPost, "/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"x"}]}`},
		{fasthttp.MethodGet, "/suggestions/runs", ""},
		{fasthttp.MethodGet, "/suggestions/runs/estimate", ""},
		{fasthttp.MethodPost, "/suggestions/runs", ""},
		{fasthttp.MethodPost, "/suggestions/runs/run-1/cancel", ""},
		{fasthttp.MethodPost, "/suggestions/impact", `{"phrases":{}}`},
	} {
		code, body := serve(t, r, tc.method, "/api/routing/model-routers/unserved"+tc.path, tc.body)
		assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "%s %s: %v", tc.method, tc.path, body)
		assert.Contains(t, errorText(body), "not loaded", tc.path)
		code, _ = serve(t, r, tc.method, "/api/routing/model-routers/missing"+tc.path, tc.body)
		assert.Equal(t, fasthttp.StatusNotFound, code, "%s %s", tc.method, tc.path)
	}
}

// A router the plugin stops serving after the request's first check (a
// reload dropped it meanwhile) is answered the same way: 503 while it is
// still saved, 404 once it is not.
func TestComplexitySuggestionsRouterUnloadedMidRequest(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name, method, path, body string
		unload                   func(*suggestionManagerFake)
	}{
		{"phrase test", fasthttp.MethodPost, "/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"x"}]}`,
			func(m *suggestionManagerFake) { m.testErr = routing.ErrUnknownComplexityRouter }},
		{"estimate", fasthttp.MethodGet, "/suggestions/runs/estimate", "",
			func(m *suggestionManagerFake) { m.estimateErr = routing.ErrUnknownComplexityRouter }},
		{"start", fasthttp.MethodPost, "/suggestions/runs", "",
			func(m *suggestionManagerFake) { m.runErr = routing.ErrUnknownComplexityRouter }},
		{"cancel", fasthttp.MethodPost, "/suggestions/runs/run-1/cancel", "",
			func(m *suggestionManagerFake) { m.cancelErr = routing.ErrUnknownComplexityRouter }},
		{"impact", fasthttp.MethodPost, "/suggestions/impact", `{"phrases":{"SIMPLE":["track my parcel"]}}`,
			func(m *suggestionManagerFake) { m.impactErr = routing.ErrUnknownComplexityRouter }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, manager := suggestionHandler(t)
			tc.unload(manager)
			code, body := serve(t, r, tc.method, "/api/routing/model-routers/default"+tc.path, tc.body)
			assert.Equal(t, fasthttp.StatusServiceUnavailable, code, body)
			assert.Contains(t, errorText(body), "not loaded")
		})
	}
	// A run that is not the router's is still 404, whatever the router's state.
	r, manager := suggestionHandler(t)
	manager.cancelErr = routing.ErrUnknownComplexitySuggestionRun
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs/run-9/cancel", "")
	assert.Equal(t, fasthttp.StatusNotFound, code, body)
}

func TestComplexitySuggestionsList(t *testing.T) {
	r, _ := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	suggestions := body["suggestions"].([]any)
	require.Len(t, suggestions, 1, "open only by default")
	first := suggestions[0].(map[string]any)
	assert.Equal(t, "s-open", first["id"])
	assert.Equal(t, []any{"where is my refund"}, first["phrases"])
	assert.NotContains(t, first, "centroid")
	assert.Equal(t, map[string]any{"none": 31.0, "MEDIUM": 9.0}, first["current_routing"], "where the cluster routes today")
	assert.Equal(t, map[string]any{"open": 1.0, "dismissed": 1.0, "superseded": 1.0}, body["counts"])
	assert.Equal(t, true, body["enabled"], "the router's own suggestions setting, not the global config's")
	assert.NotEmpty(t, body["next_run_at"])
	assert.Equal(t, "run-1", body["last_run"].(map[string]any)["id"])

	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=dismissed,superseded", "")
	require.Equal(t, fasthttp.StatusOK, code)
	assert.Len(t, body["suggestions"].([]any), 2)
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=maybe", "")
	assert.Equal(t, fasthttp.StatusBadRequest, code)
}

func TestComplexitySuggestionsDetailReadsVisibleExamples(t *testing.T) {
	r, _ := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/s-open", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, []any{
		map[string]any{"log_id": "log-1", "text": "where is my refund for order 12"},
		map[string]any{"log_id": "log-gone"},
	}, body["examples"], "a log the caller cannot read gives no text")
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/missing", "")
	assert.Equal(t, fasthttp.StatusNotFound, code)
}

// A decision sticks across runs because the row keeps its centroid when its
// status changes; only the user's transitions are allowed.
func TestComplexitySuggestionsStatusTransitions(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"accepted"}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "accepted", body["status"])
	assert.NotEmpty(t, body["resolved_at"])
	rows, err := manager.store.ListComplexitySuggestions(context.Background(), logstore.ComplexitySuggestionFilter{IDs: []string{"s-open"}})
	require.NoError(t, err)
	assert.NotEmpty(t, rows[0].Centroid, "the centroid is kept for the next run's match")

	code, body = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"dismissed"}`)
	assert.Equal(t, fasthttp.StatusConflict, code, "accepted to dismissed goes through open")
	assert.Equal(t, `an accepted suggestion cannot be marked "dismissed"`, errorText(body))
	code, body = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"open"}`)
	require.Equal(t, fasthttp.StatusOK, code)
	assert.NotContains(t, body, "resolved_at", "undoing clears when it was resolved")
	code, _ = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-old/status", `{"status":"accepted"}`)
	assert.Equal(t, fasthttp.StatusConflict, code, "a superseded suggestion is stale")
	code, body = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"superseded"}`)
	assert.Equal(t, fasthttp.StatusConflict, code, "superseding is the runs' call")
	assert.Equal(t, `an open suggestion cannot be marked "superseded"`, errorText(body))

	// A status that does not exist is a bad request, not a refused transition.
	for _, status := range []string{`"approved"`, `""`, `"ACCEPTED"`} {
		code, _ = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":`+status+`}`)
		assert.Equal(t, fasthttp.StatusBadRequest, code, status)
	}
}

func TestComplexitySuggestionsTestPhrases(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test",
		`{"phrases":[{"tier":"simple","text":"where is my refund"}],"suggestion_id":"s-open"}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, []suggestrun.TestExample{{LogID: "log-1", Text: "where is my refund for order 12"}}, manager.tested,
		"the suggestion's readable examples are routed")
	assert.Equal(t, 1.0, body["taken_over"])
	assert.Equal(t, "SIMPLE", body["phrases"].([]any)[0].(map[string]any)["tier"], "the tier is read case-insensitively")

	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", `{"phrases":[]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code)
	manager.testErr = complexity.ErrNoServingGeneration
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"x"}]}`)
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code)
}

func TestComplexitySuggestionsRuns(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs?limit=5", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Len(t, body["runs"].([]any), 1)
	assert.NotEmpty(t, body["next_run_at"])
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs?limit=0", "")
	assert.Equal(t, fasthttp.StatusBadRequest, code)

	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	require.Equal(t, fasthttp.StatusAccepted, code, body)
	assert.Equal(t, "run-now", body["run_id"])
	manager.runErr = routing.ErrComplexitySuggestionRunInFlight
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusConflict, code)
	manager.runErr = complexity.ErrNoServingGeneration
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "no warmed phrase bank to suggest against")
	manager.runErr = complexity.ErrNoCaptureStore
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "nothing captured to suggest from")
	assert.Contains(t, fmt.Sprint(body), "shared vector store", "the refusal says what is needed")
	assert.Equal(t, 4, manager.runCalls)
}

func TestComplexitySuggestionsNeedALogStore(t *testing.T) {
	// The router is saved, so the 503 is about the deployment, not a router
	// that does not exist (that one is 404 on every suggestion endpoint).
	store := suggestionsConfigStore{routers: map[string]*configstore.ModelRouter{"default": suggestionTestRouter()}}
	manager := &suggestionManagerFake{}
	h, err := NewRoutingHandler(manager, store)
	require.NoError(t, err)
	r := router.New()
	h.RegisterRoutes(r)
	code, _ := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code)

	h, err = NewRoutingHandler(&mockRoutingManager{}, store)
	require.NoError(t, err)
	r = router.New()
	h.RegisterRoutes(r)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "a manager without suggestions")
}

// Without the routing plugin every suggestion endpoint answers 503, as the
// API documents, rather than serving stored rows as if suggestions worked or
// reporting suggestions as switched off.
func TestComplexitySuggestionsWithoutTheRoutingPlugin(t *testing.T) {
	r, manager := suggestionHandler(t)
	manager.pluginMissing = true
	for _, c := range []struct{ method, uri, body string }{
		{fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions", ""},
		{fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/s-open", ""},
		{fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"accepted"}`},
		{fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs", ""},
		{fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", ""},
		{fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs/estimate?window=7d", ""},
		// Adding phrases needs the plugin only to accept the suggestions named.
		{fasthttp.MethodPost, "/api/routing/model-routers/default/phrases", `{"phrases":{"SIMPLE":["where is my refund"]},"suggestion_ids":["s-open"]}`},
	} {
		code, _ := serve(t, r, c.method, c.uri, c.body)
		assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "%s %s", c.method, c.uri)
	}
	assert.Zero(t, manager.runCalls)

	// The plugin going away between the check and the run is a 503 too.
	manager.pluginMissing = false
	manager.runErr = fmt.Errorf("%w: not registered", ErrRoutingPluginUnavailable)
	code, _ := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code)
	manager.runErr = routing.ErrComplexitySuggestionsOff
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusConflict, code, "suggestions switched off stay a conflict")
	manager.runErr = fmt.Errorf("%w (typesafe/jev-latest)", configstore.ErrComplexitySuggestionsOwnJudge)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusConflict, code, "a router judged by its own decision model is a conflict to fix in its settings")
}

// The list is filtered and paged in the query; the counts cover every status
// and the total the selected ones, whatever page was served.
func TestComplexitySuggestionsListPages(t *testing.T) {
	r, _ := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=open,dismissed,superseded&limit=2", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	page := body["suggestions"].([]any)
	require.Len(t, page, 2)
	assert.Equal(t, "s-open", page[0].(map[string]any)["id"], "largest first")
	assert.Equal(t, 3.0, body["total"])
	assert.Equal(t, map[string]any{"open": 1.0, "dismissed": 1.0, "superseded": 1.0}, body["counts"])

	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=open,dismissed,superseded&limit=2&offset=2", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	require.Len(t, body["suggestions"].([]any), 1)
	assert.Equal(t, "s-old", body["suggestions"].([]any)[0].(map[string]any)["id"])

	// A status asked for twice selects its rows once, so it counts once.
	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=open,open,dismissed", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	require.Len(t, body["suggestions"].([]any), 2)
	assert.Equal(t, 2.0, body["total"], "the total matches the rows the list selects")

	for _, q := range []string{"limit=0", "limit=501", "offset=-1", "limit=x"} {
		code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?"+q, "")
		assert.Equal(t, fasthttp.StatusBadRequest, code, q)
	}
}

// racingStore lets another write land between the handler's read of a
// suggestion and its decision, as a run superseding it would.
type racingStore struct {
	logstore.LogStore
	afterRead func()
}

func (s *racingStore) ListComplexitySuggestions(ctx context.Context, filter logstore.ComplexitySuggestionFilter) ([]logstore.ComplexitySuggestion, error) {
	rows, err := s.LogStore.ListComplexitySuggestions(ctx, filter)
	if s.afterRead != nil {
		after := s.afterRead
		s.afterRead = nil
		after()
	}
	return rows, err
}

// A decision applies only to the suggestion as it was read: one that a run
// superseded in between is refused, and the run's status stands.
func TestComplexitySuggestionsStatusConflictsWithAChangeSinceRead(t *testing.T) {
	r, manager := suggestionHandler(t)
	ls := manager.store
	racing := &racingStore{LogStore: ls}
	manager.store = racing
	racing.afterRead = func() {
		rows, err := ls.ListComplexitySuggestions(context.Background(), logstore.ComplexitySuggestionFilter{IDs: []string{"s-open"}})
		require.NoError(t, err)
		rows[0].Status = logstore.ComplexitySuggestionStatusSuperseded
		require.NoError(t, ls.UpsertComplexitySuggestions(context.Background(), rows))
	}
	code, _ := serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-open/status", `{"status":"accepted"}`)
	assert.Equal(t, fasthttp.StatusConflict, code)
	rows, err := ls.ListComplexitySuggestions(context.Background(), logstore.ComplexitySuggestionFilter{IDs: []string{"s-open"}})
	require.NoError(t, err)
	assert.Equal(t, logstore.ComplexitySuggestionStatusSuperseded, rows[0].Status, "the run's change is not overwritten")
}

// The caller's own log IDs are routed first, and logs that cannot be read do
// not use up the example limit; a phrase longer than the bank allows is
// refused before anything is embedded.
func TestComplexitySuggestionsTestPhrasesExamplesAndLimits(t *testing.T) {
	r, manager := suggestionHandler(t)
	manager.texts["log-2"] = "cancel my subscription"
	// More unreadable logs than the example cap, then a readable one: the cap
	// counts readable examples, so log-2 is still reached.
	ids := make([]string, 0, suggestrun.MaxTestExamples+9)
	for i := range suggestrun.MaxTestExamples + 8 {
		ids = append(ids, fmt.Sprintf("gone-%d", i))
	}
	ids = append(ids, "log-2")
	payload, err := json.Marshal(map[string]any{
		"phrases":       []map[string]string{{"tier": "SIMPLE", "text": "where is my refund"}},
		"suggestion_id": "s-open",
		"log_ids":       ids,
	})
	require.NoError(t, err)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", string(payload))
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, []suggestrun.TestExample{
		{LogID: "log-2", Text: "cancel my subscription"},
		{LogID: "log-1", Text: "where is my refund for order 12"},
	}, manager.tested, "unreadable logs leave room for readable ones, the caller's first")

	tooMany := make([]string, maxComplexitySuggestionTestLogIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("log-%d", i)
	}
	payload, err = json.Marshal(map[string]any{"phrases": []map[string]string{{"tier": "SIMPLE", "text": "x"}}, "log_ids": tooMany})
	require.NoError(t, err)
	calls := manager.testCalls
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", string(payload))
	assert.Equal(t, fasthttp.StatusBadRequest, code, "the logs a test may read are bounded")
	assert.Equal(t, calls, manager.testCalls)

	calls = manager.testCalls
	long := strings.Repeat("a", configstore.MaxComplexitySemanticPhraseCharacters+1)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"`+long+`"}]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code)
	assert.Equal(t, calls, manager.testCalls, "an oversized phrase is never embedded")
	atLimit := strings.Repeat("a", configstore.MaxComplexitySemanticPhraseCharacters)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"  `+atLimit+`  "}]}`)
	assert.Equal(t, fasthttp.StatusOK, code, "the limit applies after trimming")
}

// Every endpoint speaks for one router: the default when none is named, 404
// for one that does not exist, and another router's suggestions are neither
// listed nor reachable by ID.
func TestComplexitySuggestionsAreScopedToARouter(t *testing.T) {
	r, _ := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions?status=open,dismissed,superseded", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "default", body["router_id"])
	assert.Equal(t, "bank-v2", body["router_version"])
	ids := map[string]bool{}
	stale := map[string]bool{}
	for _, item := range body["suggestions"].([]any) {
		row := item.(map[string]any)
		ids[row["id"].(string)] = true
		stale[row["id"].(string)] = row["stale"].(bool)
	}
	assert.False(t, ids["s-office"], "another router's suggestion is not listed")
	assert.Equal(t, map[string]bool{"s-open": false, "s-dismissed": true, "s-old": false}, stale,
		"computed against an earlier bank is stale; no recorded version is not")
	assert.Equal(t, "run-1", body["last_run"].(map[string]any)["id"], "the last run is this router's")

	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/s-office", "")
	assert.Equal(t, fasthttp.StatusNotFound, code)
	code, _ = serve(t, r, fasthttp.MethodPut, "/api/routing/model-routers/default/suggestions/s-office/status", `{"status":"dismissed"}`)
	assert.Equal(t, fasthttp.StatusNotFound, code)
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/office/suggestions", "")
	assert.Equal(t, fasthttp.StatusNotFound, code, "a router that does not exist")
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/office/suggestions/runs", "")
	assert.Equal(t, fasthttp.StatusNotFound, code)
}

// Every suggestion route reads its window through parseSuggestionWindow,
// and a window is whole seconds: what runs and checks are given is stored and
// compared in seconds, so a fraction would be checked as one window and read
// as another.
func TestParseSuggestionWindowTakesWholeSeconds(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 0, "90s": 90 * time.Second, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "1h30m": 90 * time.Minute} {
		got, err := parseSuggestionWindow(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"500ms", "1.5s", "168h500ms", "24h1ns"} {
		_, err := parseSuggestionWindow(raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "whole seconds", raw)
	}
	// A day count whose duration does not fit is refused, not wrapped: 2^48
	// days times a day in nanoseconds wraps to exactly 0, the whole lookback.
	maxDays := int64(math.MaxInt64 / int64(24*time.Hour))
	for _, raw := range []string{"281474976710656d", fmt.Sprintf("%dd", maxDays+1)} {
		_, err := parseSuggestionWindow(raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "too long", raw)
	}
	got, err := parseSuggestionWindow(fmt.Sprintf("%dd", maxDays))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(maxDays)*24*time.Hour, got)
}

func TestComplexitySuggestionsRunWindowAndEstimate(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs?window=24h", "")
	require.Equal(t, fasthttp.StatusAccepted, code, body)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs?window=7d", "")
	require.Equal(t, fasthttp.StatusAccepted, code)
	assert.Equal(t, []time.Duration{24 * time.Hour, 7 * 24 * time.Hour}, manager.windows)
	for _, bad := range []string{"0d", "-1h", "soon", "500ms", "999ms", "168h500ms", "1.5s"} {
		code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs?window="+bad, "")
		assert.Equal(t, fasthttp.StatusBadRequest, code, bad)
	}

	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs/estimate?window=7d", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, 900.0, body["requests"])
	assert.Equal(t, 300.0, body["max_model_calls"])
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs/estimate?window=30d", "")
	assert.Equal(t, fasthttp.StatusBadRequest, code, "a window past the lookback")
	manager.estimateErr = complexity.ErrNoCaptureStore
	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/runs/estimate?window=7d", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code, "Chromem or no store: a 503 with the reason, not a 500")
	assert.Contains(t, fmt.Sprint(body), "shared vector store")
}

// Cancelling a run names it in the path and answers with its record; a run
// that ended, or one the router does not have, is refused.
func TestComplexitySuggestionsCancelRun(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs/run-9/cancel", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "run-9", manager.cancelled)
	assert.Equal(t, "cancelled", body["status"])

	for _, tc := range []struct {
		err  error
		code int
	}{
		{routing.ErrComplexitySuggestionRunEnded, fasthttp.StatusConflict},
		{routing.ErrUnknownComplexitySuggestionRun, fasthttp.StatusNotFound},
		{errors.New("store down"), fasthttp.StatusInternalServerError},
	} {
		manager.cancelErr = tc.err
		code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/runs/run-9/cancel", "")
		assert.Equal(t, tc.code, code, body)
	}
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/office/suggestions/runs/run-9/cancel", "")
	assert.Equal(t, fasthttp.StatusNotFound, code, "another router's run is not this router's to cancel")
}

// An impact replay takes the whole draft bank, tiers upper-cased and text
// trimmed, and a window; a bank that is empty or a window past the lookback
// is refused.
func TestComplexitySuggestionsImpact(t *testing.T) {
	r, manager := suggestionHandler(t)
	manager.impact = ComplexitySuggestionImpactReport{Requests: 10, Total: 10, ChangedCount: 2, Savings: 1.5}
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact?window=7d",
		`{"phrases":{"simple":["  where is my refund "," Say  Hello"],"COMPLEX":["write a poem"]}}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	// The phrases are added to the router's saved ones for the replay; one
	// its tier holds is skipped.
	assert.Equal(t, []complexity.SuggestionPhrase{
		{Tier: "SIMPLE", Text: "say hello"}, {Tier: "SIMPLE", Text: "where is my refund"},
		{Tier: "MEDIUM", Text: "summarize this"},
		{Tier: "COMPLEX", Text: "design a system"}, {Tier: "COMPLEX", Text: "write a poem"},
	}, manager.draft)
	assert.Equal(t, map[string]any{"SIMPLE": []any{"where is my refund"}, "COMPLEX": []any{"write a poem"}}, body["added"])
	assert.Equal(t, []any{map[string]any{"tier": "SIMPLE", "text": "Say  Hello"}}, body["skipped"])
	assert.Equal(t, []time.Duration{7 * 24 * time.Hour}, manager.windows)
	assert.Equal(t, 2.0, body["changed_count"])
	assert.Equal(t, 1.5, body["savings"])
	assert.Nil(t, manager.draftFloor, "no floor in the body replays the draft at the serving one")

	// A draft that changes the floor is replayed at it; a floor the router
	// would refuse is refused here too.
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact",
		`{"phrases":{"SIMPLE":["x"]},"min_similarity":0.62}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	require.NotNil(t, manager.draftFloor)
	assert.InDelta(t, 0.62, *manager.draftFloor, 1e-9)
	for _, bad := range []string{"-0.1", "1", "1.5"} {
		code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact", `{"phrases":{"SIMPLE":["x"]},"min_similarity":`+bad+`}`)
		assert.Equal(t, fasthttp.StatusBadRequest, code, bad)
	}

	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact", `{"phrases":{}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "no phrases")
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact", `{"phrases":{"MEDIUM":["design a system"]}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "a phrase another tier holds")
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/missing/suggestions/impact", `{"phrases":{"SIMPLE":["x"]}}`)
	assert.Equal(t, fasthttp.StatusNotFound, code, "an unknown router")
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact?window=soon", `{"phrases":{"SIMPLE":["x"]}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "an unreadable window")
	for _, tc := range []struct {
		err  error
		code int
	}{
		{routing.ErrComplexitySuggestionWindow, fasthttp.StatusBadRequest},
		{suggestrun.ErrInvalidPhraseTest, fasthttp.StatusBadRequest},
		{routing.ErrComplexitySuggestionsOff, fasthttp.StatusConflict},
		{complexity.ErrNoServingGeneration, fasthttp.StatusServiceUnavailable},
		{errors.New("embedding provider down"), fasthttp.StatusBadGateway},
	} {
		manager.impactErr = tc.err
		code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact", `{"phrases":{"SIMPLE":["x"]}}`)
		assert.Equal(t, tc.code, code, "%v: %v", tc.err, body)
	}
}

// Adding phrases is the one suggestion API that writes: they are appended to
// the router's saved phrases, the router is reloaded, and the suggestions
// they came from are marked accepted. A phrase another tier holds, or a
// suggestion that is not open, refuses the request and saves nothing.
func TestModelRouterAddPhrases(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/phrases",
		`{"phrases":{"SIMPLE":["where is my refund","say hello"]},"suggestion_ids":["s-open"]}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, map[string]any{"SIMPLE": []any{"where is my refund"}}, body["added"])
	assert.Equal(t, []any{map[string]any{"tier": "SIMPLE", "text": "say hello"}}, body["skipped"])
	assert.Equal(t, []any{"s-open"}, body["accepted"])
	router := body["router"].(map[string]any)
	assert.Equal(t, []any{"say hello", "where is my refund"}, router["keywords"].(map[string]any)["simple_keywords"])
	assert.Equal(t, 1, manager.reloads["default"], "the router is served with its new phrases")

	code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/s-open", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "accepted", body["suggestion"].(map[string]any)["status"])

	for name, tc := range map[string]struct {
		path, body string
		code       int
	}{
		"another tier holds it": {"default", `{"phrases":{"COMPLEX":["where is my refund"]}}`, fasthttp.StatusBadRequest},
		"a suggestion not open": {"default", `{"phrases":{"SIMPLE":["new one"]},"suggestion_ids":["s-dismissed"]}`, fasthttp.StatusConflict},
		"another router's":      {"default", `{"phrases":{"SIMPLE":["new one"]},"suggestion_ids":["s-office"]}`, fasthttp.StatusNotFound},
		"an unknown router":     {"missing", `{"phrases":{"SIMPLE":["new one"]}}`, fasthttp.StatusNotFound},
		"no phrases":            {"default", `{"phrases":{}}`, fasthttp.StatusBadRequest},
	} {
		code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/"+tc.path+"/phrases", tc.body)
		assert.Equal(t, tc.code, code, "%s: %v", name, body)
	}
	assert.Equal(t, 1, manager.reloads["default"], "a refused request saves and reloads nothing")

	// A misspelled field is refused, not ignored.
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/phrases", `{"phrases":{"SIMPLE":["say hello"]},"suggestion_id":["s-open"]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "an unknown field")
	// Phrases already there are a retry: nothing is saved, but the router is
	// served again, so a reload that failed the first time is reached.
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/phrases", `{"phrases":{"SIMPLE":["where is my refund"]}}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Empty(t, body["added"])
	assert.Equal(t, 2, manager.reloads["default"], "a retry reaches the reload")
}

// statusWriteFails is a log store whose suggestion status writes fail.
type statusWriteFails struct{ logstore.LogStore }

func (statusWriteFails) UpdateComplexitySuggestionStatus(context.Context, string, string, string, *time.Time) (bool, error) {
	return false, errors.New("log store down")
}

// Phrases saved stand when a suggestion they came from cannot be marked
// accepted: it is left out of the accepted list, which names only the
// suggestions actually accepted.
func TestModelRouterAddPhrasesKeepsTheSaveWhenAcceptingFails(t *testing.T) {
	r, manager := suggestionHandler(t)
	manager.store = statusWriteFails{manager.store}
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/phrases",
		`{"phrases":{"SIMPLE":["where is my refund"]},"suggestion_ids":["s-open"]}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, map[string]any{"SIMPLE": []any{"where is my refund"}}, body["added"])
	assert.Equal(t, []any{}, body["accepted"])
}

// A phrase add whose reload fails after the save is still audited: the
// phrases are saved, and a retry finds them held, saves nothing and records
// nothing, so the entry has to come from the call that saved them. This holds
// for a semantic router's phrases and a decision-model router's examples.
func TestModelRouterAddPhrasesIsAuditedWhenTheReloadFails(t *testing.T) {
	for _, routerID := range []string{"default", "decision"} {
		t.Run(routerID, func(t *testing.T) {
			r, manager := suggestionHandler(t)
			manager.reloadErr = errors.New("the routing plugin refused the router")
			post := func() *fasthttp.RequestCtx {
				var req fasthttp.Request
				req.Header.SetMethod(fasthttp.MethodPost)
				req.SetRequestURI("/api/routing/model-routers/" + routerID + "/phrases")
				req.SetBodyString(`{"phrases":{"SIMPLE":["where is my refund"]}}`)
				ctx := &fasthttp.RequestCtx{}
				ctx.Init(&req, nil, nil)
				r.Handler(ctx)
				return ctx
			}

			first := post()
			require.Equal(t, fasthttp.StatusInternalServerError, first.Response.StatusCode(), string(first.Response.Body()))
			change := requireSingleAuditChange(t, first, "model_router.phrases_added")
			assert.Equal(t, routerID, change.TargetID)
			assert.Contains(t, string(change.After), "where is my refund")

			retry := post()
			require.Equal(t, fasthttp.StatusInternalServerError, retry.Response.StatusCode(), "the retry still reaches the reload")
			assert.Empty(t, auditChanges(t, retry), "a retry that saves nothing records nothing")
			assert.Equal(t, 2, manager.reloads[routerID])
		})
	}
}

// Pricing covers every changed request: at its live tier's model, and at its
// new tier's model. A change into no match, to a tier with no model, or of a
// gone log is unpriced; a sampled replay is scaled to its window.
func TestPriceComplexitySuggestionImpact(t *testing.T) {
	impact := suggestrun.Impact{
		Requests: 5, Total: 10,
		Live:  map[string]int{"MEDIUM": 4, "none": 1},
		Draft: map[string]int{"SIMPLE": 3, "MEDIUM": 1, "none": 1},
		Changed: []suggestrun.ImpactChange{
			{LogID: "a", From: "MEDIUM", To: "SIMPLE", Phrase: "where is my refund"},
			{LogID: "b", From: "MEDIUM", To: "SIMPLE", Phrase: "where is my refund"},
			{LogID: "c", From: "none", To: "SIMPLE"},
			{LogID: "gone", From: "MEDIUM", To: "SIMPLE"},
			{LogID: "d", From: "MEDIUM", To: "COMPLEX"},
			{LogID: "e", From: "MEDIUM", To: "none"},
			{LogID: "f", From: "MEDIUM", To: "SIMPLE"},
		},
		Attention: []suggestrun.ImpactAttention{{Phrase: "where is my refund", Tier: "SIMPLE", FromTier: "MEDIUM", Requests: 2, LogID: "a"}},
	}
	usage := []logstore.ComplexityReplayUsage{
		{ID: "a", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 100},
		{ID: "b", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 100},
		{ID: "c", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 100},
		{ID: "d", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 100},
		{ID: "e", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 100},
		{ID: "f", Provider: "custom", Model: "unpriced", PromptTokens: 1000, CompletionTokens: 100},
	}
	models := map[string]ComplexityImpactModel{"SIMPLE": {Provider: "openai", Model: "gpt-small"}, "MEDIUM": {Provider: "openai", Model: "gpt-big"}}
	price := func(_, model string, prompt, completion int64) (float64, bool) {
		perToken := map[string]float64{"gpt-big": 0.01, "gpt-small": 0.001}[model]
		if perToken == 0 {
			return 0, false
		}
		return perToken * float64(prompt+completion), true
	}
	got := PriceComplexitySuggestionImpact(impact, 7*24*time.Hour, usage, models, price, map[string]string{"a": "where is my refund for order 9"})

	assert.EqualValues(t, 7*24*3600, got.WindowSeconds)
	assert.Equal(t, 4, got.Priced, "a, b, c, and f: served by an unpriced model, but priced at MEDIUM's target")
	assert.Equal(t, 3, got.Unpriced, "gone, d (no COMPLEX model), e (into no match)")
	assert.InDelta(t, 2*4*11.0, got.LiveCost, 1e-9, "four at 11 each, doubled for a half sample")
	assert.InDelta(t, 2*4*1.1, got.DraftCost, 1e-9)
	assert.InDelta(t, got.LiveCost-got.DraftCost, got.Savings, 1e-9)
	assert.Equal(t, 7, got.ChangedCount)
	require.Len(t, got.Changed, 7)
	assert.Equal(t, "where is my refund for order 9", got.Changed[0].Text)
	require.Len(t, got.Attention, 1)
	assert.Equal(t, "where is my refund for order 9", got.Attention[0].Text)
	require.Len(t, got.Tiers, 4)
	assert.Equal(t, ComplexityImpactTier{Tier: "SIMPLE", Live: 0, Draft: 3, Model: &ComplexityImpactModel{Provider: "openai", Model: "gpt-small"}}, got.Tiers[0])
	assert.Nil(t, got.Tiers[2].Model, "COMPLEX has no model to price at")
	assert.Equal(t, ComplexityImpactTier{Tier: "none", Live: 1, Draft: 1}, got.Tiers[3])
}

// A memoized price probes each model once and prices from its rates, matching
// the exact price below the long-context tiers; a model with no price is
// asked once; a request past the bound is priced exactly.
func TestMemoizeComplexityImpactPrice(t *testing.T) {
	calls := map[string]int{}
	exact := func(_ string, model string, prompt, completion int64) (float64, bool) {
		calls[model]++
		switch model {
		case "gpt-big":
			cost := 0.000002*float64(prompt) + 0.000008*float64(completion)
			if prompt > 128_000 {
				cost *= 2 // a long-context tier
			}
			return cost, true
		}
		return 0, false
	}
	price := MemoizeComplexityImpactPrice(exact)
	for range 50 {
		got, ok := price("openai", "gpt-big", 1200, 80)
		require.True(t, ok)
		assert.InDelta(t, 0.000002*1200+0.000008*80, got, 1e-12)
		_, ok = price("custom", "unpriced", 1200, 80)
		assert.False(t, ok)
	}
	assert.Equal(t, 3, calls["gpt-big"], "probed once each for the flat charge, prompt and completion rates")
	assert.Equal(t, 1, calls["unpriced"], "a model with no price is asked once")

	got, ok := price("openai", "gpt-big", 150_000, 100)
	require.True(t, ok)
	assert.InDelta(t, 2*(0.000002*150_000+0.000008*100), got, 1e-9, "past the bound the exact tiered price")
	assert.Equal(t, 4, calls["gpt-big"])
}

// A model with a flat charge per request is charged it once, not folded into
// its token rates and scaled with every request's tokens.
func TestMemoizeComplexityImpactPriceChargesAFlatFeeOnce(t *testing.T) {
	exact := func(_, _ string, prompt, completion int64) (float64, bool) {
		return 0.05 + 0.000002*float64(prompt) + 0.000008*float64(completion), true
	}
	price := MemoizeComplexityImpactPrice(exact)
	for _, tokens := range [][2]int64{{0, 0}, {1200, 80}, {50_000, 2_000}} {
		got, ok := price("openai", "flat", tokens[0], tokens[1])
		require.True(t, ok)
		want, _ := exact("", "", tokens[0], tokens[1])
		assert.InDelta(t, want, got, 1e-12, "%v", tokens)
	}
}

// Both sides are priced at the router's current models: a request served
// before the tier targets changed is priced at its live tier's target now,
// so only the draft's tier change moves the cost. A request no live tier
// target covers (no match) keeps the model that served it.
func TestPriceComplexitySuggestionImpactUsesCurrentTargetsForLive(t *testing.T) {
	impact := suggestrun.Impact{
		Requests: 3, Total: 3,
		Changed: []suggestrun.ImpactChange{
			{LogID: "old", From: "MEDIUM", To: "SIMPLE"},
			{LogID: "unmatched", From: "none", To: "SIMPLE"},
			{LogID: "untargeted", From: "COMPLEX", To: "SIMPLE"},
		},
	}
	usage := []logstore.ComplexityReplayUsage{
		// Served by a cheap model before MEDIUM had a target.
		{ID: "old", Provider: "openai", Model: "gpt-cheap", PromptTokens: 1000, CompletionTokens: 0},
		{ID: "unmatched", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 0},
		{ID: "untargeted", Provider: "openai", Model: "gpt-big", PromptTokens: 1000, CompletionTokens: 0},
	}
	models := map[string]ComplexityImpactModel{"SIMPLE": {Provider: "openai", Model: "gpt-small"}, "MEDIUM": {Provider: "openai", Model: "gpt-big"}}
	price := func(_, model string, prompt, _ int64) (float64, bool) {
		perToken := map[string]float64{"gpt-big": 0.01, "gpt-small": 0.001, "gpt-cheap": 0.0001}[model]
		return perToken * float64(prompt), perToken > 0
	}
	got := PriceComplexitySuggestionImpact(impact, time.Hour, usage, models, price, nil)
	assert.Equal(t, 3, got.Priced)
	// old: MEDIUM's target now (10), not gpt-cheap as served (0.1);
	// unmatched and untargeted: the model that served them (10 each).
	assert.InDelta(t, 30.0, got.LiveCost, 1e-9)
	assert.InDelta(t, 3.0, got.DraftCost, 1e-9)
	assert.InDelta(t, 27.0, got.Savings, 1e-9, "moving all three down saves money")
}

// A decision-model router's impact check is started with its whole draft,
// trimmed with its tiers in upper case, the sample's size, the window from
// the query as a replay's, and a few requests of each staged suggestion (at
// most MaxExamplesImpactFocus in all, each one the caller may read), named by
// log ID; what the router refuses maps to the status the rest of the API
// uses.
// A phrase test of a decision-model router, or an impact check of a
// semantic one, is refused before any request's text is read: the router's
// kind answers it, not a failure reading logs it would not use.
func TestComplexitySuggestionCallsRefuseTheOtherKindBeforeReadingLogs(t *testing.T) {
	r, manager := suggestionHandler(t)
	ctx := context.Background()
	manager.texts["log-1"] = "request log-1"
	row := logstore.ComplexitySuggestion{ID: "sem-1", RouterID: "default", Tier: "SIMPLE", Category: "unmatched", RequestCount: 9, EmbeddingSignature: "ns"}
	require.NoError(t, row.SetPhrases([]string{"phrase"}))
	require.NoError(t, row.SetExampleLogIDs([]string{"log-1"}))
	require.NoError(t, manager.store.UpsertComplexitySuggestions(ctx, []logstore.ComplexitySuggestion{row}))

	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/test",
		`{"phrases":[{"tier":"SIMPLE","text":"x"}],"log_ids":["log-1"]}`)
	require.Equal(t, fasthttp.StatusConflict, code, body)
	assert.Zero(t, manager.textReads, "a phrase test of a decision-model router reads no request")
	assert.Zero(t, manager.testCalls)

	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact-examples",
		`{"examples":[{"tier":"SIMPLE","text":"x"}],"suggestion_ids":["sem-1"]}`)
	require.Equal(t, fasthttp.StatusConflict, code, body)
	assert.Zero(t, manager.textReads, "an impact check of a semantic router reads no request")
	assert.Nil(t, manager.started)

	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/missing/suggestions/test", `{"phrases":[{"tier":"SIMPLE","text":"x"}]}`)
	require.Equal(t, fasthttp.StatusNotFound, code, body)
}

func TestComplexityImpactCheckStart(t *testing.T) {
	r, manager := suggestionHandler(t)
	ctx := context.Background()
	var staged []string
	for i := range 8 {
		id := fmt.Sprintf("s-%d", i)
		row := logstore.ComplexitySuggestion{ID: id, RouterID: "decision", Tier: "SIMPLE", Category: "unmatched", RequestCount: 9, EmbeddingSignature: "ns"}
		require.NoError(t, row.SetPhrases([]string{"phrase " + id}))
		var logIDs []string
		for j := range 6 {
			logID := fmt.Sprintf("%s-log-%d", id, j)
			manager.texts[logID] = "request " + logID
			logIDs = append(logIDs, logID)
		}
		require.NoError(t, row.SetExampleLogIDs(logIDs))
		require.NoError(t, manager.store.UpsertComplexitySuggestions(ctx, []logstore.ComplexitySuggestion{row}))
		staged = append(staged, id)
	}
	payload, err := json.Marshal(map[string]any{
		"examples":       []map[string]string{{"tier": " simple ", "text": "  Check the status of a refund "}},
		"signals":        []map[string]string{{"tier": "medium", "text": " Weigh a few dependent steps "}},
		"suggestion_ids": staged,
		"max_requests":   200,
		"draft_key":      "draft-7",
	})
	require.NoError(t, err)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples?window=24h", string(payload))
	require.Equal(t, fasthttp.StatusAccepted, code, body)
	assert.Equal(t, "check-1", body["check_id"])
	started := manager.started
	require.NotNil(t, started)
	assert.Equal(t, "decision", started.RouterID)
	assert.Equal(t, int64(86400), started.WindowSeconds)
	assert.Equal(t, 200, started.MaxRequests)
	assert.Equal(t, "draft-7", started.DraftKey)
	assert.Equal(t, []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Check the status of a refund"}}, started.Examples)
	assert.Equal(t, []complexity.SuggestionPhrase{{Tier: "MEDIUM", Text: "Weigh a few dependent steps"}}, started.Signals)
	require.Len(t, started.FocusLogIDs, suggestrun.MaxExamplesImpactFocus, "a few of each staged suggestion's requests, up to the cap")
	assert.Equal(t, "s-0-log-0", started.FocusLogIDs[0])
	assert.Equal(t, "s-1-log-0", started.FocusLogIDs[examplesImpactPerSuggestion], "each staged suggestion gets its share")

	// Without staged suggestions, or a size, the whole window is checked; a
	// draft of signals alone is checked as one of examples is.
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", `{"signals":[{"tier":"COMPLEX","text":"Weigh competing constraints"}]}`)
	require.Equal(t, fasthttp.StatusAccepted, code, body)
	assert.Empty(t, manager.started.FocusLogIDs)
	assert.Zero(t, manager.started.MaxRequests)
	assert.Empty(t, manager.started.Examples)
	assert.Equal(t, []complexity.SuggestionPhrase{{Tier: "COMPLEX", Text: "Weigh competing constraints"}}, manager.started.Signals)

	tooMany, err := json.Marshal(map[string]any{"examples": []map[string]string{{"tier": "SIMPLE", "text": "x"}}, "suggestion_ids": make([]string, maxComplexityExamplesImpactSuggestions+1)})
	require.NoError(t, err)
	for name, payload := range map[string]string{
		"nothing drafted":      `{"examples":[],"signals":[]}`,
		"too many suggestions": string(tooMany),
		"not json":             `{`,
	} {
		code, _ := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", payload)
		assert.Equal(t, fasthttp.StatusBadRequest, code, name)
	}
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples?window=abc", `{"examples":[{"tier":"SIMPLE","text":"x"}]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "a window that does not parse")
	manager.started = nil
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples?window=500ms", `{"examples":[{"tier":"SIMPLE","text":"x"}]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "a window with a fraction of a second, which is kept in whole seconds")
	assert.Nil(t, manager.started)

	// Every staged suggestion is looked up, also past the point where the
	// requests of the ones before it filled the focus.
	missing, err := json.Marshal(map[string]any{"examples": []map[string]string{{"tier": "SIMPLE", "text": "x"}}, "suggestion_ids": append(slices.Clone(staged), "missing")})
	require.NoError(t, err)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", string(missing))
	assert.Equal(t, fasthttp.StatusNotFound, code, "a missing suggestion named after the focus is full")

	// Suggestions that share their requests take a focus slot once per
	// request, so a later suggestion's own requests still get in.
	var sharing []string
	for i := range 6 {
		id := fmt.Sprintf("shared-%d", i)
		logIDs := []string{"shared-log-0", "shared-log-1", "shared-log-2", "shared-log-3"}
		if i == 5 {
			logIDs = []string{"own-log-0", "own-log-1"}
		}
		for _, logID := range logIDs {
			manager.texts[logID] = "request " + logID
		}
		row := logstore.ComplexitySuggestion{ID: id, RouterID: "decision", Tier: "SIMPLE", Category: "unmatched", RequestCount: 9, EmbeddingSignature: "ns"}
		require.NoError(t, row.SetPhrases([]string{"phrase " + id}))
		require.NoError(t, row.SetExampleLogIDs(logIDs))
		require.NoError(t, manager.store.UpsertComplexitySuggestions(ctx, []logstore.ComplexitySuggestion{row}))
		sharing = append(sharing, id)
	}
	shared, err := json.Marshal(map[string]any{"examples": []map[string]string{{"tier": "SIMPLE", "text": "x"}}, "suggestion_ids": sharing})
	require.NoError(t, err)
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", string(shared))
	require.Equal(t, fasthttp.StatusAccepted, code, body)
	assert.Equal(t, []string{"shared-log-0", "shared-log-1", "shared-log-2", "shared-log-3", "own-log-0", "own-log-1"}, manager.started.FocusLogIDs)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", `{"examples":[{"tier":"SIMPLE","text":"x"}],"suggestion_ids":["missing"]}`)
	assert.Equal(t, fasthttp.StatusNotFound, code, "a staged suggestion that does not exist")
	// What the check would refuse is refused before the staged suggestions'
	// requests are read: a refusal answers as itself, not as a failed read.
	manager.started = nil
	manager.textReads = 0
	manager.textsErr = errors.New("logs down")
	manager.validateErr = routing.ErrImpactCheckSize
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples",
		`{"examples":[{"tier":"SIMPLE","text":"x"}],"suggestion_ids":["s-0"],"max_requests":-1}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, body)
	assert.Zero(t, manager.textReads, "nothing is read for a check that is refused")
	assert.Nil(t, manager.started)
	manager.textsErr, manager.validateErr = nil, nil
	for _, tc := range []struct {
		err  error
		code int
	}{
		{routing.ErrComplexitySuggestionExamplesOnly, fasthttp.StatusConflict},
		{routing.ErrComplexitySuggestionsOff, fasthttp.StatusConflict},
		{routing.ErrComplexitySuggestionWindow, fasthttp.StatusBadRequest},
		{routing.ErrImpactCheckSize, fasthttp.StatusBadRequest},
		{suggestrun.ErrInvalidPhraseTest, fasthttp.StatusBadRequest},
		{complexity.ErrNoDecisionEmbedding, fasthttp.StatusConflict},
		{routing.ErrImpactCheckJobsUnavailable, fasthttp.StatusServiceUnavailable},
		{routing.ErrDecisionRequestExecutorNotConfigured, fasthttp.StatusServiceUnavailable},
		{complexity.ErrNoCaptureStore, fasthttp.StatusServiceUnavailable},
		{routing.ErrEmbeddingRequestExecutorNotConfigured, fasthttp.StatusServiceUnavailable},
		{routing.ErrUnknownComplexityRouter, fasthttp.StatusServiceUnavailable},
		{errors.New("job store down"), fasthttp.StatusInternalServerError},
	} {
		manager.checkErr = tc.err
		code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples", `{"examples":[{"tier":"SIMPLE","text":"x"}]}`)
		assert.Equal(t, tc.code, code, "%v: %v", tc.err, body)
	}
}

// A check is read with its progress and, once it ends, its report, whose
// requests' text is read then, within the reader's scope: a request the
// reader cannot read shows no text. A check is cancelled through its router;
// another router's, or one that does not exist, is not found.
// Starting and cancelling an impact check are audited as the check's own
// events, not as edits of its router, and a refused call records nothing.
func TestComplexityImpactCheckStartAndCancelAreAudited(t *testing.T) {
	r, manager := suggestionHandler(t)
	call := func(method, uri, body string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.Header.SetMethod(method)
		req.SetRequestURI(uri)
		req.SetBodyString(body)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		r.Handler(ctx)
		return ctx
	}
	const start = "/api/routing/model-routers/decision/suggestions/impact-examples?window=24h"
	const draft = `{"examples":[{"tier":"SIMPLE","text":"Check the status of a refund"}],"max_requests":200}`

	started := call(fasthttp.MethodPost, start, draft)
	require.Equal(t, fasthttp.StatusAccepted, started.Response.StatusCode(), string(started.Response.Body()))
	change := requireSingleAuditChange(t, started, "model_routing_impact_check.started")
	assert.Equal(t, "model_routing_impact_check", change.TargetType)
	assert.Equal(t, "check-1", change.TargetID)
	assert.Contains(t, string(change.After), `"router_id":"decision"`)

	manager.check = routing.ComplexityImpactCheckRecord{ID: "check-1", Status: "running", Meta: routing.ComplexityImpactCheckMeta{RouterID: "decision"}}
	cancelled := call(fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1/cancel", "")
	require.Equal(t, fasthttp.StatusOK, cancelled.Response.StatusCode(), string(cancelled.Response.Body()))
	change = requireSingleAuditChange(t, cancelled, "model_routing_impact_check.cancelled")
	assert.Equal(t, "check-1", change.TargetID)
	assert.Contains(t, string(change.After), `"router_id":"decision"`)

	// A check that already ended is answered as it stands, but nothing was
	// cancelled, so nothing is audited.
	for _, ended := range []string{"completed", "failed", "cancelled"} {
		manager.check.Status = ended
		again := call(fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1/cancel", "")
		require.Equal(t, fasthttp.StatusOK, again.Response.StatusCode(), string(again.Response.Body()))
		assert.Empty(t, auditChanges(t, again), "cancelling a %s check changes nothing", ended)
	}

	missing := call(fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples/missing/cancel", "")
	require.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode())
	assert.Empty(t, auditChanges(t, missing), "a check that is not there is not cancelled")
	read := call(fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1", "")
	require.Equal(t, fasthttp.StatusOK, read.Response.StatusCode())
	assert.Empty(t, auditChanges(t, read), "reading a check changes nothing")
	manager.checkErr = routing.ErrImpactCheckJobsUnavailable
	refused := call(fasthttp.MethodPost, start, draft)
	require.Equal(t, fasthttp.StatusServiceUnavailable, refused.Response.StatusCode())
	assert.Empty(t, auditChanges(t, refused), "a check that was not queued is not audited")
}

func TestComplexityImpactCheckReadAndCancel(t *testing.T) {
	r, manager := suggestionHandler(t)
	manager.texts["log-a"] = "where is my refund"
	manager.texts["log-f"] = "refund for order 9"
	report := ComplexitySuggestionExamplesImpactReport{
		ComplexitySuggestionImpactReport: ComplexitySuggestionImpactReport{Requests: 80, Total: 400, ChangedCount: 2,
			Changed:   []ComplexityImpactChange{{ImpactChange: suggestrun.ImpactChange{LogID: "log-a", From: "COMPLEX", To: "SIMPLE"}}, {ImpactChange: suggestrun.ImpactChange{LogID: "log-hidden", From: "COMPLEX", To: "SIMPLE"}}},
			Attention: []ComplexityImpactAttention{}},
		Focus:           []suggestrun.TestedRequest{{LogID: "log-f", Current: suggestrun.DecisionRouting{Tier: "COMPLEX"}, With: suggestrun.DecisionRouting{Tier: "SIMPLE"}, Changed: true}},
		TestCost:        0.02,
		Unanswered:      3,
		FocusUnanswered: 1,
	}
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	completed := time.Now()
	manager.check = routing.ComplexityImpactCheckRecord{ID: "check-1", Status: "completed", CompletedAt: &completed, Meta: routing.ComplexityImpactCheckMeta{
		RouterID: "decision", MaxRequests: 80, WindowSeconds: 86400, DraftKey: "draft-7", Stage: routing.ImpactCheckStagePricing, Total: 400, ToAsk: 80, Asked: 80, Cost: 0.02, Report: encoded,
	}}

	code, body := serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "check-1", body["id"])
	assert.Equal(t, "succeeded", body["status"])
	assert.Equal(t, "draft-7", body["draft_key"])
	assert.Equal(t, 80.0, body["asked"])
	assert.Equal(t, 80.0, body["to_ask"])
	got := body["report"].(map[string]any)
	assert.Equal(t, 400.0, got["total"])
	assert.Equal(t, 3.0, got["unanswered"], "sampled requests the decision model did not answer")
	assert.Equal(t, 1.0, got["focus_unanswered"], "staged requests the decision model did not answer")
	changed := got["changed"].([]any)
	assert.Equal(t, "where is my refund", changed[0].(map[string]any)["text"], "text is read when the report is")
	assert.Nil(t, changed[1].(map[string]any)["text"], "a request the reader cannot read shows none")
	assert.Equal(t, "refund for order 9", got["focus"].([]any)[0].(map[string]any)["text"])

	for status, want := range map[string]string{"pending": "queued", "running": "running", "failed": "failed", "cancelled": "cancelled"} {
		manager.check.Status, manager.check.Meta.Report = status, nil
		code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1", "")
		require.Equal(t, fasthttp.StatusOK, code, body)
		assert.Equal(t, want, body["status"])
		assert.Nil(t, body["report"], "no report before a check ends")
	}
	manager.check.Status, manager.check.LastError, manager.check.Meta.Error = "failed", "decision model down", ""
	_, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1", "")
	assert.Equal(t, "decision model down", body["error"], "the job's error when the check recorded none")

	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/default/suggestions/impact-examples/check-1", "")
	assert.Equal(t, fasthttp.StatusNotFound, code, "another router's check")
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/missing", "")
	assert.Equal(t, fasthttp.StatusNotFound, code)

	manager.check.Status = "cancelled"
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1/cancel", "")
	require.Equal(t, fasthttp.StatusOK, code, body)
	assert.Equal(t, "cancelled", body["status"])
	assert.Equal(t, []string{"check-1"}, manager.checkCancels)
	code, _ = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/suggestions/impact-examples/check-1/cancel", "")
	assert.Equal(t, fasthttp.StatusNotFound, code)
	manager.checkErr = routing.ErrImpactCheckJobsUnavailable
	code, _ = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/impact-examples/check-1", "")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, code)

	// A conditional router has no classifier, so it has no checks to read or
	// cancel; an unknown router has none either.
	for _, path := range []string{"/api/routing/model-routers/flows/suggestions/impact-examples/chk-1", "/api/routing/model-routers/flows/suggestions/impact-examples/chk-1/cancel"} {
		method := fasthttp.MethodGet
		if strings.HasSuffix(path, "/cancel") {
			method = fasthttp.MethodPost
		}
		code, body := serve(t, r, method, path, "")
		assert.Equal(t, fasthttp.StatusBadRequest, code, "%s %s: %v", method, path, body)
		code, _ = serve(t, r, method, strings.Replace(path, "/flows/", "/nowhere/", 1), "")
		assert.Equal(t, fasthttp.StatusNotFound, code, "%s %s on an unknown router", method, path)
	}
}

// A decision-model router's suggestions are examples: accepting adds them to
// its decision guidance (a tier never edited keeping its shipped examples),
// not to the phrase bank; an impact replay is refused before the draft is
// built, since a phrase bank has nothing to say about it; and a run or
// estimate the router cannot make yet answers as the rest of the API does.
func TestComplexitySuggestionsForADecisionRouter(t *testing.T) {
	r, manager := suggestionHandler(t)
	code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/phrases",
		`{"phrases":{"SIMPLE":["Check the status of a refund"],"COMPLEX":["Plan a migration across several services"]}}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	saved := body["router"].(map[string]any)
	criteria := saved["decision"].(map[string]any)["criteria"].(map[string]any)
	assert.Equal(t, []any{"Answer a direct everyday question", "Check the status of a refund"}, criteria["SIMPLE"].(map[string]any)["examples"])
	complexExamples := criteria["COMPLEX"].(map[string]any)["examples"].([]any)
	assert.Len(t, complexExamples, len(configstore.DefaultComplexityDecisionGuidance().Criteria["COMPLEX"].Examples)+1, "the shipped examples are kept")
	assert.Equal(t, "Plan a migration across several services", complexExamples[len(complexExamples)-1])
	assert.Equal(t, []any{"say hello"}, saved["keywords"].(map[string]any)["simple_keywords"], "the phrase bank is untouched")
	assert.Equal(t, 1, manager.reloads["decision"])

	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/phrases", `{"phrases":{"MEDIUM":["Check the status of a refund"]}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, "an example another tier has: %v", body)

	// Signals go to the tiers' signals, beside the examples, with or without
	// examples, and the response says what they did; a semantic router has
	// none to take.
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/phrases",
		`{"signals":{"MEDIUM":["Weigh a few dependent steps"]}}`)
	require.Equal(t, fasthttp.StatusOK, code, body)
	medium := body["router"].(map[string]any)["decision"].(map[string]any)["criteria"].(map[string]any)["MEDIUM"].(map[string]any)
	assert.Contains(t, medium["signals"], "Weigh a few dependent steps")
	assert.Equal(t, map[string]any{"MEDIUM": []any{"Weigh a few dependent steps"}}, body["signals"].(map[string]any)["added"])
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/default/phrases",
		`{"phrases":{},"signals":{"SIMPLE":["x"]}}`)
	assert.Equal(t, fasthttp.StatusBadRequest, code, body)
	assert.Contains(t, errorText(body), "only a decision-model router has signals")

	manager.impactErr = nil
	manager.draft = nil
	code, body = serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/impact", `{"phrases":{"SIMPLE":["x"]}}`)
	assert.Equal(t, fasthttp.StatusConflict, code, body)
	assert.Contains(t, errorText(body), "for semantic routers")
	assert.Nil(t, manager.draft, "the replay is never asked for")

	for _, tc := range []struct {
		err  error
		code int
	}{
		{complexity.ErrNoDecisionEmbedding, fasthttp.StatusConflict},
		{routing.ErrEmbeddingRequestExecutorNotConfigured, fasthttp.StatusServiceUnavailable},
		{routing.ErrComplexitySuggestionsClassifier, fasthttp.StatusConflict},
	} {
		manager.runErr, manager.estimateErr = tc.err, tc.err
		code, body := serve(t, r, fasthttp.MethodPost, "/api/routing/model-routers/decision/suggestions/runs", "")
		assert.Equal(t, tc.code, code, "run: %v: %v", tc.err, body)
		code, body = serve(t, r, fasthttp.MethodGet, "/api/routing/model-routers/decision/suggestions/runs/estimate", "")
		assert.Equal(t, tc.code, code, "estimate: %v: %v", tc.err, body)
	}
}
