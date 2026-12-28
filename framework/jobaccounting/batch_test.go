package jobaccounting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAccountingStore struct {
	logs             map[string]*logstore.Log
	jobs             map[string]*cstables.TableProviderJob
	failCompleteOnce bool
	// failCompleteAlways models a settlement that keeps failing (a wedged store, a
	// deleted budget), which is what the accounting retry budget has to bound.
	failCompleteAlways bool
	failGetOnce        bool
	// failUnpriceable models the unpriceable marker write failing, which is the one
	// path that used to return without releasing the runner fence.
	failUnpriceable bool
}

func newFakeAccountingStore() *fakeAccountingStore {
	return &fakeAccountingStore{
		logs: make(map[string]*logstore.Log),
		jobs: make(map[string]*cstables.TableProviderJob),
	}
}

func (s *fakeAccountingStore) CreateIfNotExists(ctx context.Context, entry *logstore.Log) error {
	if _, ok := s.logs[entry.ID]; ok {
		return nil
	}
	copied := *entry
	s.logs[entry.ID] = &copied
	return nil
}

func (s *fakeAccountingStore) FindByID(ctx context.Context, id string) (*logstore.Log, error) {
	entry, ok := s.logs[id]
	if !ok {
		return nil, logstore.ErrNotFound
	}
	copied := *entry
	return &copied, nil
}

func (s *fakeAccountingStore) UpsertProviderJob(ctx context.Context, job *cstables.TableProviderJob) error {
	if job.ID == "" {
		job.ID = cstables.ProviderJobID(job.Kind, job.Provider, job.JobID)
	}
	existing, ok := s.jobs[job.ID]
	if !ok {
		copied := *job
		if copied.AccountingStatus == "" {
			copied.AccountingStatus = cstables.ProviderJobAccountingStatusPending
		}
		s.jobs[job.ID] = &copied
		return nil
	}
	if existing.Kind == cstables.ProviderJobKindRelay &&
		(existing.AccountingStatus == cstables.ProviderJobAccountingStatusAccounted || existing.AccountingStatus == cstables.ProviderJobAccountingStatusUnpriceable) {
		return nil
	}
	if job.ProviderStatus != "" {
		existing.ProviderStatus = job.ProviderStatus
	}
	if job.OutputFileID != nil {
		existing.OutputFileID = job.OutputFileID
	}
	if job.NextCheckAt != nil {
		existing.NextCheckAt = job.NextCheckAt
	}
	if job.PollAttempts > 0 && existing.Kind != cstables.ProviderJobKindRelay {
		existing.PollAttempts = job.PollAttempts
	}
	// Refresh updated_at like the real store does. This is deliberately unfenced,
	// which is exactly why claim staleness must not be measured on it.
	existing.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *fakeAccountingStore) IncrementProviderJobPollAttempts(_ context.Context, jobID string) error {
	if job, ok := s.jobs[jobID]; ok {
		job.PollAttempts++
	}
	return nil
}

func (s *fakeAccountingStore) GetProviderJob(ctx context.Context, jobID string) (*cstables.TableProviderJob, error) {
	if s.failGetOnce {
		s.failGetOnce = false
		return nil, errors.New("transient read failure")
	}
	job, ok := s.jobs[jobID]
	if !ok {
		// The config store answers a missing row with ErrNotFound.
		return nil, fmt.Errorf("missing batch job: %w", configstore.ErrNotFound)
	}
	copied := *job
	return &copied, nil
}

func (s *fakeAccountingStore) ListDueProviderJobs(ctx context.Context, kind, provider string, now time.Time, limit int) ([]*cstables.TableProviderJob, error) {
	var jobs []*cstables.TableProviderJob
	if kind == "" {
		kind = cstables.ProviderJobKindBatch
	}
	for _, job := range s.jobs {
		// Mirror the real store: a sweeper only ever sees its own kind's rows.
		jobKind := job.Kind
		if jobKind == "" {
			jobKind = cstables.ProviderJobKindBatch
		}
		if jobKind != kind {
			continue
		}
		if provider != "" && job.Provider != provider {
			continue
		}
		if job.NextCheckAt == nil || job.NextCheckAt.After(now) {
			continue
		}
		if job.AccountingStatus == cstables.ProviderJobAccountingStatusAccounted || job.AccountingStatus == cstables.ProviderJobAccountingStatusUnpriceable {
			continue
		}
		// Hand back a detached copy: a real store returns rows, not live pointers.
		// Returning the map pointer would let sweeper mutations persist without an
		// UpsertProviderJob and hide missing-write bugs.
		copied := *job
		jobs = append(jobs, &copied)
		if limit > 0 && len(jobs) >= limit {
			break
		}
	}
	return jobs, nil
}

func (s *fakeAccountingStore) ClaimProviderJob(ctx context.Context, jobID, runnerID string, staleBefore time.Time, allowUnpriceable bool) (bool, error) {
	// Mirror the real store, which refuses a blank runner id. Without this the fake
	// is more permissive than production and a caller that never claims anything
	// looks fine in tests while failing against a real database.
	if runnerID == "" {
		return false, errors.New("runner id is required")
	}
	entry, ok := s.jobs[jobID]
	if !ok {
		return false, errors.New("missing batch job")
	}
	if entry.AccountingStatus == cstables.ProviderJobAccountingStatusAccounted {
		return false, nil
	}
	// "unpriceable" is a stop-polling marker, not a refusal of money: a caller
	// holding real results may re-drive it. Mirrors the real store's allowUnpriceable.
	if entry.AccountingStatus == cstables.ProviderJobAccountingStatusUnpriceable && !allowUnpriceable {
		return false, nil
	}
	// Staleness reads claimed_at, never updated_at — mirroring the real store, where
	// updated_at is refreshed by the unfenced UpsertProviderJob and so cannot be trusted
	// to represent claim age.
	if entry.AccountingStatus == cstables.ProviderJobAccountingStatusProcessing &&
		entry.ClaimedAt != nil && entry.ClaimedAt.After(staleBefore) {
		return false, nil
	}
	now := time.Now().UTC()
	rid := runnerID
	entry.AccountingStatus = cstables.ProviderJobAccountingStatusProcessing
	entry.RunnerID = &rid
	entry.ClaimedAt = &now
	entry.LastError = nil
	entry.UpdatedAt = now
	return true, nil
}

func (s *fakeAccountingStore) ownedJob(id, runnerID string) (*cstables.TableProviderJob, error) {
	entry, ok := s.jobs[id]
	if !ok {
		return nil, errors.New("missing batch job")
	}
	if entry.RunnerID == nil || *entry.RunnerID != runnerID {
		return nil, errors.New("stale runner")
	}
	return entry, nil
}

func (s *fakeAccountingStore) MarkProviderJobAggregateLogWritten(ctx context.Context, id, runnerID string) error {
	entry, err := s.ownedJob(id, runnerID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	entry.AggregateLogWrittenAt = &now
	return nil
}

func (s *fakeAccountingStore) MarkProviderJobGovernanceReported(ctx context.Context, id, runnerID string) error {
	entry, err := s.ownedJob(id, runnerID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	entry.GovernanceReportedAt = &now
	return nil
}

func (s *fakeAccountingStore) CompleteProviderJob(ctx context.Context, id, runnerID string) error {
	entry, err := s.ownedJob(id, runnerID)
	if err != nil {
		return err
	}
	if s.failCompleteOnce {
		s.failCompleteOnce = false
		return errors.New("complete failed")
	}
	if s.failCompleteAlways {
		return errors.New("complete failed")
	}
	entry.AccountingStatus = cstables.ProviderJobAccountingStatusAccounted
	entry.RunnerID = nil
	entry.ClaimedAt = nil
	return nil
}

func (s *fakeAccountingStore) MarkProviderJobUnpriceable(ctx context.Context, id, runnerID, reason string, err error) error {
	if s.failUnpriceable {
		return errors.New("unpriceable marker write failed")
	}
	entry, ownErr := s.ownedJob(id, runnerID)
	if ownErr != nil {
		return ownErr
	}
	entry.AccountingStatus = cstables.ProviderJobAccountingStatusUnpriceable
	entry.UnpriceableReason = &reason
	entry.RunnerID = nil
	entry.ClaimedAt = nil
	return nil
}

func (s *fakeAccountingStore) FailProviderJob(ctx context.Context, id, runnerID string, err error) error {
	// A database call on a dead context fails, as the real one does.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Fenced on runnerID like the real finishProviderJob: a stale runner must not be
	// able to release another runner's live claim.
	entry, ownErr := s.ownedJob(id, runnerID)
	if ownErr != nil {
		return ownErr
	}
	entry.AccountingStatus = cstables.ProviderJobAccountingStatusError
	entry.RunnerID = nil
	entry.ClaimedAt = nil
	return nil
}

type fakePricing struct{}

// Video rates for the settler tests: a per-second, per-clip rate for one known
// model, banded on 1080p, and nothing at all for anything else — enough to
// exercise priced / unpriced / provider-cost-wins without a real catalog.
func (fakePricing) CalculateVideoCostDetails(dims modelcatalog.VideoPricingDimensions, provider schemas.ModelProvider, scopes *modelcatalog.PricingLookupScopes) modelcatalog.VideoCostDetails {
	if dims.ProviderCost != nil && *dims.ProviderCost > 0 {
		return modelcatalog.VideoCostDetails{Cost: *dims.ProviderCost, Priced: true, ProviderCostUsed: true}
	}
	if dims.Model != "sora-2-pro" || dims.Seconds == nil || *dims.Seconds <= 0 {
		return modelcatalog.VideoCostDetails{}
	}
	rate := 0.30
	if dims.Size == "1920x1080" {
		rate = 0.70
	}
	return modelcatalog.VideoCostDetails{
		Cost:   float64(*dims.Seconds) * rate * float64(max(1, dims.OutputCount)),
		Priced: true,
	}
}

// Interaction rates for the settler tests: one agent priced per token at the standard (not batch)
// rate, and nothing for anything else. It prices only what a passthrough read would have carried.
func (fakePricing) CalculateCostBreakdown(result *schemas.BifrostResponse, scopes *modelcatalog.PricingLookupScopes) *schemas.BifrostCost {
	// A background response is priced as the Responses response its final read returned.
	if result != nil && result.ResponsesResponse != nil {
		usage := result.ResponsesResponse.Usage
		if usage == nil || result.ResponsesResponse.ExtraFields.RoutingInfo.Model != backgroundModel {
			return nil
		}
		return &schemas.BifrostCost{TotalCost: responseCost(usage.InputTokens, usage.OutputTokens)}
	}
	if result == nil || result.PassthroughResponse == nil || result.PassthroughResponse.PassthroughUsage == nil {
		return nil
	}
	usage := result.PassthroughResponse.PassthroughUsage.LLMUsage
	if usage == nil || result.PassthroughResponse.ExtraFields.RoutingInfo.Model != "deep-research-preview-04-2026" {
		return nil
	}
	total := float64(usage.PromptTokens)*0.000002 + float64(usage.CompletionTokens)*0.000012
	return &schemas.BifrostCost{TotalCost: total}
}

func (fakePricing) CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *modelcatalog.PricingLookupScopes) modelcatalog.BatchCostDetails {
	if usage == nil || requestType != schemas.BatchResultsRequest {
		return modelcatalog.BatchCostDetails{}
	}
	if usage.Cost != nil {
		return modelcatalog.BatchCostDetails{Cost: usage.Cost.TotalCost, Priced: true, ProviderCostUsed: true}
	}
	inputRate := 0.00001
	outputRate := 0.00002
	switch model {
	case "gpt-4o-mini":
		inputRate = 0.000005
		outputRate = 0.000010
	case "gpt-4o":
	case "claude-3-5-haiku":
	case "amazon.nova-lite-v1:0":
	case "gemini-2.0-flash":
	default:
		return modelcatalog.BatchCostDetails{}
	}
	return modelcatalog.BatchCostDetails{
		Cost:                      float64(usage.PromptTokens)*inputRate + float64(usage.CompletionTokens)*outputRate,
		Priced:                    true,
		InputCostPerTokenBatches:  &inputRate,
		OutputCostPerTokenBatches: &outputRate,
	}
}

type fakeAggregateLogWriter struct {
	emitted []*logstore.Log
}

func (w *fakeAggregateLogWriter) EmitAggregateLog(ctx context.Context, entry *logstore.Log) {
	copied := *entry
	w.emitted = append(w.emitted, &copied)
}

type fakeUsageReporter struct {
	reports []UsageReport
}

type requestTypePricing struct {
	requestTypes []schemas.RequestType
}

func (p *requestTypePricing) CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *modelcatalog.PricingLookupScopes) modelcatalog.BatchCostDetails {
	p.requestTypes = append(p.requestTypes, requestType)
	return modelcatalog.BatchCostDetails{Cost: float64(usage.PromptTokens), Priced: true}
}

