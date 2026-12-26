package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// These tests state what is particular to the limits of teams and customers: how their routes take,
// show and drop them. What they share with every other owner is in limitsaves_test.go, whose helpers
// alone know how a limit is sent, shown and stored.

// organizationKinds pairs the collection of each route with the name its answers show the owner under.
var organizationKinds = map[string]string{"teams": "team", "customers": "customer"}

// organization is a key "ci" of team "ml" of customer "acme", a key "direct" of the customer itself, and a
// team "web" beside them, each with a $10 day and 1000 tokens an hour.
type organization struct {
	key, directKey, team, otherTeam, customer string
}

// newOrganization creates an organization through the routes.
func newOrganization(s *limitSaves) organization {
	s.t.Helper()
	limit := sentLimit([]sentCap{{cost: 10, period: "1d"}}, schemas.Ptr(1000))
	create := func(collection, kind, fields string) string {
		return createdID(s.t, s.must(fasthttp.MethodPost, collection, "{"+fields+","+limit+"}"), kind)
	}
	var o organization
	o.customer = create("customers", "customer", `"name":"acme"`)
	o.team = create("teams", "team", fmt.Sprintf(`"name":"ml","customer_id":%q`, o.customer))
	o.otherTeam = create("teams", "team", `"name":"web"`)
	o.key = create("virtual-keys", "virtual_key", fmt.Sprintf(`"name":"ci","team_id":%q`, o.team))
	o.directKey = create("virtual-keys", "virtual_key", fmt.Sprintf(`"name":"direct","customer_id":%q`, o.customer))
	return o
}

// organizationLimitOf reads the limit of a team or a customer from its own route.
func (s *limitSaves) organizationLimitOf(collection, id string) shownLimit {
	s.t.Helper()
	return under[limitInAnswer](s.t, s.must(fasthttp.MethodGet, collection+"/"+id, ""), organizationKinds[collection]).shown()
}

// A team's delete takes its limit and a customer's delete takes the customer's. The teams of a deleted
// customer, every key and all their limits stay.
func TestDeletingATeamOrACustomerTakesOnlyItsOwnLimit(t *testing.T) {
	for collection := range organizationKinds {
		t.Run(collection, func(t *testing.T) {
			s := newLimitSaves(t)
			o := newOrganization(s)
			limits := map[string]shownLimit{
				o.team: s.organizationLimitOf("teams", o.team), o.otherTeam: s.organizationLimitOf("teams", o.otherTeam),
				o.customer: s.organizationLimitOf("customers", o.customer),
				o.key:      s.keyLimit(o.key, "", ""), o.directKey: s.keyLimit(o.directKey, "", ""),
			}
			require.Len(t, s.limitsLeft(), 10, "a cost cap and a token cap for five owners")

			gone := map[string]string{"teams": o.team, "customers": o.customer}[collection]
			s.must(fasthttp.MethodDelete, collection+"/"+gone, "")

			status, _ := s.call(fasthttp.MethodGet, collection+"/"+gone, "")
			require.Equal(t, fasthttp.StatusNotFound, status)
			var kept []shownLimit
			for owner, limit := range limits {
				if owner != gone {
					kept = append(kept, limit)
				}
			}
			require.Equal(t, capIDs(kept...), s.limitsLeft())
		})
	}
}

// A team or customer that cannot be created with the limit it was sent is not created at all.
func TestABadLimitLeavesNoTeamOrCustomerBehind(t *testing.T) {
	for collection, kind := range organizationKinds {
		for name, caps := range map[string][]sentCap{
			"a cap of zero":            {{cost: 0, period: "1d"}},
			"a cap below zero":         {{cost: -1, period: "1d"}},
			"two caps of one period":   {{cost: 10, period: "1d"}, {cost: 20, period: "1d"}},
			"a period nobody can read": {{cost: 10, period: "1d"}, {cost: 10, period: "sometimes"}},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				s := newLimitSaves(t)
				status, answer := s.call(fasthttp.MethodPost, collection, `{"name":"ml",`+sentLimit(caps, schemas.Ptr(1000))+`}`)
				require.NotEqual(t, fasthttp.StatusOK, status, answer)
				require.Empty(t, under[[]map[string]any](t, s.must(fasthttp.MethodGet, collection, ""), collection))
				require.Empty(t, s.limitsLeft())
			})
		}
	}
}

