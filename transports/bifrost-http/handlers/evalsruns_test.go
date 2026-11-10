package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/evals/runs"
	"github.com/maximhq/bifrost/framework/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// newEvalsRunsTestAPI serves the run, dataset and evaluator routes over a real SQLite
// config store and an in-memory queue, so a run goes through the migration, the
// store, the runner, the service and the handler together.
func newEvalsRunsTestAPI(t *testing.T) *evalsTestAPI {
	api, _ := newEvalsRunsTestAPIWithStore(t)
	return api
}

// newEvalsRunsTestAPIWithStore is newEvalsRunsTestAPI that also returns the run options
// it built, so a test can serve the same store through a second service.
func newEvalsRunsTestAPIWithStore(t *testing.T) (*evalsTestAPI, runs.Options) {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "runs.db")},
	}, &mockLogger{})
	require.NoError(t, err)

	engine := evals.NewEngine(evals.EngineOptions{})
	evals.RegisterProgrammaticEvaluator(engine, evals.ProgrammaticOptions{})
	datasetService := datasets.NewService(store, nil)
	evaluatorService := evals.NewService(store, engine, nil)
	opts := runs.Options{Store: store, Datasets: datasetService, Evaluators: evaluatorService, Engine: engine}
	runService := runs.NewService(opts)

	q, err := queue.NewQueue(ctx, &queue.Config{Enabled: true, Type: queue.QueueTypeMemory}, queue.Dependencies{}, nil)
	require.NoError(t, err)
	runner := evals.NewRunner(q, engine, func(context.Context) ([]evals.EvalKey, error) { return nil, nil },
		runs.NewJobStore(evals.NewExecutionJobStore(store), runService), evals.RunnerOptions{PollInterval: 2 * time.Millisecond})
	require.NoError(t, runner.Start(ctx))
	runService.SetRunner(runner)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = runner.Close(closeCtx)
		_ = q.Close(closeCtx)
	})

	r := router.New()
	evalsHandler, err := NewEvalsHandler(evaluatorService)
	require.NoError(t, err)
	evalsHandler.RegisterRoutes(r)
	mustEvalsDatasetsHandler(t, datasetService).RegisterRoutes(r)
	runsHandler, err := NewEvalsRunsHandler(runService)
	require.NoError(t, err)
	runsHandler.RegisterRoutes(r)
	return &evalsTestAPI{t: t, router: r}, opts
}

