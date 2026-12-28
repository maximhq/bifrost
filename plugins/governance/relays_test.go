package governance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pteTestVKValue = "sk-bf-pte"

// newPluginForEndpoints builds a governance plugin holding one virtual key with a budget and a rate
// limit, granted the named endpoints.
func newPluginForEndpoints(t testing.TB, endpoints ...string) (*GovernancePlugin, *LocalGovernanceStore) {
	t.Helper()
	return newPluginForEndpointsWith(t, nil, endpoints...)
}

// newPluginForEndpointsWith is newPluginForEndpoints with model configs on the key, for the
// cases that check they never reach a relay call.
func newPluginForEndpointsWith(t testing.TB, modelConfigs []configstoreTables.TableModelConfig, endpoints ...string) (*GovernancePlugin, *LocalGovernanceStore) {
	t.Helper()
	grants := make([]configstoreTables.TableVirtualKeyRelayGrant, 0, len(endpoints))
	for _, name := range endpoints {
		grants = append(grants, configstoreTables.TableVirtualKeyRelayGrant{RelayName: name, Routes: schemas.WhiteList{"*"}})
	}
	return newPluginWithRelayGrants(t, modelConfigs, grants...)
}

// newPluginWithRelayGrants builds the plugin newPluginForEndpoints does, with the key holding exactly
// these relay grants, routes included.
func newPluginWithRelayGrants(t testing.TB, modelConfigs []configstoreTables.TableModelConfig, grants ...configstoreTables.TableVirtualKeyRelayGrant) (*GovernancePlugin, *LocalGovernanceStore) {
	t.Helper()
	logger := NewMockLogger()
	budget := buildBudgetWithUsage("pte-budget", 100.0, 0.0, "1d")
	rl := buildRateLimit("pte-rl", 1_000_000, 1_000)
	vk := buildVirtualKeyWithBudget("vk-pte", pteTestVKValue, "pte-vk", budget)
	vk.RateLimit = rl
	vk.RateLimitID = &rl.ID
	for _, g := range grants {
		g.VirtualKeyID = vk.ID
		vk.RelayConfigs = append(vk.RelayConfigs, g)
	}
	cfg := &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		Budgets:      []configstoreTables.TableBudget{*budget},
		RateLimits:   []configstoreTables.TableRateLimit{*rl},
		ModelConfigs: modelConfigs,
	}
	for _, mc := range modelConfigs {
		if mc.Budget != nil {
			cfg.Budgets = append(cfg.Budgets, *mc.Budget)
		}
		if mc.RateLimit != nil {
			cfg.RateLimits = append(cfg.RateLimits, *mc.RateLimit)
		}
	}
	store, err := newTestGovernanceStore(t, logger, cfg, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin, store
}

// A key's own budget and rate limit live in a key-scoped all-models, all-providers model config
// since the model-config migration, so a relay call must answer to that tier; a provider- or
// model-specific config prices models and must not reach a call that runs none.
func TestRelayCallsAnswerToMigratedKeyLimitsOnly(t *testing.T) {
	keyWide := buildRateLimit("key-wide-rl", 1_000_000, 1_000)
	migrated := buildModelConfig("mc-key-all", configstoreTables.ModelConfigAllModels, nil, nil, keyWide)
	migrated.Scope = configstoreTables.ModelConfigScopeVirtualKey
	migrated.ScopeID = schemas.Ptr("vk-pte")
	openai := "openai"
	exhausted := buildRateLimit("openai-rl", 1_000_000, 0) // zero requests left, but openai-only
	providerOnly := buildModelConfig("mc-openai-all", configstoreTables.ModelConfigAllModels, &openai, nil, exhausted)
	providerOnly.Scope = configstoreTables.ModelConfigScopeVirtualKey
	providerOnly.ScopeID = schemas.Ptr("vk-pte")
	p, store := newPluginForEndpointsWith(t, []configstoreTables.TableModelConfig{*migrated, *providerOnly}, "tavily")
	ctx := a2aVKCtx(pteTestVKValue)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-pte-mc")
	_, short, err := p.PreRelayHook(ctx, endpointReq("tavily"))
	require.NoError(t, err)
	require.Nil(t, short, "an exhausted provider-specific limit does not refuse a relay call")
	_, _, err = p.PostRelayHook(ctx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200}, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return store.GetGovernanceData(context.Background()).RateLimits["key-wide-rl"].RequestCurrentUsage == 1
	}, 2*time.Second, 20*time.Millisecond, "the key-wide tier counts the call")
	assert.EqualValues(t, 0, store.GetGovernanceData(context.Background()).RateLimits["openai-rl"].RequestCurrentUsage, "the provider-specific tier is untouched")
	ids := limitIDsOf(ctx.Grant().Limits().RateLimits())
	assert.Contains(t, ids, "key-wide-rl")
	assert.NotContains(t, ids, "openai-rl")
}

