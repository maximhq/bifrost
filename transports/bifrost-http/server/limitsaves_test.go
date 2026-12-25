package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// These tests state what saving a limit through its owner's route does to the limit and its usage:
// what a save keeps, clears, carries over and refuses, and what a delete leaves behind. How a request
// names a limit, how an answer shows it and how it is stored are known to sentLimit, shownLimits,
// spend and limitsLeft alone.

// sentCap is one cost cap in a request: dollars per period, naming the stored cap it edits when id is
// set.
type sentCap struct {
	id     string
	cost   float64
	period string
}

// sentLimit renders the fields a request sends for a limit. Nil caps or tokens are left out of the
// request; empty caps, and zero tokens, clear what is stored.
func sentLimit(caps []sentCap, tokens *int) string {
	var fields []string
	if caps != nil {
		list := make([]string, 0, len(caps))
		for _, c := range caps {
			id := ""
			if c.id != "" {
				id = `"id":"` + c.id + `",`
			}
			list = append(list, fmt.Sprintf(`{%s"max_limit":%v,"reset_duration":%q}`, id, c.cost, c.period))
		}
		fields = append(fields, `"budgets":[`+strings.Join(list, ",")+`]`)
	}
	switch {
	case tokens == nil:
	case *tokens == 0:
		fields = append(fields, `"rate_limit":{}`)
	default:
		fields = append(fields, fmt.Sprintf(`"rate_limit":{"token_max_limit":%d,"token_reset_duration":"1h"}`, *tokens))
	}
	return strings.Join(fields, ",")
}

// shownCap is one cap an answer shows.
type shownCap struct {
	id    string
	cap   float64
	usage float64
}

// shownLimit is the limit an answer shows on one owner: its cost caps by period, and its token and
// request caps, nil when it has none.
type shownLimit struct {
	costs    map[string]shownCap
	tokens   *shownCap
	requests *shownCap
}

// limitInAnswer is how an answer shows a limit on the object that owns it.
type limitInAnswer struct {
	Budgets   []configstoreTables.TableBudget   `json:"budgets"`
	RateLimit *configstoreTables.TableRateLimit `json:"rate_limit"`
}

// shown reads the limit out of an answer.
func (l limitInAnswer) shown() shownLimit {
	out := shownLimit{costs: map[string]shownCap{}}
	for _, b := range l.Budgets {
		out.costs[b.ResetDuration] = shownCap{id: b.ID, cap: b.MaxLimit, usage: b.CurrentUsage}
	}
	if l.RateLimit != nil && l.RateLimit.TokenMaxLimit != nil {
		out.tokens = &shownCap{id: l.RateLimit.ID, cap: float64(*l.RateLimit.TokenMaxLimit), usage: float64(l.RateLimit.TokenCurrentUsage)}
	}
	if l.RateLimit != nil && l.RateLimit.RequestMaxLimit != nil {
		out.requests = &shownCap{id: l.RateLimit.ID, cap: float64(*l.RateLimit.RequestMaxLimit), usage: float64(l.RateLimit.RequestCurrentUsage)}
	}
	return out
}

// shownKey is a virtual key as its route shows it, with the limits it holds.
type shownKey struct {
	limitInAnswer
	ProviderConfigs []struct {
		limitInAnswer
		ID           uint   `json:"id"`
		Provider     string `json:"provider"`
		ModelBudgets []struct {
			limitInAnswer
			ModelName string `json:"model_name"`
		} `json:"model_budgets"`
	} `json:"provider_configs"`
}

// limitSaves is a server with openai and bedrock, whose governance routes a test calls.
type limitSaves struct {
	t      *testing.T
	server *BifrostHTTPServer
	gs     *governance.LocalGovernanceStore
	routes *router.Router
}

// newLimitSaves starts a server holding no limits.
func newLimitSaves(t *testing.T) *limitSaves {
	t.Helper()
	server, gs := governedServer(t)
	libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
	libtest.SetProvider(t, server.Config, schemas.Bedrock, configstore.ProviderConfig{}, nil)
	return &limitSaves{t: t, server: server, gs: gs, routes: limitOwnerRouter(t, server, gs)}
}

// call sends one request to the governance routes.
func (s *limitSaves) call(method, path, body string) (int, string) {
	return callGovernanceRoute(s.routes, method, "/api/governance/"+path, body)
}

// must sends one request that has to succeed and returns its answer.
func (s *limitSaves) must(method, path, body string) string {
	s.t.Helper()
	status, answer := s.call(method, path, body)
	require.Equal(s.t, fasthttp.StatusOK, status, "%s %s %s: %s", method, path, body, answer)
	return answer
}

// under decodes what an answer shows under key.
func under[T any](t *testing.T, answer, key string) T {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(answer), &doc), answer)
	var out T
	require.NoError(t, json.Unmarshal(doc[key], &out), answer)
	return out
}

// key reads a virtual key.
func (s *limitSaves) key(id string) shownKey {
	s.t.Helper()
	return under[shownKey](s.t, s.must(fasthttp.MethodGet, "virtual-keys/"+id, ""), "virtual_key")
}

// keyLimit reads the limit a key holds: its own for an empty provider, one of its providers' for an
// empty model, and one model's of that provider otherwise.
func (s *limitSaves) keyLimit(id, provider, model string) shownLimit {
	s.t.Helper()
	key := s.key(id)
	if provider == "" {
		return key.shown()
	}
	for _, pc := range key.ProviderConfigs {
		if pc.Provider != provider {
			continue
		}
		if model == "" {
			return pc.shown()
		}
		for _, mb := range pc.ModelBudgets {
			if mb.ModelName == model {
				return mb.shown()
			}
		}
	}
	return shownLimit{costs: map[string]shownCap{}}
}

