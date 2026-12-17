package bifrost

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// Upstream health tracking.
//
// Every provider attempt chain (one provider in a fallback list, after core's key rotation and
// retries) ends in a success or a final error. The final error is what tells a client that this
// provider cannot serve this model right now: core already walked every key it could, so a
// rate limit or quota refusal that survives the walk is the provider's, not one key's. The
// tracker keeps that verdict per provider/model pair with a cooldown, so a client choosing
// between routes can skip a pair Bifrost knows will be refused before it spends a request on it.
//
// A streamed chain ends when its stream does: a stream that fails after reaching the client
// counts as a failure but starts no cooldown, since no other key could take over by then.

const (
	// upstreamRateLimitCooldown is the cooldown after a rate limit the provider gave no
	// Retry-After hint for, multiplied by the consecutive failures (capped below).
	upstreamRateLimitCooldown = 30 * time.Second
	// upstreamRateLimitCooldownMax caps the escalated rate-limit cooldown.
	upstreamRateLimitCooldownMax = 5 * time.Minute
	// upstreamRefusalCooldown is the cooldown after a refusal waiting does not fix on its own
	// timescale (exhausted quota, rejected credential, no model access, region block, retired
	// model). It is a re-probe interval: the next request after it either clears the pair or
	// starts a new cooldown.
	upstreamRefusalCooldown = 10 * time.Minute
	// upstreamHealthMaxEntries bounds the tracked pairs. A new pair beyond it replaces the pair
	// whose last failure is oldest among those not cooling down, and is dropped only while every
	// tracked pair is cooling down.
	upstreamHealthMaxEntries = 4096
	// upstreamHealthIdleTTL is how long a pair with no new failure is kept once its cooldown
	// has passed.
	upstreamHealthIdleTTL = time.Hour
	// upstreamFailureBucketWidth is the span one failure counter covers. The window is counted in
	// steps of it: a failure leaves the counts between UpstreamHealthWindow minus one step and
	// UpstreamHealthWindow after it.
	upstreamFailureBucketWidth = 10 * time.Second
	// upstreamFailureBuckets is the number of failure counters kept per pair, one per step of the
	// reporting window.
	upstreamFailureBuckets = int64(schemas.UpstreamHealthWindow / upstreamFailureBucketWidth)
)

type upstreamHealthKey struct {
	provider schemas.ModelProvider
	model    string
}

// upstreamFailureBucket counts the failures a pair saw in one step of upstreamFailureBucketWidth.
type upstreamFailureBucket struct {
	step       int64 // Unix time divided by upstreamFailureBucketWidth the counts belong to
	failures   int32
	rateLimits int32
}

type upstreamHealthState struct {
	mu                  sync.Mutex
	failureClass        schemas.FailureClass
	statusCode          *int
	cooldownUntil       time.Time
	lastFailureAt       time.Time
	lastSuccessAt       time.Time
	consecutiveFailures int
	recent              [upstreamFailureBuckets]upstreamFailureBucket
}

// upstreamHealthTracker records per provider/model upstream outcomes. The zero value is ready.
type upstreamHealthTracker struct {
	mu      sync.RWMutex
	entries map[upstreamHealthKey]*upstreamHealthState
	// nextPruneAt is the earliest time (Unix nanoseconds, 0 for none) a full tracker can free an
	// entry: every tracked pair is cooling down until at least then, so a new pair arriving
	// earlier is dropped without scanning every entry. A cooldown that ends or shortens clears it.
	nextPruneAt atomic.Int64
	// generations counts each provider's removals. A stream outlives the worker that started it,
	// so it records only while its provider is still in the generation the stream started in.
	generations map[schemas.ModelProvider]uint64
	// baseProvider returns the built-in provider a custom provider is built on, or the provider
	// itself; nil treats every provider as built-in. The catalog keys its rows by the built-in
	// provider, so a pair is admitted by its base provider while its entry keeps the custom name.
	baseProvider func(schemas.ModelProvider) schemas.ModelProvider
}

