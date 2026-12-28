package bifrost

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// Session state keeps a request that carries a session id on what served that session before.
// The session id is chosen by the caller, so two callers can send the same one; every piece of
// session state is therefore keyed under who the request's grant identity attributes it to,
// the virtual key and user, or under the deployment as a whole when neither is known. State
// lives in the SessionAffinityStore the affinity was built over, so it is shared wherever that
// store is.

// SessionAffinityStore holds the session state the shipped session affinity keeps between
// requests: which route and key served a session. Keys are strings the affinity builds under
// SessionStateKeyPrefix, values are strings, and an entry expires after its TTL (zero never
// expires). The store is shared wherever the caller shares it.
type SessionAffinityStore interface {
	// Get returns the live value under key.
	Get(key string) (string, bool)
	// PutWithTTL stores value under key, replacing what was there.
	PutWithTTL(key, value string, ttl time.Duration)
	// PutIfAbsent stores value under key only when it holds no live value, and reports whether
	// it stored it.
	PutIfAbsent(key, value string, ttl time.Duration) bool
	// CompareAndSwap stores value under key only when its live value is still old, as one step no
	// other write can come between, and reports whether it stored it.
	CompareAndSwap(key, old, value string, ttl time.Duration) bool
	// CompareAndDelete removes key only when its live value is still old, as one step no other
	// write can come between, and reports whether it removed it.
	CompareAndDelete(key, old string) bool
}

const (
	// SessionStateKeyPrefix starts every session state key.
	SessionStateKeyPrefix = "session:v2:"

	// SessionStateKindRoute is the state kind of a session's route binding: the provider and
	// model that served the session for what the caller asked for.
	SessionStateKindRoute = "route"
	// SessionStateKindKey is the state kind of a session's key binding within one provider and
	// model.
	SessionStateKindKey = "key"

	// sessionAffinityResolvedKey is where the shipped affinity remembers, for the life of one
	// request, what it settled at resolve time, so that the outcome can tell a move from a bind
	// that lost a race.
	sessionAffinityResolvedKey schemas.BifrostContextKey = "bifrost-session-affinity-resolved"
)

// sessionResolution is what sessionAffinity settled for a request before it was dispatched.
type sessionResolution struct {
	route    string        // the route binding the request followed, as routeString spells it
	keyRoute schemas.Route // the route ResolveKey answered for
	keyID    string        // the key binding the request followed on keyRoute
}

// sessionAffinity is the session affinity Bifrost ships. It knows nothing beyond what requests
// show it: a session stays on the provider that last served it, when routing still offers that
// provider, and on the key that last served it within a provider, while that key stays
// eligible. Bindings are written when a request is served, so a fallback that served becomes
// the session's new home and a key that only ever failed is never bound. A binding the request
// followed into a failure is dropped: a session is never held on a provider or key that just
// failed it for the rest of the TTL.
type sessionAffinity struct {
	store  SessionAffinityStore
	logger schemas.Logger
}

// NewSessionAffinity builds the affinity Bifrost ships over store. A deployment that keeps session
// state passes it as BifrostConfig.SessionAffinity; with none configured, Init leaves session
// affinity off. It is returned as the interface so a deployment that registers its own can embed
// it and delegate: decide first from what it knows, then let this one keep the bindings. Without
// a store it declines every request. The logger may not be nil.
func NewSessionAffinity(store SessionAffinityStore, logger schemas.Logger) schemas.SessionAffinity {
	return &sessionAffinity{store: store, logger: logger}
}