// spend sets the usage of every cap of a shown limit, in memory as requests count it and in the database
// as the periodic save writes it.
func (s *limitSaves) spend(limit shownLimit, cost float64, tokens int64) {
	s.t.Helper()
	ctx := context.Background()
	db := s.server.Config.ConfigStore.DB()
	for _, c := range limit.costs {
		if countOnLimit(s.gs, []string{c.id}, governance.CounterUsage{Cost: cost - c.usage}) {
			s.saveCounter(c.id)
			continue
		}
		require.NoError(s.t, s.gs.BumpBudgetUsage(ctx, c.id, cost-c.usage))
		require.NoError(s.t, db.Model(&configstoreTables.TableBudget{}).Where("id = ?", c.id).UpdateColumn("current_usage", cost).Error)
	}
	if limit.tokens != nil {
		if windows := limitWindowIDs(s.gs, limit.tokens.id); countOnLimit(s.gs, windows, governance.CounterUsage{Tokens: tokens - int64(limit.tokens.usage)}) {
			for _, id := range windows {
				s.saveCounter(id)
			}
			return
		}
		require.NoError(s.t, s.gs.BumpRateLimitUsage(ctx, limit.tokens.id, tokens-int64(limit.tokens.usage), true, false))
		require.NoError(s.t, db.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", limit.tokens.id).UpdateColumn("token_current_usage", tokens).Error)
	}
}

// saveCounter writes what memory counts for a window's owner, as the periodic save does.
func (s *limitSaves) saveCounter(windowID string) {
	s.t.Helper()
	st, ok := s.gs.LimitCounter(governance.CounterKey{WindowID: windowID})
	require.True(s.t, ok)
	require.NoError(s.t, s.server.Config.ConfigStore.DB().Clauses(clause.OnConflict{UpdateAll: true}).Create(&configstoreTables.TableLimitCounter{
		WindowID: windowID, Cost: st.TotalUsage.Cost, Tokens: st.TotalUsage.Tokens, Requests: st.TotalUsage.Requests, WindowStart: schemas.Ptr(time.Unix(0, st.Start).UTC()),
	}).Error)
}

// limitsLeft names every cap held in memory and every cap stored, sorted. Both lists are the same when
// memory follows the database.
func (s *limitSaves) limitsLeft() []string {
	s.t.Helper()
	data := s.gs.GetGovernanceData(context.Background())
	held := []string{}
	for id := range data.Budgets {
		held = append(held, id)
	}
	for id := range data.RateLimits {
		held = append(held, id)
	}
	s.server.Config.LiveStore.Collections.Limits.Range(func(limit *registry.Limit) bool {
		_, windows := s.gs.LimitUse(schemas.LimitRef{ID: limit.ID}, nil)
		uses := make([]configstoreTables.LimitWindowUse, len(windows))
		for i, w := range windows {
			uses[i].TableLimitWindow = w.TableLimitWindow
		}
		shown := configstoreTables.V2FromLimit(&limit.TableLimit, uses)
		for i := range shown.Budgets {
			held = append(held, shown.Budgets[i].ID)
		}
		if shown.RateLimit != nil {
			held = append(held, shown.RateLimit.ID)
		}
		return true
	})
	slices.Sort(held)
	budgets, err := s.server.Config.ConfigStore.GetBudgets(context.Background())
	require.NoError(s.t, err)
	rateLimits, err := s.server.Config.ConfigStore.GetRateLimits(context.Background())
	require.NoError(s.t, err)
	stored := []string{}
	for i := range budgets {
		stored = append(stored, budgets[i].ID)
	}
	for i := range rateLimits {
		stored = append(stored, rateLimits[i].ID)
	}
	slices.Sort(stored)
	require.Equal(s.t, stored, held, "memory holds the limits the database does")
	return held
}

// capIDs names every cap of these limits, sorted as limitsLeft sorts them.
func capIDs(limits ...shownLimit) []string {
	ids := []string{}
	for _, l := range limits {
		for _, c := range l.costs {
			ids = append(ids, c.id)
		}
		if l.tokens != nil {
			ids = append(ids, l.tokens.id)
		}
	}
	slices.Sort(ids)
	return ids
}

// savedLimit is one limit a test saves through its owner's route: update sends the limit's fields, or
// an update that says nothing about the limit when fields is empty, and read answers the limit as the
// route shows it.
type savedLimit struct {
	update func(fields string) (int, string)
	read   func() shownLimit
	// newCapAtZero is set for an owner whose new cost cap starts at zero whatever it already used.
	newCapAtZero bool
}

// organizationLimit creates a team or a customer, named by the route's collection and the answer's key,
// with these limit fields.
func organizationLimit(s *limitSaves, collection, kind, fields string) savedLimit {
	s.t.Helper()
	id := createdID(s.t, s.must(fasthttp.MethodPost, collection, `{"name":"ml",`+fields+`}`), kind)
	return savedLimit{
		update: func(fields string) (int, string) {
			if fields == "" {
				fields = `"name":"ml-2"`
			}
			return s.call(fasthttp.MethodPut, collection+"/"+id, "{"+fields+"}")
		},
		read: func() shownLimit {
			return under[limitInAnswer](s.t, s.must(fasthttp.MethodGet, collection+"/"+id, ""), kind).shown()
		},
		newCapAtZero: kind == "team",
	}
}

// limitOwners lists every owner whose limit is saved through a route, each with how to create it with
// these limit fields. refusals is the status a bad limit on an update is refused with; zero for an
// owner whose route does not tell a caller's mistake from its own failure.
var limitOwners = []struct {
	name    string
	refusal int
	create  func(s *limitSaves, fields string) savedLimit
}{
	{"key", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit {
		id := createdID(s.t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci",`+fields+`}`), "virtual_key")
		return savedLimit{
			update: func(fields string) (int, string) {
				if fields == "" {
					fields = `"description":"runs the builds"`
				}
				return s.call(fasthttp.MethodPut, "virtual-keys/"+id, "{"+fields+"}")
			},
			read: func() shownLimit { return s.keyLimit(id, "", "") },
		}
	}},
	{"key's provider", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit {
		id := createdID(s.t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci","provider_configs":[{"provider":"openai",`+fields+`}]}`), "virtual_key")
		return savedLimit{
			update: func(fields string) (int, string) {
				if fields == "" {
					fields = `"weight":0.5`
				}
				return s.call(fasthttp.MethodPut, "virtual-keys/"+id, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai",%s}]}`, s.key(id).ProviderConfigs[0].ID, fields))
			},
			read: func() shownLimit { return s.keyLimit(id, "openai", "") },
		}
	}},
	{"key's model", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit {
		id := createdID(s.t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci","provider_configs":[{"provider":"openai","model_budgets":[{"model_name":"gpt-4o",`+fields+`}]}]}`), "virtual_key")
		return savedLimit{
			update: func(fields string) (int, string) {
				models := `"weight":0.5`
				if fields != "" {
					models = `"model_budgets":[{"model_name":"gpt-4o",` + fields + `}]`
				}
				return s.call(fasthttp.MethodPut, "virtual-keys/"+id, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai",%s}]}`, s.key(id).ProviderConfigs[0].ID, models))
			},
			read: func() shownLimit { return s.keyLimit(id, "openai", "gpt-4o") },
		}
	}},
	{"provider", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit {
		s.must(fasthttp.MethodPut, "providers/openai", "{"+fields+"}")
		return savedLimit{
			update: func(fields string) (int, string) {
				return s.call(fasthttp.MethodPut, "providers/openai", "{"+fields+"}")
			},
			read: func() shownLimit {
				for _, p := range under[[]struct {
					limitInAnswer
					Provider string `json:"provider"`
				}](s.t, s.must(fasthttp.MethodGet, "providers", ""), "providers") {
					if p.Provider == "openai" {
						return p.shown()
					}
				}
				return shownLimit{costs: map[string]shownCap{}}
			},
		}
	}},
	{"model", 0, func(s *limitSaves, fields string) savedLimit {
		id := createdID(s.t, s.must(fasthttp.MethodPost, "model-configs", `{"model_name":"gpt-4o",`+fields+`}`), "model_config")
		return savedLimit{
			update: func(fields string) (int, string) {
				return s.call(fasthttp.MethodPut, "model-configs/"+id, "{"+fields+"}")
			},
			read: func() shownLimit {
				status, answer := s.call(fasthttp.MethodGet, "model-configs/"+id, "")
				if status == fasthttp.StatusNotFound { // a model whose last cap was cleared has no limit left to show
					return shownLimit{costs: map[string]shownCap{}}
				}
				require.Equal(s.t, fasthttp.StatusOK, status, answer)
				return under[limitInAnswer](s.t, answer, "model_config").shown()
			},
		}
	}},
	{"team", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit { return organizationLimit(s, "teams", "team", fields) }},
	{"customer", fasthttp.StatusBadRequest, func(s *limitSaves, fields string) savedLimit {
		return organizationLimit(s, "customers", "customer", fields)
	}},
}

// eachLimitOwner runs test on every owner of a limit, created on a server of its own with a $10 day and
// 1000 tokens an hour, of which $4 and 100 tokens are used.
func eachLimitOwner(t *testing.T, test func(t *testing.T, s *limitSaves, owner savedLimit, refusal int)) {
	for _, row := range limitOwners {
		t.Run(row.name, func(t *testing.T) {
			s := newLimitSaves(t)
			owner := row.create(s, sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000)))
			limit := owner.read()
			require.Len(t, limit.costs, 1)
			require.NotNil(t, limit.tokens)
			s.spend(limit, 4, 100)
			test(t, s, owner, row.refusal)
		})
	}
}

// save sends an update that has to succeed and returns the limit read back after it.
func (l savedLimit) save(t *testing.T, fields string) shownLimit {
	t.Helper()
	status, answer := l.update(fields)
	require.Equal(t, fasthttp.StatusOK, status, "%s: %s", fields, answer)
	return l.read()
}

// An update that says nothing about a limit keeps it with its usage. An empty list of cost caps clears
// them and leaves the token cap, and an empty token cap clears that.
//
// A key's model limit alone is stated whole: see TestAListedModelStatesAllItsCostCaps.
func TestASaveKeepsALimitItLeavesOutAndClearsOneItEmpties(t *testing.T) {
	eachLimitOwner(t, func(t *testing.T, s *limitSaves, owner savedLimit, _ int) {
		before := owner.read()
		require.Equal(t, 4.0, before.costs["1d"].usage)
		require.Equal(t, 100.0, before.tokens.usage)
		require.Equal(t, before, owner.save(t, ""), "an update without the limit keeps it")

		after := owner.save(t, sentLimit([]sentCap{}, nil))
		require.Empty(t, after.costs, "an empty list clears the cost caps")
		require.Equal(t, before.tokens, after.tokens, "and keeps the token cap with its usage")

		after = owner.save(t, sentLimit(nil, schemas.Ptr(0)))
		require.Empty(t, after.costs)
		require.Nil(t, after.tokens, "an empty token cap clears it")
		require.Empty(t, s.limitsLeft())
	})
}

// A cap saved with another maximum keeps its usage and its ID, whether it is named by ID or matched by
// its period, and one saved below its usage keeps it too. A cap named by ID keeps them when its period
// changes.
func TestASavedCapKeepsItsUsageThroughANewMaximumAndANewPeriod(t *testing.T) {
	eachLimitOwner(t, func(t *testing.T, _ *limitSaves, owner savedLimit, _ int) {
		id := owner.read().costs["1d"].id
		after := owner.save(t, sentLimit([]sentCap{{cost: 25, period: "1d"}}, schemas.Ptr(5000)))
		require.Equal(t, map[string]shownCap{"1d": {id: id, cap: 25, usage: 4}}, after.costs)
		require.Equal(t, 5000.0, after.tokens.cap)
		require.Equal(t, 100.0, after.tokens.usage)

		after = owner.save(t, sentLimit([]sentCap{{id: id, cost: 2, period: "1d"}}, nil))
		require.Equal(t, map[string]shownCap{"1d": {id: id, cap: 2, usage: 4}}, after.costs)

		after = owner.save(t, sentLimit([]sentCap{{id: id, cost: 50, period: "1M"}}, nil))
		require.Equal(t, map[string]shownCap{"1M": {id: id, cap: 50, usage: 4}}, after.costs)

		after = owner.save(t, sentLimit([]sentCap{{id: id, cost: 1, period: "1h"}}, nil))
		require.Equal(t, map[string]shownCap{"1h": {id: id, cap: 1, usage: 4}}, after.costs, "a shorter period keeps the usage too")
	})
}

// A new cost cap starts with the usage of the closest shorter period the owner had, whether that one
// stays or goes, and at zero when every period it had is longer. A team's starts at zero always.
func TestANewCostCapStartsWithTheUsageOfTheClosestShorterPeriod(t *testing.T) {
	eachLimitOwner(t, func(t *testing.T, s *limitSaves, owner savedLimit, _ int) {
		inherited := func(usage float64) float64 {
			if owner.newCapAtZero {
				return 0
			}
			return usage
		}
		after := owner.save(t, sentLimit([]sentCap{{cost: 10, period: "1d"}, {cost: 40, period: "1w"}}, nil))
		require.Equal(t, 4.0, after.costs["1d"].usage)
		require.Equal(t, inherited(4), after.costs["1w"].usage, "the week starts with the day's usage")

		s.spend(shownLimit{costs: map[string]shownCap{"1w": after.costs["1w"]}}, 9, 0)
		after = owner.save(t, sentLimit([]sentCap{{cost: 1, period: "1h"}, {cost: 10, period: "1d"}, {cost: 100, period: "1M"}}, nil))
		require.Len(t, after.costs, 3)
		require.Equal(t, inherited(9), after.costs["1M"].usage, "the month starts with the week's usage, the closest shorter one, though the week goes")
		require.Zero(t, after.costs["1h"].usage, "no shorter period, so the hour starts at zero")
	})
}

// A limit that cannot be stored is refused, and the save that sent it changes nothing.
func TestASaveRefusesABadLimitAndKeepsTheOneItHad(t *testing.T) {
	eachLimitOwner(t, func(t *testing.T, s *limitSaves, owner savedLimit, refusal int) {
		before := owner.read()
		for name, caps := range map[string][]sentCap{
			"a cap of zero":                 {{cost: 0, period: "1d"}},
			"a cap below zero":              {{cost: -1, period: "1d"}},
			"two caps of one period":        {{cost: 10, period: "1d"}, {cost: 20, period: "1d"}},
			"a period nobody can read":      {{cost: 10, period: "sometimes"}},
			"a cap this owner does not own": {{id: "somebody-elses", cost: 10, period: "1d"}},
		} {
			status, answer := owner.update(sentLimit(caps, nil))
			if refusal != 0 {
				require.Equal(t, refusal, status, "%s: %s", name, answer)
			} else {
				require.NotEqual(t, fasthttp.StatusOK, status, "%s: %s", name, answer)
			}
			require.Equal(t, before, owner.read(), name)
		}
		require.Equal(t, capIDs(before), s.limitsLeft())
	})
}

// The providers an update sends are all the key has: one left out goes with its limit and its models'.
// Of a provider that stays, the models' limits are kept when the update does not mention them, replaced
// by the ones it lists, and cleared by an empty list.
func TestTheProvidersAKeyUpdateSendsReplaceTheKeysOwn(t *testing.T) {
	s := newLimitSaves(t)
	limit := sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000))
	id := createdID(t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci",`+limit+`,"provider_configs":[
		{"provider":"openai",`+limit+`,"model_budgets":[{"model_name":"gpt-4o",`+limit+`},{"model_name":"gpt-4o-mini",`+limit+`}]},
		{"provider":"bedrock",`+limit+`,"model_budgets":[{"model_name":"titan",`+limit+`}]}]}`), "virtual_key")
	own, openai := s.keyLimit(id, "", ""), s.keyLimit(id, "openai", "")
	model, mini := s.keyLimit(id, "openai", "gpt-4o"), s.keyLimit(id, "openai", "gpt-4o-mini")
	bedrock, titan := s.keyLimit(id, "bedrock", ""), s.keyLimit(id, "bedrock", "titan")
	require.Len(t, s.limitsLeft(), 12, "a cost cap and a token cap in six places")
	var openaiConfig uint
	for _, pc := range s.key(id).ProviderConfigs {
		if pc.Provider == "openai" {
			openaiConfig = pc.ID
		}
	}
	update := func(fields string) {
		s.must(fasthttp.MethodPut, "virtual-keys/"+id, `{"provider_configs":[{"id":`+strconv.Itoa(int(openaiConfig))+`,"provider":"openai"`+fields+`}]}`)
	}

	s.must(fasthttp.MethodPut, "virtual-keys/"+id, `{"name":"ci-2"}`)
	require.Equal(t, capIDs(own, openai, model, mini, bedrock, titan), s.limitsLeft(), "no providers sent, so none is touched")

	update("")
	require.Equal(t, capIDs(own, openai, model, mini), s.limitsLeft(), "bedrock was left out, so its limits and its models' go")

	update(`,"model_budgets":[{"model_name":"gpt-4o",` + sentLimit([]sentCap{{cost: 10, period: "1d"}}, nil) + `}]`)
	require.Equal(t, capIDs(own, openai, model), s.limitsLeft(), "gpt-4o-mini is not in the list, so its limit goes")

	update(`,"model_budgets":[]`)
	require.Equal(t, capIDs(own, openai), s.limitsLeft(), "an empty list clears every model's limit")
}

// A model listed in a key update states all its cost caps: left out, they are cleared as an empty list
// clears them, while a token cap left out stays.
func TestAListedModelStatesAllItsCostCaps(t *testing.T) {
	s := newLimitSaves(t)
	id := createdID(t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci","provider_configs":[{"provider":"openai","model_budgets":[{"model_name":"gpt-4o",`+sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000))+`}]}]}`), "virtual_key")
	tokens := s.keyLimit(id, "openai", "gpt-4o").tokens
	s.must(fasthttp.MethodPut, "virtual-keys/"+id, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","model_budgets":[{"model_name":"gpt-4o"}]}]}`, s.key(id).ProviderConfigs[0].ID))
	after := s.keyLimit(id, "openai", "gpt-4o")
	require.Empty(t, after.costs)
	require.Equal(t, tokens, after.tokens)
}

