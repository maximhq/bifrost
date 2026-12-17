package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
)

func upstreamError(status int, errType string, retryAfterMs int64) *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode:  schemas.Ptr(status),
		Error:       &schemas.ErrorField{Type: schemas.Ptr(errType), Message: "refused"},
		ExtraFields: schemas.BifrostErrorExtraFields{RetryAfter: retryAfterMs},
	}
}

func findUpstreamHealth(t *testing.T, snap []schemas.UpstreamHealth, provider schemas.ModelProvider, model string) schemas.UpstreamHealth {
	t.Helper()
	for _, h := range snap {
		if h.Provider == provider && h.Model == model {
			return h
		}
	}
	t.Fatalf("no upstream health entry for %s/%s in %+v", provider, model, snap)
	return schemas.UpstreamHealth{}
}

func TestUpstreamHealthRateLimitCoolsDownUntilRetryAfter(t *testing.T) {
	b := &Bifrost{}
	b.recordUpstreamOutcome(nil, schemas.Anthropic, "claude-x", upstreamError(429, "rate_limit_error", 20_000), 0, nil)

	now := time.Now()
	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(now, nil), schemas.Anthropic, "claude-x")
	if h.Available || h.Status != schemas.UpstreamHealthCoolingDown {
		t.Fatalf("expected cooling_down, got %+v", h)
	}
	if h.FailureClass != schemas.FailureClassRateLimit || h.EffectiveRemainingFraction != 0 {
		t.Fatalf("unexpected class/fraction: %+v", h)
	}
	if h.RetryAfterMs <= 0 || h.RetryAfterMs > 20_000 || h.RecentRateLimits != 1 || h.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected cooldown accounting: %+v", h)
	}

	later := findUpstreamHealth(t, b.UpstreamHealthSnapshot(now.Add(25*time.Second), nil), schemas.Anthropic, "claude-x")
	if !later.Available || later.Status != schemas.UpstreamHealthDegraded || later.EffectiveRemainingFraction != 1 {
		t.Fatalf("expected degraded but available after the hint, got %+v", later)
	}
}

func TestUpstreamHealthSuccessClearsCooldown(t *testing.T) {
	b := &Bifrost{}
	b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", upstreamError(429, "insufficient_quota", 0), 0, nil)
	b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", nil, 0, nil)

	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-x")
	if !h.Available || h.Status != schemas.UpstreamHealthAvailable || h.ConsecutiveFailures != 0 || h.LastSuccessAt == nil {
		t.Fatalf("expected available after success, got %+v", h)
	}
}

func TestUpstreamHealthIgnoresCallerFaultsAndUntrackedSuccesses(t *testing.T) {
	b := &Bifrost{}
	b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", upstreamError(400, "invalid_request_error", 0), 0, nil)
	b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-y", nil, 0, nil)
	if snap := b.UpstreamHealthSnapshot(time.Now(), nil); len(snap) != 0 {
		t.Fatalf("expected no tracked pairs, got %+v", snap)
	}
}

func TestUpstreamHealthCredentialsExhaustedUsesAttemptTrail(t *testing.T) {
	b := &Bifrost{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
		{Attempt: 0, KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 40_000},
		{Attempt: 1, KeyID: "key-b", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 15_000},
	})
	exhausted := &schemas.BifrostError{
		StatusCode:  schemas.Ptr(502),
		Type:        schemas.Ptr("upstream_credentials_exhausted"),
		Error:       &schemas.ErrorField{Type: schemas.Ptr("upstream_credentials_exhausted"), Message: "all keys dead"},
		ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypeProviderCredentialsExhausted},
	}
	b.recordUpstreamOutcome(ctx, schemas.Gemini, "gemini-x", exhausted, 2, nil)

	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(time.Now(), nil), schemas.Gemini, "gemini-x")
	if h.Available || h.FailureClass != schemas.FailureClassRateLimit || h.StatusCode == nil || *h.StatusCode != 429 {
		t.Fatalf("expected the trail's rate limit to stand for the exhausted pool, got %+v", h)
	}
	if h.RetryAfterMs > 15_000 {
		t.Fatalf("expected the soonest key's hint, got %d ms", h.RetryAfterMs)
	}
}

// A trail hint counts from the answer that carried it, not from when the chain ended: time spent
// on later keys comes off it, so the pair cools down no later than that answer plus its hint.
func TestUpstreamHealthTrailHintCountsFromAnswer(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	trail := []schemas.KeyAttemptRecord{
		{Attempt: 0, FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 20_000, AnsweredAt: t0},
		{Attempt: 1, FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 30_000, AnsweredAt: t0.Add(15 * time.Second)},
	}
	exhausted := &schemas.BifrostError{
		StatusCode:  schemas.Ptr(502),
		Error:       &schemas.ErrorField{Message: "all keys dead"},
		ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypeProviderCredentialsExhausted},
	}
	end := t0.Add(18 * time.Second)
	class, status, hint := upstreamFinalFailure(trail, exhausted)
	if class != schemas.FailureClassRateLimit || status == nil || *status != 429 || hint != 0 {
		t.Fatalf("expected the trail's rate limit and no hint of the synthetic error's own, got %s %v %d", class, status, hint)
	}
	d, ok := upstreamPoolCooldown(trail, class, hint, 1, end)
	if !ok || d != 2*time.Second {
		t.Fatalf("expected the first key's hint less the 18s since its answer (2s), got %s", d)
	}

	var tracker upstreamHealthTracker
	tracker.recordFailure(schemas.Gemini, "gemini-x", class, status, d.Milliseconds(), cooldownStart, end)
	if h := findUpstreamHealth(t, tracker.snapshot(t0.Add(20*time.Second-time.Millisecond), nil), schemas.Gemini, "gemini-x"); h.Available {
		t.Fatalf("expected cooling down before the first answer plus its hint, got %+v", h)
	}
	if h := findUpstreamHealth(t, tracker.snapshot(t0.Add(20*time.Second), nil), schemas.Gemini, "gemini-x"); !h.Available {
		t.Fatalf("expected available at the first answer plus its hint, got %+v", h)
	}

	// A hint whose wait has fully passed still stands for the provider's wait, not the hintless
	// escalating cooldown.
	if d, _ := upstreamPoolCooldown(trail, class, hint, 1, t0.Add(time.Minute)); d != time.Millisecond {
		t.Fatalf("expected an elapsed hint to leave 1 ms, got %s", d)
	}
}

// A pool is free again when its soonest key is, whatever the last key answered: a key rate limited
// for 15s frees the pair after 15s even when the chain ended on another key's rejected credential,
// which alone would hold the pair for the ten-minute refusal cooldown.
func TestUpstreamHealthMixedRefusalsCoolDownUntilSoonestKey(t *testing.T) {
	b := &Bifrost{}
	now := time.Now()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
		{Attempt: 0, KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 15_000, AnsweredAt: now},
		{Attempt: 1, KeyID: "key-b", FailureClass: schemas.FailureClassCredential, StatusCode: schemas.Ptr(401), AnsweredAt: now},
	})
	b.recordUpstreamOutcome(ctx, schemas.OpenAI, "gpt-x", upstreamError(401, "invalid_api_key", 0), 2, nil)

	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-x")
	if h.Available || h.FailureClass != schemas.FailureClassCredential || h.StatusCode == nil || *h.StatusCode != 401 {
		t.Fatalf("expected the refused pool to cool down and report the last key's credential failure, got %+v", h)
	}
	if h.CooldownUntil == nil || h.CooldownUntil.After(now.Add(15*time.Second)) {
		t.Fatalf("expected the cooldown to end by the rate-limited key's 15s hint, got %+v", h)
	}

	// With every key's credential rejected, no key frees the pool before the refusal cooldown.
	other := &Bifrost{}
	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
		{Attempt: 0, KeyID: "key-a", FailureClass: schemas.FailureClassCredential, StatusCode: schemas.Ptr(401), AnsweredAt: now},
		{Attempt: 1, KeyID: "key-b", FailureClass: schemas.FailureClassCredential, StatusCode: schemas.Ptr(401), AnsweredAt: now},
	})
	other.recordUpstreamOutcome(ctx, schemas.OpenAI, "gpt-x", upstreamError(401, "invalid_api_key", 0), 2, nil)
	h = findUpstreamHealth(t, other.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-x")
	if h.CooldownUntil == nil || h.CooldownUntil.Before(now.Add(upstreamRefusalCooldown)) {
		t.Fatalf("expected the refusal cooldown when every key's credential was rejected, got %+v", h)
	}
}