// This fake exists to record batch request types; interaction pricing is fakePricing's job.
func (p *requestTypePricing) CalculateCostBreakdown(result *schemas.BifrostResponse, scopes *modelcatalog.PricingLookupScopes) *schemas.BifrostCost {
	return nil
}

// This fake exists to record batch request types; video pricing is fakePricing's job.
func (p *requestTypePricing) CalculateVideoCostDetails(dims modelcatalog.VideoPricingDimensions, provider schemas.ModelProvider, scopes *modelcatalog.PricingLookupScopes) modelcatalog.VideoCostDetails {
	return modelcatalog.VideoCostDetails{}
}

// geoPricing prices a batch row at one per prompt token and records the
// processing region each row's usage carried.
type geoPricing struct {
	requestTypePricing
	geos []string
}

func (p *geoPricing) CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *modelcatalog.PricingLookupScopes) modelcatalog.BatchCostDetails {
	geo := ""
	if usage.InferenceGeo != nil {
		geo = *usage.InferenceGeo
	}
	p.geos = append(p.geos, geo)
	return modelcatalog.BatchCostDetails{Cost: float64(usage.PromptTokens), Priced: true}
}

// A batch sent to a regional processing endpoint prices every result with that
// region, records it on the aggregate row, and repricing that row applies it again.
func TestAccountBatchResults_CarriesInferenceGeo(t *testing.T) {
	store := newFakeAccountingStore()
	pricing := &geoPricing{}
	summary, err := AccountBatchResults(context.Background(), store, store, pricing, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_us",
		FallbackModel: "gpt-4o-mini",
		ClaimedBy:     "test-node",
		Payload: BatchPayload{
			Endpoint:     schemas.BatchEndpointChatCompletions,
			Results:      []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9), openAIResult(200, "gpt-4o", 20, 5)},
			InferenceGeo: schemas.InferenceGeoUS,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, []string{schemas.InferenceGeoUS, schemas.InferenceGeoUS}, pricing.geos)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_us")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.InferenceGeo)
	assert.Equal(t, schemas.InferenceGeoUS, *logged.InferenceGeo)

	repricing := &geoPricing{}
	repriced, err := RepriceLog(logged, repricing)
	require.NoError(t, err)
	require.NotNil(t, repriced)
	assert.Equal(t, []string{schemas.InferenceGeoUS, schemas.InferenceGeoUS}, repricing.geos)
}

// A batch on the global endpoint carries no region, so nothing is uplifted.
func TestAccountBatchResults_NoInferenceGeo(t *testing.T) {
	store := newFakeAccountingStore()
	pricing := &geoPricing{}
	_, err := AccountBatchResults(context.Background(), store, store, pricing, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_global",
		FallbackModel: "gpt-4o-mini",
		ClaimedBy:     "test-node",
		Payload:       BatchPayload{Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{""}, pricing.geos)
	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_global")]
	require.NotNil(t, logged)
	assert.Nil(t, logged.InferenceGeo)
}

// The sweeper's settlement payload takes the region from the results fetch's routing info.
func TestSettleablePoll_CarriesInferenceGeo(t *testing.T) {
	results := &schemas.BifrostBatchResultsResponse{
		Results:     []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		ExtraFields: schemas.BifrostResponseExtraFields{RoutingInfo: schemas.RoutingInfo{ProcessingRegion: schemas.ProcessingRegionEU}},
	}
	poll := settleablePoll(&cstables.TableProviderJob{Endpoint: string(schemas.BatchEndpointChatCompletions)}, &schemas.BifrostBatchRetrieveResponse{}, results)
	payload, ok := poll.Payload.(BatchPayload)
	require.True(t, ok)
	assert.Equal(t, schemas.InferenceGeoEU, payload.InferenceGeo)
}

func (r *fakeUsageReporter) ReportUsage(ctx context.Context, report UsageReport) error {
	r.reports = append(r.reports, report)
	return nil
}

func TestAccountBatchResults_OpenAIAggregatesAndWritesOnce(t *testing.T) {
	store := newFakeAccountingStore()
	baseLog := &logstore.Log{
		ID:              "request-1",
		Provider:        string(schemas.OpenAI),
		Model:           "gpt-4o-mini",
		SelectedKeyID:   "key-1",
		SelectedKeyName: "primary",
	}

	req := JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_123",
		FallbackModel: "gpt-4o-mini",
		BaseLog:       baseLog,
		ClaimedBy:     "test-node",
		Now:           time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC),
		Payload: BatchPayload{
			RequestCounts: &schemas.BatchRequestCounts{Total: 3, Completed: 2, Failed: 1},
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 18, 9),
				openAIResult(200, "gpt-4o", 20, 5),
				openAIResult(500, "gpt-4o-mini", 100, 100),
			},
		},
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 38, summary.Usage.PromptTokens)
	assert.Equal(t, 14, summary.Usage.CompletionTokens)
	assert.Equal(t, 52, summary.Usage.TotalTokens)
	assert.InDelta(t, 0.00048, summary.Cost, 1e-12)
	require.Len(t, store.logs, 1)

	logEntry := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_123")]
	require.NotNil(t, logEntry)
	assert.Equal(t, "request-1", *logEntry.ParentRequestID)
	assert.Equal(t, string(schemas.BatchResultsRequest), logEntry.Object)
	assert.Equal(t, "mixed", logEntry.Model)
	assert.Equal(t, summary.Cost, *logEntry.Cost)
	assert.Equal(t, "key-1", logEntry.SelectedKeyID)
	require.NotNil(t, logEntry.BatchDebugParsed)
	require.NotNil(t, logEntry.BatchDebugParsed.Accounting)
	assert.Equal(t, "batch_123", logEntry.BatchDebugParsed.BatchID)
	assert.Nil(t, logEntry.MetadataParsed, "batch detail belongs in batch_debug, not the caller-owned metadata bag")
	require.NotNil(t, logEntry.BatchDebugParsed.RequestCounts)
	assert.Equal(t, schemas.BatchRequestCounts{Total: 3, Completed: 2, Failed: 1}, *logEntry.BatchDebugParsed.RequestCounts)
	breakdown := logEntry.BatchDebugParsed.Accounting.ModelBreakdowns
	require.Contains(t, breakdown, "gpt-4o-mini")
	assert.Equal(t, 1, breakdown["gpt-4o-mini"].RequestCount, "the 500-status gpt-4o-mini result is failed, not priced")
	assert.Equal(t, 18, breakdown["gpt-4o-mini"].Usage.PromptTokens)
	assert.Equal(t, 9, breakdown["gpt-4o-mini"].Usage.CompletionTokens)
	require.NotNil(t, breakdown["gpt-4o-mini"].Cost)
	assert.InDelta(t, 0.00018, *breakdown["gpt-4o-mini"].Cost, 1e-12)
	require.Contains(t, breakdown, "gpt-4o")
	assert.Equal(t, 1, breakdown["gpt-4o"].RequestCount)

	// A repeat call (e.g. a second /results fetch) does not win the claim and
	// writes nothing new, but still mirrors the already-settled price so the
	// caller can display it.
	second, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.False(t, second.Claimed)
	assert.False(t, second.Accounted)
	assert.Len(t, store.logs, 1)
	assert.Equal(t, summary.Cost, second.Cost)
	assert.True(t, second.Complete)
	assert.Equal(t, summary.Usage, second.Usage)
	assert.Equal(t, summary.ModelBreakdowns, second.ModelBreakdowns)
}

func TestAccountBatchResults_MissingModelMarksUnpriceable(t *testing.T) {
	store := newFakeAccountingStore()
	result := openAIResult(200, "", 18, 9)

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_missing_model",
		ClaimedBy:     "test-node",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{result},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Accounted)
	assert.Equal(t, UnpriceableReasonMissingModel, summary.UnpriceableReason)

	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_missing_model")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonMissingModel, *job.UnpriceableReason)

	// Tokens were consumed, so the row is still logged rather than dropped. Unlike
	// the missing-rates case this one is not backfillable — there is no model to
	// look up — so the row is a record of the usage, not a recoverable cost.
	require.Len(t, store.logs, 1)
	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_missing_model")]
	require.NotNil(t, logged)
	assert.Nil(t, logged.Cost)
	assert.Equal(t, 18, logged.PromptTokens)
	assert.Equal(t, 9, logged.CompletionTokens)
}

func TestAccountBatchResults_MissingBatchPricingMarksUnpriceable(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_missing_pricing",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "unknown-model", 18, 9)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Accounted)
	assert.Equal(t, UnpriceableReasonMissingBatchPricing, summary.UnpriceableReason)

	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_missing_pricing")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonMissingBatchPricing, *job.UnpriceableReason)

	// The model is known, only its batch rates are missing — so the row is logged
	// with an unknown cost and stays attributable, which is exactly what the
	// missing-cost backfill needs to price it once rates are added.
	require.Len(t, store.logs, 1, "usage we could not price must still be logged, not dropped")
	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_missing_pricing")]
	require.NotNil(t, logged)
	assert.Nil(t, logged.Cost, "cost must be unknown (nil), not zero")
	assert.Equal(t, "unknown-model", logged.Model)
	assert.Equal(t, 18, logged.PromptTokens)
	assert.Equal(t, 9, logged.CompletionTokens)

	// The unpriced model still gets a ModelBreakdown entry (Cost nil, Usage set)
	// so a later cost-recalculation pass can reprice it once rates land, instead
	// of its usage only surviving as an anonymous row-level blob.
	require.NotNil(t, logged.BatchDebugParsed)
	require.NotNil(t, logged.BatchDebugParsed.Accounting)
	breakdown, ok := logged.BatchDebugParsed.Accounting.ModelBreakdowns["unknown-model"]
	require.True(t, ok)
	assert.Equal(t, 1, breakdown.RequestCount)
	assert.Equal(t, 18, breakdown.Usage.PromptTokens)
	assert.Equal(t, 9, breakdown.Usage.CompletionTokens)
	assert.Nil(t, breakdown.Cost, "cost must be unknown (nil), not zero, matching the row-level cost")
}

