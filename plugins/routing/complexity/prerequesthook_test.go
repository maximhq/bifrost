package complexity_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
)

func chatString(text string) *schemas.ChatMessageContent {
	return &schemas.ChatMessageContent{ContentStr: &text}
}

// tierRouterID is the classifier router the classifier tests route through.
const tierRouterID = "tier-router"

// tierRouterTargets remembers where each fixture's router sends its tiers.
var tierRouterTargets sync.Map // *routing.RoutingPlugin -> []configstoreTables.TableModelRouterTarget

// newTierRouterFixture builds a routing plugin with one classifier router that takes every
// request and sends any tier to openai/gpt-4o-mini.
func newTierRouterFixture(t *testing.T) *routing.RoutingPlugin {
	return newTierRouterFixtureWithConfig(t, nil)
}

// newTierRouterFixtureWithConfig is newTierRouterFixture with a plugin config.
func newTierRouterFixtureWithConfig(t *testing.T, config *routing.Config) *routing.RoutingPlugin {
	return newTierRouterPlugin(t, config,
		tierTarget(complexity.TierSimple, "openai", "gpt-4o-mini"),
		tierTarget(complexity.TierMedium, "openai", "gpt-4o-mini"),
		tierTarget(complexity.TierComplex, "openai", "gpt-4o-mini"),
	)
}

// newTierRouterPlugin builds a routing plugin with one classifier router that takes every request
// and sends each tier to its target. A request that gets no tier, or a tier with no target, goes
// on unrouted. The router starts with the default settings, which classify nothing;
// reloadTierRouter gives it a test's settings.
func newTierRouterPlugin(t *testing.T, config *routing.Config, targets ...configstoreTables.TableModelRouterTarget) *routing.RoutingPlugin {
	t.Helper()
	logger := rules.NewMockLogger()
	store, err := rules.NewTestStores(context.Background(), t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)
	plugin, err := routing.Init(context.Background(), config, logger, nil, store.Live(), routing.NewMockGovernance())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	testRuleStores.Store(plugin, store)
	t.Cleanup(func() { testRuleStores.Delete(plugin) })
	tierRouterTargets.Store(plugin, targets)
	t.Cleanup(func() { tierRouterTargets.Delete(plugin) })
	require.NoError(t, reloadTierRouter(plugin, nil))
	return plugin
}

// reloadTierRouter saves the fixture's router with the given classifier settings, the defaults
// when nil, and serves it, as saving a router's configuration does.
func reloadTierRouter(plugin *routing.RoutingPlugin, config *complexity.AnalyzerConfig) error {
	settings := complexity.DefaultAnalyzerConfig()
	if config != nil {
		settings = *config
	}
	router := configstore.ModelRouter{ID: tierRouterID, Name: "Tier router", ComplexityAnalyzerConfig: settings, Routing: passingOn(globalRouting(0, ""))}
	if targets, ok := tierRouterTargets.Load(plugin); ok {
		router.Targets = targets.([]configstoreTables.TableModelRouterTarget)
	}
	return reloadRouter(plugin, &router)
}

// tierRouterSemanticStatus is the readiness of the fixture router's semantic classifier.
func tierRouterSemanticStatus(plugin *routing.RoutingPlugin) complexity.SemanticStatusInfo {
	status, _ := plugin.ModelRouterSemanticStatus(tierRouterID)
	return status
}

// newSessionTierRouterFixture is newTierRouterFixture with a session store.
func newSessionTierRouterFixture(t *testing.T) *routing.RoutingPlugin {
	t.Helper()
	return newTierRouterFixtureWithConfig(t, newTestKVStore(t))
}

func chatRequest(text string) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: chatString(text),
				},
			},
		},
	}
}

