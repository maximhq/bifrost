package governance

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests state which team and which customer a request of a key answers to. What their limits refuse
// and charge once they are answered to is in limitbehaviour_test.go. How a limit is stored is known to
// newOrganizationGateway, useLimit and spentAt alone.

// organizationOwner is a team or a customer with a limit.
type organizationOwner string

const (
	teamML         organizationOwner = "team ml"
	teamSolo       organizationOwner = "team solo"
	customerAcme   organizationOwner = "customer acme"
	customerGlobex organizationOwner = "customer globex"
)

// organizationOwners lists every owner newOrganizationGateway can limit.
var organizationOwners = []organizationOwner{teamML, teamSolo, customerAcme, customerGlobex}

// organizationKeys lists the keys of the deployment by what owns them, each with the owners it answers to.
// Team ml belongs to customer acme and team solo to none.
var organizationKeys = []struct {
	name, team, customer string
	answersTo            []organizationOwner
}{
	{"a team's", "ml", "", []organizationOwner{teamML, customerAcme}},
	{"another of the team's", "ml", "", []organizationOwner{teamML, customerAcme}},
	{"a customer's", "", "globex", []organizationOwner{customerGlobex}},
	{"a team's and another customer's", "ml", "globex", []organizationOwner{teamML, customerGlobex}},
	{"of a team without a customer", "solo", "", []organizationOwner{teamSolo}},
	{"nobody's", "", "", nil},
}

