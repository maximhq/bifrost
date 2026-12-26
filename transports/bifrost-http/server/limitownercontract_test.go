package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// The limit owner contract: every owner of budgets and rate limits behaves alike.
//
//   - (a) A calendar switch sent through the owner's update route, naming no limits, reaches every
//     limit the owner holds, every tier of a virtual key included, in both directions: switched on,
//     each open window moves onto the calendar grid with its usage kept, and reset_budget_usage on a
//     switch that names no budgets resets nothing; switched off, every limit is rolling again.
//   - (b) Every write response that shows a limit carries the usage memory counts for it, through
//     the governance store's OverlayLiveUsage, which here adds contract baselines as a store
//     counting usage on other nodes adds theirs.
//   - (c) A response shows memory's last resets and reset epochs, and a write keeps memory's usage
//     and epochs; a calendar switch moves no epoch.
//   - (d) Children a write deletes leave memory by ID: TestEveryChildRemovalDropsTheChildByID.

// limitOwnerSkips lists the owners and behaviours the contract's rows leave out, with the reason.
var limitOwnerSkips = map[string]string{
	"model config calendar switch":  "the model config route has no calendar field: a model config's flag is written by provider governance or by the virtual key that holds it, both rows here",
	"provider legacy limits":        "no route writes them and their holder has no calendar column, so they always reset on rolling windows",
	"config.json calendar adoption": "config.json declarations are synced and adopt the calendar in the database before the boot load, not through these routes: TestSQLite_CalendarAlignedSwitchedOnKeepsSpend (transports/bifrost-http/lib) covers them",
}

// Baselines the contract's governance store adds to every limit it holds, as a store counting usage
// on other nodes adds theirs.
const (
	contractBudgetBaseline  = 0.25
	contractTokenBaseline   = int64(5)
	contractRequestBaseline = int64(2)
)

// baselineStore is the governance store adding contractBudgetBaseline, contractTokenBaseline and
// contractRequestBaseline to every limit it holds when it overlays a response.
type baselineStore struct {
	*governance.LocalGovernanceStore
}

// OverlayLiveUsage overlays through the local store, then adds the contract baselines to every limit
// the store holds.
func (s baselineStore) OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit) {
	s.LocalGovernanceStore.OverlayLiveUsage(ctx, budgets, rateLimits)
	for _, group := range budgets {
		for i := range group {
			if heldBudget(s.LocalGovernanceStore, group[i].ID) != nil {
				group[i].CurrentUsage += contractBudgetBaseline
			}
		}
	}
	for _, rateLimit := range rateLimits {
		if rateLimit != nil && heldRateLimit(s.LocalGovernanceStore, rateLimit.ID) != nil {
			rateLimit.TokenCurrentUsage += contractTokenBaseline
			rateLimit.RequestCurrentUsage += contractRequestBaseline
		}
	}
}

// baselineManager is the server as the governance handler's manager, with responses overlaid by the
// governance store that adds contract baselines.
type baselineManager struct {
	*BifrostHTTPServer
	store baselineStore
}

// OverlayLiveUsage overlays through the store with baselines, as the server's own method does
// through the plugin's store.
func (m baselineManager) OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit) bool {
	m.store.OverlayLiveUsage(ctx, budgets, rateLimits)
	return true
}

// limitOwnerRouter registers the governance routes of a handler with the server as its manager,
// reading live usage from the server's governance store with contract baselines.
func limitOwnerRouter(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore) *router.Router {
	t.Helper()
	h, err := handlers.NewGovernanceHandler(baselineManager{BifrostHTTPServer: server, store: baselineStore{gs}}, server.Config.ConfigStore, server.Config.LiveStore, nil, nil, nil, nil)
	require.NoError(t, err)
	r := router.New()
	h.RegisterRoutes(r)
	return r
}

// contractRateLimit is a monthly token and request rate limit request in JSON, with maximum n.
func contractRateLimit(n int) string {
	return `{"token_max_limit":` + jsonNumber(n*10) + `,"token_reset_duration":"1M","request_max_limit":` + jsonNumber(n) + `,"request_reset_duration":"1M"}`
}

