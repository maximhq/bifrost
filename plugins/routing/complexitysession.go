package routing

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/kvstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
)

const (
	// complexitySessionKind is the session state kind under which the effective tier is kept.
	complexitySessionKind          = "complexity"
	complexityTurnTierKind         = "complexity-turn-tier"
	complexitySessionInactivityTTL = 24 * time.Hour

	// Harness headers that tell a session's subagents apart; see complexityAgentID.
	claudeCodeAgentIDHeader   = "x-claude-code-agent-id"
	codexParentThreadIDHeader = "x-codex-parent-thread-id"
	codexThreadIDHeader       = "thread-id"

	// Claude Code's request class header and the classes that are not turns of a conversation;
	// see complexityRequestRoleOf.
	claudeCodeRequestClassHeader = "x-claude-code-request-class"
	claudeCodeAuxiliaryClass     = "auxiliary"
	claudeCodeCompactionClass    = "compaction"
)

// complexityRequestRole is how a request relates to the complexity state of the agent that sent it.
type complexityRequestRole uint8

const (
	// complexityTurnRequest is a turn of the agent's conversation: it reads and writes the
	// agent's turn and session tiers.
	complexityTurnRequest complexityRequestRole = iota
	// complexityForkedSideRequest is a side request built on the conversation's prompt, such as a
	// compaction or a suggested follow-up. On another model it could not reuse the
	// conversation's cached prompt, so it follows the agent's tier, and it writes no state.
	complexityForkedSideRequest
	// complexityStandaloneSideRequest is a side request with a prompt of its own, such as a title
	// or a safety check. It is classified on its own text, and it reads and writes no state.
	complexityStandaloneSideRequest
)

var errInvalidComplexitySessionTier = errors.New("invalid stored complexity session tier")

// complexitySessionStore retains one effective complexity tier per agent of a
// scoped session (see complexityStateKey). It stores no request content,
// classifier scores, model choices, provider-cache information, or turn
// history. The router calculates the highest tier before refreshing the
// entry's TTL. Because KVStore exposes the read and write as separate
// operations, overlapping requests for the same agent are best-effort and
// resolve by last writer wins.
type complexitySessionStore struct {
	store schemas.KVStore
	ttl   time.Duration
}

// complexityTurnTierStore keeps the latest effective tier for tool continuations.
type complexityTurnTierStore struct {
	store schemas.KVStore
}

// load returns a valid tier cached for the current session, without refreshing its TTL.
func (s *complexityTurnTierStore) load(key string) (string, bool, error) {
	if s == nil || s.store == nil {
		return "", false, nil
	}
	value, err := s.store.Get(key)
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	tier, err := decodeStoredComplexityTier(value)
	return tier, true, err
}

// save stores the served tier using the request's session-sticky inactivity TTL.
func (s *complexityTurnTierStore) save(key, tier string, ttl time.Duration) error {
	if s == nil || s.store == nil {
		return nil
	}
	if _, ok := complexityTierRank(tier); !ok {
		return fmt.Errorf("invalid complexity continuation tier %q", tier)
	}
	if ttl <= 0 {
		ttl = schemas.DefaultSessionStickyTTL
	}
	return s.store.SetWithTTL(key, tier, ttl)
}

type complexitySessionResolution struct {
	PreviousTier  string
	EffectiveTier string
	Existed       bool
	Escalated     bool
}

// newComplexitySessionStore creates monotonic session-tier storage.
func newComplexitySessionStore(store schemas.KVStore, ttl time.Duration) *complexitySessionStore {
	return &complexitySessionStore{store: store, ttl: ttl}
}

// load returns the current unexpired tier. When refresh is true, an existing
// entry receives a fresh inactivity TTL. It never creates an entry.
func (s *complexitySessionStore) load(key string, refresh bool) (string, bool, error) {
	if s == nil || s.store == nil {
		return "", false, nil
	}
	value, err := s.store.Get(key)
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}

	tier, err := decodeStoredComplexityTier(value)
	if err != nil {
		return "", true, err
	}
	if refresh {
		if err := s.store.SetWithTTL(key, tier, s.ttl); err != nil {
			return "", true, err
		}
	}
	return tier, true, nil
}