// A provider of a key takes at most 100 model limits, each naming one model once.
func TestAKeyTakesAHundredModelLimitsPerProvider(t *testing.T) {
	s := newLimitSaves(t)
	body := func(names ...string) string {
		var models []string
		for _, name := range names {
			models = append(models, `{"model_name":"`+name+`",`+sentLimit([]sentCap{{cost: 10, period: "1d"}}, nil)+`}`)
		}
		return `{"name":"ci","provider_configs":[{"provider":"openai","model_budgets":[` + strings.Join(models, ",") + `]}]}`
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("model-%d", i)
	}
	for name, names := range map[string][]string{"101 models": many, "one model twice": {"gpt-4o", "gpt-4o"}, "every model": {"*"}, "no model": {""}} {
		status, answer := s.call(fasthttp.MethodPost, "virtual-keys", body(names...))
		require.Equal(t, fasthttp.StatusBadRequest, status, "%s: %s", name, answer)
	}
	require.Empty(t, s.limitsLeft())
	s.must(fasthttp.MethodPost, "virtual-keys", body(many[:100]...))
	require.Len(t, s.limitsLeft(), 100)
}

// A second limit on one model, wherever it runs and at one provider alike, is refused: the first is
// edited instead.
func TestAModelHasOneLimitPerProvider(t *testing.T) {
	s := newLimitSaves(t)
	limit := sentLimit([]sentCap{{cost: 10, period: "1d"}}, nil)
	for _, model := range []string{`{"model_name":"gpt-4o",`, `{"model_name":"gpt-4o","provider":"openai",`} {
		s.must(fasthttp.MethodPost, "model-configs", model+limit+"}")
		status, answer := s.call(fasthttp.MethodPost, "model-configs", model+limit+"}")
		require.Equal(t, fasthttp.StatusConflict, status, answer)
	}
	require.Len(t, s.limitsLeft(), 2)
}

