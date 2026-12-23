package logging

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet/datasheettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testInteractionAgent = "deep-research-preview-04-2026"

// newInteractionPricingManager prices the Deep Research agent at a standard per-token rate, from an
// offline datasheet (the committed testdata has no Gemini rows).
func newInteractionPricingManager(t *testing.T) *modelcatalog.ModelCatalog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pricing.json")
	sheet := `{"` + testInteractionAgent + `":{"provider":"gemini","mode":"responses","input_cost_per_token":2e-06,"output_cost_per_token":1.2e-05}}`
	require.NoError(t, os.WriteFile(path, []byte(sheet), 0o600))
	ds := datasheetForTest(t, nil, testLogger{}, datasheet.Config{URL: "file://" + path})
	require.NoError(t, ds.LoadFromURLIntoMemory(context.Background()))
	return catalogWithDatasheetForTest(t, ds)
}

// sendInteractionRead drives one passthrough request through the plugin the way the gateway does,
// with the response reporting the stored run it read.
func sendInteractionRead(t *testing.T, plugin *LoggerPlugin, requestID, method, path string, run *schemas.BifrostPassthroughJob) {
	t.Helper()
	sendInteraction(t, plugin, requestID, method, path, run, schemas.PassthroughRequest)
}

// sendInteraction is sendInteractionRead for either request type. A stream is delivered as its
// final chunk, the one the provider's Finalize hook put the run on.
func sendInteraction(t *testing.T, plugin *LoggerPlugin, requestID, method, path string, run *schemas.BifrostPassthroughJob, requestType schemas.RequestType) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	// Key selection always names the key that served the read; the job keeps the create's.
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-"+requestID)
	model := ""
	if run.Created {
		model = testInteractionAgent
	}
	_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: requestType,
		PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Gemini,
			Model:    model,
			Method:   method,
			Path:     path,
		},
	})
	require.NoError(t, err)
	if requestType == schemas.PassthroughStreamRequest {
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	}
	_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{
		PassthroughResponse: &schemas.BifrostPassthroughResponse{
			StatusCode:  200,
			Body:        []byte(`{"id":"` + run.ID + `"}`),
			ServedModel: testInteractionAgent,
			ProviderJob: run,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:     requestType,
				Provider:        schemas.Gemini,
				PassthroughPath: path,
			},
		},
	}, nil)
	require.NoError(t, err)
}

// TestPostLLMHookBillsAnInteractionRunOnce pins the Deep Research flow end to end through the
// logging plugin. The create records the run; a poll of the finished run settles it as one cost row
// under the create; a second poll of the same finished run writes no second row. No request row is
// billed for the run itself, because each read repeats its full usage.
func TestPostLLMHookBillsAnInteractionRunOnce(t *testing.T) {
	store := newTestStore(t)
	bs := newFakeBatchStore()
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, bs, livestoretest.Loaded(t), newInteractionPricingManager(t), nil)
	require.NoError(t, err)

	usage := &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 361700, CompletionTokens: 33400, TotalTokens: 395100}}
	sendInteractionRead(t, plugin, "req-int-create", "POST", "/interactions", &schemas.BifrostPassthroughJob{
		ID: "int_e2e", Status: "in_progress", Created: true, PollPath: "/interactions/int_e2e", APIVersion: "v1beta",
	})
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.Gemini), "int_e2e")
	job, err := bs.GetProviderJob(context.Background(), jobID)
	require.NoError(t, err)
	require.NotNil(t, job, "the create records the run")
	assert.Equal(t, testInteractionAgent, job.Model)
	assert.Equal(t, "/interactions/int_e2e", job.Endpoint)
	assert.Equal(t, "v1beta", jobaccounting.InteractionParamsFromJob(job).APIVersion)
	require.NotNil(t, job.SourceLogID)
	assert.Equal(t, "req-int-create", *job.SourceLogID)
	require.NotNil(t, job.NextCheckAt, "a running run is left due for the sweeper")

	finished := &schemas.BifrostPassthroughJob{ID: "int_e2e", Status: "completed", Terminal: true, PollPath: "/interactions/int_e2e", Usage: usage}
	sendInteractionRead(t, plugin, "req-int-poll-1", "GET", "/interactions/int_e2e", finished)
	sendInteractionRead(t, plugin, "req-int-poll-2", "GET", "/interactions/int_e2e", finished)
	require.NoError(t, plugin.Cleanup())

	settled, err := bs.GetProviderJob(context.Background(), jobID)
	require.NoError(t, err)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, settled.AccountingStatus)

	settlementID := jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindInteraction, schemas.Gemini, "int_e2e")
	row, err := store.FindByID(context.Background(), settlementID)
	require.NoError(t, err, "the run's cost row is written")
	require.NotNil(t, row.Cost)
	assert.InDelta(t, 361700*2e-06+33400*1.2e-05, *row.Cost, 1e-9)
	assert.Equal(t, testInteractionAgent, row.Model)
	require.NotNil(t, row.ParentRequestID)
	assert.Equal(t, "req-int-create", *row.ParentRequestID, "the bill sits under the create")
	assert.Equal(t, "key-req-int-create", row.SelectedKeyID, "the run is billed to the key that created it, not the one that polled it")

	// The row keeps its usage on token_usage and is a Responses row, so cost recalculation reprices
	// it on the generic path to the same number; no kind-specific repricing is needed.
	repriced, err := jobaccounting.RepriceLog(row, plugin.pricingManager)
	require.NoError(t, err)
	assert.Nil(t, repriced, "no job kind claims an interaction row")
	breakdown, err := plugin.calculateCostBreakdownForLog(row)
	require.NoError(t, err)
	require.NotNil(t, breakdown)
	assert.InDelta(t, *row.Cost, breakdown.TotalCost, 1e-9)

	for _, id := range []string{"req-int-create", "req-int-poll-1", "req-int-poll-2"} {
		entry, err := store.FindByID(context.Background(), id)
		require.NoError(t, err, id)
		assert.Equal(t, testInteractionAgent, entry.Model, "%s names the agent", id)
		assert.True(t, entry.Cost == nil || *entry.Cost == 0, "%s is not billed for the run: cost=%v", id, entry.Cost)
	}
}

