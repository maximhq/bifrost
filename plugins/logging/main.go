// Package logging provides a GORM-based logging plugin for Bifrost.
// This plugin stores comprehensive logs of all requests and responses with search,
// filter, and pagination capabilities.
package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/mcpcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/overhead"
	"github.com/maximhq/bifrost/framework/passthroughparse"
	"github.com/maximhq/bifrost/framework/streaming"
)

const (
	PluginName = "logging"
)

// LogOperation represents the type of logging operation
type LogOperation string

const (
	LogOperationCreate       LogOperation = "create"
	LogOperationUpdate       LogOperation = "update"
	LogOperationStreamUpdate LogOperation = "stream_update"
)

// UpdateLogData contains data for log entry updates
type UpdateLogData struct {
	Status                 string
	TokenUsage             *schemas.BifrostLLMUsage
	Cost                   *float64        // Cost in dollars from pricing plugin
	ListModelsOutput       []schemas.Model // For list models requests
	ChatOutput             *schemas.ChatMessage
	ResponsesOutput        []schemas.ResponsesMessage
	EmbeddingOutput        []schemas.EmbeddingData
	RerankOutput           []schemas.RerankResult
	OCROutput              *schemas.BifrostOCRResponse // For OCR responses
	ErrorDetails           *schemas.BifrostError
	SpeechOutput           *schemas.BifrostSpeechResponse          // For non-streaming speech responses
	TranscriptionOutput    *schemas.BifrostTranscriptionResponse   // For non-streaming transcription responses
	ImageGenerationOutput  *schemas.BifrostImageGenerationResponse // For non-streaming image generation responses
	VideoGenerationOutput  *schemas.BifrostVideoGenerationResponse // For non-streaming video generation responses
	VideoRetrieveOutput    *schemas.BifrostVideoGenerationResponse // For non-streaming video retrieve responses
	VideoDownloadOutput    *schemas.BifrostVideoDownloadResponse   // For non-streaming video download responses
	VideoListOutput        *schemas.BifrostVideoListResponse       // For non-streaming video list responses
	VideoDeleteOutput      *schemas.BifrostVideoDeleteResponse     // For non-streaming video delete responses
	RawRequest             any
	RawResponse            any
	IsLargePayloadRequest  bool // When true, RawRequest is a truncated preview string (skip sonic.Marshal)
	IsLargePayloadResponse bool // When true, RawResponse is a truncated preview string (skip sonic.Marshal)
}

// applyLargePayloadPreviews reads large payload/response preview strings from context
// and overrides RawRequest/RawResponse on updateData for truncated logging.
func applyLargePayloadPreviews(ctx *schemas.BifrostContext, updateData *UpdateLogData) {
	if isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
		if preview, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadRequestPreview).(string); ok && preview != "" {
			updateData.RawRequest = preview
			updateData.IsLargePayloadRequest = true
		}
	}
	if isLargeResponse, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool); ok && isLargeResponse {
		if preview, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadResponsePreview).(string); ok && preview != "" {
			updateData.RawResponse = preview
			updateData.IsLargePayloadResponse = true
		}
	}
}

// applyLargePayloadPreviewsToEntry applies the large payload preview values from
// the context to the log entry, if they are available and content logging is enabled.
func applyLargePayloadPreviewsToEntry(ctx *schemas.BifrostContext, entry *logstore.Log, contentLoggingEnabled bool) {
	if ctx == nil || entry == nil {
		return
	}

	updateData := &UpdateLogData{}
	applyLargePayloadPreviews(ctx, updateData)
	shouldStoreRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
	// raw_request_response_mode errors_only: a successful request stores no raw payload,
	// including one captured because the request asked for it back.
	if shouldStoreRaw && entry.Status == logStatusSuccess {
		if errorsOnly, _ := ctx.Value(schemas.BifrostContextKeyCaptureRawErrorsOnly).(bool); errorsOnly {
			entry.RawRequest, entry.RawResponse = "", ""
			shouldStoreRaw = false
		}
	}

	if updateData.IsLargePayloadRequest {
		entry.IsLargePayloadRequest = true
		if shouldStoreRaw && contentLoggingEnabled {
			if preview, ok := updateData.RawRequest.(string); ok {
				entry.RawRequest = preview
			}
		}
	}
	if updateData.IsLargePayloadResponse {
		entry.IsLargePayloadResponse = true
		if shouldStoreRaw && contentLoggingEnabled {
			if preview, ok := updateData.RawResponse.(string); ok {
				entry.RawResponse = preview
			}
		}
	}
}

// redactionDataForLogging returns an owned request snapshot for asynchronous log writers.
func redactionDataForLogging(ctx *schemas.BifrostContext, contentLoggingEnabled bool) *schemas.RedactionData {
	if ctx == nil || !contentLoggingEnabled {
		return nil
	}
	if data, ok := schemas.RedactionDataFromContext(ctx); ok {
		snapshot := data.Clone()
		return &snapshot
	}
	return nil
}

// attachLogRedactionData copies guardrail redaction data into an LLM log entry.
func attachLogRedactionData(ctx *schemas.BifrostContext, entry *logstore.Log, contentLoggingEnabled bool) {
	if entry == nil {
		return
	}
	if snapshot := redactionDataForLogging(ctx, contentLoggingEnabled); snapshot != nil {
		entry.RedactionData = snapshot
	}
}

// attachMCPLogRedactionData copies guardrail redaction data into an MCP tool log entry.
func attachMCPLogRedactionData(ctx *schemas.BifrostContext, entry *logstore.MCPToolLog, contentLoggingEnabled bool) {
	if entry == nil {
		return
	}
	if snapshot := redactionDataForLogging(ctx, contentLoggingEnabled); snapshot != nil {
		entry.RedactionData = snapshot
	}
}

// sanitizeErrorForLogging returns a shallow copy of err with ExtraFields.RawRequest and
// RawResponse cleared when raw-byte persistence is disabled, preventing raw bytes from
// leaking into the store via JSON serialization.
//
// Every assignment to ErrorDetailsParsed (Log and MCPToolLog alike) must go through this
// function: logstore's SerializeFields, which runs on every write path (BeforeCreate hook,
// hybrid store, rdb batch writes), serializes ErrorDetailsParsed into the error_details
// column and overwrites anything a caller put in ErrorDetails. Callers set only the
// sanitized ErrorDetailsParsed and leave the string serialization to SerializeFields.
func sanitizeErrorForLogging(err *schemas.BifrostError, contentLoggingEnabled, shouldStoreRaw bool) *schemas.BifrostError {
	if err == nil {
		return nil
	}
	if contentLoggingEnabled && shouldStoreRaw {
		return err
	}
	cloned := *err
	cloned.ExtraFields.RawRequest = nil
	cloned.ExtraFields.RawResponse = nil
	// Provider and model names can point into the decoded request body, and the
	// error's fields into the provider's error body: copy them, so the logged
	// error keeps neither body alive.
	extra := &cloned.ExtraFields
	extra.Provider = schemas.ModelProvider(strings.Clone(string(extra.Provider)))
	extra.OriginalModelRequested = strings.Clone(extra.OriginalModelRequested)
	extra.ResolvedModelUsed = strings.Clone(extra.ResolvedModelUsed)
	routing := &extra.RoutingInfo
	routing.Provider = schemas.ModelProvider(strings.Clone(string(routing.Provider)))
	routing.Model = strings.Clone(routing.Model)
	routing.RequestedProvider = schemas.ModelProvider(strings.Clone(string(routing.RequestedProvider)))
	routing.RequestedModel = strings.Clone(routing.RequestedModel)
	if routing.PrimaryProvider != nil {
		primary := schemas.ModelProvider(strings.Clone(string(*routing.PrimaryProvider)))
		routing.PrimaryProvider = &primary
	}
	routing.PrimaryModel = ownedString(routing.PrimaryModel, nil)
	routing.ServerSideFallbackModel = ownedString(routing.ServerSideFallbackModel, nil)
	extra.BilledUsage = ownUsageStrings(extra.BilledUsage.DeepCopy())
	// The MCP names are not serialized; the agent name and the fallback
	// attempts are, and can point into the request or provider bodies.
	extra.MCPToolName, extra.MCPClientName = "", ""
	extra.NativeErrorResponse = nil // the provider's body, kept on the original for the transport
	extra.A2AAgentName = strings.Clone(extra.A2AAgentName)
	if len(extra.FallbackAttempts) > 0 {
		attempts := make([]schemas.FallbackAttempt, len(extra.FallbackAttempts))
		for i, a := range extra.FallbackAttempts {
			a.Provider, a.Model = schemas.ModelProvider(strings.Clone(string(a.Provider))), strings.Clone(a.Model)
			a.Type, a.Message = strings.Clone(a.Type), strings.Clone(a.Message)
			attempts[i] = a
		}
		extra.FallbackAttempts = attempts
	}
	// The error's own fields are decoded from the provider's error body.
	cloned.Type, cloned.EventID = ownedString(err.Type, nil), ownedString(err.EventID, nil)
	if e := cloned.Error; e != nil {
		owned := *e
		owned.Type, owned.Code, owned.EventID = ownedString(e.Type, nil), ownedString(e.Code, nil), ownedString(e.EventID, nil)
		owned.Message = strings.Clone(e.Message)
		switch param := e.Param.(type) {
		case string:
			owned.Param = strings.Clone(param)
		case *string:
			owned.Param = ownedString(param, nil)
		}
		cloned.Error = &owned
	}
	return &cloned
}

// contentPolicy is the resolved per-request content handling decision.
type contentPolicy struct {
	// storeContent: content (messages, params, tool results) is populated on
	// the log entry and persisted.
	storeContent bool
	// hidden: the entry is stamped ContentHidden — the hybrid store keeps the
	// DB row content-free and the payload is only retained in object storage,
	// never hydrated back on reads.
	hidden bool
}

// visible reports whether logged content is served back through the API/UI.
func (c contentPolicy) visible() bool { return c.storeContent && !c.hidden }

// resolveContentPolicy resolves content handling for this request. Three
// sources decide whether content logging is disabled, each overriding the one
// before it in both directions:
//  1. the static disable_content_logging client config;
//  2. the admin-configured content-logging layers stamped on the context
//     (business unit, team, user, then the credential tier of provider key,
//     virtual key and access profile), resolved top down by
//     schemas.ResolveAdminContentLogging. The virtual key's layer carries a
//     project's decision when the request is scoped to one, which overrides
//     the key's. A layer that inherits is absent, and when every layer
//     inherits the client config stands. Admin configuration, so it needs no
//     gate;
//  3. the x-bf-disable-content-logging header, honored only when
//     BifrostContextKeyAllowPerRequestStorageOverride is true in context (set
//     by ConvertToBifrostContext from allow_per_request_content_storage_override
//     config).
//
// What "disabled" means depends on retain_content_in_object_storage:
//   - off (default) → content is not persisted anywhere.
//   - on → content is offloaded to object storage as hidden: the DB row stays
//     content-free and reads never hydrate the payload back, but the object
//     store keeps the full payload. Requires an object-storage-backed log
//     store; degrades to not-persisted otherwise.
func (p *LoggerPlugin) resolveContentPolicy(ctx *schemas.BifrostContext) contentPolicy {
	settings := p.live.Singletons.ClientSettings.Get()
	disabled := settings.DisableContentLogging
	if ctx != nil {
		if adminDisabled, decided := schemas.ResolveAdminContentLogging(ctx); decided {
			disabled = adminDisabled
		}
		if perRequestAllowed, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool); perRequestAllowed {
			if override, ok := ctx.Value(schemas.BifrostContextKeyDisableContentLogging).(bool); ok {
				disabled = override
			}
		}
	}
	if !disabled {
		return contentPolicy{storeContent: true}
	}
	if settings.RetainContentInObjectStorage {
		if p.objectStorageEnabled {
			return contentPolicy{storeContent: true, hidden: true}
		}
		p.retainWarnOnce.Do(func() {
			p.logger.Warn("retain_content_in_object_storage is enabled but the log store has no object storage configured; content-disabled requests are dropped entirely")
		})
	}
	return contentPolicy{}
}

// contentLoggingEnabled returns true if content (messages, params, tool results) should be
// recorded on the log entry for this request.
func (p *LoggerPlugin) contentLoggingEnabled(ctx *schemas.BifrostContext) bool {
	return p.resolveContentPolicy(ctx).storeContent
}

// dropCapturedInput removes everything PreLLMHook captured from the request. PreLLMHook decides
// with the policy as the context stood then; on the passthrough path, and for a request that names
// a project, governance stamps the key's or project's decision only after ours has run, so the
// final policy in PostLLMHook can be stricter than the one the inputs were captured under.
func dropCapturedInput(entry *logstore.Log) {
	if entry == nil {
		return
	}
	entry.InputHistoryParsed = nil
	entry.ResponsesInputHistoryParsed = nil
	entry.ParamsParsed = nil
	entry.ToolsParsed = nil
	entry.SpeechInputParsed = nil
	entry.TranscriptionInputParsed = nil
	entry.OCRInputParsed = nil
	entry.EmbeddingInputParsed = nil
	entry.ImageGenerationInputParsed = nil
	entry.ImageEditInputParsed = nil
	entry.ImageVariationInputParsed = nil
	entry.VideoGenerationInputParsed = nil
	entry.VideoEditInputParsed = nil
	entry.PassthroughRequestBody = ""
}

// contentDecisionScope says which layers can still be stamped after a pre-hook runs.
type contentDecisionScope int

const (
	// contentScopeMCP: only the caller's layers, which governance stamps in its own pre-hook. MCP
	// calls and relays use it, since neither picks a provider key.
	contentScopeMCP contentDecisionScope = iota
	// contentScopeLLM: the caller's layers, plus the provider key, which core picks after every
	// PreLLMHook.
	contentScopeLLM
)

// contentDecisionPending reports whether a layer stamped after our pre-hook could still change this
// request's content decision, so whatever the pre-hook captures is provisional and the post-hook's
// final policy keeps or drops it.
//
//   - An allowed x-bf-disable-content-logging header outranks every layer, so nothing stamped later
//     can change the decision.
//   - The caller's layers (business unit, team, user, virtual key, access profile) are pending while
//     the request presented a caller, or named a project, that governance has not marked resolved
//     yet. A project governance admits overrides the virtual key's decision, and governance admits it
//     while it resolves the caller, so the same marker ends both waits.
//   - On the LLM path the provider key is pending unless a layer already stamped leaves it nothing to
//     change (a higher tier decided, or a peer in its tier already turned content off).
func contentDecisionPending(ctx *schemas.BifrostContext, scope contentDecisionScope) bool {
	if ctx == nil {
		return false
	}
	if perRequestAllowed, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool); perRequestAllowed {
		if _, ok := ctx.Value(schemas.BifrostContextKeyDisableContentLogging).(bool); ok {
			return false
		}
	}
	if !schemas.CallerContentLoggingResolved(ctx) && (callerPresented(ctx) || projectNamed(ctx)) {
		return true
	}
	if scope == contentScopeLLM {
		return schemas.ContentLoggingLayerCanChange(ctx, schemas.BifrostContextKeyProviderKeyDisableContentLogging)
	}
	return false
}

// projectNamed reports whether the request named a project that its settled identity does not carry
// yet. The project is read off the request headers the way the governance funnel reads it, so a header
// that arrived empty still counts as having named one.
func projectNamed(ctx *schemas.BifrostContext) bool {
	if grant := ctx.Grant(); grant != nil {
		if identity := grant.Identity(); identity != nil && identity.Project() != nil {
			return false
		}
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	for _, header := range []string{schemas.HeaderGovernanceProjectID, schemas.HeaderGovernanceProjectName} {
		if _, named := headers[header]; named {
			return true
		}
	}
	return false
}

// callerPresented reports whether the request presented a caller governance will resolve: any
// credential or user the transport settled on the identity, or, for a context nothing settled an
// identity on, a virtual key stamped on the context directly.
func callerPresented(ctx *schemas.BifrostContext) bool {
	if grant := ctx.Grant(); grant != nil {
		if identity := grant.Identity(); identity != nil {
			return identity.Credential().Kind != "" || identity.User() != nil
		}
	}
	presented, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	return presented != ""
}

// applyMCPGovernanceFieldsToEntry stamps MCP log ownership from the request context. Every dimension,
// id and name alike, is recorded by the entry itself so the inspect and ingest paths in enterprise
// stamp identically without repeating the field list.
func applyMCPGovernanceFieldsToEntry(ctx *schemas.BifrostContext, entry *logstore.MCPToolLog) {
	if ctx == nil || entry == nil {
		return
	}
	entry.ApplyGovernanceContext(ctx)
}

// responsesToolResultWithoutMedia is message with each image, file and audio block of its tool output
// replaced by a placeholder naming it; message itself is never mutated.
func responsesToolResultWithoutMedia(message *schemas.ResponsesMessage) *schemas.ResponsesMessage {
	if message.ResponsesToolMessage == nil || message.ResponsesToolMessage.Output == nil {
		return message
	}
	flattened, changed := schemas.FlattenResponsesToolResultMedia(message.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks)
	if !changed {
		return message
	}
	output := *message.ResponsesToolMessage.Output
	output.ResponsesFunctionToolCallOutputBlocks = flattened
	toolMessage := *message.ResponsesToolMessage
	toolMessage.Output = &output
	copied := *message
	copied.ResponsesToolMessage = &toolMessage
	return &copied
}

// resourceURIForLog is uri without its user info, query and fragment, where credentials ride. Commas
// are percent-encoded (the same URI) because the log filters split tool names on them.
func resourceURIForLog(uri string) string {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "[unparseable resource URI]"
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		parsed.User, parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = nil, "", false, "", ""
		uri = parsed.String()
	}
	return strings.ReplaceAll(uri, ",", "%2C")
}

func applyMCPCorrelationFieldsToEntry(ctx *schemas.BifrostContext, entry *logstore.MCPToolLog) {
	if ctx == nil || entry == nil {
		return
	}
	if sessionID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySessionID); sessionID != "" {
		entry.SessionID = &sessionID
	}
	if agentCorrelationID := requestHeaderFromContext(ctx, "x-bf-agent-correlation-id"); agentCorrelationID != "" {
		agentCorrelationID = clampString(agentCorrelationID, maxPersistedAgentCorrelationIDLen)
		entry.AgentCorrelationID = &agentCorrelationID
	}
}

// applyMCPRoundTrip records an MCP multi round-trip on entry: an input_required round's status and what it
// asked, the answers a retry carried (content-gated, like arguments), and round_trip_id, which every round
// of one gateway tool call shares (see mcp.CallRoundTripID).
func applyMCPRoundTrip(ctx *schemas.BifrostContext, entry *logstore.MCPToolLog, resp *schemas.BifrostMCPResponse, contentVisible bool) {
	if carried, _ := ctx.Value(schemas.BifrostContextKeyMCPRoundTripID).(string); carried != "" {
		entry.RoundTripID = &carried
	}
	if answers := mcp.InputResumptionForLog(ctx); answers != nil && contentVisible {
		setMCPLogMetadata(entry, "input_responses", answers)
	}
	if resp == nil {
		return
	}
	asked, ok := mcp.InputRequiredForLog(resp.ChatMessage)
	if !ok {
		return
	}
	entry.Status = logStatusInputRequired
	entry.ResultParsed = nil
	if asked == nil {
		setMCPLogMetadata(entry, "retry_later", true)
	} else if contentVisible {
		entry.ResultParsed = asked
	}
	if entry.RoundTripID == nil {
		id := mcp.CallRoundTripID(ctx)
		entry.RoundTripID = &id
	}
}

// applyMCPAppsMetadata marks an MCP call that involved MCP Apps: the caller hosts apps, the tool opens a
// ui:// resource or is app-only, or the caller used the server's own tool name (as an app's code does).
func applyMCPAppsMetadata(ctx *schemas.BifrostContext, entry *logstore.MCPToolLog) {
	if mcp.CallerDeclaresApps(ctx) {
		setMCPLogMetadata(entry, "mcp_apps", true)
	}
	if uri, _ := ctx.Value(schemas.BifrostContextKeyMCPToolUIResourceURI).(string); uri != "" {
		setMCPLogMetadata(entry, "ui_resource_uri", resourceURIForLog(uri))
	}
	if appOnly, _ := ctx.Value(schemas.BifrostContextKeyMCPToolAppOnly).(bool); appOnly {
		setMCPLogMetadata(entry, "app_only", true)
	}
	if name, _ := ctx.Value(schemas.BifrostContextKeyMCPRequestedToolName).(string); name != "" {
		setMCPLogMetadata(entry, "requested_name", name)
	}
}

func setMCPLogMetadata(entry *logstore.MCPToolLog, key string, value any) {
	if entry.MetadataParsed == nil {
		entry.MetadataParsed = map[string]interface{}{}
	}
	entry.MetadataParsed[key] = value
}

// scheduleDeferredUsageUpdate schedules a deferred usage update for the request.
// applyErrorBillingFromBilledUsage backfills a failed/cancelled request's log
// entry from the usage the provider already processed before the failure
// (carried on BifrostError.ExtraFields.BilledUsage). Token usage is only filled
// when stream accumulation didn't already capture it, but cost is (re)computed
// whenever it is still missing - independent of whether tokens were already
// parsed, since a streaming error can populate usage without a cost.
func (p *LoggerPlugin) applyErrorBillingFromBilledUsage(ctx *schemas.BifrostContext, entry *logstore.Log, billed *schemas.BifrostLLMUsage, requestType schemas.RequestType) {
	if billed == nil {
		return
	}
	if entry.TokenUsageParsed == nil || billed.Estimation != nil {
		entry.TokenUsageParsed = ownUsageStrings(billed.DeepCopy())
		p.dropIgnoredProviderCost(entry)
		entry.PromptTokens = billed.PromptTokens
		entry.CompletionTokens = billed.CompletionTokens
		entry.TotalTokens = billed.TotalTokens
	}
	if (entry.Cost == nil || billed.Estimation != nil) && p.pricingManager != nil {
		pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(entry.Provider))
		if bd := p.pricingManager.CalculateCostBreakdownForUsage(billed, schemas.ModelProvider(entry.Provider), entry.Model, requestType, pricingScopes); bd != nil && bd.TotalCost > 0 {
			total := bd.TotalCost
			entry.Cost = &total
			// Attach the breakdown to the stored usage so SerializeFields
			// denormalizes the input/output/additional split, not just the total.
			if entry.TokenUsageParsed != nil && entry.TokenUsageParsed.Cost == nil {
				entry.TokenUsageParsed.Cost = bd
			}
		}
	}
}

// guardrailMetadataForLog returns the request's guardrail metadata snapshot.
func guardrailMetadataForLog(ctx *schemas.BifrostContext, result *schemas.BifrostResponse) *schemas.BifrostGuardrailMetadata {
	if metadata, ok := schemas.GuardrailMetadataFromContext(ctx); ok {
		return metadata
	}
	if result == nil {
		return nil
	}
	return result.GetExtraFields().GuardrailDebug.Clone()
}

// routingMetadataForLog returns the request's routing-classification metadata
// snapshot — a semantic embed, LLM completion, decision-model call, or the embed plus
// its configured classifier fallback. Classification runs once in PreRequestHook,
// before any retry or fallback attempt, so the context snapshot is stable across every
// PostLLMHook call for this request; unlike applyInternalCallCosts, this is
// not gated to the initial attempt because it feeds display, not billing.
func routingMetadataForLog(ctx *schemas.BifrostContext, result *schemas.BifrostResponse) *schemas.BifrostRoutingMetadata {
	if metadata, ok := schemas.RoutingMetadataFromContext(ctx); ok {
		return metadata
	}
	if result == nil {
		return nil
	}
	return result.GetExtraFields().RoutingMetadata.Clone()
}

