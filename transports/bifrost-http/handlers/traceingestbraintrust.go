package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

const (
	// braintrustPrefix is what a user sets BRAINTRUST_APP_URL to, after the host. The login answer
	// names the same URL as the API URL, so every later SDK call lands here too.
	braintrustPrefix = tracingPrefix + "/braintrust"
	// braintrustOrg is the one organisation Bifrost reports. The SDK only needs it to be stable.
	braintrustOrg = "bifrost"
	// braintrustMaxPayloadBytes is the logs3 body size above which the SDK uploads the payload
	// through the overflow route instead of posting it inline.
	braintrustMaxPayloadBytes = 6 << 20
)

func init() {
	traceIngestAdapters = append(traceIngestAdapters, func(h *TraceIngestHandler, rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		chain := func(handler fasthttp.RequestHandler) fasthttp.RequestHandler {
			return lib.ChainMiddlewares(handler, middlewares...)
		}
		p := braintrustPrefix
		rt.POST(p+"/api/apikey/login", chain(h.braintrustLogin))
		// Both register generations: the /api routes of older SDKs and the /v1 REST routes.
		rt.POST(p+"/api/project/register", chain(h.braintrustRegisterProject))
		rt.GET(p+"/api/project", chain(h.braintrustListProjects))
		rt.POST(p+"/api/experiment/register", chain(h.braintrustRegisterExperiment))
		rt.POST(p+"/v1/project", chain(h.braintrustCreateProject))
		rt.GET(p+"/v1/project/{id}", chain(h.braintrustGetProject))
		rt.POST(p+"/v1/experiment", chain(h.braintrustCreateExperiment))
		rt.GET(p+"/version", chain(h.braintrustVersion))
		rt.GET(p+"/ping", chain(func(ctx *fasthttp.RequestCtx) { SendJSON(ctx, map[string]any{}) }))
		rt.POST(p+"/logs3", chain(h.braintrustLogs3))
		rt.POST(p+"/logs3/overflow", chain(h.braintrustOverflow))
		rt.POST(p+"/attachment", chain(h.braintrustAttachment))
		rt.POST(p+"/attachment/status", chain(h.braintrustAttachmentStatus))
		rt.POST(p+"/otel/v1/traces", chain(h.braintrustOTLP))
		// The URLs span.link() and the eval summary print.
		rt.GET(p+"/app/{org}/object", chain(h.braintrustObjectRedirect))
		rt.GET(p+"/app/{org}/p/{project}", chain(h.braintrustProjectRedirect))
		rt.GET(p+"/app/{org}/p/{project}/{rest:*}", chain(h.braintrustProjectRedirect))
		// What Eval() calls when it finishes. Each answers with an empty, valid summary, so an eval
		// over local data ends cleanly.
		rt.GET(p+"/v1/experiment/{id}/summarize", chain(h.braintrustSummarize))
		rt.POST(p+"/api/base_experiment/get_id", chain(h.braintrustNoBaseExperiment))
		rt.GET(p+"/experiment-comparison2", chain(h.braintrustComparison))
		rt.POST(p+"/btql", chain(h.braintrustBTQL))
	})
}

func (h *TraceIngestHandler) braintrustPrincipal(ctx *fasthttp.RequestCtx) (*traceingest.Principal, bool) {
	return h.authenticate(ctx, bearerCredential(string(ctx.Request.Header.Peek("Authorization"))))
}

// braintrustLogin answers the SDK's login. org_info.api_url is where the SDK sends everything
// after this, so it points back at this adapter.
func (h *TraceIngestHandler) braintrustLogin(ctx *fasthttp.RequestCtx) {
	if _, ok := h.braintrustPrincipal(ctx); !ok {
		return
	}
	api := h.publicBaseURL(ctx) + braintrustPrefix
	SendJSON(ctx, map[string]any{"org_info": []any{map[string]any{
		"id": braintrustOrg, "name": braintrustOrg, "api_url": api, "proxy_url": api, "realtime_url": api,
		"git_metadata": nil, "is_universal_api": true,
	}}})
}

