package handlers

import (
	"math"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

func init() {
	tracesHandlerExtensions = append(tracesHandlerExtensions, func(h *TracesHandler, r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		r.POST("/api/traces/trace/{project_id}/{trace_id}/scores", lib.ChainMiddlewares(h.addScore, middlewares...))
		r.DELETE("/api/traces/trace/{project_id}/{trace_id}/scores/{id}", lib.ChainMiddlewares(h.deleteScore, middlewares...))
		r.POST("/api/traces/trace/{project_id}/{trace_id}/comments", lib.ChainMiddlewares(h.addComment, middlewares...))
		r.DELETE("/api/traces/trace/{project_id}/{trace_id}/comments/{id}", lib.ChainMiddlewares(h.deleteComment, middlewares...))
	})
}

// reviewAuthor is who is signed in to the dashboard, as the request's grant records it: the user's
// email, else their id. It is empty when dashboard auth is off. It is never taken from the request
// body: a reviewer cannot sign a score with someone else's name.
func reviewAuthor(ctx *fasthttp.RequestCtx) string {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, nil)
	defer cancel()
	g := bifrostCtx.Grant()
	if g == nil || g.Identity() == nil || g.Identity().User() == nil {
		return ""
	}
	user := g.Identity().User()
	if user.Email != "" {
		return user.Email
	}
	return user.ID
}

// reviewTarget reads the trace a review route names and checks it exists, along with the span when
// the review is on one.
func (h *TracesHandler) reviewTarget(ctx *fasthttp.RequestCtx, spanID string) (projectID, traceID string, ok bool) {
	projectID, _ = ctx.UserValue("project_id").(string)
	traceID, _ = ctx.UserValue("trace_id").(string)
	storeCtx, cancel := h.storeContext()
	defer cancel()
	spans, err := h.store.ListTraceSpans(storeCtx, projectID, traceID)
	if err != nil {
		h.fail(ctx, "load trace", err)
		return "", "", false
	}
	if len(spans) == 0 {
		SendError(ctx, fasthttp.StatusNotFound, "trace not found")
		return "", "", false
	}
	if spanID != "" {
		found := false
		for _, span := range spans {
			found = found || span.SpanID == spanID
		}
		if !found {
			SendError(ctx, fasthttp.StatusBadRequest, "span_id is not a span of this trace")
			return "", "", false
		}
	}
	return projectID, traceID, true
}

// rollup rebuilds the trace's rollup now, so the list shows a reviewer's score at once. A rebuild
// that fails queues the trace instead, and the rollup worker rebuilds it. The queueing gets a
// deadline of its own, since a rebuild that timed out used up the first one.
func (h *TracesHandler) rollup(projectID, traceID string) {
	storeCtx, cancel := h.storeContext()
	_, err := h.store.RecomputeTraceRollup(storeCtx, projectID, traceID)
	cancel()
	if err == nil {
		return
	}
	markCtx, cancelMark := h.storeContext()
	defer cancelMark()
	if markErr := h.store.MarkTracesDirty(markCtx, []logstore.TraceKey{{ProjectID: projectID, TraceID: traceID}}); markErr != nil {
		if h.logger != nil {
			h.logger.Error("failed to rebuild trace rollup after a review (%v) and to queue it: %v", err, markErr)
		}
		return
	}
	if h.logger != nil {
		h.logger.Warn("failed to rebuild trace rollup after a review, queued for the rollup worker: %v", err)
	}
}

// ownsReview reports whether the signed-in user wrote a review row. With dashboard auth off every
// row and every caller have no author, so each reviewer's rows stay editable.
func ownsReview(ctx *fasthttp.RequestCtx, author string) bool {
	return author == reviewAuthor(ctx)
}

const notYourReview = "only the reviewer who wrote it can change it"

