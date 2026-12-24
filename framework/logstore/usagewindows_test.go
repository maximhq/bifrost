package logstore

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// consumerRef is limit l as the consumer id counts on it.
func consumerRef(id string) schemas.LimitRef {
	return schemas.LimitRef{ID: "l", ConsumerType: "consumer", ConsumerID: id}
}

// consumerWindow is one window of limit l as the consumer id counts on it.
func consumerWindow(window, id string, since time.Time) UsageWindow {
	ref := consumerRef(id)
	return UsageWindow{UsageWindowKey: UsageWindowKey{WindowID: window, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}, LimitID: ref.ID, Since: since}
}

// logRefs writes an inference row of one dollar and 100 tokens, 60 of them cached, that names refs and the given
// budgets and rate limits.
func logRefs(t *testing.T, store *RDBLogStore, id string, when time.Time, refs schemas.LimitRefs, budgetIDs, rateLimitIDs []string) {
	t.Helper()
	cost := 1.0
	require.NoError(t, store.Create(context.Background(), &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success", Cost: &cost,
		TotalTokens: 100, CachedReadTokens: 60, LimitRefs: refs, BudgetIDsParsed: budgetIDs, RateLimitIDsParsed: rateLimitIDs,
	}))
}

// requireWindow checks what the totals hold for a counter.
func requireWindow(t *testing.T, totals *UsageTotals, window UsageWindow, want WindowUsage, msg string) {
	t.Helper()
	got, since, ok := totals.WindowValue(window.UsageWindowKey)
	require.True(t, ok, msg)
	require.True(t, window.Since.Equal(since), msg)
	require.Equal(t, want, got, msg)
}

// TestUsageTotalsCountEachConsumerOfALimit checks that a row whose only counters are limits with windows is read, and
// counts in all three units for the consumers it names, once each and in each window it falls in.
func TestUsageTotalsCountEachConsumerOfALimit(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			logRefs(t, store, "both", now.Add(-time.Hour), schemas.LimitRefs{consumerRef("ana"), consumerRef("bo"), consumerRef("ana")}, nil, nil)
			logRefs(t, store, "ana, last week", now.Add(-72*time.Hour), schemas.LimitRefs{consumerRef("ana")}, nil, nil)
			require.NoError(t, store.CreateMCPToolLog(context.Background(), &MCPToolLog{
				ID: "tool", Timestamp: now, CreatedAt: now, ToolName: "t", Status: "success", Cost: schemas.Ptr(0.5), LimitRefs: schemas.LimitRefs{consumerRef("bo")},
			}))
			_, err := store.BatchCreateRelayLogsIfNotExists(context.Background(), []*RelayLog{{
				ID: "relay", Timestamp: now, RelayName: "docs", Kind: "call", Status: "success", Cost: schemas.Ptr(0.25), LimitRefs: schemas.LimitRefs{consumerRef("bo")},
			}})
			require.NoError(t, err)

			day, month := consumerWindow("day", "ana", now.Add(-24*time.Hour)), consumerWindow("month", "ana", now.Add(-30*24*time.Hour))
			bo := consumerWindow("day", "bo", now.Add(-24*time.Hour))
			bo.ExcludeCachedReads = true
			totals := NewUsageTotals(store, nil)
			totals.Follow(day, month, bo)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireWindow(t, totals, day, WindowUsage{Cost: 1, Tokens: 100, Requests: 1}, "the day leaves the older row out")
			requireWindow(t, totals, month, WindowUsage{Cost: 2, Tokens: 200, Requests: 2}, "the month has both")
			requireWindow(t, totals, bo, WindowUsage{Cost: 1.75, Tokens: 40, Requests: 3}, "the other consumer, less cached reads, with the tool and the relay call")

			totals.RetireWindows(day.UsageWindowKey)
			_, _, ok := totals.WindowValue(day.UsageWindowKey)
			require.False(t, ok)
			logRefs(t, store, "after", now, schemas.LimitRefs{consumerRef("ana")}, nil, nil)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireWindow(t, totals, month, WindowUsage{Cost: 3, Tokens: 300, Requests: 3}, "retiring one window leaves the other followed")
		})
	}
}

