package governance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// counterDB is a config store that is only a database, for saving and loading counters.
type counterDB struct {
	configstore.ConfigStore
	db *gorm.DB
}

// DB returns the database.
func (c counterDB) DB() *gorm.DB { return c.db }

// ExecuteTransaction runs fn in a transaction.
func (c counterDB) ExecuteTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return c.db.WithContext(ctx).Transaction(fn)
}

// onCounterDatabases runs test on SQLite and on Postgres, each with a store that holds one limit with a
// ten-minute window "w", created 25 minutes ago, and saves its counters to that database.
func onCounterDatabases(t *testing.T, test func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB)) {
	setup := func(t *testing.T, open func(store *LocalGovernanceStore) *gorm.DB) {
		store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{}, nil, nil)
		require.NoError(t, err)
		putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
			ID: "w", ResetPeriod: "10m", MaxCost: schemas.Ptr(5.0), CreatedAt: time.Now().Add(-25 * time.Minute).Truncate(time.Microsecond),
		})
		store.SetConsumerTerms(consumersSince(time.Time{}))
		db := open(store)
		store.configStore = counterDB{db: db}
		test(t, store, db)
	}
	t.Run("sqlite", func(t *testing.T) {
		setup(t, func(store *LocalGovernanceStore) *gorm.DB { return harnessDB(t, store) })
	})
	t.Run("postgres", func(t *testing.T) {
		db := openDumpGuardPostgres(t)
		require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimitCounter{}))
		setup(t, func(*LocalGovernanceStore) *gorm.DB { return db })
	})
}

// saveCounters runs one save of every counter, as the tracker does.
func saveCounters(t *testing.T, store *LocalGovernanceStore, remote RemoteUsage) {
	t.Helper()
	require.NoError(t, store.GetLimitCounterDumper(t.Context(), remote, nil)(t.Context()))
}

// restart forgets every counter and loads the saved ones, as a node that starts again does.
func restart(t *testing.T, store *LocalGovernanceStore) {
	t.Helper()
	store.limitCounters.Flush()
	require.NoError(t, store.loadLimitCounters(t.Context()))
}

// A node that starts again counts on from what was saved: every consumer's usage, the period it belongs to
// and when it was last cleared, and it refuses what was spent before. The v2 IDs on a row stay.
func TestSavedCountersSurviveARestart(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		owner, held := schemas.Limit{ID: "l"}, schemas.Limit{ID: "l", ConsumerType: "consumer", ConsumerID: "a"}
		require.NoError(t, db.Create(&configstoreTables.TableLimitCounter{WindowID: "w", ConsumerType: "consumer", ConsumerID: "a", V2BudgetID: schemas.Ptr("b-old")}).Error)
		require.NoError(t, db.Create(&configstoreTables.TableLimitCounter{WindowID: "gone", Cost: 9}).Error)

		store.ChargeLimits(t.Context(), []schemas.Limit{owner}, CounterUsage{Cost: 1.25, Tokens: 10, Requests: 1})
		store.ChargeLimits(t.Context(), []schemas.Limit{held}, CounterUsage{Cost: 5, Tokens: 1 << 60, Requests: 2})
		ownerState, heldState := counterOf(t, store, "w", owner.Ref()), counterOf(t, store, "w", held.Ref())
		// Everything loaded came from the row, so none of it is the node's own.
		ownerState.LastDBUsage, heldState.LastDBUsage = ownerState.TotalUsage, heldState.TotalUsage
		saveCounters(t, store, nil)
		restart(t, store)

		require.Equal(t, ownerState, counterOf(t, store, "w", owner.Ref()))
		require.Equal(t, heldState, counterOf(t, store, "w", held.Ref()))
		require.Equal(t, 2, store.limitCounters.Len(), "a counter whose window is gone is not loaded")
		decision, err := store.CheckLimits(t.Context(), []schemas.Limit{held}, nil)
		require.Error(t, err)
		require.Equal(t, DecisionBudgetExceeded, decision)
		var row configstoreTables.TableLimitCounter
		require.NoError(t, db.Where("consumer_id = ?", "a").Take(&row).Error)
		require.Equal(t, "b-old", *row.V2BudgetID)

		// What other nodes counted is saved with this node's usage, and is not added to what it holds.
		store.ChargeLimits(t.Context(), []schemas.Limit{owner}, CounterUsage{Cost: 1})
		saveCounters(t, store, func(key CounterKey, _ int64) CounterUsage {
			if !schemas.CountsForOwner(key.ConsumerType, key.ConsumerID) {
				return CounterUsage{}
			}
			return CounterUsage{Cost: 0.5, Tokens: 5, Requests: 3}
		})
		require.Equal(t, 2.25, counterOf(t, store, "w", owner.Ref()).TotalUsage.Cost)
		var saved configstoreTables.TableLimitCounter
		require.NoError(t, db.Where("window_id = ? AND consumer_id = ''", "w").Take(&saved).Error)
		require.Equal(t, CounterUsage{Cost: 2.75, Tokens: 15, Requests: 4}, CounterUsage{Cost: saved.Cost, Tokens: saved.Tokens, Requests: saved.Requests})
	})
}