// upstreamCooldownEffect is what a recorded failure does to the pair's cooldown.
type upstreamCooldownEffect int

const (
	// cooldownStart sets the cooldown from this failure, replacing any running one: every key in
	// the pool was refused, so this walk is the newest word on when the pool recovers, earlier or
	// later than the last.
	cooldownStart upstreamCooldownEffect = iota
	// cooldownKeep leaves any cooldown as it was: the chain stopped before every key had been
	// refused, so another key may still serve the pair.
	cooldownKeep
	// cooldownEnd ends any cooldown: the upstream had accepted the request before failing it.
	cooldownEnd
)

// upstreamCooldown returns how long a pair stays unavailable after a final failure of class,
// and false for a class that does not make the pair unavailable.
func upstreamCooldown(class schemas.FailureClass, retryAfterMs int64, consecutive int) (time.Duration, bool) {
	hint := time.Duration(retryAfterMs) * time.Millisecond
	switch class {
	case schemas.FailureClassRateLimit:
		if hint > 0 {
			return hint, true
		}
		d := upstreamRateLimitCooldown * time.Duration(max(consecutive, 1))
		return min(d, upstreamRateLimitCooldownMax), true
	case schemas.FailureClassQuota, schemas.FailureClassCredential, schemas.FailureClassModelAccess,
		schemas.FailureClassRegionBlocked, schemas.FailureClassModelGone:
		return max(hint, upstreamRefusalCooldown), true
	}
	return 0, false
}

// recordsUpstreamFailure reports whether a final failure of class says anything about the
// upstream. Caller faults, cancellations and failures Bifrost cannot classify are the
// request's or the gateway's, not the provider's, and leave the pair as it was.
func recordsUpstreamFailure(class schemas.FailureClass) bool {
	switch class {
	case schemas.FailureClassRateLimit, schemas.FailureClassQuota, schemas.FailureClassCredential,
		schemas.FailureClassModelAccess, schemas.FailureClassRegionBlocked, schemas.FailureClassModelGone,
		schemas.FailureClassTransient, schemas.FailureClassTimeout:
		return true
	}
	return false
}

// upstreamFinalFailure classifies the final error of one provider attempt chain and returns its
// own Retry-After hint. When core ends the chain with its synthetic 502
// upstream_credentials_exhausted (every key in the pool was refused), that error carries no
// upstream class or hint of its own, so the class of the last upstream answer in the attempt
// trail stands for it. trail is the chain's attempt trail: core resets it on a keyed chain's first
// attempt and returns that error only after attempts on it; a chain without keys neither resets
// nor writes it, and its caller passes none.
func upstreamFinalFailure(trail []schemas.KeyAttemptRecord, err *schemas.BifrostError) (schemas.FailureClass, *int, int64) {
	class := ClassifyFailure(err)
	statusCode := err.StatusCode
	retryAfter := err.ExtraFields.RetryAfter
	if err.ExtraFields.ErrorType == schemas.ErrorTypeProviderCredentialsExhausted {
		for i := len(trail) - 1; i >= 0; i-- {
			if recordsUpstreamFailure(trail[i].FailureClass) {
				return trail[i].FailureClass, trail[i].StatusCode, 0
			}
		}
	}
	return class, statusCode, retryAfter
}

// keyAnsweredLater reports whether the key of trail[j] has a later answered record in the trail.
// A record without a key ID names no key to compare. The trail is bounded by the retry budget,
// so a scan costs less than an index.
func keyAnsweredLater(trail []schemas.KeyAttemptRecord, j int) bool {
	if trail[j].KeyID == "" {
		return false
	}
	for k := j + 1; k < len(trail); k++ {
		if trail[k].KeyID == trail[j].KeyID && trail[k].FailureClass != "" {
			return true
		}
	}
	return false
}