// TestPreRequestHook_ComplexitySkippedWithoutEmbeddingModel pins the contract
// that semantic classification is the only mechanism. A deployment with phrase
// lists but no embedding model publishes no tier at all rather than quietly
// scoring those phrases as literal keywords.
func TestPreRequestHook_ComplexitySkippedWithoutEmbeddingModel(t *testing.T) {
	plugin := newTierRouterFixture(t)

	req := chatRequest("What is a vector database?")
	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, plugin.PreRequestHook(bfCtx, req))

	// No embedding model is configured, so there is no mechanism left to
	// classify with: the router gets no tier, passes the request on, and the
	// request keeps the model it arrived with.
	engines, _ := bfCtx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string)
	require.NotContains(t, engines, schemas.RoutingEngineModelRouter)

	providerOut, modelOut, _ := req.GetRequestFields()
	require.Equal(t, schemas.OpenAI, providerOut)
	require.Equal(t, "gpt-4o", modelOut)

	_, ok := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier).(string)
	require.False(t, ok, "no complexity tier should be published without an embedding model")
	mechanism, ok := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism).(string)
	require.True(t, ok, "routing mechanism should be recorded in context")
	require.Equal(t, complexity.MechanismSkipped, mechanism)
	_, ok = bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64)
	require.False(t, ok, "no complexity score should be published without an embedding model")
}

// testVectorForText gives every tier's exemplar a distinct axis so nearest-
// neighbour classification is exact and deterministic.
func testVectorForText(text string) []float64 {
	switch {
	case strings.Contains(text, "casual greeting"):
		return []float64{1, 0, 0}
	case strings.Contains(text, "implementation detail"):
		return []float64{0, 1, 0}
	case strings.Contains(text, "deep architectural tradeoff"):
		return []float64{0, 0, 1}
	case strings.Contains(text, "medium request"):
		return []float64{0, 1, 0}
	case strings.Contains(text, "complex request"):
		return []float64{0, 0, 1}
	default: // request text: nearest to the SIMPLE exemplar
		return []float64{0.9, 0.1, 0}
	}
}

func sessionAnalyzerConfig() *complexity.AnalyzerConfig {
	return &complexity.AnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords:  []string{"a casual greeting"},
			MediumKeywords:  []string{"an implementation detail question"},
			ComplexKeywords: []string{"a deep architectural tradeoff analysis"},
		},
		Semantic: &configstore.ComplexitySemanticConfig{
			Provider:       "openai",
			EmbeddingModel: "test-embedding-model",
		},
		Session: &configstore.ComplexitySessionConfig{Enabled: true},
	}
}

func waitForSemanticClassifier(t *testing.T, plugin *routing.RoutingPlugin) {
	t.Helper()
	require.Eventually(t, func() bool {
		return tierRouterSemanticStatus(plugin).State == complexity.SemanticStatusReady
	}, 5*time.Second, 10*time.Millisecond, "semantic warmup should become ready")
}

func complexitySessionContext(sessionID string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if sessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeySessionID, sessionID)
	}
	return ctx
}

func testEmbeddingExecutor(_ *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	texts := make([]string, 0, len(req.Input))
	for _, item := range req.Input {
		for _, part := range item.Content {
			if part.Text != nil {
				texts = append(texts, *part.Text)
			}
		}
	}
	data := make([]schemas.EmbeddingData, len(texts))
	for i, text := range texts {
		data[i] = schemas.EmbeddingData{Index: i, Embedding: schemas.EmbeddingStruct{EmbeddingArray: testVectorForText(text)}}
	}
	return &schemas.BifrostEmbeddingResponse{
		Data:  data,
		Usage: &schemas.BifrostLLMUsage{TotalTokens: len(texts) * 3},
	}, nil
}