// BenchmarkRelayHooks measures the governance cost of one relay call on the request path: the
// pre-hook (identity, limits, grant check) and the post-hook (the usage update it queues).
func BenchmarkRelayHooks(b *testing.B) {
	p, _ := newPluginForEndpoints(b, "tavily")
	req := endpointReq("tavily")
	resp := &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Usage: &schemas.RelayUsage{Cost: 0.001}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := a2aVKCtx(pteTestVKValue)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "bench")
		if _, short, err := p.PreRelayHook(ctx, req); err != nil || short != nil {
			b.Fatalf("pre-hook: %v %v", err, short)
		}
		if _, _, err := p.PostRelayHook(ctx, resp, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	p.wg.Wait()
}

func endpointReq(name string) *schemas.BifrostRelayRequest {
	return &schemas.BifrostRelayRequest{RelayName: name, Method: "POST", Path: "/search", Billable: true, RouteIndex: -1}
}

func TestPreRelayHookGrants(t *testing.T) {
	p, _ := newPluginForEndpoints(t, "tavily")

	_, short, err := p.PreRelayHook(a2aVKCtx(pteTestVKValue), endpointReq("tavily"))
	require.NoError(t, err)
	assert.Nil(t, short, "a granted endpoint is allowed")

	ctx := a2aVKCtx(pteTestVKValue)
	_, short, err = p.PreRelayHook(ctx, endpointReq("textract"))
	require.NoError(t, err)
	require.NotNil(t, short)
	require.NotNil(t, short.Error.StatusCode)
	assert.Equal(t, 403, *short.Error.StatusCode, "an ungranted endpoint is refused")
	assert.Equal(t, string(DecisionRelayBlocked), *short.Error.Type)
	assert.Equal(t, schemas.ErrorTypePolicyAccessDenied, short.Error.ExtraFields.ErrorType, "classified as the access denial it is")
	assert.Equal(t, true, ctx.Value(governanceRejectedContextKey))

	none, _ := newPluginForEndpoints(t)
	_, short, err = none.PreRelayHook(a2aVKCtx(pteTestVKValue), endpointReq("tavily"))
	require.NoError(t, err)
	require.NotNil(t, short, "a key with no endpoint grant is denied by default")

	_, short, err = none.PreRelayHook(anonymousA2ACtx(), endpointReq("tavily"))
	require.NoError(t, err)
	assert.Nil(t, short, "a request with no credential and no mandatory key is unrestricted, as for MCP tools")
}

// relayJobStore is a config store holding relay job rows by id, counting reads, as the provider-job
// ownership tests fake theirs. A set err fails every read.
type relayJobStore struct {
	configstore.ConfigStore
	rows  map[string]*configstoreTables.TableProviderJob
	reads int
	err   error
	// errIDs limits err to the rows it names; nil applies err to every read.
	errIDs map[string]bool
}