// deletableLimits places a limit on a key, its openai provider and gpt-4o there, a second key with only
// its own, both providers, and gpt-4o at openai and wherever it runs. It returns the limits by place.
func deletableLimits(s *limitSaves) (keyID, modelID string, limits map[string]shownLimit) {
	s.t.Helper()
	limit := sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000))
	keyID = createdID(s.t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci",`+limit+`,"provider_configs":[{"provider":"openai",`+limit+`,"model_budgets":[{"model_name":"gpt-4o",`+limit+`}]},{"provider":"bedrock",`+limit+`}]}`), "virtual_key")
	other := createdID(s.t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"web",`+limit+`}`), "virtual_key")
	limits = map[string]shownLimit{
		"key": s.keyLimit(keyID, "", ""), "key's openai": s.keyLimit(keyID, "openai", ""), "key's gpt-4o": s.keyLimit(keyID, "openai", "gpt-4o"),
		"key's bedrock": s.keyLimit(keyID, "bedrock", ""), "other key": s.keyLimit(other, "", ""),
	}
	for _, provider := range []string{"openai", "bedrock"} {
		limits[provider] = under[limitInAnswer](s.t, s.must(fasthttp.MethodPut, "providers/"+provider, "{"+limit+"}"), "provider").shown()
	}
	model := s.must(fasthttp.MethodPost, "model-configs", `{"model_name":"gpt-4o",`+limit+`}`)
	modelID = createdID(s.t, model, "model_config")
	limits["gpt-4o"] = under[limitInAnswer](s.t, model, "model_config").shown()
	limits["gpt-4o at openai"] = under[limitInAnswer](s.t, s.must(fasthttp.MethodPost, "model-configs", `{"model_name":"gpt-4o","provider":"openai",`+limit+`}`), "model_config").shown()
	require.Len(s.t, s.limitsLeft(), 18, "a cost cap and a token cap in nine places")
	return keyID, modelID, limits
}

// What a delete takes with it, in the database and in memory: a key its own limits and those of its
// providers and models, a provider every limit that names it, whoever holds it, and a model limit or a
// provider's limit itself alone.
func TestADeleteTakesTheLimitsThatDependOnItAndNoOthers(t *testing.T) {
	for _, tc := range []struct {
		name string
		// gone lists the places whose limits the delete takes.
		gone   []string
		delete func(s *limitSaves, keyID, modelID string)
	}{
		{"key", []string{"key", "key's openai", "key's gpt-4o", "key's bedrock"}, func(s *limitSaves, keyID, _ string) {
			s.must(fasthttp.MethodDelete, "virtual-keys/"+keyID, "")
		}},
		{"provider", []string{"key's openai", "key's gpt-4o", "openai", "gpt-4o at openai"}, func(s *limitSaves, _, _ string) {
			client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: lib.NewBaseAccount(s.server.Config), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
			require.NoError(s.t, err)
			s.t.Cleanup(client.Shutdown)
			s.server.Client = client
			require.NoError(s.t, s.server.Config.ConfigStore.DeleteProvider(context.Background(), schemas.OpenAI))
			require.NoError(s.t, s.server.RemoveProvider(context.Background(), schemas.OpenAI))
		}},
		{"provider's limit", []string{"openai"}, func(s *limitSaves, _, _ string) {
			s.must(fasthttp.MethodDelete, "providers/openai", "")
		}},
		{"model limit", []string{"gpt-4o"}, func(s *limitSaves, _, modelID string) {
			s.must(fasthttp.MethodDelete, "model-configs/"+modelID, "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLimitSaves(t)
			keyID, modelID, limits := deletableLimits(s)
			tc.delete(s, keyID, modelID)
			var kept []shownLimit
			for place, limit := range limits {
				if !slices.Contains(tc.gone, place) {
					kept = append(kept, limit)
				}
			}
			require.Equal(t, capIDs(kept...), s.limitsLeft())
		})
	}
}

// Turning the calendar off keeps the usage of every cap of a key, its providers' and its models', until
// the next reset sweep. The sweep clears a cap whose rolling period began after the calendar one did, as
// the days count from when the cap was made again, and keeps one whose rolling period is the older.
func TestTurningTheCalendarOffClearsACapAtTheSweepOnlyWhenItsRollingPeriodIsNewer(t *testing.T) {
	now := time.Now().UTC()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		made time.Time
		left float64
	}{
		{"made at this time of day, three days ago", now.Add(-72 * time.Hour), 0},
		{"made just before midnight, three days ago", midnight.Add(-48*time.Hour - time.Millisecond), 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLimitSaves(t)
			day := sentLimit([]sentCap{{cost: 10, period: "1d"}}, nil)
			id := createdID(t, s.must(fasthttp.MethodPost, "virtual-keys",
				`{"name":"ci","calendar_aligned":true,`+day+`,"provider_configs":[{"provider":"openai",`+day+`,"model_budgets":[{"model_name":"gpt-4o",`+day+`}]}]}`), "virtual_key")
			caps := s.limitsLeft()
			require.Len(t, caps, 3, "one cap for the key, one for its provider and one for its model")
			usage := func() []float64 {
				var used []float64
				for _, cap := range caps {
					used = append(used, heldBudget(s.gs, cap).CurrentUsage)
				}
				return used
			}
			ageLimits(t, s.server, tc.made, caps, nil)

			require.True(t, countOnLimit(s.gs, caps, governance.CounterUsage{Cost: 7}))
			s.gs.ResetExpiredCounters()
			require.Equal(t, []float64{7, 7, 7}, usage(), "used since midnight")

			s.must(fasthttp.MethodPut, "virtual-keys/"+id, `{"calendar_aligned":false}`)
			require.Equal(t, []float64{7, 7, 7}, usage(), "turning it off keeps the usage")
			s.gs.ResetExpiredCounters()
			require.Equal(t, []float64{tc.left, tc.left, tc.left}, usage(), "until the sweep")
		})
	}
}

// TestAModelLimitWithoutACapIsNotKept checks a model limit asked for without a cap is answered 200 and leaves no limit,
// window or counter, in the database or in memory: a request of that model finds nothing to charge, a save of usage
// writes nothing, and its ID is not found.
func TestAModelLimitWithoutACapIsNotKept(t *testing.T) {
	s, ctx := newLimitSaves(t), context.Background()
	model := under[struct {
		ID string `json:"id"`
	}](t, s.must(fasthttp.MethodPost, "model-configs", `{"model_name":"gpt-4o","provider":"openai"}`), "model_config")
	require.NotEmpty(t, model.ID)

	budgets, rateLimits, limits := s.gs.GlobalModelLimits(ctx, schemas.OpenAI, "gpt-4o")
	require.Empty(t, budgets)
	require.Empty(t, rateLimits)
	require.Empty(t, limits)
	s.gs.ChargeLimits(ctx, []schemas.Limit{{ID: model.ID}}, governance.CounterUsage{Cost: 1, Tokens: 1, Requests: 1})
	require.NoError(t, s.gs.GetLimitCounterDumper(ctx, nil, nil)(ctx))
	for _, rows := range []any{&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}, &configstoreTables.TableLimitCounter{}, &configstoreTables.TableModelConfig{}} {
		var count int64
		require.NoError(t, s.server.Config.ConfigStore.DB().Model(rows).Count(&count).Error)
		require.Zero(t, count, "%T", rows)
	}
	require.Empty(t, s.limitsLeft())
	status, answer := s.call(fasthttp.MethodGet, "model-configs/"+model.ID, "")
	require.Equal(t, fasthttp.StatusNotFound, status, answer)
}

// unseenModelConfigs is a config store that shows no model config, as one another request makes at the same time.
type unseenModelConfigs struct{ configstore.ConfigStore }

// GetModelConfig finds none.
func (unseenModelConfigs) GetModelConfig(context.Context, string, *string, string, *string) (*configstoreTables.TableModelConfig, error) {
	return nil, configstore.ErrNotFound
}

// GetModelConfigsByScopeAndScopeIDs lists none.
func (unseenModelConfigs) GetModelConfigsByScopeAndScopeIDs(context.Context, string, []string, ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	return nil, nil
}

// TestTwoCreatesOfOneModelLimitAnswerAConflict checks the second of two creates of one model's limit at once is answered
// as one that comes later, 409 with the model's name, and leaves the first one's limit as it is.
func TestTwoCreatesOfOneModelLimitAnswerAConflict(t *testing.T) {
	s := newLimitSaves(t)
	const body = `{"model_name":"gpt-4o","provider":"openai","budgets":[{"max_limit":10,"reset_duration":"1d"}]}`
	s.must(fasthttp.MethodPost, "model-configs", body)
	left := s.limitsLeft()
	status, later := s.call(fasthttp.MethodPost, "model-configs", body)
	require.Equal(t, fasthttp.StatusConflict, status, later)

	s.server.Config.ConfigStore = unseenModelConfigs{s.server.Config.ConfigStore}
	s.routes = limitOwnerRouter(t, s.server, s.gs)
	status, atOnce := s.call(fasthttp.MethodPost, "model-configs", body)
	require.Equal(t, fasthttp.StatusConflict, status, atOnce)
	require.Equal(t, later, atOnce)
	require.Equal(t, left, s.limitsLeft())
}

// TestASaveKeepsATokenCapTheAnswerCannotShow checks a key with token caps on two periods keeps the longer one, which its
// rate limit does not show, with its usage through an update of every other part of the key, and loses it with a rate
// limit sent empty.
func TestASaveKeepsATokenCapTheAnswerCannotShow(t *testing.T) {
	s, ctx := newLimitSaves(t), context.Background()
	store := s.server.Config.ConfigStore
	key := under[struct {
		ID string `json:"id"`
	}](t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci","budgets":[{"max_limit":10,"reset_duration":"1d"}],"rate_limit":{"token_max_limit":100,"token_reset_duration":"1h"}}`), "virtual_key")
	day := s.keyLimit(key.ID, "", "").costs["1d"]
	require.NoError(t, store.DB().Model(&configstoreTables.TableLimitWindow{}).Where("id = ?", day.id).UpdateColumn("max_tokens", 9000).Error)
	require.NoError(t, s.server.ReloadVirtualKey(ctx, key.ID))
	require.True(t, countOnLimit(s.gs, []string{day.id}, governance.CounterUsage{Tokens: 70}))
	s.saveCounter(day.id)

	// longer is the longer token cap in the database and its usage in memory.
	longer := func() (tokens *int64, used int64) {
		var windows []configstoreTables.TableLimitWindow
		require.NoError(t, store.DB().Where("max_tokens IS NOT NULL AND reset_period = ?", "1d").Find(&windows).Error)
		if len(windows) == 0 {
			return nil, 0
		}
		st, ok := s.gs.LimitCounter(governance.CounterKey{WindowID: windows[0].ID})
		require.True(t, ok)
		return windows[0].MaxTokens, st.TotalUsage.Tokens
	}
	for _, fields := range []string{
		`"description":"builds"`, `"rate_limit":{"token_max_limit":200,"token_reset_duration":"1h"}`,
		`"budgets":[{"id":"` + day.id + `","max_limit":20,"reset_duration":"1d"}],"rate_limit":{"token_max_limit":300,"token_reset_duration":"1h"}`,
	} {
		s.must(fasthttp.MethodPut, "virtual-keys/"+key.ID, `{`+fields+`}`)
		tokens, used := longer()
		require.Equal(t, schemas.Ptr(int64(9000)), tokens, fields)
		require.Equal(t, int64(70), used, fields)
	}
	require.Equal(t, 300.0, s.keyLimit(key.ID, "", "").tokens.cap)
	s.must(fasthttp.MethodPut, "virtual-keys/"+key.ID, `{"rate_limit":{}}`)
	tokens, _ := longer()
	require.Nil(t, tokens)
}