// A save never brings back usage that a later period or a later clear has replaced, and rewrites the
// usage it shares the last clear with the row whichever way it moved, also when the window's period was made longer
// and so began earlier.
func TestASaveKeepsTheLaterPeriodAndTheLaterClear(t *testing.T) {
	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { return schemas.Ptr(start.Add(d)) }
	row := func(cost float64, windowStart, clearedAt *time.Time) configstoreTables.TableLimitCounter {
		return configstoreTables.TableLimitCounter{WindowID: "w", Cost: cost, Tokens: int64(cost), WindowStart: windowStart, UsageResetAt: clearedAt}
	}
	for _, tc := range []struct {
		name         string
		saved, write configstoreTables.TableLimitCounter
		written      bool
	}{
		{"the same period, more usage", row(3, at(0), at(0)), row(4, at(0), at(0)), true},
		{"the same period, less usage", row(3, at(0), at(0)), row(2, at(0), at(0)), true},
		{"a later period", row(3, at(0), at(0)), row(1, at(time.Hour), at(time.Hour)), true},
		{"a period later by half a second", row(3, at(0), at(0)), row(1, at(500*time.Millisecond), at(500*time.Millisecond)), true},
		{"an earlier period", row(1, at(time.Hour), at(time.Hour)), row(3, at(0), at(0)), false},
		{"a period earlier by half a second", row(1, at(500*time.Millisecond), at(500*time.Millisecond)), row(3, at(0), at(0)), false},
		{"a longer period that began earlier, cleared at the same time", row(1, at(time.Hour), at(time.Hour)), row(3, at(0), at(time.Hour)), true},
		{"a longer period that began earlier, never cleared", row(1, at(time.Hour), nil), row(3, at(0), nil), true},
		{"the same period, cleared later", row(3, at(0), at(0)), row(1, at(0), at(time.Minute)), true},
		{"the same period, cleared earlier", row(1, at(0), at(time.Minute)), row(3, at(0), at(0)), false},
		{"a clear the capture does not know", row(1, at(0), at(time.Minute)), row(3, at(0), nil), false},
		{"a row that knows no period", row(1, nil, nil), row(3, at(0), nil), true},
		{"a first clear", row(1, at(0), nil), row(0, at(0), at(time.Minute)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
				require.NoError(t, db.Create(&tc.saved).Error)
				require.NoError(t, store.writeLimitCounters(t.Context(), []configstoreTables.TableLimitCounter{tc.write}))
				want := tc.saved
				if tc.written {
					want = tc.write
				}
				var got configstoreTables.TableLimitCounter
				require.NoError(t, db.Take(&got).Error)
				require.Equal(t, want.Cost, got.Cost)
				require.Equal(t, want.Tokens, got.Tokens)
				for _, pair := range [][2]*time.Time{{want.WindowStart, got.WindowStart}, {want.UsageResetAt, got.UsageResetAt}} {
					require.Equal(t, pair[0] == nil, pair[1] == nil)
					if pair[0] != nil {
						require.True(t, pair[0].Equal(*pair[1]), "%s, got %s", pair[0], pair[1])
					}
				}
			})
		})
	}
}

// Saving and loading go through every batch and page, and an unchanged counter keeps its row as it is.
func TestCountersAreSavedAndLoadedInBatches(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		const consumers = counterPageSize + 7
		now := time.Now().UTC().Truncate(time.Microsecond)
		for i := range consumers {
			key := CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: time.Duration(i).String()}
			holdCounter(store, key, CounterState{TotalUsage: CounterUsage{Requests: int64(i)}, Start: unixNanos(now)})
		}
		saveCounters(t, store, nil)
		version := func() (v string) {
			if db.Dialector.Name() == "postgres" {
				require.NoError(t, db.Table("governance_limit_counters").Select("max(xmin::text::bigint)::text").Scan(&v).Error)
			}
			return v
		}
		before := version()
		saveCounters(t, store, nil)
		require.Equal(t, before, version(), "a second save of the same usage writes no row")
		restart(t, store)
		require.Equal(t, consumers, store.limitCounters.Len())
		for _, i := range []int{0, dumpBatchSize, counterPageSize, consumers - 1} {
			require.Equal(t, int64(i), counterOf(t, store, "w", schemas.LimitRef{ConsumerType: "consumer", ConsumerID: time.Duration(i).String()}).TotalUsage.Requests)
		}
	})
}

// A store that cannot read the saved counters does not start: at zero, its first save would write over
// the usage already spent.
func TestAStoreThatCannotReadItsCountersDoesNotStart(t *testing.T) {
	h, err := openLiveHarness(t, nil, &configstore.GovernanceConfig{}, nil)
	require.NoError(t, err)
	db := h.configStore.DB()
	store, err := NewLocalGovernanceStore(t.Context(), NewMockLogger(), h.configStore, h.live, nil)
	require.NoError(t, err)
	store.Close()
	require.NoError(t, db.Migrator().DropTable(&configstoreTables.TableLimitCounter{}))
	_, err = NewLocalGovernanceStore(t.Context(), NewMockLogger(), h.configStore, h.live, nil)
	require.ErrorContains(t, err, "failed to load limit counters")
}

// The counters of a removed window go from memory and from the database, however many consumers counted on
// it and whether the node saw the removal or started after it; the counters of a window still held stay.
func TestRemovedWindowsLoseTheirCounters(t *testing.T) {
	const consumers = cleanUpBatchSize + 5
	for name, seesRemoval := range map[string]bool{"seen by the node": true, "before the node started": false} {
		t.Run(name, func(t *testing.T) {
			onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
				require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}))
				kept := configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "10m", MaxCost: schemas.Ptr(5.0)}
				putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, kept, configstoreTables.TableLimitWindow{ID: "w-removed", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0)})
				now := unixNanos(time.Now())
				holdCounter(store, CounterKey{WindowID: "w"}, CounterState{Start: now})
				for i := range consumers {
					holdCounter(store, CounterKey{WindowID: "w-removed", ConsumerType: "consumer", ConsumerID: time.Duration(i).String()}, CounterState{Start: now})
				}
				saveCounters(t, store, nil)
				rows := func() (n int64) {
					require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Count(&n).Error)
					return n
				}
				require.EqualValues(t, consumers+1, rows())

				require.NoError(t, store.CleanUpLimitCounters(t.Context(), true))
				require.EqualValues(t, consumers+1, rows(), "nothing is removed yet")
				putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, kept)
				if !seesRemoval {
					store.removedWindows.Flush()
					restart(t, store)
				}
				require.NoError(t, store.CleanUpLimitCounters(t.Context(), true))
				require.EqualValues(t, 1, rows())
				require.Equal(t, 1, store.limitCounters.Len())
				require.Zero(t, store.removedWindows.Len())
			})
		})
	}
}

// A node that has not read a window's record yet deletes none of its saved counters, and a node that does
// not save counters drops only its own.
func TestCleanUpLeavesTheRowsItMustNotDelete(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}))
		require.NoError(t, db.Create(&configstoreTables.TableLimit{ID: "l-new", Scope: "virtual_key", ScopeID: schemas.Ptr("vk-new"), Model: "*"}).Error)
		require.NoError(t, db.Create(&configstoreTables.TableLimitWindow{ID: "w-new", LimitID: "l-new", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0)}).Error)
		require.NoError(t, db.Create([]configstoreTables.TableLimitCounter{{WindowID: "w-new", Cost: 3}, {WindowID: "w-gone", Cost: 4}}).Error)
		windows := func() (ids []string) {
			require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Order("window_id").Pluck("window_id", &ids).Error)
			return ids
		}
		restart(t, store)
		holdCounter(store, CounterKey{WindowID: "w-gone"}, CounterState{})
		require.NoError(t, store.CleanUpLimitCounters(t.Context(), false))
		require.Zero(t, store.limitCounters.Len())
		require.Equal(t, []string{"w-gone", "w-new"}, windows())

		restart(t, store)
		require.NoError(t, store.CleanUpLimitCounters(t.Context(), true))
		require.Equal(t, []string{"w-new"}, windows())
		require.Zero(t, store.removedWindows.Len())
	})
}

