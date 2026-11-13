package handlers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// Columns of a dataset created through an SDK. Input and expected output are the two every SDK
// sends; metadata and the SDK's own row id are kept as variables.
const (
	sdkDatasetInputColumn    = "input"
	sdkDatasetExpectedColumn = "expected_output"
	sdkDatasetMetadataColumn = "metadata"
	sdkDatasetRowIDColumn    = "sdk_row_id"
	sdkDatasetActor          = "tracing-sdk"
)

// datasetJSON decodes the values an SDK sends for dataset cells, keeping every number as it was
// written: decoded as a float64, an integer above 2^53 would be rounded in the cell and its sidecar.
var datasetJSON = sonic.Config{UseNumber: true}.Froze()

// SetDatasetService gives the ingest handler the evals dataset service, so SDK dataset calls
// create and fill evals datasets. Without one, the dataset routes answer 404.
func (h *TraceIngestHandler) SetDatasetService(service *datasets.Service) {
	h.datasets = service
}

func init() {
	traceIngestAdapters = append(traceIngestAdapters, func(h *TraceIngestHandler, rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
		chain := func(handler fasthttp.RequestHandler) fasthttp.RequestHandler {
			return lib.ChainMiddlewares(handler, middlewares...)
		}
		// Braintrust: init_dataset(). Its rows then arrive through /logs3 with a dataset_id.
		rt.POST(braintrustPrefix+"/api/dataset/register", chain(h.braintrustRegisterDataset))
		rt.POST(braintrustPrefix+"/v1/dataset", chain(h.braintrustCreateDataset))
		// Langfuse: create_dataset(), get_dataset() and create_dataset_item().
		api := langfusePrefix + "/api/public"
		rt.POST(api+"/v2/datasets", chain(h.langfuseCreateDataset))
		rt.GET(api+"/v2/datasets", chain(h.langfuseListDatasets))
		rt.GET(api+"/v2/datasets/{name}", chain(h.langfuseGetDataset))
		rt.POST(api+"/dataset-items", chain(h.langfuseCreateDatasetItem))
		rt.GET(api+"/dataset-items", chain(h.langfuseListDatasetItems))
	})
}

// datasetUser authenticates a dataset call. Using datasets is a permission a tracing key has only
// when it was given: by default a key writes traces and does nothing else.
func (h *TraceIngestHandler) datasetUser(ctx *fasthttp.RequestCtx) (*traceingest.Principal, bool) {
	principal, ok := h.authenticate(ctx, bearerCredential(string(ctx.Request.Header.Peek("Authorization"))))
	if !ok {
		return nil, false
	}
	if !principal.CanUseDatasets && !principal.AllProjects {
		SendError(ctx, fasthttp.StatusForbidden, "this tracing key may not use datasets. Turn on dataset access for the key under Observability > Tracing.")
		return nil, false
	}
	if h.datasets == nil {
		SendError(ctx, fasthttp.StatusNotFound, "evals datasets are not available")
		return nil, false
	}
	return principal, true
}