// A poll of a run Bifrost never saw created starts no tracking and bills no one.
func TestPostLLMHookIgnoresAnInteractionItNeverSawCreated(t *testing.T) {
	store := newTestStore(t)
	bs := newFakeBatchStore()
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, bs, livestoretest.Loaded(t), newInteractionPricingManager(t), nil)
	require.NoError(t, err)

	sendInteractionRead(t, plugin, "req-int-foreign", "GET", "/interactions/int_foreign", &schemas.BifrostPassthroughJob{
		ID: "int_foreign", Status: "completed", Terminal: true, PollPath: "/interactions/int_foreign",
		Usage: &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
	})
	require.NoError(t, plugin.Cleanup())

	job, _ := bs.GetProviderJob(context.Background(), cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.Gemini), "int_foreign"))
	assert.Nil(t, job, "a read must not start tracking a run")
	_, err = store.FindByID(context.Background(), jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindInteraction, schemas.Gemini, "int_foreign"))
	assert.Error(t, err, "no cost row for a run nobody here created")
}

// A poll that started before the run was billed can finish after it, carrying the run as it was
// then (still in progress). That late read must not rewrite a settled job back to running: the row
// keeps the status it was billed at.
func TestPostLLMHookLateReadLeavesASettledInteractionAlone(t *testing.T) {
	store := newTestStore(t)
	bs := newFakeBatchStore()
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, bs, livestoretest.Loaded(t), newInteractionPricingManager(t), nil)
	require.NoError(t, err)

	sendInteractionRead(t, plugin, "req-late-create", "POST", "/interactions", &schemas.BifrostPassthroughJob{
		ID: "int_late", Status: "in_progress", Created: true, PollPath: "/interactions/int_late",
	})
	sendInteractionRead(t, plugin, "req-late-final", "GET", "/interactions/int_late", &schemas.BifrostPassthroughJob{
		ID: "int_late", Status: "completed", Terminal: true, PollPath: "/interactions/int_late",
		Usage: &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}},
	})
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.Gemini), "int_late")
	settled, err := bs.GetProviderJob(context.Background(), jobID)
	require.NoError(t, err)
	require.Equal(t, cstables.ProviderJobAccountingStatusAccounted, settled.AccountingStatus)
	settledCheck := settled.NextCheckAt

	sendInteractionRead(t, plugin, "req-late-stale", "GET", "/interactions/int_late", &schemas.BifrostPassthroughJob{
		ID: "int_late", Status: "in_progress", PollPath: "/interactions/int_late",
	})
	require.NoError(t, plugin.Cleanup())

	after, err := bs.GetProviderJob(context.Background(), jobID)
	require.NoError(t, err)
	assert.Equal(t, "completed", after.ProviderStatus, "a late in-progress read must not rewrite a settled run's status")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, after.AccountingStatus)
	assert.Equal(t, settledCheck, after.NextCheckAt, "a late read must not reschedule a settled run")
}

// A streaming create that ends on interaction.completed reports the finished run on its final
// chunk. The stream branch of the post hook records the run and settles it right there, without
// waiting for a poll or the sweeper, and the stream's own row is not billed for it.
func TestPostLLMHookSettlesAStreamedInteractionWhenItEnds(t *testing.T) {
	store := newTestStore(t)
	bs := newFakeBatchStore()
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, bs, livestoretest.Loaded(t), newInteractionPricingManager(t), nil)
	require.NoError(t, err)

	sendInteraction(t, plugin, "req-int-stream", "POST", "/interactions", &schemas.BifrostPassthroughJob{
		ID: "int_stream", Status: "completed", Terminal: true, Created: true, PollPath: "/interactions/int_stream", APIVersion: "v1beta",
		Usage: &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 1141649, CompletionTokens: 69527, TotalTokens: 1211176}},
	}, schemas.PassthroughStreamRequest)
	require.NoError(t, plugin.Cleanup())

	job, err := bs.GetProviderJob(context.Background(), cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.Gemini), "int_stream"))
	require.NoError(t, err)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus, "the run is settled when the stream ends")
	assert.Zero(t, job.PollAttempts, "no poll was needed")

	row, err := store.FindByID(context.Background(), jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindInteraction, schemas.Gemini, "int_stream"))
	require.NoError(t, err)
	require.NotNil(t, row.Cost)
	assert.InDelta(t, 1141649*2e-06+69527*1.2e-05, *row.Cost, 1e-9)
	require.NotNil(t, row.ParentRequestID)
	assert.Equal(t, "req-int-stream", *row.ParentRequestID)

	streamRow, err := store.FindByID(context.Background(), "req-int-stream")
	require.NoError(t, err)
	assert.True(t, streamRow.Stream)
	assert.Equal(t, testInteractionAgent, streamRow.Model)
	assert.True(t, streamRow.Cost == nil || *streamRow.Cost == 0, "the stream's own row is not billed for the run: cost=%v", streamRow.Cost)
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// datasheetForTest returns a datasheet over a new live store closed when the test ends.
var datasheetForTest = datasheettest.New

func BenchmarkInteractionJobOf(b *testing.B) {
	run := &schemas.BifrostPassthroughJob{ID: "v1_run"}
	for name, result := range map[string]*schemas.BifrostResponse{
		"no_run":    {ResponsesResponse: &schemas.BifrostResponsesResponse{Model: testInteractionAgent}},
		"unary_run": {ResponsesResponse: &schemas.BifrostResponsesResponse{Model: testInteractionAgent, ProviderJob: run}},
		"stream_run": {ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Response: &schemas.BifrostResponsesResponse{Model: testInteractionAgent, ProviderJob: run}}},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				interactionJobOf(result)
			}
		})
	}
}

const testBackgroundModel = "gpt-4o"

// backgroundCost is the committed gpt-4o rate: 2.5e-06 per input token, 1e-05 per output token.
func backgroundCost(input, output int) float64 {
	return float64(input)*2.5e-06 + float64(output)*1e-05
}

