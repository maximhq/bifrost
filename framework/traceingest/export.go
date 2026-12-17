package traceingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

// Attributes the export puts on a connector trace and its spans, so a backend can tell an SDK trace
// from a gateway request and find the ids the SDK sent.
const (
	AttrTraceOrigin     = schemas.TraceAttrOrigin // TraceOriginSDK
	AttrTraceSource     = "bifrost.trace.source"  // braintrust | langfuse | arize | otel
	AttrTraceProjectID  = "bifrost.trace.project_id"
	AttrTraceOriginalID = "bifrost.trace.original_id"
	AttrSpanOriginalID  = "bifrost.span.original_id"
	AttrSpanKind        = "bifrost.span.kind"
	// AttrSpanLinkMethod is set on a span whose model call this gateway served, and says how the two
	// were matched. The connectors receive that call once more as a gateway trace; a backend that
	// counts usage counts it there. Request metrics skip SDK traces (see schemas.TraceAttrOrigin).
	AttrSpanLinkMethod = "bifrost.span.link_method"

	// TraceOriginSDK marks a trace received from an SDK, not made by a gateway request.
	TraceOriginSDK = schemas.TraceOriginSDK
)

// TraceExporter hands a trace to the observability connectors. The HTTP server implements it with
// the tracer's own fan-out, so an SDK trace reaches the same connectors as gateway traffic. An error
// means the connectors could not take the trace (the exporter is not ready yet): its spans are not
// marked sent, and the trace is exported again on a later pass.
//
// Delivery is best-effort and at most once per gateway, as it is for gateway traces. A nil error
// marks the spans sent whatever each connector then did with them, so a span is not sent again when
// a connector was skipped at its concurrency cap or its own emit failed. An export is also lost
// when the gateway restarts before it ran (exports waiting for a slot or a retry are held in
// memory only) or when the drain at shutdown is cut off by the shutdown deadline. Which spans were
// sent is remembered per gateway, so two gateways on one log store that both roll up a trace may
// both export it.
type TraceExporter interface {
	ExportTrace(ctx context.Context, trace *schemas.Trace) error
}

// exportConcurrency bounds how many exports run at once, off the rollup loop.
const exportConcurrency = 4

// exportMemory is how long the export remembers which spans of a trace it sent. A span that arrives
// later than this after its trace was exported is sent again with the spans that came after it.
const exportMemory = time.Hour

// exportSweepEvery is how often remembered exports older than exportMemory are dropped. A trace's
// own expired memory is checked when it is exported, so the sweep only bounds the map.
const exportSweepEvery = time.Minute

// exportQueueLimit bounds the exports converted and waiting for a slot. Past it a trace is not
// queued and its spans are not marked sent, so a later rollup of the trace sends them.
const exportQueueLimit = 256

// exportRetryDelay is how long a trace whose export could not start (the queue was full, its spans
// could not be read, the exporter was not ready) waits for its next pass. It is booked again on
// every pass that cannot export, with no bound, until the export starts or the trace is gone.
const exportRetryDelay = 5 * time.Second

// exportState is the export's handles and per-gateway delivery history: the exporter, the slots
// that bound concurrent exports, the admitted exports still running, and which spans of each trace
// were sent.
type exportState struct {
	exporter TraceExporter
	slots    chan struct{}
	wg       sync.WaitGroup
	// stop is cancelled when the drain at close runs past its deadline: an admitted export still
	// waiting for a slot gives up, and one being sent has its context cancelled.
	stop       context.Context
	cancelStop context.CancelFunc
	// now is the clock spans are checked for expiry by; time.Now, tests replace it.
	now func() time.Time

	mu        sync.Mutex
	sent      map[logstore.TraceKey]*exportedTrace
	lastSweep time.Time
	pending   int  // exports handed off and not yet returned
	closed    bool // set by Close: no export is admitted after it
	dropped   int  // exports refused at the queue limit, for the log
}

// exportedTrace is the span ids of one trace the connectors were sent, and when that was last done.
type exportedTrace struct {
	spans map[string]struct{}
	at    time.Time
}

// SetExporter sets where completed traces are sent. Without one, nothing is exported. Call it before
// StartRollups and the first request.
func (s *Service) SetExporter(exporter TraceExporter) {
	if exporter == nil {
		s.export = nil
		return
	}
	stop, cancelStop := context.WithCancel(context.Background())
	s.export = &exportState{
		exporter: exporter, slots: make(chan struct{}, exportConcurrency), stop: stop, cancelStop: cancelStop, now: time.Now,
		sent: make(map[logstore.TraceKey]*exportedTrace), lastSweep: time.Now(),
	}
}

