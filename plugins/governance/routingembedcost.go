package governance

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
)

// AttributeRoutingEmbeddingCost bills one warmup/boot embedding made by
// semantic complexity routing to the admin-owned provider-level and global
// model-level limits: the same ledger the usage tracker bills request
// traffic to. No VK/team/customer budget is ever touched: there is no tenant
// to bill, only the platform-level limits on the embedding provider/model.
// Called by the routing plugin only when count_toward_budgets is enabled;
// hot-path classification embeds are attributed through the triggering
// request's routing metadata stamp instead.
func (p *GovernancePlugin) AttributeRoutingEmbeddingCost(provider schemas.ModelProvider, model string, inputTokens int) {
	if p.modelCatalog == nil || p.store == nil {
		return
	}
	providerStr := string(provider)
	tokens := inputTokens
	cost := p.modelCatalog.CalculateRoutingCallCost(schemas.BifrostRoutingCall{
		ProviderUsed: &providerStr,
		ModelUsed:    &model,
		InputTokens:  &tokens,
	}, nil)
	if cost <= 0 {
		return
	}
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// Warmup has no permit to bill, so only the deployment's own limits apply. It is billed its cost
	// alone, so token and request caps count nothing.
	limits := p.store.GlobalModelLimits(ctx, provider, model)
	// No log row records this charge, so release the log part at once. The ticket still passes the freeze
	// gate, so the charge never lands inside a batch the usage sync is committing.
	ticket := p.tickets.Enter(nil, limitRefsOf(limits))
	ticket.Logged()
	defer ticket.Charged()
	p.store.ChargeLimits(ctx, limits, CounterUsage{Cost: cost})
}
