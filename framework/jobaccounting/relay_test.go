package jobaccounting

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEndpointPoller struct {
	status int
	body   string
	err    *schemas.BifrostError
	calls  int
	onPoll func()
}

// PollRelayJob counts the poll, runs onPoll, and answers with err, or with status and body.
func (p *fakeEndpointPoller) PollRelayJob(_ *schemas.BifrostContext, _ string, _ relay.JobPollRequest) (*relay.JobPollResponse, *schemas.BifrostError) {
	p.calls++
	if p.onPoll != nil {
		p.onPoll()
	}
	if p.err != nil {
		return nil, p.err
	}
	return &relay.JobPollResponse{StatusCode: p.status, ContentType: "application/json", Body: []byte(p.body)}, nil
}

type fakeEndpointLogs struct {
	rows map[string]*logstore.RelayLog
}

func newFakeEndpointLogs() *fakeEndpointLogs {
	return &fakeEndpointLogs{rows: map[string]*logstore.RelayLog{}}
}

func (l *fakeEndpointLogs) BatchCreateRelayLogsIfNotExists(_ context.Context, entries []*logstore.RelayLog) ([]string, error) {
	var inserted []string
	for _, e := range entries {
		if _, ok := l.rows[e.ID]; ok {
			continue
		}
		copied := *e
		l.rows[e.ID] = &copied
		inserted = append(inserted, e.ID)
	}
	return inserted, nil
}

func (l *fakeEndpointLogs) FindRelayLog(_ context.Context, id string) (*logstore.RelayLog, error) {
	row, ok := l.rows[id]
	if !ok {
		return nil, logstore.ErrNotFound
	}
	return row, nil
}

type fakeEndpointReporter struct {
	reports    []RelayUsageReport
	fail       bool
	failAlways bool
}

func (r *fakeEndpointReporter) ReportRelayUsage(_ context.Context, report RelayUsageReport) error {
	if r.failAlways {
		return assert.AnError
	}
	if r.fail {
		r.fail = false
		return assert.AnError
	}
	r.reports = append(r.reports, report)
	return nil
}

// failMarkOnceStore fails the first "row written" marker, after the row itself was stored.
type failMarkOnceStore struct {
	*fakeAccountingStore
	failed bool
}

func (s *failMarkOnceStore) MarkProviderJobAggregateLogWritten(ctx context.Context, id, runnerID string) error {
	if !s.failed {
		s.failed = true
		return assert.AnError
	}
	return s.fakeAccountingStore.MarkProviderJobAggregateLogWritten(ctx, id, runnerID)
}

func seedEndpointJob(t *testing.T, store *fakeAccountingStore) *cstables.TableProviderJob {
	t.Helper()
	return seedEndpointJobWithInterval(t, store, 0)
}

func seedEndpointJobWithInterval(t *testing.T, store *fakeAccountingStore, interval int) *cstables.TableProviderJob {
	t.Helper()
	snap := relay.JobSnapshot{
		Job: schemas.RelayJobConfig{
			IDPath: "JobId", StatusPath: "status", Succeeded: []string{"SUCCEEDED"}, Failed: []string{"FAILED"},
			Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}, IntervalSeconds: interval,
		},
		Usage: &schemas.RelayUsageConfig{UnitsPath: "pages", CostPerUnit: schemas.Ptr(0.05)},
	}
	params, err := sonic.MarshalString(snap)
	require.NoError(t, err)
	budgets := `["budget-1"]`
	past := time.Now().UTC().Add(-time.Second)
	job := &cstables.TableProviderJob{
		ID:   cstables.ProviderJobID(cstables.ProviderJobKindRelay, "textract", "req-1:j-1"),
		Kind: cstables.ProviderJobKindRelay, Provider: "textract", JobID: schemas.RelayScopedJobID("req-1", "j-1"),
		Params: &params, NextCheckAt: &past, VirtualKeyID: schemas.Ptr("vk-1"), BudgetIDs: &budgets,
		// Past relayStartRowWait, so a test that stores no start row settles without waiting for one.
		SourceLogID: schemas.Ptr("req-1"), CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))
	return store.jobs[job.ID]
}

func makeDue(job *cstables.TableProviderJob) {
	past := time.Now().UTC().Add(-time.Second)
	job.NextCheckAt = &past
}

func relaySweeper(store SweepStore, poller RelayJobPoller, logs RelayJobLogStore, reporter RelayUsageReporter) *Sweeper {
	return NewRelayJobSweeper(store, poller, logs, reporter, nil, SweeperConfig{ClaimedBy: "node-1"})
}

func TestEndpointJobSweeperSettlesOnce(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"IN_PROGRESS"}`}
	logs := newFakeEndpointLogs()
	// The start call's row, whose model, route and names the job row copies.
	logs.rows["req-1"] = &logstore.RelayLog{ID: "req-1", Model: "textract-v2", RoutePath: "/jobs", VirtualKeyName: schemas.Ptr("prod"),
		TeamName: schemas.Ptr("Team One"), ProjectID: schemas.Ptr("p-1"), App: schemas.Ptr("claude-code"), TeamIDsParsed: []string{"t1"}}
	reporter := &fakeEndpointReporter{}
	sweeper := relaySweeper(store, poller, logs, reporter)

	sweeper.SweepOnce(ctx)
	assert.Len(t, logs.rows, 1, "a running job writes nothing")
	assert.Equal(t, 1, job.PollAttempts)
	assert.Equal(t, "IN_PROGRESS", job.ProviderStatus)
	assert.True(t, job.NextCheckAt.After(time.Now()), "and is polled again later")

	// The governance report fails once: the row is written, the charge retried.
	poller.body = `{"status":"SUCCEEDED","pages":3}`
	reporter.fail = true
	makeDue(job)
	sweeper.SweepOnce(ctx)
	require.Len(t, logs.rows, 2)
	assert.NotNil(t, job.AggregateLogWrittenAt)
	assert.Empty(t, reporter.reports)

	pollsBefore := poller.calls
	makeDue(job)
	sweeper.SweepOnce(ctx)
	assert.Equal(t, pollsBefore, poller.calls, "a settlement resumed after its row was written does not poll again")
	require.Len(t, reporter.reports, 1)
	report := reporter.reports[0]
	assert.InDelta(t, 3*0.05, report.Cost, 1e-12)
	assert.Equal(t, []string{"budget-1"}, report.BudgetIDs)
	assert.Equal(t, "vk-1", report.VirtualKeyID)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)

	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	assert.Equal(t, logstore.RelayLogKindJob, row.Kind)
	assert.Equal(t, "j-1", *row.JobID)
	assert.Equal(t, "req-1", *row.ParentLogID)
	assert.Equal(t, report.RequestID, row.ID, "the charge is keyed by the settlement row, so governance dedupes retries")
	require.NotNil(t, row.JobDebugParsed)
	assert.Equal(t, 2, row.JobDebugParsed.Polls, "one poll found it running, one found it done")
	assert.Equal(t, "SUCCEEDED", row.JobDebugParsed.LastStatus)
	assert.Equal(t, 200, row.JobDebugParsed.LastHTTPStatus)
	assert.Equal(t, logstore.RelayJobOutcomeSucceeded, row.JobDebugParsed.Outcome)
	assert.Empty(t, row.JobDebugParsed.LastError)
	assert.Equal(t, "textract-v2", row.Model)
	assert.Equal(t, "/jobs", row.RoutePath)
	assert.Equal(t, "prod", *row.VirtualKeyName)
	assert.Equal(t, "Team One", *row.TeamName)
	assert.Equal(t, "p-1", *row.ProjectID)
	assert.Equal(t, "claude-code", *row.App)
	assert.Equal(t, []string{"t1"}, row.TeamIDsParsed)

	makeDue(job)
	sweeper.SweepOnce(ctx)
	assert.Len(t, reporter.reports, 1, "an accounted job is never charged twice")
}

func TestEndpointJobSweeperChargesAWrittenRowOverALaterReply(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour) // past the default 3600s timeout
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":9}`}

	// A worker wrote the row and stopped before recording it on the job.
	id := relayRowID(job)
	logs.rows[id] = &logstore.RelayLog{ID: id, Cost: schemas.Ptr(0.15)}

	relaySweeper(store, poller, logs, reporter).SweepOnce(context.Background())
	require.Len(t, reporter.reports, 1)
	assert.InDelta(t, 0.15, reporter.reports[0].Cost, 1e-12, "the written row is what is charged")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

