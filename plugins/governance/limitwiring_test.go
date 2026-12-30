package governance

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/usageticket"
	"github.com/stretchr/testify/require"
)

// windowStore is a real store whose requests also answer to limits with windows, by the model they
// name: byModel's entry, or its "" entry for a model it does not list.
type windowStore struct {
	*LocalGovernanceStore
	byModel map[string][]schemas.Limit
}

// GatherLimits adds the model's limits with windows to what the real store gathers.
func (s *windowStore) GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit, err error) {
	budgets, rateLimits, limits, err = s.LocalGovernanceStore.GatherLimits(ctx, access, provider, model)
	held, ok := s.byModel[model]
	if !ok {
		held = s.byModel[""]
	}
	return budgets, rateLimits, append(limits, held...), err
}

// newWindowPlugin builds a plugin over a windowStore whose key may use OpenAI, Runware and the
// relay "tavily", with the given limits with windows.
func newWindowPlugin(t *testing.T, held ...schemas.Limit) (*GovernancePlugin, *windowStore) {
	t.Helper()
	vk := buildVirtualKeyWithProviders("vk-w", "sk-bf-w", "Window VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}), buildProviderConfig("runware", []string{"*"}),
	})
	vk.RelayConfigs = []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: vk.ID, RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{VirtualKeys: []configstoreTables.TableVirtualKey{*vk}}, nil, nil)
	require.NoError(t, err)
	store := &windowStore{LocalGovernanceStore: local, byModel: map[string][]schemas.Limit{"": held}}
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin, store
}

// putWindow writes a limit with one daily window of the same ID, capped as given.
func putWindow(tb testing.TB, store *LocalGovernanceStore, id string, cost *float64, tokens, requests *int64) {
	tb.Helper()
	putLimit(tb, store, configstoreTables.TableLimit{ID: id}, configstoreTables.TableLimitWindow{
		ID: id, ResetPeriod: "1d", MaxCost: cost, MaxTokens: tokens, MaxRequests: requests, CreatedAt: time.Now().Add(-time.Hour),
	})
}

// keyLimit is the limit id, held by the test's virtual key.
func keyLimit(id string) schemas.Limit {
	return schemas.Limit{ID: id, OwnerKind: string(grant.LimitOwnerVirtualKeyModelConfig), OwnerID: "vk-w", OwnerName: "Window VK"}
}

// Every path a request can take holds it to its limits with windows and charges the counters it was
// checked on: one call goes through and is counted, and the next is refused by the request cap it
// reached. A caller that skips its owners' usage is still charged for what the deployment imposes.
func TestEveryPathChecksAndChargesLimitsWithWindows(t *testing.T) {
	// Each path makes one call and returns the refusal, nil when the call was served.
	paths := []struct {
		name string
		want CounterUsage
		call func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) *schemas.BifrostError
	}{
		{"inference", CounterUsage{Tokens: 1000, Requests: 1}, func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) *schemas.BifrostError {
			_, short, err := p.PreLLMHook(ctx, newChatRequest())
			require.NoError(t, err)
			if short != nil {
				return short.Error
			}
			_, _, err = p.PostLLMHook(ctx, countableResponse(), nil)
			require.NoError(t, err)
			return nil
		}},
		{"tool call", CounterUsage{Requests: 1}, func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) *schemas.BifrostError {
			SetMCPExecutionAuthorization(ctx, "local", "local-read")
			_, short, err := p.PreMCPHook(ctx, mcpToolCallRequest("local", "local-read"))
			require.NoError(t, err)
			if short != nil {
				return short.Error
			}
			_, _, err = p.PostMCPHook(ctx, &schemas.BifrostMCPResponse{
				ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeExecuteTool, ClientName: "local", ToolName: "read"},
			}, nil)
			require.NoError(t, err)
			return nil
		}},
		{"relay call", CounterUsage{Cost: 0.25, Requests: 1}, func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) *schemas.BifrostError {
			_, short, err := p.PreRelayHook(ctx, endpointReq("tavily"))
			require.NoError(t, err)
			if short != nil {
				return short.Error
			}
			_, _, err = p.PostRelayHook(ctx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Usage: &schemas.RelayUsage{Cost: 0.25}}, nil)
			require.NoError(t, err)
			return nil
		}},
	}
	deployment := schemas.Limit{ID: "l-deployment", OwnerKind: string(grant.LimitOwnerModelConfig), OwnerID: "mc"}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			plugin, store := newWindowPlugin(t, deployment, keyLimit("l-key"))
			putWindow(t, store.LocalGovernanceStore, "l-deployment", nil, nil, schemas.Ptr(int64(100)))
			putWindow(t, store.LocalGovernanceStore, "l-key", nil, nil, schemas.Ptr(int64(1)))

			skipping := presentCtx("sk-bf-w")
			skipping.SetValue(schemas.BifrostContextKeySkipVirtualKeyUsageTracking, true)
			require.Nil(t, path.call(t, plugin, skipping))
			plugin.wg.Wait()
			require.Equal(t, path.want, counterOf(t, store.LocalGovernanceStore, "l-deployment", schemas.LimitRef{}).TotalUsage)
			_, charged := store.limitCounters.Get(CounterKey{WindowID: "l-key"})
			require.False(t, charged, "a call that skips its owners' usage charges none of it")

			require.Nil(t, path.call(t, plugin, presentCtx("sk-bf-w")))
			plugin.wg.Wait()
			require.Equal(t, path.want, counterOf(t, store.LocalGovernanceStore, "l-key", schemas.LimitRef{}).TotalUsage)

			refusal := path.call(t, plugin, presentCtx("sk-bf-w"))
			require.NotNil(t, refusal, "the key's one request is spent")
			require.NotNil(t, refusal.Type)
			require.Equal(t, string(DecisionRequestLimited), *refusal.Type)
			require.Contains(t, refusal.Error.Message, "Rate limit exceeded: ")
		})
	}
}