// GetProviderJob returns the row stored under id, or configstore.ErrNotFound.
func (s *relayJobStore) GetProviderJob(_ context.Context, id string) (*configstoreTables.TableProviderJob, error) {
	s.reads++
	if s.err != nil && (s.errIDs == nil || s.errIDs[id]) {
		return nil, s.err
	}
	if row, ok := s.rows[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("relay job %s: %w", id, configstore.ErrNotFound)
}

// record stores generation 1 of a relay job, started on startRouteID ("" for a row from before
// start routes were recorded).
func (s *relayJobStore) record(t testing.TB, relayName, routeKey, jobID, startRouteID string) {
	t.Helper()
	params, err := json.Marshal(map[string]any{"route_id": startRouteID, "job": map[string]any{"status_path": "status", "poll": map[string]any{"method": "GET", "path": "/jobs/{{job.id}}"}}})
	require.NoError(t, err)
	id, _ := jobaccounting.RelayJobRowID(relayName, routeKey, jobID, 1)
	s.rows[id] = &configstoreTables.TableProviderJob{ID: id, Params: bifrost.Ptr(string(params))}
}

// TestPreRelayHookRouteGrants covers a key granted some routes of a relay: those routes pass, a
// sibling route and an unmatched call are refused, and a status check passes when the job's row,
// read from the config store as the provider-job ownership checks read theirs, names a granted
// start route.
func TestPreRelayHookRouteGrants(t *testing.T) {
	const search, extract = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	p, _ := newPluginWithRelayGrants(t, nil, configstoreTables.TableVirtualKeyRelayGrant{RelayName: "tavily", Routes: schemas.WhiteList{search}})
	jobs := &relayJobStore{rows: map[string]*configstoreTables.TableProviderJob{}}
	p.configStore = jobs
	var shadow []string
	call := func(routeID, routePath string, status *schemas.RelayStatusJob) *schemas.RelayPluginShortCircuit {
		req := endpointReq("tavily")
		req.RouteID, req.RoutePath, req.ShadowRouteIDs, req.StatusJob = routeID, routePath, shadow, status
		_, short, err := p.PreRelayHook(a2aVKCtx(pteTestVKValue), req)
		require.NoError(t, err)
		return short
	}
	statusCheck := func(jobID string) *schemas.RelayStatusJob {
		return &schemas.RelayStatusJob{JobID: jobID, Templates: []schemas.RelayStatusTemplate{{RouteKey: "poll", FallbackRouteIDs: []string{search, extract}}}}
	}
	jobs.record(t, "tavily", "poll", "on-search", search)
	jobs.record(t, "tavily", "poll", "on-extract", extract)
	jobs.record(t, "tavily", "poll", "unrecorded", "")

	assert.Nil(t, call(search, "/search", nil), "a granted route is allowed")
	refused := call(extract, "/extract", nil)
	require.NotNil(t, refused, "a route the grant does not name is refused")
	assert.Equal(t, 403, *refused.Error.StatusCode)
	assert.Contains(t, refused.Error.Error.Message, "Relay 'tavily' is not allowed for route POST /extract")
	assert.NotNil(t, call("", "", nil), "a call no route matched needs every route")
	assert.Nil(t, call("", "", statusCheck("on-search")), "a status check on a job started on a granted route is allowed")
	assert.NotNil(t, call("", "", statusCheck("on-extract")), "a status check on a job started elsewhere is refused")
	assert.Nil(t, call("", "", statusCheck("unrecorded")), "a row with no start route falls back to the routes sharing the template")
	// With job ownership enforced, every status check reads the job's row to learn its starter.
	jobs.reads = 0
	assert.Nil(t, call(search, "/search", statusCheck("on-extract")), "a matched route that is granted is allowed")
	assert.NotZero(t, jobs.reads, "with ownership enforced the job's row is read, for its starter")
	// With it off, a granted route needs no job lookup.
	saveClientSettings(t, p.live, configstore.ClientConfig{EnforceVKObjectOwnership: false})
	jobs.reads = 0
	assert.Nil(t, call(search, "/search", statusCheck("on-extract")), "a matched route that is granted needs no job lookup")
	assert.Zero(t, jobs.reads, "the job's row is not read when the matched route allows the call")
	saveClientSettings(t, p.live, configstore.ClientConfig{EnforceVKObjectOwnership: true})

	jobs.err = errors.New("connection reset")
	short := call("", "", statusCheck("on-search"))
	require.NotNil(t, short, "a status check whose start route cannot be read is not let through")
	assert.Equal(t, 503, *short.Error.StatusCode, "and is retryable rather than a 403")
	jobs.err = nil

	shadow = []string{extract}
	variant := call(search, "/search", nil)
	require.NotNil(t, variant, "a path variant that could reach an ungranted route is refused")
	assert.Contains(t, variant.Error.Error.Message, "the path also matches a route this caller is not granted", "the reason names the shadow route, not the granted one")
	shadow = []string{search}
	assert.Nil(t, call(search, "/search", nil), "a variant reaching a granted route is allowed")

	all, _ := newPluginForEndpoints(t, "tavily")
	saveClientSettings(t, all.live, configstore.ClientConfig{EnforceVKObjectOwnership: false})
	allJobs := &relayJobStore{rows: map[string]*configstoreTables.TableProviderJob{}}
	all.configStore = allJobs
	req := endpointReq("tavily")
	req.StatusJob = statusCheck("on-search")
	_, short, err := all.PreRelayHook(a2aVKCtx(pteTestVKValue), req)
	require.NoError(t, err)
	assert.Nil(t, short, "an all-routes grant allows an unmatched status check")
	assert.Zero(t, allJobs.reads, "and, with ownership not enforced, never reads the job's row")
}

func TestPostRelayHookChargesOverallLimits(t *testing.T) {
	p, store := newPluginForEndpoints(t, "tavily")
	ctx := a2aVKCtx(pteTestVKValue)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-pte-1")
	_, short, err := p.PreRelayHook(ctx, endpointReq("tavily"))
	require.NoError(t, err)
	require.Nil(t, short)

	resp := &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Usage: &schemas.RelayUsage{Cost: 0.033}}
	_, _, err = p.PostRelayHook(ctx, resp, nil)
	require.NoError(t, err)

	// An uncounted call (no usage: a route that is not billable) charges nothing, but it is one
	// request against the rate limits, as a free MCP tool execution is.
	ctx2 := a2aVKCtx(pteTestVKValue)
	ctx2.SetValue(schemas.BifrostContextKeyRequestID, "req-pte-2")
	_, _, err = p.PreRelayHook(ctx2, endpointReq("tavily"))
	require.NoError(t, err)
	_, _, err = p.PostRelayHook(ctx2, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200}, nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		data := store.GetGovernanceData(context.Background())
		return data.Budgets["pte-budget"].CurrentUsage > 0
	}, 2*time.Second, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	data := store.GetGovernanceData(context.Background())
	assert.InDelta(t, 0.033, data.Budgets["pte-budget"].CurrentUsage, 1e-9, "the formula cost lands on the key's budget")
	assert.EqualValues(t, 2, data.RateLimits["pte-rl"].RequestCurrentUsage, "both replies count a request; only the counted one carries a cost")
	assert.Equal(t, []string{"pte-budget"}, ctx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs), "the charged budgets are recorded for the log and job rows")
	assert.Equal(t, []string{"pte-rl"}, limitIDsOf(ctx2.Grant().Limits().RateLimits()), "an uncounted call still answers to the rate limits settled on its grant")

	// A stream the caller hung up on still answered, so it counts and is charged.
	ctxCancel := a2aVKCtx(pteTestVKValue)
	ctxCancel.SetValue(schemas.BifrostContextKeyRequestID, "req-pte-cancel")
	_, _, err = p.PreRelayHook(ctxCancel, endpointReq("tavily"))
	require.NoError(t, err)
	_, _, err = p.PostRelayHook(ctxCancel, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Streamed: true, Usage: &schemas.RelayUsage{Cost: 0.001}},
		&schemas.BifrostError{Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled), Message: schemas.ErrRequestCancelled}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return store.GetGovernanceData(context.Background()).RateLimits["pte-rl"].RequestCurrentUsage == 3
	}, 2*time.Second, 20*time.Millisecond, "an abandoned stream still counts one request")

	// A call that never got a reply (the upstream failed) is not a request the caller made.
	ctx3 := a2aVKCtx(pteTestVKValue)
	ctx3.SetValue(schemas.BifrostContextKeyRequestID, "req-pte-3")
	_, _, err = p.PreRelayHook(ctx3, endpointReq("tavily"))
	require.NoError(t, err)
	_, _, err = p.PostRelayHook(ctx3, nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "dial failed"}})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 3, store.GetGovernanceData(context.Background()).RateLimits["pte-rl"].RequestCurrentUsage)
}

