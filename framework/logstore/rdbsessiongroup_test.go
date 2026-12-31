package logstore

import (
	"context"
	"errors"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// newSessionGroupStore seeds a DB covering the shapes session grouping has to
// get right: a session whose first row is a fallback child, a session whose
// first row is filtered out by a status filter, a single-row session, and rows
// with no session at all.
//
// Named shared-cache DSN for the same reason as newRootsOnlyStore: SearchLogs
// queries from concurrent goroutines, and a plain :memory: DSN gives each
// pooled connection its own empty DB.
func newSessionGroupStore(t *testing.T) (*RDBLogStore, time.Time) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&Log{}))

	now := time.Now()
	strPtr := func(v string) *string { return &v }
	floatPtr := func(v float64) *float64 { return &v }

	seed := []Log{
		// Session s1, three turns. The second turn fell back once, and that
		// attempt is timestamped before the third turn — it must not be mistaken
		// for a session root.
		{ID: "s1-turn1", Timestamp: now, Status: "success", Provider: "openai", SessionID: strPtr("s1"), Cost: floatPtr(1), TotalTokens: 10},
		{ID: "s1-turn2", Timestamp: now.Add(time.Second), Status: "error", Provider: "openai", SessionID: strPtr("s1"), Cost: floatPtr(2), TotalTokens: 20},
		{ID: "s1-turn2-retry", Timestamp: now.Add(2 * time.Second), Status: "success", Provider: "anthropic", FallbackIndex: 1, ParentRequestID: strPtr("s1-turn2"), SessionID: strPtr("s1"), Cost: floatPtr(4), TotalTokens: 40},
		{ID: "s1-turn3", Timestamp: now.Add(3 * time.Second), Status: "success", Provider: "openai", SessionID: strPtr("s1"), Cost: floatPtr(8), TotalTokens: 80},

		// Session s2 whose earliest turn is a fallback child of a row in the same
		// session: the chain root is later in time. The session must still list,
		// rooted at the chain root rather than vanishing behind the child.
		{ID: "s2-child", Timestamp: now, Status: "error", Provider: "openai", FallbackIndex: 1, ParentRequestID: strPtr("s2-root"), SessionID: strPtr("s2"), Cost: floatPtr(1), TotalTokens: 5},
		{ID: "s2-root", Timestamp: now.Add(time.Second), Status: "success", Provider: "openai", SessionID: strPtr("s2"), Cost: floatPtr(3), TotalTokens: 15},

		// Single-row session: no group, so it must carry no session aggregates.
		{ID: "s3-only", Timestamp: now, Status: "success", Provider: "openai", SessionID: strPtr("s3"), Cost: floatPtr(1), TotalTokens: 7},

		// No session at all.
		{ID: "loose", Timestamp: now.Add(4 * time.Second), Status: "success", Provider: "openai", Cost: floatPtr(1), TotalTokens: 3},
	}
	for i := range seed {
		require.NoError(t, db.Create(&seed[i]).Error)
	}

	return &RDBLogStore{db: db, logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}, now
}