// A refusal names the first spent limit in one fixed order: rate limits, the token and request caps of
// windows, budgets, then the cost caps of windows. Every kind is spent here, and each is lifted in turn.
func TestSpentLimitsAreReportedRatesBeforeCost(t *testing.T) {
	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	putRateLimit(t, store, "rate", buildRateLimitWithUsage("rate", 10, 10, 10, 0))
	putBudget(t, store, "budget", buildBudgetWithUsage("budget", 1, 1, "1d"))
	putWindow(t, store, "window-rate", nil, nil, schemas.Ptr(int64(1)))
	putWindow(t, store, "window-cost", schemas.Ptr(1.0), nil, nil)
	for _, id := range []string{"window-rate", "window-cost"} {
		holdCounter(store, CounterKey{WindowID: id}, CounterState{TotalUsage: CounterUsage{Cost: 1, Requests: 1}, Start: time.Now().UnixNano()})
	}
	resolver := budgetResolverForTest(t, store, nil, NewMockLogger())
	named := func(id string) []schemas.Limit {
		return []schemas.Limit{{ID: id, OwnerKind: "owner", OwnerID: id, OwnerName: id}}
	}
	both := append(named("window-cost"), named("window-rate")...)

	for _, tc := range []struct {
		name    string
		limits  schemas.Limits
		want    Decision
		reasons []string
	}{
		{"a rate limit first", grant.NewLimits(named("budget"), named("rate"), both...), DecisionTokenLimited, []string{"Rate limit exceeded: ", "token limit exceeded"}},
		{"then a window's requests", grant.NewLimits(named("budget"), nil, both...), DecisionRequestLimited, []string{"Rate limit exceeded: ", "window-rate"}},
		{"then a budget", grant.NewLimits(named("budget"), nil, named("window-cost")...), DecisionBudgetExceeded, []string{"Budget exceeded: ", "owner budget budget exceeded"}},
		{"then a window's cost", grant.NewLimits(nil, nil, named("window-cost")...), DecisionBudgetExceeded, []string{"Budget exceeded: ", "window-cost"}},
		{"nothing spent", grant.NewLimits(nil, nil), DecisionAllow, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := resolver.evaluateLimits(emptyCtx(), &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}, tc.limits)
			require.Equal(t, tc.want, result.Decision, result.Reason)
			for _, reason := range tc.reasons {
				require.Contains(t, result.Reason, reason)
			}
		})
	}
}

// A model a passthrough body names is refused when it answers to a limit the request itself is not
// charged against, and one limit counted for two consumers is two such limits.
func TestABodyModelsLimitWithWindowsMustBeOneTheRequestIsCharged(t *testing.T) {
	held := func(consumer string) schemas.Limit {
		limit := keyLimit("l-shared")
		limit.ConsumerType, limit.ConsumerID = "consumer", consumer
		return limit
	}
	const body = `[{"taskType":"imageInference","model":"m-1"},{"taskType":"imageInference","model":"m-2"}]`
	for _, tc := range []struct {
		name, bodyConsumer string
		want               Decision
	}{
		{"the same consumer", "a", DecisionAllow},
		{"another consumer", "b", DecisionModelLimitsUnattributable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, store := newWindowPlugin(t, held("a"))
			putWindow(t, store.LocalGovernanceStore, "l-shared", nil, nil, schemas.Ptr(int64(10)))
			store.byModel["m-1"] = []schemas.Limit{held(tc.bodyConsumer)}
			_, short, err := plugin.PreLLMHook(presentCtx("sk-bf-w"), &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
				Provider: schemas.Runware, Method: "POST", Path: "/v1", Body: []byte(body),
			}})
			require.NoError(t, err)
			assertShortCircuitDecision(t, tc.want, short)
		})
	}
	require.Equal(t, []schemas.Limit{held("a")}, limitsAlsoIn([]schemas.Limit{held("a"), held("b")}, []schemas.Limit{held("a")}),
		"the key that ran is charged for its own consumer's usage only")
}