// recordingUsageReporter stands in for governance: it keeps every usage report a settlement sends.
type recordingUsageReporter struct {
	mu      sync.Mutex
	reports []jobaccounting.UsageReport
}

func (r *recordingUsageReporter) ReportUsage(_ context.Context, report jobaccounting.UsageReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, report)
	return nil
}

func (r *recordingUsageReporter) all() []jobaccounting.UsageReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]jobaccounting.UsageReport(nil), r.reports...)
}

func newBackgroundResponsePlugin(t *testing.T) (*LoggerPlugin, *fakeBatchStore, *recordingUsageReporter) {
	t.Helper()
	bs := newFakeBatchStore()
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, newTestStore(t), bs, livestoretest.Loaded(t), newTestPricingManager(t), nil)
	require.NoError(t, err)
	reporter := &recordingUsageReporter{}
	plugin.SetBatchUsageReporter(reporter)
	return plugin, bs, reporter
}

// responseObject is a Responses object as the provider returns it. Zero tokens mean it carries no
// usage, which is what a queued or in-progress response looks like.
func responseObject(id, status string, input, output int) *schemas.BifrostResponsesResponse {
	resp := &schemas.BifrostResponsesResponse{ID: &id, Status: &status, Model: testBackgroundModel + "-2024-08-06", Background: new(true)}
	if input > 0 || output > 0 {
		resp.Usage = &schemas.ResponsesResponseUsage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}
	}
	return resp
}

// sendResponsesCall drives one Responses request through the plugin the way the gateway does. A
// create names the model and carries the limits it was admitted under; a retrieve or cancel names
// only the response, as the caller identified by requestID.
func sendResponsesCall(t *testing.T, plugin *LoggerPlugin, requestID string, requestType schemas.RequestType, resp *schemas.BifrostResponsesResponse) {
	t.Helper()
	sendResponsesCallWith(t, plugin, requestID, requestType, resp, nil)
}

// sendResponsesCallWith is sendResponsesCall with what the provider call leaves on the context
// between the two hooks.
func sendResponsesCallWith(t *testing.T, plugin *LoggerPlugin, requestID string, requestType schemas.RequestType, resp *schemas.BifrostResponsesResponse, providerCall func(ctx *schemas.BifrostContext)) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-"+requestID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-"+requestID)

	req := &schemas.BifrostRequest{RequestType: requestType}
	extra := schemas.BifrostResponseExtraFields{RequestType: requestType, Provider: schemas.OpenAI}
	switch requestType {
	case schemas.ResponsesRequest:
		req.ResponsesRequest = &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    testBackgroundModel,
			Params:   &schemas.ResponsesParameters{Background: resp.Background},
		}
		extra.OriginalModelRequested = testBackgroundModel
		ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, []string{"budget-" + requestID})
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRateLimitIDs, []string{"rl-" + requestID})
		ctx.SetValue(schemas.BifrostContextKeyGovernanceLimitRefs, testLimitRefs)
	case schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest:
		req.ResponsesRetrieveRequest = &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: *resp.ID}
	case schemas.ResponsesCancelRequest:
		req.ResponsesCancelRequest = &schemas.BifrostResponsesCancelRequest{Provider: schemas.OpenAI, ResponseID: *resp.ID}
	default:
		t.Fatalf("unsupported request type %s", requestType)
	}
	_, _, err := plugin.PreLLMHook(ctx, req)
	require.NoError(t, err)
	if providerCall != nil {
		providerCall(ctx)
	}

	result := &schemas.BifrostResponse{}
	if requestType == schemas.ResponsesRetrieveStreamRequest {
		// A streamed retrieve is delivered as its final chunk, the one that carries the response.
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		result.ResponsesStreamResponse = &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeCompleted,
			Response:    resp,
			ExtraFields: extra,
		}
	} else {
		// The routing the core resolved for the call, when the test set one.
		extra.RoutingInfo = resp.ExtraFields.RoutingInfo
		resp.ExtraFields = extra
		result.ResponsesResponse = resp
	}
	_, _, err = plugin.PostLLMHook(ctx, result, nil)
	require.NoError(t, err)
}

func responseJobID(id string) string {
	return cstables.ProviderJobID(cstables.ProviderJobKindResponse, string(schemas.OpenAI), id)
}

func responseSettlementID(id string) string {
	return jobaccounting.AccountingLogID(jobaccounting.ProviderJobKind(cstables.ProviderJobKindResponse), schemas.OpenAI, id)
}