// TestPreRequestHook_SemanticComplexityPublishesTierAndRoutes runs the full
// path: exemplar warmup through the embedded store, nearest-neighbour
// classification of the request, tier/mechanism/score publication, and the
// router routing on the published tier.
func TestPreRequestHook_SemanticComplexityPublishesTierAndRoutes(t *testing.T) {
	plugin := newTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	reloadTierRouter(plugin, &complexity.AnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords:  []string{"a casual greeting"},
			MediumKeywords:  []string{"an implementation detail question"},
			ComplexKeywords: []string{"a deep architectural tradeoff analysis"},
		},
		Semantic: &configstore.ComplexitySemanticConfig{
			Provider:       "openai",
			EmbeddingModel: "test-embedding-model",
		},
	})

	require.Eventually(t, func() bool {
		return tierRouterSemanticStatus(plugin).State == complexity.SemanticStatusReady
	}, 5*time.Second, 10*time.Millisecond, "semantic warmup should become ready")

	req := chatRequest("hey, quick question")
	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, plugin.PreRequestHook(bfCtx, req))

	tier, ok := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier).(string)
	require.True(t, ok, "complexity tier should be published")
	require.Equal(t, complexity.TierSimple, tier)
	mechanism, _ := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism).(string)
	require.Equal(t, complexity.MechanismSemantic, mechanism)
	score, ok := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64)
	require.True(t, ok, "complexity score should be published")
	require.Greater(t, score, 0.0)

	// The router routed on the published tier and rewrote the model.
	engines, _ := bfCtx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string)
	require.Contains(t, engines, schemas.RoutingEngineModelRouter)
	_, modelOut, _ := req.GetRequestFields()
	require.Equal(t, "gpt-4o-mini", modelOut)
}

func TestPreRequestHook_SessionComplexityOnlyEscalates(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	tests := []struct {
		requestText   string
		wantTier      string
		wantMechanism string
		wantLogParts  []string
	}{
		{
			requestText:   "a simple request",
			wantTier:      complexity.TierSimple,
			wantMechanism: complexity.MechanismSemantic,
			wantLogParts:  []string{"Session complexity initialized:", "effective=SIMPLE", "proposed=SIMPLE", "source=semantic", "proposed_similarity=", `proposed_matched="a casual greeting"`},
		},
		{
			requestText:   "a medium request",
			wantTier:      complexity.TierMedium,
			wantMechanism: complexity.MechanismSemantic,
			wantLogParts:  []string{"Session complexity escalated:", "effective=MEDIUM", "previous=SIMPLE", "proposed=MEDIUM", "source=semantic", "proposed_similarity=", `proposed_matched="an implementation detail question"`},
		},
		{
			requestText:   "another medium request",
			wantTier:      complexity.TierMedium,
			wantMechanism: complexity.MechanismSemantic,
			wantLogParts:  []string{"Session complexity confirmed:", "effective=MEDIUM", "proposed=MEDIUM", "source=semantic", "proposed_similarity=", `proposed_matched="an implementation detail question"`},
		},
		{
			requestText:   "another simple request",
			wantTier:      complexity.TierMedium,
			wantMechanism: complexity.MechanismSession,
			wantLogParts:  []string{"Session complexity held:", "effective=MEDIUM", "proposed=SIMPLE", "source=semantic", "proposed_similarity=", `proposed_matched="a casual greeting"`},
		},
		{
			requestText:   "a complex request",
			wantTier:      complexity.TierComplex,
			wantMechanism: complexity.MechanismSemantic,
			wantLogParts:  []string{"Session complexity escalated:", "effective=COMPLEX", "previous=MEDIUM", "proposed=COMPLEX", "source=semantic", "proposed_similarity=", `proposed_matched="a deep architectural tradeoff analysis"`},
		},
		{
			requestText:   "one more simple request",
			wantTier:      complexity.TierComplex,
			wantMechanism: complexity.MechanismSession,
			wantLogParts:  []string{"Session complexity reused:", "effective=COMPLEX", "reason=complex-ceiling"},
		},
	}

	for _, tt := range tests {
		ctx := complexitySessionContext("session-ladder")
		require.NoError(t, plugin.PreRequestHook(ctx, chatRequest(tt.requestText)))
		require.Equal(t, tt.wantTier, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
		require.Equal(t, tt.wantMechanism, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))

		var sessionLog string
		for _, entry := range ctx.GetRoutingEngineLogs() {
			if strings.HasPrefix(entry.Message, "Session complexity ") {
				sessionLog = entry.Message
				break
			}
		}
		require.NotEmpty(t, sessionLog)
		for _, part := range tt.wantLogParts {
			require.Contains(t, sessionLog, part)
		}
		if strings.Contains(sessionLog, "proposed=") {
			require.NotContains(t, sessionLog, " similarity=", "proposal evidence must not look like evidence for the effective tier")
			require.NotContains(t, sessionLog, " matched=", "proposal evidence must not look like evidence for the effective tier")
		}
	}
}

