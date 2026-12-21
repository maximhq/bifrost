package configstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupBatchJobTestStore extends the base test store with the batch_jobs table.
func setupBatchJobTestStore(t *testing.T) *RDBConfigStore {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableProviderJob{}), "migrate batch_jobs table")
	return store
}

func seedBatchJob(t *testing.T, store *RDBConfigStore, provider, batchID string) *tables.TableProviderJob {
	t.Helper()
	job := &tables.TableProviderJob{
		ID:               tables.ProviderJobID(tables.ProviderJobKindBatch, provider, batchID),
		Provider:         provider,
		JobID:            batchID,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}
	require.NoError(t, store.UpsertProviderJob(context.Background(), job))
	return job
}

func getBatchJob(t *testing.T, store *RDBConfigStore, id string) *tables.TableProviderJob {
	t.Helper()
	job, err := store.GetProviderJob(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

// ageBatchClaim forces claimed_at back so a stale claim can be exercised without
// sleeping. Note it targets claimed_at, not updated_at: claim staleness is measured
// only on the claim timestamp, precisely so unfenced writers cannot renew it.
func ageBatchClaim(t *testing.T, store *RDBConfigStore, id string, ts time.Time) {
	t.Helper()
	require.NoError(t, store.DB().Model(&tables.TableProviderJob{}).
		Where("id = ?", id).Update("claimed_at", ts).Error)
}

func TestClaimProviderJobRunnerFencesCompletion(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_1")

	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	require.True(t, claimed)

	// A different runner cannot advance or complete the claimed job.
	assert.ErrorIs(t, store.MarkProviderJobAggregateLogWritten(ctx, job.ID, "runner-B"), ErrNotFound)
	assert.ErrorIs(t, store.CompleteProviderJob(ctx, job.ID, "runner-B"), ErrNotFound)

	// The owning runner can.
	require.NoError(t, store.MarkProviderJobAggregateLogWritten(ctx, job.ID, "runner-A"))
	require.NoError(t, store.CompleteProviderJob(ctx, job.ID, "runner-A"))
	assert.Equal(t, tables.ProviderJobAccountingStatusAccounted, getBatchJob(t, store, job.ID).AccountingStatus)
}

func TestClaimProviderJobRejectsFreshProcessingButAllowsStale(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_2")

	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	require.True(t, claimed)

	// A fresh in-flight claim blocks a second claimant.
	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	assert.False(t, claimed)

	// Once the claim goes stale, another runner reclaims it.
	ageBatchClaim(t, store, job.ID, time.Now().UTC().Add(-15*time.Minute))
	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	assert.True(t, claimed)
	owner := getBatchJob(t, store, job.ID).RunnerID
	require.NotNil(t, owner)
	assert.Equal(t, "runner-B", *owner)
}

// A dead runner's job must stay reclaimable. Unfenced writers — the sweeper's poll
// upsert, a user-triggered /results call, and AccountBatchResults' own upsert — must
// not be able to refresh the staleness clock and pin a job to a runner that is gone.
func TestClaimProviderJobStalenessSurvivesUnfencedUpsert(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_stuck")

	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	require.True(t, claimed)

	// runner-A dies mid-settlement; its claim ages out.
	ageBatchClaim(t, store, job.ID, time.Now().UTC().Add(-15*time.Minute))

	// An unfenced upsert touches the row (this is what every sweep does before it
	// tries to claim).
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:             job.ID,
		Provider:       "openai",
		JobID:          "batch_stuck",
		ProviderStatus: string(schemas.BatchStatusCompleted),
	}))

	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	assert.True(t, claimed,
		"a dead runner's job must remain reclaimable after an unfenced upsert; "+
			"otherwise the job is pinned to the dead runner forever")
}

func TestClaimProviderJobRejectsTerminalStates(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_3")

	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, store.CompleteProviderJob(ctx, job.ID, "runner-A"))

	// Accounted is terminal; no runner can reclaim it.
	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Hour), false)
	require.NoError(t, err)
	assert.False(t, claimed)
}

