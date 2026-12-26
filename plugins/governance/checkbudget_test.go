package governance

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// The checks and charges here are what a budget and a rate limit kept as rows of their own did. No request
// reaches them: they state the rules the counters of windows are compared with, over the usage states the
// store still keeps for such rows.

// CheckBudget checks the budgets of each entity in hierarchy order against their baselines, the
// per-entity form of CheckBudgets the budget tests drive.
func (gs *LocalGovernanceStore) CheckBudget(ctx context.Context, entityWiseBudgets EntityWiseBudgets, baselines map[string]float64) (Decision, error) {
	// Check each budget in hierarchy order using in-memory data
	now := time.Now()
	for entity, budgets := range entityWiseBudgets {
		for _, budget := range budgets {
			if decision, err := gs.checkBudget(entity, budget, baselines, now); err != nil {
				return decision, err
			}
		}
	}
	return DecisionAllow, nil
}

// CheckBudgets reports the first of the given budgets that is exhausted.
func (gs *LocalGovernanceStore) CheckBudgets(ctx context.Context, limits []schemas.Limit, baselines map[string]float64) (Decision, error) {
	now := time.Now()
	for _, limit := range limits {
		settings, st, ok := gs.budgetAt(limit.ID)
		if !ok {
			continue
		}
		budget := budgetView(settings, st)
		if decision, err := gs.checkBudget(limitLabel(limit), &budget, baselines, now); err != nil {
			return decision, err
		}
	}
	return DecisionAllow, nil
}

// checkBudget reports whether one budget, held by the named entity, is exhausted at now once its
// remote baseline is added to its local usage.
func (gs *LocalGovernanceStore) checkBudget(entity string, budget *configstoreTables.TableBudget, baselines map[string]float64, now time.Time) (Decision, error) {
	// Whether the window has closed must be decided by exactly the same
	// predicate the reset path uses. Open-coding it here previously
	// disagreed with budgetResetTarget in two ways: it ignored
	// IsCalendarAligned, so a calendar-aligned budget was judged on a
	// rolling clock for enforcement while resetting on the calendar; and
	// it had no non-positive-duration guard, so because time.Since is
	// always at least zero such a budget skipped enforcement forever,
	// which is unlimited spend.
	//
	// An expired-but-unswept budget is skipped rather than denied: the
	// reset lands on the next sweep or in the post-request usage bump,
	// and skipping errs permissive for at most one ticker interval.
	if gs.budgetResetTarget(budget, now) != nil {
		gs.logger.Debug("LocalStore CheckBudget: Budget %s (%s) expired, skipping check", budget.ID, entity)
		return DecisionAllow, nil
	}
	baseline, exists := baselines[budget.ID]
	if !exists {
		baseline = 0
	}
	effectiveMaxLimit := budget.EffectiveMaxLimit()
	gs.logger.Debug("LocalStore CheckBudget: Checking %s budget %s: local=%.4f, remote=%.4f, total=%.4f, limit=%.4f",
		entity, budget.ID, budget.CurrentUsage, baseline, budget.CurrentUsage+baseline, effectiveMaxLimit)
	// Check if current usage (local + remote baseline) exceeds budget limit
	if budget.CurrentUsage+baseline >= effectiveMaxLimit {
		gs.logger.Debug("LocalStore CheckBudget: Budget %s EXCEEDED", budget.ID)
		return DecisionBudgetExceeded, fmt.Errorf("%s budget exceeded: %.4f >= %.4f dollars",
			entity, budget.CurrentUsage+baseline, effectiveMaxLimit)
	}
	return DecisionAllow, nil
}

// CheckRateLimits is CheckBudgets for rate limits.
func (gs *LocalGovernanceStore) CheckRateLimits(ctx context.Context, limits []schemas.Limit, tokensBaselines map[string]int64, requestsBaselines map[string]int64) (Decision, error) {
	if len(limits) == 0 {
		return DecisionAllow, nil
	}
	sessionContinuation := isLiveSessionContinuation(ctx)
	now := time.Now()
	for _, limit := range limits {
		settings, st, ok := gs.rateLimitAt(limit.ID)
		if !ok {
			continue
		}
		rateLimit := rateLimitView(settings, st)
		if decision, err := gs.checkRateLimit(limitLabel(limit), &rateLimit, tokensBaselines, requestsBaselines, sessionContinuation, now); err != nil {
			return decision, err
		}
	}
	return DecisionAllow, nil
}