// A new team has no budget that an ID could name, so one sent with a budget is left out and the cap is made. A customer's create
// refuses it.
func TestABudgetIDSentWithANewTeamIsLeftOut(t *testing.T) {
	s := newLimitSaves(t)
	other := createdID(t, s.must(fasthttp.MethodPost, "teams", `{"name":"web","budgets":[{"max_limit":7,"reset_duration":"1d"}]}`), "team")
	held := s.organizationLimitOf("teams", other).costs["1d"]
	for name, id := range map[string]string{"nobody's": "nope", "another team's": held.id} {
		team := createdID(t, s.must(fasthttp.MethodPost, "teams", fmt.Sprintf(`{"name":%q,"budgets":[{"id":%q,"max_limit":5,"reset_duration":"1d"}]}`, name, id)), "team")
		made := s.organizationLimitOf("teams", team).costs["1d"]
		require.Equal(t, 5.0, made.cap, name)
		require.NotEqual(t, id, made.id, name)
	}
	require.Equal(t, held, s.organizationLimitOf("teams", other).costs["1d"])
	status, answer := s.call(fasthttp.MethodPost, "customers", `{"name":"acme","budgets":[{"id":"nope","max_limit":5,"reset_duration":"1d"}]}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, answer)
}

// Moving a team to another customer, or out of one, changes no limit of either.
func TestATeamKeepsItsLimitWhenItsCustomerChanges(t *testing.T) {
	s := newLimitSaves(t)
	o := newOrganization(s)
	before := s.organizationLimitOf("teams", o.team)
	s.spend(before, 4, 100)
	before = s.organizationLimitOf("teams", o.team)
	left := s.limitsLeft()
	for _, customer := range []string{o.customer, ""} {
		s.must(fasthttp.MethodPut, "teams/"+o.team, fmt.Sprintf(`{"customer_id":%q}`, customer))
		require.Equal(t, before, s.organizationLimitOf("teams", o.team))
		require.Equal(t, left, s.limitsLeft())
	}
}

// Both lists show each owner's limit with the usage stored for it, and a customer shows the cost caps of
// its teams.
func TestTheListsShowEveryTeamsAndCustomersLimit(t *testing.T) {
	s := newLimitSaves(t)
	o := newOrganization(s)
	s.spend(s.organizationLimitOf("teams", o.team), 4, 100)
	s.spend(s.organizationLimitOf("customers", o.customer), 6, 200)
	type row struct {
		limitInAnswer
		ID    string `json:"id"`
		Teams []struct {
			limitInAnswer
			ID string `json:"id"`
		} `json:"teams"`
	}
	usage := func(l shownLimit) [2]float64 { return [2]float64{l.costs["1d"].usage, l.tokens.usage} }
	teams, customers := map[string][2]float64{}, map[string][2]float64{}
	for _, r := range under[[]row](t, s.must(fasthttp.MethodGet, "teams", ""), "teams") {
		teams[r.ID] = usage(r.shown())
	}
	require.Equal(t, map[string][2]float64{o.team: {4, 100}, o.otherTeam: {0, 0}}, teams)
	for _, r := range under[[]row](t, s.must(fasthttp.MethodGet, "customers", ""), "customers") {
		customers[r.ID] = usage(r.shown())
	}
	require.Equal(t, map[string][2]float64{o.customer: {6, 200}}, customers)

	customer := under[row](t, s.must(fasthttp.MethodGet, "customers/"+o.customer, ""), "customer")
	require.Len(t, customer.Teams, 1)
	require.Equal(t, s.organizationLimitOf("teams", o.team).costs, customer.Teams[0].shown().costs)
}

// A token cap sent without its period keeps the period it had, with its usage.
func TestATokenCapSentWithoutItsPeriodKeepsIt(t *testing.T) {
	for collection := range organizationKinds {
		t.Run(collection, func(t *testing.T) {
			s := newLimitSaves(t)
			o := newOrganization(s)
			id := map[string]string{"teams": o.team, "customers": o.customer}[collection]
			before := s.organizationLimitOf(collection, id)
			s.spend(before, 4, 100)
			s.must(fasthttp.MethodPut, collection+"/"+id, `{"rate_limit":{"token_max_limit":7000}}`)
			after := s.organizationLimitOf(collection, id)
			require.Equal(t, &shownCap{id: before.tokens.id, cap: 7000, usage: 100}, after.tokens)
			require.Equal(t, "1h", *storedRateLimit(t, s.server, before.tokens.id).TokenResetDuration)
		})
	}
}

// A customer takes one cost cap as "budget" too: it edits the only one the customer has and is refused
// beside "budgets", and for a customer with several caps.
func TestACustomersSingleBudgetFieldEditsItsOnlyCostCap(t *testing.T) {
	s := newLimitSaves(t)
	id := createdID(t, s.must(fasthttp.MethodPost, "customers", `{"name":"acme","budget":{"max_limit":10,"reset_duration":"1d"}}`), "customer")
	before := s.organizationLimitOf("customers", id)
	require.Equal(t, 10.0, before.costs["1d"].cap)
	s.spend(before, 4, 0)

	s.must(fasthttp.MethodPut, "customers/"+id, `{"budget":{"max_limit":30}}`)
	require.Equal(t, map[string]shownCap{"1d": {id: before.costs["1d"].id, cap: 30, usage: 4}}, s.organizationLimitOf("customers", id).costs,
		"a cap sent without its period keeps it")

	status, answer := s.call(fasthttp.MethodPut, "customers/"+id, `{"budget":{"max_limit":40},"budgets":[{"max_limit":40,"reset_duration":"1d"}]}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, answer)

	s.must(fasthttp.MethodPut, "customers/"+id, "{"+sentLimit([]sentCap{{cost: 30, period: "1d"}, {cost: 90, period: "1M"}}, nil)+"}")
	several := s.organizationLimitOf("customers", id)
	require.Len(t, several.costs, 2)
	status, answer = s.call(fasthttp.MethodPut, "customers/"+id, `{"budget":{"max_limit":40}}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, answer)
	require.Equal(t, several, s.organizationLimitOf("customers", id))
}

// Turning a team's or a customer's calendar on keeps the usage of an open period. Turning it off keeps it
// until the next reset sweep, which clears a customer's cap whose rolling period began after the calendar one. A
// team's cap moves its open period with the switch, so the sweep finds nothing to clear.
func TestATeamsOrCustomersCalendarSwitchKeepsUsageUntilTheSweep(t *testing.T) {
	now := time.Now().UTC()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for collection := range organizationKinds {
		for name, tc := range map[string]struct {
			made time.Time
			left float64
		}{
			"made at this time of day, three days ago":  {now.Add(-72 * time.Hour), 0},
			"made just before midnight, three days ago": {midnight.Add(-48*time.Hour - time.Millisecond), 7},
		} {
			t.Run(collection+"/"+name, func(t *testing.T) {
				left := tc.left
				if collection == "teams" {
					left = 7
				}
				s := newLimitSaves(t)
				id := createdID(t, s.must(fasthttp.MethodPost, collection, `{"name":"ml",`+sentLimit([]sentCap{{cost: 10, period: "1d"}}, nil)+`}`), organizationKinds[collection])
				caps := s.limitsLeft()
				require.Len(t, caps, 1)
				usage := func() float64 { return heldBudget(s.gs, caps[0]).CurrentUsage }
				sweep := func() {
					s.gs.ResetExpiredBudgetsInMemory(context.Background(), true)
					s.gs.ResetExpiredCounters()
				}
				require.NoError(t, s.server.Config.ConfigStore.DB().Model(&configstoreTables.TableBudget{}).Where("id IN ?", caps).UpdateColumn("created_at", tc.made).Error)
				ageLimits(t, s.server, tc.made, caps, nil)
				if collection == "teams" {
					require.True(t, countOnLimit(s.gs, caps, governance.CounterUsage{Cost: 7}))
				}

				s.must(fasthttp.MethodPut, collection+"/"+id, `{"calendar_aligned":true}`)
				require.Equal(t, 7.0, usage(), "turning the calendar on keeps the usage")
				sweep()
				require.Equal(t, 7.0, usage(), "and so does the sweep after it")
				s.must(fasthttp.MethodPut, collection+"/"+id, `{"calendar_aligned":false}`)
				require.Equal(t, 7.0, usage(), "turning it off keeps the usage")
				sweep()
				require.Equal(t, left, usage(), "until the sweep")
			})
		}
	}
}