// applyInternalCallCosts adds sidecar costs when no response exists to carry them.
func (p *LoggerPlugin) applyInternalCallCosts(ctx *schemas.BifrostContext, entry *logstore.Log, guardrailMetadata *schemas.BifrostGuardrailMetadata) {
	if entry == nil || p.pricingManager == nil {
		return
	}
	pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(entry.Provider))
	var cacheCost, guardrailCost, routingCost float64
	if cacheMetadata, ok := schemas.CacheMetadataFromContext(ctx); ok {
		cacheCost = p.pricingManager.CalculateCacheEmbeddingCost(cacheMetadata, pricingScopes)
	}
	if guardrailMetadata != nil {
		guardrailCost = p.pricingManager.CalculateGuardrailCost(guardrailMetadata, pricingScopes)
	}
	if routingMetadata, ok := schemas.InitialAttemptRoutingMetadataFromContext(ctx); ok {
		for _, call := range routingMetadata.Calls {
			if call.CountTowardBudgets {
				routingCost += p.pricingManager.CalculateRoutingCallCost(call, pricingScopes)
			}
		}
	}
	cost := cacheCost + guardrailCost + routingCost
	if cost <= 0 {
		return
	}
	if entry.Cost == nil {
		entry.Cost = &cost
	} else {
		*entry.Cost += cost
	}

	// All three are additional-side sidecar costs. Merge onto the usage carrier's
	// breakdown when one exists (SerializeFields denormalizes from it); otherwise
	// write the additional_cost column directly. Don't synthesize a carrier: that
	// suppresses the deferred-usage watcher.
	sidecar := &schemas.BifrostCost{TotalCost: cost}
	if cacheCost > 0 || guardrailCost > 0 || routingCost > 0 {
		sidecar.AdditionalCost = cacheCost + guardrailCost + routingCost
		sidecar.AdditionalCostDetails = &schemas.AdditionalCostDetails{
			SemanticCacheCost: cacheCost,
			GuardrailCost:     guardrailCost,
			RoutingCost:       routingCost,
		}
	}
	if entry.TokenUsageParsed != nil {
		entry.TokenUsageParsed.Cost = entry.TokenUsageParsed.Cost.Add(sidecar)
	} else {
		entry.AdditionalCost += cacheCost + guardrailCost + routingCost
	}
}

const (
	// maxDeferredUsageWatchers caps goroutines parked waiting for trailing usage on
	// large-payload requests. Generous, because each one is idle on a channel receive;
	// it exists so a pathological burst cannot grow the goroutine set without limit.
	maxDeferredUsageWatchers = 2048
	// maxWriterQueueCapacity and maxWriterDeferredUsageConcurrency bound the two
	// WriterConfig values that Init passes straight to make() (writeQueue and
	// deferredUsageSem). Without an upper bound a fat-fingered config.json
	// allocates the channel at boot and takes the process down before it serves a
	// request, which is a confusing way to fail. They live here rather than beside
	// the Default* constants in framework/logstore because this plugin is their
	// only consumer: framework owns the WriterConfig shape and fills defaults, it
	// enforces nothing. Keeping them local also means the concurrency ceiling sits
	// next to maxDeferredUsageWatchers, the cap it is deliberately matched to.
	// Both are far above any real deployment: 100x the default queue, and a
	// concurrency ceiling equal to the parked-watcher cap it feeds.
	maxWriterQueueCapacity            = 1000000
	maxWriterDeferredUsageConcurrency = 2048
	// minWriterQueueMaxBytes and maxWriterQueueMaxBytes bound write_queue_max_bytes,
	// the limit on the charged bytes the writer owns: below 1 MiB a single
	// ordinary row would not fit, and 64 GiB is far above any pod.
	minWriterQueueMaxBytes int64 = 1 << 20
	maxWriterQueueMaxBytes int64 = 64 << 30
	// deferredUsageRetries / deferredUsageBackoff control how long we wait for the
	// batch writer to land the row before giving up. Backoff doubles per attempt:
	// 250ms, 500ms, 1s.
	deferredUsageRetries = 3
	deferredUsageBackoff = 250 * time.Millisecond
)

// deferredUsageDBTimeout is the single budget covering a deferred usage update's
// wait for the migration window, the presence lookups and the UPDATE. A var so
// tests can shrink it.
var deferredUsageDBTimeout = 10 * time.Second

// evictedPartialProbeTimeout bounds the IsLogEntryPresent probe PostLLMHook
// runs synchronously on the terminal no-pending path when no in-memory
// eviction marker exists. A store that stops answering must not hold the
// response; past the bound the hook falls through to the ordinary no-pending
// handling. A var so tests can shrink it.
var evictedPartialProbeTimeout = 2 * time.Second

// sleepCtx sleeps for d, returning false if the plugin context is cancelled first.
// Cleanup waits on p.wg, so an uncancellable sleep here delays shutdown.
func (p *LoggerPlugin) sleepCtx(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-p.ctx.Done():
		return false
	}
}

// jobAccountingTimeout bounds inline batch settlement on the /results response
// path so a stalled store or reporter cannot hang the caller. Anything that times
// out is not lost: the job stays due and the sweeper re-drives it.
const jobAccountingTimeout = 30 * time.Second

// batchRunnerID builds the ownership-fence identity for a batch accounting worker.
//
// Batch claims are fenced on this value, so it must differ between workers that
// could contend for the same job. SetClusterNodeID supplies a stable id in
// clustered deployments, but it is never called in OSS — so without the
// per-process fallback every replica sharing a database would present the same
// identity ("logging" / "batch-sweeper") and the fence would not tell them apart.
// A per-process id is the right granularity: the fence only needs to separate
// live workers, and a restarted process should not inherit its predecessor's
// claims — those are recovered through the staleness path instead.
func (p *LoggerPlugin) batchRunnerID(prefix string) string {
	return jobaccounting.RunnerID(prefix, p.ClusterNodeID())
}

// ClusterNodeID is the node id SetClusterNodeID set, "" in OSS.
func (p *LoggerPlugin) ClusterNodeID() string {
	nodeID, _ := p.clusterNodeID.Load().(string)
	return nodeID
}

func (p *LoggerPlugin) accountBatchResults(entry *logstore.Log, result *schemas.BifrostResponse, pricingScopes *modelcatalog.PricingLookupScopes) {
	if result == nil || result.BatchResultsResponse == nil || entry == nil || p.pricingManager == nil || p.batchStore == nil {
		return
	}
	batchResp := result.BatchResultsResponse
	if batchResp.BatchID == "" {
		return
	}

	// This runs inline on the /results response path, and settlement touches the
	// config store, the log store and the governance reporter. p.ctx is the
	// plugin's lifetime context and has no deadline, so any one of those stalling
	// would hang the caller's HTTP response indefinitely. Bound the whole
	// settlement instead; the sweeper re-drives anything that times out, since a
	// job left un-accounted stays due.
	ctx, cancel := context.WithTimeout(p.ctx, jobAccountingTimeout)
	defer cancel()

	claimedBy := p.batchRunnerID("logging")
	p.mu.Lock()
	usageReporter := p.batchUsageReporter
	p.mu.Unlock()

	summary, err := jobaccounting.AccountBatchResults(ctx, p.batchStore, p.store, p.pricingManager, jobaccounting.JobRequest{
		Provider:      schemas.ModelProvider(entry.Provider),
		ProviderJobID: batchResp.BatchID,
		FallbackModel: entry.Model,
		Job:           batchJobFromEntry(entry, batchResp.BatchID, entry.Model, string(batchResp.Endpoint), string(schemas.BatchStatusCompleted)),
		BaseLog:       entry,
		Emitter:       p,
		UsageReporter: usageReporter,
		ClaimedBy:     claimedBy,
		Scopes:        pricingScopes,
		Payload: jobaccounting.BatchPayload{
			Endpoint:    batchResp.Endpoint,
			Results:     batchResp.Results,
			ParseErrors: batchResp.ExtraFields.ParseErrors,
		},
	})
	if err != nil {
		p.logger.Warn("failed to account batch results for provider=%s batch_id=%s: %v", entry.Provider, batchResp.BatchID, err)
		return
	}
	if summary != nil && summary.Accounted {
		p.logger.Info("accounted batch results for provider=%s batch_id=%s cost=%f log_id=%s", entry.Provider, batchResp.BatchID, summary.Cost, summary.LogID)
	}
	attachBatchResultsDisplay(entry, batchResp, summary)
}

// accountVideoResults settles a video inline from a terminal retrieve the caller
// just fetched, rather than leaving it for the sweeper to fetch all over again.
//
// The retrieve row itself stays free — calculateBaseCost returns nil for
// VideoRetrieveRequest, so polling is never billed. This writes the job's own
// aggregate cost row instead, exactly once, under the same claim the sweeper uses.
func (p *LoggerPlugin) accountVideoResults(entry *logstore.Log, result *schemas.BifrostResponse, pricingScopes *modelcatalog.PricingLookupScopes) {
	if entry == nil || result == nil || p.pricingManager == nil || p.batchStore == nil {
		return
	}
	resp := result.VideoGenerationResponse
	if resp == nil || resp.ID == "" {
		return
	}

	// Bound the whole settlement: it touches the config store, the log store and the
	// governance reporter, and p.ctx has no deadline, so any one of them stalling
	// would hang the caller's HTTP response. The sweeper re-drives anything that
	// times out, since an un-accounted job stays due.
	ctx, cancel := context.WithTimeout(p.ctx, jobAccountingTimeout)
	defer cancel()

	p.mu.Lock()
	usageReporter := p.batchUsageReporter
	p.mu.Unlock()

	outcome, err := jobaccounting.AccountVideoJob(ctx, p.batchStore, p.store, p.pricingManager, jobaccounting.JobRequest{
		Provider:      schemas.ModelProvider(entry.Provider),
		ProviderJobID: resp.ID,
		FallbackModel: entry.Model,
		BaseLog:       entry,
		Emitter:       p,
		UsageReporter: usageReporter,
		ClaimedBy:     p.batchRunnerID("logging"),
		Scopes:        pricingScopes,
		Payload:       jobaccounting.VideoPayload{Response: resp},
	})
	if err != nil {
		p.logger.Warn("failed to account video results for provider=%s video_id=%s: %v", entry.Provider, resp.ID, err)
		return
	}
	if outcome != nil && outcome.Accounted {
		p.logger.Info("accounted video results for provider=%s video_id=%s cost=%f log_id=%s", entry.Provider, resp.ID, outcome.Cost, outcome.LogID)
	}
}

func attachBatchResultsDisplay(entry *logstore.Log, batchResp *schemas.BifrostBatchResultsResponse, summary *jobaccounting.Outcome) {
	debug := &schemas.BifrostBatchDebug{BatchID: strings.Clone(batchResp.BatchID)}
	if counts := schemas.BatchRequestCountsFromResults(batchResp.Results); !counts.IsZero() {
		debug.RequestCounts = &counts
	}
	if summary != nil {
		debug.Status = strings.Clone(summary.Status)
		if summary.Complete || len(summary.ModelBreakdowns) > 0 {
			accounting := &schemas.BatchAccountingDebug{
				ModelBreakdowns: summary.ModelBreakdowns,
				Incomplete:      !summary.Complete,
				Echo:            true,
			}
			if summary.Complete {
				cost := summary.Cost
				accounting.Cost = &cost
			}
			debug.Accounting = accounting
		}
	}
	if debug.IsZero() {
		return
	}
	entry.BatchDebugParsed = debug
}

func (p *LoggerPlugin) EmitAggregateLog(ctx context.Context, entry *logstore.Log) {
	p.makePostWriteCallback(nil)(entry)
	p.emitSettlementSpan(ctx, entry)
}

// emitSettlementSpan flushes a settled batch/video cost row as a one-span trace so
// the trace-fed connectors record its cost — the async sweeper skips the plugin
// pipeline, so this is the only path that reaches them. Fires once per row, so
// retries can't double-count. The span is a non-attempt root span (cost read via the
// root fallback), so it isn't counted as a second request against the live call.
func (p *LoggerPlugin) emitSettlementSpan(ctx context.Context, entry *logstore.Log) {
	if entry == nil || entry.Cost == nil || *entry.Cost <= 0 {
		return
	}
	p.mu.Lock()
	tracer := p.settlementTracer
	p.mu.Unlock()
	if tracer == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	traceID := tracer.CreateTrace("")
	if traceID == "" {
		return
	}
	// StartSpan reads the trace from context, not a param.
	spanCtx := context.WithValue(ctx, schemas.BifrostContextKeyTraceID, traceID)
	// Unspecified kind keeps it off the connectors' attempt loop (no request/latency
	// metric); cost still flows via the root-span fallback.
	_, handle := tracer.StartSpan(spanCtx, entry.Object, schemas.SpanKindUnspecified)
	if handle == nil {
		tracer.CompleteAndFlushTrace(traceID)
		return
	}

	setStr := func(key, val string) {
		if val != "" {
			tracer.SetAttribute(handle, key, val)
		}
	}
	setStrPtr := func(key string, val *string) {
		if val != nil {
			setStr(key, *val)
		}
	}

	// Cost + usage — the point of the bridge. The breakdown rides along when the
	// row has one, so a settlement span carries the same split as a live call.
	if entry.TokenUsageParsed != nil && entry.TokenUsageParsed.Cost != nil {
		for k, v := range schemas.CostAttributes(entry.TokenUsageParsed.Cost) {
			tracer.SetAttribute(handle, k, v)
		}
	} else {
		tracer.SetAttribute(handle, schemas.AttrUsageCost, *entry.Cost)
	}
	if entry.PromptTokens > 0 {
		tracer.SetAttribute(handle, schemas.AttrInputTokens, entry.PromptTokens)
	}
	if entry.CompletionTokens > 0 {
		tracer.SetAttribute(handle, schemas.AttrOutputTokens, entry.CompletionTokens)
	}
	if entry.TotalTokens > 0 {
		tracer.SetAttribute(handle, schemas.AttrTotalTokens, entry.TotalTokens)
	}

	// Model / provider / method. Object is the request type ("batch_results" etc.),
	// which connectors read from request.type.
	setStr(schemas.AttrProviderName, entry.Provider)
	setStr(schemas.AttrRequestModel, entry.Model)
	setStr(schemas.AttrResponseModel, entry.Model)
	setStr(schemas.AttrLegacyRequestType, entry.Object)
	if entry.BatchDebugParsed != nil {
		setStr(schemas.AttrBatchID, entry.BatchDebugParsed.BatchID)
	}

	// Enrichment dims from the log row (no request context at settlement time), so
	// settled cost filters like live traffic.
	setStr(schemas.AttrBifrostSelectedKeyID, entry.SelectedKeyID)
	setStr(schemas.AttrBifrostSelectedKeyName, entry.SelectedKeyName)
	setStrPtr(schemas.AttrBifrostVirtualKeyID, entry.VirtualKeyID)
	setStrPtr(schemas.AttrBifrostVirtualKeyName, entry.VirtualKeyName)
	setStrPtr(schemas.AttrBifrostRoutingRuleID, entry.RoutingRuleID)
	setStrPtr(schemas.AttrBifrostRoutingRuleName, entry.RoutingRuleName)
	setStrPtr(schemas.AttrBifrostTeamID, entry.TeamID)
	setStrPtr(schemas.AttrBifrostTeamName, entry.TeamName)
	setStrPtr(schemas.AttrBifrostCustomerID, entry.CustomerID)
	setStrPtr(schemas.AttrBifrostCustomerName, entry.CustomerName)
	setStrPtr(schemas.AttrBifrostBusinessUnitID, entry.BusinessUnitID)
	setStrPtr(schemas.AttrBifrostBusinessUnitName, entry.BusinessUnitName)
	setStrPtr(schemas.AttrBifrostProjectID, entry.ProjectID)
	setStrPtr(schemas.AttrBifrostProjectName, entry.ProjectName)
	setStrPtr(schemas.AttrBifrostUserID, entry.UserID)
	setStrPtr(schemas.AttrBifrostUserName, entry.UserName)
	setStrPtr(schemas.AttrBifrostAlias, entry.Alias)

	tracer.EndSpan(handle, schemas.SpanStatusOk, "")
	tracer.CompleteAndFlushTrace(traceID)
}

func (p *LoggerPlugin) recordBatchJobLifecycle(entry *logstore.Log, result *schemas.BifrostResponse) {
	if entry == nil || result == nil || p.batchStore == nil {
		return
	}

	var job *tables.TableProviderJob
	now := time.Now().UTC()
	switch {
	case result.BatchCreateResponse != nil:
		resp := result.BatchCreateResponse
		job = batchJobFromEntry(entry, resp.ID, entry.Model, resp.Endpoint, string(resp.Status))
		job.InputFileID = resp.InputFileID
		job.OutputFileID = resp.OutputFileID
		job.ErrorFileID = resp.ErrorFileID
		job.ResultsURL = resp.ResultsURL
		addBatchDetailToLog(entry, resp.ID, string(resp.Status), resp.RequestCounts)
	case result.BatchRetrieveResponse != nil:
		resp := result.BatchRetrieveResponse
		job = batchJobFromEntry(entry, resp.ID, entry.Model, resp.Endpoint, string(resp.Status))
		job.InputFileID = resp.InputFileID
		job.OutputFileID = resp.OutputFileID
		job.ErrorFileID = resp.ErrorFileID
		job.ResultsURL = resp.ResultsURL
		addBatchDetailToLog(entry, resp.ID, string(resp.Status), resp.RequestCounts)
	default:
		return
	}

	if job.JobID == "" {
		return
	}
	if !tables.IsTerminalBatchProviderStatus(job.ProviderStatus) {
		next := now.Add(time.Minute)
		job.NextCheckAt = &next
	} else if job.ProviderStatus == string(schemas.BatchStatusCompleted) ||
		job.ProviderStatus == string(schemas.BatchStatusEnded) {
		job.NextCheckAt = &now
	}
	if err := p.batchStore.UpsertProviderJob(p.ctx, job); err != nil {
		p.logger.Warn("failed to record batch job lifecycle for provider=%s batch_id=%s: %v", job.Provider, job.JobID, err)
	}
}

// isVideoJobRequestType reports whether a request type either starts a video job or
// reports on one, and therefore has coordination state worth persisting.
func isVideoJobRequestType(requestType schemas.RequestType) bool {
	switch requestType {
	case schemas.VideoGenerationRequest, schemas.VideoEditRequest, schemas.VideoRemixRequest, schemas.VideoRetrieveRequest:
		return true
	default:
		return false
	}
}

// recordVideoJobLifecycle persists the coordination row for a video job, and with
// it the pricing dimensions the request asked for.
//
// Capturing those dimensions is the point. A video is billed at settlement, minutes
// later, and most providers' retrieve response reports little beyond a status — so
// the duration and resolution the price depends on exist nowhere else by then. The
// request is the only witness, and this is the only moment it is in hand.
func (p *LoggerPlugin) recordVideoJobLifecycle(entry *logstore.Log, result *schemas.BifrostResponse, requestType schemas.RequestType) {
	if entry == nil || result == nil || p.batchStore == nil {
		return
	}
	resp := result.VideoGenerationResponse
	if resp == nil || resp.ID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(p.ctx, jobAccountingTimeout)
	defer cancel()

	// A retrieve may only advance a job we already know about; it must never create
	// one. A video submitted before this build was charged at submission time, and
	// creating its row here would hand it to the sweeper to be settled and charged a
	// second time. No row means we never saw the submission — leave it alone.
	if requestType == schemas.VideoRetrieveRequest {
		jobID := tables.ProviderJobID(tables.ProviderJobKindVideo, entry.Provider, resp.ID)
		if existing, err := p.batchStore.GetProviderJob(ctx, jobID); err != nil || existing == nil {
			return
		}
	}

	// The response is authoritative wherever it says anything; the request fills the
	// rest, which for most providers is nearly all of it.
	dims := videoDimensionsFromEntryParams(entry, requestType).
		MergedWith(modelcatalog.VideoDimensionsFromResponse(resp))
	if dims.Model == "" {
		dims.Model = entry.Model
	}

	job := &tables.TableProviderJob{
		Kind:             tables.ProviderJobKindVideo,
		Provider:         entry.Provider,
		JobID:            resp.ID,
		Model:            dims.Model,
		ProviderStatus:   string(resp.Status),
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    entry.SelectedKeyID,
		VirtualKeyID:     entry.VirtualKeyID,
		UserID:           entry.UserID,
		TeamID:           entry.TeamID,
		CustomerID:       entry.CustomerID,
		BudgetIDs:        stringSlicePtr(entry.BudgetIDsParsed),
		RateLimitIDs:     stringSlicePtr(entry.RateLimitIDsParsed),
	}
	job.ID = tables.ProviderJobID(tables.ProviderJobKindVideo, job.Provider, job.JobID)

	// Mark the request row with the job it addressed. No Accounting block here —
	// that is what distinguishes the settlement's aggregate cost row from this one.
	entry.VideoDebugParsed = &schemas.BifrostVideoDebug{
		VideoID: strings.Clone(resp.ID),
		Status:  schemas.VideoStatus(strings.Clone(string(resp.Status))),
	}
	if entry.ID != "" {
		sourceLogID := entry.ID
		job.SourceLogID = &sourceLogID
	}
	// A retrieve must not overwrite the dimensions the submission captured with the
	// thinner set a poll reports; UpsertProviderJob merges non-zero fields only, and
	// params is written on the submission that created the row.
	if params, err := jobaccounting.MarshalVideoDimensions(dims); err == nil {
		job.Params = params
	} else {
		p.logger.Warn("failed to encode video pricing params for provider=%s video_id=%s: %v", job.Provider, job.JobID, err)
	}

	now := time.Now().UTC()
	switch resp.Status {
	case schemas.VideoStatusCompleted, schemas.VideoStatusFailed:
		job.NextCheckAt = &now
	default:
		// Video jobs finish in minutes, so the first poll is soon.
		next := now.Add(30 * time.Second)
		job.NextCheckAt = &next
	}

	if err := p.batchStore.UpsertProviderJob(ctx, job); err != nil {
		p.logger.Warn("failed to record video job lifecycle for provider=%s video_id=%s: %v", job.Provider, job.JobID, err)
	}
}

// videoDimensionsFromEntryParams reads the pricing-relevant request parameters off
// the log entry. The parameters arrive as the typed struct the request carried, but
// a rehydrated entry can present them as a decoded map, so both shapes are handled.
func videoDimensionsFromEntryParams(entry *logstore.Log, requestType schemas.RequestType) modelcatalog.VideoPricingDimensions {
	dims := modelcatalog.VideoPricingDimensions{RequestType: requestType}
	if requestType == schemas.VideoRetrieveRequest {
		// A retrieve carries no request dimensions of its own; the submission's row
		// already holds them.
		dims.RequestType = ""
	}

	switch params := entry.ParamsParsed.(type) {
	case *schemas.VideoGenerationParameters:
		if params == nil {
			return dims
		}
		dims.Size = params.Size
		dims.Type = params.Type
		dims.Audio = params.Audio
		dims.UpscaleFactor = params.UpscaleFactor
		dims.TargetMegapixels = params.TargetMegapixels
		if params.Seconds != nil {
			if seconds, err := strconv.Atoi(*params.Seconds); err == nil {
				dims.Seconds = &seconds
			}
		}
		// Anything not modeled yet still gets captured: a knob that turns out to be
		// price-relevant is then already on the row, with no backfill needed.
		if len(params.ExtraParams) > 0 {
			dims.Extra = params.ExtraParams
		}
	case *schemas.VideoEditParameters:
		if params == nil {
			return dims
		}
		dims.Type = params.Type
		dims.UpscaleFactor = params.UpscaleFactor
		dims.TargetMegapixels = params.TargetMegapixels
		if len(params.ExtraParams) > 0 {
			dims.Extra = params.ExtraParams
		}
	case map[string]any:
		applyVideoDimensionsFromMap(&dims, params)
	}
	return dims
}

// applyVideoDimensionsFromMap decodes the same fields off a rehydrated entry whose
// params came back as JSON rather than the original struct.
func applyVideoDimensionsFromMap(dims *modelcatalog.VideoPricingDimensions, params map[string]any) {
	if size, ok := params["size"].(string); ok {
		dims.Size = size
	}
	if operation, ok := params["type"].(string); ok {
		dims.Type = &operation
	}
	if audio, ok := params["audio"].(bool); ok {
		dims.Audio = &audio
	}
	if seconds, ok := params["seconds"].(string); ok {
		if parsed, err := strconv.Atoi(seconds); err == nil {
			dims.Seconds = &parsed
		}
	}
	if factor, ok := params["upscale_factor"].(float64); ok {
		rounded := int(factor)
		dims.UpscaleFactor = &rounded
	}
	if megapixels, ok := params["target_megapixels"].(float64); ok {
		rounded := int(megapixels)
		dims.TargetMegapixels = &rounded
	}
}

// addBatchDetailToLog records which batch a batch_create / batch_retrieve row
// addressed and the provider's progress counts for it.
func addBatchDetailToLog(entry *logstore.Log, batchID string, status string, counts schemas.BatchRequestCounts) {
	if entry == nil {
		return
	}
	debug := &schemas.BifrostBatchDebug{BatchID: strings.Clone(batchID), Status: strings.Clone(status)}
	if !counts.IsZero() {
		debug.RequestCounts = &counts
	}
	if debug.IsZero() {
		return
	}
	entry.BatchDebugParsed = debug
}

