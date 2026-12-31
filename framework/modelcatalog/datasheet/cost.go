package datasheet

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// CalculateCost calculates the cost of a Bifrost response.
// It handles all request types, cache, guardrail, and routing billing, and tiered pricing.
// If scopes is nil, an empty LookupScopes is used; global and provider-scoped
// overrides may still apply since the provider is derived from the response.
func (s *Store) CalculateCost(result *schemas.BifrostResponse, scopes *LookupScopes) float64 {
	breakdown := s.CalculateCostBreakdown(result, scopes)
	if breakdown == nil {
		return 0
	}
	return breakdown.TotalCost
}

// CalculateCostBreakdown mirrors CalculateCost but returns the full per-category
// cost breakdown (input / output / cache) instead of only the total. Returns nil
// when there is no cost to record. CalculateCost is a thin wrapper over this that
// returns breakdown.TotalCost, so both paths compute cost identically.
func (s *Store) CalculateCostBreakdown(result *schemas.BifrostResponse, scopes *LookupScopes) *schemas.BifrostCost {
	if result == nil {
		return nil
	}

	var lookupScopes LookupScopes
	if scopes != nil {
		lookupScopes = *scopes
	}

	extraFields := result.GetExtraFields()

	// Handle semantic cache billing
	var requestCost *schemas.BifrostCost
	if extraFields != nil && extraFields.CacheDebug != nil {
		requestCost = s.calculateCostWithCache(result, extraFields.CacheDebug, lookupScopes)
	} else {
		requestCost = s.calculateBaseCost(result, lookupScopes)
	}
	if extraFields == nil {
		return requestCost
	}

	// The main request and each internal sidecar are independently billable, so
	// price every debug stamp rather than returning on the first one present:
	// cache, guardrail, and routing metadata can coexist on one response.
	guardrailCost := s.CalculateGuardrailCost(extraFields.GuardrailDebug, &lookupScopes)

	// Each routing-classification call is billed independently: a request that
	// classifies via semantic and then falls back to the llm classifier makes
	// two billable calls, and each carries its own count_toward_budgets flag.
	// A call's cost only folds in here when that flag is set; telemetry prices
	// every call unconditionally via RoutingCallCost directly, without this gate.
	var routingCost float64
	if extraFields.RoutingMetadata != nil {
		for _, call := range extraFields.RoutingMetadata.Calls {
			if call.CountTowardBudgets {
				routingCost += s.RoutingCallCost(call, &lookupScopes)
			}
		}
	}

	sidecarCost := guardrailCost + routingCost
	if sidecarCost == 0 {
		return requestCost
	}
	// Copy rather than mutate: requestCost may alias the provider-supplied
	// usage.Cost. The judge and classification calls are separate internal costs
	// with no input/output token category, so they land on the additional side
	// (and the total).
	merged := &schemas.BifrostCost{}
	if requestCost != nil {
		*merged = *requestCost
		if requestCost.AdditionalCostDetails != nil {
			d := *requestCost.AdditionalCostDetails
			merged.AdditionalCostDetails = &d
		}
	}
	if merged.AdditionalCostDetails == nil {
		merged.AdditionalCostDetails = &schemas.AdditionalCostDetails{}
	}
	merged.AdditionalCost += sidecarCost
	merged.AdditionalCostDetails.GuardrailCost += guardrailCost
	merged.AdditionalCostDetails.RoutingCost += routingCost
	merged.TotalCost += sidecarCost
	return merged
}

// RoutingCallCost calculates the cost of one routing-classification call — a
// semantic embed, LLM completion, or decision-model call. Exported so
// telemetry can price each call independently and unconditionally, while
// CalculateCost folds a call's cost into the request's cost only when that
// call's CountTowardBudgets is set. If scopes is nil, an empty LookupScopes is
// used.
func (s *Store) RoutingCallCost(call schemas.BifrostRoutingCall, scopes *LookupScopes) float64 {
	if call.ProviderUsed == nil || call.ModelUsed == nil || call.InputTokens == nil {
		return 0
	}
	// Malformed usage must never create a negative sidecar cost that subtracts
	// from the request's budget attribution.
	if *call.InputTokens < 0 {
		return 0
	}
	if call.OutputTokens != nil && *call.OutputTokens < 0 {
		return 0
	}
	var lookupScopes LookupScopes
	if scopes != nil {
		lookupScopes = *scopes
	}
	// The classification call may use a different configured provider key, so
	// do not let the parent request's key-specific override price this call.
	lookupScopes.SelectedKeyID = ""
	// The classifier may use a different provider from the main request, so
	// provider-scoped overrides must be resolved against ProviderUsed.
	lookupScopes.Provider = *call.ProviderUsed
	// Older metadata infers chat versus embedding from token shape. New calls
	// set RequestType explicitly when the provider uses another pricing mode.
	requestType := call.RequestType
	if requestType == "" {
		requestType = schemas.EmbeddingRequest
		if call.OutputTokens != nil {
			requestType = schemas.ChatCompletionRequest
		}
	}
	// Internal classification calls have no alias-resolution context, so
	// RoutingInfo.Model is the model identifier used for pricing.
	pricing := s.resolvePricing(schemas.RoutingInfo{
		Provider: schemas.ModelProvider(*call.ProviderUsed),
		Model:    *call.ModelUsed,
	}, requestType, lookupScopes)
	if pricing == nil {
		return 0
	}
	usage := &schemas.BifrostLLMUsage{PromptTokens: *call.InputTokens}
	if call.OutputTokens != nil {
		usage.CompletionTokens = *call.OutputTokens
	}
	// The compute helpers return a per-category breakdown; a routing call is an
	// internal sidecar with no category of its own, so only the total is kept.
	var breakdown *schemas.BifrostCost
	switch requestType {
	case schemas.EmbeddingRequest:
		breakdown = computeEmbeddingCost(pricing, usage, serviceTier{})
	case schemas.ChatCompletionRequest:
		breakdown = computeTextCost(pricing, usage, serviceTier{})
	case schemas.DecisionRequest:
		breakdown = computeDecisionCost(pricing, usage, serviceTier{})
	default:
		return 0
	}
	var cost float64
	if breakdown != nil {
		cost = breakdown.TotalCost
	}
	// Each routing classification is a distinct provider request, so its flat
	// fee applies once on top of the usage-based cost.
	if pricing.CostPerRequest != nil {
		cost += *pricing.CostPerRequest
	}
	return cost
}

// CalculateCostForUsage computes the dollar cost from a bare usage object plus
// the attempt's RoutingInfo and request type, for cases where no full
// BifrostResponse exists. The primary use is billing partial usage carried on a
// failed or cancelled request via BifrostError.ExtraFields.BilledUsage: the
// provider consumed tokens, so we must charge for them even though there is no
// success response to read. It takes RoutingInfo so alias resolution
// (ModelName -> ModelID -> Model), override keying, server-side fallbacks, and
// processing region match CalculateCost. Returns 0 when usage is nil. A thin
// wrapper over CalculateCostBreakdownForUsage returning only the total, so both
// paths compute cost identically.
func (s *Store) CalculateCostForUsage(usage *schemas.BifrostLLMUsage, routingInfo schemas.RoutingInfo, requestType schemas.RequestType, scopes *LookupScopes) float64 {
	breakdown := s.CalculateCostBreakdownForUsage(usage, routingInfo, requestType, scopes)
	if breakdown == nil {
		return 0
	}
	return breakdown.TotalCost
}

// CalculateCostBreakdownForUsage mirrors CalculateCostForUsage but returns the
// full per-category breakdown instead of only the total, so callers billing a
// bare usage object (failed/cancelled requests) can denormalize the input /
// output / additional split, not just the scalar total. Returns nil when there
// is no cost to record.
//
// Every consumer of a cancelled stream's BilledUsage (tracing, governance,
// logging, telemetry, the live meter) prices it here, so they agree. The order:
//  1. a usable provider-reported usage.Cost wins, even when usage.Estimation is
//     set (unless the provider is configured with ignore_provider_cost);
//  2. otherwise the tokens are priced at catalog rates. Estimated fields
//     (usage.Estimation, filled by core/streamusage only where the provider
//     reported nothing) are priced exactly like reported ones.
func (s *Store) CalculateCostBreakdownForUsage(usage *schemas.BifrostLLMUsage, routingInfo schemas.RoutingInfo, requestType schemas.RequestType, scopes *LookupScopes) *schemas.BifrostCost {
	if usage == nil {
		return nil
	}

	var lookupScopes LookupScopes
	if scopes != nil {
		lookupScopes = *scopes
	}

	// If the provider already computed cost, trust it (matches calculateBaseCost).
	if s.providerCostUsable(usage.Cost, routingInfo.Provider) {
		return usage.Cost
	}

	// Apply the served tier (fast mode / data residency) carried on the usage so
	// cancelled/failed fast or US-residency streams keep their multiplier.
	input := costInput{usage: usage, audioSeconds: usage.AudioSeconds}
	input.tier = tierFromResponse(nil, usage.Speed, usage.InferenceGeo)
	if input.tier.inferenceGeo == "" {
		input.tier.inferenceGeo = routingInfo.ProcessingRegion.InferenceGeo()
	}

	if routingInfo.ServerSideFallbackModel == nil {
		routingInfo.ServerSideFallbackModel = usage.ServerSideFallbackModel
	}
	requestType = normalizeStreamRequestType(requestType)
	cost := s.computeCostFromInput(input, routingInfo, requestType, lookupScopes)
	// A Responses stream cut after message_delta still owes the advisor passes that delta reported.
	if requestType == schemas.ResponsesRequest && len(usage.Iterations) > 0 {
		cost = cost.Add(s.calculateAdvisorIterationCost(usage.Iterations, routingInfo, input.tier, lookupScopes))
	}
	return cost.Add(s.calculateServerToolCost(usage, routingInfo, lookupScopes))
}

// CalculateGuardrailCost computes judge cost when no parent response is available.
//
// CalculateCost uses this for normal responses. Logging also calls it directly
// for input guardrail blocks, where the main provider call never produced a
// BifrostResponse.
func (s *Store) CalculateGuardrailCost(metadata *schemas.BifrostGuardrailMetadata, scopes *LookupScopes) float64 {
	if metadata == nil || len(metadata.JudgeCalls) == 0 {
		return 0
	}

	var total float64
	for _, call := range metadata.JudgeCalls {
		total += s.computeGuardrailJudgeCost(call, scopes)
	}
	return total
}

// computeGuardrailJudgeCost computes one internal judge chat-completion cost.
func (s *Store) computeGuardrailJudgeCost(call schemas.BifrostGuardrailJudgeCall, scopes *LookupScopes) float64 {
	// External guardrail service calls have no judge model. Their EstimatedCost
	// is display-only, so they price to zero here and stay out of request cost
	// and budgets.
	if call.JudgeProvider == "" || call.JudgeModel == "" {
		return 0
	}

	// Price the judge call using its own provider/model. Keep virtual-key
	// attribution for the caller, but do not reuse the main request's selected
	// provider key: the judge may use a different configured key.
	judgeScopes := LookupScopes{Provider: string(call.JudgeProvider)}
	if scopes != nil {
		judgeScopes.VirtualKeyID = scopes.VirtualKeyID
		// The judge call is part of the same request, so it prices against the
		// same instant. Dropping this would silently fall back to wall-clock
		// time-of-day pricing for judge calls only.
		judgeScopes.BilledAt = scopes.BilledAt
	}

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            call.PromptTokens,
		PromptTokensDetails:     call.PromptTokensDetails,
		CompletionTokens:        call.CompletionTokens,
		CompletionTokensDetails: call.CompletionTokensDetails,
		TotalTokens:             call.TotalTokens,
	}
	requestType := call.JudgeRequestType
	if requestType == "" {
		requestType = schemas.ChatCompletionRequest
	}
	return s.CalculateCostForUsage(
		usage,
		schemas.RoutingInfo{Provider: call.JudgeProvider, Model: call.JudgeModel},
		requestType,
		&judgeScopes,
	)
}

// BatchCostDetails captures the rate inputs used to price a batch result row.
// InputCostPerTokenBatches/OutputCostPerTokenBatches are the rates actually
// applied — the catalog's explicit batch rate when set, otherwise
// defaultBatchPricingRatio of the standard rate. There is no field marking
// which case occurred; callers that need to distinguish an authoritative
// catalog rate from an assumed default must compare against the standard rate
// themselves.
type BatchCostDetails struct {
	Cost                      float64
	Priced                    bool
	ProviderCostUsed          bool
	InputCostPerTokenBatches  *float64
	OutputCostPerTokenBatches *float64
}

// defaultBatchPricingRatio is the fraction of the standard synchronous rate
// used to price a batch request when the catalog has no batch-specific rate
// for the model.
const defaultBatchPricingRatio = 0.5

// resolveBatchRate returns the catalog's explicit batch rate when set, else
// defaultBatchPricingRatio times the standard rate when that's available, else
// nil — meaning there is truly nothing to price this with.
func resolveBatchRate(standard, batch *float64) *float64 {
	if batch != nil {
		return cloneFloat64Pointer(batch)
	}
	if standard != nil {
		defaulted := *standard * defaultBatchPricingRatio
		return &defaulted
	}
	return nil
}

// CalculateBatchCostDetailsForUsage computes batch result cost and returns the
// explicit batch rates used so aggregate logs can explain historical pricing.
// When the catalog has no batch-specific rate, it defaults to
// defaultBatchPricingRatio of the standard rate rather than refusing to price —
// only a model with no pricing at all (neither batch nor standard) is unpriced.
func (s *Store) CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *LookupScopes) BatchCostDetails {
	if usage == nil {
		return BatchCostDetails{}
	}
	// Only honor a provider-supplied cost when it is actually populated. A
	// non-nil but zero cost (e.g. a partial cost object on the wire) must fall
	// through to the catalog rates rather than price the row at zero — matching
	// CalculateCostForUsage and calculateBaseCost.
	if s.providerCostUsable(usage.Cost, provider) {
		return BatchCostDetails{
			Cost:             usage.Cost.TotalCost,
			Priced:           true,
			ProviderCostUsed: true,
		}
	}

	var lookupScopes LookupScopes
	if scopes != nil {
		lookupScopes = *scopes
	}
	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: provider, Model: model}, normalizeStreamRequestType(requestType), lookupScopes)
	if pricing == nil {
		return BatchCostDetails{}
	}
	// An image row reached through the chat/responses fallback has no batch image-token rate: price from a
	// custom override alone, as before that fallback existed, or leave the row unpriced
	if pricing.Mode == normalizeRequestType(schemas.ImageGenerationRequest) {
		if lookupScopes.Provider == "" {
			lookupScopes.Provider = string(provider)
		}
		overridden, applied := s.applyPricingOverrides(model, normalizeStreamRequestType(requestType), configstoreTables.TableModelPricing{}, lookupScopes)
		if !applied {
			return BatchCostDetails{}
		}
		pricing = &overridden
	}

	switch normalizeStreamRequestType(requestType) {
	case schemas.BatchResultsRequest, schemas.ChatCompletionRequest, schemas.TextCompletionRequest, schemas.ResponsesRequest, schemas.EmbeddingRequest:
		inputRate := resolveBatchRate(pricing.InputCostPerToken, pricing.InputCostPerTokenBatches)
		outputRate := resolveBatchRate(pricing.OutputCostPerToken, pricing.OutputCostPerTokenBatches)
		if usage.PromptTokens > 0 && inputRate == nil {
			return BatchCostDetails{}
		}
		if usage.CompletionTokens > 0 && outputRate == nil {
			return BatchCostDetails{}
		}
		// Speed or InferenceGeo are carried on BifrostLLMUsage for exactly this —
		// the bare-usage batch path never sees a full response to read a served
		// tier off, mirroring CalculateCostForUsage.
		tier := tierFromResponse(nil, usage.Speed, usage.InferenceGeo)
		breakdown := computeBatchTextCost(pricing, usage, tier)
		cost := 0.0
		if breakdown != nil {
			cost = breakdown.TotalCost
		}
		// Flat per-request surcharge, mirroring computeCostFromInput: each row in
		// a batch is its own distinct request, so a per-request fee applies once
		// per row exactly as it would have applied once per synchronous call.
		if pricing.CostPerRequest != nil {
			cost += *pricing.CostPerRequest
		}
		return BatchCostDetails{
			Cost:                      cost,
			Priced:                    true,
			InputCostPerTokenBatches:  inputRate,
			OutputCostPerTokenBatches: outputRate,
		}
	default:
		return BatchCostDetails{}
	}
}

// cloneFloat64Pointer returns an independent copy of value.
func cloneFloat64Pointer(value *float64) *float64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// calculateCostWithCache handles cost calculation when semantic cache metadata is present.
func (s *Store) calculateCostWithCache(result *schemas.BifrostResponse, cacheMetadata *schemas.BifrostCacheMetadata, scopes LookupScopes) *schemas.BifrostCost {
	if cacheMetadata.CacheHit {
		// Direct cache hit — no LLM call, no cost
		if cacheMetadata.HitType != nil && *cacheMetadata.HitType == "direct" {
			return nil
		}
		// Semantic cache hit — only the embedding lookup cost. It's an internal
		// sidecar cost (a separate embedding call), so it lands on the additional
		// side, alongside guardrail/MCP, not folded into the request's input.
		if cacheMetadata.ProviderUsed != nil && cacheMetadata.ModelUsed != nil && cacheMetadata.InputTokens != nil {
			c := s.computeCacheEmbeddingCost(cacheMetadata, scopes)
			if c == 0 {
				return nil
			}
			return &schemas.BifrostCost{
				AdditionalCost:        c,
				AdditionalCostDetails: &schemas.AdditionalCostDetails{SemanticCacheCost: c},
				TotalCost:             c,
			}
		}
		return nil
	}

	// Cache miss — full LLM cost + embedding lookup cost (a sidecar additional cost)
	base := s.calculateBaseCost(result, scopes)
	embeddingCost := s.computeCacheEmbeddingCost(cacheMetadata, scopes)
	if embeddingCost == 0 {
		return base
	}
	// Copy rather than mutate: base may alias the provider-supplied usage.Cost.
	merged := &schemas.BifrostCost{}
	if base != nil {
		*merged = *base
		if base.AdditionalCostDetails != nil {
			d := *base.AdditionalCostDetails
			merged.AdditionalCostDetails = &d
		}
	}
	if merged.AdditionalCostDetails == nil {
		merged.AdditionalCostDetails = &schemas.AdditionalCostDetails{}
	}
	merged.AdditionalCost += embeddingCost
	merged.AdditionalCostDetails.SemanticCacheCost += embeddingCost
	merged.TotalCost += embeddingCost
	return merged
}