// Session grouping collapses every row sharing a session_id onto that session's
// earliest chain root, and rolls the whole session up onto it.
func TestSearchLogsSessionGrouping(t *testing.T) {
	s, _ := newSessionGroupStore(t)
	ctx := context.Background()

	t.Run("collapses each session to its earliest chain root", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"s1-turn1", "s2-root", "s3-only", "loose"}, logIDs(result.Logs))
		require.EqualValues(t, 4, result.Pagination.TotalCount)
	})

	// The case that breaks if the anti-join forgets to require the peer to be a
	// chain root: s2-child is earlier than s2-root, but it is already hidden by
	// roots_only, so letting it suppress s2-root would drop the session entirely.
	t.Run("session whose earliest row is a fallback child still lists", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.Contains(t, logIDs(result.Logs), "s2-root")
	})

	t.Run("session root carries the whole session's rollup", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)

		byID := map[string]Log{}
		for _, log := range result.Logs {
			byID[log.ID] = log
		}

		s1 := byID["s1-turn1"]
		require.EqualValues(t, 3, s1.SessionChildCount)
		require.InDelta(t, 15, s1.SessionTotalCost, 1e-9)
		require.EqualValues(t, 150, s1.SessionTotalTokens)

		s2 := byID["s2-root"]
		require.EqualValues(t, 1, s2.SessionChildCount)
		require.InDelta(t, 4, s2.SessionTotalCost, 1e-9)
		require.EqualValues(t, 20, s2.SessionTotalTokens)
	})

	// A classifier call has no session id but its cost belongs to the turn it reviewed,
	// so the session total includes it; it is not a turn, so the count does not.
	t.Run("session rollup includes session-less children of its turns", func(t *testing.T) {
		parent := "s1-turn3"
		cost := 16.0
		require.NoError(t, s.db.Create(&Log{ID: "s1-turn3-review", Timestamp: time.Now(), Status: "success", Provider: "anthropic", ParentRequestID: &parent, Cost: &cost, TotalTokens: 160}).Error)
		t.Cleanup(func() { s.db.Delete(&Log{}, "id = ?", "s1-turn3-review") })
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.Contains(t, logIDs(result.Logs), "s1-turn1")
		for _, log := range result.Logs {
			if log.ID == "s1-turn1" {
				require.EqualValues(t, 3, log.SessionChildCount)
				require.InDelta(t, 31, log.SessionTotalCost, 1e-9)
				require.EqualValues(t, 310, log.SessionTotalTokens)
			}
		}
	})

	t.Run("session rollup skips children of turns the filter hides", func(t *testing.T) {
		parent := "s1-turn2-retry" // anthropic, so hidden by the openai filter below
		cost := 100.0
		require.NoError(t, s.db.Create(&Log{ID: "s1-retry-review", Timestamp: time.Now(), Status: "success", Provider: "openai", ParentRequestID: &parent, Cost: &cost, TotalTokens: 1000}).Error)
		t.Cleanup(func() { s.db.Delete(&Log{}, "id = ?", "s1-retry-review") })
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true, Providers: []string{"openai"}}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.Contains(t, logIDs(result.Logs), "s1-turn1")
		for _, log := range result.Logs {
			if log.ID == "s1-turn1" {
				require.InDelta(t, 11, log.SessionTotalCost, 1e-9, "only the listed openai turns count")
				require.EqualValues(t, 110, log.SessionTotalTokens)
			}
		}
	})

	t.Run("single-row session and session-less rows stay ordinary", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		for _, log := range result.Logs {
			if log.ID == "s3-only" || log.ID == "loose" {
				require.Zero(t, log.SessionChildCount)
				require.Zero(t, log.SessionTotalCost)
				require.Zero(t, log.SessionTotalTokens)
			}
		}
	})

	t.Run("filtering out the earliest turn promotes the next one", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true, Providers: []string{"anthropic"}}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		// Only s1-turn2-retry is anthropic. Its parent is filtered out, so it is
		// promoted to chain root, and it is then the session's only row.
		require.Equal(t, []string{"s1-turn2-retry"}, logIDs(result.Logs))
	})

	t.Run("ignored for queries already scoped to one group or row", func(t *testing.T) {
		bySession, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true, SessionID: "s1"}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"s1-turn1", "s1-turn2", "s1-turn3"}, logIDs(bySession.Logs))

		byParent, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true, ParentRequestID: "s1-turn2"}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.Equal(t, []string{"s1-turn2-retry"}, logIDs(byParent.Logs))

		byID, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, GroupSessions: true, RequestID: "s1-turn3"}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.Equal(t, []string{"s1-turn3"}, logIDs(byID.Logs))
	})

	t.Run("roots_only alone is unchanged by the new flag", func(t *testing.T) {
		result, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"s1-turn1", "s1-turn2", "s1-turn3", "s2-root", "s3-only", "loose"}, logIDs(result.Logs))
		for _, log := range result.Logs {
			require.Zero(t, log.SessionChildCount, "session aggregates leaked into a plain roots_only query for %s", log.ID)
		}
	})

	// The invariant the two-level view rests on: every row the flat view lists is
	// reachable from the grouped view exactly once, through the session root's
	// own chain plus the session's other chain roots and their chains.
	t.Run("grouped view reaches every filtered row exactly once", func(t *testing.T) {
		for _, f := range []SearchFilters{
			{},
			{Status: []string{"success"}},
			{Providers: []string{"openai"}},
		} {
			flat, err := s.SearchLogs(ctx, f, PaginationOptions{Limit: 50})
			require.NoError(t, err)

			groupFilters := f
			groupFilters.RootsOnly = true
			groupFilters.GroupSessions = true
			roots, err := s.SearchLogs(ctx, groupFilters, PaginationOptions{Limit: 50})
			require.NoError(t, err)

			var seen []string
			expand := func(parentID string) {
				childFilters := f
				childFilters.ParentRequestID = parentID
				children, err := s.SearchLogs(ctx, childFilters, PaginationOptions{Limit: 50})
				require.NoError(t, err)
				seen = append(seen, logIDs(children.Logs)...)
			}
			for _, root := range roots.Logs {
				seen = append(seen, root.ID)
				expand(root.ID)
				if root.SessionID == nil {
					continue
				}
				memberFilters := f
				memberFilters.RootsOnly = true
				memberFilters.SessionID = *root.SessionID
				members, err := s.SearchLogs(ctx, memberFilters, PaginationOptions{Limit: 50})
				require.NoError(t, err)
				for _, member := range members.Logs {
					if member.ID == root.ID {
						continue
					}
					seen = append(seen, member.ID)
					expand(member.ID)
				}
			}

			require.ElementsMatch(t, logIDs(flat.Logs), seen, "grouped view lost or duplicated rows under %+v", f)
		}
	})

	// Internal calls such as safeguard classifiers point at their turn but carry no session id,
	// so the session filter must not hide them from the turn's child count.
	t.Run("session member counts children outside the session", func(t *testing.T) {
		parent := "s1-turn3"
		require.NoError(t, s.db.Create(&Log{ID: "s1-turn3-classifier", Timestamp: time.Now(), Status: "success", Provider: "anthropic", ParentRequestID: &parent, TotalTokens: 9}).Error)
		t.Cleanup(func() { s.db.Delete(&Log{}, "id = ?", "s1-turn3-classifier") })
		members, err := s.SearchLogs(ctx, SearchFilters{RootsOnly: true, SessionID: "s1"}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		require.NotContains(t, logIDs(members.Logs), "s1-turn3-classifier")
		require.Contains(t, logIDs(members.Logs), parent)
		for _, member := range members.Logs {
			if member.ID == parent {
				require.EqualValues(t, 1, member.ChildCount)
				require.EqualValues(t, 9, member.ChildrenTokens)
			}
		}
	})
}