func TestEndpointJobSweeperRereadsMarkersBeforePolling(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	logs := newFakeEndpointLogs()
	logs.rows[relayRowID(job)] = &logstore.RelayLog{ID: relayRowID(job), Cost: schemas.Ptr(0.15)}
	reporter := &fakeEndpointReporter{}
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}
	sweeper := relaySweeper(store, poller, logs, reporter)

	// Another node settled and charged the job after this node listed it, then stopped before
	// completing it. The stale listed copy has neither marker.
	stale := *job
	now := time.Now().UTC()
	job.AggregateLogWrittenAt, job.GovernanceReportedAt = &now, &now
	sweeper.sweepJob(context.Background(), &stale, now)
	assert.Empty(t, reporter.reports, "the markers read after listing stop a second charge")
	assert.Zero(t, poller.calls)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

func TestEndpointJobSettlementTimestampIsStable(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	job := &cstables.TableProviderJob{CreatedAt: created}
	assert.Equal(t, created, settlementTimestamp(job), "a retried settlement reuses the same ClickHouse key")
}

func TestEndpointJobSweeperFailedJobCostsNothing(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"FAILED","pages":3}`}, logs, reporter).SweepOnce(context.Background())
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	assert.Zero(t, *row.Cost)
	assert.Equal(t, "FAILED", *row.JobStatus)
	assert.Empty(t, reporter.reports, "a failed job is recorded at no charge")
}

// One 4xx poll does not forgive a job: eventually consistent APIs answer 404 for a new job and a key
// rotation answers 403, so the poll is retried until the timeout and only then ends the job unpriced.
func TestEndpointJobSweeperRetriesClientErrorsUntilTimeout(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{"not found", http.StatusNotFound, `{}`, UnpriceableReasonRelayJobGone},
		{"access denied", http.StatusForbidden, `{"__type":"AccessDeniedException"}`, UnpriceableReasonRelayJobDenied},
		{"refused id", http.StatusBadRequest, `{"__type":"InvalidJobIdException"}`, UnpriceableReasonRelayJobRefused},
		{"conflict", http.StatusConflict, `{}`, UnpriceableReasonRelayJobRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeAccountingStore()
			job := seedEndpointJob(t, store)
			poller := &fakeEndpointPoller{status: tc.status, body: tc.body}
			sweeper := relaySweeper(store, poller, newFakeEndpointLogs(), &fakeEndpointReporter{})
			sweeper.SweepOnce(ctx)
			assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus, "retried before the timeout")
			assert.True(t, job.NextCheckAt.After(time.Now()))

			job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
			makeDue(job)
			sweeper.SweepOnce(ctx)
			assert.Equal(t, 2, poller.calls, "polled once more past the timeout")
			assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
			require.NotNil(t, job.UnpriceableReason)
			assert.Equal(t, tc.reason, *job.UnpriceableReason)
		})
	}

	// A failed poll before the timeout comes back as an error, so the sweeper logs it like other kinds.
	{
		store := newFakeAccountingStore()
		job := seedEndpointJob(t, store)
		sweeper := relaySweeper(store, &fakeEndpointPoller{status: http.StatusBadGateway, body: `{}`}, newFakeEndpointLogs(), &fakeEndpointReporter{})
		poll, err := sweeper.settler.Poll(ctx, job)
		assert.Nil(t, poll)
		assert.ErrorContains(t, err, "job poll answered 502")
	}

	// The same 4xx answering a later poll before the timeout no longer matters once the job succeeds.
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	poller := &fakeEndpointPoller{status: http.StatusNotFound, body: `{}`}
	reporter := &fakeEndpointReporter{}
	sweeper := relaySweeper(store, poller, newFakeEndpointLogs(), reporter)
	sweeper.SweepOnce(ctx)
	poller.status, poller.body = 200, `{"status":"SUCCEEDED","pages":2}`
	makeDue(job)
	sweeper.SweepOnce(ctx)
	require.Len(t, reporter.reports, 1, "a job that answered 404 once is still charged when it succeeds")
	assert.InDelta(t, 2*0.05, reporter.reports[0].Cost, 1e-12)
}

// A job past its timeout is polled one last time, so one that finished just before the deadline,
// or while the sweeper was behind, is charged; one still running is written off.
func TestEndpointJobSweeperPollsOnceMorePastTimeout(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}
	reporter := &fakeEndpointReporter{}
	relaySweeper(store, poller, newFakeEndpointLogs(), reporter).SweepOnce(ctx)
	assert.Equal(t, 1, poller.calls)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	require.Len(t, reporter.reports, 1)
	assert.InDelta(t, 3*0.05, reporter.reports[0].Cost, 1e-12)

	store = newFakeAccountingStore()
	job = seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	logs := newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"IN_PROGRESS"}`}, logs, &fakeEndpointReporter{}).SweepOnce(ctx)
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonRelayJobTimeout, *job.UnpriceableReason)
	// The job row says why: the status it was stuck at and the timeout.
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	require.NotNil(t, row.JobDebugParsed)
	assert.Equal(t, 1, row.JobDebugParsed.Polls)
	assert.Equal(t, "IN_PROGRESS", row.JobDebugParsed.LastStatus)
	assert.Contains(t, row.JobDebugParsed.LastError, "did not finish")
	assert.Equal(t, logstore.RelayJobOutcomeUnpriced, row.JobDebugParsed.Outcome)
	assert.Empty(t, row.Model, "no start row to copy from leaves the job row as it was")
}

// A poll the upstream throttles, or one sent while the relay is missing from the live set (a reload,
// a config.json prune), is retried later instead of writing the job off for free.
func TestEndpointJobSweeperRetriesThrottledAndMissingRelayPolls(t *testing.T) {
	for name, c := range map[string]struct {
		poller *fakeEndpointPoller
		sent   int
	}{
		"AWS throttling as 400": {&fakeEndpointPoller{status: http.StatusBadRequest, body: `{"__type":"ThrottlingException","message":"Rate exceeded"}`}, 1},
		"relay not loaded":      {&fakeEndpointPoller{err: relay.RelayNotFoundError("textract")}, 0}, // refused locally, nothing sent
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeAccountingStore()
			job := seedEndpointJob(t, store)
			relaySweeper(store, c.poller, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(context.Background())
			assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
			assert.Equal(t, c.sent, job.PollAttempts, "only a poll that was sent is counted")
			assert.True(t, job.NextCheckAt.After(time.Now()), "polled again after the backoff")
		})
	}
}