// "unpriceable" records that polling stopped, not that the money is forfeit. A
// caller holding real results answers every reason a job reaches that state, so it
// must be able to reclaim one — while a plain claim still refuses, and "accounted"
// refuses either way.
func TestClaimProviderJobAllowUnpriceableReopensStoppedJobs(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_reclaim")

	_, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	require.NoError(t, store.MarkProviderJobUnpriceable(ctx, job.ID, "runner-A", "max_poll_attempts", nil))

	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	assert.False(t, claimed, "the poll loop must keep leaving unpriceable jobs alone")

	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), true)
	require.NoError(t, err)
	assert.True(t, claimed, "a settlement holding results must be able to re-drive it")

	require.NoError(t, store.CompleteProviderJob(ctx, job.ID, "runner-B"))
	persisted := getBatchJob(t, store, job.ID)
	assert.Equal(t, tables.ProviderJobAccountingStatusAccounted, persisted.AccountingStatus)
	assert.Nil(t, persisted.UnpriceableReason, "settling clears the reason it could not be priced")

	// Accounted stays terminal even for a caller holding results.
	claimed, err = store.ClaimProviderJob(ctx, job.ID, "runner-C", time.Now().UTC().Add(-time.Hour), true)
	require.NoError(t, err)
	assert.False(t, claimed)
}

func TestMarkProviderJobUnpriceableSetsReasonAndReleasesRunner(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_4")
	_, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)

	require.NoError(t, store.MarkProviderJobUnpriceable(ctx, job.ID, "runner-A", "no_usage", nil))

	persisted := getBatchJob(t, store, job.ID)
	assert.Equal(t, tables.ProviderJobAccountingStatusUnpriceable, persisted.AccountingStatus)
	require.NotNil(t, persisted.UnpriceableReason)
	assert.Equal(t, "no_usage", *persisted.UnpriceableReason)
	assert.Nil(t, persisted.RunnerID)
	assert.Nil(t, persisted.LastError, "no error reported should leave last_error nil")
}

func TestFailProviderJobRecordsErrorAndAllowsRetry(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	job := seedBatchJob(t, store, "openai", "batch_5")
	_, err := store.ClaimProviderJob(ctx, job.ID, "runner-A", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)

	require.NoError(t, store.FailProviderJob(ctx, job.ID, "runner-A", errors.New("boom")))
	persisted := getBatchJob(t, store, job.ID)
	require.NotNil(t, persisted.LastError)
	assert.Equal(t, "boom", *persisted.LastError)
	assert.Nil(t, persisted.RunnerID)

	// Error is non-terminal: the job can be reclaimed and retried.
	claimed, err := store.ClaimProviderJob(ctx, job.ID, "runner-B", time.Now().UTC().Add(-time.Minute), false)
	require.NoError(t, err)
	assert.True(t, claimed)
}

func TestUpsertProviderJobNextCheckAtTerminalHandling(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	next := time.Now().UTC().Add(time.Hour).UTC()

	cases := []struct {
		name          string
		batchID       string
		status        schemas.BatchStatus
		expectCleared bool
	}{
		{"completed_preserves", "b_completed", schemas.BatchStatusCompleted, false},
		{"ended_preserves", "b_ended", schemas.BatchStatusEnded, false},
		{"failed_clears", "b_failed", schemas.BatchStatusFailed, true},
		{"expired_clears", "b_expired", schemas.BatchStatusExpired, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
				ID:               tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", tc.batchID),
				Provider:         "openai",
				JobID:            tc.batchID,
				AccountingStatus: tables.ProviderJobAccountingStatusPending,
				NextCheckAt:      &next,
				ProviderStatus:   string(tc.status),
			}))
			persisted := getBatchJob(t, store, tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", tc.batchID))
			if tc.expectCleared {
				assert.Nil(t, persisted.NextCheckAt, "terminal-but-not-completed clears next_check_at")
			} else {
				assert.NotNil(t, persisted.NextCheckAt, "completed/ended preserves next_check_at")
			}
		})
	}
}

// TestUpsertProviderJobKeepsFailedInteractionDue pins that a failed or cancelled interaction stays
// due: unlike a batch, a run that stopped can still owe for the work it did, so the sweeper must
// still settle it if the inline settlement did not.
func TestUpsertProviderJobKeepsFailedInteractionDue(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	next := time.Now().UTC().Add(time.Hour).UTC()
	for _, status := range []string{"failed", "cancelled"} {
		id := tables.ProviderJobID(tables.ProviderJobKindInteraction, "gemini", "int_"+status)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Kind:             tables.ProviderJobKindInteraction,
			Provider:         "gemini",
			JobID:            "int_" + status,
			AccountingStatus: tables.ProviderJobAccountingStatusPending,
			NextCheckAt:      &next,
			ProviderStatus:   status,
		}))
		assert.NotNil(t, getBatchJob(t, store, id).NextCheckAt, "a %s interaction keeps next_check_at", status)
	}
}