// Routing reads the fullest window of a request's limits in each unit, beside its budgets and rate
// limits, with what other nodes counted added.
func TestStatusReadsTheFullestWindow(t *testing.T) {
	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	putWindow(t, store, "wide", schemas.Ptr(100.0), schemas.Ptr(int64(1000)), schemas.Ptr(int64(10)))
	putWindow(t, store, "narrow", schemas.Ptr(10.0), nil, schemas.Ptr(int64(0)))
	for _, id := range []string{"wide", "narrow"} {
		holdCounter(store, CounterKey{WindowID: id}, CounterState{TotalUsage: CounterUsage{Cost: 5, Tokens: 100, Requests: 2}, Start: time.Now().UnixNano()})
	}
	limits := []schemas.Limit{keyLimit("wide"), keyLimit("narrow"), keyLimit("gone")}

	status := &BudgetAndRateLimitStatus{RateLimitTokenPercentUsed: 40}
	store.AddLimitStatus(status, limits, nil)
	require.Equal(t, BudgetAndRateLimitStatus{BudgetPercentUsed: 50, RateLimitTokenPercentUsed: 40, RateLimitRequestPercentUsed: 20}, *status)

	store.AddLimitStatus(status, limits, func(key CounterKey, _ int64) CounterUsage {
		if key.WindowID != "wide" {
			return CounterUsage{}
		}
		return CounterUsage{Cost: 70, Tokens: 500, Requests: 3}
	})
	require.Equal(t, BudgetAndRateLimitStatus{BudgetPercentUsed: 75, RateLimitTokenPercentUsed: 60, RateLimitRequestPercentUsed: 50}, *status)
}

// The tracker's periodic pass and its startup pass each start the next period of an ended window.
func TestTheTrackersResetPassesStartTheNextPeriodOfAWindow(t *testing.T) {
	plugin, store := newWindowPlugin(t)
	configStore, _ := harnessDBs.Load(store.live)
	plugin.tracker.configStore = configStore.(configstore.ConfigStore) // the startup pass runs only with one
	putWindow(t, store.LocalGovernanceStore, "l", nil, nil, schemas.Ptr(int64(1)))
	// The window is an hour old, so a day-long period begun before it has ended.
	ended := CounterState{TotalUsage: CounterUsage{Requests: 1}, Start: time.Now().Add(-48 * time.Hour).UnixNano()}
	for name, pass := range map[string]func(){
		"periodic": func() { plugin.tracker.resetExpiredCounters(context.Background()) },
		"startup":  func() { require.NoError(t, plugin.tracker.PerformStartupResets(context.Background())) },
	} {
		holdCounter(store.LocalGovernanceStore, CounterKey{WindowID: "l"}, ended)
		pass()
		got := counterOf(t, store.LocalGovernanceStore, "l", schemas.LimitRef{})
		require.Zero(t, got.TotalUsage, name)
		require.Greater(t, got.Start, ended.Start, name)
	}
}

