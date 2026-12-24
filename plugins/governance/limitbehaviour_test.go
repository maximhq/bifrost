package governance

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests state what a limit does at every place one can be set: what it refuses and in which
// words, who is named when several are spent, what one request charges and which places routing looks
// at. How a limit is stored is known to placeLimits, limitForm and usageOf alone; everything else reads as
// behaviour, and holds whichever way each limit is stored.

// limitPlace is one place a limit can be set.
type limitPlace string

const (
	// onProviderRow is the budget and rate limit a provider's own row names.
	onProviderRow limitPlace = "provider row"
	// The deployment's own limits: one model of a provider, a model wherever it runs, everything a
	// provider serves, and every request.
	onProviderModel limitPlace = "model on provider"
	onModel         limitPlace = "model"
	onProvider      limitPlace = "provider"
	onEverything    limitPlace = "everything"
	onTeam          limitPlace = "team"
	onCustomer      limitPlace = "customer"
	// The key's limits: one model of one of its providers, a model wherever it runs, one of its
	// providers, and everything the key does.
	onKeyProviderModel limitPlace = "key's model on provider"
	onKeyModel         limitPlace = "key's model"
	onKeyProvider      limitPlace = "key's provider"
	onKey              limitPlace = "key"
	// Places a gpt-4o request by the key to openai has nothing to do with.
	onOtherProvider         limitPlace = "another provider"
	onOtherModel            limitPlace = "another model"
	onKeyOtherProvider      limitPlace = "key's other provider"
	onKeyOtherProviderModel limitPlace = "key's other model"
	onOtherKey              limitPlace = "another key"
	onOtherTeam             limitPlace = "another team"
)

// placesInOrder lists every place a gpt-4o request by the key to openai answers to, in the order a
// refusal names them when several are spent.
var placesInOrder = []limitPlace{
	onProviderRow, onProviderModel, onModel, onProvider, onEverything,
	onTeam, onCustomer, onKeyProviderModel, onKeyModel, onKeyProvider, onKey,
}

// unrelatedPlaces lists the places a gpt-4o request by the key to openai never charges.
var unrelatedPlaces = []limitPlace{
	onOtherProvider, onOtherModel, onKeyOtherProvider, onKeyOtherProviderModel, onOtherKey, onOtherTeam,
}

// namedInRefusals is how a refusal names the limit of each place.
var namedInRefusals = map[limitPlace]string{
	onProviderRow:      "provider openai",
	onProviderModel:    "model_config gpt-4o on openai",
	onModel:            "model_config gpt-4o",
	onProvider:         "model_config * on openai",
	onEverything:       "model_config *",
	onTeam:             "team ml",
	onCustomer:         "customer acme",
	onKeyProviderModel: "vk_model_config gpt-4o on openai",
	onKeyModel:         "vk_model_config gpt-4o",
	onKeyProvider:      "vk_model_config * on openai",
	onKey:              "vk_model_config *",
}

// limitForm says which places of a deployment hold their limit as a limit with windows. The rest hold it
// as budgets and a rate limit.
type limitForm struct {
	name       string
	hasWindows func(at limitPlace) bool
}

// atPlaces matches the places listed.
func atPlaces(places ...limitPlace) func(limitPlace) bool {
	return func(at limitPlace) bool { return slices.Contains(places, at) }
}

// limitForms are the ways the tests here store their limits: all in one form, and mixed between owners and
// between the places of one owner. A provider's row, a team and a customer hold budgets and a rate limit only.
var limitForms = []limitForm{
	{"budgets and rate limits", atPlaces()},
	{"limits with windows", func(at limitPlace) bool { return !atPlaces(onProviderRow, onTeam, onOtherTeam, onCustomer)(at) }},
	{"the key's with windows", atPlaces(onKeyProviderModel, onKeyModel, onKeyProvider, onKey, onKeyOtherProvider, onKeyOtherProviderModel, onOtherKey)},
	{"the deployment's with windows", atPlaces(onProviderModel, onModel, onProvider, onEverything, onOtherProvider, onOtherModel)},
	{"every other place with windows", atPlaces(onProviderModel, onProvider, onOtherModel, onKeyModel, onKey)},
}

// inEveryForm runs test once for each of limitForms.
func inEveryForm(t *testing.T, test func(t *testing.T, form limitForm)) {
	for _, form := range limitForms {
		t.Run(form.name, func(t *testing.T) { test(t, form) })
	}
}

const (
	limitPlacesKeyID     = "vk-ci"
	limitPlacesKeyValue  = "sk-bf-limit-places"
	limitPlacesTeamID    = "team-ml"
	limitPlacesModel     = providerScopeTestOpenAIModel
	limitPlacesJobRunner = "job-1"
)

// placedCost is one cost cap of a placed limit: its cap and usage in dollars, its period and when it
// was made (now when zero).
type placedCost struct {
	id        string
	cap, used float64
	reset     string
	created   time.Time
}

// placedLimit is what one place allows. A nil cap means no cap of that kind.
type placedLimit struct {
	at                       limitPlace
	costs                    []placedCost
	tokens, requests         *int64
	tokensUsed, requestsUsed int64
}

// spentCost is a limit at a place whose cost cap is used up.
func spentCost(at limitPlace) placedLimit {
	return placedLimit{at: at, costs: []placedCost{{cap: 10, used: 10, reset: "1d"}}}
}

