package governance

import (
	"context"
	"errors"
	"fmt"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/usageticket"
)

var _ schemas.RelayPlugin = (*GovernancePlugin)(nil)
var _ jobaccounting.RelayUsageReporter = (*GovernancePlugin)(nil)

// PreRelayHook governs a relay call the way a tool execution is
// governed: the same evaluation (identity, then every budget and rate limit the caller's owners
// carry), with no provider or model gate, since an endpoint has neither. Model routers, provider
// configs and model budgets therefore never apply. What evaluation cannot answer is the endpoint
// itself, which the access decides: a key holding no grant for it is refused before any upstream
// effect. A request carrying no access is unrestricted, as it is for MCP tools.
func (p *GovernancePlugin) PreRelayHook(ctx *schemas.BifrostContext, req *schemas.BifrostRelayRequest) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, error) {
	if req == nil {
		return req, nil, nil
	}
	if headerErr := p.validateRequiredHeaders(ctx); headerErr != nil {
		return req, &schemas.RelayPluginShortCircuit{Error: headerErr}, nil
	}
	if _, bifrostErr := p.Evaluate(ctx, &EvaluationRequest{RequestType: schemas.RelayRequest}); bifrostErr != nil {
		return req, &schemas.RelayPluginShortCircuit{Error: bifrostErr}, nil
	}
	access := ctx.Grant().Access()
	if access == nil {
		return req, nil, nil
	}
	allowed, lookupErr := relayCallAllowed(ctx, access, req, p.relayJobStartRoute)
	if lookupErr != nil {
		// A failed store read is no refusal: the caller retries instead of being told it lacks access.
		return req, &schemas.RelayPluginShortCircuit{Error: &schemas.BifrostError{
			IsBifrostError: true,
			StatusCode:     bifrost.Ptr(503),
			Error:          &schemas.ErrorField{Message: fmt.Sprintf("Relay '%s': could not check access for this status check: %v", req.RelayName, lookupErr)},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.RelayRequest},
		}}, nil
	}
	if !allowed {
		ctx.SetValue(governanceRejectedContextKey, true)
		denied := deniedRelayRoute(access, req)
		return req, &schemas.RelayPluginShortCircuit{Error: &schemas.BifrostError{
			IsBifrostError: true,
			Type:           bifrost.Ptr(string(DecisionRelayBlocked)),
			StatusCode:     bifrost.Ptr(403),
			Error: &schemas.ErrorField{
				Message: denialReason(relayDenialMessage(req, denied), access.DeniedPermitsForRelay(req.RelayName, denied)),
			},
			// Classified as the access denial it is (error headers, spans and metrics read it), as
			// the other governance refusals carry their decision.
			ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypePolicyAccessDenied, RequestType: schemas.RelayRequest},
		}}, nil
	}
	return req, nil, nil
}

// PostRelayHook counts and charges a relayed call against the limits settled when the call was
// evaluated, which are the owners' overall limits only. Every reply counts one request against
// the request rate limits, as every MCP tool execution does, whether or not the route is billable:
// a limit on calls bounds calls. Only a counted call (a billable route answered 2xx) carries a
// cost, which lands on the budgets. A stream the caller abandoned still reports what was
// forwarded, so it is charged too, and it counts: the upstream answered, and hanging up early
// must not be a way around a request limit. A call that never got a reply is neither counted nor
// charged.
func (p *GovernancePlugin) PostRelayHook(ctx *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostRelayResponse, *schemas.BifrostError, error) {
	if _, rejected := ctx.Value(governanceRejectedContextKey).(bool); rejected {
		return resp, bifrostErr, nil
	}
	if resp == nil {
		return resp, bifrostErr, nil
	}
	cost := 0.0
	if resp.Usage != nil {
		cost = resp.Usage.Cost
	}
	var budgets, rateLimits, windowed []schemas.Limit
	if limits := ctx.Grant().Limits(); limits != nil {
		budgets, rateLimits, windowed = limits.Budgets(), limits.RateLimits(), limits.Limits()
	}
	if bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipVirtualKeyUsageTracking) {
		budgets = grant.LimitsFrom(budgets, untrackedOwnerKinds...)
		rateLimits = grant.LimitsFrom(rateLimits, untrackedOwnerKinds...)
		windowed = grant.LimitsFrom(windowed, untrackedOwnerKinds...)
	}
	// Recorded for the logging plugin, which writes them on the Relay Logs row and on the job
	// row a job route starts, so a settlement charges the same limits the start call did.
	budgetIDs, rateLimitIDs := limitIDsOf(budgets), limitIDsOf(rateLimits)
	if len(budgetIDs) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, budgetIDs)
	}
	if len(rateLimitIDs) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRateLimitIDs, rateLimitIDs)
	}
	limitRefs := recordLimitRefs(ctx, windowed)
	requestStartedAt, _ := ctx.Value(schemas.BifrostContextKeyRequestStartTime).(time.Time)
	ticket := p.tickets.Enter(usageticket.ClaimOf(ctx), budgetIDs, rateLimitIDs, limitRefs)
	usageticket.Attach(ctx, ticket)
	usageUpdate := &UsageUpdate{
		RequestStartedAt: requestStartedAt,
		Success:          true, // a reply was received; the error, if any, is how the stream ended
		Cost:             cost,
		RequestID:        bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID),
		BillingNonce:     bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyBillingNonce),
		IsFinalChunk:     true,
		HasUsageData:     cost > 0,
		Budgets:          budgets,
		RateLimits:       rateLimits,
		Limits:           windowed,
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer ticket.Charged()
		p.tracker.UpdateUsage(p.ctx, usageUpdate)
	}()
	return resp, bifrostErr, nil
}

