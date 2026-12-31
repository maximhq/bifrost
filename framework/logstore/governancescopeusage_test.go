package logstore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestGovernanceScopeSpans checks the split of a window into the raw first hour, the view's whole hours and
// the raw tail up to the cutoff, at the edges: a start inside an hour, on an hour, no start, a view that covers no
// whole hour of the window, which reads the whole window raw, and a view that covers hours past the cutoff.
func TestGovernanceScopeSpans(t *testing.T) {
	at := func(hour, minute int) time.Time { return time.Date(2026, 5, 4, hour, minute, 0, 0, time.UTC) }
	logs, view := governanceScopeSourceLogs, governanceScopeSourceMatView
	until := at(16, 40)

	parts := governanceScopeSpans(at(10, 17), at(15, 0), until)
	require.Equal(t, []GovernanceScopePart{
		{Source: logs, From: at(10, 17), To: at(11, 0)},
		{Source: view, From: at(11, 0), To: at(15, 0)},
		{Source: logs, From: at(15, 0), To: until},
	}, parts)

	// A start on the hour has no raw first part; one hour of view is enough.
	parts = governanceScopeSpans(at(14, 0), at(15, 0), until)
	require.Equal(t, []GovernanceScopePart{{Source: view, From: at(14, 0), To: at(15, 0)}, {Source: logs, From: at(15, 0), To: until}}, parts)

	// No start: the view part has no lower bound.
	parts = governanceScopeSpans(time.Time{}, at(15, 0), until)
	require.Equal(t, []GovernanceScopePart{{Source: view, To: at(15, 0)}, {Source: logs, From: at(15, 0), To: until}}, parts)

	// A start and a cutoff in a non-UTC zone are split on UTC hours.
	zone := time.FixedZone("x", 5*3600+1800)
	parts = governanceScopeSpans(at(10, 17).In(zone), at(15, 0), until.In(zone))
	require.Equal(t, at(10, 17), parts[0].From)
	require.Equal(t, at(11, 0), parts[0].To)
	require.Equal(t, until, parts[2].To)

	// The first whole hour of the window starts at or after what the view covers, such as a 1h window that
	// opened after the view's last settled hour: the whole window is read raw.
	require.Equal(t, []GovernanceScopePart{{Source: logs, From: at(14, 30), To: until}}, governanceScopeSpans(at(14, 30), at(15, 0), until))
	require.Equal(t, []GovernanceScopePart{{Source: logs, From: at(16, 0), To: until}}, governanceScopeSpans(at(16, 0), at(15, 0), until))

	// A view that covers hours past the cutoff, refreshed after it, is read up to the hour the cutoff falls in,
	// and the raw tail is the rest of that hour up to the cutoff.
	parts = governanceScopeSpans(at(10, 17), at(18, 0), until)
	require.Equal(t, []GovernanceScopePart{
		{Source: logs, From: at(10, 17), To: at(11, 0)},
		{Source: view, From: at(11, 0), To: at(16, 0)},
		{Source: logs, From: at(16, 0), To: until},
	}, parts)
	// A cutoff on the hour leaves the tail empty.
	parts = governanceScopeSpans(at(14, 0), at(18, 0), at(16, 0))
	require.Equal(t, []GovernanceScopePart{{Source: view, From: at(14, 0), To: at(16, 0)}, {Source: logs, From: at(16, 0), To: at(16, 0)}}, parts)
	// Capped at the cutoff's hour, the view covers no whole hour of the window: one raw part.
	require.Equal(t, []GovernanceScopePart{{Source: logs, From: at(16, 10), To: until}}, governanceScopeSpans(at(16, 10), at(18, 0), until))
}