// A missing relay at the deadline sends no check: the job row counts none for it and shows no HTTP status.
func TestRelayJobEndingWithAMissingRelayRecordsNoCheck(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	logs := newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{err: relay.RelayNotFoundError("textract")}, logs, &fakeEndpointReporter{}).SweepOnce(context.Background())
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	require.NotNil(t, row.JobDebugParsed)
	assert.Equal(t, 0, row.JobDebugParsed.Polls)
	assert.Zero(t, row.JobDebugParsed.LastHTTPStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonRelayDeleted, *job.UnpriceableReason, "a relay still missing at the timeout was deleted, not a timeout")
	assert.Empty(t, row.JobDebugParsed.LastStatus, "the upstream never reported a status, so none is shown")
}

// A status the upstream reported is kept, even one that reads "started", when the final check fails.
func TestRelayJobKeepsTheUpstreamsLastStatus(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	job.ProviderStatus = "started"
	logs := newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{status: 503, body: `{}`}, logs, &fakeEndpointReporter{}).SweepOnce(context.Background())
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	require.NotNil(t, row.JobDebugParsed)
	assert.Equal(t, "started", row.JobDebugParsed.LastStatus)
}

// Before its timeout a job whose relay is missing is retried, since a relay can be missing for a
// moment during a reload.
func TestRelayJobWithAMissingRelayIsRetriedBeforeItsTimeout(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	relaySweeper(store, &fakeEndpointPoller{err: relay.RelayNotFoundError("textract")}, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(context.Background())
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	assert.Nil(t, job.UnpriceableReason)
}

// A succeeded job whose reply carries no units cannot be priced, so it is not recorded as a free success.
func TestEndpointJobSweeperSucceededWithoutUnitsIsUnpriceable(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	logs := newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","DocumentMetadata":{"Pages":3}}`}, logs, &fakeEndpointReporter{}).SweepOnce(context.Background())
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	require.NotNil(t, job.UnpriceableReason)
	assert.Equal(t, UnpriceableReasonRelayJobNoUsage, *job.UnpriceableReason)
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row, "every job that ends gets a row")
	assert.Nil(t, row.Cost, "an unknown cost is not $0")
	assert.Equal(t, "SUCCEEDED", *row.JobStatus)
}

// Every ending writes a job row with a blank cost and its reason, and charges nothing.
func TestEndpointJobEndingUnpricedGetsARow(t *testing.T) {
	for name, tc := range map[string]struct {
		poller    *fakeEndpointPoller
		reason    string
		jobStatus string
	}{
		"timed out":     {&fakeEndpointPoller{status: 200, body: `{"status":"IN_PROGRESS"}`}, UnpriceableReasonRelayJobTimeout, "IN_PROGRESS"},
		"gone":          {&fakeEndpointPoller{status: http.StatusNotFound, body: `{}`}, UnpriceableReasonRelayJobGone, UnpriceableReasonRelayJobGone},
		"access denied": {&fakeEndpointPoller{status: http.StatusForbidden, body: `{}`}, UnpriceableReasonRelayJobDenied, UnpriceableReasonRelayJobDenied},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeAccountingStore()
			job := seedEndpointJob(t, store)
			job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
			logs := newFakeEndpointLogs()
			reporter := &fakeEndpointReporter{}
			relaySweeper(store, tc.poller, logs, reporter).SweepOnce(context.Background())

			assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
			assert.Equal(t, tc.reason, *job.UnpriceableReason)
			row := logs.rows[relayRowID(job)]
			require.NotNil(t, row)
			assert.Nil(t, row.Cost)
			assert.Equal(t, tc.jobStatus, *row.JobStatus)
			assert.Equal(t, tc.reason, *row.ErrorDetailsParsed.Error.Type)
			assert.Empty(t, reporter.reports)
		})
	}
}

// A retry after the row's marker failed keeps the unpriced ending instead of counting it as a $0 job.
func TestEndpointJobUnpricedRowSurvivesAFailedMarker(t *testing.T) {
	inner := newFakeAccountingStore()
	job := seedEndpointJob(t, inner)
	store := &failMarkOnceStore{fakeAccountingStore: inner}
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED"}`}
	sweeper := relaySweeper(store, poller, logs, reporter)
	sweeper.SweepOnce(context.Background())
	require.Len(t, logs.rows, 1)

	poller.body = `{"status":"SUCCEEDED","pages":3}`
	makeDue(job)
	sweeper.SweepOnce(context.Background())
	assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	assert.Equal(t, UnpriceableReasonRelayJobNoUsage, *job.UnpriceableReason)
	assert.Nil(t, logs.rows[relayRowID(job)].Cost)
	assert.Empty(t, reporter.reports)
}

// A settlement that keeps failing backs off like a poll instead of retrying on every sweep.
func TestEndpointJobSweeperBacksOffFailedSettlement(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	reporter := &fakeEndpointReporter{failAlways: true}
	sweeper := relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, newFakeEndpointLogs(), reporter)
	sweeper.SweepOnce(context.Background())
	assert.Equal(t, 1, job.PollAttempts)
	assert.True(t, job.NextCheckAt.After(time.Now()))
	sweeper.SweepOnce(context.Background())
	assert.Equal(t, 1, job.PollAttempts, "not due again yet, so the second sweep leaves it alone")
}

// A final poll failing while another node writes the row must not write the job off.
func TestEndpointJobFinalPollFailureRacingAWrittenRowStillCharges(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}
	poller := &fakeEndpointPoller{status: http.StatusNotFound, body: `{}`, onPoll: func() {
		now := time.Now().UTC()
		logs.rows[relayRowID(job)] = &logstore.RelayLog{ID: relayRowID(job), Cost: schemas.Ptr(0.15)}
		job.AggregateLogWrittenAt = &now
		job.AccountingStatus = cstables.ProviderJobAccountingStatusError
	}}
	relaySweeper(store, poller, logs, reporter).SweepOnce(context.Background())
	require.Len(t, reporter.reports, 1)
	assert.InDelta(t, 0.15, reporter.reports[0].Cost, 1e-12)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

func TestEndpointJobRowWrittenMarkerFailedReplyWithoutUsageCharges(t *testing.T) {
	inner := newFakeAccountingStore()
	job := seedEndpointJob(t, inner)
	store := &failMarkOnceStore{fakeAccountingStore: inner}
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}
	sweeper := relaySweeper(store, poller, logs, reporter)

	sweeper.SweepOnce(context.Background())
	require.Len(t, logs.rows, 1)
	require.Nil(t, job.AggregateLogWrittenAt)
	assert.Empty(t, reporter.reports)

	poller.body = `{"status":"SUCCEEDED"}`
	makeDue(job)
	sweeper.SweepOnce(context.Background())
	require.Len(t, reporter.reports, 1, "the written row is charged, not written off")
	assert.InDelta(t, 3*0.05, reporter.reports[0].Cost, 1e-12)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