// trailHintLeft is the Retry-After the answer in rec still asks for at now, or 0 when it carried
// none. The hint counts from when the answer arrived, so a cooldown starting at now ends no later
// than that answer plus its hint; a hint whose wait has already passed leaves 1 ms, so it still
// stands for the provider's wait rather than the hintless cooldown.
func trailHintLeft(rec schemas.KeyAttemptRecord, now time.Time) int64 {
	if rec.RetryAfter <= 0 {
		return 0
	}
	left := rec.RetryAfter
	if !rec.AnsweredAt.IsZero() {
		// Elapsed time rounds up to the millisecond, so the cooldown never outlasts the hint.
		elapsed := (now.Sub(rec.AnsweredAt) + time.Millisecond - 1) / time.Millisecond
		left = max(left-int64(elapsed), 1)
	}
	return left
}

// upstreamPoolCooldown is how long a pool whose every key was refused stays unavailable after a
// chain that ended on a failure of class carrying retryAfterMs: until its soonest key is free
// again. Each key's latest per-key refusal in the trail gives that key's own cooldown, by its own
// class and its own hint (see trailHintLeft), or the class's hintless cooldown when that answer
// carried none. Only each key's latest answer counts: a key retried after a short hint that then
// asked for longer is free only once the longer wait ends. So a key rate limited for 15 seconds
// frees the pool then even when the last key's credential was rejected, and a hintless rate limit
// frees it after the default cooldown even when another key asked for longer. A failure that is
// no per-key refusal, or a trail that holds none, cools down by the final failure alone.
func upstreamPoolCooldown(trail []schemas.KeyAttemptRecord, class schemas.FailureClass, retryAfterMs int64, consecutive int, now time.Time) (time.Duration, bool) {
	if !class.IsPerKey() {
		return upstreamCooldown(class, retryAfterMs, consecutive)
	}
	soonest, found := time.Duration(0), false
	for j := range trail {
		keyClass := trail[j].FailureClass
		if !keyClass.IsPerKey() || keyAnsweredLater(trail, j) {
			continue
		}
		hint := trailHintLeft(trail[j], now)
		// The final failure's own hint belongs to the trail's last answer only.
		if hint == 0 && j == len(trail)-1 && keyClass == class {
			hint = retryAfterMs
		}
		if d, ok := upstreamCooldown(keyClass, hint, consecutive); ok && (!found || d < soonest) {
			soonest, found = d, true
		}
	}
	if !found {
		return upstreamCooldown(class, retryAfterMs, consecutive)
	}
	return soonest, true
}

// recordSuccess marks a pair as serving. Pairs never seen failing are not tracked, so the
// success path takes only a read lock. Chains take now before locking the pair, so a success can
// arrive after a newer success or failure; such a success changes nothing, since moving
// lastSuccessAt back would let a failure between the two count as current again, and clearing
// the pair would drop a newer failure's cooldown.
func (t *upstreamHealthTracker) recordSuccess(provider schemas.ModelProvider, model string, now time.Time) {
	t.recordSuccessIn(provider, model, nil, now)
}

// recordSuccessIn is recordSuccess for an outcome that counts only while provider is still in
// generation gen; a nil gen always counts.
func (t *upstreamHealthTracker) recordSuccessIn(provider schemas.ModelProvider, model string, gen *uint64, now time.Time) {
	if model == "" {
		return
	}
	t.mu.RLock()
	if !t.inGenerationLocked(provider, gen) {
		t.mu.RUnlock()
		return
	}
	st := t.entries[upstreamHealthKey{provider, model}]
	if st != nil {
		st.mu.Lock()
	}
	t.mu.RUnlock()
	if st == nil {
		return
	}
	if now.Before(st.lastSuccessAt) || now.Before(st.lastFailureAt) {
		st.mu.Unlock()
		return
	}
	st.lastSuccessAt = now
	st.consecutiveFailures = 0
	if now.Before(st.cooldownUntil) {
		// The pair can be evicted now, so a full tracker must scan again.
		t.nextPruneAt.Store(0)
	}
	st.cooldownUntil = time.Time{}
	st.mu.Unlock()
}