// computeCacheEmbeddingCost calculates the embedding cost for a semantic cache lookup.
func (s *Store) computeCacheEmbeddingCost(cacheMetadata *schemas.BifrostCacheMetadata, scopes LookupScopes) float64 {
	if cacheMetadata == nil || cacheMetadata.ProviderUsed == nil || cacheMetadata.ModelUsed == nil || cacheMetadata.InputTokens == nil {
		return 0
	}
	if scopes.Provider == "" {
		scopes.Provider = *cacheMetadata.ProviderUsed
	}
	// Cache metadata pricing has only a single model identifier (whatever the
	// cache recorded). Maps to RoutingInfo.Model — no alias resolution
	// context exists for the cache-replayed request.
	pricing := s.resolvePricing(schemas.RoutingInfo{
		Provider: schemas.ModelProvider(*cacheMetadata.ProviderUsed),
		Model:    *cacheMetadata.ModelUsed,
	}, schemas.EmbeddingRequest, scopes)
	if pricing == nil {
		return 0
	}
	cost := float64(*cacheMetadata.InputTokens) * tieredInputRate(pricing, *cacheMetadata.InputTokens, serviceTier{})
	// The lookup is a separate embedding call, so the embedding model's flat
	// per-request fee applies once, mirroring the synchronous/batch paths.
	if pricing.CostPerRequest != nil {
		cost += *pricing.CostPerRequest
	}
	return cost
}

// CalculateCacheEmbeddingCost computes the semantic-cache embedding lookup cost.
func (s *Store) CalculateCacheEmbeddingCost(cacheMetadata *schemas.BifrostCacheMetadata, scopes *LookupScopes) float64 {
	var lookupScopes LookupScopes
	if scopes != nil {
		lookupScopes = *scopes
	}
	return s.computeCacheEmbeddingCost(cacheMetadata, lookupScopes)
}

// computeContainerCreationCost returns the cost for creating a container from an already-resolved pricing entry.
func computeContainerCreationCost(pricing *configstoreTables.TableModelPricing) *schemas.BifrostCost {
	if pricing == nil || pricing.CodeInterpreterCostPerSession == nil {
		return nil
	}
	// Container creation is a flat per-session cost, not a token cost, so it folds
	// onto the input side as a flat request cost.
	return totalOnlyCost(*pricing.CodeInterpreterCostPerSession)
}

// readsStoredRun reports whether a request only read or cancelled a stored run that job accounting settles.
func readsStoredRun(requestType schemas.RequestType, result *schemas.BifrostResponse) bool {
	switch requestType {
	case schemas.ResponsesRetrieveRequest, schemas.ResponsesCancelRequest:
		return result.ResponsesResponse != nil && result.ResponsesResponse.ProviderJob != nil
	case schemas.ResponsesRetrieveStreamRequest:
		stream := result.ResponsesStreamResponse
		return stream != nil && stream.Response != nil && stream.Response.ProviderJob != nil
	}
	return false
}

// responsesReadReportsCost reports whether a Responses retrieve, streamed retrieve or cancel
// carries a cost its provider reported on the usage.
func responsesReadReportsCost(result *schemas.BifrostResponse) bool {
	response := result.ResponsesResponse
	if response == nil && result.ResponsesStreamResponse != nil {
		response = result.ResponsesStreamResponse.Response
	}
	return response != nil && response.Usage != nil && response.Usage.Cost != nil
}

// calculateBaseCost extracts usage from the response and routes to the appropriate compute function.
func (s *Store) calculateBaseCost(result *schemas.BifrostResponse, scopes LookupScopes) *schemas.BifrostCost {
	extraFields := result.GetExtraFields()
	if extraFields == nil {
		return nil
	}

	// Read routing info populated by core.bifrost at request time.
	//
	// Backward-compat fallback: when the caller (e.g. LoggerPlugin's
	// RecalculateCosts replaying logs written before RoutingInfo existed,
	// or third-party plugins still on the legacy ExtraFields shape) leaves
	// RoutingInfo empty, synthesise one from the deprecated triplet so
	// pricing keeps working. Triggered only when RoutingInfo is fully
	// unset — partial population is trusted as-is.
	routingInfo := extraFields.RoutingInfo
	if routingInfo.Provider == "" && routingInfo.Model == "" && routingInfo.ResolvedKeyAlias == nil {
		routingInfo.Provider = extraFields.Provider
		routingInfo.Model = extraFields.OriginalModelRequested
		if r := extraFields.ResolvedModelUsed; r != "" && r != extraFields.OriginalModelRequested {
			routingInfo.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: r}
		}
	}
	requestType := extraFields.RequestType
	if extraFields.PricingRequestType != "" {
		requestType = extraFields.PricingRequestType
	}

	// A retrieve is a status read, not a generation. Providers that report the job's cost on the
	// polled response (e.g. Runware, which echoes it on every getResponse once the task has
	// succeeded) would otherwise be billed again on every poll, inflating logs, traces and
	// governance budgets.
	if requestType == schemas.VideoRetrieveRequest {
		return nil
	}
	// The same holds for a stored run: a Gemini Interaction's every read and cancel repeats the run's full
	// usage. The run is billed once, by job accounting, under the create. A response no run covers is priced
	// as before.
	if readsStoredRun(requestType, result) {
		return nil
	}
	// A stored Responses response repeats its usage on every read once it has finished,
	// including what its server tools used, and a tool is priced at its own model, so it would
	// price here even though the read names no model. The work was charged when it ran: from
	// the create, or for a background response from its settlement, which prices it as a create.
	// A read that carries a cost its provider reported keeps it, as above.
	switch requestType {
	case schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest, schemas.ResponsesCancelRequest:
		if !responsesReadReportsCost(result) {
			return nil
		}
	}

	// Extract usage data from the response (passthrough and native paths unified)
	input := extractCostInput(result)
	input.tier.voiceLive = extraFields.PricingSurface == schemas.PricingSurfaceVoiceLive
	// A region the provider reported on the response wins; otherwise the region the
	// attempt's provider configuration sends to (an OpenAI data residency endpoint).
	if input.tier.inferenceGeo == "" {
		input.tier.inferenceGeo = routingInfo.ProcessingRegion.InferenceGeo()
	}

	// A video is billed once, at settlement — the job may still be queued, may
	// produce different dimensions than were asked for, and may fail outright. This
	// gate sits *ahead* of the provider-cost short-circuit below rather than in the
	// modality switch, because a provider-reported cost on a job that has not
	// finished is a quote, not a bill, and would otherwise be returned here before
	// any status was consulted.
	//
	// An absent status means the provider does not report one, so there is nothing
	// to gate on and pricing proceeds as before.
	if input.videoStatus != "" && input.videoStatus != schemas.VideoStatusCompleted {
		return nil
	}

	// If provider already computed cost, use it unless the provider is configured to ignore it
	if input.usage != nil && s.providerCostUsable(input.usage.Cost, routingInfo.Provider) {
		return input.usage.Cost
	}
	// Image responses carry usage on imageUsage, never on input.usage.
	if input.imageUsage != nil && s.providerCostUsable(input.imageUsage.Cost, routingInfo.Provider) {
		return input.imageUsage.Cost
	}

	// If no usage data at all, nothing to price.
	//
	// Rerank is exempt: it bills per query rather than per unit of reported usage, so a call
	// that reports nothing still owes one query. Vertex returns no usage on rerank at all, and
	// treating that as free would silently under-report every one of its calls.
	if requestType != schemas.RerankRequest &&
		input.usage == nil && input.audioSeconds == nil && input.audioTokenDetails == nil && input.imageUsage == nil && input.videoSeconds == nil && input.audioTextInputChars == 0 && input.ocrProcessedPages == nil && input.containerIdentifierString == "" {
		return nil
	}

	if result.PassthroughResponse != nil {
		// A passthrough that named no model (an Interactions poll) is priced at the model or agent the
		// upstream reports running.
		if routingInfo.Model == "" && result.PassthroughResponse.ServedModel != "" {
			routingInfo.Model = result.PassthroughResponse.ServedModel
		}
		// Infer request type from usage fields + path; passthrough bypasses stream normalization.
		requestType = inferPassthroughRequestType(routingInfo.Provider, extraFields.PassthroughPath, result.PassthroughResponse.PassthroughUsage)
	} else {
		// Normalize stream request types to their base type for pricing lookup
		requestType = normalizeStreamRequestType(requestType)
	}

	// Azure Model Router bills a flat per-input-token surcharge on top of the
	// real cost of whatever underlying model Azure actually routed to. The
	// response's own model field carries that real model, distinct from the
	// "model-router" deployment name on RoutingInfo.Model.
	if result.PassthroughResponse == nil && routingInfo.Provider == schemas.Azure && routesToAzureModelRouter(routingInfo) &&
		(requestType == schemas.TextCompletionRequest || requestType == schemas.ChatCompletionRequest || requestType == schemas.ResponsesRequest) {
		sessionRouting := routingInfo
		if servedModel := result.ServedModel(); servedModel != "" {
			sessionRouting.Model = servedModel
			sessionRouting.ResolvedKeyAlias = nil
		}
		return s.calculateAzureModelRouterCost(result, input, routingInfo, requestType, scopes).Add(s.calculateServerToolCost(input.usage, sessionRouting, scopes))
	}

	cost := s.computeCostFromInput(input, routingInfo, requestType, scopes)
	if requestType == schemas.ResponsesRequest {
		if iterations := usageIterations(result); len(iterations) > 0 {
			cost = cost.Add(s.calculateAdvisorIterationCost(iterations, routingInfo, input.tier, scopes))
		}
	}
	return cost.Add(s.calculateServerToolCost(input.usage, routingInfo, scopes))
}

// calculateServerToolCost prices server tool usage billed outside the request model's own tokens.
func (s *Store) calculateServerToolCost(usage *schemas.BifrostLLMUsage, routingInfo schemas.RoutingInfo, scopes LookupScopes) *schemas.BifrostCost {
	if usage == nil || usage.ToolUsage == nil {
		return nil
	}
	return s.calculateContainerSessionCost(usage, routingInfo, scopes).Add(s.calculateImageGenToolCost(usage.ToolUsage, routingInfo, scopes))
}

// defaultImageGenToolModel is the model OpenAI's image generation tool uses when the request names none.
const defaultImageGenToolModel = "gpt-image-2"

// calculateImageGenToolCost prices tool_usage.image_gen at the image model's rates. OpenAI only: Azure
// picks the model with a deployment header. Batch results are out of scope, so standard rates always apply.
func (s *Store) calculateImageGenToolCost(toolUsage *schemas.ToolUsage, routingInfo schemas.RoutingInfo, scopes LookupScopes) *schemas.BifrostCost {
	if routingInfo.Provider != schemas.OpenAI || !toolUsage.ImageGen.HasTokens() {
		return nil
	}
	model := toolUsage.ImageGenModel
	if model == "" {
		model = defaultImageGenToolModel
	}
	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: routingInfo.Provider, Model: model}, schemas.ImageGenerationRequest, scopes)
	if pricing == nil {
		if s.logger != nil {
			s.logger.Debug("no pricing for image generation tool model %q on %s", model, routingInfo.Provider)
		}
		return nil
	}
	return computeImageGenToolCost(pricing, toolUsage.ImageGen)
}

// computeImageGenToolCost prices uncached tokens through computeImageCost and cached input at its own rates.
// Cached counts without a modality split cannot be attributed, so they bill at the full input rate.
func computeImageGenToolCost(pricing *configstoreTables.TableModelPricing, u *schemas.ImageGenToolUsage) *schemas.BifrostCost {
	imageUsage := &schemas.ImageUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
	cachedCost := 0.0
	if d := u.InputTokensDetails; d != nil && d.ImageTokens+d.TextTokens > 0 {
		imageTokens, textTokens := d.ImageTokens, d.TextTokens
		if c := u.CachedTokensDetails; c != nil {
			cachedImage, cachedText := min(c.CachedImageTokens, imageTokens), min(c.CachedTextTokens, textTokens)
			imageTokens -= cachedImage
			textTokens -= cachedText
			cachedCost = float64(cachedImage)*cachedImageTokenRate(pricing) + float64(cachedText)*cachedTextTokenRate(pricing)
		}
		imageUsage.InputTokensDetails = &schemas.ImageTokenDetails{ImageTokens: imageTokens, TextTokens: textTokens}
	}
	if d := u.OutputTokensDetails; d != nil && d.ImageTokens+d.TextTokens > 0 {
		imageUsage.OutputTokensDetails = &schemas.ImageTokenDetails{ImageTokens: d.ImageTokens, TextTokens: d.TextTokens}
	}
	cost := computeImageCost(pricing, imageUsage, "", "", serviceTier{}).Add(newInputOutputCost(cachedCost, 0))
	if cost == nil {
		return nil
	}
	// Report the tool's whole charge as image cost so the details still sum to each side.
	if cost.InputCost > 0 {
		cost.InputCostDetails = &schemas.InputCostDetails{ImageCost: cost.InputCost}
	}
	if cost.OutputCost > 0 {
		cost.OutputCostDetails = &schemas.OutputCostDetails{ImageCost: cost.OutputCost}
	}
	return cost
}

func cachedImageTokenRate(pricing *configstoreTables.TableModelPricing) float64 {
	if pricing.CacheReadInputImageTokenCost != nil {
		return *pricing.CacheReadInputImageTokenCost
	}
	return tieredImageInputRate(pricing, 0, serviceTier{})
}

func cachedTextTokenRate(pricing *configstoreTables.TableModelPricing) float64 {
	if pricing.CacheReadInputTokenCost != nil {
		return *pricing.CacheReadInputTokenCost
	}
	return tieredInputRate(pricing, 0, serviceTier{})
}

// calculateContainerSessionCost prices the containers a request started through a server tool. The
// fee is flat, so service tier, data residency and batch discounts do not scale it.
func (s *Store) calculateContainerSessionCost(usage *schemas.BifrostLLMUsage, routingInfo schemas.RoutingInfo, scopes LookupScopes) *schemas.BifrostCost {
	if usage == nil || usage.ToolUsage == nil || len(usage.ToolUsage.ContainerSessions) == 0 {
		return nil
	}
	provider := routingInfo.Provider
	// Claude on Azure runs Anthropic's containers and bills at Anthropic's rates, not azure/container.
	if provider == schemas.Azure && routesToClaude(routingInfo) {
		provider = schemas.Anthropic
	}
	var total *schemas.BifrostCost
	for tier, sessions := range usage.ToolUsage.ContainerSessions {
		pricing := s.resolvePricing(schemas.RoutingInfo{Provider: provider, Model: schemas.ContainerPricingModel(tier)}, schemas.ContainerCreateRequest, scopes)
		if pricing == nil || pricing.CodeInterpreterCostPerSession == nil {
			pricing = s.resolvePricing(schemas.RoutingInfo{Provider: provider, Model: schemas.ContainerPricingModel(schemas.ContainerTierDefault)}, schemas.ContainerCreateRequest, scopes)
		}
		if pricing == nil || pricing.CodeInterpreterCostPerSession == nil {
			continue
		}
		total = total.Add(totalOnlyCost(float64(sessions) * *pricing.CodeInterpreterCostPerSession))
	}
	return total
}

// resolvedModelIdentity follows resolvePricing's order: alias canonical name, alias wire model, then the requested model.
func resolvedModelIdentity(routingInfo schemas.RoutingInfo) string {
	if rka := routingInfo.ResolvedKeyAlias; rka != nil {
		if rka.ModelName != nil && *rka.ModelName != "" {
			return *rka.ModelName
		}
		if rka.ModelID != "" {
			return rka.ModelID
		}
	}
	return routingInfo.Model
}

func routesToAzureModelRouter(routingInfo schemas.RoutingInfo) bool {
	return schemas.IsAzureModelRouter(resolvedModelIdentity(routingInfo))
}

func routesToClaude(routingInfo schemas.RoutingInfo) bool {
	return schemas.IsAnthropicModel(resolvedModelIdentity(routingInfo))
}

// advisorIterationType marks the usage.iterations[] entry of an Anthropic advisor pass: a sub-inference
// on the advisor tool's model, billed at that model's rates and reported only in the iterations list.
// The top-level usage mirrors the executor passes alone, so these are added to it, never folded twice.
const advisorIterationType = "advisor_message"

// usageIterations returns the per-pass usage breakdown a response carries, or nil.
func usageIterations(result *schemas.BifrostResponse) []schemas.ResponsesResponseUsage {
	switch {
	case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
		return result.ResponsesResponse.Usage.Iterations
	case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
		return result.ResponsesStreamResponse.Response.Usage.Iterations
	case result.PassthroughResponse != nil && result.PassthroughResponse.PassthroughUsage != nil:
		return result.PassthroughResponse.PassthroughUsage.Iterations
	}
	return nil
}

// calculateAdvisorIterationCost prices each advisor pass at the model that ran it, with the request's
// fast mode, data residency and time-of-day scaling. The executor's service tier is not applied:
// Priority Tier is a per-model commitment that does not extend to the advisor, and an iteration
// reports no tier of its own. An advisor model with no pricing is priced at the request's own model
// rather than as free: an estimate that may understate an expensive advisor, but never drops the
// pass from the bill. The flat per-request surcharge is not charged again per pass.
func (s *Store) calculateAdvisorIterationCost(iterations []schemas.ResponsesResponseUsage, routingInfo schemas.RoutingInfo, tier serviceTier, scopes LookupScopes) *schemas.BifrostCost {
	tier = serviceTier{isFast: tier.isFast, inferenceGeo: tier.inferenceGeo}
	var total *schemas.BifrostCost
	for i := range iterations {
		it := &iterations[i]
		if it.Type == nil || *it.Type != advisorIterationType {
			continue
		}
		var pricing *configstoreTables.TableModelPricing
		var advisorModel string
		if it.Model != nil {
			advisorModel = *it.Model
		}
		if advisorModel != "" {
			pricing = s.resolvePricing(schemas.RoutingInfo{Provider: routingInfo.Provider, Model: advisorModel}, schemas.ResponsesRequest, scopes)
		}
		if pricing == nil {
			if s.logger != nil {
				s.logger.Debug("no pricing for advisor model %q on %s, pricing its pass at %s", advisorModel, routingInfo.Provider, routingInfo.Model)
			}
			pricing = s.resolvePricing(routingInfo, schemas.ResponsesRequest, scopes)
		}
		if pricing == nil {
			continue
		}
		usage := responsesUsageToBifrostUsage(it)
		usage.Cost = nil // a pass is priced from its tokens, never from a provider-reported total
		cost := computeTextCost(pricing, usage, tier)
		if m, ok := offPeakMultiplier(pricing, scopes.BilledAt); ok {
			scaleUsageCost(cost, m)
		}
		total = total.Add(cost)
	}
	return total
}

// calculateAzureModelRouterCost bills the Model Router deployment's own
// pricing row (the flat per-input-token surcharge) plus the real cost of the
// model it actually routed to, looked up fresh under the served model name so
// regular per-token/tiered pricing applies to it exactly as if it had been
// called directly.
func (s *Store) calculateAzureModelRouterCost(result *schemas.BifrostResponse, input costInput, routingInfo schemas.RoutingInfo, requestType schemas.RequestType, scopes LookupScopes) *schemas.BifrostCost {
	pricingRequestType := requestType
	if pricingRequestType == schemas.TextCompletionRequest {
		pricingRequestType = schemas.ChatCompletionRequest
	}

	cost := s.computeCostFromInput(input, routingInfo, pricingRequestType, scopes)

	if servedModel := result.ServedModel(); servedModel != "" && servedModel != routingInfo.Model && !schemas.IsAzureModelRouter(servedModel) {
		underlyingRoutingInfo := schemas.RoutingInfo{
			Provider: routingInfo.Provider,
			Model:    servedModel,
		}
		cost = cost.Add(s.computeCostFromInput(input, underlyingRoutingInfo, pricingRequestType, scopes))
	}

	return cost
}