func TestReportEndpointUsageIsIdempotent(t *testing.T) {
	p, store := newPluginForEndpoints(t, "textract")
	report := jobaccounting.RelayUsageReport{RequestID: "settle-1", RelayName: "textract", Cost: 0.15, BudgetIDs: []string{"pte-budget"}, RateLimitIDs: []string{"pte-rl"}}
	require.NoError(t, p.ReportRelayUsage(context.Background(), report))
	require.NoError(t, p.ReportRelayUsage(context.Background(), report))
	data := store.GetGovernanceData(context.Background())
	assert.InDelta(t, 0.15, data.Budgets["pte-budget"].CurrentUsage, 1e-9, "a retried settlement charges once")
	assert.EqualValues(t, 0, data.RateLimits["pte-rl"].RequestCurrentUsage, "a settlement counts no request; the start call did")
}

// A direct key is a provider credential the caller supplies for a model call. A relay never uses
// it: the relay calls its upstream with the credential stored on the relay. So on a relay call a
// direct key says nothing about who is calling, and where authentication is mandatory it does not
// stand in for a virtual key or an authenticated identity.
func TestPreRelayHookDirectKeyIsNotACallerCredential(t *testing.T) {
	p, _ := newPluginForEndpoints(t, "tavily")
	saveClientSettings(t, p.live, configstore.ClientConfig{EnforceAuthOnInference: true})

	directKeyCtx := func() *schemas.BifrostContext {
		ctx := anonymousA2ACtx()
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct", Value: *schemas.NewSecretVar("anything")})
		return ctx
	}

	_, short, err := p.PreRelayHook(directKeyCtx(), endpointReq("tavily"))
	require.NoError(t, err)
	require.NotNil(t, short, "a direct key alone must not admit a relay call when authentication is mandatory")
	require.NotNil(t, short.Error.StatusCode)
	assert.Equal(t, 401, *short.Error.StatusCode)

	_, short, err = p.PreRelayHook(anonymousA2ACtx(), endpointReq("tavily"))
	require.NoError(t, err)
	require.NotNil(t, short, "no credential at all is refused as before")
	assert.Equal(t, 401, *short.Error.StatusCode)

	_, short, err = p.PreRelayHook(a2aVKCtx(pteTestVKValue), endpointReq("tavily"))
	require.NoError(t, err)
	assert.Nil(t, short, "a granted virtual key is admitted")

	saveClientSettings(t, p.live, configstore.ClientConfig{EnforceAuthOnInference: false})
	_, short, err = p.PreRelayHook(directKeyCtx(), endpointReq("tavily"))
	require.NoError(t, err)
	assert.Nil(t, short, "with authentication optional the call is unrestricted, as for any key-less request")
}