// recordFailure records the final failure of one provider attempt chain; effect says what it does
// to the pair's cooldown. A stream that failed after reaching the client ends it: that counts as
// a failure, but no other key could have taken over and the upstream did serve the pair.
func (t *upstreamHealthTracker) recordFailure(provider schemas.ModelProvider, model string, class schemas.FailureClass, statusCode *int, retryAfterMs int64, effect upstreamCooldownEffect, now time.Time) {
	t.recordFailureWith(provider, model, nil, class, statusCode, effect, now, nil, func(consecutive int) (time.Duration, bool) {
		return upstreamCooldown(class, retryAfterMs, consecutive)
	})
}

// recordFailureWith is recordFailure with the cooldown a cooldownStart sets given by cooldown,
// from the pair's consecutive failures including this one. A non-nil gen records the failure
// only while provider is still in that generation. served lists the models key aliases in the
// request's pool resolved model to (nil when none did): the pair is still model, but a refusal may
// start tracking it when the catalog knows one of them.
func (t *upstreamHealthTracker) recordFailureWith(provider schemas.ModelProvider, model string, served []string, class schemas.FailureClass, statusCode *int, effect upstreamCooldownEffect, now time.Time, gen *uint64, cooldown func(consecutive int) (time.Duration, bool)) {
	if model == "" || !recordsUpstreamFailure(class) {
		return
	}
	key := upstreamHealthKey{provider, model}
	// t.mu stays held until the pair is locked: makeRoomLocked takes t.mu for writing, so it
	// cannot drop the pair between the lookup and this update.
	t.mu.RLock()
	if !t.inGenerationLocked(provider, gen) {
		t.mu.RUnlock()
		return
	}
	st := t.entries[key]
	if st != nil {
		st.mu.Lock()
		t.mu.RUnlock()
	} else {
		t.mu.RUnlock()
		if !t.admitsNewPair(provider, model, served, class) {
			return
		}
		t.mu.Lock()
		if t.entries == nil {
			t.entries = make(map[upstreamHealthKey]*upstreamHealthState)
		}
		if !t.inGenerationLocked(provider, gen) {
			t.mu.Unlock()
			return
		}
		if st = t.entries[key]; st == nil {
			if len(t.entries) >= upstreamHealthMaxEntries && now.UnixNano() >= t.nextPruneAt.Load() {
				t.makeRoomLocked(now)
			}
			if len(t.entries) >= upstreamHealthMaxEntries {
				t.mu.Unlock()
				return
			}
			st = &upstreamHealthState{}
			t.entries[key] = st
		}
		st.mu.Lock()
		t.mu.Unlock()
	}
	defer st.mu.Unlock()
	// Chains take now before locking the pair, so two finishing together can arrive out of order.
	// An older answer still counts as a failure in the window, but a newer failure already set the
	// pair's state and cooldown, and a newer success already cleared it, so the older one must not
	// replace them. A failure older than the last success also does not extend the streak that
	// success ended.
	if !now.Before(st.lastSuccessAt) {
		st.consecutiveFailures++
	}
	stale := now.Before(st.lastFailureAt) || now.Before(st.lastSuccessAt)
	if !stale {
		st.failureClass = class
		if statusCode != nil {
			code := *statusCode
			st.statusCode = &code
		} else {
			st.statusCode = nil
		}
		st.lastFailureAt = now
	}
	step := upstreamFailureStep(now)
	bucket := &st.recent[step%upstreamFailureBuckets]
	if bucket.step != step {
		*bucket = upstreamFailureBucket{step: step}
	}
	bucket.failures++
	if class == schemas.FailureClassRateLimit || class == schemas.FailureClassQuota {
		bucket.rateLimits++
	}
	if stale {
		return
	}
	previous := st.cooldownUntil
	switch effect {
	case cooldownEnd:
		st.cooldownUntil = time.Time{}
	case cooldownStart:
		if d, ok := cooldown(st.consecutiveFailures); ok {
			st.cooldownUntil = now.Add(d)
		}
	}
	if now.Before(previous) && st.cooldownUntil.Before(previous) {
		// A running cooldown ended or got shorter, so a full tracker may free an entry sooner.
		t.nextPruneAt.Store(0)
	}
}