// A chain without keys (a keyless provider) neither resets nor writes the attempt trail, so a
// trail on its context was left by an earlier chain on another provider. The keyless pair cools
// down by its own answer's hint, never by that trail's.
func TestUpstreamHealthKeylessChainIgnoresEarlierTrail(t *testing.T) {
	b := &Bifrost{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
		{Attempt: 0, KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 60_000, AnsweredAt: time.Now()},
	})
	start := time.Now()
	b.recordUpstreamOutcome(ctx, schemas.ModelProvider("my-local"), "local-x", upstreamError(429, "rate_limit_error", 5_000), 0, nil)

	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(time.Now(), nil), schemas.ModelProvider("my-local"), "local-x")
	if h.Available || h.CooldownUntil == nil || h.CooldownUntil.After(time.Now().Add(5*time.Second)) || h.CooldownUntil.Before(start.Add(5*time.Second)) {
		t.Fatalf("expected the keyless pair to cool down by its own 5s hint, got %+v", h)
	}
}

// A failure on a tracked pair keeps the tracker locked until it holds the pair: makeRoomLocked takes
// the tracker's write lock, so it must not be able to drop the pair between the lookup and the
// update, or the update lands on a pair no snapshot reports.
func TestUpstreamHealthFailureHoldsTrackerUntilPairLocked(t *testing.T) {
	b := &Bifrost{}
	b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", upstreamError(503, "server_error", 0), 0, nil)
	st := b.upstreamHealth.entries[upstreamHealthKey{schemas.OpenAI, "gpt-x"}]
	if st == nil {
		t.Fatal("expected the first failure to track the pair")
	}

	st.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", upstreamError(503, "server_error", 0), 0, nil)
	}()
	// While the second failure waits for the pair, a writer must not get the tracker. Two misses in
	// a row rule out catching the lookup's own brief read lock.
	misses := 0
	for deadline := time.Now().Add(2 * time.Second); misses < 2 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b.upstreamHealth.mu.TryLock() {
			b.upstreamHealth.mu.Unlock()
			misses = 0
			continue
		}
		misses++
	}
	st.mu.Unlock()
	<-done
	if misses < 2 {
		t.Fatal("recordFailure released the tracker lock before locking the pair; pruning could drop the pair in between")
	}
	if h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-x"); h.ConsecutiveFailures != 2 {
		t.Fatalf("expected both failures on the tracked pair, got %+v", h)
	}
}

// Every failure inside the reporting window is counted, however many there are, and none
// outside it.
func TestUpstreamHealthCountsEveryFailureInWindow(t *testing.T) {
	b := &Bifrost{}
	const failures = 40
	for range failures {
		b.recordUpstreamOutcome(nil, schemas.Anthropic, "claude-x", upstreamError(429, "rate_limit_error", 0), 0, nil)
	}

	now := time.Now()
	h := findUpstreamHealth(t, b.UpstreamHealthSnapshot(now, nil), schemas.Anthropic, "claude-x")
	if h.RecentFailures != failures || h.RecentRateLimits != failures || h.ConsecutiveFailures != failures {
		t.Fatalf("expected all %d failures counted, got recent=%d rate_limits=%d consecutive=%d", failures, h.RecentFailures, h.RecentRateLimits, h.ConsecutiveFailures)
	}
	if later := findUpstreamHealth(t, b.UpstreamHealthSnapshot(now.Add(schemas.UpstreamHealthWindow-2*upstreamFailureBucketWidth), nil), schemas.Anthropic, "claude-x"); later.RecentFailures != failures {
		t.Fatalf("expected all %d failures still inside the window, got %d", failures, later.RecentFailures)
	}
	if past := findUpstreamHealth(t, b.UpstreamHealthSnapshot(now.Add(schemas.UpstreamHealthWindow+2*time.Second), nil), schemas.Anthropic, "claude-x"); past.RecentFailures != 0 || past.RecentRateLimits != 0 {
		t.Fatalf("expected no failures once the window has passed, got %+v", past)
	}
}

// The tracker runs once per provider attempt chain on the request path: a success on a pair never
// seen failing (the common case) takes a read lock and one map lookup, a success on a tracked pair
// also takes the pair's lock, and a failure updates the pair.
// A quota read on a full tracker for a key that reaches one provider of many: only that
// provider's pairs are read.
func BenchmarkUpstreamHealthSnapshotFiltered(b *testing.B) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	providers := []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini, schemas.Bedrock, schemas.Azure, schemas.Vertex, schemas.Mistral, schemas.Groq}
	var tracker upstreamHealthTracker
	for i := range upstreamHealthMaxEntries {
		tracker.recordFailure(providers[i%len(providers)], fmt.Sprintf("model-%d", i), schemas.FailureClassRateLimit, schemas.Ptr(429), 0, cooldownStart, now)
	}
	include := func(p schemas.ModelProvider) bool { return p == schemas.Anthropic }
	b.ReportAllocs()
	for b.Loop() {
		tracker.snapshot(now, include)
	}
}

func BenchmarkUpstreamHealthRecordOutcome(b *testing.B) {
	failure := upstreamError(429, "rate_limit_error", 0)
	b.Run("success_untracked", func(b *testing.B) {
		client := &Bifrost{}
		b.ReportAllocs()
		for b.Loop() {
			client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", nil, 2, nil)
		}
	})
	b.Run("success_tracked", func(b *testing.B) {
		client := &Bifrost{}
		client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", failure, 0, nil)
		b.ReportAllocs()
		for b.Loop() {
			client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", nil, 2, nil)
		}
	})
	b.Run("failure_tracked", func(b *testing.B) {
		client := &Bifrost{}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
			{KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit},
			{KeyID: "key-b", FailureClass: schemas.FailureClassRateLimit},
		})
		b.ReportAllocs()
		for b.Loop() {
			client.recordUpstreamOutcome(ctx, schemas.OpenAI, "gpt-x", failure, 2, nil)
		}
	})
	b.Run("parallel_success_tracked", func(b *testing.B) {
		client := &Bifrost{}
		client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", failure, 0, nil)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", nil, 2, nil)
			}
		})
	})
	b.Run("parallel_failure_tracked", func(b *testing.B) {
		client := &Bifrost{}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-x", failure, 0, nil)
			}
		})
	})
}

// newUpstreamHealthTestClient serves two OpenAI keys, key-a and key-b, from handler, with
// maxRetries retries per attempt chain.
func newUpstreamHealthTestClient(t *testing.T, maxRetries int, handler http.HandlerFunc) *Bifrost {
	t.Helper()
	return newStreamTestClient(t, newUpstreamHealthTestAccount(t, maxRetries, handler))
}

// newUpstreamHealthTestAccount is the account newUpstreamHealthTestClient serves.
func newUpstreamHealthTestAccount(t *testing.T, maxRetries int, handler http.HandlerFunc) *MockAccount {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 4, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = maxRetries
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffInitial = time.Millisecond
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffMax = time.Millisecond
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Name: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100},
		{ID: "key-b", Name: "key-b", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	return account
}

func rateLimitedHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	fmt.Fprint(w, `{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
}

func upstreamHealthChatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	}
}

// A chain on a request-scoped pool (a key the caller pinned or brought, or the keys governance
// limits the request to) says nothing about the keys other requests are served from, so its
// refusal must not cool the pair down for every reader. A chain on the shared pool still does.
func TestUpstreamHealthRecordsOnlySharedPoolChains(t *testing.T) {
	scoped := []struct {
		name  string
		auth  string // the credential the scoped chain must reach the upstream with
		scope func(ctx *schemas.BifrostContext)
		// governed lists the keys governance allows: the client then runs as the gateway does,
		// with an account that offers only those keys and a plugin that publishes them on every
		// attempt (core itself does not narrow the pool by the include-only list).
		governed []string
	}{
		{name: "key id", auth: "Bearer sk-a", scope: func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "key-a") }},
		{name: "key name", auth: "Bearer sk-a", scope: func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "key-a") }},
		{name: "direct key", auth: "Bearer sk-direct", scope: func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct", Value: *schemas.NewSecretVar("sk-direct")})
		}},
		{name: "governance key restriction", auth: "Bearer sk-a", governed: []string{"key-a"}},
	}
	for _, tc := range scoped {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var firstAuth atomic.Value
			handler := func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					firstAuth.Store(r.Header.Get("Authorization"))
				}
				rateLimitedHandler(w, r)
			}
			var client *Bifrost
			if tc.governed != nil {
				account := newUpstreamHealthTestAccount(t, 1, handler)
				var err error
				client, err = Init(context.Background(), schemas.BifrostConfig{
					Account:    &allowedKeysAccount{MockAccount: account},
					Logger:     NewDefaultLogger(schemas.LogLevelError),
					LLMPlugins: []schemas.LLMPlugin{&allowedKeysPlugin{allowed: map[schemas.ModelProvider][]string{schemas.OpenAI: tc.governed}}},
				})
				if err != nil {
					t.Fatalf("failed to initialize bifrost: %v", err)
				}
				t.Cleanup(client.Shutdown)
			} else {
				client = newUpstreamHealthTestClient(t, 1, handler)
			}
			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
			if tc.scope != nil {
				tc.scope(ctx)
			}
			_, err := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest())
			if err == nil {
				t.Fatal("expected the rate-limited upstream to fail the request")
			}
			// The chain must have been refused by the upstream, starting with the scoped credential,
			// not failed before dispatch: only then does an empty snapshot prove it went unrecorded.
			if calls.Load() == 0 || err.StatusCode == nil || *err.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("expected the upstream's 429 after reaching it, got %d calls and %+v", calls.Load(), err)
			}
			if got, _ := firstAuth.Load().(string); got != tc.auth {
				t.Fatalf("expected the first attempt to use %q, it used %q", tc.auth, got)
			}
			if snap := client.UpstreamHealthSnapshot(time.Now(), nil); len(snap) != 0 {
				t.Fatalf("a request-scoped pool's refusal must not be recorded for every reader, got %+v", snap)
			}
		})
	}

	t.Run("shared pool", func(t *testing.T) {
		client := newUpstreamHealthTestClient(t, 1, rateLimitedHandler)
		ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
		if _, err := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest()); err == nil {
			t.Fatal("expected the rate-limited upstream to fail the request")
		}
		h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
		if h.Available || h.Status != schemas.UpstreamHealthCoolingDown || h.FailureClass != schemas.FailureClassRateLimit {
			t.Fatalf("expected the shared pool's refusal to cool the pair down, got %+v", h)
		}
	})
}

// A keyless provider has no key pool, so a governance key restriction (a virtual key reaching it
// with key_ids []) narrows nothing: its chain is the one every request to the pair runs, and its
// refusal is recorded. A keyed provider under the same restriction stays unrecorded.
func TestUpstreamHealthKeylessProviderIgnoresGovernanceKeyRestriction(t *testing.T) {
	const keyless = schemas.ModelProvider("keyless-openai")
	server := httptest.NewServer(http.HandlerFunc(rateLimitedHandler))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(keyless, 1, 4, server.URL)
	account.configs[keyless].NetworkConfig.MaxRetries = 0
	account.SetCustomProviderConfig(keyless, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true})
	account.SetKeysForProvider(keyless, nil)
	client := newStreamTestClient(t, account, &allowedKeysPlugin{allowed: map[schemas.ModelProvider][]string{keyless: {}}})

	request := upstreamHealthChatRequest()
	request.Provider = keyless
	_, err := client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second)), request)
	if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected the keyless upstream's 429, got %+v", err)
	}
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), keyless, "gpt-4o-mini")
	if h.Available || h.Status != schemas.UpstreamHealthCoolingDown || h.FailureClass != schemas.FailureClassRateLimit {
		t.Fatalf("expected the keyless pair to cool down despite the empty key restriction, got %+v", h)
	}
}

// A pool whose every key was refused is free again when its soonest key is, whether the chain
// ended on the last key's own 429 or on the synthetic credentials-exhausted error: key A's 20s
// hint ends the cooldown even though the chain ended on key B's 30s one.
func TestUpstreamHealthRefusedPoolCoolsDownUntilSoonestKey(t *testing.T) {
	var calls atomic.Int32
	client := newUpstreamHealthTestClient(t, 1, func(w http.ResponseWriter, r *http.Request) {
		hint := "30"
		if calls.Add(1) == 1 {
			hint = "20"
		}
		w.Header().Set("Retry-After", hint)
		rateLimitedHandler(w, r)
	})
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	_, bifrostErr := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest())
	if bifrostErr == nil {
		t.Fatal("expected the rate-limited upstream to fail the request")
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("expected one attempt on each key, got %d upstream calls", n)
	}
	if bifrostErr.ExtraFields.ErrorType == schemas.ErrorTypeProviderCredentialsExhausted || bifrostErr.ExtraFields.RetryAfter != 30_000 {
		t.Fatalf("expected the chain to end on the second key's own 30s answer, got %+v", bifrostErr.ExtraFields)
	}
	trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	if len(trail) != 2 || trail[0].AnsweredAt.IsZero() {
		t.Fatalf("expected two answered trail records, got %+v", trail)
	}
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	if h.Available || h.CooldownUntil == nil {
		t.Fatalf("expected the refused pool to cool down, got %+v", h)
	}
	if soonest := trail[0].AnsweredAt.Add(20 * time.Second); h.CooldownUntil.After(soonest) {
		t.Fatalf("expected the cooldown to end by the first key's answer plus 20s (%s), got %s", soonest, h.CooldownUntil)
	}
	if !findUpstreamHealth(t, client.UpstreamHealthSnapshot(trail[0].AnsweredAt.Add(20*time.Second), nil), schemas.OpenAI, "gpt-4o-mini").Available {
		t.Fatal("expected the pair usable once the soonest key's hint has passed")
	}
}

// A newer walk where every key was refused replaces a running cooldown, even with an earlier
// deadline: it is the newest word on when the pool recovers.
func TestUpstreamHealthRefusedWalkReplacesRunningCooldown(t *testing.T) {
	var tracker upstreamHealthTracker
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 10_000, cooldownStart, t0.Add(5*time.Second))
	h := findUpstreamHealth(t, tracker.snapshot(t0.Add(6*time.Second), nil), schemas.OpenAI, "gpt-x")
	if h.CooldownUntil == nil || !h.CooldownUntil.Equal(t0.Add(15*time.Second)) {
		t.Fatalf("expected the newer walk's t0+15s to replace the t0+60s cooldown, got %+v", h)
	}
	if !findUpstreamHealth(t, tracker.snapshot(t0.Add(15*time.Second), nil), schemas.OpenAI, "gpt-x").Available {
		t.Fatal("expected the pair usable at the newer walk's deadline")
	}
}

// Chains take their time before locking the pair, so an older walk can be recorded after a newer
// one. It still counts as a failure, but it must not replace the newer walk's cooldown, class,
// status code or failure time.
// A failure older than the pair's last success still counts, but it must not bring back the
// cooldown that newer success cleared.
func TestUpstreamHealthFailureOlderThanSuccessKeepsPairAvailable(t *testing.T) {
	var tracker upstreamHealthTracker
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	tracker.recordSuccess(schemas.OpenAI, "gpt-x", t0.Add(2*time.Second))
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0.Add(time.Second))
	h := findUpstreamHealth(t, tracker.snapshot(t0.Add(3*time.Second), nil), schemas.OpenAI, "gpt-x")
	if !h.Available || h.CooldownUntil != nil {
		t.Fatalf("expected the newer success to keep the pair available, got %+v", h)
	}
	if h.Status != schemas.UpstreamHealthAvailable || h.ConsecutiveFailures != 0 || h.RecentFailures != 2 {
		t.Fatalf("expected the older failure counted in the window but not in the streak the success ended, got %+v", h)
	}
}

// A success that arrives after a newer failure, or after a newer success, must not move the pair's
// state back: the newer failure's cooldown stands, and lastSuccessAt never regresses, so a failure
// between the two successes stays older than the last success.
func TestUpstreamHealthOlderSuccessDoesNotRewindPair(t *testing.T) {
	var tracker upstreamHealthTracker
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0.Add(time.Second))
	tracker.recordSuccess(schemas.OpenAI, "gpt-x", t0)
	h := findUpstreamHealth(t, tracker.snapshot(t0.Add(2*time.Second), nil), schemas.OpenAI, "gpt-x")
	if h.Available || h.CooldownUntil == nil || !h.CooldownUntil.Equal(t0.Add(61*time.Second)) || h.ConsecutiveFailures != 1 || h.LastSuccessAt != nil {
		t.Fatalf("expected the newer failure's cooldown to survive an older success, got %+v", h)
	}

	var other upstreamHealthTracker
	other.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	other.recordSuccess(schemas.OpenAI, "gpt-x", t0.Add(3*time.Second))
	other.recordSuccess(schemas.OpenAI, "gpt-x", t0.Add(time.Second))
	other.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0.Add(2*time.Second))
	h = findUpstreamHealth(t, other.snapshot(t0.Add(4*time.Second), nil), schemas.OpenAI, "gpt-x")
	if !h.Available || h.CooldownUntil != nil || h.LastSuccessAt == nil || !h.LastSuccessAt.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("expected the newest success to keep the pair available, got %+v", h)
	}
}

func TestUpstreamHealthOlderWalkDoesNotReplaceNewerCooldown(t *testing.T) {
	var tracker upstreamHealthTracker
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0.Add(time.Second))
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassQuota, schemas.Ptr(403), 1_000, cooldownStart, t0)
	h := findUpstreamHealth(t, tracker.snapshot(t0.Add(2*time.Second), nil), schemas.OpenAI, "gpt-x")
	if h.CooldownUntil == nil || !h.CooldownUntil.Equal(t0.Add(61*time.Second)) {
		t.Fatalf("expected the newer walk's t0+61s cooldown to stand, got %+v", h)
	}
	if h.FailureClass != schemas.FailureClassRateLimit || h.StatusCode == nil || *h.StatusCode != 429 ||
		h.LastFailureAt == nil || !h.LastFailureAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("expected the newer walk's class, status and failure time to stand, got %+v", h)
	}
	if h.ConsecutiveFailures != 2 || h.RecentFailures != 2 {
		t.Fatalf("expected the older walk still counted as a failure, got %+v", h)
	}
}

// A key retried after a short hint that then asks for longer is free only once the longer wait
// ends: with one key and MaxRetries 1, a 429 asking for 1s followed by one asking for 60s cools
// the pair down for the 60s, not the 1s.
func TestUpstreamHealthRetriedKeyUsesItsLatestHint(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hint := "60"
		if calls.Add(1) == 1 {
			hint = "1"
		}
		w.Header().Set("Retry-After", hint)
		rateLimitedHandler(w, r)
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 4, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 1
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffInitial = time.Millisecond
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffMax = time.Millisecond
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Name: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	client := newStreamTestClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	if _, err := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest()); err == nil {
		t.Fatal("expected the rate-limited upstream to fail the request")
	}
	trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	if n := calls.Load(); n != 2 || len(trail) != 2 || trail[1].AnsweredAt.IsZero() {
		t.Fatalf("expected two answered attempts on the one key, got %d calls and trail %+v", n, trail)
	}
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	if h.CooldownUntil == nil || h.CooldownUntil.Before(trail[1].AnsweredAt.Add(59*time.Second)) {
		t.Fatalf("expected the cooldown to follow the key's latest 60s hint, got %+v", h)
	}
}

// A chain the retry budget ends before every key was refused proves nothing about the keys it
// never tried: with MaxRetries 0 a rate limit on the first key ends the chain, and the second key
// may still serve the pair, so the pair is degraded but stays available.
func TestUpstreamHealthPartialKeyWalkStartsNoCooldown(t *testing.T) {
	var calls atomic.Int32
	client := newUpstreamHealthTestClient(t, 0, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		rateLimitedHandler(w, r)
	})
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	if _, err := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest()); err == nil {
		t.Fatal("expected the rate-limited upstream to fail the request")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected MaxRetries 0 to stop after the first key, got %d upstream calls", n)
	}
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	if !h.Available || h.Status != schemas.UpstreamHealthDegraded || h.FailureClass != schemas.FailureClassRateLimit || h.ConsecutiveFailures != 1 {
		t.Fatalf("expected a pair with an untried key to stay available and degraded, got %+v", h)
	}
}

// A pool is refused once each distinct key returned a per-key refusal. A partial walk counts as a
// failure but leaves a running cooldown alone: the refusal that started it covered every key, and
// a chain that tried fewer says nothing newer about the rest.
func TestUpstreamPoolRefusedCountsDistinctRefusedKeys(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
		{KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit},
		{KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit},
		{KeyID: "key-b", FailureClass: schemas.FailureClassTransient},
	})
	if upstreamPoolRefused(ctx, 2) {
		t.Fatal("a pool with one refused key and one transient failure is not refused")
	}
	if !upstreamPoolRefused(ctx, 1) || !upstreamPoolRefused(nil, 0) {
		t.Fatal("a single-key pool is refused by its final failure")
	}

	var tracker upstreamHealthTracker
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 20_000, cooldownStart, t0)
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 0, cooldownKeep, t0.Add(time.Second))
	h := findUpstreamHealth(t, tracker.snapshot(t0.Add(2*time.Second), nil), schemas.OpenAI, "gpt-x")
	if h.Available || h.CooldownUntil == nil || !h.CooldownUntil.Equal(t0.Add(20*time.Second)) || h.ConsecutiveFailures != 2 {
		t.Fatalf("expected the partial walk to count but keep the running cooldown, got %+v", h)
	}
}

// A stream records how it ended, not only that it started: one that fails after reaching the
// client counts as a failure (without a cooldown, since no other key could take over by then),
// a startup failure is recorded once, and a stream that completes clears the pair.
func TestUpstreamHealthRecordsStreamOutcome(t *testing.T) {
	const (
		midStreamFailure = iota + 1
		startupRateLimit
		completes
	)
	var phase atomic.Int32
	client := newUpstreamHealthTestClient(t, 1, func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case midStreamFailure:
			sseHandler(
				`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"he"}}]}`,
				`{"error":{"message":"The server had an error while processing your request","type":"server_error"}}`,
			)(w, r)
		case startupRateLimit:
			sseHandler(`{"error":{"message":"Rate limit reached","type":"rate_limit_error"}}`)(w, r)
		default:
			sseHandler(
				`{"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`,
				`{"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`,
			)(w, r)
		}
	})
	stream := func() (string, []string, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
		ch, err := client.ChatCompletionStreamRequest(ctx, upstreamHealthChatRequest())
		if ch == nil {
			return "", nil, err
		}
		content, errs := drainChatStream(ch)
		return content, errs, err
	}
	pair := func() schemas.UpstreamHealth {
		return findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	}

	phase.Store(midStreamFailure)
	if content, errs, err := stream(); err != nil || content != "he" || len(errs) != 1 {
		t.Fatalf("expected a stream that fails after its first chunk, got content=%q errs=%v err=%v", content, errs, err)
	}
	if h := pair(); !h.Available || h.Status != schemas.UpstreamHealthDegraded || h.FailureClass != schemas.FailureClassTransient ||
		h.ConsecutiveFailures != 1 || h.RecentFailures != 1 {
		t.Fatalf("expected the failed stream to leave the pair degraded but available, got %+v", h)
	}

	phase.Store(startupRateLimit)
	if _, _, err := stream(); err == nil {
		t.Fatal("expected the rate-limited stream to fail before it started")
	}
	if h := pair(); h.Available || h.Status != schemas.UpstreamHealthCoolingDown || h.ConsecutiveFailures != 2 || h.RecentFailures != 2 || h.RecentRateLimits != 1 {
		t.Fatalf("expected the startup refusal recorded once and cooling the pair down, got %+v", h)
	}

	phase.Store(completes)
	if content, errs, err := stream(); err != nil || content != "hello" || len(errs) != 0 {
		t.Fatalf("expected a completed stream, got content=%q errs=%v err=%v", content, errs, err)
	}
	if h := pair(); !h.Available || h.Status != schemas.UpstreamHealthAvailable || h.ConsecutiveFailures != 0 || h.LastSuccessAt == nil {
		t.Fatalf("expected the completed stream to clear the pair, got %+v", h)
	}
}