// spentTokens is a limit at a place whose token cap is used up and whose request cap is not.
func spentTokens(at limitPlace) placedLimit {
	return placedLimit{at: at, tokens: schemas.Ptr(int64(500)), tokensUsed: 500, requests: schemas.Ptr(int64(100))}
}

// spentRequests is a limit at a place whose request cap is used up and whose token cap is not.
func spentRequests(at limitPlace) placedLimit {
	return placedLimit{at: at, tokens: schemas.Ptr(int64(500)), requests: schemas.Ptr(int64(5)), requestsUsed: 5}
}

// openLimit is a limit at a place on cost, tokens and requests that no test here reaches.
func openLimit(at limitPlace) placedLimit {
	return placedLimit{at: at, costs: []placedCost{{cap: 1000, reset: "1d"}}, tokens: schemas.Ptr(int64(1_000_000)), requests: schemas.Ptr(int64(1_000_000))}
}

// openLimits is openLimit at every place in places.
func openLimits(places ...limitPlace) []placedLimit {
	limits := make([]placedLimit, 0, len(places))
	for _, at := range places {
		limits = append(limits, openLimit(at))
	}
	return limits
}

// limitedGateway is a governance plugin over a deployment whose limits a test placed: a key "ci" of
// team "ml" of customer "acme", with openai and bedrock, and a second key and team beside them.
type limitedGateway struct {
	t      *testing.T
	form   limitForm
	plugin *GovernancePlugin
	store  *LocalGovernanceStore
}

// limitIDsAt returns the IDs placeLimits gives the budgets and the rate limit of a place.
func limitIDsAt(at limitPlace, limit placedLimit) (budgetIDs []string, rateLimitID string) {
	for i, cost := range limit.costs {
		id := cost.id
		if id == "" {
			id = fmt.Sprintf("budget %d of %s", i, at)
		}
		budgetIDs = append(budgetIDs, id)
	}
	return budgetIDs, "rate limit of " + string(at)
}

// windowed returns the row of the limit with windows form keeps for a place, and its windows: one per cost
// cap, and one of an hour for the token and request caps.
func (l placedLimit) windowed(scope, scopeID, model string, provider *string, now time.Time) (configstoreTables.TableLimit, []configstoreTables.TableLimitWindow) {
	row := configstoreTables.TableLimit{ID: "limit of " + string(l.at), Scope: scope, ScopeID: &scopeID, Model: model, Provider: provider}
	if scopeID == "" {
		row.ScopeID = nil
	}
	budgetIDs, rateLimitID := limitIDsAt(l.at, l)
	var windows []configstoreTables.TableLimitWindow
	for i, cost := range l.costs {
		created := cost.created
		if created.IsZero() {
			created = now
		}
		windows = append(windows, configstoreTables.TableLimitWindow{ID: budgetIDs[i], ResetPeriod: cost.reset, MaxCost: &cost.cap, CreatedAt: created})
	}
	if l.tokens != nil || l.requests != nil {
		windows = append(windows, configstoreTables.TableLimitWindow{ID: rateLimitID, ResetPeriod: "1h", MaxTokens: l.tokens, MaxRequests: l.requests, CreatedAt: now})
	}
	return row, windows
}