// TestPostLLMHookChargesABackgroundResponseOnceWhenItFinishes pins the background flow end to end
// through the logging plugin. The create answers queued and charges nothing, but records the
// response. A poll that finds it still running charges nothing. The first poll that finds it
// finished charges the limits the create was admitted under with the final usage, whoever polled.
// Every later poll charges nothing more.
func TestPostLLMHookChargesABackgroundResponseOnceWhenItFinishes(t *testing.T) {
	plugin, bs, reporter := newBackgroundResponsePlugin(t)

	sendResponsesCall(t, plugin, "req-bg-create", schemas.ResponsesRequest, responseObject("resp_bg", "queued", 0, 0))
	job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg"))
	require.NoError(t, err, "the background create records the response")
	assert.Equal(t, cstables.ProviderJobKindResponse, job.Kind)
	assert.Equal(t, string(schemas.OpenAI), job.Provider)
	assert.Equal(t, "resp_bg", job.JobID)
	assert.Equal(t, testBackgroundModel, job.Model)
	assert.Equal(t, "queued", job.ProviderStatus)
	assert.Equal(t, cstables.ProviderJobAccountingStatusPending, job.AccountingStatus)
	assert.Equal(t, "key-req-bg-create", job.SelectedKeyID)
	require.NotNil(t, job.VirtualKeyID)
	assert.Equal(t, "vk-req-bg-create", *job.VirtualKeyID)
	require.NotNil(t, job.BudgetIDs)
	assert.JSONEq(t, `["budget-req-bg-create"]`, *job.BudgetIDs)
	require.NotNil(t, job.RateLimitIDs)
	assert.JSONEq(t, `["rl-req-bg-create"]`, *job.RateLimitIDs)
	assert.Equal(t, testLimitRefs, job.LimitRefs)
	require.NotNil(t, job.SourceLogID)
	assert.Equal(t, "req-bg-create", *job.SourceLogID)
	require.NotNil(t, job.NextCheckAt, "an unfinished response is left due for the sweeper")
	assert.Empty(t, reporter.all(), "the create charges nothing: the model has not run yet")

	sendResponsesCall(t, plugin, "req-bg-poll-running", schemas.ResponsesRetrieveRequest, responseObject("resp_bg", "in_progress", 0, 0))
	assert.Empty(t, reporter.all(), "a poll of a running response charges nothing")
	running, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg"))
	require.NoError(t, err)
	assert.Equal(t, cstables.ProviderJobAccountingStatusPending, running.AccountingStatus)

	sendResponsesCall(t, plugin, "req-bg-poll-1", schemas.ResponsesRetrieveRequest, responseObject("resp_bg", "completed", 42000, 9000))
	reports := reporter.all()
	require.Len(t, reports, 1, "the first poll that finds the response finished charges it")
	assert.Equal(t, responseSettlementID("resp_bg"), reports[0].RequestID)
	assert.Equal(t, int64(51000), reports[0].TokensUsed)
	assert.InDelta(t, backgroundCost(42000, 9000), reports[0].Cost, 1e-9)
	assert.Equal(t, []string{"budget-req-bg-create"}, reports[0].BudgetIDs, "the create's budgets are charged, not the poller's")
	assert.Equal(t, []string{"rl-req-bg-create"}, reports[0].RateLimitIDs)
	assert.Equal(t, testLimitRefs, reports[0].LimitRefs)
	assert.Equal(t, "vk-req-bg-create", reports[0].VirtualKeyID)
	assert.True(t, reports[0].SkipRequestCount, "the create already counted as the request")

	sendResponsesCall(t, plugin, "req-bg-poll-2", schemas.ResponsesRetrieveRequest, responseObject("resp_bg", "completed", 42000, 9000))
	sendResponsesCall(t, plugin, "req-bg-poll-3", schemas.ResponsesRetrieveRequest, responseObject("resp_bg", "completed", 42000, 9000))
	assert.Len(t, reporter.all(), 1, "later polls charge nothing more")
	require.NoError(t, plugin.Cleanup())

	settled, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg"))
	require.NoError(t, err)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, settled.AccountingStatus)
	assert.Equal(t, "completed", settled.ProviderStatus)

	row, err := plugin.store.FindByID(context.Background(), responseSettlementID("resp_bg"))
	require.NoError(t, err, "the response's cost row is written")
	require.NotNil(t, row.Cost)
	assert.InDelta(t, backgroundCost(42000, 9000), *row.Cost, 1e-9)
	assert.Equal(t, testBackgroundModel, row.Model)
	assert.Equal(t, 42000, row.PromptTokens)
	assert.Equal(t, 9000, row.CompletionTokens)
	require.NotNil(t, row.ParentRequestID)
	assert.Equal(t, "req-bg-create", *row.ParentRequestID, "the cost sits under the create")
	assert.Equal(t, "key-req-bg-create", row.SelectedKeyID)

	// The row keeps its usage on token_usage and is a Responses row, so cost recalculation reprices
	// it on the generic path to the same number.
	repriced, err := jobaccounting.RepriceLog(row, plugin.pricingManager)
	require.NoError(t, err)
	assert.Nil(t, repriced)
	breakdown, err := plugin.calculateCostBreakdownForLog(row)
	require.NoError(t, err)
	require.NotNil(t, breakdown)
	assert.InDelta(t, *row.Cost, breakdown.TotalCost, 1e-9)

	for _, id := range []string{"req-bg-create", "req-bg-poll-running", "req-bg-poll-1", "req-bg-poll-2", "req-bg-poll-3"} {
		entry, err := plugin.store.FindByID(context.Background(), id)
		require.NoError(t, err, id)
		assert.True(t, entry.Cost == nil || *entry.Cost == 0, "%s carries no cost of its own: cost=%v", id, entry.Cost)
	}
}

// A create that returns finished was charged from its own response, as before. It starts no
// tracking, so a later retrieve of it charges nothing.
func TestPostLLMHookChargesAnOrdinaryResponseFromItsCreateOnly(t *testing.T) {
	plugin, bs, reporter := newBackgroundResponsePlugin(t)

	finished := responseObject("resp_sync", "completed", 1000, 200)
	finished.Background = nil
	sendResponsesCall(t, plugin, "req-sync-create", schemas.ResponsesRequest, finished)
	sendResponsesCall(t, plugin, "req-sync-read", schemas.ResponsesRetrieveRequest, responseObject("resp_sync", "completed", 1000, 200))
	require.NoError(t, plugin.Cleanup())

	_, err := bs.GetProviderJob(context.Background(), responseJobID("resp_sync"))
	assert.Error(t, err, "a finished create writes no job row")
	assert.Empty(t, bs.jobs)
	assert.Empty(t, reporter.all(), "nothing is settled for a response charged from its create")
	_, err = plugin.store.FindByID(context.Background(), responseSettlementID("resp_sync"))
	assert.Error(t, err, "no settlement row")

	create, err := plugin.store.FindByID(context.Background(), "req-sync-create")
	require.NoError(t, err)
	require.NotNil(t, create.Cost, "the create row carries the cost, once")
	assert.InDelta(t, backgroundCost(1000, 200), *create.Cost, 1e-9)
	read, err := plugin.store.FindByID(context.Background(), "req-sync-read")
	require.NoError(t, err)
	assert.True(t, read.Cost == nil || *read.Cost == 0, "the retrieve row carries no cost: %v", read.Cost)
}