// addScore records a reviewer's score on a trace or on one of its spans. Sending an id replaces
// that score, which is how a reviewer edits one.
func (h *TracesHandler) addScore(ctx *fasthttp.RequestCtx) {
	var payload struct {
		ID          string   `json:"id"`
		SpanID      string   `json:"span_id"`
		Name        string   `json:"name"`
		Value       *float64 `json:"value"`
		StringValue string   `json:"string_value"`
		Comment     string   `json:"comment"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	payload.Name = strings.TrimSpace(payload.Name)
	switch {
	case payload.Name == "" || len(payload.Name) > 255:
		SendError(ctx, fasthttp.StatusBadRequest, "name is required and must be at most 255 characters")
		return
	case payload.Value == nil && strings.TrimSpace(payload.StringValue) == "":
		SendError(ctx, fasthttp.StatusBadRequest, "a score needs a value or a string_value")
		return
	case payload.Value != nil && (math.IsNaN(*payload.Value) || math.IsInf(*payload.Value, 0)):
		SendError(ctx, fasthttp.StatusBadRequest, "value must be a finite number")
		return
	}
	projectID, traceID, ok := h.reviewTarget(ctx, payload.SpanID)
	if !ok {
		return
	}
	storeCtx, cancel := h.storeContext()
	defer cancel()
	score := &logstore.TraceScore{
		ID: payload.ID, ProjectID: projectID, TraceID: traceID, SpanID: payload.SpanID, Name: payload.Name, Value: payload.Value,
		StringValue: strings.TrimSpace(payload.StringValue), Comment: payload.Comment, Source: logstore.TraceAuthorHuman, Author: reviewAuthor(ctx), DataType: "numeric",
	}
	if score.Value == nil {
		score.DataType = "categorical"
	}
	if score.ID == "" {
		score.ID = uuid.NewString()
	} else {
		// An edit may only replace a reviewer's score of this same trace.
		existing, err := h.store.ListTraceScores(storeCtx, projectID, traceID)
		if err != nil {
			h.fail(ctx, "save score", err)
			return
		}
		var stored *logstore.TraceScore
		for _, candidate := range existing {
			if candidate.ID == score.ID && candidate.Source == logstore.TraceAuthorHuman {
				stored = candidate
			}
		}
		if stored == nil {
			SendError(ctx, fasthttp.StatusNotFound, "score not found")
			return
		}
		if !ownsReview(ctx, stored.Author) {
			SendError(ctx, fasthttp.StatusForbidden, notYourReview)
			return
		}
	}
	if err := h.store.UpsertTraceScores(storeCtx, []*logstore.TraceScore{score}); err != nil {
		h.fail(ctx, "save score", err)
		return
	}
	h.rollup(projectID, traceID)
	SendJSON(ctx, map[string]any{"score": score})
}

func (h *TracesHandler) deleteScore(ctx *fasthttp.RequestCtx) {
	projectID, traceID, ok := h.reviewTarget(ctx, "")
	if !ok {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	storeCtx, cancel := h.storeContext()
	defer cancel()
	existing, err := h.store.ListTraceScores(storeCtx, projectID, traceID)
	if err != nil {
		h.fail(ctx, "delete score", err)
		return
	}
	for _, score := range existing {
		// Only a reviewer's own row is deletable here; SDK and evaluator rows are the client's record.
		if score.ID != id || score.Source != logstore.TraceAuthorHuman {
			continue
		}
		if !ownsReview(ctx, score.Author) {
			SendError(ctx, fasthttp.StatusForbidden, notYourReview)
			return
		}
		if err := h.store.DeleteTraceScore(storeCtx, projectID, id); err != nil {
			h.fail(ctx, "delete score", err)
			return
		}
		h.rollup(projectID, traceID)
		SendJSON(ctx, map[string]any{"deleted": true})
		return
	}
	SendError(ctx, fasthttp.StatusNotFound, "score not found")
}

// addComment records a reviewer's note on a trace or on one of its spans.
func (h *TracesHandler) addComment(ctx *fasthttp.RequestCtx) {
	var payload struct {
		SpanID string `json:"span_id"`
		Text   string `json:"text"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	payload.Text = strings.TrimSpace(payload.Text)
	if payload.Text == "" || len(payload.Text) > 10000 {
		SendError(ctx, fasthttp.StatusBadRequest, "text is required and must be at most 10000 characters")
		return
	}
	projectID, traceID, ok := h.reviewTarget(ctx, payload.SpanID)
	if !ok {
		return
	}
	comment := &logstore.TraceComment{ID: uuid.NewString(), ProjectID: projectID, TraceID: traceID, SpanID: payload.SpanID, Text: payload.Text, Source: logstore.TraceAuthorHuman, Author: reviewAuthor(ctx)}
	storeCtx, cancel := h.storeContext()
	defer cancel()
	if err := h.store.CreateTraceComment(storeCtx, comment); err != nil {
		h.fail(ctx, "save comment", err)
		return
	}
	SendJSON(ctx, map[string]any{"comment": comment})
}

func (h *TracesHandler) deleteComment(ctx *fasthttp.RequestCtx) {
	projectID, traceID, ok := h.reviewTarget(ctx, "")
	if !ok {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	storeCtx, cancel := h.storeContext()
	defer cancel()
	existing, err := h.store.ListTraceComments(storeCtx, projectID, traceID)
	if err != nil {
		h.fail(ctx, "delete comment", err)
		return
	}
	for _, comment := range existing {
		// Only a reviewer's own row is deletable here; SDK and evaluator rows are the client's record.
		if comment.ID != id || comment.Source != logstore.TraceAuthorHuman {
			continue
		}
		if !ownsReview(ctx, comment.Author) {
			SendError(ctx, fasthttp.StatusForbidden, notYourReview)
			return
		}
		if err := h.store.DeleteTraceComment(storeCtx, projectID, id); err != nil {
			h.fail(ctx, "delete comment", err)
			return
		}
		SendJSON(ctx, map[string]any{"deleted": true})
		return
	}
	SendError(ctx, fasthttp.StatusNotFound, "comment not found")
}