// checkRateLimit reports whether one rate limit, held by the named entity, is exhausted once the
// remote baselines are added to its local usage. A counter whose window has closed but has not been
// swept yet is skipped, and the request counter is skipped for a live session's continuation.
func (gs *LocalGovernanceStore) checkRateLimit(entity string, rateLimit *configstoreTables.TableRateLimit, tokensBaselines map[string]int64, requestsBaselines map[string]int64, sessionContinuation bool, now time.Time) (Decision, error) {
	var violations []string
	// Whether a window has closed must be decided by exactly the same
	// predicate the reset path uses, as checkBudget does. Open-coding it
	// here as time.Since(LastReset) >= ParseDuration(...) disagreed with
	// rateLimitResetTarget in two ways: it judged a calendar-aligned
	// 1M/1Q/1Y window as 30/90/365 days, so on the last day of a longer
	// period it skipped enforcement while no reset was due; and a
	// non-positive duration skipped enforcement forever.
	//
	// An expired-but-unswept counter is skipped rather than denied, as
	// before: the reset lands on the next sweep or in the post-request
	// usage bump.
	_, tokenLimitExpired := gs.rateLimitResetDue(rateLimit.TokenResetDuration, rateLimit.IsCalendarAligned, rateLimit.CreatedAt, rateLimit.TokenLastReset, now, false)
	_, requestLimitExpired := gs.rateLimitResetDue(rateLimit.RequestResetDuration, rateLimit.IsCalendarAligned, rateLimit.CreatedAt, rateLimit.RequestLastReset, now, false)

	tokensBaseline, exists := tokensBaselines[rateLimit.ID]
	if !exists {
		tokensBaseline = 0
	}
	requestsBaseline, exists := requestsBaselines[rateLimit.ID]
	if !exists {
		requestsBaseline = 0
	}

	// Token limits - check if total usage (local + remote baseline) exceeds limit
	// Skip this check if token limit has expired
	if !tokenLimitExpired && rateLimit.TokenMaxLimit != nil && rateLimit.TokenCurrentUsage+tokensBaseline >= *rateLimit.TokenMaxLimit {
		violations = append(violations, fmt.Sprintf("token limit exceeded (%d/%d, %s)",
			rateLimit.TokenCurrentUsage+tokensBaseline, *rateLimit.TokenMaxLimit, rateLimitResetCadence(rateLimit.TokenResetDuration)))
	}

	// Request limits - check if total usage (local + remote baseline) exceeds limit
	// Skip this check if request limit has expired
	if !sessionContinuation && !requestLimitExpired && rateLimit.RequestMaxLimit != nil && rateLimit.RequestCurrentUsage+requestsBaseline >= *rateLimit.RequestMaxLimit {
		violations = append(violations, fmt.Sprintf("request limit exceeded (%d/%d, %s)",
			rateLimit.RequestCurrentUsage+requestsBaseline, *rateLimit.RequestMaxLimit, rateLimitResetCadence(rateLimit.RequestResetDuration)))
	}

	if len(violations) > 0 {
		// Determine specific violation type
		decision := DecisionRateLimited // Default to general rate limited decision
		if len(violations) == 1 {
			if strings.Contains(violations[0], "token") {
				decision = DecisionTokenLimited // More specific violation type
			} else if strings.Contains(violations[0], "request") {
				decision = DecisionRequestLimited // More specific violation type
			}
		}
		return decision, fmt.Errorf("rate limit violated for %s: %s", entity, violations)
	}
	return DecisionAllow, nil
}

// ChargeBudgets adds a cost to every budget it is handed.
func (gs *LocalGovernanceStore) ChargeBudgets(ctx context.Context, limits []schemas.Limit, cost float64) error {
	for _, limit := range limits {
		if err := gs.BumpBudgetUsage(ctx, limit.ID, cost); err != nil {
			return err
		}
	}
	return nil
}

// ChargeRateLimits is ChargeBudgets for rate limits.
func (gs *LocalGovernanceStore) ChargeRateLimits(ctx context.Context, limits []schemas.Limit, tokensUsed int64, shouldUpdateTokens, shouldUpdateRequests bool) error {
	for _, limit := range limits {
		if err := gs.BumpRateLimitUsage(ctx, limit.ID, tokensUsed, shouldUpdateTokens, shouldUpdateRequests); err != nil {
			return err
		}
	}
	return nil
}