// TestGovernanceMatViewCoveredUntil checks the freshness boundary: the refresh's start (end less duration),
// less the settle margin, rounded down to a UTC hour.
func TestGovernanceMatViewCoveredUntil(t *testing.T) {
	at := func(hour, minute int) time.Time { return time.Date(2026, 5, 4, hour, minute, 0, 0, time.UTC) }
	require.Equal(t, time.Hour, governanceMatViewSettleMargin)
	require.Equal(t, at(14, 0), governanceMatViewCoveredUntil(at(15, 20), 10*time.Minute))
	require.Equal(t, at(13, 0), governanceMatViewCoveredUntil(at(15, 20), 30*time.Minute))
	require.Equal(t, at(14, 0), governanceMatViewCoveredUntil(at(15, 0), 0))
	// A long refresh moves the boundary back by its whole duration.
	require.Equal(t, at(11, 0), governanceMatViewCoveredUntil(at(15, 20), 3*time.Hour+time.Minute))
	// The record's time can carry any zone; the boundary is a UTC hour.
	require.Equal(t, at(14, 0), governanceMatViewCoveredUntil(at(15, 20).In(time.FixedZone("x", 5*3600+1800)), 10*time.Minute))
}

// governanceScopeLog writes one logs row for the scope tests.
func governanceScopeLog(t *testing.T, store *RDBLogStore, id string, when time.Time, status, provider, key string, cost float64, tokens int, budgets, limits []string) {
	t.Helper()
	entry := &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: provider, Model: "m1", Status: status,
		Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: budgets, RateLimitIDsParsed: limits,
	}
	if key != "" {
		entry.VirtualKeyID = &key
	}
	require.NoError(t, store.Create(context.Background(), entry))
}