// placeLimits builds a deployment holding exactly these limits, each stored as form says. fixture adds provider keys, and may be
// nil.
func placeLimits(t *testing.T, form limitForm, fixture *liveFixture, limits ...placedLimit) *limitedGateway {
	t.Helper()
	openai, bedrock := "openai", "bedrock"
	cfg := &configstore.GovernanceConfig{}
	customer := buildCustomer("customer-acme", "acme", nil)
	team, otherTeam := buildTeam(limitPlacesTeamID, "ml", nil), buildTeam("team-web", "web", nil)
	team.CustomerID = &customer.ID
	providerRow := buildProviderWithGovernance(openai, nil, nil)
	now := time.Now()
	var putWindowed []func(store *LocalGovernanceStore)

	for _, limit := range limits {
		budgetIDs, rateLimitID := limitIDsAt(limit.at, limit)
		var budgets []configstoreTables.TableBudget
		for i, cost := range limit.costs {
			created := cost.created
			if created.IsZero() {
				created = now
			}
			budgets = append(budgets, configstoreTables.TableBudget{
				ID: budgetIDs[i], MaxLimit: cost.cap, CurrentUsage: cost.used, ResetDuration: cost.reset, LastReset: now, CreatedAt: created,
			})
		}
		var rateLimit *configstoreTables.TableRateLimit
		if limit.tokens != nil || limit.requests != nil {
			tokensReset, requestsReset := "1h", "1h"
			rateLimit = &configstoreTables.TableRateLimit{
				ID:            rateLimitID,
				TokenMaxLimit: limit.tokens, TokenCurrentUsage: limit.tokensUsed, TokenLastReset: now,
				RequestMaxLimit: limit.requests, RequestCurrentUsage: limit.requestsUsed, RequestLastReset: now,
			}
			if limit.tokens != nil {
				rateLimit.TokenResetDuration = &tokensReset
			}
			if limit.requests != nil {
				rateLimit.RequestResetDuration = &requestsReset
			}
			cfg.RateLimits = append(cfg.RateLimits, *rateLimit)
		}
		modelLimit := func(keyID, model string, provider *string) {
			if form.hasWindows(limit.at) {
				scope := configstoreTables.ModelConfigScopeGlobal
				if keyID != "" {
					scope = configstoreTables.ModelConfigScopeVirtualKey
				}
				putWindowed = append(putWindowed, func(store *LocalGovernanceStore) {
					row, windows := limit.windowed(scope, keyID, model, provider, now)
					putLimit(t, store, row, windows...)
					for i, w := range windows {
						used := CounterUsage{Tokens: limit.tokensUsed, Requests: limit.requestsUsed}
						if i < len(limit.costs) {
							used = CounterUsage{Cost: limit.costs[i].used}
						}
						holdCounter(store, CounterKey{WindowID: w.ID}, CounterState{TotalUsage: used, Start: w.CreatedAt.UnixNano()})
					}
				})
				return
			}
			mc := buildModelConfig("limit of "+string(limit.at), model, provider, nil, rateLimit)
			if keyID != "" {
				mc.Scope, mc.ScopeID = configstoreTables.ModelConfigScopeVirtualKey, &keyID
			}
			mc.Budgets = budgets
			cfg.ModelConfigs = append(cfg.ModelConfigs, *mc)
		}
		ownRateLimit := func(owner *configstoreTables.TableTeam) {
			owner.Budgets = budgets
			if rateLimit != nil {
				owner.RateLimitID, owner.RateLimit = &rateLimit.ID, rateLimit
			}
		}
		if slices.Contains([]limitPlace{onProviderRow, onTeam, onOtherTeam, onCustomer}, limit.at) {
			require.False(t, form.hasWindows(limit.at), "%s holds no limit with windows", limit.at)
		}
		switch limit.at {
		case onProviderRow:
			require.LessOrEqual(t, len(budgets), 1, "a provider's row names one budget")
			for i := range budgets {
				providerRow.Budget, providerRow.BudgetID = &budgets[i], &budgets[i].ID
				cfg.Budgets = append(cfg.Budgets, budgets[i])
			}
			if rateLimit != nil {
				providerRow.RateLimit, providerRow.RateLimitID = rateLimit, &rateLimit.ID
			}
		case onProviderModel:
			modelLimit("", limitPlacesModel, &openai)
		case onModel:
			modelLimit("", limitPlacesModel, nil)
		case onProvider:
			modelLimit("", "*", &openai)
		case onEverything:
			modelLimit("", "*", nil)
		case onOtherProvider:
			modelLimit("", "*", &bedrock)
		case onOtherModel:
			modelLimit("", "gpt-4o-mini", nil)
		case onKeyProviderModel:
			modelLimit(limitPlacesKeyID, limitPlacesModel, &openai)
		case onKeyModel:
			modelLimit(limitPlacesKeyID, limitPlacesModel, nil)
		case onKeyProvider:
			modelLimit(limitPlacesKeyID, "*", &openai)
		case onKey:
			modelLimit(limitPlacesKeyID, "*", nil)
		case onKeyOtherProvider:
			modelLimit(limitPlacesKeyID, "*", &bedrock)
		case onKeyOtherProviderModel:
			modelLimit(limitPlacesKeyID, "gpt-4o-mini", &openai)
		case onOtherKey:
			modelLimit("vk-other", "*", nil)
		case onTeam:
			ownRateLimit(team)
		case onOtherTeam:
			ownRateLimit(otherTeam)
		case onCustomer:
			customer.Budgets = budgets
			if rateLimit != nil {
				customer.RateLimitID, customer.RateLimit = &rateLimit.ID, rateLimit
			}
		default:
			t.Fatalf("no limit can be placed on %q", limit.at)
		}
	}

	key := buildVirtualKeyWithProviders(limitPlacesKeyID, limitPlacesKeyValue, "ci", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig(openai, []string{limitPlacesModel, "gpt-4o-mini"})), withAllKeys(buildProviderConfig(bedrock, []string{"*"})),
	})
	key.TeamID = &team.ID
	key.RelayConfigs = []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: key.ID, RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}
	otherKey := buildVirtualKeyWithProviders("vk-other", "sk-bf-limit-places-other", "other", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig(openai, []string{"*"})),
	})
	cfg.Customers = []configstoreTables.TableCustomer{*customer}
	cfg.Teams = []configstoreTables.TableTeam{*team, *otherTeam}
	cfg.VirtualKeys = []configstoreTables.TableVirtualKey{*key, *otherKey}
	cfg.Providers = []configstoreTables.TableProvider{*providerRow}

	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, cfg, nil, fixture)
	require.NoError(t, err)
	for _, put := range putWindowed {
		put(store)
	}
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, providerScopeTestCatalog(t), nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return &limitedGateway{t: t, form: form, plugin: plugin, store: store}
}

// placeUsage is what a place has counted.
type placeUsage struct {
	cost             float64
	tokens, requests int64
}

// usageAt returns what the limit openLimit puts at a place has counted.
func (g *limitedGateway) usageAt(at limitPlace) placeUsage {
	g.t.Helper()
	budgetIDs, rateLimitID := limitIDsAt(at, openLimit(at))
	budget, rateLimit := g.usageOf(at, budgetIDs[0]), g.usageOf(at, rateLimitID)
	return placeUsage{cost: budget.cost, tokens: rateLimit.tokens, requests: rateLimit.requests}
}