// TestARequestCapOnAPeriodTheLimitHasCountsWhatThatPeriodUsed adds a request cap to a limit that has none. On the hour
// of its token cap and on the day of its cost cap, the cap starts with the requests that period counted all along, so
// one that is used up refuses at once. On a period the limit has no window for it starts at zero, unless it was moved
// there from another period: a moved cap keeps its usage.
func TestARequestCapOnAPeriodTheLimitHasCountsWhatThatPeriodUsed(t *testing.T) {
	ctx := context.Background()
	for _, row := range limitOwners {
		if row.name == "team" || row.name == "customer" {
			continue // its limit has no windows
		}
		t.Run(row.name, func(t *testing.T) {
			s := newLimitSaves(t)
			costAndTokens := sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000))
			owner := row.create(s, costAndTokens)
			limits := []schemas.Limit{{ID: owner.read().tokens.id}}
			for range 30 {
				s.gs.ChargeLimits(ctx, limits, governance.CounterUsage{Cost: 0.25, Tokens: 10, Requests: 1})
			}
			require.NoError(t, s.gs.GetLimitCounterDumper(ctx, nil, nil)(ctx))

			// save caps the requests of period and returns how many of them are used.
			save := func(requests int, period string) float64 {
				t.Helper()
				after := owner.save(t, fmt.Sprintf(`%s,"request_max_limit":%d,"request_reset_duration":%q}`, strings.TrimSuffix(costAndTokens, "}"), requests, period))
				require.Equal(t, 300.0, after.tokens.usage, "the hour keeps its tokens")
				require.Equal(t, 7.5, after.costs["1d"].usage, "and the day its cost")
				require.Equal(t, float64(requests), after.requests.cap)
				return after.requests.usage
			}
			uncap := func() {
				t.Helper()
				require.Nil(t, owner.save(t, costAndTokens).requests)
			}
			require.Equal(t, 30.0, save(100, "1h"), "the hour of the token cap counted them")
			uncap()
			require.Equal(t, 30.0, save(100, "1d"), "and so did the day of the cost cap")
			require.Equal(t, 30.0, save(100, "2h"), "a cap that is moved keeps its usage")
			uncap()
			require.Zero(t, save(100, "2h"), "a new cap on a period without a window starts at zero")
			uncap()

			decision, _ := governance.CheckGatheredLimits(ctx, s.gs, governance.GatheredLimits{Limits: limits})
			require.Equal(t, governance.DecisionAllow, decision)
			save(30, "1h")
			decision, _ = governance.CheckGatheredLimits(ctx, s.gs, governance.GatheredLimits{Limits: limits})
			require.Equal(t, governance.DecisionRequestLimited, decision, "30 of 30 are used at once")
		})
	}
}