func TestEndpointJobMarkedWrittenWithRowMissing(t *testing.T) {
	ctx := context.Background()
	marked := func(t *testing.T, store *fakeAccountingStore) *cstables.TableProviderJob {
		job := seedEndpointJob(t, store)
		now := time.Now().UTC()
		job.AggregateLogWrittenAt = &now
		return job
	}

	t.Run("already reported", func(t *testing.T) {
		store := newFakeAccountingStore()
		job := marked(t, store)
		now := time.Now().UTC()
		job.GovernanceReportedAt = &now
		reporter := &fakeEndpointReporter{}
		relaySweeper(store, &fakeEndpointPoller{}, newFakeEndpointLogs(), reporter).SweepOnce(ctx)
		assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
		assert.Empty(t, reporter.reports)
	})
	t.Run("no reporter", func(t *testing.T) {
		store := newFakeAccountingStore()
		job := marked(t, store)
		relaySweeper(store, &fakeEndpointPoller{}, newFakeEndpointLogs(), nil).SweepOnce(ctx)
		assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	})
	t.Run("unreported before the deadline retries", func(t *testing.T) {
		store := newFakeAccountingStore()
		job := marked(t, store)
		relaySweeper(store, &fakeEndpointPoller{}, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(ctx)
		assert.Equal(t, cstables.ProviderJobAccountingStatusError, job.AccountingStatus)
		assert.True(t, job.NextCheckAt.After(time.Now()))
	})
	t.Run("unreported past the deadline parks", func(t *testing.T) {
		store := newFakeAccountingStore()
		job := marked(t, store)
		job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
		relaySweeper(store, &fakeEndpointPoller{}, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(ctx)
		assert.Equal(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
		require.NotNil(t, job.UnpriceableReason)
		assert.Equal(t, UnpriceableReasonRelayJobRowMissing, *job.UnpriceableReason)
	})
}

func TestEndpointJobIsNotCappedAtMaxPollAttempts(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.PollAttempts = MaxPollAttempts
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"IN_PROGRESS"}`}, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(context.Background())
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, job.AccountingStatus)
	assert.Equal(t, MaxPollAttempts+1, job.PollAttempts)
}

func TestEndpointJobFreshClaimIsNotPolled(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	now := time.Now().UTC()
	job.AccountingStatus = cstables.ProviderJobAccountingStatusProcessing
	job.ClaimedAt = &now
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}
	relaySweeper(store, poller, newFakeEndpointLogs(), &fakeEndpointReporter{}).SweepOnce(context.Background())
	assert.Zero(t, poller.calls)
	assert.True(t, job.NextCheckAt.After(now))
}

func TestEndpointJobKeepsItsIntervalAfterFailures(t *testing.T) {
	const interval = 300 * time.Second
	for name, setup := range map[string]struct {
		poller   *fakeEndpointPoller
		reporter *fakeEndpointReporter
	}{
		"poll failure":       {&fakeEndpointPoller{status: http.StatusBadGateway, body: `{}`}, &fakeEndpointReporter{}},
		"settlement failure": {&fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, &fakeEndpointReporter{failAlways: true}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeAccountingStore()
			job := seedEndpointJobWithInterval(t, store, int(interval/time.Second))
			before := time.Now().UTC()
			relaySweeper(store, setup.poller, newFakeEndpointLogs(), setup.reporter).SweepOnce(context.Background())
			after := time.Now().UTC()
			require.NotNil(t, job.NextCheckAt)
			assert.False(t, job.NextCheckAt.Before(before.Add(interval)))
			assert.False(t, job.NextCheckAt.After(after.Add(interval)), "no jitter on a relay job's own interval")
		})
	}
}

func TestRelayRowIDDiffersFromBatch(t *testing.T) {
	assert.NotEqual(t,
		AccountingLogID(ProviderJobKindBatch, schemas.OpenAI, "job-1"),
		AccountingLogID(ProviderJobKindRelay, schemas.OpenAI, "job-1"))
}

// Relay claims are named like the other kinds': the kind, then the node, or this process when unclustered.
func TestRelayRunnerIDAndBackoffMatchTheOtherKinds(t *testing.T) {
	assert.Equal(t, "relay-sweeper:node-1", RunnerID("relay-sweeper", "node-1"))
	assert.Equal(t, RunnerID("relay-sweeper", ""), RunnerID("relay-sweeper", ""), "stable across reloads within a process")
	assert.True(t, strings.HasPrefix(RunnerID("relay-sweeper", ""), "relay-sweeper:"))

	relay, video := &RelaySettler{}, NewVideoSettler(nil)
	for _, attempts := range []int{0, 20, 40} {
		assert.Equal(t, video.Backoff(attempts, 30*time.Second), relay.Backoff(attempts, 30*time.Second), "attempts %d", attempts)
	}
	assert.Equal(t, 5*time.Minute, relay.Backoff(40, 30*time.Second))
}

// The job details record the status the upstream answered, and count a final poll that got no answer.
func TestRelayJobDebugRecordsTheAnsweredStatusAndEverySentPoll(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		poller     *fakeEndpointPoller
		wantStatus int
	}{
		{"throttled 400 past the deadline", &fakeEndpointPoller{status: http.StatusBadRequest, body: `{"__type":"ThrottlingException"}`}, http.StatusBadRequest},
		{"no answer past the deadline", &fakeEndpointPoller{err: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "connection reset"}}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeAccountingStore()
			job := seedEndpointJob(t, store)
			job.PollAttempts = 2
			job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
			logs := newFakeEndpointLogs()
			relaySweeper(store, tc.poller, logs, &fakeEndpointReporter{}).SweepOnce(ctx)
			row := logs.rows[relayRowID(job)]
			require.NotNil(t, row)
			require.NotNil(t, row.JobDebugParsed)
			assert.Equal(t, tc.wantStatus, row.JobDebugParsed.LastHTTPStatus)
			assert.Equal(t, 3, row.JobDebugParsed.Polls, "two earlier polls and the one that ended the job")
		})
	}
}

// seedRelayJobGeneration records a job the way the start call does, in generation gen of upstream id j-1.
func seedRelayJobGeneration(t *testing.T, store *fakeAccountingStore, gen int) *cstables.TableProviderJob {
	t.Helper()
	job := seedEndpointJob(t, store)
	delete(store.jobs, job.ID)
	id, scoped := RelayJobRowID("textract", "", "j-1", gen)
	job.ID, job.JobID = id, scoped
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))
	return store.jobs[id]
}

func statusCheck(status int, body string) JobRequest {
	return JobRequest{Provider: "textract", ProviderJobID: "j-1", ClaimedBy: "logging:node-1",
		Payload: RelayStatusCheckPayload{StatusCode: status, ContentType: "application/json", Body: []byte(body), RequestID: "call-9",
			Matches: []schemas.RelayJobMatch{{Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}}}}
}

// A caller's status check that finds the job finished settles it there, as a terminal video retrieve does.
func TestRelayStatusCheckSettlesAFinishedJobOnce(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, store, 1)
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}

	out, err := AccountRelayJob(ctx, store, logs, reporter, donePoller(3), statusCheck(200, `{"status":"IN_PROGRESS"}`))
	require.NoError(t, err)
	assert.Nil(t, out, "a running job is left to the sweeper")
	assert.Empty(t, logs.rows)

	out, err = AccountRelayJob(ctx, store, logs, reporter, donePoller(3), statusCheck(200, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, out.Accounted)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	require.Len(t, reporter.reports, 1)
	assert.InDelta(t, 3*0.05, reporter.reports[0].Cost, 1e-12)
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	assert.Equal(t, "call-9", row.JobDebugParsed.SettledByRequestID)
	assert.Equal(t, 1, row.JobDebugParsed.Polls, "Bifrost confirmed it with one poll of its own")

	_, err = AccountRelayJob(ctx, store, logs, reporter, donePoller(3), statusCheck(200, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	assert.Len(t, reporter.reports, 1, "a later status check finds the job settled and charges nothing")
}

// The caller's reply only says the job looks finished: Bifrost's own poll prices it, so a reply the
// caller shaped (fewer pages, no usage) cannot change the charge, and a job Bifrost still sees
// running is left to the sweeper.
func TestRelayStatusCheckIsPricedFromBifrostsOwnPoll(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, store, 1)
	logs := newFakeEndpointLogs()
	reporter := &fakeEndpointReporter{}

	running := &fakeEndpointPoller{status: 200, body: `{"status":"IN_PROGRESS"}`}
	out, err := AccountRelayJob(ctx, store, logs, reporter, running, statusCheck(200, `{"status":"SUCCEEDED"}`))
	require.NoError(t, err)
	assert.Nil(t, out, "Bifrost still sees it running")
	assert.Equal(t, 1, running.calls)
	assert.Equal(t, 1, store.jobs[job.ID].PollAttempts, "the confirming poll is counted though it settled nothing")
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)

	missing := &fakeEndpointPoller{err: relay.RelayNotFoundError("textract")}
	out, err = AccountRelayJob(ctx, store, logs, reporter, missing, statusCheck(200, `{"status":"SUCCEEDED"}`))
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.Equal(t, 1, store.jobs[job.ID].PollAttempts, "a relay that is not loaded sent nothing, so nothing is counted")

	out, err = AccountRelayJob(ctx, store, logs, reporter, nil, statusCheck(200, `{"status":"SUCCEEDED","pages":1}`))
	require.NoError(t, err)
	assert.Nil(t, out, "with no poller the sweeper settles it")

	out, err = AccountRelayJob(ctx, store, logs, reporter, donePoller(3), statusCheck(200, `{"status":"SUCCEEDED","pages":1}`))
	require.NoError(t, err)
	require.NotNil(t, out)
	require.Len(t, reporter.reports, 1)
	assert.InDelta(t, 3*0.05, reporter.reports[0].Cost, 1e-12, "priced from Bifrost's poll, not the caller's one page")
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	assert.Equal(t, 2, row.JobDebugParsed.Polls, "the earlier running confirmation and the one that settled")
}

// A job settles only from a check that matched its own poll template: another job's check with the
// same id, or one from a template changed since the start, is left to the sweeper.
func TestRelayStatusCheckSettlesOnlyFromTheJobsOwnPollTemplate(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, store, 1)
	logs := newFakeEndpointLogs()
	finished := func(poll schemas.RelayJobPoll) JobRequest {
		req := statusCheck(200, `{"status":"SUCCEEDED","pages":3}`)
		load := req.Payload.(RelayStatusCheckPayload)
		load.Matches = []schemas.RelayJobMatch{{Poll: poll}}
		req.Payload = load
		return req
	}
	none := statusCheck(200, `{"status":"SUCCEEDED","pages":3}`)
	load := none.Payload.(RelayStatusCheckPayload)
	load.Matches = nil
	none.Payload = load
	out, err := AccountRelayJob(ctx, store, logs, nil, donePoller(3), none)
	require.NoError(t, err)
	assert.Nil(t, out, "a check that names no template settles nothing")
	out, err = AccountRelayJob(ctx, store, logs, nil, donePoller(3), finished(schemas.RelayJobPoll{Method: "GET", Path: "/exports/{{job.id}}"}))
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus, "another template's reply does not settle it")

	out, err = AccountRelayJob(ctx, store, logs, nil, donePoller(3), finished(schemas.RelayJobPoll{Method: "get", Path: "/jobs/{{job.id}}", Headers: map[string]string{}}))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, out.Accounted, "its own template settles it, whatever the method case or an empty header map")
}

func TestRelayStatusCheckIgnoresUnknownJobsAndFailedReplies(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	logs := newFakeEndpointLogs()
	out, err := AccountRelayJob(ctx, store, logs, nil, donePoller(3), statusCheck(200, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	assert.Nil(t, out, "an id Bifrost never saw started is not billed to anyone")

	job := seedRelayJobGeneration(t, store, 1)
	out, err = AccountRelayJob(ctx, store, logs, nil, donePoller(3), statusCheck(500, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

// A slow reply to a check sent before a reused id opened its new generation is about the earlier job,
// so it does not settle the new one; a check sent after it opened still does.
func TestRelayStatusCheckSentBeforeTheGenerationOpenedIsIgnored(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	first := seedRelayJobGeneration(t, store, 1)
	first.AccountingStatus = cstables.ProviderJobAccountingStatusAccounted
	second := seedRelayJobGeneration(t, store, 2)
	reporter := &fakeEndpointReporter{}
	late := statusCheck(200, `{"status":"SUCCEEDED","pages":1}`)
	payload := late.Payload.(RelayStatusCheckPayload)
	payload.SentAt = second.CreatedAt.Add(-time.Second)
	late.Payload = payload
	out, err := AccountRelayJob(ctx, store, newFakeEndpointLogs(), reporter, donePoller(1), late)
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, second.AccountingStatus)

	payload.SentAt = second.CreatedAt.Add(time.Second)
	late.Payload = payload
	out, err = AccountRelayJob(ctx, store, newFakeEndpointLogs(), reporter, donePoller(1), late)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, second.ID, out.JobID)
}

// With reused_id_is_new_job, a status check settles the open generation, not one already charged.
func TestRelayStatusCheckSettlesTheOpenGeneration(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	first := seedRelayJobGeneration(t, store, 1)
	first.AccountingStatus = cstables.ProviderJobAccountingStatusAccounted
	second := seedRelayJobGeneration(t, store, 2)
	reporter := &fakeEndpointReporter{}
	out, err := AccountRelayJob(ctx, store, newFakeEndpointLogs(), reporter, donePoller(1), statusCheck(200, `{"status":"SUCCEEDED","pages":1}`))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, second.ID, out.JobID)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, second.AccountingStatus)
	require.Len(t, reporter.reports, 1)
}

// donePoller answers every poll with a finished job of the given pages.
func donePoller(pages int) *fakeEndpointPoller {
	return &fakeEndpointPoller{status: 200, body: fmt.Sprintf(`{"status":"SUCCEEDED","pages":%d}`, pages)}
}

// A job Bifrost started stays known after it settles, so a caller can still read its results for
// free; an id it never started is not.
func TestHasRelayJob(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	known := func(store JobStore, routeKey string) bool {
		ok, _ := HasRelayJob(ctx, store, "textract", routeKey, "j-1")
		return ok
	}
	_, err := HasRelayJob(ctx, store, "textract", "", "j-1")
	assert.Error(t, err, "the store's own error comes back, so the caller can tell not-found from a failure")
	job := seedRelayJobGeneration(t, store, 1)
	assert.True(t, known(store, ""))
	job.AccountingStatus = cstables.ProviderJobAccountingStatusAccounted
	assert.True(t, known(store, ""), "a settled job is still known")
	assert.False(t, known(store, "rother"), "another route's job is not")
	ok, err := HasRelayJob(ctx, nil, "textract", "", "j-1")
	assert.False(t, ok)
	assert.NoError(t, err)
}

// Two routes started the same id with templates that both fit: a reply the first job's statuses do
// not call finished still settles the second, whose statuses do.
func TestRelayStatusCheckTriesTheNextRoutesJob(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	// The second route's job is seeded and moved to its own route key first, so seeding the first
	// route's job afterwards does not overwrite it.
	second := seedRelayJobGeneration(t, store, 1)
	delete(store.jobs, second.ID)
	secondID, scoped := RelayJobRowID("textract", "rsecond", "j-1", 1)
	second.ID, second.JobID = secondID, scoped
	params := strings.Replace(*second.Params, `"succeeded":["SUCCEEDED"]`, `"succeeded":["DONE"]`, 1)
	second.Params = &params
	require.NoError(t, store.UpsertProviderJob(ctx, second))
	first := seedRelayJobGeneration(t, store, 1)
	require.NotEqual(t, first.ID, secondID)
	require.Contains(t, store.jobs, first.ID, "the first route's job is stored")
	require.Contains(t, store.jobs, secondID, "the second route's job is stored")
	poll := schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}
	req := statusCheck(200, `{"status":"DONE","pages":2}`)
	load := req.Payload.(RelayStatusCheckPayload)
	load.Matches = []schemas.RelayJobMatch{{RouteKey: "", Poll: poll}, {RouteKey: "rsecond", Poll: poll}}
	req.Payload = load
	poller := &fakeEndpointPoller{status: 200, body: `{"status":"DONE","pages":2}`}
	out, err := AccountRelayJob(ctx, store, newFakeEndpointLogs(), nil, poller, req)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, secondID, out.JobID)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[first.ID].AccountingStatus, "the first route reads DONE as running and is left open")
}

// A settlement that resumes from a cost row already written sends no poll, so it counts none.
func TestRelayResumedSettlementCountsNoPoll(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, store, 1)
	now := time.Now().UTC()
	store.jobs[job.ID].AggregateLogWrittenAt = &now
	store.jobs[job.ID].PollAttempts = 3
	logs := newFakeEndpointLogs()
	logs.rows[relayRowID(job)] = &logstore.RelayLog{ID: relayRowID(job), Cost: schemas.Ptr(0.15)}
	poller := donePoller(3)
	reporter := &fakeEndpointReporter{}
	out, err := AccountRelayJob(ctx, store, logs, reporter, poller, statusCheck(200, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	require.NotNil(t, out, "the settlement resumed")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[job.ID].AccountingStatus)
	require.Len(t, reporter.reports, 1, "the stored cost is reported once")
	assert.InDelta(t, 0.15, reporter.reports[0].Cost, 1e-12)
	assert.Zero(t, poller.calls, "nothing was sent")
	assert.Equal(t, 3, store.jobs[job.ID].PollAttempts)
}

// A last poll that never reached the upstream records no upstream status: the gateway's own 502 is
// not something the upstream said.
func TestRelayJobDebugRecordsNoStatusWhenThePollNeverConnected(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	unreachable := &schemas.BifrostError{StatusCode: schemas.Ptr(http.StatusBadGateway), Error: &schemas.ErrorField{Message: "connection refused"}}
	logs := newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{err: unreachable}, logs, &fakeEndpointReporter{}).SweepOnce(context.Background())
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row)
	require.NotNil(t, row.JobDebugParsed)
	assert.Zero(t, row.JobDebugParsed.LastHTTPStatus)
}

// Past its deadline, a caller's check whose confirming poll fails leaves the job to the sweeper
// instead of writing it off: a brief upstream error must not cost a charge.
func TestRelayStatusCheckNeverWritesOffAnOverdueJob(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, store, 1)
	store.jobs[job.ID].CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	failing := &fakeEndpointPoller{status: http.StatusServiceUnavailable, body: `{}`}
	out, err := AccountRelayJob(ctx, store, newFakeEndpointLogs(), &fakeEndpointReporter{}, failing, statusCheck(200, `{"status":"SUCCEEDED","pages":3}`))
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.Equal(t, 1, failing.calls)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusUnpriceable, store.jobs[job.ID].AccountingStatus, "left open for the sweeper")
	assert.Equal(t, 1, store.jobs[job.ID].PollAttempts, "the poll it sent is still counted")
}

type failingPollCountStore struct{ *fakeAccountingStore }

func (failingPollCountStore) IncrementProviderJobPollAttempts(context.Context, string) error {
	return fmt.Errorf("database unavailable")
}

type recordingWarnLogger struct {
	schemas.Logger
	warnings []string
}

func (l *recordingWarnLogger) Warn(msg string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}

// A poll count that cannot be written is reported and does not stop the job from settling.
func TestRelayFailedPollCountIsReported(t *testing.T) {
	ctx := context.Background()
	inner := newFakeAccountingStore()
	job := seedRelayJobGeneration(t, inner, 1)
	logger := &recordingWarnLogger{}
	req := statusCheck(200, `{"status":"SUCCEEDED","pages":3}`)
	load := req.Payload.(RelayStatusCheckPayload)
	load.Logger = logger
	req.Payload = load
	out, err := AccountRelayJob(ctx, failingPollCountStore{inner}, newFakeEndpointLogs(), &fakeEndpointReporter{}, donePoller(3), req)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, out.Accounted, "the job still settles")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, inner.jobs[job.ID].AccountingStatus)
	require.Len(t, logger.warnings, 1)
	assert.Contains(t, logger.warnings[0], job.ID)
}

// A poll that fails before the deadline returns no job, so the sweeper reschedules the copy it listed;
// that copy carries the new count, so the backoff grows from the attempt just made.
func TestRelayFailedPollUpdatesTheListedCount(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	listed := *store.jobs[job.ID]
	listed.PollAttempts = 19
	store.jobs[job.ID].PollAttempts = 19
	settler := &RelaySettler{store: store, poller: &fakeEndpointPoller{status: http.StatusServiceUnavailable, body: `{}`}, logs: newFakeEndpointLogs()}
	_, err := settler.Poll(ctx, &listed)
	require.Error(t, err)
	assert.Equal(t, 20, listed.PollAttempts, "the listed copy has the attempt just sent")
	assert.Equal(t, 20, store.jobs[job.ID].PollAttempts, "counted once on the row")
}

// A job settles from its start call's Relay Logs row, as an LLM job row does from its source log. A
// job settled before that row is written (a caller's check moments after the start) waits for it
// rather than settling without the start's details; once the row is long gone it settles without.
func TestRelayJobWaitsForItsStartRow(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().UTC()
	logs := newFakeEndpointLogs()
	sweeper := relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, logs, &fakeEndpointReporter{})
	sweeper.SweepOnce(ctx)
	assert.Nil(t, logs.rows[relayRowID(job)], "no settlement row before the start row exists")
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus, "the job waits")
	assert.Zero(t, job.PollAttempts, "and sends no status check while it waits")

	logs.rows["req-1"] = &logstore.RelayLog{ID: "req-1", RoutePath: "/v1/textract", App: schemas.Ptr("curl"),
		UserAgent: schemas.Ptr("curl/8.7.1"), VirtualKeyName: schemas.Ptr("team-key"), UserEmail: schemas.Ptr("a@b.c")}
	makeDue(job)
	sweeper.SweepOnce(ctx)
	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row, "it settles once the start row is written")
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
	assert.Equal(t, 1, row.JobDebugParsed.Polls, "one status check in all, sent once the start row was there")
	assert.Equal(t, "/v1/textract", row.RoutePath)
	require.NotNil(t, row.UserAgent)
	assert.Equal(t, "curl/8.7.1", *row.UserAgent)
	require.NotNil(t, row.VirtualKeyName)
	assert.Equal(t, "team-key", *row.VirtualKeyName)

	// Past the wait, a start row that never came (retention, a failed write) is taken as gone: the
	// job settles without its names, its route from the job row.
	store = newFakeAccountingStore()
	old := seedEndpointJob(t, store)
	old.Endpoint = "/v1/older"
	logs = newFakeEndpointLogs()
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, logs, &fakeEndpointReporter{}).SweepOnce(ctx)
	require.NotNil(t, logs.rows[relayRowID(old)])
	assert.Equal(t, "/v1/older", logs.rows[relayRowID(old)].RoutePath)
	assert.Nil(t, logs.rows[relayRowID(old)].VirtualKeyName)
}

// Only the start call's x-bf-dim-* values are stored with a job, for its settlement's metrics
// labels; no names or emails are.
func TestRelayJobStoresOnlyItsDimensions(t *testing.T) {
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	params := WithRelayJobDimensions(*job.Params, map[string]string{"region": "eu-west"})
	job.Params = &params
	assert.Equal(t, map[string]string{"region": "eu-west"}, relayJobDimensions(job))
	_, err := relay.ParseJobSnapshot(params)
	require.NoError(t, err, "the snapshot still reads with the dimensions beside it")
	assert.Equal(t, *seedEndpointJob(t, newFakeAccountingStore()).Params, WithRelayJobDimensions(*seedEndpointJob(t, newFakeAccountingStore()).Params, nil), "no dimensions, no change")
}

type recordingRelayEmitter struct {
	rows []*logstore.RelayLog
	dims []map[string]string
}

func (r *recordingRelayEmitter) EmitRelaySettlement(_ context.Context, entry *logstore.RelayLog, dims map[string]string) {
	r.rows = append(r.rows, entry)
	r.dims = append(r.dims, dims)
}

// The row was saved but its marker failed, so that attempt never emitted. The retry that finds the
// row emits it once, with the start call's dimensions.
func TestRelaySettlementEmittedAfterMarkerFailure(t *testing.T) {
	inner := newFakeAccountingStore()
	job := seedEndpointJob(t, inner)
	params := WithRelayJobDimensions(*job.Params, map[string]string{"region": "eu-west"})
	job.Params = &params
	store := &failMarkOnceStore{fakeAccountingStore: inner}
	logs := newFakeEndpointLogs()
	emitter := &recordingRelayEmitter{}
	sweeper := NewRelayJobSweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, logs, &fakeEndpointReporter{}, emitter, SweeperConfig{ClaimedBy: "node-1"})

	sweeper.SweepOnce(context.Background())
	require.Len(t, logs.rows, 1)
	require.Empty(t, emitter.rows, "nothing is emitted before the marker is saved")

	makeDue(job)
	sweeper.SweepOnce(context.Background())
	sweeper.SweepOnce(context.Background())
	require.Len(t, emitter.rows, 1)
	require.NotNil(t, emitter.rows[0].Cost)
	assert.InDelta(t, 3*0.05, *emitter.rows[0].Cost, 1e-12)
	assert.Equal(t, map[string]string{"region": "eu-west"}, emitter.dims[0])
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus)
}

// A settled job is reported to the trace-fed connectors once, with the row it wrote, on the sweeper
// path and on a caller's check alike; settling again does not report it twice.
func TestRelaySettlementIsEmittedOnce(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	logs := newFakeEndpointLogs()
	emitter := &recordingRelayEmitter{}
	sweeper := NewRelayJobSweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":3}`}, logs, &fakeEndpointReporter{}, emitter, SweeperConfig{ClaimedBy: "node-1"})
	sweeper.SweepOnce(ctx)
	sweeper.SweepOnce(ctx)
	require.Len(t, emitter.rows, 1)
	assert.Equal(t, relayRowID(job), emitter.rows[0].ID)
	require.NotNil(t, emitter.rows[0].Cost)
	assert.InDelta(t, 3*0.05, *emitter.rows[0].Cost, 1e-12)

	// A caller's check that settles a job reports it through the emitter it carries.
	store = newFakeAccountingStore()
	seedRelayJobGeneration(t, store, 1)
	caller := &recordingRelayEmitter{}
	req := statusCheck(200, `{"status":"SUCCEEDED","pages":3}`)
	load := req.Payload.(RelayStatusCheckPayload)
	load.Emitter = caller
	req.Payload = load
	out, err := AccountRelayJob(ctx, store, newFakeEndpointLogs(), &fakeEndpointReporter{}, donePoller(3), req)
	require.NoError(t, err)
	require.NotNil(t, out)
	require.Len(t, caller.rows, 1)
}

