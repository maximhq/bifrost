package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// listIDs calls handler with query and returns the ids under field, the total count and the status.
func listIDs(t testing.TB, handler fasthttp.RequestHandler, path, field, query string) ([]string, int, int) {
	t.Helper()
	var req fasthttp.Request
	req.SetRequestURI(path + "?" + query)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	handler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		return nil, 0, ctx.Response.StatusCode()
	}
	var resp map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	var rows []struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(resp[field], &rows))
	var total int
	require.NoError(t, json.Unmarshal(resp["total_count"], &total))
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids, total, fasthttp.StatusOK
}

// storeCustomerCap writes the limit of a customer: a month's cost cap, what was used of it and what it is raised by for
// good, if anything.
func storeCustomerCap(t testing.TB, store configstore.ConfigStore, id string, maxCost, used, raised float64) {
	t.Helper()
	storeOwnerLimit(t, store, configstoreTables.LimitScopeCustomer, id, configstoreTables.TableLimitWindow{ID: "w-" + id, ResetPeriod: "1M", MaxCost: &maxCost}, configstoreTables.TableLimitCounter{Cost: used})
	if raised > 0 {
		require.NoError(t, store.DB().Create(&configstoreTables.TableLimitOverride{WindowID: "w-" + id, Amount: raised, Mode: configstoreTables.BudgetOverrideModeForever}).Error)
	}
}

func TestGetCustomers_Sort(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	seed := func(id, name string, offset time.Duration) {
		require.NoError(t, store.CreateCustomer(ctx, &configstoreTables.TableCustomer{ID: id, Name: name, CreatedAt: base.Add(offset)}))
	}
	// 90% used.
	seed("c-a", "Bravo", 0)
	storeCustomerCap(t, store, "c-a", 100, 90, 0)
	// 50% used, the most spent.
	seed("c-b", "alpha", time.Minute)
	storeCustomerCap(t, store, "c-b", 1000, 500, 0)
	// $9 of $10, but a $90 override lifts the limit to $100: 9%.
	seed("c-c", "Charlie", 2*time.Minute)
	storeCustomerCap(t, store, "c-c", 10, 9, 90)
	// No budget of its own; an access profile governs it at 70%.
	seed("c-d", "delta", 3*time.Minute)

	h.externalEntityGovernanceResolver = func(_ context.Context, kind string, _ []string) (map[string]ExternalGovernance, error) {
		require.Equal(t, "customer", kind)
		return map[string]ExternalGovernance{"c-d": {Budgets: []configstoreTables.TableBudget{{ID: "b-p", MaxLimit: 100, CurrentUsage: 70}}}}, nil
	}

	const path = "/api/governance/customers"
	ids, total, _ := listIDs(t, h.getCustomers, path, "customers", "sort_by=budget_used&order=desc&limit=25")
	require.Equal(t, 4, total)
	require.Equal(t, []string{"c-a", "c-d", "c-b", "c-c"}, ids)

	ids, _, _ = listIDs(t, h.getCustomers, path, "customers", "sort_by=budget_spent&order=desc&limit=25")
	require.Equal(t, []string{"c-b", "c-a", "c-d", "c-c"}, ids)

	ids, _, _ = listIDs(t, h.getCustomers, path, "customers", "sort_by=budget_limit&order=desc&limit=25")
	require.Equal(t, []string{"c-b", "c-a", "c-d", "c-c"}, ids, "the $100 limits (c-c's $10 plus its $90 override among them) order by amount spent")

	ids, _, _ = listIDs(t, h.getCustomers, path, "customers", "sort_by=name&limit=25")
	require.Equal(t, []string{"c-b", "c-a", "c-c", "c-d"}, ids, "names compare case-insensitively")

	ids, total, _ = listIDs(t, h.getCustomers, path, "customers", "sort_by=created_at&order=desc&limit=2&offset=1")
	require.Equal(t, 4, total)
	require.Equal(t, []string{"c-c", "c-b"}, ids)

	ids, _, _ = listIDs(t, h.getCustomers, path, "customers", "sort_by=rate_limit_used&limit=25")
	require.Equal(t, []string{"c-a", "c-b", "c-c", "c-d"}, ids, "nothing to compare keeps id order")

	// c-d sorts by its access profile's budget, but the row it returns still carries its own: none.
	var req fasthttp.Request
	req.SetRequestURI(path + "?sort_by=budget_used&order=desc&limit=25")
	rctx := &fasthttp.RequestCtx{}
	rctx.Init(&req, nil, nil)
	h.getCustomers(rctx)
	var listed struct {
		Customers []struct {
			ID      string                          `json:"id"`
			Budgets []configstoreTables.TableBudget `json:"budgets"`
		} `json:"customers"`
	}
	require.NoError(t, json.Unmarshal(rctx.Response.Body(), &listed))
	require.Equal(t, "c-d", listed.Customers[1].ID)
	require.Empty(t, listed.Customers[1].Budgets, "rows show the customer's own budgets, not the profile's")

	_, _, status := listIDs(t, h.getCustomers, path, "customers", "sort_by=bogus")
	require.Equal(t, fasthttp.StatusBadRequest, status)
	_, _, status = listIDs(t, h.getCustomers, path, "customers", "sort_by=name&order=sideways")
	require.Equal(t, fasthttp.StatusBadRequest, status)
}