// ResolveRoute implements schemas.SessionAffinity: for a request that left the provider to
// routing, the route that last served the session for that model, provider and model together,
// moves to the front of the chain when the chain offers it. A request that named its provider
// is left as it is.
func (a *sessionAffinity) ResolveRoute(ctx *schemas.BifrostContext, requested schemas.Route, chain []schemas.Route) []schemas.Route {
	if a == nil || a.store == nil || ctx == nil {
		return chain
	}
	if len(chain) == 0 {
		return chain
	}
	// A caller that named the provider is asking for it, not for whatever served the session
	// last. Such a request is never reordered; only its key within that provider is the
	// session's to keep.
	if requested.Provider != "" {
		return chain
	}
	key := SessionStateKey(ctx, SessionStateKindRoute, string(requested.Provider), requested.Model)
	bound, found := SessionStateString(a.store, key)
	if !found {
		return chain
	}
	boundRoute, ok := ParseRouteState(bound)
	if !ok {
		// Nothing can follow a binding that names no route, and keeping it would refuse the
		// next served request's first-writer bind until it expired.
		a.store.CompareAndDelete(key, bound)
		return chain
	}
	// A binding names a route, provider and model together, and only that route counts as the
	// session's. A chain offering the provider on another model does not offer it: following the
	// provider alone would move a session bound to vertex/opus-4-8 onto a vertex/opus-4-7
	// fallback entry, an older model than the primary routing proposed, and keep it there.
	at := slices.IndexFunc(chain, func(route schemas.Route) bool {
		return route.Provider == boundRoute.Provider && route.Model == boundRoute.Model
	})
	if at < 0 {
		// The chain is what this request may use, so a binding outside it is stale. Dropping it
		// lets the next served request bind afresh and the session converge there, instead of
		// scattering across routing's picks until the binding expires.
		a.store.CompareAndDelete(key, bound)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Session was last served by %s for %s, which this request cannot use, so the routing decision stands and the session rebinds on its next served request", bound, requested.Model))
		// Refusing a stale binding, and dropping it, is as much a decision as following one: the
		// engine is listed so a trail entry is never attributed to an engine the request does not
		// record. The paths that write no entry, an unreadable binding and no binding at all, stay
		// silent at both levels.
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineSessionAffinity)
		return chain
	}
	rememberFollowedRoute(ctx, RouteStateValue(chain[at]))
	schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineSessionAffinity)
	if at == 0 {
		// The session and routing agree, so the chain is left as it is. Say so anyway: a trail that
		// falls silent here cannot be told apart from one where the session was never consulted,
		// and the key level below reports every reuse whether or not it changed anything.
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Session stays on %s for %s, which routing also proposed", bound, requested.Model))
		return chain
	}
	resolved := make([]schemas.Route, 0, len(chain))
	resolved = append(resolved, chain[at])
	resolved = append(resolved, chain[:at]...)
	resolved = append(resolved, chain[at+1:]...)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Session stays on %s for %s; routing proposed %s", bound, requested.Model, RouteStateValue(chain[0])))
	return resolved
}

// ResolveKey implements schemas.SessionAffinity: the key that last served the session on this
// provider and model is used while it is still eligible. Only the primary provider of a
// request answers from a binding; a fallback provider serves because the primary could not,
// and what it serves with is settled by the outcome. A pool of one key has nothing to choose, so
// it never answers from a binding; a binding to a key that left the pool is still dropped there,
// as from a larger pool, so the key coming back does not take the session back.
func (a *sessionAffinity) ResolveKey(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, eligible []schemas.Key) (schemas.Key, bool) {
	if a == nil || a.store == nil || ctx == nil || len(eligible) == 0 {
		return schemas.Key{}, false
	}
	if fallbackIndex, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); fallbackIndex > 0 {
		return schemas.Key{}, false
	}
	key := SessionStateKey(ctx, SessionStateKindKey, string(provider), model)
	boundID, found := SessionStateString(a.store, key)
	if !found || (len(eligible) == 1 && eligible[0].ID == boundID) {
		return schemas.Key{}, false
	}
	for _, candidate := range eligible {
		if candidate.ID != boundID {
			continue
		}
		rememberFollowedKey(ctx, provider, model, candidate.ID)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Session reused key %s for %s/%s", candidate.Name, provider, model))
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineSessionAffinity)
		return candidate, true
	}
	a.store.CompareAndDelete(key, boundID)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("The key this session last used for %s/%s is no longer eligible, so one is being picked", provider, model))
	return schemas.Key{}, false
}