// TestUpsertProviderJobLeavesASettledInteractionAlone pins the update itself, not only the logging
// guard in front of it. A read can load an interaction row while it is pending, the run can then be
// settled by another request or the sweeper, and the read's upsert lands last. That upsert must not
// rewrite the settled row's provider status, model or next check.
func TestUpsertProviderJobLeavesASettledInteractionAlone(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	settledAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	for _, status := range []string{tables.ProviderJobAccountingStatusAccounted, tables.ProviderJobAccountingStatusUnpriceable} {
		id := tables.ProviderJobID(tables.ProviderJobKindInteraction, "gemini", "int_race_"+status)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Kind:             tables.ProviderJobKindInteraction,
			Provider:         "gemini",
			JobID:            "int_race_" + status,
			Model:            "deep-research-preview-04-2026",
			ProviderStatus:   "completed",
			AccountingStatus: status,
			NextCheckAt:      &settledAt,
		}))

		later := time.Now().UTC().Add(time.Hour)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:             id,
			Kind:           tables.ProviderJobKindInteraction,
			Provider:       "gemini",
			JobID:          "int_race_" + status,
			Model:          "some-other-model",
			ProviderStatus: "in_progress",
			NextCheckAt:    &later,
		}))

		persisted := getBatchJob(t, store, id)
		assert.Equal(t, "completed", persisted.ProviderStatus, "a stale read must not rewrite a %s run's status", status)
		assert.Equal(t, "deep-research-preview-04-2026", persisted.Model, "a stale read must not rewrite a %s run's model", status)
		require.NotNil(t, persisted.NextCheckAt)
		assert.True(t, persisted.NextCheckAt.Equal(settledAt), "a stale read must not reschedule a %s run: %v", status, persisted.NextCheckAt)
		assert.Equal(t, status, persisted.AccountingStatus)
	}
}

// TestUpsertProviderJobKeepsAFailedBackgroundResponseDue pins that a failed or cancelled background
// response stays due, the same as an interaction: it can still owe for the tokens it used, so the
// sweeper must still settle it if no read did, and a failed settlement must stay retryable.
func TestUpsertProviderJobKeepsAFailedBackgroundResponseDue(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	next := time.Now().UTC().Add(time.Hour).UTC()
	for _, status := range []string{"failed", "cancelled"} {
		id := tables.ProviderJobID(tables.ProviderJobKindResponse, "openai", "resp_"+status)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Kind:             tables.ProviderJobKindResponse,
			Provider:         "openai",
			JobID:            "resp_" + status,
			AccountingStatus: tables.ProviderJobAccountingStatusPending,
			NextCheckAt:      &next,
			ProviderStatus:   status,
		}))
		assert.NotNil(t, getBatchJob(t, store, id).NextCheckAt, "a %s background response keeps next_check_at", status)
	}
}

// TestUpsertProviderJobLeavesASettledBackgroundResponseAlone pins that a poll which read a response
// while it was running, and lands its upsert after another read settled it, rewrites nothing.
func TestUpsertProviderJobLeavesASettledBackgroundResponseAlone(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	for _, status := range []string{tables.ProviderJobAccountingStatusAccounted, tables.ProviderJobAccountingStatusUnpriceable} {
		id := tables.ProviderJobID(tables.ProviderJobKindResponse, "openai", "resp_race_"+status)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Kind:             tables.ProviderJobKindResponse,
			Provider:         "openai",
			JobID:            "resp_race_" + status,
			Model:            "gpt-4o",
			ProviderStatus:   "completed",
			AccountingStatus: status,
		}))

		later := time.Now().UTC().Add(time.Hour)
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:             id,
			Kind:           tables.ProviderJobKindResponse,
			Provider:       "openai",
			JobID:          "resp_race_" + status,
			ProviderStatus: "in_progress",
			PollAttempts:   3,
			NextCheckAt:    &later,
		}))

		persisted := getBatchJob(t, store, id)
		assert.Equal(t, "completed", persisted.ProviderStatus, "a stale poll must not rewrite a %s response's status", status)
		assert.Nil(t, persisted.NextCheckAt, "a stale poll must not make a %s response due again", status)
		assert.Zero(t, persisted.PollAttempts)
		assert.Equal(t, status, persisted.AccountingStatus)
	}
}

