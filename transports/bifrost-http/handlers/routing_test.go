package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

type mockRoutingManager struct {
	RoutingManager
	// store, when set, is what a reload re-reads the complexity settings from, as the server's
	// reload re-reads the record.
	store          configstore.ConfigStore
	reloadedConfig *complexity.AnalyzerConfig
	reloadCalls    int
	reloadErr      error
	retryStatus    complexity.SemanticStatusInfo
	retryStarted   bool
	retryErr       error
}

func (m *mockRoutingManager) ValidateComplexityAnalyzerConfig(_ context.Context, _ *complexity.AnalyzerConfig) error {
	return nil
}

func (m *mockRoutingManager) GetComplexitySemanticStatus(_ context.Context) (complexity.SemanticStatusInfo, error) {
	return complexity.SemanticStatusInfo{State: complexity.SemanticStatusDisabled}, nil
}

// RetryComplexitySemanticWarmup records a retry request for routing handler tests.
func (m *mockRoutingManager) RetryComplexitySemanticWarmup(_ context.Context) (complexity.SemanticStatusInfo, bool, error) {
	return m.retryStatus, m.retryStarted, m.retryErr
}

func (m *mockRoutingManager) GetComplexityLLMStatus(_ context.Context) (complexity.LLMStatusInfo, error) {
	return complexity.LLMStatusInfo{State: complexity.LLMStatusDisabled}, nil
}

// ReloadComplexityAnalyzerConfig counts the reload and records the stored settings it re-reads,
// failing with reloadErr when set.
func (m *mockRoutingManager) ReloadComplexityAnalyzerConfig(ctx context.Context, _ ...livestore.RefreshOption) error {
	m.reloadCalls++
	if m.reloadErr != nil {
		return m.reloadErr
	}
	if m.store != nil {
		stored, err := m.store.GetComplexityAnalyzerConfig(ctx)
		if err != nil {
			return err
		}
		m.reloadedConfig = stored
	}
	return nil
}

func (m *mockRoutingManager) ReloadRoutingRule(_ context.Context, _ string, opts ...livestore.RefreshOption) error {
	return nil
}

func testComplexityAnalyzerPayload(t *testing.T, cfg complexity.AnalyzerConfig) string {
	t.Helper()
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal complexity analyzer config: %v", err)
	}
	return string(body)
}

// unreachableConfigStore fails the complexity read the way an unreachable
// database does, and delegates everything else. The embedded interface is nil,
// so any other call panics rather than quietly returning a zero value.
type unreachableConfigStore struct {
	configstore.ConfigStore
}

func (unreachableConfigStore) GetComplexityAnalyzerConfig(context.Context) (*configstore.ComplexityAnalyzerConfig, error) {
	return nil, errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")
}

// TestComplexityAnalyzerConfigGetDegradesOnUnreadableConfig covers a stored
// config this version cannot parse — after a rollback, for instance. The
// analyzer has already fallen back to defaults for the same reason, logging a
// warning, so the page must show what is actually running instead of failing.
func TestComplexityAnalyzerConfigGetDegradesOnUnreadableConfig(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)

	// Well-formed JSON, but the boundaries are out of order, so it fails
	// validation on the way out of the store.
	require.NoError(t, store.UpdateConfig(context.Background(), &tables.TableGovernanceConfig{
		Key:   tables.ConfigComplexityAnalyzerConfigKey,
		Value: `{"tier_boundaries":{"simple_medium":0.9,"medium_complex":0.1}}`,
	}))

	_, err := store.GetComplexityAnalyzerConfig(context.Background())
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable,
		"the store must mark this as unreadable, not as an infrastructure failure")

	handler := &RoutingHandler{configStore: store, manager: &mockRoutingManager{}}
	ctx := newTestRequestCtx("")
	handler.getComplexityAnalyzerConfig(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(),
		"an unreadable stored config must not take the page down: %s", string(ctx.Response.Body()))

	var resp complexity.AnalyzerConfig
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	require.Equal(t, complexity.DefaultTierBoundaries(), resp.TierBoundaries)
}

// TestComplexityAnalyzerConfigGetStillFailsWhenStoreUnreachable is the other
// half: defaults are only correct when the config is unreadable. Serving them
// when the store is down would report a broken installation as a working one.
func TestComplexityAnalyzerConfigGetStillFailsWhenStoreUnreachable(t *testing.T) {
	SetLogger(&mockLogger{})
	handler := &RoutingHandler{
		configStore: unreachableConfigStore{},
		manager:     &mockRoutingManager{},
	}

	ctx := newTestRequestCtx("")
	handler.getComplexityAnalyzerConfig(ctx)

	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(),
		"an unreachable store must surface as an error, not as defaults")
}

func TestComplexityAnalyzerConfigGetReturnsDefaultsWhenUnset(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &RoutingHandler{
		configStore: store,
		manager:     &mockRoutingManager{},
	}

	ctx := newTestRequestCtx("")
	handler.getComplexityAnalyzerConfig(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp complexity.AnalyzerConfig
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.TierBoundaries != complexity.DefaultTierBoundaries() {
		t.Fatalf("expected default boundaries, got %+v", resp.TierBoundaries)
	}
	if len(resp.Keywords.MediumKeywords) == 0 {
		t.Fatalf("expected default medium keywords")
	}
}

// TestRetryComplexitySemanticWarmup verifies the retry endpoint accepts only a
// failed classifier retry and returns the new asynchronous warmup state.
func TestRetryComplexitySemanticWarmup(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Run("accepts a failed warmup", func(t *testing.T) {
		handler := &RoutingHandler{
			configStore: setupPricingOverrideHandlerStore(t),
			manager: &mockRoutingManager{
				retryStarted: true,
				retryStatus:  complexity.SemanticStatusInfo{State: complexity.SemanticStatusWarming, Total: 3},
			},
		}
		ctx := newTestRequestCtx("")

		handler.retryComplexitySemanticWarmup(ctx)

		require.Equal(t, fasthttp.StatusAccepted, ctx.Response.StatusCode())
		var status complexity.SemanticStatusInfo
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &status))
		require.Equal(t, complexity.SemanticStatusWarming, status.State)
	})

	t.Run("rejects a non-failed warmup", func(t *testing.T) {
		handler := &RoutingHandler{
			configStore: setupPricingOverrideHandlerStore(t),
			manager:     &mockRoutingManager{retryStatus: complexity.SemanticStatusInfo{State: complexity.SemanticStatusReady}},
		}
		ctx := newTestRequestCtx("")

		handler.retryComplexitySemanticWarmup(ctx)

		require.Equal(t, fasthttp.StatusConflict, ctx.Response.StatusCode())
	})
}