// computeCostFromInput resolves pricing for the given routing info + request
// type and routes the extracted usage to the appropriate per-modality compute
// function. Shared by calculateBaseCost (response-driven) and
// CalculateCostForUsage (bare-usage-driven, for failed/cancelled requests).
func (s *Store) computeCostFromInput(input costInput, routingInfo schemas.RoutingInfo, requestType schemas.RequestType, scopes LookupScopes) *schemas.BifrostCost {
	// When a pricing model override is set (e.g. container creates always look
	// up "container"), it replaces the lookup hierarchy entirely. Build a
	// synthetic RoutingInfo that reuses Provider but pins the model fields to
	// the container identifier — the lookup tries it as ModelName, the
	// override key is the container identifier so per-container overrides
	// stay addressable.
	if input.containerIdentifierString != "" {
		routingInfo = schemas.RoutingInfo{
			Provider: routingInfo.Provider,
			Model:    input.containerIdentifierString,
		}
	}

	pricing := s.resolvePricing(routingInfo, requestType, scopes)
	if pricing == nil {
		return nil
	}

	// Route to the appropriate compute function. Each returns a per-category
	// breakdown: token-based modalities populate input / output (and cache, for
	// text); non-token modalities (OCR per-page, container per-session) fold the
	// flat charge onto the input side as InputCostDetails.RequestCost.
	var cost *schemas.BifrostCost
	switch requestType {
	case schemas.ChatCompletionRequest, schemas.TextCompletionRequest, schemas.ResponsesRequest, schemas.RealtimeRequest, schemas.CompactionRequest:
		cost = computeTextCost(pricing, input.usage, input.tier)
		cost = cost.Add(computeAvatarCost(pricing, input.avatar))
	case schemas.BatchResultsRequest:
		cost = computeBatchTextCost(pricing, input.usage, input.tier)
	case schemas.EmbeddingRequest:
		cost = computeEmbeddingCost(pricing, input.usage, input.tier)
	case schemas.RerankRequest:
		cost = computeRerankCost(pricing, input.usage, input.tier)
	case schemas.DecisionRequest:
		cost = computeDecisionCost(pricing, input.usage, input.tier)
	case schemas.SpeechRequest:
		cost = computeSpeechCost(pricing, input.usage, input.audioSeconds, input.audioTextInputChars, input.tier)
	case schemas.TranscriptionRequest:
		cost = computeTranscriptionCost(pricing, input.usage, input.audioSeconds, input.audioTokenDetails, input.tier)
	case schemas.ImageGenerationRequest, schemas.ImageEditRequest, schemas.ImageVariationRequest:
		cost = computeImageCost(pricing, input.imageUsage, input.imageSize, input.imageQuality, input.tier)
	case schemas.VideoGenerationRequest, schemas.VideoRemixRequest, schemas.VideoEditRequest:
		cost = computeVideoCost(pricing, input.usage, input.videoSeconds, input.videoSize, input.videoCount, input.tier)
	case schemas.OCRRequest:
		cost = computeOCRCost(pricing, input.ocrProcessedPages, input.ocrIsAnnotated)
	case schemas.ContainerCreateRequest:
		cost = computeContainerCreationCost(pricing)
	case schemas.LiveRequest:
		cost = computeLiveCost(pricing, input.audioSeconds)
	default:
		return nil
	}

	// Time-of-day pricing: providers that discount outside declared peak windows
	// (e.g. DeepSeek's 50% off-peak rate) scale every usage-based charge by a
	// flat multiplier. Applied here rather than inside each compute*Cost so one
	// branch covers every modality. It lands after computeTextCost's
	// inference_geo multiplier, so the two compose multiplicatively.
	if m, ok := offPeakMultiplier(pricing, scopes.BilledAt); ok {
		scaleUsageCost(cost, m)
	}

	// Flat per-request surcharge, billed once on top of usage-based cost whenever
	// the resolved pricing row carries one. It maps to no token category, so it
	// folds into the input side (InputCostDetails.RequestCost) and the total.
	// Deliberately added after the off-peak scaling: a flat per-request fee is
	// not a usage charge and is not discounted. A live billing window is not a request, nor is avatar time.
	if pricing.CostPerRequest != nil && requestType != schemas.LiveRequest && input.avatar == nil {
		if cost == nil {
			cost = &schemas.BifrostCost{}
		}
		if cost.InputCostDetails == nil {
			cost.InputCostDetails = &schemas.InputCostDetails{}
		}
		cost.InputCost += *pricing.CostPerRequest
		cost.InputCostDetails.RequestCost += *pricing.CostPerRequest
		cost.TotalCost += *pricing.CostPerRequest
	}
	return cost
}

// ---------------------------------------------------------------------------
// Usage extraction
// ---------------------------------------------------------------------------

func extractCostInput(result *schemas.BifrostResponse) costInput {
	var input costInput

	switch {
	case result.PassthroughResponse != nil && result.PassthroughResponse.PassthroughUsage != nil:
		return passthroughUsageToCostInput(result.PassthroughResponse.PassthroughUsage)

	case result.TextCompletionResponse != nil && result.TextCompletionResponse.Usage != nil:
		input.usage = result.TextCompletionResponse.Usage

	case result.ChatResponse != nil && result.ChatResponse.Usage != nil:
		input.usage = result.ChatResponse.Usage
		input.tier = tierFromResponse(result.ChatResponse.ServiceTier, result.ChatResponse.Speed, result.ChatResponse.InferenceGeo)

	case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
		input.usage = responsesUsageToBifrostUsage(result.ResponsesResponse.Usage)
		input.audioSeconds = input.usage.AudioSeconds
		input.avatar = result.ResponsesResponse.Usage.Avatar
		input.tier = tierFromResponse(result.ResponsesResponse.ServiceTier, result.ResponsesResponse.Speed, result.ResponsesResponse.InferenceGeo)
		if details := result.ResponsesResponse.Usage.InputTokensDetails; details != nil {
			input.audioTokenDetails = &schemas.TranscriptionUsageInputTokenDetails{
				AudioTokens: details.AudioTokens,
				TextTokens:  details.TextTokens,
			}
		}

	case result.CompactionResponse != nil && result.CompactionResponse.Usage != nil:
		input.usage = responsesUsageToBifrostUsage(result.CompactionResponse.Usage)

	case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
		response := result.ResponsesStreamResponse.Response
		input.usage = responsesUsageToBifrostUsage(response.Usage)
		input.audioSeconds = input.usage.AudioSeconds
		input.tier = tierFromResponse(response.ServiceTier, response.Speed, response.InferenceGeo)
		if details := response.Usage.InputTokensDetails; details != nil {
			input.audioTokenDetails = &schemas.TranscriptionUsageInputTokenDetails{
				AudioTokens: details.AudioTokens,
				TextTokens:  details.TextTokens,
			}
		}

	case result.EmbeddingResponse != nil && result.EmbeddingResponse.Usage != nil:
		input.usage = result.EmbeddingResponse.Usage

	// Not gated on Usage like its neighbours: rerank bills per query, so a response that
	// carries no usage at all (Vertex reports none) still owes one query's cost.
	case result.RerankResponse != nil:
		input.usage = result.RerankResponse.Usage

	case result.DecisionResponse != nil && result.DecisionResponse.Usage != nil:
		input.usage = result.DecisionResponse.Usage

	case result.SpeechResponse != nil && result.SpeechResponse.Usage != nil:
		input.usage = speechUsageToBifrostUsage(result.SpeechResponse.Usage)
		input.audioTextInputChars = result.SpeechResponse.Usage.InputChars

	case result.SpeechStreamResponse != nil && result.SpeechStreamResponse.Usage != nil:
		input.usage = speechUsageToBifrostUsage(result.SpeechStreamResponse.Usage)
		input.audioTextInputChars = result.SpeechStreamResponse.Usage.InputChars

	case result.TranscriptionResponse != nil && result.TranscriptionResponse.Usage != nil:
		input.usage, input.audioSeconds, input.audioTokenDetails = extractTranscriptionUsage(result.TranscriptionResponse.Usage)

	case result.TranscriptionStreamResponse != nil && result.TranscriptionStreamResponse.Usage != nil:
		input.usage, input.audioSeconds, input.audioTokenDetails = extractTranscriptionUsage(result.TranscriptionStreamResponse.Usage)

	case result.ImageGenerationResponse != nil:
		// Defensive copy: populateOutputImageCount writes into imageUsage,
		// and we must not mutate the caller's BifrostResponse during what is
		// otherwise a pure read path.
		if result.ImageGenerationResponse.Usage != nil {
			input.imageUsage = result.ImageGenerationResponse.Usage.DeepCopy()
		} else {
			// No usage data but response exists — default to empty so per-image pricing can apply
			input.imageUsage = &schemas.ImageUsage{}
		}
		populateOutputImageCount(input.imageUsage, len(result.ImageGenerationResponse.Data))
		if result.ImageGenerationResponse.ImageGenerationResponseParameters != nil {
			input.imageSize = result.ImageGenerationResponse.ImageGenerationResponseParameters.Size
			input.imageQuality = result.ImageGenerationResponse.ImageGenerationResponseParameters.Quality
		}

	case result.ImageGenerationStreamResponse != nil:
		// Defensive copy mirrors the non-stream path so CalculateCost never
		// aliases the caller's response — keeps the read-only invariant
		// uniform and prevents accidental mutation if image-count derivation
		// is later added on this branch.
		if result.ImageGenerationStreamResponse.Usage != nil {
			input.imageUsage = result.ImageGenerationStreamResponse.Usage.DeepCopy()
		} else {
			input.imageUsage = &schemas.ImageUsage{}
		}
		input.imageSize = result.ImageGenerationStreamResponse.Size
		input.imageQuality = result.ImageGenerationStreamResponse.Quality

	case result.VideoGenerationResponse != nil:
		video := result.VideoGenerationResponse
		input.videoStatus = video.Status
		if video.Usage != nil && (video.Usage.Cost != nil || video.Usage.OutputTokens > 0) {
			// Provider-reported cost (e.g. Runware's per-task cost). Routed through input.usage.Cost so
			// the provider-cost short-circuit in computeCost uses it verbatim; covers task types (3D,
			// etc.) that have no datasheet rate. Metered output tokens (Seedance) ride along as
			// CompletionTokens for the per-video-token rate.
			input.usage = &schemas.BifrostLLMUsage{Cost: video.Usage.Cost, CompletionTokens: video.Usage.OutputTokens}
		}
		// Dimensions are kept even when a provider cost is present, so catalog pricing still
		// works when that provider's reported cost is ignored.
		if video.Seconds != nil {
			if seconds, err := strconv.Atoi(*video.Seconds); err == nil {
				input.videoSeconds = &seconds
			}
		}
		// Size and clip count drive the output rate and its multiplier. Neither can
		// bypass the no-usage guard below on its own: without seconds there is still
		// nothing to price.
		input.videoSize = video.Size
		input.videoCount = videoClipCount(video.Videos)

	case result.OCRResponse != nil:
		pages := len(result.OCRResponse.Pages)
		if result.OCRResponse.UsageInfo != nil && result.OCRResponse.UsageInfo.PagesProcessed > 0 {
			pages = result.OCRResponse.UsageInfo.PagesProcessed
		}
		input.ocrProcessedPages = &pages
		isAnnotated := result.OCRResponse.DocumentAnnotation != nil && *result.OCRResponse.DocumentAnnotation != ""
		input.ocrIsAnnotated = &isAnnotated

	case result.ContainerCreateResponse != nil:
		if memLimit := result.ContainerCreateResponse.MemoryLimit; memLimit != "" {
			input.containerIdentifierString = "container-" + memLimit
		} else {
			input.containerIdentifierString = "container"
		}
	}

	return input
}

// responsesUsageToBifrostUsage normalizes Responses API usage for shared pricing.
func responsesUsageToBifrostUsage(u *schemas.ResponsesResponseUsage) *schemas.BifrostLLMUsage {
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.TotalTokens,
		AudioSeconds:     u.AudioSeconds,
		Cost:             u.Cost,
	}
	// Map token details for cache and search query pricing
	if u.InputTokensDetails != nil {
		usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
			TextTokens:              u.InputTokensDetails.TextTokens,
			AudioTokens:             u.InputTokensDetails.AudioTokens,
			ImageTokens:             u.InputTokensDetails.ImageTokens,
			CachedReadTokens:        u.InputTokensDetails.CachedReadTokens,
			CachedWriteTokens:       u.InputTokensDetails.CachedWriteTokens,
			CachedWriteTokenDetails: u.InputTokensDetails.CachedWriteTokenDetails,

			StandardSpeechAudioTokens: u.InputTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   u.InputTokensDetails.CustomSpeechAudioTokens,
		}
	}
	if u.OutputTokensDetails != nil {
		usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{
			ReasoningTokens: u.OutputTokensDetails.ReasoningTokens,
			AudioTokens:     u.OutputTokensDetails.AudioTokens,
			ImageTokens:     u.OutputTokensDetails.ImageTokens,

			StandardSpeechAudioTokens: u.OutputTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   u.OutputTokensDetails.CustomSpeechAudioTokens,
		}
		if u.OutputTokensDetails.NumSearchQueries != nil {
			usage.CompletionTokensDetails.NumSearchQueries = u.OutputTokensDetails.NumSearchQueries
		}
	}
	usage.ToolUsage = u.ToolUsage
	return usage
}

// speechUsageToBifrostUsage normalizes speech token usage for shared pricing.
func speechUsageToBifrostUsage(u *schemas.SpeechUsage) *schemas.BifrostLLMUsage {
	return &schemas.BifrostLLMUsage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.TotalTokens,
	}
}

// extractTranscriptionUsage normalizes transcription tokens and duration for pricing.
func extractTranscriptionUsage(u *schemas.TranscriptionUsage) (*schemas.BifrostLLMUsage, *float64, *schemas.TranscriptionUsageInputTokenDetails) {
	usage := &schemas.BifrostLLMUsage{Cost: u.Cost}
	if u.InputTokens != nil {
		usage.PromptTokens = *u.InputTokens
	}
	if u.OutputTokens != nil {
		usage.CompletionTokens = *u.OutputTokens
	}
	if u.TotalTokens != nil {
		usage.TotalTokens = *u.TotalTokens
	} else {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	var audioTokenDetails *schemas.TranscriptionUsageInputTokenDetails
	if u.InputTokenDetails != nil {
		audioTokenDetails = &schemas.TranscriptionUsageInputTokenDetails{
			AudioTokens: u.InputTokenDetails.AudioTokens,
			TextTokens:  u.InputTokenDetails.TextTokens,
		}
	}

	var audioSeconds *float64
	if u.Seconds != nil {
		seconds := float64(*u.Seconds)
		audioSeconds = &seconds
	}

	return usage, audioSeconds, audioTokenDetails
}

// ---------------------------------------------------------------------------
// Per-request-type cost computation
// ---------------------------------------------------------------------------

// computeTextCost handles chat, text completion, and responses requests.
// It returns a per-category cost breakdown; TotalCost equals the sum of every
// component so callers that only need the total can read that field. Returns
// nil when usage is nil.
func computeTextCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) *schemas.BifrostCost {
	if usage == nil {
		return nil
	}

	promptTokens := usage.PromptTokens
	completionTokens := usage.CompletionTokens

	// Extract cached token counts
	cachedReadTokens := 0
	cachedWriteTokens := 0
	if usage.PromptTokensDetails != nil {
		cachedReadTokens = usage.PromptTokensDetails.CachedReadTokens
		cachedWriteTokens = usage.PromptTokensDetails.CachedWriteTokens
	}

	// Long-context pricing tiers are selected by input context size. Once
	// selected, the tier's input/cache/output rates apply to their respective
	// billed token categories for the request.
	tierTokens := promptTokens
	inputRate := tieredInputRate(pricing, tierTokens, tier)
	outputRate := tieredOutputRate(pricing, tierTokens, tier)
	cacheReadInputRate := tieredCacheReadInputTokenRate(pricing, tierTokens, tier)
	cacheCreationInputRate := tieredCacheCreationInputTokenRate(pricing, tierTokens, tier)
	cacheCreationInputAbove1hrInputRate := tieredCacheCreationInputAbove1hrTokenRate(pricing, tierTokens, tier)
	cacheCreationInputAbove12hrInputRate := tieredCacheCreationInputAbove12hrTokenRate(pricing, tierTokens, tier)

	// Clamp cached token counts to avoid negative billing on malformed provider payloads
	if cachedReadTokens > promptTokens {
		cachedReadTokens = promptTokens
	}
	if cachedWriteTokens > promptTokens-cachedReadTokens {
		cachedWriteTokens = promptTokens - cachedReadTokens
	}
	cachedWriteTokensAbove1hr, cachedWriteTokensAbove12hr := longTTLCacheWriteTokens(usage.PromptTokensDetails, cachedWriteTokens)

	// Input cost components, tracked separately so the breakdown reports each
	// category; together they sum to the input token cost.
	nonCachedPrompt := promptTokens - cachedReadTokens - cachedWriteTokens
	textInputCost := float64(nonCachedPrompt) * inputRate

	cacheReadCost := 0.0
	if cachedReadTokens > 0 {
		cacheReadCost = float64(cachedReadTokens) * cacheReadInputRate
	}

	cacheWriteCost := 0.0
	if cachedWriteTokens > 0 {
		cacheWriteCost += float64(cachedWriteTokensAbove1hr) * cacheCreationInputAbove1hrInputRate
		cacheWriteCost += float64(cachedWriteTokensAbove12hr) * cacheCreationInputAbove12hrInputRate
		cacheWriteCost += float64(cachedWriteTokens-cachedWriteTokensAbove1hr-cachedWriteTokensAbove12hr) * cacheCreationInputRate
	}

	textOutputCost := float64(completionTokens) * outputRate

	// Audio token cost: when token details include audio tokens, price them at
	// the dedicated audio rate and drop them from the text token cost above.
	// Realtime and audio-enabled chat models report audio tokens in details.
	// AudioCost carries the full audio-token charge; TextCost keeps only
	// non-audio tokens. The side totals are unchanged: what leaves TextCost at
	// the text rate re-enters AudioCost at the audio rate.
	inputAudioCost := 0.0
	outputAudioCost := 0.0
	inputAudioTokens := 0
	outputAudioTokens := 0
	if usage.PromptTokensDetails != nil {
		inputAudioTokens = usage.PromptTokensDetails.AudioTokens
	}
	if usage.CompletionTokensDetails != nil {
		outputAudioTokens = usage.CompletionTokensDetails.AudioTokens
	}
	if inputAudioTokens < 0 {
		inputAudioTokens = 0
	} else if inputAudioTokens > promptTokens {
		inputAudioTokens = promptTokens
	}
	if outputAudioTokens < 0 {
		outputAudioTokens = 0
	} else if outputAudioTokens > completionTokens {
		outputAudioTokens = completionTokens
	}
	// An Azure Voice Live turn prices its audio at the model's Voice Live rates, and only there is
	// the audio Azure Speech handled priced at the standard and custom speech rates.
	inputAudioRate, outputAudioRate := pricing.InputCostPerAudioToken, pricing.OutputCostPerAudioToken
	var inputStandardRate, outputStandardRate, inputCustomRate, outputCustomRate *float64
	if tier.voiceLive {
		if pricing.InputCostPerAudioTokenVoiceLive != nil {
			inputAudioRate = pricing.InputCostPerAudioTokenVoiceLive
		}
		if pricing.OutputCostPerAudioTokenVoiceLive != nil {
			outputAudioRate = pricing.OutputCostPerAudioTokenVoiceLive
		}
		inputStandardRate, outputStandardRate = pricing.InputCostPerStandardSpeechAudioTokenVoiceLive, pricing.OutputCostPerStandardSpeechAudioTokenVoiceLive
		inputCustomRate, outputCustomRate = pricing.InputCostPerCustomSpeechAudioTokenVoiceLive, pricing.OutputCostPerCustomSpeechAudioTokenVoiceLive
	}
	if inputAudioTokens > 0 {
		if inputAudioTokens > nonCachedPrompt {
			inputAudioTokens = nonCachedPrompt
		}
		details := usage.PromptTokensDetails
		cost, priced := audioTokenCost(inputAudioTokens, details.StandardSpeechAudioTokens, details.CustomSpeechAudioTokens,
			inputAudioRate, inputStandardRate, inputCustomRate)
		inputAudioCost = cost
		textInputCost -= float64(priced) * inputRate
	}
	if outputAudioTokens > 0 {
		details := usage.CompletionTokensDetails
		cost, priced := audioTokenCost(outputAudioTokens, details.StandardSpeechAudioTokens, details.CustomSpeechAudioTokens,
			outputAudioRate, outputStandardRate, outputCustomRate)
		outputAudioCost = cost
		textOutputCost -= float64(priced) * outputRate
	}

	// Image output tokens (an image model called over chat/responses) move off the text rate onto the
	// image-token rate, like audio above. Rows with no image-token rate keep billing them as text.
	outputImageCost := 0.0
	if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ImageTokens != nil && pricing.OutputCostPerImageToken != nil {
		outputImageTokens := min(max(*usage.CompletionTokensDetails.ImageTokens, 0), completionTokens-outputAudioTokens)
		outputImageCost = float64(outputImageTokens) * *pricing.OutputCostPerImageToken
		textOutputCost -= float64(outputImageTokens) * outputRate
	}

	// Search query cost (billed on the output side)
	searchCost := 0.0
	if pricing.WebSearchCostPerRequest != nil && usage.ToolUsage != nil && usage.ToolUsage.WebSearch != nil {
		searchCost = float64(usage.ToolUsage.WebSearch.NumRequests) * *pricing.WebSearchCostPerRequest
	}

	// Data residency (Anthropic inference_geo, or a provider's regional processing
	// endpoint) scales all token/cache costs by a flat multiplier; the per-search
	// fee is not a token category, so it is excluded.
	if multiplier := regionalMultiplier(pricing, tier.inferenceGeo); multiplier != nil {
		m := *multiplier
		textInputCost *= m
		cacheReadCost *= m
		cacheWriteCost *= m
		inputAudioCost *= m
		textOutputCost *= m
		outputAudioCost *= m
		outputImageCost *= m
	}

	inputCost := textInputCost + cacheReadCost + cacheWriteCost + inputAudioCost
	outputCost := textOutputCost + outputAudioCost + outputImageCost + searchCost

	cost := &schemas.BifrostCost{
		InputCost:  inputCost,
		OutputCost: outputCost,
		TotalCost:  inputCost + outputCost,
	}
	if textInputCost != 0 || inputAudioCost != 0 || cacheReadCost != 0 || cacheWriteCost != 0 {
		cost.InputCostDetails = &schemas.InputCostDetails{
			TextCost:        textInputCost,
			AudioCost:       inputAudioCost,
			CachedReadCost:  cacheReadCost,
			CachedWriteCost: cacheWriteCost,
		}
	}
	if textOutputCost != 0 || outputAudioCost != 0 || outputImageCost != 0 || searchCost != 0 {
		cost.OutputCostDetails = &schemas.OutputCostDetails{
			TextCost:          textOutputCost,
			AudioCost:         outputAudioCost,
			ImageCost:         outputImageCost,
			SearchQueriesCost: searchCost,
		}
	}
	return cost
}