// newPluginWithTwoRelayKeys builds a plugin holding two virtual keys, sk-bf-pte (vk-pte) and
// sk-bf-other (vk-other), each granted every route of relayName, over a relay job store.
func newPluginWithTwoRelayKeys(t testing.TB, relayName string) (*GovernancePlugin, *relayJobStore) {
	t.Helper()
	logger := NewMockLogger()
	grant := func(vkID string) []configstoreTables.TableVirtualKeyRelayGrant {
		return []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: vkID, RelayName: relayName, Routes: schemas.WhiteList{"*"}}}
	}
	starter := buildVirtualKey("vk-pte", pteTestVKValue, "starter", true)
	starter.RelayConfigs = grant(starter.ID)
	other := buildVirtualKey("vk-other", "sk-bf-other", "other", true)
	other.RelayConfigs = grant(other.ID)
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*starter, *other},
	}, nil, nil)
	require.NoError(t, err)
	saveClientSettings(t, store.live, configstore.ClientConfig{EnforceVKObjectOwnership: true})
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	jobs := &relayJobStore{rows: map[string]*configstoreTables.TableProviderJob{}}
	plugin.configStore = jobs
	return plugin, jobs
}

// recordStartedBy stores generation 1 of a relay job as record does, started by the virtual key
// starterID ("" for a job started with no key).
func (s *relayJobStore) recordStartedBy(t testing.TB, relayName, routeKey, jobID, starterID string) {
	t.Helper()
	s.record(t, relayName, routeKey, jobID, "")
	id, _ := jobaccounting.RelayJobRowID(relayName, routeKey, jobID, 1)
	if starterID != "" {
		s.rows[id].VirtualKeyID = new(starterID)
	}
}

// relayStatusCheck is a status check on jobID, matched by no route, as the relay manager sends one.
func relayStatusCheck(relayName, jobID string) *schemas.BifrostRelayRequest {
	req := endpointReq(relayName)
	req.Method, req.Path = "GET", "/jobs/"+jobID
	req.StatusJob = &schemas.RelayStatusJob{JobID: jobID, Templates: []schemas.RelayStatusTemplate{{RouteKey: "poll"}}}
	return req
}

// A status check on a relay job Bifrost started is answered only for the virtual key that started
// it, under client.enforce_vk_object_ownership, with the same 404 other stored provider objects
// give another key. A second key granted the same route is refused; the starter is served.
func TestPreRelayHookStatusCheckAnswersOnlyTheStarter(t *testing.T) {
	p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
	jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")

	_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-a"))
	require.NoError(t, err)
	require.NotNil(t, short, "another key granted the same route must not read the starter's job")
	require.NotNil(t, short.Error.StatusCode)
	assert.Equal(t, 404, *short.Error.StatusCode)
	assert.Contains(t, short.Error.Error.Message, "not found")

	_, short, err = p.PreRelayHook(a2aVKCtx(pteTestVKValue), relayStatusCheck("tavily", "job-a"))
	require.NoError(t, err)
	assert.Nil(t, short, "the key that started the job reads its status")
}