// TestGovernanceScopeUsage checks the scope totals against the per-counter totals on seeded rows where every
// row in a scope names that scope's counters, so the two must agree: the view's whole hours plus the raw
// first hour and raw tail equal the raw per-counter sums, including a row written after the refresh. It also
// checks that a raw part over its row budget is not read and says so, that the view part keeps the row budget, and
// that SQLite says it has no view.
func TestGovernanceScopeUsage(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
			now := time.Now().UTC()
			since := now.Add(-50 * time.Hour).Truncate(time.Hour).Add(17 * time.Minute)
			byScope := []GovernanceScopeCounter{
				{Counter: UsageCounter{Kind: UsageBudget, ID: "bp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
				{Counter: UsageCounter{Kind: UsageRateLimitTokens, ID: "rp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
				{Counter: UsageCounter{Kind: UsageRateLimitRequests, ID: "rp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
				{Counter: UsageCounter{Kind: UsageBudget, ID: "bg", Since: since}},
				{Counter: UsageCounter{Kind: UsageBudget, ID: "bv", Since: since}, Scope: GovernanceLogScope{VirtualKeyID: "vk1", Provider: "openai"}},
			}

			// A zero cutoff fails every usage, on every store, so no total reads up to whenever it runs.
			for _, usage := range store.GovernanceScopeUsage(ctx, byScope, time.Time{}, limits) {
				require.Equal(t, "no cutoff to end the reads at", usage.Err)
				require.Empty(t, usage.Parts)
				require.Nil(t, usage.Total)
			}

			if name == "sqlite" {
				for _, usage := range store.GovernanceScopeUsage(ctx, byScope, time.Now(), limits) {
					require.Contains(t, usage.Err, "only on PostgreSQL")
					require.Empty(t, usage.Parts)
					require.Nil(t, usage.Total)
				}
				return
			}

			// Every row names the global budget; openai rows name bp and rp, vk1's openai rows bv too.
			seed := func(id string, when time.Time, status, provider, key string, cost float64, tokens int) {
				budgets, rateLimits := []string{"bg"}, []string(nil)
				if provider == "openai" {
					budgets, rateLimits = append(budgets, "bp"), []string{"rp"}
					if key == "vk1" {
						budgets = append(budgets, "bv")
					}
				}
				governanceScopeLog(t, store, id, when, status, provider, key, cost, tokens, budgets, rateLimits)
			}
			seed("before", since.Add(-10*time.Minute), "success", "openai", "vk1", 100, 1000)
			// The raw first hour holds many rows, so a tight budget skips that part.
			for i := range 200 {
				seed(fmt.Sprintf("head%d", i), since.Add(time.Duration(i)*12*time.Second), "success", "openai", "vk1", 0.01, 3)
			}
			statuses := []string{"success", "error", "cancelled", "processing"}
			for i := range 46 {
				when := since.Add(time.Hour + time.Duration(i)*time.Hour)
				seed(fmt.Sprintf("o%d", i), when, statuses[i%len(statuses)], "openai", "vk1", 0.5+float64(i), 10+i)
				seed(fmt.Sprintf("p%d", i), when.Add(time.Minute), statuses[(i+1)%len(statuses)], "openai", "vk2", 0.25, 7)
				seed(fmt.Sprintf("a%d", i), when.Add(2*time.Minute), "success", "anthropic", "vk1", 2, 20)
			}

			db := store.db
			require.NoError(t, db.Exec(mvLogsHourlyDDL).Error)
			require.NoError(t, db.Exec("REFRESH MATERIALIZED VIEW mv_logs_hourly").Error)
			require.NoError(t, db.Exec(`INSERT INTO matview_refresh_state (view_name, last_started_at, last_success_at, last_status, last_duration_ms)
				VALUES ('mv_logs_hourly', now(), now(), 'success', 5000)
				ON CONFLICT (view_name) DO UPDATE SET last_started_at = now(), last_success_at = now(), last_status = 'success', last_duration_ms = 5000, last_error = NULL`).Error)
			require.NoError(t, db.Exec("ANALYZE logs").Error)
			require.NoError(t, db.Exec("ANALYZE mv_logs_hourly").Error)
			store.matViewsReady.Store(true)
			// Written after the refresh, so only the raw tail can see it.
			seed("late", time.Now().UTC().Add(-time.Minute), "success", "openai", "vk1", 4, 40)
			until := time.Now().UTC()

			raw := make([]UsageCounter, len(byScope))
			for i, counter := range byScope {
				raw[i] = counter.Counter
			}
			groups, failures := store.GovernanceCounterUsage(ctx, raw, until, GovernanceQueryLimits{PerQuery: 10 * time.Second})
			require.Empty(t, failures)
			want := map[string]float64{}
			for _, group := range groups {
				want[group.Kind+":"+group.CounterID] += group.Cost + float64(group.Tokens) + float64(group.Requests)
			}

			usages := store.GovernanceScopeUsage(ctx, byScope, until, limits)
			require.Len(t, usages, len(byScope))
			for _, usage := range usages {
				key := usage.Kind + ":" + usage.CounterID
				require.Empty(t, usage.Err, key)
				require.NotNil(t, usage.Total, key)
				require.InDelta(t, want[key], *usage.Total, 1e-9, key)
				require.NotNil(t, usage.MatView)
				require.Equal(t, "success", usage.MatView.LastStatus)
				require.Equal(t, int64(5000), usage.MatView.LastDurationMs)
				require.Equal(t, governanceMatViewCoveredUntil(usage.MatView.LastSuccessAt, 5*time.Second), usage.MatView.CoveredUntil)

				require.Len(t, usage.Parts, 3, key)
				head, hours, tail := usage.Parts[0], usage.Parts[1], usage.Parts[2]
				require.Equal(t, GovernanceScopePart{Source: "logs", From: since, To: since.Truncate(time.Hour).Add(time.Hour), Rows: head.Rows, Value: head.Value}, head)
				require.Equal(t, "mv_logs_hourly", hours.Source)
				require.Equal(t, since.Truncate(time.Hour).Add(time.Hour), hours.From)
				require.Equal(t, usage.MatView.CoveredUntil, hours.To)
				require.Positive(t, hours.Rows, key)
				require.Equal(t, GovernanceScopePart{Source: "logs", From: usage.MatView.CoveredUntil, To: until, Rows: tail.Rows, Value: tail.Value}, tail)
			}
			// The values themselves, so the parity cannot pass on two equally wrong answers. bp: the head rows,
			// every non-processing openai row of the hours, and late; before is outside the window.
			wantBP := 200*0.01 + 4.0
			for i := range 46 {
				if statuses[i%len(statuses)] != "processing" {
					wantBP += 0.5 + float64(i)
				}
				if statuses[(i+1)%len(statuses)] != "processing" {
					wantBP += 0.25
				}
			}
			require.InDelta(t, wantBP, want["budget:bp"], 1e-9)
			// The late row is in the tail of every scope it belongs to.
			require.GreaterOrEqual(t, usages[0].Parts[2].Rows, int64(1))

			// A row at the cutoff or after it is not counted, however late the read runs: mistral's rows are in no
			// other scope of this test, and a millisecond later the cutoff takes in the row at it.
			cutoff := time.Now().UTC().Truncate(time.Millisecond)
			governanceScopeLog(t, store, "m-before", cutoff.Add(-time.Second), "success", "mistral", "", 1, 1, nil, nil)
			governanceScopeLog(t, store, "m-at", cutoff, "success", "mistral", "", 10, 1, nil, nil)
			mistral := []GovernanceScopeCounter{{Counter: UsageCounter{Kind: UsageBudget, ID: "bm", Since: since}, Scope: GovernanceLogScope{Provider: "mistral"}}}
			cut := store.GovernanceScopeUsage(ctx, mistral, cutoff, limits)[0]
			require.NotNil(t, cut.Total)
			require.InDelta(t, 1, *cut.Total, 1e-9)
			require.True(t, cutoff.Equal(cut.Parts[len(cut.Parts)-1].To))
			cut = store.GovernanceScopeUsage(ctx, mistral, cutoff.Add(time.Millisecond), limits)[0]
			require.NotNil(t, cut.Total)
			require.InDelta(t, 11, *cut.Total, 1e-9)

			// Each distinct part is read once: a second window of the openai scope with a later start in the same
			// hour has a head part of its own and shares the view part and the tail.
			sqls := &governanceSQLLog{Interface: logger.Default.LogMode(logger.Silent)}
			counted := &RDBLogStore{db: db.Session(&gorm.Session{Logger: sqls}), logger: testLogger{}}
			counted.matViewsReady.Store(true)
			later := byScope[0]
			later.Counter.ID, later.Counter.Since = "bq", since.Add(30*time.Minute)
			shared := counted.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{byScope[0], later, byScope[1]}, time.Now(), limits)
			require.Equal(t, shared[0].Parts[1:], []GovernanceScopePart{shared[1].Parts[1], shared[1].Parts[2]})
			require.Equal(t, 3, sqls.count("COUNT(*) AS row_count"), "two heads and one tail: %v", sqls.sqls)
			require.Equal(t, 1, sqls.count("SUM(count)"), "one view part: %v", sqls.sqls)

			// A raw part with more rows than the budget is not read, and says what it counted: the first hour holds
			// 200 rows, all openai's. The tail, a few rows, is still read. There is no total with a part missing.
			small := limits
			small.MaxRows = 150
			usage := store.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), small)[0]
			require.Empty(t, usage.Err)
			require.Nil(t, usage.Total)
			require.Len(t, usage.Parts, 3)
			head := usage.Parts[0]
			require.Equal(t, "skipped: the part's time range holds more than 150 logs rows of every caller, the row budget; the usage sync computes it exactly", head.NotRead)
			require.Zero(t, head.Rows)
			require.Zero(t, head.Value)
			require.Empty(t, usage.Parts[2].NotRead)
			require.GreaterOrEqual(t, usage.Parts[2].Rows, int64(1))
			// The view's whole first hour stands in for it, so before, 10 minutes older than the window, counts too.
			require.Len(t, usage.ApproxParts, 1)
			require.Equal(t, "mv_logs_hourly", usage.ApproxParts[0].Source)
			require.Equal(t, int64(201), usage.ApproxParts[0].Rows)
			require.Contains(t, usage.ApproxParts[0].Approx, "before the window started")
			require.NotNil(t, usage.ApproxTotal)
			require.InDelta(t, wantBP+100, *usage.ApproxTotal, 1e-9)

			// The budget of a time range counts the rows the read looks at, not the scope's: anthropic has none in
			// the first hour, but reading that takes the hour's 200 rows. A key's part counts the key's rows, under
			// a budget of its own.
			other := byScope[0]
			other.Scope = GovernanceLogScope{Provider: "anthropic"}
			key := byScope[4]
			key.Scope.VirtualKeyID = "vk2"
			mixed := store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{other, key}, time.Now(), small)
			require.Contains(t, mixed[0].Parts[0].NotRead, "of every caller")
			require.Empty(t, mixed[1].Parts[0].NotRead)
			require.NotNil(t, mixed[1].Total)
			defaultBudget := governanceScopeKeyRowBudget
			governanceScopeKeyRowBudget = 60
			t.Cleanup(func() { governanceScopeKeyRowBudget = defaultBudget })
			usage = store.GovernanceScopeUsage(ctx, byScope[4:], time.Now(), limits)[0]
			require.Equal(t, "skipped: the part's time range holds more than 60 logs rows with this virtual_key_id, the row budget; the usage sync computes it exactly", usage.Parts[0].NotRead)
			governanceScopeKeyRowBudget = defaultBudget

			// The view part keeps the row budget: a tight one skips it.
			tight := limits
			tight.MaxRows = 1
			usage = store.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), tight)[0]
			require.Nil(t, usage.Total)
			require.Contains(t, usage.Parts[1].NotRead, "window too large")
			require.Nil(t, usage.ApproxTotal, "no stand-in for a view part")

			// A failed last refresh leaves the view unused.
			require.NoError(t, db.Exec("UPDATE matview_refresh_state SET last_status = 'failed' WHERE view_name = 'mv_logs_hourly'").Error)
			usage = store.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), limits)[0]
			require.Contains(t, usage.Err, `last_status "failed"`)
			require.Empty(t, usage.Parts)

			// So does the attempt that follows it, until one succeeds: the recorded duration is the failed one's.
			require.NoError(t, db.Exec("UPDATE matview_refresh_state SET last_status = 'running', last_error = 'canceling statement' WHERE view_name = 'mv_logs_hourly'").Error)
			usage = store.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), limits)[0]
			require.Contains(t, usage.Err, "last finished refresh attempt failed")
			require.Empty(t, usage.Parts)

			// A running attempt after a successful one leaves the view usable.
			require.NoError(t, db.Exec("UPDATE matview_refresh_state SET last_error = NULL WHERE view_name = 'mv_logs_hourly'").Error)
			usage = store.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), limits)[0]
			require.Empty(t, usage.Err)
			require.Contains(t, usage.Sums, "as of that view's last refresh")
		})
	}
}