func batchJobFromEntry(entry *logstore.Log, batchID string, model string, endpoint string, status string) *tables.TableProviderJob {
	job := &tables.TableProviderJob{
		Kind:             tables.ProviderJobKindBatch,
		Provider:         entry.Provider,
		JobID:            batchID,
		Model:            model,
		Endpoint:         endpoint,
		ProviderStatus:   status,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    entry.SelectedKeyID,
		VirtualKeyID:     entry.VirtualKeyID,
		UserID:           entry.UserID,
		TeamID:           entry.TeamID,
		CustomerID:       entry.CustomerID,
		BudgetIDs:        stringSlicePtr(entry.BudgetIDsParsed),
		RateLimitIDs:     stringSlicePtr(entry.RateLimitIDsParsed),
	}
	if entry.ID != "" {
		sourceLogID := entry.ID
		job.SourceLogID = &sourceLogID
	}
	if job.ID == "" && job.Provider != "" && job.JobID != "" {
		job.ID = tables.ProviderJobID(tables.ProviderJobKindBatch, job.Provider, job.JobID)
	}
	return job
}

func (p *LoggerPlugin) scheduleDeferredUsageUpdate(ctx *schemas.BifrostContext, requestID string, usageAlreadyPresent bool) {
	if usageAlreadyPresent || ctx == nil {
		return
	}

	deferredChan, ok := ctx.Value(schemas.BifrostContextKeyDeferredUsage).(<-chan *schemas.BifrostLLMUsage)
	if !ok || deferredChan == nil {
		return
	}
	// Cap the watcher goroutines themselves. deferredUsageSem below only limits how
	// many updates touch the DB concurrently; the goroutine is created before it is
	// acquired and then parks on the channel receive, so without this the live
	// goroutine count tracks in-flight large-payload requests rather than the limit.
	select {
	case p.deferredUsageWatchSem <- struct{}{}:
	default:
		if n := p.droppedDeferredUsage.Add(1); n == 1 || n%1000 == 0 {
			p.logger.Warn("deferred usage update dropped for request %s: %d watchers already parked (%d dropped so far)", requestID, maxDeferredUsageWatchers, n)
		}
		return
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() { <-p.deferredUsageWatchSem }()
		// Large-response phase B closes this channel after trailing usage extraction completes.
		var deferredUsage *schemas.BifrostLLMUsage
		var chanOpen bool
		select {
		case deferredUsage, chanOpen = <-deferredChan:
		case <-p.ctx.Done():
			// Plugin is shutting down; stop waiting for trailing usage.
			return
		}
		if !chanOpen || deferredUsage == nil {
			return
		}

		// Acquire semaphore — drop if all slots busy to prevent unbounded goroutines
		// from exhausting DB connections when Postgres is slow
		select {
		case p.deferredUsageSem <- struct{}{}:
			defer func() { <-p.deferredUsageSem }()
		default:
			p.droppedDeferredUsage.Add(1)
			p.logger.Warn("deferred usage update dropped for request %s: semaphore full", requestID)
			return
		}
		usageUpdates := map[string]interface{}{
			"prompt_tokens":     deferredUsage.PromptTokens,
			"completion_tokens": deferredUsage.CompletionTokens,
			"total_tokens":      deferredUsage.TotalTokens,
		}
		tempEntry := &logstore.Log{TokenUsageParsed: deferredUsage}
		if serErr := tempEntry.SerializeFields(); serErr == nil {
			usageUpdates["token_usage"] = tempEntry.TokenUsage
			usageUpdates["cached_read_tokens"] = tempEntry.CachedReadTokens
		}

		// Wait for the batch writer to land the row, then patch usage onto it.
		// This whole loop holds a deferredUsageSem slot, and dropping is immediate
		// once the slots are full, so the phase is bounded twice over. The backoff is
		// short: the previous 2s/4s/8s schedule meant a handful of slow lookups
		// stalled every deferred update for 14s and dropped the rest. And a single
		// deadline covers all attempts rather than one per attempt, because the ctx
		// also covers waiting for a pool connection: a per-attempt budget let a slow
		// store hold a slot for ~30s and drop everything arriving in that window.
		retryCtx, cancelRetry := context.WithTimeout(p.ctx, deferredUsageDBTimeout)
		defer cancelRetry()
		// Wait out another node's logstore migration inside the same budget: the
		// lookup and UPDATE below would otherwise queue behind its ALTER TABLE.
		// Then also wait for our own batch writer to leave its pause: it polls the
		// same lock on its own cadence, so it can notice the release up to a poll
		// interval after this goroutine does, and the row looked up below is still
		// in its held batch until then. If either outlives the budget the update
		// is dropped and counted as today.
		for p.migrationInProgress(retryCtx) || p.writerPaused.Load() {
			budgetLeft := retryCtx.Err() == nil && p.sleepCtx(maintenancePollInterval) && retryCtx.Err() == nil
			if !budgetLeft {
				p.droppedDeferredUsage.Add(1)
				p.logger.Warn("deferred usage update dropped for request %s: logstore migration pause outlived the whole %s budget", requestID, deferredUsageDBTimeout)
				return
			}
		}
		var found bool
		for attempt := range deferredUsageRetries {
			presentResult, findErr := p.store.IsLogEntryPresent(retryCtx, requestID)
			if findErr != nil {
				p.logger.Warn("failed to check if log entry is present for request %s: %v", requestID, findErr)
			} else if presentResult {
				found = true
				break
			}
			// Budget spent: the remaining attempts would fail instantly, so don't
			// sleep through backoffs that cannot help.
			if retryCtx.Err() != nil {
				break
			}
			// Sleep on the error path too, otherwise a DB error burns every retry
			// in microseconds, exactly when the store needs time to recover.
			if attempt < deferredUsageRetries-1 && !p.sleepCtx(deferredUsageBackoff<<attempt) {
				return
			}
		}
		if !found {
			p.logger.Warn("log entry not found for request %s after %d retries. failed to update deferred usage for large payload request", requestID, deferredUsageRetries)
			return
		}

		updCtx, cancel := context.WithTimeout(p.ctx, deferredUsageDBTimeout)
		defer cancel()
		if updErr := p.store.Update(updCtx, requestID, usageUpdates); updErr != nil {
			p.logger.Warn("failed to update deferred usage for request %s: %v", requestID, updErr)
		}
	}()
}

// RecalculateCostResult represents summary stats from a cost backfill operation
type RecalculateCostResult struct {
	TotalMatched int64 `json:"total_matched"`
	Updated      int   `json:"updated"`
	Skipped      int   `json:"skipped"`
	// Unpriceable is the subset of Skipped left alone because their pricing inputs
	// could not be recovered (for example, a failed object-storage fetch) rather than
	// because there was nothing to charge. Surfaced separately so
	// a caller can distinguish "no cost applies" from "we refused to write a number
	// we knew would be wrong".
	Unpriceable int   `json:"unpriceable,omitempty"`
	Remaining   int64 `json:"remaining"`
}

// RecalculateCostProgress represents a progress event from a cost backfill operation.
type RecalculateCostProgress struct {
	TotalMatched int64  `json:"total_matched"`
	Processed    int    `json:"processed"`
	Updated      int    `json:"updated"`
	Skipped      int    `json:"skipped"`
	Remaining    *int64 `json:"remaining,omitempty"`
	Done         bool   `json:"done"`
}

// LogMessage represents a message in the logging queue
type LogMessage struct {
	Operation          LogOperation
	RequestID          string                             // Unique ID for the request
	ParentRequestID    string                             // Unique ID for the parent request (used for fallback requests)
	NumberOfRetries    int                                // Number of retries
	FallbackIndex      int                                // Fallback index
	SelectedKeyID      string                             // Selected key ID
	SelectedKeyName    string                             // Selected key name
	AttemptTrail       []schemas.KeyAttemptRecord         // Per-attempt key selection history
	VirtualKeyID       string                             // Virtual key ID
	VirtualKeyName     string                             // Virtual key name
	RoutingEnginesUsed []string                           // List of routing engines used
	RoutingRuleID      string                             // Routing rule ID
	RoutingRuleName    string                             // Routing rule name
	Timestamp          time.Time                          // Of the preHook/postHook call
	Latency            int64                              // For latency updates
	InitialData        *InitialLogData                    // For create operations
	SemanticCacheDebug *schemas.BifrostCacheMetadata      // For semantic cache operations; field spelling is retained for compatibility
	UpdateData         *UpdateLogData                     // For update operations
	StreamResponse     *streaming.ProcessedStreamResponse // For streaming delta updates
	RoutingEngineLogs  string                             // Formatted routing engine decision logs
}

// InitialLogData contains data for initial log entry creation
type InitialLogData struct {
	Status                 string
	Provider               string
	Model                  string
	Object                 string
	InputHistory           []schemas.ChatMessage
	ResponsesInputHistory  []schemas.ResponsesMessage
	EmbeddingInput         []schemas.EmbeddingInputItem
	Params                 any
	SpeechInput            *schemas.SpeechInput
	TranscriptionInput     *schemas.TranscriptionInput
	OCRInput               *schemas.OCRDocument
	ImageGenerationInput   *schemas.ImageGenerationInput
	ImageEditInput         *schemas.ImageEditInput
	ImageVariationInput    *schemas.ImageVariationInput
	VideoGenerationInput   *schemas.VideoGenerationInput
	VideoEditInput         *schemas.VideoEditInput
	Tools                  []schemas.ChatTool
	RoutingEngineUsed      []string
	Metadata               map[string]any
	AgentCorrelationID     string
	PassthroughRequestBody string // Raw body for passthrough requests (UTF-8)
	PassthroughMethod      string // Passthrough route, recorded whatever the content policy: it types the row
	PassthroughPath        string
	UserAgent              string // Raw HTTP User-Agent of the calling client; mapped to a client app in the UI
	App                    string // Backend-detected client app derived from UserAgent
	ClientIP               string // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	Safeguards             *logstore.LogSafeguards
}

// LogCallback is a function that gets called when a new log entry is created
type LogCallback func(ctx context.Context, logEntry *logstore.Log)

// LogDeleteCallback is a function that gets called with the ids of logs a
// caller deleted, once the store has deleted them.
type LogDeleteCallback func(ctx context.Context, ids []string)

// MCPToolLogCallback is a function that gets called when a new MCP tool log entry is created or updated
type MCPToolLogCallback func(*logstore.MCPToolLog)

// Config controls logging plugin behavior. Whether content is logged, whether disabled content is
// kept in object storage and which headers are captured are client settings, which the plugin reads
// from the live store on every request that needs them, so a change applies from the next request.
type Config struct {
	Writer               *logstore.WriterConfig `json:"writer,omitempty"`
	ObjectStorageEnabled bool                   `json:"-"`                 // Set by the server from the logstore config; required for retain_content_in_object_storage to take effect
	CaptureClientIP      bool                   `json:"capture_client_ip"` // Set from logs_store.capture_client_ip; off leaves client_ip NULL
}

func validateWriterConfig(config logstore.WriterConfig) error {
	if config.MaxBatchSize <= 0 {
		return fmt.Errorf("writer max_batch_size must be greater than 0")
	}
	if config.BatchInterval == "" {
		return fmt.Errorf("writer batch_interval is required")
	}
	batchInterval, err := time.ParseDuration(config.BatchInterval)
	if err != nil {
		return fmt.Errorf("writer batch_interval must be a valid Go duration: %w", err)
	}
	if batchInterval <= 0 {
		return fmt.Errorf("writer batch_interval must be greater than 0")
	}
	if config.MaxBatchBytes <= 0 {
		return fmt.Errorf("writer max_batch_bytes must be greater than 0")
	}
	// Both bounds matter: these two values are passed straight to make() below, so an
	// out-of-range config allocates at boot instead of being rejected here.
	if config.WriteQueueCapacity <= 0 {
		return fmt.Errorf("writer write_queue_capacity must be greater than 0")
	}
	if config.WriteQueueCapacity > maxWriterQueueCapacity {
		return fmt.Errorf("writer write_queue_capacity must be at most %d, got %d", maxWriterQueueCapacity, config.WriteQueueCapacity)
	}
	if config.DeferredUsageConcurrency <= 0 {
		return fmt.Errorf("writer deferred_usage_concurrency must be greater than 0")
	}
	if config.DeferredUsageConcurrency > maxWriterDeferredUsageConcurrency {
		return fmt.Errorf("writer deferred_usage_concurrency must be at most %d, got %d", maxWriterDeferredUsageConcurrency, config.DeferredUsageConcurrency)
	}
	if config.WriteQueueMaxBytes < minWriterQueueMaxBytes || config.WriteQueueMaxBytes > maxWriterQueueMaxBytes {
		return fmt.Errorf("writer write_queue_max_bytes must be between %d and %d, got %d", minWriterQueueMaxBytes, maxWriterQueueMaxBytes, config.WriteQueueMaxBytes)
	}
	return nil
}

type compiledUserAgentMapping struct {
	Pattern   string
	MatchType schemas.UserAgentMappingMatchType
	App       string
	Regex     *regexp.Regexp
}

// LoggerPlugin implements the schemas.LLMPlugin and schemas.MCPPlugin interfaces
type LoggerPlugin struct {
	ctx                       context.Context
	store                     logstore.LogStore
	batchStore                jobaccounting.SweepStore // configstore-backed mutable batch coordination state (nil disables batch accounting)
	live                      *livestore.Store         // holds the client settings the plugin reads
	objectStorageEnabled      bool                     // Log store offloads payloads to object storage; required for retain_content_in_object_storage
	captureClientIP           bool                     // logs_store.capture_client_ip; off leaves client_ip NULL
	retainWarnOnce            sync.Once                // Warns once when retention is configured without object storage
	pricingManager            *modelcatalog.ModelCatalog
	mcpCatalog                *mcpcatalog.MCPCatalog // MCP catalog for tool cost calculation
	mu                        sync.Mutex
	done                      chan struct{}
	cleanupOnce               sync.Once // Ensures cleanup only runs once
	wg                        sync.WaitGroup
	logger                    schemas.Logger
	logCallback               LogCallback
	logSubscribers            map[uint64]LogCallback
	nextLogSubscriberID       uint64
	logDeleteSubscribers      map[uint64]LogDeleteCallback
	nextLogDeleteSubscriberID uint64
	batchUsageReporter        jobaccounting.UsageReporter
	relayJobPoller            jobaccounting.RelayJobPoller // polls a relay job a caller's status check found finished
	relaySettling             sync.Map                     // relay+job id -> struct{}: a settle from a status check is running
	relaySettleSlotsOnce      sync.Once
	relaySettleSlots          chan struct{}      // bounds concurrent settles from status checks
	settlementTracer          schemas.Tracer     // tracer for settled batch/video cost spans; nil disables the bridge
	mcpToolLogCallback        MCPToolLogCallback // Callback for MCP tool log entries
	droppedRequests           atomic.Int64
	droppedDuringMaintenance  atomic.Int64                   // Subset of droppedRequests dropped while the writer was paused for a logstore migration
	writerPaused              atomic.Bool                    // Set by batchWriter while it waits out another node's logstore migration
	maintenanceCapSpent       atomic.Bool                    // batchWriter already paused maintenanceMaxPause for the current migration window
	cleanupTicker             *time.Ticker                   // Ticker for cleaning up old processing logs
	logMsgPool                sync.Pool                      // Pool for reusing LogMessage structs
	updateDataPool            sync.Pool                      // Pool for reusing UpdateLogData structs
	pendingLogsEntries        sync.Map                       // Maps requestID -> *PendingLogData (PreLLMHook input data awaiting PostLLMHook)
	evictedPartials           sync.Map                       // Maps requestID -> time.Time: partial rows persisted at eviction, awaiting reconcile in PostLLMHook
	pendingClaimLocks         [pendingClaimShards]sync.Mutex // Striped by requestID; serializes eviction vs terminal PostLLMHook claiming a pending entry
	pendingLogsToInject       sync.Map                       // Maps traceID -> *pendingInjectEntries (log entries to inject, supports multiple per trace)
	pendingMCPLogsToInject    sync.Map                       // Maps mcpLogID -> *logstore.MCPToolLog (PreMCPHook input data awaiting PostMCPHook)
	provisionalMCPArguments   sync.Map                       // Maps mcpLogID -> tool arguments captured before governance stamped the presented key or named project; attached in PostMCPHook only if content ends up visible
	pendingAgentLogs          sync.Map                       // Maps request/operation key -> *logstore.AgentLog awaiting PostA2AHook
	pendingEndpointLogs       sync.Map                       // Maps request id -> *pendingRelayLog awaiting PostRelayHook
	evictedRelayPartials      sync.Map                       // Maps request id -> evictedRelayPartial: relay partial rows persisted at eviction, awaiting reconcile in PostRelayHook
	pendingAgentLogsToInject  sync.Map                       // Maps traceID -> *pendingAgentInjectEntries (A2A request rows awaiting Inject latency backfill)
	pendingRelayLogsToInject  sync.Map                       // Maps traceID -> *pendingRelayInjectEntries (Relay rows awaiting Inject latency backfill)
	writerConfig              logstore.WriterConfig          // Resolved async writer queue and batch settings
	writeQueue                chan *writeQueueEntry          // Buffered channel for batch write queue
	closed                    atomic.Bool                    // Set during cleanup to prevent sends on closed writeQueue
	sealed                    atomic.Bool                    // Set by Cleanup after its drain (sealAndSweep): every offer to the write queue is refused
	admitting                 atomic.Int64                   // offers to the write queue between their sealed check and their return (admit)
	chargedBytes              atomic.Int64                   // Charged bytes of every entry the writer owns: queued, parked, in a batch, or waiting for or running its callback (see admit)
	writerWake                chan struct{}                  // Coalesced wake: a capacity refusal asks the writer to flush what it holds
	wakeRequested             atomic.Bool                    // A wake is waiting for the writer (see wake)
	callbacks                 callbackQueue                  // Completion callbacks of written rows, run in order by one worker
	callbackBytes             atomic.Int64                   // Charged bytes held by queued and running callbacks, inside the byte limit
	clock                     writerClock                    // Time source of admission times and recovery pauses; nil is the wall clock
	pacer                     writePacer                     // Writer-wide backoff of the paced recovery (pacedWrite)
	lastResort                *writeQueueEntry               // the entry writeRow is writing through its per-row fallback; only the goroutine running processBatch touches it
	draining                  atomic.Bool                    // Set by drainPending: writes keep the drain's short policy
	admissionStats            admissionStats                 // Refusal, age and callback counters reported by writerCounters
	deferredUsageSem          chan struct{}                  // Limits concurrent deferred usage DB updates
	deferredUsageWatchSem     chan struct{}                  // Caps goroutines parked on a deferred-usage channel (see scheduleDeferredUsageUpdate)
	heldGuardrailRows         sync.Map                       // Maps park key (holdRow) -> *writeQueueEntry held until its output-monitor guardrail result or safeguard verdicts land
	heldRowSeq                atomic.Uint64                  // Last park key handed out by holdRow
	droppedDeferredUsage      atomic.Int64                   // Deferred usage updates dropped because a semaphore was full
	clusterNodeID             atomic.Value                   // Cluster node ID (string) for log attribution in clustered deployments
	batchCtx                  context.Context                // Cancelled by Cleanup to stop the batchWriter goroutine before any further DB work
	batchCancel               context.CancelFunc             // Cancels batchCtx
	batchSweeperCancel        context.CancelFunc             // Cancels the batch accounting sweeper, when enabled
	videoSweeperCancel        context.CancelFunc             // Cancels the video accounting sweeper, when enabled
	interactionSweeperCancel  context.CancelFunc             // Cancels the interaction accounting sweeper, when enabled
	responseSweeperCancel     context.CancelFunc             // Cancels the background response accounting sweeper, when enabled
	batchWriterDone           chan struct{}                  // Closed by batchWriter on exit; receiving from it transfers writeQueue ownership to Cleanup
	recoveredBatch            []*writeQueueEntry             // batchWriter parks its in-memory batch here before exiting; safe to read after batchWriterDone closes (happens-before)
	drainRequeued             []*writeQueueEntry             // entries sent back while drainPending runs, taken by it (its goroutine only)
	shutdownDeadline          time.Time                      // set by Cleanup before the writer's handoff: the end of the drain
	drainTakesRequeues        atomic.Bool                    // set while drainPending runs: requeue hands entries to drainRequeued
	userAgentMappings         atomic.Value                   // []compiledUserAgentMapping, read from request hot paths
	userAgentMappingMu        sync.Mutex                     // serializes user-agent mapping reloads so the newest read stores last
}

// Init creates new logger plugin with given log store. batchStore is the
// configstore-backed coordination store for delayed batch accounting; it may be
// nil, which disables batch accounting. live is the live store the plugin reads the client settings
// from; required.
func Init(ctx context.Context, config *Config, logger schemas.Logger, logsStore logstore.LogStore, batchStore jobaccounting.SweepStore, live *livestore.Store, pricingManager *modelcatalog.ModelCatalog, mcpCatalog *mcpcatalog.MCPCatalog) (*LoggerPlugin, error) {
	if config == nil {
		return nil, fmt.Errorf("config is required")
	}
	if logsStore == nil {
		return nil, fmt.Errorf("logs store cannot be nil")
	}
	if live == nil {
		return nil, fmt.Errorf("logging plugin: %w", livestore.ErrNoLiveStore)
	}
	if live.Singletons.ClientSettings.Get() == nil {
		return nil, fmt.Errorf("logging plugin: %w", livestore.ErrNoClientSettings)
	}
	if pricingManager == nil {
		logger.Warn("logging plugin requires model catalog to calculate cost, all LLM cost calculations will be skipped.")
	}
	if mcpCatalog == nil {
		logger.Warn("logging plugin requires MCP catalog to calculate cost, all MCP cost calculations will be skipped.")
	}

	writerConfig := config.Writer.WithDefaults()
	if err := validateWriterConfig(writerConfig); err != nil {
		return nil, err
	}
	logger.Info("initializing logging writer settings: max_batch_size=%d batch_interval=%s max_batch_bytes=%d write_queue_capacity=%d deferred_usage_concurrency=%d write_queue_max_bytes=%d (about %d bytes of row payload)",
		writerConfig.MaxBatchSize,
		writerConfig.BatchInterval,
		writerConfig.MaxBatchBytes,
		writerConfig.WriteQueueCapacity,
		writerConfig.DeferredUsageConcurrency,
		writerConfig.WriteQueueMaxBytes,
		writerConfig.WriteQueueMaxBytes/2,
	)

	batchCtx, batchCancel := context.WithCancel(ctx)
	plugin := &LoggerPlugin{
		ctx:                   ctx,
		store:                 logsStore,
		batchStore:            batchStore,
		live:                  live,
		pricingManager:        pricingManager,
		mcpCatalog:            mcpCatalog,
		objectStorageEnabled:  config.ObjectStorageEnabled,
		captureClientIP:       config.CaptureClientIP,
		done:                  make(chan struct{}),
		logger:                logger,
		writerConfig:          writerConfig,
		writeQueue:            make(chan *writeQueueEntry, writerConfig.WriteQueueCapacity),
		writerWake:            make(chan struct{}, 1),
		deferredUsageSem:      make(chan struct{}, writerConfig.DeferredUsageConcurrency),
		deferredUsageWatchSem: make(chan struct{}, maxDeferredUsageWatchers),
		batchCtx:              batchCtx,
		batchCancel:           batchCancel,
		batchWriterDone:       make(chan struct{}),
		logMsgPool: sync.Pool{
			New: func() any {
				return &LogMessage{}
			},
		},
		updateDataPool: sync.Pool{
			New: func() any {
				return &UpdateLogData{}
			},
		},
	}

	// Prewarm the pools for better performance at startup
	for range 1000 {
		plugin.logMsgPool.Put(&LogMessage{})
		plugin.updateDataPool.Put(&UpdateLogData{})
	}

	if err := plugin.ReloadUserAgentMappings(ctx); err != nil {
		logger.Warn("failed to load user agent mappings: %v", err)
		plugin.userAgentMappings.Store([]compiledUserAgentMapping{})
	}

	// Start cleanup ticker (runs every 1 minute)
	plugin.cleanupTicker = time.NewTicker(1 * time.Minute)
	plugin.wg.Add(1)
	go plugin.cleanupWorker()

	// Start the batch writer goroutine (single writer for all DB writes)
	plugin.wg.Add(1)
	go plugin.batchWriter()

	return plugin, nil
}

// ReloadUserAgentMappings refreshes the in-memory custom User-Agent mapping cache.
func (p *LoggerPlugin) ReloadUserAgentMappings(ctx context.Context) error {
	// Serialized so a reload that started after a later write always stores last.
	p.userAgentMappingMu.Lock()
	defer p.userAgentMappingMu.Unlock()
	mappings, err := p.store.ListUserAgentMappings(ctx, true)
	if err != nil {
		return err
	}
	compiled := make([]compiledUserAgentMapping, 0, len(mappings))
	for _, mapping := range mappings {
		matchType := schemas.UserAgentMappingMatchType(mapping.MatchType)
		entry := compiledUserAgentMapping{
			Pattern:   mapping.Pattern,
			MatchType: matchType,
			App:       mapping.App,
		}
		if matchType == schemas.UserAgentMappingMatchTypeRegex {
			re, err := regexp.Compile("(?i)" + mapping.Pattern)
			if err != nil {
				p.logger.Warn("skipping invalid user agent mapping regex %q: %v", mapping.Pattern, err)
				continue
			}
			entry.Regex = re
		}
		compiled = append(compiled, entry)
	}
	p.userAgentMappings.Store(compiled)
	return nil
}