// Three start routes priced differently share one status check: each job is billed at the price its
// own route had at the start, and a caller's check settles only the job it names.
func TestRelayRoutesSharingAStatusCheckBillTheirOwnPrice(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	poll := schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}
	key := relay.JobPollKey(poll)
	prices := map[string]float64{"j-a": 0.01, "j-b": 0.02, "j-c": 0.03}
	ids := map[string]string{}
	for upstreamID, price := range prices {
		snap := relay.JobSnapshot{
			Job:   schemas.RelayJobConfig{IDPath: "JobId", StatusPath: "status", Succeeded: []string{"SUCCEEDED"}, Poll: poll},
			Usage: &schemas.RelayUsageConfig{UnitsPath: "pages", CostPerUnit: schemas.Ptr(price)},
		}
		params, err := sonic.MarshalString(snap)
		require.NoError(t, err)
		id, scoped := RelayJobRowID("textract", key, upstreamID, 1)
		past := time.Now().UTC().Add(-time.Second)
		require.NoError(t, store.UpsertProviderJob(ctx, &cstables.TableProviderJob{ID: id, Kind: cstables.ProviderJobKindRelay, Provider: "textract",
			JobID: scoped, Params: &params, NextCheckAt: &past, CreatedAt: time.Now().UTC()}))
		ids[upstreamID] = id
	}

	// A caller's check for j-b settles j-b alone, at its own route's price.
	req := statusCheck(200, `{"status":"SUCCEEDED","pages":10}`)
	req.ProviderJobID = "j-b"
	load := req.Payload.(RelayStatusCheckPayload)
	load.Matches = []schemas.RelayJobMatch{{RouteKey: key, Poll: poll}}
	req.Payload = load
	logs := newFakeEndpointLogs()
	out, err := AccountRelayJob(ctx, store, logs, nil, donePoller(10), req)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, ids["j-b"], out.JobID)
	assert.NotEqual(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[ids["j-a"]].AccountingStatus)

	// The sweeper settles the other two, each at its own price.
	relaySweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":10}`}, logs, nil).SweepOnce(ctx)
	for upstreamID, price := range prices {
		job := store.jobs[ids[upstreamID]]
		assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, job.AccountingStatus, upstreamID)
		row := logs.rows[relayRowID(job)]
		require.NotNil(t, row, upstreamID)
		require.NotNil(t, row.Cost, upstreamID)
		assert.InDelta(t, 10*price, *row.Cost, 1e-12, upstreamID)
	}
}