// usageOf returns what one budget, rate limit or window of a place has counted.
func (g *limitedGateway) usageOf(at limitPlace, id string) placeUsage {
	g.t.Helper()
	if g.form.hasWindows(at) {
		used := counterOf(g.t, g.store, id, schemas.LimitRef{}).TotalUsage
		return placeUsage{cost: used.Cost, tokens: used.Tokens, requests: used.Requests}
	}
	data := g.store.GetGovernanceData(context.Background())
	if budget := data.Budgets[id]; budget != nil {
		return placeUsage{cost: budget.CurrentUsage}
	}
	rateLimit := data.RateLimits[id]
	require.NotNil(g.t, rateLimit, "%s at %s is held", id, at)
	return placeUsage{tokens: rateLimit.TokenCurrentUsage, requests: rateLimit.RequestCurrentUsage}
}

// requireUsage checks what each place in places has counted.
func (g *limitedGateway) requireUsage(want placeUsage, why string, places ...limitPlace) {
	g.t.Helper()
	for _, at := range places {
		got := g.usageAt(at)
		assert.InDelta(g.t, want.cost, got.cost, 1e-9, "cost at %s: %s", at, why)
		assert.Equal(g.t, want.tokens, got.tokens, "tokens at %s: %s", at, why)
		assert.Equal(g.t, want.requests, got.requests, "requests at %s: %s", at, why)
	}
}

// ask runs a chat request for model on openai up to the provider, and returns its context and what
// refused it, nil when nothing did.
func (g *limitedGateway) ask(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
	g.t.Helper()
	req := providerScopeTestChatRequest(schemas.OpenAI, model)
	require.NoError(g.t, g.plugin.PreRequestHook(ctx, req))
	_, refused, err := g.plugin.PreLLMHook(ctx, req)
	require.NoError(g.t, err)
	if refused == nil {
		return nil
	}
	require.NotNil(g.t, refused.Error, "a refusal answers with an error")
	return refused.Error
}

// answer completes a request ask let through with a priced answer of 1000 tokens, and waits for it to
// be counted.
func (g *limitedGateway) answer(ctx *schemas.BifrostContext, model string) {
	g.t.Helper()
	_, _, err := g.plugin.PostLLMHook(ctx, providerScopeTestResponse(schemas.OpenAI, model), nil)
	require.NoError(g.t, err)
	g.plugin.wg.Wait()
}

// oneRequest is what answer counts at a place that pays for it.
var oneRequest = placeUsage{cost: providerScopeTestOpenAICost, tokens: 1000, requests: 1}

// requireRefusal checks what a caller refused for a spent cap reads: the status of its kind, the type,
// which says which cap it was, and the exact text. The error is labelled for metrics by its status alone.
func requireRefusal(t *testing.T, refused *schemas.BifrostError, spent Decision, message string) {
	t.Helper()
	status, label := 429, schemas.ErrorTypePolicyRateLimited
	if spent == DecisionBudgetExceeded {
		status, label = 402, schemas.ErrorTypePolicyBudgetExceeded
	}
	require.NotNil(t, refused, "the request is refused")
	require.NotNil(t, refused.StatusCode)
	require.NotNil(t, refused.Type)
	require.NotNil(t, refused.Error)
	assert.Equal(t, message, refused.Error.Message)
	assert.Equal(t, status, *refused.StatusCode)
	assert.Equal(t, string(spent), *refused.Type)
	assert.Equal(t, label, refused.ExtraFields.ErrorType)
}

// A spent cap refuses the request at every place, with the status and type of its kind and a text that
// names the place and says how much of the cap is used.
func TestASpentLimitIsRefusedInTheSameWordsAtEveryPlace(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		for _, at := range placesInOrder {
			name := namedInRefusals[at]
			both := spentTokens(at)
			both.requests, both.requestsUsed = schemas.Ptr(int64(5)), 5
			for _, tc := range []struct {
				name    string
				limit   placedLimit
				spent   Decision
				message string
			}{
				{"cost", spentCost(at), DecisionBudgetExceeded, "Budget exceeded: " + name + " budget exceeded: 10.0000 >= 10.0000 dollars"},
				{"tokens", spentTokens(at), DecisionTokenLimited, "Rate limit exceeded: rate limit violated for " + name + ": [token limit exceeded (500/500, resets every 1h)]"},
				{"requests", spentRequests(at), DecisionRequestLimited, "Rate limit exceeded: rate limit violated for " + name + ": [request limit exceeded (5/5, resets every 1h)]"},
				{"tokens and requests", both, DecisionRateLimited, "Rate limit exceeded: rate limit violated for " + name + ": [token limit exceeded (500/500, resets every 1h) request limit exceeded (5/5, resets every 1h)]"},
			} {
				t.Run(string(at)+"/"+tc.name, func(t *testing.T) {
					g := placeLimits(t, form, nil, tc.limit)
					requireRefusal(t, g.ask(resolverCtx(g.store, limitPlacesKeyValue), limitPlacesModel), tc.spent, tc.message)
				})
			}
		}
	})
}

