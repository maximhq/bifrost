package jobaccounting

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usageHoldKey marks a context that carries a gatedUsageReporter's hold.
type usageHoldKey struct{}

// gatedUsageReporter is a reporter with a UsageGate. It records each hold and what the store held when the hold
// began and when the charge ran.
type gatedUsageReporter struct {
	fakeUsageReporter
	store        *fakeAccountingStore
	fail         error
	begun        int
	ended        int
	budgetIDs    []string
	rateLimitIDs []string
	limits       []schemas.LimitRef
	logsAtBegin  int
	// Per report: whether the context carried the hold, whether the hold was still open, and how many rows the
	// store had.
	reportCarriedHold []bool
	reportHeldOpen    []bool
	logsAtReport      []int
}

// BeginUsage opens a hold, records the counters it covers, and returns a context that carries it.
func (r *gatedUsageReporter) BeginUsage(ctx context.Context, budgetIDs, rateLimitIDs []string, limits schemas.LimitRefs) (context.Context, func()) {
	r.begun++
	r.budgetIDs = budgetIDs
	r.rateLimitIDs = rateLimitIDs
	r.limits = limits
	r.logsAtBegin = len(r.store.logs)
	return context.WithValue(ctx, usageHoldKey{}, true), func() { r.ended++ }
}

// ReportUsage records the hold state the charge saw, then charges or fails.
func (r *gatedUsageReporter) ReportUsage(ctx context.Context, report UsageReport) error {
	carried, _ := ctx.Value(usageHoldKey{}).(bool)
	r.reportCarriedHold = append(r.reportCarriedHold, carried)
	r.reportHeldOpen = append(r.reportHeldOpen, r.begun > r.ended)
	r.logsAtReport = append(r.logsAtReport, len(r.store.logs))
	if r.fail != nil {
		return r.fail
	}
	return r.fakeUsageReporter.ReportUsage(ctx, report)
}

// A settlement writes its row and charges it inside one hold on the row's counters, passes the hold's context to
// the charge, and ends the hold whether the charge succeeds or fails.
func TestAccountJob_HoldsCountersAcrossTheRowAndItsCharge(t *testing.T) {
	cases := []struct {
		name    string
		fail    error
		wantErr bool
	}{
		{name: "charge succeeds"},
		{name: "charge fails", fail: errors.New("governance unavailable"), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeAccountingStore()
			reporter := &gatedUsageReporter{store: store, fail: tc.fail}
			_, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, JobRequest{
				ClaimedBy:     "test-node",
				Provider:      schemas.OpenAI,
				ProviderJobID: "batch_gate",
				FallbackModel: "gpt-4o-mini",
				UsageReporter: reporter,
				BaseLog: &logstore.Log{
					ID:                 "base",
					BudgetIDsParsed:    []string{"budget-1"},
					RateLimitIDsParsed: []string{"rate-1"},
					LimitRefs:          testLimitRefs,
				},
				Payload: BatchPayload{
					Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
				},
			})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, 1, reporter.begun, "one hold per settlement")
			assert.Equal(t, 1, reporter.ended, "the hold ends however the charge went")
			assert.Equal(t, []string{"budget-1"}, reporter.budgetIDs)
			assert.Equal(t, []string{"rate-1"}, reporter.rateLimitIDs)
			assert.EqualValues(t, testLimitRefs, reporter.limits)
			assert.Equal(t, 0, reporter.logsAtBegin, "the hold starts before the row is written")
			assert.Equal(t, []bool{true}, reporter.reportCarriedHold, "the charge gets the hold's context")
			assert.Equal(t, []bool{true}, reporter.reportHeldOpen, "the charge runs inside the hold")
			assert.Equal(t, []int{1}, reporter.logsAtReport, "the row is written inside the same hold")
		})
	}
}