// The cases around the starter rule behave as before: with the ownership switch off another key
// reads the job; a job started with no key is readable by every key granted the route; a job
// Bifrost has no record of and a key-less status check are let through as today. A row that
// cannot be read is retried (503) whenever the starter is compared.
func TestPreRelayHookStatusCheckUnchangedOutsideOwnedJobs(t *testing.T) {
	t.Run("ownership switch off", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		saveClientSettings(t, p.live, configstore.ClientConfig{EnforceVKObjectOwnership: false})
		jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")
		_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-a"))
		require.NoError(t, err)
		assert.Nil(t, short)
	})
	t.Run("job with no recorded starter", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		jobs.recordStartedBy(t, "tavily", "poll", "job-legacy", "")
		_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-legacy"))
		require.NoError(t, err)
		assert.Nil(t, short)
	})
	t.Run("job with no record", func(t *testing.T) {
		p, _ := newPluginWithTwoRelayKeys(t, "tavily")
		_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-unknown"))
		require.NoError(t, err)
		assert.Nil(t, short)
	})
	t.Run("job row read error", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")
		jobs.err = errors.New("connection reset")
		_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-a"))
		require.NoError(t, err)
		require.NotNil(t, short, "a starter that cannot be read is not skipped, even on a granted route")
		require.NotNil(t, short.Error.StatusCode)
		assert.Equal(t, 503, *short.Error.StatusCode)

		_, short, err = p.PreRelayHook(a2aVKCtx(pteTestVKValue), relayStatusCheck("tavily", "job-a"))
		require.NoError(t, err)
		require.NotNil(t, short, "the starter retries too: its key cannot be compared either")
		assert.Equal(t, 503, *short.Error.StatusCode)
	})
	t.Run("job row read error on a later template", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")
		req := relayStatusCheck("tavily", "job-a")
		req.StatusJob.Templates = append(req.StatusJob.Templates, schemas.RelayStatusTemplate{RouteKey: "poll-v2"})
		laterRow, _ := jobaccounting.RelayJobRowID("tavily", "poll-v2", "job-a", 1)
		jobs.errIDs = map[string]bool{laterRow: true}
		jobs.err = errors.New("connection reset")
		_, short, err := p.PreRelayHook(a2aVKCtx(pteTestVKValue), req)
		require.NoError(t, err)
		require.NotNil(t, short, "every template is read when the starter is compared, so a failed later read is retried")
		assert.Equal(t, 503, *short.Error.StatusCode)
	})
	t.Run("job row read error with the ownership switch off", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		saveClientSettings(t, p.live, configstore.ClientConfig{EnforceVKObjectOwnership: false})
		jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")
		jobs.err = errors.New("connection reset")
		_, short, err := p.PreRelayHook(a2aVKCtx("sk-bf-other"), relayStatusCheck("tavily", "job-a"))
		require.NoError(t, err)
		assert.Nil(t, short, "a granted route reads no row when no starter is compared")
	})
	t.Run("key-less status check", func(t *testing.T) {
		p, jobs := newPluginWithTwoRelayKeys(t, "tavily")
		jobs.recordStartedBy(t, "tavily", "poll", "job-a", "vk-pte")
		_, short, err := p.PreRelayHook(anonymousA2ACtx(), relayStatusCheck("tavily", "job-a"))
		require.NoError(t, err)
		assert.Nil(t, short)
	})
}

// BenchmarkPreRelayHookStatusCheck measures a status check by the key that started the job on a
// route the key is granted, with job ownership enforced and not.
func BenchmarkPreRelayHookStatusCheck(b *testing.B) {
	for _, enforced := range []bool{true, false} {
		b.Run(fmt.Sprintf("ownership enforced=%t", enforced), func(b *testing.B) {
			p, jobs := newPluginWithTwoRelayKeys(b, "tavily")
			saveClientSettings(b, p.live, configstore.ClientConfig{EnforceVKObjectOwnership: enforced})
			jobs.recordStartedBy(b, "tavily", "poll", "job-a", "vk-pte")
			req := relayStatusCheck("tavily", "job-a")
			b.ReportAllocs()
			for b.Loop() {
				if _, short, err := p.PreRelayHook(a2aVKCtx(pteTestVKValue), req); err != nil || short != nil {
					b.Fatal(err, short)
				}
			}
		})
	}
}
