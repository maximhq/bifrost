// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains the test runs API: runs, their entries, and comparison.
package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals/runs"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// EvalsRunsHandler serves the test runs API.
type EvalsRunsHandler struct {
	service *runs.Service
}

// NewEvalsRunsHandler creates an EvalsRunsHandler. It refuses a nil service: there is
// none when no config store is configured, and the test runs API is then not served.
func NewEvalsRunsHandler(service *runs.Service) (*EvalsRunsHandler, error) {
	if service == nil {
		return nil, MissingDependency("eval runs", "service")
	}
	return &EvalsRunsHandler{service: service}, nil
}

// RegisterRoutes registers the routes for the EvalsRunsHandler
func (h *EvalsRunsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	route := func(method, path string, handler fasthttp.RequestHandler) {
		r.Handle(method, "/api/evals/runs"+path, lib.ChainMiddlewares(handler, middlewares...))
	}
	route(fasthttp.MethodGet, "", h.listRuns)
	route(fasthttp.MethodPost, "", h.createRun)
	// These two are registered before the routes that take a run ID in the same place.
	route(fasthttp.MethodPost, "/validate", h.validateRun)
	route(fasthttp.MethodGet, "/compare", h.compareRuns)
	route(fasthttp.MethodGet, "/{id}", h.getRun)
	route(fasthttp.MethodPut, "/{id}", h.updateRun)
	route(fasthttp.MethodDelete, "/{id}", h.deleteRun)
	route(fasthttp.MethodPost, "/{id}/stop", h.stopRun)
	route(fasthttp.MethodPost, "/{id}/rerun", h.rerunRun)
	route(fasthttp.MethodPost, "/{id}/evaluators", h.addEvaluators)
	route(fasthttp.MethodGet, "/{id}/entries", h.listEntries)
	route(fasthttp.MethodGet, "/{id}/entries/{entryId}", h.getEntry)
	route(fasthttp.MethodPut, "/{id}/entries/{entryId}/results/{evaluatorId}", h.reviewResult)
	route(fasthttp.MethodGet, "/{id}/export", h.exportRun)
}

// listRuns handles GET /api/evals/runs
func (h *EvalsRunsHandler) listRuns(ctx *fasthttp.RequestCtx) {
	limit, ok := queryNonNegativeInt(ctx, "limit")
	if !ok {
		return
	}
	offset, ok := queryNonNegativeInt(ctx, "offset")
	if !ok {
		return
	}
	if limit == 0 {
		limit = evalsDefaultPageSize
	}
	limit = min(limit, evalsMaxPageSize)
	args := ctx.QueryArgs()
	list, total, err := h.service.List(ctx, configstore.EvalRunListParams{
		Search: string(args.Peek("search")), Status: string(args.Peek("status")), DatasetID: string(args.Peek("dataset_id")),
		Tag: string(args.Peek("tag")), Limit: limit, Offset: offset,
	})
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"runs": list, "total": total, "limit": limit, "offset": offset})
}

// createRun handles POST /api/evals/runs
func (h *EvalsRunsHandler) createRun(ctx *fasthttp.RequestCtx) {
	var req runs.RunInput
	if !decodeStrictBody(ctx, &req) {
		return
	}
	req.CreatedBy = evalsCaller(ctx)
	// A run on unsaved edits saves them as a dataset version first; that save is recorded
	// as it commits, so a later failure of the run still leaves it in the audit log.
	req.OnVersionSaved = func(datasetID string, version *tables.TableEvalDatasetVersion) {
		lib.RecordAuditChange(ctx, "dataset.version_saved", "dataset", datasetID, strconv.Itoa(version.Number), nil, version)
	}
	run, err := h.service.Create(ctx, req)
	if err != nil {
		recordStoredRun(ctx, "eval_run.created", err)
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.created", "eval_run", run.ID, run.Name, nil, run.TableEvalRun)
	SendJSON(ctx, map[string]any{"run": run})
}

// recordStoredRun records a run that was stored before a later step of the request
// failed, so the change is recorded whatever the request answers.
func recordStoredRun(ctx *fasthttp.RequestCtx, eventName string, err error) {
	if stored := (*runs.StoredRunError)(nil); errors.As(err, &stored) {
		lib.RecordAuditChange(ctx, eventName, "eval_run", stored.Run.ID, stored.Run.Name, nil, stored.Run)
	}
}

// validateRun handles POST /api/evals/runs/validate
func (h *EvalsRunsHandler) validateRun(ctx *fasthttp.RequestCtx) {
	var req runs.RunInput
	if !decodeStrictBody(ctx, &req) {
		return
	}
	check, err := h.service.Validate(ctx, req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, check)
}

// getRun handles GET /api/evals/runs/{id}
func (h *EvalsRunsHandler) getRun(ctx *fasthttp.RequestCtx) {
	run, err := h.service.Get(ctx, pathValue(ctx, "id"))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"run": run})
}