func TestCanUseMatViewFiltersRejectsSessionGrouping(t *testing.T) {
	// Active grouping collapses rows, so the matview's pre-aggregated counts do
	// not describe the result set.
	require.False(t, canUseMatViewFilters(SearchFilters{GroupSessions: true, RootsOnly: true}))

	// Inactive grouping changes nothing about which rows match, so the matview
	// still answers correctly and there is no reason to pay for the raw scan.
	require.True(t, canUseMatViewFilters(SearchFilters{GroupSessions: true}))
}

// canUseMatViewFilters leans on RootsOnly alone to exclude every query that
// actually groups. That is only sound while grouping implies RootsOnly, so pin
// the implication here rather than leaving it as an unwritten assumption.
func TestSessionGroupingActiveImpliesRootsOnly(t *testing.T) {
	for _, f := range []SearchFilters{
		{GroupSessions: true},
		{GroupSessions: true, RootsOnly: true},
		{GroupSessions: true, RootsOnly: true, SessionID: "s1"},
		{GroupSessions: true, RootsOnly: true, ParentRequestID: "p1"},
		{GroupSessions: true, RootsOnly: true, RequestID: "r1"},
		{GroupSessions: false, RootsOnly: true},
	} {
		if f.SessionGroupingActive() {
			require.True(t, f.RootsOnly, "grouping active without RootsOnly under %+v: canUseMatViewFilters would wrongly allow the matview", f)
		}
	}
}

// An empty session_id is not a session. The collapse query has to agree with
// attachSessionAggregates, which already treats "" like NULL, or several
// sessionless rows fold onto a single row that then carries no rollup at all.
func TestSearchLogsSessionGroupingTreatsEmptySessionIDAsNoSession(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&Log{}))

	now := time.Now()
	empty := ""
	seed := []Log{
		{ID: "empty-a", Timestamp: now, Status: "success", Provider: "openai", SessionID: &empty},
		{ID: "empty-b", Timestamp: now.Add(time.Second), Status: "success", Provider: "openai", SessionID: &empty},
		{ID: "null-c", Timestamp: now.Add(2 * time.Second), Status: "success", Provider: "openai"},
	}
	for i := range seed {
		require.NoError(t, db.Create(&seed[i]).Error)
	}
	s := &RDBLogStore{db: db, logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}

	result, err := s.SearchLogs(context.Background(), SearchFilters{RootsOnly: true, GroupSessions: true}, PaginationOptions{Limit: 50})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"empty-a", "empty-b", "null-c"}, logIDs(result.Logs),
		"rows with an empty session_id were collapsed as though they shared a session")
	require.EqualValues(t, 3, result.Pagination.TotalCount)
}