// audioTokenCost prices one side's audio tokens. The parts Azure Voice Live handled with Azure Speech
// use the standard or custom speech rate, falling back to audioRate; the rest use audioRate. A part
// with no rate keeps the text rate, so priced counts only the tokens moved off it.
func audioTokenCost(tokens, standardSpeech, customSpeech int, audioRate, standardRate, customRate *float64) (cost float64, priced int) {
	// Every turn outside Voice Live carries no speech parts: all audio is priced at audioRate.
	if standardSpeech <= 0 && customSpeech <= 0 {
		if audioRate == nil {
			return 0, 0
		}
		return float64(tokens) * *audioRate, tokens
	}
	standardSpeech = min(max(standardSpeech, 0), tokens)
	customSpeech = min(max(customSpeech, 0), tokens-standardSpeech)
	if standardRate == nil {
		standardRate = audioRate
	}
	if customRate == nil {
		customRate = audioRate
	}
	parts := [...]struct {
		tokens int
		rate   *float64
	}{
		{standardSpeech, standardRate},
		{customSpeech, customRate},
		{tokens - standardSpeech - customSpeech, audioRate},
	}
	for _, part := range parts {
		if part.tokens > 0 && part.rate != nil {
			cost += float64(part.tokens) * *part.rate
			priced += part.tokens
		}
	}
	return cost, priced
}

// computeBatchTextCost handles token usage returned by batch result retrieval.
// When the catalog has an explicit batch rate, that rate is used. When it does
// not, the rate defaults to defaultBatchPricingRatio of the synchronous rate.
// A model with neither rate is left unpriced.
func computeBatchTextCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) *schemas.BifrostCost {
	if usage == nil {
		return nil
	}
	// Falls back to defaultBatchPricingRatio of the standard rate when the
	// catalog has no batch-specific rate; nil only when neither rate exists.
	resolvedInputRate := resolveBatchRate(pricing.InputCostPerToken, pricing.InputCostPerTokenBatches)
	resolvedOutputRate := resolveBatchRate(pricing.OutputCostPerToken, pricing.OutputCostPerTokenBatches)
	if usage.PromptTokens > 0 && resolvedInputRate == nil {
		return nil
	}
	if usage.CompletionTokens > 0 && resolvedOutputRate == nil {
		return nil
	}

	inputCost := 0.0
	if usage.PromptTokens > 0 {
		promptTokens := usage.PromptTokens
		cachedReadTokens := 0
		cachedWriteTokens := 0
		if usage.PromptTokensDetails != nil {
			cachedReadTokens = usage.PromptTokensDetails.CachedReadTokens
			cachedWriteTokens = usage.PromptTokensDetails.CachedWriteTokens
		}
		cachedReadTokens = min(max(cachedReadTokens, 0), promptTokens)
		cachedWriteTokens = min(max(cachedWriteTokens, 0), promptTokens-cachedReadTokens)
		cachedWriteTokensAbove1hr, cachedWriteTokensAbove12hr := longTTLCacheWriteTokens(usage.PromptTokensDetails, cachedWriteTokens)

		batchInputRate := *resolvedInputRate
		inputRate := batchInputRate
		cacheReadRate := batchInputRate
		cacheWriteRate := batchInputRate
		cacheWriteAbove1hrRate := batchInputRate
		cacheWriteAbove12hrRate := batchInputRate
		// Catalog long-context tiers and cache rates describe synchronous pricing.
		// Batch discounts stack with them, so scale each category by the same
		// batch/input ratio instead of charging every token at the flat batch rate.
		if pricing.InputCostPerToken != nil && *pricing.InputCostPerToken > 0 {
			batchRatio := batchInputRate / *pricing.InputCostPerToken

			switch {
			case promptTokens > TokenTierAbove272K && pricing.InputCostPerTokenAbove272kTokens != nil:
				inputRate = *pricing.InputCostPerTokenAbove272kTokens * batchRatio
			case promptTokens > TokenTierAbove200K && pricing.InputCostPerTokenAbove200kTokens != nil:
				inputRate = *pricing.InputCostPerTokenAbove200kTokens * batchRatio
			case promptTokens > TokenTierAbove128K && pricing.InputCostPerTokenAbove128kTokens != nil:
				inputRate = *pricing.InputCostPerTokenAbove128kTokens * batchRatio
			case promptTokens > TokenTierAbove100K && pricing.InputCostPerTokenAbove100kTokens != nil:
				inputRate = *pricing.InputCostPerTokenAbove100kTokens * batchRatio
			}

			if pricing.CacheReadInputTokenCost != nil {
				cacheReadRate = *pricing.CacheReadInputTokenCost * batchRatio
			}
			if promptTokens > TokenTierAbove272K && pricing.CacheReadInputTokenCostAbove272kTokens != nil {
				cacheReadRate = *pricing.CacheReadInputTokenCostAbove272kTokens * batchRatio
			} else if promptTokens > TokenTierAbove200K && pricing.CacheReadInputTokenCostAbove200kTokens != nil {
				cacheReadRate = *pricing.CacheReadInputTokenCostAbove200kTokens * batchRatio
			} else if promptTokens > TokenTierAbove100K && pricing.CacheReadInputTokenCostAbove100kTokens != nil {
				cacheReadRate = *pricing.CacheReadInputTokenCostAbove100kTokens * batchRatio
			}

			if pricing.CacheCreationInputTokenCost != nil {
				cacheWriteRate = *pricing.CacheCreationInputTokenCost * batchRatio
			}
			if promptTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove272kTokens != nil {
				cacheWriteRate = *pricing.CacheCreationInputTokenCostAbove272kTokens * batchRatio
			} else if promptTokens > TokenTierAbove200K && pricing.CacheCreationInputTokenCostAbove200kTokens != nil {
				cacheWriteRate = *pricing.CacheCreationInputTokenCostAbove200kTokens * batchRatio
			} else if promptTokens > TokenTierAbove100K && pricing.CacheCreationInputTokenCostAbove100kTokens != nil {
				cacheWriteRate = *pricing.CacheCreationInputTokenCostAbove100kTokens * batchRatio
			}

			if promptTokens > TokenTierAbove200K && pricing.CacheCreationInputTokenCostAbove1hrAbove200kTokens != nil {
				cacheWriteAbove1hrRate = *pricing.CacheCreationInputTokenCostAbove1hrAbove200kTokens * batchRatio
			} else if promptTokens > TokenTierAbove100K && pricing.CacheCreationInputTokenCostAbove1hrAbove100kTokens != nil {
				cacheWriteAbove1hrRate = *pricing.CacheCreationInputTokenCostAbove1hrAbove100kTokens * batchRatio
			} else if pricing.CacheCreationInputTokenCostAbove1hr != nil {
				cacheWriteAbove1hrRate = *pricing.CacheCreationInputTokenCostAbove1hr * batchRatio
			} else {
				cacheWriteAbove1hrRate = cacheWriteRate
			}

			if promptTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokens != nil {
				cacheWriteAbove12hrRate = *pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokens * batchRatio
			} else if pricing.CacheCreationInputTokenCostAbove12hr != nil {
				cacheWriteAbove12hrRate = *pricing.CacheCreationInputTokenCostAbove12hr * batchRatio
			} else {
				cacheWriteAbove12hrRate = cacheWriteRate
			}
		}

		nonCachedPrompt := promptTokens - cachedReadTokens - cachedWriteTokens
		inputCost = float64(nonCachedPrompt)*inputRate +
			float64(cachedReadTokens)*cacheReadRate +
			float64(cachedWriteTokens-cachedWriteTokensAbove1hr-cachedWriteTokensAbove12hr)*cacheWriteRate +
			float64(cachedWriteTokensAbove1hr)*cacheWriteAbove1hrRate +
			float64(cachedWriteTokensAbove12hr)*cacheWriteAbove12hrRate
	}

	outputCost := 0.0
	if usage.CompletionTokens > 0 {
		outputRate := *resolvedOutputRate
		// Tier is selected by prompt/context size, mirroring computeTextCost's
		// tieredOutputRate — output pricing tiers key off input context length,
		// not completion length.
		if pricing.OutputCostPerToken != nil && *pricing.OutputCostPerToken > 0 {
			outputBatchRatio := outputRate / *pricing.OutputCostPerToken
			promptTokens := usage.PromptTokens
			switch {
			case promptTokens > TokenTierAbove272K && pricing.OutputCostPerTokenAbove272kTokens != nil:
				outputRate = *pricing.OutputCostPerTokenAbove272kTokens * outputBatchRatio
			case promptTokens > TokenTierAbove200K && pricing.OutputCostPerTokenAbove200kTokens != nil:
				outputRate = *pricing.OutputCostPerTokenAbove200kTokens * outputBatchRatio
			case promptTokens > TokenTierAbove128K && pricing.OutputCostPerTokenAbove128kTokens != nil:
				outputRate = *pricing.OutputCostPerTokenAbove128kTokens * outputBatchRatio
			case promptTokens > TokenTierAbove100K && pricing.OutputCostPerTokenAbove100kTokens != nil:
				outputRate = *pricing.OutputCostPerTokenAbove100kTokens * outputBatchRatio
			}
		}
		outputCost = float64(usage.CompletionTokens) * outputRate
	}

	// Data residency scales all token or cache costs by a flat multiplier,
	// mirroring computeTextCost: batch and data residency are independent axes,
	// so a batch request can still carry it. Scale each side so the input/output
	// split is preserved.
	if multiplier := regionalMultiplier(pricing, tier.inferenceGeo); multiplier != nil {
		inputCost *= *multiplier
		outputCost *= *multiplier
	}
	return newInputOutputCost(inputCost, outputCost)
}

// computeEmbeddingCost handles embedding requests (input-only).
func computeEmbeddingCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	if usage == nil {
		return nil
	}
	c := float64(usage.PromptTokens) * tieredInputRate(pricing, usage.PromptTokens, tier)
	if c == 0 {
		return nil
	}
	return &schemas.BifrostCost{
		InputCost:        c,
		InputCostDetails: &schemas.InputCostDetails{TextCost: c},
		TotalCost:        c,
	}
}

// computeRerankCost handles rerank requests.
//
// Rerank is priced two different ways depending on the model. Cohere, Bedrock and Azure bill per
// query - one query covers up to 100 document chunks, so a larger request bills as several - while
// hosted rerankers such as Voyage and Jina bill per token. Both terms are summed because a given
// pricing row only ever carries one of them.
//
// Per-query pricing needs no usage at all, so a nil usage still bills one query rather than
// returning zero: Vertex reports no usage on rerank, and dropping the charge there would silently
// under-report every one of its calls.
func computeRerankCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	queryCost := 0.0
	if pricing.InputCostPerQuery != nil {
		// Providers that report their own billed unit count win: Cohere's search_units already
		// accounts for long documents being chunked past the 100-per-query boundary.
		queries := 1
		if usage != nil && usage.SearchUnits != nil && *usage.SearchUnits > 0 {
			queries = *usage.SearchUnits
		}
		queryCost = float64(queries) * *pricing.InputCostPerQuery
	}

	// Token terms stay zero when the response reports no usage; the per-query charge above
	// still applies.
	inputCost, outputCost, searchCost := 0.0, 0.0, 0.0
	if usage != nil {
		tierTokens := usage.PromptTokens
		inputCost = float64(usage.PromptTokens) * tieredInputRate(pricing, tierTokens, tier)
		outputCost = float64(usage.CompletionTokens) * tieredOutputRate(pricing, tierTokens, tier)

		if pricing.WebSearchCostPerRequest != nil && usage.ToolUsage != nil && usage.ToolUsage.WebSearch != nil {
			searchCost = float64(usage.ToolUsage.WebSearch.NumRequests) * *pricing.WebSearchCostPerRequest
		}
	}

	// Search queries are billed on the output side, matching computeTextCost. The flat
	// per-query rerank charge maps to no token category, so it folds into the input side
	// as RequestCost, matching CostPerRequest.
	inputTokensCost := inputCost + queryCost
	outputTokensCost := outputCost + searchCost

	var inputDetails *schemas.InputCostDetails
	if inputTokensCost != 0 {
		inputDetails = &schemas.InputCostDetails{TextCost: inputCost, RequestCost: queryCost}
	}
	var outputDetails *schemas.OutputCostDetails
	if outputTokensCost != 0 {
		outputDetails = &schemas.OutputCostDetails{TextCost: outputCost, SearchQueriesCost: searchCost}
	}
	return newInputOutputCostWithDetails(inputTokensCost, outputTokensCost, inputDetails, outputDetails)
}

// computeDecisionCost prices a decision request on token usage. Typesafe bills
// input tokens only, so the output rate is normally zero, but both sides are
// honored from the datasheet so a provider that later charges output stays
// correct without a code change.
//
// A model served natively on a decisions endpoint carries its own rates on its
// chat row (input_cost_per_token_decisions / output_cost_per_token_decisions).
// Each side uses its decision rate when the row has one, flat across the context
// window, wherever it came from (the datasheet or an override), and the row's
// normal rate otherwise, which is also what a decision answered through a chat
// model costs.
//
// A negative rate is the datasheet's marker for a model with no fixed price
// (e.g. openrouter/typesafe/jev-router at -1), so it is left unpriced rather
// than billed as a negative cost.
//
// Prompt-cache reads and writes, which the prompt tokens include, are priced
// as computeTextCost prices them: OpenAI bills a decision's cached tokens at
// the model's standard prompt-caching rates. Beside a decision rate, which is
// flat, the cache rates are the row's flat ones, and a row without a cache
// rate bills those tokens at the decision rate rather than the chat rate. A
// decision without cached tokens costs, and reports, exactly what it did
// before cache pricing.
func computeDecisionCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	if usage == nil {
		return nil
	}
	tierTokens := usage.PromptTokens
	inputRate := tieredInputRate(pricing, tierTokens, tier)
	if pricing.InputCostPerTokenDecisions != nil {
		inputRate = *pricing.InputCostPerTokenDecisions
	}
	outputRate := tieredOutputRate(pricing, tierTokens, tier)
	if pricing.OutputCostPerTokenDecisions != nil {
		outputRate = *pricing.OutputCostPerTokenDecisions
	}
	if inputRate < 0 || outputRate < 0 {
		return nil
	}
	outputCost := float64(usage.CompletionTokens) * outputRate

	// Clamp cached token counts as computeTextCost does, so a malformed
	// payload never bills more cached tokens than the prompt holds.
	cachedReadTokens, cachedWriteTokens := 0, 0
	if details := usage.PromptTokensDetails; details != nil {
		cachedReadTokens = min(max(details.CachedReadTokens, 0), usage.PromptTokens)
		cachedWriteTokens = min(max(details.CachedWriteTokens, 0), usage.PromptTokens-cachedReadTokens)
	}
	cachedWriteTokensAbove1hr, cachedWriteTokensAbove12hr := longTTLCacheWriteTokens(usage.PromptTokensDetails, cachedWriteTokens)
	if cachedReadTokens == 0 && cachedWriteTokens == 0 {
		return newInputOutputCost(float64(usage.PromptTokens)*inputRate, outputCost)
	}

	cacheReadRate := tieredCacheReadInputTokenRate(pricing, tierTokens, tier)
	cacheWriteRate := tieredCacheCreationInputTokenRate(pricing, tierTokens, tier)
	cacheWriteAbove1hrRate := tieredCacheCreationInputAbove1hrTokenRate(pricing, tierTokens, tier)
	cacheWriteAbove12hrRate := tieredCacheCreationInputAbove12hrTokenRate(pricing, tierTokens, tier)
	if pricing.InputCostPerTokenDecisions != nil {
		// A decision rate is flat across the context window, and so are the
		// cache rates billed beside it; the tiered helpers would fall back to
		// the chat input rate, so a missing cache rate falls back to the
		// decision rate instead.
		cacheReadRate, cacheWriteRate = inputRate, inputRate
		if pricing.CacheReadInputTokenCost != nil {
			cacheReadRate = *pricing.CacheReadInputTokenCost
		}
		if pricing.CacheCreationInputTokenCost != nil {
			cacheWriteRate = *pricing.CacheCreationInputTokenCost
		}
		cacheWriteAbove1hrRate, cacheWriteAbove12hrRate = cacheWriteRate, cacheWriteRate
		if pricing.CacheCreationInputTokenCostAbove1hr != nil {
			cacheWriteAbove1hrRate = *pricing.CacheCreationInputTokenCostAbove1hr
		}
		if pricing.CacheCreationInputTokenCostAbove12hr != nil {
			cacheWriteAbove12hrRate = *pricing.CacheCreationInputTokenCostAbove12hr
		}
	}

	inputDetails := &schemas.InputCostDetails{
		TextCost:       float64(usage.PromptTokens-cachedReadTokens-cachedWriteTokens) * inputRate,
		CachedReadCost: float64(cachedReadTokens) * cacheReadRate,
		CachedWriteCost: float64(cachedWriteTokens-cachedWriteTokensAbove1hr-cachedWriteTokensAbove12hr)*cacheWriteRate +
			float64(cachedWriteTokensAbove1hr)*cacheWriteAbove1hrRate + float64(cachedWriteTokensAbove12hr)*cacheWriteAbove12hrRate,
	}
	inputCost := inputDetails.TextCost + inputDetails.CachedReadCost + inputDetails.CachedWriteCost
	return newInputOutputCostWithDetails(inputCost, outputCost, inputDetails, nil)
}