// updateRun handles PUT /api/evals/runs/{id}
func (h *EvalsRunsHandler) updateRun(ctx *fasthttp.RequestCtx) {
	var req runs.UpdateInput
	if !decodeStrictBody(ctx, &req) {
		return
	}
	run, err := h.service.Update(ctx, pathValue(ctx, "id"), req)
	if err != nil {
		recordStoredRun(ctx, "eval_run.updated", err)
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.updated", "eval_run", run.ID, run.Name, nil, run.TableEvalRun)
	SendJSON(ctx, map[string]any{"run": run})
}

// deleteRun handles DELETE /api/evals/runs/{id}
func (h *EvalsRunsHandler) deleteRun(ctx *fasthttp.RequestCtx) {
	id := pathValue(ctx, "id")
	if err := h.service.Delete(ctx, id); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.deleted", "eval_run", id, "", nil, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// stopRun handles POST /api/evals/runs/{id}/stop
func (h *EvalsRunsHandler) stopRun(ctx *fasthttp.RequestCtx) {
	run, stopped, err := h.service.StopRun(ctx, pathValue(ctx, "id"))
	if err != nil {
		recordStoredRun(ctx, "eval_run.stopped", err)
		sendEvalsError(ctx, err)
		return
	}
	// A stop of a run that had ended, or one that only finished an earlier stop's cleanup,
	// changed nothing and is not recorded.
	if stopped {
		lib.RecordAuditChange(ctx, "eval_run.stopped", "eval_run", run.ID, run.Name, nil, run.TableEvalRun)
	}
	SendJSON(ctx, map[string]any{"run": run})
}

// rerunRun handles POST /api/evals/runs/{id}/rerun
func (h *EvalsRunsHandler) rerunRun(ctx *fasthttp.RequestCtx) {
	var req runs.RerunInput
	if !decodeStrictBody(ctx, &req) {
		return
	}
	run, err := h.service.Rerun(ctx, pathValue(ctx, "id"), req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.rerun", "eval_run", run.ID, run.Name, nil, run.TableEvalRun)
	SendJSON(ctx, map[string]any{"run": run})
}

// addEvaluators handles POST /api/evals/runs/{id}/evaluators
func (h *EvalsRunsHandler) addEvaluators(ctx *fasthttp.RequestCtx) {
	var req struct {
		Evaluators []runs.EvaluatorRef `json:"evaluators"`
	}
	if !decodeStrictBody(ctx, &req) {
		return
	}
	run, err := h.service.AddEvaluators(ctx, pathValue(ctx, "id"), req.Evaluators)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.updated", "eval_run", run.ID, run.Name, nil, run.TableEvalRun)
	SendJSON(ctx, map[string]any{"run": run})
}

// listEntries handles GET /api/evals/runs/{id}/entries
func (h *EvalsRunsHandler) listEntries(ctx *fasthttp.RequestCtx) {
	limit, ok := queryNonNegativeInt(ctx, "limit")
	if !ok {
		return
	}
	offset, ok := queryNonNegativeInt(ctx, "offset")
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	query := runs.EntryQuery{
		Search: string(args.Peek("search")), Offset: offset, Limit: limit,
		Baseline: string(args.Peek("baseline")), Change: string(args.Peek("change")), Evaluator: string(args.Peek("evaluator")),
	}
	if status := string(args.Peek("status")); status != "" {
		query.Statuses = strings.Split(status, ",")
	}
	switch string(args.Peek("passed")) {
	case "":
	case "true":
		query.Passed = new(true)
	case "false":
		query.Passed = new(false)
	default:
		SendError(ctx, fasthttp.StatusBadRequest, "passed must be true or false")
		return
	}
	page, err := h.service.Entries(ctx, pathValue(ctx, "id"), query)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, page)
}

// getEntry handles GET /api/evals/runs/{id}/entries/{entryId}
func (h *EvalsRunsHandler) getEntry(ctx *fasthttp.RequestCtx) {
	entry, err := h.service.Entry(ctx, pathValue(ctx, "id"), pathValue(ctx, "entryId"))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"entry": entry})
}

