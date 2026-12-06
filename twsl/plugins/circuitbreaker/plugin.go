// Package circuitbreaker watches provider response headers and reroutes a
// provider+model route to its fallback while its circuit is open.
package circuitbreaker

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	editionstore "github.com/twsl/bifrost/twsl/store"
	"github.com/twsl/bifrost/twsl/types"
)

// attemptRouteKey carries the route of the current attempt from PreLLMHook to
// PostLLMHook. It holds two small strings, never stream-sized data.
const attemptRouteKey schemas.BifrostContextKey = "bifrost-circuit-breaker-attempt-route"

const (
	defaultCooldown = 30 * time.Second
	maxChainDepth   = 16
)

type attemptRoute struct {
	provider string
	model    string
}

type routeKey struct {
	provider string
	model    string
}

// Plugin is the built-in circuit breaker. It holds no runtime-owned maps: the
// policy snapshot and the circuit states both live in the live store.
type Plugin struct {
	store  *Store
	logger schemas.Logger
}

// Init builds the plugin from explicit handles and a decoded policy document.
// The boot adapter owns the config.json plugin entry and lib.Config; this
// package only consumes the resolved config. When a store is configured it owns the document, and
// its stored value wins over the seed.
func Init(
	ctx context.Context,
	config *types.CircuitBreakerConfig,
	logger schemas.Logger,
	configStore configstore.ConfigStore,
	live *livestore.Store,
) (*Plugin, error) {
	if configStore == nil && logger != nil {
		logger.Warn("circuit breaker plugin has no config store; policies come from config.json only")
	}
	store, err := NewStore(ctx, live)
	if err != nil {
		return nil, err
	}
	resolved := config
	if configStore != nil {
		stored, err := editionstore.Get(ctx, configStore)
		if err != nil {
			if logger != nil {
				logger.Warn("[circuit-breaker] hydrate from configstore failed: %v", err)
			}
		} else {
			resolved = stored
		}
	}
	store.SetPolicies(resolved)
	return &Plugin{store: store, logger: logger}, nil
}

// NewWithStore builds a plugin around an existing store, used by the manager
// and by tests.
func NewWithStore(store *Store, logger schemas.Logger) *Plugin {
	return &Plugin{store: store, logger: logger}
}

// GetName implements schemas.BasePlugin.
func (p *Plugin) GetName() string { return PluginName }

// Cleanup implements schemas.BasePlugin. The live store owns the tables and
// closes them with the process.
func (p *Plugin) Cleanup() error { return nil }

// PreRequestHook redirects a request whose primary circuit is open. It runs
// once per top-level request and its mutations are committed to the request.
func (p *Plugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	snapshot := p.store.Snapshot()
	if snapshot == nil || len(snapshot.Policies) == 0 {
		return nil
	}
	now := time.Now()
	provider, model, fallbacks := req.GetRequestFields()
	keyID := selectedKeyID(ctx)

	primary := attemptRoute{provider: string(provider), model: model}
	if p.follow(&primary, snapshot, keyID, now) {
		req.SetProvider(schemas.ModelProvider(primary.provider))
		req.SetModel(primary.model)
	}

	if len(fallbacks) > 0 {
		redirected := make([]schemas.Fallback, 0, len(fallbacks))
		for _, fallback := range fallbacks {
			target := attemptRoute{provider: string(fallback.Provider), model: fallback.Model}
			// A fallback uses its own keys, so a key-scoped circuit on the
			// primary route does not apply to it.
			if p.follow(&target, snapshot, "", now) {
				fallback.Provider = schemas.ModelProvider(target.provider)
				fallback.Model = target.model
			}
			redirected = append(redirected, fallback)
		}
		req.SetFallbacks(redirected)
	}
	return nil
}

// follow walks a chain of open circuits until it reaches a closed one. A chain
// that leads back to a route it already passed stops at the last new target.
func (p *Plugin) follow(route *attemptRoute, snapshot *PolicySnapshot, keyID string, now time.Time) bool {
	var visited map[routeKey]struct{}
	changed := false
	for depth := 0; depth < maxChainDepth; depth++ {
		policy := findPolicy(snapshot, route.provider, route.model)
		if policy == nil || !policy.Enabled || !p.circuitOpen(policy, keyID, now) {
			return changed
		}
		if visited == nil {
			visited = make(map[routeKey]struct{}, 2)
		}
		key := routeKey{provider: route.provider, model: route.model}
		if _, ok := visited[key]; ok {
			return changed
		}
		visited[key] = struct{}{}
		route.provider = policy.FallbackProvider
		route.model = policy.FallbackModel
		changed = true
		keyID = ""
	}
	return changed
}