// ReportRelayUsage charges a settled relay job's cost to the budgets its start
// call was charged against. It counts no request: the start call already did. Retries within one
// process are deduped on the report's request id; across processes the sweeper's
// governance_reported_at mark is what prevents a second charge, so a crash between the bump and
// that mark can charge a settlement twice.
func (p *GovernancePlugin) ReportRelayUsage(ctx context.Context, report jobaccounting.RelayUsageReport) error {
	if report.Cost <= 0 {
		return nil
	}
	var errs []error
	for _, budgetID := range report.BudgetIDs {
		claim := settlementClaim{requestID: report.RequestID, target: "budget", ref: schemas.LimitRef{ID: budgetID}}
		if !p.tracker.tryClaimBatchBilling(claim) {
			continue
		}
		if err := p.store.BumpBudgetUsage(ctx, budgetID, report.Cost); err != nil {
			p.tracker.releaseBatchBilling(claim)
			errs = append(errs, err)
		}
	}
	p.settleLimits(ctx, report.RequestID, report.LimitRefs, CounterUsage{Cost: report.Cost})
	return errors.Join(errs...)
}

// relayJobStartRouteLookup names the route that started a relay job, "" when its row predates
// recording it.
type relayJobStartRouteLookup func(ctx context.Context, relayName, routeKey, jobID string) (string, error)

// relayJobStartRoute reads the route that started a relay job from the config store, the way the
// provider-job ownership checks read their job rows (see providerjobs.go). With no config store it
// names none, so the routes sharing the job's template stand in.
func (p *GovernancePlugin) relayJobStartRoute(ctx context.Context, relayName, routeKey, jobID string) (string, error) {
	if p.configStore == nil {
		return "", nil
	}
	return jobaccounting.RelayJobStartRoute(ctx, p.configStore, relayName, routeKey, jobID)
}

// relayCallAllowed reports whether access allows this relay call: its matched route along with
// every route a variant of its path would match, or for a status check on a job Bifrost started,
// the route that started the job. That route is read only when the matched route does not already
// allow the call, and a failed read is returned.
func relayCallAllowed(ctx context.Context, access schemas.Access, req *schemas.BifrostRelayRequest, startRoute relayJobStartRouteLookup) (bool, error) {
	allowed := access.IsRelayAllowed(req.RelayName, req.RouteID)
	for _, routeID := range req.ShadowRouteIDs {
		allowed = allowed && access.IsRelayAllowed(req.RelayName, routeID)
	}
	if allowed {
		return true, nil
	}
	if req.StatusJob == nil {
		return false, nil
	}
	for _, template := range req.StatusJob.Templates {
		routeIDs := template.FallbackRouteIDs
		startID, err := startRoute(ctx, req.RelayName, template.RouteKey, req.StatusJob.JobID)
		if err != nil {
			return false, err
		}
		if startID != "" {
			routeIDs = []string{startID}
		}
		for _, routeID := range routeIDs {
			if access.IsRelayAllowed(req.RelayName, routeID) {
				return true, nil
			}
		}
	}
	return false, nil
}

// deniedRelayRoute returns the route a refusal is about: the matched route when it is not granted,
// else the first shadow route that is not, so the reason names the permits that refused it.
func deniedRelayRoute(access schemas.Access, req *schemas.BifrostRelayRequest) string {
	if access.IsRelayAllowed(req.RelayName, req.RouteID) {
		for _, routeID := range req.ShadowRouteIDs {
			if !access.IsRelayAllowed(req.RelayName, routeID) {
				return routeID
			}
		}
	}
	return req.RouteID
}

// relayDenialMessage names what was refused: the route when one matched, else the relay. A refusal
// caused by a shadow route says the path also reaches a route the caller is not granted.
func relayDenialMessage(req *schemas.BifrostRelayRequest, deniedRoute string) string {
	if req.RoutePath == "" {
		return fmt.Sprintf("Relay '%s' is not allowed", req.RelayName)
	}
	if deniedRoute != req.RouteID {
		return fmt.Sprintf("Relay '%s' is not allowed for %s %s: the path also matches a route this caller is not granted", req.RelayName, req.Method, req.RoutePath)
	}
	return fmt.Sprintf("Relay '%s' is not allowed for route %s %s", req.RelayName, req.Method, req.RoutePath)
}