// Phrase suggestions are a model router's. A suggestions block stored on the
// complexity config before they moved to routers is not served, so a client
// that saves back what it read is not refused; one sent is refused, and
// nothing is saved or reloaded.
func TestComplexityAnalyzerConfigSuggestionsAreRoutersOnly(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &mockRoutingManager{}
	handler := &RoutingHandler{configStore: store, manager: manager}

	stored := complexity.DefaultAnalyzerConfig()
	stored.Semantic = &complexity.SemanticConfig{Provider: "openai", EmbeddingModel: "text-embedding-3-small"}
	stored.Suggestions = &configstore.ComplexitySuggestionsConfig{Enabled: true, Provider: "openai", Model: "gpt-5"}
	require.NoError(t, store.UpdateComplexityAnalyzerConfig(context.Background(), &stored))

	get := newTestRequestCtx("")
	handler.getComplexityAnalyzerConfig(get)
	require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode(), string(get.Response.Body()))
	var served map[string]any
	require.NoError(t, json.Unmarshal(get.Response.Body(), &served))
	assert.NotContains(t, served, "suggestions")
	assert.Contains(t, served, "semantic", "the rest of the stored config is served")

	for _, suggestions := range []*configstore.ComplexitySuggestionsConfig{{Enabled: true, Provider: "openai", Model: "gpt-5"}, {Enabled: false}} {
		body := stored
		body.Suggestions = suggestions
		put := newTestRequestCtx(testComplexityAnalyzerPayload(t, body))
		handler.updateComplexityAnalyzerConfig(put)
		assert.Equal(t, fasthttp.StatusBadRequest, put.Response.StatusCode(), string(put.Response.Body()))
		assert.Contains(t, string(put.Response.Body()), "per model router")
	}
	assert.Zero(t, manager.reloadCalls, "a refused save reloads nothing")
}

func TestComplexityAnalyzerConfigPutPersistsAndReloads(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &mockRoutingManager{store: store}
	handler := &RoutingHandler{
		configStore: store,
		manager:     manager,
	}

	cfg := complexity.DefaultAnalyzerConfig()
	cfg.TierBoundaries.SimpleMedium = 0.12
	cfg.TierBoundaries.MediumComplex = 0.34
	cfg.Keywords.MediumKeywords = []string{" Function ", "api", "API"}
	cfg.Semantic = &complexity.SemanticConfig{
		Provider:       "openai",
		EmbeddingModel: "text-embedding-3-small",
		MinSimilarity:  0.65,
	}
	cfg.Session = &complexity.SessionConfig{Enabled: true}

	ctx := newTestRequestCtx(testComplexityAnalyzerPayload(t, cfg))
	handler.updateComplexityAnalyzerConfig(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if manager.reloadCalls != 1 {
		t.Fatalf("expected one reload, got %d", manager.reloadCalls)
	}
	if manager.reloadedConfig == nil || manager.reloadedConfig.TierBoundaries.MediumComplex != 0.34 {
		t.Fatalf("expected reload with normalized config, got %+v", manager.reloadedConfig)
	}

	stored, err := store.GetComplexityAnalyzerConfig(context.Background())
	if err != nil {
		t.Fatalf("get stored config: %v", err)
	}
	if stored == nil || len(stored.Keywords.MediumKeywords) != 2 {
		t.Fatalf("expected normalized stored keywords, got %+v", stored)
	}
	if stored.Semantic == nil || stored.Semantic.MinSimilarity != 0.65 {
		t.Fatalf("expected semantic threshold to persist, got %+v", stored.Semantic)
	}
	if stored.Session == nil || !stored.Session.Enabled {
		t.Fatalf("expected enabled session config to persist, got %+v", stored.Session)
	}
}

// TestComplexityAnalyzerConfigPutPersistsDecision verifies the API accepts and stores the decision-model classifier payload.
func TestComplexityAnalyzerConfigPutPersistsDecision(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &mockRoutingManager{}
	handler := &RoutingHandler{configStore: store, manager: manager}

	cfg := complexity.DefaultAnalyzerConfig()
	cfg.Classifier = complexity.ClassifierDecision
	count := 1
	cfg.Decision = &complexity.DecisionConfig{PreviousMessageCount: &count, Timeout: 400 * time.Millisecond, MinConfidence: 0.7}
	ctx := newTestRequestCtx(testComplexityAnalyzerPayload(t, cfg))
	handler.updateComplexityAnalyzerConfig(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	stored, err := store.GetComplexityAnalyzerConfig(context.Background())
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, complexity.ClassifierDecision, stored.Classifier)
	require.NotNil(t, stored.Decision)
	require.NotNil(t, stored.Decision.PreviousMessageCount)
	require.Equal(t, 1, *stored.Decision.PreviousMessageCount)
	require.Equal(t, 400*time.Millisecond, stored.Decision.Timeout)
	require.Equal(t, 0.7, stored.Decision.MinConfidence)
	require.Equal(t, 1, manager.reloadCalls)
}

func TestComplexityAnalyzerConfigPutRejectsInvalidPayloads(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &RoutingHandler{
		configStore: store,
		manager:     &mockRoutingManager{},
	}

	valid := complexity.DefaultAnalyzerConfig()
	validBody := testComplexityAnalyzerPayload(t, valid)
	invalidBoundaries := valid
	invalidBoundaries.TierBoundaries.MediumComplex = invalidBoundaries.TierBoundaries.SimpleMedium
	emptyKeywords := valid
	emptyKeywords.Keywords.MediumKeywords = nil
	tooManyPhrases := valid
	tooManyPhrases.Semantic = &complexity.SemanticConfig{
		Provider:       "openai",
		EmbeddingModel: "text-embedding-3-small",
	}
	tooManyPhrases.Keywords.SimpleKeywords = make([]string, configstore.MaxComplexitySemanticPhrases-1)
	for index := range tooManyPhrases.Keywords.SimpleKeywords {
		tooManyPhrases.Keywords.SimpleKeywords[index] = fmt.Sprintf("simple-%d", index)
	}
	tooManyPhrases.Keywords.MediumKeywords = []string{"medium"}
	tooManyPhrases.Keywords.ComplexKeywords = []string{"complex"}

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "unknown field", body: strings.TrimSuffix(validBody, "}") + `,"extra":true}`, want: "Invalid request payload"},
		{name: "multiple json values", body: validBody + `{}`, want: "multiple JSON values"},
		{name: "invalid boundaries", body: testComplexityAnalyzerPayload(t, invalidBoundaries), want: "tier boundaries"},
		{name: "empty keywords", body: testComplexityAnalyzerPayload(t, emptyKeywords), want: "keyword lists must be non-empty"},
		{name: "too many semantic phrases", body: testComplexityAnalyzerPayload(t, tooManyPhrases), want: "contains 751 phrases"},
		{name: "decision min_confidence out of range", body: `{"classifier":"decision","keywords":{"simple_keywords":["simple"],"medium_keywords":["medium"],"complex_keywords":["complex"]},"decision":{"min_confidence":1.5}}`, want: "decision min_confidence must be between 0 and 1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newTestRequestCtx(tt.body)
			handler.updateComplexityAnalyzerConfig(ctx)
			if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
				t.Fatalf("expected status 400, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
			}
			if !strings.Contains(string(ctx.Response.Body()), tt.want) {
				t.Fatalf("expected response to contain %q, got %s", tt.want, string(ctx.Response.Body()))
			}
		})
	}
}