// Each key cools down by its own answer: a key rate limited without a hint frees the pool after the
// default cooldown even when another key asked for longer, whichever of them answered last.
func TestUpstreamHealthHintlessKeyUsesDefaultCooldown(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	hintless := schemas.KeyAttemptRecord{KeyID: "key-a", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), AnsweredAt: now}
	hinted := schemas.KeyAttemptRecord{KeyID: "key-b", FailureClass: schemas.FailureClassRateLimit, StatusCode: schemas.Ptr(429), RetryAfter: 120_000, AnsweredAt: now}
	for _, tc := range []struct {
		name  string
		trail []schemas.KeyAttemptRecord
		final int64
	}{
		{name: "hinted key last", trail: []schemas.KeyAttemptRecord{hintless, hinted}, final: 120_000},
		{name: "hintless key last", trail: []schemas.KeyAttemptRecord{hinted, hintless}, final: 0},
	} {
		d, ok := upstreamPoolCooldown(tc.trail, schemas.FailureClassRateLimit, tc.final, 1, now)
		if !ok || d != upstreamRateLimitCooldown {
			t.Fatalf("%s: expected the hintless key's %s default cooldown, got %s (ok=%v)", tc.name, upstreamRateLimitCooldown, d, ok)
		}
	}
}

// Batch and file requests run on the keys enabled for the batch APIs only, so a refusal on that
// pool must not mark the pair unavailable for requests the other keys serve.
func TestUpstreamPoolSharedExcludesBatchAndFilePools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	for _, rt := range []schemas.RequestType{schemas.BatchCreateRequest, schemas.FileUploadRequest} {
		if upstreamPoolShared(ctx, schemas.OpenAI, rt, true) {
			t.Fatalf("expected a %s pool to be request-scoped", rt)
		}
	}
	if !upstreamPoolShared(ctx, schemas.OpenAI, schemas.ChatCompletionRequest, true) {
		t.Fatal("expected a chat request on the shared pool to be recorded")
	}
}

