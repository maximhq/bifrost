// This file holds the admin action that moves a session from one virtual key to another.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// MoveSessionVirtualKeyRequest is the body of POST /api/governance/sessions/{session_id}/move-virtual-key.
type MoveSessionVirtualKeyRequest struct {
	SourceVirtualKeyID string `json:"source_virtual_key_id"`
	TargetVirtualKeyID string `json:"target_virtual_key_id"`
	// DryRun reports the plan without changing anything.
	DryRun bool `json:"dry_run,omitempty"`
	// Force moves the session even when the target key would exceed a budget.
	Force bool `json:"force,omitempty"`
}

// SessionMoveBudgetChange is one budget's usage before and after a move.
type SessionMoveBudgetChange struct {
	ID          string  `json:"id"`
	Delta       float64 `json:"delta"`
	UsageBefore float64 `json:"usage_before"`
	UsageAfter  float64 `json:"usage_after"`
	MaxLimit    float64 `json:"max_limit"`
	// ExceedsLimit is true when the move leaves the budget over its limit.
	ExceedsLimit bool `json:"exceeds_limit"`
}

// SessionMoveRateLimitChange is one rate limit's counters before and after a move.
type SessionMoveRateLimitChange struct {
	ID             string `json:"id"`
	TokensDelta    int64  `json:"tokens_delta"`
	RequestsDelta  int64  `json:"requests_delta"`
	TokensBefore   int64  `json:"tokens_before"`
	TokensAfter    int64  `json:"tokens_after"`
	RequestsBefore int64  `json:"requests_before"`
	RequestsAfter  int64  `json:"requests_after"`
}

// MoveSessionVirtualKeyResponse describes what a move did, or with dry_run what it would do.
type MoveSessionVirtualKeyResponse struct {
	SessionID          string                       `json:"session_id"`
	SourceVirtualKeyID string                       `json:"source_virtual_key_id"`
	TargetVirtualKeyID string                       `json:"target_virtual_key_id"`
	DryRun             bool                         `json:"dry_run"`
	MovedLogs          int64                        `json:"moved_logs"`
	TotalCost          float64                      `json:"total_cost"`
	TotalTokens        int64                        `json:"total_tokens"`
	Budgets            []SessionMoveBudgetChange    `json:"budgets"`
	RateLimits         []SessionMoveRateLimitChange `json:"rate_limits"`
}

// sessionMoveTargetFor builds the attribution moved rows take on from the target key.
func (h *GovernanceHandler) sessionMoveTargetFor(ctx context.Context, vk *configstoreTables.TableVirtualKey) logstore.SessionMoveTarget {
	target := logstore.SessionMoveTarget{VirtualKeyID: vk.ID, VirtualKeyName: vk.Name}
	if vk.Team != nil {
		id, name := vk.Team.ID, vk.Team.Name
		target.TeamID, target.TeamName = &id, &name
	}
	customer := vk.Customer
	if customer == nil && vk.Team != nil {
		customer = vk.Team.Customer
	}
	if customer != nil {
		id, name := customer.ID, customer.Name
		target.CustomerID, target.CustomerName = &id, &name
	}
	if vk.BusinessUnitID != nil && *vk.BusinessUnitID != "" {
		id := *vk.BusinessUnitID
		target.BusinessUnitID = &id
		h.applyBusinessUnits(ctx, []*configstoreTables.TableVirtualKey{vk})
		if vk.BusinessUnit != nil {
			name := vk.BusinessUnit.Name
			target.BusinessUnitName = &name
		}
	}
	return target
}

// sessionMoveSnapshot is the live budgets and rate limits a move touches, by ID.
type sessionMoveSnapshot struct {
	budgets    map[string]*configstoreTables.TableBudget
	rateLimits map[string]*configstoreTables.TableRateLimit
}

// errSessionMoveOverLimit refuses a move that would leave a budget over its limit.
var errSessionMoveOverLimit = errors.New("the move would leave a budget over its limit")