// TestGovernanceScopeUsageStandsInForTheTail checks the tail of a busy gateway: over the row budget, it is read as
// the view's hours up to the last refresh plus the raw rows since. The one row missing from the approximate total is
// the one that started before the refresh and was written after it. A window that opened after the refresh has no
// stand-in.
func TestGovernanceScopeUsageStandsInForTheTail(t *testing.T) {
	store, ok := governanceDiagnosticsStores(t)["postgres"]
	if !ok {
		t.Skip("needs PostgreSQL")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	since := now.Add(-10 * time.Hour).Truncate(time.Hour)
	seed := func(id string, when time.Time, cost float64) {
		governanceScopeLog(t, store, id, when, "success", "openai", "vk1", cost, 1, []string{"b"}, nil)
	}
	seed("old", since.Add(time.Minute), 1000)
	for i := range 200 {
		seed(fmt.Sprintf("busy%d", i), now.Add(-10*time.Minute).Add(time.Duration(i)*time.Second), 1)
	}
	db := store.db
	require.NoError(t, db.Exec(mvLogsHourlyDDL).Error)
	require.NoError(t, db.Exec("REFRESH MATERIALIZED VIEW mv_logs_hourly").Error)
	// The refresh's snapshot is one minute ago: it ended 30 seconds ago and took 30 seconds.
	require.NoError(t, db.Exec(`INSERT INTO matview_refresh_state (view_name, last_started_at, last_success_at, last_status, last_duration_ms)
		VALUES ('mv_logs_hourly', now(), now() - interval '30 seconds', 'success', 30000)
		ON CONFLICT (view_name) DO UPDATE SET last_success_at = now() - interval '30 seconds', last_status = 'success', last_duration_ms = 30000, last_error = NULL`).Error)
	require.NoError(t, db.Exec("ANALYZE mv_logs_hourly").Error)
	store.matViewsReady.Store(true)
	seed("inflight", now.Add(-5*time.Minute), 50)
	seed("after", now.Add(-10*time.Second), 7)

	window := GovernanceScopeCounter{Counter: UsageCounter{Kind: UsageBudget, ID: "b", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}}
	until := time.Now().UTC()
	usage := store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{window}, until, GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 150})[0]
	require.Empty(t, usage.Err)
	require.Nil(t, usage.Total)
	require.Contains(t, usage.Parts[len(usage.Parts)-1].NotRead, "skipped")
	require.Len(t, usage.ApproxParts, 2)
	require.Contains(t, usage.ApproxParts[0].Approx, "ended after it are not counted")
	require.Equal(t, int64(1), usage.ApproxParts[1].Rows)
	require.True(t, until.Equal(usage.ApproxParts[1].To), "the raw rows since the refresh end at the cutoff")
	require.NotNil(t, usage.ApproxTotal)
	require.InDelta(t, 1207, *usage.ApproxTotal, 1e-9)

	exact := store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{window}, time.Now(), GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000})[0]
	require.NotNil(t, exact.Total)
	require.InDelta(t, 1257, *exact.Total, 1e-9)
	require.Empty(t, exact.ApproxParts)
	require.Nil(t, exact.ApproxTotal)

	// A cutoff before the refresh leaves no raw rows to add: the view's hours stand in alone and say they also
	// count the rows of the cutoff's hour after it. inflight, which started before the refresh and was written
	// after it, is in neither, as above.
	early := store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{window}, now.Add(-2*time.Minute), GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 150})[0]
	require.Nil(t, early.Total)
	require.Len(t, early.ApproxParts, 1)
	require.Contains(t, early.ApproxParts[0].Approx, "after the cutoff")
	require.NotNil(t, early.ApproxTotal)
	require.InDelta(t, 1200, *early.ApproxTotal, 1e-9)

	late := window
	late.Counter.Since = now.Add(-30 * time.Second)
	usage = store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{late}, time.Now(), GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 1})[0]
	require.NotNil(t, usage.Total, "one row is within the budget")
	seed("after2", now.Add(-9*time.Second), 7)
	usage = store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{late}, time.Now(), GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 1})[0]
	require.Nil(t, usage.Total)
	require.Empty(t, usage.ApproxParts)
	require.Nil(t, usage.ApproxTotal)
}