// A Vertex request whose path names a location runs on that location's keys, so a refusal from
// them must not mark the pair unavailable while a key in another location can still serve it.
func TestUpstreamPoolSharedExcludesVertexLocationPools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	ctx.SetValue(schemas.BifrostContextKeyInteractionsLocation, "europe-west4")
	if upstreamPoolShared(ctx, schemas.Vertex, schemas.ResponsesRequest, true) {
		t.Fatal("expected a location-scoped Vertex pool to be request-scoped")
	}
	if !upstreamPoolShared(ctx, schemas.OpenAI, schemas.ResponsesRequest, true) {
		t.Fatal("expected the location to scope only Vertex pools")
	}
}

// A full tracker makes room for a new pair by dropping the pair not cooling down whose last
// failure is oldest, and drops the new pair only while every tracked pair is cooling down, without
// scanning them again until the soonest cooldown ends.
func TestUpstreamHealthFullTrackerEvictsOldestPairNotCoolingDown(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var tracker upstreamHealthTracker
	for i := range upstreamHealthMaxEntries {
		tracker.recordFailure(schemas.OpenAI, fmt.Sprintf("model-%d", i), schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Duration(i)*time.Millisecond))
	}
	tracker.recordFailure(schemas.OpenAI, "late-a", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Minute))
	if len(tracker.entries) != upstreamHealthMaxEntries {
		t.Fatalf("expected the tracker to stay at %d pairs, got %d", upstreamHealthMaxEntries, len(tracker.entries))
	}
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "late-a"}]; !ok {
		t.Fatal("expected the new pair admitted in place of an older one")
	}
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "model-0"}]; ok {
		t.Fatal("expected the pair with the oldest failure dropped")
	}

	var cooling upstreamHealthTracker
	for i := range upstreamHealthMaxEntries {
		cooling.recordFailure(schemas.OpenAI, fmt.Sprintf("model-%d", i), schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	}
	cooling.recordFailure(schemas.OpenAI, "late-b", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Second))
	if _, ok := cooling.entries[upstreamHealthKey{schemas.OpenAI, "late-b"}]; ok || cooling.nextPruneAt.Load() != t0.Add(time.Minute).UnixNano() {
		t.Fatalf("expected the new pair dropped while every pair cools down and no scan before %s, got next scan %d", t0.Add(time.Minute), cooling.nextPruneAt.Load())
	}
	cooling.recordFailure(schemas.OpenAI, "late-c", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Minute+time.Second))
	if _, ok := cooling.entries[upstreamHealthKey{schemas.OpenAI, "late-c"}]; !ok {
		t.Fatal("expected a new pair admitted once the cooldowns ended")
	}

	// A success that ends one pair's cooldown makes that pair evictable before the soonest
	// cooldown end the last scan recorded, so the next new pair is admitted in its place.
	var resumed upstreamHealthTracker
	for i := range upstreamHealthMaxEntries {
		resumed.recordFailure(schemas.OpenAI, fmt.Sprintf("model-%d", i), schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	}
	resumed.recordFailure(schemas.OpenAI, "late-d", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Second))
	resumed.recordSuccess(schemas.OpenAI, "model-7", t0.Add(2*time.Second))
	resumed.recordFailure(schemas.OpenAI, "late-e", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(3*time.Second))
	if _, ok := resumed.entries[upstreamHealthKey{schemas.OpenAI, "late-e"}]; !ok {
		t.Fatal("expected a new pair admitted once a success ended a cooldown")
	}
	if _, ok := resumed.entries[upstreamHealthKey{schemas.OpenAI, "model-7"}]; ok {
		t.Fatal("expected the pair whose cooldown ended evicted for the new one")
	}
}

// Removing a provider frees room in a full tracker whose pairs were all cooling down. A pair
// that takes a freed slot without a cooldown can be evicted, so the next new pair replaces it
// rather than waiting for the cooldown end the last scan recorded.
func TestUpstreamHealthRemoveProviderReopensAFullTracker(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var tracker upstreamHealthTracker
	tracker.recordFailure(schemas.Anthropic, "claude-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	for i := range upstreamHealthMaxEntries - 1 {
		tracker.recordFailure(schemas.OpenAI, fmt.Sprintf("model-%d", i), schemas.FailureClassRateLimit, schemas.Ptr(429), 60_000, cooldownStart, t0)
	}
	tracker.recordFailure(schemas.OpenAI, "late-a", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(time.Second))
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "late-a"}]; ok {
		t.Fatal("expected the new pair dropped while every pair cools down")
	}
	tracker.removeProvider(schemas.Anthropic)
	tracker.recordFailure(schemas.OpenAI, "late-b", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(2*time.Second))
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "late-b"}]; !ok {
		t.Fatal("expected a new pair admitted into the slot the removed provider freed")
	}
	tracker.recordFailure(schemas.OpenAI, "late-c", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(3*time.Second))
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "late-c"}]; !ok {
		t.Fatal("expected the next new pair to replace the pair not cooling down, not wait for the recorded cooldown end")
	}
	if _, ok := tracker.entries[upstreamHealthKey{schemas.OpenAI, "late-b"}]; ok {
		t.Fatal("expected the pair not cooling down evicted for the new one")
	}
}