// snapshotFor reads the budgets and rate limits the rows name, as stored, and gives them the usage
// the governance store counts for them (OverlayLiveUsage), the same figure every other response
// that shows a limit carries. A limit whose row is gone is left out: it was deleted since the log
// row named it, so there is nothing to move onto or off it. Without a governance store the stored
// usage stands.
func (h *GovernanceHandler) snapshotFor(ctx context.Context, rows []logstore.SessionMoveRow) (sessionMoveSnapshot, error) {
	snap := sessionMoveSnapshot{
		budgets:    map[string]*configstoreTables.TableBudget{},
		rateLimits: map[string]*configstoreTables.TableRateLimit{},
	}
	for _, row := range rows {
		for _, ids := range [][]string{row.RemovedBudgetIDs, row.AddedBudgetIDs} {
			for _, id := range ids {
				if _, seen := snap.budgets[id]; seen {
					continue
				}
				b, err := h.configStore.GetBudget(ctx, id)
				if errors.Is(err, configstore.ErrNotFound) || (err == nil && b == nil) {
					continue
				}
				if err != nil {
					return snap, err
				}
				snap.budgets[id] = b
			}
		}
		for _, ids := range [][]string{row.RemovedRateLimitIDs, row.AddedRateLimitIDs} {
			for _, id := range ids {
				if _, seen := snap.rateLimits[id]; seen {
					continue
				}
				rl, err := h.configStore.GetRateLimit(ctx, id)
				if errors.Is(err, configstore.ErrNotFound) || (err == nil && rl == nil) {
					continue
				}
				if err != nil {
					return snap, err
				}
				snap.rateLimits[id] = rl
			}
		}
	}
	budgetRows := make([]configstoreTables.TableBudget, 0, len(snap.budgets))
	for _, b := range snap.budgets {
		budgetRows = append(budgetRows, *b)
	}
	rateLimitRows := make([]*configstoreTables.TableRateLimit, 0, len(snap.rateLimits))
	for _, rl := range snap.rateLimits {
		rateLimitRows = append(rateLimitRows, rl)
	}
	h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{budgetRows}, rateLimitRows)
	for i := range budgetRows {
		snap.budgets[budgetRows[i].ID] = &budgetRows[i]
	}
	return snap, nil
}

// planSessionMove turns the rows a move touches into usage deltas.
//
// Each row names the limits that leave it and the limits that join it (the store worked these out
// per provider and model, so provider-config budgets and per-model limits move too). Only spend
// inside a limit's current window is moved: a row older than the window's last reset was already
// wiped from the counter, so subtracting it would under-count spend that is still live. The same
// holds per counter for rate limits.
func planSessionMove(rows []logstore.SessionMoveRow, snap sessionMoveSnapshot) (map[string]float64, map[string]RateLimitUsageDelta) {
	budgetDeltas := map[string]float64{}
	rateLimitDeltas := map[string]RateLimitUsageDelta{}
	for _, row := range rows {
		inWindow := func(id string) bool {
			b := snap.budgets[id]
			return b != nil && !row.Timestamp.Before(usageWindowStart(b.LastReset, b.UsageResetEpoch))
		}
		for _, id := range row.RemovedBudgetIDs {
			if inWindow(id) {
				budgetDeltas[id] -= row.Cost
			}
		}
		for _, id := range row.AddedBudgetIDs {
			if inWindow(id) {
				budgetDeltas[id] += row.Cost
			}
		}
		carry := func(id string, sign int64) {
			rl := snap.rateLimits[id]
			if rl == nil {
				return
			}
			d := rateLimitDeltas[id]
			if !row.Timestamp.Before(usageWindowStart(rl.TokenLastReset, rl.TokenUsageResetEpoch)) {
				// A limit that leaves cached reads out was charged the net figure.
				charged := row.TotalTokens
				if rl.ExcludeCachedReadTokens {
					charged = netOfCachedReads(row.TotalTokens, row.CachedReadTokens)
				}
				d.Tokens += sign * charged
			}
			if !row.Timestamp.Before(usageWindowStart(rl.RequestLastReset, rl.RequestUsageResetEpoch)) {
				d.Requests += sign
			}
			rateLimitDeltas[id] = d
		}
		for _, id := range row.RemovedRateLimitIDs {
			carry(id, -1)
		}
		for _, id := range row.AddedRateLimitIDs {
			carry(id, 1)
		}
	}
	return budgetDeltas, rateLimitDeltas
}

// usageWindowStart is the earliest time whose spend a limit's counter still holds. It is the
// limit's usage reset epoch (Unix nanoseconds), which only a reset that cleared the counter moves,
// and not LastReset, which calendar alignment also moves forward while keeping the counter. A zero
// epoch means unknown, and LastReset stands in for it.
func usageWindowStart(lastReset time.Time, usageResetEpoch int64) time.Time {
	if usageResetEpoch > 0 {
		return time.Unix(0, usageResetEpoch)
	}
	return lastReset
}