func TestPreRequestHook_SessionComplexityIsIsolatedBySessionID(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	complexCtx := complexitySessionContext("session-a")
	require.NoError(t, plugin.PreRequestHook(complexCtx, chatRequest("a complex request")))
	require.Equal(t, complexity.TierComplex, complexCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))

	simpleCtx := complexitySessionContext("session-b")
	require.NoError(t, plugin.PreRequestHook(simpleCtx, chatRequest("a simple request")))
	require.Equal(t, complexity.TierSimple, simpleCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSemantic, simpleCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
}

func TestPreRequestHook_SessionModeWithoutIdentityRemainsPerRequest(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	complexCtx := complexitySessionContext("")
	require.NoError(t, plugin.PreRequestHook(complexCtx, chatRequest("a complex request")))
	require.Equal(t, complexity.TierComplex, complexCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))

	simpleCtx := complexitySessionContext("")
	require.NoError(t, plugin.PreRequestHook(simpleCtx, chatRequest("a simple request")))
	require.Equal(t, complexity.TierSimple, simpleCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSemantic, simpleCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
}

func TestPreRequestHook_SessionStoreFailureFallsBackToCurrentClassification(t *testing.T) {
	routingConfig, sessions := sessionConfigForTest(t)
	plugin := newTierRouterFixtureWithConfig(t, routingConfig)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)
	require.NoError(t, plugin.PreRequestHook(complexitySessionContext("store-failure"), chatRequest("a simple request")))
	require.Positive(t, sessions.Len(), "the first request stored session state")
	corruptSessions(sessions)

	ctx := complexitySessionContext("store-failure")
	require.NoError(t, plugin.PreRequestHook(ctx, chatRequest("a medium request")))
	require.Equal(t, complexity.TierMedium, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSemantic, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
}

func TestPreRequestHook_SessionContinuationReusesOrClassifiesRecoveredTask(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	continuationRequest := func() *schemas.BifrostRequest {
		return &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: chatString("a complex request")},
					{Role: schemas.ChatMessageRoleAssistant, Content: chatString("Calling the tool")},
					{Role: schemas.ChatMessageRoleTool, Content: chatString("Tool result received")},
				},
			},
		}
	}

	absentCtx := complexitySessionContext("new-session")
	require.NoError(t, plugin.PreRequestHook(absentCtx, continuationRequest()))
	require.Equal(t, complexity.TierComplex, absentCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSemantic, absentCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))

	initialCtx := complexitySessionContext("existing-session")
	require.NoError(t, plugin.PreRequestHook(initialCtx, chatRequest("a medium request")))
	require.Equal(t, complexity.TierMedium, initialCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))

	continuationCtx := complexitySessionContext("existing-session")
	require.NoError(t, plugin.PreRequestHook(continuationCtx, continuationRequest()))
	require.Equal(t, complexity.TierMedium, continuationCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSession, continuationCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
	require.Nil(t, continuationCtx.Value(schemas.BifrostContextKeyGovernanceComplexityScore))
}