// A background response is priced at the rate in force when its create started, and its cost row
// carries that instant, so repricing the row later charges the same rate. A response settled
// hours after its create must not be stamped, and repriced, at the time of the poll.
func TestPostLLMHookStampsABackgroundResponseRowAtItsCreate(t *testing.T) {
	plugin, bs, _ := newBackgroundResponsePlugin(t)

	sendResponsesCall(t, plugin, "req-bg-stamp-create", schemas.ResponsesRequest, responseObject("resp_stamp", "queued", 0, 0))
	created := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)
	bs.jobs[responseJobID("resp_stamp")].CreatedAt = created
	sendResponsesCall(t, plugin, "req-bg-stamp-poll", schemas.ResponsesRetrieveRequest, responseObject("resp_stamp", "completed", 1000, 100))

	row, err := plugin.store.FindByID(context.Background(), responseSettlementID("resp_stamp"))
	require.NoError(t, err)
	require.NotNil(t, row, "the finished response wrote its cost row")
	assert.True(t, row.Timestamp.Equal(created), "the cost row is stamped %s, want the create's %s", row.Timestamp, created)
	assert.True(t, jobaccounting.PricingScopesForLog(row).BilledAt.Equal(created), "a reprice of the row charges at the create's time")
	require.NoError(t, plugin.Cleanup())
}

// A background response is recorded at the instant its create request started, the same instant
// its create row carries, not when the create answered. The settled row and any reprice then
// charge the peak or off-peak rate in force when the request was made.
func TestPostLLMHookRecordsABackgroundResponseAtItsRequestStart(t *testing.T) {
	plugin, bs, _ := newBackgroundResponsePlugin(t)
	started := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-bg-start-create")
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-req-bg-start-create")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-req-bg-start-create")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, []string{"budget-req-bg-start-create"})
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, started)
	_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: testBackgroundModel,
			Params: &schemas.ResponsesParameters{Background: new(true)}},
	})
	require.NoError(t, err)
	resp := responseObject("resp_start", "queued", 0, 0)
	resp.ExtraFields = schemas.BifrostResponseExtraFields{RequestType: schemas.ResponsesRequest, Provider: schemas.OpenAI, OriginalModelRequested: testBackgroundModel}
	_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesResponse: resp}, nil)
	require.NoError(t, err)
	sendResponsesCall(t, plugin, "req-bg-start-poll", schemas.ResponsesRetrieveRequest, responseObject("resp_start", "completed", 1000, 100))

	job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_start"))
	require.NoError(t, err)
	assert.True(t, job.CreatedAt.Equal(started), "the job is recorded at %s, want the request start %s", job.CreatedAt, started)
	row, err := plugin.store.FindByID(context.Background(), responseSettlementID("resp_start"))
	require.NoError(t, err)
	require.NotNil(t, row, "the finished response wrote its cost row")
	assert.True(t, row.Timestamp.Equal(started), "the cost row is stamped %s, want the request start %s", row.Timestamp, started)
	require.NoError(t, plugin.Cleanup())
}

// The OpenAI provider docs say which background responses are never charged. A create sent through
// the passthrough route is relayed as written: nothing reads it as a background response, so it is
// not tracked and no later read charges it.
func TestPostLLMHookDoesNotTrackABackgroundResponseCreatedThroughPassthrough(t *testing.T) {
	plugin, bs, reporter := newBackgroundResponsePlugin(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-pt-create")
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-req-pt-create")
	_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: schemas.PassthroughRequest,
		PassthroughRequest: &schemas.BifrostPassthroughRequest{Provider: schemas.OpenAI, Model: testBackgroundModel, Method: "POST", Path: "/v1/responses",
			Body: []byte(`{"model":"` + testBackgroundModel + `","input":"x","background":true}`)},
	})
	require.NoError(t, err)
	_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
		StatusCode:  200,
		Body:        []byte(`{"id":"resp_pt","object":"response","status":"queued","background":true}`),
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.PassthroughRequest, Provider: schemas.OpenAI, PassthroughPath: "/v1/responses"},
	}}, nil)
	require.NoError(t, err)
	sendResponsesCall(t, plugin, "req-pt-read", schemas.ResponsesRetrieveRequest, responseObject("resp_pt", "completed", 1000, 100))
	require.NoError(t, plugin.Cleanup())

	_, tracked := bs.jobs[responseJobID("resp_pt")]
	assert.False(t, tracked, "a passthrough create is not tracked as a background response")
	assert.Empty(t, reporter.all(), "and no later read charges it")
}

// A streamed or WebSocket background create is charged from its own stream when it runs to the end.
// One whose last chunk is a queued event reports no response to settle, so it is not tracked and no
// later read charges it. A stream that ends in an error reporting its response is tracked instead
// (TestPostLLMHookChargesABackgroundResponseOnceWhenItsStreamBreaks).
func TestPostLLMHookDoesNotTrackABackgroundCreateWhoseStreamReportsNoResponse(t *testing.T) {
	for _, requestType := range []schemas.RequestType{schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest} {
		t.Run(string(requestType), func(t *testing.T) {
			plugin, bs, reporter := newBackgroundResponsePlugin(t)
			id := "resp_" + string(requestType)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-create-"+string(requestType))
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-create")
			ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-create")
			ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, []string{"budget-create"})
			_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
				RequestType: requestType,
				ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: testBackgroundModel,
					Params: &schemas.ResponsesParameters{Background: new(true)}},
			})
			require.NoError(t, err)
			// The client disconnected after the queued event, so it is the last chunk.
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeCreated,
				Response:    responseObject(id, "queued", 0, 0),
				ExtraFields: schemas.BifrostResponseExtraFields{RequestType: requestType, Provider: schemas.OpenAI, OriginalModelRequested: testBackgroundModel},
			}}, nil)
			require.NoError(t, err)
			sendResponsesCall(t, plugin, "req-read-"+string(requestType), schemas.ResponsesRetrieveRequest, responseObject(id, "completed", 1000, 100))
			require.NoError(t, plugin.Cleanup())

			_, tracked := bs.jobs[responseJobID(id)]
			assert.False(t, tracked, "a %s create is not tracked as a background response", requestType)
			assert.Empty(t, reporter.all(), "and no later read charges it")
		})
	}
}