// netOfCachedReads is gross less the tokens served from the prompt cache, never below zero. It
// matches what the governance store charges a rate limit that excludes cached reads.
func netOfCachedReads(gross, cachedReads int64) int64 {
	if cachedReads <= 0 {
		return gross
	}
	if cachedReads >= gross {
		return 0
	}
	return gross - cachedReads
}

// sessionMoveLimitsFor answers the log store's per-row question: which limits leave a row served by
// this provider and model, and which join it. The governance store says which limits each key
// answers to for the pair, so the rows leave exactly what the source was charged to and join
// exactly what the target will be; a limit both keys answer to is the same budget either way and
// stays put.
func (h *GovernanceHandler) sessionMoveLimitsFor(ctx context.Context, sourceID, targetID string) func(provider, model string) (logstore.SessionMoveLimits, error) {
	return func(provider, model string) (logstore.SessionMoveLimits, error) {
		sourceBudgets, sourceRateLimits, err := h.manager.VirtualKeyLimitIDs(ctx, sourceID, schemas.ModelProvider(provider), model)
		if err != nil {
			return logstore.SessionMoveLimits{}, err
		}
		targetBudgets, targetRateLimits, err := h.manager.VirtualKeyLimitIDs(ctx, targetID, schemas.ModelProvider(provider), model)
		if err != nil {
			return logstore.SessionMoveLimits{}, err
		}
		return logstore.SessionMoveLimits{
			RemoveBudgetIDs:    difference(sourceBudgets, targetBudgets),
			AddBudgetIDs:       difference(targetBudgets, sourceBudgets),
			RemoveRateLimitIDs: difference(sourceRateLimits, targetRateLimits),
			AddRateLimitIDs:    difference(targetRateLimits, sourceRateLimits),
		}, nil
	}
}

// difference returns the ids in a that are not in b.
func difference(a, b []string) []string {
	var out []string
	for _, id := range a {
		if !slices.Contains(b, id) {
			out = append(out, id)
		}
	}
	return out
}