// exportTrace sends the spans of a completed trace the connectors have not received yet. The spans
// are read and converted here, and handed to the exporter off the rollup loop. It reports whether
// the export could not start (the spans could not be read, or the queue was full): the caller then
// books another pass for the trace.
func (s *Service) exportTrace(ctx context.Context, trace *logstore.Trace) (pending bool) {
	state := s.export
	if state == nil {
		return false
	}
	spans, err := s.store.ListTraceSpans(ctx, trace.ProjectID, trace.TraceID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("traceingest: failed to load trace %s for export, retrying in %s: %v", trace.TraceID, exportRetryDelay, err)
		}
		return true
	}
	key := logstore.TraceKey{ProjectID: trace.ProjectID, TraceID: trace.TraceID}
	now := state.now()
	state.mu.Lock()
	if now.Sub(state.lastSweep) >= exportSweepEvery {
		for stale, entry := range state.sent {
			if now.Sub(entry.at) > exportMemory {
				delete(state.sent, stale)
			}
		}
		state.lastSweep = now
	}
	entry := state.sent[key]
	if entry != nil && now.Sub(entry.at) > exportMemory {
		entry = nil
	}
	// A span still open is not sent yet: it is sent, with its end time, when a later rollup finds it
	// ended. So is a partial span (merge rows whose base has not arrived): it is sent, with the name,
	// start and content of its base, when the base arrives. A span past its expiry is never sent, as
	// the rollup does not count it, also while it is still stored.
	fresh := make([]*logstore.TraceSpan, 0, len(spans))
	var root *logstore.TraceSpan
	nowUTC := now.UTC()
	for _, span := range spans {
		if span.ExpiresAt != nil && !span.ExpiresAt.After(nowUTC) {
			continue
		}
		// A Langfuse trace container has no end time of its own: once the rollup says the trace has
		// ended, the container ends with its last observation, as the rollup reads it. A span that
		// committed after the rollup is in this listing too, so the end covers it.
		// It stays open while another observation is open: one committed after the rollup was read
		// is in this listing, and the container is sent again with its end once that one ends.
		if span.SpanID == trace.RootSpanID && span.EndTime == nil && !span.Partial && !trace.InProgress && trace.EndTime != nil && !openObservation(spans, span, nowUTC) {
			ended := *span
			ended.EndTime = latestEnd(trace.EndTime, spans, nowUTC)
			// The container's own start can be later than its observations' ends (a trace-create
			// stamped with its event time): it never ends before it starts.
			if ended.EndTime != nil && ended.EndTime.Before(ended.StartTime) {
				start := ended.StartTime
				ended.EndTime = &start
			}
			span = &ended
		}
		if span.SpanID == trace.RootSpanID {
			root = span
		}
		if span.EndTime == nil || span.Partial {
			continue
		}
		if entry != nil {
			if _, done := entry.spans[span.SpanID]; done {
				continue
			}
		}
		fresh = append(fresh, span)
	}
	if len(fresh) == 0 || state.closed {
		state.mu.Unlock()
		return false
	}
	if state.pending >= exportQueueLimit {
		state.dropped++
		dropped := state.dropped
		state.mu.Unlock()
		if s.logger != nil && (dropped == 1 || dropped%1000 == 0) {
			s.logger.Warn("traceingest: %d connector exports are pending; trace %s is retried in %s (%d deferred so far)", exportQueueLimit, trace.TraceID, exportRetryDelay, dropped)
		}
		return true
	}
	if entry == nil {
		entry = &exportedTrace{spans: make(map[string]struct{}, len(fresh))}
		state.sent[key] = entry
	}
	for _, span := range fresh {
		entry.spans[span.SpanID] = struct{}{}
	}
	entry.at = now
	state.pending++
	// Counted before the lock is released, so Close, which waits on the group after it sets closed
	// under the same lock, waits for every export admitted before it, also one still converting.
	state.wg.Add(1)
	state.mu.Unlock()
	converted := connectorTrace(trace, fresh, root)
	go func() {
		defer state.wg.Done()
		defer func() {
			state.mu.Lock()
			state.pending--
			state.mu.Unlock()
		}()
		// An admitted export waits for its slot even when the service is closing: its spans are
		// marked sent, so a later rollup would not send them. Close waits for it until the drain's
		// deadline, which gives up the exports still waiting.
		select {
		case state.slots <- struct{}{}:
		case <-state.stop.Done():
			return
		}
		defer func() { <-state.slots }()
		if state.stop.Err() != nil {
			return // the slot came free as the drain gave up
		}
		// A span can expire while the export waits for its slot: expiry is read again here, and the
		// trace is converted again without what expired. Nothing is sent when no span is left.
		if live, liveRoot := unexpired(fresh, root, state.now().UTC()); len(live) < len(fresh) || (root != nil && liveRoot == nil) {
			if len(live) == 0 {
				return
			}
			converted = connectorTrace(trace, live, liveRoot)
		}
		exportCtx, cancel := context.WithTimeout(state.stop, time.Minute)
		defer cancel()
		if err := state.exporter.ExportTrace(exportCtx, converted); err != nil {
			s.unmarkExported(entry, fresh)
			s.scheduleExportRetry(key)
			if s.logger != nil {
				s.logger.Warn("traceingest: connectors could not take trace %s, retrying in %s: %v", trace.TraceID, exportRetryDelay, err)
			}
		}
	}()
	return false
}