// reviewResult handles PUT /api/evals/runs/{id}/entries/{entryId}/results/{evaluatorId}
func (h *EvalsRunsHandler) reviewResult(ctx *fasthttp.RequestCtx) {
	var req runs.ReviewInput
	if !decodeBody(ctx, &req) {
		return
	}
	result, err := h.service.Review(ctx, pathValue(ctx, "id"), pathValue(ctx, "entryId"), pathValue(ctx, "evaluatorId"), req, evalsCaller(ctx))
	if err != nil {
		// A failure after the score was stored still changed the run.
		recordStoredRun(ctx, "eval_run.updated", err)
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "eval_run.updated", "eval_run", result.RunID, "", nil, result)
	SendJSON(ctx, map[string]any{"result": result})
}

// exportRun handles GET /api/evals/runs/{id}/export. The report is streamed: the response
// is written page by page and never held whole.
func (h *EvalsRunsHandler) exportRun(ctx *fasthttp.RequestCtx) {
	id := pathValue(ctx, "id")
	// Anything that can fail with a status is checked before the stream starts.
	run, err := h.service.Get(ctx, id)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	export, err := h.service.PrepareExport(ctx, id)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	ctx.SetContentType("text/csv; charset=utf-8")
	ctx.Response.Header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", exportFileName(run.Name, 0, "csv")))

	// As exportDataset streams: a failure after lines went out closes the pipe with the
	// error, so the chunked response ends without its terminating chunk and the client sees
	// a broken transfer instead of a file that looks complete.
	streamCtx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	requestDone := ctx.Done()
	go func() {
		select {
		case <-requestDone:
			cancel()
			_ = pr.CloseWithError(context.Canceled) // unblocks a write nobody will read
		case <-streamCtx.Done():
		}
	}()
	go func() {
		defer cancel()
		w := bufio.NewWriter(pw)
		err := export.Write(streamCtx, w)
		if err == nil {
			err = w.Flush()
		}
		if err != nil {
			logger.Error("run export %s stopped: %v", id, err)
		}
		_ = pw.CloseWithError(err)
	}()
	// Closing the body stream, when the response is done or the client goes away, cancels
	// the export.
	ctx.Response.SetBodyStream(&exportBody{PipeReader: pr, cancel: cancel}, -1)
}

// compareRuns handles GET /api/evals/runs/compare
func (h *EvalsRunsHandler) compareRuns(ctx *fasthttp.RequestCtx) {
	limit, ok := queryNonNegativeInt(ctx, "limit")
	if !ok {
		return
	}
	offset, ok := queryNonNegativeInt(ctx, "offset")
	if !ok {
		return
	}
	var ids []string
	for _, id := range strings.Split(string(ctx.QueryArgs().Peek("ids")), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	comparison, err := h.service.Compare(ctx, ids, offset, limit)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, comparison)
}

// decodeStrictBody is decodeBody that refuses a key the request type does not declare. A
// run's settings and its update replace what is stored, so a misspelled key would
// otherwise be dropped and read as absent: a split_id typed wrong runs every row, and a
// tags typed wrong clears the run's tags. The target's params and http stay open maps.
func decodeStrictBody(ctx *fasthttp.RequestCtx, v any) bool {
	decoder := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return false
	}
	// One JSON value only: a second one after it would be applied as if it were not there.
	if _, err := decoder.Token(); err != io.EOF {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body: unexpected data after the JSON value")
		return false
	}
	return true
}