// moveSessionVirtualKey handles POST /api/governance/sessions/{session_id}/move-virtual-key.
//
// It re-attributes a session's logs from a source virtual key to a target one and moves
// the spend with them: usage leaves the budgets and rate limits only the source answers
// to and lands on those only the target answers to, worked out per row from the row's provider
// and model. Budgets the two keys share are untouched, since the same budget paid either way.
func (h *GovernanceHandler) moveSessionVirtualKey(ctx *fasthttp.RequestCtx) {
	if h.logManager == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Logging is not enabled")
		return
	}
	sessionID, _ := ctx.UserValue("session_id").(string)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "session_id is required")
		return
	}
	var req MoveSessionVirtualKeyRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}
	if req.SourceVirtualKeyID == "" || req.TargetVirtualKeyID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "source_virtual_key_id and target_virtual_key_id are required")
		return
	}
	if req.SourceVirtualKeyID == req.TargetVirtualKeyID {
		SendError(ctx, fasthttp.StatusBadRequest, "source and target virtual keys must differ")
		return
	}

	loadVK := func(id, role string) (*configstoreTables.TableVirtualKey, bool) {
		vk, err := h.configStore.GetVirtualKey(ctx, id)
		if err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("%s virtual key not found", role))
			} else {
				logger.Error("failed to load %s virtual key %s for session move: %v", role, id, err)
				SendError(ctx, fasthttp.StatusInternalServerError, "Failed to retrieve virtual key")
			}
			return nil, false
		}
		return vk, true
	}
	source, ok := loadVK(req.SourceVirtualKeyID, "source")
	if !ok {
		return
	}
	target, ok := loadVK(req.TargetVirtualKeyID, "target")
	if !ok {
		return
	}

	// The logs cannot be put back by a retry once they have moved (no rows are left under the
	// source key), so be sure governance can move the spend before touching them: it must hold
	// both keys.
	for _, vk := range []*configstoreTables.TableVirtualKey{source, target} {
		if _, _, err := h.manager.VirtualKeyLimitIDs(ctx, vk.ID, "", ""); err != nil {
			logger.Error("session move refused: governance cannot answer for virtual key %s: %v", vk.ID, err)
			SendError(ctx, fasthttp.StatusServiceUnavailable, "Governance is not available for the virtual keys involved; nothing was moved")
			return
		}
	}

	// The limit check runs on the rows the move changes, inside the log store's transaction, so
	// rows that arrived since the preview are checked too and force stays the only way over a
	// limit. The plan it settles on is the one applied afterwards.
	var (
		plannedBudgets    map[string]float64
		plannedRateLimits map[string]RateLimitUsageDelta
		plannedSnapshot   sessionMoveSnapshot
		plannedRes        *logstore.SessionMoveResult
		// enforce is off for the preview, which reports the plan whatever it finds, and on for
		// the write.
		enforce bool
	)
	moveReq := logstore.SessionMoveRequest{
		SessionID:          sessionID,
		SourceVirtualKeyID: source.ID,
		Target:             h.sessionMoveTargetFor(ctx, target),
		LimitsFor:          h.sessionMoveLimitsFor(ctx, source.ID, target.ID),
		Check: func(res *logstore.SessionMoveResult) error {
			snap, err := h.snapshotFor(ctx, res.Rows)
			if err != nil {
				return err
			}
			plannedSnapshot, plannedRes = snap, res
			plannedBudgets, plannedRateLimits = planSessionMove(res.Rows, snap)
			if !enforce || req.Force {
				return nil
			}
			for _, change := range buildSessionMoveResponse(sessionID, req, res, plannedBudgets, plannedRateLimits, snap).Budgets {
				if change.ExceedsLimit && change.Delta > 0 {
					return errSessionMoveOverLimit
				}
			}
			return nil
		},
		DryRun: true,
	}

	// Plan first, against the rows as they are now.
	preview, err := h.logManager.MoveSessionVirtualKey(ctx, moveReq)
	if err != nil {
		h.sendSessionMoveError(ctx, err)
		return
	}
	if preview.MovedCount == 0 {
		SendError(ctx, fasthttp.StatusNotFound, "No logs for this session were recorded under the source virtual key")
		return
	}
	resp := buildSessionMoveResponse(sessionID, req, preview, plannedBudgets, plannedRateLimits, plannedSnapshot)
	if req.DryRun {
		SendJSON(ctx, resp)
		return
	}
	if !req.Force {
		for _, change := range resp.Budgets {
			if change.ExceedsLimit && change.Delta > 0 {
				SendJSONWithStatus(ctx, resp, fasthttp.StatusConflict)
				return
			}
		}
	}

	moveReq.DryRun, enforce = false, true
	moved, err := h.logManager.MoveSessionVirtualKey(ctx, moveReq)
	if err != nil {
		if errors.Is(err, errSessionMoveOverLimit) {
			// Rows arrived after the preview and pushed the target over a limit: nothing was written.
			SendJSONWithStatus(ctx, buildSessionMoveResponse(sessionID, req, plannedRes, plannedBudgets, plannedRateLimits, plannedSnapshot), fasthttp.StatusConflict)
			return
		}
		h.sendSessionMoveError(ctx, err)
		return
	}
	// The logs have moved: record the change before any step that can still fail.
	lib.RecordAuditChange(ctx, "virtual_key.session_moved", "virtual_key", target.ID, target.Name,
		map[string]any{"session_id": sessionID, "virtual_key_id": source.ID, "virtual_key_name": source.Name},
		map[string]any{"session_id": sessionID, "virtual_key_id": target.ID, "virtual_key_name": target.Name, "moved_logs": moved.MovedCount, "total_cost": moved.TotalCost, "forced": req.Force})

	if err := h.manager.AdjustUsageInMemory(ctx, plannedBudgets, plannedRateLimits); err != nil {
		// The logs are already under the target key, so replaying the move finds no rows (404) and
		// cannot repair the usage: answer it as saved but not applied, not as a failed move.
		logger.Error("session %s moved from %s to %s but adjusting usage failed: %v", sessionID, source.ID, target.ID, err)
		SendReloadFailure(ctx, "Session logs moved")
		return
	}
	logger.Info("moved session %s (%d logs, $%.6f) from virtual key %s to %s", sessionID, moved.MovedCount, moved.TotalCost, source.ID, target.ID)

	// Show the figures the store holds now, not the snapshot plus the delta: concurrent traffic and
	// the zero floor can make them differ.
	resp = buildSessionMoveResponse(sessionID, req, moved, plannedBudgets, plannedRateLimits, plannedSnapshot)
	h.overlayMoveResponse(ctx, &resp, plannedSnapshot)
	SendJSON(ctx, resp)
}