// admitsNewPair reports whether a failure may start tracking a pair not tracked yet. The model is
// the name the client sent, so a refusal that says the model does not exist or is not served
// (model access, retired model) would let any caller fill the tracker with names it made up. Such
// a refusal starts tracking only a model the model catalog knows for the provider itself (a custom
// provider's own override included) or for its base provider (a custom my-openai is also looked up
// as openai); one already tracked is updated whatever its class. A name that a key alias in the
// request's pool resolved (served, the alias targets) is admitted when the catalog knows one of
// them: the alias itself has no catalog row, and only the key's owner defines it.
func (t *upstreamHealthTracker) admitsNewPair(provider schemas.ModelProvider, model string, served []string, class schemas.FailureClass) bool {
	if class != schemas.FailureClassModelAccess && class != schemas.FailureClassModelGone {
		return true
	}
	if t.catalogKnows(provider, model) {
		return true
	}
	for _, target := range served {
		if target != model && t.catalogKnows(provider, target) {
			return true
		}
	}
	return false
}

// catalogKnows reports whether the model catalog has model for provider or its base provider.
func (t *upstreamHealthTracker) catalogKnows(provider schemas.ModelProvider, model string) bool {
	if schemas.CapabilitiesFor(provider, model) != nil {
		return true
	}
	if t.baseProvider == nil {
		return false
	}
	base := t.baseProvider(provider)
	return base != provider && schemas.CapabilitiesFor(base, model) != nil
}

// upstreamFailureStep is the failure counter step now falls in.
func upstreamFailureStep(now time.Time) int64 {
	return now.UnixNano() / int64(upstreamFailureBucketWidth)
}

// makeRoomLocked frees an entry for a new pair in a full tracker. It drops every pair whose
// cooldown has passed and that saw no failure within the idle TTL; when none is idle it drops the
// pair not cooling down whose last failure is oldest. A pair cooling down is never dropped for a
// new one: it is what the tracker reports, and a pair that stops cooling down becomes eligible.
// When every pair is cooling down, nextPruneAt is set to the soonest cooldown end, and a new pair
// arriving earlier is dropped without scanning again. Callers hold t.mu for writing.
func (t *upstreamHealthTracker) makeRoomLocked(now time.Time) {
	var (
		oldestKey    upstreamHealthKey
		oldestAt     time.Time
		found, freed bool
		nextFree     time.Time
	)
	for key, st := range t.entries {
		st.mu.Lock()
		cooling := now.Before(st.cooldownUntil)
		cooldownUntil, lastFailureAt := st.cooldownUntil, st.lastFailureAt
		st.mu.Unlock()
		switch {
		case cooling:
			if nextFree.IsZero() || cooldownUntil.Before(nextFree) {
				nextFree = cooldownUntil
			}
		case now.Sub(lastFailureAt) > upstreamHealthIdleTTL:
			delete(t.entries, key)
			freed = true
		case !found || lastFailureAt.Before(oldestAt):
			oldestKey, oldestAt, found = key, lastFailureAt, true
		}
	}
	if !freed && found {
		delete(t.entries, oldestKey)
		freed = true
	}
	t.nextPruneAt.Store(0)
	if !freed && !nextFree.IsZero() {
		t.nextPruneAt.Store(nextFree.UnixNano())
	}
}

// removeProvider drops every tracked pair of provider and starts its next generation, so a
// provider that is removed (and maybe added again under the same name) reports no state from
// before, and a stream it started earlier cannot record for it again. The pairs it drops free
// room, so a full tracker that had put off its next scan admits a new pair right away.
func (t *upstreamHealthTracker) removeProvider(provider schemas.ModelProvider) {
	t.mu.Lock()
	defer t.mu.Unlock()
	removed := false
	for key := range t.entries {
		if key.provider == provider {
			delete(t.entries, key)
			removed = true
		}
	}
	if removed {
		t.nextPruneAt.Store(0)
	}
	if t.generations == nil {
		t.generations = make(map[schemas.ModelProvider]uint64)
	}
	t.generations[provider]++
}

