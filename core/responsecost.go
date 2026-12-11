package bifrost

import (
	"github.com/maximhq/bifrost/core/schemas"
)

// Send back cost: when enabled, the final response or error of a request
// carries Bifrost's own computed cost in ExtraFields.Cost.
//
// The cost is priced once, after every PostLLMHook has run, because post-hooks
// stamp billable metadata (semantic cache, routing, guardrails) that the price
// includes. It is written only on a copy: plugins may still read the object
// they were given from their own goroutines. Plugins keep pricing on their own
// for logs, budgets and metrics; this does not change what they record.

// responseCostEnabled reports whether this request's result should carry its
// cost: the per-request override when present, else the global setting.
func (bifrost *Bifrost) responseCostEnabled(ctx *schemas.BifrostContext) bool {
	if override, ok := ctx.Value(schemas.BifrostContextKeySendBackCost).(bool); ok {
		return override
	}
	return bifrost.sendBackCost.Load()
}

// withResponseCost returns resp with its cost attached, or resp unchanged when
// the setting is off, the cost is already set, or nothing is billable. The cost
// includes the provider-injected tool calls the response's turns ran, which
// were priced when they executed.
func (bifrost *Bifrost) withResponseCost(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) *schemas.BifrostResponse {
	if resp == nil || !bifrost.responseCostEnabled(ctx) {
		return resp
	}
	extraFields := resp.GetExtraFields()
	if extraFields.Cost != nil {
		return resp
	}
	cost := ctx.CalculateCostBreakdown(withRequestRoutingMetadata(ctx, resp)).Add(extraFields.InjectedToolCost)
	if cost == nil || cost.TotalCost <= 0 {
		return resp
	}
	return resp.WithCost(cost)
}

// withRequestRoutingMetadata returns the response to price, so the routing classifier,
// which runs once per request, is priced once. Its metadata is stamped only on the
// first attempt's response, so a request served by a retry or a fallback is priced as
// a copy carrying the request's routing metadata. A later turn of an MCP agent loop
// shares the first turn's context and the loop sums its turns, so such a turn is
// priced as a copy without it. resp and the response returned to the caller are
// never changed.
func withRequestRoutingMetadata(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) *schemas.BifrostResponse {
	stamped := resp.GetExtraFields().RoutingMetadata != nil
	if agentContinuationRoute(ctx) != nil {
		if !stamped {
			return resp
		}
		priced := resp.WithCost(nil) // a copy of the variant holding ExtraFields
		priced.GetExtraFields().RoutingMetadata = nil
		return priced
	}
	if stamped {
		return resp
	}
	metadata, ok := schemas.RoutingMetadataFromContext(ctx)
	if !ok {
		return resp
	}
	priced := resp.WithCost(nil) // a copy of the variant holding ExtraFields
	priced.GetExtraFields().RoutingMetadata = metadata
	return priced
}

// WithErrorCost returns err with its send-back cost attached, for an error that
// reaches the caller in place of one core priced, such as the error an HTTP stream
// plugin raises to stop a stream. It prices like core's own errors: on a copy, and
// err comes back unchanged when the setting is off, it already has a cost, nothing
// is billable, or bifrost is nil.
func (bifrost *Bifrost) WithErrorCost(ctx *schemas.BifrostContext, err *schemas.BifrostError) *schemas.BifrostError {
	if bifrost == nil {
		return err
	}
	return bifrost.withErrorCost(ctx, err)
}

// withErrorCost returns err with its cost attached, or err unchanged when the
// setting is off, the cost is already set, nothing is billable, or err only
// tells the stream to drop a chunk (a plugin's skip), which no client receives.
// Like withResponseCost, the cost includes the provider-injected tool calls run
// before the failure.
func (bifrost *Bifrost) withErrorCost(ctx *schemas.BifrostContext, err *schemas.BifrostError) *schemas.BifrostError {
	if err == nil || !bifrost.responseCostEnabled(ctx) || err.ExtraFields.Cost != nil {
		return err
	}
	if err.StreamControl != nil && err.StreamControl.SkipStream != nil && *err.StreamControl.SkipStream {
		return err
	}
	cost := ctx.CalculateErrorCostBreakdown(err).Add(err.ExtraFields.InjectedToolCost)
	if cost == nil || cost.TotalCost <= 0 {
		return err
	}
	return err.WithCost(cost)
}