// governanceSQLLog records every statement a store runs, through gorm's logger.
type governanceSQLLog struct {
	logger.Interface
	mu   sync.Mutex
	sqls []string
}

// Trace records the statement.
func (l *governanceSQLLog) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	statement, _ := fc()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sqls = append(l.sqls, statement)
}

// count is how many recorded statements contain part.
func (l *governanceSQLLog) count(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, statement := range l.sqls {
		if strings.Contains(statement, part) {
			n++
		}
	}
	return n
}

// TestGovernanceScopeUsageBoundsTheHourGridRead: the first read of the hour grid gives up at PerQuery while the
// connection pool is full, and the answer names the timeout instead of blaming the time zone.
func TestGovernanceScopeUsageBoundsTheHourGridRead(t *testing.T) {
	store := governanceDiagnosticsStores(t)["postgres"]
	if store == nil {
		t.Skip("GOVDIAG_TEST_PG_DSN is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store.matViewsReady.Store(true)
	pool, err := store.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	held, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	usages := store.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{{Counter: UsageCounter{Kind: UsageBudget, ID: "b"}}}, time.Now(),
		GovernanceQueryLimits{PerQuery: 100 * time.Millisecond})
	require.NoError(t, ctx.Err(), "the read outlived its own limit")
	require.Contains(t, usages[0].Err, "checking that mv_logs_hourly's hours are whole UTC hours")
	require.Contains(t, usages[0].Err, context.DeadlineExceeded.Error())
}

// TestGovernanceLogViewsRefreshing: a refresh is seen from another session while it runs under the advisory lock,
// and not before, after or while the lock is held without one. SQLite has no log views, so it never reports one.
func TestGovernanceLogViewsRefreshing(t *testing.T) {
	ctx := context.Background()
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			refreshing, err := store.GovernanceLogViewsRefreshing(ctx)
			require.NoError(t, err)
			require.False(t, refreshing)
			if name != "postgres" {
				return
			}
			holder := acquireTestAdvisoryLock(t, store.db, matviewRefreshAdvisoryLockKey)
			t.Cleanup(func() { releaseTestAdvisoryLock(t, holder, matviewRefreshAdvisoryLockKey) })
			// The lock alone is a migration pausing the refreshes.
			refreshing, err = store.GovernanceLogViewsRefreshing(ctx)
			require.NoError(t, err)
			require.False(t, refreshing)

			require.NoError(t, store.db.Exec("CREATE MATERIALIZED VIEW mv_slow_refresh AS SELECT 1 AS n FROM pg_sleep(2) WITH NO DATA").Error)
			t.Cleanup(func() { _ = store.db.Exec("DROP MATERIALIZED VIEW IF EXISTS mv_slow_refresh").Error })
			refreshed := make(chan error, 1)
			go func() {
				_, err := holder.ExecContext(ctx, "REFRESH MATERIALIZED VIEW mv_slow_refresh")
				refreshed <- err
			}()
			require.Eventually(t, func() bool {
				refreshing, err := store.GovernanceLogViewsRefreshing(ctx)
				return err == nil && refreshing
			}, 2*time.Second, 20*time.Millisecond, "a running refresh was not seen")
			require.NoError(t, <-refreshed)
			releaseTestAdvisoryLock(t, holder, matviewRefreshAdvisoryLockKey)
			holder = nil // the cleanup has nothing left to release
			refreshing, err = store.GovernanceLogViewsRefreshing(ctx)
			require.NoError(t, err)
			require.False(t, refreshing)
		})
	}
}

