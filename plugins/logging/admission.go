package logging

import (
	"context"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// admitOutcome says what happened to an entry offered to the write queue.
type admitOutcome int

const (
	admitQueued     admitOutcome = iota // the entry is in the queue and the writer owns its charge
	admitClosed                         // the plugin is closed or sealed; the entry was not offered
	admitFull                           // the queue is at its entry count cap
	admitSendFailed                     // the channel was closed under the producer
	admitCapacity                       // the entry does not fit under the byte limit next to what the writer owns
	admitOversize                       // the entry alone is larger than the byte limit
	admitUnsizable                      // a value in the entry cannot be sized, and its kind has no salvage
)

// refusalWarnInterval is the least time between two warnings for the same
// refusal reason; the counters count every refusal.
const refusalWarnInterval = 10 * time.Second

// admissionStats holds the counters writerCounters reports. Every field is
// atomic, so a zero value is ready to use.
type admissionStats struct {
	refusedCapacity, refusedCapacityBytes   atomic.Int64
	refusedOversize, refusedOversizeBytes   atomic.Int64
	refusedUnsizable, refusedUnsizableBytes atomic.Int64
	droppedByAge, shedCallbacks             atomic.Int64
	chargedHighWater                        atomic.Int64
	lastShedWarn                            atomic.Int64                     // unix nanos of the last shed-callback warning
	lastAgeWarn                             atomic.Int64                     // unix nanos of the last dropped-by-age warning
	lastWarn                                [admitUnsizable + 1]atomic.Int64 // unix nanos of the last warning per outcome
	lastStripWarn                           atomic.Int64                     // unix nanos of the last stripped-row warning
	strippedForCapacity                     atomic.Int64                     // parked rows stored without their content because their growth did not fit
	lastCapacityStripWarn                   atomic.Int64                     // unix nanos of the last stripped-for-capacity warning
}

// WriterCounters is a snapshot of the writer's admission counters. The
// Refused* counters count rows lost at admission (each also counted once in
// dropped_requests), except RefusedUnsizable, which also counts rows admitted
// without the values that could not be sized. StrippedForCapacity counts
// parked rows stored without their content because their verdicts' growth did
// not fit under the limit. ChargedBytes is what the writer owns now and
// ChargedBytesHighWater the most it has owned.
type WriterCounters struct {
	RefusedCapacity, RefusedCapacityBytes   int64
	RefusedOversize, RefusedOversizeBytes   int64
	RefusedUnsizable, RefusedUnsizableBytes int64
	DroppedByAge, ShedCallbacks             int64
	StrippedForCapacity                     int64
	ChargedBytes, ChargedBytesHighWater     int64
}

// writerCounters returns a snapshot of the admission counters.
func (p *LoggerPlugin) writerCounters() WriterCounters {
	s := &p.admissionStats
	// The charge read here is published to the peak before the peak is read,
	// so the peak is never below it and never falls between two reports.
	charged := p.chargedBytes.Load()
	p.noteHighWater(charged)
	return WriterCounters{
		RefusedCapacity: s.refusedCapacity.Load(), RefusedCapacityBytes: s.refusedCapacityBytes.Load(),
		RefusedOversize: s.refusedOversize.Load(), RefusedOversizeBytes: s.refusedOversizeBytes.Load(),
		RefusedUnsizable: s.refusedUnsizable.Load(), RefusedUnsizableBytes: s.refusedUnsizableBytes.Load(),
		DroppedByAge: s.droppedByAge.Load(), ShedCallbacks: s.shedCallbacks.Load(),
		StrippedForCapacity: s.strippedForCapacity.Load(),
		ChargedBytes:        charged, ChargedBytesHighWater: s.chargedHighWater.Load(),
	}
}

// admitMode says which checks an offer skips and whether it reserves a charge.
type admitMode int

const (
	admitNew     admitMode = iota // a new entry: refused once closed, charged and reserved
	admitHeld                     // a parked row released to the queue: refused only once sealed, keeps its reservation
	admitRequeue                  // an entry the writer sends back: refused only once sealed, keeps its charge
)

// admit is the one path every producer takes into the write queue. A new
// entry is refused once the plugin is closed; every entry is refused once
// Cleanup sealed it. A new entry is charged (chargeWriteQueueEntry) and its
// charge reserved under the byte limit before the send (see reserve); a send
// that fails releases that reservation, so the charge of a refused new entry
// is never held. An entry with a value that cannot be sized is admitted only
// when it is an LLM row, a log update or an MCP row, stripped of that value
// and charged for the rest (see chargeOwnedRow), and counted as unsizable once it is queued: such a value
// cannot be serialized either, so the row could not be stored with it. A held
// or requeued entry already owns
// its charge and keeps it whatever the outcome; its caller settles it on a
// refusal. The send never blocks: a full queue is a refusal (drop newest). It
// adds no lock: loads, a compare-and-swap for the reservation, and the
// channel send. The caller counts a refusal (countRefusal) when it is the
// entry's last owner. The send goes
// through publish.
func (p *LoggerPlugin) admit(entry *writeQueueEntry, mode admitMode) admitOutcome {
	if p.sealed.Load() || (mode == admitNew && p.closed.Load()) {
		return admitClosed
	}
	if mode == admitNew {
		// A queue at its count cap refuses the entry before it is charged, so
		// refused producers do not walk their rows; the send below still
		// settles a race with the writer taking an entry.
		if len(p.writeQueue) == cap(p.writeQueue) {
			return admitFull
		}
		entry.admittedAt = p.writerNow()
		if !chargeOwnedRow(entry) {
			return admitUnsizable
		}
		if outcome := p.reserveOrStrip(entry, 0); outcome != admitQueued {
			return outcome
		}
	}
	// What a strip needs counted and named is taken before the send: once
	// queued, the entry is the writer's, which can clear its row
	// (dropPayload), so admit reads nothing of it afterwards.
	var note stripNote
	if mode == admitNew {
		note = takeStripNote(entry)
	}
	outcome := p.publish(entry)
	if outcome != admitQueued && mode == admitNew {
		p.release(int64(entry.charge))
		note.undo(entry)
	}
	if outcome == admitQueued && mode == admitNew {
		p.countStripNote(note)
	}
	return outcome
}

// reserveOrStrip reserves entry's charge plus extra. An LLM row, log update
// or MCP row charged more than the whole byte limit is stripped of its
// content and reserved again, so it is stored as its scalar row (identity,
// usage, cost, status) instead of being refused: an LLM row or log update
// loses the columns a capacity strip clears (clearLogContent), an MCP row its
// arguments, result and error details with their redaction data, so content
// and redaction data go together. A relay row, relay update or agent row
// loses its bodies (reserveWithoutBodies). Only a row that is still larger
// than the limit is admitOversize. countStripNote counts it once admitted.
func (p *LoggerPlugin) reserveOrStrip(entry *writeQueueEntry, extra int) admitOutcome {
	outcome := p.reserve(int64(entry.charge + extra))
	if outcome == admitOversize && (entry.endpointLog != nil || entry.endpointLogUpdate != nil || entry.agentLog != nil) {
		return p.reserveWithoutBodies(entry, extra)
	}
	row, _, redaction := redactionScope(entry)
	if outcome != admitOversize || !row.IsValid() {
		return outcome
	}
	var names []string
	if entry.mcpLog != nil {
		var cleared string
		clearFields(row, redactedMCPIndexes, &cleared)
		clearFields(row, redaction, &cleared)
		names = append(names, cleared)
	} else {
		// A pending guardrail result is a handle the row still waits on, not
		// content: it stays.
		log := row.Addr().Interface().(*logstore.Log)
		deferred := log.DeferredGuardrail
		clearLogContent(row, &names)
		log.DeferredGuardrail = deferred
	}
	entry.oversizeStripped = strings.Join(names, ", ")
	if entry.oversizeStripped == "" {
		entry.oversizeStripped = "its verdict text"
	}
	entry.charge, _ = chargeWriteQueueEntry(entry)
	return p.reserve(int64(entry.charge + extra))
}

// reserveWithoutBodies strips a relay row, relay update or agent row charged
// more than the whole byte limit of its request and response bodies (an agent
// row also of its event body and raw transport bodies) and reserves it again;
// if it is still too large, its error details go too. These rows carry no
// redaction data. Only a row still larger than the limit after both steps is
// admitOversize.
func (p *LoggerPlugin) reserveWithoutBodies(entry *writeQueueEntry, extra int) admitOutcome {
	var names []string
	for _, withErrors := range []bool{false, true} {
		names = append(names, stripRowBodies(entry, withErrors)...)
		entry.oversizeStripped = strings.Join(names, ", ")
		entry.charge, _ = chargeWriteQueueEntry(entry)
		if outcome := p.reserve(int64(entry.charge + extra)); outcome != admitOversize || withErrors {
			return outcome
		}
	}
	return admitOversize
}

// stripRowBodies clears the bodies of a relay row, relay update or agent row,
// or with withErrors their error details, and returns the names of what it
// cleared. A relay update's body entries are set to nil (its error details
// to an empty string), so the stored row loses them too.
func stripRowBodies(entry *writeQueueEntry, withErrors bool) []string {
	var names []string
	drop := func(name string, field **string) {
		if *field != nil {
			*field, names = nil, append(names, name)
		}
	}
	switch {
	case entry.endpointLog != nil && !withErrors:
		drop("RequestBody", &entry.endpointLog.RequestBody)
		drop("ResponseBody", &entry.endpointLog.ResponseBody)
	case entry.endpointLog != nil:
		l := entry.endpointLog
		if l.ErrorDetails != "" || l.ErrorDetailsParsed != nil || l.RetainedErrorDetails != nil {
			l.ErrorDetails, l.ErrorDetailsParsed, l.RetainedErrorDetails = "", nil, nil
			names = append(names, "ErrorDetails")
		}
	case entry.agentLog != nil && !withErrors:
		l := entry.agentLog
		drop("RequestBody", &l.RequestBody)
		drop("ResponseBody", &l.ResponseBody)
		drop("EventBody", &l.EventBody)
		drop("RawRequest", &l.RawRequest)
		drop("RawResponse", &l.RawResponse)
	case entry.agentLog != nil:
		if entry.agentLog.ErrorDetails != "" {
			entry.agentLog.ErrorDetails, names = "", append(names, "ErrorDetails")
		}
	case entry.endpointLogUpdate != nil:
		keys := []string{"request_body", "response_body"}
		if withErrors {
			keys = []string{"error_details", logstore.RelayRetainedErrorDetailsUpdate}
		}
		for _, key := range keys {
			if _, ok := entry.endpointLogUpdate.updates[key]; ok {
				var cleared any // a body or retained error left out of the row
				if key == "error_details" {
					cleared = "" // the column the row stores errors in
				}
				entry.endpointLogUpdate.updates[key] = cleared
				names = append(names, key)
			}
		}
	}
	return names
}

// publish sends entry to the write queue unless Cleanup sealed it. Only the
// seal check and the non-blocking send are counted in admitting, so
// sealAndSweep waits for an offer that passed the check for two atomic
// operations and a channel offer at most: no charge walk, logger or callback
// runs inside, and an offer that starts after the seal leaves at once.
func (p *LoggerPlugin) publish(entry *writeQueueEntry) admitOutcome {
	p.admitting.Add(1)
	if p.sealed.Load() {
		p.admitting.Add(-1)
		return admitClosed
	}
	outcome := p.send(entry)
	p.admitting.Add(-1)
	return outcome
}

// chargeOwnedRow charges entry and stores the charge on it. An LLM row, a log
// update or an MCP row holding a value that cannot be sized has every such
// top-level field cleared (the dynamic ones: parameters, metadata, tool
// arguments and results) and is charged again, so it never keeps memory it is
// not charged for and its scalar columns are still stored; the entry records
// the cleared fields' names. It reports whether the entry is sizable now.
func chargeOwnedRow(entry *writeQueueEntry) (sizable bool) {
	entry.charge, sizable = chargeWriteQueueEntry(entry)
	if sizable {
		return true
	}
	row, content, redaction := redactionScope(entry)
	hadRedaction := nonZeroFields(row, redaction)
	if !clearRowFields(entry, func(_ reflect.StructField, _ reflect.Value, w *chargeWalk) bool { return !w.sizable }, &entry.stripped) {
		return false
	}
	// Redaction data is never cleared alone: if a strip took any of it, the
	// content goes in the same step, so nothing unredacted is stored. An MCP
	// row loses the columns redaction applies to; an LLM row or log update
	// loses the whole content list the capacity strip clears, since the store
	// rebuilds a content summary from sources beyond the redacted columns.
	if hadRedaction != nonZeroFields(row, redaction) {
		if entry.mcpLog != nil {
			clearFields(row, content, &entry.stripped)
		} else {
			var names []string
			clearLogContent(row, &names)
			for _, name := range names {
				if entry.stripped != "" {
					entry.stripped += ", "
				}
				entry.stripped += name
			}
		}
	}
	entry.charge, sizable = chargeWriteQueueEntry(entry)
	return sizable
}

// clearLogContent clears capacityClearedLogFields from row, keeps only the
// judge calls' pricing fields and the usage's numbers (its truncated questions,
// provider text, go), and appends cleared names to a non-nil names.
func clearLogContent(row reflect.Value, names *[]string) {
	if !row.IsValid() {
		return
	}
	for _, i := range capacityClearedLogIndexes {
		field := row.Field(i)
		if field.IsZero() {
			continue
		}
		if names != nil {
			*names = append(*names, row.Type().Field(i).Name)
		}
		field.SetZero()
	}
	log := row.Addr().Interface().(*logstore.Log)
	log.GuardrailDebugParsed = guardrailPricingOnly(log.GuardrailDebugParsed)
	if u := log.TokenUsageParsed; u != nil && u.TruncatedQuestions != nil {
		numbers := *u // a copy: the usage may be shared with the response
		numbers.TruncatedQuestions = nil
		log.TokenUsageParsed = &numbers
	}
}

// guardrailPricingOnly returns g's judge calls with only what repricing reads
// (provider, model, request type, tokens), one record per call, so each
// reprices as the call did: tiered rates and per-request fees apply per call.
// Calls with no judge model price to zero and are dropped. It returns nil when
// no record is left, keeps no judge or detection text, and leaves g unchanged.
func guardrailPricingOnly(g *schemas.BifrostGuardrailMetadata) *schemas.BifrostGuardrailMetadata {
	if g == nil {
		return nil
	}
	var calls []schemas.BifrostGuardrailJudgeCall
	for _, c := range g.JudgeCalls {
		if c.JudgeProvider == "" || c.JudgeModel == "" {
			continue
		}
		calls = append(calls, schemas.BifrostGuardrailJudgeCall{JudgeProvider: c.JudgeProvider, JudgeModel: c.JudgeModel, JudgeRequestType: c.JudgeRequestType,
			PromptTokens: c.PromptTokens, PromptTokensDetails: c.PromptTokensDetails, CompletionTokens: c.CompletionTokens, CompletionTokensDetails: c.CompletionTokensDetails, TotalTokens: c.TotalTokens})
	}
	if len(calls) == 0 {
		return nil
	}
	return &schemas.BifrostGuardrailMetadata{JudgeCalls: calls}
}

// redactionLogFields and redactionMCPFields are the redaction data of a row:
// what the store's redaction wrapper applies, the mapping it writes, and the
// mapping a permitted read reveals.
var (
	redactionLogFields = []string{"RedactionData", "RedactionMapping", "RevealRedactionMapping"}
	redactionMCPFields = []string{"RedactionData", "RedactionMapping", "RevealRedactionMapping"}
)

// redactedLogFields are the Log columns the store's redaction wrapper applies
// RedactionData to: the request and response histories and outputs, the
// embedding, speech, image and video inputs, passthrough parameters, the raw
// and passthrough bodies, the content summary and the error details.
// redactedMCPFields are the MCP row's: arguments, result and error details.
// A strip that clears redaction data clears these with it.
var (
	redactedLogFields = []string{
		"InputHistory", "InputHistoryParsed", "ResponsesInputHistory", "ResponsesInputHistoryParsed",
		"OutputMessage", "OutputMessageParsed", "ResponsesOutput", "ResponsesOutputParsed",
		"EmbeddingInput", "EmbeddingInputParsed", "SpeechInput", "SpeechInputParsed",
		"ImageGenerationInput", "ImageGenerationInputParsed", "ImageEditInput", "ImageEditInputParsed",
		"VideoGenerationInput", "VideoGenerationInputParsed", "Params", "ParamsParsed",
		"RawRequest", "RawResponse", "PassthroughRequestBody", "PassthroughResponseBody",
		"ContentSummary", "ErrorDetails", "ErrorDetailsParsed",
	}
	redactedMCPFields = []string{"Arguments", "ArgumentsParsed", "Result", "ResultParsed", "ErrorDetails", "ErrorDetailsParsed"}
)

// Indexes of the lists above, resolved once.
var (
	redactionLogIndexes = fieldIndexes(reflect.TypeOf(logstore.Log{}), redactionLogFields)
	redactedLogIndexes  = fieldIndexes(reflect.TypeOf(logstore.Log{}), redactedLogFields)
	redactionMCPIndexes = fieldIndexes(reflect.TypeOf(logstore.MCPToolLog{}), redactionMCPFields)
	redactedMCPIndexes  = fieldIndexes(reflect.TypeOf(logstore.MCPToolLog{}), redactedMCPFields)
)

// redactionScope returns entry's row and the indexes of its redacted content
// and of its redaction data, or an invalid value for an entry with no such row.
func redactionScope(entry *writeQueueEntry) (row reflect.Value, content, redaction []int) {
	switch {
	case entry.log != nil:
		return reflect.ValueOf(entry.log).Elem(), redactedLogIndexes, redactionLogIndexes
	case entry.logUpdate != nil:
		return reflect.ValueOf(entry.logUpdate).Elem(), redactedLogIndexes, redactionLogIndexes
	case entry.mcpLog != nil:
		return reflect.ValueOf(entry.mcpLog).Elem(), redactedMCPIndexes, redactionMCPIndexes
	}
	return reflect.Value{}, nil, nil
}

// nonZeroFields returns how many of the fields at indexes are set on row.
func nonZeroFields(row reflect.Value, indexes []int) int {
	n := 0
	for _, i := range indexes {
		if row.IsValid() && !row.Field(i).IsZero() {
			n++
		}
	}
	return n
}

// clearFields clears the set fields at indexes on row and appends their names
// to names.
func clearFields(row reflect.Value, indexes []int, names *string) {
	for _, i := range indexes {
		if field := row.Field(i); !field.IsZero() {
			field.SetZero()
			if *names != "" {
				*names += ", "
			}
			*names += row.Type().Field(i).Name
		}
	}
}

// capacityKeptLogFields are the Log columns a row stripped for capacity
// keeps: identity, governance (the multi-value ID and name lists included,
// which SerializeFields turns into their filter columns), status, routing,
// usage, cost and times, and the small sources of derived columns charged at
// admission (token usage for cached tokens and the cost split, batch and video
// debug), and the unexported read-path flags. Every other column is in
// capacityClearedLogFields;
// TestCapacityStripClassifiesEveryLogField fails on a column in neither.
var capacityKeptLogFields = []string{
	"ID", "IncNumber", "ParentRequestID", "Timestamp", "CreatedAt", "Object", "IsPassthrough",
	"Provider", "Model", "Alias", "CanonicalModelName", "AliasModelFamily", "ServerSideFallbackModel",
	"ServedModel", "NumberOfRetries", "FallbackIndex", "SessionID", "AgentCorrelationID",
	"ClusterNodeID", "SelectedKeyID", "SelectedKeyName", "VirtualKeyID", "VirtualKeyName",
	"SelectedPromptName", "SelectedPromptVersion", "SelectedPromptID", "UserID", "UserName",
	"UserEmail", "TeamID", "TeamName", "CustomerID", "CustomerName", "BusinessUnitID",
	"BusinessUnitName", "ProjectID", "ProjectName", "TeamIDs", "TeamNames", "CustomerIDs",
	"CustomerNames", "BusinessUnitIDs", "BusinessUnitNames", "TeamIDsParsed", "TeamNamesParsed",
	"CustomerIDsParsed", "CustomerNamesParsed", "BusinessUnitIDsParsed", "BusinessUnitNamesParsed",
	"BudgetIDs", "RateLimitIDs", "BudgetIDsParsed", "RateLimitIDsParsed", "UserAgent", "App",
	"ClientIP", "Status", "StopReason", "Stream", "IsLargePayloadRequest", "IsLargePayloadResponse",
	"HasObject", "ObjectStoreID", "ContentHidden", "ServiceTier", "Speed", "InferenceGeo",
	"RawResponseFormat", "PassthroughParseFormat", "PassthroughStreamFormat",
	"PassthroughParseMaxBytes", "RoutingRuleID", "RoutingRuleName", "ModelRouterID",
	"ModelRouterName", "ComplexityTier", "ComplexityMechanism", "ComplexityScore", "AttemptTrail",
	"AttemptTrailParsed", "RoutingEnginesUsed", "RoutingEnginesUsedStr", "ToolCallNames",
	"ToolCallNamesStr", "RoutingMetadata", "RoutingMetadataParsed", "BatchDebug", "BatchDebugParsed",
	"VideoDebug", "VideoDebugParsed", "PromptTokens", "CompletionTokens", "TotalTokens",
	"CachedReadTokens", "TokenUsage", "TokenUsageParsed", "Latency", "UpstreamLatency",
	"OverheadLatency", "OverheadBreakdown", "OverheadBreakdownParsed", "InputCost", "OutputCost",
	"AdditionalCost", "Cost", "CostBreakdown", "ChildCount", "ChildrenCost", "ChildrenTokens",
	"SessionChildCount", "SessionTotalCost", "SessionTotalTokens",
	"usageRebuiltFromColumns", "billingPayloadsHydrated", // unexported read-path flags
	"CacheDebug", "CacheDebugParsed", // pricing inputs: flags, IDs, model names and numbers
	"GuardrailDebugParsed", // reduced to the judge calls' pricing fields (guardrailPricingOnly)
}

// capacityClearedLogFields are the Log columns a row stripped for capacity
// loses whatever their size: content (bodies, messages, summaries, errors),
// what verdicts add (guardrail output, plugin log lines, safeguard outcomes),
// metadata, the redaction data of the content it no longer holds, and
// transient relations.
var capacityClearedLogFields = []string{
	"InputHistory", "ResponsesInputHistory", "OutputMessage", "ResponsesOutput", "EmbeddingInput",
	"EmbeddingOutput", "RerankOutput", "OCROutput", "Params", "Tools", "ToolCalls", "SpeechInput",
	"TranscriptionInput", "OCRInput", "ImageGenerationInput", "ImageEditInput", "ImageVariationInput",
	"VideoGenerationInput", "VideoEditInput", "SpeechOutput", "TranscriptionOutput",
	"ImageGenerationOutput", "ListModelsOutput", "VideoGenerationOutput", "VideoRetrieveOutput",
	"VideoDownloadOutput", "VideoListOutput", "VideoDeleteOutput", "LiveSession", "ErrorDetails",
	"ContentSummary", "RawRequest", "RawResponse", "PassthroughRequestBody",
	"PassthroughResponseBody", "InputHistoryParsed", "ResponsesInputHistoryParsed",
	"OutputMessageParsed", "ResponsesOutputParsed", "EmbeddingInputParsed", "EmbeddingOutputParsed",
	"RerankOutputParsed", "OCROutputParsed", "ParamsParsed", "ToolsParsed", "ToolCallsParsed",
	"ErrorDetailsParsed", "SpeechInputParsed", "TranscriptionInputParsed", "OCRInputParsed",
	"ImageGenerationInputParsed", "ImageEditInputParsed", "ImageVariationInputParsed",
	"SpeechOutputParsed", "TranscriptionOutputParsed", "ImageGenerationOutputParsed",
	"ListModelsOutputParsed", "VideoGenerationInputParsed", "VideoEditInputParsed",
	"VideoGenerationOutputParsed", "VideoRetrieveOutputParsed", "VideoDownloadOutputParsed",
	"VideoListOutputParsed", "VideoDeleteOutputParsed", "LiveSessionParsed", "GuardrailDebug",
	"PluginLogs", "RoutingEngineLogs", "Safeguards", "SafeguardsParsed",
	"Metadata", "MetadataParsed", "RedactionData",
	"RedactionMapping", "RevealRedactionMapping", "DeferredGuardrail", "RealtimeInputCorrection",
	"VirtualKey", "SelectedKey", "RoutingRule",
}

// capacityClearedLogIndexes are the indexes in logstore.Log of
// capacityClearedLogFields, resolved once; a listed name that is not a field
// stops the process at start.
var capacityClearedLogIndexes = fieldIndexes(reflect.TypeOf(logstore.Log{}), capacityClearedLogFields)

// fieldIndexes returns the index in struct type t of each named field.
func fieldIndexes(t reflect.Type, names []string) []int {
	indexes := make([]int, len(names))
	for i, name := range names {
		field, ok := t.FieldByName(name)
		if !ok || len(field.Index) != 1 {
			panic("logging: strip lists unknown " + t.Name() + " field " + name)
		}
		indexes[i] = field.Index[0]
	}
	return indexes
}

// clearRowFields clears every settable, non-zero top-level field of entry's
// LLM row, log update or MCP row for which drop reports true, given the field,
// its value and the walk of that field alone, and appends the cleared fields'
// names to names. It reports false when the entry holds none of those rows.
// O(fields and the values they reach).
func clearRowFields(entry *writeQueueEntry, drop func(field reflect.StructField, v reflect.Value, w *chargeWalk) bool, names *string) bool {
	var row reflect.Value
	switch {
	case entry.log != nil:
		row = reflect.ValueOf(entry.log).Elem()
	case entry.logUpdate != nil:
		row = reflect.ValueOf(entry.logUpdate).Elem()
	case entry.mcpLog != nil:
		row = reflect.ValueOf(entry.mcpLog).Elem()
	default:
		return false
	}
	for i := 0; i < row.NumField(); i++ {
		field := row.Field(i)
		if !field.CanSet() || field.IsZero() {
			continue
		}
		w := chargeWalk{sizable: true}
		w.typed(field, 1)
		if drop(row.Type().Field(i), field, &w) {
			field.SetZero()
			if *names != "" {
				*names += ", "
			}
			*names += row.Type().Field(i).Name
		}
	}
	return true
}

// stripForCapacity clears every column of capacityClearedLogFields from a
// parked row whose growth does not fit under the byte limit, so the row is
// written with its identity, governance, status, routing, usage and cost
// columns, and whatever its verdicts added, of any size, goes with its
// content. It decides by the list alone (no walk), recharges the row and
// counts it once in stripped_for_capacity, warning at most once per
// refusalWarnInterval; the names of the cleared columns are gathered only for
// the warning it emits.
func (p *LoggerPlugin) stripForCapacity(row *writeQueueEntry) {
	first := !row.capacityStripped
	warn := first && p.claimCapacityStripWarn()
	var fields []string
	names := &fields
	if !warn {
		names = nil
	}
	clearLogContent(reflect.ValueOf(row.log).Elem(), names)
	row.charge, _ = chargeWriteQueueEntry(row)
	if !first {
		return
	}
	row.capacityStripped = true
	p.admissionStats.strippedForCapacity.Add(1)
	if warn {
		p.logger.Warn("log %s grew past the log writer byte limit (%d) while held for its verdicts; it is stored without %s; further rows are counted in stripped_for_capacity", row.log.ID, p.writerConfig.WriteQueueMaxBytes, strings.Join(fields, ", "))
	}
}

// claimCapacityStripWarn reports whether a capacity strip may warn now, at
// most once per refusalWarnInterval.
func (p *LoggerPlugin) claimCapacityStripWarn() bool {
	s := &p.admissionStats
	now := time.Now().UnixNano()
	last := s.lastCapacityStripWarn.Load()
	return now-last >= int64(refusalWarnInterval) && s.lastCapacityStripWarn.CompareAndSwap(last, now)
}

// countStripped counts a row queued or parked without the values that could
// not be sized, with the charge it was admitted with. A row is counted once,
// however many times it was offered or stripped.
func (p *LoggerPlugin) countStripped(entry *writeQueueEntry) {
	if entry.stripped == "" {
		return
	}
	entry.stripped = ""
	if entry.strippedCounted {
		return
	}
	entry.strippedCounted = true
	p.admissionStats.refusedUnsizable.Add(1)
	p.admissionStats.refusedUnsizableBytes.Add(int64(entry.charge))
}

// stripNote is what an accepted row's strips leave to count and warn about:
// the fields it is stored without because they could not be sized, and the
// content reserveOrStrip cleared from a row larger than the limit, with the
// row's kind, ID and charge, taken while the caller still owns the entry.
type stripNote struct {
	kind, id, stripped, oversize string
	charge                       int64
	firstStripped, firstOversize bool // not counted before for this entry
}

// takeStripNote takes entry's strips into a note and marks them counted on the
// entry, so a later loss does not count them again (countStripped); undo
// puts them back if the entry is not accepted.
func takeStripNote(entry *writeQueueEntry) stripNote {
	n := stripNote{stripped: entry.stripped, charge: int64(entry.charge)}
	if !entry.capacityStripped {
		n.oversize = entry.oversizeStripped
	}
	if n.stripped == "" && n.oversize == "" {
		return n
	}
	n.kind, n.id = entryKindAndID(entry)
	if n.stripped != "" {
		n.firstStripped, entry.stripped, entry.strippedCounted = !entry.strippedCounted, "", true
	}
	if n.oversize != "" {
		n.firstOversize, entry.capacityStripped = true, true
	}
	return n
}

// undo restores the marks takeStripNote set on an entry that was not accepted.
func (n stripNote) undo(entry *writeQueueEntry) {
	if n.stripped != "" {
		entry.stripped = n.stripped
		entry.strippedCounted = !n.firstStripped
	}
	if n.firstOversize {
		entry.capacityStripped = false
	}
}

// countStripNote counts an accepted row's strips once each, in
// refused_unsizable and stripped_for_capacity, and warns about each at most
// once per refusalWarnInterval, naming the row and what it is stored without.
func (p *LoggerPlugin) countStripNote(n stripNote) {
	s := &p.admissionStats
	if n.firstStripped {
		s.refusedUnsizable.Add(1)
		s.refusedUnsizableBytes.Add(n.charge)
	}
	if n.stripped != "" {
		now := time.Now().UnixNano()
		if last := s.lastStripWarn.Load(); now-last >= int64(refusalWarnInterval) && s.lastStripWarn.CompareAndSwap(last, now) {
			p.logger.Warn("%s %s holds a value that cannot be sized or stored; it is stored without %s; further stripped rows are counted in refused_unsizable", n.kind, n.id, n.stripped)
		}
	}
	if n.firstOversize {
		s.strippedForCapacity.Add(1)
		if p.claimCapacityStripWarn() {
			p.logger.Warn("%s %s is larger than the log writer byte limit (%d); it is stored without %s; further rows are counted in stripped_for_capacity", n.kind, n.id, p.writerConfig.WriteQueueMaxBytes, n.oversize)
		}
	}
}

// entryKindAndID names entry's row kind and ID for a warning.
func entryKindAndID(entry *writeQueueEntry) (kind, id string) {
	switch {
	case entry.logUpdate != nil:
		return "log update", entry.logUpdate.ID
	case entry.mcpLog != nil:
		return "MCP tool log", entry.mcpLog.ID
	case entry.log != nil:
		return "log", entry.log.ID
	}
	return "log", ""
}

// send pushes entry to the write queue without blocking. A send on a channel
// Cleanup closed under the producer is absorbed and reported as admitSendFailed.
func (p *LoggerPlugin) send(entry *writeQueueEntry) (outcome admitOutcome) {
	defer func() {
		if recover() != nil {
			outcome = admitSendFailed
		}
	}()
	select {
	case p.writeQueue <- entry:
		return admitQueued
	default:
		return admitFull
	}
}

// reserve adds n charged bytes to what the writer owns if they fit under
// write_queue_max_bytes (0 means no limit). An entry larger than the limit is
// admitOversize; one that does not fit next to what is owned is admitCapacity,
// which also wakes the writer so it flushes what it holds.
func (p *LoggerPlugin) reserve(n int64) admitOutcome {
	limit := p.writerConfig.WriteQueueMaxBytes
	if limit <= 0 {
		p.forceReserve(n)
		return admitQueued
	}
	if n > limit {
		return admitOversize
	}
	for {
		used := p.chargedBytes.Load()
		if used+n > limit {
			p.wake()
			return admitCapacity
		}
		if p.chargedBytes.CompareAndSwap(used, used+n) {
			p.noteHighWater(used + n)
			return admitQueued
		}
	}
}

// reserveGrowth adds n charged bytes to what the writer owns if they fit under
// write_queue_max_bytes (always without a limit), and reports whether they did.
func (p *LoggerPlugin) reserveGrowth(n int64) bool {
	limit := p.writerConfig.WriteQueueMaxBytes
	if limit <= 0 {
		p.forceReserve(n)
		return true
	}
	for {
		used := p.chargedBytes.Load()
		if used+n > limit {
			return false
		}
		if p.chargedBytes.CompareAndSwap(used, used+n) {
			p.noteHighWater(used + n)
			return true
		}
	}
}

// forceReserve adds n charged bytes without a limit check: a release (n < 0),
// or the scalar row left of a parked row stripped for capacity.
func (p *LoggerPlugin) forceReserve(n int64) {
	p.noteHighWater(p.chargedBytes.Add(n))
}

// noteHighWater raises the high-water mark of charged bytes to used.
func (p *LoggerPlugin) noteHighWater(used int64) {
	for {
		high := p.admissionStats.chargedHighWater.Load()
		if used <= high || p.admissionStats.chargedHighWater.CompareAndSwap(high, used) {
			return
		}
	}
}

// wake asks the writer to flush what it holds, without blocking: one wake
// waits at most, later ones coalesce into it until the writer takes it
// (takeWake).
func (p *LoggerPlugin) wake() {
	if !p.wakeRequested.CompareAndSwap(false, true) {
		return
	}
	select {
	case p.writerWake <- struct{}{}:
	default:
	}
}

// takeWake consumes a waiting wake, so the next capacity refusal sends one.
func (p *LoggerPlugin) takeWake() {
	p.wakeRequested.Store(false)
}

// wakePending reports whether a wake is waiting for the writer, without
// consuming it.
func (p *LoggerPlugin) wakePending() bool {
	return p.wakeRequested.Load()
}

// batchByteTarget is the charged bytes at which the writer closes a batch:
// max_batch_bytes, or a quarter of write_queue_max_bytes when that is smaller,
// so a batch never holds most of what the limit allows.
func (p *LoggerPlugin) batchByteTarget() int {
	target := p.writerConfig.MaxBatchBytes
	if limit := p.writerConfig.WriteQueueMaxBytes; limit > 0 && limit/4 < int64(target) {
		target = int(limit / 4)
	}
	return max(target, 1)
}

// countRefusal counts an entry the write queue refused, for the send site
// that is its last owner: every refusal but a closed plugin is one lost row in
// dropped_requests. A full queue or a capacity refusal is attributed to a
// migration pause when the writer is paused; capacity, oversize and unsizable
// refusals also count in their class with the entry's charge, after the total,
// so a reader that loads the class first never sees it above the total; a row
// stripped of an unsizable value counts once as unsizable too. A warning is
// logged at most once per reason per refusalWarnInterval.
func (p *LoggerPlugin) countRefusal(outcome admitOutcome, entry *writeQueueEntry, kind, id string) {
	s := &p.admissionStats
	charge := int64(entry.charge)
	switch outcome {
	case admitFull:
		p.countDrop()
	case admitSendFailed:
		p.droppedRequests.Add(1)
	case admitCapacity:
		p.countDrop()
		s.refusedCapacity.Add(1)
		s.refusedCapacityBytes.Add(charge)
	case admitOversize:
		p.droppedRequests.Add(1)
		s.refusedOversize.Add(1)
		s.refusedOversizeBytes.Add(charge)
	case admitUnsizable:
		p.droppedRequests.Add(1)
		s.refusedUnsizable.Add(1)
		s.refusedUnsizableBytes.Add(charge)
	default:
		return
	}
	// A row stripped of a value that could not be sized and then lost is
	// still counted once as unsizable, besides its single dropped_requests.
	if outcome == admitUnsizable {
		entry.stripped = ""
	} else {
		p.countStripped(entry)
	}
	if outcome == admitSendFailed {
		return
	}
	now := time.Now().UnixNano()
	last := s.lastWarn[outcome].Load()
	if now-last < int64(refusalWarnInterval) || !s.lastWarn[outcome].CompareAndSwap(last, now) {
		return
	}
	switch outcome {
	case admitFull:
		p.logger.Warn("log write queue full (%d entries), dropping %s %s; further drops are counted in dropped_requests", p.writerConfig.WriteQueueCapacity, kind, id)
	case admitCapacity:
		p.logger.Warn("log writer holds its byte limit (%d charged bytes), dropping %s %s of %d bytes; further refusals are counted", p.writerConfig.WriteQueueMaxBytes, kind, id, charge)
	case admitOversize:
		p.logger.Warn("%s %s of %d charged bytes is larger than the log writer byte limit (%d), dropping it; further refusals are counted", kind, id, charge, p.writerConfig.WriteQueueMaxBytes)
	case admitUnsizable:
		p.logger.Warn("%s %s holds a value that cannot be sized or stored, dropping it; further refusals are counted", kind, id)
	}
}

// release returns n charged bytes the writer no longer owns.
func (p *LoggerPlugin) release(n int64) {
	p.chargedBytes.Add(-n)
}

// settle ends entry: its charge is released exactly once, whoever calls it
// first. It reports whether this call settled it, so a caller counting losses
// counts only entries still owned.
func (p *LoggerPlugin) settle(entry *writeQueueEntry) bool {
	if entry == nil || !entry.settled.CompareAndSwap(false, true) {
		return false
	}
	p.release(int64(entry.charge + entry.allowance))
	return true
}

// releaseAllowance releases what is left of a parked row's verdict allowance
// when the row leaves parking, so the row is queued with its charge alone.
func (p *LoggerPlugin) releaseAllowance(row *writeQueueEntry) {
	if row.allowance > 0 {
		p.release(int64(row.allowance))
		row.allowance = 0
	}
}

// dropEntries settles every entry still owned and counts each of them once as
// dropped. Entries already settled (written, dropped, or settled by an earlier
// path) are neither released nor counted again, and an agent row handed back
// only for its reconciliation is stored, so it is released and not counted.
// It returns the writes it counted as lost and the reconciliations of stored
// rows it abandoned.
func (p *LoggerPlugin) dropEntries(entries []*writeQueueEntry) (lost, abandoned int64) {
	for _, entry := range entries {
		if !p.settle(entry) {
			continue
		}
		if entry.reconcileOnly {
			abandoned++
		} else {
			lost++
		}
	}
	if lost > 0 {
		p.droppedRequests.Add(lost)
	}
	return lost, abandoned
}

// parkRow charges a completed row held until its verdicts land and reserves
// that charge under the byte limit, so a parked row is owned by the writer
// like a queued one; it is refused as an LLM row would be at admission. The
// row is released to the queue by writeHeldRow, or swept by sealAndSweep. A
// refused row is returned with its outcome for the caller to count.
func (p *LoggerPlugin) parkRow(entry *logstore.Log, callback func(entry *logstore.Log)) (*writeQueueEntry, admitOutcome) {
	row := &writeQueueEntry{log: entry, callback: callback, admittedAt: p.writerNow()}
	if !chargeOwnedRow(row) {
		return row, admitUnsizable
	}
	outcome := p.reserveOrStrip(row, verdictGrowthAllowance)
	if outcome == admitQueued {
		row.allowance = verdictGrowthAllowance
		p.countStripNote(takeStripNote(row))
	}
	return row, outcome
}

// verdictGrowthAllowance is reserved with every parked row, next to its
// charge, for what its verdicts add: enough for one judge call's pricing
// record (guardrailPricingOnly), which charges 686 bytes with an 11-character
// model name and 920 with a 128-character one, so a stripped row keeps one
// judge call's pricing within what it reserved when it was parked. A row keeps
// at most this much reserved past its charge (keepAllowance).
const verdictGrowthAllowance = 1 << 10

// regrowHeldRow recharges a parked row whose verdicts may have added content
// (metadata, redaction data, plugin log lines, judge calls) and reserves the
// growth: first from what the row reserved (its charge and what is left of
// verdictGrowthAllowance), then under the byte limit. Growth that does not fit
// strips the row (stripForCapacity, which keeps one pricing record per judge
// call), and fitStrippedRow drops the judge records
// that still do not fit, so verdict growth never passes the limit. A value its
// verdicts added that cannot be sized is stripped as at admission
// (chargeOwnedRow) and counted once as unsizable. The new charge is released
// with the row. It reports whether the row is sizable now; one that is not
// must not be queued with a partial charge.
func (p *LoggerPlugin) regrowHeldRow(row *writeQueueEntry) bool {
	held := int64(row.charge + row.allowance)
	if !chargeOwnedRow(row) {
		row.allowance = 0
		p.forceReserve(int64(row.charge) - held) // settled by the caller with this charge
		return false
	}
	need := int64(row.charge) - held
	switch {
	case need <= 0:
		p.keepAllowance(row, -need)
	case p.reserveGrowth(need):
		row.allowance = 0
	default:
		p.stripForCapacity(row)
		p.fitStrippedRow(row, held)
	}
	p.countStripNote(takeStripNote(row))
	return true
}

// keepAllowance keeps up to verdictGrowthAllowance of what a parked row holds
// reserved past its charge (spare) as its allowance and releases the rest, so
// a strip that shrinks a row does not leave other rows refused for bytes it no
// longer holds.
func (p *LoggerPlugin) keepAllowance(row *writeQueueEntry, spare int64) {
	keep := min(spare, int64(verdictGrowthAllowance))
	p.release(spare - keep)
	row.allowance = int(keep)
}

// fitStrippedRow reserves what a row stripped for capacity holds now from what
// it held before (held) plus what reserveGrowth grants. Judge records that do
// not fit are dropped, last first. Growth left once none is left is of columns
// no verdict writes (an identifier a caller set on the row while it was held):
// it is charged anyway, the one case past the limit, so the recorded charge
// always equals what the row holds.
func (p *LoggerPlugin) fitStrippedRow(row *writeQueueEntry, held int64) {
	row.allowance = 0
	for {
		need := int64(row.charge) - held
		if need <= 0 {
			p.keepAllowance(row, -need)
			return
		}
		if p.reserveGrowth(need) {
			return
		}
		var calls []schemas.BifrostGuardrailJudgeCall
		if g := row.log.GuardrailDebugParsed; g != nil {
			calls = g.JudgeCalls
		}
		if len(calls) == 0 {
			p.forceReserve(need)
			return
		}
		row.log.GuardrailDebugParsed = nil
		if len(calls) > 1 {
			row.log.GuardrailDebugParsed = &schemas.BifrostGuardrailMetadata{JudgeCalls: append([]schemas.BifrostGuardrailJudgeCall(nil), calls[:len(calls)-1]...)}
		}
		row.charge, _ = chargeWriteQueueEntry(row)
	}
}

// requeue sends an entry the writer took back to the queue, keeping its
// charge (a transfer, not a settle). An entry the queue refuses is settled
// and counted as dropped, unless ctx, the context of the batch that took it,
// has ended by then: shutdown raced the offer, so the entry stays owned by the
// caller, which hands it to the drain. While drainPending runs, the entry goes
// to the drain's own pending work instead, which no queue capacity bounds. It
// reports whether the entry was queued and, when not, whether the caller
// still owns it.
func (p *LoggerPlugin) requeue(ctx context.Context, entry *writeQueueEntry) (queued, owned bool) {
	if p.drainTakesRequeues.Load() && !p.sealed.Load() {
		p.drainRequeued = append(p.drainRequeued, entry)
		return true, false
	}
	if p.admit(entry, admitRequeue) == admitQueued {
		return true, false
	}
	if ctx.Err() != nil {
		return false, true
	}
	if p.settle(entry) {
		p.countDrop()
	}
	return false, false
}

// sealAndSweep ends admission for good and settles what is left: Cleanup runs
// it after the drain, so it sets sealed (every later offer is refused, held and
// requeued entries included) and then takes every entry still in the channel
// and every row still parked, counting each as dropped once and releasing its
// charge. It first waits for the offers that passed their sealed check
// before it was set (publish): such an offer is a channel offer, so the wait
// is short, and a row it queues is swept too. A row parked after the sweep is
// settled by holdRow.
func (p *LoggerPlugin) sealAndSweep() {
	p.sealed.Store(true)
	for p.admitting.Load() != 0 {
		runtime.Gosched()
	}
	var late []*writeQueueEntry
sweep:
	for {
		select {
		case entry, ok := <-p.writeQueue:
			if !ok {
				break sweep
			}
			late = append(late, entry)
		default:
			break sweep
		}
	}
	p.heldGuardrailRows.Range(func(key, _ any) bool {
		if value, held := p.heldGuardrailRows.LoadAndDelete(key); held {
			late = append(late, value.(*writeQueueEntry))
		}
		return true
	})
	if len(late) > 0 {
		p.logger.Warn("logging plugin sealed with %d entries still pending; dropping them", len(late))
		p.dropEntries(late)
	}
}