// The tracker saves counters on every cycle, and once more on shutdown for what was charged since.
func TestTheTrackerSavesCountersEveryCycleAndOnShutdown(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		if db.Dialector.Name() == "sqlite" {
			full, _ := harnessDBs.Load(store.live)
			store.configStore = full.(configstore.ConfigStore)
		}
		saved := func() float64 {
			var row configstoreTables.TableLimitCounter
			require.NoError(t, db.Where("window_id = ?", "w").Take(&row).Error)
			return row.Cost
		}
		tracker := NewUsageTracker(t.Context(), store, nil, NewMockLogger())
		store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l"}}, CounterUsage{Cost: 1})
		tracker.resetExpiredCounters(t.Context())
		require.Equal(t, 1.0, saved())
		store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l"}}, CounterUsage{Cost: 1})
		require.NoError(t, tracker.Cleanup())
		require.Equal(t, 2.0, saved())
	})
}

// The tracker's cycle cleans up a removed window, and a window that is held again keeps its counter.
func TestTheTrackerCleansUpRemovedWindowsOnly(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}))
		if db.Dialector.Name() == "sqlite" {
			full, _ := harnessDBs.Load(store.live)
			store.configStore = full.(configstore.ConfigStore)
		}
		now := unixNanos(time.Now())
		holdCounter(store, CounterKey{WindowID: "w"}, CounterState{Start: now})
		store.removedWindows.Put("w", struct{}{})
		require.NoError(t, store.CleanUpLimitCounters(t.Context(), false))
		require.Equal(t, 1, store.limitCounters.Len(), "a window that is held keeps its counter")

		saveCounters(t, store, nil)
		putLimit(t, store, configstoreTables.TableLimit{ID: "l"})
		NewUsageTracker(t.Context(), store, nil, NewMockLogger()).resetExpiredCounters(t.Context())
		var rows int64
		require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Count(&rows).Error)
		require.Zero(t, rows)
		require.Zero(t, store.limitCounters.Len())
	})
}

// A consumer that begins with saved usage counts on from it, what memory counted for it meanwhile stays, and
// no other consumer's counters are read.
func TestAConsumerStartsFromItsSavedCounters(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0)},
			configstoreTables.TableLimitWindow{ID: "w2", ResetPeriod: "1w", MaxCost: schemas.Ptr(5.0)})
		now := time.Now().UTC()
		moved, other := schemas.LimitRef{ConsumerType: "consumer", ConsumerID: "moved"}, schemas.LimitRef{ConsumerType: "consumer", ConsumerID: "other"}
		require.NoError(t, db.Create([]configstoreTables.TableLimitCounter{
			{WindowID: "w", ConsumerType: moved.ConsumerType, ConsumerID: moved.ConsumerID, Cost: 3, WindowStart: &now},
			{WindowID: "w2", ConsumerType: moved.ConsumerType, ConsumerID: moved.ConsumerID, Cost: 4, WindowStart: &now},
			{WindowID: "w", ConsumerType: other.ConsumerType, ConsumerID: other.ConsumerID, Cost: 9, WindowStart: &now},
		}).Error)
		holdCounter(store, counterKey("w2", moved), CounterState{TotalUsage: CounterUsage{Cost: 1}, Start: unixNanos(now)})

		require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(moved, []string{"w", "w2"})))
		require.Equal(t, 3.0, counterOf(t, store, "w", moved).TotalUsage.Cost)
		require.Equal(t, 1.0, counterOf(t, store, "w2", moved).TotalUsage.Cost)
		_, held := store.limitCounters.Get(counterKey("w", other))
		require.False(t, held)
	})
}

// The saved counters of more consumers than one query asks for are read together, each under its own type and ID and
// only on the windows asked for it: another type's consumer with the same ID and a window named for another consumer
// stay out.
func TestTheSavedCountersOfManyConsumersAreReadTogether(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0)},
			configstoreTables.TableLimitWindow{ID: "w2", ResetPeriod: "1w", MaxCost: schemas.Ptr(5.0)})
		now := time.Now().UTC()
		var saved []configstoreTables.TableLimitCounter
		var asked, unasked []CounterKey
		save := func(key CounterKey) {
			saved = append(saved, configstoreTables.TableLimitCounter{WindowID: key.WindowID, ConsumerType: key.ConsumerType, ConsumerID: key.ConsumerID, Cost: float64(len(saved) + 1), WindowStart: &now})
		}
		for i := range loadCountersBatch + 20 {
			id := strconv.Itoa(i)
			key := CounterKey{WindowID: "w", ConsumerType: "assignment", ConsumerID: id}
			asked = append(asked, key)
			save(key)
			if i < 10 {
				twin, elsewhere := key, key
				twin.ConsumerType, elsewhere.WindowID = "member", "w2"
				save(twin)
				save(elsewhere)
				if i == 0 {
					asked = append(asked, twin, CounterKey{WindowID: "w2", ConsumerType: "assignment", ConsumerID: "none"})
					unasked = append(unasked, elsewhere)
				} else {
					unasked = append(unasked, twin, elsewhere)
				}
			}
		}
		require.NoError(t, db.Create(&saved).Error)

		require.NoError(t, store.LoadLimitCounters(t.Context(), asked))
		for i := range saved {
			key := CounterKey{WindowID: saved[i].WindowID, ConsumerType: saved[i].ConsumerType, ConsumerID: saved[i].ConsumerID}
			st, held := store.limitCounters.Get(key)
			require.Equal(t, !slices.Contains(unasked, key), held, "%+v", key)
			if held {
				require.Equal(t, saved[i].Cost, st.TotalUsage.Cost, "%+v", key)
			}
		}
		require.NoError(t, store.LoadLimitCounters(t.Context(), nil))
	})
}

