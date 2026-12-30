package handlers

import (
	"context"

	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/valyala/fasthttp"
)

// LogContentAccessChecker decides whether a caller who can read logs may also read their
// content: messages, tool arguments and results, and raw request and response JSON.
type LogContentAccessChecker interface {
	CanViewLogContent(ctx *fasthttp.RequestCtx) bool
	CanViewMCPLogContent(ctx *fasthttp.RequestCtx) bool
}

// SetLogContentAccessChecker wires the optional checker. Without one every log reader sees content.
func (h *LoggingHandler) SetLogContentAccessChecker(checker LogContentAccessChecker) {
	h.logContentAccessChecker = checker
}

// contentWithheld reports whether log content must be stripped from this caller's responses.
func (h *LoggingHandler) contentWithheld(ctx *fasthttp.RequestCtx) bool {
	return h.logContentAccessChecker != nil && !h.logContentAccessChecker.CanViewLogContent(ctx)
}

// mcpContentWithheld reports whether MCP tool arguments and results must be stripped from this caller's responses.
func (h *LoggingHandler) mcpContentWithheld(ctx *fasthttp.RequestCtx) bool {
	return h.logContentAccessChecker != nil && !h.logContentAccessChecker.CanViewMCPLogContent(ctx)
}

// withContentSearchGate rejects content_search for callers who may not read content, since
// matching rows by their text would reveal it.
func (h *LoggingHandler) withContentSearchGate(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if len(ctx.QueryArgs().Peek("content_search")) > 0 && h.contentWithheld(ctx) {
			SendError(ctx, fasthttp.StatusForbidden, "searching log content requires permission to view log content")
			return
		}
		next(ctx)
	}
}

// withMCPContentSearchGate is withContentSearchGate for MCP log routes.
func (h *LoggingHandler) withMCPContentSearchGate(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if len(ctx.QueryArgs().Peek("content_search")) > 0 && h.mcpContentWithheld(ctx) {
			SendError(ctx, fasthttp.StatusForbidden, "searching log content requires permission to view log content")
			return
		}
		next(ctx)
	}
}

// requireContentAccess rejects the whole route for callers who may not read content.
func (h *LoggingHandler) requireContentAccess(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if h.contentWithheld(ctx) {
			SendError(ctx, fasthttp.StatusForbidden, "this route requires permission to view log content")
			return
		}
		next(ctx)
	}
}

// withholdingTraceReader strips content from every log a request trace reads.
type withholdingTraceReader struct{ logstore.TraceReader }

func (r withholdingTraceReader) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	entry, err := r.TraceReader.GetLog(ctx, id)
	entry.WithholdContent()
	return entry, err
}

func (r withholdingTraceReader) Search(ctx context.Context, filters *logstore.SearchFilters, pagination *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	result, err := r.TraceReader.Search(ctx, filters, pagination)
	if result != nil {
		for i := range result.Logs {
			result.Logs[i].WithholdContent()
		}
	}
	return result, err
}