func TestListDueProviderJobsFiltersByDueAndStatus(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	mkJob := func(batchID string, status string, next *time.Time) {
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", batchID),
			Provider:         "openai",
			JobID:            batchID,
			AccountingStatus: status,
			NextCheckAt:      next,
		}))
	}
	mkJob("due", tables.ProviderJobAccountingStatusPending, &past)
	mkJob("not_due", tables.ProviderJobAccountingStatusPending, &future)
	mkJob("accounted", tables.ProviderJobAccountingStatusAccounted, &past)
	mkJob("no_next", tables.ProviderJobAccountingStatusPending, nil)

	due, err := store.ListDueProviderJobs(ctx, tables.ProviderJobKindBatch, "openai", now, 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	assert.Equal(t, "due", due[0].JobID)
}

// Attribution is create-time state. A later upsert — the /results path builds a job
// from the fetching request's own log entry — must not be able to move the bill onto
// whoever happened to settle the batch.
func TestUpsertProviderJobDoesNotOverwriteAttribution(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()

	creatorVK := "vk-creator"
	creatorUser := "user-alice"
	creatorBudgets := `["budget-creator"]`
	sourceLog := "req-create"
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-attr")

	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "openai",
		JobID:            "batch-attr",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
		SelectedKeyID:    "key-creator",
		VirtualKeyID:     &creatorVK,
		UserID:           &creatorUser,
		BudgetIDs:        &creatorBudgets,
		SourceLogID:      &sourceLog,
	}))

	fetcherVK := "vk-fetcher"
	fetcherUser := "user-bob"
	fetcherBudgets := `["budget-fetcher"]`
	fetcherLog := "req-results"
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "openai",
		JobID:            "batch-attr",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
		ProviderStatus:   string(schemas.BatchStatusCompleted),
		SelectedKeyID:    "key-fetcher",
		VirtualKeyID:     &fetcherVK,
		UserID:           &fetcherUser,
		BudgetIDs:        &fetcherBudgets,
		SourceLogID:      &fetcherLog,
	}))

	job := getBatchJob(t, store, id)
	assert.Equal(t, "key-creator", job.SelectedKeyID)
	require.NotNil(t, job.VirtualKeyID)
	assert.Equal(t, creatorVK, *job.VirtualKeyID)
	require.NotNil(t, job.UserID)
	assert.Equal(t, creatorUser, *job.UserID)
	require.NotNil(t, job.BudgetIDs)
	assert.Equal(t, creatorBudgets, *job.BudgetIDs)
	require.NotNil(t, job.SourceLogID)
	assert.Equal(t, sourceLog, *job.SourceLogID)
	// Lifecycle state, unlike identity, is expected to advance.
	assert.Equal(t, string(schemas.BatchStatusCompleted), job.ProviderStatus)
}

// The target a key alias resolved to is what the provider ran, so it is fixed
// when the job is created: a later write made after the alias was repointed, or
// one that names no alias at all, must not change it.
func TestUpsertProviderJobKeepsTargetModel(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-alias")

	original := "gemini-2.5-flash"
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-alias",
		Model:            "fast",
		TargetModel:      &original,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	repointed := "gemini-2.5-pro"
	for _, target := range []*string{&repointed, nil} {
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Provider:         "gemini",
			JobID:            "batch-alias",
			Model:            "fast",
			TargetModel:      target,
			AccountingStatus: tables.ProviderJobAccountingStatusPending,
		}))
		job := getBatchJob(t, store, id)
		require.NotNil(t, job.TargetModel)
		assert.Equal(t, original, *job.TargetModel)
	}

	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-alias",
		Model:            "quick",
		TargetModel:      &repointed,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))
	job := getBatchJob(t, store, id)
	assert.Equal(t, "fast", job.Model)
	require.NotNil(t, job.TargetModel)
	assert.Equal(t, original, *job.TargetModel)
}

