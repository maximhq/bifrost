package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"slices"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// evalsDatasetDraft is the path value that names the unsaved draft in a diff.
const evalsDatasetDraft = "draft"

// EvalsDatasetsHandler serves the dataset API: datasets, their columns, rows, versions
// and splits, CSV import and export, and rows built from logs and sessions.
type EvalsDatasetsHandler struct {
	service *datasets.Service
}

// NewEvalsDatasetsHandler creates an EvalsDatasetsHandler. The service is required; the
// server builds one only when a config store is configured.
func NewEvalsDatasetsHandler(service *datasets.Service) (*EvalsDatasetsHandler, error) {
	if service == nil {
		return nil, MissingDependency("evals datasets", "service")
	}
	return &EvalsDatasetsHandler{service: service}, nil
}

// readBackDatasetWrite takes the result of a dataset write that answers with what it wrote.
// A failed write is answered as sendEvalsError does, and ok is false. A write that committed
// but whose service read-back failed is recorded with recordSaved first, since the change is
// saved, and read again with read through lib.ReadDBRowWithRetries; once that read succeeds,
// after gives the recorded change its after state. A read that keeps failing answers as
// sendReadBackFailure does, and ok is false. recorded reports whether the change was
// recorded here, so the caller records it only when it was not.
func readBackDatasetWrite[T any](ctx *fasthttp.RequestCtx, value T, err error, saved string, recordSaved func() *lib.AuditRecord, read func(context.Context) (T, error), after func(T) any) (result T, recorded, ok bool) {
	var readBack *datasets.ReadBackError
	if !errors.As(err, &readBack) {
		if err != nil {
			sendEvalsError(ctx, err)
			return value, false, false
		}
		return value, false, true
	}
	record := recordSaved()
	value, err = lib.ReadDBRowWithRetries(ctx, read)
	if err != nil {
		logger.Error("evals dataset change saved, but reading it back failed: %v", err)
		sendReadBackFailure(ctx, err, saved, func(err error) { sendEvalsError(ctx, err) })
		return value, true, false
	}
	record.SetAfter(after(value))
	return value, true, true
}

// RegisterRoutes registers the routes for the EvalsDatasetsHandler
func (h *EvalsDatasetsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	route := func(method, path string, handler fasthttp.RequestHandler) {
		r.Handle(method, "/api/evals/datasets"+path, lib.ChainMiddlewares(handler, middlewares...))
	}
	// Folders. These are registered before the dataset routes they share a prefix with.
	route(fasthttp.MethodGet, "/folders", h.listFolders)
	route(fasthttp.MethodPost, "/folders", h.createFolder)
	route(fasthttp.MethodPut, "/folders/{folderId}", h.updateFolder)
	route(fasthttp.MethodPut, "/folders/{folderId}/parent", h.moveFolder)
	route(fasthttp.MethodDelete, "/folders/{folderId}", h.deleteFolder)

	// Datasets
	route(fasthttp.MethodGet, "", h.listDatasets)
	route(fasthttp.MethodPost, "", h.createDataset)
	route(fasthttp.MethodGet, "/{id}", h.getDataset)
	route(fasthttp.MethodPut, "/{id}", h.updateDataset)
	route(fasthttp.MethodDelete, "/{id}", h.deleteDataset)
	route(fasthttp.MethodPost, "/{id}/duplicate", h.duplicateDataset)
	route(fasthttp.MethodPut, "/{id}/folder", h.moveDataset)

	// Columns
	route(fasthttp.MethodPost, "/{id}/columns", h.addColumn)
	route(fasthttp.MethodPut, "/{id}/columns/order", h.reorderColumns)
	route(fasthttp.MethodPut, "/{id}/columns/{columnId}", h.updateColumn)
	route(fasthttp.MethodDelete, "/{id}/columns/{columnId}", h.deleteColumn)

	// Files
	route(fasthttp.MethodPost, "/{id}/files", h.uploadFile)
	route(fasthttp.MethodGet, "/{id}/files/{fileId}", h.getFile)

	// Rows
	route(fasthttp.MethodGet, "/{id}/rows", h.listRows)
	route(fasthttp.MethodPost, "/{id}/rows", h.addRows)
	route(fasthttp.MethodPost, "/{id}/rows/batch", h.editCells)
	route(fasthttp.MethodPost, "/{id}/rows/delete", h.deleteRows)
	route(fasthttp.MethodPost, "/{id}/rows/from-logs", h.addFromLogs)
	route(fasthttp.MethodPost, "/{id}/rows/from-spans", h.addFromSpans)
	route(fasthttp.MethodPost, "/{id}/rows/from-sessions", h.addFromSessions)
	route(fasthttp.MethodPatch, "/{id}/rows/{rowId}", h.updateRow)
	route(fasthttp.MethodGet, "/{id}/rows/{rowId}/variables", h.rowVariables)

	// Import and export
	route(fasthttp.MethodPost, "/{id}/import", h.importCSV)
	route(fasthttp.MethodPost, "/{id}/import/preview", h.previewImport)
	route(fasthttp.MethodGet, "/{id}/export", h.exportDataset)

	// Versions
	route(fasthttp.MethodGet, "/{id}/versions", h.listVersions)
	route(fasthttp.MethodPost, "/{id}/versions", h.saveVersion)
	route(fasthttp.MethodGet, "/{id}/versions/{number}", h.getVersion)
	route(fasthttp.MethodPut, "/{id}/versions/{number}", h.updateVersion)
	route(fasthttp.MethodDelete, "/{id}/versions/{number}", h.deleteVersion)
	route(fasthttp.MethodGet, "/{id}/versions/{number}/diff", h.diffVersion)
	route(fasthttp.MethodPost, "/{id}/versions/{number}/restore", h.restoreVersion)

	// Splits
	route(fasthttp.MethodPost, "/{id}/splits", h.createSplit)
	route(fasthttp.MethodPut, "/{id}/splits/{splitId}", h.updateSplit)
	route(fasthttp.MethodDelete, "/{id}/splits/{splitId}", h.deleteSplit)
	route(fasthttp.MethodPost, "/{id}/splits/{splitId}/rows", h.setSplitRows)
}