// resolve stores max(current, proposed) and refreshes the inactivity TTL. An
// empty proposal refreshes an existing entry but never creates one. The tier
// comparison belongs here rather than in the generic KV store; Get and
// SetWithTTL are intentionally a best-effort read-modify-write sequence.
func (s *complexitySessionStore) resolve(key, proposed string) (complexitySessionResolution, error) {
	if s == nil || s.store == nil {
		return complexitySessionResolution{EffectiveTier: proposed}, nil
	}
	if proposed != "" {
		if _, ok := complexityTierRank(proposed); !ok {
			return complexitySessionResolution{}, fmt.Errorf("invalid proposed complexity tier %q", proposed)
		}
	}

	previous, existed, err := s.load(key, false)
	if err != nil {
		return complexitySessionResolution{}, err
	}
	if !existed && proposed == "" {
		return complexitySessionResolution{}, nil
	}

	effective := proposed
	if existed && (effective == "" || complexityTierAtLeast(previous, effective)) {
		effective = previous
	}
	if err := s.store.SetWithTTL(key, effective, s.ttl); err != nil {
		return complexitySessionResolution{}, err
	}
	return complexitySessionResolution{
		PreviousTier:  previous,
		EffectiveTier: effective,
		Existed:       existed,
		Escalated:     existed && proposed != "" && effective != previous,
	}, nil
}

// complexityTierRank returns the ordering rank for a supported tier.
func complexityTierRank(tier string) (int, bool) {
	switch tier {
	case complexity.TierSimple:
		return 1, true
	case complexity.TierMedium:
		return 2, true
	case complexity.TierComplex:
		return 3, true
	default:
		return 0, false
	}
}

// complexityTierAtLeast reports whether the left tier is at least as complex as the right.
func complexityTierAtLeast(left, right string) bool {
	leftRank, leftOK := complexityTierRank(left)
	rightRank, rightOK := complexityTierRank(right)
	return leftOK && rightOK && leftRank >= rightRank
}

// decodeStoredComplexityTier validates and canonicalizes a tier read from KV storage.
func decodeStoredComplexityTier(value any) (string, error) {
	var tier string
	switch typed := value.(type) {
	case string:
		tier = typed
	case []byte:
		if err := json.Unmarshal(typed, &tier); err != nil {
			tier = string(typed)
		}
	default:
		return "", fmt.Errorf("%w: value has type %T", errInvalidComplexitySessionTier, value)
	}
	if _, ok := complexityTierRank(tier); !ok {
		return "", fmt.Errorf("%w: %q", errInvalidComplexitySessionTier, tier)
	}
	return tier, nil
}

// complexitySessionKey is where the request's agent keeps its effective tier: the shared
// session state key, scoped to the virtual key and user the request is attributed to, under
// the complexity kind. See complexityStateKey for the agent scoping.
func complexitySessionKey(ctx *schemas.BifrostContext) string {
	return complexitySessionKeyFor(ctx, "")
}

// complexitySessionKeyFor is complexitySessionKey for one model router, so routers never
// raise each other's session tiers.
func complexitySessionKeyFor(ctx *schemas.BifrostContext, routerID string) string {
	return complexityStateKey(ctx, complexityRouterKind(complexitySessionKind, routerID))
}

// complexityTurnTierKey scopes continuation tier state to the request's session, caller and
// agent, so a subagent's tool loop never resumes on a tier its parent served, or the reverse.
func complexityTurnTierKey(ctx *schemas.BifrostContext) string {
	return complexityTurnTierKeyFor(ctx, "")
}

// complexityTurnTierKeyFor is complexityTurnTierKey for one model router.
func complexityTurnTierKeyFor(ctx *schemas.BifrostContext, routerID string) string {
	return complexityStateKey(ctx, complexityRouterKind(complexityTurnTierKind, routerID))
}