func (p *LoggerPlugin) detectAppFromUserAgent(userAgent string) string {
	if strings.TrimSpace(userAgent) == "" {
		return ""
	}
	if mappings, ok := p.userAgentMappings.Load().([]compiledUserAgentMapping); ok {
		for _, mapping := range mappings {
			if mapping.App == "" || mapping.Pattern == "" {
				continue
			}
			if mapping.Regex != nil {
				if mapping.Regex.MatchString(userAgent) {
					return mapping.App
				}
				continue
			}
			if schemas.MatchUserAgent(userAgent, mapping.Pattern, mapping.MatchType) {
				return mapping.App
			}
		}
	}
	return schemas.DetectAppFromUserAgent(userAgent)
}

// SetClusterNodeID sets the cluster node ID that will be attached to all log entries.
// Used in clustered deployments to attribute log entries to specific nodes for
// disconnected node usage recovery. Uses atomic.Value since it is written at
// startup and read concurrently from request hot paths.
func (p *LoggerPlugin) SetClusterNodeID(nodeID string) {
	p.clusterNodeID.Store(nodeID)
}

// cleanupWorker periodically removes old processing logs
func (p *LoggerPlugin) cleanupWorker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.cleanupTicker.C:
			p.cleanupOldProcessingLogs()
		case <-p.done:
			return
		}
	}
}

// cleanupOldProcessingLogs removes processing logs older than 30 minutes
// and stale pending log entries from the in-memory map
func (p *LoggerPlugin) cleanupOldProcessingLogs() {
	// The DB deletes are skipped while another node runs a logstore migration:
	// a DELETE queued ahead of its pending ALTER TABLE stalls the migration, and
	// the rows are already 30 minutes stale, so the next tick losing a minute is
	// harmless. The in-memory sweep below never touches the DB and always runs.
	if p.migrationInProgress(p.ctx) {
		p.logger.Debug("skipping processing-log cleanup tick: logstore migration lock is held by another node")
	} else {
		p.flushStaleProcessingLogs()
	}

	// Clean up stale pending log entries (requests where a post-hook never fired)
	p.cleanupStalePendingLogs()
}

// flushStaleProcessingLogs deletes LLM, MCP, A2A and relay rows still marked
// processing after 30 minutes.
func (p *LoggerPlugin) flushStaleProcessingLogs() {
	// Calculate timestamp for 30 minutes ago in UTC to match log entry timestamps
	thirtyMinutesAgo := time.Now().UTC().Add(-1 * 30 * time.Minute)

	// Delete LLM processing logs older than 30 minutes
	if err := p.store.Flush(p.ctx, thirtyMinutesAgo); err != nil {
		p.logger.Warn("failed to cleanup old processing LLM logs: %v", err)
	}

	// Delete MCP tool processing logs older than 30 minutes
	if err := p.store.FlushMCPToolLogs(p.ctx, thirtyMinutesAgo); err != nil {
		p.logger.Warn("failed to cleanup old processing MCP tool logs: %v", err)
	}

	// Delete A2A processing logs older than 30 minutes.
	if err := p.store.FlushAgentLogs(p.ctx, thirtyMinutesAgo); err != nil {
		p.logger.Warn("failed to cleanup old processing A2A logs: %v", err)
	}

	// Delete relay processing logs older than 30 minutes.
	if err := p.store.FlushRelayLogs(p.ctx, thirtyMinutesAgo); err != nil {
		p.logger.Warn("failed to cleanup old processing relay logs: %v", err)
	}
}

// SetLogCallback sets a callback function that will be called for each log entry
func (p *LoggerPlugin) SetLogCallback(callback LogCallback) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logCallback = callback
}

// SubscribeLogCallback adds an observer without replacing the transport's
// primary callback. It returns an idempotent unsubscribe function for reloads.
func (p *LoggerPlugin) SubscribeLogCallback(callback LogCallback) func() {
	if callback == nil {
		return func() {}
	}
	p.mu.Lock()
	p.nextLogSubscriberID++
	id := p.nextLogSubscriberID
	if p.logSubscribers == nil {
		p.logSubscribers = make(map[uint64]LogCallback)
	}
	p.logSubscribers[id] = callback
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.logSubscribers, id)
			p.mu.Unlock()
		})
	}
}

// SubscribeLogDeleteCallback adds an observer of user-facing log deletes.
// Retention sweeps do not notify: they are age, and an observer with
// something to expire keeps its own clock. It returns an idempotent
// unsubscribe function for reloads.
func (p *LoggerPlugin) SubscribeLogDeleteCallback(callback LogDeleteCallback) func() {
	if callback == nil {
		return func() {}
	}
	p.mu.Lock()
	p.nextLogDeleteSubscriberID++
	id := p.nextLogDeleteSubscriberID
	if p.logDeleteSubscribers == nil {
		p.logDeleteSubscribers = make(map[uint64]LogDeleteCallback)
	}
	p.logDeleteSubscribers[id] = callback
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.logDeleteSubscribers, id)
			p.mu.Unlock()
		})
	}
}

// notifyLogDeleteCallbacks tells every observer which logs were deleted.
func (p *LoggerPlugin) notifyLogDeleteCallbacks(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	p.mu.Lock()
	callbacks := make([]LogDeleteCallback, 0, len(p.logDeleteSubscribers))
	for _, callback := range p.logDeleteSubscribers {
		callbacks = append(callbacks, callback)
	}
	p.mu.Unlock()
	for _, callback := range callbacks {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil && p.logger != nil {
					p.logger.Warn("log delete callback panicked and was recovered: %v", recovered)
				}
			}()
			callback(ctx, ids)
		}()
	}
}

func (p *LoggerPlugin) notifyLogCallbacks(ctx context.Context, entry *logstore.Log) {
	if entry == nil {
		return
	}
	p.mu.Lock()
	callbacks := make([]LogCallback, 0, len(p.logSubscribers)+1)
	if p.logCallback != nil {
		callbacks = append(callbacks, p.logCallback)
	}
	for _, callback := range p.logSubscribers {
		callbacks = append(callbacks, callback)
	}
	p.mu.Unlock()
	for _, callback := range callbacks {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil && p.logger != nil {
					// The value alone, not its contents: a callback can panic with
					// something derived from the request or response, and that would
					// put prompt text or credentials into the application log.
					p.logger.Warn("log callback panicked and was recovered (value withheld: it can carry request content)")
				}
			}()
			callback(ctx, entry)
		}()
	}
}

// SetRelayJobPoller sets how a caller's finished status check is confirmed: Bifrost polls the job
// itself with its stored template and prices that reply. nil leaves such jobs to the sweeper.
func (p *LoggerPlugin) SetRelayJobPoller(poller jobaccounting.RelayJobPoller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.relayJobPoller = poller
}

func (p *LoggerPlugin) SetBatchUsageReporter(reporter jobaccounting.UsageReporter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batchUsageReporter = reporter
}

// SetSettlementTracer sets the tracer emitSettlementSpan uses. Called at bootstrap
// and on reload (the plugin instance is rebuilt); nil disables the bridge.
func (p *LoggerPlugin) SetSettlementTracer(tracer schemas.Tracer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settlementTracer = tracer
}