// unmarkExported forgets that spans of a trace were sent, so the next pass sends them again. It
// clears the entry the export was admitted under: a newer entry, made after that one expired, holds
// the marks of a later export and is left as it is.
func (s *Service) unmarkExported(entry *exportedTrace, spans []*logstore.TraceSpan) {
	state := s.export
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, span := range spans {
		delete(entry.spans, span.SpanID)
	}
}

// unexpired returns the spans, and the root context, that are not past their expiry at now.
func unexpired(spans []*logstore.TraceSpan, root *logstore.TraceSpan, now time.Time) ([]*logstore.TraceSpan, *logstore.TraceSpan) {
	live := make([]*logstore.TraceSpan, 0, len(spans))
	for _, span := range spans {
		if span.ExpiresAt == nil || span.ExpiresAt.After(now) {
			live = append(live, span)
		}
	}
	if root != nil && root.ExpiresAt != nil && !root.ExpiresAt.After(now) {
		root = nil
	}
	return live, root
}

// scheduleExportRetry books a pass for a trace whose export could not start or was refused. A pass
// already booked for the trace and not yet fired, due or not, is kept: it tries the export too. The booking is marked as the
// export's own, so a matching schedule that comes after it still books its last refresh (see
// scheduleRetry): the pass it causes books that refresh instead of forgetting the trace.
func (s *Service) scheduleExportRetry(key logstore.TraceKey) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	now := time.Now()
	if current, scheduled := s.retries.Get(key); scheduled && !current.at.IsZero() {
		return
	}
	// No matching retries are left: the pass is a last one, forgotten after it runs.
	s.retries.Put(key, matchRetry{attempt: len(matchRetryDelays), at: now.Add(exportRetryDelay), final: true, export: true})
}

// closeExports stops admitting exports and waits for the admitted ones until ctx is done. A direct
// caller of FlushRollups after this gets no export, instead of one that outlives the service. When
// ctx ends first, the exports still waiting for a slot give up, the ones being sent have their
// context cancelled, and their spans stay marked sent: they are lost, as export is best-effort
// (see TraceExporter).
func (s *Service) closeExports(ctx context.Context) {
	state := s.export
	if state == nil {
		return
	}
	state.mu.Lock()
	state.closed = true
	state.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		state.wg.Wait()
	}()
	select {
	case <-drained:
		state.cancelStop()
		return
	case <-ctx.Done():
	}
	state.mu.Lock()
	cut := state.pending
	state.mu.Unlock()
	state.cancelStop()
	if s.logger != nil {
		s.logger.Warn("traceingest: the shutdown deadline cut off %d connector exports; their spans are not sent", cut)
	}
}

// openObservation reports whether a span other than root is still open as the rollup counts it: it
// has no end or is a partial row whose base has not arrived, and has not expired.
func openObservation(spans []*logstore.TraceSpan, root *logstore.TraceSpan, now time.Time) bool {
	for _, span := range spans {
		if span.SpanID == root.SpanID || (span.EndTime != nil && !span.Partial) {
			continue
		}
		if span.ExpiresAt != nil && !span.ExpiresAt.After(now) {
			continue
		}
		return true
	}
	return false
}

// waitForExports blocks until every export handed off so far has returned. Tests call it.
func (s *Service) waitForExports() {
	if s.export != nil {
		s.export.wg.Wait()
	}
}