// A consumer whose saved counter has its own schedule keeps it: each rolling period begins a whole number of
// periods after that date and not the window's, through a period's end, a Reset Usage, a turn on the calendar
// and back, a changed period, a save and a restart. Another consumer's periods stay the window's.
func TestAConsumerKeepsTheScheduleItBrought(t *testing.T) {
	const day = 24 * time.Hour
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		from, made := now.Add(-10*day-20*time.Hour), now.Add(-5*day-3*time.Hour)
		window := configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0), CreatedAt: made}
		limit := configstoreTables.TableLimit{ID: "l"}
		putLimit(t, store, limit, window)
		moved, other := schemas.LimitRef{ID: "l", ConsumerType: "consumer", ConsumerID: "moved"}, schemas.LimitRef{ID: "l", ConsumerType: "consumer", ConsumerID: "other"}
		opened := now.Add(-20 * time.Hour)
		require.NoError(t, db.Create(&configstoreTables.TableLimitCounter{WindowID: "w", ConsumerType: "consumer", ConsumerID: "moved", Cost: 4, WindowStart: &opened, UsageResetAt: &opened, PeriodsFrom: &from}).Error)
		require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(moved, []string{"w"})))
		// use charges a dollar and requires what the consumer has used since its period began at start.
		use := func(step string, cost float64, start time.Time) {
			t.Helper()
			store.ChargeLimits(t.Context(), limitsFor(moved), CounterUsage{Cost: 1})
			st := counterOf(t, store, "w", moved)
			require.Equal(t, cost, st.TotalUsage.Cost, step)
			require.Equal(t, start, timeOfNanos(st.Start), step)
			_, windows := store.LimitUse(moved, nil)
			require.Equal(t, from, windows[0].Anchor, step)
		}
		use("the open period goes on", 5, opened)
		store.ChargeLimits(t.Context(), limitsFor(other), CounterUsage{Cost: 1})
		require.Equal(t, now.Add(-3*time.Hour), timeOfNanos(counterOf(t, store, "w", other).Start))

		st := counterOf(t, store, "w", moved)
		st.Start, st.ResetAt = unixNanos(opened.Add(-day)), unixNanos(opened.Add(-day))
		holdCounter(store, counterKey("w", moved), st)
		require.Equal(t, []CounterKey{counterKey("w", moved)}, store.ResetExpiredCounters())
		use("the next period", 1, opened)

		window.UsageResetAt = &now
		putLimit(t, store, limit, window)
		use("after a Reset Usage", 1, opened)

		aligned := limit
		aligned.CalendarAligned = true
		window.CalendarAlignedAt, window.AlignedFromPeriod = &now, schemas.Ptr("1d")
		putLimit(t, store, aligned, window)
		window.CalendarAlignedAt, window.AlignedFromPeriod = nil, nil
		today := configstoreTables.GetCalendarPeriodStart("1d", now, time.January)
		calendar := opened
		if today.After(opened) {
			calendar = today
		}
		use("on the calendar", 2, calendar)
		putLimit(t, store, limit, window)
		use("off the calendar, the open period goes on until the schedule's next", 3, calendar)

		window.ResetPeriod = "2d"
		putLimit(t, store, limit, window)
		use("a longer period", 4, calendar)

		saveCounters(t, store, nil)
		restart(t, store)
		use("after a restart", 5, calendar)
		require.NoError(t, db.Where("consumer_id = ?", "moved").Delete(&configstoreTables.TableLimitCounter{}).Error)
		saveCounters(t, store, nil)
		restart(t, store)
		use("saved in a new row", 6, calendar)
	})
}

// Deleting counters drops those named and no other of their windows, from the database only when asked to.
func TestDeletedCountersAreTheOnesNamed(t *testing.T) {
	onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
		gone, kept := CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: "gone"}, CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: "kept"}
		for _, key := range []CounterKey{gone, kept} {
			holdCounter(store, key, CounterState{Start: unixNanos(time.Now())})
		}
		saveCounters(t, store, nil)
		saved := func() (ids []string) {
			require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Where("consumer_type = ?", "consumer").Order("consumer_id").Pluck("consumer_id", &ids).Error)
			return ids
		}
		require.NoError(t, store.DeleteLimitCounters(t.Context(), []CounterKey{gone}, false))
		_, held := store.limitCounters.Get(gone)
		require.False(t, held)
		require.Equal(t, []string{"gone", "kept"}, saved())
		require.NoError(t, store.DeleteLimitCounters(t.Context(), []CounterKey{gone}, true))
		require.Equal(t, []string{"kept"}, saved())
		_, held = store.limitCounters.Get(kept)
		require.True(t, held)
	})
}

// hookedCounterDB is a counterDB that calls inTx inside each transaction, after its writes and before its
// commit, and makes the transaction return what inTx does.
type hookedCounterDB struct {
	counterDB
	inTx func() error
}

// ExecuteTransaction runs fn, then inTx, in one transaction.
func (c hookedCounterDB) ExecuteTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return c.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := fn(tx); err != nil {
			return err
		}
		return c.inTx()
	})
}

// onPostgresCounters runs test on Postgres with a store that holds the counters of window "w" for these
// consumers, each with a cost of 1 used and saved.
func onPostgresCounters(t *testing.T, consumers []string, test func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB)) {
	db := openDumpGuardPostgres(t)
	require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}, &configstoreTables.TableLimitCounter{}))
	store := counterStoreOn(t, db)
	now := unixNanos(time.Now().UTC().Truncate(time.Microsecond))
	for _, id := range consumers {
		holdCounter(store, CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: id}, CounterState{TotalUsage: CounterUsage{Cost: 1}, Start: now, ResetAt: now})
	}
	saveCounters(t, store, nil)
	test(t, store, db)
}

// counterStoreOn is a store that holds a limit with a one-day window "w" and saves its counters to db, as
// one node of a cluster does.
func counterStoreOn(t *testing.T, db *gorm.DB) *LocalGovernanceStore {
	t.Helper()
	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0), CreatedAt: time.Now().Add(-time.Hour)})
	store.SetConsumerTerms(consumersSince(time.Time{}))
	store.configStore = counterDB{db: db}
	return store
}