// decodeBody reads a JSON request body into v and answers 400 when it cannot. A body that
// is the JSON value null is refused too: it would leave v unchanged and read as a request
// that set nothing, which a move takes for a move to the top level.
func decodeBody(ctx *fasthttp.RequestCtx, v any) bool {
	body := ctx.PostBody()
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// queryNonNegativeInt reads an optional non-negative integer query parameter.
func queryNonNegativeInt(ctx *fasthttp.RequestCtx, name string) (int, bool) {
	raw := string(ctx.QueryArgs().Peek(name))
	if raw == "" {
		return 0, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		SendError(ctx, fasthttp.StatusBadRequest, name+" must be a number that is not negative")
		return 0, false
	}
	return value, true
}

// versionNumber reads the {number} path parameter as a saved version number.
func versionNumber(ctx *fasthttp.RequestCtx) (int, bool) {
	number, err := strconv.Atoi(pathValue(ctx, "number"))
	if err != nil || number < 1 {
		SendError(ctx, fasthttp.StatusBadRequest, "the version must be a positive number")
		return 0, false
	}
	return number, true
}

// listDatasets handles GET /api/evals/datasets
func (h *EvalsDatasetsHandler) listDatasets(ctx *fasthttp.RequestCtx) {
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
	list, total, err := h.service.List(ctx, configstore.EvalDatasetListParams{
		Search: string(args.Peek("search")), Tag: string(args.Peek("tag")), Limit: limit, Offset: offset,
	})
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"datasets": list, "total": total, "limit": limit, "offset": offset})
}

// createDataset handles POST /api/evals/datasets
func (h *EvalsDatasetsHandler) createDataset(ctx *fasthttp.RequestCtx) {
	var req datasets.DatasetInput
	if !decodeBody(ctx, &req) {
		return
	}
	req.CreatedBy = evalsCaller(ctx)
	dataset, err := h.service.Create(ctx, req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.created", "dataset", dataset.ID, dataset.Name, nil, dataset)
	SendJSON(ctx, map[string]any{"dataset": dataset})
}

// getDataset handles GET /api/evals/datasets/{id}
func (h *EvalsDatasetsHandler) getDataset(ctx *fasthttp.RequestCtx) {
	dataset, err := h.service.Get(ctx, pathValue(ctx, "id"))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"dataset": dataset})
}

// updateDataset handles PUT /api/evals/datasets/{id}
func (h *EvalsDatasetsHandler) updateDataset(ctx *fasthttp.RequestCtx) {
	var req datasets.DatasetInput
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	before, err := h.service.Get(ctx, id)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	dataset, err := h.service.Update(ctx, id, req)
	recordSaved := func() *lib.AuditRecord {
		return lib.RecordAuditChange(ctx, "dataset.updated", "dataset", id, strings.TrimSpace(req.Name), before.TableEvalDataset, req)
	}
	read := func(c context.Context) (*datasets.DatasetView, error) { return h.service.Get(c, id) }
	after := func(view *datasets.DatasetView) any { return view.TableEvalDataset }
	dataset, recorded, ok := readBackDatasetWrite(ctx, dataset, err, "Dataset updated", recordSaved, read, after)
	if !ok {
		return
	}
	if !recorded {
		lib.RecordAuditChange(ctx, "dataset.updated", "dataset", dataset.ID, dataset.Name, before.TableEvalDataset, dataset.TableEvalDataset)
	}
	SendJSON(ctx, map[string]any{"dataset": dataset})
}