func TestGetTeams_Sort(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	for id, name := range map[string]string{"t-a": "Ops", "t-b": "data", "t-c": "Eng"} {
		require.NoError(t, store.CreateTeam(context.Background(), &configstoreTables.TableTeam{ID: id, Name: name}))
	}
	storeOwnerLimit(t, store, configstoreTables.LimitScopeTeam, "t-a", configstoreTables.TableLimitWindow{ID: "w-a", ResetPeriod: "1h", MaxTokens: new(int64(1000))}, configstoreTables.TableLimitCounter{Tokens: 900})
	storeOwnerLimit(t, store, configstoreTables.LimitScopeTeam, "t-b", configstoreTables.TableLimitWindow{ID: "w-b", ResetPeriod: "1h", MaxRequests: new(int64(100))}, configstoreTables.TableLimitCounter{Requests: 20})

	const path = "/api/governance/teams"
	ids, total, _ := listIDs(t, h.getTeams, path, "teams", "sort_by=rate_limit_used&order=desc&limit=25")
	require.Equal(t, 3, total)
	require.Equal(t, []string{"t-a", "t-b", "t-c"}, ids)

	ids, _, _ = listIDs(t, h.getTeams, path, "teams", "sort_by=rate_limit_requests&order=desc")
	require.Equal(t, []string{"t-b", "t-a", "t-c"}, ids, "teams without a request limit go last")

	ids, _, _ = listIDs(t, h.getTeams, path, "teams", "sort_by=name&order=desc")
	require.Equal(t, []string{"t-a", "t-c", "t-b"}, ids)

	_, _, status := listIDs(t, h.getTeams, path, "teams", "sort_by=bogus")
	require.Equal(t, fasthttp.StatusBadRequest, status)
	_, _, status = listIDs(t, h.getTeams, path, "teams", "sort_by=name&order=sideways")
	require.Equal(t, fasthttp.StatusBadRequest, status)
}

func TestGetTeams_SortByAloneReturnsOnePage(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	for i := range 30 {
		require.NoError(t, store.CreateTeam(context.Background(), &configstoreTables.TableTeam{ID: fmt.Sprintf("t-%02d", i), Name: fmt.Sprintf("team %02d", i)}))
	}
	ids, total, status := listIDs(t, h.getTeams, "/api/governance/teams", "teams", "sort_by=name&order=desc")
	require.Equal(t, fasthttp.StatusOK, status)
	require.Equal(t, 30, total)
	require.Len(t, ids, 25, "sort_by switches to the paged path, whose default page is 25 rows")
	require.Equal(t, "t-29", ids[0])
}

// BenchmarkGetCustomers_Sort lists one page of 500 customers sorted by budget usage, which reads
// every customer a page at a time and sorts in memory, against the same page sorted by name.
func BenchmarkGetCustomers_Sort(b *testing.B) {
	store := newTestConfigStore(b)
	h := &GovernanceHandler{configStore: store}
	ctx := context.Background()
	for i := range 500 {
		id := fmt.Sprintf("c-%03d", i)
		require.NoError(b, store.CreateCustomer(ctx, &configstoreTables.TableCustomer{ID: id, Name: "customer " + id}))
		storeCustomerCap(b, store, id, 100, float64(i%100), 0)
	}
	for _, sortBy := range []string{"budget_used", "name"} {
		b.Run(sortBy, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				listIDs(b, h.getCustomers, "/api/governance/customers", "customers", "sort_by="+sortBy+"&order=desc&limit=25&offset=100")
			}
		})
	}
}

func TestGetCustomers_SortByBudgetLimitCountsTheOverride(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	for _, id := range []string{"c-fifty", "c-lifted"} {
		require.NoError(t, store.CreateCustomer(context.Background(), &configstoreTables.TableCustomer{ID: id, Name: id}))
	}
	storeCustomerCap(t, store, "c-fifty", 50, 0, 0)
	// $10 on its own, but a $90 override lifts it to $100, above the $50 customer.
	storeCustomerCap(t, store, "c-lifted", 10, 0, 90)

	ids, _, _ := listIDs(t, h.getCustomers, "/api/governance/customers", "customers", "sort_by=budget_limit&order=desc&limit=25")
	require.Equal(t, []string{"c-lifted", "c-fifty"}, ids)
	ids, _, _ = listIDs(t, h.getCustomers, "/api/governance/customers", "customers", "sort_by=budget_limit&order=asc&limit=25")
	require.Equal(t, []string{"c-fifty", "c-lifted"}, ids)
}