// connectorTrace converts stored spans of one trace into the trace the connectors consume. Ids
// become W3C-sized hex ids (see connectorIDFor), the GenAI fields go under their OTel GenAI names so
// every connector maps them as it maps gateway calls, and what the SDK sent is kept beside them. The
// trace labels (origin, source, project, original id) are set on the trace and on every span, for
// connectors that export span attributes only. root is the trace's root span, nil when it has none:
// it is the trace's RootSpan in every batch, also one that does not send it again, so a connector
// has the root's context for a late span. The OTLP connector never groups an SDK trace by session
// (see schemas.TraceAttrOrigin), so every batch keeps the trace id its root was first exported under.
func connectorTrace(trace *logstore.Trace, spans []*logstore.TraceSpan, root *logstore.TraceSpan) *schemas.Trace {
	traceID := connectorIDFor(trace.Source, trace.ProjectID, trace.TraceID, 32)
	labels := map[string]any{
		AttrTraceOrigin: TraceOriginSDK, AttrTraceSource: trace.Source, AttrTraceProjectID: trace.ProjectID, AttrTraceOriginalID: trace.TraceID,
	}
	// The trace starts no later than its earliest span in this batch: a span committed after the
	// rollup was read can start before the rollup's start.
	start := trace.StartTime
	for _, span := range spans {
		if span.StartTime.Before(start) {
			start = span.StartTime
		}
	}
	out := &schemas.Trace{
		TraceID:    traceID,
		InternalID: trace.ProjectID + ":" + trace.TraceID,
		StartTime:  start,
		Attributes: maps.Clone(labels),
		Spans:      make([]*schemas.Span, 0, len(spans)),
	}
	if trace.EndTime != nil {
		// The trace ends no earlier than its latest span in this batch, nor than its root span,
		// which a late-only batch does not send again.
		end := trace.EndTime
		if root != nil && root.EndTime != nil && root.EndTime.After(*end) {
			end = root.EndTime
		}
		for _, span := range spans {
			if span.EndTime != nil && span.EndTime.After(*end) {
				end = span.EndTime
			}
		}
		out.EndTime = *end
	}
	if trace.SessionID != "" {
		out.Attributes[schemas.TraceAttrSessionID] = trace.SessionID
	}
	for _, span := range spans {
		converted := connectorSpan(trace.Source, trace.ProjectID, traceID, span, labels)
		out.Spans = append(out.Spans, converted)
		if span.SpanID == trace.RootSpanID {
			out.RootSpan = converted
		}
	}
	if out.RootSpan == nil && root != nil {
		out.RootSpan = connectorSpan(trace.Source, trace.ProjectID, traceID, root, labels)
	}
	return out
}

// connectorSpan converts one stored span. A span whose content a request hid (ContentHidden) is
// sent without its input and output messages and without the attributes the SDK sent: a visible
// part stored before the hidden one can still have left content in them, and which of them hold
// content is not stored. Its usage, metadata and the trace labels are sent.
func connectorSpan(source, projectID, traceID string, span *logstore.TraceSpan, labels map[string]any) *schemas.Span {
	attributes := make(map[string]any, len(span.AttributesParsed)+len(labels)+16)
	if !span.ContentHidden {
		for key, value := range span.AttributesParsed {
			attributes[key] = value
		}
	}
	maps.Copy(attributes, labels)
	set := func(key string, value any) {
		switch v := value.(type) {
		case string:
			if v == "" {
				return
			}
		case int:
			if v == 0 {
				return
			}
		}
		attributes[key] = value
	}
	// The operation, model and provider the span stores are derived from what the SDK sent (the
	// response model wins over the request model, a kind implies an operation), so they fill in only
	// where the SDK sent no such attribute: what it sent is exported as it was.
	setDerived := func(key string, value any) {
		if _, sent := attributes[key]; !sent {
			set(key, value)
		}
	}
	set(AttrSpanOriginalID, span.SpanID)
	set(AttrSpanKind, span.Kind)
	setDerived(schemas.AttrOperationName, genAIOperation(span.Kind))
	setDerived(schemas.AttrRequestModel, span.Model)
	setDerived(schemas.AttrProviderName, span.Provider)
	set(schemas.AttrInputTokens, span.PromptTokens)
	set(schemas.AttrOutputTokens, span.CompletionTokens)
	set(schemas.AttrUsageCacheReadInputTokens, span.CachedReadTokens)
	set(schemas.AttrUsageCacheCreationInputTokens, span.CachedWriteTokens)
	set(schemas.AttrConversationID, span.SessionID)
	set("user.id", span.UserID)
	if !span.ContentHidden {
		set(schemas.AttrInputMessages, span.Input)
		set(schemas.AttrOutputMessages, span.Output)
	}
	if span.Cost != nil {
		attributes[schemas.AttrUsageCost] = *span.Cost
	}
	if span.LinkSnapshotParsed != nil {
		set(AttrSpanLinkMethod, span.LinkMethod)
	}
	for key, value := range span.MetadataParsed {
		if _, taken := attributes["metadata."+key]; !taken {
			attributes["metadata."+key] = value
		}
	}
	out := &schemas.Span{
		SpanID: connectorIDFor(source, projectID, span.SpanID, 16), ParentID: connectorIDFor(source, projectID, span.ParentSpanID, 16), TraceID: traceID,
		Name: span.Name, Kind: connectorKind(span.Kind), StartTime: span.StartTime, Status: schemas.SpanStatusOk,
		Attributes: attributes,
	}
	if span.EndTime != nil {
		out.EndTime = *span.EndTime
	}
	if span.Status == logstore.TraceSpanStatusError {
		out.Status = schemas.SpanStatusError
		// The message can repeat request content, so a span whose content is hidden keeps the status only.
		if !span.ContentHidden {
			out.StatusMsg = span.Error
		}
	}
	return out
}