// A WebSocket Responses connection sends a human turn and then, with previous_response_id, a turn
// that carries only the tool output. With a session the tool-only turn keeps the tier the human
// turn set; without one it has nothing to classify and publishes no tier.
func TestPreRequestHook_WebSocketToolOutputTurnKeepsTheSessionTier(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	userRole := schemas.ResponsesInputMessageRoleUser
	humanTurn := &schemas.BifrostRequest{
		RequestType: schemas.WebSocketResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-5.5",
			Input: []schemas.ResponsesMessage{
				{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("a medium request")}},
			},
		},
	}
	toolOutputTurn := func() *schemas.BifrostRequest {
		itemType := schemas.ResponsesMessageTypeFunctionCallOutput
		return &schemas.BifrostRequest{
			RequestType: schemas.WebSocketResponsesRequest,
			ResponsesRequest: &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-5.5",
				Input:    []schemas.ResponsesMessage{{Type: &itemType}},
			},
		}
	}

	humanCtx := complexitySessionContext("ws-session")
	require.NoError(t, plugin.PreRequestHook(humanCtx, humanTurn))
	require.Equal(t, complexity.TierMedium, humanCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))

	toolCtx := complexitySessionContext("ws-session")
	require.NoError(t, plugin.PreRequestHook(toolCtx, toolOutputTurn()))
	require.Equal(t, complexity.TierMedium, toolCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSession, toolCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))

	sessionlessCtx := complexitySessionContext("")
	require.NoError(t, plugin.PreRequestHook(sessionlessCtx, toolOutputTurn()))
	require.Nil(t, sessionlessCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
}

// newTieredRouterFixture gives each tier its own target, so a test can tell from the routed model
// which tier the request was routed on.
func newTieredRouterFixture(t *testing.T) *routing.RoutingPlugin {
	t.Helper()
	return newTierRouterPlugin(t, newTestKVStore(t),
		tierTarget(complexity.TierSimple, "openai", "tier-simple-model"),
		tierTarget(complexity.TierMedium, "openai", "tier-medium-model"),
		tierTarget(complexity.TierComplex, "openai", "tier-complex-model"),
	)
}

func TestPreRequestHook_SubagentComplexityIsClassifiedIndependently(t *testing.T) {
	plugin := newTieredRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	// Every request shares one session id, as harness subagents share their parent's.
	steps := []struct {
		agentID     string
		requestText string
		wantTier    string
		wantModel   string
	}{
		{agentID: "", requestText: "a medium request", wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		// A subagent starts from its own prompt, not the parent's tier.
		{agentID: "agent-a", requestText: "a simple request", wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		{agentID: "agent-b", requestText: "a complex request", wantTier: complexity.TierComplex, wantModel: "tier-complex-model"},
		// Neither the parent nor a sibling is escalated by agent-b.
		{agentID: "", requestText: "a simple request", wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{agentID: "agent-a", requestText: "a simple request", wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		// Each agent still keeps its own monotonic tier.
		{agentID: "agent-b", requestText: "a simple request", wantTier: complexity.TierComplex, wantModel: "tier-complex-model"},
	}
	for _, step := range steps {
		ctx := complexitySessionContext("shared-session")
		if step.agentID != "" {
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-claude-code-agent-id": step.agentID})
		}
		req := chatRequest(step.requestText)
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		require.Equal(t, step.wantTier, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityTier), "agent=%q request=%q", step.agentID, step.requestText)
		// The routed target must be the one configured for the tier, not just the right tier label.
		require.Equal(t, step.wantModel, req.ChatRequest.Model, "agent=%q request=%q", step.agentID, step.requestText)
	}
}

func TestPreRequestHook_ToolContinuationReusesTurnTierWithoutSessionRouting(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	config := sessionAnalyzerConfig()
	config.Session = nil
	require.NoError(t, reloadTierRouter(plugin, config))
	waitForSemanticClassifier(t, plugin)

	turnCtx := complexitySessionContext("turn-session")
	require.NoError(t, plugin.PreRequestHook(turnCtx, chatRequest("a medium request")))
	served := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest},
	}}
	_, _, err := plugin.PostLLMHook(turnCtx, served, nil)
	require.NoError(t, err)

	continuationCtx := complexitySessionContext("turn-session")
	require.NoError(t, plugin.PreRequestHook(continuationCtx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: chatString("a complex request")},
				{Role: schemas.ChatMessageRoleAssistant, Content: chatString("Calling the tool")},
				{Role: schemas.ChatMessageRoleTool, Content: chatString("Tool result received")},
			},
		},
	}))
	require.Equal(t, complexity.TierMedium, continuationCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))

	var messages []string
	for _, entry := range continuationCtx.GetRoutingEngineLogs() {
		messages = append(messages, entry.Message)
	}
	require.Contains(t, messages, "Complexity reused this turn's tier: tier=MEDIUM reason=tool-continuation")
	for _, message := range messages {
		require.NotContains(t, message, "Session complexity", "session routing is off, so no log may claim session state")
	}
}

