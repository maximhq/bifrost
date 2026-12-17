package traceingest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

const (
	// matchSkew widens a span's time window when looking for its gateway call by fingerprint, for
	// the clock difference between the SDK's host and Bifrost's.
	matchSkew = 5 * time.Second
	// gatewayStatusProcessing is a gateway row whose call has not finished: its numbers are not final.
	gatewayStatusProcessing = "processing"
)

// matchRetryDelays are when a trace with unlinked model or tool calls is looked at again. A gateway
// row is written after its call ends and through a batching writer, so it can land after the span.
// The last pass also refreshes snapshots, which picks up a cost the gateway computed late.
var matchRetryDelays = []time.Duration{2 * time.Second, 10 * time.Second, 60 * time.Second}

// Pricer prices token usage from the model catalog. *modelcatalog.ModelCatalog implements it.
type Pricer interface {
	CalculateCostForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *modelcatalog.PricingLookupScopes) float64
	GetProvidersForModel(model string) []schemas.ModelProvider
}

// linksLLM reports whether a span of this kind is a model call a gateway LLM row can stand for.
func linksLLM(kind string) bool {
	return kind == logstore.TraceSpanKindLLM || kind == logstore.TraceSpanKindEmbedding
}

// enrichTrace links a trace's model and tool spans to the gateway calls behind them and prices the
// ones that stay unlinked. It returns the spans the trace should be looked at again for, sorted:
// the model and tool spans still unlinked, and the linked spans whose gateway row was not final
// yet. None means the trace is settled.
//
// A span is matched by the strongest evidence available, in this order:
//
//  1. The gateway request named this trace, through a link header or traceparent. Its parent span
//     id points at the model span, at a span below it (an HTTP client span), or at the span the
//     model span sits under.
//  2. The provider's response id is the same on the span and on the gateway row.
//  3. One gateway row, and only one, has the same model and last user message inside the span's
//     time window, limited to the tracing key's virtual keys when it is bound to any.
func (s *Service) enrichTrace(ctx context.Context, key logstore.TraceKey) (pending []string, err error) {
	spans, err := s.store.ListTraceSpans(ctx, key.ProjectID, key.TraceID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*logstore.TraceSpan, len(spans))
	children := make(map[string][]*logstore.TraceSpan)
	for _, span := range spans {
		byID[span.SpanID] = span
		children[span.ParentSpanID] = append(children[span.ParentSpanID], span)
	}
	existing, err := s.store.ListTraceSpanLinks(ctx, key.ProjectID, key.TraceID)
	if err != nil {
		return nil, err
	}
	// matched maps a span id to the gateway rows found for it and how. replaces is set when the
	// match took the place of a stored fingerprint link, whose rows must be unlinked first.
	type match struct {
		method   string
		kind     string
		logIDs   []string
		replaces bool
	}
	matched := make(map[string]*match)
	takenBy := make(map[string]string) // gateway row id to the span it stands for
	// cleared holds the spans that lost every row of a fingerprint link to stronger evidence for
	// another span: their stored links and snapshot are dropped. displacedBy names, for a span that
	// lost its rows that way, the span that took them.
	cleared := make(map[string]struct{})
	displacedBy := make(map[string]string)
	for _, link := range existing {
		m := matched[link.SpanID]
		if m == nil {
			m = &match{method: link.Method, kind: link.LogKind}
			matched[link.SpanID] = m
		}
		m.logIDs = append(m.logIDs, link.LogID)
		takenBy[link.LogID] = link.SpanID
	}
	// A snapshot is written only after its link rows, and cleared before they are deleted, so a span
	// with a snapshot and no link rows holds a clear that did not land (on ClickHouse, a fold from
	// another instance can overwrite it). It is cleared again here, unless this pass links the span.
	for _, span := range spans {
		if (span.LinkSnapshotParsed != nil || span.LinkMethod != "") && matched[span.SpanID] == nil {
			cleared[span.SpanID] = struct{}{}
		}
	}
	// linkedBefore holds the spans that had link rows when the pass started.
	linkedBefore := make(map[string]struct{}, len(matched))
	for spanID := range matched {
		linkedBefore[spanID] = struct{}{}
	}
	// heldFirmly reports whether a gateway row stands for a span by more than a guess (a fingerprint
	// or a parent inference). A row held only by a guess is offered again to a stronger match for
	// another span.
	heldFirmly := func(logID string) bool {
		owner, used := takenBy[logID]
		if !used {
			return false
		}
		m := matched[owner]
		return m == nil || !weakLinkMethod(m.method)
	}
	// replaceable reports whether a span is free for a named or response-id match: it has none, or
	// only a guess, which stronger evidence takes over.
	replaceable := func(span *logstore.TraceSpan) bool {
		m := matched[span.SpanID]
		return m == nil || weakLinkMethod(m.method)
	}
	claim := func(span *logstore.TraceSpan, call *logstore.GatewayCall, method string) {
		if owner, used := takenBy[call.ID]; used {
			if owner == span.SpanID {
				// Stronger evidence for the row this span already holds by a guess promotes the
				// link, so a later pass cannot move the row away. The rows stay linked once.
				if m := matched[owner]; weakLinkMethod(m.method) && method != m.method && method != LinkMethodFingerprint {
					m.method, m.replaces = method, true
				}
				return
			}
			if method == LinkMethodFingerprint || heldFirmly(call.ID) {
				return
			}
			// The row stands for another span only by a guess. Such a link holds one call's chain, so
			// stronger evidence for this span takes the whole chain: the other span lets go of every
			// row it held, fallback attempts included.
			for _, id := range matched[owner].logIDs {
				delete(takenBy, id)
			}
			delete(matched, owner)
			cleared[owner] = struct{}{}
			displacedBy[owner] = span.SpanID
		}
		m := matched[span.SpanID]
		if m != nil && weakLinkMethod(m.method) && method != LinkMethodFingerprint {
			// Stronger evidence replaces the guess: its rows are free for other spans.
			for _, id := range m.logIDs {
				delete(takenBy, id)
			}
			m = &match{method: method, kind: call.LogKind, replaces: true}
			matched[span.SpanID] = m
		}
		if m == nil {
			m = &match{method: method, kind: call.LogKind}
			matched[span.SpanID] = m
		}
		m.logIDs = append(m.logIDs, call.ID)
		takenBy[call.ID] = span.SpanID
	}

	// 1. Gateway rows that named this trace. Every call that names its span, or a span inside it,
	// is placed before any call is placed by inference from a parent above its span: a call that
	// names a span directly is better evidence than an older one that names the span's parent.
	named, err := s.store.FindGatewayCallsByTraceID(ctx, key.TraceID)
	if err != nil {
		return nil, err
	}
	// Parent inferences are placed again from scratch after the named calls, closest call first: a
	// sibling span that arrived since the last pass can be the better fit for a call placed on
	// another. previous keeps each span's stored parent inference until the pass is placed.
	previous := make(map[string]*match)
	for spanID, m := range matched {
		if m.method != LinkMethodParent {
			continue
		}
		for _, id := range m.logIDs {
			delete(takenBy, id)
		}
		delete(matched, spanID)
		previous[spanID] = m
	}
	// namedRoots holds the first attempts among the calls that named the trace: a call whose first
	// attempt is not among them can no longer be placed.
	namedRoots := make(map[string]struct{}, len(named))
	for _, call := range named {
		if call.ParentRequestID == nil {
			namedRoots[call.ID] = struct{}{}
		}
	}
	// kindFits reports which spans a gateway call can stand for: a model span for an LLM row, a
	// tool span for an MCP row.
	kindFits := func(call *logstore.GatewayCall) func(kind string) bool {
		if call.LogKind == logstore.TraceLinkedLogKindMCP {
			return func(kind string) bool { return kind == logstore.TraceSpanKindTool }
		}
		return linksLLM
	}
	// A call that names its span, or a span inside it, is placed first: it is better evidence than
	// a call that names the span's parent.
	for _, call := range named {
		if heldFirmly(call.ID) || call.ParentRequestID != nil {
			continue // a fallback attempt is reached through its first attempt
		}
		fits := kindFits(call)
		// One gateway call per span: a span already standing for a call is not offered again.
		wants := func(span *logstore.TraceSpan) bool { return fits(span.Kind) && replaceable(span) }
		method := LinkMethodHeader
		if call.ParentSpanID != nil && len(*call.ParentSpanID) == 16 && len(key.TraceID) == 32 {
			// A W3C-sized pair came from traceparent unless a header said otherwise; either way the
			// evidence is the same, so the label only records the likelier source.
			method = LinkMethodTraceparent
		}
		if target := spanAboveGatewayCall(call, byID, wants); target != nil {
			claim(target, call, method)
		}
	}
	// Then the calls that name a parent of their span. Each round places the call and span that
	// are closest in time over every call still unplaced, so a farther call never takes a span a
	// closer one fits, whatever order the calls come back in. A span takes one inferred call.
	placedByParent := make(map[string]struct{}) // spans given a call this way
	placedCalls := make(map[string]struct{})    // calls placed this way
	unplaced := make([]*logstore.GatewayCall, 0, len(named))
	for _, call := range named {
		if call.ParentRequestID == nil {
			unplaced = append(unplaced, call)
		}
	}
	for len(unplaced) > 0 {
		var bestCall *logstore.GatewayCall
		var bestTarget *logstore.TraceSpan
		var bestGap time.Duration
		kept := unplaced[:0]
		for _, call := range unplaced {
			if heldFirmly(call.ID) {
				continue
			}
			if _, placed := placedCalls[call.ID]; placed {
				continue
			}
			fits := kindFits(call)
			wants := func(span *logstore.TraceSpan) bool {
				_, placed := placedByParent[span.SpanID]
				return !placed && fits(span.Kind) && replaceable(span)
			}
			target := spanBelowGatewayCall(call, children, wants)
			if target == nil {
				continue
			}
			kept = append(kept, call)
			gap := call.Timestamp.Sub(target.StartTime).Abs()
			if bestCall == nil || gap < bestGap ||
				(gap == bestGap && (call.Timestamp.Before(bestCall.Timestamp) || (call.Timestamp.Equal(bestCall.Timestamp) && call.ID < bestCall.ID))) {
				bestCall, bestTarget, bestGap = call, target, gap
			}
		}
		if bestCall == nil {
			break
		}
		claim(bestTarget, bestCall, LinkMethodParent)
		placedByParent[bestTarget.SpanID] = struct{}{}
		placedCalls[bestCall.ID] = struct{}{}
		unplaced = slices.DeleteFunc(kept, func(call *logstore.GatewayCall) bool { return call == bestCall })
	}
	// A stored parent inference the pass did not place again is resolved here:
	//   - the span took the same call again: it keeps the whole chain it held, so a fallback row
	//     that expired is noticed by the retention check below rather than dropped from the link;
	//   - the span took nothing and the call is gone from the gateway rows (retention removed it):
	//     the stored link is kept, and the retention check marks it expired;
	//   - otherwise (the span holds another call now, or its call went to another span or no
	//     longer fits) its stored links and snapshot are dropped, or replaced by its new match.
	for spanID, prev := range previous {
		current := matched[spanID]
		switch {
		case current != nil && current.method == LinkMethodParent && len(current.logIDs) == 1 && slices.Contains(prev.logIDs, current.logIDs[0]):
			current.logIDs = prev.logIDs
			for _, id := range prev.logIDs {
				takenBy[id] = spanID
			}
		case current == nil && !holdsAny(takenBy, prev.logIDs) && !namesAny(namedRoots, prev.logIDs):
			matched[spanID] = prev
			for _, id := range prev.logIDs {
				takenBy[id] = spanID
			}
		default:
			cleared[spanID] = struct{}{}
		}
	}

	// 2. Provider response id.
	byResponseID := make(map[string]*logstore.TraceSpan)
	var responseIDs []string
	for _, span := range spans {
		if replaceable(span) && linksLLM(span.Kind) && span.ProviderResponseID != "" {
			byResponseID[span.ProviderResponseID] = span
			responseIDs = append(responseIDs, span.ProviderResponseID)
		}
	}
	calls, err := s.store.FindGatewayCallsByProviderResponseIDs(ctx, responseIDs)
	if err != nil {
		return nil, err
	}
	for _, call := range calls {
		if call.ProviderResponseID == nil {
			continue
		}
		span := byResponseID[*call.ProviderResponseID]
		if span == nil {
			continue
		}
		if call.ParentRequestID != nil {
			// The id is a fallback attempt's. The call is its chain, reached through the first
			// attempt: claiming the root links the whole chain, and a root another span already
			// holds is not claimed twice.
			root := *call
			root.ID, root.ParentRequestID = *call.ParentRequestID, nil
			call = &root
		}
		claim(span, call, LinkMethodResponseID)
	}

	// 3. Fingerprint, accepted only when exactly one gateway row fits.
	for _, span := range spans {
		if matched[span.SpanID] != nil || !linksLLM(span.Kind) || span.ContentHidden {
			continue
		}
		// The stored input is text, so a prompt that is itself JSON and structured input read back
		// from JSON look alike. Both readings are tried; the fit must be unique across them.
		var fingerprints []string
		for _, fingerprint := range []string{SpanInputFingerprint(decodeValue(span.Input)), literalInputFingerprint(span.Input)} {
			if fingerprint != "" && !slices.Contains(fingerprints, fingerprint) {
				fingerprints = append(fingerprints, fingerprint)
			}
		}
		if len(fingerprints) == 0 {
			continue
		}
		end := span.StartTime
		if span.EndTime != nil {
			end = *span.EndTime
		}
		var candidates []*logstore.GatewayCall
		full := false
		for _, fingerprint := range fingerprints {
			found, err := s.store.FindGatewayCallsByFingerprint(ctx, fingerprint, span.StartTime.Add(-matchSkew), end.Add(matchSkew), s.virtualKeysFor(ctx, span.TracingKeyID))
			if err != nil {
				return nil, err
			}
			full = full || len(found) >= logstore.MaxFingerprintCandidates
			candidates = append(candidates, found...)
		}
		if full {
			continue // a full page cannot show that a fit is unique
		}
		var fits []*logstore.GatewayCall
		for _, call := range candidates {
			// A row another span holds by fingerprint still counts: the fingerprint cannot tell it
			// apart from the others, so it makes this span's fit ambiguous. A fallback attempt is
			// reached through its first attempt.
			if heldFirmly(call.ID) || call.ParentRequestID != nil || slices.ContainsFunc(fits, func(seen *logstore.GatewayCall) bool { return seen.ID == call.ID }) {
				continue
			}
			if span.Model != "" && !sameModel(span.Model, call.Model) {
				continue
			}
			if span.TotalTokens > 0 && call.TotalTokens > 0 && span.TotalTokens != call.TotalTokens {
				continue
			}
			fits = append(fits, call)
		}
		if len(fits) == 1 {
			claim(span, fits[0], LinkMethodFingerprint)
		}
	}

	// chainOf reads the gateway rows of a match once per pass.
	chains := make(map[string][]*logstore.GatewayCall)
	chainOf := func(spanID string, m *match) ([]*logstore.GatewayCall, error) {
		if chain, ok := chains[spanID]; ok {
			return chain, nil
		}
		chain, err := s.store.FindGatewayCallChain(ctx, m.kind, m.logIDs)
		if err != nil {
			return nil, err
		}
		chains[spanID] = chain
		return chain, nil
	}

	// A span whose fingerprint rows all went to stronger evidence for other spans drops its links
	// and snapshot, so its rollup falls back to its own SDK numbers. A span that found a new match
	// in the same pass has its stored links replaced by the write below instead. The snapshot is
	// cleared before the link rows are deleted: if the clear fails, the rows still name the span,
	// so the next pass finds it again and finishes the clear. A span whose rows went to a match
	// that the write below refuses, because retention removed part of its chain, keeps its links
	// and snapshot: nobody else will hold the call, and the retention check marks the stored link
	// expired on a pass that no longer moves it.
	for spanID := range cleared {
		if m := matched[spanID]; m != nil {
			m.replaces = true
			continue
		}
		if taker, ok := displacedBy[spanID]; ok {
			if m := matched[taker]; m != nil {
				chain, err := chainOf(taker, m)
				if err != nil {
					return nil, err
				}
				if len(chain) == 0 || missesAny(chain, m.logIDs) {
					continue
				}
			}
		}
		if byID[spanID] != nil {
			if err := s.updateEnrichment(ctx, key.ProjectID, key.TraceID, spanID, logstore.TraceSpanEnrichment{ClearLink: true}); err != nil {
				return nil, err
			}
		}
		if err := s.store.DeleteTraceSpanLinks(ctx, key.ProjectID, key.TraceID, spanID); err != nil {
			return nil, err
		}
	}

	// Write the links and the snapshot of each linked span.
	for spanID, m := range matched {
		span := byID[spanID]
		if span == nil {
			continue
		}
		chain, err := chainOf(spanID, m)
		if err != nil {
			return nil, err
		}
		if len(chain) == 0 || missesAny(chain, m.logIDs) {
			// Retention removed some or all of the gateway rows. A stored link keeps the numbers it
			// copied from the whole chain instead of shrinking to the rows that are left, and is
			// marked expired. A new match (one replacing a stored link, or a first link) is not
			// written from a partial chain: the stored link and its snapshot stay as they are.
			if !m.replaces && span.LinkSnapshotParsed != nil && !span.LinkedLogExpired {
				if err := s.updateEnrichment(ctx, key.ProjectID, key.TraceID, spanID, logstore.TraceSpanEnrichment{LinkedLogExpired: new(true)}); err != nil {
					return nil, err
				}
			}
			if _, had := linkedBefore[spanID]; !had {
				// A rejected first match leaves the span unlinked: it is priced and retried below
				// like any other unlinked call.
				delete(matched, spanID)
			}
			continue
		}
		links := make([]*logstore.TraceSpanLink, 0, len(chain))
		snapshot := &logstore.TraceLinkSnapshot{}
		final := true
		var cost, latency float64
		priced, timed := false, false
		for _, call := range chain {
			links = append(links, &logstore.TraceSpanLink{ProjectID: key.ProjectID, TraceID: key.TraceID, SpanID: spanID, LogKind: call.LogKind, LogID: call.ID, Method: m.method, ExpiresAt: span.ExpiresAt})
			if call.Status == gatewayStatusProcessing {
				final = false
			}
			snapshot.PromptTokens += call.PromptTokens
			snapshot.CompletionTokens += call.CompletionTokens
			snapshot.TotalTokens += call.TotalTokens
			snapshot.CachedReadTokens += call.CachedReadTokens
			if call.Cost != nil {
				cost += *call.Cost
				priced = true
			}
			if call.Latency != nil {
				latency += *call.Latency
				timed = true
			}
			if call.ProviderResponseID != nil && *call.ProviderResponseID != "" {
				snapshot.ResponseIDs = append(snapshot.ResponseIDs, *call.ProviderResponseID)
			}
			// The chain is oldest first, so the attempt that answered names the model. An MCP row's
			// model column holds the tool name, which is not a model: its snapshot names none.
			if call.LogKind == logstore.TraceLinkedLogKindLLM {
				snapshot.Model, snapshot.Provider = call.Model, call.Provider
			}
		}
		// Sorted so the stored snapshot does not change with the order rows come back in.
		slices.Sort(snapshot.ResponseIDs)
		snapshot.ResponseIDs = slices.Compact(snapshot.ResponseIDs)
		if priced {
			snapshot.Cost = &cost
		}
		if timed {
			snapshot.LatencyMs = &latency
		}
		if m.replaces {
			if err := s.store.DeleteTraceSpanLinks(ctx, key.ProjectID, key.TraceID, spanID); err != nil {
				return nil, err
			}
		}
		if err := s.store.CreateTraceSpanLinks(ctx, links); err != nil {
			return nil, err
		}
		if !final {
			// The call is still running: its tokens and cost are not known yet. A span whose old link
			// was just replaced drops that link's numbers now, and counts its own until this call is
			// final, instead of showing the numbers of a row it no longer links.
			pending = append(pending, spanID)
			if m.replaces {
				if err := s.updateEnrichment(ctx, key.ProjectID, key.TraceID, spanID, logstore.TraceSpanEnrichment{ClearLink: true}); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := s.updateEnrichment(ctx, key.ProjectID, key.TraceID, spanID, logstore.TraceSpanEnrichment{LinkMethod: &m.method, LinkSnapshot: snapshot, LinkedLogExpired: new(false)}); err != nil {
			return nil, err
		}
	}

	// Price what stayed unlinked and came with no cost of its own.
	for _, span := range spans {
		if matched[span.SpanID] != nil {
			continue
		}
		if linksLLM(span.Kind) || span.Kind == logstore.TraceSpanKindTool {
			pending = append(pending, span.SpanID)
		}
		if !linksLLM(span.Kind) || span.Cost != nil || span.TotalTokens == 0 || span.Model == "" {
			continue
		}
		if cost, provider, ok := s.estimateCost(span); ok {
			enrichment := logstore.TraceSpanEnrichment{Cost: &cost, CostEstimated: new(true), PricedFrom: new(logstore.TraceSpanPricingInputsOf(span))}
			if span.Provider == "" {
				enrichment.Provider = &provider
			}
			if err := s.updateEnrichment(ctx, key.ProjectID, key.TraceID, span.SpanID, enrichment); err != nil {
				if !errors.Is(err, logstore.ErrTraceSpanChanged) {
					return nil, err
				}
				pending = append(pending, span.SpanID) // a fold changed the span after it was read: price it again on the next pass
			}
		}
	}
	slices.Sort(pending)
	return slices.Compact(pending), nil
}

// holdsAny reports whether any of the gateway rows stands for a span in takenBy.
func holdsAny(takenBy map[string]string, logIDs []string) bool {
	for _, id := range logIDs {
		if _, ok := takenBy[id]; ok {
			return true
		}
	}
	return false
}

// namesAny reports whether any of the gateway rows is in named.
func namesAny(named map[string]struct{}, logIDs []string) bool {
	for _, id := range logIDs {
		if _, ok := named[id]; ok {
			return true
		}
	}
	return false
}

// spanAboveGatewayCall finds the span a gateway row that named this trace belongs to when the row's
// parent span id points at the model span itself or at a span below it (an HTTP client span made by
// the SDK's instrumentation).
func spanAboveGatewayCall(call *logstore.GatewayCall, byID map[string]*logstore.TraceSpan, wants func(span *logstore.TraceSpan) bool) *logstore.TraceSpan {
	if call.ParentSpanID == nil || *call.ParentSpanID == "" {
		return nil
	}
	seen := 0
	for span := byID[*call.ParentSpanID]; span != nil && seen < 64; span, seen = byID[span.ParentSpanID], seen+1 {
		if wants(span) {
			return span
		}
		if span.Kind != logstore.TraceSpanKindHTTP && span.Kind != logstore.TraceSpanKindUnknown {
			break // a task, chain or agent span is not "inside" a model call: stop climbing
		}
	}
	return nil
}

// spanBelowGatewayCall finds the span a gateway row that named this trace belongs to when the row's
// parent span id points at the span the model span sits under (a Braintrust span.export() of the
// enclosing span): the model span directly under it whose time window holds the call.
func spanBelowGatewayCall(call *logstore.GatewayCall, children map[string][]*logstore.TraceSpan, wants func(span *logstore.TraceSpan) bool) *logstore.TraceSpan {
	if call.ParentSpanID == nil || *call.ParentSpanID == "" {
		return nil
	}
	var under []*logstore.TraceSpan
	for _, child := range children[*call.ParentSpanID] {
		if wants(child) {
			under = append(under, child)
		}
	}
	if len(under) == 0 {
		return nil
	}
	// Take the call under the parent that started closest to the gateway call, among those whose
	// time window holds it. A single child is checked too: its sibling may not have arrived yet, and
	// the first gateway call to look would otherwise take it. Calls made one after another are told apart this way; two
	// that started at the same instant are not, and stay unlinked.
	var best *logstore.TraceSpan
	var bestGap time.Duration
	tied := false
	for _, child := range under {
		end := child.StartTime
		if child.EndTime != nil {
			end = *child.EndTime
		}
		if call.Timestamp.Before(child.StartTime.Add(-matchSkew)) || call.Timestamp.After(end.Add(matchSkew)) {
			continue
		}
		if child.Model != "" && call.LogKind == logstore.TraceLinkedLogKindLLM && !sameModel(child.Model, call.Model) {
			continue
		}
		gap := call.Timestamp.Sub(child.StartTime).Abs()
		switch {
		case best == nil || gap < bestGap:
			best, bestGap, tied = child, gap, false
		case gap == bestGap:
			tied = true
		}
	}
	if tied {
		return nil
	}
	return best
}

// sameModel compares model names ignoring a provider prefix: "openai/gpt-4o" is "gpt-4o".
func sameModel(a, b string) bool {
	bare := func(name string) string {
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		return strings.ToLower(name)
	}
	return bare(a) == bare(b)
}

// virtualKeysFor returns the virtual keys a tracing key is bound to, which narrow the fingerprint
// search to that key's own gateway traffic.
func (s *Service) virtualKeysFor(ctx context.Context, tracingKeyID string) []string {
	if tracingKeyID == "" {
		return nil
	}
	key, err := s.config.GetTracingKey(ctx, tracingKeyID)
	if err != nil {
		return nil
	}
	return key.VirtualKeyIDs
}

// estimateCost prices a span from the model catalog. The provider is the one the span names, else
// the model's provider prefix or the first catalog provider that serves the model. ok is false when nothing prices it: the span
// stays unpriced rather than getting a guessed number.
func (s *Service) estimateCost(span *logstore.TraceSpan) (cost float64, provider string, ok bool) {
	if s.pricer == nil {
		return 0, "", false
	}
	usage := &schemas.BifrostLLMUsage{PromptTokens: span.PromptTokens, CompletionTokens: span.CompletionTokens, TotalTokens: span.TotalTokens}
	if span.CachedReadTokens > 0 || span.CachedWriteTokens > 0 {
		usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{CachedReadTokens: span.CachedReadTokens, CachedWriteTokens: span.CachedWriteTokens}
	}
	requestType := schemas.ChatCompletionRequest
	if span.Kind == logstore.TraceSpanKindEmbedding {
		requestType = schemas.EmbeddingRequest
	}
	model := span.Model
	var providers []schemas.ModelProvider
	if span.Provider != "" {
		// SDKs name providers loosely ("openai.chat", "OpenAI"): take the leading word, lowercased.
		name := strings.ToLower(span.Provider)
		if i := strings.IndexAny(name, ". "); i > 0 {
			name = name[:i]
		}
		providers = append(providers, schemas.ModelProvider(name))
		// A model prefixed with that same provider ("openai/gpt-4o") is priced by its bare name. A
		// prefix naming another provider is part of the model name and stays.
		if i := strings.Index(model, "/"); i > 0 && strings.ToLower(model[:i]) == name {
			model = model[i+1:]
		}
	} else if i := strings.Index(model, "/"); i > 0 {
		providers = append(providers, schemas.ModelProvider(strings.ToLower(model[:i])))
		model = model[i+1:]
	}
	if span.Provider == "" {
		// Only a span that names no provider is priced by a provider found from the catalog: a
		// named provider without a price for the model leaves the span unpriced.
		providers = append(providers, s.pricer.GetProvidersForModel(model)...)
	}
	for _, candidate := range providers {
		if cost := s.pricer.CalculateCostForUsage(usage, candidate, model, requestType, nil); cost > 0 {
			return cost, string(candidate), true
		}
	}
	return 0, "", false
}

// missesAny reports whether some linked row id is absent from the chain read back. A chain can lose
// a row to retention and gain a later attempt in the same pass, so its size alone does not show it.
func missesAny(chain []*logstore.GatewayCall, ids []string) bool {
	found := make(map[string]struct{}, len(chain))
	for _, call := range chain {
		found[call.ID] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			return true
		}
	}
	return false
}

// updateEnrichment writes enrichment onto one span while holding the span write lock, which the
// fold commit holds too. On ClickHouse the write reads the span, patches it and inserts it again;
// a commit between the two would be replaced by the stale copy. The lock covers the write only, not
// the gateway lookups before it, so ingest does not wait on them.
func (s *Service) updateEnrichment(ctx context.Context, projectID, traceID, spanID string, enrichment logstore.TraceSpanEnrichment) error {
	s.spanWriteMu.Lock()
	defer s.spanWriteMu.Unlock()
	return s.store.UpdateTraceSpanEnrichment(ctx, projectID, traceID, spanID, enrichment)
}