// TestAKeyKeepsItsCalendarSwitchWithoutALimit checks a key's calendar switch is kept, shown and taken by a limit the key
// gets later, and that switching it reaches every limit of the key.
func TestAKeyKeepsItsCalendarSwitchWithoutALimit(t *testing.T) {
	s := newLimitSaves(t)
	type switched struct {
		ID              string `json:"id"`
		CalendarAligned bool   `json:"calendar_aligned"`
	}
	key := under[switched](t, s.must(fasthttp.MethodPost, "virtual-keys", `{"name":"ci","calendar_aligned":true,"provider_configs":[{"provider":"openai","allowed_models":["*"],"weight":1}]}`), "virtual_key")
	require.True(t, key.CalendarAligned)
	require.True(t, under[switched](t, s.must(fasthttp.MethodGet, "virtual-keys/"+key.ID, ""), "virtual_key").CalendarAligned)
	month := time.Now().UTC()
	month = time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	read := func(from string) limitInAnswer {
		return under[limitInAnswer](t, s.must(fasthttp.MethodGet, "virtual-keys/"+key.ID+from, ""), "virtual_key")
	}
	s.must(fasthttp.MethodPut, "virtual-keys/"+key.ID, `{"budgets":[{"max_limit":100,"reset_duration":"1M"}]}`)
	for _, from := range []string{"", "?from_memory=true"} {
		budgets := read(from).Budgets
		require.Len(t, budgets, 1, from)
		require.True(t, budgets[0].LastReset.Equal(month), "%q: %v", from, budgets[0].LastReset)
	}

	provider := fmt.Sprintf(`"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"weight":1,"budgets":[{"max_limit":50,"reset_duration":"1M"}],"model_budgets":[{"model_name":"gpt-4o","budgets":[{"max_limit":5,"reset_duration":"1M"}]}]}]`, s.key(key.ID).ProviderConfigs[0].ID)
	s.must(fasthttp.MethodPut, "virtual-keys/"+key.ID, `{`+provider+`}`)
	aligned := func() (on, all int64) {
		db := s.server.Config.ConfigStore.DB().Model(&configstoreTables.TableLimit{})
		require.NoError(t, db.Session(&gorm.Session{}).Where("calendar_aligned").Count(&on).Error)
		require.NoError(t, db.Session(&gorm.Session{}).Count(&all).Error)
		return on, all
	}
	on, all := aligned()
	require.Equal(t, []int64{3, 3}, []int64{on, all}, "the limits it gets later follow the key")
	s.must(fasthttp.MethodPut, "virtual-keys/"+key.ID, `{"calendar_aligned":false}`)
	on, all = aligned()
	require.Equal(t, []int64{0, 3}, []int64{on, all}, "and all of them follow its switch")
	require.False(t, under[switched](t, s.must(fasthttp.MethodGet, "virtual-keys/"+key.ID, ""), "virtual_key").CalendarAligned)
}