func TestAccountBatchResults_ProviderCostPassthrough(t *testing.T) {
	store := newFakeAccountingStore()
	result := openAIResult(200, "unknown-provider-priced-model", 18, 9)
	result.Response.Body["usage"].(map[string]interface{})["cost"] = map[string]interface{}{
		"total_cost": 0.123,
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_provider_cost",
		ClaimedBy:     "test-node",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{result},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.InDelta(t, 0.123, summary.Cost, 1e-12)

	breakdown := summary.ModelBreakdowns["unknown-provider-priced-model"]
	require.NotNil(t, breakdown.Cost, "provider-supplied cost must still land in the per-model breakdown")
	assert.InDelta(t, 0.123, *breakdown.Cost, 1e-12)
}

func TestAccountBatchResults_ZeroProviderCostIsStillPriced(t *testing.T) {
	store := newFakeAccountingStore()
	result := openAIResult(200, "unknown-provider-priced-model", 18, 9)
	result.Response.Body["usage"].(map[string]interface{})["cost"] = map[string]interface{}{
		"total_cost": 0.0,
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_zero_cost",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{result},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 1, summary.PricedCount)
	assert.Equal(t, 0.0, summary.Cost)
}

func TestAccountBatchResults_AnthropicAggregatesUsage(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.Anthropic,
		ProviderJobID: "anthropic_batch",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				anthropicResult("claude-3-5-haiku", 10, 2, 3, 5),
				anthropicResult("claude-3-5-haiku", 7, 0, 0, 4),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 22, summary.Usage.PromptTokens)
	assert.Equal(t, 9, summary.Usage.CompletionTokens)
	assert.Equal(t, 31, summary.Usage.TotalTokens)
	assert.InDelta(t, 0.00040, summary.Cost, 1e-12)
}

func TestAccountBatchResults_BedrockAggregatesUsageFromResponseBody(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.Bedrock,
		ProviderJobID: "bedrock_batch",
		FallbackModel: "amazon.nova-lite-v1:0",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				bedrockResult("", 12, 6),
				bedrockResult("amazon.nova-lite-v1:0", 8, 2),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 20, summary.Usage.PromptTokens)
	assert.Equal(t, 8, summary.Usage.CompletionTokens)
	assert.Equal(t, 28, summary.Usage.TotalTokens)
	assert.InDelta(t, 0.00036, summary.Cost, 1e-12)
}

func TestAccountBatchResults_BedrockIncludesCacheDetailsInPromptUsage(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.Bedrock,
		ProviderJobID: "bedrock_cache_batch",
		FallbackModel: "amazon.nova-lite-v1:0",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				{
					CustomID: "custom-id",
					Response: &schemas.BatchResultResponse{
						StatusCode: 200,
						Body: map[string]interface{}{
							"usage": map[string]interface{}{
								"inputTokens":  12,
								"outputTokens": 6,
								"totalTokens":  18,
								"cacheDetails": []map[string]interface{}{
									{"inputTokens": 4, "ttl": "5m"},
									{"inputTokens": 3, "ttl": "1h"},
								},
							},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 19, summary.Usage.PromptTokens)
	assert.Equal(t, 6, summary.Usage.CompletionTokens)
	assert.Equal(t, 25, summary.Usage.TotalTokens)
	require.NotNil(t, summary.Usage.PromptTokensDetails)
	assert.Equal(t, 7, summary.Usage.PromptTokensDetails.CachedWriteTokens)
	require.NotNil(t, summary.Usage.PromptTokensDetails.CachedWriteTokenDetails)
	assert.Equal(t, 4, summary.Usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m)
	assert.Equal(t, 3, summary.Usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h)
	assert.InDelta(t, 0.00031, summary.Cost, 1e-12)
}

// TestAccountBatchResults_GeminiAggregatesUsageFromResponseBody verifies that usage metrics
// from Gemini batch response bodies are correctly aggregated.
func TestAccountBatchResults_GeminiAggregatesUsageFromResponseBody(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.Gemini,
		ProviderJobID: "gemini_batch",
		FallbackModel: "gemini-2.0-flash",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				geminiResult(11, 3),
				geminiResult(7, 2),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 18, summary.Usage.PromptTokens)
	assert.Equal(t, 5, summary.Usage.CompletionTokens)
	assert.Equal(t, 23, summary.Usage.TotalTokens)
	assert.InDelta(t, 0.00028, summary.Cost, 1e-12)
}

// TestAccountBatchResults_GeminiWithThinkingTokensPricesAtParityWithChat verifies that a
// Gemini batch row whose completion tokens include reasoning/thinking tokens is priced
// at exact parity with identical usage processed via the chat path.
func TestAccountBatchResults_GeminiWithThinkingTokensPricesAtParityWithChat(t *testing.T) {
	store := newFakeAccountingStore()
	pricing := fakePricing{}
	model := "gemini-2.0-flash"

	// Prompt: 100, Candidates: 50, Thoughts: 400 -> Total: 550, Completion: 450
	summary, err := AccountBatchResults(context.Background(), store, store, pricing, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.Gemini,
		ProviderJobID: "gemini_thinking_batch",
		FallbackModel: model,
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				{
					CustomID: "row-thinking",
					Response: &schemas.BatchResultResponse{
						StatusCode: 200,
						Body: map[string]interface{}{
							"usage": map[string]interface{}{
								"prompt_tokens":     100,
								"completion_tokens": 450,
								"total_tokens":      550,
								"completion_tokens_details": map[string]interface{}{
									"reasoning_tokens": 400,
								},
							},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 100, summary.Usage.PromptTokens)
	assert.Equal(t, 450, summary.Usage.CompletionTokens)
	assert.Equal(t, 550, summary.Usage.TotalTokens)

	// Pricing parity check against Chat path:
	chatUsage := &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 450,
		TotalTokens:      550,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
			ReasoningTokens: 400,
		},
	}
	expectedChatCost := pricing.CalculateBatchCostDetailsForUsage(chatUsage, schemas.Gemini, model, schemas.BatchResultsRequest, nil).Cost
	assert.InDelta(t, expectedChatCost, summary.Cost, 1e-12)
}

// TestAccountBatchResults_UsesAggregateWriterAndUsageReporter verifies that batch accounting
// routes usage records through the provided aggregate writer and usage reporter.
func TestAccountBatchResults_UsesAggregateWriterAndUsageReporter(t *testing.T) {
	store := newFakeAccountingStore()
	writer := &fakeAggregateLogWriter{}
	reporter := &fakeUsageReporter{}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_writer",
		FallbackModel: "gpt-4o-mini",
		Emitter:       writer,
		UsageReporter: reporter,
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	require.Len(t, store.logs, 1)
	require.Len(t, writer.emitted, 1)
	require.Len(t, reporter.reports, 1)
	assert.Equal(t, AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_writer"), reporter.reports[0].RequestID)
	assert.Equal(t, int64(27), reporter.reports[0].TokensUsed)
}

func TestAccountBatchResults_RetryAfterCompleteFailureDoesNotReportGovernanceTwice(t *testing.T) {
	store := newFakeAccountingStore()
	store.failCompleteOnce = true
	writer := &fakeAggregateLogWriter{}
	reporter := &fakeUsageReporter{}

	req := JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_retry_governance",
		FallbackModel: "gpt-4o-mini",
		Emitter:       writer,
		UsageReporter: reporter,
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.Error(t, err)
	require.Nil(t, summary)
	require.Len(t, writer.emitted, 1)
	require.Len(t, reporter.reports, 1)

	summary, err = AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	require.Len(t, store.logs, 1)
	require.Len(t, writer.emitted, 1)
	require.Len(t, reporter.reports, 1)
}

// cancelingUsageReporter ends the settle's context mid-report, as the inline settle timeout does.
type cancelingUsageReporter struct {
	cancel context.CancelFunc
}

// ReportUsage cancels the settle's context and fails with its error.
func (r *cancelingUsageReporter) ReportUsage(ctx context.Context, report UsageReport) error {
	r.cancel()
	return ctx.Err()
}

// A settle whose context ends mid-way still releases its claim, so the next attempt retries
// at once instead of waiting out the claim TTL.
func TestAccountBatchResults_ReleasesClaimAfterContextEnds(t *testing.T) {
	store := newFakeAccountingStore()
	ctx, cancel := context.WithCancel(context.Background())
	req := JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_canceled",
		FallbackModel: "gpt-4o-mini",
		UsageReporter: &cancelingUsageReporter{cancel: cancel},
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}

	_, err := AccountBatchResults(ctx, store, store, fakePricing{}, req)
	require.ErrorIs(t, err, context.Canceled)
	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_canceled")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusError, job.AccountingStatus, "the claim is released, not left processing")
	assert.Nil(t, job.RunnerID)

	reporter := &fakeUsageReporter{}
	req.UsageReporter = reporter
	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted, "the retry claims the job straight away")
	require.Len(t, reporter.reports, 1)
}

func TestAccountBatchResults_RecordsPartialPricingMetadata(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		ClaimedBy:     "test-node",
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_partial",
		UsageReporter: reporter,
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 10, 5),
				openAIResult(200, "", 10, 5),
				openAIResult(200, "unknown-model", 10, 5),
				{CustomID: "failed", Error: &schemas.BatchResultError{Code: "bad_request"}},
				{CustomID: "http-failed", Response: &schemas.BatchResultResponse{StatusCode: 400}},
				{CustomID: "anthropic-failed", Result: &schemas.BatchResultData{Type: "errored"}},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	// One model priced and two rows' tokens did not, so the batch is settled-as-short
	// rather than accounted: closing it out would present a partial total as the bill.
	assert.False(t, summary.Accounted)
	assert.False(t, summary.Complete)
	assert.Empty(t, reporter.reports, "governance must not be told a partial total is the batch's cost")
	assert.Equal(t, 1, summary.PricedCount)
	assert.Equal(t, 2, summary.UnpricedCount)
	assert.Equal(t, 3, summary.FailedCount)
	// Every usage-bearing row is in the row total, including the one whose model the
	// provider never named — that usage has nowhere else to survive.
	assert.Equal(t, 30, summary.Usage.PromptTokens)
	assert.Equal(t, 15, summary.Usage.CompletionTokens)

	// "" has no model at all, so it can never get a breakdown entry — its usage
	// only survives in the aggregate unpriced blob. "unknown-model" is a known
	// model that just failed to price, so it still gets an entry (Cost nil) next
	// to the priced "gpt-4o-mini" one (Cost set) — that's what lets a later
	// recalculation target exactly the models still needing a rate.
	require.Len(t, summary.ModelBreakdowns, 2)
	require.Contains(t, summary.ModelBreakdowns, "gpt-4o-mini")
	require.NotNil(t, summary.ModelBreakdowns["gpt-4o-mini"].Cost)
	assert.InDelta(t, 0.0001, *summary.ModelBreakdowns["gpt-4o-mini"].Cost, 1e-12)
	require.Contains(t, summary.ModelBreakdowns, "unknown-model")
	assert.Nil(t, summary.ModelBreakdowns["unknown-model"].Cost)
	assert.Equal(t, 10, summary.ModelBreakdowns["unknown-model"].Usage.PromptTokens)

	logEntry := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_partial")]
	require.NotNil(t, logEntry)
	require.NotNil(t, logEntry.BatchDebugParsed)
	require.NotNil(t, logEntry.BatchDebugParsed.Accounting)
	assert.Nil(t, logEntry.Cost, "a partial total must not be persisted as the row's cost")
	assert.True(t, logEntry.BatchDebugParsed.Accounting.Incomplete)
	assert.Equal(t, 30, logEntry.PromptTokens)
	assert.Equal(t, 15, logEntry.CompletionTokens)
}