// findDataset finds an evals dataset by its exact name, trimmed as a name is when a dataset is
// created. It is nil when there is none, and for an empty name, which names no dataset.
func (h *TraceIngestHandler) findDataset(ctx context.Context, name string) (*datasets.DatasetView, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	summaries, _, err := h.datasets.List(ctx, configstore.EvalDatasetListParams{Name: name, Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(summaries) == 0 {
		return nil, nil
	}
	return h.datasets.Get(ctx, summaries[0].ID)
}

// sdkDatasetColumns are the columns SDK rows are written to, by name, with the type each must have:
// the evaluator reads a row's cells by column type, so a column of another type would feed it the
// wrong value.
var sdkDatasetColumns = []datasets.ColumnSpec{
	{Name: sdkDatasetInputColumn, Type: datasets.ColumnInput}, {Name: sdkDatasetExpectedColumn, Type: datasets.ColumnExpectedOutput},
	{Name: sdkDatasetMetadataColumn, Type: datasets.ColumnVariable}, {Name: sdkDatasetRowIDColumn, Type: datasets.ColumnVariable},
}

// checkSDKColumns refuses a dataset that lacks a column SDK rows are written to, or holds it with
// another type, naming the offending ones, so a dataset made in the dashboard is refused when an SDK
// names it rather than on its first row.
func checkSDKColumns(dataset *datasets.DatasetView) error {
	have := make(map[string]string, len(dataset.Columns))
	for _, column := range dataset.Columns {
		have[column.Name] = column.Type
	}
	var missing, mistyped []string
	for _, want := range sdkDatasetColumns {
		got, ok := have[want.Name]
		switch {
		case !ok:
			missing = append(missing, want.Name)
		case got != string(want.Type):
			mistyped = append(mistyped, fmt.Sprintf("%s (must be %s)", want.Name, want.Type))
		}
	}
	if len(missing) == 0 && len(mistyped) == 0 {
		return nil
	}
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, "has no "+strings.Join(missing, ", ")+" column")
	}
	if len(mistyped) > 0 {
		problems = append(problems, "has the wrong type for "+strings.Join(mistyped, ", "))
	}
	return &evals.InvalidError{Message: fmt.Sprintf("the dataset %q %s, which SDK rows are written to; fix the columns in the dashboard or use another dataset name", dataset.Name, strings.Join(problems, " and "))}
}

// ensureDataset returns the dataset with this name, creating it with the SDK columns when there
// is none; created reports that it did. An existing dataset must hold the SDK columns. Two SDK
// processes may register the same name at once: the loser of that race reads the winner's dataset.
func (h *TraceIngestHandler) ensureDataset(ctx context.Context, name, description string) (dataset *datasets.DatasetView, created bool, err error) {
	if existing, err := h.findDataset(ctx, name); err != nil || existing != nil {
		if err == nil {
			err = checkSDKColumns(existing)
		}
		return existing, false, err
	}
	dataset, err = h.datasets.Create(ctx, datasets.DatasetInput{Name: name, Description: description, CreatedBy: sdkDatasetActor, Columns: sdkDatasetColumns})
	if err != nil {
		if existing, findErr := h.findDataset(ctx, name); findErr == nil && existing != nil {
			return existing, false, checkSDKColumns(existing)
		}
		return nil, false, err
	}
	return dataset, true, nil
}

// recordSDKDatasetCreated records a dataset an SDK call created, as the dashboard's create does.
func recordSDKDatasetCreated(ctx *fasthttp.RequestCtx, dataset *datasets.DatasetView, created bool) {
	if created {
		lib.RecordAuditChange(ctx, "dataset.created", "dataset", dataset.ID, dataset.Name, nil, dataset.TableEvalDataset)
	}
}

// recordSDKRowsAdded records rows an SDK call added, as the dashboard's row add does, right after
// they commit. A write that changed no row, such as an exact replay, records nothing.
func recordSDKRowsAdded(ctx *fasthttp.RequestCtx, datasetID string, result *datasets.WriteResult) {
	if result == nil || result.Count == 0 {
		return
	}
	lib.RecordAuditChange(ctx, "dataset.rows_added", "dataset", datasetID, "", nil, rowsAudit{Count: int(result.Count), Version: result.Version})
}

// recordSDKRowsDeleted records rows an SDK call deleted, as the dashboard's row delete does, right
// after they commit.
func recordSDKRowsDeleted(ctx *fasthttp.RequestCtx, datasetID string, result *datasets.WriteResult) {
	if result == nil {
		return
	}
	lib.RecordAuditChange(ctx, "dataset.rows_deleted", "dataset", datasetID, "", nil, rowsAudit{Count: int(result.Count), Version: result.Version})
}