// generation returns provider's current generation, which removeProvider advances.
func (t *upstreamHealthTracker) generation(provider schemas.ModelProvider) uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.generations[provider]
}

// inGenerationLocked reports whether provider is still in generation gen; a nil gen always is.
// Callers hold t.mu.
func (t *upstreamHealthTracker) inGenerationLocked(provider schemas.ModelProvider, gen *uint64) bool {
	return gen == nil || t.generations[provider] == *gen
}

// snapshot returns every tracked pair whose provider include accepts (every pair for a nil
// include), sorted by provider then model. EffectiveRemainingFraction
// reflects only the upstream state (0 or 1); callers fold their own static limits into it. Each
// pair is read at now, or at its latest recorded outcome when one was recorded after now (a
// chain that finished while the caller was about to read), so its counts, remaining cooldown and
// last outcome come from one observation.
func (t *upstreamHealthTracker) snapshot(now time.Time, include func(schemas.ModelProvider) bool) []schemas.UpstreamHealth {
	type tracked struct {
		key upstreamHealthKey
		st  *upstreamHealthState
	}
	// The tracker lock covers only picking the pairs: each is read under its own lock afterwards,
	// so a reader does not hold up new pairs while it builds the entries. A pair dropped meanwhile
	// is still reported as it was when picked.
	t.mu.RLock()
	picked := make([]tracked, 0, len(t.entries))
	for key, st := range t.entries {
		if include == nil || include(key.provider) {
			picked = append(picked, tracked{key, st})
		}
	}
	t.mu.RUnlock()
	out := make([]schemas.UpstreamHealth, 0, len(picked))
	for _, p := range picked {
		key, st := p.key, p.st
		st.mu.Lock()
		obs := now
		if st.lastFailureAt.After(obs) {
			obs = st.lastFailureAt
		}
		if st.lastSuccessAt.After(obs) {
			obs = st.lastSuccessAt
		}
		nowStep := upstreamFailureStep(obs)
		h := schemas.UpstreamHealth{
			Provider:            key.provider,
			Model:               key.model,
			Status:              schemas.UpstreamHealthAvailable,
			Available:           true,
			FailureClass:        st.failureClass,
			ConsecutiveFailures: st.consecutiveFailures,
		}
		if st.statusCode != nil {
			code := *st.statusCode
			h.StatusCode = &code
		}
		if !st.lastFailureAt.IsZero() {
			at := st.lastFailureAt
			h.LastFailureAt = &at
		}
		if !st.lastSuccessAt.IsZero() {
			at := st.lastSuccessAt
			h.LastSuccessAt = &at
		}
		for i := range st.recent {
			if bucket := &st.recent[i]; bucket.step <= nowStep && nowStep-bucket.step < upstreamFailureBuckets {
				h.RecentFailures += int(bucket.failures)
				h.RecentRateLimits += int(bucket.rateLimits)
			}
		}
		switch {
		case obs.Before(st.cooldownUntil):
			until := st.cooldownUntil
			h.Status = schemas.UpstreamHealthCoolingDown
			h.Available = false
			h.CooldownUntil = &until
			h.RetryAfterMs = until.Sub(obs).Milliseconds()
		case st.consecutiveFailures > 0 && obs.Sub(st.lastFailureAt) <= schemas.UpstreamHealthWindow:
			h.Status = schemas.UpstreamHealthDegraded
		}
		if h.Available {
			h.EffectiveRemainingFraction = 1
		}
		st.mu.Unlock()
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// UpstreamHealthSnapshot reports what this Bifrost instance has recently observed from each
// upstream provider/model pair it dispatched to: which pairs are cooling down after their
// whole key pool was refused, until when, and recent failure counts. Pairs that have only
// ever succeeded are omitted, and so are pairs of a provider include rejects (a nil include
// keeps every provider). An absent pair has no reported observation: it has only succeeded, or
// its failure was not tracked (a model the catalog does not know, a full tracker) or was evicted.
func (bifrost *Bifrost) UpstreamHealthSnapshot(now time.Time, include func(schemas.ModelProvider) bool) []schemas.UpstreamHealth {
	return bifrost.upstreamHealth.snapshot(now, include)
}

// upstreamPoolShared reports whether a provider attempt chain runs on the provider's shared key
// pool, the keys any request for the pair can be served from. It does not when the request
// brings its own credential (a direct key, or its own token with key selection skipped), is
// pinned to one key by ID or name (by the caller, a routing rule or a fallback), is limited
// by governance to some of the keys, is a batch or file request, whose pool holds only the
// keys enabled for the batch APIs, or is a Vertex request whose path names a location, whose
// pool prefers that location's keys (see narrowVertexInteractionsKeys). Every reader sees the
// same tracker, so only a chain on the shared pool is recorded: a request-scoped pool being
// refused says nothing about the keys other requests are served from. A keyless provider
// (keyed false) has no pool to narrow, so a key pin or a governance key restriction (a virtual
// key reaching it with no key ids) leaves its chain the one every request runs.
func upstreamPoolShared(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, requestType schemas.RequestType, keyed bool) bool {
	if isBatchRequestType(requestType) || isFileRequestType(requestType) {
		return false
	}
	if ctx == nil {
		return true
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
		return false
	}
	if location, _ := ctx.Value(schemas.BifrostContextKeyInteractionsLocation).(string); baseProvider == schemas.Vertex && location != "" {
		return false
	}
	if skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); skip && isKeySkippingAllowed(baseProvider, requestType) {
		return false
	}
	if !keyed {
		return true
	}
	if id, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); strings.TrimSpace(id) != "" {
		return false
	}
	if name, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); strings.TrimSpace(name) != "" {
		return false
	}
	_, restricted := ctx.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys).([]string)
	return !restricted
}