type fakeBatchResultFetcher struct {
	retrieveCalls int
	resultsCalls  int
	retrieveResp  *schemas.BifrostBatchRetrieveResponse
	resultsResp   *schemas.BifrostBatchResultsResponse
	// retrieveErr models a provider that refuses the retrieve outright, which is
	// how a forgotten batch or a revoked key actually presents.
	retrieveErr error
}

func (f *fakeBatchResultFetcher) RetrieveBatch(ctx context.Context, job *cstables.TableProviderJob) (*schemas.BifrostBatchRetrieveResponse, error) {
	f.retrieveCalls++
	if f.retrieveErr != nil {
		return nil, f.retrieveErr
	}
	return f.retrieveResp, nil
}

func (f *fakeBatchResultFetcher) FetchBatchResults(ctx context.Context, job *cstables.TableProviderJob) (*schemas.BifrostBatchResultsResponse, error) {
	f.resultsCalls++
	return f.resultsResp, nil
}

// leaseWrite is one lease write a poll lease table's set observer heard.
type leaseWrite struct {
	key   string
	lease PollLease
}

// leaseWrites records what a poll lease table's observers hear.
type leaseWrites struct {
	sets    []leaseWrite
	deletes []string
}

// pollLeasesForTest returns the poll lease table for kind on a new live store, with observers
// recording its writes.
func pollLeasesForTest(t *testing.T, kind ProviderJobKind) (*livestore.Table[string, PollLease], *leaseWrites) {
	t.Helper()
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	leases, err := live.NewTable[string, PollLease](context.Background(), PollLeaseTable(kind), livestore.WithWriteTimes())
	require.NoError(t, err)
	w := &leaseWrites{}
	leases.OnSet(func(key string, lease PollLease, _, _ int64) { w.sets = append(w.sets, leaseWrite{key, lease}) })
	leases.OnDelete(func(key string, _ int64) { w.deletes = append(w.deletes, key) })
	return leases, w
}

func TestSweeper_AccountsCompletedOpenAIJob(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Now().UTC().Add(-time.Minute)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_sweep"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_sweep",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_sweep",
			Status: schemas.BatchStatusCompleted,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_sweep",
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 18, 9),
			},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Provider: schemas.OpenAI,
		Limit:    10,
	})

	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.retrieveCalls)
	assert.Equal(t, 1, fetcher.resultsCalls)
	accounted := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_sweep")]
	require.NotNil(t, accounted)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, accounted.AccountingStatus)
	assert.Len(t, store.logs, 1)
}

func TestSweeper_AccountsCompletedAnthropicJob(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Now().UTC().Add(-time.Minute)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Anthropic), "anthropic_sweep"),
		Provider:         string(schemas.Anthropic),
		JobID:            "anthropic_sweep",
		Model:            "claude-3-5-haiku",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "anthropic_sweep",
			Status: schemas.BatchStatusCompleted,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "anthropic_sweep",
			Results: []schemas.BatchResultItem{
				anthropicResult("claude-3-5-haiku", 10, 0, 0, 5),
			},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Limit: 10,
	})

	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.retrieveCalls)
	assert.Equal(t, 1, fetcher.resultsCalls)
	accounted := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Anthropic), "anthropic_sweep")]
	require.NotNil(t, accounted)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, accounted.AccountingStatus)
}

func TestSweeper_AccountsCompletedGeminiJob(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Now().UTC().Add(-time.Minute)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Gemini), "gemini_sweep"),
		Provider:         string(schemas.Gemini),
		JobID:            "gemini_sweep",
		Model:            "gemini-2.0-flash",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "gemini_sweep",
			Status: schemas.BatchStatusCompleted,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "gemini_sweep",
			Results: []schemas.BatchResultItem{
				geminiResult(10, 5),
			},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Limit: 10,
	})

	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.retrieveCalls)
	assert.Equal(t, 1, fetcher.resultsCalls)
	accounted := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Gemini), "gemini_sweep")]
	require.NotNil(t, accounted)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, accounted.AccountingStatus)
}

func TestSweeper_SkipsProviderPollWhenKVLeaseIsHeld(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Now().UTC().Add(-time.Minute)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_sweep_lease"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_sweep_lease",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{}
	leases, sent := pollLeasesForTest(t, ProviderJobKindBatch)
	held := PollLease{ClaimedBy: "another-sweeper", JobID: job.ID}
	leases.PutWithTTL("batch-accounting:poll:openai:batch_sweep_lease", held, time.Minute)
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Provider: schemas.OpenAI,
		Limit:    10,
		Leases:   leases,
	})

	sweeper.SweepOnce(context.Background())

	got, ok := leases.Get("batch-accounting:poll:openai:batch_sweep_lease")
	assert.True(t, ok)
	assert.Equal(t, held, got, "the held lease must stand")
	assert.Len(t, sent.sets, 1, "only the held lease was written")
	assert.Empty(t, sent.deletes)
	assert.Zero(t, fetcher.retrieveCalls)
	assert.Zero(t, fetcher.resultsCalls)
}

func TestSweeper_ReleasesProviderPollLeaseAfterSuccessfulPoll(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Now().UTC().Add(-time.Minute)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_release_lease"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_release_lease",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{retrieveResp: &schemas.BifrostBatchRetrieveResponse{
		ID:     job.JobID,
		Status: schemas.BatchStatusInProgress,
	}}
	leases, sent := pollLeasesForTest(t, ProviderJobKindBatch)
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Provider:  schemas.OpenAI,
		Limit:     10,
		ClaimedBy: "sweeper-a",
		Leases:    leases,
	})

	sweeper.SweepOnce(context.Background())

	// The lease was written under the batch key, then released.
	lease := PollLease{ClaimedBy: "sweeper-a", JobID: job.ID}
	assert.Equal(t, []leaseWrite{{"batch-accounting:poll:openai:batch_release_lease", lease}}, sent.sets)
	// It encodes with the field names earlier versions wrote.
	encoded, err := json.Marshal(lease)
	require.NoError(t, err)
	assert.JSONEq(t, `{"claimed_by":"sweeper-a","job_id":"`+job.ID+`"}`, string(encoded))
	assert.Equal(t, []string{"batch-accounting:poll:openai:batch_release_lease"}, sent.deletes)
	_, ok := leases.Get("batch-accounting:poll:openai:batch_release_lease")
	assert.False(t, ok)
	assert.Equal(t, 1, fetcher.retrieveCalls)
}

func TestSweeper_RescheduleUsesBackoffAndJitter(t *testing.T) {
	store := newFakeAccountingStore()
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_backoff"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_backoff",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		PollAttempts:     9,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_backoff",
			Status: schemas.BatchStatusInProgress,
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Interval: time.Minute,
		Limit:    10,
	})

	sweeper.sweepJob(context.Background(), job, now)

	updated := store.jobs[job.ID]
	require.NotNil(t, updated)
	assert.Equal(t, 10, updated.PollAttempts)
	require.NotNil(t, updated.NextCheckAt)
	assert.True(t, updated.NextCheckAt.After(now.Add(5*time.Minute-time.Second)))
	assert.True(t, updated.NextCheckAt.Before(now.Add(6*time.Minute+time.Second)))
}

// An expired batch is not an empty one: the provider bills the requests that
// finished before the window closed, and their rows are still in the output file.
func TestSweeper_ExpiredBatchSettlesTheRowsThatCompleted(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_expired")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_expired",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
	}))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_expired",
			Status: schemas.BatchStatusExpired,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_expired",
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.resultsCalls, "a terminal batch must still be asked for its results")
	require.Len(t, store.logs, 1)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[jobID].AccountingStatus)
}

// With nothing to fetch, the terminal batch ends where it always did.
func TestSweeper_ExpiredBatchWithoutResultsIsTerminalWithoutResults(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_expired_empty")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_expired_empty",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
	}))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_expired_empty",
			Status: schemas.BatchStatusExpired,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{BatchID: "batch_expired_empty"},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())

	assert.Empty(t, store.logs)
	job := store.jobs[jobID]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, "terminal_without_results", *job.UnpriceableReason)
}

// A deleted batch has nothing left to read, so it must not cost a provider call.
func TestSweeper_DeletedBatchDoesNotFetchResults(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_deleted"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_deleted",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
	}))

	fetcher := &fakeBatchResultFetcher{retrieveResp: &schemas.BifrostBatchRetrieveResponse{
		ID:     "batch_deleted",
		Status: schemas.BatchStatusDeleted,
	}}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())

	assert.Zero(t, fetcher.resultsCalls)
}

// A settlement that keeps failing used to re-download the whole results payload and
// re-fail every sweep, forever: FailProviderJob left next_check_at in the past and never
// advanced poll_attempts. It has to consume the same retry budget as any other failure.
func TestSweeper_ReschedulesAfterSettlementFailure(t *testing.T) {
	store := newFakeAccountingStore()
	store.failCompleteAlways = true
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_settle_fail")
	job := &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_settle_fail",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		PollAttempts:     9,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_settle_fail",
			Status: schemas.BatchStatusCompleted,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_settle_fail",
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Interval: time.Minute,
		Limit:    10,
	})

	sweeper.sweepJob(context.Background(), job, now)

	updated := store.jobs[jobID]
	require.NotNil(t, updated)
	assert.Equal(t, 10, updated.PollAttempts, "an accounting failure must consume an attempt")
	require.NotNil(t, updated.NextCheckAt)
	assert.True(t, updated.NextCheckAt.After(now), "next_check_at must move forward, not stay past-due")
}

// The attempt cap is what eventually stops a settlement that can never succeed —
// and it parks the job somewhere a later /results call can still re-drive it.
func TestSweeper_SettlementFailureHitsPollAttemptCap(t *testing.T) {
	store := newFakeAccountingStore()
	store.failCompleteAlways = true
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_settle_cap")
	job := &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_settle_cap",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		PollAttempts:     MaxPollAttempts - 1,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_settle_cap",
			Status: schemas.BatchStatusCompleted,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_settle_cap",
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{
		Interval: time.Minute,
		Limit:    10,
	})

	sweeper.sweepJob(context.Background(), job, now)

	updated := store.jobs[jobID]
	require.NotNil(t, updated)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, updated.AccountingStatus)
	require.NotNil(t, updated.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonMaxPollAttempts, *updated.UnpriceableReason)
}

