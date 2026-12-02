package configstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
)

// UpsertProviderJob inserts a new provider job or merges non-zero fields into an
// existing one. The identity row (id) is never overwritten; only the mutable
// lifecycle/hint columns are advanced. Terminal-but-not-completed provider states
// clear next_check_at so the sweeper stops polling.
func (s *RDBConfigStore) UpsertProviderJob(ctx context.Context, job *tables.TableProviderJob) error {
	if job == nil || job.ID == "" {
		return fmt.Errorf("provider job and id are required")
	}
	now := time.Now().UTC()
	if job.Kind == "" {
		job.Kind = tables.ProviderJobKindBatch
	}
	if job.AccountingStatus == "" {
		job.AccountingStatus = tables.ProviderJobAccountingStatusPending
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	job.UpdatedAt = now

	db := s.DB().WithContext(ctx)
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).Create(job).Error; err != nil {
		return err
	}

	updates := map[string]any{"updated_at": now}
	switch {
	case job.TargetModel != nil:
		// A write through a key alias never replaces a stored target, and fills a missing one only on
		// a row recorded under that alias, its target or no model. Any other row keeps its model and
		// missing target, and settles under its own model.
		recordedUnderAlias := "COALESCE(model, '') IN ('', ?, ?)"
		updates["model"] = gorm.Expr("CASE WHEN target_model IS NOT NULL OR "+recordedUnderAlias+" THEN ? ELSE model END", job.Model, *job.TargetModel, job.Model)
		updates["target_model"] = gorm.Expr("CASE WHEN target_model IS NULL AND "+recordedUnderAlias+" THEN ? ELSE target_model END", job.Model, *job.TargetModel, *job.TargetModel)
	case job.Model != "":
		updates["model"] = job.Model
	}
	if job.Endpoint != "" {
		updates["endpoint"] = job.Endpoint
	}
	if job.ProviderStatus != "" {
		updates["provider_status"] = job.ProviderStatus
	}
	if job.InputFileID != "" {
		updates["input_file_id"] = job.InputFileID
	}
	if job.OutputFileID != nil {
		updates["output_file_id"] = job.OutputFileID
	}
	if job.ErrorFileID != nil {
		updates["error_file_id"] = job.ErrorFileID
	}
	if job.ResultsURL != nil {
		updates["results_url"] = job.ResultsURL
	}
	if job.NextCheckAt != nil {
		updates["next_check_at"] = job.NextCheckAt
	}
	// A relay job's polls are counted as they are sent (IncrementProviderJobPollAttempts), so a
	// write never sets the column: a count read before another node's poll would overwrite it.
	if job.PollAttempts > 0 && job.Kind != tables.ProviderJobKindRelay {
		updates["poll_attempts"] = job.PollAttempts
	}
	// Relay, interaction and background response statuses are the upstream's own word, so
	// "failed" or "cancelled" there is no batch state: a failed run can still owe for the work
	// it did, so the sweeper settles it and retries a failed settlement at next_check_at.
	if job.Kind != tables.ProviderJobKindRelay &&
		job.Kind != tables.ProviderJobKindInteraction &&
		job.Kind != tables.ProviderJobKindResponse &&
		tables.IsTerminalBatchProviderStatus(job.ProviderStatus) &&
		job.ProviderStatus != string(schemas.BatchStatusCompleted) &&
		job.ProviderStatus != string(schemas.BatchStatusEnded) {
		updates["next_check_at"] = nil
	}

	update := db.Model(&tables.TableProviderJob{}).Where("id = ?", job.ID)
	if job.Kind == tables.ProviderJobKindInteraction || job.Kind == tables.ProviderJobKindRelay || job.Kind == tables.ProviderJobKindResponse {
		// A read, an unclaimed poll, or a read of a pending interaction or background response can land
		// its upsert after the job was settled; the condition sits in the UPDATE so no interleaving
		// rewrites a settled row.
		update = update.Where("accounting_status NOT IN ?", []string{
			tables.ProviderJobAccountingStatusAccounted,
			tables.ProviderJobAccountingStatusUnpriceable,
		})
	}
	return update.Updates(updates).Error
}