// contractKeyBody is a virtual key create body holding a monthly budget and rate limit on every
// tier: the key's own, the openai provider's and gpt-4o's under it.
var contractKeyBody = `{"name":"app","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) +
	`,"provider_configs":[{"provider":"openai","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) +
	`,"model_budgets":[{"model_name":"gpt-4o","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) + `}]}]}`

// limitOwner is one owner a contract row created: its update route, and reads of what the
// database holds for it.
type limitOwner struct {
	path string
	// opened is when the limits' windows began and boundary where the calendar puts them, for an owner whose limits
	// are not counted per month; zero for one whose limits are.
	opened, boundary time.Time
	// limits reads the IDs of every budget and rate limit the owner holds, on every tier.
	limits func(t *testing.T) (budgetIDs, rateLimitIDs []string)
	// flags reads the calendar flag of the owner and of every tier it holds.
	flags func(t *testing.T) map[string]bool
}

// openedLastYear is when the yearly limits of an owner began, and where the calendar puts them. A window clears its usage
// the moment its rolling period ends, with no sweep to wait for, so its period has to be one that began before the
// calendar's and still runs: a rolling year is 365 days, so on every day but the last of a leap year.
func openedLastYear() (opened, boundary time.Time) {
	boundary = time.Date(time.Now().UTC().Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	return boundary.Add(-time.Minute), boundary
}

// limitOwnerRow is one owner kind of the contract.
type limitOwnerRow struct {
	name string
	// create creates the owner through its create route, holding a monthly budget and a monthly
	// rate limit on every tier.
	create func(t *testing.T, server *BifrostHTTPServer, r *router.Router) limitOwner
}

// limitOwnerRows lists every owner kind whose routes switch the calendar.
func limitOwnerRows() []limitOwnerRow {
	ctx := context.Background()
	limitsOf := func(budgets []configstoreTables.TableBudget, rateLimitID *string) ([]string, []string) {
		var budgetIDs, rateLimitIDs []string
		for _, b := range budgets {
			budgetIDs = append(budgetIDs, b.ID)
		}
		if rateLimitID != nil {
			rateLimitIDs = append(rateLimitIDs, *rateLimitID)
		}
		return budgetIDs, rateLimitIDs
	}
	return []limitOwnerRow{
		{
			name: "virtual key, every tier",
			create: func(t *testing.T, server *BifrostHTTPServer, r *router.Router) limitOwner {
				libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/virtual-keys", strings.ReplaceAll(contractKeyBody, "1M", "1Y"))
				require.Equal(t, fasthttp.StatusOK, status, body)
				id := createdID(t, body, "virtual_key")
				tiers := func(t *testing.T) []configstoreTables.TableModelConfig {
					configs, err := server.Config.ConfigStore.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{id})
					require.NoError(t, err)
					require.Len(t, configs, 3, "the key's own tier, the provider's and the model's")
					return configs
				}
				opened, boundary := openedLastYear()
				return limitOwner{
					path:   "/api/governance/virtual-keys/" + id,
					opened: opened, boundary: boundary,
					limits: func(t *testing.T) ([]string, []string) {
						var budgetIDs, rateLimitIDs []string
						for _, mc := range tiers(t) {
							b, rl := limitsOf(mc.Budgets, mc.RateLimitID)
							budgetIDs, rateLimitIDs = append(budgetIDs, b...), append(rateLimitIDs, rl...)
						}
						return budgetIDs, rateLimitIDs
					},
					flags: func(t *testing.T) map[string]bool {
						vk, err := server.Config.ConfigStore.GetVirtualKey(ctx, id)
						require.NoError(t, err)
						out := map[string]bool{"key": vk.CalendarAligned}
						for _, mc := range tiers(t) {
							name := "tier " + mc.ModelName
							if mc.Provider != nil {
								name += " of " + *mc.Provider
							}
							out[name] = mc.CalendarAligned
						}
						return out
					},
				}
			},
		},
		{
			name: "team",
			create: func(t *testing.T, server *BifrostHTTPServer, r *router.Router) limitOwner {
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/teams", strings.ReplaceAll(`{"name":"Platform","budgets":[`+budget(10, "1M")+`],"rate_limit":`+contractRateLimit(100)+`}`, "1M", "1Y"))
				require.Equal(t, fasthttp.StatusOK, status, body)
				id := createdID(t, body, "team")
				read := func(t *testing.T) *configstoreTables.TableTeam {
					team, err := server.Config.ConfigStore.GetTeam(ctx, id)
					require.NoError(t, err)
					return team
				}
				opened, boundary := openedLastYear()
				return limitOwner{
					path:   "/api/governance/teams/" + id,
					opened: opened, boundary: boundary,
					limits: func(t *testing.T) ([]string, []string) {
						team := read(t)
						return limitsOf(team.Budgets, team.RateLimitID)
					},
					flags: func(t *testing.T) map[string]bool { return map[string]bool{"team": read(t).CalendarAligned} },
				}
			},
		},
		{
			name: "customer",
			create: func(t *testing.T, server *BifrostHTTPServer, r *router.Router) limitOwner {
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/customers", strings.ReplaceAll(`{"name":"Acme","budgets":[`+budget(10, "1M")+`],"rate_limit":`+contractRateLimit(100)+`}`, "1M", "1Y"))
				require.Equal(t, fasthttp.StatusOK, status, body)
				id := createdID(t, body, "customer")
				read := func(t *testing.T) *configstoreTables.TableCustomer {
					customer, err := server.Config.ConfigStore.GetCustomer(ctx, id)
					require.NoError(t, err)
					return customer
				}
				opened, boundary := openedLastYear()
				return limitOwner{
					path:   "/api/governance/customers/" + id,
					opened: opened, boundary: boundary,
					limits: func(t *testing.T) ([]string, []string) {
						customer := read(t)
						return limitsOf(customer.Budgets, customer.RateLimitID)
					},
					flags: func(t *testing.T) map[string]bool { return map[string]bool{"customer": read(t).CalendarAligned} },
				}
			},
		},
		{
			name: "provider governance",
			create: func(t *testing.T, server *BifrostHTTPServer, r *router.Router) limitOwner {
				libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/providers/openai", strings.ReplaceAll(`{"budgets":[`+budget(10, "1M")+`],"rate_limit":`+contractRateLimit(100)+`}`, "1M", "1Y"))
				require.Equal(t, fasthttp.StatusOK, status, body)
				provider := string(schemas.OpenAI)
				read := func(t *testing.T) *configstoreTables.TableModelConfig {
					mc, err := server.Config.ConfigStore.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &provider)
					require.NoError(t, err)
					return mc
				}
				opened, boundary := openedLastYear()
				return limitOwner{
					path:   "/api/governance/providers/openai",
					opened: opened, boundary: boundary,
					limits: func(t *testing.T) ([]string, []string) { mc := read(t); return limitsOf(mc.Budgets, mc.RateLimitID) },
					flags: func(t *testing.T) map[string]bool {
						return map[string]bool{"provider governance": read(t).CalendarAligned}
					},
				}
			},
		},
	}
}

// heldBudget is what memory holds of a budget, or of the window that has its ID, nil when it holds neither.
func heldBudget(gs *governance.LocalGovernanceStore, id string) *configstoreTables.TableBudget {
	if live := gs.LoadBudget(context.Background(), id); live != nil {
		return live
	}
	shown := []configstoreTables.TableBudget{{ID: id}}
	gs.OverlayLimitUsage([][]configstoreTables.TableBudget{shown}, nil, nil)
	if shown[0].LastReset.IsZero() {
		return nil
	}
	return &shown[0]
}

// heldRateLimit is what memory holds of a rate limit, or of the limit that has its ID, nil when it holds neither.
func heldRateLimit(gs *governance.LocalGovernanceStore, id string) *configstoreTables.TableRateLimit {
	if live := gs.LoadRateLimit(context.Background(), id); live != nil {
		return live
	}
	shown := &configstoreTables.TableRateLimit{ID: id}
	gs.OverlayLimitUsage(nil, []*configstoreTables.TableRateLimit{shown}, nil)
	if shown.TokenLastReset.IsZero() && shown.RequestLastReset.IsZero() {
		return nil
	}
	return shown
}

// limitWindowIDs lists the windows of a limit that cap tokens or requests, none when memory holds no such limit.
func limitWindowIDs(gs *governance.LocalGovernanceStore, limitID string) []string {
	var ids []string
	_, windows := gs.LimitUse(schemas.LimitRef{ID: limitID}, nil)
	for _, w := range windows {
		if w.MaxTokens != nil || w.MaxRequests != nil {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// countOnLimit clears what the limit's owner used of these windows and counts used on each instead. It reports false
// when memory holds none of them.
func countOnLimit(gs *governance.LocalGovernanceStore, windowIDs []string, used governance.CounterUsage) bool {
	counted := false
	for _, id := range windowIDs {
		counted = gs.UpdateLimitCounter(governance.CounterKey{WindowID: id}, func(st governance.CounterState) governance.CounterState {
			st.ResetAt = time.Now().UnixNano()
			st.TotalUsage.Cost += used.Cost
			st.TotalUsage.Tokens += used.Tokens
			st.TotalUsage.Requests += used.Requests
			return st
		}) || counted
	}
	return counted
}

// storedBudget is what the database holds of a budget, or of the window that has its ID.
func storedBudget(t *testing.T, server *BifrostHTTPServer, id string) *configstoreTables.TableBudget {
	t.Helper()
	rows, err := server.Config.ConfigStore.GetBudgets(context.Background())
	require.NoError(t, err)
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	require.Fail(t, "the database holds no budget", id)
	return nil
}

// storedRateLimit is what the database holds of a rate limit, or of the limit that has its ID.
func storedRateLimit(t *testing.T, server *BifrostHTTPServer, id string) *configstoreTables.TableRateLimit {
	t.Helper()
	rows, err := server.Config.ConfigStore.GetRateLimits(context.Background())
	require.NoError(t, err)
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	require.Fail(t, "the database holds no rate limit", id)
	return nil
}

// ageLimits puts every limit in budgetIDs and rateLimitIDs in a window opened at opened, with usage
// counted in it, as an owner holding them since then would: their rows are rewritten, and their
// records dropped and read again, so memory takes them from the rows as limits it first sees.
func ageLimits(t *testing.T, server *BifrostHTTPServer, opened time.Time, budgetIDs, rateLimitIDs []string) {
	t.Helper()
	ctx := context.Background()
	db := server.Config.ConfigStore.DB().Session(&gorm.Session{SkipHooks: true})
	require.NoError(t, db.Model(&configstoreTables.TableBudget{}).Where("id IN ?", budgetIDs).
		Updates(map[string]any{"last_reset": opened, "current_usage": 7}).Error)
	require.NoError(t, db.Model(&configstoreTables.TableRateLimit{}).Where("id IN ?", rateLimitIDs).
		Updates(map[string]any{"token_last_reset": opened, "request_last_reset": opened, "token_current_usage": 17, "request_current_usage": 19}).Error)
	windows := map[string]governance.CounterUsage{}
	for _, id := range budgetIDs {
		windows[id] = governance.CounterUsage{Cost: 7}
	}
	for _, limitID := range rateLimitIDs {
		var ids []string
		require.NoError(t, db.Model(&configstoreTables.TableLimitWindow{}).Where("limit_id = ? AND (max_tokens IS NOT NULL OR max_requests IS NOT NULL)", limitID).Pluck("id", &ids).Error)
		for _, id := range ids {
			windows[id] = governance.CounterUsage{Cost: windows[id].Cost, Tokens: 17, Requests: 19}
		}
	}
	var drop, read []livestore.Ref
	for id, used := range windows {
		var window configstoreTables.TableLimitWindow
		found := db.Where("id = ?", id).Limit(1).Find(&window)
		require.NoError(t, found.Error)
		if found.RowsAffected == 0 {
			continue
		}
		require.NoError(t, db.Model(&window).UpdateColumn("created_at", opened).Error)
		require.NoError(t, db.Save(&configstoreTables.TableLimitCounter{WindowID: id, Cost: used.Cost, Tokens: used.Tokens, Requests: used.Requests, WindowStart: &opened}).Error)
		drop = append(drop, livestore.Ref{Kind: livestore.KindLimit, ID: window.LimitID, Remove: true})
		read = append(read, livestore.Ref{Kind: livestore.KindLimit, ID: window.LimitID})
	}
	for _, id := range budgetIDs {
		drop = append(drop, livestore.Ref{Kind: livestore.KindBudget, ID: id, Remove: true})
		read = append(read, livestore.Ref{Kind: livestore.KindBudget, ID: id})
	}
	for _, id := range rateLimitIDs {
		drop = append(drop, livestore.Ref{Kind: livestore.KindRateLimit, ID: id, Remove: true})
		read = append(read, livestore.Ref{Kind: livestore.KindRateLimit, ID: id})
	}
	require.NoError(t, server.Config.LiveStore.Refresh(ctx, drop))
	plugin, err := server.getGovernancePlugin()
	require.NoError(t, err)
	require.NoError(t, plugin.GetGovernanceStore().LoadLimitCounters(ctx, "", "", slices.Collect(maps.Keys(windows))))
	require.NoError(t, server.Config.LiveStore.Refresh(ctx, read))
}

// requireRecordsAligned checks that the record of every limit carries want as its calendar flag.
func requireRecordsAligned(t *testing.T, server *BifrostHTTPServer, want bool, budgetIDs, rateLimitIDs []string) {
	t.Helper()
	for _, id := range rateLimitIDs {
		if rec, ok := server.Config.LiveStore.Collections.Limits.Get(id); ok {
			require.Equal(t, want, rec.CalendarAligned, "limit %s takes the switch", id)
			return // the budgets and the rate limit of the owner are this one limit
		}
	}
	for _, id := range budgetIDs {
		rec, ok := server.Config.LiveStore.Collections.Budgets.Get(id)
		require.True(t, ok, "budget %s", id)
		require.Equal(t, want, rec.IsCalendarAligned, "budget %s takes the switch", id)
	}
	for _, id := range rateLimitIDs {
		rec, ok := server.Config.LiveStore.Collections.RateLimits.Get(id)
		require.True(t, ok, "rate limit %s", id)
		require.Equal(t, want, rec.IsCalendarAligned, "rate limit %s takes the switch", id)
	}
}

// requireWindowsAdopted checks that memory still counts the aged usage of every limit, in a window
// moved to start at lastReset with no reset epoch, that the database keeps the usage too, and that
// no window is due.
func requireWindowsAdopted(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, lastReset time.Time, budgetIDs, rateLimitIDs []string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range budgetIDs {
		live := heldBudget(gs, id)
		require.Equal(t, 7.0, live.CurrentUsage, "budget %s keeps its usage", id)
		require.True(t, live.LastReset.Equal(lastReset), "budget %s window starts at %s, not %s", id, lastReset, live.LastReset)
		require.Zero(t, live.UsageResetEpoch, "budget %s: no reset happened", id)
		row := storedBudget(t, server, id)
		require.Equal(t, 7.0, row.CurrentUsage, "budget %s row keeps its usage", id)
	}
	for _, id := range rateLimitIDs {
		live := heldRateLimit(gs, id)
		require.Equal(t, int64(17), live.TokenCurrentUsage, "rate limit %s keeps its token usage", id)
		require.Equal(t, int64(19), live.RequestCurrentUsage, "rate limit %s keeps its request usage", id)
		require.True(t, live.TokenLastReset.Equal(lastReset), "rate limit %s token window starts at %s, not %s", id, lastReset, live.TokenLastReset)
		require.True(t, live.RequestLastReset.Equal(lastReset), "rate limit %s request window starts at %s, not %s", id, lastReset, live.RequestLastReset)
		require.Zero(t, live.TokenUsageResetEpoch, "rate limit %s: no reset happened", id)
		require.Zero(t, live.RequestUsageResetEpoch, "rate limit %s: no reset happened", id)
	}
	require.Empty(t, gs.ResetExpiredBudgetsInMemory(ctx, false, budgetIDs...), "no budget window is due")
	require.Empty(t, gs.ResetExpiredRateLimitsInMemory(ctx, false, rateLimitIDs...), "no rate limit window is due")
}

// requireFlags checks that the owner and every tier it holds carry want as their calendar flag in
// the database.
func requireFlags(t *testing.T, owner limitOwner, want bool) {
	t.Helper()
	for name, aligned := range owner.flags(t) {
		require.Equal(t, want, aligned, "%s takes the switch", name)
	}
}

// TestEveryLimitOwnerTakesTheCalendarSwitchOnEveryTier checks contract column (a): a calendar
// switch through an owner's update route that names no limits, with reset_budget_usage set,
// reaches every limit the owner holds on every tier. Switched on, each window opened before this
// month's boundary moves onto it with its usage kept in memory and in the database and no reset
// epoch; switched off, the owner, every tier and every limit is rolling again, and the write leaves
// the usage, windows and reset epochs memory held as they were.
func TestEveryLimitOwnerTakesTheCalendarSwitchOnEveryTier(t *testing.T) {
	for name, reason := range limitOwnerSkips {
		t.Run(name, func(t *testing.T) { t.Skip(reason) })
	}
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for _, row := range limitOwnerRows() {
		t.Run(row.name, func(t *testing.T) {
			server, gs := governedServer(t)
			r := limitOwnerRouter(t, server, gs)
			owner := row.create(t, server, r)
			budgetIDs, rateLimitIDs := owner.limits(t)
			require.NotEmpty(t, budgetIDs)
			require.NotEmpty(t, rateLimitIDs)
			opened, boundary := monthStart.Add(-10*24*time.Hour), monthStart
			if !owner.opened.IsZero() {
				opened, boundary = owner.opened, owner.boundary
			}
			ageLimits(t, server, opened, budgetIDs, rateLimitIDs)
			requireFlags(t, owner, false)

			status, body := callGovernanceRoute(r, fasthttp.MethodPut, owner.path, `{"calendar_aligned":true,"reset_budget_usage":true}`)
			require.Equal(t, fasthttp.StatusOK, status, body)
			requireFlags(t, owner, true)
			requireRecordsAligned(t, server, true, budgetIDs, rateLimitIDs)
			requireWindowsAdopted(t, server, gs, boundary, budgetIDs, rateLimitIDs)
			adopted := limitsHeld(t, gs, budgetIDs, rateLimitIDs)

			status, body = callGovernanceRoute(r, fasthttp.MethodPut, owner.path, `{"calendar_aligned":false}`)
			require.Equal(t, fasthttp.StatusOK, status, body)
			requireFlags(t, owner, false)
			requireRecordsAligned(t, server, false, budgetIDs, rateLimitIDs)
			if !owner.opened.IsZero() {
				// A limit with windows counts its rolling periods from its creation again.
				for id, b := range adopted.budgets {
					b.LastReset = opened
					adopted.budgets[id] = b
				}
				for id, rl := range adopted.rateLimits {
					rl.TokenLastReset, rl.RequestLastReset = opened, opened
					adopted.rateLimits[id] = rl
				}
			}
			requireUsageKept(t, gs, adopted)
		})
	}
}

// limitsShown reads every budget and rate limit a response body shows, wherever it nests them, by
// ID. A limit shown more than once must show the same usage, window and reset each time.
func limitsShown(t *testing.T, body string) (budgets map[string]configstoreTables.TableBudget, rateLimits map[string]configstoreTables.TableRateLimit) {
	t.Helper()
	// Numbers decode as json.Number, so a reset epoch (Unix nanoseconds, above 2^53) keeps every digit
	// through the re-marshal below.
	var doc any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&doc), body)
	budgets, rateLimits = map[string]configstoreTables.TableBudget{}, map[string]configstoreTables.TableRateLimit{}
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			_, hasID := node["id"]
			_, isBudget := node["current_usage"]
			_, isRateLimit := node["token_current_usage"]
			if hasID && (isBudget || isRateLimit) {
				raw, err := json.Marshal(node)
				require.NoError(t, err)
				// A limit the body shows more than once must show the same usage and window each time,
				// so a stale occurrence cannot hide behind a correct one.
				if isBudget {
					var b configstoreTables.TableBudget
					require.NoError(t, json.Unmarshal(raw, &b))
					if seen, ok := budgets[b.ID]; ok {
						require.Equal(t, seen.CurrentUsage, b.CurrentUsage, "budget %s shows one usage everywhere: %s", b.ID, body)
						require.True(t, seen.LastReset.Equal(b.LastReset), "budget %s shows one window everywhere: %s", b.ID, body)
						require.Equal(t, seen.UsageResetEpoch, b.UsageResetEpoch, "budget %s shows one reset everywhere: %s", b.ID, body)
					}
					budgets[b.ID] = b
				} else {
					var rl configstoreTables.TableRateLimit
					require.NoError(t, json.Unmarshal(raw, &rl))
					if seen, ok := rateLimits[rl.ID]; ok {
						require.Equal(t, [2]int64{seen.TokenCurrentUsage, seen.RequestCurrentUsage}, [2]int64{rl.TokenCurrentUsage, rl.RequestCurrentUsage}, "rate limit %s shows one usage everywhere: %s", rl.ID, body)
						require.True(t, seen.TokenLastReset.Equal(rl.TokenLastReset) && seen.RequestLastReset.Equal(rl.RequestLastReset), "rate limit %s shows one window everywhere: %s", rl.ID, body)
						require.Equal(t, [2]int64{seen.TokenUsageResetEpoch, seen.RequestUsageResetEpoch}, [2]int64{rl.TokenUsageResetEpoch, rl.RequestUsageResetEpoch}, "rate limit %s shows one reset everywhere: %s", rl.ID, body)
					}
					rateLimits[rl.ID] = rl
				}
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(doc)
	return budgets, rateLimits
}

// heldUsage is what memory showed, by ID, for a set of budgets and rate limits at one moment, such
// as right after a seeding counted usage on them: the usage, last resets and reset epochs a write
// must keep.
type heldUsage struct {
	budgets    map[string]configstoreTables.TableBudget
	rateLimits map[string]configstoreTables.TableRateLimit
}

// countUsage gives every limit in budgetIDs and rateLimitIDs a reset epoch and usage in memory: an
// operator reset now, then 3 dollars, 40 tokens and one request counted since. It returns what
// memory then holds for each.
func countUsage(t *testing.T, gs *governance.LocalGovernanceStore, budgetIDs, rateLimitIDs []string) heldUsage {
	t.Helper()
	ctx := context.Background()
	resetAt := time.Now()
	for _, id := range budgetIDs {
		if countOnLimit(gs, []string{id}, governance.CounterUsage{Cost: 3}) {
			continue
		}
		_, ok := gs.ResetBudgetAt(ctx, id, resetAt)
		require.True(t, ok, "budget %s", id)
		require.NoError(t, gs.BumpBudgetUsage(ctx, id, 3))
	}
	for _, id := range rateLimitIDs {
		if countOnLimit(gs, limitWindowIDs(gs, id), governance.CounterUsage{Tokens: 40, Requests: 1}) {
			continue
		}
		_, ok := gs.ResetRateLimitAt(ctx, id, &resetAt, &resetAt)
		require.True(t, ok, "rate limit %s", id)
		require.NoError(t, gs.BumpRateLimitUsage(ctx, id, 40, true, true))
	}
	held := limitsHeld(t, gs, budgetIDs, rateLimitIDs)
	for id, b := range held.budgets {
		require.NotZero(t, b.UsageResetEpoch, "budget %s has a reset epoch", id)
	}
	for id, rl := range held.rateLimits {
		require.NotZero(t, rl.TokenUsageResetEpoch, "rate limit %s has a token reset epoch", id)
		require.NotZero(t, rl.RequestUsageResetEpoch, "rate limit %s has a request reset epoch", id)
	}
	return held
}

// limitsHeld reads what memory holds for every limit in budgetIDs and rateLimitIDs.
func limitsHeld(t *testing.T, gs *governance.LocalGovernanceStore, budgetIDs, rateLimitIDs []string) heldUsage {
	t.Helper()
	held := heldUsage{budgets: map[string]configstoreTables.TableBudget{}, rateLimits: map[string]configstoreTables.TableRateLimit{}}
	for _, id := range budgetIDs {
		live := heldBudget(gs, id)
		require.NotNil(t, live, "memory holds budget %s", id)
		held.budgets[id] = *live
	}
	for _, id := range rateLimitIDs {
		live := heldRateLimit(gs, id)
		require.NotNil(t, live, "memory holds rate limit %s", id)
		held.rateLimits[id] = *live
	}
	return held
}

// requireUsageKept fails unless memory still shows every limit in held with the usage, last resets
// and reset epochs it showed when held was taken, whatever a write changed in its settings.
func requireUsageKept(t *testing.T, gs *governance.LocalGovernanceStore, held heldUsage) {
	t.Helper()
	for id, was := range held.budgets {
		live := heldBudget(gs, id)
		require.NotNil(t, live, "memory holds budget %s", id)
		require.Equal(t, was.CurrentUsage, live.CurrentUsage, "the write keeps budget %s's usage", id)
		require.True(t, was.LastReset.Equal(live.LastReset), "the write keeps budget %s's last reset", id)
		require.Equal(t, was.UsageResetEpoch, live.UsageResetEpoch, "the write keeps budget %s's reset epoch", id)
	}
	for id, was := range held.rateLimits {
		live := heldRateLimit(gs, id)
		require.NotNil(t, live, "memory holds rate limit %s", id)
		require.Equal(t, [2]int64{was.TokenCurrentUsage, was.RequestCurrentUsage}, [2]int64{live.TokenCurrentUsage, live.RequestCurrentUsage}, "the write keeps rate limit %s's token and request usage", id)
		require.True(t, was.TokenLastReset.Equal(live.TokenLastReset) && was.RequestLastReset.Equal(live.RequestLastReset), "the write keeps rate limit %s's last resets", id)
		require.Equal(t, [2]int64{was.TokenUsageResetEpoch, was.RequestUsageResetEpoch}, [2]int64{live.TokenUsageResetEpoch, live.RequestUsageResetEpoch}, "the write keeps rate limit %s's reset epochs", id)
	}
}

// responseRow is one write route whose response shows limits.
type responseRow struct {
	name string
	// write seeds what the write needs through the create routes and sends it, returning the
	// response and what memory held for the limits the seeding counted usage on, which the write
	// must keep.
	write func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (status int, body string, counted heldUsage)
	// budgets and rateLimits are how many of each the response shows.
	budgets, rateLimits int
}

// responseRows lists every write route whose response shows budgets or rate limits.
func responseRows() []responseRow {
	create := func(t *testing.T, r *router.Router, method, path, body string) string {
		t.Helper()
		status, answer := callGovernanceRoute(r, method, path, body)
		require.Equal(t, fasthttp.StatusOK, status, answer)
		return answer
	}
	// seeded creates through path with body and counts usage on every limit the answer shows,
	// returning the answer and what memory then holds for those limits.
	seeded := func(t *testing.T, gs *governance.LocalGovernanceStore, r *router.Router, method, path, body string) (string, heldUsage) {
		t.Helper()
		answer := create(t, r, method, path, body)
		budgets, rateLimits := limitsShown(t, answer)
		var budgetIDs, rateLimitIDs []string
		for id := range budgets {
			budgetIDs = append(budgetIDs, id)
		}
		for id := range rateLimits {
			rateLimitIDs = append(rateLimitIDs, id)
		}
		return answer, countUsage(t, gs, budgetIDs, rateLimitIDs)
	}
	teamBody := `{"name":"Platform","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) + `}`
	customerBody := `{"name":"Acme","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) + `}`
	modelBody := `{"model_name":"gpt-4o","budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) + `}`
	providerBody := `{"budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100) + `}`
	raised := `"budgets":[` + budget(20, "1M") + `],"rate_limit":` + contractRateLimit(200)
	openai := func(t *testing.T, server *BifrostHTTPServer) {
		libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
	}
	return []responseRow{
		{
			name: "virtual key create",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				return status, body, heldUsage{}
			},
			budgets: 3, rateLimits: 3,
		},
		{
			name: "virtual key update",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/virtual-keys/"+createdID(t, answer, "virtual_key"), `{"name":"app renamed",`+raised+`}`)
				return status, body, counted
			},
			budgets: 3, rateLimits: 3,
		},
		{
			name: "virtual key rotate",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/virtual-keys/"+createdID(t, answer, "virtual_key")+"/rotate", ``)
				return status, body, counted
			},
			budgets: 3, rateLimits: 3,
		},
		{
			name: "virtual key bulk rotate",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/virtual-keys/rotate", `{"ids":["`+createdID(t, answer, "virtual_key")+`"]}`)
				return status, body, counted
			},
			budgets: 3, rateLimits: 3,
		},
		{
			name: "virtual key budget override",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				id := createdID(t, answer, "virtual_key")
				configs, err := server.Config.ConfigStore.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{id})
				require.NoError(t, err)
				var budgetID string
				for _, mc := range configs {
					if mc.Provider == nil {
						budgetID = mc.Budgets[0].ID
					}
				}
				require.NotEmpty(t, budgetID)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/virtual-keys/"+id+"/budgets/"+budgetID+"/override", `{"amount":5,"mode":"forever"}`)
				return status, body, counted
			},
			budgets: 1,
		},
		{
			name: "virtual key budget override clear",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/virtual-keys", contractKeyBody)
				id := createdID(t, answer, "virtual_key")
				configs, err := server.Config.ConfigStore.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{id})
				require.NoError(t, err)
				var budgetID string
				for _, mc := range configs {
					if mc.Provider == nil {
						budgetID = mc.Budgets[0].ID
					}
				}
				require.NotEmpty(t, budgetID)
				override := "/api/governance/virtual-keys/" + id + "/budgets/" + budgetID + "/override"
				create(t, r, fasthttp.MethodPut, override, `{"amount":5,"mode":"forever"}`)
				status, body := callGovernanceRoute(r, fasthttp.MethodDelete, override, ``)
				return status, body, counted
			},
			budgets: 1,
		},
		{
			name: "team create",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/teams", teamBody)
				return status, body, heldUsage{}
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "team update",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/teams", teamBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/teams/"+createdID(t, answer, "team"), `{"name":"Platform renamed",`+raised+`}`)
				return status, body, counted
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "customer create",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/customers", customerBody)
				return status, body, heldUsage{}
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "customer update",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/customers", customerBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/customers/"+createdID(t, answer, "customer"), `{"name":"Acme renamed",`+raised+`}`)
				return status, body, counted
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "model config create",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				status, body := callGovernanceRoute(r, fasthttp.MethodPost, "/api/governance/model-configs", modelBody)
				return status, body, heldUsage{}
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "model config update",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				answer, counted := seeded(t, gs, r, fasthttp.MethodPost, "/api/governance/model-configs", modelBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/model-configs/"+createdID(t, answer, "model_config"), `{"model_name":"gpt-4o",`+raised+`}`)
				return status, body, counted
			},
			budgets: 1, rateLimits: 1,
		},
		{
			name: "provider governance update",
			write: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore, r *router.Router) (int, string, heldUsage) {
				openai(t, server)
				_, counted := seeded(t, gs, r, fasthttp.MethodPut, "/api/governance/providers/openai", providerBody)
				status, body := callGovernanceRoute(r, fasthttp.MethodPut, "/api/governance/providers/openai", `{`+raised+`}`)
				return status, body, counted
			},
			budgets: 1, rateLimits: 1,
		},
	}
}

// TestAUsageResetAnswersTheUsageTheResetLeft checks that a write which resets usage resets the
// budgets it names and answers what memory counts after the reset: the owner's own budgets read zero
// in memory with the last reset and reset epoch they held, since an operator reset keeps the window
// and only a window reset moves the epoch; every other budget and every rate limit keeps the usage,
// last resets and reset epochs it held; and every budget and rate limit the response shows matches
// memory plus the baselines, with memory's last resets and reset epochs, so a read right after the
// write shows the same figure.
func TestAUsageResetAnswersTheUsageTheResetLeft(t *testing.T) {
	reset := `"reset_budget_usage":true,"budgets":[` + budget(20, "1M") + `],"rate_limit":` + contractRateLimit(200)
	owned := `"budgets":[` + budget(10, "1M") + `],"rate_limit":` + contractRateLimit(100)
	rows := []struct {
		name, createPath, createBody, createdKey, updateMethod, updatePath, updateBody string
		openai                                                                         bool
	}{
		{name: "virtual key update", createPath: "/api/governance/virtual-keys", createBody: contractKeyBody, createdKey: "virtual_key", updateMethod: fasthttp.MethodPut, updatePath: "/api/governance/virtual-keys/", updateBody: `{"name":"app renamed",` + reset + `}`, openai: true},
		{name: "team update", createPath: "/api/governance/teams", createBody: `{"name":"Platform",` + owned + `}`, createdKey: "team", updateMethod: fasthttp.MethodPut, updatePath: "/api/governance/teams/", updateBody: `{"name":"Platform renamed",` + reset + `}`},
		{name: "customer update", createPath: "/api/governance/customers", createBody: `{"name":"Acme",` + owned + `}`, createdKey: "customer", updateMethod: fasthttp.MethodPut, updatePath: "/api/governance/customers/", updateBody: `{"name":"Acme renamed",` + reset + `}`},
		{name: "model config update", createPath: "/api/governance/model-configs", createBody: `{"model_name":"gpt-4o",` + owned + `}`, createdKey: "model_config", updateMethod: fasthttp.MethodPut, updatePath: "/api/governance/model-configs/", updateBody: `{"model_name":"gpt-4o",` + reset + `}`},
		{name: "provider governance update", createPath: "/api/governance/providers/openai", createBody: `{` + owned + `}`, updateMethod: fasthttp.MethodPut, updatePath: "/api/governance/providers/openai", updateBody: `{` + reset + `}`, openai: true},
	}
	// The reset clears a whole window of a limit with windows, the tokens and requests a budget's window counts too, so
	// these owners' rate limits have a period of their own.
	for i := range rows {
		for _, body := range []*string{&rows[i].createBody, &rows[i].updateBody} {
			budgets, rateLimit, _ := strings.Cut(*body, `"rate_limit"`)
			*body = budgets + `"rate_limit"` + strings.ReplaceAll(rateLimit, "1M", "1w")
		}
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			server, gs := governedServer(t)
			r := limitOwnerRouter(t, server, gs)
			if row.openai {
				libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
			}
			createMethod := fasthttp.MethodPost
			if row.createdKey == "" {
				createMethod = fasthttp.MethodPut
			}
			status, answer := callGovernanceRoute(r, createMethod, row.createPath, row.createBody)
			require.Equal(t, fasthttp.StatusOK, status, answer)
			budgets, rateLimits := limitsShown(t, answer)
			var budgetIDs, rateLimitIDs []string
			for id := range budgets {
				budgetIDs = append(budgetIDs, id)
			}
			for id := range rateLimits {
				rateLimitIDs = append(rateLimitIDs, id)
			}
			held := countUsage(t, gs, budgetIDs, rateLimitIDs)
			owner := row.createdKey
			if owner == "" {
				owner = "provider"
			}
			named := ownBudgetIDs(t, answer, owner)
			require.NotEmpty(t, named, answer)
			path := row.updatePath
			if row.createdKey != "" {
				path += createdID(t, answer, row.createdKey)
			}
			status, body := callGovernanceRoute(r, row.updateMethod, path, row.updateBody)
			require.Equal(t, fasthttp.StatusOK, status, body)
			kept := heldUsage{budgets: map[string]configstoreTables.TableBudget{}, rateLimits: held.rateLimits}
			for id, b := range held.budgets {
				kept.budgets[id] = b
			}
			for _, id := range named {
				was, ok := kept.budgets[id]
				require.True(t, ok, "the seeding counted on budget %s", id)
				delete(kept.budgets, id)
				live := heldBudget(gs, id)
				require.NotNil(t, live, "memory holds budget %s", id)
				require.Zero(t, live.CurrentUsage, "the write resets budget %s, which it names", id)
				require.True(t, live.LastReset.Equal(was.LastReset), "the reset of budget %s keeps its window", id)
				require.Equal(t, was.UsageResetEpoch, live.UsageResetEpoch, "the reset of budget %s keeps its reset epoch", id)
			}
			requireUsageKept(t, gs, kept)
			shown, shownRateLimits := limitsShown(t, body)
			require.NotEmpty(t, shown, body)
			for id, b := range shown {
				live := heldBudget(gs, id)
				require.NotNil(t, live, "memory holds budget %s", id)
				require.Equal(t, live.CurrentUsage+contractBudgetBaseline, b.CurrentUsage, "budget %s shows the usage memory counts after the write", id)
				require.True(t, b.LastReset.Equal(live.LastReset), "budget %s shows memory's last reset after the write", id)
				require.Equal(t, live.UsageResetEpoch, b.UsageResetEpoch, "budget %s shows memory's reset epoch after the write", id)
			}
			for id, rl := range shownRateLimits {
				live := heldRateLimit(gs, id)
				require.NotNil(t, live, "memory holds rate limit %s", id)
				require.Equal(t, [2]int64{live.TokenCurrentUsage + contractTokenBaseline, live.RequestCurrentUsage + contractRequestBaseline}, [2]int64{rl.TokenCurrentUsage, rl.RequestCurrentUsage}, "rate limit %s shows the usage memory counts after the write", id)
				require.True(t, rl.TokenLastReset.Equal(live.TokenLastReset) && rl.RequestLastReset.Equal(live.RequestLastReset), "rate limit %s shows memory's last resets after the write", id)
				require.Equal(t, [2]int64{live.TokenUsageResetEpoch, live.RequestUsageResetEpoch}, [2]int64{rl.TokenUsageResetEpoch, rl.RequestUsageResetEpoch}, "rate limit %s shows memory's reset epochs after the write", id)
			}
		})
	}
}

// TestEveryLimitResponseCarriesLiveUsage checks contract columns (b) and (c): every write response
// that shows a budget or rate limit shows its row as stored, with the limits the write saved, and
// the usage memory counts for it plus the baselines the governance store reports, with memory's
// last resets and reset epochs, and a write that rewrites a limit keeps the token and request
// usage, last resets and reset epochs memory held for it.
func TestEveryLimitResponseCarriesLiveUsage(t *testing.T) {
	for _, row := range responseRows() {
		t.Run(row.name, func(t *testing.T) {
			server, gs := governedServer(t)
			r := limitOwnerRouter(t, server, gs)
			status, body, counted := row.write(t, server, gs, r)
			require.Equal(t, fasthttp.StatusOK, status, body)
			budgets, rateLimits := limitsShown(t, body)
			require.Len(t, budgets, row.budgets, body)
			require.Len(t, rateLimits, row.rateLimits, body)
			for id, b := range budgets {
				row := storedBudget(t, server, id)
				require.Equal(t, row.MaxLimit, b.MaxLimit, "budget %s shows its row as stored", id)
				live := heldBudget(gs, id)
				require.NotNil(t, live, "memory holds budget %s", id)
				require.Equal(t, live.CurrentUsage+contractBudgetBaseline, b.CurrentUsage, "budget %s shows memory's usage and the baseline", id)
				require.True(t, b.LastReset.Equal(live.LastReset), "budget %s shows memory's last reset", id)
				require.Equal(t, live.UsageResetEpoch, b.UsageResetEpoch, "budget %s shows memory's reset epoch", id)
			}
			for id, rl := range rateLimits {
				row := storedRateLimit(t, server, id)
				require.Equal(t, row.TokenMaxLimit, rl.TokenMaxLimit, "rate limit %s shows its row as stored", id)
				require.Equal(t, row.RequestMaxLimit, rl.RequestMaxLimit, "rate limit %s shows its row as stored", id)
				live := heldRateLimit(gs, id)
				require.NotNil(t, live, "memory holds rate limit %s", id)
				require.Equal(t, live.TokenCurrentUsage+contractTokenBaseline, rl.TokenCurrentUsage, "rate limit %s shows memory's token usage and the baseline", id)
				require.Equal(t, live.RequestCurrentUsage+contractRequestBaseline, rl.RequestCurrentUsage, "rate limit %s shows memory's request usage and the baseline", id)
				require.True(t, rl.TokenLastReset.Equal(live.TokenLastReset), "rate limit %s shows memory's token last reset", id)
				require.True(t, rl.RequestLastReset.Equal(live.RequestLastReset), "rate limit %s shows memory's request last reset", id)
				require.Equal(t, live.TokenUsageResetEpoch, rl.TokenUsageResetEpoch, "rate limit %s shows memory's token reset epoch", id)
				require.Equal(t, live.RequestUsageResetEpoch, rl.RequestUsageResetEpoch, "rate limit %s shows memory's request reset epoch", id)
			}
			requireUsageKept(t, gs, counted)
		})
	}
}

// callGovernanceRoute sends one request through r and returns its status and body.
func callGovernanceRoute(r *router.Router, method, path, body string) (int, string) {
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.Header.SetContentType("application/json")
	req.SetRequestURI(path)
	req.SetBodyString(body)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	r.Handler(ctx)
	return ctx.Response.StatusCode(), string(ctx.Response.Body())
}

// ownBudgetIDs reads the IDs of the budgets an answer shows on the owner under key itself, not on
// the tiers it holds.
func ownBudgetIDs(t *testing.T, body, key string) []string {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	var owner struct {
		Budgets []struct {
			ID string `json:"id"`
		} `json:"budgets"`
	}
	require.NoError(t, json.Unmarshal(doc[key], &owner), body)
	ids := make([]string, 0, len(owner.Budgets))
	for _, b := range owner.Budgets {
		ids = append(ids, b.ID)
	}
	return ids
}

// createdID reads the ID a create route answered with under key.
func createdID(t *testing.T, body, key string) string {
	t.Helper()
	var answer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &answer), body)
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(answer[key], &created), body)
	require.NotEmpty(t, created.ID, body)
	return created.ID
}

// budget is a budget request in JSON.
func budget(limit int, window string) string {
	return `{"max_limit":` + jsonNumber(limit) + `,"reset_duration":"` + window + `"}`
}

// jsonNumber formats n for a JSON body.
func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
