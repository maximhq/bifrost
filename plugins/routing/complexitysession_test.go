package routing

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/kvstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
)

func testEnabledSessionAnalyzerConfig() *complexity.AnalyzerConfig {
	cfg := complexity.DefaultAnalyzerConfig()
	cfg.Semantic = &configstore.ComplexitySemanticConfig{
		Provider:       schemas.OpenAI,
		EmbeddingModel: "text-embedding-3-small",
	}
	cfg.Session = &configstore.ComplexitySessionConfig{Enabled: true}
	return &cfg
}

func TestRoutingPluginRequiresKVStoreForSessionMode(t *testing.T) {
	logger := rules.NewMockLogger()
	ruleStore, err := rules.NewLocalStore(context.Background(), logger, nil)
	require.NoError(t, err)

	plugin, err := InitFromStore(
		context.Background(),
		&Config{ComplexityAnalyzerConfig: testEnabledSessionAnalyzerConfig()},
		logger,
		nil,
		ruleStore,
		NewMockGovernance(),
	)
	require.ErrorContains(t, err, "requires a KV store")
	require.Nil(t, plugin)
}

func newTestComplexitySessionStore(t *testing.T, ttl time.Duration) (*complexitySessionStore, *kvstore.Store) {
	t.Helper()
	store, err := kvstore.New(kvstore.Config{CleanupInterval: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return newComplexitySessionStore(store, ttl), store
}

type recordingSessionKVStore struct {
	schemas.KVStore
	setTTLs []time.Duration
}

func (s *recordingSessionKVStore) SetWithTTL(key string, value any, ttl time.Duration) error {
	s.setTTLs = append(s.setTTLs, ttl)
	return s.KVStore.SetWithTTL(key, value, ttl)
}

func TestComplexitySessionStoreMonotonicLadder(t *testing.T) {
	sessions, _ := newTestComplexitySessionStore(t, time.Minute)
	key := "complexity-test:ladder"

	resolution, err := sessions.resolve(key, complexity.TierSimple)
	require.NoError(t, err)
	require.False(t, resolution.Existed)
	require.Equal(t, complexity.TierSimple, resolution.EffectiveTier)

	resolution, err = sessions.resolve(key, complexity.TierMedium)
	require.NoError(t, err)
	require.True(t, resolution.Escalated)
	require.Equal(t, complexity.TierMedium, resolution.EffectiveTier)

	resolution, err = sessions.resolve(key, complexity.TierSimple)
	require.NoError(t, err)
	require.False(t, resolution.Escalated)
	require.Equal(t, complexity.TierMedium, resolution.EffectiveTier)

	resolution, err = sessions.resolve(key, complexity.TierComplex)
	require.NoError(t, err)
	require.True(t, resolution.Escalated)
	require.Equal(t, complexity.TierComplex, resolution.EffectiveTier)

	resolution, err = sessions.resolve(key, complexity.TierSimple)
	require.NoError(t, err)
	require.Equal(t, complexity.TierComplex, resolution.EffectiveTier)
}

func TestComplexitySessionStoreEmptyProposalOnlyRefreshesExisting(t *testing.T) {
	sessions, store := newTestComplexitySessionStore(t, time.Minute)
	key := "complexity-test:continuation"

	resolution, err := sessions.resolve(key, "")
	require.NoError(t, err)
	require.Empty(t, resolution.EffectiveTier)
	require.Equal(t, 0, store.Len())

	_, err = sessions.resolve(key, complexity.TierMedium)
	require.NoError(t, err)
	resolution, err = sessions.resolve(key, "")
	require.NoError(t, err)
	require.True(t, resolution.Existed)
	require.Equal(t, complexity.TierMedium, resolution.EffectiveTier)
}

func TestComplexitySessionStoreRefreshesTTLWhenTierDoesNotChange(t *testing.T) {
	store, err := kvstore.New(kvstore.Config{CleanupInterval: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const sessionTTL = 45 * time.Minute
	recordingStore := &recordingSessionKVStore{KVStore: store}
	sessions := newComplexitySessionStore(recordingStore, sessionTTL)
	key := "complexity-test:refresh"

	_, err = sessions.resolve(key, complexity.TierMedium)
	require.NoError(t, err)
	resolution, err := sessions.resolve(key, complexity.TierSimple)
	require.NoError(t, err)
	require.Equal(t, complexity.TierMedium, resolution.EffectiveTier)
	tier, found, err := sessions.load(key, true)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, complexity.TierMedium, tier)

	require.Equal(t, []time.Duration{sessionTTL, sessionTTL, sessionTTL}, recordingStore.setTTLs)
}

func TestComplexitySessionStoreExpiryStartsNewEpoch(t *testing.T) {
	sessions, _ := newTestComplexitySessionStore(t, 10*time.Millisecond)
	key := "complexity-test:expiry"

	_, err := sessions.resolve(key, complexity.TierComplex)
	require.NoError(t, err)
	time.Sleep(25 * time.Millisecond)

	tier, found, err := sessions.load(key, false)
	require.NoError(t, err)
	require.False(t, found)
	require.Empty(t, tier)

	resolution, err := sessions.resolve(key, complexity.TierSimple)
	require.NoError(t, err)
	require.False(t, resolution.Existed)
	require.Equal(t, complexity.TierSimple, resolution.EffectiveTier)
}

func TestComplexitySessionStoreRejectsCorruptTier(t *testing.T) {
	sessions, store := newTestComplexitySessionStore(t, time.Minute)
	key := "complexity-test:corrupt"
	require.NoError(t, store.SetWithTTL(key, "UNKNOWN", time.Minute))

	_, _, err := sessions.load(key, false)
	require.ErrorIs(t, err, errInvalidComplexitySessionTier)
	_, err = sessions.resolve(key, complexity.TierSimple)
	require.ErrorIs(t, err, errInvalidComplexitySessionTier)
}

func TestComplexitySessionStoreDecodesReplicatedString(t *testing.T) {
	sessions, store := newTestComplexitySessionStore(t, time.Minute)
	key := "complexity-test:remote"
	now := time.Now()
	require.NoError(t, store.SetRemote(key, []byte(`"MEDIUM"`), now.UnixNano(), now.Add(time.Minute).UnixNano()))

	tier, found, err := sessions.load(key, false)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, complexity.TierMedium, tier)
}

func TestComplexitySessionKeyScopesByIdentityAndHidesIt(t *testing.T) {
	sessionID := "caller-session-secret"
	attributed := func(sessionID, virtualKeyID, userID string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeySessionID, sessionID)
		var user *schemas.UserRef
		if userID != "" {
			user = &schemas.UserRef{ID: userID}
		}
		var virtualKey *schemas.EntityRef
		if virtualKeyID != "" {
			virtualKey = &schemas.EntityRef{ID: virtualKeyID}
		}
		g := grant.New()
		g.SetIdentity(grant.NewIdentity(schemas.Credential{}, user, virtualKey, nil, nil, nil, nil))
		ctx.SetGrant(g)
		return ctx
	}

	base := complexitySessionKey(attributed(sessionID, "vk-1", "user-1"))
	require.True(t, strings.HasPrefix(base, "session:v2:complexity:"))
	require.NotContains(t, base, sessionID)
	require.NotContains(t, base, "user-1")
	require.NotContains(t, base, "vk-1")
	require.Equal(t, base, complexitySessionKey(attributed(sessionID, "vk-1", "user-1")))

	require.NotEqual(t, base, complexitySessionKey(attributed(sessionID, "vk-2", "user-1")))
	require.NotEqual(t, base, complexitySessionKey(attributed(sessionID, "vk-1", "user-2")))
	require.NotEqual(t, base, complexitySessionKey(attributed("another-session", "vk-1", "user-1")))

	// A request nothing governs keys under the deployment, apart from any caller's scope.
	ungoverned := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ungoverned.SetValue(schemas.BifrostContextKeySessionID, sessionID)
	require.NotEqual(t, base, complexitySessionKey(ungoverned))
}

func TestComplexityStateKeysScopeSubagents(t *testing.T) {
	withHeaders := func(headers map[string]string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeySessionID, "shared-session")
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, headers)
		return ctx
	}

	parent := withHeaders(nil)
	// The main conversation keeps the keys it had before agents were told apart.
	require.Equal(t, bifrost.SessionStateKey(parent, complexitySessionKind), complexitySessionKey(parent))
	require.Equal(t, bifrost.SessionStateKey(parent, complexityTurnTierKind), complexityTurnTierKey(parent))
	// A Codex root thread names itself but no parent, so it is the main conversation.
	require.Equal(t, complexitySessionKey(parent), complexitySessionKey(withHeaders(map[string]string{"thread-id": "root"})))

	agents := []*schemas.BifrostContext{
		withHeaders(map[string]string{"x-claude-code-agent-id": "agent-a"}),
		withHeaders(map[string]string{"x-claude-code-agent-id": "agent-b"}),
		withHeaders(map[string]string{"x-codex-parent-thread-id": "root", "thread-id": "child"}),
	}
	seen := map[string]bool{complexitySessionKey(parent): true, complexityTurnTierKey(parent): true}
	for _, agent := range agents {
		for _, key := range []string{complexitySessionKey(agent), complexityTurnTierKey(agent)} {
			require.False(t, seen[key], "each agent keeps its own complexity state")
			seen[key] = true
		}
	}
	require.Equal(t, complexitySessionKey(agents[0]), complexitySessionKey(withHeaders(map[string]string{"x-claude-code-agent-id": "agent-a"})))
}