// A gateway with no evaluation queue has no runner: starting a run, rerunning one and adding
// evaluators to one answer 422, as the spec declares for the three operations.
func TestEvalsRunsHandler_NoRunnerIs422(t *testing.T) {
	api, opts := newEvalsRunsTestAPIWithStore(t)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	run := fmt.Sprintf(`{"name":"Baseline","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID)
	status, body = api.do("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(id, "completed")

	// The same store, served by a service that was never given a runner.
	r := router.New()
	bareHandler, err := NewEvalsRunsHandler(runs.NewService(opts))
	require.NoError(t, err)
	bareHandler.RegisterRoutes(r)
	bare := &evalsTestAPI{t: t, router: r}
	status, body = bare.do("POST", "/api/evals/runs", run)
	assert.Equal(t, fasthttp.StatusUnprocessableEntity, status, string(body))
	status, body = bare.do("POST", "/api/evals/runs/"+id+"/rerun", `{"scope":"all"}`)
	assert.Equal(t, fasthttp.StatusUnprocessableEntity, status, string(body))
	status, body = bare.do("POST", "/api/evals/runs/"+id+"/evaluators", fmt.Sprintf(`{"evaluators":[{"id":%q}]}`, evaluatorID))
	assert.Equal(t, fasthttp.StatusUnprocessableEntity, status, string(body))
}

// rejectingRunner is a runner whose queue refuses every job.
type rejectingRunner struct{ runs.Runner }

func (rejectingRunner) Submit(context.Context, *evals.Job) error {
	return errors.New("the queue refused the job")
}

// holdingRunner is a runner whose queue takes every job and never runs it.
type holdingRunner struct{ runs.Runner }

func (holdingRunner) Submit(context.Context, *evals.Job) error { return nil }

// doAudited is do that also returns the audit changes the handler recorded.
func (a *evalsTestAPI) doAudited(method, path, body string) (int, []byte, []configstore.AuditChange) {
	a.t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.SetRequestURI(path)
	if body != "" {
		req.SetBodyString(body)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	a.router.Handler(ctx)
	return ctx.Response.StatusCode(), append([]byte(nil), ctx.Response.Body()...), auditChanges(a.t, ctx)
}

// A run is recorded once it is stored, also when a later step of the request fails, and
// a rename of a run is recorded too.
func TestEvalsRunsHandler_RecordsStoredRuns(t *testing.T) {
	api, opts := newEvalsRunsTestAPIWithStore(t)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	run := fmt.Sprintf(`{"name":"Baseline","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID)

	status, body, changes := api.doAudited("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "run.id").String()
	require.Len(t, changes, 2, "the draft's automatic version save and the run are both recorded")
	assert.Equal(t, "dataset.version_saved", changes[0].EventName)
	assert.Equal(t, datasetID, changes[0].TargetID)
	assert.Equal(t, "eval_run.created", changes[1].EventName)
	api.awaitRun(id, "completed")

	status, body, changes = api.doAudited("PUT", "/api/evals/runs/"+id, `{"name":"Baseline v2","tags":["keep"]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Len(t, changes, 1, "the rename is recorded")
	assert.Equal(t, "eval_run.updated", changes[0].EventName)
	assert.Equal(t, id, changes[0].TargetID)
	assert.Equal(t, "Baseline v2", changes[0].TargetName)

	// A rerun and an evaluator added to the run are state changes too, and each is recorded.
	status, body, changes = api.doAudited("POST", "/api/evals/runs/"+id+"/rerun", `{"scope":"all"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Len(t, changes, 1, "the rerun is recorded")
	assert.Equal(t, "eval_run.rerun", changes[0].EventName)
	assert.Equal(t, id, changes[0].TargetID)
	api.awaitRun(id, "completed")
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"second match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	secondID := gjson.GetBytes(body, "evaluator.id").String()
	status, body = api.do("POST", "/api/evals/runs/"+id+"/evaluators", fmt.Sprintf(`{"evaluators":[{"id":%q,"versoin":1}]}`, secondID))
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a misspelled key is refused, not read as the latest version: %s", string(body))
	status, body = api.do("GET", "/api/evals/runs/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "run.evaluators.#").Int(), "the refused request added nothing")
	status, body, changes = api.doAudited("POST", "/api/evals/runs/"+id+"/evaluators", fmt.Sprintf(`{"evaluators":[{"id":%q}]}`, secondID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Len(t, changes, 1, "the added evaluator is recorded")
	assert.Equal(t, "eval_run.updated", changes[0].EventName)
	assert.Equal(t, id, changes[0].TargetID)

	// A reviewer's score is a state change of the run and is recorded.
	status, body = api.do("POST", "/api/evals/evaluators", `{"name":"tone","type":"human","config":{"evaluation_type":"yes_no"}}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	humanID := gjson.GetBytes(body, "evaluator.id").String()
	status, body = api.do("POST", "/api/evals/runs", fmt.Sprintf(`{"name":"Reviewed","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, humanID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	reviewedID := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(reviewedID, "completed")
	status, body = api.do("GET", "/api/evals/runs/"+reviewedID+"/entries", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	entryID := gjson.GetBytes(body, "entries.0.id").String()
	require.NotEmpty(t, entryID, string(body))
	status, body, changes = api.doAudited("PUT", "/api/evals/runs/"+reviewedID+"/entries/"+entryID+"/results/"+humanID, `{"score":true}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Len(t, changes, 1, "the review is recorded")
	assert.Equal(t, "eval_run.updated", changes[0].EventName)
	assert.Equal(t, reviewedID, changes[0].TargetID)

	// A service whose queue refuses the plan stores the run, fails it and answers the error:
	// the stored run is still recorded.
	refusing := runs.NewService(opts)
	refusing.SetRunner(rejectingRunner{})
	r := router.New()
	refusingHandler, err := NewEvalsRunsHandler(refusing)
	require.NoError(t, err)
	refusingHandler.RegisterRoutes(r)
	refused := &evalsTestAPI{t: t, router: r}
	status, body, changes = refused.doAudited("POST", "/api/evals/runs", run)
	assert.Equal(t, fasthttp.StatusInternalServerError, status, string(body))
	require.Len(t, changes, 1, "the stored run is recorded: %s", body)
	assert.Equal(t, "eval_run.created", changes[0].EventName)
	assert.NotEmpty(t, changes[0].TargetID)

	// A stop of an active run is recorded.
	holding := runs.NewService(opts)
	holding.SetRunner(holdingRunner{})
	r = router.New()
	holdingHandler, err := NewEvalsRunsHandler(holding)
	require.NoError(t, err)
	holdingHandler.RegisterRoutes(r)
	held := &evalsTestAPI{t: t, router: r}
	status, body = held.do("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	heldID := gjson.GetBytes(body, "run.id").String()
	status, body, changes = held.doAudited("POST", "/api/evals/runs/"+heldID+"/stop", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Len(t, changes, 1, "the stop is recorded")
	assert.Equal(t, "eval_run.stopped", changes[0].EventName)
	assert.Equal(t, heldID, changes[0].TargetID)
}

// refusingRunsStore fails every run insert, and passes every other call to the wrapped store.
type refusingRunsStore struct{ runs.Store }

// CreateEvalRun refuses the insert.
func (refusingRunsStore) CreateEvalRun(context.Context, *tables.TableEvalRun) error {
	return errors.New("database is locked")
}

// A run on a dataset's unsaved edits saves them as a version first. That save is recorded
// as it commits, so a run insert that then fails still leaves the saved version recorded.
func TestEvalsRunsHandler_RecordsTheAutoSavedVersionWhenTheRunInsertFails(t *testing.T) {
	_, opts := newEvalsRunsTestAPIWithStore(t)
	refusing := runs.NewService(runs.Options{Store: refusingRunsStore{opts.Store}, Datasets: opts.Datasets, Evaluators: opts.Evaluators, Engine: opts.Engine})
	refusing.SetRunner(holdingRunner{})
	r := router.New()
	runsHandler, err := NewEvalsRunsHandler(refusing)
	require.NoError(t, err)
	runsHandler.RegisterRoutes(r)
	mustEvalsDatasetsHandler(t, opts.Datasets.(*datasets.Service)).RegisterRoutes(r)
	evalsHandler, err := NewEvalsHandler(opts.Evaluators.(*evals.Service))
	require.NoError(t, err)
	evalsHandler.RegisterRoutes(r)
	api := &evalsTestAPI{t: t, router: r}

	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()

	status, body, changes := api.doAudited("POST", "/api/evals/runs", fmt.Sprintf(`{"name":"Baseline","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID))
	assert.Equal(t, fasthttp.StatusInternalServerError, status, string(body))
	require.Len(t, changes, 1, "the saved version is recorded: %s", body)
	assert.Equal(t, "dataset.version_saved", changes[0].EventName)
	assert.Equal(t, datasetID, changes[0].TargetID)
	assert.Equal(t, "1", changes[0].TargetName)
	status, body = api.do("GET", "/api/evals/datasets/"+datasetID, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "dataset.head_version").Int(), "the version the record names was saved: %s", body)
}

// cleanupFailingRunsStore fails the first stop cleanup, and passes every other call to
// the wrapped store.
type cleanupFailingRunsStore struct {
	runs.Store
	failed *atomic.Bool
}

// TransitionStoppedEvalRunEntries fails once, then passes through.
func (s cleanupFailingRunsStore) TransitionStoppedEvalRunEntries(ctx context.Context, runID string, generation int64, from []string, idle bool, fields map[string]any) (int64, error) {
	if s.failed.CompareAndSwap(false, true) {
		return 0, errors.New("database is locked")
	}
	return s.Store.TransitionStoppedEvalRunEntries(ctx, runID, generation, from, idle, fields)
}

// A stop is recorded by the request that stopped the run. A repeated stop that only
// finishes the first one's cleanup, and a stop of a run that has already ended, change no
// run state and record nothing.
func TestEvalsRunsHandler_RecordsAStopOnce(t *testing.T) {
	api, opts := newEvalsRunsTestAPIWithStore(t)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	run := fmt.Sprintf(`{"name":"Baseline","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID)

	// A run that completed: stopping it changes nothing.
	status, body = api.do("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	doneID := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(doneID, "completed")
	status, body, changes := api.doAudited("POST", "/api/evals/runs/"+doneID+"/stop", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "completed", gjson.GetBytes(body, "run.status").String())
	assert.Empty(t, changes, "a stop of a completed run records nothing")

	// A held run whose first stop fails its cleanup: the stop is recorded once.
	var failed atomic.Bool
	holding := runs.NewService(runs.Options{Store: cleanupFailingRunsStore{Store: opts.Store, failed: &failed}, Datasets: opts.Datasets, Evaluators: opts.Evaluators, Engine: opts.Engine})
	holding.SetRunner(holdingRunner{})
	r := router.New()
	holdingHandler, err := NewEvalsRunsHandler(holding)
	require.NoError(t, err)
	holdingHandler.RegisterRoutes(r)
	held := &evalsTestAPI{t: t, router: r}
	status, body = held.do("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	heldID := gjson.GetBytes(body, "run.id").String()
	status, body, changes = held.doAudited("POST", "/api/evals/runs/"+heldID+"/stop", "")
	assert.Equal(t, fasthttp.StatusInternalServerError, status, string(body))
	require.Len(t, changes, 1, "the stop that committed is recorded")
	assert.Equal(t, "eval_run.stopped", changes[0].EventName)
	status, body, changes = held.doAudited("POST", "/api/evals/runs/"+heldID+"/stop", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "stopped", gjson.GetBytes(body, "run.status").String())
	assert.Empty(t, changes, "the repeated stop only finished the cleanup and records nothing")
	status, body, changes = held.doAudited("POST", "/api/evals/runs/"+heldID+"/stop", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Empty(t, changes, "a stop of a finalized stopped run records nothing")
}

// awaitRun polls a run until it reaches the status and returns its body.
func (a *evalsTestAPI) awaitRun(id, status string) []byte {
	a.t.Helper()
	var body []byte
	require.Eventually(a.t, func() bool {
		var code int
		code, body = a.do("GET", "/api/evals/runs/"+id, "")
		return code == fasthttp.StatusOK && gjson.GetBytes(body, "run.status").String() == status
	}, 15*time.Second, 5*time.Millisecond, "run %s did not reach %s: %s", id, status, body)
	return body
}

func TestEvalsRunsHandler_Lifecycle(t *testing.T) {
	api := newEvalsRunsTestAPI(t)

	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows",
		`{"rows":[{"input":"2+2","expected_output":"4","output":"4"},{"input":"capital","expected_output":"Paris","output":"Lyon"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))

	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	require.NotEmpty(t, evaluatorID)

	run := fmt.Sprintf(`{"name":"Baseline","tags":["nightly"],"dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID)

	// A dry check reports what would stop a run, without starting one.
	status, body = api.do("POST", "/api/evals/runs/validate", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.True(t, gjson.GetBytes(body, "valid").Bool(), string(body))
	status, body = api.do("POST", "/api/evals/runs/validate", strings.Replace(run, `"type":"dataset"`, `"type":"model","provider":"openai","model":"gpt-4o"`, 1))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.False(t, gjson.GetBytes(body, "valid").Bool())
	assert.Contains(t, gjson.GetBytes(body, "problems.0").String(), "use for evaluations")

	status, body = api.do("POST", "/api/evals/runs", strings.Replace(run, `"Baseline"`, `""`, 1))
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("POST", "/api/evals/runs", run)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "run.id").String()
	require.NotEmpty(t, id)
	assert.Equal(t, int64(1), gjson.GetBytes(body, "run.dataset_version").Int())

	body = api.awaitRun(id, "completed")
	assert.Equal(t, int64(2), gjson.GetBytes(body, "run.total").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "run.counts.completed").Int())
	assert.Equal(t, int64(1), gjson.GetBytes(body, "run.passed").Int())
	assert.Equal(t, "exact match", gjson.GetBytes(body, "run.summary.evaluators.0.name").String())
	assert.InDelta(t, 50, gjson.GetBytes(body, "run.summary.evaluators.0.pass_rate").Float(), 1e-9)

	status, body = api.do("GET", "/api/evals/runs?search=base&status=completed&tag=nightly&dataset_id="+datasetID, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "total").Int())
	assert.Equal(t, id, gjson.GetBytes(body, "runs.0.id").String())

	status, body = api.do("GET", "/api/evals/runs/"+id+"/entries?passed=false", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "total").Int())
	assert.Equal(t, "Lyon", gjson.GetBytes(body, "entries.0.output").String())
	entryID := gjson.GetBytes(body, "entries.0.id").String()
	status, body = api.do("GET", "/api/evals/runs/"+id+"/entries?status=completed", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	require.Equal(t, int64(2), gjson.GetBytes(body, "entries.#").Int())
	secondID := gjson.GetBytes(body, "entries.1.id").String()
	status, body = api.do("GET", "/api/evals/runs/"+id+"/entries?limit=1&offset=1&status=completed", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(1), gjson.GetBytes(body, "entries.#").Int())
	assert.Equal(t, secondID, gjson.GetBytes(body, "entries.0.id").String(), "offset=1 returns the second entry")
	status, body = api.do("GET", "/api/evals/runs/"+id+"/entries/"+entryID, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "completed", gjson.GetBytes(body, "entry.results.0.status").String())
	status, _ = api.do("GET", "/api/evals/runs/"+id+"/entries/missing", "")
	assert.Equal(t, fasthttp.StatusNotFound, status)

	// The entries of a run can be read against a baseline run on the same dataset.
	status, body = api.do("POST", "/api/evals/runs", strings.Replace(run, `"Baseline"`, `"Candidate"`, 1))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	candidateID := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(candidateID, "completed")
	status, body = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?baseline="+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, id, gjson.GetBytes(body, "entries.0.baseline.run_id").String())
	assert.True(t, gjson.GetBytes(body, "entries.0.baseline.results.0.id").Exists())
	status, body = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?baseline="+id+"&change=worse", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(0), gjson.GetBytes(body, "total").Int(), "the same target on the same rows scores the same")
	status, body = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?baseline="+id+"&change=worse&evaluator=none", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(0), gjson.GetBytes(body, "total").Int())
	status, _ = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?baseline="+id+"&evaluator=none", "")
	assert.Equal(t, fasthttp.StatusBadRequest, status, "an evaluator narrows a change")
	status, _ = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?change=worse", "")
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a change needs a baseline")
	status, _ = api.do("GET", "/api/evals/runs/"+candidateID+"/entries?baseline="+candidateID, "")
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	status, _ = api.do("DELETE", "/api/evals/runs/"+candidateID, "")
	require.Equal(t, fasthttp.StatusOK, status)

	status, body = api.do("GET", "/api/evals/runs/"+id+"/export", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Contains(t, string(body), "exact match: score")
	assert.Len(t, strings.Split(strings.TrimSpace(string(body)), "\n"), 3)

	status, body = api.do("POST", "/api/evals/runs/"+id+"/stop", "")
	require.Equal(t, fasthttp.StatusOK, status, "stopping a finished run is idempotent: %s", body)
	assert.Equal(t, "completed", gjson.GetBytes(body, "run.status").String())
	status, body = api.do("POST", "/api/evals/runs/"+id+"/rerun", `{"scope":"all"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	// The in-process queue can finish the rerun before the handler reads the run back.
	assert.Contains(t, []string{"running", "completed"}, gjson.GetBytes(body, "run.status").String())
	api.awaitRun(id, "completed")
	status, body = api.do("POST", "/api/evals/runs/"+id+"/evaluators", fmt.Sprintf(`{"evaluators":[{"id":%q}]}`, evaluatorID))
	assert.Equal(t, fasthttp.StatusBadRequest, status, "the run already has it: %s", body)
	status, body = api.do("PUT", "/api/evals/runs/"+id+"/entries/"+entryID+"/results/"+evaluatorID, `{"score":true}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, "only human evaluators are reviewed: %s", body)

	status, body = api.do("PUT", "/api/evals/runs/"+id, `{"name":"Baseline v2","tags":["keep"]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "Baseline v2", gjson.GetBytes(body, "run.name").String())
	// A misspelled key is refused, not dropped: dropping it would read as no tags and
	// clear the run's tags.
	status, body = api.do("PUT", "/api/evals/runs/"+id, `{"name":"renamed","taags":["other"]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("GET", "/api/evals/runs/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "Baseline v2", gjson.GetBytes(body, "run.name").String())
	assert.Equal(t, `["keep"]`, gjson.GetBytes(body, "run.tags").Raw)
	// So is one on a run to start or to check: a misspelled split_id would run every row.
	misspelled := strings.Replace(run, `"tags"`, `"splitId":"s1","tags"`, 1)
	status, body = api.do("POST", "/api/evals/runs", misspelled)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("POST", "/api/evals/runs/validate", misspelled)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	// A rerun body is held to the same rule: a misspelled entry_ids would rerun every entry.
	status, body = api.do("POST", "/api/evals/runs/"+id+"/rerun", `{"scope":"all","entryIds":["x"]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	// A second value after the body is refused, and the run is left as it was.
	status, body = api.do("PUT", "/api/evals/runs/"+id, `{"name":"trailing"} {}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("GET", "/api/evals/runs/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, "Baseline v2", gjson.GetBytes(body, "run.name").String())

	// The dataset and its pinned version are protected while the run exists.
	status, body = api.do("DELETE", "/api/evals/datasets/"+datasetID, "")
	assert.Equal(t, fasthttp.StatusConflict, status, string(body))

	status, body = api.do("POST", "/api/evals/runs", strings.Replace(run, `"Baseline"`, `"Second"`, 1))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	second := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(second, "completed")
	status, body = api.do("GET", "/api/evals/runs/compare?ids="+id, "")
	assert.Equal(t, fasthttp.StatusBadRequest, status, string(body))
	status, body = api.do("GET", "/api/evals/runs/compare?ids="+id+","+second, "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	assert.Equal(t, int64(2), gjson.GetBytes(body, "runs.#").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "rows.#").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(body, "rows.0.entries.#").Int())

	status, _ = api.do("DELETE", "/api/evals/runs/"+id, "")
	require.Equal(t, fasthttp.StatusOK, status)
	status, _ = api.do("GET", "/api/evals/runs/"+id, "")
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, _ = api.do("DELETE", "/api/evals/runs/"+second, "")
	require.Equal(t, fasthttp.StatusOK, status)
	status, body = api.do("DELETE", "/api/evals/datasets/"+datasetID, "")
	assert.Equal(t, fasthttp.StatusOK, status, string(body))
}

// A review that names the attempt whose output the reviewer saw answers 409 once a rerun
// replaced that attempt, and is stored when it names the current one. The attempt is optional.
func TestEvalsRunsHandler_ReviewOfAReplacedAttemptIs409(t *testing.T) {
	api := newEvalsRunsTestAPI(t)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("POST", "/api/evals/evaluators", `{"name":"tone","type":"human","config":{"evaluation_type":"yes_no"}}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	status, body = api.do("POST", "/api/evals/runs", fmt.Sprintf(`{"name":"Reviewed","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(id, "completed")
	status, body = api.do("GET", "/api/evals/runs/"+id+"/entries", "")
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	entryID := gjson.GetBytes(body, "entries.0.id").String()
	shown := gjson.GetBytes(body, "entries.0.attempt").Int()

	status, body = api.do("POST", "/api/evals/runs/"+id+"/rerun", `{"scope":"all"}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	api.awaitRun(id, "completed")

	review := "/api/evals/runs/" + id + "/entries/" + entryID + "/results/" + evaluatorID
	status, body = api.do("PUT", review, fmt.Sprintf(`{"score":true,"attempt":%d}`, shown))
	assert.Equal(t, fasthttp.StatusConflict, status, string(body))
	status, body = api.do("PUT", review, fmt.Sprintf(`{"score":true,"attempt":%d}`, shown+1))
	assert.Equal(t, fasthttp.StatusOK, status, string(body))
	status, body = api.do("PUT", review, `{"score":false}`)
	assert.Equal(t, fasthttp.StatusOK, status, string(body))
}

// exportRunsStore answers an export's entry pages through entries, and every other call
// through the wrapped store.
type exportRunsStore struct {
	runs.Store
	entries func(ctx context.Context, params configstore.EvalRunEntryListParams) ([]tables.TableEvalRunEntry, int64, error)
}

// ListEvalRunEntries answers an export's pages, which skip the total, through entries.
func (s exportRunsStore) ListEvalRunEntries(ctx context.Context, params configstore.EvalRunEntryListParams) ([]tables.TableEvalRunEntry, int64, error) {
	if params.SkipTotal {
		return s.entries(ctx, params)
	}
	return s.Store.ListEvalRunEntries(ctx, params)
}

// completedRunForExport runs a one-row dataset run to completion through the API and
// returns its ID and the run options the API was built with.
func completedRunForExport(t *testing.T) (*evalsTestAPI, runs.Options, string) {
	t.Helper()
	api, opts := newEvalsRunsTestAPIWithStore(t)
	status, body := api.do("POST", "/api/evals/datasets", `{"name":"Golden","template":"qa","columns":[{"name":"output","type":"output"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	datasetID := gjson.GetBytes(body, "dataset.id").String()
	status, body = api.do("POST", "/api/evals/datasets/"+datasetID+"/rows", `{"rows":[{"input":"2+2","expected_output":"4","output":"4"}]}`)
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	config, err := json.Marshal(map[string]any{"code": "def validate(output, expected_output):\n    return output == expected_output\n", "response_type": "yes_no"})
	require.NoError(t, err)
	status, body = api.do("POST", "/api/evals/evaluators", fmt.Sprintf(`{"name":"exact match","type":"programmatic","config":%s}`, config))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	evaluatorID := gjson.GetBytes(body, "evaluator.id").String()
	status, body = api.do("POST", "/api/evals/runs", fmt.Sprintf(`{"name":"Exported","dataset_id":%q,"target":{"type":"dataset"},"evaluators":[{"id":%q}]}`, datasetID, evaluatorID))
	require.Equal(t, fasthttp.StatusOK, status, string(body))
	id := gjson.GetBytes(body, "run.id").String()
	api.awaitRun(id, "completed")
	return api, opts, id
}

// exportRouter serves the run routes over a second service on the same store, wrapped.
func exportRouter(t *testing.T, opts runs.Options, store runs.Store) *router.Router {
	t.Helper()
	opts.Store = store
	handler, err := NewEvalsRunsHandler(runs.NewService(opts))
	require.NoError(t, err)
	r := router.New()
	handler.RegisterRoutes(r)
	return r
}

// A run export streams: the response is a body stream, not a buffered file. When it fails
// after the response started, the client sees a broken transfer, not a complete-looking file.
func TestEvalsRunsHandler_ExportFailureIsNotACompleteDownload(t *testing.T) {
	_, opts, id := completedRunForExport(t)

	var req fasthttp.Request
	req.SetRequestURI("/api/evals/runs/" + id + "/export")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	exportRouter(t, opts, opts.Store).Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	assert.True(t, ctx.Response.IsBodyStream(), "the export is streamed")
	require.NoError(t, ctx.Response.CloseBodyStream())

	r := exportRouter(t, opts, exportRunsStore{Store: opts.Store, entries: func(context.Context, configstore.EvalRunEntryListParams) ([]tables.TableEvalRunEntry, int64, error) {
		return nil, 0, errors.New("database is locked")
	}})
	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln)                  //nolint:errcheck
	t.Cleanup(func() { _ = ln.Close() }) // Shutdown would race the request context a finished DB call still watches
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }, ReadTimeout: 5 * time.Second}
	request, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(request)
	defer fasthttp.ReleaseResponse(resp)
	request.SetRequestURI("http://test.local/api/evals/runs/" + id + "/export")
	err := client.Do(request, resp)
	assert.Error(t, err, "the client sees a broken transfer, not a complete file: status %d body %q", resp.StatusCode(), resp.Body())
}

// Closing the response body, as fasthttp does when the client goes away mid-download, stops
// the run export right away.
func TestEvalsRunsHandler_ExportStopsWhenTheBodyCloses(t *testing.T) {
	_, opts, id := completedRunForExport(t)
	waiting, stopped := make(chan struct{}), make(chan struct{})
	r := exportRouter(t, opts, exportRunsStore{Store: opts.Store, entries: func(ctx context.Context, _ configstore.EvalRunEntryListParams) ([]tables.TableEvalRunEntry, int64, error) {
		close(waiting)
		<-ctx.Done()
		close(stopped)
		return nil, 0, ctx.Err()
	}})
	var req fasthttp.Request
	req.SetRequestURI("/api/evals/runs/" + id + "/export")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	r.Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.NotNil(t, ctx.Response.BodyStream())
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the export never asked for its entries")
	}
	require.NoError(t, ctx.Response.CloseBodyStream())
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("the export kept running after its response body was closed")
	}
}