// sendBrokenResponsesStream drives a background Responses create on provider whose stream ends in an
// error through the plugin the way the gateway does. The error is the stream's final chunk and
// reports run, the stored run the stream started, as the provider hands it over, with billed, the
// usage the stream was charged for, when it was charged any. providerCall runs between the two hooks.
func sendBrokenResponsesStream(t *testing.T, plugin *LoggerPlugin, requestID string, provider schemas.ModelProvider, run *schemas.BifrostPassthroughJob, billed *schemas.BifrostLLMUsage, providerCall func(ctx *schemas.BifrostContext)) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-"+requestID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-"+requestID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, []string{"budget-" + requestID})
	ctx.SetValue(schemas.BifrostContextKeyGovernanceRateLimitIDs, []string{"rl-" + requestID})
	_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: schemas.ResponsesStreamRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: provider, Model: testBackgroundModel,
			Params: &schemas.ResponsesParameters{Background: new(true)}},
	})
	require.NoError(t, err)
	if providerCall != nil {
		providerCall(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, _, err = plugin.PostLLMHook(ctx, nil, &schemas.BifrostError{
		StatusCode: new(502),
		Error:      &schemas.ErrorField{Message: schemas.ErrProviderStreamTruncated},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType: schemas.ResponsesStreamRequest,
			Provider:    provider,
			RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: testBackgroundModel},
			BilledUsage: billed,
			ProviderJob: run,
		},
	})
	require.NoError(t, err)
}

// A background create keeps running when its stream breaks or its client leaves, and is charged
// once, the same as a unary background create. The error that ends the stream records the response
// with the tool settings its create kept, the stream's own row charges nothing, and the first read
// that finds the response finished charges the limits the create was admitted under. A stream that
// was already charged usage of its own was charged from it: its response is not recorded, and no
// later read charges it again.
func TestPostLLMHookChargesABackgroundResponseOnceWhenItsStreamBreaks(t *testing.T) {
	const settings = `{"tools":[{"type":"image_generation","model":"gpt-image-1-mini"}]}`
	// started is the background response a stream reports when it ends before the response does.
	started := func(id string) *schemas.BifrostPassthroughJob {
		return &schemas.BifrostPassthroughJob{ID: id, Status: "queued", Created: true, PollPath: "/v1/responses/" + id}
	}

	t.Run("the stream charged nothing", func(t *testing.T) {
		plugin, bs, reporter := newBackgroundResponsePlugin(t)
		sendBrokenResponsesStream(t, plugin, "req-bgs-create", schemas.OpenAI, started("resp_bgs"), nil, func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyResponsesToolPricingContext, settings)
		})

		job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bgs"))
		require.NoError(t, err, "the broken stream records its response as a background response")
		assert.Equal(t, cstables.ProviderJobKindResponse, job.Kind)
		assert.Equal(t, testBackgroundModel, job.Model)
		assert.Equal(t, "queued", job.ProviderStatus)
		assert.Equal(t, cstables.ProviderJobAccountingStatusPending, job.AccountingStatus)
		assert.Equal(t, "key-req-bgs-create", job.SelectedKeyID)
		require.NotNil(t, job.VirtualKeyID)
		assert.Equal(t, "vk-req-bgs-create", *job.VirtualKeyID)
		require.NotNil(t, job.SourceLogID)
		assert.Equal(t, "req-bgs-create", *job.SourceLogID)
		require.NotNil(t, job.NextCheckAt, "an unfinished response is left due for the sweeper")
		require.NotNil(t, job.Params, "the tool settings the create kept are saved with the job")
		assert.JSONEq(t, settings, *job.Params)
		_, asInteraction := bs.jobs[cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.OpenAI), "resp_bgs")]
		assert.False(t, asInteraction, "a background response is not recorded as an interaction")
		assert.Empty(t, reporter.all(), "the broken stream charges nothing for the response")

		sendResponsesCall(t, plugin, "req-bgs-poll-1", schemas.ResponsesRetrieveRequest, responseObject("resp_bgs", "completed", 42000, 9000))
		reports := reporter.all()
		require.Len(t, reports, 1, "the first read that finds the response finished charges it")
		assert.Equal(t, int64(51000), reports[0].TokensUsed)
		assert.InDelta(t, backgroundCost(42000, 9000), reports[0].Cost, 1e-9)
		assert.Equal(t, []string{"budget-req-bgs-create"}, reports[0].BudgetIDs, "the create's budgets are charged, not the reader's")
		assert.Equal(t, []string{"rl-req-bgs-create"}, reports[0].RateLimitIDs)
		assert.True(t, reports[0].SkipRequestCount, "the stream already counted as the request")

		sendResponsesCall(t, plugin, "req-bgs-poll-2", schemas.ResponsesRetrieveRequest, responseObject("resp_bgs", "completed", 42000, 9000))
		assert.Len(t, reporter.all(), 1, "a later read charges nothing more")
		require.NoError(t, plugin.Cleanup())

		row, err := plugin.store.FindByID(context.Background(), responseSettlementID("resp_bgs"))
		require.NoError(t, err, "the response's cost row is written")
		require.NotNil(t, row.Cost)
		assert.InDelta(t, backgroundCost(42000, 9000), *row.Cost, 1e-9)
		require.NotNil(t, row.ParentRequestID)
		assert.Equal(t, "req-bgs-create", *row.ParentRequestID, "the cost sits under the stream that created the response")
		stream, err := plugin.store.FindByID(context.Background(), "req-bgs-create")
		require.NoError(t, err)
		assert.True(t, stream.Cost == nil || *stream.Cost == 0, "the stream's row carries no cost of its own: cost=%v", stream.Cost)
	})

	t.Run("the stream charged usage of its own", func(t *testing.T) {
		plugin, bs, reporter := newBackgroundResponsePlugin(t)
		sendBrokenResponsesStream(t, plugin, "req-bgs-billed", schemas.OpenAI, started("resp_bgs_billed"),
			&schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}, nil)
		sendResponsesCall(t, plugin, "req-bgs-billed-poll", schemas.ResponsesRetrieveRequest, responseObject("resp_bgs_billed", "completed", 42000, 9000))
		require.NoError(t, plugin.Cleanup())

		_, tracked := bs.jobs[responseJobID("resp_bgs_billed")]
		assert.False(t, tracked, "a stream charged usage of its own does not record its response")
		assert.Empty(t, reporter.all(), "no read charges the response again")
		stream, err := plugin.store.FindByID(context.Background(), "req-bgs-billed")
		require.NoError(t, err)
		require.NotNil(t, stream.Cost, "the stream's row carries the usage it was charged")
		assert.InDelta(t, backgroundCost(1000, 100), *stream.Cost, 1e-9)
	})

	// A stored interaction a stream leaves running is read back at its own path, and stays with
	// interaction accounting.
	t.Run("an interaction stays an interaction", func(t *testing.T) {
		plugin, bs, _ := newBackgroundResponsePlugin(t)
		sendBrokenResponsesStream(t, plugin, "req-int-create", schemas.Gemini,
			&schemas.BifrostPassthroughJob{ID: "v1_int", Status: "in_progress", Created: true, PollPath: "/interactions/v1_int"}, nil, nil)
		require.NoError(t, plugin.Cleanup())

		_, asInteraction := bs.jobs[cstables.ProviderJobID(cstables.ProviderJobKindInteraction, string(schemas.Gemini), "v1_int")]
		assert.True(t, asInteraction, "the interaction is recorded for interaction accounting")
		_, asResponse := bs.jobs[cstables.ProviderJobID(cstables.ProviderJobKindResponse, string(schemas.Gemini), "v1_int")]
		assert.False(t, asResponse, "an interaction is not recorded as a background response")
	})
}