// A save locks the rows it changes and no others: a row that already holds what the save would write stays
// free for other writers until the save commits, whoever counted the usage of the rows beside it.
func TestASaveLocksOnlyTheCountersItChangesOnPostgres(t *testing.T) {
	key := func(id string) CounterKey { return CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: id} }
	all := []string{"a", "b", "c", "d"}
	for name, tc := range map[string]struct {
		change  func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB)
		remote  RemoteUsage
		changed []string
	}{
		"nothing changed": {},
		"this node charged a consumer": {
			change: func(t *testing.T, store *LocalGovernanceStore, _ *gorm.DB) {
				store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l", ConsumerType: "consumer", ConsumerID: "b"}}, CounterUsage{Cost: 1})
			},
			changed: []string{"b"},
		},
		"only another node charged a consumer": {
			remote: func(key CounterKey, _ int64) CounterUsage {
				if key.ConsumerID == "c" {
					return CounterUsage{Cost: 1}
				}
				return CounterUsage{}
			},
			changed: []string{"c"},
		},
		"another node wrote a row this node did not charge": {
			change: func(t *testing.T, _ *LocalGovernanceStore, db *gorm.DB) {
				require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Where("consumer_id = ?", "d").UpdateColumn("cost", 0.5).Error)
			},
			changed: []string{"d"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			onPostgresCounters(t, all, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
				if tc.change != nil {
					tc.change(t, store, db)
				}
				locked := []string{}
				store.configStore = hookedCounterDB{counterDB: counterDB{db: db}, inTx: func() error {
					var free []string
					// Another connection, which skips every row the open save has locked.
					if err := db.Model(&configstoreTables.TableLimitCounter{}).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Pluck("consumer_id", &free).Error; err != nil {
						return err
					}
					for _, id := range all {
						if !slices.Contains(free, id) {
							locked = append(locked, id)
						}
					}
					return nil
				}}
				saveCounters(t, store, tc.remote)
				require.ElementsMatch(t, tc.changed, locked, "the counters the save locked")
				var rows []configstoreTables.TableLimitCounter
				require.NoError(t, db.Find(&rows).Error)
				for _, row := range rows {
					want := counterOf(t, store, "w", schemas.LimitRef{ID: "l", ConsumerType: "consumer", ConsumerID: row.ConsumerID}).TotalUsage.Cost
					if tc.remote != nil {
						want += tc.remote(key(row.ConsumerID), 0).Cost
					}
					require.Equal(t, want, row.Cost, "the saved usage of %s", row.ConsumerID)
				}
			})
		})
	}
}

// Two nodes that save the same counters at once, and a save that meets a clean-up of the same rows on
// another node, wait for each other and never deadlock: every writer takes the rows in one order. A lock on
// the middle row makes both writers hold rows before either can go on.
func TestWritersOfTheSameCountersDoNotDeadlockOnPostgres(t *testing.T) {
	const consumers = 100
	ids := make([]string, consumers)
	for i := range ids {
		ids[i] = fmt.Sprintf("c-%03d", i)
	}
	key := func(id string) CounterKey {
		return CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: id}
	}
	for name, second := range map[string]func(t *testing.T, store *LocalGovernanceStore) func(context.Context) error{
		"another node's save": func(t *testing.T, store *LocalGovernanceStore) func(context.Context) error {
			for _, id := range ids {
				holdCounter(store, key(id), CounterState{TotalUsage: CounterUsage{Cost: 3}, Start: unixNanos(time.Now()), ResetAt: unixNanos(time.Now())})
			}
			return store.GetLimitCounterDumper(t.Context(), nil, nil)
		},
		"the clean-up of a removed window": func(t *testing.T, store *LocalGovernanceStore) func(context.Context) error {
			putLimit(t, store, configstoreTables.TableLimit{ID: "l"})
			store.removedWindows.Put("w", struct{}{})
			return func(ctx context.Context) error { return store.CleanUpLimitCounters(ctx, true) }
		},
		"the clean-up of removed consumers": func(t *testing.T, store *LocalGovernanceStore) func(context.Context) error {
			// A caller collects the keys from a map, so they come in any order; this is one of them.
			keys := make([]CounterKey, 0, consumers)
			for _, id := range slices.Backward(ids) {
				keys = append(keys, key(id))
			}
			return func(ctx context.Context) error { return store.DeleteLimitCounters(ctx, keys, true) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := openDumpGuardPostgres(t)
			require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimit{}, &configstoreTables.TableLimitWindow{}, &configstoreTables.TableLimitCounter{}))
			old := time.Now().Add(-time.Hour).UTC()
			// Consumers come and go in any order, so the rows do not lie in the order of their keys.
			for _, id := range slices.Backward(ids) {
				require.NoError(t, db.Create(&configstoreTables.TableLimitCounter{WindowID: "w", ConsumerType: "consumer", ConsumerID: id, Cost: 1, WindowStart: &old, UsageResetAt: &old}).Error)
			}
			require.NoError(t, db.Exec("ANALYZE governance_limit_counters").Error)
			saver, other := counterStoreOn(t, db), counterStoreOn(t, db)
			for _, id := range ids {
				holdCounter(saver, key(id), CounterState{TotalUsage: CounterUsage{Cost: 2}, Start: unixNanos(time.Now()), ResetAt: unixNanos(time.Now())})
			}
			// writeLimitCounters skips a deadlock it met, so the transaction's own result is what tells.
			results := &txResults{counterDB: counterDB{db: db}}
			saver.configStore = results
			save, write := saver.GetLimitCounterDumper(t.Context(), nil, nil), second(t, other)

			blocker := db.Begin()
			require.NoError(t, blocker.Error)
			defer blocker.Rollback()
			var row configstoreTables.TableLimitCounter
			require.NoError(t, blocker.Clauses(clause.Locking{Strength: "UPDATE"}).Where("consumer_id = ?", ids[consumers/2]).Take(&row).Error)
			waiting := func(n int64) {
				t.Helper()
				require.Eventually(t, func() bool {
					var got int64
					err := db.Table("pg_stat_activity").Where("datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%governance_limit_counters%'").Count(&got).Error
					return err == nil && got == n
				}, 10*time.Second, 5*time.Millisecond, "%d writers never waited", n)
			}
			saved, written := make(chan error, 1), make(chan error, 1)
			go func() { saved <- save(t.Context()) }()
			waiting(1)
			go func() { written <- write(t.Context()) }()
			waiting(2)
			require.NoError(t, blocker.Rollback().Error)
			require.NoError(t, <-saved)
			require.NoError(t, <-written)
			require.Zero(t, results.deadlocks.Load(), "the save was the one Postgres ended")
		})
	}
}

// txResults is a counterDB that counts the transactions a deadlock ended.
type txResults struct {
	counterDB
	deadlocks atomic.Int64
}

// ExecuteTransaction runs fn in a transaction and counts a deadlock.
func (c *txResults) ExecuteTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	err := c.counterDB.ExecuteTransaction(ctx, fn)
	if isDumpDeadlock(err) {
		c.deadlocks.Add(1)
	}
	return err
}

