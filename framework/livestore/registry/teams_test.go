package registry

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestTeamsAndCustomersPageAndRecord checks that team and customer pages walk every row in ID
// order, that a customer's record carries its rate limit ID, budget IDs in creation order and
// calendar flag, and a team's its customer and tri-state content-logging decision, that an ID with no row is left out, and
// that TeamsByCustomers finds a customer's teams.
func TestTeamsAndCustomersPageAndRecord(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	now := time.Now()
	insert(t, db,
		rateLimitRow("rl-team", 1), rateLimitRow("rl-cust", 2),
		&tables.TableCustomer{ID: "cust-c", Name: "Charlie"},
		&tables.TableCustomer{ID: "cust-a", Name: "Alpha", RateLimitID: ptr("rl-cust"), CalendarAligned: true},
		&tables.TableCustomer{ID: "cust-b", Name: "Bravo"},
		&tables.TableTeam{ID: "team-c", Name: "Core", DisableContentLogging: ptr(false)},
		&tables.TableTeam{ID: "team-a", Name: "Apps", CustomerID: ptr("cust-a"), RateLimitID: ptr("rl-team"), CalendarAligned: true, DisableContentLogging: ptr(true)},
		&tables.TableTeam{ID: "team-b", Name: "Billing", CustomerID: ptr("cust-a")},
	)
	later, earlier := budgetRow("cb-1", 1), budgetRow("cb-2", 2)
	later.CustomerID, later.CreatedAt = ptr("cust-a"), now
	earlier.CustomerID, earlier.CreatedAt = ptr("cust-a"), now.Add(-time.Hour)
	insert(t, db, later, earlier)

	var teams []*Team
	after := ""
	for {
		rows, next, err := TeamsPage(ctx, db, after, 2)
		require.NoError(t, err)
		teams = append(teams, rows...)
		if next == "" {
			break
		}
		after = next
	}
	require.Len(t, teams, 3)
	require.Equal(t, []string{"team-a", "team-b", "team-c"}, []string{TeamID(teams[0]), TeamID(teams[1]), TeamID(teams[2])})
	require.Equal(t, &Team{
		ID: "team-a", Name: "Apps", CustomerID: "cust-a", DisableContentLogging: ptr(true),
	}, teams[0])
	require.Nil(t, teams[1].DisableContentLogging, "a team that inherits")
	require.Equal(t, ptr(false), teams[2].DisableContentLogging, "a team that keeps content on")
	require.Equal(t, "cust-a", TeamCustomerID(teams[1]))
	require.Empty(t, TeamCustomerID(teams[2]))

	var customers []*Customer
	after = ""
	for {
		rows, next, err := CustomersPage(ctx, db, after, 2)
		require.NoError(t, err)
		customers = append(customers, rows...)
		if next == "" {
			break
		}
		after = next
	}
	require.Len(t, customers, 3)
	require.Equal(t, []string{"cust-a", "cust-b", "cust-c"}, []string{CustomerID(customers[0]), CustomerID(customers[1]), CustomerID(customers[2])})
	require.Equal(t, &Customer{ID: "cust-a", Name: "Alpha", RateLimitID: "rl-cust", BudgetIDs: []string{"cb-2", "cb-1"}, CalendarAligned: true}, customers[0], "budgets in the order they were created")

	gotTeams, err := TeamsByID(ctx, db, []string{"team-b", "missing"})
	require.NoError(t, err)
	require.Len(t, gotTeams, 1)
	require.Equal(t, "team-b", gotTeams[0].ID)
	gotCustomers, err := CustomersByID(ctx, db, []string{"missing", "cust-c"})
	require.NoError(t, err)
	require.Len(t, gotCustomers, 1)
	require.Equal(t, "cust-c", gotCustomers[0].ID)
	gotCustomers, err = CustomersByID(ctx, db, []string{"missing"})
	require.NoError(t, err)
	require.Empty(t, gotCustomers)

	gotTeams, err = TeamsByCustomers(ctx, db, []string{"cust-a"})
	require.NoError(t, err)
	ids := make([]string, 0, len(gotTeams))
	for _, team := range gotTeams {
		ids = append(ids, team.ID)
	}
	require.ElementsMatch(t, []string{"team-a", "team-b"}, ids)
}