// When several places are spent the refusal names one, always the first in placesInOrder, for a cost cap
// and for a token cap alike.
func TestTheFirstSpentPlaceIsTheOneARefusalNames(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		for kind, spent := range map[string]func(limitPlace) placedLimit{"cost": spentCost, "tokens": spentTokens} {
			for i, first := range placesInOrder {
				t.Run(kind+"/"+string(first), func(t *testing.T) {
					var limits []placedLimit
					for j := len(placesInOrder) - 1; j >= i; j-- {
						limits = append(limits, spent(placesInOrder[j]))
					}
					g := placeLimits(t, form, nil, limits...)
					refused := g.ask(resolverCtx(g.store, limitPlacesKeyValue), limitPlacesModel)
					require.NotNil(t, refused)
					require.NotNil(t, refused.Error)
					assert.Contains(t, refused.Error.Message, " "+namedInRefusals[first]+map[string]string{"cost": " budget exceeded", "tokens": ": ["}[kind])
				})
			}
		}
	})
}

// Any spent token or request cap is reported before any spent cost cap, wherever either sits.
func TestASpentTokenCapIsReportedBeforeASpentCostCap(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		first, last := placesInOrder[0], placesInOrder[len(placesInOrder)-1]
		for _, tc := range []struct{ cost, tokens limitPlace }{{first, last}, {last, first}, {onKey, onKeyProvider}, {onTeam, onKey}} {
			t.Run(fmt.Sprintf("cost at %s, tokens at %s", tc.cost, tc.tokens), func(t *testing.T) {
				g := placeLimits(t, form, nil, spentCost(tc.cost), spentTokens(tc.tokens))
				requireRefusal(t, g.ask(resolverCtx(g.store, limitPlacesKeyValue), limitPlacesModel), DecisionTokenLimited,
					"Rate limit exceeded: rate limit violated for "+namedInRefusals[tc.tokens]+": [token limit exceeded (500/500, resets every 1h)]")
			})
		}
	})
}

// Two spent cost caps of one place are told apart by age: the one made first is named, whichever period
// it has, and the lower ID when both were made at once.
func TestTheOlderOfTwoSpentCostCapsIsNamed(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		older, newer := time.Now().Add(-2*time.Hour).Truncate(time.Second), time.Now().Add(-time.Hour).Truncate(time.Second)
		day := func(id string, created time.Time) placedCost {
			return placedCost{id: id, cap: 10, used: 11, reset: "1d", created: created}
		}
		month := func(id string, created time.Time) placedCost {
			return placedCost{id: id, cap: 100, used: 101, reset: "1M", created: created}
		}
		const dayText, monthText = "11.0000 >= 10.0000", "101.0000 >= 100.0000"
		for _, tc := range []struct {
			name  string
			costs []placedCost
			want  string
		}{
			{"the day made first", []placedCost{month("a", newer), day("b", older)}, dayText},
			{"the month made first", []placedCost{day("a", newer), month("b", older)}, monthText},
			{"made at once, the day with the lower ID", []placedCost{month("b", older), day("a", older)}, dayText},
			{"made at once, the month with the lower ID", []placedCost{day("b", older), month("a", older)}, monthText},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, at := range []limitPlace{onKey, onProvider} {
					g := placeLimits(t, form, nil, placedLimit{at: at, costs: tc.costs})
					requireRefusal(t, g.ask(resolverCtx(g.store, limitPlacesKeyValue), limitPlacesModel), DecisionBudgetExceeded,
						"Budget exceeded: "+namedInRefusals[at]+" budget exceeded: "+tc.want+" dollars")
				}
			})
		}
	})
}

// One request charges its cost, its tokens and itself once at every place it answers to, and nothing
// anywhere else.
func TestOneRequestIsChargedOnceAtEveryPlaceItAnswersTo(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		g := placeLimits(t, form, nil, openLimits(append(append([]limitPlace{}, placesInOrder...), unrelatedPlaces...)...)...)
		ctx := resolverCtx(g.store, limitPlacesKeyValue)
		require.Nil(t, g.ask(ctx, limitPlacesModel))
		g.answer(ctx, limitPlacesModel)
		g.requireUsage(oneRequest, "one request answers to it", placesInOrder...)
		g.requireUsage(placeUsage{}, "the request has nothing to do with it", unrelatedPlaces...)
	})
}

// Every cost cap of a place is charged by the one request, whatever its period.
func TestOneRequestIsChargedToEveryCostCapOfAPlace(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		g := placeLimits(t, form, nil, placedLimit{at: onKey, costs: []placedCost{{id: "day", cap: 10, reset: "1d"}, {id: "month", cap: 100, reset: "1M"}}})
		ctx := resolverCtx(g.store, limitPlacesKeyValue)
		require.Nil(t, g.ask(ctx, limitPlacesModel))
		g.answer(ctx, limitPlacesModel)
		for _, id := range []string{"day", "month"} {
			assert.InDelta(t, providerScopeTestOpenAICost, g.usageOf(onKey, id).cost, 1e-9, id)
		}
	})
}