// Observe implements schemas.SessionAffinity: a served request binds the session to the route
// and key that served it. A binding the request followed is refreshed when it served and
// replaced when something else did; a session with no binding takes the first that lands. A
// fallback that served replaces the key binding on its provider, since it picked that key
// without the session. A binding the request followed and did not serve on is dropped, whether
// the request failed outright or a fallback rescued it: the provider or key it named just
// failed this session, and keeping it would send every request for the rest of the TTL back
// there first. A binding that another request of the session changed meanwhile is no longer the
// one the request followed, and stays as it is. A failure writes nothing else, a binding the
// request did not follow says nothing about the failure and is left alone, and a request the
// caller cancelled keeps everything, since that failure is not the provider's. A request that
// carried a direct key and was served by a fallback binds no route: only the first route is tried
// with the caller's key, so the fallback served on the gateway's keys and says nothing about where
// the caller's key works.
func (a *sessionAffinity) Observe(ctx *schemas.BifrostContext, requested schemas.Route, outcome schemas.RouteOutcome) {
	if a == nil || a.store == nil || ctx == nil {
		return
	}
	ttl := sessionTTLFromContext(ctx)
	resolved, _ := ctx.Value(sessionAffinityResolvedKey).(sessionResolution)

	// A caller that gave up on the request says nothing about the provider or key it followed,
	// so a cancellation keeps both bindings. A deadline is the provider's failure to answer in
	// time, and is treated like any other failure below.
	if outcome.Served == nil && cancelledByCaller(outcome.Err) {
		return
	}
	if resolved.keyID != "" && (outcome.Served == nil || *outcome.Served != resolved.keyRoute) &&
		a.store.CompareAndDelete(SessionStateKey(ctx, SessionStateKindKey, string(resolved.keyRoute.Provider), resolved.keyRoute.Model), resolved.keyID) {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("The key this session followed for %s/%s failed, so the session forgets it and a key is picked normally next time", resolved.keyRoute.Provider, resolved.keyRoute.Model))
	}
	if outcome.Served == nil {
		if resolved.route != "" && requested.Provider == "" &&
			a.store.CompareAndDelete(SessionStateKey(ctx, SessionStateKindRoute, string(requested.Provider), requested.Model), resolved.route) {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("The provider this session followed for %s failed, so the session forgets it and the next request follows the routing decision", requested.Model))
		}
		return
	}
	served := *outcome.Served

	// Only a request that left the provider to routing binds a route; one that named it has
	// nothing to remember at that level, even when a fallback served.
	if requested.Provider == "" {
		routeKey := SessionStateKey(ctx, SessionStateKindRoute, string(requested.Provider), requested.Model)
		if outcome.DirectKey && outcome.Fallback {
			// Binding the fallback would put it first on the next request, and send the caller's
			// key to a provider it may not be for. A binding the request followed did not serve,
			// so it is dropped as for a failure, and the next request follows the routing decision.
			if resolved.route != "" {
				a.store.CompareAndDelete(routeKey, resolved.route)
			}
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Fallback %s served %s without the caller's own key, so the session does not bind to it and the next request follows the routing decision", RouteStateValue(served), requested.Model))
			schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineSessionAffinity)
		} else {
			a.settle(routeKey, RouteStateValue(served), resolved.route, ttl)
		}
	}
	if outcome.KeyID != "" {
		key := SessionStateKey(ctx, SessionStateKindKey, string(served.Provider), served.Model)
		followed := ""
		if resolved.keyRoute == served {
			followed = resolved.keyID
		}
		if followed == "" && outcome.Fallback {
			// A fallback attempt gets no key from the session, so a key its provider already held
			// for the session is older than the one that just served there, and gives way to it.
			a.store.PutWithTTL(key, outcome.KeyID, ttl)
		} else {
			a.settle(key, outcome.KeyID, followed, ttl)
		}
	}
}

// settle writes what served under key. A request that followed no binding binds only if
// nothing has landed first, so parallel first requests of one session converge on whichever
// finished first. A request that followed a binding refreshes it when it served and moves it
// to what served instead, as long as the binding is still the one it followed; when it is gone,
// the request binds like one that followed none.
func (a *sessionAffinity) settle(key, value, followed string, ttl time.Duration) {
	if followed != "" && a.store.CompareAndSwap(key, followed, value, ttl) {
		if followed != value {
			a.logger.Debug("session moved from %s to %s", followed, value)
		}
		return
	}
	a.store.PutIfAbsent(key, value, ttl)
}