// startRouteStore reads jobs from a fake store, answering ErrNotFound for a missing row as the config
// store does, and failing reads of failID.
type startRouteStore struct {
	*fakeAccountingStore
	failID string
}

// GetProviderJob returns the stored job, ErrNotFound when there is none, or an error for failID.
func (s *startRouteStore) GetProviderJob(_ context.Context, jobID string) (*cstables.TableProviderJob, error) {
	if jobID == s.failID {
		return nil, errors.New("connection reset")
	}
	job, ok := s.jobs[jobID]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	return job, nil
}

// TestRelayJobStartRouteReturnsAFailedLaterRead checks the newest generation's start route wins, and a
// later generation that fails to read is an error rather than a fallback to an older job's route.
func TestRelayJobStartRouteReturnsAFailedLaterRead(t *testing.T) {
	ctx := context.Background()
	fake := newFakeAccountingStore()
	for gen, routeID := range map[int]string{1: "route-a", 2: "route-b"} {
		job := seedRelayJobGeneration(t, fake, gen)
		snap, err := relay.ParseJobSnapshot(*job.Params)
		require.NoError(t, err)
		snap.RouteID = routeID
		params, err := sonic.MarshalString(snap)
		require.NoError(t, err)
		job.Params = &params
	}
	store := &startRouteStore{fakeAccountingStore: fake}
	routeID, err := RelayJobStartRoute(ctx, store, "textract", "", "j-1")
	require.NoError(t, err)
	assert.Equal(t, "route-b", routeID, "the newest generation decides")

	store.failID, _ = RelayJobRowID("textract", "", "j-1", 2)
	_, err = RelayJobStartRoute(ctx, store, "textract", "", "j-1")
	assert.Error(t, err, "a failed read of generation 2 must not fall back to generation 1's route")
}

