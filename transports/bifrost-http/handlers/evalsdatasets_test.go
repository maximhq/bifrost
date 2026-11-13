package handlers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// datasetTestLogs is a log store holding a fixed set of logs.
type datasetTestLogs struct {
	logs     map[string]*logstore.Log
	sessions map[string][]string
}

func (l *datasetTestLogs) FindByID(_ context.Context, id string) (*logstore.Log, error) {
	log, ok := l.logs[id]
	if !ok {
		return nil, fmt.Errorf("log %s: %w", id, logstore.ErrNotFound)
	}
	return log, nil
}

func (l *datasetTestLogs) SearchLogs(_ context.Context, filters logstore.SearchFilters, pagination logstore.PaginationOptions) (*logstore.SearchResult, error) {
	result := &logstore.SearchResult{}
	ids := slices.Clone(l.sessions[filters.SessionID])
	if pagination.Order == "desc" { // the log store pages newest first when asked
		slices.Reverse(ids)
	}
	for i := pagination.Offset; i < len(ids) && i < pagination.Offset+pagination.Limit; i++ {
		result.Logs = append(result.Logs, logstore.Log{ID: ids[i]})
	}
	return result, nil
}

func datasetTestLog(id, question, answer string) *logstore.Log {
	return &logstore.Log{
		ID: id,
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(question)}},
		},
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new(answer)}},
	}
}

// openEvalsDatasetsTestStore opens a SQLite config store in a temporary directory and closes
// its connection pool when the test ends, before the directory is removed. Cleanups run last
// in first out, so a listener a test registers afterwards is closed first.
func openEvalsDatasetsTestStore(t *testing.T) configstore.ConfigStore {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "datasets.db")},
	}, &mockLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// newEvalsDatasetsTestAPI serves the dataset routes over a real SQLite config store,
// so the migration, the store, the service and the handler are exercised together.
func newEvalsDatasetsTestAPI(t *testing.T, logs datasets.LogReader) *evalsTestAPI {
	t.Helper()
	store := openEvalsDatasetsTestStore(t)
	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(store, logs)).RegisterRoutes(r)
	return &evalsTestAPI{t: t, router: r}
}

// column returns the ID of a dataset's column by name.
func (a *evalsTestAPI) column(datasetID, name string) string {
	a.t.Helper()
	status, body := a.do("GET", "/api/evals/datasets/"+datasetID, "")
	require.Equal(a.t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, `dataset.columns.#(name=="`+name+`").id`).String()
	require.NotEmpty(a.t, id, "no column named %s", name)
	return id
}

