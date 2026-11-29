package governance

import (
	"context"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// LiveUsageReader reads what memory counts for a budget or rate limit: the store's own count, and
// the baselines, usage counted for the same window outside the store, added to it. Every
// GovernanceStore is one.
type LiveUsageReader interface {
	LoadBudget(ctx context.Context, budgetID string) *configstoreTables.TableBudget
	LoadRateLimit(ctx context.Context, rateLimitID string) *configstoreTables.TableRateLimit
	GetBudgetBaselines(ctx context.Context) map[string]float64
	GetRateLimitBaselines(ctx context.Context) (tokens map[string]int64, requests map[string]int64)
}

// OverlayLiveUsage gives the budgets and rate limits a response shows, rows read from the database,
// the figures enforcement reads for them: a budget's usage plus its baseline, its last reset and
// reset epoch, with its override cycles re-derived from the result, and a rate limit's token and
// request usage plus their baselines, last resets and reset epochs. Every response that shows a
// limit's usage goes through it, so each shows the same figure. The database trails memory by a
// dump cycle, which is why a row's own usage is not that figure.
//
// Each of budgets is the budget slice of one owner or tier, changed in place; nil rate limits are
// skipped. A limit reader does not hold keeps the row's figures, and a nil reader changes nothing.
// It writes nothing.
func OverlayLiveUsage(ctx context.Context, reader LiveUsageReader, budgets [][]configstoreTables.TableBudget, rateLimits ...*configstoreTables.TableRateLimit) {
	if reader == nil {
		return
	}
	// Baselines are read once, on the first limit memory holds.
	var budgetBaselines map[string]float64
	budgetBaselinesRead := false
	for _, group := range budgets {
		for i := range group {
			budget := &group[i]
			if live := reader.LoadBudget(ctx, budget.ID); live != nil {
				if !budgetBaselinesRead {
					budgetBaselines = reader.GetBudgetBaselines(ctx)
					budgetBaselinesRead = true
				}
				budget.CurrentUsage = live.CurrentUsage + budgetBaselines[budget.ID]
				budget.LastReset = live.LastReset
				budget.UsageResetEpoch = live.UsageResetEpoch
			}
			budget.RefreshOverrideCyclesRemaining()
		}
	}
	var tokenBaselines, requestBaselines map[string]int64
	rateLimitBaselinesRead := false
	for _, rateLimit := range rateLimits {
		if rateLimit == nil {
			continue
		}
		live := reader.LoadRateLimit(ctx, rateLimit.ID)
		if live == nil {
			continue
		}
		if !rateLimitBaselinesRead {
			tokenBaselines, requestBaselines = reader.GetRateLimitBaselines(ctx)
			rateLimitBaselinesRead = true
		}
		rateLimit.TokenCurrentUsage = live.TokenCurrentUsage + tokenBaselines[rateLimit.ID]
		rateLimit.RequestCurrentUsage = live.RequestCurrentUsage + requestBaselines[rateLimit.ID]
		rateLimit.TokenLastReset = live.TokenLastReset
		rateLimit.RequestLastReset = live.RequestLastReset
		rateLimit.TokenUsageResetEpoch = live.TokenUsageResetEpoch
		rateLimit.RequestUsageResetEpoch = live.RequestUsageResetEpoch
	}
}