// A job created without an alias under a name that is an alias on another key keeps no target when
// it is retrieved through that alias: the provider ran it under its own model.
func TestUpsertProviderJobLeavesTargetOfJobCreatedUnderAliasName(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-alias-name")
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-alias-name",
		Model:            "fast",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	target := "gemini-2.5-flash"
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-alias-name",
		Model:            "fast",
		TargetModel:      &target,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))
	job := getBatchJob(t, store, id)
	assert.Equal(t, "fast", job.Model)
	assert.Nil(t, job.TargetModel)
}

// A job created directly under the model an alias points at keeps that model when it is retrieved
// through the alias: its creating key lists the model, not the alias, and the sweeper retrieves with
// the stored model pinned to that key.
func TestUpsertProviderJobKeepsModelOfJobCreatedUnderAliasTarget(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-target")
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-target",
		Model:            "gemini-2.5-flash",
		SelectedKeyID:    "key-lists-model",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	target := "gemini-2.5-flash"
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-target",
		Model:            "fast",
		TargetModel:      &target,
		SelectedKeyID:    "key-lists-alias",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))
	job := getBatchJob(t, store, id)
	assert.Equal(t, "gemini-2.5-flash", job.Model)
	assert.Nil(t, job.TargetModel)
	assert.Equal(t, "key-lists-model", job.SelectedKeyID)
}

func TestUpsertProviderJobFillsTargetOfJobCreatedWithoutModel(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-no-model")
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-no-model",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	target := "gemini-2.5-flash"
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-no-model",
		Model:            "fast",
		TargetModel:      &target,
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))
	job := getBatchJob(t, store, id)
	assert.Equal(t, "fast", job.Model)
	require.NotNil(t, job.TargetModel)
	assert.Equal(t, target, *job.TargetModel)
}

// TestUpsertProviderJobStoresInjectionPayloadsLiterally checks that a model name and an alias
// target reach the model and target_model columns as bound values: each payload is stored byte
// for byte, and neither another column of the row nor another row of the table changes.
func TestUpsertProviderJobStoresInjectionPayloadsLiterally(t *testing.T) {
	payloads := []struct {
		name  string
		value string
	}{
		{name: "quoted tautology", value: "x' OR '1'='1"},
		{name: "stacked drop table", value: "x'; DROP TABLE batch_jobs;--"},
		{name: "backslash escaped quote", value: `x\' OR 1=1 --`},
		{name: "percent wildcard", value: "%"},
		{name: "underscore wildcard", value: "_"},
		{name: "nul byte", value: "a\x00b"},
		{name: "unicode quotes", value: "\u2019 OR \u20191\u2019=\u20191"},
		{name: "long value", value: strings.Repeat("a", 255)},
		{name: "case breakout", value: "fast') ELSE model END, provider = ('pwned"},
	}
	for _, payload := range payloads {
		t.Run(payload.name, func(t *testing.T) {
			store := setupBatchJobTestStore(t)
			ctx := context.Background()
			p := payload.value

			neighbourID := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "other")
			require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
				ID:               neighbourID,
				Provider:         "gemini",
				JobID:            "other",
				Model:            "keep",
				AccountingStatus: tables.ProviderJobAccountingStatusPending,
			}))
			// A row created without a model takes both its model and its target from the next write.
			id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "probe")
			require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
				ID:               id,
				Provider:         "gemini",
				JobID:            "probe",
				AccountingStatus: tables.ProviderJobAccountingStatusPending,
			}))

			require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
				ID:               id,
				Provider:         "gemini",
				JobID:            "probe",
				Model:            p,
				TargetModel:      &p,
				AccountingStatus: tables.ProviderJobAccountingStatusPending,
			}))

			job := getBatchJob(t, store, id)
			assert.Equal(t, p, job.Model)
			require.NotNil(t, job.TargetModel)
			assert.Equal(t, p, *job.TargetModel)
			assert.Equal(t, "gemini", job.Provider)
			assert.Equal(t, "keep", getBatchJob(t, store, neighbourID).Model)

			var rows int64
			require.NoError(t, store.DB().Model(&tables.TableProviderJob{}).Count(&rows).Error)
			assert.Equal(t, int64(2), rows)
		})
	}
}