// A request naming an alias of a provider key answers to the limits of the model the alias stands for,
// the deployment's and the key's, and is charged there once.
func TestAnAliasedRequestAnswersToTheLimitsOfTheModelItRuns(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		fixture := func() *liveFixture {
			return &liveFixture{
				configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}},
				providerKeys: map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {
					{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best": {ModelID: limitPlacesModel}}},
				}},
			}
		}
		t.Run("charged", func(t *testing.T) {
			g := placeLimits(t, form, fixture(), openLimits(append(append([]limitPlace{}, placesInOrder...), onOtherModel, onKeyOtherProviderModel)...)...)
			ctx := presentCtx(limitPlacesKeyValue)
			require.Nil(t, g.ask(ctx, "best"))
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "k1")
			resp := providerScopeTestResponse(schemas.OpenAI, limitPlacesModel)
			resp.ChatResponse.ExtraFields.OriginalModelRequested = "best"
			resp.ChatResponse.ExtraFields.ResolvedModelUsed = limitPlacesModel
			_, _, err := g.plugin.PostLLMHook(ctx, resp, nil)
			require.NoError(t, err)
			g.plugin.wg.Wait()
			g.requireUsage(oneRequest, "the alias runs this model", placesInOrder...)
			g.requireUsage(placeUsage{}, "the alias runs another model", onOtherModel, onKeyOtherProviderModel)
		})
		for _, at := range []limitPlace{onProviderModel, onModel, onKeyProviderModel, onKeyModel} {
			t.Run("refused at "+string(at), func(t *testing.T) {
				g := placeLimits(t, form, fixture(), spentCost(at))
				requireRefusal(t, g.ask(presentCtx(limitPlacesKeyValue), "best"), DecisionBudgetExceeded,
					"Budget exceeded: "+namedInRefusals[at]+" budget exceeded: 10.0000 >= 10.0000 dollars")
			})
		}
	})
}

// A request marked as not counting for its key still counts for the deployment's own limits, and for
// nothing the key or its owners hold.
func TestARequestNotCountedForItsKeyStillCountsForTheDeployment(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		g := placeLimits(t, form, nil, openLimits(placesInOrder...)...)
		ctx := resolverCtx(g.store, limitPlacesKeyValue)
		ctx.SetValue(schemas.BifrostContextKeySkipVirtualKeyUsageTracking, true)
		require.Nil(t, g.ask(ctx, limitPlacesModel))
		g.answer(ctx, limitPlacesModel)
		g.requireUsage(oneRequest, "the deployment pays whoever asks", onProviderRow, onProviderModel, onModel, onProvider, onEverything)
		g.requireUsage(placeUsage{}, "the key's side is not counted", onTeam, onCustomer, onKeyProviderModel, onKeyModel, onKeyProvider, onKey)
	})
}

// Routing leaves out a provider whose own limit is spent, wherever that limit is set, and keeps one held
// back only by a limit on every provider: no other candidate would be better off.
func TestRoutingLeavesOutAProviderOnlyForALimitOfItsOwn(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		leavesOut := map[limitPlace]bool{onProviderRow: true, onProviderModel: true, onProvider: true, onKeyProviderModel: true, onKeyProvider: true}
		for _, at := range placesInOrder {
			for kind, spent := range map[string]struct {
				limit placedLimit
				want  Decision
			}{
				"cost":     {spentCost(at), DecisionBudgetExceeded},
				"tokens":   {spentTokens(at), DecisionTokenLimited},
				"requests": {spentRequests(at), DecisionRequestLimited},
			} {
				t.Run(string(at)+"/"+kind, func(t *testing.T) {
					g := placeLimits(t, form, nil, spent.limit)
					ctx := resolverCtx(g.store, limitPlacesKeyValue)
					decision, err := g.store.CheckProviderCandidateExclusion(ctx, ctx.Grant().Access(), schemas.ProviderCandidate{Provider: string(schemas.OpenAI)}, limitPlacesModel)
					if leavesOut[at] {
						require.Error(t, err)
						assert.Equal(t, spent.want, decision)
					} else {
						require.NoError(t, err)
						assert.Equal(t, DecisionAllow, decision)
					}
					decision, err = g.store.CheckProviderCandidateExclusion(ctx, ctx.Grant().Access(), schemas.ProviderCandidate{Provider: string(schemas.Bedrock)}, limitPlacesModel)
					require.NoError(t, err, "bedrock has no spent limit of its own")
					assert.Equal(t, DecisionAllow, decision)
				})
			}
		}
	})
}

// reportJob settles a job the key ran, charged at its create to the places in charged, that used
// limitPlacesModel and gpt-4o-mini.
func (g *limitedGateway) reportJob(charged ...limitPlace) {
	g.t.Helper()
	report := jobaccounting.UsageReport{
		RequestID: limitPlacesJobRunner, Provider: schemas.OpenAI, VirtualKeyID: limitPlacesKeyID, Cost: 3, TokensUsed: 300,
		ModelUsage: []jobaccounting.ModelUsage{{Model: limitPlacesModel, Cost: 2, TokensUsed: 200}, {Model: "gpt-4o-mini", Cost: 1, TokensUsed: 100}},
	}
	for _, at := range charged {
		if g.form.hasWindows(at) {
			report.LimitRefs = append(report.LimitRefs, schemas.LimitRef{ID: "limit of " + string(at)})
			continue
		}
		budgetIDs, rateLimitID := limitIDsAt(at, openLimit(at))
		report.BudgetIDs = append(report.BudgetIDs, budgetIDs...)
		report.RateLimitIDs = append(report.RateLimitIDs, rateLimitID)
	}
	require.NoError(g.t, g.plugin.ReportUsage(context.Background(), report))
}