// newSessionMoveStore seeds one session split across two virtual keys, plus an
// unrelated session on the source key.
func newSessionMoveStore(t *testing.T) (*RDBLogStore, time.Time) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&Log{}))

	now := time.Now()
	strPtr := func(v string) *string { return &v }
	floatPtr := func(v float64) *float64 { return &v }

	seed := []Log{
		{ID: "m1", Timestamp: now, Status: "success", Provider: "openai", Model: "gpt-4o", ParentRequestID: strPtr("sess-move"),
			VirtualKeyID: strPtr("vk-a"), VirtualKeyName: strPtr("A"), TeamID: strPtr("team-a"), TeamName: strPtr("Team A"),
			TeamIDs: strPtr(`["team-a"]`), Cost: floatPtr(0.5), TotalTokens: 100,
			BudgetIDs: strPtr(`["b-vk-a","b-team-a","b-global"]`), RateLimitIDs: strPtr(`["rl-vk-a"]`)},
		{ID: "m2", Timestamp: now.Add(time.Second), Status: "success", Provider: "anthropic", Model: "claude", ParentRequestID: strPtr("sess-move"),
			VirtualKeyID: strPtr("vk-a"), VirtualKeyName: strPtr("A"), Cost: floatPtr(0.25), TotalTokens: 40,
			BudgetIDs: strPtr(`["b-vk-a","b-global","b-vk-a-anthropic"]`)},
		// Same session, but already on another key: must not move.
		{ID: "m3", Timestamp: now, Status: "success", Provider: "openai", ParentRequestID: strPtr("sess-move"),
			VirtualKeyID: strPtr("vk-c"), VirtualKeyName: strPtr("C"), Cost: floatPtr(9)},
		// Different session on the source key: must not move.
		{ID: "m4", Timestamp: now, Status: "success", Provider: "openai", ParentRequestID: strPtr("sess-other"),
			VirtualKeyID: strPtr("vk-a"), VirtualKeyName: strPtr("A"), Cost: floatPtr(7)},
	}
	for i := range seed {
		require.NoError(t, db.Create(&seed[i]).Error)
	}
	return &RDBLogStore{db: db, logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}, now
}