// TestUsageTotalsCountRowsThatNameTheBudgetACounterContinues checks that rows naming the budget or the rate limit a
// counter continues count for it in that limit's own units, one rate limit for two counters, and that a row naming
// the counter both ways counts once.
func TestUsageTotalsCountRowsThatNameTheBudgetACounterContinues(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			logRefs(t, store, "before", now, nil, []string{"b"}, []string{"r"})
			logRefs(t, store, "both ways", now, schemas.LimitRefs{consumerRef("ana")}, []string{"b"}, []string{"r"})
			month, day := consumerWindow("month", "ana", now.Add(-time.Hour)), consumerWindow("day", "ana", now.Add(-time.Hour))
			month.BudgetID, month.RateLimitID, day.RateLimitID = "b", "r", "r"
			other := consumerWindow("month", "bo", now.Add(-time.Hour))
			totals := NewUsageTotals(store, nil)
			totals.Follow(month, day, other)
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireWindow(t, totals, month, WindowUsage{Cost: 2, Tokens: 200, Requests: 2}, "it continues both")
			requireWindow(t, totals, day, WindowUsage{Cost: 1, Tokens: 200, Requests: 2}, "it continues the rate limit only")
			requireWindow(t, totals, other, WindowUsage{}, "another consumer continues neither")
		})
	}
}

// TestUsageTotalsDiscoverTheCountersOnlyTheLogsName checks that a limit and consumer first met in a row is asked for
// once, counts from that row on, and is not asked for when the totals follow it already or the discovery has stopped.
func TestUsageTotalsDiscoverTheCountersOnlyTheLogsName(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			refs := schemas.LimitRefs{consumerRef("ana"), consumerRef("bo"), consumerRef("gone")}
			for _, id := range []string{"one", "two"} {
				logRefs(t, store, id, now.Add(-48*time.Hour), refs, nil, nil)
			}
			asked := make(map[schemas.LimitRef]int)
			found := consumerWindow("week", "bo", now.Add(-7*24*time.Hour))
			totals := NewUsageTotals(store, nil)
			totals.Follow(consumerWindow("day", "ana", now.Add(-24*time.Hour)))
			totals.DiscoverWindows(now.Add(-7*24*time.Hour), func(ref schemas.LimitRef) []UsageWindow {
				asked[ref]++
				if ref == consumerRef("bo") {
					return []UsageWindow{found}
				}
				return nil
			})
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			require.Equal(t, map[schemas.LimitRef]int{consumerRef("bo"): 1, consumerRef("gone"): 1}, asked)
			requireWindow(t, totals, found, WindowUsage{Cost: 2, Tokens: 200, Requests: 2}, "the reads went back to the discovery's start")
			followed := 0
			totals.Windows(func(UsageWindow, WindowUsage) { followed++ })
			require.Equal(t, 2, followed)

			totals.DiscoverWindows(time.Time{}, nil)
			logRefs(t, store, "later", now, schemas.LimitRefs{consumerRef("new")}, nil, nil)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			require.Len(t, asked, 2)
		})
	}
}

// TestLateSweepReturnsWhatALimitsConsumersMissed checks that a row found after its counters were retired is returned
// for each of them in all three units, by the counter's own cached reads rule, unless the request ended after the
// counter's cut or before its window. The numbers are milliseconds of a 30ms window and 5ms skew.
func TestLateSweepReturnsWhatALimitsConsumersMissed(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	now := time.Now().UTC()
	refs := schemas.LimitRefs{consumerRef("ana"), consumerRef("bo")}
	row := func(id string, age time.Duration, end int64) UsageRow {
		return UsageRow{Table: "logs", ID: id, Timestamp: now.Add(-age), Cost: 1, Tokens: 100, CachedReads: 60, Requests: 1, LimitRefs: refs, Number: 98 << 22, End: end}
	}
	reader := &scriptedSparseReader{
		cuts:   []int64{100 << 22},
		rows:   []UsageRow{row("late", time.Minute, 90), row("ended after the cut", time.Minute, 101), row("before the day", 30*time.Hour, 90)},
		hidden: map[string]bool{"late": true, "ended after the cut": true, "before the day": true},
	}
	ana, bo := consumerWindow("day", "ana", now.Add(-24*time.Hour)), consumerWindow("day", "bo", now.Add(-48*time.Hour))
	ana.ExcludeCachedReads = true
	totals := NewUsageTotals(reader, nil)
	totals.Follow(ana, bo)
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	totals.RetireWindows(ana.UsageWindowKey, bo.UsageWindowKey)
	reader.hidden = nil
	late, err := totals.SweepLate(context.Background(), true)
	require.NoError(t, err)
	charged := make(map[UsageWindowKey]WindowUsage)
	for _, usage := range late {
		sum := charged[usage.Window]
		sum.Cost += usage.Cost
		sum.Tokens += usage.Tokens
		sum.Requests += usage.Requests
		charged[usage.Window] = sum
	}
	require.Equal(t, map[UsageWindowKey]WindowUsage{
		ana.UsageWindowKey: {Cost: 1, Tokens: 40, Requests: 1},
		bo.UsageWindowKey:  {Cost: 2, Tokens: 200, Requests: 2},
	}, charged)
}