// The docs also say a response Bifrost stopped polling because the provider refused it stays
// uncharged when a later retrieve finds it finished, while one it stopped polling only because it
// ran out of attempts is charged by that retrieve.
func TestPostLLMHookLeavesAResponseParkedOnRefusalUncharged(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		charged bool
	}{
		{jobaccounting.UnpriceableReasonResponseAccessDenied, false},
		{jobaccounting.UnpriceableReasonMaxPollAttempts, true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			plugin, bs, reporter := newBackgroundResponsePlugin(t)
			sendResponsesCall(t, plugin, "req-park-create", schemas.ResponsesRequest, responseObject("resp_park", "queued", 0, 0))
			job := bs.jobs[responseJobID("resp_park")]
			require.NotNil(t, job)
			job.AccountingStatus = cstables.ProviderJobAccountingStatusUnpriceable
			job.UnpriceableReason = new(tc.reason)
			sendResponsesCall(t, plugin, "req-park-read", schemas.ResponsesRetrieveRequest, responseObject("resp_park", "completed", 1000, 100))
			require.NoError(t, plugin.Cleanup())
			if tc.charged {
				assert.Len(t, reporter.all(), 1, "a response parked only for running out of attempts is charged by the read that finds it finished")
			} else {
				assert.Empty(t, reporter.all(), "a response parked because the provider refused it stays uncharged")
			}
		})
	}
}

// A retrieve never starts tracking a response: one with no row was created somewhere else, or
// before this build, and reading it is not grounds to charge the reader.
func TestPostLLMHookIgnoresAResponseItNeverSawCreatedInBackground(t *testing.T) {
	plugin, bs, reporter := newBackgroundResponsePlugin(t)

	sendResponsesCall(t, plugin, "req-foreign-running", schemas.ResponsesRetrieveRequest, responseObject("resp_foreign", "in_progress", 0, 0))
	sendResponsesCall(t, plugin, "req-foreign-done", schemas.ResponsesRetrieveRequest, responseObject("resp_foreign", "completed", 10, 5))
	require.NoError(t, plugin.Cleanup())

	assert.Empty(t, bs.jobs, "a read must not start tracking a response")
	assert.Empty(t, reporter.all())
}

// Gemini and Vertex serve Responses requests through the Interactions API, so a Responses result
// that carries a ProviderJob is a stored Interactions run, which interaction accounting records and
// settles. It must not also be recorded as a background response, or the run is billed twice.
func TestPostLLMHookLeavesAnInteractionsRunToInteractionAccounting(t *testing.T) {
	plugin, bs, _ := newBackgroundResponsePlugin(t)

	running := responseObject("resp_run", "in_progress", 0, 0)
	running.ProviderJob = &schemas.BifrostPassthroughJob{ID: "v1_run"}
	sendResponsesCall(t, plugin, "req-run-create", schemas.ResponsesRequest, running)
	finished := responseObject("resp_run", "completed", 10, 5)
	finished.ProviderJob = &schemas.BifrostPassthroughJob{ID: "v1_run", Terminal: true}
	sendResponsesCall(t, plugin, "req-run-read", schemas.ResponsesRetrieveRequest, finished)
	require.NoError(t, plugin.Cleanup())

	_, recorded := bs.jobs[responseJobID("resp_run")]
	assert.False(t, recorded, "an Interactions run must not get a background response row")
}

// A background response that is cancelled or fails settles whatever its final object reports,
// which may be nothing, and is then finished: no later read or sweep charges or retries it.
func TestPostLLMHookSettlesACancelledOrFailedBackgroundResponseAndStops(t *testing.T) {
	cases := []struct {
		name, status  string
		endedBy       schemas.RequestType
		input, output int
	}{
		{"cancelled before it ran", "cancelled", schemas.ResponsesCancelRequest, 0, 0},
		{"failed with no usage", "failed", schemas.ResponsesRetrieveRequest, 0, 0},
		{"failed after using tokens", "failed", schemas.ResponsesRetrieveRequest, 3000, 100},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugin, bs, reporter := newBackgroundResponsePlugin(t)
			id := "resp_end_" + string(rune('a'+i))

			sendResponsesCall(t, plugin, "req-end-create", schemas.ResponsesRequest, responseObject(id, "queued", 0, 0))
			sendResponsesCall(t, plugin, "req-end-final", tc.endedBy, responseObject(id, tc.status, tc.input, tc.output))
			sendResponsesCall(t, plugin, "req-end-again", schemas.ResponsesRetrieveRequest, responseObject(id, tc.status, tc.input, tc.output))
			require.NoError(t, plugin.Cleanup())

			job, err := bs.GetProviderJob(context.Background(), responseJobID(id))
			require.NoError(t, err)
			assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus, "the response is settled, not retried")
			assert.Equal(t, tc.status, job.ProviderStatus)

			reports := reporter.all()
			require.Len(t, reports, 1)
			assert.Equal(t, int64(tc.input+tc.output), reports[0].TokensUsed)
			assert.InDelta(t, backgroundCost(tc.input, tc.output), reports[0].Cost, 1e-9)
			assert.Equal(t, []string{"budget-req-end-create"}, reports[0].BudgetIDs)
		})
	}
}