// newInputOutputCost builds a BifrostCost from separate input and output costs,
// or returns nil when both are zero (nothing to record).
func newInputOutputCost(inputCost, outputCost float64) *schemas.BifrostCost {
	return newInputOutputCostWithDetails(inputCost, outputCost, nil, nil)
}

// newInputOutputCostWithDetails is newInputOutputCost with the nested per-category
// breakdowns attached to each side. Details are passed through as-is (callers guard
// them the same way computeTextCost does), so a nil side stays absent.
func newInputOutputCostWithDetails(inputCost, outputCost float64, inputDetails *schemas.InputCostDetails, outputDetails *schemas.OutputCostDetails) *schemas.BifrostCost {
	total := inputCost + outputCost
	if total == 0 {
		return nil
	}
	return &schemas.BifrostCost{
		InputCost:         inputCost,
		InputCostDetails:  inputDetails,
		OutputCost:        outputCost,
		OutputCostDetails: outputDetails,
		TotalCost:         total,
	}
}

// computeSpeechCost handles speech (TTS) requests.
// Input is text (PromptTokens), output is audio (CompletionTokens).
//
// Per-character pricing (InputCostPerCharacter) is used as first-class support for TTS/audio
// models — providers such as OpenAI TTS, ElevenLabs, and AWS Polly bill per character of
// input text rather than per token. PromptTokens from usage is treated as the character count
// since TTS providers report their billable unit in that field.
// Output falls back to per-second duration when no audio token rate is configured.
func computeSpeechCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, audioTextInputChars int, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	tierTokens := inputTierTokens(usage)

	// Input: per-character rate first, then the tokens the provider reported, then the character count.
	inputCost := 0.0
	if audioTextInputChars > 0 && pricing.InputCostPerCharacter != nil {
		inputCost = float64(audioTextInputChars) * *pricing.InputCostPerCharacter
	} else if usage != nil && usage.PromptTokens > 0 {
		inputCost = float64(usage.PromptTokens) * tieredInputRate(pricing, tierTokens, tier)
	} else if audioTextInputChars > 0 {
		inputCost = float64(audioTextInputChars) * tieredInputRate(pricing, tierTokens, tier)
	}

	// Output: audio tokens first, then per-second fallback
	outputCost := computeAudioOutputCost(pricing, usage, audioSeconds, tierTokens, tier)

	// Input is text (chars/tokens), output is audio.
	var inputDetails *schemas.InputCostDetails
	if inputCost != 0 {
		inputDetails = &schemas.InputCostDetails{TextCost: inputCost}
	}
	var outputDetails *schemas.OutputCostDetails
	if outputCost != 0 {
		outputDetails = &schemas.OutputCostDetails{AudioCost: outputCost}
	}
	return newInputOutputCostWithDetails(inputCost, outputCost, inputDetails, outputDetails)
}

// computeTranscriptionCost handles transcription (STT) requests.
// Input is audio, output is text (CompletionTokens).
// Input and output are calculated independently — tokens first, then per-second fallback.
func computeTranscriptionCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, audioTokenDetails *schemas.TranscriptionUsageInputTokenDetails, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	tierTokens := inputTierTokens(usage)

	// Input: audio tokens/details first, then per-second fallback
	inputCost := computeAudioInputCost(pricing, usage, audioSeconds, audioTokenDetails, tierTokens, tier)

	// Output: text tokens
	outputCost := 0.0
	if usage != nil && usage.CompletionTokens > 0 {
		outputCost = float64(usage.CompletionTokens) * tieredOutputRate(pricing, tierTokens, tier)
	}

	// Input is audio, output is text. When audio-token details carry a text-token
	// portion (see computeAudioInputCost), split it out so AudioCost + TextCost
	// reconcile with the authoritative input total.
	var inputDetails *schemas.InputCostDetails
	if inputCost != 0 {
		textPortion := 0.0
		if audioTokenDetails != nil && audioTokenDetails.TextTokens > 0 {
			textPortion = float64(audioTokenDetails.TextTokens) * tieredInputRate(pricing, tierTokens, tier)
		}
		inputDetails = &schemas.InputCostDetails{AudioCost: inputCost - textPortion, TextCost: textPortion}
	}
	var outputDetails *schemas.OutputCostDetails
	if outputCost != 0 {
		outputDetails = &schemas.OutputCostDetails{TextCost: outputCost}
	}
	return newInputOutputCostWithDetails(inputCost, outputCost, inputDetails, outputDetails)
}

// computeAudioInputCost calculates input cost for audio: audio token details first,
// then generic input tokens, then per-second duration fallback.
func computeAudioInputCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, audioTokenDetails *schemas.TranscriptionUsageInputTokenDetails, totalTokens int, tier serviceTier) float64 {
	// Audio token detail pricing (audio + text token breakdown)
	if audioTokenDetails != nil && (audioTokenDetails.AudioTokens > 0 || audioTokenDetails.TextTokens > 0) {
		return float64(audioTokenDetails.AudioTokens)*tieredAudioTokenInputRate(pricing, totalTokens, tier) +
			float64(audioTokenDetails.TextTokens)*tieredInputRate(pricing, totalTokens, tier)
	}

	// Generic input tokens
	if usage != nil && usage.PromptTokens > 0 {
		return float64(usage.PromptTokens) * tieredInputRate(pricing, totalTokens, tier)
	}

	// Per-second duration fallback
	if audioSeconds != nil && *audioSeconds > 0 {
		if rate := tieredAudioInputPerSecondRate(pricing, totalTokens); rate > 0 {
			return *audioSeconds * rate
		}
	}

	return 0
}

// computeAudioOutputCost calculates output cost for audio: audio tokens first,
// then generic output tokens, then per-second duration fallback.
func computeAudioOutputCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, totalTokens int, tier serviceTier) float64 {
	// Audio-specific output tokens
	if usage != nil && usage.CompletionTokens > 0 {
		return float64(usage.CompletionTokens) * tieredAudioTokenOutputRate(pricing, totalTokens, tier)
	}

	// Per-second duration fallback
	if audioSeconds != nil && *audioSeconds > 0 {
		if pricing.OutputCostPerSecond != nil {
			return *audioSeconds * *pricing.OutputCostPerSecond
		}
	}

	return 0
}

// computeImageCost handles image generation requests.
// Input and output are calculated independently — each tries token-based pricing first,
// then per-pixel pricing, falling back to per-image count pricing.
// imageQuality must be one of "low", "medium", "high", "standard", "auto" to use
// quality-specific rates; other values use base rates.
func computeImageCost(pricing *configstoreTables.TableModelPricing, imageUsage *schemas.ImageUsage, imageSize string, imageQuality string, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	if imageUsage == nil {
		return nil
	}

	tierTokens := imageInputTierTokens(imageUsage)
	width, height := parseImageDimensions(imageSize)
	pixels := width * height
	inputCost := computeImageInputCost(pricing, imageUsage, tierTokens, pixels, tier)
	outputCost := computeImageOutputCost(pricing, imageUsage, tierTokens, width, height, pixels, imageQuality, tier)

	return newInputOutputCost(inputCost, outputCost)
}

// computeImageInputCost calculates input cost: tokens first, then per-pixel, then per-image count fallback.
// Token pricing only applies when it yields a non-zero cost.
func computeImageInputCost(pricing *configstoreTables.TableModelPricing, imageUsage *schemas.ImageUsage, totalTokens int, pixels int, tier serviceTier) float64 {
	// Try token-based pricing first
	var inputTextTokens, inputImageTokens int
	if imageUsage.InputTokensDetails != nil {
		inputImageTokens = imageUsage.InputTokensDetails.ImageTokens
		inputTextTokens = imageUsage.InputTokensDetails.TextTokens
	} else {
		inputTextTokens = imageUsage.InputTokens
	}

	// Tokens win only when the row prices them. Providers like BytePlus report
	// tokens on rows that bill per image, so a zero token cost falls through.
	if inputTextTokens > 0 || inputImageTokens > 0 {
		if cost := float64(inputTextTokens)*tieredInputRate(pricing, totalTokens, tier) +
			float64(inputImageTokens)*tieredImageInputRate(pricing, totalTokens, tier); cost > 0 {
			return cost
		}
	}

	// Per-pixel pricing fallback
	if pricing.InputCostPerPixel != nil && pixels > 0 && imageUsage.NumInputImages > 0 {
		return float64(pixels*imageUsage.NumInputImages) * *pricing.InputCostPerPixel
	}

	// Fall back to per-image count pricing
	if pricing.InputCostPerImage != nil && imageUsage.NumInputImages > 0 {
		return float64(imageUsage.NumInputImages) * *pricing.InputCostPerImage
	}

	return 0
}

// computeImageOutputCost calculates output cost: tokens first, then per-pixel, then per-image count fallback.
// Token pricing only applies when it yields a non-zero cost.
// imageQuality: "low", "medium", "high", "standard", "auto" use quality-specific rates when available; other values use base/size-tier rates.
func computeImageOutputCost(pricing *configstoreTables.TableModelPricing, imageUsage *schemas.ImageUsage, totalTokens int, width, height, pixels int, imageQuality string, tier serviceTier) float64 {
	// Try token-based pricing first
	var outputTextTokens, outputImageTokens, reasoningTokens int
	if d := imageUsage.OutputTokensDetails; d != nil {
		outputImageTokens, outputTextTokens, reasoningTokens = d.ImageTokens, d.TextTokens, d.ReasoningTokens
	}
	// Thinking billed on top of a pixel or per-image charge, when the row cannot price image tokens
	reasoningCost := 0.0
	switch {
	case outputImageTokens > 0 || outputTextTokens > 0:
		// Output the details leave unattributed bills at the text rate, and never less than the reported
		// thinking tokens: Gemini can report a candidatesTokenCount below its own IMAGE detail
		outputTextTokens += max(imageUsage.OutputTokens-outputImageTokens-outputTextTokens, reasoningTokens, 0)
	case imageUsage.OutputTokensDetails == nil:
		outputImageTokens = imageUsage.OutputTokens
	case reasoningTokens > 0 && pricing.OutputCostPerImageToken != nil:
		// No modality breakdown: output is image tokens, except reported thinking, which bills as text
		outputTextTokens = min(reasoningTokens, imageUsage.OutputTokens)
		outputImageTokens = imageUsage.OutputTokens - outputTextTokens
	case reasoningTokens > 0:
		reasoningCost = float64(min(reasoningTokens, imageUsage.OutputTokens)) * tieredOutputRate(pricing, totalTokens, tier)
	}

	// Same as the input side: a row with no token rate falls through to pixel/image rates.
	if outputTextTokens > 0 || outputImageTokens > 0 {
		if cost := float64(outputTextTokens)*tieredOutputRate(pricing, totalTokens, tier) +
			float64(outputImageTokens)*tieredImageOutputRate(pricing, totalTokens, tier); cost > 0 {
			return cost
		}
	}

	// Per-pixel pricing fallback
	if pricing.OutputCostPerPixel != nil && pixels > 0 {
		numOutputImages := 1
		if imageUsage.OutputTokensDetails != nil && imageUsage.OutputTokensDetails.NImages > 0 {
			numOutputImages = imageUsage.OutputTokensDetails.NImages
		}
		return reasoningCost + float64(pixels*numOutputImages)**pricing.OutputCostPerPixel
	}

	// Fall back to per-image count pricing with size-tier selection
	// TODO: handle premium image flag when it becomes available in imageUsage
	numOutputImages := 1
	if imageUsage.OutputTokensDetails != nil && imageUsage.OutputTokensDetails.NImages > 0 {
		numOutputImages = imageUsage.OutputTokensDetails.NImages
	}
	q := imageQuality
	if q == "" {
		q = "auto"
	}
	// Most specific rate wins: joint size+quality, then quality-only, then
	// size-only, then the flat per-image rate.
	perImageRate := imageSizeRatesForQuality(pricing, q).rateForSize(width, height, pixels)
	if perImageRate == nil {
		perImageRate = imageQualityRate(pricing, q)
	}
	if perImageRate == nil {
		perImageRate = baseImageSizeRates(pricing).rateForSize(width, height, pixels)
	}
	if perImageRate == nil {
		perImageRate = pricing.OutputCostPerImage
	}
	if perImageRate != nil {
		return reasoningCost + float64(numOutputImages)**perImageRate
	}

	return reasoningCost
}

// imageSizeRates holds the per-image output rates for each size threshold:
// either the base set or the set belonging to one image quality.
type imageSizeRates struct {
	above512x512   *float64
	above1024x1024 *float64
	above1024x1536 *float64
	above1536x1024 *float64
	above2048x2048 *float64
	above4096x4096 *float64
	above4MP       *float64
	above8MP       *float64
	above16MP      *float64
	above32MP      *float64
	above64MP      *float64
}

// rateForSize returns the rate for the largest size threshold the generated
// image meets, or nil when no matching threshold is configured.
//
// Two independent tier families exist because providers publish resolution-based
// pricing in different units: some tier by exact width×height threshold
// (output_cost_per_image_above_<N>x<N>_pixels), others (e.g. Replicate's upscaler
// models) tier by total output megapixels (output_cost_per_image_above_<N>_megapixels).
// A given model is expected to populate only one family; both are checked here,
// interleaved strictly by their actual pixel threshold largest-first — NOT by field
// family — since 4096x4096 (16,777,216px) falls between the 16MP and 32MP megapixel
// thresholds, and 2048x2048 (4,194,304px) falls just above the 4MP threshold.
//
// 1536x1024 and 1024x1536 have identical pixel counts, so they are matched on
// width and height rather than on the total, and are checked ahead of the
// square 1024x1024 threshold that both of them exceed.
func (r imageSizeRates) rateForSize(width, height, pixels int) *float64 {
	const (
		pixels512x512      = 512 * 512
		pixels1024x1024    = 1024 * 1024
		pixels2048x2048    = 2048 * 2048
		pixels4Megapixels  = 4_000_000
		pixels4096x4096    = 4096 * 4096
		pixels8Megapixels  = 8_000_000
		pixels16Megapixels = 16_000_000
		pixels32Megapixels = 32_000_000
		pixels64Megapixels = 64_000_000
	)
	switch {
	case pixels >= pixels64Megapixels && r.above64MP != nil:
		return r.above64MP
	case pixels >= pixels32Megapixels && r.above32MP != nil:
		return r.above32MP
	case pixels >= pixels4096x4096 && r.above4096x4096 != nil:
		return r.above4096x4096
	case pixels >= pixels16Megapixels && r.above16MP != nil:
		return r.above16MP
	case pixels >= pixels8Megapixels && r.above8MP != nil:
		return r.above8MP
	case pixels >= pixels2048x2048 && r.above2048x2048 != nil:
		return r.above2048x2048
	case pixels >= pixels4Megapixels && r.above4MP != nil:
		return r.above4MP
	case width >= 1536 && height >= 1024 && r.above1536x1024 != nil:
		return r.above1536x1024
	case width >= 1024 && height >= 1536 && r.above1024x1536 != nil:
		return r.above1024x1536
	case pixels >= pixels1024x1024 && r.above1024x1024 != nil:
		return r.above1024x1024
	case pixels >= pixels512x512 && r.above512x512 != nil:
		return r.above512x512
	}
	return nil
}

// baseImageSizeRates collects the size-threshold rates that apply regardless of
// the requested image quality.
func baseImageSizeRates(pricing *configstoreTables.TableModelPricing) imageSizeRates {
	return imageSizeRates{
		above512x512:   pricing.OutputCostPerImageAbove512x512Pixels,
		above1024x1024: pricing.OutputCostPerImageAbove1024x1024Pixels,
		above1024x1536: pricing.OutputCostPerImageAbove1024x1536Pixels,
		above1536x1024: pricing.OutputCostPerImageAbove1536x1024Pixels,
		above2048x2048: pricing.OutputCostPerImageAbove2048x2048Pixels,
		above4096x4096: pricing.OutputCostPerImageAbove4096x4096Pixels,
		above4MP:       pricing.OutputCostPerImageAbove4Megapixels,
		above8MP:       pricing.OutputCostPerImageAbove8Megapixels,
		above16MP:      pricing.OutputCostPerImageAbove16Megapixels,
		above32MP:      pricing.OutputCostPerImageAbove32Megapixels,
		above64MP:      pricing.OutputCostPerImageAbove64Megapixels,
	}
}

// imageSizeRatesForQuality collects the size-threshold rates that apply only to
// the given image quality. Returns the zero set for a quality that has no
// size-specific rates.
func imageSizeRatesForQuality(pricing *configstoreTables.TableModelPricing, quality string) imageSizeRates {
	switch quality {
	case "low":
		return imageSizeRates{
			above1024x1024: pricing.OutputCostPerImageAbove1024x1024PixelsLowQuality,
			above1024x1536: pricing.OutputCostPerImageAbove1024x1536PixelsLowQuality,
			above1536x1024: pricing.OutputCostPerImageAbove1536x1024PixelsLowQuality,
		}
	case "medium":
		return imageSizeRates{
			above1024x1024: pricing.OutputCostPerImageAbove1024x1024PixelsMediumQuality,
			above1024x1536: pricing.OutputCostPerImageAbove1024x1536PixelsMediumQuality,
			above1536x1024: pricing.OutputCostPerImageAbove1536x1024PixelsMediumQuality,
		}
	case "high":
		return imageSizeRates{
			above1024x1024: pricing.OutputCostPerImageAbove1024x1024PixelsHighQuality,
			above1024x1536: pricing.OutputCostPerImageAbove1024x1536PixelsHighQuality,
			above1536x1024: pricing.OutputCostPerImageAbove1536x1024PixelsHighQuality,
		}
	case "standard":
		return imageSizeRates{
			above1024x1024: pricing.OutputCostPerImageAbove1024x1024PixelsStandardQuality,
			above1024x1536: pricing.OutputCostPerImageAbove1024x1536PixelsStandardQuality,
			above1536x1024: pricing.OutputCostPerImageAbove1536x1024PixelsStandardQuality,
		}
	}
	return imageSizeRates{}
}