// cancelledByCaller reports whether the request ended because the caller abandoned it, which
// core records as schemas.RequestCancelled, as opposed to a deadline (schemas.RequestTimedOut).
func cancelledByCaller(err *schemas.BifrostError) bool {
	return err != nil && err.Error != nil && err.Error.Type != nil && *err.Error.Type == schemas.RequestCancelled
}

// rememberFollowedRoute records the route binding this request followed, for Observe.
func rememberFollowedRoute(ctx *schemas.BifrostContext, route string) {
	resolution, _ := ctx.Value(sessionAffinityResolvedKey).(sessionResolution)
	resolution.route = route
	ctx.SetValue(sessionAffinityResolvedKey, resolution)
}

// rememberFollowedKey records that this request runs on keyID because its session does, for Observe.
func rememberFollowedKey(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model, keyID string) {
	resolution, _ := ctx.Value(sessionAffinityResolvedKey).(sessionResolution)
	resolution.keyRoute = schemas.Route{Provider: provider, Model: model}
	resolution.keyID = keyID
	ctx.SetValue(sessionAffinityResolvedKey, resolution)
}

// RouteStateValue spells a route as a route binding stores it. Provider names carry no slash,
// so the first one separates the provider from the model.
func RouteStateValue(route schemas.Route) string {
	return string(route.Provider) + "/" + route.Model
}

// ParseRouteState reads a route back from what RouteStateValue wrote. ok is false when the
// value names no provider.
func ParseRouteState(value string) (schemas.Route, bool) {
	provider, model, found := strings.Cut(value, "/")
	if !found || provider == "" {
		return schemas.Route{}, false
	}
	return schemas.Route{Provider: schemas.ModelProvider(provider), Model: model}, true
}

// resolveSessionRoute asks the session affinity to settle the chain the routing hooks
// produced for req and applies its answer: the first route becomes the primary, the rest its
// fallbacks. A request no hook could route is left for validation to refuse.
func (bifrost *Bifrost) resolveSessionRoute(ctx *schemas.BifrostContext, requested schemas.Route, req *schemas.BifrostRequest) {
	// A context can carry what an earlier request on it followed. It is forgotten before anything
	// else, so whichever way this request goes, including the returns below that never ask the
	// affinity, Observe cannot take the earlier request's choices for this one's.
	ctx.ClearValue(sessionAffinityResolvedKey)
	if !schemas.IsSessionAffinityActive(ctx) {
		// A request that carries a session but switched affinity off is routed as if it had none.
		// Say so: the session id is on the log record either way, so a trail that stayed silent
		// here reads as though affinity was consulted and had nothing to add.
		if sessionIDFromContext(ctx) != "" {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Request carries a session but asked not to follow it, so the routing decision stands for %s", requested.Model))
		}
		return
	}
	provider, model, fallbacks := req.GetRequestFields()
	if provider == "" {
		return
	}
	// A key the caller pinned belongs to one provider. When that provider heads the chain, the
	// request names it as firmly as a provider-prefixed model does, and the session does not move it:
	// the promoted provider has no such key, so that attempt would fail at key selection and the
	// fallback would run without the pin. A pin on another provider's key is left to the session,
	// which may well be moving the request to that provider.
	if bifrost.callerPinsKeyOf(ctx, provider) {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, fmt.Sprintf("Request pins the caller's key on %s, so the session keeps the routing decision for %s", provider, requested.Model))
		return
	}
	// Every route carries the key pinned for it: the primary's is the routing pin
	// RunPreRequestHooks committed, each fallback's is its own. A pin names a key of one
	// provider, so it must follow that provider through the reorder: looked up among another
	// provider's keys it can only fail, and the attempt would die before the provider was called.
	primaryKeyPin := routingKeyPinFromContext(ctx)
	chain := make([]schemas.Route, 0, 1+len(fallbacks))
	chain = append(chain, schemas.Route{Provider: provider, Model: model, KeyID: primaryKeyPin})
	for _, fallback := range fallbacks {
		chain = append(chain, schemas.Route{Provider: fallback.Provider, Model: fallback.Model, KeyID: strings.TrimSpace(fallback.KeyID)})
	}
	if bifrost.sessionAffinity == nil {
		return
	}
	resolved := bifrost.sessionAffinity.ResolveRoute(ctx, requested, chain)
	if len(resolved) == 0 || slices.Equal(resolved, chain) {
		return
	}
	req.SetProvider(resolved[0].Provider)
	req.SetModel(resolved[0].Model)
	// A demoted primary keeps its pin as a fallback pin, which the fallback loop re-applies
	// after clearing the previous attempt's context; a promoted fallback brings its own.
	// The session only reorders the chain the hooks produced, so a chain Bifrost inferred stays inferred.
	inferred := len(fallbacks) > 0 && fallbacks[0].Inferred
	next := make([]schemas.Fallback, 0, len(resolved)-1)
	for _, route := range resolved[1:] {
		next = append(next, schemas.Fallback{Provider: route.Provider, Model: route.Model, KeyID: route.KeyID, Inferred: inferred})
	}
	req.SetFallbacks(next)
	if resolved[0].KeyID == primaryKeyPin {
		return
	}
	setRoutingPin(ctx, resolved[0].KeyID)
	moved := fmt.Sprintf("Session moved the request from %s to %s", provider, resolved[0].Provider)
	if resolved[0].KeyID != "" {
		moved += ", which brings the key pinned for it"
	} else {
		moved += ", so a key is picked normally there"
	}
	if primaryKeyPin != "" {
		moved += fmt.Sprintf("; the key pinned for %s applies if %s is tried as a fallback", provider, provider)
	}
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineSessionAffinity, schemas.LogLevelInfo, moved)
}