// recordUpstreamOutcome records the outcome of one provider attempt chain over a pool of
// poolSize keys. aliasTargets lists the models key aliases resolved model to during the chain.
func (bifrost *Bifrost) recordUpstreamOutcome(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, err *schemas.BifrostError, poolSize int, aliasTargets []string) {
	now := time.Now()
	if err == nil {
		bifrost.upstreamHealth.recordSuccess(provider, model, now)
		return
	}
	// A chain without keys (a keyless provider) neither resets nor writes the attempt trail, so
	// whatever the context's trail holds belongs to an earlier chain that ran on the same context;
	// only the chain's own answer speaks for it.
	var trail []schemas.KeyAttemptRecord
	if ctx != nil && poolSize > 0 {
		trail, _ = ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	}
	class, statusCode, retryAfter := upstreamFinalFailure(trail, err)
	if !upstreamPoolRefused(ctx, poolSize) {
		bifrost.upstreamHealth.recordFailureWith(provider, model, aliasTargets, class, statusCode, cooldownKeep, now, nil, func(consecutive int) (time.Duration, bool) {
			return upstreamCooldown(class, retryAfter, consecutive)
		})
		return
	}
	bifrost.upstreamHealth.recordFailureWith(provider, model, aliasTargets, class, statusCode, cooldownStart, now, nil, func(consecutive int) (time.Duration, bool) {
		return upstreamPoolCooldown(trail, class, retryAfter, consecutive, now)
	})
}

// appendAliasTarget adds target to the alias targets a chain resolved, once each; a chain tries
// few keys, so a scan costs less than a set.
func appendAliasTarget(targets []string, target string) []string {
	if slices.Contains(targets, target) {
		return targets
	}
	return append(targets, target)
}

