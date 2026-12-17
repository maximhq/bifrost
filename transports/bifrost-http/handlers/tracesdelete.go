package handlers

import (
	"errors"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

func init() {
	tracesHandlerExtensions = append(tracesHandlerExtensions, func(h *TracesHandler, r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		r.DELETE("/api/traces/trace/{project_id}/{trace_id}", lib.ChainMiddlewares(h.deleteTrace, middlewares...))
	})
}

// deleteTrace removes one trace: its parts, spans, links, scores, comments and rollup, once the
// ingest commits queued before it are written.
func (h *TracesHandler) deleteTrace(ctx *fasthttp.RequestCtx) {
	projectID, _ := ctx.UserValue("project_id").(string)
	traceID, _ := ctx.UserValue("trace_id").(string)
	storeCtx, cancel := h.storeContext()
	defer cancel()
	// A commit already queued for the trace can have read its parts and not yet written the spans.
	// It is waited for first, so its spans are found and deleted rather than written back after.
	if err := h.waitForPendingCommits(storeCtx); err != nil {
		h.fail(ctx, "delete trace", err)
		return
	}
	spans, err := h.store.ListTraceSpans(storeCtx, projectID, traceID)
	if err != nil {
		h.fail(ctx, "delete trace", err)
		return
	}
	// The rollup row is deleted last, so a delete that stopped part way still has it: a retry then
	// finds the trace and removes what is left.
	if len(spans) == 0 {
		if _, err := h.store.FindTrace(storeCtx, projectID, traceID); errors.Is(err, logstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "trace not found")
			return
		} else if err != nil {
			h.fail(ctx, "delete trace", err)
			return
		}
	}
	if err := h.store.DeleteTraces(storeCtx, []logstore.TraceKey{{ProjectID: projectID, TraceID: traceID}}); err != nil {
		h.fail(ctx, "delete trace", err)
		return
	}
	SendJSON(ctx, map[string]any{"deleted": true})
}