func TestComplexityRequestRoleFollowsClaudeCodeRequestClass(t *testing.T) {
	chat := func(tools bool) *schemas.BifrostRequest {
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
		if tools {
			req.ChatRequest.Params = &schemas.ChatParameters{Tools: []schemas.ChatTool{
				{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "read_file"}},
			}}
		}
		return req
	}
	responses := func(tools bool) *schemas.BifrostRequest {
		req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{}}
		if tools {
			req.ResponsesRequest.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("read_file")},
			}}
		}
		return req
	}
	tests := []struct {
		name         string
		headers      map[string]string
		req          *schemas.BifrostRequest
		wantRole     complexityRequestRole
		wantSideRole bool
	}{
		{name: "no request class is a turn", req: chat(false), wantRole: complexityTurnRequest},
		{name: "main is a turn", headers: map[string]string{"x-claude-code-request-class": "main"}, req: chat(true), wantRole: complexityTurnRequest},
		{name: "subagent is a turn", headers: map[string]string{"x-claude-code-request-class": "subagent"}, req: chat(true), wantRole: complexityTurnRequest},
		{name: "workflow is a turn", headers: map[string]string{"x-claude-code-request-class": "workflow"}, req: chat(true), wantRole: complexityTurnRequest},
		{name: "an unknown class is a turn", headers: map[string]string{"x-claude-code-request-class": "background"}, req: chat(false), wantRole: complexityTurnRequest},
		{name: "compaction is forked", headers: map[string]string{"x-claude-code-request-class": "compaction"}, req: chat(true), wantRole: complexityForkedSideRequest, wantSideRole: true},
		{name: "compaction without tools is still forked", headers: map[string]string{"x-claude-code-request-class": "compaction"}, req: chat(false), wantRole: complexityForkedSideRequest, wantSideRole: true},
		{name: "auxiliary with chat tools is forked", headers: map[string]string{"x-claude-code-request-class": "auxiliary"}, req: chat(true), wantRole: complexityForkedSideRequest, wantSideRole: true},
		{name: "auxiliary with Responses tools is forked", headers: map[string]string{"x-claude-code-request-class": "auxiliary"}, req: responses(true), wantRole: complexityForkedSideRequest, wantSideRole: true},
		{name: "auxiliary without tools stands alone", headers: map[string]string{"x-claude-code-request-class": "auxiliary"}, req: chat(false), wantRole: complexityStandaloneSideRequest, wantSideRole: true},
		{name: "auxiliary Responses without tools stands alone", headers: map[string]string{"x-claude-code-request-class": "auxiliary"}, req: responses(false), wantRole: complexityStandaloneSideRequest, wantSideRole: true},
		{name: "surrounding whitespace is ignored", headers: map[string]string{"x-claude-code-request-class": " auxiliary "}, req: chat(false), wantRole: complexityStandaloneSideRequest, wantSideRole: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, tt.headers)
			require.Equal(t, tt.wantRole, complexityRequestRoleOf(ctx, tt.req))
			require.Equal(t, tt.wantSideRole, claudeCodeSideRequest(ctx))
		})
	}
	require.Equal(t, complexityTurnRequest, complexityRequestRoleOf(nil, nil), "a request with no context is a turn")
	require.False(t, claudeCodeSideRequest(nil))
}

func TestPublishLocalSessionFallbackPreservesProposalEvidence(t *testing.T) {
	score := 0.826
	proposal := complexityProposal{
		Result:          &complexity.ComplexityResult{Tier: complexity.TierSimple},
		Mechanism:       complexity.MechanismSemantic,
		Score:           &score,
		MatchedExemplar: "a casual greeting",
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	plugin := &RoutingPlugin{}
	result := plugin.publishLocalSessionFallback(ctx, plugin.complexityRuntime(), complexity.TierMedium, true, proposal)

	require.Equal(t, complexity.TierMedium, result.Tier)
	require.Equal(t, complexity.MechanismSession, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism))
	require.Nil(t, ctx.Value(schemas.BifrostContextKeyGovernanceComplexityScore))
	logs := ctx.GetRoutingEngineLogs()
	require.Len(t, logs, 1)
	require.Equal(
		t,
		`Session complexity reused after state-store failure: effective=MEDIUM proposed=SIMPLE source=semantic proposed_similarity=0.83 proposed_matched="a casual greeting"`,
		logs[0].Message,
	)
}