func TestComplexityAnalyzerConfigResetPersistsDefaultsAndReloads(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &mockRoutingManager{store: store}
	handler := &RoutingHandler{
		configStore: store,
		manager:     manager,
	}

	custom := complexity.DefaultAnalyzerConfig()
	custom.TierBoundaries.MediumComplex = 0.55
	custom.Keywords.MediumKeywords = []string{"summarize this document"}
	// Seeded because reset must not touch it: the embedding block is deployment
	// configuration, and losing it takes the classifier down rather than
	// restoring phrases. Without it here the endpoint could wipe the block and
	// this test would still pass.
	custom.Semantic = &complexity.SemanticConfig{
		Provider:       "openai",
		EmbeddingModel: "text-embedding-3-small",
		MinSimilarity:  0.42,
		VectorStore:    "vector_store",
	}
	// The llm fallback block is deployment configuration for the same reason:
	// its prompt is the operator's own text, so reset must restore the shipped
	// phrase lists, not a prompt someone wrote.
	custom.LLM = &complexity.LLMConfig{
		Provider:            "openai",
		Model:               "gpt-4.1-mini",
		Timeout:             3 * time.Second,
		Prompt:              "route legal work to COMPLEX",
		MessageHistoryCount: 4,
		CountTowardBudgets:  true,
	}
	if err := store.UpdateComplexityAnalyzerConfig(context.Background(), &custom); err != nil {
		t.Fatalf("seed custom config: %v", err)
	}

	ctx := newTestRequestCtx("")
	handler.resetComplexityAnalyzerConfig(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if manager.reloadCalls != 1 {
		t.Fatalf("expected one reload, got %d", manager.reloadCalls)
	}
	stored, err := store.GetComplexityAnalyzerConfig(context.Background())
	if err != nil {
		t.Fatalf("get stored config: %v", err)
	}
	if stored == nil || stored.TierBoundaries != complexity.DefaultTierBoundaries() {
		t.Fatalf("expected stored defaults, got %+v", stored)
	}
	defaultMedium := complexity.DefaultAnalyzerConfig().Keywords.MediumKeywords
	if len(stored.Keywords.MediumKeywords) != len(defaultMedium) {
		t.Fatalf("expected default medium keywords, got %+v", stored.Keywords.MediumKeywords)
	}
	if stored.Semantic == nil {
		t.Fatalf("expected the embedding config to survive reset, got %+v", stored)
	}
	if stored.Semantic.Provider != "openai" || stored.Semantic.EmbeddingModel != "text-embedding-3-small" {
		t.Fatalf("expected the embedding provider and model to survive reset, got %+v", stored.Semantic)
	}
	if stored.Semantic.VectorStore != "vector_store" || stored.Semantic.MinSimilarity != 0.42 {
		t.Fatalf("expected the storage selection and similarity floor to survive reset, got %+v", stored.Semantic)
	}
	if stored.LLM == nil {
		t.Fatalf("expected the llm fallback config to survive reset, got %+v", stored)
	}
	if stored.LLM.Provider != "openai" || stored.LLM.Model != "gpt-4.1-mini" || stored.LLM.Timeout != 3*time.Second {
		t.Fatalf("expected the llm provider, model, and timeout to survive reset, got %+v", stored.LLM)
	}
	if stored.LLM.Prompt != "route legal work to COMPLEX" || stored.LLM.MessageHistoryCount != 4 {
		t.Fatalf("expected the operator's classifier prompt and history window to survive reset, got %+v", stored.LLM)
	}
	// Asserted separately because its zero value is a legal setting: a dropped
	// flag reads as a deliberate "don't bill classifications", not as loss.
	if !stored.LLM.CountTowardBudgets {
		t.Fatalf("expected the llm budget attribution flag to survive reset, got %+v", stored.LLM)
	}

	// The reload and the response body carry the same record: the plugin
	// reconfigures from one and the configuration UI reseeds its form from the
	// other, so an embedding block missing from either reads as "unconfigured"
	// until the next restart or refetch.
	if manager.reloadedConfig == nil || manager.reloadedConfig.Semantic == nil || manager.reloadedConfig.LLM == nil {
		t.Fatalf("expected reload with the embedding and llm config retained, got %+v", manager.reloadedConfig)
	}
	var resp complexity.AnalyzerConfig
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Semantic == nil || resp.Semantic.EmbeddingModel != "text-embedding-3-small" {
		t.Fatalf("expected the response to carry the embedding config, got %+v", resp.Semantic)
	}
	if resp.LLM == nil || resp.LLM.Model != "gpt-4.1-mini" {
		t.Fatalf("expected the response to carry the llm fallback config, got %+v", resp.LLM)
	}
	if resp.TierBoundaries != complexity.DefaultTierBoundaries() {
		t.Fatalf("expected the response to carry default boundaries, got %+v", resp.TierBoundaries)
	}
}

// TestComplexityAnalyzerConfigResetReportsReloadFailure pins what a failed in-memory reload
// leaves behind. The reset is already committed at that point and is deliberately not rolled
// back, matching the update handler, because a compensating write can fail the same way the
// first one did. The operator gets the persisted state and the shared saved-but-not-loaded
// answer instead.
func TestComplexityAnalyzerConfigResetReportsReloadFailure(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &mockRoutingManager{reloadErr: errors.New("plugin is not wired")}
	handler := &RoutingHandler{
		configStore: store,
		manager:     manager,
	}

	custom := complexity.DefaultAnalyzerConfig()
	custom.TierBoundaries.MediumComplex = 0.55
	custom.Semantic = &complexity.SemanticConfig{
		Provider:       "openai",
		EmbeddingModel: "text-embedding-3-small",
	}
	if err := store.UpdateComplexityAnalyzerConfig(context.Background(), &custom); err != nil {
		t.Fatalf("seed custom config: %v", err)
	}

	ctx := newTestRequestCtx("")
	handler.resetComplexityAnalyzerConfig(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	requireSavedNotLoaded(t, ctx, "Complexity analyzer config reset")

	// The write landed before the reload was attempted, so the stored record is the reset one
	// and the embedding block it preserves is still intact.
	stored, err := store.GetComplexityAnalyzerConfig(context.Background())
	if err != nil {
		t.Fatalf("get stored config: %v", err)
	}
	if stored == nil || stored.TierBoundaries != complexity.DefaultTierBoundaries() {
		t.Fatalf("expected the reset to stay persisted, got %+v", stored)
	}
	if stored.Semantic == nil || stored.Semantic.EmbeddingModel != "text-embedding-3-small" {
		t.Fatalf("expected the embedding config to survive a failed reload, got %+v", stored.Semantic)
	}
}

// TestRoutingRoutesServeCanonicalAndLegacyPaths pins the backwards-compatibility contract:
// every routing endpoint answers on both its /api/routing path and the /api/governance path
// it shipped under before routing became its own plugin, and each pair resolves to the same
// handler so the two can never drift.
func TestRoutingRoutesServeCanonicalAndLegacyPaths(t *testing.T) {
	r := router.New()
	h := &RoutingHandler{}
	h.RegisterRoutes(r)

	pairs := []struct {
		method    string
		canonical string
		legacy    string
	}{
		{fasthttp.MethodGet, "/api/routing/rules", "/api/governance/routing-rules"},
		{fasthttp.MethodPost, "/api/routing/rules", "/api/governance/routing-rules"},
		{fasthttp.MethodGet, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}"},
		{fasthttp.MethodPut, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}"},
		{fasthttp.MethodDelete, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}"},
		{fasthttp.MethodGet, "/api/routing/complexity-analyzer-config", "/api/governance/complexity-analyzer-config"},
		{fasthttp.MethodPut, "/api/routing/complexity-analyzer-config", "/api/governance/complexity-analyzer-config"},
		{fasthttp.MethodPost, "/api/routing/complexity-analyzer-config/reset", "/api/governance/complexity-analyzer-config/reset"},
	}

	for _, pair := range pairs {
		for _, path := range []string{pair.canonical, pair.legacy} {
			if got := countRegisteredRoute(r, pair.method, path); got != 1 {
				t.Fatalf("%s %s registrations = %d, want 1", pair.method, path, got)
			}
		}
	}
}

// reloadRecordingRoutingManager accepts rule reloads so the CRUD handlers can run end to end.
type reloadRecordingRoutingManager struct {
	RoutingManager
	reloaded []string
}

func (m *reloadRecordingRoutingManager) ReloadRoutingRule(_ context.Context, id string, opts ...livestore.RefreshOption) error {
	m.reloaded = append(m.reloaded, id)
	return nil
}

// ruleFallbacksJSON returns the "fallbacks" array of a handler response exactly as the client sees it.
func ruleFallbacksJSON(t *testing.T, ctx *fasthttp.RequestCtx) string {
	t.Helper()
	require.Less(t, ctx.Response.StatusCode(), 300, "unexpected status: %s", string(ctx.Response.Body()))
	var resp struct {
		Rule struct {
			ID        string          `json:"id"`
			Fallbacks json.RawMessage `json:"fallbacks"`
		} `json:"rule"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	if len(resp.Rule.Fallbacks) == 0 {
		return ""
	}
	return string(resp.Rule.Fallbacks)
}

// TestRoutingRuleFallbacksRoundTrip pins the fallbacks a client sends, reads back and edits through
// the routing rule API: both forms survive create, GET and the stored column; a PUT without
// fallbacks keeps them, a PUT with fallbacks replaces them, an empty list clears them, and an
// invalid PUT leaves them untouched.
func TestRoutingRuleFallbacksRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &reloadRecordingRoutingManager{}
	handler := &RoutingHandler{configStore: store, manager: manager}

	created := `["anthropic/claude-sonnet-4","azure/",{"provider":"vertex","model":"gemini-2.5-pro","key_id":"k-1"},{"provider":"groq","model":"llama-3.1-8b-instant"},{"provider":"bedrock","model":"","key_id":"k-2"}]`
	// An unpinned object is normalized to its legacy string; everything else comes back as sent.
	wantCreated := `["anthropic/claude-sonnet-4","azure/",{"provider":"vertex","model":"gemini-2.5-pro","key_id":"k-1"},"groq/llama-3.1-8b-instant",{"provider":"bedrock","model":"","key_id":"k-2"}]`

	createCtx := newTestRequestCtx(`{"name":"fb-roundtrip","cel_expression":"model == \"gpt-4o\"","targets":[{"provider":"openai","weight":1}],"fallbacks":` + created + `}`)
	handler.createRoutingRule(createCtx)
	require.JSONEq(t, wantCreated, ruleFallbacksJSON(t, createCtx))
	var createResp struct {
		Rule struct {
			ID string `json:"id"`
		} `json:"rule"`
	}
	require.NoError(t, json.Unmarshal(createCtx.Response.Body(), &createResp))
	ruleID := createResp.Rule.ID
	require.Equal(t, []string{ruleID}, manager.reloaded)

	get := func() string {
		ctx := newTestRequestCtx("")
		ctx.SetUserValue("rule_id", ruleID)
		handler.getRoutingRule(ctx)
		return ruleFallbacksJSON(t, ctx)
	}
	put := func(body string) *fasthttp.RequestCtx {
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("rule_id", ruleID)
		handler.updateRoutingRule(ctx)
		return ctx
	}
	storedColumn := func() string {
		rule, err := store.GetRoutingRule(context.Background(), ruleID)
		require.NoError(t, err)
		if rule.Fallbacks == nil {
			return ""
		}
		return *rule.Fallbacks
	}

	require.Equal(t, wantCreated, get(), "GET must return the fallbacks byte-for-byte")
	require.Equal(t, wantCreated, storedColumn(), "the stored column must hold the same bytes")

	t.Run("PUT without fallbacks keeps them", func(t *testing.T) {
		ctx := put(`{"description":"renamed"}`)
		require.Equal(t, wantCreated, ruleFallbacksJSON(t, ctx))
		require.Equal(t, wantCreated, get())
	})

	t.Run("invalid PUT is rejected and leaves them untouched", func(t *testing.T) {
		for _, body := range []string{
			`{"fallbacks":["gpt-4o"]}`,
			`{"fallbacks":[{"key_id":"k-1"}]}`,
			`{"fallbacks":[{"provider":"vertex","provider_key_name":"prod"}]}`,
			`{"fallbacks":[""]}`,
			`{"fallbacks":[null]}`,
		} {
			ctx := put(body)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%s: %s", body, string(ctx.Response.Body()))
			require.Equal(t, wantCreated, get(), "%s changed the stored fallbacks", body)
		}
	})

	t.Run("PUT with fallbacks replaces them", func(t *testing.T) {
		replaced := `[{"provider":"anthropic","model":"claude-sonnet-4","key_id":"k-3"},"openai/gpt-4o-mini"]`
		ctx := put(`{"fallbacks":` + replaced + `}`)
		require.Equal(t, replaced, ruleFallbacksJSON(t, ctx))
		require.Equal(t, replaced, get())
		require.Equal(t, replaced, storedColumn())
	})

	t.Run("PUT with an empty list clears them", func(t *testing.T) {
		ctx := put(`{"fallbacks":[]}`)
		require.Equal(t, "", ruleFallbacksJSON(t, ctx))
		require.Equal(t, "", get())
		require.Equal(t, "", storedColumn())
	})
}

// TestCreateRoutingRuleRejectsInvalidFallbacks pins that a create with a bad fallback returns 400
// and stores nothing.
func TestCreateRoutingRuleRejectsInvalidFallbacks(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &reloadRecordingRoutingManager{}
	handler := &RoutingHandler{configStore: store, manager: manager}

	for _, fallbacks := range []string{
		`["gpt-4o"]`,
		`["meta-llama/Llama-3.1-8B"]`,
		`[""]`,
		`[{"key_id":"k-1"}]`,
		`[{"provider":"vertex","provider_key_name":"prod"}]`,
		`[{"provider":"unregistered","model":"claude-sonnet-5","key_id":"k-1"}]`,
		`[{"provider":" ","model":"claude-sonnet-5"}]`,
		`[1]`,
	} {
		t.Run(fallbacks, func(t *testing.T) {
			ctx := newTestRequestCtx(`{"name":"bad-fb","cel_expression":"true","targets":[{"provider":"openai","weight":1}],"fallbacks":` + fallbacks + `}`)
			handler.createRoutingRule(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		})
	}
	rules, err := store.GetRoutingRules(context.Background())
	require.NoError(t, err)
	require.Empty(t, rules, "a rejected create must not store a rule")
	require.Empty(t, manager.reloaded)
}

// TestRoutingRuleDuplicatePriorityIsAConflict pins that a create or update colliding with another
// rule's priority in the same scope answers 409 naming the priority, not a 500, and changes nothing.
func TestRoutingRuleDuplicatePriorityIsAConflict(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &reloadRecordingRoutingManager{}
	handler := &RoutingHandler{configStore: store, manager: manager}

	create := func(t *testing.T, name string, priority int) *fasthttp.RequestCtx {
		t.Helper()
		ctx := newTestRequestCtx(fmt.Sprintf(`{"name":%q,"cel_expression":"true","targets":[{"provider":"openai","weight":1}],"priority":%d}`, name, priority))
		handler.createRoutingRule(ctx)
		return ctx
	}
	ruleID := func(t *testing.T, ctx *fasthttp.RequestCtx) string {
		t.Helper()
		var resp struct {
			Rule tables.TableRoutingRule `json:"rule"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		require.NotEmpty(t, resp.Rule.ID)
		return resp.Rule.ID
	}

	first := create(t, "first", 3)
	require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode(), string(first.Response.Body()))

	dup := create(t, "duplicate", 3)
	require.Equal(t, fasthttp.StatusConflict, dup.Response.StatusCode(), string(dup.Response.Body()))
	require.Contains(t, string(dup.Response.Body()), "priority 3 already exists")

	other := create(t, "other", 4)
	require.Equal(t, fasthttp.StatusOK, other.Response.StatusCode(), string(other.Response.Body()))
	otherID := ruleID(t, other)

	put := newTestRequestCtx(`{"priority":3}`)
	put.SetUserValue("rule_id", otherID)
	handler.updateRoutingRule(put)
	require.Equal(t, fasthttp.StatusConflict, put.Response.StatusCode(), string(put.Response.Body()))
	require.Contains(t, string(put.Response.Body()), "priority 3 already exists")

	rules, err := store.GetRoutingRules(context.Background())
	require.NoError(t, err)
	require.Len(t, rules, 2, "a conflicting create must not store a rule")
	for _, r := range rules {
		if r.ID == otherID {
			require.Equal(t, 4, r.Priority, "a conflicting update must not change the stored priority")
		}
	}
	require.Equal(t, []string{ruleID(t, first), otherID}, manager.reloaded, "only accepted writes reload the rule")

	// A scoped rule reusing another's name in the same scope conflicts on the name, not the
	// priority: still a 409, but advice to change the priority could not resolve it.
	require.NoError(t, store.CreateTeam(context.Background(), &tables.TableTeam{ID: "team-1", Name: "Team 1"}))
	scoped := func(t *testing.T, name string, priority int) *fasthttp.RequestCtx {
		t.Helper()
		ctx := newTestRequestCtx(fmt.Sprintf(`{"name":%q,"cel_expression":"true","targets":[{"provider":"openai","weight":1}],"priority":%d,"scope":"team","scope_id":"team-1"}`, name, priority))
		handler.createRoutingRule(ctx)
		return ctx
	}
	named := scoped(t, "team rule", 10)
	require.Equal(t, fasthttp.StatusOK, named.Response.StatusCode(), string(named.Response.Body()))
	sameName := scoped(t, "team rule", 11)
	require.Equal(t, fasthttp.StatusConflict, sameName.Response.StatusCode(), string(sameName.Response.Body()))
	require.NotContains(t, string(sameName.Response.Body()), "priority", "a name conflict must not be blamed on the priority")

	renamed := scoped(t, "another team rule", 12)
	require.Equal(t, fasthttp.StatusOK, renamed.Response.StatusCode(), string(renamed.Response.Body()))
	rename := newTestRequestCtx(`{"name":"team rule"}`)
	rename.SetUserValue("rule_id", ruleID(t, renamed))
	handler.updateRoutingRule(rename)
	require.Equal(t, fasthttp.StatusConflict, rename.Response.StatusCode(), string(rename.Response.Body()))
	require.NotContains(t, string(rename.Response.Body()), "priority", "a name conflict must not be blamed on the priority")
}

// TestRoutingTargetTTFTTimeoutValidation pins a target's ttft_timeout_ms on
// create and update: 1..300000 is stored, 0 means "off", targets are replaced
// wholesale on update so omitting it there clears it, and anything else is a 400.
func TestRoutingTargetTTFTTimeoutValidation(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &RoutingHandler{configStore: store, manager: &mockRoutingManager{}}

	targets := func(ttft string) string {
		return fmt.Sprintf(`[{"provider":"openai","model":"gpt-4o-mini","weight":1%s}]`, ttft)
	}
	create := func(t *testing.T, name, ttft string) (int, string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"cel_expression":"true","targets":%s,"priority":%d}`, name, targets(ttft), len(name))
		ctx := newTestRequestCtx(body)
		handler.createRoutingRule(ctx)
		var resp struct {
			Rule tables.TableRoutingRule `json:"rule"`
		}
		_ = json.Unmarshal(ctx.Response.Body(), &resp)
		return ctx.Response.StatusCode(), resp.Rule.ID
	}
	update := func(t *testing.T, id, body string) int {
		t.Helper()
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("rule_id", id)
		handler.updateRoutingRule(ctx)
		return ctx.Response.StatusCode()
	}
	stored := func(t *testing.T, id string) *int {
		t.Helper()
		rule, err := store.GetRoutingRule(context.Background(), id)
		require.NoError(t, err)
		require.Len(t, rule.Targets, 1)
		return rule.Targets[0].TTFTTimeoutMs
	}

	status, id := create(t, "ttft-set", `,"ttft_timeout_ms":1500`)
	require.Equal(t, fasthttp.StatusOK, status)
	require.NotNil(t, stored(t, id))
	require.Equal(t, 1500, *stored(t, id))

	status, offID := create(t, "ttft-zero", `,"ttft_timeout_ms":0`)
	require.Equal(t, fasthttp.StatusOK, status)
	require.Nil(t, stored(t, offID), "0 must mean no TTFT deadline")

	for _, bad := range []string{`,"ttft_timeout_ms":-1`, `,"ttft_timeout_ms":300001`} {
		status, _ = create(t, "ttft-bad"+bad[len(bad)-2:], bad)
		require.Equal(t, fasthttp.StatusBadRequest, status, "create with %s", bad)
	}

	require.Equal(t, fasthttp.StatusOK, update(t, id, `{"description":"no targets field"}`))
	require.Equal(t, 1500, *stored(t, id), "an update that omits targets must keep them and their deadline")

	require.Equal(t, fasthttp.StatusBadRequest, update(t, id, `{"targets":`+targets(`,"ttft_timeout_ms":999999`)+`}`))
	require.Equal(t, 1500, *stored(t, id), "a rejected update must not change it")

	require.Equal(t, fasthttp.StatusOK, update(t, id, `{"targets":`+targets(`,"ttft_timeout_ms":250`)+`}`))
	require.Equal(t, 250, *stored(t, id))

	require.Equal(t, fasthttp.StatusOK, update(t, id, `{"targets":`+targets(`,"ttft_timeout_ms":0`)+`}`))
	require.Nil(t, stored(t, id), "0 on update must clear the deadline")
}

// scopeRefusingStore is the real store with routing writes that refuse the user scope "hidden-user"
// with ErrNotFound and save nothing, the way a store that holds users refuses one the caller cannot
// see. A routing save on the router "vanishing" deletes it first and answers ErrNotFound, as a save
// landing after a concurrent delete does. A routing save on the router "unreadable" answers
// ErrNotFound and fails every later read of that router with a database error.
type scopeRefusingStore struct {
	configstore.ConfigStore
	// unreadable is set once a routing save on the router "unreadable" was refused.
	unreadable *atomic.Bool
}

// refusedScope returns the error a scopeRefusingStore answers for a write to scope, or nil when it
// saves the write.
func refusedScope(scope string, scopeID *string) error {
	if scope == "user" && scopeID != nil && *scopeID == "hidden-user" {
		return fmt.Errorf("user %s: %w", *scopeID, configstore.ErrNotFound)
	}
	return nil
}

// CreateRoutingRule refuses a rule on the hidden user and saves any other.
func (s scopeRefusingStore) CreateRoutingRule(ctx context.Context, rule *tables.TableRoutingRule, tx ...*gorm.DB) error {
	if err := refusedScope(rule.Scope, rule.ScopeID); err != nil {
		return err
	}
	return s.ConfigStore.CreateRoutingRule(ctx, rule, tx...)
}

// UpdateRoutingRule refuses a rule moved to the hidden user and saves any other.
func (s scopeRefusingStore) UpdateRoutingRule(ctx context.Context, rule *tables.TableRoutingRule, tx ...*gorm.DB) error {
	if err := refusedScope(rule.Scope, rule.ScopeID); err != nil {
		return err
	}
	return s.ConfigStore.UpdateRoutingRule(ctx, rule, tx...)
}

// CreateModelRouter refuses a router routed to the hidden user and saves any other.
func (s scopeRefusingStore) CreateModelRouter(ctx context.Context, modelRouter *configstore.ModelRouter, tx ...*gorm.DB) error {
	if modelRouter.Routing != nil {
		if err := refusedScope(modelRouter.Routing.Scope, modelRouter.Routing.ScopeID); err != nil {
			return err
		}
	}
	return s.ConfigStore.CreateModelRouter(ctx, modelRouter, tx...)
}

// GetModelRouter fails with a database error for the router "unreadable" once its routing save was
// refused, and reads any other router from the store.
func (s scopeRefusingStore) GetModelRouter(ctx context.Context, id string) (*configstore.ModelRouter, error) {
	if id == "unreadable" && s.unreadable.Load() {
		return nil, errors.New("database is locked")
	}
	return s.ConfigStore.GetModelRouter(ctx, id)
}

// SetModelRouterRouting refuses routing to the hidden user, deletes the router "vanishing" and
// answers ErrNotFound, refuses the router "unreadable" with ErrNotFound and makes it unreadable,
// and saves any other routing.
func (s scopeRefusingStore) SetModelRouterRouting(ctx context.Context, routerID string, routing configstore.ModelRouterRouting, tx ...*gorm.DB) error {
	if routerID == "unreadable" {
		s.unreadable.Store(true)
		return configstore.ErrNotFound
	}
	if routerID == "vanishing" {
		if err := s.ConfigStore.DeleteModelRouter(ctx, routerID); err != nil {
			return err
		}
		return configstore.ErrNotFound
	}
	if err := refusedScope(routing.Scope, routing.ScopeID); err != nil {
		return err
	}
	return s.ConfigStore.SetModelRouterRouting(ctx, routerID, routing, tx...)
}

// TestRoutingWritesAnswer400WhenTheStoreRefusesTheScope checks that a routing rule or model router
// write the store refuses with ErrNotFound is answered 400 with the store's message, on create and on
// update, with nothing saved or reloaded; that a scope the store accepts is saved; that a routing
// save on a router deleted before it lands is still 404; that one whose router can no longer be read
// is 500, not 400; and that the store alone, which holds no users, accepts any user id.
func TestRoutingWritesAnswer400WhenTheStoreRefusesTheScope(t *testing.T) {
	SetLogger(&mockLogger{})
	base := setupPricingOverrideHandlerStore(t)
	store := scopeRefusingStore{ConfigStore: base, unreadable: &atomic.Bool{}}
	rules := &reloadRecordingRoutingManager{}
	ruleHandler := &RoutingHandler{configStore: store, manager: rules}
	routers := &modelRouterManagerFake{}
	routerHandler := &RoutingHandler{configStore: store, manager: routers}
	ruleBody := func(name, userID string) string {
		return fmt.Sprintf(`{"name":%q,"cel_expression":"model == \"gpt-4o\"","scope":"user","scope_id":%q,"targets":[{"provider":"openai","weight":1}]}`, name, userID)
	}
	userRouting := func(userID string) string {
		return `"routing":{"enabled":true,"scope":"user","scope_id":"` + userID + `"}`
	}

	status, body := call(t, ruleHandler.createRoutingRule, ruleBody("on-hidden-user", "hidden-user"), nil)
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body), "the answer is the store's message")
	saved, err := base.GetRoutingRules(context.Background())
	require.NoError(t, err)
	require.Empty(t, saved, "a refused rule create saves nothing")
	require.Empty(t, rules.reloaded, "and reloads nothing")

	status, body = call(t, ruleHandler.createRoutingRule, ruleBody("on-visible-user", "visible-user"), nil)
	require.Equal(t, fasthttp.StatusOK, status, "%v", body)
	rule, _ := body["rule"].(map[string]any)
	ruleID, _ := rule["id"].(string)
	require.Equal(t, []string{ruleID}, rules.reloaded)

	status, body = call(t, ruleHandler.updateRoutingRule, `{"scope_id":"hidden-user"}`, map[string]string{"rule_id": ruleID})
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body))
	stored, err := base.GetRoutingRule(context.Background(), ruleID)
	require.NoError(t, err)
	require.Equal(t, "visible-user", *stored.ScopeID, "a refused rule update leaves the rule on its user")
	require.Equal(t, []string{ruleID}, rules.reloaded, "and reloads nothing")

	status, body = call(t, routerHandler.createModelRouter, modelRouterBody("on-hidden-user", "On hidden user", userRouting("hidden-user")), nil)
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body))
	_, err = base.GetModelRouter(context.Background(), "on-hidden-user")
	require.ErrorIs(t, err, configstore.ErrNotFound, "a refused router create saves nothing")
	require.Empty(t, routers.reloadedRouters, "and reloads nothing")

	modelRouterOK(t, routerHandler.createModelRouter, modelRouterBody("on-visible-user", "On visible user", userRouting("visible-user")), nil)
	require.Equal(t, []string{"on-visible-user"}, routers.reloadedRouters)

	status, body = call(t, routerHandler.setModelRouterRouting, `{"scope_id":"hidden-user"}`, modelRouterPath("on-visible-user"))
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body))
	storedRouter, err := base.GetModelRouter(context.Background(), "on-visible-user")
	require.NoError(t, err)
	require.Equal(t, "visible-user", *storedRouter.Routing.ScopeID, "a refused routing update leaves the router on its user")
	require.Empty(t, routers.reloadedRouting, "and reloads nothing")

	modelRouterOK(t, routerHandler.createModelRouter, routerBody("vanishing", "Vanishing"), nil)
	status, body = call(t, routerHandler.setModelRouterRouting, `{"enabled":true}`, modelRouterPath("vanishing"))
	require.Equal(t, fasthttp.StatusNotFound, status, "a router deleted before its routing save is still not found: %v", body)

	modelRouterOK(t, routerHandler.createModelRouter, routerBody("unreadable", "Unreadable"), nil)
	status, body = call(t, routerHandler.setModelRouterRouting, `{"enabled":true}`, modelRouterPath("unreadable"))
	require.Equal(t, fasthttp.StatusInternalServerError, status, "a refused routing save whose router cannot be read again is a server failure: %v", body)
	require.Equal(t, "failed to get model router: database is locked", modelRouterErrorMessage(body))
	require.Empty(t, routers.reloadedRouting, "and reloads nothing")

	plainRules := &RoutingHandler{configStore: base, manager: &reloadRecordingRoutingManager{}}
	status, body = call(t, plainRules.createRoutingRule, ruleBody("plain-store", "hidden-user"), nil)
	require.Equal(t, fasthttp.StatusOK, status, "a store that holds no users accepts any user id: %v", body)
	plainRouters := &RoutingHandler{configStore: base, manager: &modelRouterManagerFake{}}
	modelRouterOK(t, plainRouters.createModelRouter, modelRouterBody("plain-store", "Plain store", userRouting("hidden-user")), nil)
}

// TestRoutingRuleStickySessionsRoundTrip pins sticky_sessions through the routing rule API: a
// create without it stores false, a create with it stores true, an update that omits it keeps the
// stored value, and an update can turn it off again. Each read is from the store, so the column
// exists after migrations and holds what the API was sent.
func TestRoutingRuleStickySessionsRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &RoutingHandler{configStore: store, manager: &reloadRecordingRoutingManager{}}

	create := func(t *testing.T, name, extra string) string {
		t.Helper()
		ctx := newTestRequestCtx(`{"name":"` + name + `","cel_expression":"model == \"gpt-4o\"","targets":[{"provider":"openai","weight":0.7},{"provider":"anthropic","weight":0.3}]` + extra + `}`)
		handler.createRoutingRule(ctx)
		require.Less(t, ctx.Response.StatusCode(), 300, "create: %s", string(ctx.Response.Body()))
		var resp struct {
			Rule struct {
				ID string `json:"id"`
			} `json:"rule"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		return resp.Rule.ID
	}
	update := func(t *testing.T, id, body string) {
		t.Helper()
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("rule_id", id)
		handler.updateRoutingRule(ctx)
		require.Less(t, ctx.Response.StatusCode(), 300, "update: %s", string(ctx.Response.Body()))
	}
	stored := func(t *testing.T, id string) bool {
		t.Helper()
		rule, err := store.GetRoutingRule(context.Background(), id)
		require.NoError(t, err)
		return rule.StickySessions
	}

	plain := create(t, "sticky-default", "")
	require.False(t, stored(t, plain), "a create without sticky_sessions must store false")

	sticky := create(t, "sticky-on", `,"sticky_sessions":true,"priority":1`)
	require.True(t, stored(t, sticky))

	update(t, sticky, `{"description":"renamed"}`)
	require.True(t, stored(t, sticky), "an update that omits sticky_sessions must keep it")

	update(t, sticky, `{"sticky_sessions":false}`)
	require.False(t, stored(t, sticky))

	update(t, plain, `{"sticky_sessions":true}`)
	require.True(t, stored(t, plain))
}