// A streamed retrieve ends on the event that carries the finished response, and settles it the same
// way a plain retrieve does.
func TestPostLLMHookSettlesABackgroundResponseFromAStreamedRetrieve(t *testing.T) {
	plugin, bs, reporter := newBackgroundResponsePlugin(t)

	sendResponsesCall(t, plugin, "req-sr-create", schemas.ResponsesRequest, responseObject("resp_sr", "in_progress", 0, 0))
	sendResponsesCall(t, plugin, "req-sr-stream", schemas.ResponsesRetrieveStreamRequest, responseObject("resp_sr", "completed", 2000, 300))
	sendResponsesCall(t, plugin, "req-sr-again", schemas.ResponsesRetrieveRequest, responseObject("resp_sr", "completed", 2000, 300))
	require.NoError(t, plugin.Cleanup())

	job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_sr"))
	require.NoError(t, err)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	reports := reporter.all()
	require.Len(t, reports, 1)
	assert.Equal(t, int64(2300), reports[0].TokensUsed)
	assert.InDelta(t, backgroundCost(2000, 300), reports[0].Cost, 1e-9)
	assert.Equal(t, []string{"budget-req-sr-create"}, reports[0].BudgetIDs)
}

// A background create saves the tool settings pricing will need on its job row. The read that
// later finds the response finished carries no request, so this is the only place they survive.
// A create with no such settings saves nothing.
func TestPostLLMHookSavesToolPricingSettingsOfABackgroundResponse(t *testing.T) {
	plugin, bs, _ := newBackgroundResponsePlugin(t)
	const settings = `{"tools":[{"type":"image_generation","model":"gpt-image-1-mini"}]}`

	sendResponsesCallWith(t, plugin, "req-bg-tools", schemas.ResponsesRequest, responseObject("resp_bg_tools", "queued", 0, 0), func(ctx *schemas.BifrostContext) {
		ctx.SetValue(schemas.BifrostContextKeyResponsesToolPricingContext, settings)
	})
	job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg_tools"))
	require.NoError(t, err)
	require.NotNil(t, job.Params, "the tool settings are saved with the job")
	assert.JSONEq(t, settings, *job.Params)

	sendResponsesCall(t, plugin, "req-bg-plain", schemas.ResponsesRequest, responseObject("resp_bg_plain", "queued", 0, 0))
	plain, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg_plain"))
	require.NoError(t, err)
	assert.Nil(t, plain.Params)
	require.NoError(t, plugin.Cleanup())
}

// A create served through a key alias saves the alias on the job row, with the canonical model
// name the alias is priced at, because the read that later settles the response resolves no
// alias of its own. The tool settings share the same column and are kept alongside it.
func TestPostLLMHookSavesTheResolvedAliasOfABackgroundResponse(t *testing.T) {
	plugin, bs, _ := newBackgroundResponsePlugin(t)
	aliased := func(id string) *schemas.BifrostResponsesResponse {
		resp := responseObject(id, "queued", 0, 0)
		resp.ExtraFields.RoutingInfo = schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "team-default",
			ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "deployment-7f3a", ModelName: new("gpt-4o-mini")}}
		return resp
	}

	sendResponsesCall(t, plugin, "req-bg-alias", schemas.ResponsesRequest, aliased("resp_bg_alias"))
	job, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg_alias"))
	require.NoError(t, err)
	require.NotNil(t, job.Params, "the alias is saved with the job")
	assert.JSONEq(t, `{"routing":{"model":"team-default","resolved_key_alias":{"model_id":"deployment-7f3a","model_name":"gpt-4o-mini"}}}`, *job.Params)

	const settings = `{"tools":[{"type":"image_generation","model":"gpt-image-1-mini"}]}`
	sendResponsesCallWith(t, plugin, "req-bg-alias-tools", schemas.ResponsesRequest, aliased("resp_bg_alias_tools"), func(ctx *schemas.BifrostContext) {
		ctx.SetValue(schemas.BifrostContextKeyResponsesToolPricingContext, settings)
	})
	both, err := bs.GetProviderJob(context.Background(), responseJobID("resp_bg_alias_tools"))
	require.NoError(t, err)
	require.NotNil(t, both.Params)
	assert.JSONEq(t, `{"tools":[{"type":"image_generation","model":"gpt-image-1-mini"}],"routing":{"model":"team-default","resolved_key_alias":{"model_id":"deployment-7f3a","model_name":"gpt-4o-mini"}}}`, *both.Params)
	require.NoError(t, plugin.Cleanup())
}

// The job rows a video and an interaction leave behind name the counters their create was charged to.
func TestVideoAndInteractionJobsNameTheCountersTheirCreateCharged(t *testing.T) {
	plugin, bs := newVideoLifecyclePlugin(t)
	entry := &logstore.Log{ID: "req", Provider: string(schemas.OpenAI), Model: "m", LimitRefs: testLimitRefs}
	plugin.recordVideoJobLifecycle(entry, &schemas.BifrostResponse{VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{ID: "v", Status: schemas.VideoStatusQueued}}, schemas.VideoGenerationRequest)
	plugin.recordInteractionJob(entry, &schemas.BifrostPassthroughJob{ID: "i", Status: "in_progress", Created: true})
	for kind, id := range map[string]string{cstables.ProviderJobKindVideo: "v", cstables.ProviderJobKindInteraction: "i"} {
		job, err := bs.GetProviderJob(t.Context(), cstables.ProviderJobID(kind, "openai", id))
		require.NoError(t, err)
		require.Equal(t, testLimitRefs, job.LimitRefs, kind)
	}
}
