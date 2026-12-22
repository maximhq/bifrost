package logstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// sessionMoveChunkSize bounds the ids bound into one UPDATE so a long session
// stays under every dialect's parameter limit.
const sessionMoveChunkSize = 500

// ErrSessionMoveUnsupported is returned by log stores that cannot rewrite rows
// in place (ClickHouse stores a row once and replaces it by version).
var ErrSessionMoveUnsupported = fmt.Errorf("moving a session between virtual keys is not supported by this log store")

// ErrSessionMoveConflict is returned when a row the move selected no longer sits under the
// source virtual key by the time it is written, because another move of the same session got there
// first. The transaction is rolled back, so nothing is changed and no spend may be moved.
var ErrSessionMoveConflict = fmt.Errorf("the session's logs were moved by another request; nothing was changed")

// SessionMoveTarget is the attribution a moved log row takes on. A nil optional
// field clears the matching column, so a target with no team leaves the row
// with no team rather than the source key's.
type SessionMoveTarget struct {
	VirtualKeyID     string
	VirtualKeyName   string
	TeamID           *string
	TeamName         *string
	CustomerID       *string
	CustomerName     *string
	BusinessUnitID   *string
	BusinessUnitName *string
}

// SessionMoveLimits is how one row's budget_ids and rate_limit_ids change: the IDs only the source
// key answers to are dropped and the IDs only the target answers to are added. Limits both keys
// answer to are left out of both lists.
type SessionMoveLimits struct {
	RemoveBudgetIDs    []string
	AddBudgetIDs       []string
	RemoveRateLimitIDs []string
	AddRateLimitIDs    []string
}

// SessionMoveRequest asks for every log of one session that was recorded under
// SourceVirtualKeyID to be re-attributed to Target.
type SessionMoveRequest struct {
	SessionID          string
	SourceVirtualKeyID string
	Target             SessionMoveTarget
	// LimitsFor reports how the limit lists of a row served by this provider and model change. Two
	// keys answer to different limits per provider and model (provider-config budgets, per-model
	// limits), so it is asked once per distinct pair among the rows, inside the same transaction
	// that rewrites them. Nil leaves every row's limit lists alone.
	// An error aborts the move, and a real move is rolled back.
	LimitsFor func(provider, model string) (SessionMoveLimits, error)
	// Check, when set, sees the rows and the limit changes just before they are written, on the
	// same rows the write then changes, and can refuse the move by returning an error: a real move
	// is rolled back and the error returned as is. It runs for a dry run too, after the preview is
	// built. It is where a caller makes a decision that must hold for exactly the rows moved.
	Check func(res *SessionMoveResult) error
	// DryRun reports what would move without writing.
	DryRun bool
}

// SessionMoveRow is the part of a moved log the caller needs to work out how much
// each budget window was charged for it. The Removed and Added lists are what the move
// did (or, on a dry run, would do) to this row's limit lists: only IDs the row actually
// held are removed and only IDs it did not hold are added, so they are exactly the limits
// whose usage the row's cost and tokens leave or join.
type SessionMoveRow struct {
	Timestamp   time.Time
	Provider    string
	Model       string
	Cost        float64
	TotalTokens int64
	// CachedReadTokens is the part of TotalTokens the provider served from its prompt cache;
	// a rate limit that excludes cached reads was charged TotalTokens less this.
	CachedReadTokens    int64
	BudgetIDs           []string
	RateLimitIDs        []string
	RemovedBudgetIDs    []string
	AddedBudgetIDs      []string
	RemovedRateLimitIDs []string
	AddedRateLimitIDs   []string
}

// SessionMoveResult reports the rows a move matched.
type SessionMoveResult struct {
	MovedCount int64
	TotalCost  float64
	Rows       []SessionMoveRow
}