// A write-off that cannot save its marker releases its claim, so the next sweep retries at once.
func TestSweeper_FailedWriteOffReleasesClaim(t *testing.T) {
	store := newFakeAccountingStore()
	store.failCompleteAlways = true
	store.failUnpriceable = true
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_writeoff")
	job := &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_writeoff",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		PollAttempts:     MaxPollAttempts - 1,
		NextCheckAt:      &now,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))
	fetcher := &fakeBatchResultFetcher{
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{ID: "batch_writeoff", Status: schemas.BatchStatusCompleted},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_writeoff",
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Interval: time.Minute, Limit: 10})

	sweeper.sweepJob(context.Background(), job, now)

	updated := store.jobs[jobID]
	require.NotNil(t, updated)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusProcessing, updated.AccountingStatus, "the claim is released, not left processing")
	assert.Nil(t, updated.RunnerID)
}

func openAIResult(status int, model string, promptTokens int, completionTokens int) schemas.BatchResultItem {
	return schemas.BatchResultItem{
		CustomID: "custom-id",
		Response: &schemas.BatchResultResponse{
			StatusCode: status,
			Body: map[string]interface{}{
				"model": model,
				"usage": map[string]interface{}{
					"prompt_tokens":     promptTokens,
					"completion_tokens": completionTokens,
					"total_tokens":      promptTokens + completionTokens,
				},
			},
		},
	}
}

func anthropicResult(model string, inputTokens int, cacheReadTokens int, cacheWriteTokens int, outputTokens int) schemas.BatchResultItem {
	return schemas.BatchResultItem{
		CustomID: "custom-id",
		Result: &schemas.BatchResultData{
			Type: "succeeded",
			Message: map[string]interface{}{
				"model": model,
				"usage": map[string]interface{}{
					"input_tokens":                inputTokens,
					"cache_read_input_tokens":     cacheReadTokens,
					"cache_creation_input_tokens": cacheWriteTokens,
					"output_tokens":               outputTokens,
					"cache_creation":              map[string]interface{}{"ephemeral_5m_input_tokens": cacheWriteTokens},
				},
			},
		},
	}
}

func bedrockResult(model string, promptTokens int, completionTokens int) schemas.BatchResultItem {
	body := map[string]interface{}{
		"usage": map[string]interface{}{
			"inputTokens":  promptTokens,
			"outputTokens": completionTokens,
			"totalTokens":  promptTokens + completionTokens,
		},
	}
	if model != "" {
		body["model"] = model
	}
	return schemas.BatchResultItem{
		CustomID: "custom-id",
		Response: &schemas.BatchResultResponse{
			StatusCode: 200,
			Body:       body,
		},
	}
}

func geminiResult(promptTokens int, completionTokens int) schemas.BatchResultItem {
	return schemas.BatchResultItem{
		CustomID: "custom-id",
		Response: &schemas.BatchResultResponse{
			StatusCode: 200,
			Body: map[string]interface{}{
				"usage": map[string]interface{}{
					"prompt_tokens":     promptTokens,
					"completion_tokens": completionTokens,
					"total_tokens":      promptTokens + completionTokens,
				},
			},
		},
	}
}

func TestAccountBatchResults_ExternalBatchWithoutRow(t *testing.T) {
	store := newFakeAccountingStore()
	writer := &fakeAggregateLogWriter{}
	reporter := &fakeUsageReporter{}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "ext-batch-no-job",
		FallbackModel: "gpt-4o-mini",
		Emitter:       writer,
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 10, 5),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Greater(t, summary.Cost, 0.0)

	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "ext-batch-no-job")
	job, ok := store.jobs[jobID]
	require.True(t, ok, "batch_jobs row should be created for externally-created batch")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

func TestAccountBatchResults_EmbeddingEndpointUsesEmbeddingPricing(t *testing.T) {
	store := newFakeAccountingStore()
	pricing := &requestTypePricing{}
	summary, err := AccountBatchResults(context.Background(), store, store, pricing, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "embedding-batch",
		FallbackModel: "text-embedding-3-small",
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Endpoint: schemas.BatchEndpointEmbeddings,
			Results: []schemas.BatchResultItem{
				openAIResult(200, "text-embedding-3-small", 25, 0),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	require.Equal(t, []schemas.RequestType{schemas.EmbeddingRequest}, pricing.requestTypes)

	// The row's Object is "batch_results" for every batch, so the endpoint is the
	// only thing that lets a later repricing pass reach these same embedding rates.
	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "embedding-batch")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.BatchDebugParsed)
	assert.Equal(t, string(schemas.BatchEndpointEmbeddings), logged.BatchDebugParsed.Endpoint)
}

// The two cache-token wire conventions must normalize to the same internal shape:
// OpenAI/Gemini report cached input as a breakdown of an already-inclusive
// prompt_tokens, while Anthropic/Bedrock report it exclusive of the base count.
// Getting this wrong either double-counts prompt tokens or drops the cache discount.
func TestUsageFromValue_CacheTokenConventions(t *testing.T) {
	t.Run("openai cached_tokens is inclusive of prompt_tokens", func(t *testing.T) {
		usage, err := usageFromValue(map[string]interface{}{
			"prompt_tokens":         1000, // already includes the 400 cached
			"completion_tokens":     50,
			"total_tokens":          1050,
			"prompt_tokens_details": map[string]interface{}{"cached_tokens": 400},
		})
		require.NoError(t, err)
		assert.Equal(t, 1000, usage.PromptTokens, "cached tokens must not be added again")
		require.NotNil(t, usage.PromptTokensDetails, "cache details must be surfaced for the discount")
		assert.Equal(t, 400, usage.PromptTokensDetails.CachedReadTokens)
	})

	t.Run("openai responses cached_tokens is inclusive of input_tokens", func(t *testing.T) {
		usage, err := usageFromValue(map[string]interface{}{
			"input_tokens":         1932,
			"output_tokens":        187,
			"total_tokens":         2119,
			"input_tokens_details": map[string]interface{}{"cached_tokens": 1929},
		})
		require.NoError(t, err)
		assert.Equal(t, 1932, usage.PromptTokens)
		assert.Equal(t, 187, usage.CompletionTokens)
		assert.Equal(t, 2119, usage.TotalTokens)
		require.NotNil(t, usage.PromptTokensDetails)
		assert.Equal(t, 1929, usage.PromptTokensDetails.CachedReadTokens)
	})

	t.Run("anthropic cache_read_input_tokens is exclusive of input_tokens", func(t *testing.T) {
		usage, err := usageFromValue(map[string]interface{}{
			"input_tokens":            600, // excludes the 400 cached
			"output_tokens":           50,
			"cache_read_input_tokens": 400,
		})
		require.NoError(t, err)
		assert.Equal(t, 1000, usage.PromptTokens, "exclusive cache tokens must be added in")
		require.NotNil(t, usage.PromptTokensDetails)
		assert.Equal(t, 400, usage.PromptTokensDetails.CachedReadTokens)
	})
}

// When unpriced usage mixes a missing-model row with a known model, the row must
// NOT be attributed to that known model: the logged usage is a blend, and naming
// one model would let backfill price the orphan tokens as it.
func TestAccountBatchResults_MixedMissingModelIsNotAttributed(t *testing.T) {
	store := newFakeAccountingStore()

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_mixed_unpriced",
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "", 10, 5),              // missing model: 15 tokens, unattributable
				openAIResult(200, "unknown-model", 20, 8), // known model, no batch rates
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Accounted)

	require.Len(t, store.logs, 1, "the usage must still be logged")
	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_mixed_unpriced")]
	require.NotNil(t, logged)
	assert.Nil(t, logged.Cost)
	// Both rows' tokens are present, so the row cannot claim to be one model.
	assert.Equal(t, 30, logged.PromptTokens)
	assert.Equal(t, 13, logged.CompletionTokens)
	assert.NotEqual(t, "unknown-model", logged.Model,
		"usage blended with missing-model rows must not be attributed to the one known model")
}

// ClaimedBy becomes the runner id every ownership fence keys on, so two sweepers
// that both omit it must not end up indistinguishable.
func TestNewSweeperDefaultsToDistinctRunnerIDs(t *testing.T) {
	store := newFakeAccountingStore()
	cfg := SweeperConfig{Interval: time.Minute}

	a := NewBatchSweeper(store, store, fakePricing{}, &fakeBatchResultFetcher{}, nil, nil, cfg)
	b := NewBatchSweeper(store, store, fakePricing{}, &fakeBatchResultFetcher{}, nil, nil, cfg)

	assert.NotEmpty(t, a.config.ClaimedBy)
	assert.NotEqual(t, a.config.ClaimedBy, b.config.ClaimedBy,
		"two sweepers defaulting ClaimedBy must not share a runner identity")

	// An explicit id is still honored untouched.
	explicit := NewBatchSweeper(store, store, fakePricing{}, &fakeBatchResultFetcher{}, nil, nil,
		SweeperConfig{Interval: time.Minute, ClaimedBy: "node-7"})
	assert.Equal(t, "node-7", explicit.config.ClaimedBy)
}

// A failed refresh of the persisted job must fail closed: the markers it carries
// are the only record of a partially-settled batch, so settling on top of unknown
// markers could re-report usage that already landed.
func TestAccountBatchResults_PersistedJobReadFailureFailsClosed(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	store.failGetOnce = true

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "read-failure",
		FallbackModel: "gpt-4o-mini",
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 10, 5),
			},
		},
	})

	require.Error(t, err, "a failed persisted-job read must surface, not be swallowed")
	assert.Nil(t, summary)
	assert.Empty(t, store.logs, "no aggregate log should be written")
	assert.Empty(t, reporter.reports, "no usage should be reported")

	// The claim is released so a later attempt can retry without waiting out the TTL.
	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "read-failure")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusError, job.AccountingStatus)
	assert.Nil(t, job.RunnerID)
}

// A malformed row costs the batch that row, not every other row. The raw provider
// results are not persisted anywhere else, so abandoning the batch on the first bad
// JSONL line lost the parsed rows' money permanently.
func TestAccountBatchResults_ParseErrorsStillPriceTheParsedRows(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "malformed-results",
		FallbackModel: "gpt-4o-mini",
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 10, 5),
				openAIResult(200, "gpt-4o-mini", 20, 4),
			},
			ParseErrors: []schemas.BatchError{{Code: "parse_error", Message: "invalid JSONL"}},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, 2, summary.PricedCount)
	assert.Equal(t, 30, summary.Usage.PromptTokens)
	assert.Equal(t, 9, summary.Usage.CompletionTokens)

	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "malformed-results")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "malformed-results")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.Cost)
	assert.InDelta(t, 0.00024, *logged.Cost, 1e-12)
	require.NotNil(t, logged.BatchDebugParsed)
	require.NotNil(t, logged.BatchDebugParsed.Accounting)
	// The count is the record of what the row omits; the marker says the total is
	// short. Neither is recoverable — the unparsed rows are gone — so both are kept.
	assert.Equal(t, 1, logged.BatchDebugParsed.Accounting.ParseErrorCount)
	assert.True(t, logged.BatchDebugParsed.Accounting.Incomplete)

	require.Len(t, reporter.reports, 1, "priced rows must still be billed")
	assert.InDelta(t, 0.00024, reporter.reports[0].Cost, 1e-12)
}