// imageQualityRate returns the quality-only per-image rate, independent of the
// generated image's size. "standard" has no quality-only rate upstream.
func imageQualityRate(pricing *configstoreTables.TableModelPricing, quality string) *float64 {
	switch quality {
	case "low":
		return pricing.OutputCostPerImageLowQuality
	case "medium":
		return pricing.OutputCostPerImageMediumQuality
	case "high":
		return pricing.OutputCostPerImageHighQuality
	case "auto":
		return pricing.OutputCostPerImageAutoQuality
	}
	return nil
}

// computeVideoCost handles video generation requests.
// Input and output are calculated independently — tokens first, then per-second fallback.
func computeVideoCost(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, videoSeconds *int, videoSize string, videoCount int, tier serviceTier) (result *schemas.BifrostCost) {
	defer func() { applyRegionalUplift(result, pricing, tier) }()
	tierTokens := inputTierTokens(usage)

	// Input: text prompt tokens first, then per-second fallback
	inputCost := 0.0
	if usage != nil && usage.PromptTokens > 0 {
		inputCost = float64(usage.PromptTokens) * tieredInputRate(pricing, tierTokens, tier)
	} else if videoSeconds != nil && *videoSeconds > 0 {
		if rate := tieredVideoInputPerSecondRate(pricing, tierTokens); rate > 0 {
			inputCost = float64(*videoSeconds) * rate
		}
	}

	// Output: completion tokens first, then per-second fallback. A row with no token
	// rate yields zero here and falls through to its per-second rate.
	outputCost := 0.0
	if usage != nil && usage.CompletionTokens > 0 {
		outputCost = float64(usage.CompletionTokens) * videoOutputTokenRate(pricing, tierTokens, tier)
	}
	if outputCost == 0 && videoSeconds != nil && *videoSeconds > 0 {
		// Seconds is one clip's duration, and a single job can return several clips
		// (Veo's sampleCount). Count is 0 on a job that has not produced its outputs
		// yet, which still owes one clip's worth rather than nothing.
		outputCost = float64(*videoSeconds) * videoOutputPerSecondRate(pricing, videoSize) * float64(max(1, videoCount))
	}

	return newInputOutputCost(inputCost, outputCost)
}

// videoOutputTokenRate returns the per-token rate for video output, preferring the
// video-specific rate over the generic output token rate.
func videoOutputTokenRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if pricing.OutputCostPerVideoToken != nil {
		return *pricing.OutputCostPerVideoToken
	}
	return tieredOutputRate(pricing, totalTokens, tier)
}

// videoOutputPerSecondRate returns the per-second output rate for a generated video,
// preferring the band matching its resolution.
//
// Providers publish a distinct rate per output resolution — sora-2-pro is $0.30/s at
// 720p but $0.70/s at 1080p, Veo 3.1 is $0.40/s at 720p/1080p and $0.60/s at 4K — which
// the single unbanded rate cannot express.
//
// Bands match exactly on the short edge rather than at-or-above: an unlisted resolution
// falls back to the unbanded rate instead of rounding up into a more expensive band, so a
// 480p clip is never billed at the 720p rate.
func videoOutputPerSecondRate(pricing *configstoreTables.TableModelPricing, size string) float64 {
	switch videoResolutionBand(size) {
	case 480:
		if pricing.OutputCostPerVideoPerSecond480p != nil {
			return *pricing.OutputCostPerVideoPerSecond480p
		}
	case 720:
		if pricing.OutputCostPerVideoPerSecond720p != nil {
			return *pricing.OutputCostPerVideoPerSecond720p
		}
	case 1024:
		if pricing.OutputCostPerVideoPerSecond1024p != nil {
			return *pricing.OutputCostPerVideoPerSecond1024p
		}
	case 1080:
		if pricing.OutputCostPerVideoPerSecond1080p != nil {
			return *pricing.OutputCostPerVideoPerSecond1080p
		}
	case 2160:
		if pricing.OutputCostPerVideoPerSecond4k != nil {
			return *pricing.OutputCostPerVideoPerSecond4k
		}
	}
	if pricing.OutputCostPerVideoPerSecond != nil {
		return *pricing.OutputCostPerVideoPerSecond
	}
	if pricing.OutputCostPerSecond != nil {
		return *pricing.OutputCostPerSecond
	}
	return 0
}

// videoResolutionBand returns the short edge of a "WxH" size, which is the number
// providers name their resolution tiers after ("1920x1080" and "1080x1920" are both
// 1080p). Returns 0 when the size is absent or malformed.
func videoResolutionBand(size string) int {
	width, height := parseImageDimensions(size)
	if width <= 0 || height <= 0 {
		return 0
	}
	return min(width, height)
}

// computeLiveCost bills GPT Live voice duration: session seconds × input_cost_per_second.
// Backend model tokens are priced separately as Responses usage.
func computeLiveCost(pricing *configstoreTables.TableModelPricing, seconds *float64) *schemas.BifrostCost {
	if seconds == nil || *seconds <= 0 || pricing.InputCostPerSecond == nil {
		return nil
	}
	cost := *seconds * *pricing.InputCostPerSecond
	return newInputOutputCostWithDetails(cost, 0, &schemas.InputCostDetails{AudioCost: cost}, nil)
}

// computeAvatarCost bills realtime avatar time at the model's avatar rates. Custom avatar time falls back
// to the standard rate when the custom rate is unset.
func computeAvatarCost(pricing *configstoreTables.TableModelPricing, avatar *schemas.AvatarUsage) *schemas.BifrostCost {
	if avatar == nil || avatar.Seconds <= 0 {
		return nil
	}
	rate := pricing.OutputCostPerAvatarSecond
	if avatar.Tier == schemas.AvatarTierCustom && pricing.OutputCostPerCustomAvatarSecond != nil {
		rate = pricing.OutputCostPerCustomAvatarSecond
	}
	if rate == nil {
		return nil
	}
	cost := avatar.Seconds * *rate
	return newInputOutputCostWithDetails(0, cost, nil, &schemas.OutputCostDetails{AvatarCost: cost})
}

// computeOCRCost handles OCR requests, billing per page processed.
// ocr_cost_per_page covers base processing; annotation_cost_per_page is added when set.
func computeOCRCost(pricing *configstoreTables.TableModelPricing, ocrProcessedPages *int, ocrIsAnnotated *bool) *schemas.BifrostCost {
	if ocrProcessedPages == nil {
		return nil
	}
	pages := float64(*ocrProcessedPages)
	cost := 0.0
	if pricing.OCRCostPerPage != nil {
		cost += pages * *pricing.OCRCostPerPage
	}
	if ocrIsAnnotated != nil && *ocrIsAnnotated && pricing.AnnotationCostPerPage != nil {
		cost += pages * *pricing.AnnotationCostPerPage
	}
	// OCR is billed per page, not per input/output token, so the flat charge
	// folds onto the input side as a request cost.
	return totalOnlyCost(cost)
}

// totalOnlyCost wraps a non-token-based cost (per-page, per-session) into a
// BifrostCost, folding it onto the input side as a flat request cost, or nil
// when there is nothing to record.
func totalOnlyCost(c float64) *schemas.BifrostCost {
	if c == 0 {
		return nil
	}
	return &schemas.BifrostCost{
		InputCost:        c,
		InputCostDetails: &schemas.InputCostDetails{RequestCost: c},
		TotalCost:        c,
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// tierFromResponse builds a serviceTier from a response's billing-relevant
// fields: the OpenAI service_tier (priority/fast/flex/ultrafast) and the Anthropic
// speed (fast mode). Both are served values: OpenAI echoes service_tier "default"
// when it downgrades a Fast request to standard speed, and Anthropic echoes
// speed "standard" when fast mode was stripped or fell back, so either way a
// downgraded request bills at standard rates.
//
// OpenAI service_tier "fast" is the Priority tier renamed on 2026-07-30; the two
// values are interchangeable on the wire and share the priority pricing columns.
// It is unrelated to the Anthropic speed "fast" flag (isFast), which selects the
// flat *Fast columns.
func tierFromResponse(s *schemas.BifrostServiceTier, speed *string, inferenceGeo *string) serviceTier {
	var tier serviceTier
	if s != nil {
		switch *s {
		case schemas.BifrostServiceTierPriority, schemas.BifrostServiceTierFast:
			tier.isPriority = true
		case schemas.BifrostServiceTierFlex:
			tier.isFlex = true
		case schemas.BifrostServiceTierDeferred:
			tier.isDeferred = true
		case schemas.BifrostServiceTierUltrafast:
			tier.isUltrafast = true
		}
	}
	tier.isFast = speed != nil && *speed == "fast"
	if inferenceGeo != nil {
		tier.inferenceGeo = strings.ToLower(strings.TrimSpace(*inferenceGeo))
	}
	return tier
}

// applyRegionalUplift scales cost's usage charges by the regional processing uplift of the region
// tier was served from, leaving per-request and per-search fees as they are. computeTextCost and
// computeBatchTextCost apply the same multiplier inline; every other modality priced from usage
// defers this on its result, so each of its returns carries it.
func applyRegionalUplift(cost *schemas.BifrostCost, pricing *configstoreTables.TableModelPricing, tier serviceTier) {
	if cost == nil || tier.inferenceGeo == "" {
		return
	}
	if multiplier := regionalMultiplier(pricing, tier.inferenceGeo); multiplier != nil {
		scaleUsageCost(cost, *multiplier)
	}
}

// regionalMultiplier returns the multiplier a request's processing region applies to its token and
// cache costs, or nil when the region carries none for this model. A US region reads the regional
// processing uplift first and the Anthropic inference_geo_us_multiplier second, so a row priced with
// either key bills US data residency.
func regionalMultiplier(pricing *configstoreTables.TableModelPricing, inferenceGeo string) *float64 {
	switch inferenceGeo {
	case schemas.InferenceGeoUS:
		if pricing.RegionalProcessingUpliftMultiplierUS != nil {
			return pricing.RegionalProcessingUpliftMultiplierUS
		}
		return pricing.InferenceGeoUSMultiplier
	case schemas.InferenceGeoEU:
		return pricing.RegionalProcessingUpliftMultiplierEU
	}
	return nil
}

// tieredInputRate returns the effective per-token input rate based on total token count.
// Flex and ultrafast have their own >272k rates. Priority-specific tier rates are preferred where available.
func tieredInputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	// An Azure Voice Live turn is priced at the model's flat Voice Live rate.
	if tier.voiceLive && pricing.InputCostPerTokenVoiceLive != nil {
		return *pricing.InputCostPerTokenVoiceLive
	}
	// Fast mode (Anthropic) is a flat rate across the full context window — it
	// takes precedence over the token-count tiers below.
	if tier.isFast && pricing.InputCostPerTokenFast != nil {
		return *pricing.InputCostPerTokenFast
	}
	if tier.isUltrafast {
		if totalTokens > TokenTierAbove272K && pricing.InputCostPerTokenAbove272kTokensUltrafast != nil {
			return *pricing.InputCostPerTokenAbove272kTokensUltrafast
		}
		if pricing.InputCostPerTokenUltrafast != nil {
			return *pricing.InputCostPerTokenUltrafast
		}
	}
	if tier.isDeferred {
		if totalTokens > TokenTierAbove200K && pricing.InputCostPerTokenAbove200kTokensDeferred != nil {
			return *pricing.InputCostPerTokenAbove200kTokensDeferred
		}
		if pricing.InputCostPerTokenDeferred != nil {
			return *pricing.InputCostPerTokenDeferred
		}
	}
	if tier.isFlex {
		if totalTokens > TokenTierAbove272K && pricing.InputCostPerTokenFlexAbove272kTokens != nil {
			return *pricing.InputCostPerTokenFlexAbove272kTokens
		}
		if pricing.InputCostPerTokenFlex != nil {
			return *pricing.InputCostPerTokenFlex
		}
	}
	if totalTokens > TokenTierAbove272K {
		if tier.isPriority && pricing.InputCostPerTokenAbove272kTokensPriority != nil {
			return *pricing.InputCostPerTokenAbove272kTokensPriority
		}
		if pricing.InputCostPerTokenAbove272kTokens != nil {
			return *pricing.InputCostPerTokenAbove272kTokens
		}
	}
	if totalTokens > TokenTierAbove200K {
		if tier.isPriority && pricing.InputCostPerTokenAbove200kTokensPriority != nil {
			return *pricing.InputCostPerTokenAbove200kTokensPriority
		}
		if pricing.InputCostPerTokenAbove200kTokens != nil {
			return *pricing.InputCostPerTokenAbove200kTokens
		}
	}
	if totalTokens > TokenTierAbove128K && pricing.InputCostPerTokenAbove128kTokens != nil {
		return *pricing.InputCostPerTokenAbove128kTokens
	}
	if totalTokens > TokenTierAbove100K && pricing.InputCostPerTokenAbove100kTokens != nil {
		return *pricing.InputCostPerTokenAbove100kTokens
	}
	if tier.isPriority && pricing.InputCostPerTokenPriority != nil {
		return *pricing.InputCostPerTokenPriority
	}
	if pricing.InputCostPerToken != nil {
		return *pricing.InputCostPerToken
	}
	return 0
}

// tieredOutputRate returns the effective per-token output rate based on total token count.
// Flex and ultrafast have their own >272k rates. Priority-specific tier rates are preferred where available.
func tieredOutputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	// An Azure Voice Live turn is priced at the model's flat Voice Live rate.
	if tier.voiceLive && pricing.OutputCostPerTokenVoiceLive != nil {
		return *pricing.OutputCostPerTokenVoiceLive
	}
	// Fast mode (Anthropic) is a flat rate across the full context window — it
	// takes precedence over the token-count tiers below.
	if tier.isFast && pricing.OutputCostPerTokenFast != nil {
		return *pricing.OutputCostPerTokenFast
	}
	if tier.isUltrafast {
		if totalTokens > TokenTierAbove272K && pricing.OutputCostPerTokenAbove272kTokensUltrafast != nil {
			return *pricing.OutputCostPerTokenAbove272kTokensUltrafast
		}
		if pricing.OutputCostPerTokenUltrafast != nil {
			return *pricing.OutputCostPerTokenUltrafast
		}
	}
	if tier.isDeferred {
		if totalTokens > TokenTierAbove200K && pricing.OutputCostPerTokenAbove200kTokensDeferred != nil {
			return *pricing.OutputCostPerTokenAbove200kTokensDeferred
		}
		if pricing.OutputCostPerTokenDeferred != nil {
			return *pricing.OutputCostPerTokenDeferred
		}
	}
	if tier.isFlex {
		if totalTokens > TokenTierAbove272K && pricing.OutputCostPerTokenFlexAbove272kTokens != nil {
			return *pricing.OutputCostPerTokenFlexAbove272kTokens
		}
		if pricing.OutputCostPerTokenFlex != nil {
			return *pricing.OutputCostPerTokenFlex
		}
	}
	if totalTokens > TokenTierAbove272K {
		if tier.isPriority && pricing.OutputCostPerTokenAbove272kTokensPriority != nil {
			return *pricing.OutputCostPerTokenAbove272kTokensPriority
		}
		if pricing.OutputCostPerTokenAbove272kTokens != nil {
			return *pricing.OutputCostPerTokenAbove272kTokens
		}
	}
	if totalTokens > TokenTierAbove200K {
		if tier.isPriority && pricing.OutputCostPerTokenAbove200kTokensPriority != nil {
			return *pricing.OutputCostPerTokenAbove200kTokensPriority
		}
		if pricing.OutputCostPerTokenAbove200kTokens != nil {
			return *pricing.OutputCostPerTokenAbove200kTokens
		}
	}
	if totalTokens > TokenTierAbove128K && pricing.OutputCostPerTokenAbove128kTokens != nil {
		return *pricing.OutputCostPerTokenAbove128kTokens
	}
	if totalTokens > TokenTierAbove100K && pricing.OutputCostPerTokenAbove100kTokens != nil {
		return *pricing.OutputCostPerTokenAbove100kTokens
	}

	if tier.isPriority && pricing.OutputCostPerTokenPriority != nil {
		return *pricing.OutputCostPerTokenPriority
	}

	if pricing.OutputCostPerToken != nil {
		return *pricing.OutputCostPerToken
	}

	return 0
}

// tieredImageInputRate returns the effective rate for image tokens on the input side.
// Falls back to the general tieredInputRate when no image-specific rate is configured.
func tieredImageInputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if totalTokens > TokenTierAbove128K && pricing.InputCostPerImageAbove128kTokens != nil {
		return *pricing.InputCostPerImageAbove128kTokens
	}
	if pricing.InputCostPerImageToken != nil {
		return *pricing.InputCostPerImageToken
	}
	return tieredInputRate(pricing, totalTokens, tier)
}

// tieredImageOutputRate returns the effective rate for image tokens on the output side.
// Falls back to the general tieredOutputRate when no image-specific rate is configured.
func tieredImageOutputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if pricing.OutputCostPerImageToken != nil {
		return *pricing.OutputCostPerImageToken
	}
	return tieredOutputRate(pricing, totalTokens, tier)
}

// tieredAudioInputPerSecondRate returns the effective per-second rate for audio input.
func tieredAudioInputPerSecondRate(pricing *configstoreTables.TableModelPricing, totalTokens int) float64 {
	if totalTokens > TokenTierAbove128K && pricing.InputCostPerAudioPerSecondAbove128kTokens != nil {
		return *pricing.InputCostPerAudioPerSecondAbove128kTokens
	}
	if pricing.InputCostPerAudioPerSecond != nil {
		return *pricing.InputCostPerAudioPerSecond
	}
	if pricing.InputCostPerSecond != nil {
		return *pricing.InputCostPerSecond
	}
	return 0
}

// tieredVideoInputPerSecondRate returns the effective per-second rate for video input.
func tieredVideoInputPerSecondRate(pricing *configstoreTables.TableModelPricing, totalTokens int) float64 {
	if totalTokens > TokenTierAbove128K && pricing.InputCostPerVideoPerSecondAbove128kTokens != nil {
		return *pricing.InputCostPerVideoPerSecondAbove128kTokens
	}
	if pricing.InputCostPerVideoPerSecond != nil {
		return *pricing.InputCostPerVideoPerSecond
	}
	return 0
}

// tieredAudioTokenInputRate returns the effective per-token rate for audio input tokens.
// Falls back to the general tieredInputRate when no audio-specific rate is configured.
func tieredAudioTokenInputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if pricing.InputCostPerAudioToken != nil {
		return *pricing.InputCostPerAudioToken
	}
	return tieredInputRate(pricing, totalTokens, tier)
}

// tieredAudioTokenOutputRate returns the effective per-token rate for audio output tokens.
// Falls back to the general tieredOutputRate when no audio-specific rate is configured.
func tieredAudioTokenOutputRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if pricing.OutputCostPerAudioToken != nil {
		return *pricing.OutputCostPerAudioToken
	}
	return tieredOutputRate(pricing, totalTokens, tier)
}