func braintrustProjectJSON(project *tables.TableTraceProject) map[string]any {
	return map[string]any{"id": project.ID, "name": project.Name, "org_id": braintrustOrg, "created": project.CreatedAt.UTC().Format(time.RFC3339Nano)}
}

// braintrustBody decodes a JSON body. The SDK does not always send a content type.
func braintrustBody(ctx *fasthttp.RequestCtx) (map[string]any, bool) {
	body := map[string]any{}
	if len(ctx.PostBody()) == 0 {
		return body, true
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &body); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return nil, false
	}
	return body, true
}

func stringField(body map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := body[name].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// braintrustProject resolves the project a register call names, by id or by name. A name that does
// not exist is created when the key may create projects. Only the register and create routes use
// it; the GET routes look projects up with findBraintrustProject.
func (h *TraceIngestHandler) braintrustProject(ctx *fasthttp.RequestCtx, body map[string]any) (*tables.TableTraceProject, *traceingest.Principal, bool) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return nil, nil, false
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.resolveProject(ctx, storeCtx, principal, stringField(body, "project_id", "project_name", "name"))
	if err != nil {
		h.fail(ctx, err)
		return nil, nil, false
	}
	return project, principal, true
}

func (h *TraceIngestHandler) braintrustRegisterProject(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	if project, _, ok := h.braintrustProject(ctx, body); ok {
		SendJSON(ctx, map[string]any{"project": braintrustProjectJSON(project)})
	}
}

func (h *TraceIngestHandler) braintrustCreateProject(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	if project, _, ok := h.braintrustProject(ctx, body); ok {
		SendJSON(ctx, braintrustProjectJSON(project))
	}
}

// findBraintrustProject finds the project a read names, by id or by name. It creates nothing: a
// project that does not exist is traceingest.ErrProjectNotFound.
func (h *TraceIngestHandler) findBraintrustProject(principal *traceingest.Principal, ref string) (*tables.TableTraceProject, error) {
	storeCtx, cancel := ingestContext()
	defer cancel()
	return h.runtime.FindProject(storeCtx, principal, ref)
}

func (h *TraceIngestHandler) braintrustGetProject(ctx *fasthttp.RequestCtx) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	project, err := h.findBraintrustProject(principal, id)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	SendJSON(ctx, braintrustProjectJSON(project))
}

// braintrustListProjects answers GET /api/project, filtered by the id or the name in the query. A
// name that matches no project gives an empty list.
func (h *TraceIngestHandler) braintrustListProjects(ctx *fasthttp.RequestCtx) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	ref := string(args.Peek("id"))
	if ref == "" {
		ref = string(args.Peek("project_name"))
	}
	if ref == "" {
		ref = string(args.Peek("name"))
	}
	project, err := h.findBraintrustProject(principal, ref)
	switch {
	case errors.Is(err, traceingest.ErrProjectNotFound):
		SendJSON(ctx, []any{})
	case err != nil:
		h.fail(ctx, err)
	default:
		SendJSON(ctx, []any{braintrustProjectJSON(project)})
	}
}

// braintrustExperiment issues the experiment a register call names. An experiment is an id that
// carries its project: its rows are spans of that project, tagged with the experiment.
func (h *TraceIngestHandler) braintrustExperiment(ctx *fasthttp.RequestCtx) (map[string]any, *tables.TableTraceProject, bool) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return nil, nil, false
	}
	project, _, ok := h.braintrustProject(ctx, body)
	if !ok {
		return nil, nil, false
	}
	name := stringField(body, "experiment_name", "name")
	if name == "" {
		name = "experiment-" + time.Now().UTC().Format("20060102-150405")
	}
	experimentID := traceingest.BraintrustObjectID("exp", project.ID, name)
	h.registerExperiment(project.ID, experimentID, name, logstore.TraceSourceBraintrust, stringField(body, "dataset_id"), stringField(body, "description"))
	return map[string]any{
		"id": experimentID, "name": name, "project_id": project.ID,
		"created": time.Now().UTC().Format(time.RFC3339Nano), "public": false,
	}, project, true
}