// MoveSessionVirtualKey reattributes only the session's rows on the source key,
// rewrites their owner and budget columns, and reports the rows it changed.
func TestMoveSessionVirtualKey(t *testing.T) {
	ctx := context.Background()
	strPtr := func(v string) *string { return &v }

	req := SessionMoveRequest{
		SessionID:          "sess-move",
		SourceVirtualKeyID: "vk-a",
		Target:             SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B", TeamID: strPtr("team-b"), TeamName: strPtr("Team B")},
		// What each key answers to differs per provider: the anthropic rows also carry the
		// source key's anthropic provider-config budget, and the target's own.
		LimitsFor: func(provider, model string) (SessionMoveLimits, error) {
			limits := SessionMoveLimits{
				RemoveBudgetIDs:    []string{"b-vk-a", "b-team-a"},
				AddBudgetIDs:       []string{"b-vk-b"},
				RemoveRateLimitIDs: []string{"rl-vk-a"},
				AddRateLimitIDs:    []string{"rl-vk-b"},
			}
			if provider == "anthropic" {
				limits.RemoveBudgetIDs = append(limits.RemoveBudgetIDs, "b-vk-a-anthropic")
				limits.AddBudgetIDs = append(limits.AddBudgetIDs, "b-vk-b-anthropic")
			}
			return limits, nil
		},
	}

	// Every subtest builds its own store, so each can run alone: movedToB seeds the session
	// and then moves it from vk-a to vk-b, the state several subtests start from.
	fresh := func(t *testing.T) *RDBLogStore {
		t.Helper()
		store, _ := newSessionMoveStore(t)
		return store
	}
	movedToB := func(t *testing.T) *RDBLogStore {
		t.Helper()
		store := fresh(t)
		_, err := store.MoveSessionVirtualKey(ctx, req)
		require.NoError(t, err)
		return store
	}

	t.Run("dry run reports without writing", func(t *testing.T) {
		store := fresh(t)
		dry := req
		dry.DryRun = true
		res, err := store.MoveSessionVirtualKey(ctx, dry)
		require.NoError(t, err)
		require.Equal(t, int64(2), res.MovedCount)
		require.InDelta(t, 0.75, res.TotalCost, 1e-9)
		var count int64
		require.NoError(t, store.db.Model(&Log{}).Where("virtual_key_id = ?", "vk-a").Count(&count).Error)
		require.Equal(t, int64(3), count, "dry run must not change any row")
	})

	t.Run("move rewrites rows", func(t *testing.T) {
		store := fresh(t)
		res, err := store.MoveSessionVirtualKey(ctx, req)
		require.NoError(t, err)
		require.Equal(t, int64(2), res.MovedCount)
		require.Equal(t, int64(140), res.Rows[0].TotalTokens+res.Rows[1].TotalTokens)
		// Each row reports the limits that actually left and joined it, per provider.
		require.Equal(t, []string{"b-vk-a", "b-team-a"}, res.Rows[0].RemovedBudgetIDs)
		require.Equal(t, []string{"b-vk-b"}, res.Rows[0].AddedBudgetIDs)
		require.Equal(t, []string{"rl-vk-a"}, res.Rows[0].RemovedRateLimitIDs)
		require.Equal(t, []string{"b-vk-a", "b-vk-a-anthropic"}, res.Rows[1].RemovedBudgetIDs, "a limit the row never held is not reported as removed")
		require.Equal(t, []string{"b-vk-b", "b-vk-b-anthropic"}, res.Rows[1].AddedBudgetIDs)
		require.Empty(t, res.Rows[1].RemovedRateLimitIDs)

		var m1, m2, m3, m4 Log
		require.NoError(t, store.db.First(&m1, "id = ?", "m1").Error)
		require.NoError(t, store.db.First(&m2, "id = ?", "m2").Error)
		require.NoError(t, store.db.First(&m3, "id = ?", "m3").Error)
		require.NoError(t, store.db.First(&m4, "id = ?", "m4").Error)

		require.Equal(t, "vk-b", *m1.VirtualKeyID)
		require.Equal(t, "B", *m1.VirtualKeyName)
		require.Equal(t, "team-b", *m1.TeamID)
		require.Nil(t, m1.TeamIDs, "the old owner's multi-valued column must be cleared")
		require.JSONEq(t, `["b-global","b-vk-b"]`, *m1.BudgetIDs)
		require.JSONEq(t, `["rl-vk-b"]`, *m1.RateLimitIDs)
		require.JSONEq(t, `["b-global","b-vk-b","b-vk-b-anthropic"]`, *m2.BudgetIDs)
		require.Equal(t, "team-b", *m2.TeamID, "a row with no team takes the target's team")

		require.Equal(t, "vk-c", *m3.VirtualKeyID, "a row already on another key stays")
		require.Equal(t, "vk-a", *m4.VirtualKeyID, "a different session stays")
	})

	t.Run("a target with no team clears the team", func(t *testing.T) {
		store := movedToB(t)
		res, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{
			SessionID:          "sess-move",
			SourceVirtualKeyID: "vk-b",
			Target:             SessionMoveTarget{VirtualKeyID: "vk-d", VirtualKeyName: "D"},
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), res.MovedCount)
		var m1 Log
		require.NoError(t, store.db.First(&m1, "id = ?", "m1").Error)
		require.Equal(t, "vk-d", *m1.VirtualKeyID)
		require.Nil(t, m1.TeamID)
		require.Nil(t, m1.TeamName)
	})

	t.Run("a refusing check rolls the move back", func(t *testing.T) {
		store := movedToB(t)
		before := req
		refuse := errors.New("over limit")
		before.Check = func(res *SessionMoveResult) error {
			require.Equal(t, int64(2), res.MovedCount, "the check sees the rows the write would change")
			return refuse
		}
		before.SourceVirtualKeyID = "vk-b"
		before.Target = SessionMoveTarget{VirtualKeyID: "vk-e", VirtualKeyName: "E"}
		_, err := store.MoveSessionVirtualKey(ctx, before)
		require.ErrorIs(t, err, refuse)
		var count int64
		require.NoError(t, store.db.Model(&Log{}).Where("virtual_key_id = ?", "vk-b").Count(&count).Error)
		require.Equal(t, int64(2), count, "the rows stay on the source key")
	})

	t.Run("a failing limit lookup aborts the move", func(t *testing.T) {
		store := movedToB(t)
		failing := req
		failing.SourceVirtualKeyID = "vk-b"
		failing.Target = SessionMoveTarget{VirtualKeyID: "vk-e", VirtualKeyName: "E"}
		lookup := errors.New("governance unavailable")
		failing.LimitsFor = func(string, string) (SessionMoveLimits, error) { return SessionMoveLimits{}, lookup }
		_, err := store.MoveSessionVirtualKey(ctx, failing)
		require.ErrorIs(t, err, lookup)
		var count int64
		require.NoError(t, store.db.Model(&Log{}).Where("virtual_key_id = ?", "vk-b").Count(&count).Error)
		require.Equal(t, int64(2), count)
	})

	t.Run("second move finds nothing", func(t *testing.T) {
		store := movedToB(t)
		res, err := store.MoveSessionVirtualKey(ctx, req)
		require.NoError(t, err)
		require.Zero(t, res.MovedCount)
	})

	t.Run("rejects empty ids", func(t *testing.T) {
		store := fresh(t)
		_, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{SessionID: " ", SourceVirtualKeyID: "a", Target: SessionMoveTarget{VirtualKeyID: "b"}})
		require.Error(t, err)
		_, err = store.MoveSessionVirtualKey(ctx, SessionMoveRequest{SessionID: "s", Target: SessionMoveTarget{VirtualKeyID: "b"}})
		require.Error(t, err)
	})
}