// When the parse errors are the only thing that went wrong — nothing parsed at all —
// they stay the reason the batch is unpriceable.
func TestAccountBatchResults_AllRowsUnparseableMarksUnpriceable(t *testing.T) {
	store := newFakeAccountingStore()
	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "all-malformed",
		FallbackModel: "gpt-4o-mini",
		ClaimedBy:     "test",
		Payload: BatchPayload{
			ParseErrors: []schemas.BatchError{
				{Code: "parse_error", Message: "invalid JSONL"},
				{Code: "parse_error", Message: "invalid JSONL"},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Accounted)
	assert.Equal(t, UnpriceableReasonResultParseErrors, summary.UnpriceableReason)
	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "all-malformed")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonResultParseErrors, *job.UnpriceableReason)
	assert.Empty(t, store.logs)
}

// Two models, one of them absent from the catalog: the row must carry the whole
// batch's usage with an unknown cost, so the missing-cost backfill can still select
// it, and governance must not be handed the half of the bill that did price.
func TestAccountBatchResults_PartiallyPricedBatchKeepsCostUnknown(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_half_priced",
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{
				openAIResult(200, "gpt-4o-mini", 10, 5),
				openAIResult(200, "unknown-model", 20, 8),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Accounted)
	assert.False(t, summary.Complete)
	assert.Equal(t, UnpriceableReasonMissingBatchPricing, summary.UnpriceableReason)
	assert.Empty(t, reporter.reports)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_half_priced")]
	require.NotNil(t, logged)
	assert.Nil(t, logged.Cost, "cost must be unknown, not the priced half")
	assert.Equal(t, 30, logged.PromptTokens, "the unpriced model's tokens belong in the row total")
	assert.Equal(t, 13, logged.CompletionTokens)
	require.NotNil(t, logged.BatchDebugParsed.Accounting)
	assert.True(t, logged.BatchDebugParsed.Accounting.Incomplete)

	// What did price is still recorded per model, so a recalculation only has to
	// find the rate that was missing.
	breakdowns := logged.BatchDebugParsed.Accounting.ModelBreakdowns
	require.NotNil(t, breakdowns["gpt-4o-mini"].Cost)
	assert.InDelta(t, 0.0001, *breakdowns["gpt-4o-mini"].Cost, 1e-12)
	assert.Nil(t, breakdowns["unknown-model"].Cost)

	// Parked, not closed: the job stops being polled but stays re-drivable.
	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_half_priced")]
	require.NotNil(t, job)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonMissingBatchPricing, *job.UnpriceableReason)
}

// The batch's create-time attribution is the one identity that does not depend on
// who happens to settle first — a /results call by a different key must not move
// the bill onto that key's budgets.
func TestAccountBatchResults_PrefersBatchJobAttributionOverFetcher(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	creatorVK := "vk-creator"
	creatorBudgets := `["budget-creator"]`
	fetcherVK := "vk-fetcher"

	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_attribution"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_attribution",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-creator",
		VirtualKeyID:     &creatorVK,
		BudgetIDs:        &creatorBudgets,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_attribution",
		FallbackModel: "gpt-4o-mini",
		Job:           job,
		BaseLog: &logstore.Log{
			ID:              "results-request",
			SelectedKeyID:   "key-fetcher",
			SelectedKeyName: "fetcher key",
			VirtualKeyID:    &fetcherVK,
			VirtualKeyName:  strPtr("fetcher vk"),
			TeamID:          strPtr("team-fetcher"),
			BudgetIDsParsed: []string{"budget-fetcher"},
		},
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_attribution")]
	require.NotNil(t, logged)
	assert.Equal(t, "key-creator", logged.SelectedKeyID)
	require.NotNil(t, logged.VirtualKeyID)
	assert.Equal(t, creatorVK, *logged.VirtualKeyID)
	require.NotNil(t, logged.BudgetIDs)
	assert.Equal(t, creatorBudgets, *logged.BudgetIDs)
	assert.Empty(t, logged.BudgetIDsParsed, "the fetcher's budgets must not ride along")
	// A mismatched virtual key means the fetcher's names describe a different
	// identity, so they are left off rather than mixed into the creator's row.
	assert.Nil(t, logged.VirtualKeyName)
	assert.Nil(t, logged.TeamID)
	// The triggering request is still recorded as provenance.
	require.NotNil(t, logged.ParentRequestID)
	// This job carries no SourceLogID — it was first seen at settlement — so the
	// triggering request is the only anchor there is, and the fallback uses it.
	assert.Equal(t, "results-request", *logged.ParentRequestID,
		"with no creating request recorded, settlement nests under whoever triggered it")

	require.Len(t, reporter.reports, 1)
	assert.Equal(t, []string{"budget-creator"}, reporter.reports[0].BudgetIDs)
}

// The denormalized names come from the log of the request that CREATED the batch,
// not from whoever settles it.
func TestAccountBatchResults_FillsNamesFromSourceLog(t *testing.T) {
	store := newFakeAccountingStore()
	sharedVK := "vk-shared"
	sourceLogID := "create-request"

	store.logs[sourceLogID] = &logstore.Log{
		ID:             sourceLogID,
		VirtualKeyID:   &sharedVK,
		VirtualKeyName: strPtr("shared vk"),
		UserID:         strPtr("user-creator"),
		UserName:       strPtr("Creator"),
		TeamID:         strPtr("team-1"),
		TeamName:       strPtr("Team One"),
	}

	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_same_vk"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_same_vk",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-1",
		VirtualKeyID:     &sharedVK,
		UserID:           strPtr("user-creator"),
		TeamID:           strPtr("team-1"),
		SourceLogID:      &sourceLogID,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_same_vk",
		FallbackModel: "gpt-4o-mini",
		Job:           job,
		BaseLog: &logstore.Log{
			ID:           "results-request",
			VirtualKeyID: &sharedVK,
		},
		ClaimedBy: "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_same_vk")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.VirtualKeyName)
	assert.Equal(t, "shared vk", *logged.VirtualKeyName)
	require.NotNil(t, logged.UserID)
	assert.Equal(t, "user-creator", *logged.UserID)
	require.NotNil(t, logged.UserName)
	assert.Equal(t, "Creator", *logged.UserName)
	require.NotNil(t, logged.TeamID)
	assert.Equal(t, "team-1", *logged.TeamID)
}

// An access profile hands one virtual key to many users, so matching on the key
// cannot tell two people apart. The settling user's identity must not land on the
// creator's cost row even though both requests carry the same virtual key.
func TestAccountBatchResults_SharedVirtualKeyKeepsUsersApart(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	sharedVK := "vk-access-profile"
	sourceLogID := "create-request"
	creatorBudgets := `["budget-creator"]`

	store.logs[sourceLogID] = &logstore.Log{
		ID:             sourceLogID,
		VirtualKeyID:   &sharedVK,
		VirtualKeyName: strPtr("access profile key"),
		UserID:         strPtr("user-alice"),
		UserName:       strPtr("Alice"),
	}

	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_shared_vk"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_shared_vk",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-1",
		VirtualKeyID:     &sharedVK,
		UserID:           strPtr("user-alice"),
		BudgetIDs:        &creatorBudgets,
		SourceLogID:      &sourceLogID,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	// Bob fetches Alice's results. Same access-profile virtual key, different person.
	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_shared_vk",
		FallbackModel: "gpt-4o-mini",
		Job:           job,
		BaseLog: &logstore.Log{
			ID:             "results-request",
			VirtualKeyID:   &sharedVK,
			VirtualKeyName: strPtr("access profile key"),
			UserID:         strPtr("user-bob"),
			UserName:       strPtr("Bob"),
		},
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_shared_vk")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.UserID)
	assert.Equal(t, "user-alice", *logged.UserID, "the batch is billed to whoever created it")
	require.NotNil(t, logged.UserName)
	assert.Equal(t, "Alice", *logged.UserName)
	require.NotNil(t, logged.ParentRequestID)
	assert.Equal(t, "create-request", *logged.ParentRequestID,
		"settlement nests under the creating request, not the fetch that triggered it")

	require.Len(t, reporter.reports, 1)
	assert.Equal(t, "user-alice", reporter.reports[0].UserID)
	assert.Equal(t, []string{"budget-creator"}, reporter.reports[0].BudgetIDs)
}

// The sweeper settles with no request context at all: every identity on the cost
// row has to come off the batch job and the creating request's log.
func TestAccountBatchResults_SweeperPathKeepsUserAttribution(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	vk := "vk-access-profile"
	sourceLogID := "create-request"

	store.logs[sourceLogID] = &logstore.Log{
		ID:           sourceLogID,
		VirtualKeyID: &vk,
		UserID:       strPtr("user-alice"),
		UserName:     strPtr("Alice"),
		TeamID:       strPtr("team-1"),
		TeamName:     strPtr("Team One"),
	}

	job := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_sweeper"),
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_sweeper",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-1",
		VirtualKeyID:     &vk,
		UserID:           strPtr("user-alice"),
		TeamID:           strPtr("team-1"),
		SourceLogID:      &sourceLogID,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))

	// No BaseLog: this is the sweeper, hours after the request that created the batch.
	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_sweeper",
		FallbackModel: "gpt-4o-mini",
		Job:           job,
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_sweeper")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.UserID)
	assert.Equal(t, "user-alice", *logged.UserID)
	require.NotNil(t, logged.UserName)
	assert.Equal(t, "Alice", *logged.UserName)
	require.NotNil(t, logged.TeamID)
	assert.Equal(t, "team-1", *logged.TeamID)
	// The sweeper has no triggering request, which used to leave the settlement
	// parentless and floating as its own root. It nests under the creating request
	// like every other path, so both settle to the same place.
	require.NotNil(t, logged.ParentRequestID, "a sweeper-settled job must still nest under its creator")
	assert.Equal(t, "create-request", *logged.ParentRequestID)

	require.Len(t, reporter.reports, 1)
	assert.Equal(t, "user-alice", reporter.reports[0].UserID, "the user must be billable without a request context")
}

// A batch created outside Bifrost has no create-time attribution to prefer, so the
// /results caller's remains the only identity available — unchanged behavior.
func TestAccountBatchResults_WithoutJobAttributionUsesBaseLog(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	fetcherVK := "vk-fetcher"

	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_external",
		FallbackModel: "gpt-4o-mini",
		BaseLog: &logstore.Log{
			ID:              "results-request",
			SelectedKeyID:   "key-fetcher",
			SelectedKeyName: "fetcher key",
			VirtualKeyID:    &fetcherVK,
			BudgetIDsParsed: []string{"budget-fetcher"},
		},
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_external")]
	require.NotNil(t, logged)
	assert.Equal(t, "key-fetcher", logged.SelectedKeyID)
	assert.Equal(t, "fetcher key", logged.SelectedKeyName)
	require.NotNil(t, logged.VirtualKeyID)
	assert.Equal(t, fetcherVK, *logged.VirtualKeyID)
	require.Len(t, reporter.reports, 1)
	assert.Equal(t, []string{"budget-fetcher"}, reporter.reports[0].BudgetIDs)
}