// tieredCacheReadInputTokenRate returns the configured cache-read rate for the request tier.
func tieredCacheReadInputTokenRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	// An Azure Voice Live turn is priced at the model's flat Voice Live rate.
	if tier.voiceLive && pricing.CacheReadInputTokenCostVoiceLive != nil {
		return *pricing.CacheReadInputTokenCostVoiceLive
	}
	// Fast mode (Anthropic) is a flat rate across the full context window.
	if tier.isFast && pricing.CacheReadInputTokenCostFast != nil {
		return *pricing.CacheReadInputTokenCostFast
	}
	if tier.isUltrafast {
		if totalTokens > TokenTierAbove272K && pricing.CacheReadInputTokenCostAbove272kTokensUltrafast != nil {
			return *pricing.CacheReadInputTokenCostAbove272kTokensUltrafast
		}
		if pricing.CacheReadInputTokenCostUltrafast != nil {
			return *pricing.CacheReadInputTokenCostUltrafast
		}
	}
	// Deferred (Vertex) has its own >200k rate; with no deferred rate it bills at the standard rates below.
	if tier.isDeferred {
		if totalTokens > TokenTierAbove200K && pricing.CacheReadInputTokenCostAbove200kTokensDeferred != nil {
			return *pricing.CacheReadInputTokenCostAbove200kTokensDeferred
		}
		if pricing.CacheReadInputTokenCostDeferred != nil {
			return *pricing.CacheReadInputTokenCostDeferred
		}
	}
	if tier.isFlex {
		if totalTokens > TokenTierAbove272K && pricing.CacheReadInputTokenCostFlexAbove272kTokens != nil {
			return *pricing.CacheReadInputTokenCostFlexAbove272kTokens
		}
		if pricing.CacheReadInputTokenCostFlex != nil {
			return *pricing.CacheReadInputTokenCostFlex
		}
	}
	if totalTokens > TokenTierAbove272K {
		if tier.isPriority && pricing.CacheReadInputTokenCostAbove272kTokensPriority != nil {
			return *pricing.CacheReadInputTokenCostAbove272kTokensPriority
		}
		if pricing.CacheReadInputTokenCostAbove272kTokens != nil {
			return *pricing.CacheReadInputTokenCostAbove272kTokens
		}
	}
	if totalTokens > TokenTierAbove200K {
		if tier.isPriority && pricing.CacheReadInputTokenCostAbove200kTokensPriority != nil {
			return *pricing.CacheReadInputTokenCostAbove200kTokensPriority
		}
		if pricing.CacheReadInputTokenCostAbove200kTokens != nil {
			return *pricing.CacheReadInputTokenCostAbove200kTokens
		}
	}
	if totalTokens > TokenTierAbove100K && pricing.CacheReadInputTokenCostAbove100kTokens != nil {
		return *pricing.CacheReadInputTokenCostAbove100kTokens
	}
	if tier.isPriority && pricing.CacheReadInputTokenCostPriority != nil {
		return *pricing.CacheReadInputTokenCostPriority
	}
	if pricing.CacheReadInputTokenCost != nil {
		return *pricing.CacheReadInputTokenCost
	}
	return tieredInputRate(pricing, totalTokens, tier)
}

// OpenAI introduced cache-write (cache-creation) pricing with gpt-5.6, tiered by
// service tier (flex/priority/ultrafast) and by the 272k context window; Anthropic uses the
// flat fast rate. Precedence mirrors tieredCacheReadInputTokenRate.
func tieredCacheCreationInputTokenRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	// Fast mode (Anthropic) is a flat rate across the full context window.
	if tier.isFast && pricing.CacheCreationInputTokenCostFast != nil {
		return *pricing.CacheCreationInputTokenCostFast
	}
	if tier.isUltrafast {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove272kTokensUltrafast != nil {
			return *pricing.CacheCreationInputTokenCostAbove272kTokensUltrafast
		}
		if pricing.CacheCreationInputTokenCostUltrafast != nil {
			return *pricing.CacheCreationInputTokenCostUltrafast
		}
	}
	if tier.isFlex {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostFlexAbove272kTokens != nil {
			return *pricing.CacheCreationInputTokenCostFlexAbove272kTokens
		}
		if pricing.CacheCreationInputTokenCostFlex != nil {
			return *pricing.CacheCreationInputTokenCostFlex
		}
	}
	// Priority (and Fast, its renamed form) has a long-context cache-write rate
	// above 272k; below that the rate is flat, so it takes precedence over the
	// standard context tiers (which would otherwise capture the 200k-272k band).
	if tier.isPriority {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove272kTokensPriority != nil {
			return *pricing.CacheCreationInputTokenCostAbove272kTokensPriority
		}
		if pricing.CacheCreationInputTokenCostPriority != nil {
			return *pricing.CacheCreationInputTokenCostPriority
		}
	}
	if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove272kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove272kTokens
	}
	if totalTokens > TokenTierAbove200K && pricing.CacheCreationInputTokenCostAbove200kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove200kTokens
	}
	if totalTokens > TokenTierAbove100K && pricing.CacheCreationInputTokenCostAbove100kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove100kTokens
	}
	if pricing.CacheCreationInputTokenCost != nil {
		return *pricing.CacheCreationInputTokenCost
	}
	return tieredInputRate(pricing, totalTokens, tier)
}

// tieredCacheCreationInputAbove1hrTokenRate returns the configured Anthropic 1h cache-write rate.
func tieredCacheCreationInputAbove1hrTokenRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	// Fast mode (Anthropic) is a flat rate across the full context window.
	if tier.isFast && pricing.CacheCreationInputTokenCostAbove1hrFast != nil {
		return *pricing.CacheCreationInputTokenCostAbove1hrFast
	}
	if totalTokens > TokenTierAbove200K && pricing.CacheCreationInputTokenCostAbove1hrAbove200kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove1hrAbove200kTokens
	}
	if totalTokens > TokenTierAbove100K && pricing.CacheCreationInputTokenCostAbove1hrAbove100kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove1hrAbove100kTokens
	}
	if pricing.CacheCreationInputTokenCostAbove1hr != nil {
		return *pricing.CacheCreationInputTokenCostAbove1hr
	}
	return tieredCacheCreationInputTokenRate(pricing, totalTokens, tier)
}

// tieredCacheCreationInputAbove12hrTokenRate returns the OpenAI 12h cache-write rate, tiered like tieredCacheCreationInputTokenRate.
func tieredCacheCreationInputAbove12hrTokenRate(pricing *configstoreTables.TableModelPricing, totalTokens int, tier serviceTier) float64 {
	if tier.isUltrafast {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast
		}
		if pricing.CacheCreationInputTokenCostAbove12hrUltrafast != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrUltrafast
		}
	}
	if tier.isFlex {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex
		}
		if pricing.CacheCreationInputTokenCostAbove12hrFlex != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrFlex
		}
	}
	if tier.isPriority {
		if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority
		}
		if pricing.CacheCreationInputTokenCostAbove12hrPriority != nil {
			return *pricing.CacheCreationInputTokenCostAbove12hrPriority
		}
	}
	if totalTokens > TokenTierAbove272K && pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokens != nil {
		return *pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokens
	}
	if pricing.CacheCreationInputTokenCostAbove12hr != nil {
		return *pricing.CacheCreationInputTokenCostAbove12hr
	}
	return tieredCacheCreationInputTokenRate(pricing, totalTokens, tier)
}

// longTTLCacheWriteTokens returns the Anthropic 1h and OpenAI 12h write tokens, clamped to cachedWriteTokens.
func longTTLCacheWriteTokens(details *schemas.ChatPromptTokensDetails, cachedWriteTokens int) (above1hr, above12hr int) {
	if details == nil || details.CachedWriteTokenDetails == nil {
		return 0, 0
	}
	above1hr = min(max(details.CachedWriteTokenDetails.CachedWriteTokens1h, 0), cachedWriteTokens)
	above12hr = min(max(details.CachedWriteTokenDetails.CachedWriteTokens12h, 0), cachedWriteTokens-above1hr)
	return above1hr, above12hr
}

// inputTierTokens returns prompt tokens used to select a pricing tier.
func inputTierTokens(usage *schemas.BifrostLLMUsage) int {
	if usage == nil {
		return 0
	}
	return usage.PromptTokens
}

// imageInputTierTokens derives input tokens used to select an image pricing tier.
func imageInputTierTokens(usage *schemas.ImageUsage) int {
	if usage == nil {
		return 0
	}
	if usage.InputTokensDetails != nil {
		return usage.InputTokensDetails.TextTokens + usage.InputTokensDetails.ImageTokens
	}
	if usage.InputTokens > 0 {
		return usage.InputTokens
	}

	// Some older/provider-specific image adapters only report TotalTokens.
	// Derive input from total-output when output is known, but do not treat a
	// bare total as input: total includes generated output tokens.
	outputTokens := imageOutputTokens(usage)
	if usage.TotalTokens > outputTokens {
		return usage.TotalTokens - outputTokens
	}
	return 0
}

// imageOutputTokens returns the reported text and image output tokens.
func imageOutputTokens(usage *schemas.ImageUsage) int {
	if usage == nil {
		return 0
	}
	if usage.OutputTokensDetails != nil {
		return usage.OutputTokensDetails.TextTokens + usage.OutputTokensDetails.ImageTokens
	}
	return usage.OutputTokens
}