// StartBatchAccountingSweeper starts the sweep that settles finished batch jobs every interval,
// claiming each job through leases so one process settles it, and returns the function that stops it.
func (p *LoggerPlugin) StartBatchAccountingSweeper(fetcher jobaccounting.BatchResultFetcher, interval time.Duration, leases *livestore.Table[string, jobaccounting.PollLease]) context.CancelFunc {
	if fetcher == nil || p.store == nil || p.batchStore == nil || p.pricingManager == nil {
		if p.logger != nil {
			p.logger.Warn("batch accounting sweeper not started: missing fetcher, store, batch store, or pricing manager")
		}
		return func() {}
	}
	if leases == nil && p.logger != nil {
		p.logger.Debug("batch accounting sweeper starting without poll leases")
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	// Cleanup sets p.closed and cancels the sweeper under this same lock before it
	// reaches p.wg.Wait(), so checking it here is what keeps the wg.Add below from
	// racing that Wait — a reload wiring a sweeper onto an instance already shutting
	// down would otherwise violate the WaitGroup contract and start a goroutine
	// writing through a closed plugin.
	if p.closed.Load() {
		p.mu.Unlock()
		cancel()
		if p.logger != nil {
			p.logger.Warn("batch accounting sweeper not started: logging plugin is shutting down")
		}
		return func() {}
	}
	if p.batchSweeperCancel != nil {
		p.batchSweeperCancel()
	}
	p.batchSweeperCancel = cancel
	usageReporter := p.batchUsageReporter
	// Counted under the lock: Cleanup sets closed and reaches wg.Wait() under the same
	// lock, so the Add can never land behind the Wait.
	p.wg.Add(1)
	p.mu.Unlock()
	claimedBy := p.batchRunnerID("batch-sweeper")
	sweeper := jobaccounting.NewBatchSweeper(p.batchStore, p.store, p.pricingManager, fetcher, p, usageReporter, jobaccounting.SweeperConfig{
		Interval:  interval,
		ClaimedBy: claimedBy,
		Leases:    leases,
		Logger:    p.logger,
	})
	go func() {
		defer p.wg.Done()
		sweeper.Run(ctx)
	}()
	return cancel
}

// StartVideoAccountingSweeper runs the video job sweeper. It is a second sweeper
// rather than a second kind on the batch one: each kind polls its provider through
// its own client, and the two run on very different clocks — a batch is checked
// every few minutes for hours, a video every thirty seconds for a few minutes.
func (p *LoggerPlugin) StartVideoAccountingSweeper(retriever jobaccounting.VideoRetriever, interval time.Duration, leases *livestore.Table[string, jobaccounting.PollLease]) context.CancelFunc {
	if retriever == nil || p.store == nil || p.batchStore == nil || p.pricingManager == nil {
		if p.logger != nil {
			p.logger.Warn("video accounting sweeper not started: missing retriever, store, job store, or pricing manager")
		}
		return func() {}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	// Same shutdown race as the batch sweeper: Cleanup sets closed and cancels under
	// this lock before reaching wg.Wait().
	if p.closed.Load() {
		p.mu.Unlock()
		cancel()
		if p.logger != nil {
			p.logger.Warn("video accounting sweeper not started: logging plugin is shutting down")
		}
		return func() {}
	}
	if p.videoSweeperCancel != nil {
		p.videoSweeperCancel()
	}
	p.videoSweeperCancel = cancel
	usageReporter := p.batchUsageReporter
	// Counted under the lock: Cleanup sets closed and reaches wg.Wait() under the same
	// lock, so the Add can never land behind the Wait.
	p.wg.Add(1)
	p.mu.Unlock()
	sweeper := jobaccounting.NewVideoSweeper(p.batchStore, p.store, p.pricingManager, retriever, p, usageReporter, jobaccounting.SweeperConfig{
		Interval:  interval,
		ClaimedBy: p.batchRunnerID("video-sweeper"),
		Leases:    leases,
		Logger:    p.logger,
	})
	go func() {
		defer p.wg.Done()
		sweeper.Run(ctx)
	}()
	return cancel
}

// StartInteractionAccountingSweeper runs the interaction sweeper, which settles stored runs no
// client read to the end. It is its own sweeper for the same reason video is: it polls through its
// own client, and a Deep Research run is checked every minute or so for up to an hour.
func (p *LoggerPlugin) StartInteractionAccountingSweeper(poller jobaccounting.InteractionPoller, interval time.Duration, leases *livestore.Table[string, jobaccounting.PollLease]) context.CancelFunc {
	if poller == nil || p.store == nil || p.batchStore == nil || p.pricingManager == nil {
		if p.logger != nil {
			p.logger.Warn("interaction accounting sweeper not started: missing poller, store, job store, or pricing manager")
		}
		return func() {}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	// Same shutdown race as the batch sweeper: Cleanup sets closed and cancels under
	// this lock before reaching wg.Wait().
	if p.closed.Load() {
		p.mu.Unlock()
		cancel()
		if p.logger != nil {
			p.logger.Warn("interaction accounting sweeper not started: logging plugin is shutting down")
		}
		return func() {}
	}
	if p.interactionSweeperCancel != nil {
		p.interactionSweeperCancel()
	}
	p.interactionSweeperCancel = cancel
	usageReporter := p.batchUsageReporter
	// Counted under the lock: Cleanup sets closed and reaches wg.Wait() under the same
	// lock, so the Add can never land behind the Wait.
	p.wg.Add(1)
	p.mu.Unlock()
	sweeper := jobaccounting.NewInteractionSweeper(p.batchStore, p.store, p.pricingManager, poller, p, usageReporter, jobaccounting.SweeperConfig{
		Interval:  interval,
		ClaimedBy: p.batchRunnerID("interaction-sweeper"),
		Leases:    leases,
		Logger:    p.logger,
	})
	go func() {
		defer p.wg.Done()
		sweeper.Run(ctx)
	}()
	return cancel
}

// StartResponseAccountingSweeper runs the background response sweeper, which settles the responses
// no client polled to the end. It is its own sweeper for the same reason the other kinds are: it
// reads through its own client, and each kind's rows are only ever handed to its own settler.
func (p *LoggerPlugin) StartResponseAccountingSweeper(poller jobaccounting.ResponsePoller, interval time.Duration, leases *livestore.Table[string, jobaccounting.PollLease]) context.CancelFunc {
	if poller == nil || p.store == nil || p.batchStore == nil || p.pricingManager == nil {
		if p.logger != nil {
			p.logger.Warn("response accounting sweeper not started: missing poller, store, job store, or pricing manager")
		}
		return func() {}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	// Same shutdown race as the batch sweeper: Cleanup sets closed and cancels under
	// this lock before reaching wg.Wait().
	if p.closed.Load() {
		p.mu.Unlock()
		cancel()
		if p.logger != nil {
			p.logger.Warn("response accounting sweeper not started: logging plugin is shutting down")
		}
		return func() {}
	}
	if p.responseSweeperCancel != nil {
		p.responseSweeperCancel()
	}
	p.responseSweeperCancel = cancel
	usageReporter := p.batchUsageReporter
	// Counted under the lock: Cleanup sets closed and reaches wg.Wait() under the same
	// lock, so the Add can never land behind the Wait.
	p.wg.Add(1)
	p.mu.Unlock()
	sweeper := jobaccounting.NewResponseSweeper(p.batchStore, p.store, p.pricingManager, poller, p, usageReporter, jobaccounting.SweeperConfig{
		Interval:  interval,
		ClaimedBy: p.batchRunnerID("response-sweeper"),
		Leases:    leases,
		Logger:    p.logger,
	})
	go func() {
		defer p.wg.Done()
		sweeper.Run(ctx)
	}()
	return cancel
}

// GetName returns the name of the plugin
func (p *LoggerPlugin) GetName() string {
	return PluginName
}

// HTTPTransportPreAuthHook is a no-op: this plugin does no credential work, so it has
// nothing to do before the transport authenticates the request (HTTPTransportPlugin interface).
func (*LoggerPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook is not used for this plugin
func (p *LoggerPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPostHook is not used for this plugin
func (p *LoggerPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return nil
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (p *LoggerPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes through streaming chunks unchanged
func (p *LoggerPlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

func requestHeaderFromContext(ctx *schemas.BifrostContext, name string) string {
	allHeaders, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	if value := allHeaders[strings.ToLower(name)]; value != "" {
		return value
	}
	for key, value := range allHeaders {
		if strings.EqualFold(key, name) && value != "" {
			return value
		}
	}
	return ""
}

// userAgentFromContext returns the raw HTTP User-Agent of the calling client from
// the request header map, or "" when absent. Keys in the map are lowercased, so
// the lookup is case-insensitive. The value is stored verbatim on the log entry;
// mapping it to a client app happens in the UI.
func userAgentFromContext(ctx *schemas.BifrostContext) string {
	if ua := requestHeaderFromContext(ctx, "user-agent"); ua != "" {
		return ua
	}
	ua, _ := ctx.Value(schemas.BifrostContextKeyUserAgent).(string)
	return ua
}

// clientIPFromContext returns the caller IP the transport set, clamped to the client_ip column, or "" when capture is off.
func (p *LoggerPlugin) clientIPFromContext(ctx *schemas.BifrostContext) string {
	if !p.captureClientIP {
		return ""
	}
	clientIP, _ := ctx.Value(schemas.BifrostContextKeyClientIP).(string)
	return clampString(clientIP, maxPersistedClientIPLen)
}

// optionalString returns nil for "" so absent values stay NULL.
func optionalString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// captureLoggingHeaders extracts configured logging headers and x-bf-lh-* prefixed headers
// from the request context, dropping any key under schemas.LoadBalancerMetadataPrefix.
// Returns a new metadata map, or nil if no headers were captured.
// System entries (e.g. isAsyncRequest) and the virtual key's metadata (mergeVirtualKeyMetadata)
// should be applied AFTER calling this so they take precedence.
func (p *LoggerPlugin) captureLoggingHeaders(ctx *schemas.BifrostContext) map[string]interface{} {
	allHeaders, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	if allHeaders == nil {
		return nil
	}

	var metadata map[string]any

	// Check configured logging headers (supports wildcard patterns like "x-custom-*")
	for _, h := range p.live.Singletons.ClientSettings.Get().LoggingHeaders {
		pattern := strings.ToLower(strings.TrimSpace(h))
		for hKey, hVal := range allHeaders {
			if schemas.MatchHeaderPattern(hKey, pattern) {
				if metadata == nil {
					metadata = make(map[string]any)
				}
				metadata[hKey] = hVal
			}
		}
	}

	// Check x-bf-lh-* prefixed headers
	for key, val := range allHeaders {
		if labelName, ok := strings.CutPrefix(key, "x-bf-lh-"); ok && labelName != "" {
			if metadata == nil {
				metadata = make(map[string]any)
			}
			metadata[labelName] = val
		}
	}

	// Include x-bf-dim-* dimensions in metadata.
	if dims, ok := ctx.Value(schemas.BifrostContextKeyDimensions).(map[string]string); ok {
		for k, v := range dims {
			if metadata == nil {
				metadata = make(map[string]any)
			}
			if _, exists := metadata[k]; !exists {
				metadata[k] = v
			}
		}
	}

	// The load balancer's prefix is reserved for the routing decision mergeLoadBalancerMetadata
	// adds from the context: a caller key under it would read as a decision that was never made.
	for key := range metadata {
		if strings.HasPrefix(key, schemas.LoadBalancerMetadataPrefix) {
			delete(metadata, key)
		}
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

// PreRequestHook implements schemas.LLMPlugin (no-op — required for plugin indexing).
func (p *LoggerPlugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}

// logRequestTimestamp uses the same request start as governance accounting.
func logRequestTimestamp(ctx *schemas.BifrostContext, key schemas.BifrostContextKey) time.Time {
	startedAt, _ := ctx.Value(key).(time.Time)
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	return startedAt.UTC()
}

// PreLLMHook is called before a request is processed - FULLY ASYNC, NO DATABASE I/O
// Parameters:
//   - ctx: The Bifrost context
//   - req: The Bifrost request
//
// Returns:
//   - *schemas.BifrostRequest: The processed request
//   - *schemas.LLMPluginShortCircuit: The plugin short circuit if the request is not allowed
//   - error: Any error that occurred during processing
func (p *LoggerPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if ctx == nil {
		// Log error but don't fail the request
		p.logger.Error("context is nil in PreLLMHook")
		return req, nil, nil
	}

	// Extract request ID from context
	requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok || requestID == "" {
		// Log error but don't fail the request
		p.logger.Error("request-id not found in context or is empty")
		return req, nil, nil
	}

	// A live session is one row: only the unit that opens it registers, under the session's id.
	liveUnit := liveUnitKind(ctx)
	if liveUnit != "" {
		if !liveFlag(ctx, schemas.BifrostContextKeyLiveSessionStart) {
			return req, nil, nil
		}
		if sessionID := liveSessionID(ctx); sessionID != "" {
			requestID = sessionID
		}
	}
	if p.batchStore != nil && req.ResponsesRequest != nil {
		ctx.SetValue(schemas.BifrostContextKeyJobAccounting, true)
	}
	createdTimestamp := logRequestTimestamp(ctx, schemas.BifrostContextKeyRequestStartTime)

	p.logger.Debug("PreLLMHook: request %s type=%q", requestID, req.RequestType)

	// If request type is streaming we create a stream accumulator via the tracer
	if bifrost.IsStreamRequestType(req.RequestType) {
		tracer, traceID, err := bifrost.GetTracerFromContext(ctx)
		if err == nil && tracer != nil && traceID != "" {
			tracer.CreateStreamAccumulator(traceID, createdTimestamp)
		}
	}

	provider, model, _ := req.GetRequestFields()

	// The provider and model can point into the decoded request body: copy
	// them, so a queued row (content logging off included) does not keep the
	// body alive.
	initialData := &InitialLogData{
		Provider: strings.Clone(string(provider)),
		Model:    strings.Clone(model),
		Object:   string(req.RequestType),
	}
	if req.RequestType == schemas.RealtimeRequest {
		initialData.Object = "realtime.turn"
	}
	if liveUnit != "" {
		initialData.Object = liveSessionObject
	}
	if req.RequestType == schemas.SpeechStreamRequest {
		if speechSession, _ := ctx.Value(schemas.BifrostContextKeySpeechSession).(bool); speechSession {
			initialData.Object = speechSessionObject
		}
	}

	// Capture the raw User-Agent of the calling client (stored verbatim; the UI
	// maps it to a client app such as Claude Code, Codex, or Cursor).
	initialData.UserAgent = userAgentFromContext(ctx)
	initialData.ClientIP = p.clientIPFromContext(ctx)
	initialData.AgentCorrelationID = requestHeaderFromContext(ctx, "x-bf-agent-correlation-id")
	initialData.App = p.detectAppFromUserAgent(initialData.UserAgent)
	if appKey := schemas.AppKeyFromName(initialData.App); appKey != "" {
		ctx.SetValue(schemas.BifrostContextKeyApp, appKey)
	}

	// Capture while content is on, and also while a layer stamped after ours could still turn it on:
	// governance resolves some callers and admits a named project after this hook (the passthrough
	// path, and any request that names a project), and core stamps the provider key only once it picks
	// one. PostLLMHook applies the final policy and drops whatever it does not allow, and the
	// processing notification below never carries input captured this way.
	if req.PassthroughRequest != nil {
		initialData.PassthroughMethod = req.PassthroughRequest.Method
		initialData.PassthroughPath = req.PassthroughRequest.Path
	}
	captureProvisional := contentDecisionPending(ctx, contentScopeLLM)
	requestContentPolicy := p.resolveContentPolicy(ctx)
	if requestContentPolicy.storeContent || captureProvisional {
		p.captureRequestInput(ctx, req, initialData)
	}

	// Capture configured logging headers and x-bf-lh-* headers into metadata first
	initialData.Metadata = mergeVirtualKeyMetadata(mergeRealtimeMetadata(p.captureLoggingHeaders(ctx), ctx), ctx)

	if req.ResponsesRequest != nil && req.ResponsesRequest.GatewaySafeguardReview {
		initialData.Safeguards = &logstore.LogSafeguards{Requested: true, Await: req.ResponsesRequest.GatewaySafeguardLog}
	}
	if stage := req.SafeguardStage(); stage != 0 {
		initialData.Safeguards = &logstore.LogSafeguards{Stage: stage}
	}
	// System entries are set after so they take precedence over dynamic header values
	if isAsync, ok := ctx.Value(schemas.BifrostIsAsyncRequest).(bool); ok && isAsync {
		if initialData.Metadata == nil {
			initialData.Metadata = make(map[string]interface{})
		}
		initialData.Metadata["isAsyncRequest"] = true
	}

	// If fallback request ID is present, use it instead of the primary request ID
	// Determine effective request ID (fallback override)
	effectiveRequestID := requestID
	var parentRequestID string
	if directParentRequestID, ok := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); ok && directParentRequestID != "" && directParentRequestID != requestID {
		// A live session's units name the session as their parent; the session row itself is the root.
		parentRequestID = directParentRequestID
	}
	fallbackRequestID, ok := ctx.Value(schemas.BifrostContextKeyFallbackRequestID).(string)
	if ok && fallbackRequestID != "" {
		effectiveRequestID = fallbackRequestID
		// A fallback attempt always nests under the primary request, even when the
		// client supplied a session id via baggage. Leaving the session id here
		// would point the attempt at a string that is not a log row, so the
		// grouped log view could not collapse the chain — and if that string
		// happened to collide with a real request id, the attempt would nest under
		// an unrelated request. The session id stays on the primary row, which is
		// what the session view lists.
		parentRequestID = requestID
	}

	fallbackIndex := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex)
	// Get routing engines array
	routingEngines := []string{}
	if engines, ok := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string); ok {
		routingEngines = engines
	}

	initialData.RoutingEngineUsed = routingEngines
	initialData.Status = logStatusProcessing

	// Store input data in pendingLogs for later combination with PostLLMHook output.
	// No DB write here - the write is deferred to PostLLMHook to halve total writes.
	pending := &PendingLogData{
		RequestID:          effectiveRequestID,
		ParentRequestID:    parentRequestID,
		Timestamp:          createdTimestamp,
		FallbackIndex:      fallbackIndex,
		RoutingEnginesUsed: routingEngines,
		InitialData:        initialData,
		CreatedAt:          time.Now(),
		Status:             logStatusProcessing,
		ProvisionalInput:   captureProvisional,
		ContentPolicy:      &requestContentPolicy,
	}
	if liveUnit != "" {
		pending.Live = &liveSessionState{}
	}
	// Seed LastActivity so the first idle-eviction check has a baseline even if no
	// PostLLMHook chunk has fired yet.
	pending.LastActivity.Store(pending.CreatedAt.UnixNano())
	p.pendingLogsEntries.Store(effectiveRequestID, pending)
	// Call callback synchronously for immediate UI feedback (WebSocket "processing" notification).
	// The entry does not exist in the DB yet - it will be written when PostLLMHook fires.
	initialEntry := buildInitialLogEntry(pending)
	if captureProvisional || !p.contentLoggingEnabled(ctx) {
		// Subscribers see this entry before governance has decided for the key or project, so it
		// carries no input until the final policy in PostLLMHook says it may.
		dropCapturedInput(initialEntry)
	}
	p.notifyLogCallbacks(p.ctx, initialEntry)
	return req, nil, nil
}

// PostLLMHook is called after a response is received - FULLY ASYNC, NO DATABASE I/O
// Parameters:
//   - ctx: The Bifrost context
//   - result: The Bifrost response to be processed
//   - bifrostErr: The Bifrost error to be processed
//
// Returns:
//   - *schemas.BifrostResponse: The processed response
//   - *schemas.BifrostError: The processed error
//   - error: Any error that occurred during processing
func (p *LoggerPlugin) PostLLMHook(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		// Log error but don't fail the request
		p.logger.Error("context is nil in PostLLMHook")
		return result, bifrostErr, nil
	}
	requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok || requestID == "" {
		p.logger.Error("request-id not found in context or is empty")
		return result, bifrostErr, nil
	}
	if kind := liveUnitKind(ctx); kind != "" {
		return p.postLiveUnit(ctx, kind, result, bifrostErr)
	}
	// If fallback request ID is present, use it instead of the primary request ID
	fallbackRequestID, ok := ctx.Value(schemas.BifrostContextKeyFallbackRequestID).(string)
	if ok && fallbackRequestID != "" {
		requestID = fallbackRequestID
	}
	requestType, provider, originalModelRequested, resolvedModelUsed := bifrost.GetResponseFields(result, bifrostErr)
	resolvedKeyAlias := bifrost.GetResponseRoutingInfo(result, bifrostErr).ResolvedKeyAlias
	shouldStoreRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
	contentLoggingEnabled := p.contentLoggingEnabled(ctx)
	guardrailMetadata := guardrailMetadataForLog(ctx, result)
	if result != nil && guardrailMetadata != nil {
		result.GetExtraFields().GuardrailDebug = guardrailMetadata.Clone()
	}
	routingMetadata := routingMetadataForLog(ctx, result)
	if result != nil && routingMetadata != nil {
		result.GetExtraFields().RoutingMetadata = routingMetadata.Clone()
	}

	isFinalChunk := bifrost.IsFinalChunk(ctx)

	p.logger.Debug("PostLLMHook: request %s type=%q isFinalChunk=%v hasError=%v", requestID, requestType, isFinalChunk, bifrostErr != nil)

	// Retrieve pending input data from PreLLMHook. A terminal call takes the entry
	// under the request's claim lock together with the eviction marker, so the
	// stale sweep can never interleave between the two (see persistEvictedPartial).
	var pendingVal any
	var hasPending, evicted bool
	isTerminal := !bifrost.IsStreamRequestType(requestType) || isFinalChunk || bifrostErr != nil
	if isTerminal {
		lock := p.pendingClaimLock(requestID)
		lock.Lock()
		pendingVal, hasPending = p.pendingLogsEntries.LoadAndDelete(requestID)
		if !hasPending {
			_, evicted = p.evictedPartials.LoadAndDelete(requestID)
		}
		lock.Unlock()
	} else {
		pendingVal, hasPending = p.pendingLogsEntries.Load(requestID)
	}

	p.logger.Debug("PostLLMHook: pending data lookup for request %s: found=%v", requestID, hasPending)

	// A stream that resumes after its pending entry was evicted keeps feeding the
	// accumulator from its non-final chunks, so the terminal reconcile below
	// carries the resumed output too. Decided by the in-memory marker only; no
	// chunk ever probes the DB.
	if !hasPending && !isTerminal && result != nil && requestType != schemas.RealtimeRequest {
		if _, marked := p.evictedPartials.Load(requestID); marked {
			if tracer, traceID, err := bifrost.GetTracerFromContext(ctx); err == nil && tracer != nil && traceID != "" {
				tracer.ProcessStreamingChunk(ctx, traceID, false, result, nil)
			}
			return result, bifrostErr, nil
		}
	}

	// Evicted-pending recovery: a request idle past pendingLogTTL had its pending
	// entry dropped, but cleanupStalePendingLogs persisted a partial "processing"
	// row first. On a terminal call, run the normal completion flow on a stub
	// pending with no input and reconcile the result onto that row with an UPDATE
	// (see persistCompletedEntry) instead of losing the log. Presence is decided
	// by the in-memory marker first (set at eviction only once the partial insert
	// was queued, so it is reliable even while that insert is still in flight);
	// only a miss, e.g. a row persisted by a previous process, falls back to a
	// bounded DB probe on p.ctx, since the request ctx may already be cancelled on
	// timeout.
	if !hasPending && isTerminal {
		present := evicted
		if !present {
			probeCtx, cancelProbe := context.WithTimeout(p.ctx, evictedPartialProbeTimeout)
			ok, perr := p.store.IsLogEntryPresent(probeCtx, requestID)
			cancelProbe()
			if perr == nil && ok {
				present = true
			}
		}
		if present {
			p.logger.Warn("no pending log data found for request %s, reconciling output onto persisted partial row", requestID)
			// Object/Provider/Model are rewritten with the values the row already
			// has; every other input column stays zero, so the UPDATE leaves the
			// partial row's input and metadata intact.
			pendingVal, hasPending = &PendingLogData{
				RequestID:      requestID,
				CreatedAt:      time.Now(),
				EvictedPartial: true,
				InitialData: &InitialLogData{
					Object:   string(requestType),
					Provider: strings.Clone(string(provider)),
					Model:    strings.Clone(originalModelRequested),
				},
			}, true
		}
	}

	if !hasPending {
		// If we have an error (e.g., cancellation/timeout), still write a minimal error entry
		// so the error is visible in logs. Without PreLLMHook's DB insert, silently returning
		// here means the error is completely lost.
		if bifrostErr != nil {
			p.logger.Warn("no pending log data found for request %s, writing minimal error entry", requestID)
			entry := &logstore.Log{
				ID:        requestID,
				Provider:  strings.Clone(string(bifrostErr.ExtraFields.Provider)),
				Status:    logStatusForError(bifrostErr),
				Object:    string(requestType),
				Stream:    bifrost.IsStreamRequestType(requestType),
				Timestamp: logRequestTimestamp(ctx, schemas.BifrostContextKeyRequestStartTime),
				CreatedAt: time.Now().UTC(),
			}
			if agentCorrelationID := requestHeaderFromContext(ctx, "x-bf-agent-correlation-id"); agentCorrelationID != "" {
				agentCorrelationID = clampString(agentCorrelationID, maxPersistedAgentCorrelationIDLen)
				entry.AgentCorrelationID = &agentCorrelationID
			}
			if ua := userAgentFromContext(ctx); ua != "" {
				entry.UserAgent = &ua
				if app := p.detectAppFromUserAgent(ua); app != "" {
					entry.App = &app
				}
			}
			entry.ClientIP = optionalString(p.clientIPFromContext(ctx))
			entry.MetadataParsed = mergeVirtualKeyMetadata(mergeLoadBalancerMetadata(mergeRealtimeMetadata(p.captureLoggingHeaders(ctx), ctx), ctx), ctx)
			if isAsync, ok := ctx.Value(schemas.BifrostIsAsyncRequest).(bool); ok && isAsync {
				if entry.MetadataParsed == nil {
					entry.MetadataParsed = make(map[string]interface{})
				}
				entry.MetadataParsed["isAsyncRequest"] = true
			}
			if projectID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID); projectID != "" {
				entry.ProjectID = &projectID
			}
			if projectName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectName); projectName != "" {
				entry.ProjectName = &projectName
			}
			applyModelAlias(entry, originalModelRequested, resolvedModelUsed)
			applyResolvedAliasInfo(entry, resolvedKeyAlias)
			// A passthrough call still gets its tag; with no pending entry there is no route or
			// captured content, so it keeps its passthrough type and is never parsed.
			tagPassthroughEntry(ctx, entry, nil, false)
			// Read here rather than with the rest of the governance fields below:
			// this branch runs before the non-final-chunk fast path, and it is only
			// reached on an error with no pending entry, so the lookups stay off the
			// path that fast path exists to keep cheap.
			complexityTier := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityTier)
			complexityMechanism := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityMechanism)
			sessionID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySessionID)
			complexityScore, hasComplexityScore := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64)
			if complexityTier != "" {
				entry.ComplexityTier = &complexityTier
			}
			if complexityMechanism != "" {
				entry.ComplexityMechanism = &complexityMechanism
			}
			if sessionID != "" {
				entry.SessionID = &sessionID
			}
			if hasComplexityScore {
				entry.ComplexityScore = &complexityScore
			}
			applyModelRoutingFields(ctx, entry)
			entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, contentLoggingEnabled, shouldStoreRaw)
			entry.GuardrailDebugParsed = guardrailMetadata
			entry.RoutingMetadataParsed = routingMetadata
			p.applyInternalCallCosts(ctx, entry, guardrailMetadata)
			if nodeID, _ := p.clusterNodeID.Load().(string); nodeID != "" {
				entry.ClusterNodeID = &nodeID
			}
			applyLargePayloadPreviewsToEntry(ctx, entry, contentLoggingEnabled)
			p.storeOrEnqueueEntry(ctx, entry, p.makePostWriteCallback(nil))
		} else {
			p.logger.Warn("no pending log data found for request %s, skipping log write", requestID)
		}
		return result, bifrostErr, nil
	}

	pending := pendingVal.(*PendingLogData)

	// Refresh the idle clock on every PostLLMHook call (notably each streaming
	// chunk) so a long-running stream is not evicted by cleanupStalePendingLogs
	// before it finishes. Safe to mutate in place: pending is a pointer held in
	// the sync.Map, and LastActivity is atomic.
	pending.LastActivity.Store(time.Now().UnixNano())

	// Should never happen, but just in case
	// Fallback to request type from pending data if request type is not set
	if requestType == "" {
		requestType = schemas.RequestType(pending.InitialData.Object)
		p.logger.Warn("PostLLMHook: request type missing from response extra fields for request %s, falling back to pre-hook value %q", requestID, requestType)
	}

	var tracer schemas.Tracer
	var traceID string
	if bifrost.IsStreamRequestType(requestType) && requestType != schemas.RealtimeRequest {
		var err error
		tracer, traceID, err = bifrost.GetTracerFromContext(ctx)
		if err != nil {
			p.logger.Debug("tracer not available in logging plugin posthook: %v", err)
			// Continue with nil tracer — the rest of the code handles this gracefully
			// via `if tracer != nil && traceID != ""` guards
		}
	}

	// For non-final streaming chunks, process the accumulator synchronously
	// and skip the write queue entirely. The accumulator work (ProcessStreamingChunk)
	// is fast (mutex + append). Only final chunks, errors, and non-streaming
	// responses need a DB write.
	if bifrost.IsStreamRequestType(requestType) && requestType != schemas.RealtimeRequest && !isFinalChunk && result != nil && bifrostErr == nil {
		if tracer != nil && traceID != "" {
			tracer.ProcessStreamingChunk(ctx, traceID, false, result, bifrostErr)
		}
		return result, bifrostErr, nil
	}

	// Governance/key/prompt fields, needed only by the final/error/non-streaming
	// paths below (applyOutputFieldsToEntry). Read here, after the non-final-chunk
	// fast path, so intermediate chunks skip these ~19 locked context lookups.
	selectedKeyID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyID)
	selectedKeyName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyName)
	virtualKeyID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID)
	virtualKeyName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyName)
	routingRuleID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceRoutingRuleID)
	routingRuleName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceRoutingRuleName)
	complexityTier := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityTier)
	complexityMechanism := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityMechanism)
	sessionID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySessionID)
	complexityScore, hasComplexityScore := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64)
	selectedPromptName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedPromptName)
	selectedPromptVersion := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedPromptVersion)
	selectedPromptID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedPromptID)
	teamID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamID)
	teamName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamName)
	customerID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerID)
	customerName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerName)
	userID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserID)
	userName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserName)
	businessUnitID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitID)
	businessUnitName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitName)
	numberOfRetries := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyNumberOfRetries)
	attemptTrail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	projectID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID)
	projectName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectName)

	// Extract routing engine logs from context before entering goroutine
	routingEngineLogs := formatRoutingEngineLogs(ctx.GetRoutingEngineLogs())
	if requestType == schemas.RealtimeRequest {
		if resolvedRealtimeSessionID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRealtimeSessionID); resolvedRealtimeSessionID != "" {
			pending.ParentRequestID = resolvedRealtimeSessionID
		}
		pending.InitialData.Metadata = mergeRealtimeMetadata(pending.InitialData.Metadata, ctx)
		if routingEngines, ok := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string); ok {
			pending.InitialData.RoutingEngineUsed = routingEngines
			pending.RoutingEnginesUsed = routingEngines
		}
	}

	// Build the complete log entry with input (from PreLLMHook) + output (from PostLLMHook)
	entry := buildCompleteLogEntryFromPending(pending)
	if !contentLoggingEnabled {
		// The final policy is stricter than the one the inputs were captured under (a virtual key or
		// project stamped after our PreLLMHook, as on the passthrough path): take them back out.
		dropCapturedInput(entry)
	}
	tagPassthroughEntry(ctx, entry, pending.InitialData, contentLoggingEnabled)
	entry.GuardrailDebugParsed = guardrailMetadata
	entry.RoutingMetadataParsed = routingMetadata
	// Apply common output fields. For cache hits, prefer the cache-serve
	// latency stamped by the semantic cache plugin over the original provider
	// latency preserved in the cached response.
	var latency int64
	var upstreamLatency, overheadLatency *int64
	if result != nil {
		ef := result.GetExtraFields()
		latency = ef.Latency
		upstreamLatency = ef.UpstreamLatency
		overheadLatency = ef.OverheadLatency
		// Model that actually served the turn when the provider swapped models inside
		// one call. entry.Model still names what the caller asked for.
		if ef.RoutingInfo.ServerSideFallbackModel != nil {
			entry.ServerSideFallbackModel = ownedString(ef.RoutingInfo.ServerSideFallbackModel, nil)
		}
		if ef.CacheDebug != nil && ef.CacheDebug.CacheHit && ef.CacheDebug.CacheHitLatency != nil {
			latency = *ef.CacheDebug.CacheHitLatency
		}
	} else if bifrostErr != nil {
		latency = bifrostErr.ExtraFields.Latency
	}

	if entry.ServerSideFallbackModel == nil && bifrostErr != nil && bifrostErr.ExtraFields.BilledUsage != nil {
		if served := bifrostErr.ExtraFields.BilledUsage.ServerSideFallbackModel; served != nil {
			entry.ServerSideFallbackModel = ownedString(served, nil)
		}
	}
	applyOutputFieldsToEntry(entry, selectedKeyID, selectedKeyName, virtualKeyID, virtualKeyName, routingRuleID, routingRuleName, selectedPromptID, selectedPromptName, selectedPromptVersion, teamID, teamName, customerID, customerName, userID, userName, businessUnitID, businessUnitName, projectID, projectName, numberOfRetries, latency, upstreamLatency, overheadLatency, attemptTrail)
	applyUserEmail(ctx, entry)
	if complexityTier != "" {
		entry.ComplexityTier = &complexityTier
	}
	if complexityMechanism != "" {
		entry.ComplexityMechanism = &complexityMechanism
	}
	if sessionID != "" {
		entry.SessionID = &sessionID
	}
	if hasComplexityScore {
		entry.ComplexityScore = &complexityScore
	}
	applyModelRoutingFields(ctx, entry)
	applyResolvedAliasInfo(entry, resolvedKeyAlias)
	// Attach cluster governance metadata for disconnected node usage recovery
	if nodeID, _ := p.clusterNodeID.Load().(string); nodeID != "" {
		entry.ClusterNodeID = &nodeID
	}
	if budgetIDs, ok := ctx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs).([]string); ok && len(budgetIDs) > 0 {
		entry.BudgetIDsParsed = budgetIDs
	}
	if rateLimitIDs, ok := ctx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string); ok && len(rateLimitIDs) > 0 {
		entry.RateLimitIDsParsed = rateLimitIDs
	}
	if teamIDs, ok := ctx.Value(schemas.BifrostContextKeyGovernanceTeamIDs).([]string); ok && len(teamIDs) > 0 {
		entry.TeamIDsParsed = teamIDs
	}
	if teamNames, ok := ctx.Value(schemas.BifrostContextKeyGovernanceTeamNames).([]string); ok && len(teamNames) > 0 {
		entry.TeamNamesParsed = teamNames
	}
	if buIDs, ok := ctx.Value(schemas.BifrostContextKeyGovernanceBusinessUnitIDs).([]string); ok && len(buIDs) > 0 {
		entry.BusinessUnitIDsParsed = buIDs
	}
	if buNames, ok := ctx.Value(schemas.BifrostContextKeyGovernanceBusinessUnitNames).([]string); ok && len(buNames) > 0 {
		entry.BusinessUnitNamesParsed = buNames
	}
	if customerIDs, ok := ctx.Value(schemas.BifrostContextKeyGovernanceCustomerIDs).([]string); ok && len(customerIDs) > 0 {
		entry.CustomerIDsParsed = customerIDs
	}
	if customerNames, ok := ctx.Value(schemas.BifrostContextKeyGovernanceCustomerNames).([]string); ok && len(customerNames) > 0 {
		entry.CustomerNamesParsed = customerNames
	}
	applyGrantAttribution(ctx, entry)
	entry.MetadataParsed = pending.InitialData.Metadata
	if pending.InitialData.Safeguards != nil {
		safeguards := *pending.InitialData.Safeguards
		if bifrostErr != nil {
			safeguards.Await = nil // A failed response has no tool calls to wait on.
		}
		entry.SafeguardsParsed = &safeguards
	}
	if outcomes, available := nativeSafeguardOutcomes(result); outcomes != nil {
		entry.SafeguardsParsed = addSafeguardOutcomes(entry.SafeguardsParsed, outcomes)
		if !available {
			entry.SafeguardsParsed.Outcome = "unavailable"
		}
	}
	entry.MetadataParsed = mergeRealtimeMetadata(entry.MetadataParsed, ctx)
	entry.MetadataParsed = mergeLoadBalancerMetadata(entry.MetadataParsed, ctx)
	// Merged again here, not only in PreLLMHook: on the passthrough path governance stamps the key
	// after our PreLLMHook has run.
	entry.MetadataParsed = mergeVirtualKeyMetadata(entry.MetadataParsed, ctx)
	if pending.EvictedPartial {
		// The stub carries no request metadata; the merges above can still produce
		// a small map, which would replace the partial row's metadata column.
		entry.MetadataParsed = nil
	}
	entry.RoutingEngineLogs = routingEngineLogs

	// Path A: Error with nil result
	if result == nil && bifrostErr != nil {
		entry.Status = logStatusForError(bifrostErr)
		applyModelAlias(entry, originalModelRequested, resolvedModelUsed)
		if bifrost.IsStreamRequestType(requestType) {
			entry.Stream = true
		}

		// For streaming errors, finalize and read accumulated chunks so logs retain pre-error stream metadata
		if bifrost.IsStreamRequestType(requestType) &&
			requestType != schemas.RealtimeRequest &&
			tracer != nil &&
			traceID != "" {
			if accResult := tracer.ProcessStreamingChunk(ctx, traceID, true, result, bifrostErr); accResult != nil {
				if streamResponse := convertToProcessedStreamResponse(accResult, requestType); streamResponse != nil {
					p.applyStreamingOutputToEntry(entry, streamResponse, shouldStoreRaw, contentLoggingEnabled)
				}
			}
			tracer.CleanupStreamAccumulator(traceID)
		}

		entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, contentLoggingEnabled, shouldStoreRaw)
		if shouldStoreRaw && contentLoggingEnabled {
			if bifrostErr.ExtraFields.RawRequest != nil {
				rawReqBytes, err := sonic.Marshal(bifrostErr.ExtraFields.RawRequest)
				if err == nil {
					entry.RawRequest = string(rawReqBytes)
				}
			}

			if entry.RawResponse == "" && bifrostErr.ExtraFields.RawResponse != nil {
				rawRespBytes, err := sonic.Marshal(bifrostErr.ExtraFields.RawResponse)
				if err == nil {
					entry.RawResponse = string(rawRespBytes)
				}
			}
		}
		// The request failed/was cancelled but the provider still
		// processed tokens (carried on BilledUsage). Record cost + tokens so the
		// logs DB reflects what we were actually billed, mirroring the governance
		// budget.
		p.applyErrorBillingFromBilledUsage(ctx, entry, bifrostErr.ExtraFields.BilledUsage, requestType)
		p.recordInterruptedJob(entry, bifrostErr)
		p.applyInternalCallCosts(ctx, entry, guardrailMetadata)
		applyLargePayloadPreviewsToEntry(ctx, entry, contentLoggingEnabled)
		p.persistCompletedEntry(ctx, entry, pending.EvictedPartial)
		p.scheduleDeferredUsageUpdate(ctx, requestID, entry.TokenUsageParsed != nil)
		return result, bifrostErr, nil
	}

	// Path B: Streaming final chunk
	if bifrost.IsStreamRequestType(requestType) && requestType != schemas.RealtimeRequest {
		var streamResponse *streaming.ProcessedStreamResponse
		if tracer != nil && traceID != "" {
			accResult := tracer.ProcessStreamingChunk(ctx, traceID, isFinalChunk, result, bifrostErr)
			if accResult != nil {
				streamResponse = convertToProcessedStreamResponse(accResult, requestType)
			}
		}

		if bifrostErr != nil {
			entry.Status = logStatusForError(bifrostErr)
			entry.Stream = true
			applyModelAlias(entry, originalModelRequested, resolvedModelUsed)
			entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, contentLoggingEnabled, shouldStoreRaw)
			// Backfill raw request/response on streaming-error path so cancellation/timeout
			// log entries still carry raw payloads when content logging + raw storage are
			// enabled. Mirrors the non-streaming Path A pattern at line 872. Prefer the
			// accumulator-captured raw bytes (streamResponse), then fall back to whatever
			// the provider attached to the BifrostError.
			if shouldStoreRaw && contentLoggingEnabled {
				if entry.RawRequest == "" {
					if streamResponse != nil && streamResponse.RawRequest != nil && *streamResponse.RawRequest != nil {
						switch raw := (*streamResponse.RawRequest).(type) {
						case string:
							entry.RawRequest = raw
						default:
							if rawReqBytes, err := sonic.Marshal(raw); err == nil {
								entry.RawRequest = string(rawReqBytes)
							}
						}
					} else if bifrostErr.ExtraFields.RawRequest != nil {
						if rawReqBytes, err := sonic.Marshal(bifrostErr.ExtraFields.RawRequest); err == nil {
							entry.RawRequest = string(rawReqBytes)
						}
					}
				}
				if entry.RawResponse == "" {
					if streamResponse != nil && streamResponse.Data != nil && streamResponse.Data.RawResponse != nil {
						entry.RawResponse = *streamResponse.Data.RawResponse
						entry.RawResponseFormat = streamResponse.Data.RawResponseFormat
					} else if bifrostErr.ExtraFields.RawResponse != nil {
						if rawRespBytes, err := sonic.Marshal(bifrostErr.ExtraFields.RawResponse); err == nil {
							entry.RawResponse = string(rawRespBytes)
						}
					}
				}
			}
			// A stream error can arrive with a response chunk, bypassing Path A.
			// Preserve provider-billed usage and the sidecar calls in that case.
			p.applyErrorBillingFromBilledUsage(ctx, entry, bifrostErr.ExtraFields.BilledUsage, requestType)
			p.recordInterruptedJob(entry, bifrostErr)
			p.applyInternalCallCosts(ctx, entry, guardrailMetadata)
		} else if streamResponse == nil {
			// tracer or traceID not available, or accumulator returned nil - still write what we have
			entry.Status = logStatusSuccess
			entry.Stream = true
			applyModelAlias(entry, originalModelRequested, resolvedModelUsed)
			// Without an accumulated response, CalculateCost cannot see cache or
			// guardrail metadata. Normal accumulated streams already include both.
			p.applyInternalCallCosts(ctx, entry, guardrailMetadata)
		} else if isFinalChunk {
			// Apply streaming output fields to the entry
			entry.Stream = true
			p.applyStreamingOutputToEntry(entry, streamResponse, shouldStoreRaw, contentLoggingEnabled)
			// Read off the raw final-chunk ExtraFields, not the rebuilt streamResponse.
			if result != nil {
				applyUpstreamOverheadToEntry(entry, result.GetExtraFields())
				applyServedModel(entry, result)
			}
		}
		if entry.ErrorDetailsParsed != nil {
			entry.Status = logStatusForError(entry.ErrorDetailsParsed)
		}
		applySpeechSessionInput(entry, result, contentLoggingEnabled)
		// Backfill passthrough status_code from response (streaming path)
		if result != nil && result.PassthroughResponse != nil {
			if params, ok := entry.ParamsParsed.(*schemas.PassthroughLogParams); ok {
				params.StatusCode = result.PassthroughResponse.StatusCode
			}
			if contentLoggingEnabled && len(result.PassthroughResponse.Body) > 0 {
				entry.PassthroughResponseBody = string(result.PassthroughResponse.Body)
			}
			// Flip status for passthrough error responses (4xx/5xx from provider)
			if isPassthroughErrorResponse(result) {
				entry.Status = logStatusError
			}
			// Compute cost for streaming passthrough using StreamUsage set by the accumulator.
			if entry.Cost == nil && p.pricingManager != nil && result.PassthroughResponse.PassthroughUsage != nil {
				pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(entry.Provider))
				if cost := p.pricingManager.CalculateCost(result, pricingScopes); cost > 0 {
					entry.Cost = &cost
				}
			}
			if bifrostErr == nil && result.PassthroughResponse.ProviderJob != nil {
				p.handleInteractionJob(ctx, entry, result)
			}
		}
		if bifrostErr == nil && result != nil && result.ResponsesStreamResponse != nil &&
			result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.ProviderJob != nil {
			p.handleInteractionJob(ctx, entry, result)
		}
		// A streamed retrieve ends on the event that carries the stored response as it now stands.
		// A response that carries a ProviderJob is an Interactions run, settled above.
		if bifrostErr == nil && isFinalChunk && requestType == schemas.ResponsesRetrieveStreamRequest &&
			result != nil && result.ResponsesStreamResponse != nil &&
			(result.ResponsesStreamResponse.Response == nil || result.ResponsesStreamResponse.Response.ProviderJob == nil) {
			p.handleResponseJob(ctx, entry, requestType, result.ResponsesStreamResponse.Response)
		}
		applyLargePayloadPreviewsToEntry(ctx, entry, contentLoggingEnabled)
		if tracer != nil && traceID != "" {
			tracer.CleanupStreamAccumulator(traceID)
		}
		// Attach the per-category cost split to the accumulated stream usage so
		// log detail views can surface input / output / cache costs.
		p.attachCostBreakdown(ctx, entry, result)
		p.persistCompletedEntry(ctx, entry, pending.EvictedPartial)
		p.scheduleDeferredUsageUpdate(ctx, requestID, entry.TokenUsageParsed != nil)
		return result, bifrostErr, nil
	}

	// Path C: Non-streaming response
	if bifrostErr != nil {
		entry.Status = logStatusForError(bifrostErr)
		applyModelAlias(entry, originalModelRequested, resolvedModelUsed)
		entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, contentLoggingEnabled, shouldStoreRaw)
		// Realtime turns that fail mid-stream still need their input transcript
		// surfaced — backfill from bifrostErr.ExtraFields.RawRequest if present.
		if requestType == schemas.RealtimeRequest {
			applyRealtimeRawRequestBackfill(entry, bifrostErr.ExtraFields.RawRequest, contentLoggingEnabled, shouldStoreRaw)
			// A guardrail can block delivery after the provider completed the
			// turn. The completed response survives alongside the error; keep
			// the error status but retain the billed output, usage, and raw
			// payloads so logs and accounting reflect the provider work.
			if result != nil {
				p.applyRealtimeOutputToEntry(entry, result, shouldStoreRaw, contentLoggingEnabled)
			}
		}
	} else if result != nil {
		entry.Status = logStatusSuccess
		extraFields := result.GetExtraFields()
		applyModelAlias(entry, extraFields.OriginalModelRequested, extraFields.ResolvedModelUsed)
		if requestType == schemas.RealtimeRequest {
			p.applyRealtimeOutputToEntry(entry, result, shouldStoreRaw, contentLoggingEnabled)
		} else {
			p.applyNonStreamingOutputToEntry(entry, result, shouldStoreRaw, contentLoggingEnabled)
		}
		applyServedModel(entry, result)
		// Flip status for passthrough error responses (4xx/5xx from provider)
		if isPassthroughErrorResponse(result) {
			entry.Status = logStatusError
		}
	}
	applyLargePayloadPreviewsToEntry(ctx, entry, contentLoggingEnabled)
	if bifrostErr == nil && (requestType == schemas.BatchCreateRequest || requestType == schemas.BatchRetrieveRequest) {
		p.recordBatchJobLifecycle(entry, result)
	}
	if bifrostErr == nil && isVideoJobRequestType(requestType) {
		p.recordVideoJobLifecycle(entry, result, requestType)
	}

	// Calculate cost
	var cacheMetadata *schemas.BifrostCacheMetadata
	if result != nil {
		cacheMetadata = result.GetExtraFields().CacheDebug
	}
	entry.CacheDebugParsed = ownedCacheMetadata(cacheMetadata)
	if p.pricingManager != nil {
		pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(entry.Provider))
		if breakdown := p.pricingManager.CalculateCostBreakdown(result, pricingScopes); breakdown != nil && breakdown.TotalCost > 0 {
			cost := breakdown.TotalCost
			entry.Cost = &cost
			// Attach the per-category split (input / output / cache) to the
			// stored usage so log detail views can surface it. Preserve any
			// provider-supplied breakdown.
			if entry.TokenUsageParsed != nil && entry.TokenUsageParsed.Cost == nil {
				entry.TokenUsageParsed.Cost = breakdown
			} else if entry.TokenUsageParsed == nil {
				// No usage carrier: OCRUsageInfo has no tokens, so OCR is never
				// aliased into TokenUsageParsed. SerializeFields skips its cost
				// block when TokenUsageParsed is nil, so denormalize the split
				// directly here for the columns to reconcile to the cost column.
				entry.InputCost = breakdown.InputCost
				entry.OutputCost = breakdown.OutputCost
				entry.AdditionalCost = breakdown.AdditionalCost
			}
		}
		if bifrostErr == nil &&
			requestType == schemas.BatchResultsRequest &&
			result != nil &&
			result.BatchResultsResponse != nil {
			p.accountBatchResults(entry, result, pricingScopes)
		}
		if bifrostErr == nil &&
			requestType == schemas.VideoRetrieveRequest &&
			result != nil &&
			result.VideoGenerationResponse != nil {
			p.accountVideoResults(entry, result, pricingScopes)
		}
	}
	if bifrostErr == nil && result != nil &&
		(result.PassthroughResponse != nil && result.PassthroughResponse.ProviderJob != nil ||
			result.ResponsesResponse != nil && result.ResponsesResponse.ProviderJob != nil) {
		p.handleInteractionJob(ctx, entry, result)
	}
	// A response that carries a ProviderJob is an Interactions run, settled as an interaction above.
	if bifrostErr == nil && result != nil && result.ResponsesResponse != nil && result.ResponsesResponse.ProviderJob == nil &&
		isResponseJobRequestType(requestType) {
		p.handleResponseJob(ctx, entry, requestType, result.ResponsesResponse)
	}

	// Pre-apply denormalized fields for WebSocket callback enrichment
	if entry.SelectedKeyID != "" && entry.SelectedKeyName != "" {
		entry.SelectedKey = &schemas.Key{
			ID:   entry.SelectedKeyID,
			Name: entry.SelectedKeyName,
		}
	}
	if entry.VirtualKeyID != nil && entry.VirtualKeyName != nil && *entry.VirtualKeyID != "" && *entry.VirtualKeyName != "" {
		entry.VirtualKey = &tables.TableVirtualKey{
			ID:   *entry.VirtualKeyID,
			Name: *entry.VirtualKeyName,
		}
	}
	if entry.RoutingRuleID != nil && entry.RoutingRuleName != nil && *entry.RoutingRuleID != "" && *entry.RoutingRuleName != "" {
		entry.RoutingRule = &tables.TableRoutingRule{
			ID:   *entry.RoutingRuleID,
			Name: *entry.RoutingRuleName,
		}
	}
	p.persistCompletedEntry(ctx, entry, pending.EvictedPartial)
	p.scheduleDeferredUsageUpdate(ctx, requestID, entry.TokenUsageParsed != nil)
	return result, bifrostErr, nil
}