// connectorKind maps a Bifrost span kind onto the core span kinds the connectors understand. Kinds
// with no core counterpart are internal spans; their Bifrost kind travels in AttrSpanKind.
func connectorKind(kind string) schemas.SpanKind {
	switch kind {
	case logstore.TraceSpanKindLLM:
		return schemas.SpanKindLLMCall
	case logstore.TraceSpanKindEmbedding:
		return schemas.SpanKindEmbedding
	case logstore.TraceSpanKindHTTP:
		return schemas.SpanKindHTTPRequest
	}
	return schemas.SpanKindInternal
}

// genAIOperation is the OTel GenAI operation name of a span kind, empty when there is none.
func genAIOperation(kind string) string {
	switch kind {
	case logstore.TraceSpanKindLLM:
		return "chat"
	case logstore.TraceSpanKindEmbedding:
		return "embeddings"
	case logstore.TraceSpanKindTool:
		return "execute_tool"
	case logstore.TraceSpanKindAgent:
		return "invoke_agent"
	}
	return ""
}

// latestEnd returns the later of end and the end of any unexpired span in the listing.
func latestEnd(end *time.Time, spans []*logstore.TraceSpan, now time.Time) *time.Time {
	latest := end
	for _, span := range spans {
		if span.EndTime == nil || (span.ExpiresAt != nil && !span.ExpiresAt.After(now)) {
			continue
		}
		if latest == nil || span.EndTime.After(*latest) {
			latest = span.EndTime
		}
	}
	return latest
}

// connectorIDFor returns the connector id of a trace or span id stored from source. Ids of traces
// sent over plain OTLP (the otel and arize sources) go through connectorID, which keeps an id that
// already is a hex id of the size: OTLP ids are random, so they do not repeat across projects.
// Langfuse and Braintrust let the caller choose its ids, also over their OTLP endpoints, so two
// projects can store the same ones: theirs always become the project-scoped hash (scopedConnectorID),
// even when they look like OTLP ids.
func connectorIDFor(source, projectID, id string, size int) string {
	if source == logstore.TraceSourceOTel || source == logstore.TraceSourceArize {
		return connectorID(projectID, id, size)
	}
	return scopedConnectorID(projectID, id, size)
}

// connectorID returns id as a lowercase hex id of size characters (32 for a trace, 16 for a span).
// An id that already is one is kept. Anything else (a UUID, a name) becomes scopedConnectorID.
func connectorID(projectID, id string, size int) string {
	if id == "" {
		return ""
	}
	if len(id) == size && isLowerHex(id) {
		return id
	}
	return scopedConnectorID(projectID, id, size)
}

// scopedConnectorID is the hex SHA-256 of the project and the id, cut to size: the same id of one
// project always maps to the same connector id, the same id in two projects maps to two, and
// connectors that read ids as hex get a valid one. An empty id stays empty.
func scopedConnectorID(projectID, id string, size int) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(projectID + "\x00" + id))
	return hex.EncodeToString(sum[:])[:size]
}

// isLowerHex reports whether id holds only lowercase hex digits.
func isLowerHex(id string) bool {
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
