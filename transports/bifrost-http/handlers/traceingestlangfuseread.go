package handlers

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// init registers the read routes of Langfuse's current API on the trace ingest handler.
func init() {
	traceIngestAdapters = append(traceIngestAdapters, func(h *TraceIngestHandler, rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		api := langfusePrefix + "/api/public"
		// The read routes of Langfuse's current API. Trace and session reads are not part of it.
		rt.GET(api+"/v2/observations", lib.ChainMiddlewares(h.langfuseListObservations, middlewares...))
		rt.GET(api+"/v3/scores", lib.ChainMiddlewares(h.langfuseListScores, middlewares...))
		rt.DELETE(api+"/traces", lib.ChainMiddlewares(h.langfuseDeleteTraces, middlewares...))
		rt.DELETE(api+"/scores/{id}", lib.ChainMiddlewares(h.langfuseDeleteScore, middlewares...))
	})
}

// langfuseObservationTypes maps Bifrost's span kinds onto Langfuse's observation types.
var langfuseObservationTypes = map[string]string{
	logstore.TraceSpanKindLLM: "GENERATION", logstore.TraceSpanKindEvent: "EVENT", logstore.TraceSpanKindTool: "TOOL",
	logstore.TraceSpanKindAgent: "AGENT", logstore.TraceSpanKindChain: "CHAIN", logstore.TraceSpanKindRetriever: "RETRIEVER",
	logstore.TraceSpanKindEval: "EVALUATOR", logstore.TraceSpanKindEmbedding: "EMBEDDING", logstore.TraceSpanKindGuardrail: "GUARDRAIL",
}

// langfuseSpanKinds are the kinds Langfuse has no observation type of its own for: they render as SPAN.
var langfuseSpanKinds = []string{logstore.TraceSpanKindTask, logstore.TraceSpanKindFunction, logstore.TraceSpanKindReranker, logstore.TraceSpanKindScore, logstore.TraceSpanKindHTTP, logstore.TraceSpanKindUnknown}

// langfuseKindsFor returns the span kinds an observation type selects, false for a type Langfuse
// does not define.
func langfuseKindsFor(observationType string) ([]string, bool) {
	if strings.EqualFold(observationType, "SPAN") {
		return langfuseSpanKinds, true
	}
	for kind, name := range langfuseObservationTypes {
		if strings.EqualFold(name, observationType) {
			return []string{kind}, true
		}
	}
	return nil, false
}

// langfuseTimestamp renders a time as Langfuse does: UTC with milliseconds.
func langfuseTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// langfuseCursor reads the page position. The cursor is the offset of the next page.
func langfuseCursor(ctx *fasthttp.RequestCtx, maxLimit int) (limit, offset int, ok bool) {
	limit = 50
	if raw := string(ctx.QueryArgs().Peek("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxLimit {
			langfuseError(ctx, fasthttp.StatusBadRequest, "limit must be between 1 and "+strconv.Itoa(maxLimit))
			return 0, 0, false
		}
		limit = parsed
	}
	if raw := string(ctx.QueryArgs().Peek("cursor")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			langfuseError(ctx, fasthttp.StatusBadRequest, "cursor is not valid")
			return 0, 0, false
		}
		offset = parsed
	}
	return limit, offset, true
}

// langfuseTimeParam reads an optional RFC 3339 query parameter, answering 400 when it does not parse.
func langfuseTimeParam(ctx *fasthttp.RequestCtx, name string) (*time.Time, bool) {
	raw := string(ctx.QueryArgs().Peek(name))
	if raw == "" {
		return nil, true
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		langfuseError(ctx, fasthttp.StatusBadRequest, name+" must be an ISO 8601 time")
		return nil, false
	}
	return &parsed, true
}

// langfuseContent returns stored span content as the raw string the observations API defines.
func langfuseContent(stored string) any {
	if stored == "" {
		return nil
	}
	return stored
}