// A chunk whose transaction fails is saved by the next save although nothing was charged since. A deadlock
// ends only its own chunk and is not an error; any other failure is returned.
func TestASaveThatFailedIsRepeatedByTheNext(t *testing.T) {
	for name, tc := range map[string]struct {
		fail  error
		saved int64
	}{
		"a deadlock":      {fail: &pgconn.PgError{Code: "40P01"}, saved: 1},
		"a lost database": {fail: errors.New("connection reset")},
	} {
		t.Run(name, func(t *testing.T) {
			onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
				now := unixNanos(time.Now().UTC().Truncate(time.Microsecond))
				for i := range dumpBatchSize + 1 {
					holdCounter(store, CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: fmt.Sprintf("c-%04d", i)}, CounterState{TotalUsage: CounterUsage{Cost: 1}, Start: now, ResetAt: now})
				}
				rows := func() (n int64) {
					require.NoError(t, db.Model(&configstoreTables.TableLimitCounter{}).Where("cost = 1").Count(&n).Error)
					return n
				}
				failed := false
				store.configStore = hookedCounterDB{counterDB: counterDB{db: db}, inTx: func() error {
					if failed {
						return nil
					}
					failed = true
					return tc.fail
				}}
				err := store.GetLimitCounterDumper(t.Context(), nil, nil)(t.Context())
				if tc.saved > 0 {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.fail)
				}
				require.Equal(t, tc.saved, rows())
				saveCounters(t, store, nil)
				require.EqualValues(t, dumpBatchSize+1, rows())
			})
		})
	}
}

// A counter nothing was charged to since the last save is not written again: its row holds what the save
// would write, whatever the precision and the zone its instants come back in. The smallest change a row can
// hold is written.
func TestAnIdleCounterIsNotWrittenAgain(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	at := func(nanos int) int64 { return unixNanos(now) + int64(nanos) }
	usage := CounterUsage{Cost: 0.1 + 0.2, Tokens: 1<<60 + 1, Requests: 3}
	for name, st := range map[string]CounterState{
		"whole seconds":            {TotalUsage: usage, Start: at(0), ResetAt: at(0)},
		"nanoseconds":              {TotalUsage: usage, Start: at(123_456_789), ResetAt: at(123_456_789)},
		"just below a microsecond": {TotalUsage: usage, Start: at(999_999_999), ResetAt: at(1_999)},
		"never cleared":            {TotalUsage: usage, Start: at(1)},
		"no usage":                 {Start: at(1), ResetAt: at(1)},
	} {
		t.Run(name, func(t *testing.T) {
			onCounterDatabases(t, func(t *testing.T, store *LocalGovernanceStore, db *gorm.DB) {
				key := CounterKey{WindowID: "w", ConsumerType: "consumer", ConsumerID: "a"}
				holdCounter(store, key, st)
				saveCounters(t, store, nil)
				writes := 0
				store.configStore = hookedCounterDB{counterDB: counterDB{db: db}, inTx: func() error { writes++; return nil }}
				saveCounters(t, store, nil)
				require.Zero(t, writes, "a second save of the same usage")
				restart(t, store)
				saveCounters(t, store, nil)
				require.Zero(t, writes, "a save after a restart")
				moved := st
				moved.Start += int64(time.Microsecond)
				holdCounter(store, key, moved)
				saveCounters(t, store, nil)
				require.Equal(t, 1, writes, "a save of a period one microsecond later")
			})
		})
	}
}

// A window that starts with the cost of a shorter one is enforced with it: on a node that loads its counter
// before it holds the window, which counts none of it as its own usage, and after a restart.
func TestANewWindowCountsOnFromTheCostItStartsWith(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	store.configStore = h.configStore
	id := ""
	save := func(caps ...configstoreTables.LimitWindowConfig) []string {
		t.Helper()
		require.NoError(t, h.configStore.ExecuteTransaction(t.Context(), func(tx *gorm.DB) (err error) {
			id, err = h.configStore.SaveLimit(t.Context(), tx, "global", "", id, configstore.PlacedLimit{
				Config: configstoreTables.LimitConfig{Windows: caps}, NewWindowTakesShorterCost: true})
			return err
		}))
		placed, err := h.configStore.GetPlacedLimits(t.Context(), "global", []string{""})
		require.NoError(t, err)
		require.Len(t, placed[""], 1)
		var windows []string
		for _, w := range placed[""][0].Config.Windows {
			windows = append(windows, w.ID)
		}
		require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(schemas.LimitRef{}, windows)))
		require.NoError(t, store.live.Refresh(t.Context(), []livestore.Ref{{Kind: livestore.KindLimit, ID: id}}))
		return windows
	}
	day := configstoreTables.LimitWindowConfig{Reset: "1d", Cost: schemas.Ptr(10.0)}
	save(day)
	limits := []schemas.Limit{{ID: id}}
	store.ChargeLimits(t.Context(), limits, CounterUsage{Cost: 4, Tokens: 100, Requests: 1})
	saveCounters(t, store, nil)

	month := save(day, configstoreTables.LimitWindowConfig{Reset: "1M", Cost: schemas.Ptr(5.0)})[1]
	st := counterOf(t, store, month, schemas.LimitRef{})
	require.Equal(t, CounterUsage{Cost: 4}, st.TotalUsage)
	require.Zero(t, st.OwnUsage(), "every node loads it, so none counts it as its own")
	_, err := store.CheckLimits(t.Context(), limits, nil)
	require.NoError(t, err)

	store.ChargeLimits(t.Context(), limits, CounterUsage{Cost: 1})
	require.Empty(t, store.ResetExpiredCounters(), "its first period has only begun")
	saveCounters(t, store, nil)
	restart(t, store)
	require.Equal(t, CounterUsage{Cost: 5}, counterOf(t, store, month, schemas.LimitRef{}).TotalUsage)
	decision, err := store.CheckLimits(t.Context(), limits, nil)
	require.Error(t, err)
	require.Equal(t, DecisionBudgetExceeded, decision)
}