func (h *TraceIngestHandler) braintrustRegisterExperiment(ctx *fasthttp.RequestCtx) {
	if experiment, project, ok := h.braintrustExperiment(ctx); ok {
		SendJSON(ctx, map[string]any{"project": braintrustProjectJSON(project), "experiment": experiment})
	}
}

func (h *TraceIngestHandler) braintrustCreateExperiment(ctx *fasthttp.RequestCtx) {
	if experiment, _, ok := h.braintrustExperiment(ctx); ok {
		SendJSON(ctx, experiment)
	}
}

// braintrustVersion tells the SDK the largest logs3 body it may post inline. The limit is left out
// when the store has nowhere to keep an overflow upload, which makes the SDK post inline always.
func (h *TraceIngestHandler) braintrustVersion(ctx *fasthttp.RequestCtx) {
	version := map[string]any{"version": "bifrost"}
	if h.runtime.Store().TraceUploadsAvailable() {
		version["logs3_payload_max_bytes"] = braintrustMaxPayloadBytes
	}
	SendJSON(ctx, version)
}

// braintrustLogs3 handles the SDK's log flush: {"rows": [...], "api_version": 2}. A payload too
// large to post inline arrives as a reference to an overflow upload instead of a row list.
func (h *TraceIngestHandler) braintrustLogs3(ctx *fasthttp.RequestCtx) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	var request struct {
		Rows any `json:"rows"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &request); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	reference, isOverflow := request.Rows.(map[string]any)
	if isOverflow {
		key := stringField(reference, "key")
		upload, data, err := h.runtime.Store().ReadTraceUploadBytes(storeCtx, key)
		if err != nil && !errors.Is(err, logstore.ErrNotFound) {
			// The store could not be read, which a retry can get past.
			h.fail(ctx, err)
			return
		}
		if err != nil || !principalAllowsProject(principal, upload.ProjectID) || upload.Status != logstore.TraceUploadStatusDone {
			SendError(ctx, fasthttp.StatusBadRequest, "overflow payload not found")
			return
		}
		request.Rows = nil
		if err := sonic.Unmarshal(data, &request); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "overflow payload is not a logs3 body")
			return
		}
	}
	rows, isList := request.Rows.([]any)
	if !isList {
		SendError(ctx, fasthttp.StatusBadRequest, "rows must be a list")
		return
	}
	// Dataset records go to their evals dataset. The rest of the flush is spans.
	if _, err := h.addBraintrustDatasetRows(storeCtx, principal, rows); err != nil {
		h.fail(ctx, err)
		return
	}
	rowIDs, projects, err := h.ingestBraintrustRows(ctx, principal, rows)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	if !isOverflow {
		// An overflow flush is a reference to an upload, not the rows: there is nothing to replay.
		h.forward(ctx, logstore.TraceSourceBraintrust, "/logs3", projects...)
	}
	SendJSON(ctx, map[string]any{"row_ids": rowIDs})
}

// ingestBraintrustRows stores the rows of one flush. A row that cannot be mapped is skipped, never
// a reason to refuse the flush: the SDK would resend every row of it.
func (h *TraceIngestHandler) ingestBraintrustRows(ctx *fasthttp.RequestCtx, principal *traceingest.Principal, rows []any) ([]string, []*tables.TableTraceProject, error) {
	storeCtx, cancel := ingestContext()
	defer cancel()
	rowIDs := make([]string, 0, len(rows))
	// Rows are grouped by the project they resolve to, not by how they name it: a row that names
	// the key's default project by id and one that names no project are in one group, so feedback
	// finds a span sent with it. Groups keep the order of their first row, and rows their order.
	byProject := make(map[string][]*traceingest.BraintrustRow)
	projectByID := make(map[string]*tables.TableTraceProject)
	resolved := make(map[string]*tables.TableTraceProject)
	var order []string
	for _, raw := range rows {
		row, isObject := raw.(map[string]any)
		if !isObject {
			continue
		}
		mapped, err := traceingest.MapBraintrustRow(row)
		if err != nil || mapped.Deleted {
			continue
		}
		rowIDs = append(rowIDs, stringField(row, "id"))
		projectRef := mapped.ProjectID
		if projectRef == "" {
			if fromExperiment, ok := traceingest.BraintrustObjectProject("exp", mapped.ExperimentID); ok {
				projectRef = fromExperiment
			}
		}
		if mapped.DatasetID != "" && mapped.ExperimentID == "" {
			continue // a dataset record, not a span: it went to its evals dataset
		}
		project, known := resolved[projectRef]
		if !known {
			var err error
			if project, err = h.resolveProject(ctx, storeCtx, principal, projectRef); err != nil {
				return nil, nil, err
			}
			resolved[projectRef] = project
		}
		if _, seen := byProject[project.ID]; !seen {
			order = append(order, project.ID)
			projectByID[project.ID] = project
		}
		byProject[project.ID] = append(byProject[project.ID], mapped)
	}
	// Every group is resolved before anything is stored, so the span rate is charged once for the
	// whole flush: charged per group, a retried flush would store the first group again and be
	// refused on the next, every time.
	type braintrustGroup struct {
		project  *tables.TableTraceProject
		parts    []*traceingest.SpanPart
		comments []*logstore.TraceComment
	}
	groups := make([]braintrustGroup, 0, len(byProject))
	spanCount := 0
	projects := make([]*tables.TableTraceProject, 0, len(byProject))
	for _, projectID := range order {
		project, mappedRows := projectByID[projectID], byProject[projectID]
		// Feedback and comments name their span by row id: find the span each one means.
		var targets []string
		for _, row := range mappedRows {
			if row.TargetRowID != "" {
				targets = append(targets, row.TargetRowID)
			}
		}
		// A row id is unique only inside one experiment (or the project logs, experiment ""), so
		// spans are looked up by experiment and row id together.
		rowKey := func(experimentID, rowID string) string { return experimentID + "\x00" + rowID }
		byRowID := make(map[string]*logstore.TraceSpan)
		// A span sent earlier in this same flush is found in the batch itself.
		for _, row := range mappedRows {
			if row.TargetRowID == "" && row.Part != nil && row.Part.RowID != "" {
				byRowID[rowKey(row.ExperimentID, row.Part.RowID)] = &logstore.TraceSpan{TraceID: row.Part.TraceID, SpanID: row.Part.SpanID}
			}
		}
		if len(targets) > 0 {
			found, err := h.runtime.Store().FindTraceSpansByRowIDs(storeCtx, project.ID, targets)
			if err != nil {
				return nil, nil, err
			}
			for _, span := range found {
				byRowID[rowKey(span.ExperimentID, span.RowID)] = span
			}
		}
		var parts []*traceingest.SpanPart
		var comments []*logstore.TraceComment
		for _, row := range mappedRows {
			if row.TargetRowID != "" {
				target := byRowID[rowKey(row.ExperimentID, row.TargetRowID)]
				if target == nil {
					continue // feedback on a row this project does not hold
				}
				if row.Comment != "" {
					comments = append(comments, &logstore.TraceComment{
						ID: braintrustCommentID(project.ID, row.ExperimentID, row.RowID), TraceID: target.TraceID, SpanID: target.SpanID, Text: row.Comment, Source: logstore.TraceAuthorSDK,
					})
					continue
				}
				row.Part.TraceID, row.Part.SpanID = target.TraceID, target.SpanID
			}
			parts = append(parts, row.Part)
		}
		groups = append(groups, braintrustGroup{project: project, parts: parts, comments: comments})
		spanCount += len(parts)
	}
	if err := h.runtime.Admit(principal, spanCount); err != nil {
		return nil, nil, err
	}
	for _, group := range groups {
		if err := h.runtime.IngestAdmitted(storeCtx, principal, group.project, logstore.TraceSourceBraintrust, group.parts); err != nil {
			return nil, nil, err
		}
		if err := h.runtime.AddComments(storeCtx, principal, group.project.ID, group.comments); err != nil {
			return nil, nil, err
		}
		projects = append(projects, group.project)
	}
	return rowIDs, projects, nil
}

// braintrustCommentID is the id a Braintrust comment row is stored under: its own row id, inside its
// project and experiment. A resent row is stored once, and two comments with the same text stay two.
func braintrustCommentID(projectID, experimentID, rowID string) string {
	if rowID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(projectID + "\x00" + experimentID + "\x00" + rowID))
	return "bt-comment-" + hex.EncodeToString(sum[:20])
}

// braintrustUploadTarget hands the SDK a URL to PUT a file to, in the shape of a presigned
// object-store URL: {signedUrl, headers}.
// attachmentKey is the SDK's attachment key, "" for an upload with a random id.
func (h *TraceIngestHandler) braintrustUploadTarget(ctx *fasthttp.RequestCtx, attachmentKey, contentType, filename string) (map[string]any, bool) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return nil, false
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.resolveProject(ctx, storeCtx, principal, "")
	if errors.Is(err, traceingest.ErrForbidden) && len(principal.ProjectIDs) > 0 {
		// A key with several projects and no default: the upload is filed under its first.
		project, err = h.resolveProject(ctx, storeCtx, principal, principal.ProjectIDs[0])
	}
	if err != nil {
		h.fail(ctx, err)
		return nil, false
	}
	id := ""
	if attachmentKey != "" {
		id = braintrustAttachmentID(project.ID, attachmentKey)
		if len(id) > braintrustMaxUploadIDBytes {
			SendError(ctx, fasthttp.StatusBadRequest, "key is too long")
			return nil, false
		}
	}
	upload, uploadURL, err := h.newUpload(ctx, project, logstore.TraceSourceBraintrust, id, contentType, filename)
	if err != nil {
		h.fail(ctx, err)
		return nil, false
	}
	return map[string]any{"method": "PUT", "signedUrl": uploadURL, "headers": map[string]any{}, "key": upload.ID}, true
}

func (h *TraceIngestHandler) braintrustOverflow(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	if target, ok := h.braintrustUploadTarget(ctx, "", stringField(body, "content_type"), "logs3-overflow"); ok {
		SendJSON(ctx, target)
	}
}

// braintrustMaxUploadIDBytes is the longest upload id the uploads table holds.
const braintrustMaxUploadIDBytes = 128

// braintrustAttachmentID is the upload id of an attachment. The SDK picks the attachment's key and
// refers to it from span data, so the id is derived from the project and the key, and the viewer
// can find the file from the span. Each part keeps letters, digits and "-" and writes every other
// byte as "_" and two hex digits, so distinct keys never share an id, and the parts are joined by
// ".", which neither part holds. Knowing the key is not enough to overwrite the file: an upload URL
// takes one write, inside a short window, and then closes.
func braintrustAttachmentID(projectID, key string) string {
	return "bt-" + braintrustIDPart(projectID) + "." + braintrustIDPart(key)
}

func braintrustIDPart(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "_%02x", c)
	}
	return out.String()
}

func (h *TraceIngestHandler) braintrustAttachment(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	key := stringField(body, "key")
	if key == "" || len(key) > 100 {
		SendError(ctx, fasthttp.StatusBadRequest, "key is required")
		return
	}
	if target, ok := h.braintrustUploadTarget(ctx, key, stringField(body, "content_type"), stringField(body, "filename")); ok {
		SendJSON(ctx, map[string]any{"signedUrl": target["signedUrl"], "headers": target["headers"]})
	}
}

// braintrustAttachmentStatus is the SDK's report of how its upload went. The bytes already told
// Bifrost, so the report is acknowledged and not stored.
func (h *TraceIngestHandler) braintrustAttachmentStatus(ctx *fasthttp.RequestCtx) {
	if _, ok := h.braintrustPrincipal(ctx); ok {
		SendJSON(ctx, map[string]any{})
	}
}

// braintrustOTLP handles Braintrust's OTLP endpoint. The project comes from x-bt-parent, which is
// "project_id:<id>", "project_name:<name>", "experiment_id:<id>" or an exported span.
func (h *TraceIngestHandler) braintrustOTLP(ctx *fasthttp.RequestCtx) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return
	}
	isJSON := strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "application/json")
	resources, err := decodeOTLP(ctx.PostBody(), isJSON)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "malformed OTLP trace export: "+err.Error())
		return
	}
	project, experiment := "", ""
	parent := strings.TrimSpace(string(ctx.Request.Header.Peek("x-bt-parent")))
	switch kind, value, found := strings.Cut(parent, ":"); {
	case found && (kind == "project_id" || kind == "project_name"):
		project = value
	case found && kind == "experiment_id":
		project, _ = traceingest.BraintrustObjectProject("exp", value)
		experiment = value
	case parent != "":
		components, err := traceingest.DecodeBraintrustParent(parent)
		if err != nil && !found {
			// Neither a typed reference nor an exported span: routing it to the default project
			// would file the spans somewhere the SDK did not ask for.
			SendError(ctx, fasthttp.StatusBadRequest, "x-bt-parent is not a valid parent: "+err.Error())
			return
		}
		if err == nil {
			project = components.ObjectID
			if components.ObjectType == "experiment" {
				project, _ = traceingest.BraintrustObjectProject("exp", components.ObjectID)
				experiment = components.ObjectID
			}
			if project == "" && experiment == "" {
				project = components.ProjectName
			}
		}
	}
	// An experiment Bifrost did not issue names no project; its spans are refused rather than
	// sent to the key's default project.
	if experiment != "" && project == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "x-bt-parent names an experiment this gateway did not issue")
		return
	}
	if _, err := h.ingestOTLP(ctx, principal, logstore.TraceSourceBraintrust, resources, project, false, experiment); err != nil {
		h.fail(ctx, err)
		return
	}
	writeOTLPSuccess(ctx, isJSON)
}

// braintrustObjectRedirect sends a span.link() URL to that trace in Bifrost. The URL names the row,
// so the row id is looked up for its trace. An unknown row lands on the project's trace list.
func (h *TraceIngestHandler) braintrustObjectRedirect(ctx *fasthttp.RequestCtx) {
	args := ctx.QueryArgs()
	objectID, rowID := string(args.Peek("object_id")), string(args.Peek("id"))
	// A row id is unique only inside one experiment, or inside the project logs (experiment "").
	projectID, experimentID := objectID, ""
	if fromExperiment, ok := traceingest.BraintrustObjectProject("exp", objectID); ok {
		projectID, experimentID = fromExperiment, objectID
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	if rowID != "" && projectID != "" {
		if spans, err := h.runtime.Store().FindTraceSpansByRowIDs(storeCtx, projectID, []string{rowID}); err == nil {
			for _, span := range spans {
				if span.ExperimentID == experimentID {
					ctx.Redirect(traceDashboardPath(projectID, span.TraceID)+"&span="+url.QueryEscape(span.SpanID), fasthttp.StatusFound)
					return
				}
			}
		}
	}
	ctx.Redirect(lib.WithBasePath("/workspace/tracing")+"?project="+url.QueryEscape(projectID), fasthttp.StatusFound)
}

// braintrustProjectRedirect sends a project or experiment URL to the project's trace list.
func (h *TraceIngestHandler) braintrustProjectRedirect(ctx *fasthttp.RequestCtx) {
	project, _ := ctx.UserValue("project").(string)
	if unescaped, err := url.PathUnescape(project); err == nil {
		project = unescaped
	}
	target := lib.WithBasePath("/workspace/tracing") + "?project=" + url.QueryEscape(project)
	if rest, _ := ctx.UserValue("rest").(string); strings.HasPrefix(rest, "experiments/") {
		target += "&experiment=" + url.QueryEscape(strings.TrimPrefix(rest, "experiments/"))
	}
	ctx.Redirect(target, fasthttp.StatusFound)
}

// braintrustSummarize answers the Python SDK's end-of-eval summary from the experiment's own traces:
// the mean of each score, and the duration, token and cost metrics. There is no comparison, since
// Bifrost keeps no base experiment.
func (h *TraceIngestHandler) braintrustSummarize(ctx *fasthttp.RequestCtx) {
	principal, ok := h.braintrustPrincipal(ctx)
	if !ok {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	projectID, _ := traceingest.BraintrustObjectProject("exp", id)
	if !principal.Allows(projectID) {
		h.fail(ctx, traceingest.ErrForbidden)
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	projectName, experimentName := projectID, id
	if project, err := h.runtime.Store().FindTraceExperiment(storeCtx, projectID, id); err == nil {
		experimentName = project.Name
	}
	if h.config != nil && h.config.ConfigStore != nil {
		if project, err := h.config.ConfigStore.GetTraceProject(storeCtx, projectID); err == nil {
			projectName = project.Name
		}
	}
	// The SDK asks for the summary right after its last flush: roll the experiment's traces up first.
	if err := h.runtime.FlushRollups(storeCtx); err != nil {
		h.fail(ctx, err)
		return
	}
	summary, err := summarizeTraceExperiment(storeCtx, h.runtime.Store(), projectID, id)
	if err != nil {
		h.fail(ctx, err)
		return
	}
	scores := make(map[string]any, len(summary.Scores))
	for name, mean := range summary.Scores {
		scores[name] = map[string]any{"name": name, "score": mean, "diff": nil, "improvements": 0, "regressions": 0}
	}
	metric := func(name string, value float64, unit string) map[string]any {
		return map[string]any{"name": name, "metric": value, "unit": unit, "diff": nil, "improvements": 0, "regressions": 0}
	}
	metrics := map[string]any{}
	if summary.TraceCount > 0 {
		metrics["duration"] = metric("duration", summary.AvgDurationMs/1000, "s")
		metrics["total_tokens"] = metric("total_tokens", float64(summary.TotalTokens)/float64(summary.TraceCount), "tok")
		metrics["estimated_cost"] = metric("estimated_cost", summary.TotalCost/float64(summary.TraceCount), "$")
	}
	base := h.publicBaseURL(ctx) + braintrustPrefix + "/app/" + braintrustOrg + "/p/" + url.PathEscape(projectName)
	SendJSON(ctx, map[string]any{
		"project_name": projectName, "experiment_name": experimentName, "project_url": base, "experiment_url": base + "/experiments/" + url.PathEscape(id),
		"comparison_experiment_name": nil, "scores": scores, "metrics": metrics,
	})
}

// braintrustNoBaseExperiment tells the JS SDK there is no experiment to compare against, which is
// the answer Braintrust itself gives for a first run.
func (h *TraceIngestHandler) braintrustNoBaseExperiment(ctx *fasthttp.RequestCtx) {
	if _, ok := h.braintrustPrincipal(ctx); ok {
		SendError(ctx, fasthttp.StatusBadRequest, "no base experiment")
	}
}

func (h *TraceIngestHandler) braintrustComparison(ctx *fasthttp.RequestCtx) {
	if _, ok := h.braintrustPrincipal(ctx); ok {
		SendJSON(ctx, map[string]any{"scores": map[string]any{}, "metrics": map[string]any{}})
	}
}

// braintrustBTQL refuses Braintrust's query language, which Bifrost does not implement. The error
// says so plainly, since the SDK surfaces it to the user.
func (h *TraceIngestHandler) braintrustBTQL(ctx *fasthttp.RequestCtx) {
	if _, ok := h.braintrustPrincipal(ctx); ok {
		SendError(ctx, fasthttp.StatusNotImplemented, fmt.Sprintf("BTQL is not supported by Bifrost. Read traces from the Bifrost dashboard or from %s/api/traces.", h.publicBaseURL(ctx)))
	}
}