// upstreamPoolRefused reports whether a refusal came back from every key of a poolSize-key pool
// during this chain. The retry budget can end a chain before every key was tried (MaxRetries 0
// stops after the first rate limit), and a key never tried may still serve the pair, so only a
// refusal from each key puts the pair in cooldown. A pool of at most one key is refused by its
// final failure.
func upstreamPoolRefused(ctx *schemas.BifrostContext, poolSize int) bool {
	if poolSize <= 1 {
		return true
	}
	if ctx == nil {
		return false
	}
	trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	refused := 0
	for i := range trail {
		if trail[i].KeyID == "" || !trail[i].FailureClass.IsPerKey() {
			continue
		}
		// The trail is bounded by the retry budget, so counting distinct keys by scanning back
		// costs less than a set.
		seen := false
		for j := range i {
			if trail[j].KeyID == trail[i].KeyID && trail[j].FailureClass.IsPerKey() {
				seen = true
				break
			}
		}
		if !seen {
			refused++
		}
	}
	return refused >= poolSize
}

// recordUpstreamStreamEnd records how a stream that reached the client ended. A failure counts
// toward the pair's failures but starts no cooldown: once the client had the stream no other
// key could take over, and the upstream had served the pair. served is the model the stream's
// key sent upstream (model itself when no alias applied), so a refusal through a key alias is
// admitted like the chain's. gen is the provider's generation when the stream started: a stream
// that ends after its provider was removed records nothing.
func (bifrost *Bifrost) recordUpstreamStreamEnd(provider schemas.ModelProvider, model, served string, gen uint64, err *schemas.BifrostError) {
	now := time.Now()
	if err == nil {
		bifrost.upstreamHealth.recordSuccessIn(provider, model, &gen, now)
		return
	}
	bifrost.upstreamHealth.recordFailureWith(provider, model, []string{served}, ClassifyFailure(err), err.StatusCode, cooldownEnd, now, &gen, func(consecutive int) (time.Duration, bool) {
		return upstreamCooldown(ClassifyFailure(err), 0, consecutive)
	})
}

// passthroughUpstreamFailure is the failure a passthrough answer relays, nil for a success. A
// passthrough request returns the upstream's answer whatever its status, with no error, so a
// non-2xx answer is turned into the error a typed route would have returned for it: the status,
// the error object when the body has one (OpenAI's type and code, or Google's status when it
// names no type, as the Gemini converter reads it), and the Retry-After hint.
func passthroughUpstreamFailure(resp *schemas.BifrostPassthroughResponse) *schemas.BifrostError {
	if resp == nil || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	status := resp.StatusCode
	failure := &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{}}
	var body struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(resp.Body, &body) == nil && body.Error != nil {
		failure.Error.Message = body.Error.Message
		if body.Error.Type != "" {
			failure.Error.Type = schemas.Ptr(body.Error.Type)
		} else if body.Error.Status != "" {
			failure.Error.Type = schemas.Ptr(body.Error.Status)
		}
		if code, ok := body.Error.Code.(string); ok && code != "" {
			failure.Error.Code = schemas.Ptr(code)
		}
	}
	providerUtils.ApplyRetryAfterHeaders(failure, resp.Headers)
	return failure
}

// relayedFailureBodyMax bounds how much of a passthrough stream's non-2xx body is kept to read
// its error object; an error answer fits in far less.
const relayedFailureBodyMax = 64 << 10

// appendRelayedFailureBody keeps the start of a non-2xx passthrough stream's body, up to
// relayedFailureBodyMax, and nothing for a 2xx stream.
func appendRelayedFailureBody(kept []byte, resp *schemas.BifrostPassthroughResponse) []byte {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return kept
	}
	if room := relayedFailureBodyMax - len(kept); room > 0 {
		kept = append(kept, resp.Body[:min(len(resp.Body), room)]...)
	}
	return kept
}

// passthroughStreamFailure is the failure a passthrough stream relays, read from its final chunk
// (status and headers, no body) and the body its earlier chunks carried.
func passthroughStreamFailure(final *schemas.BifrostPassthroughResponse, body []byte) *schemas.BifrostError {
	if final == nil || (final.StatusCode >= 200 && final.StatusCode < 300) {
		return nil
	}
	withBody := *final
	withBody.Body = body
	return passthroughUpstreamFailure(&withBody)
}