// A token or request cap that a save moves to another window of its limit counts on there with all that memory counted
// for it: what the saved row does not have yet, once whatever both windows counted, and in the period that is open then.
// So does what a consumer of the limit used, unless the consumer has no cap on what moved. The counters begin as those of a limit made from a budget and a rate limit: each window counted what it caps alone.
func TestAMovedCapCountsOnInMemory(t *testing.T) {
	limitTo := schemas.Ptr(int64(1000))
	window := func(id, reset string, cost, tokens, requests bool) configstoreTables.LimitWindowConfig {
		w := configstoreTables.LimitWindowConfig{ID: id, Reset: reset}
		if cost {
			w.Cost = schemas.Ptr(100.0)
		}
		if tokens {
			w.Tokens = limitTo
		}
		if requests {
			w.Requests = limitTo
		}
		return w
	}
	type windows = []configstoreTables.LimitWindowConfig
	const c, k, r, no = true, true, true, false
	began := map[string]time.Duration{"1h": 10 * time.Minute, "1d": 20 * time.Minute, "1M": 240 * time.Hour}
	charged := CounterUsage{Cost: 1, Tokens: 30, Requests: 1}
	before := windows{window("hour", "1h", no, k, no), window("day", "1d", c, no, r), window("month", "1M", c, no, no)}
	for _, tc := range []struct {
		name   string
		before windows
		saves  []windows
		reset  bool
		used   string       // the window that has the caps in the end, by its reset period
		want   CounterUsage // what it counted: 900 tokens, 5 requests and a cost of 2 before the start, and charged after
		own    CounterUsage // how much of that is this node's
	}{
		{name: "to a window that was there", before: before, saves: []windows{{window("day", "1d", c, k, r), window("month", "1M", c, no, no)}},
			used: "1d", want: CounterUsage{Cost: 3, Tokens: 930, Requests: 6}, own: charged},
		{name: "to a budget's window whose longer period is over", before: before, saves: []windows{{window("day", "1d", c, no, r), window("month", "1h", c, k, no)}},
			used: "1h", want: CounterUsage{Tokens: 930}, own: CounterUsage{Tokens: 30}},
		{name: "to a window the save adds", before: before, saves: []windows{{window("day", "1d", c, no, r), window("month", "1M", c, no, no), window("", "1w", no, k, no)}},
			used: "1w", want: CounterUsage{Tokens: 930}, own: CounterUsage{Tokens: 30}},
		{name: "to a window the save adds, then to one that was there", before: before,
			saves: []windows{{window("day", "1d", c, no, r), window("month", "1M", c, no, no), window("", "1w", no, k, no)}, {window("day", "1d", c, k, r), window("month", "1M", c, no, no)}},
			used:  "1d", want: CounterUsage{Cost: 3, Tokens: 930, Requests: 6}, own: charged},
		{name: "two windows swap their caps", before: windows{window("hour", "1h", no, k, no), window("day", "1d", no, no, r)}, saves: []windows{{window("hour", "1h", no, no, r), window("day", "1d", no, k, no)}},
			used: "1d", want: CounterUsage{Cost: 1, Tokens: 930, Requests: 6}, own: charged},
		{name: "to a period the old one began before", before: windows{window("month", "1M", c, k, no), window("day", "1d", c, no, no)}, saves: []windows{{window("month", "1M", c, no, no), window("day", "1d", c, k, no)}},
			used: "1d", want: CounterUsage{Cost: 3, Tokens: 30, Requests: 1}, own: charged},
		{name: "a save that clears the usage and adds a window", before: before, saves: []windows{{window("day", "1d", c, no, r), window("month", "1M", c, no, no), window("", "1w", no, k, no)}}, reset: true, used: "1w"},
		{name: "a save that clears the usage", before: before, saves: []windows{{window("day", "1d", c, k, r), window("month", "1M", c, no, no)}}, reset: true, used: "1d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
			store := h.mustGovernanceStore(NewMockLogger(), nil)
			store.configStore = h.configStore
			store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, _, consumerID string) (since time.Time, caps ConsumerCaps, ok bool) {
				if consumerID == "uncapped" {
					caps = ConsumerCaps{Cost: 100, Own: HasOwnCaps | NoTokenCap | NoRequestCap}
				}
				return since, caps, true
			})
			consumers := []schemas.LimitRef{{ID: "l", ConsumerType: "consumer", ConsumerID: "one"}, {ID: "l", ConsumerType: "consumer", ConsumerID: "uncapped"}}
			now := time.Now().UTC().Truncate(time.Microsecond)
			require.NoError(t, h.db.Create(&configstoreTables.TableLimit{ID: "l", Scope: "global", Model: configstoreTables.ModelConfigAllModels, CreatedAt: now, UpdatedAt: now}).Error)
			for _, w := range tc.before {
				start := now.Add(-began[w.Reset])
				used := configstoreTables.TableLimitCounter{WindowID: w.ID, WindowStart: &start, UsageResetAt: &start}
				if w.Cost != nil {
					used.Cost = 2
				}
				if w.Tokens != nil {
					used.Tokens = 900
				}
				if w.Requests != nil {
					used.Requests = 5
				}
				require.NoError(t, h.db.Create(&configstoreTables.TableLimitWindow{ID: w.ID, LimitID: "l", ResetPeriod: w.Reset, MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests, CreatedAt: start}).Error)
				require.NoError(t, h.db.Create(&used).Error)
				for _, ref := range consumers {
					used.ConsumerType, used.ConsumerID = ref.ConsumerType, ref.ConsumerID
					require.NoError(t, h.db.Create(&used).Error)
				}
			}
			refresh := func() { h.refresh(livestore.Ref{Kind: livestore.KindLimit, ID: "l"}) }
			refresh()
			restart(t, store)
			for _, ref := range append([]schemas.LimitRef{{ID: "l"}}, consumers...) {
				store.ChargeLimits(t.Context(), []schemas.Limit{{ID: ref.ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}}, charged)
			}

			var stored []*registry.Limit
			for _, caps := range tc.saves {
				require.NoError(t, h.configStore.ExecuteTransaction(t.Context(), func(tx *gorm.DB) error {
					_, err := h.configStore.SaveLimit(t.Context(), tx, "global", "", "l", configstore.PlacedLimit{Config: configstoreTables.LimitConfig{Windows: caps}, ResetUsage: tc.reset})
					return err
				}))
				var err error
				stored, err = registry.LimitsByID(t.Context(), h.db, []string{"l"})
				require.NoError(t, err)
				for range 2 { // a reload whose refresh failed runs again
					require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(schemas.LimitRef{}, registry.LimitWindowIDs(stored[0]))))
					store.MoveLimitUsage(stored[0], slices.Values(consumers), nil)
				}
				refresh()
			}
			at := slices.IndexFunc(stored[0].Windows, func(w registry.LimitWindow) bool { return w.ResetPeriod == tc.used })
			counter := func(ref schemas.LimitRef) (CounterState, bool) {
				return store.LimitCounter(CounterKey{WindowID: stored[0].Windows[at].ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID})
			}
			owner, _ := counter(schemas.LimitRef{})
			require.Equal(t, tc.want, owner.TotalUsage)
			require.Equal(t, tc.own, owner.OwnUsage(), "what every node loaded is no node's own")
			one, _ := counter(consumers[0])
			require.Equal(t, []CounterUsage{tc.want, tc.own}, []CounterUsage{one.TotalUsage, one.OwnUsage()}, "the consumer's")
			if owner.TotalUsage != (CounterUsage{}) {
				require.Equal(t, []int64{owner.Start, owner.ResetAt}, []int64{one.Start, one.ResetAt}, "it counts since when the owner's does")
			}
			uncapped, counts := counter(consumers[1])
			require.False(t, counts && uncapped.TotalUsage.Tokens >= 900, "without a cap on tokens the consumer has nothing that moves")
			swept := slices.DeleteFunc(store.ResetExpiredCounters(), func(key CounterKey) bool { return key.ConsumerID == "uncapped" })
			require.Empty(t, swept, "it is in the period that is open")

			// It survives the next save of the counters and a restart.
			saveCounters(t, store, nil)
			restart(t, store)
			for _, ref := range []schemas.LimitRef{{}, consumers[0]} {
				st, _ := counter(ref)
				require.Equal(t, tc.want, st.TotalUsage)
			}
		})
	}
}