// routingKeyPinFromContext returns the key a matched model router's target pinned for the primary attempt,
// as the routing plugin recorded it and RunPreRequestHooks committed it, or "" when none did.
func routingKeyPinFromContext(ctx *schemas.BifrostContext) string {
	pin, _ := ctx.Value(schemas.BifrostContextKeyRoutingPinnedAPIKeyID).(string)
	return strings.TrimSpace(pin)
}

// callerPinsKeyOf reports whether the caller pinned the request, by key id or name, to one of
// provider's keys. A model router's pin takes the primary attempt over entirely: RunPreRequestHooks
// commits it into the same api-key-id and key selection reads that id before any name, so with a
// router pin present the caller's pins say nothing about the primary, and the session moves the
// router's pin with its route as usual.
func (bifrost *Bifrost) callerPinsKeyOf(ctx *schemas.BifrostContext, provider schemas.ModelProvider) bool {
	if routingKeyPinFromContext(ctx) != "" {
		return false
	}
	id, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string)
	id = strings.TrimSpace(id)
	name, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string)
	name = strings.TrimSpace(name)
	if id == "" && name == "" {
		return false
	}
	keys, err := bifrost.account.GetKeysForProvider(ctx, provider)
	if err != nil {
		return false
	}
	for _, key := range keys {
		// Key selection matches the id first and the name only when no id was given.
		if (id != "" && key.ID == id) || (id == "" && key.Name == name) {
			return true
		}
	}
	return false
}

// setRoutingPin makes keyID the pin the primary attempt reads, in the routing pin and in the
// api-key-id it is committed into, or clears both when keyID is empty so the attempt selects a
// key normally. It runs after the hooks' blocked phase, where the reserved key is writable, as
// it is when RunPreRequestHooks commits the pin. A caller's own pins are not touched: with no
// routing pin the api-key-id is the caller's, and it is left as it is.
func setRoutingPin(ctx *schemas.BifrostContext, keyID string) {
	if keyID == "" {
		ctx.ClearValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID)
		ctx.ClearValue(schemas.BifrostContextKeyAPIKeyID)
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, keyID)
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, keyID)
}