// sdkDatasetValueColumns are the columns whose SDK values are rendered back as JSON values.
var sdkDatasetValueColumns = []string{sdkDatasetInputColumn, sdkDatasetExpectedColumn, sdkDatasetMetadataColumn}

// datasetCell stores an SDK value in a cell: text as it is, anything else as JSON.
func datasetCell(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	data, err := schemas.MarshalSorted(value)
	if err != nil {
		return ""
	}
	return string(data)
}

// sdkValueNeedsType reports whether a cell's text alone loses an SDK value's JSON type when
// read back with datasetValue: a number or boolean (stored as its JSON text), an empty string
// (stored as an empty cell, like null) and a string that reads as a JSON object or list.
func sdkValueNeedsType(value any) bool {
	switch v := value.(type) {
	case nil, map[string]any, []any:
		return false
	case string:
		if v == "" {
			return true
		}
		_, decoded := datasetValueFromText(v).(string)
		return !decoded
	}
	return true
}

// sdkDatasetRow builds the row an SDK value set is written as: cells hold the editor's and the
// runner's text, and the JSON of each value whose type that text loses is kept beside them, so
// the SDK reads back the value it sent.
func sdkDatasetRow(id string, values map[string]any) datasets.SDKRow {
	row := datasets.SDKRow{ID: id, Cells: make(map[string]string, len(values)+1)}
	for column, value := range values {
		row.Cells[column] = datasetCell(value)
		if !sdkValueNeedsType(value) {
			continue
		}
		data, err := schemas.MarshalSorted(value)
		if err != nil {
			continue
		}
		if row.Values == nil {
			row.Values = make(map[string]string, len(values))
		}
		row.Values[column] = string(data)
	}
	if id != "" {
		row.Cells[sdkDatasetRowIDColumn] = id
	}
	return row
}

// failDataset writes a dataset service error: a validation message as a 400, the rest as a retry.
func (h *TraceIngestHandler) failDataset(ctx *fasthttp.RequestCtx, err error) {
	var invalid *evals.InvalidError
	switch {
	case errors.As(err, &invalid):
		SendError(ctx, fasthttp.StatusBadRequest, invalid.Error())
	case errors.Is(err, configstore.ErrNotFound):
		SendError(ctx, fasthttp.StatusNotFound, "dataset not found")
	default:
		h.fail(ctx, err)
	}
}

// braintrustDatasetCall authenticates a Braintrust dataset registration, resolves the project it
// names and finds or creates the evals dataset of that name, whichever route it came through.
// nameFields are the body fields that may hold the dataset's name. It answers the failure itself
// and reports ok false.
func (h *TraceIngestHandler) braintrustDatasetCall(ctx *fasthttp.RequestCtx, body map[string]any, nameFields ...string) (*tables.TableTraceProject, *datasets.DatasetView, bool) {
	principal, ok := h.datasetUser(ctx)
	if !ok {
		return nil, nil, false
	}
	name := stringField(body, nameFields...)
	if name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, nameFields[0]+" is required")
		return nil, nil, false
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	var project *tables.TableTraceProject
	var err error
	if id := stringField(body, "project_id"); id != "" {
		// A project id names an existing project by its exact id: it is never matched by name or created.
		project, err = h.findBraintrustProjectByID(principal, id)
	} else {
		project, err = h.resolveProject(ctx, storeCtx, principal, stringField(body, "project_name"))
	}
	if err != nil {
		h.fail(ctx, err)
		return nil, nil, false
	}
	dataset, created, err := h.ensureDataset(storeCtx, name, stringField(body, "description"))
	if err != nil {
		h.failDataset(ctx, err)
		return nil, nil, false
	}
	recordSDKDatasetCreated(ctx, dataset, created)
	return project, dataset, true
}