// TestClickHouseGovernanceScopeUsage checks the scope totals on ClickHouse, which has no view: each window is one
// raw logs part from its start, read whole and equal to the per-counter totals when every row in the scope names
// the counter. A part counted over the raw row cap reads its oldest rows only, says where it stopped and gives no
// total.
func TestClickHouseGovernanceScopeUsage(t *testing.T) {
	ch, _ := setupClickHouseGovernanceStore(t)
	ctx := context.Background()
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
	since := time.Now().UTC().Add(-50 * time.Hour).Truncate(time.Hour).Add(17 * time.Minute)
	byScope := []GovernanceScopeCounter{
		{Counter: UsageCounter{Kind: UsageBudget, ID: "bp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
		{Counter: UsageCounter{Kind: UsageRateLimitTokens, ID: "rp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
		{Counter: UsageCounter{Kind: UsageRateLimitRequests, ID: "rp", Since: since}, Scope: GovernanceLogScope{Provider: "openai"}},
		{Counter: UsageCounter{Kind: UsageBudget, ID: "bg", Since: since}},
		{Counter: UsageCounter{Kind: UsageBudget, ID: "bv", Since: since}, Scope: GovernanceLogScope{VirtualKeyID: "vk1", Provider: "openai"}},
	}

	// Every row names the global budget; openai rows name bp and rp, vk1's openai rows bv too.
	var entries []*Log
	seed := func(id string, when time.Time, status, provider, key string, cost float64, tokens int) {
		budgets, rateLimits := []string{"bg"}, []string(nil)
		if provider == "openai" {
			budgets, rateLimits = append(budgets, "bp"), []string{"rp"}
			if key == "vk1" {
				budgets = append(budgets, "bv")
			}
		}
		entry := &Log{
			ID: id, Timestamp: when, Object: "chat.completion", Provider: provider, Model: "m1", Status: status,
			Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: budgets, RateLimitIDsParsed: rateLimits, CreatedAt: when,
		}
		if key != "" {
			entry.VirtualKeyID = &key
		}
		entries = append(entries, entry)
	}
	seed("before", since.Add(-10*time.Minute), "success", "openai", "vk1", 100, 1000)
	for i := range 200 {
		seed(fmt.Sprintf("head%d", i), since.Add(time.Duration(i)*12*time.Second), "success", "openai", "vk1", 0.01, 3)
	}
	statuses := []string{"success", "error", "cancelled", "processing"}
	for i := range 46 {
		when := since.Add(time.Hour + time.Duration(i)*time.Hour)
		seed(fmt.Sprintf("o%d", i), when, statuses[i%len(statuses)], "openai", "vk1", 0.5+float64(i), 10+i)
		seed(fmt.Sprintf("p%d", i), when.Add(time.Minute), statuses[(i+1)%len(statuses)], "openai", "vk2", 0.25, 7)
		seed(fmt.Sprintf("a%d", i), when.Add(2*time.Minute), "success", "anthropic", "vk1", 2, 20)
	}
	require.NoError(t, ch.BatchCreateIfNotExists(ctx, entries))

	raw := make([]UsageCounter, len(byScope))
	for i, counter := range byScope {
		raw[i] = counter.Counter
	}
	until := time.Now().UTC()
	groups, failures := ch.GovernanceCounterUsage(ctx, raw, until, limits)
	require.Empty(t, failures)
	want := governanceSums(groups)

	usages := ch.GovernanceScopeUsage(ctx, byScope, until, limits)
	require.Len(t, usages, len(byScope))
	for _, usage := range usages {
		key := usage.Kind + ":" + usage.CounterID
		require.Empty(t, usage.Err, key)
		require.Nil(t, usage.MatView, key)
		require.Contains(t, usage.Sums, "read from the logs table only", key)
		require.NotNil(t, usage.Total, key)
		require.InDelta(t, want[key], *usage.Total, 1e-9, key)
		require.Len(t, usage.Parts, 1, key)
		part := usage.Parts[0]
		require.Equal(t, GovernanceScopePart{Source: "logs", From: since, To: until, Rows: part.Rows, Value: part.Value}, part, key)
		require.Positive(t, part.Rows, key)
	}
	// The values themselves: bp is the head rows and every non-processing openai row of the hours; before is
	// outside the window.
	wantBP := 200 * 0.01
	for i := range 46 {
		if statuses[i%len(statuses)] != "processing" {
			wantBP += 0.5 + float64(i)
		}
		if statuses[(i+1)%len(statuses)] != "processing" {
			wantBP += 0.25
		}
	}
	require.InDelta(t, wantBP, want["budget:bp"], 1e-9)
	require.InDelta(t, wantBP, *usages[0].Total, 1e-9)

	// A window that starts inside a millisecond leaves out the row at the start of it.
	inside := byScope[0]
	inside.Counter.Since = since.Add(500 * time.Microsecond)
	groups, failures = ch.GovernanceCounterUsage(ctx, []UsageCounter{inside.Counter}, time.Now(), limits)
	require.Empty(t, failures)
	require.InDelta(t, wantBP-0.01, governanceSums(groups)["budget:bp"], 1e-9)
	require.InDelta(t, wantBP-0.01, *ch.GovernanceScopeUsage(ctx, []GovernanceScopeCounter{inside}, time.Now(), limits)[0].Total, 1e-9)

	// Over the raw row cap the part reads its oldest rows only, with no row budget too: the window opens with 200 rows 12 s apart.
	defaultCap := governanceScopeRawRowCap
	governanceScopeRawRowCap = 60
	entries = nil
	for i := range 3 { // more rows at the timestamp of the last row the cap lets in
		seed(fmt.Sprintf("tied%d", i), since.Add(59*12*time.Second), "success", "openai", "vk1", 0.01, 3)
	}
	require.NoError(t, ch.BatchCreateIfNotExists(ctx, entries))
	t.Cleanup(func() { governanceScopeRawRowCap = defaultCap })
	for _, maxRows := range []int64{limits.MaxRows, 0} {
		usage := ch.GovernanceScopeUsage(ctx, byScope[:1], time.Now(), GovernanceQueryLimits{PerQuery: limits.PerQuery, MaxRows: maxRows})[0]
		require.Empty(t, usage.Err)
		require.Nil(t, usage.Total)
		require.Len(t, usage.Parts, 1)
		part := usage.Parts[0]
		require.Empty(t, part.NotRead)
		require.Contains(t, part.Capped, "read the oldest 60 rows only")
		require.Contains(t, part.Capped, "other rows at read_until may not have been")
		require.Equal(t, int64(60), part.Rows)
		require.InDelta(t, 60*0.01, part.Value, 1e-9)
		require.True(t, since.Add(59*12*time.Second).Equal(part.ReadUntil), part.ReadUntil)
	}
	governanceScopeRawRowCap = defaultCap

	// A count that fails leaves the part not read, never a zero.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	usage := ch.GovernanceScopeUsage(cancelled, byScope[:1], time.Now(), limits)[0]
	require.Nil(t, usage.Total)
	require.Len(t, usage.Parts, 1)
	require.NotEmpty(t, usage.Parts[0].NotRead)
}