// MoveSessionVirtualKey implements LogStore. Matching rows are selected and
// rewritten in one transaction, by id, so the rows reported are exactly the rows
// changed even while the session is still receiving requests.
func (s *RDBLogStore) MoveSessionVirtualKey(ctx context.Context, req SessionMoveRequest) (*SessionMoveResult, error) {
	if strings.TrimSpace(req.SessionID) == "" {
		return nil, fmt.Errorf("sessionID cannot be empty")
	}
	if req.SourceVirtualKeyID == "" || req.Target.VirtualKeyID == "" {
		return nil, fmt.Errorf("source and target virtual key ids are required")
	}

	type moveRow struct {
		ID               string    `gorm:"column:id"`
		Timestamp        time.Time `gorm:"column:timestamp"`
		Provider         string    `gorm:"column:provider"`
		Model            string    `gorm:"column:model"`
		Cost             *float64  `gorm:"column:cost"`
		TotalTokens      *int64    `gorm:"column:total_tokens"`
		CachedReadTokens *int64    `gorm:"column:cached_read_tokens"`
		BudgetIDs        *string   `gorm:"column:budget_ids"`
		RateLimitIDs     *string   `gorm:"column:rate_limit_ids"`
	}
	// scoped applies the caller's query scope, if any, to a statement, so the preview, the
	// conflict check and the write all see the same rows.
	scoped := func(db *gorm.DB) *gorm.DB {
		if scope := queryscope.FromContext(ctx); scope != nil {
			return scope(db)
		}
		return db
	}
	var rows []moveRow
	selectRows := func(db *gorm.DB) error {
		return scoped(db.Model(&Log{})).
			Where("parent_request_id = ? AND virtual_key_id = ?", req.SessionID, req.SourceVirtualKeyID).
			Select("id, timestamp, provider, model, cost, total_tokens, cached_read_tokens, budget_ids, rate_limit_ids").
			Order("id").
			Find(&rows).Error
	}

	// plan works out each row's limit changes, asking req.LimitsFor once per provider and model.
	type pair struct{ provider, model string }
	type rowPlan struct {
		budgetIDs, rateLimitIDs *string
		removedBudgets, addedBudgets,
		removedRateLimits, addedRateLimits []string
	}
	plan := func() ([]rowPlan, error) {
		cache := map[pair]SessionMoveLimits{}
		plans := make([]rowPlan, len(rows))
		for i, row := range rows {
			limits, ok := cache[pair{row.Provider, row.Model}]
			if !ok && req.LimitsFor != nil {
				var err error
				if limits, err = req.LimitsFor(row.Provider, row.Model); err != nil {
					return nil, err
				}
			}
			cache[pair{row.Provider, row.Model}] = limits
			p := &plans[i]
			p.budgetIDs, p.removedBudgets, p.addedBudgets = rewriteIDList(row.BudgetIDs, limits.RemoveBudgetIDs, limits.AddBudgetIDs)
			p.rateLimitIDs, p.removedRateLimits, p.addedRateLimits = rewriteIDList(row.RateLimitIDs, limits.RemoveRateLimitIDs, limits.AddRateLimitIDs)
		}
		return plans, nil
	}
	summarize := func(plans []rowPlan) *SessionMoveResult {
		result := &SessionMoveResult{MovedCount: int64(len(rows)), Rows: make([]SessionMoveRow, 0, len(rows))}
		for i, row := range rows {
			out := SessionMoveRow{
				Timestamp: row.Timestamp, Provider: row.Provider, Model: row.Model,
				BudgetIDs: parseIDList(row.BudgetIDs), RateLimitIDs: parseIDList(row.RateLimitIDs),
				RemovedBudgetIDs: plans[i].removedBudgets, AddedBudgetIDs: plans[i].addedBudgets,
				RemovedRateLimitIDs: plans[i].removedRateLimits, AddedRateLimitIDs: plans[i].addedRateLimits,
			}
			if row.Cost != nil {
				out.Cost = *row.Cost
			}
			if row.TotalTokens != nil {
				out.TotalTokens = *row.TotalTokens
			}
			if row.CachedReadTokens != nil {
				out.CachedReadTokens = *row.CachedReadTokens
			}
			result.TotalCost += out.Cost
			result.Rows = append(result.Rows, out)
		}
		return result
	}

	if req.DryRun {
		if err := selectRows(s.db.WithContext(ctx)); err != nil {
			return nil, err
		}
		plans, err := plan()
		if err != nil {
			return nil, err
		}
		preview := summarize(plans)
		if req.Check != nil {
			if err := req.Check(preview); err != nil {
				return nil, err
			}
		}
		return preview, nil
	}

	var plans []rowPlan
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		rows = nil
		if err := selectRows(tx); err != nil {
			return err
		}
		var err error
		if plans, err = plan(); err != nil {
			return err
		}
		if req.Check != nil {
			if err := req.Check(summarize(plans)); err != nil {
				return err
			}
		}
		// Every write is limited to rows still under the source key: a second move of the same
		// session that selected the same rows waits on the first one's row locks, then matches
		// nothing and is refused instead of rewriting rows that already moved.
		//
		// budget_ids and rate_limit_ids differ per row, so they are rewritten row by row, and only
		// for rows whose list actually changes. They go first, while the rows are still inside the
		// caller's query scope: the attribution update below can move a row out of that scope.
		for i, row := range rows {
			updates := map[string]any{}
			if len(plans[i].removedBudgets) > 0 || len(plans[i].addedBudgets) > 0 {
				updates["budget_ids"] = plans[i].budgetIDs
			}
			if len(plans[i].removedRateLimits) > 0 || len(plans[i].addedRateLimits) > 0 {
				updates["rate_limit_ids"] = plans[i].rateLimitIDs
			}
			if len(updates) == 0 {
				continue
			}
			res := scoped(tx.Model(&Log{})).Where("id = ? AND virtual_key_id = ?", row.ID, req.SourceVirtualKeyID).Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrSessionMoveConflict
			}
		}
		for start := 0; start < len(rows); start += sessionMoveChunkSize {
			end := min(start+sessionMoveChunkSize, len(rows))
			ids := make([]string, 0, end-start)
			for _, row := range rows[start:end] {
				ids = append(ids, row.ID)
			}
			res := scoped(tx.Model(&Log{})).Where("id IN ? AND virtual_key_id = ?", ids, req.SourceVirtualKeyID).Updates(map[string]any{
				"virtual_key_id":     req.Target.VirtualKeyID,
				"virtual_key_name":   req.Target.VirtualKeyName,
				"team_id":            req.Target.TeamID,
				"team_name":          req.Target.TeamName,
				"customer_id":        req.Target.CustomerID,
				"customer_name":      req.Target.CustomerName,
				"business_unit_id":   req.Target.BusinessUnitID,
				"business_unit_name": req.Target.BusinessUnitName,
				// The multi-valued columns describe the old owner; the single-valued
				// ones above are the fallback readers use when these are empty.
				"team_ids":            nil,
				"team_names":          nil,
				"customer_ids":        nil,
				"customer_names":      nil,
				"business_unit_ids":   nil,
				"business_unit_names": nil,
			})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != int64(len(ids)) {
				return ErrSessionMoveConflict
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return summarize(plans), nil
}

// rewriteIDList returns raw's JSON id list without the IDs in remove and with the IDs in add
// appended, plus the IDs it actually removed and added: an ID the list did not hold is not
// removed, and one it already held is not added. A nil result clears the column.
func rewriteIDList(raw *string, remove, add []string) (next *string, removed, added []string) {
	current := parseIDList(raw)
	drop := make(map[string]struct{}, len(remove))
	for _, id := range remove {
		drop[id] = struct{}{}
	}
	kept := make([]string, 0, len(current)+len(add))
	seen := make(map[string]struct{}, len(current)+len(add))
	for _, id := range current {
		if _, ok := drop[id]; ok {
			removed = append(removed, id)
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		kept = append(kept, id)
	}
	for _, id := range add {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		kept = append(kept, id)
		added = append(added, id)
	}
	if len(kept) == 0 {
		return nil, removed, added
	}
	data, err := sonic.Marshal(kept)
	if err != nil {
		return raw, nil, nil
	}
	encoded := string(data)
	return &encoded, removed, added
}

// parseIDList decodes a JSON id list column, treating an empty or malformed
// value as no ids.
func parseIDList(raw *string) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var ids []string
	if err := sonic.Unmarshal([]byte(*raw), &ids); err != nil {
		return nil
	}
	return ids
}