// "unpriceable" means stop polling, not refuse money. A caller arriving with real
// results answers every reason the job reached that state, so it must be able to
// re-drive it — otherwise a slow batch that outran the poll budget loses its bill
// permanently.
func TestAccountBatchResults_ReclaimsUnpriceableJobWhenResultsArrive(t *testing.T) {
	store := newFakeAccountingStore()
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_reclaim")
	reason := UnpriceableReasonMaxPollAttempts
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:                jobID,
		Provider:          string(schemas.OpenAI),
		JobID:             "batch_reclaim",
		Model:             "gpt-4o-mini",
		AccountingStatus:  cstables.ProviderJobAccountingStatusUnpriceable,
		UnpriceableReason: &reason,
	}))

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_reclaim",
		FallbackModel: "gpt-4o-mini",
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Claimed)
	assert.True(t, summary.Accounted)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[jobID].AccountingStatus)
	assert.Len(t, store.logs, 1)
}

// A losing claim against a job another runner is mid-settling (fresh claimed_at,
// no aggregate row written yet) has nothing to mirror. The summary must come back
// zero-valued rather than erroring, so a caller displays "not priced yet".
func TestAccountBatchResults_LosingClaimWithNoExistingLogMirrorsNothing(t *testing.T) {
	store := newFakeAccountingStore()
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_in_flight")
	now := time.Now().UTC()
	store.jobs[jobID] = &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_in_flight",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusProcessing,
		RunnerID:         schemas.Ptr("other-node"),
		ClaimedAt:        &now,
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_in_flight",
		FallbackModel: "gpt-4o-mini",
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.False(t, summary.Claimed)
	assert.Zero(t, summary.Cost)
	assert.False(t, summary.Complete)
	assert.Nil(t, summary.ModelBreakdowns)
	assert.Empty(t, store.logs)
}

// The provider's batch lifecycle status flows onto the aggregate row at
// settlement and is mirrored (not re-derived) on a repeat call that loses the
// claim — the display must reflect what settlement actually observed, not
// silently relabel it "completed" just because it settled.
func TestAccountBatchResults_StatusPersistsAndMirrorsOnRepeatCall(t *testing.T) {
	store := newFakeAccountingStore()
	req := JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_status",
		FallbackModel: "gpt-4o-mini",
		Job: &cstables.TableProviderJob{
			Provider:       string(schemas.OpenAI),
			JobID:          "batch_status",
			Model:          "gpt-4o-mini",
			ProviderStatus: string(schemas.BatchStatusEnded),
		},
		ClaimedBy: "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.Equal(t, string(schemas.BatchStatusEnded), summary.Status)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_status")]
	require.NotNil(t, logged)
	require.NotNil(t, logged.BatchDebugParsed)
	assert.Equal(t, string(schemas.BatchStatusEnded), logged.BatchDebugParsed.Status)

	// A repeat call loses the claim; it must mirror the persisted status rather
	// than re-deriving it from this call's own (possibly different) BatchJob hint.
	second, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.False(t, second.Claimed)
	assert.Equal(t, string(schemas.BatchStatusEnded), second.Status)
}

// Without results there is nothing new to say about an unpriceable job, and an
// accounted one is closed forever either way.
func TestAccountBatchResults_TerminalJobsStayClosedWithoutResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
	}{
		{"unpriceable without results", cstables.ProviderJobAccountingStatusUnpriceable},
		{"accounted", cstables.ProviderJobAccountingStatusAccounted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeAccountingStore()
			jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_closed")
			require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
				ID:               jobID,
				Provider:         string(schemas.OpenAI),
				JobID:            "batch_closed",
				AccountingStatus: tc.status,
			}))

			results := []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)}
			if tc.status == cstables.ProviderJobAccountingStatusUnpriceable {
				results = nil
			}
			summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
				Provider:      schemas.OpenAI,
				ProviderJobID: "batch_closed",
				ClaimedBy:     "test",
				Payload: BatchPayload{
					Results: results,
				},
			})
			require.NoError(t, err)
			require.NotNil(t, summary)
			assert.False(t, summary.Claimed)
			assert.Empty(t, store.logs)
		})
	}
}

func strPtr(v string) *string {
	return &v
}

// Production hands AccountBatchResults a job built from the settling request's own
// log entry, so that job arrives already populated with the fetcher's key, virtual
// key and budgets. Merging the persisted row into it must overwrite those, not fill
// only the gaps — otherwise nothing of the creator's identity ever survives.
func TestAccountBatchResults_PersistedIdentityOverridesFetcherBuiltJob(t *testing.T) {
	store := newFakeAccountingStore()
	reporter := &fakeUsageReporter{}
	creatorVK := "vk-creator"
	creatorBudgets := `["budget-creator"]`
	fetcherVK := "vk-fetcher"
	fetcherBudgets := `["budget-fetcher"]`
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_merge")

	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_merge",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-creator",
		VirtualKeyID:     &creatorVK,
		UserID:           strPtr("user-creator"),
		BudgetIDs:        &creatorBudgets,
	}))

	// What plugins/logging builds on the /results path: a job derived from the
	// fetcher's log entry, carrying the fetcher's identity end to end.
	fetcherBuiltJob := &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_merge",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-fetcher",
		VirtualKeyID:     &fetcherVK,
		UserID:           strPtr("user-fetcher"),
		BudgetIDs:        &fetcherBudgets,
	}

	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_merge",
		FallbackModel: "gpt-4o-mini",
		Job:           fetcherBuiltJob,
		UsageReporter: reporter,
		ClaimedBy:     "test",
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 10, 5)},
		},
	})
	require.NoError(t, err)

	logged := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "batch_merge")]
	require.NotNil(t, logged)
	assert.Equal(t, "key-creator", logged.SelectedKeyID)
	require.NotNil(t, logged.VirtualKeyID)
	assert.Equal(t, creatorVK, *logged.VirtualKeyID)
	require.NotNil(t, logged.UserID)
	assert.Equal(t, "user-creator", *logged.UserID)

	require.Len(t, reporter.reports, 1)
	assert.Equal(t, []string{"budget-creator"}, reporter.reports[0].BudgetIDs)
	assert.Equal(t, "user-creator", reporter.reports[0].UserID)
}

// A settlement that cannot even record why it is unpriceable must still release the
// runner fence. Leaving the job "processing" under a runner that has already given
// up strands it until the claim TTL expires — every other failure path in
// AccountJob releases, and this one used to be the exception.
func TestAccountBatchResults_UnpriceableMarkerFailureReleasesTheClaim(t *testing.T) {
	store := newFakeAccountingStore()
	store.failUnpriceable = true

	// No results: settlement is unpriceable, so it takes the marker path.
	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_unpriceable_release",
		ClaimedBy:     "node-1",
		Payload:       BatchPayload{},
	})
	require.Error(t, err)

	job := store.jobs[cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_unpriceable_release")]
	require.NotNil(t, job)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusProcessing, job.AccountingStatus,
		"the fence must be released, not left held by a runner that gave up")
	assert.Nil(t, job.RunnerID)
}

// A failed batch is not an empty one: the requests that completed before it died
// were charged by the provider and their rows are in the output file. Whether the
// sweeper goes looking for that file turns entirely on the identifiers on the job
// row, so a retrieve that simply does not mention output_file_id must not be read
// as "the file is gone" — the raw results live nowhere else, and giving up on them
// loses that money permanently.
func TestSweeper_FailedBatchKeepsPersistedOutputFileWhenRetrieveOmitsIt(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_failed_partial")
	outputFileID := "file-partial-output"
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Provider:         string(schemas.OpenAI),
		Kind:             cstables.ProviderJobKindBatch,
		JobID:            "batch_failed_partial",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
		// Recorded by an earlier poll, when the provider did report it.
		OutputFileID: &outputFileID,
	}))

	fetcher := &fakeBatchResultFetcher{
		// The failing retrieve says nothing about the output file.
		retrieveResp: &schemas.BifrostBatchRetrieveResponse{
			ID:     "batch_failed_partial",
			Status: schemas.BatchStatusFailed,
		},
		resultsResp: &schemas.BifrostBatchResultsResponse{
			BatchID: "batch_failed_partial",
			Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
		},
	}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.resultsCalls,
		"the persisted output file id must survive a retrieve that omits it, or the completed rows are never fetched")
	require.Len(t, store.logs, 1, "the work the provider already charged for must still be billed")

	settled := store.jobs[jobID]
	require.NotNil(t, settled)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, settled.AccountingStatus)
	require.NotNil(t, settled.OutputFileID)
	assert.Equal(t, outputFileID, *settled.OutputFileID)
}

// paramsRecordingSettler captures the coordination row the engine hands to Settle,
// so a test can assert what the engine actually restored onto it.
type paramsRecordingSettler struct{ seenParams *string }

func (p *paramsRecordingSettler) Kind() ProviderJobKind                       { return ProviderJobKindBatch }
func (p *paramsRecordingSettler) SupportsProvider(schemas.ModelProvider) bool { return true }
func (p *paramsRecordingSettler) Backoff(int, time.Duration) time.Duration    { return time.Minute }
func (p *paramsRecordingSettler) HydrateFromLog(*logstore.Log, *Outcome)      {}
func (p *paramsRecordingSettler) RepriceFromLog(*logstore.Log, PricingManager) (*RepricedCost, error) {
	return nil, nil
}
func (p *paramsRecordingSettler) Poll(context.Context, *cstables.TableProviderJob) (*PollResult, error) {
	return nil, errors.New("not polled in this test")
}

func (p *paramsRecordingSettler) Settle(ctx context.Context, pricing PricingManager, req JobRequest) (*Settlement, error) {
	if req.Job != nil {
		p.seenParams = req.Job.Params
	}
	return &Settlement{Priced: true, Complete: true, Cost: 1, Model: "m", Object: schemas.BatchResultsRequest}, nil
}

// Params is the persisted pricing basis — for video, the duration and resolution
// that exist nowhere else by settlement time. UpsertProviderJob deliberately leaves
// it alone when a caller passes nil, so the row keeps it; the engine must then put
// it back on the copy it hands to Settle, or a caller that rebuilt its coordination
// row from scratch would settle against nothing.
func TestAccountJob_RestoresPersistedParamsForSettlement(t *testing.T) {
	store := newFakeAccountingStore()
	captured := `{"seconds":8,"size":"1920x1080"}`
	persisted := &cstables.TableProviderJob{
		ID:               cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "job_params"),
		Kind:             cstables.ProviderJobKindBatch,
		Provider:         string(schemas.OpenAI),
		JobID:            "job_params",
		Params:           &captured,
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), persisted))

	// A caller holding a row it built itself: same identity, no params.
	bare := *persisted
	bare.Params = nil

	settler := &paramsRecordingSettler{}
	out, err := AccountJob(context.Background(), store, store, fakePricing{}, settler, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "job_params",
		Job:           &bare,
		ClaimedBy:     "node-1",
	})
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, settler.seenParams, "the engine must restore the persisted params before settling")
	assert.Equal(t, captured, *settler.seenParams)
}