// braintrustDatasetJSON is the dataset object Braintrust's SDKs read after registering: its id is
// what rows carry as dataset_id.
func braintrustDatasetJSON(dataset *datasets.DatasetView, projectID string) map[string]any {
	return map[string]any{"id": dataset.ID, "name": dataset.Name, "project_id": projectID, "description": dataset.Description, "created": dataset.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z")}
}

// braintrustRegisterDataset serves POST /api/dataset/register. The dataset is an evals dataset,
// found or created by name; its id is what rows carry as dataset_id.
func (h *TraceIngestHandler) braintrustRegisterDataset(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	project, dataset, ok := h.braintrustDatasetCall(ctx, body, "dataset_name", "name")
	if !ok {
		return
	}
	SendJSON(ctx, map[string]any{"project": braintrustProjectJSON(project), "dataset": braintrustDatasetJSON(dataset, project.ID)})
}

// braintrustCreateDataset serves POST /v1/dataset, the REST call init_dataset() makes after it has
// created or found its project. Like the register route it finds or creates the evals dataset by
// name, and it answers the dataset object itself. An evals dataset keeps no metadata, so a body that
// sets some is refused rather than losing it.
func (h *TraceIngestHandler) braintrustCreateDataset(ctx *fasthttp.RequestCtx) {
	body, ok := braintrustBody(ctx)
	if !ok {
		return
	}
	if !emptySDKValue(body["metadata"]) {
		SendError(ctx, fasthttp.StatusBadRequest, "dataset metadata is not supported: an evals dataset has no metadata field")
		return
	}
	project, dataset, ok := h.braintrustDatasetCall(ctx, body, "name")
	if !ok {
		return
	}
	SendJSON(ctx, braintrustDatasetJSON(dataset, project.ID))
}

// isBraintrustDatasetRecord reports whether a logs3 row is a dataset record: it names a dataset and
// no experiment. A record may be a row to write or a delete marker for one.
func isBraintrustDatasetRecord(row map[string]any) bool {
	datasetID, _ := row["dataset_id"].(string)
	experiment, _ := row["experiment_id"].(string)
	return datasetID != "" && experiment == ""
}

// hasBraintrustDatasetRecord reports whether any row of a logs3 flush is a dataset record.
func hasBraintrustDatasetRecord(rows []any) bool {
	for _, raw := range rows {
		if row, ok := raw.(map[string]any); ok && isBraintrustDatasetRecord(row) {
			return true
		}
	}
	return false
}

// braintrustDatasetOp is a run of consecutive dataset records of one kind, in the order the SDK
// sent them: rows to write, or the SDK row ids to delete.
type braintrustDatasetOp struct {
	deleteIDs []string
	rows      []datasets.SDKRow
}

// addBraintrustDatasetRows applies the dataset records of a logs3 flush to their evals datasets. A
// record is a row with a dataset_id and no experiment: it writes a row, or deletes the row of that
// id when it carries the _object_delete marker. Records are applied in the order they were sent, the
// datasets in the order their first record appeared. A row record with tags is refused
// (evals.InvalidError) before anything is written, since a dataset row keeps none. It
// returns how many records it took. A key without dataset access is refused
// (traceingest.ErrForbidden) when the flush holds a dataset record, before anything in the flush is
// written, as the dataset routes refuse it; a flush without one is not affected. Without a dataset
// service the records of a key with dataset access are left out.
func (h *TraceIngestHandler) addBraintrustDatasetRows(ctx context.Context, request *fasthttp.RequestCtx, principal *traceingest.Principal, rows []any) (int, error) {
	if !principal.CanUseDatasets && !principal.AllProjects {
		if hasBraintrustDatasetRecord(rows) {
			return 0, traceingest.ErrForbidden
		}
		return 0, nil
	}
	if h.datasets == nil {
		return 0, nil
	}
	// A dataset row keeps no tags, so a record that sets some is refused before anything is written.
	for _, raw := range rows {
		if row, ok := raw.(map[string]any); ok && isBraintrustDatasetRecord(row) {
			if deleted, _ := row["_object_delete"].(bool); !deleted && !emptySDKValue(row["tags"]) {
				return 0, &evals.InvalidError{Message: "dataset row tags are not supported: a dataset row keeps no tags"}
			}
		}
	}
	byDataset := make(map[string][]*braintrustDatasetOp)
	var datasetOrder []string // dataset IDs by first record, so writes run in the order they were sent
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		if !ok || !isBraintrustDatasetRecord(row) {
			continue
		}
		datasetID, _ := row["dataset_id"].(string)
		ops, seen := byDataset[datasetID]
		deleted, _ := row["_object_delete"].(bool)
		if deleted {
			id := datasetCell(row["id"])
			if id == "" {
				continue
			}
			if len(ops) == 0 || ops[len(ops)-1].rows != nil {
				ops = append(ops, &braintrustDatasetOp{})
			}
			ops[len(ops)-1].deleteIDs = append(ops[len(ops)-1].deleteIDs, id)
			byDataset[datasetID] = ops
			if !seen {
				datasetOrder = append(datasetOrder, datasetID)
			}
			continue
		}
		expected, sent := row["expected"]
		if !sent {
			expected = row["output"] // older SDKs send the expected value as output
		}
		values := map[string]any{sdkDatasetInputColumn: row["input"], sdkDatasetExpectedColumn: expected, sdkDatasetMetadataColumn: row["metadata"]}
		if len(ops) == 0 || ops[len(ops)-1].deleteIDs != nil {
			ops = append(ops, &braintrustDatasetOp{})
		}
		// A record sent again with its id (a retried flush) replaces the row it wrote before.
		ops[len(ops)-1].rows = append(ops[len(ops)-1].rows, sdkDatasetRow(datasetCell(row["id"]), values))
		byDataset[datasetID] = ops
		if !seen {
			datasetOrder = append(datasetOrder, datasetID)
		}
	}
	// One PutSDKRows call takes at most datasets.MaxRowsPerRequest rows, so a larger flush is written
	// in batches.
	added := 0
	for _, datasetID := range datasetOrder {
		ops := byDataset[datasetID]
		// Rows are written by column type, so a dataset whose SDK columns are missing or retyped
		// would store them in the wrong roles. Like registration, the batch is refused.
		dataset, err := h.datasets.Get(ctx, datasetID)
		if errors.Is(err, configstore.ErrNotFound) {
			continue // rows for a dataset Bifrost does not hold are dropped, not retried forever
		}
		if err != nil {
			return added, err
		}
		// Only an upsert is written by column role; a delete addresses a row by its id alone.
		if slices.ContainsFunc(ops, func(op *braintrustDatasetOp) bool { return len(op.rows) > 0 }) {
			if err := checkSDKColumns(dataset); err != nil {
				return added, err
			}
		}
	apply:
		for _, op := range ops {
			for batch := range slices.Chunk(op.rows, datasets.MaxRowsPerRequest) {
				result, err := h.datasets.PutSDKRows(ctx, datasetID, batch, sdkDatasetActor, sdkDatasetColumns...)
				if err != nil {
					if errors.Is(err, configstore.ErrNotFound) {
						break apply // rows for a dataset Bifrost does not hold are dropped, not retried forever
					}
					return added, err
				}
				recordSDKRowsAdded(request, datasetID, result)
				added += len(batch)
			}
			for batch := range slices.Chunk(op.deleteIDs, datasets.MaxRowsPerRequest) {
				result, err := h.datasets.DeleteSDKRows(ctx, datasetID, batch, sdkDatasetActor)
				if err != nil {
					if errors.Is(err, configstore.ErrNotFound) {
						break apply
					}
					return added, err
				}
				recordSDKRowsDeleted(request, datasetID, result)
				added += len(batch)
			}
		}
	}
	return added, nil
}