func TestEvalsDatasetsHandler_Lifecycle(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)

	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Support","template":"qa","tags":["golden"]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	require.NotEmpty(t, id)
	assert.Equal(t, int64(2), gjson.GetBytes(body, "dataset.columns.#").Int())
	assert.Equal(t, int64(0), gjson.GetBytes(body, "dataset.head_version").Int())

	status, body = api.do("POST", "/api/evals/datasets", `{"name":"Support"}`)
	assert.Equal(t, fasthttp.StatusConflict, status, "a taken name is a conflict: %s", body)
	status, body = api.do("POST", "/api/evals/datasets", `{"name":"x","template":"nope"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, _ = api.do("GET", "/api/evals/datasets/missing", "")
	assert.Equal(t, fasthttp.StatusNotFound, status)

	// Rows: add by column name, patch one cell, read back.
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"reset password?","expected_output":"use the link"},{"input":"invoice?"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(2), gjson.GetBytes(body, "count").Int())
	rowID := gjson.GetBytes(body, "rows.1.id").String()
	require.NotEmpty(t, rowID)

	status, body = api.do("PATCH", "/api/evals/datasets/"+id+"/rows/"+rowID, `{"cells":{"expected_output":"in billing"}}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("GET", "/api/evals/datasets/"+id+"/rows/"+rowID+"/variables", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "invoice?", gjson.GetBytes(body, "variables.input").String())
	assert.Equal(t, "in billing", gjson.GetBytes(body, "variables.expected_output").String())

	status, body = api.do("GET", "/api/evals/datasets/"+id+"/rows?limit=1", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "rows.#").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "total").Int())
	next := gjson.GetBytes(body, "next_after").Int()
	require.NotZero(t, next)
	status, body = api.do("GET", fmt.Sprintf("/api/evals/datasets/%s/rows?limit=1&after=%d", id, next), "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, rowID, gjson.GetBytes(body, "rows.0.id").String())
	assert.Equal(t, int64(0), gjson.GetBytes(body, "next_after").Int())

	status, body = api.do("GET", "/api/evals/datasets/"+id+"/rows?limit=1&offset=1", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, rowID, gjson.GetBytes(body, "rows.0.id").String(), "offset reads a page by row position")
	status, body = api.do("GET", "/api/evals/datasets/"+id+"/rows?search=invoice", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "total").Int(), "the total counts the rows the search matches")

	// A paste: change cells of existing rows and add a row in one call.
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows/batch",
		fmt.Sprintf(`{"updates":[{"id":%q,"cells":{"input":"invoice location?"}}],"rows":[{"input":"refund?"}]}`, rowID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, rowID, gjson.GetBytes(body, "updated.0.id").String())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "added.#").Int())
	pastedID := gjson.GetBytes(body, "added.0.id").String()
	require.NotEmpty(t, pastedID)
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows/batch", `{}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows/batch", `{"updates":[{"id":"missing","cells":{"input":"x"}}]}`)
	assert.Equal(t, fasthttp.StatusNotFound, status, string(body))
	status, body = api.do("PATCH", "/api/evals/datasets/"+id+"/rows/"+rowID, `{"cells":{"input":"invoice?"}}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows/delete", fmt.Sprintf(`{"row_ids":[%q]}`, pastedID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	// Columns.
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/columns", `{"name":"context","type":"variable"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	contextCol := gjson.GetBytes(body, "column.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/columns", `{"name":"output","type":"variable"}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a variable column cannot shadow a typed variable: %s", body)
	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/columns/order",
		fmt.Sprintf(`{"column_ids":[%q,%q,%q]}`, contextCol, api.column(id, "input"), api.column(id, "expected_output")))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/columns/"+contextCol, `{"name":"docs","type":"variable"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("GET", "/api/evals/datasets/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, "docs", gjson.GetBytes(body, "dataset.columns.0.name").String())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "dataset.row_count").Int())

	// Splits.
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/splits", `{"name":"smoke"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	splitID := gjson.GetBytes(body, "split.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/splits/"+splitID+"/rows", fmt.Sprintf(`{"add":[%q]}`, rowID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "added").Int())
	status, body = api.do("GET", "/api/evals/datasets/"+id+"/rows?split="+splitID, "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, int64(1), gjson.GetBytes(body, "total").Int())
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/splits", `{"name":"smoke"}`)
	assert.Equal(t, fasthttp.StatusConflict, status, string(body))

	// Folders: create, move the dataset in, rename, and delete without losing the dataset.
	status, body = api.do("POST", "/api/evals/datasets/folders", `{"name":"Tickets"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	folderID := gjson.GetBytes(body, "folder.id").String()
	require.NotEmpty(t, folderID)
	status, body = api.do("POST", "/api/evals/datasets/folders", `{"name":"Tickets"}`)
	assert.Equal(t, fasthttp.StatusConflict, status, string(body))
	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/folder", fmt.Sprintf(`{"folder_id":%q}`, folderID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, folderID, gjson.GetBytes(body, "dataset.folder_id").String())
	status, body = api.do("PUT", "/api/evals/datasets/folders/"+folderID, `{"name":"Support tickets"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("GET", "/api/evals/datasets/folders", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "Support tickets", gjson.GetBytes(body, "folders.0.name").String())
	status, body = api.do("POST", "/api/evals/datasets/folders", fmt.Sprintf(`{"name":"Nested","parent_id":%q}`, folderID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	nestedID := gjson.GetBytes(body, "folder.id").String()
	assert.Equal(t, folderID, gjson.GetBytes(body, "folder.parent_id").String())
	status, body = api.do("PUT", "/api/evals/datasets/folders/"+folderID+"/parent", fmt.Sprintf(`{"parent_id":%q}`, nestedID))
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a folder cannot move below itself: %s", body)
	status, body = api.do("PUT", "/api/evals/datasets/folders/"+nestedID+"/parent", `{"parent_id":null}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.False(t, gjson.GetBytes(body, "folder.parent_id").Exists())
	status, body = api.do("DELETE", "/api/evals/datasets/folders/"+nestedID, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("DELETE", "/api/evals/datasets/folders/"+folderID, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("GET", "/api/evals/datasets/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.False(t, gjson.GetBytes(body, "dataset.folder_id").Exists(), "the dataset outlives its folder")
	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/folder", `{"folder_id":null}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	// Listing, duplicate, delete.
	// Listing, duplicate, delete.
	status, body = api.do("GET", "/api/evals/datasets?search=supp&tag=golden", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "total").Int())
	assert.Equal(t, int64(3), gjson.GetBytes(body, "datasets.0.column_count").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "datasets.0.row_count").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "datasets.0.split_count").Int())

	status, body = api.do("POST", "/api/evals/datasets/"+id+"/duplicate", `{"name":"Support v2"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(2), gjson.GetBytes(body, "dataset.row_count").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "dataset.splits.0.row_count").Int())

	status, _ = api.do("DELETE", "/api/evals/datasets/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status)
	status, _ = api.do("GET", "/api/evals/datasets/"+id, "")
	assert.Equal(t, fasthttp.StatusNotFound, status)
}

// failingRowsStore fails every row page after the first, as a database that drops
// partway through an export would.
type failingRowsStore struct{ datasets.Store }

func (f failingRowsStore) ListEvalDatasetRows(ctx context.Context, params configstore.EvalDatasetRowListParams) ([]tables.TableEvalDatasetRow, error) {
	if params.AfterSeq > 0 {
		return nil, errors.New("database went away")
	}
	return f.Store.ListEvalDatasetRows(ctx, params)
}

// An export that fails after rows were written must not end like a finished download.
// The response is chunked, so the client can only tell a broken export from a complete
// one if the terminating chunk is missing.
// A dataset that changed while it was being copied is a conflict: the request fits a
// state the dataset left, and copying again succeeds.
func TestEvalsDatasetsHandler_CopyOfAChangedDatasetIsAConflict(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	sendEvalsError(ctx, fmt.Errorf("copy: %w", datasets.ErrEvalDatasetChangedDuringCopy))
	assert.Equal(t, fasthttp.StatusConflict, ctx.Response.StatusCode(), string(ctx.Response.Body()))
}

func TestEvalsDatasetsHandler_ExportFailureIsNotACompleteDownload(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	setup := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(store, nil)).RegisterRoutes(setup)
	api := &evalsTestAPI{t: t, router: setup}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Broken export","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"a"},{"input":"b"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(failingRowsStore{store}, nil)).RegisterRoutes(r)
	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln)                  //nolint:errcheck
	t.Cleanup(func() { _ = ln.Close() }) // Shutdown would race the request context a finished DB call still watches
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }, ReadTimeout: 5 * time.Second}

	req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI("http://test.local/api/evals/datasets/" + id + "/export")
	err := client.Do(req, resp)
	assert.Error(t, err, "the client sees a broken transfer, not a complete file: status %d body %q", resp.StatusCode(), resp.Body())
}

// A CSV export of a dataset with no columns answers 400 before the stream starts, and a
// JSONL export of it still downloads.
func TestEvalsDatasetsHandler_CSVExportOfADatasetWithNoColumnsIsRefused(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(store, nil)).RegisterRoutes(r)
	api := &evalsTestAPI{t: t, router: r}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"No columns"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	require.Empty(t, gjson.GetBytes(body, "dataset.columns").Array(), string(body))
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	status, body = api.do("GET", "/api/evals/datasets/"+id+"/export?format=csv", "")
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("GET", "/api/evals/datasets/"+id+"/export?format=jsonl", "")
	assert.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "{}\n", string(body), "the one empty row downloads as an empty JSON object line")
}

// datasetReadBackFailingStore fails the reads that follow a committed dataset write: after each
// write it arms failures, and each read-back read fails while any are left.
type datasetReadBackFailingStore struct {
	datasets.Store
	failures int // the reads to fail after each write
	left     int
}

// fail reports whether this read fails, counting it.
func (s *datasetReadBackFailingStore) fail() bool {
	if s.left > 0 {
		s.left--
		return true
	}
	return false
}

// arm makes the reads after a successful write fail.
func (s *datasetReadBackFailingStore) arm(err error) error {
	if err == nil {
		s.left = s.failures
	}
	return err
}

// WithEvalDataset runs the write and arms the failing reads after it.
func (s *datasetReadBackFailingStore) WithEvalDataset(ctx context.Context, id string, fn func(tx configstore.EvalDatasetTx) error) error {
	return s.arm(s.Store.WithEvalDataset(ctx, id, fn))
}

// SetEvalDatasetFolder runs the write and arms the failing reads after it.
func (s *datasetReadBackFailingStore) SetEvalDatasetFolder(ctx context.Context, id string, folderID *string) error {
	return s.arm(s.Store.SetEvalDatasetFolder(ctx, id, folderID))
}

// SetEvalDatasetFolderParent runs the write and arms the failing reads after it.
func (s *datasetReadBackFailingStore) SetEvalDatasetFolderParent(ctx context.Context, id string, parentID *string) error {
	return s.arm(s.Store.SetEvalDatasetFolderParent(ctx, id, parentID))
}

// UpdateEvalDatasetVersion runs the write and arms the failing reads after it.
func (s *datasetReadBackFailingStore) UpdateEvalDatasetVersion(ctx context.Context, id string, number int, name, description string) error {
	return s.arm(s.Store.UpdateEvalDatasetVersion(ctx, id, number, name, description))
}

// CountEvalDatasetRows fails while armed reads are left.
func (s *datasetReadBackFailingStore) CountEvalDatasetRows(ctx context.Context, params configstore.EvalDatasetRowListParams) (int64, error) {
	if s.fail() {
		return 0, errors.New("database went away")
	}
	return s.Store.CountEvalDatasetRows(ctx, params)
}

// ListEvalDatasetFolders fails while armed reads are left.
func (s *datasetReadBackFailingStore) ListEvalDatasetFolders(ctx context.Context) ([]tables.TableEvalDatasetFolder, error) {
	if s.fail() {
		return nil, errors.New("database went away")
	}
	return s.Store.ListEvalDatasetFolders(ctx)
}

// GetEvalDatasetVersion fails while armed reads are left.
func (s *datasetReadBackFailingStore) GetEvalDatasetVersion(ctx context.Context, id string, number int) (*tables.TableEvalDatasetVersion, error) {
	if s.fail() {
		return nil, errors.New("database went away")
	}
	return s.Store.GetEvalDatasetVersion(ctx, id, number)
}

// newReadBackTestAPI serves the datasets routes over a store whose read after each write
// fails the given number of times, with a dataset, a saved version 1 and a folder.
func newReadBackTestAPI(t *testing.T, failures int) (api *evalsTestAPI, datasetID, folderID string, stored configstore.ConfigStore) {
	t.Helper()
	store := openEvalsDatasetsTestStore(t)
	failing := &datasetReadBackFailingStore{Store: store}
	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(failing, nil)).RegisterRoutes(r)
	api = &evalsTestAPI{t: t, router: r}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Read back","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID = gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"a"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/versions", `{"name":"first"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", "/api/evals/datasets/folders", `{"name":"destination"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	folderID = gjson.GetBytes(body, "folder.id").String()
	failing.failures = failures
	return api, datasetID, folderID, store
}

// A dataset write whose read-back fails in the service and again on the handler's first read
// reads it a third time and answers with the saved row, for every write that answers with what
// it wrote. The service's read consumes the first failure, so the handler's own retry is what
// the second one exercises.
func TestEvalsDatasetsHandler_WritesRetryAReadBackThatFailsTwice(t *testing.T) {
	api, id, folder, _ := newReadBackTestAPI(t, 2)
	status, body := api.do("PUT", "/api/evals/datasets/"+id, `{"name":"Renamed"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "Renamed", gjson.GetBytes(body, "dataset.name").String())

	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/folder", `{"folder_id":"`+folder+`"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, folder, gjson.GetBytes(body, "dataset.folder_id").String())

	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/versions/1", `{"name":"golden","description":"kept"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "golden", gjson.GetBytes(body, "version.name").String())

	status, body = api.do("POST", "/api/evals/datasets/folders", `{"name":"parent"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	parent := gjson.GetBytes(body, "folder.id").String()
	status, body = api.do("PUT", "/api/evals/datasets/folders/"+folder+"/parent", `{"parent_id":"`+parent+`"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, parent, gjson.GetBytes(body, "folder.parent_id").String())
}

// A dataset write whose read-back keeps failing answers that it was saved but not loaded,
// and the change stands.
func TestEvalsDatasetsHandler_UpdateThatCannotBeReadBackAnswersSavedNotApplied(t *testing.T) {
	api, id, _, store := newReadBackTestAPI(t, 1<<30)
	status, body := api.do("PUT", "/api/evals/datasets/"+id, `{"name":"Renamed"}`)
	require.Equal(t, fasthttp.StatusInternalServerError, status, string(body))
	assert.Equal(t, SavedNotAppliedCode, gjson.GetBytes(body, "error.code").String(), string(body))
	saved, err := store.GetEvalDataset(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", saved.Name, "the committed rename is not rolled back")
}

// A move whose body is the JSON value null is refused, and only an object with a null
// destination moves an item to the top level.
func TestEvalsDatasetsHandler_MoveRefusesANullBody(t *testing.T) {
	api, id, folder, store := newReadBackTestAPI(t, 0)
	status, body := api.do("PUT", "/api/evals/datasets/"+id+"/folder", `{"folder_id":"`+folder+`"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/folder", `null`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	stored, err := store.GetEvalDataset(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, stored.FolderID, "the dataset keeps its folder")
	assert.Equal(t, folder, *stored.FolderID)

	status, body = api.do("PUT", "/api/evals/datasets/"+id+"/folder", `{"folder_id":null}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	stored, err = store.GetEvalDataset(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, stored.FolderID, "an explicit null moves the dataset to the top level")
}

// An export of a split the dataset does not have answers the documented JSON 404 before
// the stream starts, not a 200 whose transfer then breaks.
func TestEvalsDatasetsHandler_ExportOfAnUnknownSplitIsNotFound(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(store, nil)).RegisterRoutes(r)
	api := &evalsTestAPI{t: t, router: r}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Split export","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"a"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/splits", `{"name":"empty"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	emptySplit := gjson.GetBytes(body, "split.id").String()
	require.NotEmpty(t, emptySplit, string(body))

	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln)                  //nolint:errcheck
	t.Cleanup(func() { _ = ln.Close() }) // Shutdown would race the request context a finished DB call still watches
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }, ReadTimeout: 5 * time.Second}
	get := func(split string) (int, []byte, error) {
		req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI("http://test.local/api/evals/datasets/" + id + "/export?split=" + split)
		err := client.Do(req, resp)
		return resp.StatusCode(), slices.Clone(resp.Body()), err
	}

	status, body, err := get("unknown")
	require.NoError(t, err, "the answer is a complete response, not a broken transfer")
	assert.Equal(t, fasthttp.StatusNotFound, status, string(body))
	assert.True(t, gjson.ValidBytes(body), "the error is JSON: %q", body)

	status, body, err = get(emptySplit)
	require.NoError(t, err)
	assert.Equal(t, fasthttp.StatusOK, status, "a valid empty split still exports: %s", body)
}

// blockingRowsStore holds every row page after the first until the export's context ends,
// and then reports it.
type blockingRowsStore struct {
	datasets.Store
	waiting chan struct{}
	stopped chan struct{}
}

func (b blockingRowsStore) ListEvalDatasetRows(ctx context.Context, params configstore.EvalDatasetRowListParams) ([]tables.TableEvalDatasetRow, error) {
	if params.AfterSeq > 0 {
		close(b.waiting)
		<-ctx.Done()
		close(b.stopped)
		return nil, ctx.Err()
	}
	return b.Store.ListEvalDatasetRows(ctx, params)
}

// Closing the response body, as fasthttp does when the client goes away mid-download, stops the
// export right away instead of leaving it to run until its next write.
func TestEvalsDatasetsHandler_ExportStopsWhenTheBodyCloses(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	setup := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(store, nil)).RegisterRoutes(setup)
	api := &evalsTestAPI{t: t, router: setup}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Abandoned export","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"a"},{"input":"b"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	blocking := blockingRowsStore{Store: store, waiting: make(chan struct{}), stopped: make(chan struct{})}
	r := router.New()
	mustEvalsDatasetsHandler(t, datasets.NewService(blocking, nil)).RegisterRoutes(r)
	var req fasthttp.Request
	req.SetRequestURI("/api/evals/datasets/" + id + "/export")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	r.Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.NotNil(t, ctx.Response.BodyStream())
	select {
	case <-blocking.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the export never asked for its second page")
	}
	require.NoError(t, ctx.Response.CloseBodyStream())
	select {
	case <-blocking.stopped:
	case <-time.After(time.Second):
		t.Fatal("the export kept running after its response body was closed")
	}
}

func TestEvalsDatasetsHandler_ImportExportAndVersions(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Imported","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	base := "/api/evals/datasets/" + id

	status, body = api.do("POST", base+"/versions", "")
	assert.Equal(t, fasthttp.StatusConflict, status, "nothing to save yet: %s", body)

	file := "input,expected_output,persona\n\"hello, world\",hi,admin\nsecond,,guest\n"
	status, body = api.do("POST", base+"/import/preview", file)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "persona", gjson.GetBytes(body, "header.2").String())
	assert.Equal(t, api.column(id, "input"), gjson.GetBytes(body, "mapping.0").String())
	assert.Equal(t, "", gjson.GetBytes(body, "mapping.2").String())

	// An explicit mapping travels as a query parameter; the body is the file.
	mapping := fmt.Sprintf(`[{"index":0,"column_id":%q},{"index":1,"column_id":%q},{"index":2,"name":"persona","type":"variable"}]`,
		api.column(id, "input"), api.column(id, "expected_output"))
	status, body = api.do("POST", base+"/import?mapping="+url.QueryEscape(mapping), file)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(2), gjson.GetBytes(body, "rows_added").Int())
	assert.Equal(t, "persona", gjson.GetBytes(body, "columns_created.0").String())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "version").Int(), "an import saves a version")

	status, body = api.do("POST", base+"/import", "input,expected_output\n")
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a file with no rows: %s", body)

	status, body = api.do("GET", base+"/export", "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, file, string(body), "the export is the file that was imported")
	status, body = api.do("GET", base+"/export?format=jsonl", "")
	require.Equal(t, fasthttp.StatusOK, status)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 2)
	assert.JSONEq(t, `{"input":"hello, world","expected_output":"hi","persona":"admin"}`, lines[0])
	status, _ = api.do("GET", base+"/export?format=xlsx", "")
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	status, _ = api.do("GET", base+"/export?version=7", "")
	assert.Equal(t, fasthttp.StatusNotFound, status, "an unknown version is a 404, not an empty file")

	// Edit, compare the draft, save, restore.
	status, body = api.do("GET", base+"/rows", "")
	require.Equal(t, fasthttp.StatusOK, status)
	rowID := gjson.GetBytes(body, "rows.0.id").String()
	status, body = api.do("POST", base+"/rows/delete", fmt.Sprintf(`{"row_ids":[%q]}`, rowID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "deleted").Int())

	status, body = api.do("GET", base+"/versions/draft/diff", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "from").Int())
	assert.Equal(t, "removed", gjson.GetBytes(body, "rows.0.change").String())

	status, body = api.do("POST", base+"/versions", `{"name":"trimmed","description":"dropped the greeting"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(2), gjson.GetBytes(body, "version.number").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "version.rows_removed").Int())

	status, body = api.do("GET", base+"/rows?version=1", "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, int64(2), gjson.GetBytes(body, "total").Int(), "version 1 still has both rows")

	status, body = api.do("GET", base+"/versions/2/diff?against=1", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "rows.#").Int())
	status, _ = api.do("GET", base+"/versions/1/diff?against=2", "")
	assert.Equal(t, fasthttp.StatusBadRequest, status)

	status, body = api.do("PUT", base+"/versions/1", `{"name":"baseline"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", base+"/versions/1/restore", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(3), gjson.GetBytes(body, "version.number").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "version.restored_from").Int())

	status, body = api.do("GET", base+"/versions", "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, int64(3), gjson.GetBytes(body, "versions.#").Int())
	assert.Equal(t, "baseline", gjson.GetBytes(body, "versions.2.name").String())

	status, body = api.do("DELETE", base+"/versions/3", "")
	assert.Equal(t, fasthttp.StatusConflict, status, "the latest version stays: %s", body)
	status, _ = api.do("DELETE", base+"/versions/2", "")
	require.Equal(t, fasthttp.StatusOK, status)
	status, _ = api.do("GET", base+"/versions/2", "")
	assert.Equal(t, fasthttp.StatusNotFound, status)

	// A version cap removes the oldest versions.
	status, body = api.do("PUT", base, `{"name":"Imported","max_versions":1}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("GET", base+"/versions", "")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, int64(1), gjson.GetBytes(body, "versions.#").Int())
	status, body = api.do("PUT", base, `{"name":"Imported","max_versions":0}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
}

func TestEvalsDatasetsHandler_RowsFromLogsAndSessions(t *testing.T) {
	without := newEvalsDatasetsTestAPI(t, nil)
	status, body := without.do("POST", "/api/evals/datasets", `{"name":"No logs","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = without.do("POST", "/api/evals/datasets/"+gjson.GetBytes(body, "dataset.id").String()+"/rows/from-logs", `{"log_ids":["a"]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, "no log store: %s", body)

	logs := &datasetTestLogs{
		logs: map[string]*logstore.Log{
			"log-1": datasetTestLog("log-1", "weather?", "Sunny."),
			"log-2": datasetTestLog("log-2", "and tomorrow?", "Rain."),
			"empty": {ID: "empty"},
		},
		sessions: map[string][]string{"sess-1": {"log-1", "log-2"}},
	}
	api := newEvalsDatasetsTestAPI(t, logs)
	status, body = api.do("POST", "/api/evals/datasets", `{"name":"Curated","columns":[{"name":"input","type":"input"},{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	base := "/api/evals/datasets/" + id

	status, body = api.do("POST", base+"/rows/from-logs", `{"log_ids":["log-1","empty","gone"]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "rows_added").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "skipped.#").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "version").Int())

	status, body = api.do("POST", base+"/rows/from-sessions", `{"session_ids":["sess-1","sess-none"]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "rows_added").Int())
	assert.Equal(t, "sess-none", gjson.GetBytes(body, "skipped.0.id").String())

	status, body = api.do("GET", base+"/rows", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Equal(t, int64(2), gjson.GetBytes(body, "total").Int())
	sessionRow := gjson.GetBytes(body, "rows.1.id").String()
	status, body = api.do("GET", base+"/rows/"+sessionRow+"/variables", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "weather?", gjson.GetBytes(body, "variables.input").String())
	assert.Equal(t, "Rain.", gjson.GetBytes(body, "variables.output").String())
	session := gjson.GetBytes(body, "variables.session").String()
	assert.Equal(t, int64(2), gjson.Get(session, "#").Int())
	assert.Equal(t, "and tomorrow?", gjson.Get(session, "1.request").String())
}

func TestEvalsDatasetsHandler_Files(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Vision","template":"qa","columns":[{"name":"image","type":"file"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()

	// call sends a request with a content type and returns the whole response.
	call := func(method, path, contentType string, payload []byte) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.Header.SetMethod(method)
		req.SetRequestURI(path)
		if contentType != "" {
			req.Header.SetContentType(contentType)
		}
		req.SetBody(payload)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		api.router.Handler(ctx)
		return ctx
	}

	missingName := call("POST", "/api/evals/datasets/"+id+"/files", "image/png", []byte("png bytes"))
	assert.Equal(t, fasthttp.StatusBadRequest, missingName.Response.StatusCode())
	uploaded := call("POST", "/api/evals/datasets/"+id+"/files?name="+url.QueryEscape("cat photo.png"), "image/png", []byte("png bytes"))
	require.Equal(t, fasthttp.StatusOK, uploaded.Response.StatusCode(), string(uploaded.Response.Body()))
	fileID := gjson.GetBytes(uploaded.Response.Body(), "file.id").String()
	require.NotEmpty(t, fileID)
	assert.Equal(t, "cat photo.png", gjson.GetBytes(uploaded.Response.Body(), "file.name").String())
	fileURL := gjson.GetBytes(uploaded.Response.Body(), "file.url").String()
	assert.Equal(t, "/api/evals/datasets/"+id+"/files/"+fileID, fileURL)

	// An image is served to be shown in place, with the type it was uploaded as.
	served := call("GET", fileURL, "", nil)
	require.Equal(t, fasthttp.StatusOK, served.Response.StatusCode())
	assert.Equal(t, "png bytes", string(served.Response.Body()))
	assert.Equal(t, "image/png", string(served.Response.Header.ContentType()))
	assert.Equal(t, "nosniff", string(served.Response.Header.Peek("X-Content-Type-Options")))
	assert.Contains(t, string(served.Response.Header.Peek("Content-Disposition")), "inline")
	// A stored copy is never reused without asking the server, which checks dataset access.
	assert.Equal(t, "private, no-cache", string(served.Response.Header.Peek("Cache-Control")))

	// Anything a browser could run is served as a download, never as a page of this origin.
	page := call("POST", "/api/evals/datasets/"+id+"/files?name=x.html", "text/html", []byte("<script>alert(1)</script>"))
	require.Equal(t, fasthttp.StatusOK, page.Response.StatusCode())
	pageServed := call("GET", gjson.GetBytes(page.Response.Body(), "file.url").String(), "", nil)
	assert.Contains(t, string(pageServed.Response.Header.Peek("Content-Disposition")), "attachment")
	assert.Equal(t, "application/octet-stream", string(pageServed.Response.Header.ContentType()))
	assert.Contains(t, string(pageServed.Response.Header.Peek("Content-Security-Policy")), "sandbox")

	assert.Equal(t, fasthttp.StatusNotFound, call("GET", "/api/evals/datasets/"+id+"/files/missing", "", nil).Response.StatusCode())

	// The file goes into a row's file cell, and comes back as a list.
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows",
		fmt.Sprintf(`{"rows":[{"input":"what is this","image":"[{\"id\":\"%s\",\"name\":\"cat photo.png\",\"content_type\":\"image/png\"}]"},{"image":"https://example.com/dog.png"}]}`, fileID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	second := gjson.Parse(gjson.GetBytes(body, "rows.1.cells."+api.column(id, "image")).String())
	assert.Equal(t, "dog.png", second.Get("0.name").String())
	status, body = api.do("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"image":"not a url"}]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
}

// mustEvalsDatasetsHandler builds the dataset handler and fails the test on an error.
func mustEvalsDatasetsHandler(t *testing.T, service *datasets.Service) *EvalsDatasetsHandler {
	t.Helper()
	h, err := NewEvalsDatasetsHandler(service)
	require.NoError(t, err)
	return h
}

// A CSV import or preview sent as a multipart form is refused before any read: the
// gateway leaves a multipart body unread for its handler, so an import would hold the
// dataset's write transaction open while the client sends it.
func TestEvalsDatasetsHandler_ImportRefusesAMultipartBody(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Multipart","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	form := "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.csv\"\r\nContent-Type: text/csv\r\n\r\ninput\nhello\r\n--b--\r\n"
	for _, path := range []string{"/api/evals/datasets/" + id + "/import", "/api/evals/datasets/" + id + "/import/preview"} {
		var req fasthttp.Request
		req.Header.SetMethod("POST")
		req.SetRequestURI(path)
		req.Header.SetContentType("multipart/form-data; boundary=b")
		req.SetBodyString(form)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		api.router.Handler(ctx)
		assert.Equal(t, fasthttp.StatusUnsupportedMediaType, ctx.Response.StatusCode(), "%s: %s", path, ctx.Response.Body())
	}
	status, body = api.do("GET", "/api/evals/datasets/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Zero(t, gjson.GetBytes(body, "dataset.row_count").Int(), "nothing was imported")
}

// A file upload sent as a multipart form is refused before the body is read, and nothing
// is stored.
func TestEvalsDatasetsHandler_UploadRefusesAMultipartBody(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Multipart files","template":"qa","columns":[{"name":"image","type":"file"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.SetRequestURI("/api/evals/datasets/" + id + "/files?name=a.png")
	req.Header.SetContentType("multipart/form-data; boundary=b")
	req.SetBodyString("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.png\"\r\n\r\npng\r\n--b--\r\n")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	api.router.Handler(ctx)
	assert.Equal(t, fasthttp.StatusUnsupportedMediaType, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Empty(t, gjson.GetBytes(ctx.Response.Body(), "file.id").String())
}

// A multipart form is refused whatever the case of its media type or the state of its
// parameters, on every route that reads a body as a file or CSV.
func TestEvalsDatasetsHandler_RefusesAMultipartBodyWithAMixedCaseMediaType(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Mixed case","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()
	for _, contentType := range []string{"Multipart/Form-Data; boundary=b", "multipart/form-data; boundary=a; boundary=b", " MULTIPART/form-data ;boundary=b"} {
		for _, path := range []string{"/api/evals/datasets/" + id + "/files?name=a.png", "/api/evals/datasets/" + id + "/import", "/api/evals/datasets/" + id + "/import/preview"} {
			var req fasthttp.Request
			req.Header.SetMethod("POST")
			req.SetRequestURI(path)
			req.Header.SetContentType(contentType)
			req.SetBodyString("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.csv\"\r\n\r\ninput\nhello\r\n--b--\r\n")
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, nil, nil)
			api.router.Handler(ctx)
			assert.Equal(t, fasthttp.StatusUnsupportedMediaType, ctx.Response.StatusCode(), "%q %s: %s", contentType, path, ctx.Response.Body())
		}
	}
}

func TestEvalsDatasetsHandler_RefusesAMissingService(t *testing.T) {
	h, err := NewEvalsDatasetsHandler(nil)
	require.ErrorIs(t, err, ErrMissingDependency)
	assert.Nil(t, h)
}

// Every write the dataset API commits records an audit change, named for what it did.
func TestEvalsDatasetsHandler_RecordsEveryWrite(t *testing.T) {
	api := newEvalsDatasetsTestAPI(t, nil)
	call := func(method, path, body string) *fasthttp.RequestCtx {
		t.Helper()
		var req fasthttp.Request
		req.Header.SetMethod(method)
		req.SetRequestURI(path)
		if body != "" {
			req.Header.SetContentType("application/json")
			req.SetBodyString(body)
		}
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		api.router.Handler(ctx)
		require.Less(t, ctx.Response.StatusCode(), 300, "%s %s: %s", method, path, ctx.Response.Body())
		return ctx
	}
	recorded := func(ctx *fasthttp.RequestCtx, event string) {
		t.Helper()
		requireSingleAuditChange(t, ctx, event)
	}

	created := call("POST", "/api/evals/datasets", `{"name":"Audited","template":"qa"}`)
	recorded(created, "dataset.created")
	id := gjson.GetBytes(created.Response.Body(), "dataset.id").String()
	folderCreated := call("POST", "/api/evals/datasets/folders", `{"name":"Audit folder"}`)
	recorded(folderCreated, "dataset_folder.created")
	folder := gjson.GetBytes(folderCreated.Response.Body(), "folder.id").String()
	childCreated := call("POST", "/api/evals/datasets/folders", `{"name":"Audit child"}`)
	recorded(childCreated, "dataset_folder.created")
	child := gjson.GetBytes(childCreated.Response.Body(), "folder.id").String()
	recorded(call("PUT", "/api/evals/datasets/"+id+"/folder", `{"folder_id":"`+folder+`"}`), "dataset.moved")
	recorded(call("PUT", "/api/evals/datasets/folders/"+child+"/parent", `{"parent_id":"`+folder+`"}`), "dataset_folder.moved")

	column := call("POST", "/api/evals/datasets/"+id+"/columns", `{"name":"notes","type":"variable"}`)
	recorded(column, "dataset.column_added")
	columnID := gjson.GetBytes(column.Response.Body(), "column.id").String()
	recorded(call("PUT", "/api/evals/datasets/"+id+"/columns/"+columnID, `{"name":"remarks","type":"variable"}`), "dataset.column_updated")
	order := fmt.Sprintf(`{"column_ids":["%s","%s","%s"]}`, columnID, api.column(id, "input"), api.column(id, "expected_output"))
	recorded(call("PUT", "/api/evals/datasets/"+id+"/columns/order", order), "dataset.columns_reordered")
	recorded(call("DELETE", "/api/evals/datasets/"+id+"/columns/"+columnID, ""), "dataset.column_deleted")

	rows := call("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"a"},{"input":"b"}]}`)
	recorded(rows, "dataset.rows_added")
	rowID := gjson.GetBytes(rows.Response.Body(), "rows.0.id").String()
	// A cell can hold a credential or a prompt: the row event names what changed, not the text.
	rowUpdated := requireSingleAuditChange(t, call("PATCH", "/api/evals/datasets/"+id+"/rows/"+rowID, `{"cells":{"input":"cell-text-kept-out"}}`), "dataset.row_updated")
	requireNoSecret(t, rowUpdated, "cell-text-kept-out")
	recorded(call("POST", "/api/evals/datasets/"+id+"/rows/batch", `{"updates":[{"id":"`+rowID+`","cells":{"input":"d"}}]}`), "dataset.rows_edited")

	split := call("POST", "/api/evals/datasets/"+id+"/splits", `{"name":"train"}`)
	recorded(split, "dataset.split_created")
	splitID := gjson.GetBytes(split.Response.Body(), "split.id").String()
	recorded(call("PUT", "/api/evals/datasets/"+id+"/splits/"+splitID, `{"name":"training"}`), "dataset.split_updated")
	recorded(call("POST", "/api/evals/datasets/"+id+"/splits/"+splitID+"/rows", `{"add":["`+rowID+`"]}`), "dataset.split_rows_changed")
	recorded(call("DELETE", "/api/evals/datasets/"+id+"/splits/"+splitID, ""), "dataset.split_deleted")
	recorded(call("POST", "/api/evals/datasets/"+id+"/rows/delete", `{"row_ids":["`+rowID+`"]}`), "dataset.rows_deleted")

	recorded(call("POST", "/api/evals/datasets/"+id+"/versions", `{"name":"v1"}`), "dataset.version_saved")
	recorded(call("PUT", "/api/evals/datasets/"+id+"/versions/1", `{"name":"first"}`), "dataset.version_updated")

	// Restoring the head with nothing waiting in the draft changes nothing, so it records nothing.
	assert.Empty(t, auditChanges(t, call("POST", "/api/evals/datasets/"+id+"/versions/1/restore", "")))
	call("POST", "/api/evals/datasets/"+id+"/rows", `{"rows":[{"input":"later"}]}`)
	recorded(call("POST", "/api/evals/datasets/"+id+"/versions/1/restore", ""), "dataset.version_restored")

	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.SetRequestURI("/api/evals/datasets/" + id + "/files?name=a.txt")
	req.Header.SetContentType("text/plain")
	req.SetBodyString("hello")
	upload := &fasthttp.RequestCtx{}
	upload.Init(&req, nil, nil)
	api.router.Handler(upload)
	require.Equal(t, fasthttp.StatusOK, upload.Response.StatusCode(), string(upload.Response.Body()))
	recorded(upload, "dataset.file_uploaded")
}

// datasetTestSpans is a trace store holding a fixed set of spans, keyed project/trace/span.
type datasetTestSpans map[string]*logstore.TraceSpan

func (s datasetTestSpans) FindTraceSpans(_ context.Context, projectID string, keys []logstore.TraceSpanKey) ([]*logstore.TraceSpan, error) {
	var found []*logstore.TraceSpan
	for _, key := range keys {
		if span, ok := s[projectID+"/"+key.TraceID+"/"+key.SpanID]; ok {
			found = append(found, span)
		}
	}
	return found, nil
}

// Rows curated from trace spans record their audit change like rows from logs and sessions.
func TestEvalsDatasetsHandler_RecordsRowsAddedFromSpans(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	service := datasets.NewService(store, nil)
	service.SetSpanReader(datasetTestSpans{"p1/t1/s1": {ProjectID: "p1", TraceID: "t1", SpanID: "s1", Kind: logstore.TraceSpanKindTask, Input: "q", Output: "a"}})
	r := router.New()
	mustEvalsDatasetsHandler(t, service).RegisterRoutes(r)
	api := &evalsTestAPI{t: t, router: r}
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"From spans","template":"qa"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "dataset.id").String()

	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.SetRequestURI("/api/evals/datasets/" + id + "/rows/from-spans")
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"spans":[{"project_id":"p1","trace_id":"t1","span_id":"s1"}]}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	r.Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, int64(1), gjson.GetBytes(ctx.Response.Body(), "rows_added").Int(), string(ctx.Response.Body()))
	requireSingleAuditChange(t, ctx, "dataset.rows_added_from_spans")
}

// copyFailingStore fails every source row page and refuses to delete a dataset, so a copy
// fails and its destination cannot be removed.
type copyFailingStore struct {
	datasets.Store
	keep bool
}

// ListEvalDatasetRows fails, as a store whose row read broke mid-copy would.
func (s copyFailingStore) ListEvalDatasetRows(context.Context, configstore.EvalDatasetRowListParams) ([]tables.TableEvalDatasetRow, error) {
	return nil, errors.New("row page failed")
}

// DeleteEvalDataset fails when keep is set, leaving the half-built copy in place.
func (s copyFailingStore) DeleteEvalDataset(ctx context.Context, id string) ([]string, error) {
	if s.keep {
		return nil, errors.New("delete failed")
	}
	return s.Store.DeleteEvalDataset(ctx, id)
}

// A failed duplicate records the create of a destination it could not remove, and records
// nothing when the cleanup removed it.
func TestEvalsDatasetsHandler_RecordsACopyItCouldNotRemove(t *testing.T) {
	store := openEvalsDatasetsTestStore(t)
	seed := datasets.NewService(store, nil)
	source, err := seed.Create(context.Background(), datasets.DatasetInput{Name: "source", Template: "qa"})
	require.NoError(t, err)
	duplicate := func(keep bool, name string) *fasthttp.RequestCtx {
		r := router.New()
		mustEvalsDatasetsHandler(t, datasets.NewService(copyFailingStore{Store: store, keep: keep}, nil)).RegisterRoutes(r)
		var req fasthttp.Request
		req.Header.SetMethod("POST")
		req.SetRequestURI("/api/evals/datasets/" + source.ID + "/duplicate")
		req.Header.SetContentType("application/json")
		req.SetBodyString(`{"name":"` + name + `"}`)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		r.Handler(ctx)
		return ctx
	}

	stuck := duplicate(true, "stuck copy")
	assert.Equal(t, fasthttp.StatusInternalServerError, stuck.Response.StatusCode())
	change := requireSingleAuditChange(t, stuck, "dataset.created")
	assert.Equal(t, "stuck copy", change.TargetName)

	removed := duplicate(false, "removed copy")
	assert.Equal(t, fasthttp.StatusInternalServerError, removed.Response.StatusCode())
	assert.Empty(t, auditChanges(t, removed), "a removed copy was never saved")
}