// complexityRouterKind scopes a state kind to a model router. The Complexity Router page's
// config, which has no router id, keeps the kinds written before routers existed, so its
// session state is unchanged.
func complexityRouterKind(kind, routerID string) string {
	if routerID == "" {
		return kind
	}
	return kind + ":" + routerID
}

// complexityStateKey keys complexity state per agent rather than per session. Harnesses run
// subagents under their parent's session id, yet each subagent works from its own prompt and
// transcript: sharing one entry would route every subagent on its parent's tier and let a
// subagent's tier escalate the parent. The main conversation adds no key part, so its keys
// stay identical to those written before agents were told apart.
func complexityStateKey(ctx *schemas.BifrostContext, kind string) string {
	if agentID := complexityAgentID(ctx); agentID != "" {
		return bifrost.SessionStateKey(ctx, kind, agentID)
	}
	return bifrost.SessionStateKey(ctx, kind)
}

// complexityAgentID names the subagent that issued the request, or "" for a session's main
// conversation and for clients that do not identify their agents. Claude Code sends an agent
// id only from agents it spawned; Codex names every thread, so its thread id counts only on a
// request that also names a parent thread. OpenCode needs no entry because it gives each
// subagent a session of its own.
func complexityAgentID(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	if agentID := strings.TrimSpace(headers[claudeCodeAgentIDHeader]); agentID != "" {
		return agentID
	}
	if strings.TrimSpace(headers[codexParentThreadIDHeader]) != "" {
		return strings.TrimSpace(headers[codexThreadIDHeader])
	}
	return ""
}

// complexityRequestRoleOf reads the request's role from Claude Code's request class. A request
// without one, or with a class other than auxiliary or compaction, is a turn, so clients that do
// not label their requests keep the turn behaviour. An auxiliary request is forked when it carries
// tools: a cached prompt prefix starts with the tools, so a request without them cannot share the
// conversation's cached prompt.
func complexityRequestRoleOf(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) complexityRequestRole {
	switch claudeCodeRequestClass(ctx) {
	case claudeCodeCompactionClass:
		return complexityForkedSideRequest
	case claudeCodeAuxiliaryClass:
		if requestCarriesTools(req) {
			return complexityForkedSideRequest
		}
		return complexityStandaloneSideRequest
	default:
		return complexityTurnRequest
	}
}

// claudeCodeSideRequest reports whether Claude Code labelled the request as something other than a
// turn of the conversation, which never sets the agent's turn tier.
func claudeCodeSideRequest(ctx *schemas.BifrostContext) bool {
	switch claudeCodeRequestClass(ctx) {
	case claudeCodeAuxiliaryClass, claudeCodeCompactionClass:
		return true
	default:
		return false
	}
}

// claudeCodeRequestClass returns the request class Claude Code sent, or "" when it sent none.
// Claude Code sends it only when its gateway hint headers are on.
func claudeCodeRequestClass(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	return strings.TrimSpace(headers[claudeCodeRequestClassHeader])
}

// requestCarriesTools reports whether a chat or Responses request declares any tools.
func requestCarriesTools(req *schemas.BifrostRequest) bool {
	if req == nil {
		return false
	}
	if req.ChatRequest != nil && req.ChatRequest.Params != nil && len(req.ChatRequest.Params.Tools) > 0 {
		return true
	}
	return req.ResponsesRequest != nil && req.ResponsesRequest.Params != nil && len(req.ResponsesRequest.Params.Tools) > 0
}

// complexityTurnTierTTL honors the request's session TTL, matching provider stickiness.
func complexityTurnTierTTL(ctx *schemas.BifrostContext) time.Duration {
	if ctx != nil {
		if ttl, ok := ctx.Value(schemas.BifrostContextKeySessionTTL).(time.Duration); ok && ttl > 0 {
			return ttl
		}
	}
	return schemas.DefaultSessionStickyTTL
}