// persistCompletedEntry writes a completed log entry. The normal path inserts it
// through storeOrEnqueueEntry. An entry built on an evicted-partial stub instead
// reconciles onto the row persisted at eviction via the write queue's UPDATE
// lane: storeOrEnqueueEntry must be bypassed because it parks entries for
// Inject, which re-enqueues them as conflict-safe inserts that would no-op
// against the existing row and lose the output. The content policy is applied
// here since storeOrEnqueueEntry is skipped; Inject's plugin-log and overhead
// backfill is not available on this path.
func (p *LoggerPlugin) persistCompletedEntry(ctx *schemas.BifrostContext, entry *logstore.Log, reconcileFromPartial bool) {
	p.prepareRealtimeTranscriptLog(ctx, entry)
	if !reconcileFromPartial {
		p.storeOrEnqueueEntry(ctx, entry, p.makePostWriteCallback(nil))
		return
	}
	policy := p.resolveContentPolicy(ctx)
	entry.ContentHidden = !policy.visible()
	attachLogRedactionData(ctx, entry, policy.visible())
	p.enqueueLogUpdate(entry, p.makeReconcileCallback())
}

// makeReconcileCallback returns the post-write callback for a reconciling
// update. The queued entry carries output fields only, so subscribers (the
// websocket broadcast, indexers) are handed the full row re-read from the
// store with the entry's own payload laid over it: on an object-storage-backed
// store the re-read hydrates from the stored object, whose merge upload may not
// have landed yet, so the output must come from the entry that was just
// written or the notification would be missing the answer. The sparse entry is
// the fallback when the read fails.
func (p *LoggerPlugin) makeReconcileCallback() func(entry *logstore.Log) {
	return func(entry *logstore.Log) {
		if entry == nil {
			return
		}
		full, err := p.store.FindByID(p.ctx, entry.ID)
		if err != nil || full == nil {
			p.logger.Debug("reconcile callback: re-read of log %s failed, notifying with partial entry: %v", entry.ID, err)
			p.notifyLogCallbacks(p.ctx, entry)
			return
		}
		if err := entry.SerializeFields(); err == nil {
			if written, err := sonic.Marshal(logstore.ExtractPayload(entry)); err == nil {
				if err := logstore.MergePayloadFromJSON(full, written); err == nil {
					if err := full.DeserializeFields(); err != nil {
						p.logger.Debug("reconcile callback: re-parse of log %s failed: %v", entry.ID, err)
					}
				}
			}
		}
		p.notifyLogCallbacks(p.ctx, full)
	}
}

// Cleanup is called when the plugin is being shut down. It stops the
// batchWriter goroutine before it issues any further DB writes, takes over
// ownership of the write queue, and drains whatever is pending under a
// bounded wall-clock deadline (cleanupDrainTimeout). Any entries that do not
// finish within the deadline are dropped so that a slow or wedged log store
// cannot wedge the server's overall 30s shutdown budget.
func (p *LoggerPlugin) Cleanup() error {
	p.cleanupOnce.Do(func() {
		p.mu.Lock()
		// Under the same lock as the sweeper cancel, and before anything below can
		// reach p.wg.Wait(): StartBatchAccountingSweeper reads this flag while holding
		// p.mu, so once it is set no further wg.Add can slip in behind the Wait.
		p.closed.Store(true)
		if p.batchSweeperCancel != nil {
			p.batchSweeperCancel()
			p.batchSweeperCancel = nil
		}
		// Both sweepers hold a wg slot; leaving this one running would hang wg.Wait().
		if p.videoSweeperCancel != nil {
			p.videoSweeperCancel()
			p.videoSweeperCancel = nil
		}
		if p.interactionSweeperCancel != nil {
			p.interactionSweeperCancel()
			p.interactionSweeperCancel = nil
		}
		if p.responseSweeperCancel != nil {
			p.responseSweeperCancel()
			p.responseSweeperCancel = nil
		}
		p.mu.Unlock()
		if p.cleanupTicker != nil {
			p.cleanupTicker.Stop()
		}
		// Signal the cleanup worker to stop.
		close(p.done)
		// p.closed was already set above (it doubles as the sweeper-start guard),
		// which is what stops new producers before we kill batchWriter so the queue
		// does not grow while we drain it. Any producer that raced past that check is
		// absorbed by the enqueue recover path.
		// Kill batchWriter. Its current in-memory batch is handed back via
		// p.recoveredBatch; it does not issue any further DB writes.
		// One deadline starts before the writer's handoff and ends the drain:
		// the time the handoff takes comes out of the drain's budget. The
		// handoff itself waits for the writer to return, which its store
		// call does once it sees the cancelled context.
		p.shutdownDeadline = time.Now().Add(cleanupDrainTimeout)
		p.batchCancel()
		// Receiving from batchWriterDone is the ownership handoff: after this
		// point, no other goroutine reads from p.writeQueue, so we can drain
		// it ourselves. The writer returns as soon as its store call sees the
		// cancelled context; work it confirmed but did not finish (agent
		// reconciliation) comes back to the drain with the rest.
		<-p.batchWriterDone
		// Drain p.recoveredBatch and whatever is still buffered in
		// p.writeQueue under a bounded deadline.
		p.drainPending()
		// Refuse everything from here on and count what slipped in during the
		// drain (a released held row, a realtime requeue) as dropped.
		p.sealAndSweep()
		p.shedWaitingCallbacks(callbackShutdownGrace)
		// Close the channel as hygiene. The defer/recover in enqueueLogEntry
		// (writer.go:254-259) absorbs any racing producer send.
		close(p.writeQueue)
		// wg.Wait covers the cleanupWorker (exited via close(p.done)) and
		// any in-flight deferred usage updater goroutines. batchWriter has
		// already called wg.Done before closing batchWriterDone above.
		p.wg.Wait()
	})
	return nil
}

// drainPending processes p.recoveredBatch followed by any entries still
// buffered in p.writeQueue and the rows still held for a verdict, and keeps
// taking what is queued during it (requeued corrections, released rows) until
// nothing is left or the deadline passes. Runs synchronously under a wall-clock deadline;
// remaining entries past the deadline are counted as dropped.
func (p *LoggerPlugin) drainPending() {
	p.draining.Store(true)
	deadline := p.shutdownDeadline
	if deadline.IsZero() {
		deadline = time.Now().Add(cleanupDrainTimeout)
	}
	batch := p.recoveredBatch
	p.recoveredBatch = nil
	// p.batchCtx is already cancelled (that is how batchWriter was stopped), so
	// retries and splitting inside processBatch get their own context bounded
	// by the same wall-clock deadline instead. It keeps p.ctx's values but not
	// its cancellation: a host that cancels that context before Cleanup must
	// not end the drain, which the deadline bounds.
	drainCtx, cancelDrain := context.WithDeadline(context.WithoutCancel(p.ctx), deadline)
	defer cancelDrain()
	// Entries a chunk sends back stay with the drain: the bounded queue could
	// refuse them. requeue is called only from processBatch, on this goroutine.
	p.drainTakesRequeues.Store(true)
	defer p.drainTakesRequeues.Store(false)

	// Pull everything currently buffered in the channel. Non-blocking — we
	// only want what is there right now; new sends are already blocked by
	// p.closed.
	batch = p.takeQueued(batch)
	// Rows still waiting on a verdict go straight into the drain with their
	// charge: a full queue cannot refuse them.
	batch = append(batch, p.takeHeldRows()...)

	// Process in chunks of writerConfig.MaxBatchSize, checking the wall-clock deadline
	// between chunks so a single slow processBatch cannot consume the whole
	// budget and starve later chunks.
	for len(batch) > 0 {
		if time.Now().After(deadline) {
			lost, abandoned := p.dropEntries(batch)
			p.logger.Warn("logging plugin cleanup deadline reached; dropped %d unwritten log entries and abandoned the reconciliation of %d stored agent rows", lost, abandoned)
			return
		}
		// A chunk ends at max_batch_size entries or before the row that would carry it past the batch byte target.
		chunkSize, chunkBytes, target := 0, 0, p.batchByteTarget()
		for chunkSize < len(batch) && chunkSize < p.writerConfig.MaxBatchSize {
			size := estimateWriteQueueEntrySize(batch[chunkSize])
			if chunkSize > 0 && chunkBytes+size > target {
				break // the row starts the next chunk; a row alone larger than the target gets its own
			}
			chunkBytes += size
			chunkSize++
		}
		left := p.safeProcessBatch(drainCtx, batch[:chunkSize])
		// Clear the processed references so the written rows can be collected
		// while the drain goes on.
		clear(batch[:chunkSize])
		batch = batch[chunkSize:]
		// Rows a late verdict released go to the queue, corrections the chunk
		// sent back to drainRequeued: take both behind the older work.
		batch = p.takeQueued(batch)
		for _, entry := range p.drainRequeued {
			// A panic recovered later in the chunk settled and counted every
			// entry of it, those sent back included: they are not taken again.
			if !entry.settled.Load() {
				batch = append(batch, entry)
			}
		}
		clear(p.drainRequeued)
		p.drainRequeued = p.drainRequeued[:0]
		if len(left) > 0 {
			// Only returned when drainCtx ended, that is the deadline passed:
			// nothing further can be written, so count what is left and stop.
			lost, abandoned := p.dropEntries(append(left, batch...))
			p.logger.Warn("logging plugin cleanup drain interrupted (%v); dropped %d unwritten log entries and abandoned the reconciliation of %d stored agent rows", drainCtx.Err(), lost, abandoned)
			return
		}
	}
}

// takeQueued appends to batch every entry buffered in p.writeQueue, without
// blocking.
func (p *LoggerPlugin) takeQueued(batch []*writeQueueEntry) []*writeQueueEntry {
	for {
		select {
		case entry := <-p.writeQueue:
			batch = append(batch, entry)
		default:
			return batch
		}
	}
}

// storeOrEnqueueEntry stores a log entry in pendingLogs keyed by traceID for later
// retrieval by Inject(), or enqueues directly if no traceID is available (Go SDK path).
// Multiple entries per traceID are supported (e.g. fallback/retry attempts within the same trace).
func (p *LoggerPlugin) storeOrEnqueueEntry(ctx *schemas.BifrostContext, entry *logstore.Log, callback func(entry *logstore.Log)) {
	policy := p.resolveContentPolicy(ctx)
	// ContentHidden marks entries whose content the API/UI never serves back —
	// both the retained-in-object-storage case and the dropped-entirely case.
	entry.ContentHidden = !policy.visible()
	// Redaction mappings exist to reveal redacted content on permitted UI
	// reads; hidden entries serve no content back, so attach only when the
	// content is actually visible.
	attachLogRedactionData(ctx, entry, policy.visible())
	// An output-monitor guardrail still evaluating the response holds the row at
	// the writer hand-off (see holdForDeferredGuardrail).
	entry.DeferredGuardrail, _ = schemas.DeferredGuardrailResultFromContext(ctx)
	// Read now, while this attempt is still the current one on the context.
	window, windowOK := schemas.GetAttemptWindow(ctx)
	if windowOK && entry.Stream {
		window.StreamBefore, _ = schemas.GetStreamAttemptStart(ctx)
	}
	rw := rowWindow{window: window, ok: windowOK}
	if windowOK {
		applyLaterAttemptWindow(entry, window)
	}
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if traceID == "" {
		// Fallback: no tracing (Go SDK path), enqueue directly
		p.enqueueLogEntry(entry, callback)
		return
	}
	if p.traceAlreadyEnded(ctx, traceID) {
		// The tracer has already ended this trace: the transport completes it as
		// soon as it has answered the client, which on a disconnect runs ahead of
		// the worker's abandoned-billing terminal hooks (#6972). EndTrace removes
		// the trace from the store before any Inject runs, so nothing will ever
		// drain a slot parked now. Write directly (without the trace's plugin logs
		// and latency backfill, which are gone with the trace). This holds however
		// late the hook is; it does not depend on a timer.
		p.enqueueLogEntry(entry, callback)
		return
	}
	// Append to slice for Inject() to pick up — supports multiple attempts per trace
	existing, loaded := p.pendingLogsToInject.LoadOrStore(traceID, &pendingInjectEntries{entries: []*logstore.Log{entry}, windows: []rowWindow{rw}, createdAt: time.Now()})
	if !loaded {
		// The trace may have ended between the check above and this store. Inject
		// runs after EndTrace, so if it already drained, this fresh slot is
		// orphaned: reclaim it. If Inject has not drained yet, it wins the
		// LoadAndDelete below and drains the entry itself.
		if p.traceAlreadyEnded(ctx, traceID) {
			if val, ok := p.pendingLogsToInject.LoadAndDelete(traceID); ok {
				orphaned := val.(*pendingInjectEntries)
				orphaned.mu.Lock()
				orphaned.drained = true
				late := orphaned.entries
				orphaned.mu.Unlock()
				for _, e := range late {
					p.enqueueLogEntry(e, callback)
				}
			}
		}
		return
	}
	pending := existing.(*pendingInjectEntries)
	pending.mu.Lock()
	if pending.drained {
		// Inject drained this slot between our load and this append.
		pending.mu.Unlock()
		p.enqueueLogEntry(entry, callback)
		return
	}
	pending.entries = append(pending.entries, entry)
	pending.windows = append(pending.windows, rw)
	pending.mu.Unlock()
}

// traceAlreadyEnded reports whether the tracer has completed the request's trace.
// EndTrace removes a trace from the store before its Inject fan-out, so a nil root
// span handle means no Inject will drain entries parked from now on. A live trace
// always has its root span by the time an LLM hook runs (the transport starts it
// before the request is dispatched), so this cannot misread an in-flight trace.
func (p *LoggerPlugin) traceAlreadyEnded(ctx *schemas.BifrostContext, traceID string) bool {
	tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || tracer == nil {
		return false
	}
	return tracer.GetSpanHandleByID(traceID, nil) == nil
}

// ConsumesOverheadSpans opts this plugin into receiving the internal overhead-breakdown
// spans (implements schemas.OverheadSpanConsumer). computeOverheadBreakdown needs them;
// every other connector gets a trace with those spans stripped.
func (p *LoggerPlugin) ConsumesOverheadSpans() bool { return true }