// rewriteIDList drops, appends and de-duplicates ids, and reports only the ids that really
// left or joined the list.
func TestRewriteIDList(t *testing.T) {
	strPtr := func(v string) *string { return &v }
	next, removed, added := rewriteIDList(strPtr(`["a","b"]`), []string{"a", "never-held"}, []string{"c", "b"})
	require.JSONEq(t, `["b","c"]`, *next)
	require.Equal(t, []string{"a"}, removed)
	require.Equal(t, []string{"c"}, added)

	same, removed, added := rewriteIDList(strPtr(`["a"]`), nil, []string{"a"})
	require.JSONEq(t, `["a"]`, *same)
	require.Empty(t, removed)
	require.Empty(t, added)

	cleared, removed, _ := rewriteIDList(strPtr(`["a"]`), []string{"a"}, nil)
	require.Nil(t, cleared)
	require.Equal(t, []string{"a"}, removed)

	none, removed, added := rewriteIDList(nil, nil, nil)
	require.Nil(t, none)
	require.Empty(t, removed)
	require.Empty(t, added)
}

// The move runs on the caller's query scope, like the preview does, so a caller who cannot see
// a row cannot rewrite it either.
func TestMoveSessionVirtualKeyHonorsQueryScope(t *testing.T) {
	store, _ := newSessionMoveStore(t)
	ctx := queryscope.WithQueryScope(context.Background(), func(db *gorm.DB) *gorm.DB {
		return db.Where("id <> ?", "m2")
	})
	res, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{
		SessionID: "sess-move", SourceVirtualKeyID: "vk-a", Target: SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B"},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), res.MovedCount, "the rows outside the caller's scope are not matched")
	var m1, m2 Log
	require.NoError(t, store.db.First(&m1, "id = ?", "m1").Error)
	require.NoError(t, store.db.First(&m2, "id = ?", "m2").Error)
	require.Equal(t, "vk-b", *m1.VirtualKeyID)
	require.Equal(t, "vk-a", *m2.VirtualKeyID, "a row outside the scope stays on the source key")
}

// A move whose target owner is outside the caller's query scope still rewrites each row's limit lists:
// they are written while the row is in scope, before the attribution update moves it out.
func TestMoveSessionVirtualKeyRewritesLimitListsWhenTheMoveLeavesTheScope(t *testing.T) {
	store, _ := newSessionMoveStore(t)
	ctx := queryscope.WithQueryScope(context.Background(), func(db *gorm.DB) *gorm.DB {
		return db.Where("team_id = ?", "team-a")
	})
	res, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{
		SessionID: "sess-move", SourceVirtualKeyID: "vk-a",
		Target: SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B", TeamID: func() *string { v := "team-b"; return &v }()},
		LimitsFor: func(provider, model string) (SessionMoveLimits, error) {
			return SessionMoveLimits{RemoveBudgetIDs: []string{"b-vk-a", "b-team-a"}, AddBudgetIDs: []string{"b-vk-b"}}, nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), res.MovedCount)
	var m1 Log
	require.NoError(t, store.db.First(&m1, "id = ?", "m1").Error)
	require.Equal(t, "vk-b", *m1.VirtualKeyID)
	require.Equal(t, "team-b", *m1.TeamID)
	require.NotNil(t, m1.BudgetIDs)
	require.JSONEq(t, `["b-global","b-vk-b"]`, *m1.BudgetIDs, "the stored list follows the move even though the row left the caller's scope")
}

// conflictAfter returns a query scope that lets the first n statements through untouched and then
// hides row m2 from every later one. The move reads its rows with the first statement, so the
// later writes match fewer rows than were read, as they would if another move had taken that row
// in between.
func conflictAfter(n int) func(*gorm.DB) *gorm.DB {
	calls := 0
	return func(db *gorm.DB) *gorm.DB {
		calls++
		if calls <= n {
			return db
		}
		return db.Where("id <> ?", "m2")
	}
}

// A row that leaves the source key between the read and a limit-list write refuses the move with
// ErrSessionMoveConflict and rolls back the list rewrites that already ran.
func TestMoveSessionVirtualKeyRollsBackWhenAListWriteMatchesNoRow(t *testing.T) {
	store, _ := newSessionMoveStore(t)
	// Statement 1 reads the rows and statement 2 rewrites m1's lists; m2's list write is the third.
	ctx := queryscope.WithQueryScope(context.Background(), conflictAfter(2))
	_, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{
		SessionID: "sess-move", SourceVirtualKeyID: "vk-a", Target: SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B"},
		LimitsFor: func(provider, model string) (SessionMoveLimits, error) {
			return SessionMoveLimits{RemoveBudgetIDs: []string{"b-vk-a"}, AddBudgetIDs: []string{"b-vk-b"}}, nil
		},
	})
	require.ErrorIs(t, err, ErrSessionMoveConflict)
	var m1, m2 Log
	require.NoError(t, store.db.First(&m1, "id = ?", "m1").Error)
	require.NoError(t, store.db.First(&m2, "id = ?", "m2").Error)
	require.Equal(t, "vk-a", *m1.VirtualKeyID, "nothing moved")
	require.Equal(t, "vk-a", *m2.VirtualKeyID, "nothing moved")
	require.JSONEq(t, `["b-vk-a","b-team-a","b-global"]`, *m1.BudgetIDs, "m1's list rewrite is rolled back with the failed move")
}