// langfuseObservationFieldGroups names the field group each optional observation field belongs to.
// Fields not listed (core, plus the schema's required nullable fields) are always returned.
var langfuseObservationFieldGroups = map[string]string{
	"name": "basic", "level": "basic", "statusMessage": "basic", "environment": "basic", "userId": "basic", "sessionId": "basic", "isRootObservation": "basic",
	"input": "io", "output": "io",
	"metadata": "metadata",
	"model":    "model", "modelParameters": "model",
	"usageDetails": "usage", "costDetails": "usage", "totalCost": "usage",
	"latency": "metrics", "timeToFirstToken": "metrics",
	"tags":      "trace_context",
	"createdAt": "time", "updatedAt": "time", "completionStartTime": "time",
}

// langfuseFieldGroups reads the fields parameter. Core and basic are returned when it is absent.
func langfuseFieldGroups(raw string) map[string]bool {
	groups := map[string]bool{"core": true}
	if strings.TrimSpace(raw) == "" {
		groups["basic"] = true
		return groups
	}
	for _, group := range parseCommaSeparated(raw) {
		groups[strings.ToLower(group)] = true
	}
	return groups
}

// langfuseQueryValues reads every occurrence of a repeatable parameter, each comma separated.
func langfuseQueryValues(args *fasthttp.Args, name string) []string {
	var values []string
	for _, raw := range args.PeekMulti(name) {
		values = append(values, parseCommaSeparated(string(raw))...)
	}
	return values
}

// langfuseListObservations serves GET /api/public/v2/observations: the project's spans in
// Langfuse's ObservationV2 shape, newest first, with cursor paging.
func (h *TraceIngestHandler) langfuseListObservations(ctx *fasthttp.RequestCtx) {
	principal, ok := h.langfusePrincipal(ctx)
	if !ok {
		return
	}
	limit, offset, ok := langfuseCursor(ctx, 1000)
	if !ok {
		return
	}
	from, ok := langfuseTimeParam(ctx, "fromStartTime")
	if !ok {
		return
	}
	to, ok := langfuseTimeParam(ctx, "toStartTime")
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	if raw := string(args.Peek("parseIoAsJson")); raw != "" {
		parseIO, err := strconv.ParseBool(raw)
		if err != nil {
			langfuseError(ctx, fasthttp.StatusBadRequest, "parseIoAsJson must be true or false")
			return
		}
		if parseIO {
			langfuseError(ctx, fasthttp.StatusBadRequest, "parseIoAsJson is deprecated: input and output are always returned as raw strings")
			return
		}
	}
	if len(args.Peek("filter")) > 0 {
		langfuseError(ctx, fasthttp.StatusBadRequest, "filter is not supported: use the query parameters")
		return
	}
	// Observations are not stored with a version, so the filter is refused rather than ignored.
	if len(args.Peek("version")) > 0 {
		langfuseError(ctx, fasthttp.StatusBadRequest, "version is not supported")
		return
	}
	filters := logstore.TraceFilters{
		TraceID: string(args.Peek("traceId")), Name: string(args.Peek("name")),
		SessionID: string(args.Peek("sessionId")), UserID: string(args.Peek("userId")), ParentSpanID: string(args.Peek("parentObservationId")),
		Environments: langfuseQueryValues(args, "environment"), StartTime: from, EndTime: to, EndTimeExclusive: true, ExcludeTraceRows: true,
		TraceAttribution: true,
	}
	// A present but empty parentObservationId means observations without a parent.
	filters.RootOnly = args.Has("parentObservationId") && filters.ParentSpanID == ""
	if raw := string(args.Peek("isRootObservation")); raw != "" {
		isRoot, err := strconv.ParseBool(raw)
		if err != nil {
			langfuseError(ctx, fasthttp.StatusBadRequest, "isRootObservation must be true or false")
			return
		}
		filters.RootOnly = filters.RootOnly || isRoot
		filters.NonRootOnly = !isRoot
	}
	// Bifrost renders an observation as ERROR or DEFAULT, so DEBUG and WARNING match nothing.
	noMatches := false
	switch level := strings.ToUpper(string(args.Peek("level"))); level {
	case "":
	case "DEFAULT":
		filters.ExcludeErrors = true
	case "ERROR":
		filters.Status = logstore.TraceSpanStatusError
	case "DEBUG", "WARNING":
		noMatches = true
	default:
		langfuseError(ctx, fasthttp.StatusBadRequest, "level must be one of DEBUG, DEFAULT, WARNING, ERROR")
		return
	}
	if observationType := string(args.Peek("type")); observationType != "" {
		kinds, known := langfuseKindsFor(observationType)
		if !known {
			langfuseError(ctx, fasthttp.StatusBadRequest, "type is not a Langfuse observation type")
			return
		}
		filters.Kinds = kinds
	}
	groups := langfuseFieldGroups(string(args.Peek("fields")))
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.runtime.FindProject(storeCtx, principal, "")
	if err != nil {
		h.fail(ctx, err)
		return
	}
	if noMatches {
		SendJSON(ctx, map[string]any{"data": []map[string]any{}, "meta": map[string]any{}})
		return
	}
	filters.ProjectIDs = []string{project.ID}
	// The store serves at most 500 rows a page. Langfuse allows a page shorter than the limit while
	// a cursor is present, so a larger limit pages through the same rows in steps of 500.
	pageSize := min(limit, 500)
	result, err := h.runtime.Store().SearchTraceSpans(storeCtx, filters, logstore.PaginationOptions{Limit: pageSize, Offset: offset})
	if err != nil {
		h.fail(ctx, err)
		return
	}
	spans := result.Spans
	meta := map[string]any{}
	// The count is read apart from the page, so a span written between the two can leave the
	// count short of the rows that follow. A full page therefore always carries a cursor: at worst
	// the last page is empty.
	if next := offset + len(spans); len(spans) > 0 && (len(spans) == pageSize || int64(next) < result.Pagination.TotalCount) {
		meta["cursor"] = strconv.Itoa(next)
	}
	traces, err := h.attributeToTraces(storeCtx, project.ID, spans, groups)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	data := make([]map[string]any, 0, len(spans))
	for _, span := range spans {
		observation := langfuseObservation(span, groups)
		addLangfuseTraceContext(observation, traces[span.TraceID], groups)
		data = append(data, observation)
	}
	SendJSON(ctx, map[string]any{"data": data, "meta": meta})
}