// Inject receives a completed trace and writes the log entries with plugin logs to DB.
// This implements the ObservabilityPlugin interface.
func (p *LoggerPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	if trace == nil {
		return nil
	}
	// Retrieve pending log entries built by PostLLMHook. They are keyed by the
	// trace's store key (BifrostContextKeyTraceID carries it), which is
	// trace.InternalID — unique per request even when concurrent requests share
	// an inherited W3C TraceID. Fall back to TraceID for traces created by
	// paths that predate InternalID.
	joinKey := trace.InternalID
	if joinKey == "" {
		joinKey = trace.TraceID
	}
	// A2A request rows parked by PostA2AHook are drained here too, so their
	// upstream/overhead/breakdown come from the same authoritative root-span
	// attributes as LLM rows. Done before the LLM early-return below: an A2A
	// trace has no pending LLM entries.
	p.injectAgentEntries(trace, joinKey)
	p.injectRelayEntries(trace, joinKey)
	entryVal, ok := p.pendingLogsToInject.LoadAndDelete(joinKey)
	if !ok {
		return nil
	}
	pending, ok := entryVal.(*pendingInjectEntries)
	if !ok {
		return nil
	}
	// Snapshot under the lock and close the slot, so a concurrent append cannot
	// land in a slice this drain has already walked.
	pending.mu.Lock()
	pending.drained = true
	entries := pending.entries
	windows := pending.windows
	pending.mu.Unlock()
	// Serialize plugin logs once for all entries
	pluginLogsJSON := serializePluginLogs(trace.PluginLogs)
	// Backfill upstream/overhead from the authoritative values the tracer stamped on
	// the root span at completion, so the log matches the trace connectors exactly.
	// Supersedes the mid-request PostLLMHook estimate. Only overwrite when present.
	var upstreamMs, overheadMs float64
	var upOK, ovOK bool
	if trace.RootSpan != nil && trace.RootSpan.Attributes != nil {
		upstreamMs, upOK = overhead.TraceAttrFloatMs(trace.RootSpan.Attributes, schemas.AttrBifrostUpstreamDurationMs)
		overheadMs, ovOK = overhead.TraceAttrFloatMs(trace.RootSpan.Attributes, schemas.AttrBifrostOverheadDurationMs)
	}
	// Several rows under one trace (agent turns, fallback attempts, list_models pages),
	// each with a measured attempt window: every row reports its own share.
	if len(entries) > 1 && allWindowsMeasured(windows, len(entries)) {
		measured := make([]schemas.AttemptWindow, len(entries))
		for i := range entries {
			measured[i] = windows[i].window
		}
		rows := splitTraceLatency(trace, measured, upstreamMs, upOK)
		for i, entry := range entries {
			entry.PluginLogs = pluginLogsJSON
			row := rows[i]
			entry.Latency = &row.latencyMs
			entry.UpstreamLatency = &row.upstreamMs
			entry.OverheadLatency = &row.overheadMs
			if len(row.breakdown) > 0 {
				entry.OverheadBreakdownParsed = row.breakdown
			}
			p.enqueueLogEntry(entry, p.makePostWriteCallback(nil))
		}
		return nil
	}

	// Per-span self-time decomposition of overhead, attached to the same terminal
	// row that receives the overhead number below.
	overheadBreakdown, measuredOverheadMs, isStreaming := overhead.Compute(trace, overheadMs, ovOK, upstreamMs, upOK)

	p.logger.Debug("Inject: enqueuing %d log entries", len(entries))
	// Upstream/overhead are request-level: put them on one row per trace, not all.
	// A trace can log many rows (list_models fans out per provider; fallbacks add a
	// row per attempt), and stamping every one would count the same overhead N times
	// in the graphs. Clear the rest, keeping their per-row latency.
	//
	// Pick the target row deterministically (latest Timestamp, tie-broken by ID)
	// rather than by slice position: list_models fans out concurrently under one
	// trace, so entries append in nondeterministic completion order and a positional
	// "last" would attach trace latency to a random provider row. For sequential
	// fallbacks the latest Timestamp is still the terminal attempt.
	stampIdx := 0
	for i, entry := range entries {
		best := entries[stampIdx]
		if entry.Timestamp.After(best.Timestamp) ||
			(entry.Timestamp.Equal(best.Timestamp) && entry.ID > best.ID) {
			stampIdx = i
		}
	}
	for i, entry := range entries {
		entry.PluginLogs = pluginLogsJSON
		if i == stampIdx {
			// Clear both provisional components before backfilling. A partial root
			// span (only one attribute present) would otherwise leave the other as
			// a stale PostLLMHook estimate, mixing the breakdown's two sources.
			if upOK || ovOK {
				entry.UpstreamLatency = nil
				entry.OverheadLatency = nil
			}
			if isStreaming && upOK && ovOK {
				// Streaming: overhead is the measured Bifrost CPU (the breakdown buckets),
				// not total-upstream. The remainder (total - upstream - measured) is the
				// off-CPU relay/scheduler wait the request goroutine spends parked between
				// provider chunks — not Bifrost work — so it is folded into upstream. This
				// makes the overhead number reflect actual Bifrost cost while keeping
				// latency = upstream + overhead and the breakdown buckets summing to overhead.
				total := upstreamMs + overheadMs
				measured := measuredOverheadMs
				if measured > overheadMs {
					measured = overheadMs // measurement skew: never exceed total-upstream
				}
				if measured < 0 {
					measured = 0
				}
				up := total - measured
				entry.UpstreamLatency = &up
				entry.OverheadLatency = &measured
				entry.Latency = &total
			} else {
				if upOK {
					u := upstreamMs
					entry.UpstreamLatency = &u
				}
				if ovOK {
					o := overheadMs
					entry.OverheadLatency = &o
				}
				// Latency = full-request wall-clock = upstream + overhead. Summing (not
				// the raw span duration) keeps latency >= upstream when overhead clamps
				// to zero, so the breakdown always adds up.
				if upOK && ovOK {
					total := upstreamMs + overheadMs
					entry.Latency = &total
				}
			}
			if len(overheadBreakdown) > 0 {
				entry.OverheadBreakdownParsed = overheadBreakdown
			}
		} else if upOK || ovOK {
			entry.UpstreamLatency = nil
			entry.OverheadLatency = nil
		}
		p.logger.Debug("Inject: enqueuing log entry %s", entry.ID)
		p.enqueueLogEntry(entry, p.makePostWriteCallback(nil))
	}
	return nil
}

// serializePluginLogs groups plugin logs by plugin name for persistence and UI rendering.
func serializePluginLogs(logs []schemas.PluginLogEntry) string {
	if len(logs) == 0 {
		return ""
	}
	data, err := sonic.Marshal(schemas.GroupPluginLogsByName(logs))
	if err != nil {
		return ""
	}
	return string(data)
}

// appendPluginLogs appends logs to an already serialized plugin log document,
// keeping each plugin's existing lines first. It is for lines that arrive after
// the row was built (output-monitor guardrail results), so it runs once per such
// row, never on the request path. An unreadable document is replaced.
func appendPluginLogs(serialized string, logs []schemas.PluginLogEntry) string {
	if len(logs) == 0 {
		return serialized
	}
	grouped := map[string][]schemas.PluginLogEntry{}
	if serialized != "" {
		if err := sonic.UnmarshalString(serialized, &grouped); err != nil {
			grouped = map[string][]schemas.PluginLogEntry{}
		}
	}
	for _, entry := range logs {
		grouped[entry.PluginName] = append(grouped[entry.PluginName], entry)
	}
	data, err := sonic.Marshal(grouped)
	if err != nil {
		return serialized
	}
	return string(data)
}

// serializePluginLogsBounded drops the oldest entries until the complete JSON document fits.
func serializePluginLogsBounded(logs []schemas.PluginLogEntry, maxLen int) string {
	for len(logs) > 0 {
		serialized := serializePluginLogs(logs)
		if serialized == "" || len(serialized) <= maxLen {
			return serialized
		}
		logs = logs[1:]
	}
	return ""
}

// A2A Plugin Interface Implementation

const maxA2APluginLogsLen = 16 * 1024

func a2aPendingKey(requestID string, requestType schemas.A2ARequestType) string {
	return requestID + "\x00" + string(requestType)
}

// optionalBoundedA2AValue owns correlation strings retained beyond the request,
// including REST path values backed by the FastHTTP adaptor's reusable buffer.
func optionalBoundedA2AValue(value string, max int) *string {
	if value == "" {
		return nil
	}
	bounded := strings.Clone(clampString(value, max))
	return &bounded
}

func applyA2ARequestCorrelation(entry *logstore.AgentLog, req *schemas.BifrostA2ARequest) {
	if entry == nil || req == nil {
		return
	}
	if send := req.BifrostA2ASendMessageRequest; send != nil {
		entry.RequestMessageID = optionalBoundedA2AValue(send.MessageID, 255)
		entry.ContextID = optionalBoundedA2AValue(send.ContextID, 255)
		entry.TaskID = optionalBoundedA2AValue(send.TaskID, 255)
	}
	if task := req.BifrostA2ATaskRequest; task != nil {
		entry.TaskID = optionalBoundedA2AValue(task.TaskID, 255)
	}
	if push := req.BifrostA2APushRequest; push != nil {
		entry.PushConfigID = optionalBoundedA2AValue(push.PushConfigID, 255)
		entry.DeliveryID = optionalBoundedA2AValue(push.DeliveryID, 255)
		entry.AttemptID = optionalBoundedA2AValue(push.AttemptID, 255)
	}
}

func applyA2AResponseCorrelation(entry *logstore.AgentLog, resp *schemas.BifrostA2AResponse) {
	if entry == nil || resp == nil {
		return
	}
	if send := resp.BifrostA2ASendMessageResponse; send != nil {
		entry.ResponseMessageID = optionalBoundedA2AValue(send.MessageID, 255)
		if value := optionalBoundedA2AValue(send.ContextID, 255); value != nil {
			entry.ContextID = value
		}
		if value := optionalBoundedA2AValue(send.TaskID, 255); value != nil {
			entry.TaskID = value
		}
	}
	if task := resp.BifrostA2ATaskResponse; task != nil {
		if value := optionalBoundedA2AValue(task.TaskID, 255); value != nil {
			entry.TaskID = value
		}
		if value := optionalBoundedA2AValue(task.ContextID, 255); value != nil {
			entry.ContextID = value
		}
		entry.TaskState = optionalBoundedA2AValue(task.State, 64)
	}
	if push := resp.BifrostA2APushResponse; push != nil {
		if value := optionalBoundedA2AValue(push.PushConfigID, 255); value != nil {
			entry.PushConfigID = value
		}
		if value := optionalBoundedA2AValue(push.DeliveryID, 255); value != nil {
			entry.DeliveryID = value
		}
		if value := optionalBoundedA2AValue(push.AttemptID, 255); value != nil {
			entry.AttemptID = value
		}
	}
}

func applyA2ATransports(entry *logstore.AgentLog, ctx *schemas.BifrostContext) {
	if entry == nil || ctx == nil {
		return
	}
	if downstream, ok := ctx.Value(schemas.BifrostContextKeyA2ADownstreamTransport).(string); ok {
		entry.DownstreamTransport = optionalBoundedA2AValue(downstream, 32)
	}
	if upstream, ok := ctx.Value(schemas.BifrostContextKeyA2AUpstreamTransport).(string); ok {
		entry.UpstreamTransport = optionalBoundedA2AValue(upstream, 32)
	}
}

// applyA2ACallerCorrelation records the delegating agent's x-bf-agent-correlation-id (its A2A task) on the
// operation, so a subagent's work nests under its caller. A value captured earlier in the operation is kept.
func applyA2ACallerCorrelation(entry *logstore.AgentLog, ctx *schemas.BifrostContext) {
	if entry == nil || ctx == nil || entry.CallerCorrelationID != nil {
		return
	}
	entry.CallerCorrelationID = optionalBoundedA2AValue(requestHeaderFromContext(ctx, "x-bf-agent-correlation-id"), maxPersistedAgentCorrelationIDLen)
}

func applyA2AContentPolicy(entry *logstore.AgentLog, policy contentPolicy) {
	if entry == nil {
		return
	}
	entry.ContentHidden = policy.hidden
	if policy.storeContent {
		return
	}
	entry.RequestBody = nil
	entry.ResponseBody = nil
	entry.EventBody = nil
	entry.RawRequest = nil
	entry.RawResponse = nil
}

// PreA2AHook records protocol-neutral correlation fields and the payload values
// supplied by the A2A transport after its existing redaction policy is applied.
func (p *LoggerPlugin) PreA2AHook(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, error) {
	if ctx == nil || req == nil {
		return req, nil, nil
	}
	requestID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID)
	if requestID == "" {
		p.logger.Warn("request-id not found in context or is empty in PreA2AHook")
		return req, nil, nil
	}
	entry := &logstore.AgentLog{
		ID:         uuid.New().String(),
		Timestamp:  time.Now().UTC(),
		RecordKind: "request",
		Operation:  clampString(req.RequestType.OperationName(), 128),
		Status:     "processing",
		AgentName:  clampString(req.AgentName, 255),
		RequestID:  clampString(requestID, 255),
	}
	entry.ApplyGovernanceContext(ctx)
	applyA2ATransports(entry, ctx)
	applyA2ACallerCorrelation(entry, ctx)
	entry.TraceID = optionalBoundedA2AValue(bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyTraceID), 255)
	entry.RequestBody = req.RequestBody
	applyA2ARequestCorrelation(entry, req)
	p.pendingAgentLogs.Store(a2aPendingKey(requestID, req.RequestType), entry)
	return req, nil, nil
}

// PostA2AHook completes and asynchronously persists the operation log.
func (p *LoggerPlugin) PostA2AHook(ctx *schemas.BifrostContext, resp *schemas.BifrostA2AResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostA2AResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		return resp, bifrostErr, nil
	}
	requestID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID)
	requestType := schemas.A2ARequestType("")
	agentName := ""
	if resp != nil {
		requestType = resp.ExtraFields.A2ARequestType
		agentName = resp.ExtraFields.AgentName
	} else if bifrostErr != nil {
		requestType = bifrostErr.ExtraFields.A2ARequestType
		agentName = bifrostErr.ExtraFields.A2AAgentName
	}
	pending, loaded := p.pendingAgentLogs.LoadAndDelete(a2aPendingKey(requestID, requestType))
	entry, _ := pending.(*logstore.AgentLog)
	if entry == nil {
		entry = &logstore.AgentLog{
			ID:         uuid.New().String(),
			Timestamp:  time.Now().UTC(),
			RecordKind: "request",
			Operation:  clampString(requestType.OperationName(), 128),
			Status:     "processing",
			AgentName:  clampString(agentName, 255),
			RequestID:  clampString(requestID, 255),
		}
		if !loaded {
			entry.TraceID = optionalBoundedA2AValue(bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyTraceID), 255)
		}
	}
	// Governance may run after the logging pre-hook, so refresh the snapshot
	// after every plugin has observed the request. Missing context values preserve
	// attribution captured earlier in the operation.
	entry.ApplyGovernanceContext(ctx)
	applyA2ATransports(entry, ctx)
	applyA2ACallerCorrelation(entry, ctx)
	if resp != nil {
		latency := float64(resp.ExtraFields.Latency)
		entry.Latency = &latency
		// Provisional upstream/overhead measured by the agent gate. Superseded by
		// the root-span backfill in injectAgentEntries when the trace completes.
		if resp.ExtraFields.UpstreamLatency != nil {
			up := float64(*resp.ExtraFields.UpstreamLatency)
			entry.UpstreamLatency = &up
		}
		if resp.ExtraFields.OverheadLatency != nil {
			ov := float64(*resp.ExtraFields.OverheadLatency)
			entry.OverheadLatency = &ov
		}
		entry.ResponseBody = resp.ResponseBody
		applyA2AResponseCorrelation(entry, resp)
	}
	policy := p.resolveContentPolicy(ctx)
	if bifrostErr != nil {
		shouldStoreRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
		entry.Status = "error"
		entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, policy.visible(), shouldStoreRaw)
	} else {
		entry.Status = "success"
	}
	if capture := schemas.GetA2ARawCapture(ctx); capture != nil {
		entry.RawRequest, entry.RawResponse = capture.Snapshot()
	}
	applyA2AContentPolicy(entry, policy)
	entry.PluginLogs = serializePluginLogsBounded(ctx.GetPluginLogs(), maxA2APluginLogsLen)
	p.storeOrEnqueueAgentEntry(ctx, entry)
	return resp, bifrostErr, nil
}

// storeOrEnqueueAgentEntry parks a terminal A2A request row for Inject() to
// backfill authoritative latency numbers from the completed trace, mirroring
// storeOrEnqueueEntry for LLM rows. Rows with no trace (or an already-ended
// trace) are written directly without backfill.
func (p *LoggerPlugin) storeOrEnqueueAgentEntry(ctx *schemas.BifrostContext, entry *logstore.AgentLog) {
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if traceID == "" || p.traceAlreadyEnded(ctx, traceID) {
		p.enqueueAgentLogEntry(entry)
		return
	}
	existing, loaded := p.pendingAgentLogsToInject.LoadOrStore(traceID, &pendingAgentInjectEntries{entries: []*logstore.AgentLog{entry}, createdAt: time.Now()})
	if !loaded {
		// The trace may have ended between the check above and this store; a slot
		// parked now would be orphaned. Reclaim it, exactly as storeOrEnqueueEntry does.
		if p.traceAlreadyEnded(ctx, traceID) {
			if val, ok := p.pendingAgentLogsToInject.LoadAndDelete(traceID); ok {
				orphaned := val.(*pendingAgentInjectEntries)
				orphaned.mu.Lock()
				orphaned.drained = true
				late := orphaned.entries
				orphaned.mu.Unlock()
				for _, e := range late {
					p.enqueueAgentLogEntry(e)
				}
			}
		}
		return
	}
	pending := existing.(*pendingAgentInjectEntries)
	pending.mu.Lock()
	if pending.drained {
		pending.mu.Unlock()
		p.enqueueAgentLogEntry(entry)
		return
	}
	pending.entries = append(pending.entries, entry)
	pending.mu.Unlock()
}

// injectAgentEntries drains the A2A request rows parked for a completed trace and
// backfills upstream/overhead from the root-span attributes plus the per-span
// overhead breakdown, mirroring the LLM backfill in Inject. Request-level
// numbers go on one row per trace (latest Timestamp, tie-broken by ID); any
// other parked rows keep only their per-row latency.
func (p *LoggerPlugin) injectAgentEntries(trace *schemas.Trace, joinKey string) {
	val, ok := p.pendingAgentLogsToInject.LoadAndDelete(joinKey)
	if !ok {
		return
	}
	pending, ok := val.(*pendingAgentInjectEntries)
	if !ok {
		return
	}
	pending.mu.Lock()
	pending.drained = true
	entries := pending.entries
	pending.mu.Unlock()
	if len(entries) == 0 {
		return
	}
	var upstreamMs, overheadMs float64
	var upOK, ovOK bool
	if trace.RootSpan != nil && trace.RootSpan.Attributes != nil {
		upstreamMs, upOK = overhead.TraceAttrFloatMs(trace.RootSpan.Attributes, schemas.AttrBifrostUpstreamDurationMs)
		overheadMs, ovOK = overhead.TraceAttrFloatMs(trace.RootSpan.Attributes, schemas.AttrBifrostOverheadDurationMs)
	}
	overheadBreakdown, measuredOverheadMs, isStreaming := overhead.Compute(trace, overheadMs, ovOK, upstreamMs, upOK)
	// Prefer the parent request row over incremental stream-event rows. Within
	// the same record kind, use the latest row for deterministic fallback.
	stampIdx := 0
	for i, entry := range entries {
		best := entries[stampIdx]
		entryIsRequest := entry.RecordKind == "request"
		bestIsRequest := best.RecordKind == "request"
		if (entryIsRequest && !bestIsRequest) ||
			(entryIsRequest == bestIsRequest && (entry.Timestamp.After(best.Timestamp) ||
				(entry.Timestamp.Equal(best.Timestamp) && entry.ID > best.ID))) {
			stampIdx = i
		}
	}
	for i, entry := range entries {
		if i == stampIdx {
			// Clear both provisional components before backfilling, so a partial
			// root span never mixes the two sources.
			if upOK || ovOK {
				entry.UpstreamLatency = nil
				entry.OverheadLatency = nil
			}
			if isStreaming && upOK && ovOK {
				total := upstreamMs + overheadMs
				measured := measuredOverheadMs
				if measured > overheadMs {
					measured = overheadMs
				}
				if measured < 0 {
					measured = 0
				}
				up := total - measured
				entry.UpstreamLatency = &up
				entry.OverheadLatency = &measured
				entry.Latency = &total
			} else {
				if upOK {
					u := upstreamMs
					entry.UpstreamLatency = &u
				}
				if ovOK {
					o := overheadMs
					entry.OverheadLatency = &o
				}
				if upOK && ovOK {
					total := upstreamMs + overheadMs
					entry.Latency = &total
				}
			}
			if len(overheadBreakdown) > 0 {
				entry.OverheadBreakdownParsed = overheadBreakdown
			}
		} else if upOK || ovOK {
			entry.UpstreamLatency = nil
			entry.OverheadLatency = nil
		}
		p.enqueueAgentLogEntry(entry)
	}
}

func (p *LoggerPlugin) ObserveA2AEvent(ctx *schemas.BifrostContext, event *schemas.BifrostA2AEvent) {
	if ctx == nil || event == nil {
		return
	}
	requestID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID)
	if requestID == "" {
		return
	}
	sequence := event.Sequence
	entry := &logstore.AgentLog{
		ID:            uuid.New().String(),
		Timestamp:     time.Now().UTC(),
		RecordKind:    "event",
		Operation:     clampString(event.RequestType.OperationName(), 128),
		Status:        "success",
		AgentName:     clampString(event.AgentName, 255),
		RequestID:     clampString(requestID, 255),
		EventSequence: &sequence,
		EventType:     optionalBoundedA2AValue(string(event.EventType), 64),
		TaskID:        optionalBoundedA2AValue(event.TaskID, 255),
		ContextID:     optionalBoundedA2AValue(event.ContextID, 255),
		MessageID:     optionalBoundedA2AValue(event.MessageID, 255),
		ArtifactID:    optionalBoundedA2AValue(event.ArtifactID, 255),
		TaskState:     optionalBoundedA2AValue(event.TaskState, 64),
		ContentType:   optionalBoundedA2AValue(event.ContentType, 255),
		EventBody:     event.Body,
	}
	entry.ApplyGovernanceContext(ctx)
	applyA2ATransports(entry, ctx)
	applyA2AContentPolicy(entry, p.resolveContentPolicy(ctx))
	entry.TraceID = optionalBoundedA2AValue(bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyTraceID), 255)
	p.enqueueAgentLogEntry(entry)
}

// MCP Plugin Interface Implementation

// SetMCPToolLogCallback sets a callback function that will be called for each MCP tool log entry
func (p *LoggerPlugin) SetMCPToolLogCallback(callback MCPToolLogCallback) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mcpToolLogCallback = callback
}

// isMCPConnectCall reports whether core marked this call as a client's connect tool (see
// bifrost.MCPToolCallKindOf). toolName may come with or without the client prefix: responses name
// the tool the upstream way, requests and errors with the prefix.
func isMCPConnectCall(ctx *schemas.BifrostContext, clientName, toolName string) bool {
	if clientName == "" || toolName == "" {
		return false
	}
	if !strings.HasPrefix(toolName, clientName+"-") {
		toolName = clientName + "-" + toolName
	}
	return bifrost.MCPToolCallKindOf(ctx, clientName, toolName) == schemas.MCPToolCallKindConnect
}