// A refusal saying the model does not exist or is not served starts tracking a pair only for a
// model the catalog knows: the model is the name the client sent, so made-up names must not fill
// the tracker and push out real pairs. A pair already tracked still records such a refusal.
func TestUpstreamHealthModelRefusalTracksOnlyKnownModels(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.OpenAI && (model == "gpt-4o" || model == "o3") {
			return &schemas.ModelCapabilities{}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var tracker upstreamHealthTracker
	for i := range upstreamHealthMaxEntries {
		class := schemas.FailureClassModelAccess
		if i%2 == 1 {
			class = schemas.FailureClassModelGone
		}
		tracker.recordFailure(schemas.OpenAI, fmt.Sprintf("junk-%d", i), class, schemas.Ptr(404), 0, cooldownStart, t0)
	}
	if len(tracker.entries) != 0 {
		t.Fatalf("expected no pairs for models the catalog does not know, got %d", len(tracker.entries))
	}
	// A known model's first failure being a model refusal starts tracking it.
	tracker.recordFailure(schemas.OpenAI, "o3", schemas.FailureClassModelGone, schemas.Ptr(404), 0, cooldownStart, t0)
	if h := findUpstreamHealth(t, tracker.snapshot(t0, nil), schemas.OpenAI, "o3"); h.FailureClass != schemas.FailureClassModelGone || h.Available {
		t.Fatalf("expected a known model's first refusal tracked, got %+v", h)
	}
	tracker.recordFailure(schemas.OpenAI, "gpt-4o", schemas.FailureClassRateLimit, schemas.Ptr(429), 0, cooldownStart, t0.Add(30*time.Minute))
	if h := findUpstreamHealth(t, tracker.snapshot(t0.Add(30*time.Minute), nil), schemas.OpenAI, "gpt-4o"); h.Available {
		t.Fatalf("expected the real pair cooling down, got %+v", h)
	}

	tracker.recordFailure(schemas.OpenAI, "gpt-4o", schemas.FailureClassModelAccess, schemas.Ptr(404), 0, cooldownStart, t0.Add(31*time.Minute))
	tracker.recordFailure(schemas.OpenAI, "gpt-4o-mini", schemas.FailureClassTransient, nil, 0, cooldownKeep, t0.Add(31*time.Minute))
	tracker.recordFailure(schemas.OpenAI, "gpt-4o-mini", schemas.FailureClassModelAccess, schemas.Ptr(404), 0, cooldownStart, t0.Add(32*time.Minute))
	if h := findUpstreamHealth(t, tracker.snapshot(t0.Add(32*time.Minute), nil), schemas.OpenAI, "gpt-4o"); h.FailureClass != schemas.FailureClassModelAccess {
		t.Fatalf("expected a model refusal on a known model recorded, got %+v", h)
	}
	if h := findUpstreamHealth(t, tracker.snapshot(t0.Add(32*time.Minute), nil), schemas.OpenAI, "gpt-4o-mini"); h.FailureClass != schemas.FailureClassModelAccess || h.Available {
		t.Fatalf("expected a model refusal on a tracked pair recorded, got %+v", h)
	}
}

// The snapshot reads only the pairs of providers the reader asks for.
func TestUpstreamHealthSnapshotKeepsOnlyIncludedProviders(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var tracker upstreamHealthTracker
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassTransient, nil, 0, cooldownKeep, now)
	tracker.recordFailure(schemas.Anthropic, "claude-x", schemas.FailureClassTransient, nil, 0, cooldownKeep, now)
	snap := tracker.snapshot(now, func(p schemas.ModelProvider) bool { return p == schemas.Anthropic })
	if len(snap) != 1 || snap[0].Provider != schemas.Anthropic {
		t.Fatalf("expected only the anthropic pair, got %+v", snap)
	}
}

// A refusal recorded after the reader took its time is read as of that refusal: its cooldown is
// its own hint, not the hint plus the gap, and it is among the recent failures it is the last of.
func TestUpstreamHealthSnapshotReadsAPairAtItsLatestOutcome(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var tracker upstreamHealthTracker
	tracker.recordFailure(schemas.OpenAI, "gpt-x", schemas.FailureClassRateLimit, schemas.Ptr(429), 20_000, cooldownStart, now.Add(time.Second))
	h := findUpstreamHealth(t, tracker.snapshot(now, nil), schemas.OpenAI, "gpt-x")
	if h.RetryAfterMs != 20_000 || h.RecentFailures != 1 || h.RecentRateLimits != 1 {
		t.Fatalf("expected a 20s wait and the refusal counted, got %+v", h)
	}
}

// Removing a provider drops what it recorded, so the quota endpoint no longer reports it and a
// provider added again under the same name starts clean.
func TestUpstreamHealthRemoveProviderDropsItsPairs(t *testing.T) {
	client := newUpstreamHealthTestClient(t, 0, rateLimitedHandler)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	if _, err := client.ChatCompletionRequest(ctx, upstreamHealthChatRequest()); err == nil {
		t.Fatal("expected the rate-limited upstream to fail the request")
	}
	if len(client.UpstreamHealthSnapshot(time.Now(), nil)) == 0 {
		t.Fatal("expected the refusal recorded before the provider is removed")
	}
	if err := client.RemoveProvider(schemas.OpenAI); err != nil {
		t.Fatalf("remove provider: %v", err)
	}
	if snap := client.UpstreamHealthSnapshot(time.Now(), nil); len(snap) != 0 {
		t.Fatalf("expected no pairs of a removed provider, got %+v", snap)
	}
}

// A Gemini chat stream that sends content and then reaches EOF without a finish reason closes with
// no final callback. The client saw a stream cut short, so the pair must read degraded with the
// failure counted, as a stream that fails after its first chunk does.
func TestUpstreamHealthRecordsStreamClosedWithoutFinalCallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"responseId":"r1","modelVersion":"gemini-2.5-flash","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"he"}]}}]}`+"\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Gemini, 1, 4, server.URL+"/v1beta")
	account.configs[schemas.Gemini].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.Gemini, []schemas.Key{{ID: "key-a", Value: *schemas.NewSecretVar("k"), Models: schemas.WhiteList{"*"}, Weight: 100}})
	client := newStreamTestClient(t, account)

	request := upstreamHealthChatRequest()
	request.Provider, request.Model = schemas.Gemini, "gemini-2.5-flash"
	ch, err := client.ChatCompletionStreamRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second)), request)
	if ch == nil {
		t.Fatalf("expected the stream to start, got %v", err)
	}
	if content, _ := drainChatStream(ch); content != "he" {
		t.Fatalf("expected the content before EOF, got %q", content)
	}
	// The provider goroutine closes the stream before its deferred finalizer runs.
	var h schemas.UpstreamHealth
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if snap := client.UpstreamHealthSnapshot(time.Now(), nil); len(snap) == 1 {
			h = snap[0]
			break
		}
	}
	if h.Provider != schemas.Gemini || h.Model != "gemini-2.5-flash" || !h.Available || h.Status != schemas.UpstreamHealthDegraded ||
		h.FailureClass != schemas.FailureClassTransient || h.ConsecutiveFailures != 1 || h.RecentFailures != 1 {
		t.Fatalf("expected the cut-short stream to leave the pair degraded with one failure, got %+v", h)
	}
}