// seedRelayJobGenerations records generations 1..n of upstream id j-1, every one but the newest
// already charged, each started by routeOf(gen), and returns the newest.
func seedRelayJobGenerations(t *testing.T, store *fakeAccountingStore, n int, routeOf func(gen int) string) *cstables.TableProviderJob {
	t.Helper()
	var job *cstables.TableProviderJob
	for gen := 1; gen <= n; gen++ {
		job = seedRelayJobGeneration(t, store, gen)
		if routeOf != nil {
			snap, err := relay.ParseJobSnapshot(*job.Params)
			require.NoError(t, err)
			snap.RouteID = routeOf(gen)
			params, err := sonic.MarshalString(snap)
			require.NoError(t, err)
			job.Params = &params
		}
		if gen < n {
			job.AccountingStatus = cstables.ProviderJobAccountingStatusAccounted
		}
	}
	return job
}

// An id reused more than 64 times is still authorised by the route that started its newest job, so
// a key granted only an older job's route cannot read a newer job's results.
func TestRelayJobStartRouteReadsTheNewestJobPastSixtyFourGenerations(t *testing.T) {
	store := newFakeAccountingStore()
	seedRelayJobGenerations(t, store, 65, func(gen int) string {
		if gen == 65 {
			return "route-b"
		}
		return "route-a"
	})
	routeID, err := RelayJobStartRoute(context.Background(), store, "textract", "", "j-1")
	require.NoError(t, err)
	assert.Equal(t, "route-b", routeID)
}