// attributeToTraces gives each span with no user or session of its own the one its Langfuse trace
// row carries, since Langfuse sets both on the trace and an observation reports its trace's. The
// filters match the same way (TraceFilters.TraceAttribution). The trace rows of the page are read
// in one call, and only when a requested group shows something they hold: the user and session
// are in the basic group, the trace's tags, name and release in trace_context. It returns the
// Langfuse trace rows it read, by trace id.
func (h *TraceIngestHandler) attributeToTraces(ctx context.Context, projectID string, spans []*logstore.TraceSpan, groups map[string]bool) (map[string]*logstore.TraceSpan, error) {
	if !groups["basic"] && !groups["trace_context"] {
		return nil, nil
	}
	var keys []logstore.TraceSpanKey
	seen := map[string]bool{}
	for _, span := range spans {
		missing := groups["trace_context"] || (groups["basic"] && (span.UserID == "" || span.SessionID == ""))
		if missing && span.SpanID != span.TraceID && !seen[span.TraceID] {
			seen[span.TraceID] = true
			keys = append(keys, logstore.TraceSpanKey{TraceID: span.TraceID, SpanID: span.TraceID})
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := h.runtime.Store().FindTraceSpans(ctx, projectID, keys)
	if err != nil {
		return nil, err
	}
	traces := make(map[string]*logstore.TraceSpan, len(rows))
	for _, row := range rows {
		if row.Source == logstore.TraceSourceLangfuse {
			traces[row.TraceID] = row
		}
	}
	for _, span := range spans {
		trace := traces[span.TraceID]
		if trace == nil {
			continue
		}
		if span.UserID == "" {
			span.UserID = trace.UserID
		}
		if span.SessionID == "" {
			span.SessionID = trace.SessionID
		}
	}
	return traces, nil
}

// addLangfuseTraceContext adds the trace_context fields an observation takes from its Langfuse
// trace row when that group is requested: the trace's name and release, and its tags when the
// observation holds none of its own.
func addLangfuseTraceContext(observation map[string]any, trace *logstore.TraceSpan, groups map[string]bool) {
	if trace == nil || !groups["trace_context"] {
		return
	}
	if _, own := observation["tags"]; !own && len(trace.TagsParsed) > 0 {
		observation["tags"] = trace.TagsParsed
	}
	if trace.Name != "" {
		observation["traceName"] = trace.Name
	}
	if release, ok := trace.AttributesParsed["langfuse.release"].(string); ok && release != "" {
		observation["release"] = release
	}
}

// langfuseObservation renders a span as a Langfuse ObservationV2, with the requested field groups.
// The fields the schema requires are always present, as null when Bifrost holds no value for them.
func langfuseObservation(span *logstore.TraceSpan, groups map[string]bool) map[string]any {
	observationType := langfuseObservationTypes[span.Kind]
	if observationType == "" {
		observationType = "SPAN"
	}
	// A Langfuse trace is stored as a root span whose id is the trace id: it is not an observation's
	// parent. A Braintrust root can carry its trace's id too, and is a real parent.
	parent := span.ParentSpanID
	if parent == span.TraceID && span.Source == logstore.TraceSourceLangfuse {
		parent = ""
	}
	observation := map[string]any{
		"id": span.SpanID, "traceId": span.TraceID, "projectId": span.ProjectID, "type": observationType,
		"startTime": langfuseTimestamp(span.StartTime), "endTime": nil, "parentObservationId": nil,
		"modelId": nil, "inputPrice": nil, "outputPrice": nil, "totalPrice": nil,
		"name": span.Name, "level": "DEFAULT", "input": langfuseContent(span.Input), "output": langfuseContent(span.Output),
		"isRootObservation": parent == "",
	}
	if span.EndTime != nil {
		observation["endTime"] = langfuseTimestamp(*span.EndTime)
	}
	if parent != "" {
		observation["parentObservationId"] = parent
	}
	if span.Status == logstore.TraceSpanStatusError {
		observation["level"] = "ERROR"
		observation["statusMessage"] = span.Error
	}
	for key, value := range map[string]string{"environment": span.Environment, "userId": span.UserID, "sessionId": span.SessionID, "model": span.Model} {
		if value != "" {
			observation[key] = value
		}
	}
	if parameters, ok := span.AttributesParsed[traceingest.LangfuseModelParametersAttribute]; ok {
		observation["modelParameters"] = parameters
	}
	if len(span.MetadataParsed) > 0 {
		observation["metadata"] = span.MetadataParsed
	}
	if len(span.TagsParsed) > 0 {
		observation["tags"] = span.TagsParsed
	}
	// A linked span reports the gateway's numbers, the ones Bifrost counts.
	prompt, completion, total, cost := span.PromptTokens, span.CompletionTokens, span.TotalTokens, span.Cost
	if linked := span.LinkSnapshotParsed; linked != nil {
		prompt, completion, total, cost = linked.PromptTokens, linked.CompletionTokens, linked.TotalTokens, linked.Cost
	}
	if total > 0 {
		observation["usageDetails"] = map[string]any{"input": prompt, "output": completion, "total": total}
	}
	if cost != nil {
		observation["costDetails"] = map[string]any{"total": *cost}
		observation["totalCost"] = *cost
	}
	if !span.CreatedAt.IsZero() {
		observation["createdAt"] = langfuseTimestamp(span.CreatedAt)
	}
	if !span.UpdatedAt.IsZero() {
		observation["updatedAt"] = langfuseTimestamp(span.UpdatedAt)
	}
	if span.DurationMs != nil {
		observation["latency"] = *span.DurationMs / 1000
	}
	if span.TimeToFirstTokenMs != nil {
		observation["timeToFirstToken"] = *span.TimeToFirstTokenMs / 1000
		// A Langfuse generation stores its completion start as an offset from its start.
		if span.Source == logstore.TraceSourceLangfuse {
			observation["completionStartTime"] = langfuseTimestamp(span.StartTime.Add(time.Duration(*span.TimeToFirstTokenMs * float64(time.Millisecond))))
		}
	}
	for key := range observation {
		if group, optional := langfuseObservationFieldGroups[key]; optional && !groups[group] {
			delete(observation, key)
		}
	}
	return observation
}

// langfuseScoreSources maps Bifrost's score authors onto Langfuse's score sources, both ways.
var langfuseScoreSources = map[string]string{logstore.TraceAuthorSDK: "API", logstore.TraceAuthorEvaluator: "EVAL", logstore.TraceAuthorHuman: "ANNOTATION"}

// langfuseScoreAuthor returns the score author a Langfuse source names, case-insensitively.
func langfuseScoreAuthor(source string) (string, bool) {
	for author, name := range langfuseScoreSources {
		if strings.EqualFold(name, source) {
			return author, true
		}
	}
	return "", false
}

// langfuseListScores serves GET /api/public/v3/scores in Langfuse's ScoreV3 shape.
func (h *TraceIngestHandler) langfuseListScores(ctx *fasthttp.RequestCtx) {
	principal, ok := h.langfusePrincipal(ctx)
	if !ok {
		return
	}
	limit, offset, ok := langfuseCursor(ctx, 100)
	if !ok {
		return
	}
	from, ok := langfuseTimeParam(ctx, "fromTimestamp")
	if !ok {
		return
	}
	to, ok := langfuseTimeParam(ctx, "toTimestamp")
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	list := func(name string) []string { return parseCommaSeparated(string(args.Peek(name))) }
	// Scores are not stored with a session, a dataset run, a score config, an annotation queue or an
	// author user, so those filters are refused rather than answered with every score of the project.
	for _, subject := range []string{"sessionId", "experimentId", "configId", "queueId", "authorUserId"} {
		if len(args.Peek(subject)) > 0 {
			langfuseError(ctx, fasthttp.StatusBadRequest, subject+" is not supported")
			return
		}
	}
	filters := logstore.TraceScoreFilters{IDs: list("id"), Names: list("name"), TraceIDs: list("traceId"), SpanIDs: list("observationId"), From: from, To: to}
	// An observation id is unique only inside its trace.
	if len(filters.SpanIDs) > 0 && len(filters.TraceIDs) == 0 {
		langfuseError(ctx, fasthttp.StatusBadRequest, "observationId requires traceId")
		return
	}
	if message := langfuseScoreValueFilters(args, &filters); message != "" {
		langfuseError(ctx, fasthttp.StatusBadRequest, message)
		return
	}
	for _, source := range list("source") {
		author, known := langfuseScoreAuthor(source)
		if !known {
			langfuseError(ctx, fasthttp.StatusBadRequest, "source must be API, EVAL or ANNOTATION")
			return
		}
		filters.Sources = append(filters.Sources, author)
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.runtime.FindProject(storeCtx, principal, "")
	if err != nil {
		h.fail(ctx, err)
		return
	}
	filters.ProjectID = project.ID
	// Every score is rendered in the default environment, so a filter without it matches nothing.
	if environments := langfuseQueryValues(args, "environment"); len(environments) > 0 && !slices.Contains(environments, "default") {
		SendJSON(ctx, map[string]any{"data": []map[string]any{}, "meta": map[string]any{"limit": limit}})
		return
	}
	scores, err := h.runtime.Store().SearchTraceScores(storeCtx, filters, limit+1, offset)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	meta := map[string]any{"limit": limit}
	if len(scores) > limit {
		scores = scores[:limit]
		meta["cursor"] = strconv.Itoa(offset + limit)
	}
	data := make([]map[string]any, 0, len(scores))
	for _, score := range scores {
		entry := map[string]any{
			"id": score.ID, "projectId": score.ProjectID, "name": score.Name, "source": langfuseScoreSources[score.Source],
			"timestamp": langfuseTimestamp(score.CreatedAt), "createdAt": langfuseTimestamp(score.CreatedAt), "updatedAt": langfuseTimestamp(score.UpdatedAt),
			"environment": "default", "traceId": score.TraceID,
		}
		if entry["source"] == "" {
			entry["source"] = "API"
		}
		// A trace-level score has no span; a score on a root whose id is its trace's keeps it.
		if score.SpanID != "" {
			entry["observationId"] = score.SpanID
		}
		if score.Comment != "" {
			entry["comment"] = score.Comment
		}
		switch {
		case score.Value != nil && strings.EqualFold(score.DataType, "boolean"):
			entry["dataType"], entry["value"] = "BOOLEAN", *score.Value != 0
		case score.Value != nil:
			entry["dataType"], entry["value"] = "NUMERIC", *score.Value
		case strings.EqualFold(score.DataType, "text"):
			entry["dataType"], entry["value"] = "TEXT", score.StringValue
		case strings.EqualFold(score.DataType, logstore.TraceScoreTypeCorrection):
			entry["dataType"], entry["value"] = "CORRECTION", score.StringValue
		default:
			entry["dataType"], entry["value"] = "CATEGORICAL", score.StringValue
		}
		data = append(data, entry)
	}
	SendJSON(ctx, map[string]any{"data": data, "meta": meta})
}

// langfuseScoreTypes maps Langfuse's score data types onto Bifrost's score types.
var langfuseScoreTypes = map[string]string{
	"NUMERIC": logstore.TraceScoreTypeNumeric, "BOOLEAN": logstore.TraceScoreTypeBoolean, "CATEGORICAL": logstore.TraceScoreTypeCategorical,
	"TEXT": logstore.TraceScoreTypeText, "CORRECTION": logstore.TraceScoreTypeCorrection,
}

// langfuseScoreValueFilters reads the dataType, value, valueMin and valueMax filters of Scores v3,
// with its rules: value needs one dataType of NUMERIC, BOOLEAN or CATEGORICAL, and the bounds need
// dataType=NUMERIC alone. It returns the reason a request is refused, or "".
func langfuseScoreValueFilters(args *fasthttp.Args, filters *logstore.TraceScoreFilters) string {
	var langfuseTypes []string
	for _, raw := range parseCommaSeparated(string(args.Peek("dataType"))) {
		name := strings.ToUpper(raw)
		scoreType, known := langfuseScoreTypes[name]
		if !known {
			return "dataType must be NUMERIC, BOOLEAN, CATEGORICAL, TEXT or CORRECTION"
		}
		langfuseTypes = append(langfuseTypes, name)
		filters.DataTypes = append(filters.DataTypes, scoreType)
	}
	single := ""
	if len(langfuseTypes) == 1 {
		single = langfuseTypes[0]
	}
	finite := func(raw string) (float64, bool) {
		value, err := strconv.ParseFloat(raw, 64)
		return value, err == nil && !math.IsInf(value, 0) && !math.IsNaN(value)
	}
	for name, bound := range map[string]**float64{"valueMin": &filters.ValueMin, "valueMax": &filters.ValueMax} {
		raw := string(args.Peek(name))
		if raw == "" {
			continue
		}
		if single != "NUMERIC" {
			return name + " requires dataType=NUMERIC as a single value"
		}
		value, ok := finite(raw)
		if !ok {
			return name + " must be a finite number"
		}
		*bound = new(value)
	}
	// A categorical value is compared as stored, so its tokens keep their spaces.
	var values []string
	for _, token := range strings.Split(string(args.Peek("value")), ",") {
		if token != "" {
			values = append(values, token)
		}
	}
	if len(values) == 0 {
		return ""
	}
	switch single {
	case "NUMERIC":
		for _, raw := range values {
			value, ok := finite(strings.TrimSpace(raw))
			if !ok {
				return "value must hold finite numbers for dataType=NUMERIC"
			}
			filters.Values = append(filters.Values, value)
		}
	case "BOOLEAN":
		for _, raw := range values {
			switch strings.TrimSpace(raw) {
			case "true":
				filters.BoolValues = append(filters.BoolValues, true)
			case "false":
				filters.BoolValues = append(filters.BoolValues, false)
			default:
				return "value must be true or false for dataType=BOOLEAN"
			}
		}
	case "CATEGORICAL":
		filters.StringValues = values
	default:
		return "value requires a single dataType of NUMERIC, BOOLEAN or CATEGORICAL"
	}
	return ""
}

// langfuseDeleteTraces serves DELETE /api/public/traces with a list of trace ids.
func (h *TraceIngestHandler) langfuseDeleteTraces(ctx *fasthttp.RequestCtx) {
	principal, ok := h.langfusePrincipal(ctx)
	if !ok {
		return
	}
	var body struct {
		TraceIDs []string `json:"traceIds"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &body); err != nil || len(body.TraceIDs) == 0 || len(body.TraceIDs) > 1000 {
		langfuseError(ctx, fasthttp.StatusBadRequest, "traceIds must hold between 1 and 1000 ids")
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.runtime.FindProject(storeCtx, principal, "")
	if err != nil {
		h.fail(ctx, err)
		return
	}
	// A commit already queued for these traces can have read their parts and not yet written
	// the spans; it is waited for, so it does not write them back after the delete.
	if err := h.runtime.Barrier(storeCtx); err != nil && !errors.Is(err, traceingest.ErrClosed) {
		h.fail(ctx, err)
		return
	}
	keys := make([]logstore.TraceKey, len(body.TraceIDs))
	for i, id := range body.TraceIDs {
		keys[i] = logstore.TraceKey{ProjectID: project.ID, TraceID: id}
	}
	if err := h.runtime.DeleteTraces(storeCtx, keys); err != nil {
		h.fail(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"message": "Traces deleted successfully"})
}

// langfuseDeleteScore serves DELETE /api/public/scores/{id}. A score carried in a span's data is
// refused with 409, since the span's next fold would write it back.
func (h *TraceIngestHandler) langfuseDeleteScore(ctx *fasthttp.RequestCtx) {
	principal, ok := h.langfusePrincipal(ctx)
	if !ok {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.runtime.FindProject(storeCtx, principal, "")
	if err != nil {
		h.fail(ctx, err)
		return
	}
	// Scores a commit already queued writes are stored first, so the delete finds them and tells a
	// span's score apart instead of answering that it does not exist.
	if err := h.runtime.Barrier(storeCtx); err != nil && !errors.Is(err, traceingest.ErrClosed) {
		h.fail(ctx, err)
		return
	}
	store := h.runtime.Store()
	found, err := store.SearchTraceScores(storeCtx, logstore.TraceScoreFilters{ProjectID: project.ID, IDs: []string{id}}, 1, 0)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	if len(found) == 0 {
		langfuseError(ctx, fasthttp.StatusNotFound, "score not found")
		return
	}
	// A score carried in a span's data is written again from the span's stored parts on its next
	// fold, so deleting its row would not remove it: only standalone scores are deletable.
	if score := found[0]; score.SpanID != "" && score.ID == traceingest.SpanScoreID(project.ID, score.TraceID, score.SpanID, score.Name) {
		langfuseError(ctx, fasthttp.StatusConflict, "this score is part of its span's data and is removed with the span's trace, not on its own")
		return
	}
	if err := store.DeleteTraceScore(storeCtx, project.ID, id); err != nil {
		h.fail(ctx, err)
		return
	}
	if err := store.MarkTracesDirty(storeCtx, []logstore.TraceKey{{ProjectID: project.ID, TraceID: found[0].TraceID}}); err != nil {
		h.fail(ctx, err)
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}