// Every path records the counters it was charged to, two consumers of one limit as two, and an attempt
// charged to no limit with windows leaves what an earlier one recorded.
func TestEveryPathRecordsTheCountersItCharged(t *testing.T) {
	held := func(consumer string) schemas.Limit {
		limit := keyLimit("l")
		limit.ConsumerType, limit.ConsumerID = "consumer", consumer
		return limit
	}
	want := schemas.LimitRefs{held("a").Ref(), held("b").Ref()}
	recorded := func(ctx *schemas.BifrostContext) any { return ctx.Value(schemas.BifrostContextKeyGovernanceLimitRefs) }
	for name, call := range map[string]func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext){
		"inference": func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) {
			_, short, err := p.PreLLMHook(ctx, newChatRequest())
			require.NoError(t, err)
			require.Nil(t, short)
			_, _, err = p.PostLLMHook(ctx, countableResponse(), nil)
			require.NoError(t, err)
		},
		"tool call": func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) {
			SetMCPExecutionAuthorization(ctx, "local", "local-read")
			_, short, err := p.PreMCPHook(ctx, mcpToolCallRequest("local", "local-read"))
			require.NoError(t, err)
			require.Nil(t, short)
			_, _, err = p.PostMCPHook(ctx, &schemas.BifrostMCPResponse{
				ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeExecuteTool, ClientName: "local", ToolName: "read"},
			}, nil)
			require.NoError(t, err)
		},
		"relay call": func(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext) {
			_, short, err := p.PreRelayHook(ctx, endpointReq("tavily"))
			require.NoError(t, err)
			require.Nil(t, short)
			_, _, err = p.PostRelayHook(ctx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200}, nil)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			plugin, store := newWindowPlugin(t, held("a"), held("b"))
			putWindow(t, store.LocalGovernanceStore, "l", nil, nil, schemas.Ptr(int64(100)))
			plugin.Tickets().Enable()
			t.Cleanup(plugin.Tickets().Disable)
			ctx := presentCtx("sk-bf-w")
			call(t, plugin, ctx)
			require.Equal(t, want, recorded(ctx))
			plugin.wg.Wait()
			require.Error(t, drainOf(t, plugin, held("a").Ref()), "a freeze waits until the call's row is logged")
			require.NoError(t, drainOf(t, plugin, held("c").Ref()), "another consumer's freeze does not")
			usageticket.End(ctx)
			require.NoError(t, drainOf(t, plugin, held("a").Ref()))

			store.byModel = nil
			ctx = presentCtx("sk-bf-w")
			call(t, plugin, ctx)
			require.Nil(t, recorded(ctx), "a call charged to none records none")
			ctx = presentCtx("sk-bf-w")
			ctx.SetValue(schemas.BifrostContextKeyGovernanceLimitRefs, want)
			call(t, plugin, ctx)
			require.Equal(t, want, recorded(ctx), "an earlier attempt's counters stay named")
			plugin.wg.Wait()
		})
	}
}

// drainOf freezes one counter of a limit and says whether the requests charging it finished shortly after.
func drainOf(t *testing.T, p *GovernancePlugin, ref schemas.LimitRef) error {
	t.Helper()
	require.NoError(t, p.Tickets().Freeze([]schemas.LimitRef{ref}, time.Minute, 0))
	defer p.Tickets().Thaw()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	return p.Tickets().WaitDrained(ctx)
}

// A settled job charges each counter its start call named once, however often the settlement is
// retried, and counts a request only when its start call did not.
func TestASettledJobChargesTheCountersItsStartNamedOnce(t *testing.T) {
	refs := schemas.LimitRefs{{ID: "l", ConsumerType: "consumer", ConsumerID: "a"}, {ID: "l", ConsumerType: "consumer", ConsumerID: "b"}}
	for _, tc := range []struct {
		name   string
		settle func(p *GovernancePlugin, requestID string) error
		want   CounterUsage
	}{
		{"batch", func(p *GovernancePlugin, id string) error {
			return p.ReportUsage(context.Background(), jobaccounting.UsageReport{RequestID: id, Cost: 2, TokensUsed: 50, LimitRefs: refs})
		}, CounterUsage{Cost: 2, Tokens: 50, Requests: 1}},
		{"job whose start counted as the request", func(p *GovernancePlugin, id string) error {
			return p.ReportUsage(context.Background(), jobaccounting.UsageReport{RequestID: id, Cost: 2, TokensUsed: 50, SkipRequestCount: true, LimitRefs: refs})
		}, CounterUsage{Cost: 2, Tokens: 50}},
		{"relay job", func(p *GovernancePlugin, id string) error {
			return p.ReportRelayUsage(context.Background(), jobaccounting.RelayUsageReport{RequestID: id, Cost: 2, LimitRefs: refs})
		}, CounterUsage{Cost: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, store := newWindowPlugin(t)
			putWindow(t, store.LocalGovernanceStore, "l", schemas.Ptr(100.0), nil, nil)
			store.SetConsumerStart(func(_, _ string) (time.Time, bool) { return time.Time{}, true })
			for range 2 {
				require.NoError(t, tc.settle(plugin, "settle-1"))
			}
			for _, ref := range refs {
				require.Equal(t, tc.want, counterOf(t, store.LocalGovernanceStore, "l", ref).TotalUsage)
			}
			require.NoError(t, tc.settle(plugin, "settle-2"))
			twice := tc.want
			twice.add(tc.want)
			require.Equal(t, twice, counterOf(t, store.LocalGovernanceStore, "l", refs[0]).TotalUsage, "another job is another charge")
		})
	}
}