// observeSessionOutcome tells the session affinity how a request ended: the route that served
// it and the key that route used, or nothing served and the error it ended in, and whether the
// request carried a direct key, which the caller reads before the first fallback clears it.
func (bifrost *Bifrost) observeSessionOutcome(ctx *schemas.BifrostContext, requested schemas.Route, served *schemas.Route, fallback, directKey bool, err *schemas.BifrostError) {
	if bifrost.sessionAffinity == nil || !schemas.IsSessionAffinityActive(ctx) {
		return
	}
	outcome := schemas.RouteOutcome{Served: served, Fallback: fallback, DirectKey: directKey, Err: err}
	// The primary attempt of a request that carried a direct key served on the caller's own key,
	// which is no key of the pool: a key binding naming it could never be followed.
	if served != nil && !(directKey && !fallback) {
		outcome.KeyID, _ = ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string)
	}
	bifrost.sessionAffinity.Observe(ctx, requested, outcome)
}

// ObserveSessionTurn tells the session affinity how a turn ended that its caller dispatched to
// the provider itself, outside the request pipeline, such as a turn the native Responses
// WebSocket path relays: served on keyID when err is nil, or failed with err. The turn's
// provider and model are both what it asked for and what served it, since such a path has no
// fallbacks. A turn on the caller's direct key binds no key, as on the pipeline.
func (bifrost *Bifrost) ObserveSessionTurn(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model, keyID string, err *schemas.BifrostError) {
	if bifrost.sessionAffinity == nil || !schemas.IsSessionAffinityActive(ctx) {
		return
	}
	route := schemas.Route{Provider: provider, Model: model}
	_, directKey := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
	outcome := schemas.RouteOutcome{DirectKey: directKey, Err: err}
	if err == nil {
		outcome.Served = &route
		if !directKey {
			outcome.KeyID = keyID
		}
	}
	bifrost.sessionAffinity.Observe(ctx, route, outcome)
}

// SessionStateKey builds the store key for one piece of session state: its kind, the request's
// session, who that session belongs to, and whatever further parts tell instances of that kind
// apart (a provider and model for a key binding). The session and its owner come from ctx: the
// session id, and the virtual key and user the grant identity attributes the request to. A
// request nothing governs, or whose identity is not settled, is scoped to the deployment.
// Everything but the kind is hashed, so the key is bounded in size and carries no
// caller-supplied text. Any component that keeps per-session state keys it this way, so one
// session id means one thing everywhere.
func SessionStateKey(ctx *schemas.BifrostContext, kind string, parts ...string) string {
	virtualKeyID, userID := sessionIdentityParts(ctx)
	h := sha256.New()
	for _, part := range append([]string{virtualKeyID, userID, sessionIDFromContext(ctx)}, parts...) {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return SessionStateKeyPrefix + kind + ":" + hex.EncodeToString(h.Sum(nil))
}

// sessionIdentityParts is who the request is attributed to, as far as its grant identity has
// settled it: the virtual key it was made with and the user behind it, either possibly empty.
func sessionIdentityParts(ctx *schemas.BifrostContext) (virtualKeyID, userID string) {
	if ctx == nil {
		return "", ""
	}
	grant := ctx.Grant()
	if grant == nil {
		return "", ""
	}
	identity := grant.Identity()
	if identity == nil {
		return "", ""
	}
	if key := identity.VirtualKey(); key != nil {
		virtualKeyID = key.ID
	}
	if user := identity.User(); user != nil {
		userID = user.ID
	}
	return virtualKeyID, userID
}

// sessionIDFromContext returns the request's session id, or "" when it carries none.
func sessionIDFromContext(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	sessionID, _ := ctx.Value(schemas.BifrostContextKeySessionID).(string)
	return sessionID
}

// sessionTTLFromContext returns how long session state written for this request stays alive:
// the request's own TTL when it set one, otherwise schemas.DefaultSessionStickyTTL.
func sessionTTLFromContext(ctx *schemas.BifrostContext) time.Duration {
	if ctx != nil {
		if ttl, ok := ctx.Value(schemas.BifrostContextKeySessionTTL).(time.Duration); ok && ttl > 0 {
			return ttl
		}
	}
	return schemas.DefaultSessionStickyTTL
}

// SessionStateString reads the string under key. A missing key and an empty value both read
// as not found.
func SessionStateString(store SessionAffinityStore, key string) (string, bool) {
	value, ok := store.Get(key)
	if !ok || value == "" {
		return "", false
	}
	return value, true
}