// claudeCodeContext is the context of a request in a Claude Code session: Claude Code's request
// class and, for an agent it spawned, the agent id.
func claudeCodeContext(sessionID, requestClass, agentID string) *schemas.BifrostContext {
	ctx := complexitySessionContext(sessionID)
	headers := map[string]string{"x-claude-code-request-class": requestClass}
	if agentID != "" {
		headers["x-claude-code-agent-id"] = agentID
	}
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, headers)
	return ctx
}

// withTools gives a chat request a function tool, as a request built on the conversation's
// prompt carries the conversation's tools.
func withTools(req *schemas.BifrostRequest) *schemas.BifrostRequest {
	req.ChatRequest.Params = &schemas.ChatParameters{Tools: []schemas.ChatTool{
		{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "read_file"}},
	}}
	return req
}

// claudeCodeStep is one request of a Claude Code session and the tier and model it must get.
type claudeCodeStep struct {
	label        string
	requestClass string
	agentID      string
	req          *schemas.BifrostRequest
	wantTier     string
	wantModel    string
	// wantLog, when set, is a routing log line the request must write.
	wantLog string
}

// runClaudeCodeSteps sends the steps in order in one session and serves each one, so whatever a
// served request keeps for its turn is in place before the next step.
func runClaudeCodeSteps(t *testing.T, plugin *routing.RoutingPlugin, sessionID string, steps []claudeCodeStep) {
	t.Helper()
	for _, step := range steps {
		ctx := claudeCodeContext(sessionID, step.requestClass, step.agentID)
		require.NoError(t, plugin.PreRequestHook(ctx, step.req), step.label)
		require.Equal(t, step.wantTier, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityTier), step.label)
		require.Equal(t, step.wantModel, routedModel(step.req), step.label)
		if step.wantLog != "" {
			require.Contains(t, routingLogs(ctx), step.wantLog, step.label)
		}
		_, _, err := plugin.PostLLMHook(ctx, servedChatResponse(), nil)
		require.NoError(t, err, step.label)
	}
}

// tieredSessionPlugin is the tiered fixture with the semantic classifier ready, with
// session-aware routing on or off.
func tieredSessionPlugin(t *testing.T, sessionRouting bool) *routing.RoutingPlugin {
	t.Helper()
	plugin := newTieredRouterFixture(t)
	plugin.SetEmbeddingRequestExecutor(testEmbeddingExecutor)
	config := sessionAnalyzerConfig()
	if !sessionRouting {
		config.Session = nil
	}
	require.NoError(t, reloadTierRouter(plugin, config))
	waitForSemanticClassifier(t, plugin)
	return plugin
}

const (
	standaloneSideRequestLog = "Complexity classified a side request on its own, outside the conversation's tier state: request_class=auxiliary"
	forkedSideRequestLog     = "Complexity followed the conversation's tier for a side request that shares its prompt: tier=MEDIUM request_class="
)