// A reporter without a UsageGate, or no reporter at all, settles as before with no hold.
func TestAccountJob_SettlesWithoutAUsageGate(t *testing.T) {
	cases := []struct {
		name     string
		reporter *fakeUsageReporter
	}{
		{name: "reporter without a gate", reporter: &fakeUsageReporter{}},
		{name: "no reporter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeAccountingStore()
			req := JobRequest{
				ClaimedBy:     "test-node",
				Provider:      schemas.OpenAI,
				ProviderJobID: "batch_no_gate",
				FallbackModel: "gpt-4o-mini",
				Payload: BatchPayload{
					Results: []schemas.BatchResultItem{openAIResult(200, "gpt-4o-mini", 18, 9)},
				},
			}
			if tc.reporter != nil {
				req.UsageReporter = tc.reporter
			}
			summary, err := AccountBatchResults(context.Background(), store, store, fakePricing{}, req)
			require.NoError(t, err)
			require.NotNil(t, summary)
			assert.True(t, summary.Accounted)
			require.Len(t, store.logs, 1)
			if tc.reporter != nil {
				require.Len(t, tc.reporter.reports, 1)
			}
		})
	}
}

// The settlement row carries the skip-requests marker exactly when its charge skips the request, so a usage sync
// reading the row counts the same thing the charge did.
func TestBuildAggregateLog_MarkerMatchesSkipRequestCount(t *testing.T) {
	for _, skip := range []bool{false, true} {
		settlement := &Settlement{Model: "gpt-4o-mini", Object: schemas.ResponsesRequest, SkipRequestCount: skip}
		out := &Outcome{LogID: "settled"}
		entry := buildAggregateLog(JobRequest{Provider: schemas.OpenAI}, settlement, out, time.Now(), "")
		assert.Equal(t, skip, entry.GovernanceSkipRequests, "skip=%v", skip)

		reporter := &fakeUsageReporter{}
		record := &llmLogsRecord{req: JobRequest{UsageReporter: reporter}, settlement: settlement, log: entry, out: out}
		require.NoError(t, record.Report(context.Background()))
		require.Len(t, reporter.reports, 1)
		assert.Equal(t, skip, reporter.reports[0].SkipRequestCount, "skip=%v", skip)
	}
}

// relayGate is a relay reporter with a UsageGate that records the counters it was asked to hold.
type relayGate struct {
	budgetIDs    []string
	rateLimitIDs []string
	limits       []schemas.LimitRef
}

// ReportRelayUsage accepts every report.
func (g *relayGate) ReportRelayUsage(ctx context.Context, report RelayUsageReport) error { return nil }

// BeginUsage records the counters and returns a no-op release.
func (g *relayGate) BeginUsage(ctx context.Context, budgetIDs, rateLimitIDs []string, limits schemas.LimitRefs) (context.Context, func()) {
	g.budgetIDs = budgetIDs
	g.rateLimitIDs = rateLimitIDs
	g.limits = limits
	return ctx, func() {}
}

// A relay settlement holds the counters stored on its job, and settles with no hold when the reporter has no
// UsageGate or there is no reporter.
func TestRelayLogsRecord_BeginUsage(t *testing.T) {
	budgets, rateLimits := `["budget-1"]`, `["rate-1"]`
	job := &cstables.TableProviderJob{BudgetIDs: &budgets, RateLimitIDs: &rateLimits, LimitRefs: testLimitRefs}

	gate := &relayGate{}
	_, end := (&relayLogsRecord{reporter: gate, job: job}).BeginUsage(context.Background())
	end()
	assert.Equal(t, []string{"budget-1"}, gate.budgetIDs)
	assert.Equal(t, []string{"rate-1"}, gate.rateLimitIDs)
	assert.EqualValues(t, testLimitRefs, gate.limits)

	for _, reporter := range []RelayUsageReporter{nil, relayReporterWithoutGate{}} {
		ctx := context.Background()
		got, end := (&relayLogsRecord{reporter: reporter, job: job}).BeginUsage(ctx)
		end()
		assert.Equal(t, ctx, got)
	}
}

// relayReporterWithoutGate is a relay reporter that cannot hold counters.
type relayReporterWithoutGate struct{}

// ReportRelayUsage accepts every report.
func (relayReporterWithoutGate) ReportRelayUsage(ctx context.Context, report RelayUsageReport) error {
	return nil
}