// newOrganizationGateway builds the deployment with a day's cost cap of $10 and an hour's token cap of
// 100000 on every owner. The cost cap of the spent owners is used up.
func newOrganizationGateway(t *testing.T, spent ...organizationOwner) *limitedGateway {
	t.Helper()
	now, hour := time.Now(), "1h"
	cfg := &configstore.GovernanceConfig{Providers: []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", nil, nil)}}
	limit := func(owner organizationOwner) ([]configstoreTables.TableBudget, *configstoreTables.TableRateLimit) {
		budget := configstoreTables.TableBudget{ID: "budget of " + string(owner), MaxLimit: 10, ResetDuration: "1d", LastReset: now, CreatedAt: now}
		if slices.Contains(spent, owner) {
			budget.CurrentUsage = 10
		}
		rateLimit := configstoreTables.TableRateLimit{ID: "rate limit of " + string(owner), TokenMaxLimit: schemas.Ptr(int64(100_000)), TokenResetDuration: &hour, TokenLastReset: now}
		cfg.RateLimits = append(cfg.RateLimits, rateLimit)
		return []configstoreTables.TableBudget{budget}, &rateLimit
	}
	for id, owner := range map[string]organizationOwner{"acme": customerAcme, "globex": customerGlobex} {
		customer := buildCustomer(id, id, nil)
		customer.Budgets, customer.RateLimit = limit(owner)
		customer.RateLimitID = &customer.RateLimit.ID
		cfg.Customers = append(cfg.Customers, *customer)
	}
	for id, owner := range map[string]organizationOwner{"ml": teamML, "solo": teamSolo} {
		team := buildTeam(id, id, nil)
		team.Budgets, team.RateLimit = limit(owner)
		team.RateLimitID = &team.RateLimit.ID
		if owner == teamML {
			team.CustomerID = schemas.Ptr("acme")
		}
		cfg.Teams = append(cfg.Teams, *team)
	}
	for _, k := range organizationKeys {
		key := buildVirtualKeyWithProviders(k.name, organizationKeyValue(k.name), k.name, []configstoreTables.TableVirtualKeyProviderConfig{
			withAllKeys(buildProviderConfig("openai", []string{"*"})),
		})
		if k.team != "" {
			key.TeamID = schemas.Ptr(k.team)
		}
		if k.customer != "" {
			key.CustomerID = schemas.Ptr(k.customer)
		}
		cfg.VirtualKeys = append(cfg.VirtualKeys, *key)
	}
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, cfg, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, providerScopeTestCatalog(t), nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return &limitedGateway{t: t, plugin: plugin, store: store}
}

// organizationKeyValue is the value a request presents for one of organizationKeys.
func organizationKeyValue(name string) string { return "sk-bf-organization " + name }

// useLimit counts a cost and tokens on an owner's limit.
func useLimit(g *limitedGateway, owner organizationOwner, cost float64, tokens int64) {
	g.t.Helper()
	ctx := context.Background()
	if teamID, isTeam := strings.CutPrefix(string(owner), "team "); isTeam {
		g.store.ChargeLimits(ctx, g.store.TeamLimits(teamID), CounterUsage{Cost: cost, Tokens: tokens})
		return
	}
	require.NoError(g.t, g.store.BumpBudgetUsage(ctx, "budget of "+string(owner), cost))
	require.NoError(g.t, g.store.BumpRateLimitUsage(ctx, "rate limit of "+string(owner), tokens, true, false))
}

// spentAt returns what an owner's limit has counted.
func spentAt(g *limitedGateway, owner organizationOwner) placeUsage {
	g.t.Helper()
	data := limitsShown(g.t, g.store)
	budget, rateLimit := data.Budgets["budget of "+string(owner)], data.RateLimits["rate limit of "+string(owner)]
	require.NotNil(g.t, budget, "%s is limited", owner)
	require.NotNil(g.t, rateLimit, "%s is limited", owner)
	return placeUsage{cost: budget.CurrentUsage, tokens: rateLimit.TokenCurrentUsage}
}

// A request answers to its key's team, and to the customer the key names, or its team's when it names
// none. Each of them counts it once and refuses it when spent, and no other does either.
func TestARequestAnswersToItsKeysTeamAndOneCustomer(t *testing.T) {
	for _, key := range organizationKeys {
		t.Run(key.name, func(t *testing.T) {
			g := newOrganizationGateway(t)
			ctx := resolverCtx(g.store, organizationKeyValue(key.name))
			require.Nil(t, g.ask(ctx, limitPlacesModel))
			g.answer(ctx, limitPlacesModel)
			for _, owner := range organizationOwners {
				want := placeUsage{}
				if slices.Contains(key.answersTo, owner) {
					want = placeUsage{cost: providerScopeTestOpenAICost, tokens: 1000}
				}
				got := spentAt(g, owner)
				assert.InDelta(t, want.cost, got.cost, 1e-9, "cost of %s", owner)
				assert.Equal(t, want.tokens, got.tokens, "tokens of %s", owner)
			}
			for _, owner := range organizationOwners {
				g := newOrganizationGateway(t, owner)
				refused := g.ask(resolverCtx(g.store, organizationKeyValue(key.name)), limitPlacesModel)
				if !slices.Contains(key.answersTo, owner) {
					require.Nil(t, refused, "%s is not asked", owner)
					continue
				}
				requireRefusal(t, refused, DecisionBudgetExceeded, "Budget exceeded: "+string(owner)+" budget exceeded: 10.0000 >= 10.0000 dollars")
			}
		})
	}
}

// Keys of one team spend one limit: what one used is gone for the others.
func TestKeysOfOneTeamSpendOneLimit(t *testing.T) {
	g := newOrganizationGateway(t)
	useLimit(g, teamML, 0, 99_500)
	first := resolverCtx(g.store, organizationKeyValue("a team's"))
	require.Nil(t, g.ask(first, limitPlacesModel))
	g.answer(first, limitPlacesModel)
	requireRefusal(t, g.ask(resolverCtx(g.store, organizationKeyValue("another of the team's")), limitPlacesModel), DecisionTokenLimited,
		"Rate limit exceeded: rate limit violated for team ml: [token limit exceeded (100500/100000, resets every 1h)]")
	require.Nil(t, g.ask(resolverCtx(g.store, organizationKeyValue("of a team without a customer")), limitPlacesModel))
}

// A request scoped to a customer other than its team's leaves the team's customer out, neither charged nor
// asked. The team still answers, and so does a customer the key itself names.
func TestARequestScopedToAnotherCustomerLeavesOutTheTeamsCustomer(t *testing.T) {
	for _, tc := range []struct {
		key, scope string
		answersTo  []organizationOwner
	}{
		{"a team's", "acme", []organizationOwner{teamML, customerAcme}},
		{"a team's", "globex", []organizationOwner{teamML}},
		{"a customer's", "acme", []organizationOwner{customerGlobex}},
	} {
		t.Run(tc.key+" scoped to "+tc.scope, func(t *testing.T) {
			for _, owner := range organizationOwners {
				g := newOrganizationGateway(t, owner)
				ctx := resolverCtx(g.store, organizationKeyValue(tc.key))
				ctx.SetValue(schemas.BifrostContextKeyGovernanceScopedCustomerID, tc.scope)
				refused := g.ask(ctx, limitPlacesModel)
				assert.Equal(t, slices.Contains(tc.answersTo, owner), refused != nil, "%s", owner)
			}
		})
	}
}

// Routing rules read a team's and a customer's use as they read the key's: the fullest limit counts.
func TestRoutingRulesReadTheFullestTeamOrCustomerLimit(t *testing.T) {
	for _, owner := range []organizationOwner{teamML, customerAcme} {
		t.Run(string(owner), func(t *testing.T) {
			g := newOrganizationGateway(t)
			useLimit(g, owner, 6, 30_000)
			ctx := resolverCtx(g.store, organizationKeyValue("a team's"))
			status := g.store.GetBudgetAndRateLimitStatus(ctx, schemas.OpenAI, limitPlacesModel, nil, nil, nil)
			assert.InDelta(t, 60, status.BudgetPercentUsed, 1e-9)
			assert.InDelta(t, 30, status.RateLimitTokenPercentUsed, 1e-9)
		})
	}
}