// GetProviderJobsByIDs returns the provider jobs among jobIDs that exist, in no
// particular order. Rows no id matches are left out rather than reported. A list
// longer than providerIDListInlineMax travels as one parameter (queryscope.InStrings).
func (s *RDBConfigStore) GetProviderJobsByIDs(ctx context.Context, jobIDs []string) ([]*tables.TableProviderJob, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	db := s.DB().WithContext(ctx)
	if len(jobIDs) <= providerIDListInlineMax {
		db = db.Where("id IN ?", jobIDs)
	} else {
		db = db.Where(queryscope.InStrings(db, "id", jobIDs))
	}
	var jobs []*tables.TableProviderJob
	if err := db.Find(&jobs).Error; err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetProviderJobsByFileIDs returns the provider jobs on provider that name one of
// fileIDs as their input, output or error file, in no particular order. A list longer
// than providerIDListInlineMax binds once per column (queryscope.InStrings).
func (s *RDBConfigStore) GetProviderJobsByFileIDs(ctx context.Context, provider string, fileIDs []string) ([]*tables.TableProviderJob, error) {
	if provider == "" || len(fileIDs) == 0 {
		return nil, nil
	}
	db := s.DB().WithContext(ctx)
	if len(fileIDs) <= providerIDListInlineMax {
		db = db.Where("provider = ? AND (input_file_id IN ? OR output_file_id IN ? OR error_file_id IN ?)", provider, fileIDs, fileIDs, fileIDs)
	} else {
		inputClause, inputArg := queryscope.InStrings(db, "input_file_id", fileIDs)
		outputClause, outputArg := queryscope.InStrings(db, "output_file_id", fileIDs)
		errorClause, errorArg := queryscope.InStrings(db, "error_file_id", fileIDs)
		db = db.Where("provider = ? AND ("+inputClause+" OR "+outputClause+" OR "+errorClause+")", provider, inputArg, outputArg, errorArg)
	}
	var jobs []*tables.TableProviderJob
	if err := db.
		Find(&jobs).Error; err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetProviderJobsByJobIDSuffixes returns the provider jobs of kind on provider whose
// provider-side id ends in "/"+one of suffixes, in no particular order: the jobs full
// resource names such as "projects/<p>/locations/<l>/batchPredictionJobs/<n>" name
// by their last segment alone. Each suffix matches whole, at a path boundary, with
// LIKE metacharacters taken literally; empty suffixes are ignored. The suffixes are read
// suffixPatternChunkSize at a time.
func (s *RDBConfigStore) GetProviderJobsByJobIDSuffixes(ctx context.Context, kind, provider string, suffixes []string) ([]*tables.TableProviderJob, error) {
	patterns := suffixLikePatterns(suffixes)
	if kind == "" || provider == "" || len(patterns) == 0 {
		return nil, nil
	}
	var jobs []*tables.TableProviderJob
	seen := make(map[string]struct{})
	for start := 0; start < len(patterns); start += suffixPatternChunkSize {
		chunk := patterns[start:min(start+suffixPatternChunkSize, len(patterns))]
		suffixWhere := s.DB()
		for _, pattern := range chunk {
			suffixWhere = suffixWhere.Or(`batch_id LIKE ? ESCAPE '\'`, pattern)
		}
		var page []*tables.TableProviderJob
		if err := s.DB().WithContext(ctx).Where("kind = ? AND provider = ?", kind, provider).Where(suffixWhere).Find(&page).Error; err != nil {
			return nil, err
		}
		for _, job := range page {
			if _, dup := seen[job.ID]; dup {
				continue
			}
			seen[job.ID] = struct{}{}
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

// suffixPatternChunkSize bounds the LIKE terms one suffix lookup ORs together. SQLite caps
// an expression tree at depth 1000 and every term deepens the OR chain by one, so a list
// page of short ids is read in chunks well under that.
const suffixPatternChunkSize = 500

// suffixLikePatterns turns id suffixes into the LIKE patterns that match a full resource name
// ending in "/"+suffix, with LIKE metacharacters in the suffix taken literally. Empty suffixes are
// dropped and duplicates collapsed.
func suffixLikePatterns(suffixes []string) []string {
	escaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	patterns := make([]string, 0, len(suffixes))
	seen := make(map[string]struct{}, len(suffixes))
	for _, suffix := range suffixes {
		if suffix == "" {
			continue
		}
		if _, dup := seen[suffix]; dup {
			continue
		}
		seen[suffix] = struct{}{}
		patterns = append(patterns, "%/"+escaper.Replace(suffix))
	}
	return patterns
}

// GetProviderJob returns a provider job by its stable id, or ErrNotFound.
func (s *RDBConfigStore) GetProviderJob(ctx context.Context, jobID string) (*tables.TableProviderJob, error) {
	if jobID == "" {
		return nil, fmt.Errorf("provider job id is required")
	}
	var job tables.TableProviderJob
	if err := s.DB().WithContext(ctx).Where("id = ?", jobID).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &job, nil
}

// IncrementProviderJobPollAttempts counts one more poll on a provider job and touches nothing else,
// so a poll sent outside the sweeper (a relay job's confirming poll) is counted without racing a claim.
func (s *RDBConfigStore) IncrementProviderJobPollAttempts(ctx context.Context, jobID string) error {
	if jobID == "" {
		return fmt.Errorf("provider job id is required")
	}
	return s.DB().WithContext(ctx).Model(&tables.TableProviderJob{}).Where("id = ?", jobID).
		UpdateColumn("poll_attempts", gorm.Expr("poll_attempts + 1")).Error
}

// ListDueProviderJobs returns non-terminal jobs of one kind whose next poll is due
// at or before now, oldest-due first. An empty provider matches every provider.
//
// The kind filter is mandatory, not a convenience: each kind has its own settler
// and its own way of talking to the provider, so a sweeper handed another kind's
// rows would poll them with the wrong client and burn their attempt budget. An
// empty kind means batch, matching rows written before the column existed.
func (s *RDBConfigStore) ListDueProviderJobs(ctx context.Context, kind, provider string, now time.Time, limit int) ([]*tables.TableProviderJob, error) {
	if limit <= 0 {
		limit = 100
	}
	if kind == "" {
		kind = tables.ProviderJobKindBatch
	}
	query := s.DB().WithContext(ctx).
		Where("kind = ?", kind).
		Where("accounting_status NOT IN ?", []string{tables.ProviderJobAccountingStatusAccounted, tables.ProviderJobAccountingStatusUnpriceable}).
		Where("next_check_at IS NOT NULL AND next_check_at <= ?", now).
		Order("next_check_at ASC").
		Limit(limit)
	if provider != "" {
		query = query.Where("provider = ?", provider)
	}

	var jobs []*tables.TableProviderJob
	if err := query.Find(&jobs).Error; err != nil {
		return nil, err
	}
	return jobs, nil
}

// ClaimProviderJob transitions a claimable provider job to "processing" under runnerID
// and returns true on success. A job is claimable when it is not already in a
// terminal accounting state and is either not currently processing or its claim
// has gone stale (claimed_at older than staleBefore).
//
// allowUnpriceable narrows "terminal" to just "accounted". "unpriceable" means the
// job stopped being polled — max attempts, a terminal provider status with nothing
// to fetch, usage with no rate — and every one of those reasons is answered by a
// caller that turns up holding the actual results. Refusing such a caller made the
// state a one-way door that permanently dropped the batch's money, so settlement
// paths with results in hand pass true. The sweeper's poll loop still skips these
// jobs (ListDueProviderJobs excludes them); "accounted" is terminal forever.
//
// Staleness is measured on claimed_at rather than updated_at because updated_at is
// refreshed by UpsertProviderJob, which is unfenced and runs on every sweep — using it
// would mean routine polling perpetually renews a dead runner's claim and the job
// could never be reclaimed. claimed_at is written only here.
func (s *RDBConfigStore) ClaimProviderJob(ctx context.Context, jobID, runnerID string, staleBefore time.Time, allowUnpriceable bool) (bool, error) {
	if jobID == "" {
		return false, fmt.Errorf("provider job id is required")
	}
	if runnerID == "" {
		return false, fmt.Errorf("runner id is required")
	}
	blocked := []string{tables.ProviderJobAccountingStatusAccounted, tables.ProviderJobAccountingStatusUnpriceable}
	if allowUnpriceable {
		blocked = []string{tables.ProviderJobAccountingStatusAccounted}
	}
	now := time.Now().UTC()
	updates := map[string]any{
		"accounting_status": tables.ProviderJobAccountingStatusProcessing,
		"runner_id":         runnerID,
		"claimed_at":        now,
		"last_error":        nil,
		"updated_at":        now,
	}
	if allowUnpriceable {
		// Reaching "unpriceable" cleared next_check_at (finishProviderJob). Re-opening
		// such a job makes it due again, so that if this attempt ends in
		// FailProviderJob the sweeper still retries it, as it did when terminal jobs
		// kept their last next_check_at. CASE reads the pre-update row.
		updates["next_check_at"] = gorm.Expr("CASE WHEN accounting_status = ? AND next_check_at IS NULL THEN ? ELSE next_check_at END",
			tables.ProviderJobAccountingStatusUnpriceable, now)
	}
	res := s.DB().WithContext(ctx).Model(&tables.TableProviderJob{}).
		Where("id = ?", jobID).
		Where("accounting_status NOT IN ?", blocked).
		Where("(accounting_status <> ? OR claimed_at IS NULL OR claimed_at < ?)", tables.ProviderJobAccountingStatusProcessing, staleBefore).
		Updates(updates)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// markProviderJobTimestamp sets a single lifecycle timestamp column on a job this
// runner still owns and is still processing, clearing any prior error. Fenced on
// runner_id so a former owner cannot advance a re-claimed job.
func (s *RDBConfigStore) markProviderJobTimestamp(ctx context.Context, jobID, runnerID, column string) error {
	if jobID == "" {
		return fmt.Errorf("provider job id is required")
	}
	now := time.Now().UTC()
	res := s.DB().WithContext(ctx).Model(&tables.TableProviderJob{}).
		Where("id = ? AND runner_id = ? AND accounting_status = ?", jobID, runnerID, tables.ProviderJobAccountingStatusProcessing).
		Updates(map[string]any{
			column:       now,
			"last_error": nil,
			"updated_at": now,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkProviderJobAggregateLogWritten records that the durable aggregate cost log row
// has been created for this job (settlement idempotency marker).
func (s *RDBConfigStore) MarkProviderJobAggregateLogWritten(ctx context.Context, jobID, runnerID string) error {
	return s.markProviderJobTimestamp(ctx, jobID, runnerID, "aggregate_log_written_at")
}

// MarkProviderJobGovernanceReported records that usage has been reported to
// governance for this job (settlement idempotency marker).
func (s *RDBConfigStore) MarkProviderJobGovernanceReported(ctx context.Context, jobID, runnerID string) error {
	return s.markProviderJobTimestamp(ctx, jobID, runnerID, "governance_reported_at")
}

// CompleteProviderJob marks a claimed job accounted and releases the runner fence.
func (s *RDBConfigStore) CompleteProviderJob(ctx context.Context, jobID, runnerID string) error {
	return s.finishProviderJob(ctx, jobID, runnerID, tables.ProviderJobAccountingStatusAccounted, "", nil)
}

// MarkProviderJobUnpriceable marks a claimed job terminal-unpriceable with a reason.
func (s *RDBConfigStore) MarkProviderJobUnpriceable(ctx context.Context, jobID, runnerID, reason string, err error) error {
	return s.finishProviderJob(ctx, jobID, runnerID, tables.ProviderJobAccountingStatusUnpriceable, reason, err)
}

// FailProviderJob releases the runner fence after an accounting failure so a later
// /results call or reconciler pass can retry the job.
func (s *RDBConfigStore) FailProviderJob(ctx context.Context, jobID, runnerID string, err error) error {
	return s.finishProviderJob(ctx, jobID, runnerID, tables.ProviderJobAccountingStatusError, "", err)
}

// isTerminalAccountingStatus reports whether status is one the sweeper never
// polls again: the set ListDueProviderJobs excludes.
func isTerminalAccountingStatus(status string) bool {
	return status == tables.ProviderJobAccountingStatusAccounted || status == tables.ProviderJobAccountingStatusUnpriceable
}

// finishProviderJob moves a job this runner holds in "processing" to status,
// releasing the runner fence and recording reason and err. Terminal statuses
// also clear next_check_at. Fenced on runner_id and processing, so ErrNotFound
// means the claim was lost.
func (s *RDBConfigStore) finishProviderJob(ctx context.Context, jobID, runnerID, status, reason string, err error) error {
	if jobID == "" {
		return fmt.Errorf("provider job id is required")
	}
	var lastError any
	if err != nil {
		lastError = err.Error()
	}
	now := time.Now().UTC()
	updates := map[string]any{
		"accounting_status": status,
		"runner_id":         nil,
		"claimed_at":        nil,
		"last_error":        lastError,
		"updated_at":        now,
	}
	if status == tables.ProviderJobAccountingStatusAccounted {
		updates["unpriceable_reason"] = nil
	}
	// Accounted and unpriceable are the states ListDueProviderJobs never returns.
	// Clearing next_check_at drops the row out of the partial idx_batch_jobs_due
	// index, so the due scan stops re-reading every job that ever finished.
	if isTerminalAccountingStatus(status) {
		updates["next_check_at"] = nil
	}
	if reason != "" {
		updates["unpriceable_reason"] = reason
	}
	res := s.DB().WithContext(ctx).Model(&tables.TableProviderJob{}).
		Where("id = ? AND runner_id = ? AND accounting_status = ?", jobID, runnerID, tables.ProviderJobAccountingStatusProcessing).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