func langfuseDatasetJSON(dataset *datasets.DatasetView, projectID string) map[string]any {
	return map[string]any{
		"id": dataset.ID, "name": dataset.Name, "description": dataset.Description, "metadata": map[string]any{}, "projectId": projectID,
		"createdAt": langfuseTimestamp(dataset.CreatedAt), "updatedAt": langfuseTimestamp(dataset.UpdatedAt),
	}
}

// langfuseDatasetCall authenticates a Langfuse dataset call and resolves the key's project, which
// Langfuse's dataset objects name.
func (h *TraceIngestHandler) langfuseDatasetCall(ctx *fasthttp.RequestCtx) (projectID string, ok bool) {
	principal, ok := h.datasetUser(ctx)
	if !ok {
		return "", false
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	project, err := h.resolveProject(ctx, storeCtx, principal, "")
	if err != nil {
		h.fail(ctx, err)
		return "", false
	}
	return project.ID, true
}

func (h *TraceIngestHandler) langfuseCreateDataset(ctx *fasthttp.RequestCtx) {
	projectID, ok := h.langfuseDatasetCall(ctx)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Metadata    any    `json:"metadata"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &body); err != nil || strings.TrimSpace(body.Name) == "" {
		langfuseError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	if !emptySDKValue(body.Metadata) {
		langfuseError(ctx, fasthttp.StatusBadRequest, "dataset metadata is not supported: an evals dataset has no metadata field")
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	dataset, created, err := h.ensureDataset(storeCtx, strings.TrimSpace(body.Name), body.Description)
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	recordSDKDatasetCreated(ctx, dataset, created)
	SendJSON(ctx, langfuseDatasetJSON(dataset, projectID))
}

func (h *TraceIngestHandler) langfuseGetDataset(ctx *fasthttp.RequestCtx) {
	projectID, ok := h.langfuseDatasetCall(ctx)
	if !ok {
		return
	}
	name, _ := ctx.UserValue("name").(string)
	if unescaped, err := pathUnescape(name); err == nil {
		name = unescaped
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	dataset, err := h.findDataset(storeCtx, name)
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	if dataset == nil {
		langfuseError(ctx, fasthttp.StatusNotFound, "dataset not found")
		return
	}
	SendJSON(ctx, langfuseDatasetJSON(dataset, projectID))
}

// langfusePage reads Langfuse's page and limit query parameters. Pages start at 1.
func langfusePage(ctx *fasthttp.RequestCtx) (page, limit int) {
	page, limit = 1, 50
	if parsed, err := strconv.Atoi(string(ctx.QueryArgs().Peek("page"))); err == nil && parsed > 0 {
		page = parsed
	}
	if parsed, err := strconv.Atoi(string(ctx.QueryArgs().Peek("limit"))); err == nil && parsed > 0 && parsed <= 500 {
		limit = parsed
	}
	return page, limit
}

// langfuseOffset is the row offset of a page, and false when it does not fit an int.
func langfuseOffset(page, limit int) (int, bool) {
	if page-1 > math.MaxInt/limit {
		return 0, false
	}
	return (page - 1) * limit, true
}

func langfusePageMeta(page, limit int, total int64) map[string]any {
	pages := int((total + int64(limit) - 1) / int64(limit))
	return map[string]any{"page": page, "limit": limit, "totalItems": total, "totalPages": pages}
}

func (h *TraceIngestHandler) langfuseListDatasets(ctx *fasthttp.RequestCtx) {
	projectID, ok := h.langfuseDatasetCall(ctx)
	if !ok {
		return
	}
	page, limit := langfusePage(ctx)
	offset, ok := langfuseOffset(page, limit)
	if !ok {
		langfuseError(ctx, fasthttp.StatusBadRequest, "page is too large")
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	summaries, total, err := h.datasets.List(storeCtx, configstore.EvalDatasetListParams{Limit: limit, Offset: offset})
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	data := make([]map[string]any, 0, len(summaries))
	for i := range summaries {
		data = append(data, langfuseDatasetJSON(&datasets.DatasetView{TableEvalDataset: summaries[i].TableEvalDataset}, projectID))
	}
	SendJSON(ctx, map[string]any{"data": data, "meta": langfusePageMeta(page, limit, total)})
}

// emptySDKValue reports whether an SDK-supplied value holds nothing to keep: absent, null, an empty
// string, object or list.
func emptySDKValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}

// langfuseCreateDatasetItem serves POST /api/public/dataset-items: one row of a dataset.
func (h *TraceIngestHandler) langfuseCreateDatasetItem(ctx *fasthttp.RequestCtx) {
	if _, ok := h.datasetUser(ctx); !ok {
		return
	}
	var body map[string]any
	if err := datasetJSON.Unmarshal(ctx.PostBody(), &body); err != nil {
		langfuseError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	name := stringField(body, "datasetName")
	if name == "" {
		langfuseError(ctx, fasthttp.StatusBadRequest, "datasetName is required")
		return
	}
	// A dataset row has no status and no source, so an item that sets either is refused before it
	// is written instead of being saved as another item than the one sent.
	if status := stringField(body, "status"); status != "" && !strings.EqualFold(status, "ACTIVE") {
		langfuseError(ctx, fasthttp.StatusBadRequest, "dataset item status "+status+" is not supported: items are always ACTIVE")
		return
	}
	if stringField(body, "sourceTraceId") != "" || stringField(body, "sourceObservationId") != "" {
		langfuseError(ctx, fasthttp.StatusBadRequest, "sourceTraceId and sourceObservationId are not supported: a dataset row keeps no source")
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	dataset, err := h.findDataset(storeCtx, name)
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	if dataset == nil {
		langfuseError(ctx, fasthttp.StatusNotFound, "dataset not found")
		return
	}
	if err := checkSDKColumns(dataset); err != nil {
		h.failDataset(ctx, err)
		return
	}
	// An item created with an id the dataset already holds replaces that item, as Langfuse's
	// create upserts by id.
	row := sdkDatasetRow(stringField(body, "id"), map[string]any{
		sdkDatasetInputColumn: body["input"], sdkDatasetExpectedColumn: body["expectedOutput"], sdkDatasetMetadataColumn: body["metadata"],
	})
	result, err := h.datasets.PutSDKRows(storeCtx, dataset.ID, []datasets.SDKRow{row}, sdkDatasetActor, sdkDatasetColumns...)
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	recordSDKRowsAdded(ctx, dataset.ID, result)
	if len(result.Rows) == 0 {
		langfuseError(ctx, fasthttp.StatusInternalServerError, "the dataset item was not stored")
		return
	}
	SendJSON(ctx, langfuseDatasetItemJSON(dataset, &result.Rows[0]))
}

// langfuseDatasetItemJSON renders one stored dataset row, its cells decoded, as a Langfuse
// DatasetItem. A row keeps one time, when it was added, which is both createdAt and updatedAt of
// the item; a row with none falls back to its dataset's times.
func langfuseDatasetItemJSON(dataset *datasets.DatasetView, row *tables.TableEvalDatasetRow) map[string]any {
	created, updated := langfuseTimestamp(dataset.CreatedAt), langfuseTimestamp(dataset.UpdatedAt)
	if !row.CreatedAt.IsZero() {
		created, updated = langfuseTimestamp(row.CreatedAt), langfuseTimestamp(row.CreatedAt)
	}
	values := sdkDatasetValues(dataset, row)
	// The item's id is the one the SDK sent, or the row's own when it sent none, so sending the
	// id it was given back replaces the item.
	id := row.RowID
	if row.SDKRowID != nil {
		id = *row.SDKRowID
	}
	return map[string]any{
		"id": id, "status": "ACTIVE", "input": values[sdkDatasetInputColumn], "expectedOutput": values[sdkDatasetExpectedColumn],
		"metadata": values[sdkDatasetMetadataColumn], "sourceTraceId": nil, "sourceObservationId": nil,
		"datasetId": dataset.ID, "datasetName": dataset.Name,
		"createdAt": created, "updatedAt": updated,
	}
}

// sdkDatasetValues returns the JSON values of a row's SDK columns, keyed by column name. A value
// an SDK kept beside its cell is used while the cell still holds the text it was stored as; a
// cell edited since, or written another way, is read from its text.
func sdkDatasetValues(dataset *datasets.DatasetView, row *tables.TableEvalDatasetRow) map[string]any {
	kept := datasets.SDKValues(row)
	values := make(map[string]any, len(sdkDatasetValueColumns))
	for _, column := range dataset.Columns {
		if !slices.Contains(sdkDatasetValueColumns, column.Name) {
			continue
		}
		text := row.Cells[column.ID]
		values[column.Name] = datasetValue(text, kept[column.ID])
	}
	return values
}

// datasetValue reads a cell back as the JSON value an SDK sent. kept, when set, is that value's
// JSON, used only while text is still what datasetCell made of it.
func datasetValue(text string, kept []byte) any {
	if len(kept) > 0 {
		var value any
		if datasetJSON.Unmarshal(kept, &value) == nil && datasetCell(value) == text {
			return value
		}
	}
	return datasetValueFromText(text)
}

// langfuseListDatasetItems serves GET /api/public/dataset-items?datasetName=..., which
// get_dataset() pages through to load a dataset's items.
func (h *TraceIngestHandler) langfuseListDatasetItems(ctx *fasthttp.RequestCtx) {
	if _, ok := h.datasetUser(ctx); !ok {
		return
	}
	name := strings.TrimSpace(string(ctx.QueryArgs().Peek("datasetName")))
	if name == "" {
		langfuseError(ctx, fasthttp.StatusBadRequest, "datasetName is required")
		return
	}
	// get_dataset(version=T) asks for the items that existed at T. Rows are not read by timestamp
	// here, so the parameter is refused rather than answered with the current rows.
	if ctx.QueryArgs().Has("version") {
		langfuseError(ctx, fasthttp.StatusBadRequest, "version is not supported: dataset items are always the current ones")
		return
	}
	// A rows page holds at most datasets.MaxRowPageSize rows: the offset and the page count use the
	// same size, so no row falls between two pages.
	page, limit := langfusePage(ctx)
	limit = min(limit, datasets.MaxRowPageSize)
	offset, ok := langfuseOffset(page, limit)
	if !ok {
		langfuseError(ctx, fasthttp.StatusBadRequest, "page is too large")
		return
	}
	storeCtx, cancel := ingestContext()
	defer cancel()
	dataset, err := h.findDataset(storeCtx, name)
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	if dataset == nil {
		langfuseError(ctx, fasthttp.StatusNotFound, "dataset not found")
		return
	}
	rows, err := h.datasets.Rows(storeCtx, dataset.ID, datasets.RowQuery{Offset: offset, Limit: limit})
	if err != nil {
		h.failDataset(ctx, err)
		return
	}
	data := make([]map[string]any, 0, len(rows.Rows))
	for i := range rows.Rows {
		data = append(data, langfuseDatasetItemJSON(dataset, &rows.Rows[i]))
	}
	SendJSON(ctx, map[string]any{"data": data, "meta": langfusePageMeta(page, limit, rows.Total)})
}

// datasetValueFromText reads a dataset cell's text as a JSON value: Langfuse dataset items carry
// input, expected output and metadata as JSON, unlike observation input and output, which its API
// returns as raw strings. An empty cell is null, text that reads as a JSON object or list is that
// value, and any other text is a string.
func datasetValueFromText(stored string) any {
	if stored == "" {
		return nil
	}
	if trimmed := strings.TrimSpace(stored); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var value any
		if datasetJSON.UnmarshalFromString(stored, &value) == nil {
			return value
		}
	}
	return stored
}