// A batch job's settlement charges the whole job where its create was charged and each model's share, as one
// request, at that model's limits, and a second settlement of the same job charges nothing.
func TestABatchSettlementChargesEachModelsLimitsItsShareOnce(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		g := placeLimits(t, form, nil, openLimits(append(append([]limitPlace{}, placesInOrder...), onOtherModel, onKeyOtherProviderModel, onOtherKey, onOtherProvider)...)...)
		atCreate := []limitPlace{onProviderRow, onProvider, onEverything, onTeam, onCustomer, onKeyProvider, onKey}
		for range 2 {
			g.reportJob(atCreate...)
			g.requireUsage(placeUsage{cost: 3, tokens: 300, requests: 1}, "the create named it, so it takes the whole job", atCreate...)
			g.requireUsage(placeUsage{cost: 2, tokens: 200, requests: 1}, "gpt-4o's share", onProviderModel, onModel, onKeyProviderModel, onKeyModel)
			g.requireUsage(placeUsage{cost: 1, tokens: 100, requests: 1}, "gpt-4o-mini's share", onOtherModel, onKeyOtherProviderModel)
			g.requireUsage(placeUsage{}, "not this job's", onOtherKey, onOtherProvider)
		}
	})
}

// A relay call runs no model on no provider, so it answers to the limits on everything and to those of
// the key's owners, and to no limit of a provider or a model.
func TestARelayCallAnswersOnlyToLimitsOnEverything(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		answersTo := []limitPlace{onEverything, onTeam, onCustomer, onKey}
		never := []limitPlace{onProviderRow, onProviderModel, onModel, onProvider, onKeyProviderModel, onKeyModel, onKeyProvider}
		call := func(g *limitedGateway) (*schemas.BifrostContext, *schemas.BifrostError) {
			ctx := a2aVKCtx(limitPlacesKeyValue)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "relay-call")
			_, refused, err := g.plugin.PreRelayHook(ctx, endpointReq("tavily"))
			require.NoError(t, err)
			if refused == nil {
				return ctx, nil
			}
			return ctx, refused.Error
		}
		t.Run("charged", func(t *testing.T) {
			g := placeLimits(t, form, nil, openLimits(placesInOrder...)...)
			ctx, refused := call(g)
			require.Nil(t, refused)
			_, _, err := g.plugin.PostRelayHook(ctx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Usage: &schemas.RelayUsage{Cost: 0.25}}, nil)
			require.NoError(t, err)
			g.plugin.wg.Wait()
			g.requireUsage(placeUsage{cost: 0.25, requests: 1}, "the call answers to it", answersTo...)
			g.requireUsage(placeUsage{}, "the call runs no model", never...)
		})
		for _, at := range answersTo {
			t.Run("refused at "+string(at), func(t *testing.T) {
				_, refused := call(placeLimits(t, form, nil, spentCost(at)))
				requireRefusal(t, refused, DecisionBudgetExceeded, "Budget exceeded: "+namedInRefusals[at]+" budget exceeded: 10.0000 >= 10.0000 dollars")
			})
		}
		t.Run("not refused by a model's or a provider's limit", func(t *testing.T) {
			var spent []placedLimit
			for _, at := range never {
				spent = append(spent, spentCost(at))
			}
			_, refused := call(placeLimits(t, form, nil, spent...))
			require.Nil(t, refused)
		})
	})
}

// A job's settlement charges a limit its create did not name, one made since then, what each of the job's
// models used, a limit on every model included.
func TestABatchSettlementChargesALimitMadeAfterItsCreate(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		places := []limitPlace{onProvider, onEverything, onKeyProvider, onKey}
		g := placeLimits(t, form, nil, openLimits(places...)...)
		for range 2 {
			g.reportJob()
			g.requireUsage(placeUsage{cost: 3, tokens: 300, requests: 2}, "each of the two models' shares", places...)
		}
	})
}

// A request with no key answers to the deployment's own limits alone, checked and charged.
func TestARequestWithNoKeyAnswersToTheDeploymentsLimits(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		deployments := []limitPlace{onProviderRow, onProviderModel, onModel, onProvider, onEverything}
		g := placeLimits(t, form, nil, openLimits(placesInOrder...)...)
		ctx := emptyCtx()
		require.Nil(t, g.ask(ctx, limitPlacesModel))
		g.answer(ctx, limitPlacesModel)
		g.requireUsage(oneRequest, "the deployment pays whoever asks", deployments...)
		g.requireUsage(placeUsage{}, "no key asked", onTeam, onCustomer, onKeyProviderModel, onKeyModel, onKeyProvider, onKey)
		for _, at := range deployments {
			requireRefusal(t, placeLimits(t, form, nil, spentCost(at)).ask(emptyCtx(), limitPlacesModel), DecisionBudgetExceeded,
				"Budget exceeded: "+namedInRefusals[at]+" budget exceeded: 10.0000 >= 10.0000 dollars")
		}
	})
}

// A request whose limits were never gathered is still held to the deployment's own.
func TestARequestWithNoGatheredLimitsIsHeldToTheDeployments(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		for _, at := range []limitPlace{onProviderRow, onProviderModel, onModel, onProvider, onEverything} {
			g := placeLimits(t, form, nil, spentTokens(at))
			refused := g.plugin.resolver.evaluateLimits(emptyCtx(), &EvaluationRequest{Provider: schemas.OpenAI, Model: limitPlacesModel}, nil)
			require.NotNil(t, refused, at)
			assert.Equal(t, DecisionTokenLimited, refused.Decision, at)
			assert.Contains(t, refused.Reason, namedInRefusals[at]+": [")
		}
	})
}