// With no limit list to rewrite, only the attribution write can notice a row that left the source
// key: it matches fewer rows than were read, refuses the move and moves nothing.
func TestMoveSessionVirtualKeyRefusesWhenTheAttributionWriteMatchesFewerRows(t *testing.T) {
	store, _ := newSessionMoveStore(t)
	ctx := queryscope.WithQueryScope(context.Background(), conflictAfter(1))
	_, err := store.MoveSessionVirtualKey(ctx, SessionMoveRequest{
		SessionID: "sess-move", SourceVirtualKeyID: "vk-a", Target: SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B"},
	})
	require.ErrorIs(t, err, ErrSessionMoveConflict)
	var count int64
	require.NoError(t, store.db.Model(&Log{}).Where("parent_request_id = ? AND virtual_key_id = ?", "sess-move", "vk-a").Count(&count).Error)
	require.Equal(t, int64(2), count, "both rows are still on the source key")
}

// The cached-read tokens of each moved row are reported, so a rate limit that excludes cached reads
// can be charged the net figure.
func TestMoveSessionVirtualKeyReportsCachedReadTokens(t *testing.T) {
	store, _ := newSessionMoveStore(t)
	require.NoError(t, store.db.Model(&Log{}).Where("id = ?", "m1").Update("cached_read_tokens", 60).Error)
	res, err := store.MoveSessionVirtualKey(context.Background(), SessionMoveRequest{
		SessionID: "sess-move", SourceVirtualKeyID: "vk-a", Target: SessionMoveTarget{VirtualKeyID: "vk-b", VirtualKeyName: "B"}, DryRun: true,
	})
	require.NoError(t, err)
	var cached int64
	for _, row := range res.Rows {
		cached += row.CachedReadTokens
	}
	require.Equal(t, int64(60), cached)
}