// parseImageDimensions parses a size string like "1024x1024" into its width and
// height. Returns 0, 0 if the size string is empty or malformed.
func parseImageDimensions(size string) (int, int) {
	if size == "" {
		return 0, 0
	}
	parts := strings.SplitN(size, "x", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	w, err := strconv.Atoi(parts[0])
	if err != nil || w <= 0 {
		return 0, 0
	}
	h, err := strconv.Atoi(parts[1])
	if err != nil || h <= 0 {
		return 0, 0
	}
	return w, h
}

// parseImagePixels parses a size string like "1024x1024" into total pixel count.
// Returns 0 if the size string is empty or malformed.
func parseImagePixels(size string) int {
	w, h := parseImageDimensions(size)
	return w * h
}

// populateOutputImageCount sets the output image count on ImageUsage from len(Data)
// when OutputTokensDetails.NImages is not already populated.
func populateOutputImageCount(imageUsage *schemas.ImageUsage, dataLen int) {
	if imageUsage == nil || dataLen == 0 {
		return
	}
	if imageUsage.OutputTokensDetails == nil {
		imageUsage.OutputTokensDetails = &schemas.ImageTokenDetails{}
	}
	if imageUsage.OutputTokensDetails.NImages == 0 {
		imageUsage.OutputTokensDetails.NImages = dataLen
	}
}

// bedrockRegionPrefixRegex mirrors the region-prefix check in core/providers/bedrock
// (parseBedrockRegionAndModel) so the pricing path can recognise a "<region>/<model>"
// wire model without importing the provider package.
var bedrockRegionPrefixRegex = regexp.MustCompile(`^[a-z]{2,3}(?:-[a-z]+)+-\d+$`)

// regionPrefixedCandidate returns "<region>/<candidate>" when candidate does not already
// carry an AWS region prefix, the candidate itself when it carries the request's region
// as its prefix, and "" when it carries some other region's prefix (that candidate is
// left to the bare fallback). Bedrock pricing rows are stored either as bare model
// names (US) or as "<region>/<model>" (regional, e.g. us-gov-west-1), and the bare
// lookup must never win over a regional row for a regional run.
func regionPrefixedCandidate(candidate, region string) string {
	if region == "" || candidate == "" {
		return ""
	}
	if idx := strings.IndexByte(candidate, '/'); idx > 0 && bedrockRegionPrefixRegex.MatchString(candidate[:idx]) {
		// The candidate already carries an AWS region prefix — a regional row.
		// Probe it unchanged only when that prefix is the request's region: a
		// candidate pinned to some other region must not satisfy the regional
		// pass, or a request whose own region has no row would take that other
		// region's rate instead of falling back to the bare lookup.
		if candidate[:idx] == region {
			return candidate
		}
		return ""
	}
	return region + "/" + candidate
}

// ---------------------------------------------------------------------------
// Pricing resolution
// ---------------------------------------------------------------------------

// resolvePricing resolves the pricing entry for a request directly from the
// RoutingInfo populated on the response/error by core.bifrost at request time.
//
// Lookup precedence — ServerSideFallbackModel → AliasModelName → AliasModelID →
// ModelName. Each non-empty candidate is tried against the base catalog in
// order; the first hit wins.
//
//   - ServerSideFallbackModel is the model that produced the response when the
//     provider swapped models inside one call (Anthropic server-side fallback).
//     Ranked first: the tokens being priced are its own. Nil on ordinary responses.
//   - AliasModelName (RoutingInfo.ResolvedKeyAlias.ModelName) is the canonical
//     model name the admin tagged on the matched alias. Catches the
//     opaque-deployment-ID case where the wire model wouldn't hit the catalog
//     on its own.
//   - AliasModelID (RoutingInfo.ResolvedKeyAlias.ModelID) is the wire model
//     when an alias matched. nil/empty otherwise.
//   - ModelName (RoutingInfo.Model) is the model string the caller sent — the
//     alias key when an alias matched, or the raw user input when none did.
//
// Overrides are applied keyed by the wire model (ServerSideFallbackModel when the
// provider handed off mid-call, else AliasModelID when an alias matched, otherwise
// ModelName) so per-deployment override pricing stays addressable in either flow.
// A fallback-served turn keys on the serving model so base rates and overrides
// agree: an override negotiated for the model that actually ran is the one that
// applies.
func (s *Store) resolvePricing(routingInfo schemas.RoutingInfo, requestType schemas.RequestType, scopes LookupScopes) *configstoreTables.TableModelPricing {
	provider := string(routingInfo.Provider)
	catalogProvider := normalizeProvider(provider)
	var aliasModelID, aliasModelName string
	if rka := routingInfo.ResolvedKeyAlias; rka != nil {
		aliasModelID = rka.ModelID
		if rka.ModelName != nil {
			aliasModelName = *rka.ModelName
		}
	}
	var serverSideFallbackModel string
	if routingInfo.ServerSideFallbackModel != nil {
		serverSideFallbackModel = *routingInfo.ServerSideFallbackModel
	}
	overrideKey := serverSideFallbackModel
	if overrideKey == "" {
		overrideKey = aliasModelID
	}
	if overrideKey == "" {
		overrideKey = routingInfo.Model
	}
	s.logger.Debug("looking up pricing for wire model %s and provider %s of request type %s", overrideKey, provider, normalizeRequestType(requestType))

	if scopes.Provider == "" {
		scopes.Provider = provider
	}

	// Bedrock regional pricing: check every candidate against the regional row
	// before the bare loop so a regional row from a later candidate wins over a
	// bare row from an earlier one. The bare lookup still runs as the fallback
	// when no regional row exists.
	if catalogProvider == string(schemas.Bedrock) && scopes.Region != "" {
		for _, candidate := range []string{serverSideFallbackModel, aliasModelName, aliasModelID, routingInfo.Model} {
			if candidate == "" {
				continue
			}
			if regional := regionPrefixedCandidate(candidate, scopes.Region); regional != "" {
				base, exists := s.getBasePricing(regional, catalogProvider, requestType)
				if exists && base != nil {
					result, _ := s.applyPricingOverrides(overrideKey, requestType, *base, scopes)
					return &result
				}
				s.logger.Debug("pricing not found for regional candidate %s, trying next candidate", regional)
			}
		}
	}

	for _, candidate := range []string{serverSideFallbackModel, aliasModelName, aliasModelID, routingInfo.Model} {
		if candidate == "" {
			continue
		}
		base, exists := s.getBasePricing(candidate, catalogProvider, requestType)
		if exists && base != nil {
			result, _ := s.applyPricingOverrides(overrideKey, requestType, *base, scopes)
			return &result
		}
		s.logger.Debug("pricing not found for %s, trying next candidate", candidate)
	}

	// No base catalog entry found; still try overrides in case the user defined
	// override-only pricing for a model not in the built-in catalog.
	s.logger.Debug("pricing not found for any candidate (provider %s), trying override-only pricing keyed by %s", provider, overrideKey)
	result, applied := s.applyPricingOverrides(overrideKey, requestType, configstoreTables.TableModelPricing{}, scopes)
	if applied {
		return &result
	}
	s.logger.Debug("no pricing found for wire model %s and provider %s, skipping cost calculation", overrideKey, provider)
	return nil
}

// getBasePricing looks up catalog pricing for the given model, provider, and request type.
// It applies a provider-specific fallback chain when an exact match is not found:
//
//   - All lookups: makeKeyNormalized lowercases the key, so the model name matches in any casing.
//   - Gemini: retries under the "vertex" provider, then falls back to the counterpart chat/responses mode.
//   - Vertex: strips the "provider/model" prefix and retries, then falls back to the counterpart chat/responses mode.
//   - Bedrock: prepends the vendor namespace ("anthropic.", "openai.", "google.", "xai.") inferred from the model family, then falls back to the counterpart chat/responses mode.
//   - Bedrock Mantle: folded onto the "bedrock" provider up front (datasheet rows for all Bedrock variants are stored there), so it shares every Bedrock fallback.
//   - All providers: chat and responses requests retry in each other's mode, since a model served over both APIs often has a datasheet row under only one of them.
//   - All providers: decision requests retry in chat mode, since a decision served natively or by emulation is priced from the model's chat row.
//   - All providers: for ImageEdit/ImageVariation requests, retries the lookup in image-generation mode.
//   - All providers: realtime requests prefer "realtime" rows before the responses/chat lookups; live requests retry in "realtime" mode.
//
// The method acquires a read lock for the duration of the lookup.
//
// Input:  model       — exact model name to look up.
//
//	provider    — provider identifier (e.g. "openai", "anthropic").
//	requestType — the request type used to derive the pricing mode.
//
// Output: TableModelPricing — the matched pricing row (zero value when not found).
//
//	bool              — true when a pricing entry was found, false otherwise.
func (s *Store) getBasePricing(model, provider string, requestType schemas.RequestType) (*configstoreTables.TableModelPricing, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	mode := normalizeRequestType(requestType)
	fallbackMode, hasFallbackMode := chatResponsesFallbackMode(requestType)

	// Datasheet rows for all Bedrock variants are stored under the "bedrock"
	// provider (normalizeProvider folds bedrock_* onto "bedrock"), so
	// bedrock_mantle lookups run entirely against "bedrock".
	if provider == string(schemas.BedrockMantle) {
		provider = string(schemas.Bedrock)
	}

	// Realtime voice rates take precedence over responses/chat rates for the
	// same model. Retain those existing lookups when no realtime row exists.
	if requestType == schemas.RealtimeRequest {
		if pricing, ok := s.pricingData.Get(makeKeyNormalized(model, provider, "realtime")); ok {
			return &pricing, true
		}
	}

	pricing, ok := s.pricingData.Get(makeKeyNormalized(model, provider, mode))
	if ok {
		return &pricing, true
	}

	// Lookup in vertex if gemini not found
	if provider == string(schemas.Gemini) {
		s.logger.Debug("primary lookup failed, trying vertex provider for the same model")
		pricing, ok = s.pricingData.Get(makeKeyNormalized(model, "vertex", mode))
		if ok {
			return &pricing, true
		}

		// Lookup in the counterpart chat/responses mode if this model's row is filed under the other one
		if hasFallbackMode {
			s.logger.Debug("secondary lookup failed, trying vertex provider for the same model in %s mode", fallbackMode)
			pricing, ok = s.pricingData.Get(makeKeyNormalized(model, "vertex", fallbackMode))
			if ok {
				return &pricing, true
			}
		}
	}

	if provider == string(schemas.Vertex) {
		// Vertex models can be of the form "provider/model", so try to lookup the model without the provider prefix and keep the original provider
		if strings.Contains(model, "/") {
			modelWithoutProvider := strings.SplitN(model, "/", 2)[1]
			s.logger.Debug("primary lookup failed, trying vertex provider for the same model with provider/model format %s", modelWithoutProvider)
			pricing, ok = s.pricingData.Get(makeKeyNormalized(modelWithoutProvider, "vertex", mode))
			if ok {
				return &pricing, true
			}

			// Lookup in the counterpart chat/responses mode if this model's row is filed under the other one
			if hasFallbackMode {
				s.logger.Debug("secondary lookup failed, trying vertex provider for the same model in %s mode", fallbackMode)
				pricing, ok = s.pricingData.Get(makeKeyNormalized(modelWithoutProvider, "vertex", fallbackMode))
				if ok {
					return &pricing, true
				}
			}
		}
	}

	if provider == string(schemas.Bedrock) {
		// Bedrock model IDs carry a vendor namespace ("anthropic.claude-*",
		// "openai.gpt-oss-*", "google.gemma-*", "xai.grok-*"). When the caller
		// sends the bare model name, retry with the namespace inferred from
		// the model family. The family predicates match lowercase substrings,
		// so detect on the lowercased name.
		//
		// A regional wire model ("<region>/<model>") is looked up the same way
		// with the region prefix preserved: the vendor namespace is inferred
		// from the model portion only, so a GovCloud row is reached as
		// "<region>/<vendor>.<model>" without the region getting mangled into
		// the model portion.
		regionPrefix := ""
		lookupModel := model
		if idx := strings.IndexByte(model, '/'); idx > 0 && bedrockRegionPrefixRegex.MatchString(model[:idx]) {
			regionPrefix = model[:idx]
			lookupModel = model[idx+1:]
		}
		family := strings.ToLower(lookupModel)
		var vendorPrefix string
		switch {
		case !strings.Contains(family, "anthropic.") && schemas.IsAnthropicModel(family):
			vendorPrefix = "anthropic."
		case !strings.Contains(family, "openai.") && schemas.IsOpenAIModel(family):
			vendorPrefix = "openai."
		case !strings.Contains(family, "google.") && (schemas.IsGemmaModel(family) || schemas.IsGeminiModel(family)):
			vendorPrefix = "google."
		case !strings.Contains(family, "xai.") && schemas.IsGrokModel(family):
			vendorPrefix = "xai."
		}
		if vendorPrefix != "" {
			prefixed := vendorPrefix + lookupModel
			if regionPrefix != "" {
				prefixed = regionPrefix + "/" + prefixed
			}
			s.logger.Debug("primary lookup failed, trying with %s prefix for the same model", vendorPrefix)
			pricing, ok = s.pricingData.Get(makeKeyNormalized(prefixed, provider, mode))
			if ok {
				return &pricing, true
			}

			// Lookup in the counterpart chat/responses mode if this model's row is filed under the other one
			if hasFallbackMode {
				s.logger.Debug("secondary lookup failed, trying the same prefixed model in %s mode", fallbackMode)
				pricing, ok = s.pricingData.Get(makeKeyNormalized(prefixed, provider, fallbackMode))
				if ok {
					return &pricing, true
				}
			}
		}
	}

	// Lookup in the counterpart chat/responses mode if this model's row is filed under the other one
	if hasFallbackMode {
		s.logger.Debug("primary lookup failed, trying the same model in %s mode", fallbackMode)
		pricing, ok = s.pricingData.Get(makeKeyNormalized(model, provider, fallbackMode))
		if ok {
			return &pricing, true
		}
	}

	// The feed files GPT Live models under the Realtime API's mode.
	if requestType == schemas.LiveRequest {
		s.logger.Debug("primary lookup failed, trying realtime mode for the same voice model")
		pricing, ok = s.pricingData.Get(makeKeyNormalized(model, provider, "realtime"))
		if ok {
			return &pricing, true
		}
	}

	// Lookup in image generation if image edit not found
	if requestType == schemas.ImageEditRequest ||
		requestType == schemas.ImageEditStreamRequest ||
		requestType == schemas.ImageVariationRequest {
		s.logger.Debug("primary lookup failed, trying image generation provider for the same model")
		pricing, ok = s.pricingData.Get(makeKeyNormalized(model, provider, normalizeRequestType(schemas.ImageGenerationRequest)))
		if ok {
			return &pricing, true
		}
	}

	// An image model called over chat/responses (e.g. Gemini generateContent with no IMAGE modality) has only an image_generation row
	if hasFallbackMode && requestType != schemas.DecisionRequest {
		imageMode := normalizeRequestType(schemas.ImageGenerationRequest)
		s.logger.Debug("primary lookup failed, trying image generation mode for the same model")
		if pricing, ok = s.pricingData.Get(makeKeyNormalized(model, provider, imageMode)); ok {
			return &pricing, true
		}
		if provider == string(schemas.Gemini) {
			if pricing, ok = s.pricingData.Get(makeKeyNormalized(model, "vertex", imageMode)); ok {
				return &pricing, true
			}
		}
		// Vertex "publisher/model" form, matching the prefix strip above
		if provider == string(schemas.Vertex) && strings.Contains(model, "/") {
			if pricing, ok = s.pricingData.Get(makeKeyNormalized(strings.SplitN(model, "/", 2)[1], provider, imageMode)); ok {
				return &pricing, true
			}
		}
	}

	// Lookup fallback chain for container_create:
	// 1. Try chat mode for the same model (e.g. "container-1g" in chat mode)
	// 2. Try the base "container" model in chat mode (default rate when no memory-specific entry exists)
	if requestType == schemas.ContainerCreateRequest {
		s.logger.Debug("primary lookup failed, trying chat mode for container create pricing")
		pricing, ok = s.pricingData.Get(makeKeyNormalized(model, provider, normalizeRequestType(schemas.ChatCompletionRequest)))
		if ok {
			return &pricing, true
		}
		if model != "container" {
			s.logger.Debug("memory-specific container pricing not found, falling back to base container entry")
			pricing, ok = s.pricingData.Get(makeKeyNormalized("container", provider, normalizeRequestType(schemas.ChatCompletionRequest)))
			if ok {
				return &pricing, true
			}
		}
	}

	return nil, false
}

// UpsertModelPricingAttributes writes the additional_attributes column for
// every pricing row that matches (model, provider), then reloads the pricing
// cache so the new values are immediately visible to list-models. Returns
// the number of rows updated (0 = no such pricing row, which callers must
// surface as a validation error). An empty/nil attrs map clears the column.
func (s *Store) UpsertModelPricingAttributes(ctx context.Context, model string, provider schemas.ModelProvider, attrs map[string]string) (int64, error) {
	if s.configStore == nil {
		return 0, fmt.Errorf("model catalog requires a config store")
	}
	rows, err := s.configStore.UpsertModelPricingAttributes(ctx, model, string(provider), attrs)
	if err != nil {
		return 0, err
	}
	if rows == 0 {
		return 0, nil
	}
	if err := s.LoadFromDB(ctx); err != nil {
		return rows, fmt.Errorf("failed to reload pricing cache after attribute write: %w", err)
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// Passthrough pricing helpers
// ---------------------------------------------------------------------------

// detectPassthroughRequestType maps a provider + stripped path to a RequestType.
func detectPassthroughRequestType(provider schemas.ModelProvider, path string) schemas.RequestType {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	path = strings.TrimRight(path, "/")
	switch provider {
	case schemas.OpenAI, schemas.Azure:
		switch {
		case strings.HasSuffix(path, "/chat/completions"):
			return schemas.ChatCompletionRequest
		case strings.HasSuffix(path, "/completions"):
			return schemas.TextCompletionRequest
		case strings.HasSuffix(path, "/embeddings"):
			return schemas.EmbeddingRequest
		case strings.HasSuffix(path, "/responses/compact"):
			return schemas.CompactionRequest
		case strings.HasSuffix(path, "/responses"):
			return schemas.ResponsesRequest
		case strings.HasSuffix(path, "/images/generations"):
			return schemas.ImageGenerationRequest
		case strings.HasSuffix(path, "/images/edits"):
			return schemas.ImageEditRequest
		case strings.HasSuffix(path, "/images/variations"):
			return schemas.ImageVariationRequest
		case strings.HasSuffix(path, "/audio/speech"):
			return schemas.SpeechRequest
		case strings.HasSuffix(path, "/audio/transcriptions"),
			strings.HasSuffix(path, "/audio/translations"):
			return schemas.TranscriptionRequest
		case strings.HasSuffix(path, "/containers"):
			return schemas.ContainerCreateRequest
		case strings.Contains(path, "/video"):
			return schemas.VideoGenerationRequest
		default:
			return schemas.ChatCompletionRequest
		}
	case schemas.Gemini, schemas.Vertex:
		// Interactions API paths carry no colon action suffix.
		if strings.Contains(path, "/interactions") {
			return schemas.ResponsesRequest
		}
		colonIdx := strings.LastIndexByte(path, ':')
		if colonIdx < 0 {
			return schemas.ChatCompletionRequest
		}
		switch path[colonIdx+1:] {
		case "generateContent", "streamGenerateContent":
			return schemas.ResponsesRequest
		case "embedContent", "batchEmbedContents":
			return schemas.EmbeddingRequest
		case "generateImages":
			return schemas.ImageGenerationRequest
		case "predict":
			return schemas.EmbeddingRequest
		case "predictLongRunning":
			return schemas.VideoGenerationRequest
		default:
			return schemas.ChatCompletionRequest
		}
	case schemas.Anthropic:
		switch {
		case strings.HasSuffix(path, "/messages"):
			return schemas.ResponsesRequest
		case strings.HasSuffix(path, "/complete"):
			return schemas.TextCompletionRequest
		default:
			return schemas.ResponsesRequest
		}
	default:
		return schemas.ChatCompletionRequest
	}
}

// inferPassthroughRequestType determines the request type from usage fields (primary)
// and falls back to path detection for text/embedding/responses where LLMUsage is ambiguous.
func inferPassthroughRequestType(provider schemas.ModelProvider, path string, su *schemas.BifrostPassthroughUsage) schemas.RequestType {
	if su != nil {
		if su.ContainerIdentifier != "" {
			return schemas.ContainerCreateRequest
		}
		if su.ImageUsage != nil {
			return schemas.ImageGenerationRequest
		}
		if su.AudioInputChars > 0 {
			return schemas.SpeechRequest
		}
		if su.AudioTokenDetails != nil || su.AudioSeconds != nil {
			return schemas.TranscriptionRequest
		}
		if su.VideoSeconds != nil {
			return schemas.VideoGenerationRequest
		}
	}
	return detectPassthroughRequestType(provider, path)
}

// passthroughUsageToCostInput converts BifrostPassthroughUsage into costInput.
func passthroughUsageToCostInput(su *schemas.BifrostPassthroughUsage) costInput {
	var input costInput
	if su.LLMUsage != nil {
		input.usage = su.LLMUsage
	}
	input.tier = tierFromResponse(su.ServiceTier, su.Speed, su.InferenceGeo)
	if su.ImageUsage != nil {
		input.imageUsage = su.ImageUsage
		input.imageSize = su.ImageSize
		input.imageQuality = su.ImageQuality
	}
	if su.AudioInputChars > 0 {
		input.audioTextInputChars = su.AudioInputChars
	}
	if su.AudioSeconds != nil {
		seconds := float64(*su.AudioSeconds)
		input.audioSeconds = &seconds
	}
	if su.AudioTokenDetails != nil {
		input.audioTokenDetails = su.AudioTokenDetails
	}
	if su.VideoSeconds != nil {
		input.videoSeconds = su.VideoSeconds
	}
	if su.ContainerIdentifier != "" {
		input.containerIdentifierString = su.ContainerIdentifier
	}
	// Provider-reported exact cost wins over datasheet estimation; attach it to usage.Cost so the
	// provider-cost short-circuit in computeCost returns it verbatim. input.usage may alias the
	// caller's su.LLMUsage, so copy before assigning Cost to preserve the pure-read invariant (see
	// the DeepCopy in the ImageGenerationResponse branch above).
	if su.Cost != nil {
		if input.usage == nil {
			input.usage = &schemas.BifrostLLMUsage{Cost: su.Cost}
		} else {
			usageCopy := *input.usage
			usageCopy.Cost = su.Cost
			input.usage = &usageCopy
		}
	}
	return input
}

// ---------------------------------------------------------------------------
// Time-of-day (peak / off-peak) pricing
// ---------------------------------------------------------------------------

// peakHoursLocations caches resolved IANA locations. time.LoadLocation hits the
// filesystem (or the embedded tzdata) on every call, which is far too expensive
// to repeat per priced request. A nil value memoizes a failed lookup so a bad
// timezone string is not retried forever.
var peakHoursLocations sync.Map // string -> *time.Location

// peakHoursLocation resolves a schedule's timezone. An empty name means UTC.
// An unknown name returns nil, which callers must treat as "cannot evaluate".
func peakHoursLocation(name string) *time.Location {
	if name == "" {
		return time.UTC
	}
	if cached, ok := peakHoursLocations.Load(name); ok {
		loc, _ := cached.(*time.Location)
		return loc
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		peakHoursLocations.Store(name, (*time.Location)(nil))
		return nil
	}
	peakHoursLocations.Store(name, loc)
	return loc
}

// parseClockMinutes parses an "HH:MM" wall-clock string into minutes since
// midnight. Returns false for anything malformed or out of range. "24:00" is
// accepted as an end-of-day marker so a window can span a full day.
func parseClockMinutes(v string) (int, bool) {
	hh, mm, ok := strings.Cut(v, ":")
	if !ok {
		return 0, false
	}
	h, err := strconv.Atoi(hh)
	if err != nil || h < 0 || h > 24 {
		return 0, false
	}
	m, err := strconv.Atoi(mm)
	if err != nil || m < 0 || m > 59 {
		return 0, false
	}
	if h == 24 && m != 0 {
		return 0, false
	}
	return h*60 + m, true
}

// isWithinPeakWindows reports whether at falls inside any window of sched, and
// whether the schedule could be evaluated at all. A schedule that cannot be
// evaluated — no windows, unknown timezone, every window malformed — returns
// ok=false, and callers bill at peak. That direction matters: base rates are
// the peak (higher) prices, so failing closed over-bills rather than handing
// out a discount that was never configured.
func isWithinPeakWindows(sched *PeakHoursSchedule, at time.Time) (peak bool, ok bool) {
	if sched == nil || len(sched.Windows) == 0 {
		return false, false
	}
	loc := peakHoursLocation(sched.Timezone)
	if loc == nil {
		return false, false
	}

	local := at.In(loc)
	weekday := int(local.Weekday())
	minutes := local.Hour()*60 + local.Minute()

	// A window that wraps past midnight is also matched against the previous
	// day: 22:00-02:00 on Monday still covers Tuesday 01:00.
	prevWeekday := (weekday + 6) % 7
	prevMinutes := minutes + 24*60

	valid := false
	for _, w := range sched.Windows {
		start, startOK := parseClockMinutes(w.Start)
		end, endOK := parseClockMinutes(w.End)
		if !startOK || !endOK || len(w.Days) == 0 {
			continue
		}
		wrapped := end <= start
		if wrapped {
			end += 24 * 60
		}

		for _, d := range w.Days {
			if d < 0 || d > 6 {
				continue
			}
			// Only a weekday inside 0..6 makes the window usable. Marking the
			// schedule valid before this point let a window whose every Days
			// entry is out of range (say []int{7}) report "evaluated, not
			// peak", which hands out the off-peak discount on garbage input.
			// Base rates are the peak prices, so an unusable schedule has to
			// bill at peak.
			valid = true
			// Half-open [start, end): a window ending at 04:00 does not cover
			// 04:00:00 itself, so adjacent windows never double-count.
			if d == weekday && minutes >= start && minutes < end {
				return true, true
			}
			if wrapped && d == prevWeekday && prevMinutes >= start && prevMinutes < end {
				return true, true
			}
		}
	}
	if !valid {
		return false, false
	}
	return false, true
}

// offPeakMultiplier returns the multiplier to scale usage-based costs by when
// at falls outside pricing's declared peak windows, and whether a discount
// applies at all.
//
// Both off_peak_cost_multiplier and peak_hours must be present: a multiplier
// with no schedule has no way to know when to apply, and a schedule with no
// multiplier has nothing to apply. Either alone bills at peak. A multiplier
// outside (0, 1] is rejected for the same reason — every base rate on the row
// is the peak price, so a discount can only ever scale downward, and a bogus
// value must not silently zero out or inflate a bill.
//
// A zero at means the caller never learned the request's start time; fall back
// to the wall clock rather than mispricing everything as peak.
func offPeakMultiplier(pricing *configstoreTables.TableModelPricing, at time.Time) (float64, bool) {
	if pricing == nil || pricing.OffPeakCostMultiplier == nil || pricing.PeakHours == nil {
		return 0, false
	}
	m := *pricing.OffPeakCostMultiplier
	if !(m > 0 && m <= 1) {
		return 0, false
	}
	if at.IsZero() {
		at = time.Now()
	}
	peak, ok := isWithinPeakWindows(pricing.PeakHours, at)
	if !ok || peak {
		return 0, false
	}
	return m, true
}

// scaleUsageCost multiplies every usage-based charge on cost by m, in place.
//
// RequestCost and SearchQueriesCost are deliberately excluded: they are flat
// per-request and per-query fees rather than usage categories, matching how the
// inference_geo multiplier in computeTextCost already treats the search fee.
// AdditionalCost is excluded too — guardrail and MCP sidecar costs are priced
// through their own computeCostFromInput call and are discounted there on
// their own pricing rows.
func scaleUsageCost(cost *schemas.BifrostCost, m float64) {
	if cost == nil {
		return
	}

	if cost.InputCostDetails != nil {
		d := cost.InputCostDetails
		cost.InputCost -= d.RequestCost
		d.TextCost *= m
		d.AudioCost *= m
		d.ImageCost *= m
		d.CachedReadCost *= m
		d.CachedWriteCost *= m
		cost.InputCost *= m
		cost.InputCost += d.RequestCost
	} else {
		cost.InputCost *= m
	}

	if cost.OutputCostDetails != nil {
		d := cost.OutputCostDetails
		cost.OutputCost -= d.SearchQueriesCost
		d.TextCost *= m
		d.AudioCost *= m
		d.ImageCost *= m
		d.ReasoningCost *= m
		d.CitationCost *= m
		d.AvatarCost *= m
		cost.OutputCost *= m
		cost.OutputCost += d.SearchQueriesCost
	} else {
		cost.OutputCost *= m
	}

	// Recompute rather than scaling: TotalCost also carries AdditionalCost,
	// which is not discounted here.
	cost.TotalCost = cost.InputCost + cost.OutputCost + cost.AdditionalCost
}