func TestUpsertProviderJobLeavesTargetOfJobCreatedWithoutAlias(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-direct")
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               id,
		Provider:         "gemini",
		JobID:            "batch-direct",
		Model:            "gemini-2.0-flash",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	target := "gemini-2.5-flash"
	for range 2 {
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               id,
			Provider:         "gemini",
			JobID:            "batch-direct",
			Model:            "fast",
			TargetModel:      &target,
			AccountingStatus: tables.ProviderJobAccountingStatusPending,
		}))
		job := getBatchJob(t, store, id)
		assert.Equal(t, "gemini-2.0-flash", job.Model)
		assert.Nil(t, job.TargetModel)
	}
}

// TestListDueProviderJobsFiltersByKind is the guard on the whole point of the kind
// column: each kind has its own settler and its own provider client, so a sweeper
// handed another kind's rows would poll them with the wrong one and burn their
// attempt budget against a provider that has never heard of them.
func TestListDueProviderJobsFiltersByKind(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Minute)

	mkJob := func(kind, jobID string) {
		require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
			ID:               tables.ProviderJobID(kind, "openai", jobID),
			Kind:             kind,
			Provider:         "openai",
			JobID:            jobID,
			AccountingStatus: tables.ProviderJobAccountingStatusPending,
			NextCheckAt:      &past,
		}))
	}
	mkJob(tables.ProviderJobKindBatch, "batch-due")
	mkJob(tables.ProviderJobKindVideo, "video-due")

	batches, err := store.ListDueProviderJobs(ctx, tables.ProviderJobKindBatch, "", now, 10)
	require.NoError(t, err)
	require.Len(t, batches, 1)
	assert.Equal(t, "batch-due", batches[0].JobID)

	videos, err := store.ListDueProviderJobs(ctx, tables.ProviderJobKindVideo, "", now, 10)
	require.NoError(t, err)
	require.Len(t, videos, 1)
	assert.Equal(t, "video-due", videos[0].JobID)

	// An empty kind means batch, so a caller that predates the column keeps seeing
	// exactly the rows it always saw.
	legacy, err := store.ListDueProviderJobs(ctx, "", "", now, 10)
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	assert.Equal(t, "batch-due", legacy[0].JobID)
}

// TestUpsertProviderJobDefaultsKindToBatch pins the NOT NULL column's default on
// the write path: a caller written before kinds existed still produces a valid row.
func TestUpsertProviderJobDefaultsKindToBatch(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{
		ID:               tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-nokind"),
		Provider:         "openai",
		JobID:            "batch-nokind",
		AccountingStatus: tables.ProviderJobAccountingStatusPending,
	}))

	job, err := store.GetProviderJob(ctx, tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-nokind"))
	require.NoError(t, err)
	assert.Equal(t, tables.ProviderJobKindBatch, job.Kind)
}

// A full Vertex resource name is also addressed by its last segment. The suffix lookup finds the
// job by that segment alone, whole and at a path boundary, with LIKE metacharacters taken
// literally, among the named kind and provider only.
func TestGetProviderJobsByJobIDSuffixesMatchTheLastSegmentWhole(t *testing.T) {
	store := setupBatchJobTestStore(t)
	ctx := context.Background()
	const full = "projects/p/locations/l/batchPredictionJobs/123"
	seedBatchJob(t, store, "vertex", full)
	seedBatchJob(t, store, "vertex", "projects/p/locations/l/batchPredictionJobs/9123")
	seedBatchJob(t, store, "vertex", "projects/p/locations/l/batchPredictionJobs/1_3")
	seedBatchJob(t, store, "vertex", "123")
	seedBatchJob(t, store, "gemini", "batches/123")

	jobs, err := store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindBatch, "vertex", []string{"123"})
	require.NoError(t, err)
	require.Len(t, jobs, 1, "9123 is not 123, a bare 123 is not a resource name, and a gemini row is not vertex's")
	assert.Equal(t, full, jobs[0].JobID)

	jobs, err = store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindBatch, "vertex", []string{"1_3"})
	require.NoError(t, err)
	require.Len(t, jobs, 1, "an underscore in the suffix is a literal, not a wildcard")
	assert.Equal(t, "projects/p/locations/l/batchPredictionJobs/1_3", jobs[0].JobID)

	jobs, err = store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindBatch, "gemini", []string{"123"})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "batches/123", jobs[0].JobID)

	jobs, err = store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindVideo, "vertex", []string{"123"})
	require.NoError(t, err)
	assert.Empty(t, jobs, "another kind's rows are not consulted")

	jobs, err = store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindBatch, "vertex", []string{""})
	require.NoError(t, err)
	assert.Nil(t, jobs)

	jobs, err = store.GetProviderJobsByJobIDSuffixes(ctx, tables.ProviderJobKindBatch, "vertex", []string{"123", "1_3", "123", ""})
	require.NoError(t, err)
	require.Len(t, jobs, 2, "several suffixes are matched in one query, duplicates and empties ignored")
}