// countingJobStore counts row reads, to bound how many a lookup takes.
type countingJobStore struct {
	*fakeAccountingStore
	reads int
}

// GetProviderJob counts the read and answers from the fake store.
func (s *countingJobStore) GetProviderJob(ctx context.Context, jobID string) (*cstables.TableProviderJob, error) {
	s.reads++
	return s.fakeAccountingStore.GetProviderJob(ctx, jobID)
}

// NewestRelayJob finds the newest generation for any count in about 2*log2(n) reads, with no cap.
func TestNewestRelayJobFindsAnyGenerationInLogarithmicReads(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 7, 8, 9, 63, 64, 65, 300} {
		fake := newFakeAccountingStore()
		var want *cstables.TableProviderJob
		if n > 0 {
			want = seedRelayJobGenerations(t, fake, n, nil)
		}
		store := &countingJobStore{fakeAccountingStore: fake}
		gen, job, err := NewestRelayJob(context.Background(), store, "textract", "", "j-1")
		require.NoError(t, err, "n=%d", n)
		assert.Equal(t, n, gen)
		if want == nil {
			assert.Nil(t, job)
		} else {
			require.NotNil(t, job, "n=%d", n)
			assert.Equal(t, want.ID, job.ID)
		}
		assert.LessOrEqual(t, store.reads, 2*bits.Len(uint(n))+1, "n=%d", n)
	}
}

// A caller's status check settles the open job however many times its id was reused before.
func TestRelayStatusCheckSettlesAGenerationPastSixtyFour(t *testing.T) {
	store := newFakeAccountingStore()
	newest := seedRelayJobGenerations(t, store, 70, nil)
	out, err := AccountRelayJob(context.Background(), store, newFakeEndpointLogs(), &fakeEndpointReporter{}, donePoller(1), statusCheck(200, `{"status":"SUCCEEDED","pages":1}`))
	require.NoError(t, err)
	require.NotNil(t, out, "generation 70 is the open job")
	assert.Equal(t, newest.ID, out.JobID)
	assert.Equal(t, cstables.ProviderJobAccountingStatusAccounted, store.jobs[newest.ID].AccountingStatus)
}

// TestEndpointJobSettlementCarriesStartCallEntities: the job row keeps one team and customer, so the
// settlement row reads the start call's full record set from its Relay Logs row.
func TestEndpointJobSettlementCarriesStartCallEntities(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.TeamID = schemas.Ptr("team-1")
	logs := newFakeEndpointLogs()
	logs.rows["req-1"] = &logstore.RelayLog{
		ID: "req-1", TeamID: schemas.Ptr("team-1"), BusinessUnitID: schemas.Ptr("bu-1"),
		TeamIDsParsed:   []string{"team-1", "team-2"},
		EntityIDsParsed: []string{"team:team-1", "team:team-2", "business_unit:bu-1", "region:emea"},
	}
	sweeper := NewRelayJobSweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":1}`}, logs, &fakeEndpointReporter{}, nil, SweeperConfig{ClaimedBy: "node-1"})
	sweeper.SweepOnce(ctx)

	var row *logstore.RelayLog
	for id, r := range logs.rows {
		if id != "req-1" {
			row = r
		}
	}
	require.NotNil(t, row, "the settlement row is written")
	assert.Equal(t, "bu-1", *row.BusinessUnitID)
	assert.Equal(t, []string{"team-1", "team-2"}, row.TeamIDsParsed)
	assert.ElementsMatch(t, []string{"team:team-1", "team:team-2", "business_unit:bu-1", "region:emea"}, row.EntityIDsParsed)
}

// TestEndpointJobSettlementCarriesTheJobsOwnEntities: records the job row stored at create time reach
// the settlement row even when the start call's row is gone.
func TestEndpointJobSettlementCarriesTheJobsOwnEntities(t *testing.T) {
	ctx := context.Background()
	store := newFakeAccountingStore()
	job := seedEndpointJob(t, store)
	job.CreatedAt = time.Now().Add(-2 * relayStartRowWait)
	job.EntityIDs = schemas.Ptr(`["department:sales","region:emea"]`)
	logs := newFakeEndpointLogs()
	sweeper := NewRelayJobSweeper(store, &fakeEndpointPoller{status: 200, body: `{"status":"SUCCEEDED","pages":1}`}, logs, &fakeEndpointReporter{}, nil, SweeperConfig{ClaimedBy: "node-1"})
	sweeper.SweepOnce(ctx)

	row := logs.rows[relayRowID(job)]
	require.NotNil(t, row, "the settlement row is written")
	assert.ElementsMatch(t, []string{"department:sales", "region:emea"}, row.EntityIDsParsed)
}

// TestApplyJobAttributionMergesTheJobsEntities: an aggregate row keeps the records its source row
// carried and gains the ones the job stored, once each.
func TestApplyJobAttributionMergesTheJobsEntities(t *testing.T) {
	entry := &logstore.Log{EntityIDsParsed: []string{"region:emea"}}
	applyJobAttribution(entry, &cstables.TableProviderJob{EntityIDs: schemas.Ptr(`["region:emea","department:sales"]`)})
	assert.Equal(t, []string{"region:emea", "department:sales"}, entry.EntityIDsParsed)
}