func TestPreRequestHook_ClaudeCodeStandaloneSideRequestKeepsTheTurnTier(t *testing.T) {
	plugin := tieredSessionPlugin(t, false)
	runClaudeCodeSteps(t, plugin, "standalone-turn", []claudeCodeStep{
		{label: "a MEDIUM turn", requestClass: "main", req: withTools(chatRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{label: "a side request with its own prompt is classified on its own", requestClass: "auxiliary", req: chatRequest("a simple request"),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		{label: "the turn's tool continuation stays on the turn's tier", requestClass: "main", req: withTools(toolContinuationRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model", wantLog: "Complexity reused this turn's tier: tier=MEDIUM reason=tool-continuation"},
	})
}

func TestPreRequestHook_ClaudeCodeForkedSideRequestsFollowTheTurnTier(t *testing.T) {
	plugin := tieredSessionPlugin(t, false)
	runClaudeCodeSteps(t, plugin, "forked-turn", []claudeCodeStep{
		{label: "a MEDIUM turn", requestClass: "main", req: withTools(chatRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{label: "a side request on the conversation's prompt follows the turn", requestClass: "auxiliary", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model", wantLog: forkedSideRequestLog + "auxiliary"},
		{label: "a compaction follows the turn", requestClass: "compaction", req: withTools(chatRequest("a complex request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model", wantLog: forkedSideRequestLog + "compaction"},
		{label: "the turn's tool continuation stays on the turn's tier", requestClass: "main", req: withTools(toolContinuationRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
	})
}

func TestPreRequestHook_ClaudeCodeSideRequestsLeaveTheSessionTier(t *testing.T) {
	plugin := tieredSessionPlugin(t, true)
	runClaudeCodeSteps(t, plugin, "side-session", []claudeCodeStep{
		{label: "the session starts MEDIUM", requestClass: "main", req: withTools(chatRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{label: "a standalone side request is not held at the session's tier", requestClass: "auxiliary", req: chatRequest("a simple request"),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model", wantLog: standaloneSideRequestLog},
		{label: "a standalone side request does not raise the session", requestClass: "auxiliary", req: chatRequest("a complex request"),
			wantTier: complexity.TierComplex, wantModel: "tier-complex-model"},
		{label: "a forked side request follows the session without raising it", requestClass: "auxiliary", req: withTools(chatRequest("a complex request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model", wantLog: forkedSideRequestLog + "auxiliary"},
		{label: "a compaction follows the session", requestClass: "compaction", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{label: "the session is still MEDIUM", requestClass: "main", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
	})
}

func TestPreRequestHook_ClaudeCodeStandaloneSideRequestSkipsTheComplexCeiling(t *testing.T) {
	plugin := tieredSessionPlugin(t, true)
	runClaudeCodeSteps(t, plugin, "side-ceiling", []claudeCodeStep{
		{label: "the session reaches COMPLEX", requestClass: "main", req: withTools(chatRequest("a complex request")),
			wantTier: complexity.TierComplex, wantModel: "tier-complex-model"},
		{label: "a standalone side request is classified on its own", requestClass: "auxiliary", req: chatRequest("a simple request"),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model", wantLog: standaloneSideRequestLog},
		{label: "the session stays COMPLEX", requestClass: "main", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierComplex, wantModel: "tier-complex-model"},
	})
}

func TestPreRequestHook_ClaudeCodeSideRequestFollowsTheAgentThatSentIt(t *testing.T) {
	plugin := tieredSessionPlugin(t, true)
	runClaudeCodeSteps(t, plugin, "side-agent", []claudeCodeStep{
		{label: "the main conversation is MEDIUM", requestClass: "main", req: withTools(chatRequest("a medium request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
		{label: "a subagent is SIMPLE", requestClass: "subagent", agentID: "agent-a", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		{label: "the subagent's compaction follows the subagent", requestClass: "compaction", agentID: "agent-a", req: withTools(chatRequest("a complex request")),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		{label: "the subagent is still SIMPLE", requestClass: "subagent", agentID: "agent-a", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierSimple, wantModel: "tier-simple-model"},
		{label: "the main conversation is still MEDIUM", requestClass: "main", req: withTools(chatRequest("a simple request")),
			wantTier: complexity.TierMedium, wantModel: "tier-medium-model"},
	})
}

func TestPreRequestHook_ComplexSessionSkipsLaterClassifierCalls(t *testing.T) {
	plugin := newSessionTierRouterFixture(t)
	var calls atomic.Int64
	plugin.SetEmbeddingRequestExecutor(func(ctx *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		calls.Add(1)
		return testEmbeddingExecutor(ctx, req)
	})
	require.NoError(t, reloadTierRouter(plugin, sessionAnalyzerConfig()))
	waitForSemanticClassifier(t, plugin)

	beforeRequest := calls.Load()
	complexCtx := complexitySessionContext("complex-ceiling")
	require.NoError(t, plugin.PreRequestHook(complexCtx, chatRequest("a complex request")))
	require.Equal(t, beforeRequest+1, calls.Load(), "the first human turn should be classified")

	secondCtx := complexitySessionContext("complex-ceiling")
	require.NoError(t, plugin.PreRequestHook(secondCtx, chatRequest("a simple request")))
	require.Equal(t, beforeRequest+1, calls.Load(), "COMPLEX is the ceiling, so later turns need no classifier call")
	require.Equal(t, complexity.TierComplex, secondCtx.Value(schemas.BifrostContextKeyGovernanceComplexityTier))
	require.Equal(t, complexity.MechanismSession, secondCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
	require.Nil(t, secondCtx.Value(schemas.BifrostContextKeyGovernanceComplexityScore))
}

func TestPreRequestHook_SemanticComplexityNotReadyLogsInfo(t *testing.T) {
	plugin := newTierRouterFixture(t)
	warmupStarted := make(chan struct{}, 1)
	releaseWarmup := make(chan struct{})
	defer close(releaseWarmup)

	plugin.SetEmbeddingRequestExecutor(func(ctx *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		select {
		case warmupStarted <- struct{}{}:
		default:
		}
		<-releaseWarmup
		return testEmbeddingExecutor(ctx, req)
	})
	reloadTierRouter(plugin, &complexity.AnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords:  []string{"a casual greeting"},
			MediumKeywords:  []string{"an implementation detail question"},
			ComplexKeywords: []string{"a deep architectural tradeoff analysis"},
		},
		Semantic: &configstore.ComplexitySemanticConfig{
			Provider:       "openai",
			EmbeddingModel: "test-embedding-model",
		},
	})

	select {
	case <-warmupStarted:
	case <-time.After(time.Second):
		t.Fatal("semantic warmup did not start")
	}

	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, plugin.PreRequestHook(bfCtx, chatRequest("hey, quick question")))

	logs := bfCtx.GetRoutingEngineLogs()
	var outcome *schemas.RoutingEngineLogEntry
	for i := range logs {
		entry := &logs[i]
		if strings.Contains(entry.Message, "Semantic complexity classification unavailable") {
			outcome = entry
			break
		}
	}
	require.NotNil(t, outcome, "expected semantic no-classification outcome log")
	require.Equal(t, schemas.LogLevelInfo, outcome.Level)
}

// TestPreRequestHook_ComplexityUnsupportedInputRecordsSkippedMechanism pins
// that a request type the extractor cannot read records mechanism=skipped
// instead of silently publishing nothing.
func TestPreRequestHook_ComplexityUnsupportedInputRecordsSkippedMechanism(t *testing.T) {
	plugin := newTierRouterFixture(t)

	req := &schemas.BifrostRequest{
		RequestType: schemas.EmbeddingRequest,
		EmbeddingRequest: &schemas.BifrostEmbeddingRequest{
			Provider: schemas.OpenAI,
			Model:    "text-embedding-3-small",
			Input:    []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("some text")}}}},
		},
	}
	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, plugin.PreRequestHook(bfCtx, req))

	mechanism, ok := bfCtx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism).(string)
	require.True(t, ok, "skipped mechanism should be recorded for unsupported input")
	require.Equal(t, complexity.MechanismSkipped, mechanism)
}