// PreMCPHook is called before an MCP tool execution - creates initial log entry
// Parameters:
//   - ctx: The Bifrost context
//   - req: The MCP request containing tool call information
//
// Returns:
//   - *schemas.BifrostMCPRequest: The unmodified request
//   - *schemas.MCPPluginShortCircuit: nil (no short-circuiting)
//   - error: nil (errors are logged but don't fail the request)
func (p *LoggerPlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	if ctx == nil {
		p.logger.Error("context is nil in PreMCPHook")
		return req, nil, nil
	}

	// Only log tool executions and prompt or resource reads
	isRead := req.RequestType.IsPromptOrResourceRead()
	if !req.RequestType.IsExecuteTool() && !isRead {
		return req, nil, nil
	}
	// A call named like a client's connect tool is recorded here like any other: whether it is
	// Bifrost's connect tool or an upstream tool of that name can depend on a caller that a policy
	// plugin registered after logging names later. PostMCPHook drops a confirmed connect call.

	requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok || requestID == "" {
		p.logger.Error("request-id not found in context or is empty in PreMCPHook")
		return req, nil, nil
	}

	// Get parent request ID if this MCP call is part of a larger LLM request (using the MCP agent original request ID)
	parentRequestID, _ := ctx.Value(schemas.BifrostMCPAgentOriginalRequestID).(string)

	createdTimestamp := logRequestTimestamp(ctx, schemas.BifrostContextKeyMCPRequestStartTime)

	// Extract tool name and arguments from the request
	var toolName string
	var serverLabel string

	fullToolName := req.GetToolName()
	arguments := req.GetToolArguments()
	if isRead {
		serverLabel = req.ClientName
		toolName = req.ReadTarget()
		arguments = nil
		if req.BifrostMCPGetPromptRequest != nil {
			arguments = req.BifrostMCPGetPromptRequest.Arguments
		}
		// tool_name, stored whatever the content policy, holds the URI without credentials; the
		// arguments, gated by that policy, keep it whole.
		if req.BifrostMCPReadResourceRequest != nil {
			toolName = resourceURIForLog(toolName)
			arguments = map[string]string{"uri": req.BifrostMCPReadResourceRequest.URI}
		}
	}

	// Extract server label from tool name (format: {client}-{tool_name})
	// The first part before hyphen is the client/server label
	if fullToolName != "" && !isRead {
		if idx := strings.Index(fullToolName, "-"); idx > 0 {
			serverLabel = fullToolName[:idx]
			toolName = fullToolName[idx+1:]
		} else {
			toolName = fullToolName
		}
		switch toolName {
		case mcp.ToolTypeListToolFiles, mcp.ToolTypeReadToolFile, mcp.ToolTypeExecuteToolCode:
			if serverLabel == "" {
				serverLabel = "codemode"
			}
		}
	}
	// Skip logging for codemode meta-tools. Check both the full name (bare,
	// e.g. "executeToolCode") and the suffix after the client prefix (e.g.
	// "myclient-executeToolCode") so PreMCP and PostMCP agree on what to skip
	// and we never leave an orphan pending row to expire via the TTL path.
	// Reads are never codemode: an upstream prompt may share one of those names.
	if !isRead && (bifrost.IsCodemodeTool(fullToolName) || bifrost.IsCodemodeTool(toolName)) {
		return req, nil, nil
	}

	// Use the per-tool-call unique MCP log ID (set by agent executor per goroutine) as the
	// primary key. Fall back to requestID if not set (e.g. direct single tool call).
	mcpLogID, ok := ctx.Value(schemas.BifrostContextKeyMCPLogID).(string)
	if !ok || mcpLogID == "" {
		mcpLogID = requestID
	}

	entry := &logstore.MCPToolLog{
		ID:          mcpLogID,
		RequestID:   requestID,
		Timestamp:   createdTimestamp,
		ToolName:    strings.Clone(clampString(toolName, maxPersistedMCPToolNameLen)),
		ServerLabel: strings.Clone(serverLabel),
		Status:      "processing",
		CreatedAt:   createdTimestamp,
	}
	if isRead {
		method := req.RequestType.OTelMethodName()
		entry.Method = &method
	}

	if parentRequestID != "" {
		entry.LLMRequestID = &parentRequestID
	}

	applyMCPGovernanceFieldsToEntry(ctx, entry)
	applyMCPCorrelationFieldsToEntry(ctx, entry)

	// Capture the raw User-Agent of the calling client (stored verbatim; the UI
	// maps it to a client app such as Claude Code, Codex, or Cursor).
	if ua := userAgentFromContext(ctx); ua != "" {
		entry.UserAgent = &ua
		if app := p.detectAppFromUserAgent(ua); app != "" {
			entry.App = &app
		}
	}
	entry.ClientIP = optionalString(p.clientIPFromContext(ctx))

	// Set arguments if content logging is enabled. Governance's PreMCPHook runs after ours, so a
	// request whose caller (a virtual key, or a user who authenticated without one) or named project
	// governance has not resolved yet has no final content decision: hold the arguments aside instead of putting
	// them on the pending entry, where the pre-hook callback and the stale-entry reaper would expose
	// them. PostMCPHook attaches them once the policy is final; a stale entry never gets them.
	// The hold does not depend on the current policy: a caller or project that turns content on over a disabled
	// client flag is entitled to its arguments once PostMCPHook sees the final decision.
	if contentDecisionPending(ctx, contentScopeMCP) {
		p.provisionalMCPArguments.Store(mcpLogID, arguments)
	} else if p.contentLoggingEnabled(ctx) {
		entry.ArgumentsParsed = arguments
	}

	// Capture configured logging headers and x-bf-lh-* headers into metadata
	entry.MetadataParsed = mergeVirtualKeyMetadata(p.captureLoggingHeaders(ctx), ctx)

	p.pendingMCPLogsToInject.Store(mcpLogID, entry)

	p.mu.Lock()
	callback := p.mcpToolLogCallback
	p.mu.Unlock()
	if callback != nil {
		callback(entry)
	}

	return req, nil, nil
}

// PostMCPHook is called after an MCP tool execution - updates the log entry with results
// Parameters:
//   - ctx: The Bifrost context
//   - resp: The MCP response containing tool execution result
//   - bifrostErr: Any error that occurred during execution
//
// Returns:
//   - *schemas.BifrostMCPResponse: The unmodified response
//   - *schemas.BifrostError: The unmodified error
//   - error: nil (errors are logged but don't fail the request)
func (p *LoggerPlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		p.logger.Error("context is nil in PostMCPHook")
		return resp, bifrostErr, nil
	}

	// Skip non tool-execute envelopes (Ping/ListTools). The MCP gate stamps
	// MCPRequestType on both the success response and the error, so a single check
	// covers both paths — no pending MCP log entry was created in PreMCPHook for
	// anything but execute-tool requests.
	mcpReqType := schemas.MCPRequestType("")
	if resp != nil {
		mcpReqType = resp.ExtraFields.MCPRequestType
	} else if bifrostErr != nil {
		mcpReqType = bifrostErr.ExtraFields.MCPRequestType
	}
	if !mcpReqType.IsExecuteTool() && !mcpReqType.IsPromptOrResourceRead() {
		return resp, bifrostErr, nil
	}
	// A client's connect tool only signs the caller in and discovers their tools, and its result
	// can carry the sign-in link, so its calls are not logged, whether they answered or failed. The
	// caller is known by now, so the mark is settled. Only core can mark one, so an upstream tool
	// named "connect" is still logged.
	var connectCall bool
	if mcpReqType.IsExecuteTool() {
		var clientName, toolName string
		if resp != nil {
			clientName, toolName = resp.ExtraFields.ClientName, resp.ExtraFields.ToolName
		} else {
			clientName, toolName = bifrostErr.ExtraFields.MCPClientName, bifrostErr.ExtraFields.MCPToolName
		}
		connectCall = isMCPConnectCall(ctx, clientName, toolName)
	}
	// Skip logging for codemode tools (executeToolCode, listToolFiles, readToolFile)
	if resp != nil && bifrost.IsCodemodeTool(resp.ExtraFields.ToolName) {
		return resp, bifrostErr, nil
	}

	requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok || requestID == "" {
		p.logger.Error("request-id not found in context or is empty in PostMCPHook")
		return resp, bifrostErr, nil
	}

	// Use the per-tool-call unique MCP log ID to find the correct log entry.
	mcpLogID, ok := ctx.Value(schemas.BifrostContextKeyMCPLogID).(string)
	if !ok || mcpLogID == "" {
		mcpLogID = requestID
	}

	// A sign-in prompt is not a failed call: the caller still has to connect
	// their account, and the sign-in link it carries must stay out of the store.
	// Drop what PreMCPHook held so the stale sweeper does not write it either.
	// The same goes for a connect call.
	if connectCall || (bifrostErr != nil && bifrostErr.ExtraFields.MCPAuthRequired != nil) {
		p.pendingMCPLogsToInject.Delete(mcpLogID)
		p.provisionalMCPArguments.Delete(mcpLogID)
		return resp, bifrostErr, nil
	}

	pendingVal, hasPending := p.pendingMCPLogsToInject.LoadAndDelete(mcpLogID)
	var entry *logstore.MCPToolLog
	if hasPending {
		if pending, ok := pendingVal.(*logstore.MCPToolLog); ok {
			entry = pending
		}
	}
	if entry == nil {
		entry = &logstore.MCPToolLog{
			ID:        mcpLogID,
			RequestID: requestID,
			Timestamp: logRequestTimestamp(ctx, schemas.BifrostContextKeyMCPRequestStartTime),
			Status:    "processing",
			CreatedAt: time.Now().UTC(),
		}
	}

	applyMCPGovernanceFieldsToEntry(ctx, entry)
	// Governance's PreMCPHook, which stamps the virtual key, runs after ours.
	entry.MetadataParsed = mergeVirtualKeyMetadata(entry.MetadataParsed, ctx)
	// Resolved once here, after every pre-hook has run. PreMCPHook captured the arguments with
	// whatever the context said at the time, and governance's PreMCPHook, which stamps the virtual
	// key's or project's content decision, runs after ours; a decision that turns content off must
	// take the arguments back out along with the result.
	contentVisible := p.resolveContentPolicy(ctx).visible()
	if held, ok := p.provisionalMCPArguments.LoadAndDelete(mcpLogID); ok && contentVisible {
		entry.ArgumentsParsed = held
	}
	if !contentVisible {
		entry.ArgumentsParsed = nil
	}
	applyMCPCorrelationFieldsToEntry(ctx, entry)
	if resp != nil {
		latency := float64(resp.ExtraFields.Latency)
		entry.Latency = &latency
		// Core may move a read to another server after the pre-hooks; log the one that answered.
		if mcpReqType.IsPromptOrResourceRead() && resp.ExtraFields.ClientName != "" {
			entry.ServerLabel = resp.ExtraFields.ClientName
		}
	}

	success := resp != nil && bifrostErr == nil
	if success && p.mcpCatalog != nil && resp.ExtraFields.ClientName != "" && resp.ExtraFields.ToolName != "" {
		if pricingEntry, ok := p.mcpCatalog.GetPricingData(resp.ExtraFields.ClientName, resp.ExtraFields.ToolName); ok {
			toolCost := pricingEntry.CostPerExecution
			entry.Cost = &toolCost
			p.logger.Debug("MCP tool cost for %s.%s: $%.6f", resp.ExtraFields.ClientName, resp.ExtraFields.ToolName, toolCost)
		}
	}

	if bifrostErr != nil {
		entry.Status = "error"
		shouldStoreRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
		entry.ErrorDetailsParsed = sanitizeErrorForLogging(bifrostErr, contentVisible, shouldStoreRaw)
	} else if resp != nil {
		entry.Status = "success"
		// MCP tool logs have no hidden-content mode, so content is only
		// stored when it is also visible.
		if contentVisible {
			var result interface{}
			// Media a tool returned is logged as a placeholder, not as base64.
			if resp.ChatMessage != nil {
				message := *resp.ChatMessage
				message.Content = schemas.FlattenToolResultMedia(resp.ChatMessage.Content, nil)
				result = &message
				if message.Content != nil && message.Content.ContentStr != nil {
					var parsedContent interface{}
					if err := sonic.Unmarshal([]byte(*message.Content.ContentStr), &parsedContent); err == nil {
						result = parsedContent
					}
				}
			} else if resp.ResponsesMessage != nil {
				result = responsesToolResultWithoutMedia(resp.ResponsesMessage)
			} else if resp.BifrostMCPGetPromptResponse != nil {
				result = schemas.PromptForLog(resp.BifrostMCPGetPromptResponse.Prompt)
			} else if resp.BifrostMCPReadResourceResponse != nil {
				result = schemas.ResourceContentsForLog(resp.BifrostMCPReadResourceResponse.Resource)
			}
			if result != nil {
				entry.ResultParsed = result
			}
		}
	} else {
		entry.Status = "error"
		entry.ErrorDetailsParsed = &schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: "MCP tool execution returned nil response",
			},
		}
	}
	applyMCPRoundTrip(ctx, entry, resp, contentVisible)
	applyMCPAppsMetadata(ctx, entry)

	p.mu.Lock()
	callback := p.mcpToolLogCallback
	p.mu.Unlock()
	attachMCPLogRedactionData(ctx, entry, contentVisible)
	entry.PluginLogs = serializePluginLogs(ctx.GetPluginLogs())
	p.enqueueMCPToolLogEntry(entry, callback)

	return resp, bifrostErr, nil
}

// ownedParams returns a shallow copy of the parameters struct params points
// to, or nil. A request's parameters can be a pointer into a larger decoded
// struct (the HTTP handler embeds Responses parameters by value in its
// request), and a row keeping that pointer would keep the whole struct and its
// other decoded fields alive. One allocation of the struct, made only when a
// row captures parameters. extra, when given, points to the copy's
// ExtraParams, which the copy does not keep: a request's unknown top-level
// fields are never stored (json:"-"), so a caller cannot grow its row with
// them. Video parameters keep a bounded copy instead (videoPricingExtras),
// since the video job's pricing dimensions read them after the response
// (videoDimensionsFromEntryParams).
func ownedParams[T any](params *T, extra func(*T) *map[string]any) *T {
	if params == nil {
		return nil
	}
	owned := *params
	if extra != nil {
		*extra(&owned) = nil
	}
	return &owned
}

// Bounds of the unknown request fields a video row keeps for its job's
// pricing dimensions (videoPricingExtras).
const (
	maxVideoPricingExtras      = 16  // entries kept
	maxVideoPricingExtraString = 128 // bytes of a kept key or string value
)

// videoPricingExtras returns the entries of a video request's unknown
// top-level fields that videoDimensionsFromEntryParams records: at most
// maxVideoPricingExtras of them, the first in key order, so the same request
// keeps the same entries. Each is a short scalar (a bool, a number, or a
// string of at most maxVideoPricingExtraString bytes under a key no longer
// than that), with keys and strings cloned so the row keeps no part of the
// request body; any other value is dropped. It returns nil when nothing is
// kept. The row's charge counts what it keeps (chargeVideoPricingExtras),
// since the walk skips ExtraParams. O(n) in the entries, with at most
// maxVideoPricingExtras steps to place each kept key; it allocates the kept
// map and its strings only.
func videoPricingExtras(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	// The first maxVideoPricingExtras eligible keys in key order, kept sorted
	// while scanning: no list of every eligible key is built.
	var smallest [maxVideoPricingExtras]string
	n := 0
	for key, value := range extra {
		if len(key) > maxVideoPricingExtraString {
			continue
		}
		switch v := value.(type) {
		case string:
			if len(v) > maxVideoPricingExtraString {
				continue
			}
		case bool, float64, float32, int, int64, int32:
		default:
			continue
		}
		if n == len(smallest) && key >= smallest[n-1] {
			continue
		}
		i := min(n, len(smallest)-1)
		for i > 0 && smallest[i-1] > key {
			smallest[i] = smallest[i-1]
			i--
		}
		smallest[i] = key
		n = min(n+1, len(smallest))
	}
	if n == 0 {
		return nil
	}
	kept := make(map[string]any, n)
	for _, key := range smallest[:n] {
		value := extra[key]
		if v, ok := value.(string); ok {
			value = strings.Clone(v)
		}
		kept[strings.Clone(key)] = value
	}
	return kept
}

// captureRequestInput records a request's loggable input on data: the conversation (input history
// or Responses input), params, tools and the per-kind inputs (embedding, speech, transcription,
// OCR, image and video), trimming media past the large-payload request threshold. PreLLMHook runs
// it for typed requests; passthrough log parsing runs it for the typed request decoded from a
// passthrough body, so both rows record the same fields. ctx may be nil (no threshold).
func (p *LoggerPlugin) captureRequestInput(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, initialData *InitialLogData) {
	inputHistory, responsesInputHistory := p.extractInputHistory(req)
	initialData.InputHistory = inputHistory
	initialData.ResponsesInputHistory = responsesInputHistory

	switch req.RequestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest,
		schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest,
		schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		initialData.Params, initialData.Tools = textRequestParamsAndTools(req)
	case schemas.RealtimeRequest:
		if req.ResponsesRequest != nil {
			initialData.Params = ownedParams(req.ResponsesRequest.Params, func(p *schemas.ResponsesParameters) *map[string]any { return &p.ExtraParams })
			if req.ResponsesRequest.Params != nil {
				var tools []schemas.ChatTool
				for _, tool := range req.ResponsesRequest.Params.Tools {
					tools = append(tools, *tool.ToChatTool())
				}
				initialData.Tools = tools
			}
		}
	case schemas.EmbeddingRequest:
		initialData.Params = ownedParams(req.EmbeddingRequest.Params, func(p *schemas.EmbeddingParameters) *map[string]any { return &p.ExtraParams })
		items := extractEmbeddingInput(req)
		reqThreshold := largePayloadRequestThreshold(ctx)
		if reqThreshold > 0 && embeddingMediaDataSize(items) > reqThreshold {
			items = redactEmbeddingMediaData(items)
		}
		initialData.EmbeddingInput = items
	case schemas.RerankRequest:
		initialData.Params = ownedParams(req.RerankRequest.Params, func(p *schemas.RerankParameters) *map[string]any { return &p.ExtraParams })
	case schemas.DecisionRequest:
		initialData.Params = req.DecisionRequest.Questions
	case schemas.OCRRequest:
		initialData.Params = ownedParams(req.OCRRequest.Params, func(p *schemas.OCRParameters) *map[string]any { return &p.ExtraParams })
		initialData.OCRInput = &req.OCRRequest.Document
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		initialData.Params = ownedParams(req.SpeechRequest.Params, func(p *schemas.SpeechParameters) *map[string]any { return &p.ExtraParams })
		initialData.SpeechInput = req.SpeechRequest.Input
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		initialData.Params = ownedParams(req.TranscriptionRequest.Params, func(p *schemas.TranscriptionParameters) *map[string]any { return &p.ExtraParams })
		input := req.TranscriptionRequest.Input
		if input != nil {
			reqThreshold := largePayloadRequestThreshold(ctx)
			if reqThreshold > 0 && int64(len(input.File)) > reqThreshold {
				// Strip binary file content when it exceeds the large payload threshold
				// to avoid serializing multi-MB audio into the log database.
				logInput := *input
				logInput.File = nil
				initialData.TranscriptionInput = &logInput
			} else {
				initialData.TranscriptionInput = input
			}
		}
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest:
		initialData.Params = ownedParams(req.ImageGenerationRequest.Params, func(p *schemas.ImageGenerationParameters) *map[string]any { return &p.ExtraParams })
		initialData.ImageGenerationInput = req.ImageGenerationRequest.Input
	case schemas.ImageEditRequest, schemas.ImageEditStreamRequest:
		params := ownedParams(req.ImageEditRequest.Params, func(p *schemas.ImageEditParameters) *map[string]any { return &p.ExtraParams })
		input := req.ImageEditRequest.Input
		if input != nil {
			reqThreshold := largePayloadRequestThreshold(ctx)
			if reqThreshold > 0 {
				var totalSize int64
				for _, img := range input.Images {
					totalSize += int64(len(img.Image))
				}
				if totalSize > reqThreshold {
					logInput := *input
					logInput.Images = nil
					initialData.ImageEditInput = &logInput
				} else {
					initialData.ImageEditInput = input
				}
				if params != nil && int64(len(params.Mask)) > reqThreshold {
					logParams := *params
					logParams.Mask = nil
					initialData.Params = &logParams
				} else {
					initialData.Params = params
				}
			} else {
				initialData.ImageEditInput = input
				initialData.Params = params
			}
		} else {
			initialData.Params = params
		}
	case schemas.ImageVariationRequest:
		initialData.Params = ownedParams(req.ImageVariationRequest.Params, func(p *schemas.ImageVariationParameters) *map[string]any { return &p.ExtraParams })
		input := req.ImageVariationRequest.Input
		if input != nil {
			reqThreshold := largePayloadRequestThreshold(ctx)
			if reqThreshold > 0 && int64(len(input.Image.Image)) > reqThreshold {
				logInput := *input
				logInput.Image = schemas.ImageInput{}
				initialData.ImageVariationInput = &logInput
			} else {
				initialData.ImageVariationInput = input
			}
		}
	case schemas.VideoGenerationRequest:
		params := ownedParams(req.VideoGenerationRequest.Params, nil)
		if params != nil {
			params.ExtraParams = videoPricingExtras(params.ExtraParams)
		}
		initialData.Params = params
		initialData.VideoGenerationInput = req.VideoGenerationRequest.Input
	case schemas.VideoEditRequest:
		params := ownedParams(req.VideoEditRequest.Params, nil)
		if params != nil {
			params.ExtraParams = videoPricingExtras(params.ExtraParams)
		}
		initialData.Params = params
		input := req.VideoEditRequest.Input
		if input != nil {
			// An uploaded source video is the largest thing in the request by far, so drop the
			// bytes past the threshold and keep the prompt and any reference.
			reqThreshold := largePayloadRequestThreshold(ctx)
			if reqThreshold > 0 && int64(len(input.Video.Video)) > reqThreshold {
				logInput := *input
				logInput.Video.Video = nil
				initialData.VideoEditInput = &logInput
			} else {
				initialData.VideoEditInput = input
			}
		}
	case schemas.VideoRemixRequest:
		initialData.Params = &schemas.VideoLogParams{
			VideoID: req.VideoRemixRequest.ID,
		}
		initialData.VideoGenerationInput = req.VideoRemixRequest.Input
	case schemas.VideoRetrieveRequest:
		initialData.Params = &schemas.VideoLogParams{
			VideoID: req.VideoRetrieveRequest.ID,
		}
	case schemas.VideoDownloadRequest:
		initialData.Params = &schemas.VideoLogParams{
			VideoID: req.VideoDownloadRequest.ID,
		}
	case schemas.VideoDeleteRequest:
		initialData.Params = &schemas.VideoLogParams{
			VideoID: req.VideoDeleteRequest.ID,
		}
	case schemas.PassthroughRequest, schemas.PassthroughStreamRequest:
		passthroughParams := &schemas.PassthroughLogParams{
			Method:   req.PassthroughRequest.Method,
			Path:     req.PassthroughRequest.Path,
			RawQuery: req.PassthroughRequest.RawQuery,
			Model:    req.PassthroughRequest.Model,
		}
		initialData.Params = passthroughParams
		if len(req.PassthroughRequest.Body) == 0 && req.PassthroughRequest.Form != nil {
			// A streamed multipart upload: summarize its parsed form, never the file contents.
			if summary, ok := passthroughparse.SummarizeMultipartForm(req.PassthroughRequest.Form, req.PassthroughRequest.FormTypes); ok {
				initialData.PassthroughRequestBody = string(summary)
				passthroughParams.MultipartSummary = true
			}
		} else if len(req.PassthroughRequest.Body) > 0 {
			rawCT := req.PassthroughRequest.SafeHeaders["content-type"]
			ct := strings.ToLower(rawCT)
			if strings.Contains(ct, "application/json") {
				initialData.PassthroughRequestBody = string(req.PassthroughRequest.Body)
			} else if strings.HasPrefix(ct, "multipart/form-data") {
				// Uploads (audio, images) are logged as their form fields plus the name and size of
				// each file; the file bytes are never stored.
				if summary, ok := passthroughparse.SummarizeMultipart(rawCT, req.PassthroughRequest.Body); ok {
					initialData.PassthroughRequestBody = string(summary)
					passthroughParams.MultipartSummary = true
				}
			}
		}
	}
}

// largePayloadRequestThreshold returns the request size past which captured media is trimmed, or
// 0 when ctx is nil or carries none.
func largePayloadRequestThreshold(ctx *schemas.BifrostContext) int64 {
	if ctx == nil {
		return 0
	}
	reqThreshold, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadRequestThreshold).(int64)
	return reqThreshold
}

// nativeSafeguardOutcome records only the verdict category, including when content logging is disabled.
func nativeSafeguardOutcomes(result *schemas.BifrostResponse) (map[string]string, bool) {
	if result == nil {
		return nil, false
	}
	var raw json.RawMessage
	if r := result.ResponsesResponse; r != nil {
		raw = r.SafeguardResults
	}
	if r := result.ResponsesStreamResponse; r != nil {
		raw = r.SafeguardResults
		if len(raw) == 0 && r.Response != nil {
			raw = r.Response.SafeguardResults
		}
	}
	if len(raw) == 0 {
		return nil, false
	}
	var checks []struct {
		Type   string
		Status struct {
			Type     string
			ToolUses map[string]struct{ Type, Outcome string } `json:"tool_uses"`
		}
	}
	if json.Unmarshal(raw, &checks) != nil {
		return nil, false
	}
	for _, check := range checks {
		if check.Type == "dangerous_tool_use" {
			out := make(map[string]string, len(check.Status.ToolUses))
			for id, v := range check.Status.ToolUses {
				category := v.Outcome
				if category == "" {
					category = v.Type
				}
				switch category {
				case "flagged", "not_flagged":
					out[id] = category
				default:
					out[id] = "unavailable"
				}
			}
			return out, check.Status.Type == "available"
		}
	}
	return nil, false
}
func addSafeguardOutcomes(safeguards *logstore.LogSafeguards, outcomes map[string]string) *logstore.LogSafeguards {
	if safeguards == nil {
		safeguards = &logstore.LogSafeguards{}
	}
	safeguards.ToolUses = outcomes
	if len(outcomes) == 0 {
		return safeguards
	}
	overall := "not_flagged"
	for _, v := range outcomes {
		if v == "flagged" {
			overall = v
			break
		}
		if v != "not_flagged" {
			overall = "unavailable"
		}
	}
	safeguards.Outcome = overall
	return safeguards
}