// moveDataset handles PUT /api/evals/datasets/{id}/folder
func (h *EvalsDatasetsHandler) moveDataset(ctx *fasthttp.RequestCtx) {
	var req struct {
		FolderID *string `json:"folder_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	dataset, err := h.service.Move(ctx, id, req.FolderID)
	recordSaved := func() *lib.AuditRecord {
		return lib.RecordAuditChange(ctx, "dataset.moved", "dataset", id, "", nil, req)
	}
	read := func(c context.Context) (*datasets.DatasetView, error) { return h.service.Get(c, id) }
	after := func(*datasets.DatasetView) any { return req }
	dataset, recorded, ok := readBackDatasetWrite(ctx, dataset, err, "Dataset moved", recordSaved, read, after)
	if !ok {
		return
	}
	if !recorded {
		lib.RecordAuditChange(ctx, "dataset.moved", "dataset", id, dataset.Name, nil, req)
	}
	SendJSON(ctx, map[string]any{"dataset": dataset})
}

// listFolders handles GET /api/evals/datasets/folders
func (h *EvalsDatasetsHandler) listFolders(ctx *fasthttp.RequestCtx) {
	folders, err := h.service.Folders(ctx)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"folders": folders})
}

// createFolder handles POST /api/evals/datasets/folders
func (h *EvalsDatasetsHandler) createFolder(ctx *fasthttp.RequestCtx) {
	var req datasets.FolderInput
	if !decodeBody(ctx, &req) {
		return
	}
	folder, err := h.service.CreateFolder(ctx, req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset_folder.created", "dataset_folder", folder.ID, folder.Name, nil, folder)
	SendJSON(ctx, map[string]any{"folder": folder})
}

// updateFolder handles PUT /api/evals/datasets/folders/{folderId}
func (h *EvalsDatasetsHandler) updateFolder(ctx *fasthttp.RequestCtx) {
	var req datasets.FolderInput
	if !decodeBody(ctx, &req) {
		return
	}
	folder, err := h.service.UpdateFolder(ctx, pathValue(ctx, "folderId"), req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset_folder.updated", "dataset_folder", folder.ID, folder.Name, nil, folder)
	SendJSON(ctx, map[string]any{"folder": folder})
}

// moveFolder handles PUT /api/evals/datasets/folders/{folderId}/parent
func (h *EvalsDatasetsHandler) moveFolder(ctx *fasthttp.RequestCtx) {
	var req struct {
		ParentID *string `json:"parent_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "folderId")
	folder, err := h.service.MoveFolder(ctx, id, req.ParentID)
	recordSaved := func() *lib.AuditRecord {
		return lib.RecordAuditChange(ctx, "dataset_folder.moved", "dataset_folder", id, "", nil, req)
	}
	read := func(c context.Context) (*tables.TableEvalDatasetFolder, error) { return h.service.Folder(c, id) }
	after := func(folder *tables.TableEvalDatasetFolder) any { return folder }
	folder, recorded, ok := readBackDatasetWrite(ctx, folder, err, "Dataset folder moved", recordSaved, read, after)
	if !ok {
		return
	}
	if !recorded {
		lib.RecordAuditChange(ctx, "dataset_folder.moved", "dataset_folder", id, folder.Name, nil, folder)
	}
	SendJSON(ctx, map[string]any{"folder": folder})
}

// deleteFolder handles DELETE /api/evals/datasets/folders/{folderId}
func (h *EvalsDatasetsHandler) deleteFolder(ctx *fasthttp.RequestCtx) {
	id := pathValue(ctx, "folderId")
	if err := h.service.DeleteFolder(ctx, id); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset_folder.deleted", "dataset_folder", id, "", nil, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// deleteDataset handles DELETE /api/evals/datasets/{id}
func (h *EvalsDatasetsHandler) deleteDataset(ctx *fasthttp.RequestCtx) {
	id := pathValue(ctx, "id")
	before, err := h.service.Get(ctx, id)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	if err := h.service.Delete(ctx, id); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.deleted", "dataset", id, before.Name, before.TableEvalDataset, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// duplicateDataset handles POST /api/evals/datasets/{id}/duplicate
func (h *EvalsDatasetsHandler) duplicateDataset(ctx *fasthttp.RequestCtx) {
	var req struct {
		Name string `json:"name"`
	}
	if len(ctx.PostBody()) > 0 && !decodeBody(ctx, &req) {
		return
	}
	dataset, err := h.service.Duplicate(ctx, pathValue(ctx, "id"), req.Name, evalsCaller(ctx))
	if err != nil {
		// A copy whose cleanup failed is still committed and listed, so its create is recorded.
		var partial *datasets.PartialCopyError
		if errors.As(err, &partial) && partial.Dataset != nil {
			lib.RecordAuditChange(ctx, "dataset.created", "dataset", partial.Dataset.ID, partial.Dataset.Name, nil, partial.Dataset)
		}
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.created", "dataset", dataset.ID, dataset.Name, nil, dataset.TableEvalDataset)
	SendJSON(ctx, map[string]any{"dataset": dataset})
}

// addColumn handles POST /api/evals/datasets/{id}/columns
func (h *EvalsDatasetsHandler) addColumn(ctx *fasthttp.RequestCtx) {
	var req datasets.ColumnSpec
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	column, err := h.service.AddColumn(ctx, id, req, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.column_added", "dataset", id, column.Name, nil, column)
	SendJSON(ctx, map[string]any{"column": column})
}

// updateColumn handles PUT /api/evals/datasets/{id}/columns/{columnId}
func (h *EvalsDatasetsHandler) updateColumn(ctx *fasthttp.RequestCtx) {
	var req datasets.ColumnSpec
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	column, err := h.service.UpdateColumn(ctx, id, pathValue(ctx, "columnId"), req, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.column_updated", "dataset", id, column.Name, nil, column)
	SendJSON(ctx, map[string]any{"column": column})
}

// deleteColumn handles DELETE /api/evals/datasets/{id}/columns/{columnId}
func (h *EvalsDatasetsHandler) deleteColumn(ctx *fasthttp.RequestCtx) {
	id, columnID := pathValue(ctx, "id"), pathValue(ctx, "columnId")
	if err := h.service.DeleteColumn(ctx, id, columnID, evalsCaller(ctx)); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.column_deleted", "dataset", id, columnID, map[string]string{"column_id": columnID}, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// reorderColumns handles PUT /api/evals/datasets/{id}/columns/order
func (h *EvalsDatasetsHandler) reorderColumns(ctx *fasthttp.RequestCtx) {
	var req struct {
		ColumnIDs []string `json:"column_ids"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	if err := h.service.ReorderColumns(ctx, id, req.ColumnIDs, evalsCaller(ctx)); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.columns_reordered", "dataset", id, "", nil, req)
	SendJSON(ctx, map[string]any{"reordered": true})
}

// inlineFileTypes are the content types a browser may show in place when a dataset
// file is opened. They are images that cannot carry script. Everything else, SVG and
// HTML included, is sent as a download: an uploaded file must never run as a page of
// the gateway's own origin.
var inlineFileTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/avif": true, "image/bmp": true,
}

// uploadFile handles POST /api/evals/datasets/{id}/files. The body is the file itself;
// its name comes in the name query parameter and its type in the Content-Type header. A
// multipart form is refused with 415: the gateway hands it over unread, and PostBody of an
// unread stream returns the read error as bytes, which would be stored as the file.
func (h *EvalsDatasetsHandler) uploadFile(ctx *fasthttp.RequestCtx) {
	if isMultipartForm(ctx) {
		SendError(ctx, fasthttp.StatusUnsupportedMediaType, "send the file as the request body with its own Content-Type, not as a multipart form")
		return
	}
	name := string(ctx.QueryArgs().Peek("name"))
	contentType, _, _ := strings.Cut(string(ctx.Request.Header.ContentType()), ";")
	// The body is copied: the request's buffer is reused once the handler returns.
	data := append([]byte(nil), ctx.PostBody()...)
	id := pathValue(ctx, "id")
	file, err := h.service.UploadFile(ctx, id, name, strings.TrimSpace(contentType), data, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.file_uploaded", "dataset", id, file.Name, nil, file)
	SendJSON(ctx, map[string]any{"file": file})
}

// getFile handles GET /api/evals/datasets/{id}/files/{fileId}
func (h *EvalsDatasetsHandler) getFile(ctx *fasthttp.RequestCtx) {
	file, data, err := h.service.File(ctx, pathValue(ctx, "id"), pathValue(ctx, "fileId"))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	disposition, contentType := "attachment", "application/octet-stream"
	if inlineFileTypes[strings.ToLower(file.ContentType)] {
		disposition, contentType = "inline", file.ContentType
	}
	ctx.Response.Header.SetContentType(contentType)
	ctx.Response.Header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": file.Name}))
	ctx.Response.Header.Set("X-Content-Type-Options", "nosniff")
	ctx.Response.Header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	// no-cache lets the browser keep the file but makes it ask the server before each reuse,
	// so the dataset access check runs for whoever is signed in at that moment.
	ctx.Response.Header.Set("Cache-Control", "private, no-cache")
	ctx.SetBody(data)
}

// listRows handles GET /api/evals/datasets/{id}/rows
func (h *EvalsDatasetsHandler) listRows(ctx *fasthttp.RequestCtx) {
	version, ok := queryNonNegativeInt(ctx, "version")
	if !ok {
		return
	}
	limit, ok := queryNonNegativeInt(ctx, "limit")
	if !ok {
		return
	}
	after, ok := queryNonNegativeInt(ctx, "after")
	if !ok {
		return
	}
	offset, ok := queryNonNegativeInt(ctx, "offset")
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	page, err := h.service.Rows(ctx, pathValue(ctx, "id"), datasets.RowQuery{
		Version: version, SplitID: string(args.Peek("split")), Search: string(args.Peek("search")), After: int64(after), Offset: offset, Limit: limit,
	})
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, page)
}

// addRows handles POST /api/evals/datasets/{id}/rows
func (h *EvalsDatasetsHandler) addRows(ctx *fasthttp.RequestCtx) {
	var req struct {
		Rows    []map[string]string `json:"rows"`
		SplitID string              `json:"split_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.AddRows(ctx, id, req.Rows, req.SplitID, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.rows_added", "dataset", id, "", nil, rowsAudit{Count: len(result.Rows), SplitID: req.SplitID, Version: result.Version})
	SendJSON(ctx, result)
}

// updateRow handles PATCH /api/evals/datasets/{id}/rows/{rowId}
func (h *EvalsDatasetsHandler) updateRow(ctx *fasthttp.RequestCtx) {
	var req struct {
		Cells map[string]string `json:"cells"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id, rowID := pathValue(ctx, "id"), pathValue(ctx, "rowId")
	result, err := h.service.UpdateRow(ctx, id, rowID, req.Cells, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.row_updated", "dataset", id, rowID, nil, rowAudit{RowID: rowID, Columns: slices.Sorted(maps.Keys(req.Cells)), Version: result.Version})
	SendJSON(ctx, map[string]any{"row": result.Rows[0], "version": result.Version})
}

// editCells handles POST /api/evals/datasets/{id}/rows/batch
func (h *EvalsDatasetsHandler) editCells(ctx *fasthttp.RequestCtx) {
	var req datasets.CellEdits
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.EditCells(ctx, id, req, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.rows_edited", "dataset", id, "", nil, rowsAudit{Count: len(result.Added), Updated: len(result.Updated), SplitID: req.SplitID, Version: result.Version})
	SendJSON(ctx, result)
}

// deleteRows handles POST /api/evals/datasets/{id}/rows/delete
func (h *EvalsDatasetsHandler) deleteRows(ctx *fasthttp.RequestCtx) {
	var req struct {
		RowIDs []string `json:"row_ids"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.DeleteRows(ctx, id, req.RowIDs, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.rows_deleted", "dataset", id, "", req, rowsAudit{Count: int(result.Count), Version: result.Version})
	SendJSON(ctx, map[string]any{"deleted": result.Count, "version": result.Version})
}

// rowVariables handles GET /api/evals/datasets/{id}/rows/{rowId}/variables
func (h *EvalsDatasetsHandler) rowVariables(ctx *fasthttp.RequestCtx) {
	version, ok := queryNonNegativeInt(ctx, "version")
	if !ok {
		return
	}
	variables, err := h.service.RowVariables(ctx, pathValue(ctx, "id"), pathValue(ctx, "rowId"), version)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"variables": variables})
}

// addFromSpans handles POST /api/evals/datasets/{id}/rows/from-spans: rows curated from spans of
// traces pushed by observability SDKs.
func (h *EvalsDatasetsHandler) addFromSpans(ctx *fasthttp.RequestCtx) {
	var req struct {
		Spans   []datasets.SpanRef `json:"spans"`
		SplitID string             `json:"split_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.AddFromSpans(ctx, id, req.Spans, req.SplitID, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	if result.RowsAdded > 0 {
		lib.RecordAuditChange(ctx, "dataset.rows_added_from_spans", "dataset", id, "", nil, rowsAudit{Count: result.RowsAdded, SplitID: req.SplitID, Version: result.Version})
	}
	SendJSON(ctx, result)
}

// addFromLogs handles POST /api/evals/datasets/{id}/rows/from-logs
func (h *EvalsDatasetsHandler) addFromLogs(ctx *fasthttp.RequestCtx) {
	var req struct {
		LogIDs  []string `json:"log_ids"`
		SplitID string   `json:"split_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.AddFromLogs(ctx, id, req.LogIDs, req.SplitID, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	if result.RowsAdded > 0 {
		lib.RecordAuditChange(ctx, "dataset.rows_added_from_logs", "dataset", id, "", nil, rowsAudit{Count: result.RowsAdded, SplitID: req.SplitID, Version: result.Version})
	}
	SendJSON(ctx, result)
}

// addFromSessions handles POST /api/evals/datasets/{id}/rows/from-sessions
func (h *EvalsDatasetsHandler) addFromSessions(ctx *fasthttp.RequestCtx) {
	var req struct {
		SessionIDs []string `json:"session_ids"`
		SplitID    string   `json:"split_id"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.AddFromSessions(ctx, id, req.SessionIDs, req.SplitID, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	if result.RowsAdded > 0 {
		lib.RecordAuditChange(ctx, "dataset.rows_added_from_sessions", "dataset", id, "", nil, rowsAudit{Count: result.RowsAdded, SplitID: req.SplitID, Version: result.Version})
	}
	SendJSON(ctx, result)
}

// isMultipartForm reports whether the request's media type is multipart/form-data, whatever
// its case. fasthttp's boundary lookup matches the lowercase spelling only.
func isMultipartForm(ctx *fasthttp.RequestCtx) bool {
	// The base type is compared before its parameters are parsed, since a repeated parameter
	// makes ParseMediaType return no type at all.
	base, _, _ := strings.Cut(string(ctx.Request.Header.ContentType()), ";")
	return strings.EqualFold(strings.TrimSpace(base), "multipart/form-data")
}

// csvBody returns the CSV the request carries, with the gateway's request body limit
// already applied. A multipart form is refused with 415 and false: the gateway hands it
// over unread, so reading it inside an import would hold the dataset's write
// transaction open while the client sends it.
func csvBody(ctx *fasthttp.RequestCtx) (io.Reader, bool) {
	if isMultipartForm(ctx) {
		SendError(ctx, fasthttp.StatusUnsupportedMediaType, "send the CSV as the request body (Content-Type: text/csv), not as a multipart form")
		return nil, false
	}
	if stream := ctx.RequestBodyStream(); stream != nil {
		return stream, true
	}
	return bytes.NewReader(ctx.PostBody()), true
}

// importCSV handles POST /api/evals/datasets/{id}/import. The CSV is the request
// body; the options are query parameters.
func (h *EvalsDatasetsHandler) importCSV(ctx *fasthttp.RequestCtx) {
	args := ctx.QueryArgs()
	opts := datasets.ImportOptions{
		HasHeader:     string(args.Peek("has_header")) != "false",
		CreateColumns: string(args.Peek("create_columns")) == "true",
		SplitID:       string(args.Peek("split_id")),
		Actor:         evalsCaller(ctx),
	}
	if raw := args.Peek("mapping"); len(raw) > 0 {
		if err := json.Unmarshal(raw, &opts.Mapping); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "mapping must be a JSON list of {index, column_id} or {index, name, type}")
			return
		}
	}
	body, ok := csvBody(ctx)
	if !ok {
		return
	}
	id := pathValue(ctx, "id")
	result, err := h.service.Import(ctx, id, body, opts)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.imported", "dataset", id, "", nil, result)
	SendJSON(ctx, result)
}

// previewImport handles POST /api/evals/datasets/{id}/import/preview
func (h *EvalsDatasetsHandler) previewImport(ctx *fasthttp.RequestCtx) {
	body, ok := csvBody(ctx)
	if !ok {
		return
	}
	preview, err := h.service.PreviewImport(ctx, pathValue(ctx, "id"), body)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, preview)
}

// exportDataset handles GET /api/evals/datasets/{id}/export. The rows are streamed:
// the response is written page by page and never held whole.
func (h *EvalsDatasetsHandler) exportDataset(ctx *fasthttp.RequestCtx) {
	version, ok := queryNonNegativeInt(ctx, "version")
	if !ok {
		return
	}
	args := ctx.QueryArgs()
	format := string(args.Peek("format"))
	if format == "" {
		format = datasets.FormatCSV
	}
	if format != datasets.FormatCSV && format != datasets.FormatJSONL {
		SendError(ctx, fasthttp.StatusBadRequest, "format must be csv or jsonl")
		return
	}
	id, splitID := pathValue(ctx, "id"), string(args.Peek("split"))
	// Anything that can fail with a status is checked before the stream starts.
	dataset, err := h.service.Get(ctx, id)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	// Rows answers an empty page for a split the dataset does not have, so the split is
	// checked against the splits Get returned. A split deleted after this check still
	// ends the transfer early.
	if splitID != "" && !slices.ContainsFunc(dataset.Splits, func(split datasets.SplitView) bool { return split.ID == splitID }) {
		sendEvalsError(ctx, configstore.ErrNotFound)
		return
	}
	if _, err := h.service.Rows(ctx, id, datasets.RowQuery{Version: version, SplitID: splitID, Limit: 1}); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	columns, err := h.service.ColumnsAt(ctx, id, version)
	if err == nil {
		err = datasets.CheckExportColumns(format, columns)
	}
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}

	contentType := "text/csv; charset=utf-8"
	if format == datasets.FormatJSONL {
		contentType = "application/x-ndjson"
	}
	ctx.Response.Header.SetContentType(contentType)
	ctx.Response.Header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", exportFileName(dataset.Name, version, format)))

	// The export streams through a pipe. When it fails after rows went out, the pipe is
	// closed with the error, the chunked response ends without its terminating chunk,
	// and the client sees a broken transfer instead of a file that looks complete.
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
		err := h.service.Export(streamCtx, id, w, format, version, splitID)
		if err == nil {
			err = w.Flush()
		}
		if err != nil {
			logger.Error("dataset export %s stopped: %v", id, err)
		}
		_ = pw.CloseWithError(err)
	}()
	// fasthttp closes the body stream when the response is done or the client goes away; the
	// close cancels the export, so it stops at once instead of at its next write.
	ctx.Response.SetBodyStream(&exportBody{PipeReader: pr, cancel: cancel}, -1)
}

// exportBody is an export's response body. Closing it cancels the export before closing the
// pipe.
type exportBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *exportBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

func (b *exportBody) CloseWithError(err error) error {
	b.cancel()
	return b.PipeReader.CloseWithError(err)
}

// rowsAudit is the after state a row write records: how many rows it wrote, never their
// cells, so a bulk write's audit event stays small.
// rowAudit is the audit snapshot of a one-row edit: the row and the columns it wrote,
// never the cells, which can hold credentials or prompt text.
type rowAudit struct {
	RowID   string   `json:"row_id"`
	Columns []string `json:"columns"`
	Version *int     `json:"version,omitempty"`
}

type rowsAudit struct {
	Count   int    `json:"count"`
	Updated int    `json:"updated,omitempty"`
	SplitID string `json:"split_id,omitempty"`
	Version *int   `json:"version,omitempty"`
}

// exportFileName builds a download name from the dataset name, keeping only
// characters that are safe in a header and on a file system.
func exportFileName(name string, version int, format string) string {
	safe := make([]rune, 0, len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			safe = append(safe, r)
		default:
			safe = append(safe, '-')
		}
	}
	if len(safe) == 0 {
		safe = []rune("dataset")
	}
	if version > 0 {
		return fmt.Sprintf("%s-v%d.%s", string(safe), version, format)
	}
	return fmt.Sprintf("%s.%s", string(safe), format)
}

// listVersions handles GET /api/evals/datasets/{id}/versions
func (h *EvalsDatasetsHandler) listVersions(ctx *fasthttp.RequestCtx) {
	versions, err := h.service.Versions(ctx, pathValue(ctx, "id"))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"versions": versions})
}

// saveVersion handles POST /api/evals/datasets/{id}/versions
func (h *EvalsDatasetsHandler) saveVersion(ctx *fasthttp.RequestCtx) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if len(ctx.PostBody()) > 0 && !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	version, err := h.service.SaveVersion(ctx, id, req.Name, req.Description, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.version_saved", "dataset", id, strconv.Itoa(version.Number), nil, version)
	SendJSON(ctx, map[string]any{"version": version})
}

// getVersion handles GET /api/evals/datasets/{id}/versions/{number}
func (h *EvalsDatasetsHandler) getVersion(ctx *fasthttp.RequestCtx) {
	number, ok := versionNumber(ctx)
	if !ok {
		return
	}
	version, err := h.service.Version(ctx, pathValue(ctx, "id"), number)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"version": version})
}

// updateVersion handles PUT /api/evals/datasets/{id}/versions/{number}
func (h *EvalsDatasetsHandler) updateVersion(ctx *fasthttp.RequestCtx) {
	number, ok := versionNumber(ctx)
	if !ok {
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	version, err := h.service.UpdateVersion(ctx, id, number, req.Name, req.Description)
	recordSaved := func() *lib.AuditRecord {
		return lib.RecordAuditChange(ctx, "dataset.version_updated", "dataset", id, strconv.Itoa(number), nil, req)
	}
	read := func(c context.Context) (*tables.TableEvalDatasetVersion, error) {
		return h.service.Version(c, id, number)
	}
	after := func(version *tables.TableEvalDatasetVersion) any { return version }
	version, recorded, ok := readBackDatasetWrite(ctx, version, err, "Dataset version updated", recordSaved, read, after)
	if !ok {
		return
	}
	if !recorded {
		lib.RecordAuditChange(ctx, "dataset.version_updated", "dataset", id, strconv.Itoa(number), nil, version)
	}
	SendJSON(ctx, map[string]any{"version": version})
}

// deleteVersion handles DELETE /api/evals/datasets/{id}/versions/{number}
func (h *EvalsDatasetsHandler) deleteVersion(ctx *fasthttp.RequestCtx) {
	number, ok := versionNumber(ctx)
	if !ok {
		return
	}
	id := pathValue(ctx, "id")
	if err := h.service.DeleteVersion(ctx, id, number); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.version_deleted", "dataset", id, strconv.Itoa(number), nil, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// diffVersion handles GET /api/evals/datasets/{id}/versions/{number}/diff. The
// number may be "draft" to compare the unsaved draft with the last saved version.
func (h *EvalsDatasetsHandler) diffVersion(ctx *fasthttp.RequestCtx) {
	id := pathValue(ctx, "id")
	// The draft is resolved inside Diff, from the same read it compares with, so a
	// version saved meanwhile cannot take its place.
	to := datasets.DiffDraft
	if pathValue(ctx, "number") != evalsDatasetDraft {
		number, ok := versionNumber(ctx)
		if !ok {
			return
		}
		to = number
	}
	var against *int
	if raw := string(ctx.QueryArgs().Peek("against")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "against must be a version number")
			return
		}
		against = new(value)
	}
	after, ok := queryNonNegativeInt(ctx, "after")
	if !ok {
		return
	}
	limit, ok := queryNonNegativeInt(ctx, "limit")
	if !ok {
		return
	}
	diff, err := h.service.Diff(ctx, id, to, against, int64(after), limit)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	SendJSON(ctx, diff)
}

// restoreVersion handles POST /api/evals/datasets/{id}/versions/{number}/restore
func (h *EvalsDatasetsHandler) restoreVersion(ctx *fasthttp.RequestCtx) {
	number, ok := versionNumber(ctx)
	if !ok {
		return
	}
	id := pathValue(ctx, "id")
	version, restored, err := h.service.RestoreVersion(ctx, id, number, evalsCaller(ctx))
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	if restored {
		lib.RecordAuditChange(ctx, "dataset.version_restored", "dataset", id, strconv.Itoa(number), nil, version)
	}
	SendJSON(ctx, map[string]any{"version": version})
}

// createSplit handles POST /api/evals/datasets/{id}/splits
func (h *EvalsDatasetsHandler) createSplit(ctx *fasthttp.RequestCtx) {
	var req datasets.SplitInput
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	split, err := h.service.CreateSplit(ctx, id, req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.split_created", "dataset", id, split.Name, nil, split)
	SendJSON(ctx, map[string]any{"split": split})
}

// updateSplit handles PUT /api/evals/datasets/{id}/splits/{splitId}
func (h *EvalsDatasetsHandler) updateSplit(ctx *fasthttp.RequestCtx) {
	var req datasets.SplitInput
	if !decodeBody(ctx, &req) {
		return
	}
	id := pathValue(ctx, "id")
	split, err := h.service.UpdateSplit(ctx, id, pathValue(ctx, "splitId"), req)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.split_updated", "dataset", id, split.Name, nil, split)
	SendJSON(ctx, map[string]any{"split": split})
}

// deleteSplit handles DELETE /api/evals/datasets/{id}/splits/{splitId}
func (h *EvalsDatasetsHandler) deleteSplit(ctx *fasthttp.RequestCtx) {
	id, splitID := pathValue(ctx, "id"), pathValue(ctx, "splitId")
	if err := h.service.DeleteSplit(ctx, id, splitID); err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.split_deleted", "dataset", id, splitID, map[string]string{"split_id": splitID}, nil)
	SendJSON(ctx, map[string]any{"deleted": true})
}

// setSplitRows handles POST /api/evals/datasets/{id}/splits/{splitId}/rows
func (h *EvalsDatasetsHandler) setSplitRows(ctx *fasthttp.RequestCtx) {
	var req struct {
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if !decodeBody(ctx, &req) {
		return
	}
	id, splitID := pathValue(ctx, "id"), pathValue(ctx, "splitId")
	added, removed, err := h.service.SetSplitRows(ctx, id, splitID, req.Add, req.Remove)
	if err != nil {
		sendEvalsError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "dataset.split_rows_changed", "dataset", id, splitID, nil, map[string]any{"split_id": splitID, "added": added, "removed": removed})
	SendJSON(ctx, map[string]any{"added": added, "removed": removed})
}