// Every lookup of one owner's limits returns the ones it has in either form.
func TestEveryLookupReturnsLimitsOfEitherForm(t *testing.T) {
	inEveryForm(t, func(t *testing.T, form limitForm) {
		g := placeLimits(t, form, nil, openLimits(placesInOrder...)...)
		ctx := resolverCtx(g.store, limitPlacesKeyValue)
		key := ctx.Grant().Access().PermitsForModel("openai", limitPlacesModel)[0]
		found := func(budgets, rateLimits, limits []schemas.Limit) (places []limitPlace) {
			for _, at := range placesInOrder {
				budgetIDs, rateLimitID := limitIDsAt(at, openLimit(at))
				holds := func(list []schemas.Limit, id string) bool {
					return slices.ContainsFunc(list, func(l schemas.Limit) bool { return l.ID == id })
				}
				inWindows := holds(limits, "limit of "+string(at))
				require.Equal(t, holds(budgets, budgetIDs[0]), holds(rateLimits, rateLimitID), at)
				require.False(t, inWindows && holds(budgets, budgetIDs[0]), at)
				if inWindows || holds(budgets, budgetIDs[0]) {
					require.Equal(t, form.hasWindows(at), inWindows, at)
					places = append(places, at)
				}
			}
			return places
		}
		const provider, model, scope = schemas.OpenAI, limitPlacesModel, configstoreTables.ModelConfigScopeVirtualKey
		keys := []limitPlace{onKeyProviderModel, onKeyModel, onKeyProvider, onKey}
		assert.Equal(t, []limitPlace{onProviderRow}, found(g.store.GlobalProviderLimits(ctx, provider)))
		assert.Equal(t, []limitPlace{onProviderModel, onModel, onProvider, onEverything}, found(g.store.GlobalModelLimits(ctx, provider, model)))
		assert.Equal(t, []limitPlace{onTeam, onCustomer}, found(g.store.OwnerLimits(ctx, key)))
		assert.Equal(t, keys, found(g.store.PermitModelLimits(ctx, key, provider, model)))
		assert.Equal(t, keys, found(g.store.ScopedModelLimits(ctx, scope, limitPlacesKeyID, grant.LimitOwnerVirtualKeyModelConfig, provider, model)))
		assert.Equal(t, []limitPlace{onProviderModel, onProvider}, found(g.store.ProviderScopedModelLimits(ctx, nil, provider, model)))
		assert.Equal(t, []limitPlace{onKeyProviderModel, onKeyProvider}, found(g.store.ProviderScopedModelLimits(ctx, key, provider, model)))
		assert.Equal(t, []limitPlace{onKeyProviderModel, onKeyProvider}, found(g.store.ProviderScopedModelLimitsInScope(ctx, scope, limitPlacesKeyID, grant.LimitOwnerVirtualKeyModelConfig, provider, model)))
	})
}

// The windowed limits of an access profile are kept under the profile's ID, while its permit carries the ID
// of whoever holds it, so a lookup by the permit returns none, not those of a profile with the same number.
func TestAProfilesPermitFindsNoLimitWithWindows(t *testing.T) {
	g := placeLimits(t, limitForms[0], nil)
	for _, kind := range []grant.PermitType{grant.PermitAccessProfile, grant.PermitTeamAccessProfile} {
		permit := permitWithProviders(kind, "7", "held", "openai")
		putPlaced(t, g.store, "of profile 7", modelConfigScopeFor(permit.Type()), "7", "openai", "*")
		_, _, limits := g.store.PermitModelLimits(emptyCtx(), permit, schemas.OpenAI, limitPlacesModel)
		assert.Empty(t, limits, kind)
		_, _, limits = g.store.ProviderScopedModelLimits(emptyCtx(), permit, schemas.OpenAI, limitPlacesModel)
		assert.Empty(t, limits, kind)
	}
}

// A limit with windows names its caps in one order: the tokens before the requests, and of each the window
// made first, whatever its ID.
func TestALimitNamesItsCapsInTheOrderTheyWereMade(t *testing.T) {
	g := placeLimits(t, limitForms[1], nil)
	now := time.Now()
	window := func(id, reset string, tokens, requests *int64, age time.Duration) configstoreTables.TableLimitWindow {
		return configstoreTables.TableLimitWindow{ID: id, ResetPeriod: reset, MaxTokens: tokens, MaxRequests: requests, CreatedAt: now.Add(-age)}
	}
	none := schemas.Ptr(int64(0))
	putLimit(t, g.store, configstoreTables.TableLimit{ID: "caps", Scope: configstoreTables.ModelConfigScopeGlobal},
		window("a", "1M", none, nil, time.Minute), window("b", "1d", nil, none, 3*time.Minute), window("c", "1h", none, none, 2*time.Minute))
	_, err := g.store.CheckLimits(emptyCtx(), limitsFor(schemas.LimitRef{ID: "caps"}), nil)
	require.EqualError(t, err, "rate limit violated for : [token limit exceeded (0/0, resets every 1h) token limit exceeded (0/0, resets every 1M)"+
		" request limit exceeded (0/0, resets every 1d) request limit exceeded (0/0, resets every 1h)]")
}