// A stream outlives the worker that started it. One that fails after its provider was removed
// must not record health for the removed provider again.
func TestUpstreamHealthStreamEndingAfterRemoveProviderRecordsNothing(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	client := newUpstreamHealthTestClient(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"he"}}]}`+"\n\n")
		fl.Flush()
		<-release
		fmt.Fprint(w, `data: {"error":{"message":"The server had an error while processing your request","type":"server_error"}}`+"\n\n")
		fl.Flush()
	})
	// Cleanups run last-registered first, so this releases the handler before the test server's
	// Close waits on it, even when an assertion below ends the test early.
	t.Cleanup(releaseHandler)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	ch, err := client.ChatCompletionStreamRequest(ctx, upstreamHealthChatRequest())
	if ch == nil {
		t.Fatalf("expected the stream to start, got %v", err)
	}
	first, ok := <-ch
	if !ok || first == nil || first.BifrostError != nil {
		t.Fatalf("expected a first chunk, got %+v", first)
	}
	removed := make(chan error, 1)
	go func() { removed <- client.RemoveProvider(schemas.OpenAI) }()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("remove provider: %v", err)
		}
	case <-time.After(10 * time.Second):
		releaseHandler()
		t.Fatal("RemoveProvider waited for the running stream")
	}
	releaseHandler()
	_, errs := drainChatStream(ch)
	if len(errs) != 1 {
		t.Fatalf("expected the stream to fail after its first chunk, got errs=%v", errs)
	}
	if snap := client.UpstreamHealthSnapshot(time.Now(), nil); len(snap) != 0 {
		t.Fatalf("expected no pairs of a removed provider, got %+v", snap)
	}
}

// A model refusal on a custom provider is admitted by the catalog row of the provider it is built
// on, so my-openai's refusal of gpt-4o is tracked (the catalog keys gpt-4o by openai) under
// my-openai, and by the custom provider's own override, so a model only my-openai's override
// describes is tracked too, while a model the catalog does not know still starts no entry.
func TestUpstreamHealthModelRefusalOnCustomProviderUsesBaseCatalog(t *testing.T) {
	const custom = schemas.ModelProvider("my-openai")
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if (provider == schemas.OpenAI && model == "gpt-4o") || (provider == custom && model == "custom-only-model") {
			return &schemas.ModelCapabilities{}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"The model does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(custom, 1, 4, server.URL)
	account.configs[custom].NetworkConfig.MaxRetries = 0
	account.SetCustomProviderConfig(custom, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.SetKeysForProvider(custom, []schemas.Key{{ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100}})
	client := newStreamTestClient(t, account)

	for _, model := range []string{"gpt-4o", "custom-only-model", "made-up-model"} {
		request := upstreamHealthChatRequest()
		request.Provider, request.Model = custom, model
		if _, bifrostErr := client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second)), request); bifrostErr == nil {
			t.Fatalf("%s: expected the upstream refusal to fail the request", model)
		}
	}
	snap := client.UpstreamHealthSnapshot(time.Now(), nil)
	if h := findUpstreamHealth(t, snap, custom, "gpt-4o"); h.FailureClass != schemas.FailureClassModelAccess {
		t.Fatalf("expected my-openai/gpt-4o tracked as a model refusal, got %+v", h)
	}
	if h := findUpstreamHealth(t, snap, custom, "custom-only-model"); h.FailureClass != schemas.FailureClassModelAccess {
		t.Fatalf("expected my-openai/custom-only-model tracked by its own override, got %+v", h)
	}
	for _, h := range snap {
		if h.Model == "made-up-model" {
			t.Fatalf("a model the catalog does not know must not be tracked, got %+v", h)
		}
	}
}

// A shared-pool request may name a key alias (team-gpt for gpt-4o). The pair is reported under the
// requested name, and a model refusal starts tracking it when the catalog knows the alias target;
// an alias whose target the catalog does not know still starts no entry.
func TestUpstreamHealthModelRefusalThroughKeyAliasUsesTargetCatalog(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.OpenAI && model == "gpt-4o" {
			return &schemas.ModelCapabilities{}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	var served []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		served = append(served, parsed.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"The model does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 4, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100,
		Aliases: schemas.KeyAliases{"team-gpt": {ModelID: "gpt-4o"}, "team-made-up": {ModelID: "made-up-model"}},
	}})
	client := newStreamTestClient(t, account)

	for _, model := range []string{"team-gpt", "team-made-up"} {
		request := upstreamHealthChatRequest()
		request.Provider, request.Model = schemas.OpenAI, model
		if _, bifrostErr := client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second)), request); bifrostErr == nil {
			t.Fatalf("%s: expected the upstream refusal to fail the request", model)
		}
	}
	mu.Lock()
	if strings.Join(served, ",") != "gpt-4o,made-up-model" {
		t.Fatalf("expected the upstream to see the alias targets, got %v", served)
	}
	mu.Unlock()
	snap := client.UpstreamHealthSnapshot(time.Now(), nil)
	if h := findUpstreamHealth(t, snap, schemas.OpenAI, "team-gpt"); h.FailureClass != schemas.FailureClassModelAccess {
		t.Fatalf("expected openai/team-gpt tracked as a model refusal through its alias target, got %+v", h)
	}
	for _, h := range snap {
		if h.Model == "team-made-up" || h.Model == "made-up-model" || h.Model == "gpt-4o" {
			t.Fatalf("only the requested alias with a known target may be tracked, got %+v", h)
		}
	}
}

// A pool where only some keys alias the requested name: key-a resolves team-gpt to gpt-4o, key-b
// sends team-gpt as is. A model refusal from both keys must still be tracked through key-a's
// target, whichever key the chain tried last.
func TestUpstreamHealthModelRefusalInMixedAliasPoolUsesAnyTarget(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.OpenAI && model == "gpt-4o" {
			return &schemas.ModelCapabilities{}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	var served []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		served = append(served, parsed.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"The model does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 4, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 1
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffInitial = time.Millisecond
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffMax = time.Millisecond
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100, Aliases: schemas.KeyAliases{"team-gpt": {ModelID: "gpt-4o"}}},
		{ID: "key-b", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(),
		// key-a first, so the chain ends on the key without an alias.
		KeySelector: func(_ *schemas.BifrostContext, keys []schemas.Key, _ schemas.ModelProvider, _ string) (schemas.Key, error) {
			for _, k := range keys {
				if k.ID == "key-a" {
					return k, nil
				}
			}
			return keys[0], nil
		},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)

	request := upstreamHealthChatRequest()
	request.Provider, request.Model = schemas.OpenAI, "team-gpt"
	if _, bifrostErr := client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second)), request); bifrostErr == nil {
		t.Fatal("expected the upstream refusals to fail the request")
	}
	mu.Lock()
	if strings.Join(served, ",") != "gpt-4o,team-gpt" {
		t.Fatalf("expected key-a to send the alias target and key-b the requested name, got %v", served)
	}
	mu.Unlock()
	if h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "team-gpt"); h.FailureClass != schemas.FailureClassModelAccess || h.Available {
		t.Fatalf("expected openai/team-gpt cooling down as a model refusal through key-a's alias target, got %+v", h)
	}
}

// cancelledFinalChunkStreamProvider ends its stream with an errorless final chunk only after the
// client cancelled the request.
type cancelledFinalChunkStreamProvider struct {
	schemas.Provider
	started chan struct{}
}

func (p *cancelledFinalChunkStreamProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	stream := make(chan *schemas.BifrostStreamChunk, 1)
	go func() {
		defer postHookSpanFinalizer(ctx)
		defer close(stream)
		close(p.started)
		<-ctx.Done()
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		stop := "stop"
		_, _ = postHookRunner(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
			FinishReason:             &stop,
			ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{}},
		}}}}, nil)
	}()
	return stream, nil
}

// A stream whose final chunk arrives with no error after the client cancelled is no success: it
// must not clear the pair's cooldown.
func TestUpstreamHealthCancelledStreamKeepsCooldown(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
	}})
	client := newStreamTestClient(t, account)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	realPq, err := client.getProviderQueue(schemas.OpenAI)
	if err != nil {
		t.Fatalf("getProviderQueue: %v", err)
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	client.requestQueues.Store(schemas.OpenAI, pq)
	t.Cleanup(func() { client.requestQueues.Store(schemas.OpenAI, realPq) })
	upstream := &cancelledFinalChunkStreamProvider{Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()), started: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	client.recordUpstreamOutcome(nil, schemas.OpenAI, "gpt-4o-mini", upstreamError(429, "rate_limit_error", 60_000), 0, nil)
	if h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini"); h.Available {
		t.Fatalf("expected the pair cooling down before the stream, got %+v", h)
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	go func() {
		<-upstream.started
		cancel()
	}()
	if stream, _ := client.ChatCompletionStreamRequest(ctx, upstreamHealthChatRequest()); stream != nil {
		for range stream {
		}
	}
	pq.signalClosing()
	wg.Wait()
	if h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini"); h.Available || h.LastSuccessAt != nil {
		t.Fatalf("expected the cancelled stream to leave the cooldown in place, got %+v", h)
	}
}

// A stream through a key alias that fails after reaching the client with a model refusal is
// tracked under the requested alias when the catalog knows the alias target, for chat and
// Responses streams alike; a stream through an alias whose target the catalog does not know
// still starts no entry.
func TestUpstreamHealthStreamModelRefusalThroughKeyAliasUsesTargetCatalog(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.OpenAI && model == "gpt-4o" {
			return &schemas.ModelCapabilities{}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	refusal := `{"error":{"message":"The model does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/responses") {
			sseHandler(
				`{"type":"response.created","response":{"id":"r1","status":"in_progress","output":[]}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
				`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"m1","part":{"type":"output_text","text":"","annotations":[]}}`,
				`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"m1","delta":"he"}`,
				`{"type":"error","error":{"type":"invalid_request_error","code":"model_not_found","message":"The model does not exist or you do not have access to it."}}`,
			)(w, r)
			return
		}
		sseHandler(`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"he"}}]}`, refusal)(w, r)
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 4, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100,
		Aliases: schemas.KeyAliases{
			"team-chat": {ModelID: "gpt-4o"}, "team-responses": {ModelID: "gpt-4o"}, "team-made-up": {ModelID: "made-up-model"},
		},
	}})
	client := newStreamTestClient(t, account)

	stream := func(model string, responses bool) {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
		var ch chan *schemas.BifrostStreamChunk
		var bifrostErr *schemas.BifrostError
		if responses {
			request := responsesReqFor(model, "hi")
			request.Provider = schemas.OpenAI
			ch, bifrostErr = client.ResponsesStreamRequest(ctx, request)
		} else {
			request := upstreamHealthChatRequest()
			request.Model = model
			ch, bifrostErr = client.ChatCompletionStreamRequest(ctx, request)
		}
		if ch == nil {
			t.Fatalf("%s: expected the stream to start, got %+v", model, bifrostErr)
		}
		sawError := false
		for chunk := range ch {
			if chunk != nil && chunk.BifrostError != nil {
				sawError = true
			}
		}
		if !sawError {
			t.Fatalf("%s: expected the stream to end with the upstream refusal", model)
		}
	}
	stream("team-chat", false)
	stream("team-responses", true)
	stream("team-made-up", false)

	snap := client.UpstreamHealthSnapshot(time.Now(), nil)
	for _, model := range []string{"team-chat", "team-responses"} {
		if h := findUpstreamHealth(t, snap, schemas.OpenAI, model); h.FailureClass != schemas.FailureClassModelAccess || !h.Available || h.Status != schemas.UpstreamHealthDegraded {
			t.Fatalf("expected openai/%s degraded by a model refusal through its alias target, got %+v", model, h)
		}
	}
	for _, h := range snap {
		if h.Model == "team-made-up" || h.Model == "made-up-model" || h.Model == "gpt-4o" {
			t.Fatalf("only requested aliases with a known target may be tracked, got %+v", h)
		}
	}
}

// A passthrough request returns the upstream's answer with no error whatever its status. A 429
// relayed on the shared pool must be recorded as the refusal it is, with the upstream's hint,
// not as a success that clears the pair; a 2xx answer then clears it.
func TestUpstreamHealthPassthroughRecordsRelayedRefusal(t *testing.T) {
	var refuse atomic.Bool
	refuse.Store(true)
	account := newUpstreamHealthTestAccount(t, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if refuse.Load() {
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"c1","object":"chat.completion","choices":[]}`)
	})
	// One key: the relayed refusal is the whole pool's.
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100}})
	client := newStreamTestClient(t, account)
	send := func() *schemas.BifrostPassthroughResponse {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
		resp, bifrostErr := client.Passthrough(ctx, schemas.OpenAI, &schemas.BifrostPassthroughRequest{
			Model: "gpt-4o-mini", Method: http.MethodPost, Path: "/v1/chat/completions",
			Body: []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`), SafeHeaders: map[string]string{},
		})
		if bifrostErr != nil {
			t.Fatalf("expected the upstream answer relayed, got %+v", bifrostErr)
		}
		return resp
	}
	if resp := send(); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected the caller to get the upstream 429, got %d", resp.StatusCode)
	}
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	if h.Available || h.FailureClass != schemas.FailureClassRateLimit || h.RetryAfterMs <= 0 || h.RetryAfterMs > 20_000 || h.LastSuccessAt != nil {
		t.Fatalf("expected the relayed 429 to cool the pair down by its hint, got %+v", h)
	}
	refuse.Store(false)
	if resp := send(); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected a 200 passthrough answer, got %d", resp.StatusCode)
	}
	if h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini"); !h.Available || h.LastSuccessAt == nil {
		t.Fatalf("expected the 2xx passthrough answer to clear the pair, got %+v", h)
	}
}

// A passthrough stream relays the upstream status with no error: a stream that relays a refusal
// ends as the failure it carries, read from the body its chunks relayed (the final chunk carries
// none), never as a success that would clear the pair; a later 2xx stream is a success.
func TestUpstreamHealthPassthroughStreamRecordsRelayedRefusal(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		class  schemas.FailureClass
	}{
		{"rate limit", http.StatusTooManyRequests, `{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`, schemas.FailureClassRateLimit},
		{"quota", http.StatusTooManyRequests, `{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`, schemas.FailureClassQuota},
		{"gemini credential", http.StatusBadRequest, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`, schemas.FailureClassCredential},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var refuse atomic.Bool
			account := newUpstreamHealthTestAccount(t, 0, func(w http.ResponseWriter, r *http.Request) {
				if refuse.Load() {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "20")
					w.WriteHeader(c.status)
					fmt.Fprint(w, c.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[]}\n\ndata: [DONE]\n\n")
			})
			account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{ID: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 100}})
			client := newStreamTestClient(t, account)
			send := func() int {
				t.Helper()
				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
				ch, bifrostErr := client.PassthroughStream(ctx, schemas.OpenAI, &schemas.BifrostPassthroughRequest{
					Model: "gpt-4o-mini", Method: http.MethodPost, Path: "/v1/chat/completions",
					Body: []byte(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`), SafeHeaders: map[string]string{},
				})
				if bifrostErr != nil {
					t.Fatalf("expected the upstream stream relayed, got %+v", bifrostErr)
				}
				status := 0
				for chunk := range ch {
					if chunk != nil && chunk.BifrostPassthroughResponse != nil {
						status = chunk.BifrostPassthroughResponse.StatusCode
					}
				}
				return status
			}
			refuse.Store(true)
			if status := send(); status != c.status {
				t.Fatalf("expected the caller to get the upstream %d, got %d", c.status, status)
			}
			h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
			if h.FailureClass != c.class || h.ConsecutiveFailures != 1 || h.LastSuccessAt != nil || h.StatusCode == nil || *h.StatusCode != c.status {
				t.Fatalf("expected the relayed %d stream recorded as a %s failure, got %+v", c.status, c.class, h)
			}
			refuse.Store(false)
			if status := send(); status != http.StatusOK {
				t.Fatalf("expected a 200 stream, got %d", status)
			}
			if h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini"); !h.Available || h.LastSuccessAt == nil || h.ConsecutiveFailures != 0 {
				t.Fatalf("expected the 2xx stream recorded as a success, got %+v", h)
			}
		})
	}
}

// cancelledRefusalPassthroughProvider relays a 429 passthrough stream whose final chunk arrives
// after the client cancelled.
type cancelledRefusalPassthroughProvider struct {
	schemas.Provider
	started chan struct{}
}

func (p *cancelledRefusalPassthroughProvider) PassthroughStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostPassthroughRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	stream := make(chan *schemas.BifrostStreamChunk, 1)
	go func() {
		defer postHookSpanFinalizer(ctx)
		defer close(stream)
		_, _ = postHookRunner(ctx, &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
			StatusCode: http.StatusTooManyRequests,
			Body:       []byte(`{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`),
		}}, nil)
		close(p.started)
		<-ctx.Done()
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		_, _ = postHookRunner(ctx, &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{StatusCode: http.StatusTooManyRequests}}, nil)
	}()
	return stream, nil
}

// A relayed refusal is the upstream's answer whether or not the client is still there: a
// passthrough stream that relayed a 429 is recorded as that failure even when its final chunk
// arrives after the client cancelled.
func TestUpstreamHealthCancelledPassthroughStreamStillRecordsRelayedRefusal(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
	}})
	client := newStreamTestClient(t, account)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	realPq, err := client.getProviderQueue(schemas.OpenAI)
	if err != nil {
		t.Fatalf("getProviderQueue: %v", err)
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	client.requestQueues.Store(schemas.OpenAI, pq)
	t.Cleanup(func() { client.requestQueues.Store(schemas.OpenAI, realPq) })
	upstream := &cancelledRefusalPassthroughProvider{Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()), started: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	go func() {
		<-upstream.started
		cancel()
	}()
	if stream, _ := client.PassthroughStream(ctx, schemas.OpenAI, &schemas.BifrostPassthroughRequest{
		Model: "gpt-4o-mini", Method: http.MethodPost, Path: "/v1/chat/completions",
		Body: []byte(`{"model":"gpt-4o-mini","stream":true}`), SafeHeaders: map[string]string{},
	}); stream != nil {
		for range stream {
		}
	}
	pq.signalClosing()
	wg.Wait()
	h := findUpstreamHealth(t, client.UpstreamHealthSnapshot(time.Now(), nil), schemas.OpenAI, "gpt-4o-mini")
	if h.FailureClass != schemas.FailureClassRateLimit || h.ConsecutiveFailures != 1 {
		t.Fatalf("expected the relayed 429 recorded despite the cancellation, got %+v", h)
	}
}

// Google error bodies name their class in error.status, not error.type: a relayed Gemini key
// rejection classifies as a credential failure, as the typed Gemini route does.
func TestPassthroughUpstreamFailureReadsGoogleErrorStatus(t *testing.T) {
	failure := passthroughUpstreamFailure(&schemas.BifrostPassthroughResponse{
		StatusCode: http.StatusBadRequest,
		Body:       []byte(`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`),
	})
	if class := ClassifyFailure(failure); class != schemas.FailureClassCredential {
		t.Fatalf("expected a relayed Gemini key rejection to classify as credential, got %q (%+v)", class, failure.Error)
	}
	if passthroughUpstreamFailure(&schemas.BifrostPassthroughResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)}) != nil {
		t.Fatal("expected a 2xx passthrough answer to carry no failure")
	}
}