// What memory counted for a cap goes along to a window the save adds whatever the saved rows have of it: nothing before
// the first save of the counters, or too little when a node that does not know of the window wrote its own count. Only
// a Reset Usage says that it does not, also to a node that has not heard of it when the cap moves.
func TestAMovedCapTakesUsageItsSavedRowLacks(t *testing.T) {
	tokens := schemas.Ptr(int64(1000))
	capped := func(period string) configstore.PlacedLimit {
		return configstore.PlacedLimit{Config: configstoreTables.LimitConfig{Windows: []configstoreTables.LimitWindowConfig{
			{Reset: "1M", Cost: schemas.Ptr(100.0)}, {Reset: period, Tokens: tokens},
		}}}
	}
	reset := capped("1h")
	reset.ResetUsage = true
	resetWith := capped("1w")
	resetWith.ResetUsage = true
	for _, tc := range []struct {
		name   string
		saves  []configstore.PlacedLimit
		lacks  bool // the row of the window the first save adds is written over before the next
		tokens int64
	}{
		{name: "before the first save of the counters", saves: []configstore.PlacedLimit{capped("1w")}, tokens: 30},
		{name: "twice, the row in between written over", saves: []configstore.PlacedLimit{capped("1d"), capped("1w")}, lacks: true, tokens: 30},
		{name: "after a Reset Usage", saves: []configstore.PlacedLimit{reset, capped("1w")}},
		{name: "with a Reset Usage", saves: []configstore.PlacedLimit{resetWith}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
			store := h.mustGovernanceStore(NewMockLogger(), nil)
			store.configStore = h.configStore
			save := func(l configstore.PlacedLimit) *registry.Limit {
				require.NoError(t, h.configStore.ExecuteTransaction(t.Context(), func(tx *gorm.DB) error {
					_, err := h.configStore.SaveLimit(t.Context(), tx, "global", "", "l", l)
					return err
				}))
				stored, err := registry.LimitsByID(t.Context(), h.db, []string{"l"})
				require.NoError(t, err)
				return stored[0]
			}
			now := time.Now().UTC()
			require.NoError(t, h.db.Create(&configstoreTables.TableLimit{ID: "l", Scope: "global", Model: configstoreTables.ModelConfigAllModels, CreatedAt: now, UpdatedAt: now}).Error)
			save(capped("1h"))
			refresh := func() { h.refresh(livestore.Ref{Kind: livestore.KindLimit, ID: "l"}) }
			refresh()
			store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l"}}, CounterUsage{Cost: 1, Tokens: 30, Requests: 1})

			var stored *registry.Limit
			for _, l := range tc.saves {
				stored = save(l)
				if tc.lacks {
					require.NoError(t, h.db.Where("1 = 1").Delete(&configstoreTables.TableLimitCounter{}).Error)
				}
			}
			require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(schemas.LimitRef{}, registry.LimitWindowIDs(stored))))
			store.MoveLimitUsage(stored, nil, nil)
			refresh()
			at := slices.IndexFunc(stored.Windows, func(w registry.LimitWindow) bool { return w.MaxTokens != nil })
			st, _ := store.LimitCounter(CounterKey{WindowID: stored.Windows[at].ID})
			require.Equal(t, CounterUsage{Tokens: tc.tokens}, st.TotalUsage)
		})
	}
}

// TestAMovedCapTakesWhatIsUsedInThePeriodThatBeginsMeanwhile checks requests that count on the window a cap left while its
// limit is yet to be published: they go along, also when the window began a new period in between.
func TestAMovedCapTakesWhatIsUsedInThePeriodThatBeginsMeanwhile(t *testing.T) {
	for name, rolls := range map[string]bool{"the same period": false, "a new period": true} {
		t.Run(name, func(t *testing.T) {
			h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
			store := h.mustGovernanceStore(NewMockLogger(), nil)
			store.configStore = h.configStore
			now := time.Now().UTC()
			require.NoError(t, h.db.Create(&configstoreTables.TableLimit{ID: "l", Scope: "global", Model: configstoreTables.ModelConfigAllModels, CreatedAt: now, UpdatedAt: now}).Error)
			save := func(period string) *registry.Limit {
				require.NoError(t, h.configStore.ExecuteTransaction(t.Context(), func(tx *gorm.DB) error {
					_, err := h.configStore.SaveLimit(t.Context(), tx, "global", "", "l", configstore.PlacedLimit{Config: configstoreTables.LimitConfig{Windows: []configstoreTables.LimitWindowConfig{
						{Reset: "1M", Cost: schemas.Ptr(100.0)}, {Reset: period, Tokens: schemas.Ptr(int64(1000))},
					}}})
					return err
				}))
				stored, err := registry.LimitsByID(t.Context(), h.db, []string{"l"})
				require.NoError(t, err)
				return stored[0]
			}
			tokens := func(l *registry.Limit) CounterKey {
				at := slices.IndexFunc(l.Windows, func(w registry.LimitWindow) bool { return w.MaxTokens != nil })
				return CounterKey{WindowID: l.Windows[at].ID}
			}
			refresh := func() { h.refresh(livestore.Ref{Kind: livestore.KindLimit, ID: "l"}) }
			charge := func(n int64) {
				store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l"}}, CounterUsage{Tokens: n})
			}
			before := save("1h")
			refresh()
			charge(10)
			began := func(ago time.Duration) {
				store.changeCounter(tokens(before), func(st *CounterState) (CounterState, bool) {
					next := *st
					next.Start = now.Add(-ago).UnixNano()
					return next, true
				})
			}
			began(30 * time.Minute)
			after := save("1w")
			require.NoError(t, store.LoadLimitCounters(t.Context(), CounterKeysOf(schemas.LimitRef{}, registry.LimitWindowIDs(after))))
			store.MoveLimitUsage(after, nil, nil)
			if rolls {
				began(2 * time.Hour)
			}
			charge(1)
			refresh()
			st, _ := store.LimitCounter(tokens(after))
			require.EqualValues(t, 11, st.TotalUsage.Tokens)
		})
	}
}