// overlayMoveResponse replaces the after figures of a finished move with the usage the governance
// store counts for each limit now, read back through OverlayLiveUsage over the rows the move
// started from, and recomputes whether each budget is over its limit. A limit the snapshot holds no
// row for keeps the figure the delta gave.
func (h *GovernanceHandler) overlayMoveResponse(ctx context.Context, resp *MoveSessionVirtualKeyResponse, snap sessionMoveSnapshot) {
	budgetRows := make([]configstoreTables.TableBudget, 0, len(resp.Budgets))
	budgetAt := make([]int, 0, len(resp.Budgets))
	for i, change := range resp.Budgets {
		if b := snap.budgets[change.ID]; b != nil {
			budgetRows = append(budgetRows, *b)
			budgetAt = append(budgetAt, i)
		}
	}
	rateLimitRows := make([]*configstoreTables.TableRateLimit, 0, len(resp.RateLimits))
	rateLimitAt := make([]int, 0, len(resp.RateLimits))
	for i, change := range resp.RateLimits {
		if rl := snap.rateLimits[change.ID]; rl != nil {
			clone := *rl
			rateLimitRows = append(rateLimitRows, &clone)
			rateLimitAt = append(rateLimitAt, i)
		}
	}
	if !h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{budgetRows}, rateLimitRows) {
		return
	}
	for n, i := range budgetAt {
		change := &resp.Budgets[i]
		change.UsageAfter = budgetRows[n].CurrentUsage
		change.ExceedsLimit = change.MaxLimit > 0 && change.UsageAfter > change.MaxLimit
	}
	for n, i := range rateLimitAt {
		change := &resp.RateLimits[i]
		change.TokensAfter = rateLimitRows[n].TokenCurrentUsage
		change.RequestsAfter = rateLimitRows[n].RequestCurrentUsage
	}
}

func (h *GovernanceHandler) sendSessionMoveError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, logstore.ErrSessionMoveUnsupported) {
		SendError(ctx, fasthttp.StatusNotImplemented, err.Error())
		return
	}
	if errors.Is(err, logstore.ErrSessionMoveConflict) {
		SendError(ctx, fasthttp.StatusConflict, err.Error())
		return
	}
	logger.Error("failed to move session between virtual keys: %v", err)
	SendError(ctx, fasthttp.StatusInternalServerError, "Failed to move session")
}

// buildSessionMoveResponse reports usage before and after the deltas, in a stable order.
func buildSessionMoveResponse(
	sessionID string,
	req MoveSessionVirtualKeyRequest,
	res *logstore.SessionMoveResult,
	budgetDeltas map[string]float64,
	rateLimitDeltas map[string]RateLimitUsageDelta,
	snap sessionMoveSnapshot,
) MoveSessionVirtualKeyResponse {
	resp := MoveSessionVirtualKeyResponse{
		SessionID:          sessionID,
		SourceVirtualKeyID: req.SourceVirtualKeyID,
		TargetVirtualKeyID: req.TargetVirtualKeyID,
		DryRun:             req.DryRun,
		MovedLogs:          res.MovedCount,
		TotalCost:          res.TotalCost,
		Budgets:            []SessionMoveBudgetChange{},
		RateLimits:         []SessionMoveRateLimitChange{},
	}
	for _, row := range res.Rows {
		resp.TotalTokens += row.TotalTokens
	}
	budgetIDs := make([]string, 0, len(budgetDeltas))
	for id := range budgetDeltas {
		budgetIDs = append(budgetIDs, id)
	}
	sort.Strings(budgetIDs)
	for _, id := range budgetIDs {
		change := SessionMoveBudgetChange{ID: id, Delta: budgetDeltas[id]}
		if b := snap.budgets[id]; b != nil {
			change.UsageBefore = b.CurrentUsage
			change.MaxLimit = b.EffectiveMaxLimit()
		}
		change.UsageAfter = max(change.UsageBefore+change.Delta, 0)
		change.ExceedsLimit = change.MaxLimit > 0 && change.UsageAfter > change.MaxLimit
		resp.Budgets = append(resp.Budgets, change)
	}
	rateLimitIDs := make([]string, 0, len(rateLimitDeltas))
	for id := range rateLimitDeltas {
		rateLimitIDs = append(rateLimitIDs, id)
	}
	sort.Strings(rateLimitIDs)
	for _, id := range rateLimitIDs {
		delta := rateLimitDeltas[id]
		change := SessionMoveRateLimitChange{ID: id, TokensDelta: delta.Tokens, RequestsDelta: delta.Requests}
		if rl := snap.rateLimits[id]; rl != nil {
			change.TokensBefore = rl.TokenCurrentUsage
			change.RequestsBefore = rl.RequestCurrentUsage
		}
		change.TokensAfter = max(change.TokensBefore+delta.Tokens, 0)
		change.RequestsAfter = max(change.RequestsBefore+delta.Requests, 0)
		resp.RateLimits = append(resp.RateLimits, change)
	}
	return resp
}