// PreLLMHook records the route of this attempt so the post-hook can tell a
// primary response from a fallback one. It does not change the request.
func (p *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	provider, model, _ := req.GetRequestFields()
	ctx.SetValue(attemptRouteKey, attemptRoute{provider: string(provider), model: model})
	return req, nil, nil
}

// PostLLMHook evaluates provider response headers against the matched policy
// and opens the circuit when the condition fires. It is idempotent: a stream
// calls it per chunk, and an already-open circuit just gets a fresh cooldown.
func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	snapshot := p.store.Snapshot()
	if snapshot == nil || len(snapshot.Policies) == 0 {
		return resp, bifrostErr, nil
	}
	attempt, _ := ctx.Value(attemptRouteKey).(attemptRoute)
	if attempt.model == "" {
		return resp, bifrostErr, nil
	}
	policy := findPolicy(snapshot, attempt.provider, attempt.model)
	if policy == nil || !policy.Enabled {
		return resp, bifrostErr, nil
	}

	headers, _ := ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string)
	if len(headers) == 0 && resp != nil {
		if fields := resp.GetExtraFields(); fields != nil {
			headers = fields.ProviderResponseHeaders
		}
	}
	if !conditionMatches(&policy.Condition, headers) {
		return resp, bifrostErr, nil
	}

	now := time.Now()
	cooldown := cooldownFor(policy, headers)
	if len(policy.PrimaryKeyIDs) == 0 {
		p.store.Open(circuitKey(policy.Name, ""), cooldown, now)
		return resp, bifrostErr, nil
	}
	keyID := selectedKeyID(ctx)
	if keyID != "" && contains(policy.PrimaryKeyIDs, keyID) {
		p.store.Open(circuitKey(policy.Name, keyID), cooldown, now)
		allTripped := true
		for _, id := range policy.PrimaryKeyIDs {
			if !p.store.IsOpen(circuitKey(policy.Name, id), now) {
				allTripped = false
				break
			}
		}
		if allTripped {
			p.store.Open(circuitKey(policy.Name, ""), cooldown, now)
		}
		return resp, bifrostErr, nil
	}
	// A key outside the configured set cannot open a sub-circuit; only the
	// shared circuit of the policy can be tripped by it.
	p.store.Open(circuitKey(policy.Name, ""), cooldown, now)
	return resp, bifrostErr, nil
}

var _ schemas.LLMPlugin = (*Plugin)(nil)

func findPolicy(snapshot *PolicySnapshot, provider, model string) *types.CircuitBreakerPolicy {
	for i := range snapshot.Policies {
		policy := &snapshot.Policies[i]
		if policy.PrimaryProvider == provider && policy.PrimaryModel == model {
			return policy
		}
	}
	return nil
}

func selectedKeyID(ctx *schemas.BifrostContext) string {
	id, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string)
	return id
}

// circuitOpen reports whether a policy's circuit holds back this request.
func (p *Plugin) circuitOpen(policy *types.CircuitBreakerPolicy, keyID string, now time.Time) bool {
	if len(policy.PrimaryKeyIDs) == 0 {
		return p.store.IsOpen(circuitKey(policy.Name, ""), now)
	}
	if keyID != "" && contains(policy.PrimaryKeyIDs, keyID) {
		return p.store.IsOpen(circuitKey(policy.Name, keyID), now)
	}
	return false
}

func contains(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func headerValue(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

// conditionMatches evaluates one signal set against the response headers.
func conditionMatches(condition *types.CircuitBreakerCondition, headers map[string]string) bool {
	if condition == nil || len(condition.Signals) == 0 {
		return false
	}
	or := !strings.EqualFold(strings.TrimSpace(condition.Operator), "AND")
	for i := range condition.Signals {
		signal := &condition.Signals[i]
		value, present := headerValue(headers, signal.HeaderName)
		matched := false
		switch {
		case signal.HeaderValue != "":
			matched = present && strings.EqualFold(value, signal.HeaderValue)
		case signal.HeaderContains != "":
			matched = present && strings.Contains(strings.ToLower(value), strings.ToLower(signal.HeaderContains))
		default:
			matched = present
		}
		if or && matched {
			return true
		}
		if !or && !matched {
			return false
		}
	}
	return !or
}

// cooldownFor reads the optional header-driven cooldown (in milliseconds) and
// falls back to the policy's default.
func cooldownFor(policy *types.CircuitBreakerPolicy, headers map[string]string) time.Duration {
	if policy.CooldownHeader != "" {
		if value, ok := headerValue(headers, policy.CooldownHeader); ok {
			if ms, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && ms > 0 {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	if policy.DefaultCooldown.Duration > 0 {
		return policy.DefaultCooldown.Duration
	}
	return defaultCooldown
}