// The runner id is the ownership fence every later transition is keyed on, so a
// settlement that supplies none can never claim its job. Reject it before anything
// is written, rather than defaulting: a shared default would let two callers both
// believe they own the same job, which is the double-settlement the fence prevents.
func TestAccountJob_RequiresARunnerID(t *testing.T) {
	store := newFakeAccountingStore()

	_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.OpenAI,
		ProviderJobID: "batch_no_runner",
		Payload:       BatchPayload{Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "runner id")
	assert.Empty(t, store.jobs,
		"the rejection must land before the coordination row is written, or an unclaimable job is left behind")
	assert.Empty(t, store.logs)
}

// --- Provider call errors (shared by every job kind) ---

// The status code is the only thing that distinguishes a job the provider has
// forgotten from one it could not serve this minute. Flattening a BifrostError to
// its message throws that away, and every failure then looks alike to the sweeper.
func TestNewProviderCallError_PreservesStatusCode(t *testing.T) {
	status := 404
	err := NewProviderCallError(&schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "Video with id 'vid_x' not found."},
	})

	require.Error(t, err)
	assert.Equal(t, 404, ProviderCallStatus(err))
	assert.Contains(t, err.Error(), "not found")
}

// A settler that annotates a poll failure must not lose the code on the way up.
func TestProviderCallStatus_UnwrapsThroughAnnotation(t *testing.T) {
	status := 403
	inner := NewProviderCallError(&schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "PERMISSION_DENIED"},
	})

	wrapped := fmt.Errorf("polling job %s: %w", "video-job:gemini:abc", inner)
	assert.Equal(t, 403, ProviderCallStatus(wrapped))
}

// A failure with no response at all — a timeout, a dial error — reports 0 rather
// than a misleading code, so it keeps the ordinary reschedule path.
func TestProviderCallStatus_ZeroWithoutAProviderResponse(t *testing.T) {
	assert.Equal(t, 0, ProviderCallStatus(errors.New("context deadline exceeded")))
	assert.Equal(t, 0, ProviderCallStatus(nil))

	noStatus := NewProviderCallError(&schemas.BifrostError{
		Error: &schemas.ErrorField{Message: "upstream unreachable"},
	})
	assert.Equal(t, 0, ProviderCallStatus(noStatus),
		"a provider error carrying no status must not be mistaken for a client error")
}

// Nil in, nil out: call sites pass a provider error through unconditionally.
func TestNewProviderCallError_NilIsNotAnError(t *testing.T) {
	assert.NoError(t, NewProviderCallError(nil))
}

// Batch has the same gap as video: a provider that no longer recognises the batch
// returned a bare error, so the sweeper rescheduled it to the attempt cap. Output
// files have finite retention, so this is an ordinary end state, not a failure.
func TestBatchSweeper_GoneBatchStopsPollingImmediately(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_gone")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Kind:             cstables.ProviderJobKindBatch,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_gone",
		Model:            "gpt-4o-mini",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
	}))

	status := 404
	fetcher := &fakeBatchResultFetcher{retrieveErr: NewProviderCallError(&schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "No such batch: batch_gone"},
	})}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())
	sweeper.SweepOnce(context.Background())

	assert.Equal(t, 1, fetcher.retrieveCalls, "a batch the provider has forgotten must not be polled again")
	assert.Equal(t, 0, fetcher.resultsCalls, "and its results must not be fetched")
	settled := store.jobs[jobID]
	require.NotNil(t, settled)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, settled.AccountingStatus)
	require.NotNil(t, settled.UnpriceableReason)
	assert.Equal(t, unpriceableReasonBatchGone, *settled.UnpriceableReason)
}

// A transient failure keeps today's reschedule behaviour.
func TestBatchSweeper_TransientRetrieveFailureStillRetries(t *testing.T) {
	store := newFakeAccountingStore()
	due := time.Now().UTC().Add(-time.Minute)
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.OpenAI), "batch_flaky")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Kind:             cstables.ProviderJobKindBatch,
		Provider:         string(schemas.OpenAI),
		JobID:            "batch_flaky",
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
		NextCheckAt:      &due,
	}))

	status := 503
	fetcher := &fakeBatchResultFetcher{retrieveErr: NewProviderCallError(&schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "service unavailable"},
	})}
	sweeper := NewBatchSweeper(store, store, fakePricing{}, fetcher, nil, nil, SweeperConfig{Limit: 10})

	sweeper.SweepOnce(context.Background())

	settled := store.jobs[jobID]
	require.NotNil(t, settled)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, settled.AccountingStatus,
		"a 5xx must stay retryable, not park the batch")
	assert.Positive(t, settled.PollAttempts, "the attempt must be recorded for backoff")
}

// These ids are billing idempotency keys, so a settled job must keep its id forever.
func TestAccountingLogIDsAreStable(t *testing.T) {
	assert.Equal(t, "7622b3da-cc87-528e-a129-6128148cda72", AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "job-1"))
	assert.Equal(t, "64b947bf-9184-5546-8d45-a0c2c809759a", AccountingLogID(ProviderJobKindVideo, schemas.OpenAI, "job-1"))
	assert.Equal(t, "078f8d89-c32e-59ac-b273-6cf8900fb93f", AccountingLogID(ProviderJobKindInteraction, schemas.OpenAI, "job-1"))
}

// A settled job's report carries the prompt cache read count of its aggregate
// usage and of each model's share, beside the gross token count that already
// includes them; usage without read detail reports zero reads.
func TestUsageReportCarriesCachedReadTokens(t *testing.T) {
	cost := 0.5
	out := &Outcome{
		Usage: schemas.BifrostLLMUsage{
			PromptTokens: 900, CompletionTokens: 100, TotalTokens: 1000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 600},
		},
		ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
			"gpt-4o": {Model: "gpt-4o", Cost: &cost, Usage: schemas.BifrostLLMUsage{
				TotalTokens: 700, PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 600},
			}},
			"gpt-5": {Model: "gpt-5", Usage: schemas.BifrostLLMUsage{TotalTokens: 300}},
		},
	}
	report := usageReportFor(schemas.OpenAI, &logstore.Log{ID: "log-1", TotalTokens: 1000}, out)
	if report.TokensUsed != 1000 || report.CachedReadTokens != 600 {
		t.Fatalf("aggregate: got tokens %d reads %d, want 1000 and 600", report.TokensUsed, report.CachedReadTokens)
	}
	want := []ModelUsage{
		{Model: "gpt-4o", Cost: 0.5, TokensUsed: 700, CachedReadTokens: 600},
		{Model: "gpt-5", TokensUsed: 300},
	}
	if len(report.ModelUsage) != len(want) {
		t.Fatalf("model usage: got %+v, want %+v", report.ModelUsage, want)
	}
	for i := range want {
		if report.ModelUsage[i] != want[i] {
			t.Fatalf("model usage %d: got %+v, want %+v", i, report.ModelUsage[i], want[i])
		}
	}

	bare := usageReportFor(schemas.OpenAI, &logstore.Log{ID: "log-2", TotalTokens: 50}, &Outcome{Usage: schemas.BifrostLLMUsage{TotalTokens: 50}})
	if bare.CachedReadTokens != 0 || bare.TokensUsed != 50 {
		t.Fatalf("no read detail: got tokens %d reads %d, want 50 and 0", bare.TokensUsed, bare.CachedReadTokens)
	}
}

// A job recorded under a key alias is settled under the alias's stored target
// when the caller names no model: the persisted row supplies both.
func TestAccountBatchResults_KeyAliasJobSettlesUnderStoredTarget(t *testing.T) {
	store := newFakeAccountingStore()
	target := "gemini-2.0-flash"
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Gemini), "batch_alias")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Kind:             cstables.ProviderJobKindBatch,
		Provider:         string(schemas.Gemini),
		JobID:            "batch_alias",
		Model:            "fast",
		TargetModel:      &target,
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
	}))
	reporter := &fakeUsageReporter{}

	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.Gemini,
		ProviderJobID: "batch_alias",
		UsageReporter: reporter,
		ClaimedBy:     "test-node",
		Now:           time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC),
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{geminiResult(300, 150), geminiResult(100, 50)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)
	assert.InDelta(t, 400*0.00001+200*0.00002, summary.Cost, 1e-12)

	logEntry := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.Gemini, "batch_alias")]
	require.NotNil(t, logEntry)
	assert.Equal(t, target, logEntry.Model)
	breakdowns := logEntry.BatchDebugParsed.Accounting.ModelBreakdowns
	assert.Len(t, breakdowns, 1)
	assert.Contains(t, breakdowns, target)
	require.Len(t, reporter.reports, 1)
	require.Len(t, reporter.reports[0].ModelUsage, 1)
	assert.Equal(t, target, reporter.reports[0].ModelUsage[0].Model)
}

// A job created without a key alias keeps settling under its own model when its
// results are fetched through an alias: the store keeps the row's model, and the
// inline settlement must use it as the sweeper does.
func TestAccountBatchResults_AliasedResultsOfJobCreatedWithoutAliasSettleUnderItsModel(t *testing.T) {
	store := newFakeAccountingStore()
	model := "gemini-2.0-flash"
	jobID := cstables.ProviderJobID(cstables.ProviderJobKindBatch, string(schemas.Gemini), "batch_direct")
	require.NoError(t, store.UpsertProviderJob(context.Background(), &cstables.TableProviderJob{
		ID:               jobID,
		Kind:             cstables.ProviderJobKindBatch,
		Provider:         string(schemas.Gemini),
		JobID:            "batch_direct",
		Model:            model,
		AccountingStatus: cstables.ProviderJobAccountingStatusPending,
	}))
	reporter := &fakeUsageReporter{}

	target := "gemini-2.5-flash"
	summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
		Provider:      schemas.Gemini,
		ProviderJobID: "batch_direct",
		Job: &cstables.TableProviderJob{
			ID:          jobID,
			Kind:        cstables.ProviderJobKindBatch,
			Provider:    string(schemas.Gemini),
			JobID:       "batch_direct",
			Model:       "fast",
			TargetModel: &target,
		},
		UsageReporter: reporter,
		ClaimedBy:     "test-node",
		Now:           time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC),
		Payload: BatchPayload{
			Results: []schemas.BatchResultItem{geminiResult(300, 150)},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.True(t, summary.Accounted)

	logEntry := store.logs[AccountingLogID(ProviderJobKindBatch, schemas.Gemini, "batch_direct")]
	require.NotNil(t, logEntry)
	assert.Equal(t, model, logEntry.Model)
	require.Len(t, reporter.reports, 1)
	require.Len(t, reporter.reports[0].ModelUsage, 1)
	assert.Equal(t, model, reporter.reports[0].ModelUsage[0].Model)
}