// Relay polls hold no claim, so a late upsert must not put a settled job back on the schedule.
func TestUpsertProviderJobLeavesSettledRelayJobsAlone(t *testing.T) {
	ctx := context.Background()
	for _, finish := range []string{tables.ProviderJobAccountingStatusAccounted, tables.ProviderJobAccountingStatusUnpriceable} {
		t.Run(finish, func(t *testing.T) {
			store := setupBatchJobTestStore(t)
			id := tables.ProviderJobID(tables.ProviderJobKindRelay, "textract", "j-1")
			job := &tables.TableProviderJob{ID: id, Kind: tables.ProviderJobKindRelay, Provider: "textract", JobID: "j-1", ProviderStatus: "SUCCEEDED"}
			require.NoError(t, store.UpsertProviderJob(ctx, job))
			require.NoError(t, store.DB().Model(&tables.TableProviderJob{}).Where("id = ?", id).Update("accounting_status", finish).Error)

			next := time.Now().UTC().Add(time.Hour)
			require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{ID: id, Kind: tables.ProviderJobKindRelay, Provider: "textract", JobID: "j-1", ProviderStatus: "IN_PROGRESS", NextCheckAt: &next, PollAttempts: 9}))

			persisted := getBatchJob(t, store, id)
			assert.Nil(t, persisted.NextCheckAt)
			assert.Equal(t, "SUCCEEDED", persisted.ProviderStatus)
			assert.Zero(t, persisted.PollAttempts)
		})
	}
}

// A poll sent outside the sweeper is counted on the row alone: its schedule and status are untouched.
func TestIncrementProviderJobPollAttempts(t *testing.T) {
	ctx := context.Background()
	store := setupBatchJobTestStore(t)
	id := tables.ProviderJobID(tables.ProviderJobKindRelay, "textract", "j-1")
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{ID: id, Kind: tables.ProviderJobKindRelay, Provider: "textract", JobID: "j-1", ProviderStatus: "IN_PROGRESS", NextCheckAt: &next, PollAttempts: 2}))
	require.NoError(t, store.IncrementProviderJobPollAttempts(ctx, id))
	job, err := store.GetProviderJob(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, job.PollAttempts)
	assert.Equal(t, "IN_PROGRESS", job.ProviderStatus)
	require.NotNil(t, job.NextCheckAt)
	assert.True(t, job.NextCheckAt.Equal(next), "the schedule is untouched")
}

// Every poll is counted on the row as it is sent, so a settlement write carrying a count read
// earlier never drops a poll counted since: two polls elsewhere plus this node's own make 7.
func TestUpsertProviderJobKeepsEveryRelayPoll(t *testing.T) {
	ctx := context.Background()
	store := setupBatchJobTestStore(t)
	id := tables.ProviderJobID(tables.ProviderJobKindRelay, "textract", "j-1")
	require.NoError(t, store.UpsertProviderJob(ctx, &tables.TableProviderJob{ID: id, Kind: tables.ProviderJobKindRelay, Provider: "textract", JobID: "j-1", PollAttempts: 4}))
	read, err := store.GetProviderJob(ctx, id)
	require.NoError(t, err)
	require.NoError(t, store.IncrementProviderJobPollAttempts(ctx, id)) // another node's poll
	require.NoError(t, store.IncrementProviderJobPollAttempts(ctx, id)) // and another
	require.NoError(t, store.IncrementProviderJobPollAttempts(ctx, id)) // this node's own poll
	read.PollAttempts++                                                 // its stale copy now says 5
	require.NoError(t, store.UpsertProviderJob(ctx, read))
	job, err := store.GetProviderJob(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 7, job.PollAttempts)
}
