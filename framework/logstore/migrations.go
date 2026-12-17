package logstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"gorm.io/gorm"
)

// isValidJSON checks if a string is valid JSON.
func isValidJSON(s string) bool {
	var js json.RawMessage
	return json.Unmarshal([]byte(s), &js) == nil
}

// addColumnIfNotExists is a package-local alias for migrator.AddColumnIfNotExists,
// the idempotent column-add helper shared with configstore. Declared at package
// scope (where `migrator` resolves to the package, not the `migrator :=
// tx.Migrator()` locals inside migration closures) so every call site can keep
// calling addColumnIfNotExists(tx, ...) directly.
var addColumnIfNotExists = migrator.AddColumnIfNotExists

// dropColumnIfExists is the drop counterpart to addColumnIfNotExists: a
// package-local alias for migrator.DropColumnIfExists, the idempotent
// column-drop helper shared with configstore. Declared at package scope for the
// same reason as above so call sites can use dropColumnIfExists(tx, ...).
var dropColumnIfExists = migrator.DropColumnIfExists

// boundDDLLockWait caps how long the DDL that follows waits for its table lock,
// on PostgreSQL only.
//
// ADD COLUMN and DROP COLUMN both take ACCESS EXCLUSIVE on logs. The change
// itself is metadata-only, but waiting for the lock parks the statement at the
// head of the lock queue, where every query arriving behind a long-running read
// waits on it too - a cluster-wide stall on the highest-volume table. Bounding
// the wait fails this boot's migration instead, and the next boot retries it.
//
// SET LOCAL needs the transaction opts.UseTransaction gives the migration, and
// reverts with it. It applies to the whole transaction, so it is set once per
// callback rather than before each statement.
func boundDDLLockWait(tx *gorm.DB) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SET LOCAL lock_timeout = '5s'").Error
}

const (
	// migrationAdvisoryLockKey is used for PostgreSQL advisory locks
	// to serialize migrations across cluster nodes.
	// This is intentionally separate from the configstore migration lock so
	// configstore and logstore migrations can proceed independently.
	migrationAdvisoryLockKey = 1000011

	// indexAdvisoryLockKey serializes the background index build across
	// cluster nodes. It is intentionally a DIFFERENT key from migrationAdvisoryLockKey
	// so that the long-running CREATE INDEX CONCURRENTLY held by one pod's goroutine
	// does not block other pods from running their (fast) migrations on startup.
	indexAdvisoryLockKey = 1000012

	// matviewRefreshAdvisoryLockKey serializes materialized view maintenance
	// across cluster nodes. Startup create/repair and periodic refresh both use
	// this key so they never overlap.
	matviewRefreshAdvisoryLockKey = 1000015

	// advisoryLockRetryInterval is how long to wait between lock acquisition attempts.
	advisoryLockRetryInterval = 5 * time.Second

	// advisoryLockTimeout is how long to wait for an advisory lock while its
	// holder shows no sign of work (a crashed instance's lingering session) before
	// giving up with actionable operator guidance.
	advisoryLockTimeout = 5 * time.Minute

	// advisoryLockBusyTimeout is how long to wait for the migration lock while
	// its holder is visibly running statements: a live instance whose migrations are
	// slow, not a stale session. The background index lock does not get this
	// extension because its holder builds the same indexes this node would.
	advisoryLockBusyTimeout = 20 * time.Minute

	// maintenanceUpdateBatchSize bounds background data cleanups so they don't
	// lock or rewrite very large log tables in one transaction.
	maintenanceUpdateBatchSize = 10_000
)

// advisoryLock holds a dedicated connection and the advisory lock key.
// This ensures the lock is held on the same connection throughout its lifetime,
// preventing race conditions caused by GORM's connection pooling.
type advisoryLock struct {
	conn    *sql.Conn
	lockKey int64
}

// acquireAdvisoryLock gets a dedicated connection and acquires a PostgreSQL advisory lock
// using pg_try_advisory_lock with retry + timeout. This prevents pods from
// blocking indefinitely if a previous pod crashed without releasing the lock
// (e.g., behind a connection proxy or with slow TCP keepalive detection).
// For non-PostgreSQL databases, returns a no-op lock.
func acquireAdvisoryLock(ctx context.Context, db *gorm.DB, logger schemas.Logger, lockKey int64, label string, busyTimeout time.Duration) (*advisoryLock, error) {
	if db.Dialector.Name() != "postgres" {
		return &advisoryLock{}, nil
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get sql.DB: %w", err)
	}

	// Get a dedicated connection (not returned to pool until Close())
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dedicated connection for %s lock: %w", label, err)
	}

	logger.Info("[logstore] attempting to acquire %s lock %d", label, lockKey)
	if err := postgresconn.WaitForAdvisoryLock(ctx, conn, logger, postgresconn.AdvisoryWaitOptions{
		Key:           lockKey,
		Label:         "logstore " + label,
		LogPrefix:     "[logstore]",
		RetryInterval: advisoryLockRetryInterval,
		Timeout:       advisoryLockTimeout,
		BusyTimeout:   busyTimeout,
	}); err != nil {
		conn.Close()
		return nil, err
	}
	return &advisoryLock{conn: conn, lockKey: lockKey}, nil
}

// release unlocks and closes the dedicated connection.
func (l *advisoryLock) release(ctx context.Context) {
	if l.conn == nil {
		return
	}
	// Release lock on the SAME connection that acquired it.
	_, _ = l.conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", l.lockKey)
	l.conn.Close()
}

// acquireMigrationLock acquires the serialization lock for schema migrations.
func acquireMigrationLock(ctx context.Context, db *gorm.DB, logger schemas.Logger) (*advisoryLock, error) {
	return acquireAdvisoryLock(ctx, db, logger, migrationAdvisoryLockKey, "migration", advisoryLockBusyTimeout)
}

// acquireIndexLock acquires the serialization lock for the background index build.
func acquireIndexLock(ctx context.Context, db *gorm.DB, logger schemas.Logger) (*advisoryLock, error) {
	return acquireAdvisoryLock(ctx, db, logger, indexAdvisoryLockKey, "index", 0)
}

// migrationStep records the migration IDs written by one migration function.
// Most functions write one ID, but a few grouped migrations write multiple IDs.
type migrationStep struct {
	IDs []string
	run func(context.Context, *gorm.DB, schemas.Logger) error
}

// migrationStepIDs flattens migration step IDs in execution order.
func migrationStepIDs(steps []migrationStep) []string {
	ids := make([]string, 0, len(steps))
	for _, step := range steps {
		ids = append(ids, step.IDs...)
	}
	return ids
}

// pendingMigrationStepIDs returns the migration IDs from steps that are not
// recorded in the migration table yet.
func pendingMigrationStepIDs(ctx context.Context, db *gorm.DB, steps []migrationStep) ([]string, error) {
	return migrator.PendingIDs(ctx, db, migrator.DefaultOptions, migrationStepIDs(steps))
}

// migrationStepLockRetry tunes how runMigrationSteps retries a step that fails
// on a lock timeout. The zero value takes postgresconn's defaults; a variable
// only so tests can shrink the budget and backoff.
var migrationStepLockRetry postgresconn.LockRetryOptions

// runMigrationSteps runs migration steps in their declared order. It reads the
// pending IDs once and skips steps whose IDs are all recorded, so a deploy with
// one new migration does not pay a round trip per already-applied step. If the
// preflight read fails, every step runs and each one checks its own row. A step
// that fails on a lock timeout is retried within postgresconn's retry budget.
func runMigrationSteps(ctx context.Context, db *gorm.DB, logger schemas.Logger, steps []migrationStep) error {
	return runMigrationStepsWithRetry(ctx, db, logger, steps, migrationStepLockRetry)
}

// runMigrationStepsWithRetry is runMigrationSteps with explicit lock-timeout
// retry options; a zero budget takes postgresconn's default.
func runMigrationStepsWithRetry(ctx context.Context, db *gorm.DB, logger schemas.Logger, steps []migrationStep, retry postgresconn.LockRetryOptions) error {
	pending, err := pendingMigrationStepIDs(ctx, db, steps)
	var pendingSet map[string]struct{}
	if err != nil {
		logger.Warn("[logstore] migration preflight failed; running every step: %v", err)
	} else {
		pendingSet = make(map[string]struct{}, len(pending))
		for _, id := range pending {
			pendingSet[id] = struct{}{}
		}
	}
	// On a lock timeout, log who holds the log tables: on a rolling upgrade the
	// blocker is almost always an old replica's long read, which an operator can
	// cancel to let the migration through.
	retry.Describe = func(ctx context.Context) string {
		return postgresconn.DescribeTableLockHolders(ctx, db, "logs", "mcp_tool_logs")
	}
	for _, step := range steps {
		if pendingSet != nil && !stepHasPendingID(step, pendingSet) {
			continue
		}
		// A step that times out waiting for a table lock (another session holds a
		// conflicting lock, e.g. a long read on the table being altered) is retried
		// with backoff instead of failing the boot. Steps are idempotent: the
		// migrator records completed IDs and the DDL helpers use IF [NOT] EXISTS.
		label := "[logstore] migration " + strings.Join(step.IDs, ",")
		if err := postgresconn.RunWithLockRetry(ctx, logger, label, retry, func() error {
			return step.run(ctx, db, logger)
		}); err != nil {
			return err
		}
	}
	return nil
}

// stepHasPendingID reports whether any ID the step writes is still pending.
func stepHasPendingID(step migrationStep, pending map[string]struct{}) bool {
	for _, id := range step.IDs {
		if _, ok := pending[id]; ok {
			return true
		}
	}
	return false
}

// logstoreMigrationSteps is the ordered source of truth for logstore migration
// execution and preflight checks.
var logstoreMigrationSteps = []migrationStep{
	{IDs: []string{"logs_init"}, run: migrationInit},
	{IDs: []string{"logs_init_update_object_column_values"}, run: migrationUpdateObjectColumnValues},
	{IDs: []string{"logs_init_add_parent_request_id_column"}, run: migrationAddParentRequestIDColumn},
	{IDs: []string{"logs_init_add_responses_output_column"}, run: migrationAddResponsesOutputColumn},
	{IDs: []string{"logs_init_add_cost_and_cache_debug_column"}, run: migrationAddCostAndCacheDebugColumn},
	{IDs: []string{"logs_add_guardrail_debug_column"}, run: migrationAddGuardrailDebugColumn},
	{IDs: []string{"logs_init_add_responses_input_history_column"}, run: migrationAddResponsesInputHistoryColumn},
	{IDs: []string{"logs_init_add_number_of_retries_and_fallback_index_and_selected_key_and_virtual_key_columns"}, run: migrationAddNumberOfRetriesAndFallbackIndexAndSelectedKeyAndVirtualKeyColumns},
	{IDs: []string{"logs_add_performance_indexes"}, run: migrationAddPerformanceIndexes},
	{IDs: []string{"logs_add_performance_indexes_v2"}, run: migrationAddPerformanceIndexesV2},
	{IDs: []string{"logs_update_timestamp_format"}, run: migrationUpdateTimestampFormat},
	{IDs: []string{"logs_add_raw_request_column"}, run: migrationAddRawRequestColumn},
	{IDs: []string{"mcp_tool_logs_init"}, run: migrationCreateMCPToolLogsTable},
	{IDs: []string{"mcp_tool_logs_add_cost_column"}, run: migrationAddCostColumnToMCPToolLogs},
	{IDs: []string{"logs_add_image_generation_output_column"}, run: migrationAddImageGenerationOutputColumn},
	{IDs: []string{"logs_add_image_generation_input_column"}, run: migrationAddImageGenerationInputColumn},
	{IDs: []string{"logs_add_routing_rule_id_and_routing_rule_name_columns"}, run: migrationAddRoutingRuleIDAndRoutingRuleNameColumns},
	{IDs: []string{"mcp_tool_logs_add_virtual_key_columns"}, run: migrationAddVirtualKeyColumnsToMCPToolLogs},
	{IDs: []string{"logs_add_routing_engine_used_column"}, run: migrationAddRoutingEngineUsedColumn},
	{IDs: []string{"logs_add_routing_engines_used_column"}, run: migrationAddRoutingEnginesUsedColumn},
	{IDs: []string{"logs_add_list_models_output_column"}, run: migrationAddListModelsOutputColumn},
	{IDs: []string{"logs_add_rerank_output_column"}, run: migrationAddRerankOutputColumn},
	{IDs: []string{"logs_add_routing_engine_logs_column"}, run: migrationAddRoutingEngineLogsColumn},
	{IDs: []string{"async_jobs_init"}, run: migrationCreateAsyncJobsTable},
	{IDs: []string{"logs_add_metadata_column"}, run: migrationAddMetadataColumn},
	{IDs: []string{"mcp_tool_logs_add_metadata_column"}, run: migrationAddMetadataColumnToMCPToolLogs},
	{IDs: []string{"logs_add_histogram_composite_indexes"}, run: migrationAddHistogramCompositeIndexes},
	{IDs: []string{"logs_add_video_columns"}, run: migrationAddVideoColumns},
	{IDs: []string{"logs_add_provider_histogram_index"}, run: migrationAddProviderHistogramIndex},
	{IDs: []string{"logs_add_large_payload_columns"}, run: migrationAddLargePayloadColumns},
	{IDs: []string{"logs_add_passthrough_request_body_column"}, run: migrationAddPassthroughRequestBodyColumn},
	{IDs: []string{"logs_add_passthrough_response_body_column"}, run: migrationAddPassthroughResponseBodyColumn},
	{IDs: []string{"logs_add_metadata_gin_index_v3"}, run: migrationAddMetadataGINIndex},
	{IDs: []string{"logs_dashboard_enhancements"}, run: migrationAddDashboardEnhancements},
	{IDs: []string{"logs_and_dashboard_performance_indexes"}, run: migrationAddLogsAndDashboardPerformanceIndexes},
	{IDs: []string{"logs_add_image_edit_input_column"}, run: migrationAddImageEditInputColumn},
	{IDs: []string{"logs_add_image_variation_input_column"}, run: migrationAddImageVariationInputColumn},
	{IDs: []string{"logs_add_plugin_logs_column"}, run: migrationAddPluginLogsColumn},
	{IDs: []string{"logs_add_alias_column"}, run: migrationAddAliasColumn},
	{IDs: []string{"logs_add_governance_context_columns"}, run: migrationAddGovernanceContextColumns},
	{IDs: []string{"logs_recreate_matviews_with_governance_columns"}, run: migrationRecreateMatViewsWithGovernanceColumns},
	{IDs: []string{"logs_add_ocr_output_column"}, run: migrationAddOCROutputColumn},
	{IDs: []string{"mcp_tool_logs_add_request_id_column"}, run: migrationAddRequestIDColumnToMCPToolLogs},
	{IDs: []string{"logs_add_has_object_column"}, run: migrationAddHasObjectColumn},
	{IDs: []string{"mcp_tool_logs_add_has_object_column"}, run: migrationAddHasObjectColumnToMCPToolLogs},
	{IDs: []string{"logs_add_attempt_trail_column"}, run: migrationAddAttemptTrailColumn},
	{IDs: []string{"logs_add_selected_prompt_columns"}, run: migrationAddSelectedPromptColumns},
	{IDs: []string{"logs_add_user_name_column"}, run: migrationAddUserNameColumn},
	{IDs: []string{"logs_add_ocr_input_column"}, run: migrationAddOCRInputColumn},
	{IDs: []string{"logs_add_stop_reason_column"}, run: migrationAddStopReasonColumn},
	{IDs: []string{"logs_add_safe_jsonb_function"}, run: migrationAddSafeJsonbFunction},
	{IDs: []string{"mcp_tool_logs_add_dac_columns"}, run: migrationAddDACColumnsToMCPToolLogs},
	{IDs: []string{"logs_add_cluster_governance_columns"}, run: migrationAddClusterGovernanceColumns},
	{IDs: []string{"logs_add_inc_number_column"}, run: migrationAddLogIncNumberColumn},
	{IDs: []string{"logs_recreate_filter_users_matview"}, run: migrationRecreateFilterUsersMatView},
	{IDs: []string{"logs_add_multi_team_business_unit_columns"}, run: migrationAddMultiTeamBusinessUnitColumns},
	{IDs: []string{"logs_add_multi_team_bu_gin_indexes_v1"}, run: migrationAddMultiTeamBusinessUnitGINIndexes},
	{IDs: []string{"logs_recreate_filter_team_bu_matviews_multivalue"}, run: migrationRecreateFilterTeamBUMatViews},
	{IDs: []string{"logs_add_customer_array_columns"}, run: migrationAddCustomerArrayColumns},
	{IDs: []string{"logs_add_customer_array_gin_indexes_v1"}, run: migrationAddCustomerArrayGINIndexes},
	{IDs: []string{"logs_recreate_filter_customers_matview_multivalue"}, run: migrationRecreateFilterCustomersMatView},
	{IDs: []string{"logs_add_canonical_model_columns_v2"}, run: migrationAddCanonicalModelColumns},
	{IDs: []string{"logs_add_redaction_mapping_column"}, run: migrationAddRedactionMappingColumn},
	{IDs: []string{"mcp_tool_logs_add_redaction_mapping_column"}, run: migrationAddMCPRedactionMappingColumn},
	{IDs: []string{"webhook_deliveries_init"}, run: migrationCreateWebhookDeliveriesTable},
	{IDs: []string{"async_jobs_add_webhook_endpoint_id_column"}, run: migrationAddWebhookEndpointIDColumn},
	{IDs: []string{"async_jobs_add_request_id_column"}, run: migrationAddAsyncJobRequestIDColumn},
	{IDs: []string{"webhook_deliveries_add_request_id_column"}, run: migrationAddWebhookDeliveryRequestIDColumn},
	{IDs: []string{"logs_add_content_hidden_column"}, run: migrationAddContentHiddenColumn},
	{IDs: []string{"logs_add_server_side_fallback_model_column"}, run: migrationAddServerSideFallbackModelColumn},
	{IDs: []string{"logs_add_billing_fidelity_columns"}, run: migrationAddBillingFidelityColumns},
	{IDs: []string{"logs_add_user_agent_column"}, run: migrationAddUserAgentColumn},
	{IDs: []string{"mcp_tool_logs_add_user_agent_column"}, run: migrationAddUserAgentColumnToMCPToolLogs},
	{IDs: []string{"logs_recreate_matviews_with_app_column"}, run: migrationRecreateMatViewsWithUserAgentColumn},
	{IDs: []string{"mcp_tool_logs_add_endpoint_columns"}, run: migrationAddEndpointColumnsToMCPToolLogs},
	{IDs: []string{"mcp_tool_logs_add_plugin_logs_column"}, run: migrationAddMCPPluginLogsColumn},
	{IDs: []string{"logs_add_video_edit_input_column"}, run: migrationAddVideoEditInputColumn},
	{IDs: []string{"logs_add_upstream_and_overhead_latency_columns"}, run: migrationAddUpstreamAndOverheadLatencyColumns},
	{IDs: []string{"logs_add_complexity_routing_columns"}, run: migrationAddComplexityRoutingColumns},
	{IDs: []string{"logs_add_session_id_column"}, run: migrationAddSessionIDColumn},
	{IDs: []string{"logs_add_routing_metadata_column"}, run: migrationAddRoutingMetadataColumn},
	{IDs: []string{"logs_add_batch_debug_column"}, run: migrationAddBatchDebugColumn},
	{IDs: []string{"logs_add_cost_breakdown_columns"}, run: migrationAddCostBreakdownColumns},
	{IDs: []string{"logs_recreate_matviews_with_cost_breakdown"}, run: migrationRecreateMatViewsWithCostBreakdown},
	{IDs: []string{"logs_add_overhead_breakdown_column"}, run: migrationAddOverheadBreakdownColumn},
	{IDs: []string{"webhook_deliveries_add_filter_indexes_v1"}, run: migrationAddWebhookDeliveryFilterIndexes},
	{IDs: []string{"logs_add_video_debug_column"}, run: migrationAddVideoDebugColumn},
	{IDs: []string{"logs_add_project_columns"}, run: migrationAddProjectColumns},
	{IDs: []string{"mcp_tool_logs_add_project_columns"}, run: migrationAddProjectColumnsToMCPToolLogs},
	{IDs: []string{"logs_add_served_model_column"}, run: migrationAddServedModelColumn},
	{IDs: []string{"logs_add_tool_call_names_column"}, run: migrationAddToolCallNamesColumn},
	{IDs: []string{"mcp_tool_logs_add_governance_snapshots"}, run: migrationAddMCPGovernanceSnapshots},
	{IDs: []string{"logs_add_warp_conversation_tables"}, run: migrationAddWarpConversationTables},
	{IDs: []string{"logs_add_warp_conversations_updated_at_index"}, run: migrationAddWarpConversationsUpdatedAtIndex},
	{IDs: []string{"logs_add_warp_message_outcome_columns"}, run: migrationAddWarpMessageOutcomeColumns},
	{IDs: []string{"logs_add_embedding_input_column"}, run: migrationAddEmbeddingInputColumn},
	{IDs: []string{"logs_add_owner_timestamp_indexes"}, run: migrationAddOwnerTimestampIndexes},
	{IDs: []string{"logs_add_ranking_name_timestamp_indexes"}, run: migrationAddRankingNameTimestampIndexes},
	{IDs: []string{"logs_add_live_session_column"}, run: migrationAddLiveSessionColumn},
	{IDs: []string{"agent_logs_init"}, run: migrationCreateAgentLogsTable},
	{IDs: []string{"agent_logs_add_raw_payload_columns"}, run: migrationAddAgentRawPayloadColumns},
	{IDs: []string{"logs_add_matview_refresh_state_table"}, run: migrationAddMatViewRefreshStateTable},
	{IDs: []string{"logs_add_is_passthrough_column"}, run: migrationAddIsPassthroughColumn},
	{IDs: []string{"logs_add_warp_topic_tables"}, run: migrationAddWarpTopicTables},
	{IDs: []string{"logs_add_warp_vector_deletes_table"}, run: migrationAddWarpVectorDeletesTable},
	{IDs: []string{"mcp_tool_logs_add_method_column"}, run: migrationAddMethodColumnToMCPToolLogs},
	{IDs: []string{"add_relay_logs_table"}, run: migrationCreateRelayLogsTable},
	{IDs: []string{"relay_logs_add_object_columns"}, run: migrationAddRelayLogObjectColumns},
	{IDs: []string{"logs_add_client_ip_column"}, run: migrationAddClientIPColumn},
	{IDs: []string{"logs_add_user_email_column"}, run: migrationAddUserEmailColumn},
	{IDs: []string{"relay_logs_add_session_id"}, run: migrationAddRelayLogSessionID},
	{IDs: []string{"relay_logs_add_large_payload_response"}, run: migrationAddRelayLogLargePayloadResponse},
	{IDs: []string{"relay_logs_add_correlation_columns"}, run: migrationAddRelayLogCorrelationColumns},
	{IDs: []string{"mcp_tool_logs_add_round_trip_id_column"}, run: migrationAddRoundTripIDColumnToMCPToolLogs},
	{IDs: []string{"agent_logs_add_caller_correlation_id_column"}, run: migrationAddCallerCorrelationIDColumnToAgentLogs},
	{IDs: []string{"logs_add_model_routing_suggestion_tables"}, run: migrationAddComplexitySuggestionTables},
	{IDs: []string{"logs_add_model_routing_columns"}, run: migrationAddModelRoutingColumns},
	{IDs: []string{"logs_tune_retention_autovacuum"}, run: migrationTuneRetentionAutovacuum},
	{IDs: []string{"relay_logs_add_job_debug_widen_job_status"}, run: migrationRelayLogJobColumns},
	{IDs: []string{"logs_add_object_store_id_column"}, run: migrationAddObjectStoreIDColumn},
	{IDs: []string{"relay_logs_widen_job_id"}, run: migrationRelayLogWidenJobID},
	{IDs: []string{"logs_add_safeguards_column"}, run: migrationAddSafeguardsColumn},
	{IDs: []string{"logs_widen_model_router_id_columns"}, run: migrationWidenModelRouterIDColumns},
	{IDs: []string{"logs_add_model_router_timestamp_index"}, run: migrationAddModelRouterTimestampIndex},
	{IDs: []string{"add_trace_tables"}, run: migrationAddTraceTables},
	{IDs: []string{"logs_add_trace_link_columns"}, run: migrationAddTraceLinkColumns},
	{IDs: []string{"trace_spans_add_row_id_index"}, run: migrationAddTraceSpanRowIDIndex},
	{IDs: []string{"trace_uploads_add_token"}, run: migrationAddTraceUploadToken},
	{IDs: []string{"add_trace_experiments_table"}, run: migrationAddTraceExperimentsTable},
	{IDs: []string{"trace_spans_add_total_reported"}, run: migrationAddTraceSpanTotalReported},
}

// areThereAnyPendingMigrations returns true if there are any pending migrations to be applied.
func areThereAnyPendingMigrations(ctx context.Context, db *gorm.DB, logger schemas.Logger) bool {
	pending, err := pendingMigrationStepIDs(ctx, db, logstoreMigrationSteps)
	if err != nil {
		logger.Warn("[logstore] migration preflight failed; acquiring migration lock and running migrations: %v", err)
	}
	logger.Info("[logstore] pending migrations")
	for _, id := range pending {
		logger.Info("[logstore] migration : %s", id)
	}
	return err != nil || len(pending) > 0
}

// triggerMigrations runs all registered logstore schema migrations in order under
// a PostgreSQL advisory lock so only one node migrates the logstore at a time,
// pausing materialized-view refreshes with the default options.
func triggerMigrations(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return triggerMigrationsWithPause(ctx, db, logger, MatViewPauseOptions{CancelAfter: DefaultMatViewPauseCancelAfter})
}

// pauseMatViewsForMigrations is the pause triggerMigrationsWithPause takes; a
// variable only so tests can switch it off to reproduce the pre-pause behaviour.
var pauseMatViewsForMigrations = PauseMatViewsForMigrations

// triggerMigrationsWithPause is triggerMigrations with explicit matview pause
// options. When there is work to do, refreshes are paused for the whole run so a
// long REFRESH from any replica (including an older release mid-rollout) cannot
// hold the snapshot and table lock the DDL below needs.
func triggerMigrationsWithPause(ctx context.Context, db *gorm.DB, logger schemas.Logger, pauseOpts MatViewPauseOptions) error {
	return triggerMigrationsWithOptions(ctx, db, logger, pauseOpts, migrationStepLockRetry)
}

// triggerMigrationsWithOptions is triggerMigrationsWithPause with the lock-timeout
// retry options too, so a configured migration_lock_retry_budget governs how
// long a blocked step keeps retrying. A test override of migrationStepLockRetry
// keeps precedence over the configured budget.
func triggerMigrationsWithOptions(ctx context.Context, db *gorm.DB, logger schemas.Logger, pauseOpts MatViewPauseOptions, retry postgresconn.LockRetryOptions) error {
	if !areThereAnyPendingMigrations(ctx, db, logger) {
		logger.Info("[logstore] migrations already current; skipping migration lock")
		return nil
	}

	// Acquire advisory lock to serialize migrations across cluster nodes.
	lock, err := acquireMigrationLock(ctx, db, logger)
	if err != nil {
		return err
	}
	defer lock.release(ctx)

	if !areThereAnyPendingMigrations(ctx, db, logger) {
		logger.Info("[logstore] migrations completed by another node; skipping migration run")
		return nil
	}

	// Taken after the migration lock and released before it (defers run LIFO),
	// matching the configstore order so the two locks never invert.
	releasePause := pauseMatViewsForMigrations(ctx, db, logger, pauseOpts)
	defer releasePause()

	return runMigrationStepsWithRetry(ctx, db, logger, logstoreMigrationSteps, migrationStepLockRetry.WithBudgetFallback(retry))
}

// migrationInit creates the logs table if it does not exist.
func migrationInit(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			if !migrator.HasTable(&Log{}) {
				logger.Info("[logstore] %s: creating table Log", migrationName)
				if err := migrator.CreateTable(&Log{}); err != nil {
					return err
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			// Drop children first, then parents (adjust if your actual FKs differ)
			logger.Info("[logstore] %s: dropping table Log", migrationName)
			if err := migrator.DropTable(&Log{}); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while running db migration: %s", err.Error())
	}
	return nil
}

// migrationUpdateObjectColumnValues normalizes legacy object_type string values on the logs table.
func migrationUpdateObjectColumnValues(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_update_object_column_values"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			if tx.Dialector.Name() != "postgres" {
				result := tx.Exec(`
						UPDATE logs
						SET object_type = CASE object_type
							WHEN 'chat.completion' THEN 'chat_completion'
							WHEN 'text.completion' THEN 'text_completion'
							WHEN 'list' THEN 'embedding'
							WHEN 'audio.speech' THEN 'speech'
							WHEN 'audio.transcription' THEN 'transcription'
							WHEN 'chat.completion.chunk' THEN 'chat_completion_stream'
							WHEN 'audio.speech.chunk' THEN 'speech_stream'
							WHEN 'audio.transcription.chunk' THEN 'transcription_stream'
							WHEN 'response' THEN 'responses'
							WHEN 'response.completion.chunk' THEN 'responses_stream'
							ELSE object_type
						END
						WHERE object_type IN (
							'chat.completion', 'text.completion', 'list',
							'audio.speech', 'audio.transcription', 'chat.completion.chunk',
							'audio.speech.chunk', 'audio.transcription.chunk',
							'response', 'response.completion.chunk'
						)`)
				if result.Error != nil {
					return fmt.Errorf("failed to update object_type values: %w", result.Error)
				}
				return nil
			}

			updateSQL := `
				WITH batch AS (
					SELECT ctid,
						CASE object_type
							WHEN 'chat.completion' THEN 'chat_completion'
							WHEN 'text.completion' THEN 'text_completion'
							WHEN 'list' THEN 'embedding'
							WHEN 'audio.speech' THEN 'speech'
							WHEN 'audio.transcription' THEN 'transcription'
							WHEN 'chat.completion.chunk' THEN 'chat_completion_stream'
							WHEN 'audio.speech.chunk' THEN 'speech_stream'
							WHEN 'audio.transcription.chunk' THEN 'transcription_stream'
							WHEN 'response' THEN 'responses'
							WHEN 'response.completion.chunk' THEN 'responses_stream'
							ELSE object_type
						END AS normalized_object_type
					FROM logs
					WHERE object_type IN (
						'chat.completion', 'text.completion', 'list',
						'audio.speech', 'audio.transcription', 'chat.completion.chunk',
						'audio.speech.chunk', 'audio.transcription.chunk',
						'response', 'response.completion.chunk'
					)
					LIMIT ?
					FOR UPDATE SKIP LOCKED
				)
				UPDATE logs
				SET object_type = batch.normalized_object_type
				FROM batch
				WHERE logs.ctid = batch.ctid`

			if err := execBatchedGormMaintenanceUpdate(tx, "object_type normalization", updateSQL); err != nil {
				return err
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			// Use a single CASE statement for efficient bulk rollback
			rollbackSQL := `
				UPDATE logs
				SET object_type = CASE object_type
					WHEN 'chat_completion' THEN 'chat.completion'
					WHEN 'text_completion' THEN 'text.completion'
					WHEN 'embedding' THEN 'list'
					WHEN 'speech' THEN 'audio.speech'
					WHEN 'transcription' THEN 'audio.transcription'
					WHEN 'chat_completion_stream' THEN 'chat.completion.chunk'
					WHEN 'speech_stream' THEN 'audio.speech.chunk'
					WHEN 'transcription_stream' THEN 'audio.transcription.chunk'
					WHEN 'responses' THEN 'response'
					WHEN 'responses_stream' THEN 'response.completion.chunk'
					ELSE object_type
				END
				WHERE object_type IN (
					'chat_completion', 'text_completion', 'embedding', 'speech',
					'transcription', 'chat_completion_stream', 'speech_stream',
					'transcription_stream', 'responses', 'responses_stream'
				)`

			result := tx.Exec(rollbackSQL)
			if result.Error != nil {
				return fmt.Errorf("failed to rollback object_type values: %w", result.Error)
			}

			return nil
		},
	}})

	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while running object column migration: %s", err.Error())
	}
	return nil
}

// migrationAddParentRequestIDColumn adds the parent_request_id column to the logs table.
func migrationAddParentRequestIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_add_parent_request_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "parent_request_id"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "parent_request_id"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding parent_request_id column: %s", err.Error())
	}
	return nil
}

// migrationAddResponsesOutputColumn adds columns for Responses API output, chat/embedding
// payloads, and raw_response on the logs table.
func migrationAddResponsesOutputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_add_responses_output_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "responses_output"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "input_history"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "output_message"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "embedding_output"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "raw_response"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "responses_output"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "input_history"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "output_message"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "embedding_output"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "raw_response"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding responses_output column: %s", err.Error())
	}
	return nil
}

// migrationAddCostAndCacheDebugColumn adds cost and cache_debug columns to the logs table.
func migrationAddCostAndCacheDebugColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_add_cost_and_cache_debug_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "cost"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "cache_debug"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "cost"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "cache_debug"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding cost column: %s", err.Error())
	}
	return nil
}

// migrationAddGuardrailDebugColumn adds the guardrail_debug column to the logs table.
func migrationAddGuardrailDebugColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_guardrail_debug_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return addColumnIfNotExists(tx, logger, &Log{}, "guardrail_debug")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return dropColumnIfExists(tx, logger, &Log{}, "guardrail_debug")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding guardrail_debug column: %s", err.Error())
	}
	return nil
}

// migrationAddUpstreamAndOverheadLatencyColumns adds the upstream_latency and
// overhead_latency columns to the logs table.
func migrationAddUpstreamAndOverheadLatencyColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_upstream_and_overhead_latency_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "upstream_latency"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "overhead_latency"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "upstream_latency"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "overhead_latency"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding upstream/overhead latency columns: %s", err.Error())
	}
	return nil
}

// migrationAddOverheadBreakdownColumn adds the overhead_breakdown column to the
// logs table. It holds the per-span self-time decomposition of Bifrost overhead.
func migrationAddOverheadBreakdownColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_overhead_breakdown_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return addColumnIfNotExists(tx, logger, &Log{}, "overhead_breakdown")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return dropColumnIfExists(tx, logger, &Log{}, "overhead_breakdown")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding overhead_breakdown column: %s", err.Error())
	}
	return nil
}

// migrationAddRoutingMetadataColumn adds the routing_metadata column to the logs
// table, so the semantic classification embed and llm classification calls
// the routing plugin made for a request are visible in the log detail view,
// mirroring how guardrail_debug already surfaces guardrail judge calls.
func migrationAddRoutingMetadataColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_routing_metadata_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "routing_metadata")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &Log{}, "routing_metadata")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding routing_metadata column: %s", err.Error())
	}
	return nil
}

// migrationAddResponsesInputHistoryColumn adds the responses_input_history column to the logs table.
func migrationAddResponsesInputHistoryColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_add_responses_input_history_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "responses_input_history"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "responses_input_history"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding responses_input_history column: %s", err.Error())
	}
	return nil
}

// migrationAddNumberOfRetriesAndFallbackIndexAndSelectedKeyAndVirtualKeyColumns adds retry,
// fallback, selected API key, and virtual key columns to the logs table.
func migrationAddNumberOfRetriesAndFallbackIndexAndSelectedKeyAndVirtualKeyColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_init_add_number_of_retries_and_fallback_index_and_selected_key_and_virtual_key_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "number_of_retries"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "fallback_index"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "selected_key_id"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "selected_key_name"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "virtual_key_id"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "virtual_key_name"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "number_of_retries"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "fallback_index"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "selected_key_id"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "selected_key_name"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "virtual_key_id"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "virtual_key_name"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding number_of_retries and fallback_index columns: %s", err.Error())
	}
	return nil
}

// migrationAddPerformanceIndexes adds btree indexes on latency, total_tokens, and key columns.
func migrationAddPerformanceIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_performance_indexes"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Add index on latency for AVG aggregation queries
			if !migrator.HasIndex(&Log{}, "idx_logs_latency") {
				logger.Info("[logstore] %s: creating index idx_logs_latency on Log", migrationName)
				if err := migrator.CreateIndex(&Log{}, "idx_logs_latency"); err != nil {
					return fmt.Errorf("failed to create index on latency: %w", err)
				}
			}

			// Add index on total_tokens for SUM aggregation queries
			if !migrator.HasIndex(&Log{}, "idx_logs_total_tokens") {
				logger.Info("[logstore] %s: creating index idx_logs_total_tokens on Log", migrationName)
				if err := migrator.CreateIndex(&Log{}, "idx_logs_total_tokens"); err != nil {
					return fmt.Errorf("failed to create index on total_tokens: %w", err)
				}
			}

			// Add index on selected_key_id for filtering. The struct tags now define
			// the (selected_key_id, timestamp) composite instead, so older tables get
			// the single-column index by raw SQL and
			// migrationAddRankingNameTimestampIndexes later swaps it for the composite.
			if !migrator.HasIndex(&Log{}, "idx_logs_selected_key_ts") && !migrator.HasIndex(&Log{}, "idx_logs_selected_key_id") {
				logger.Info("[logstore] %s: creating index idx_logs_selected_key_id on Log", migrationName)
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_selected_key_id ON logs(selected_key_id)").Error; err != nil {
					return fmt.Errorf("failed to create index on selected_key_id: %w", err)
				}
			}

			// Add index on virtual_key_id for filtering. The struct tags now define
			// the (virtual_key_id, timestamp) composite instead, so a table created
			// from them already has an index leading on virtual_key_id; older tables
			// get the single-column index by raw SQL, and
			// migrationAddOwnerTimestampIndexes later swaps it for the composite.
			if !migrator.HasIndex(&Log{}, "idx_logs_vk_ts") && !migrator.HasIndex(&Log{}, "idx_logs_virtual_key_id") {
				logger.Info("[logstore] %s: creating index idx_logs_virtual_key_id on Log", migrationName)
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_virtual_key_id ON logs(virtual_key_id)").Error; err != nil {
					return fmt.Errorf("failed to create index on virtual_key_id: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			if migrator.HasIndex(&Log{}, "idx_logs_latency") {
				logger.Info("[logstore] %s: dropping index idx_logs_latency on Log", migrationName)
				if err := migrator.DropIndex(&Log{}, "idx_logs_latency"); err != nil {
					return err
				}
			}
			if migrator.HasIndex(&Log{}, "idx_logs_total_tokens") {
				logger.Info("[logstore] %s: dropping index idx_logs_total_tokens on Log", migrationName)
				if err := migrator.DropIndex(&Log{}, "idx_logs_total_tokens"); err != nil {
					return err
				}
			}
			if migrator.HasIndex(&Log{}, "idx_logs_selected_key_id") {
				logger.Info("[logstore] %s: dropping index idx_logs_selected_key_id on Log", migrationName)
				if err := migrator.DropIndex(&Log{}, "idx_logs_selected_key_id"); err != nil {
					return err
				}
			}
			if migrator.HasIndex(&Log{}, "idx_logs_virtual_key_id") {
				logger.Info("[logstore] %s: dropping index idx_logs_virtual_key_id on Log", migrationName)
				if err := migrator.DropIndex(&Log{}, "idx_logs_virtual_key_id"); err != nil {
					return err
				}
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding performance indexes: %s", err.Error())
	}
	return nil
}

// migrationAddPerformanceIndexesV2 adds additional indexes for improved query performance
// This migration adds indices based on query patterns in rdb.go
func migrationAddPerformanceIndexesV2(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_performance_indexes_v2"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Single-column indices for filtering and sorting
			// These indices optimize queries in applyFilters, SearchLogs, GetStats, and Flush

			// Add index on timestamp for range queries and default ordering
			// Used in: WHERE timestamp >= ? AND timestamp <= ? and ORDER BY timestamp
			if !migrator.HasIndex(&Log{}, "idx_logs_timestamp") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_timestamp ON logs(timestamp)").Error; err != nil {
					return fmt.Errorf("failed to create index on timestamp: %w", err)
				}
			}

			// Add index on status for filtering (success, error, processing)
			// Used in: WHERE status IN ('success', 'error'), WHERE status = 'processing'
			if !migrator.HasIndex(&Log{}, "idx_logs_status") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_status ON logs(status)").Error; err != nil {
					return fmt.Errorf("failed to create index on status: %w", err)
				}
			}

			// Add index on created_at for Flush operations
			// Used in: WHERE created_at < ?
			if !migrator.HasIndex(&Log{}, "idx_logs_created_at") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_created_at ON logs(created_at)").Error; err != nil {
					return fmt.Errorf("failed to create index on created_at: %w", err)
				}
			}

			// Add index on provider for filtering
			// Used in: WHERE provider IN (?)
			if !migrator.HasIndex(&Log{}, "idx_logs_provider") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_provider ON logs(provider)").Error; err != nil {
					return fmt.Errorf("failed to create index on provider: %w", err)
				}
			}

			// Add index on model for filtering
			// Used in: WHERE model IN (?)
			if !migrator.HasIndex(&Log{}, "idx_logs_model") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_model ON logs(model)").Error; err != nil {
					return fmt.Errorf("failed to create index on model: %w", err)
				}
			}

			// Add index on object_type for filtering
			// Used in: WHERE object_type IN (?)
			if !migrator.HasIndex(&Log{}, "idx_logs_object_type") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_object_type ON logs(object_type)").Error; err != nil {
					return fmt.Errorf("failed to create index on object_type: %w", err)
				}
			}

			// Add index on cost for range queries and ordering
			// Used in: WHERE cost >= ? AND cost <= ?, ORDER BY cost
			if !migrator.HasIndex(&Log{}, "idx_logs_cost") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_cost ON logs(cost)").Error; err != nil {
					return fmt.Errorf("failed to create index on cost: %w", err)
				}
			}

			// Composite indices for common query patterns

			// Add composite index on (status, timestamp) for GetStats queries
			// Used when filtering completed requests (status IN ('success', 'error')) with timestamp ranges
			// This composite index is more efficient than individual indices for these combined queries
			if !migrator.HasIndex(&Log{}, "idx_logs_status_timestamp") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_status_timestamp ON logs(status, timestamp)").Error; err != nil {
					return fmt.Errorf("failed to create composite index on (status, timestamp): %w", err)
				}
			}

			// Add composite index on (status, created_at) for Flush operations
			// Used in Flush: WHERE status = 'processing' AND created_at < ?
			// This composite index significantly improves cleanup query performance
			if !migrator.HasIndex(&Log{}, "idx_logs_status_created_at") {
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_logs_status_created_at ON logs(status, created_at)").Error; err != nil {
					return fmt.Errorf("failed to create composite index on (status, created_at): %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Drop all indices added in this migration
			indices := []string{
				"idx_logs_timestamp",
				"idx_logs_status",
				"idx_logs_created_at",
				"idx_logs_provider",
				"idx_logs_model",
				"idx_logs_object_type",
				"idx_logs_cost",
				"idx_logs_status_timestamp",
				"idx_logs_status_created_at",
			}

			logger.Info("[logstore] %s: processing %d indices", migrationName, len(indices))
			for _, indexName := range indices {
				if migrator.HasIndex(&Log{}, indexName) {
					if err := tx.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %s", indexName)).Error; err != nil {
						return fmt.Errorf("failed to drop index %s: %w", indexName, err)
					}
				}
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding performance indexes v2: %s", err.Error())
	}
	return nil
}

// migrationUpdateTimestampFormat converts timestamp and created_at values to UTC ISO-8601 form
// on SQLite only; other dialects are unchanged.
func migrationUpdateTimestampFormat(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_update_timestamp_format"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// only run the migration for sqlite databases
	dialect := db.Dialector.Name()
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if dialect != "sqlite" {
				logger.Info("[logstore] skipping migration %s for dialect %s", migrationName, dialect)
				return nil
			}
			tx = tx.WithContext(ctx)

			updateSQL := `
				UPDATE logs
				SET "timestamp" = strftime('%Y-%m-%dT%H:%M:%S', "timestamp", 'utc') || '.' ||
                    CAST(CAST(strftime('%f', "timestamp") * 1000 AS INTEGER) % 1000 AS TEXT) || 'Z'
				WHERE
					"timestamp" NOT LIKE '%Z'
					AND "timestamp" NOT LIKE '%+00%';
				UPDATE logs
				SET created_at = strftime('%Y-%m-%dT%H:%M:%S', created_at, 'utc') || '.' ||
                    CAST(CAST(strftime('%f', created_at) * 1000 AS INTEGER) % 1000 AS TEXT) ||
                    'Z'
				WHERE
					created_at NOT LIKE '%Z'
					AND created_at NOT LIKE '%+00%';
				`

			result := tx.Exec(updateSQL)
			if result.Error != nil {
				return fmt.Errorf("failed to update timestamp values: %w", result.Error)
			}

			return nil
		},
	}})

	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while running update timestamp for logs migration: %s", err.Error())
	}
	return nil
}

// migrationAddRawRequestColumn adds the raw_request column to the logs table.
func migrationAddRawRequestColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_raw_request_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "raw_request"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "raw_request"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding raw request column: %s", err.Error())
	}
	return nil
}

// migrationCreateMCPToolLogsTable creates the mcp_tool_logs table for MCP tool execution logs
func migrationCreateMCPToolLogsTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_init"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			tableExists := migrator.HasTable(&MCPToolLog{})
			if !tableExists {
				logger.Info("[logstore] %s: creating table MCPToolLog", migrationName)
				if err := migrator.CreateTable(&MCPToolLog{}); err != nil {
					return err
				}
			}
			if tx.Dialector.Name() == "postgres" && tableExists {
				return nil
			}

			// Explicitly create indexes as declared in struct tags
			if !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_llm_request_id") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_llm_request_id on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_llm_request_id"); err != nil {
					return fmt.Errorf("failed to create index on llm_request_id: %w", err)
				}
			}

			if !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_tool_name") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_tool_name on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_tool_name"); err != nil {
					return fmt.Errorf("failed to create index on tool_name: %w", err)
				}
			}

			if !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_server_label") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_server_label on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_server_label"); err != nil {
					return fmt.Errorf("failed to create index on server_label: %w", err)
				}
			}

			if !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_latency") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_latency on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_latency"); err != nil {
					return fmt.Errorf("failed to create index on latency: %w", err)
				}
			}

			if !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_status") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_status on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_status"); err != nil {
					return fmt.Errorf("failed to create index on status: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			logger.Info("[logstore] %s: dropping table MCPToolLog", migrationName)
			if err := migrator.DropTable(&MCPToolLog{}); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while creating mcp_tool_logs table: %s", err.Error())
	}
	return nil
}

// migrationAddCostColumnToMCPToolLogs adds the cost column to the mcp_tool_logs table
func migrationAddCostColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_cost_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Add cost column if it doesn't exist
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "cost"); err != nil {
				return fmt.Errorf("failed to add cost column: %w", err)
			}

			// Create index on cost column
			if tx.Dialector.Name() != "postgres" && !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_cost") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_cost on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_cost"); err != nil {
					return fmt.Errorf("failed to create index on cost: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Drop index first
			if migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_cost") {
				logger.Info("[logstore] %s: dropping index idx_mcp_logs_cost on MCPToolLog", migrationName)
				if err := migrator.DropIndex(&MCPToolLog{}, "idx_mcp_logs_cost"); err != nil {
					return err
				}
			}

			// Drop column
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "cost"); err != nil {
				return err
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding cost column to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddImageGenerationOutputColumn adds the image_generation_output column to the logs table.
func migrationAddImageGenerationOutputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_image_generation_output_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "image_generation_output"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "image_generation_output"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding image generation output column: %s", err.Error())
	}
	return nil
}

// migrationAddImageGenerationInputColumn adds the image_generation_input column to the logs table.
func migrationAddImageGenerationInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_image_generation_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "image_generation_input"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "image_generation_input"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding image generation input column: %s", err.Error())
	}
	return nil
}

// migrationAddRoutingRuleIDAndRoutingRuleNameColumns adds routing_rule_id and routing_rule_name to the logs table.
func migrationAddRoutingRuleIDAndRoutingRuleNameColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_routing_rule_id_and_routing_rule_name_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "routing_rule_id"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "routing_rule_name"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "routing_rule_id"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "routing_rule_name"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding routing rule id and routing rule name columns: %s", err.Error())
	}
	return nil
}

// migrationAddVirtualKeyColumnsToMCPToolLogs adds virtual_key_id and virtual_key_name columns to the mcp_tool_logs table
func migrationAddVirtualKeyColumnsToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_virtual_key_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Add virtual_key_id column if it doesn't exist
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "virtual_key_id"); err != nil {
				return fmt.Errorf("failed to add virtual_key_id column: %w", err)
			}

			// Add virtual_key_name column if it doesn't exist
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "virtual_key_name"); err != nil {
				return fmt.Errorf("failed to add virtual_key_name column: %w", err)
			}

			// Create index on virtual_key_id column
			// A table created from the current struct tags already has the
			// (virtual_key_id, timestamp) composite; see migrationAddOwnerTimestampIndexes.
			if tx.Dialector.Name() != "postgres" && !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_vk_ts") && !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_virtual_key_id") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_virtual_key_id on MCPToolLog", migrationName)
				if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_mcp_logs_virtual_key_id ON mcp_tool_logs(virtual_key_id)").Error; err != nil {
					return fmt.Errorf("failed to create index on virtual_key_id: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Drop index first
			if migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_virtual_key_id") {
				logger.Info("[logstore] %s: dropping index idx_mcp_logs_virtual_key_id on MCPToolLog", migrationName)
				if err := migrator.DropIndex(&MCPToolLog{}, "idx_mcp_logs_virtual_key_id"); err != nil {
					return err
				}
			}

			// Drop virtual_key_name column
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "virtual_key_name"); err != nil {
				return err
			}

			// Drop virtual_key_id column
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "virtual_key_id"); err != nil {
				return err
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding virtual key columns to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddRoutingEngineUsedColumn adds routing_engine_used when the plural column does not exist yet.
func migrationAddRoutingEngineUsedColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_routing_engine_used_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			// Only add the column if it doesn't exist
			if !migrator.HasColumn(&Log{}, "routing_engine_used") && !migrator.HasColumn(&Log{}, "routing_engines_used") {
				// Use raw SQL to avoid GORM struct field dependency
				if err := tx.Exec("ALTER TABLE logs ADD COLUMN routing_engine_used VARCHAR(255)").Error; err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "routing_engine_used"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding routing engine used column: %s", err.Error())
	}
	return nil
}

// migrationAddRoutingEnginesUsedColumn renames routing_engine_used to routing_engines_used or drops the legacy column.
func migrationAddRoutingEnginesUsedColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_routing_engines_used_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			hasOldColumn := migrator.HasColumn(&Log{}, "routing_engine_used")
			hasNewColumn := migrator.HasColumn(&Log{}, "routing_engines_used")

			if hasOldColumn && !hasNewColumn {
				// Rename old column to new if new doesn't exist yet
				if err := migrator.RenameColumn(&Log{}, "routing_engine_used", "routing_engines_used"); err != nil {
					return fmt.Errorf("failed to rename routing_engine_used to routing_engines_used: %w", err)
				}
			} else if hasOldColumn && hasNewColumn {
				// Both columns exist - drop the old one (new column is already in use)
				if err := dropColumnIfExists(tx, logger, &Log{}, "routing_engine_used"); err != nil {
					return fmt.Errorf("failed to drop old routing_engine_used column: %w", err)
				}
			}
			// If only new column exists, do nothing (already migrated)

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			hasNewColumn := migrator.HasColumn(&Log{}, "routing_engines_used")
			hasOldColumn := migrator.HasColumn(&Log{}, "routing_engine_used")

			if hasNewColumn && !hasOldColumn {
				// Rename new column back to old if old doesn't exist
				if err := migrator.RenameColumn(&Log{}, "routing_engines_used", "routing_engine_used"); err != nil {
					return fmt.Errorf("failed to rename routing_engines_used back to routing_engine_used: %w", err)
				}
			}
			// If old column was dropped, recreate it would be complex, so we skip

			return nil
		},
	}})

	return m.Migrate()
}

// migrationAddListModelsOutputColumn adds the list_models_output column to the logs table.
func migrationAddListModelsOutputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_list_models_output_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "list_models_output"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "list_models_output"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding list models output column: %s", err.Error())
	}
	return nil
}

// migrationAddRerankOutputColumn adds the rerank_output column to the logs table.
func migrationAddRerankOutputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_rerank_output_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "rerank_output"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "rerank_output"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding rerank output column: %s", err.Error())
	}
	return nil
}

// migrationAddRoutingEngineLogsColumn adds the routing_engine_logs column to the logs table.
func migrationAddRoutingEngineLogsColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_routing_engine_logs_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "routing_engine_logs"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "routing_engine_logs"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding routing engine logs column: %s", err.Error())
	}
	return nil
}

// migrationAddLargePayloadColumns adds is_large_payload_request and is_large_payload_response to the logs table.
func migrationAddLargePayloadColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_large_payload_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "is_large_payload_request"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "is_large_payload_response"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "is_large_payload_request"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "is_large_payload_response"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding large payload columns: %s", err.Error())
	}
	return nil
}

// migrationCreateAsyncJobsTable creates the async_jobs table and its indexes if missing.
func migrationCreateAsyncJobsTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "async_jobs_init"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			dbMigrator := tx.Migrator()
			if !dbMigrator.HasTable(&AsyncJob{}) {
				logger.Info("[logstore] %s: creating table AsyncJob", migrationName)
				if err := dbMigrator.CreateTable(&AsyncJob{}); err != nil {
					return err
				}
			}

			// Explicitly create indexes as declared in struct tags
			if !dbMigrator.HasIndex(&AsyncJob{}, "idx_async_jobs_status") {
				logger.Info("[logstore] %s: creating index idx_async_jobs_status on AsyncJob", migrationName)
				if err := dbMigrator.CreateIndex(&AsyncJob{}, "idx_async_jobs_status"); err != nil {
					return fmt.Errorf("failed to create index on status: %w", err)
				}
			}

			if !dbMigrator.HasIndex(&AsyncJob{}, "idx_async_jobs_vk_id") {
				logger.Info("[logstore] %s: creating index idx_async_jobs_vk_id on AsyncJob", migrationName)
				if err := dbMigrator.CreateIndex(&AsyncJob{}, "idx_async_jobs_vk_id"); err != nil {
					return fmt.Errorf("failed to create index on virtual_key_id: %w", err)
				}
			}

			if !dbMigrator.HasIndex(&AsyncJob{}, "idx_async_jobs_expires_at") {
				logger.Info("[logstore] %s: creating index idx_async_jobs_expires_at on AsyncJob", migrationName)
				if err := dbMigrator.CreateIndex(&AsyncJob{}, "idx_async_jobs_expires_at"); err != nil {
					return fmt.Errorf("failed to create index on expires_at: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			logger.Info("[logstore] %s: dropping table AsyncJob", migrationName)
			return tx.Migrator().DropTable(&AsyncJob{})
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while creating async_jobs table: %s", err.Error())
	}
	return nil
}

// migrationCreateWebhookDeliveriesTable creates the webhook_deliveries table
// and its indexes if missing.
func migrationCreateWebhookDeliveriesTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "webhook_deliveries_init"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			dbMigrator := tx.Migrator()
			if !dbMigrator.HasTable(&WebhookDelivery{}) {
				logger.Info("[logstore] %s: creating table WebhookDelivery", migrationName)
				if err := dbMigrator.CreateTable(&WebhookDelivery{}); err != nil {
					return err
				}
			}

			// Explicitly create indexes as declared in struct tags
			for _, index := range []string{
				"idx_webhook_deliveries_webhook_id",
				"idx_webhook_deliveries_endpoint_id",
				"idx_webhook_deliveries_created_at",
				"idx_webhook_deliveries_expires_at",
			} {
				if !dbMigrator.HasIndex(&WebhookDelivery{}, index) {
					logger.Info("[logstore] %s: creating index %s on WebhookDelivery", migrationName, index)
					if err := dbMigrator.CreateIndex(&WebhookDelivery{}, index); err != nil {
						return fmt.Errorf("failed to create index %s: %w", index, err)
					}
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			logger.Info("[logstore] %s: dropping table WebhookDelivery", migrationName)
			return tx.Migrator().DropTable(&WebhookDelivery{})
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while creating webhook_deliveries table: %s", err.Error())
	}
	return nil
}

// migrationAddWebhookEndpointIDColumn adds the webhook_endpoint_id column to
// the async_jobs table. It references the webhook endpoint to notify when a
// job reaches a terminal state.
func migrationAddWebhookEndpointIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "async_jobs_add_webhook_endpoint_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return addColumnIfNotExists(tx, logger, &AsyncJob{}, "webhook_endpoint_id")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return dropColumnIfExists(tx, logger, &AsyncJob{}, "webhook_endpoint_id")
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding webhook_endpoint_id column: %s", err.Error())
	}
	return nil
}

// migrationAddAsyncJobRequestIDColumn adds the request_id column to the
// async_jobs table: the inference request id the background execution runs
// under, which is also the id its LLM log row is keyed by.
func migrationAddAsyncJobRequestIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "async_jobs_add_request_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return addColumnIfNotExists(tx, logger, &AsyncJob{}, "request_id")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return dropColumnIfExists(tx, logger, &AsyncJob{}, "request_id")
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding request_id column: %s", err.Error())
	}
	return nil
}

// migrationAddWebhookDeliveryRequestIDColumn adds the request_id column to
// the webhook_deliveries table for databases created before the column
// existed; fresh databases get it from the table-create migration.
func migrationAddWebhookDeliveryRequestIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "webhook_deliveries_add_request_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return addColumnIfNotExists(tx, logger, &WebhookDelivery{}, "request_id")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return dropColumnIfExists(tx, logger, &WebhookDelivery{}, "request_id")
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding request_id column to webhook_deliveries: %s", err.Error())
	}
	return nil
}

// migrationAddWebhookDeliveryFilterIndexes creates the indexes backing the
// delivery-history filters (outcome, event, request_id, plus the composite
// endpoint_id+created_at used by the default page query) on databases that
// predate them.
//
// Postgres is deliberately skipped: there the same indexes are built
// post-startup and CONCURRENTLY by ensurePerformanceIndexes, so a rolling
// upgrade never blocks writes on this insert-heavy table.
func migrationAddWebhookDeliveryFilterIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	logger.Info("[logstore] starting migration %s", webhookDeliveryFilterIndexMigrationName)
	defer logger.Info("[logstore] finished migration %s", webhookDeliveryFilterIndexMigrationName)
	if err := webhookDeliveryFilterIndexMigration(ctx, db, logger).Migrate(); err != nil {
		return fmt.Errorf("error while adding webhook delivery filter indexes: %s", err.Error())
	}
	return nil
}

const webhookDeliveryFilterIndexMigrationName = "webhook_deliveries_add_filter_indexes_v1"

// webhookDeliveryFilterIndexNames are the indexes this migration owns on the
// dialects it applies to. On Postgres the same four are built post-startup and
// CONCURRENTLY by ensurePerformanceIndexes instead.
var webhookDeliveryFilterIndexNames = []string{
	"idx_webhook_deliveries_endpoint_created",
	"idx_webhook_deliveries_outcome",
	"idx_webhook_deliveries_event",
	"idx_webhook_deliveries_request_id",
}

// webhookDeliveryFilterIndexMigration builds the migration so both directions
// are reachable from a test — the rollback in particular, which must stay as
// Postgres-exempt as the forward direction.
func webhookDeliveryFilterIndexMigration(ctx context.Context, db *gorm.DB, logger schemas.Logger) *migrator.Gormigrate {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	indexes := webhookDeliveryFilterIndexNames
	return migrator.New(db, &opts, []*migrator.Migration{{
		ID: webhookDeliveryFilterIndexMigrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if skipWebhookDeliveryFilterIndexes(tx) {
				return nil
			}
			dbMigrator := tx.Migrator()
			if !dbMigrator.HasTable(&WebhookDelivery{}) {
				return nil
			}
			for _, index := range indexes {
				if dbMigrator.HasIndex(&WebhookDelivery{}, index) {
					continue
				}
				logger.Info("[logstore] %s: creating index %s on WebhookDelivery", webhookDeliveryFilterIndexMigrationName, index)
				if err := dbMigrator.CreateIndex(&WebhookDelivery{}, index); err != nil {
					return fmt.Errorf("failed to create index %s: %w", index, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			// Symmetric with Migrate: on Postgres this migration never created
			// these indexes, so it must not drop them either. They belong to
			// ensurePerformanceIndexes, which builds them CONCURRENTLY — a plain
			// DropIndex here would take an ACCESS EXCLUSIVE lock on
			// webhook_deliveries inside this transaction, blocking reads and
			// writes on an insert-heavy table.
			if skipWebhookDeliveryFilterIndexes(tx) {
				return nil
			}
			dbMigrator := tx.Migrator()
			for _, index := range indexes {
				if !dbMigrator.HasIndex(&WebhookDelivery{}, index) {
					continue
				}
				if err := dbMigrator.DropIndex(&WebhookDelivery{}, index); err != nil {
					return fmt.Errorf("failed to drop index %s: %w", index, err)
				}
			}
			return nil
		},
	}})
}

// skipWebhookDeliveryFilterIndexes reports whether this migration leaves the
// filter indexes alone on the given dialect. See the comment on
// migrationAddWebhookDeliveryFilterIndexes.
func skipWebhookDeliveryFilterIndexes(tx *gorm.DB) bool {
	return tx.Dialector.Name() == "postgres"
}

// migrationAddMetadataColumn adds the metadata JSON column to the logs table.
func migrationAddMetadataColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_metadata_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "metadata"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "metadata"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding metadata column: %s", err.Error())
	}
	return nil
}

// migrationAddMetadataColumnToMCPToolLogs adds the metadata column to the mcp_tool_logs table
func migrationAddMetadataColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_metadata_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "metadata"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "metadata"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding metadata column to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddRequestIDColumnToMCPToolLogs adds the request_id column to the mcp_tool_logs table.
// This stores the original context request ID separately from the primary key (which is now a UUID),
// enabling correct logging of parallel tool calls that share the same request ID.
func migrationAddRequestIDColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_request_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "request_id"); err != nil {
				return err
			}

			if tx.Dialector.Name() == "postgres" {
				if err := execBatchedGormMaintenanceUpdate(tx, "mcp request_id backfill", `
          WITH batch AS (
            SELECT ctid
            FROM mcp_tool_logs
            WHERE request_id IS NULL OR request_id = ''
            LIMIT ?
            FOR UPDATE SKIP LOCKED
          )
          UPDATE mcp_tool_logs
          SET request_id = id
          FROM batch
          WHERE mcp_tool_logs.ctid = batch.ctid
        `); err != nil {
					return err
				}
			} else {
				result := tx.Exec("UPDATE mcp_tool_logs SET request_id = id WHERE request_id IS NULL OR request_id = ''")
				if result.Error != nil {
					return fmt.Errorf("failed to backfill mcp request_id values: %w", result.Error)
				}
			}
			if tx.Dialector.Name() != "postgres" && !migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_request_id") {
				logger.Info("[logstore] %s: creating index idx_mcp_logs_request_id on MCPToolLog", migrationName)
				if err := migrator.CreateIndex(&MCPToolLog{}, "idx_mcp_logs_request_id"); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			if migrator.HasIndex(&MCPToolLog{}, "idx_mcp_logs_request_id") {
				logger.Info("[logstore] %s: dropping index idx_mcp_logs_request_id on MCPToolLog", migrationName)
				if err := migrator.DropIndex(&MCPToolLog{}, "idx_mcp_logs_request_id"); err != nil {
					return err
				}
			}
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "request_id"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding request_id column to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddHistogramCompositeIndexes adds a covering index that optimizes all 4 histogram queries.
// Without this, even though idx_logs_status_timestamp filters the WHERE clause correctly,
// SQLite must seek back to the main table to read aggregation columns (tokens, cost, model).
// With large rows (~800 KB of JSON per log entry), these main-table lookups dominate query time.
// A covering index includes all columns the histogram queries need, so SQLite resolves
// them entirely from the compact index B-tree (~100 bytes/entry) without touching the main table.
func migrationAddHistogramCompositeIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_histogram_composite_indexes"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			// Covering index for all 4 histogram queries with any combination of dashboard filters.
			//
			// Leading columns (status, timestamp) drive the range scan.
			// Filter columns (selected_key_id, virtual_key_id, etc.) let the DB evaluate
			// WHERE predicates directly from the index without main-table lookups.
			// Aggregation columns (model, cost, tokens) provide data for GROUP BY / SUM.
			//
			// Without these filter columns in the index, the DB must seek back to the
			// main table (~800 KB per row with JSON blobs) to check each filter,
			// turning a 17 ms query into a 35+ second one.
			if !migrator.HasIndex(&Log{}, "idx_logs_histogram_cover") {
				dialect := tx.Dialector.Name()

				var createSQL string
				switch dialect {
				case "mysql":
					// MySQL/MariaDB: InnoDB has a 3072-byte composite key limit.
					// With utf8mb4 each varchar(255) uses up to 1020 bytes, so use
					// prefix lengths (50 chars) to keep the total well under the limit.
					createSQL = `CREATE INDEX idx_logs_histogram_cover ON logs(
						status(50), timestamp,
						selected_key_id(50), virtual_key_id(50), routing_rule_id(50), provider(50), object_type(50),
						model(50), cost, prompt_tokens, completion_tokens, total_tokens
					)`
				default:
					// SQLite / PostgreSQL: no prefix-index limit concerns.
					createSQL = `CREATE INDEX IF NOT EXISTS idx_logs_histogram_cover ON logs(
						status, timestamp,
						selected_key_id, virtual_key_id, routing_rule_id, provider, object_type,
						model, cost, prompt_tokens, completion_tokens, total_tokens
					)`
				}

				if err := tx.Exec(createSQL).Error; err != nil {
					return fmt.Errorf("failed to create covering index for histograms: %w", err)
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()

			if migrator.HasIndex(&Log{}, "idx_logs_histogram_cover") {
				if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_histogram_cover").Error; err != nil {
					return fmt.Errorf("failed to drop index idx_logs_histogram_cover: %w", err)
				}
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding histogram covering index: %s", err.Error())
	}
	return nil
}

// migrationAddVideoColumns adds video generation, retrieval, download, list, and delete payload columns to the logs table.
func migrationAddVideoColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_video_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			videoColumns := []string{
				"video_generation_input",
				"video_generation_output",
				"video_retrieve_output",
				"video_download_output",
				"video_list_output",
				"video_delete_output",
			}

			for _, column := range videoColumns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}

			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			videoColumns := []string{
				"video_generation_input",
				"video_generation_output",
				"video_retrieve_output",
				"video_download_output",
				"video_list_output",
				"video_delete_output",
			}

			for _, column := range videoColumns {
				if err := dropColumnIfExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}

			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding video columns: %s", err.Error())
	}
	return nil
}

// migrationAddProviderHistogramIndex records the migration version for the provider histogram
// index. Actual index creation is deferred to ensurePerformanceIndexes (called post-startup
// in a background goroutine) because CREATE INDEX CONCURRENTLY cannot run inside a
// transaction and a regular CREATE INDEX takes an AccessExclusiveLock that blocks all
// reads/writes on large tables.
func migrationAddProviderHistogramIndex(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_provider_histogram_index"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			// No-op: actual index creation is handled by ensurePerformanceIndexes
			// to avoid blocking pod startup on large tables.
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_ts_provider_status").Error; err != nil {
				return fmt.Errorf("failed to drop index idx_logs_ts_provider_status: %w", err)
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding provider histogram index: %s", err.Error())
	}
	return nil
}

// migrationAddPassthroughRequestBodyColumn adds passthrough_request_body to the logs table.
func migrationAddPassthroughRequestBodyColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_passthrough_request_body_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "passthrough_request_body"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "passthrough_request_body"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding passthrough request body column: %s", err.Error())
	}
	return nil
}

// migrationAddPassthroughResponseBodyColumn adds passthrough_response_body to the logs table.
func migrationAddPassthroughResponseBodyColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_passthrough_response_body_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "passthrough_response_body"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "passthrough_response_body"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding passthrough response body column: %s", err.Error())
	}
	return nil
}

// migrationAddMetadataGINIndex adds a GIN index on the metadata column for Postgres
// to speed up jsonb ->> queries used for metadata filtering.
// For SQLite, this is a no-op since json_extract works without special indices.
func migrationAddMetadataGINIndex(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_metadata_gin_index_v3"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// UseTransaction must be false because CREATE INDEX CONCURRENTLY cannot
	// run inside a transaction. This avoids deadlocks during rolling upgrades
	// where old pods are still writing to the logs table.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_metadata_gin").Error; err != nil {
					return fmt.Errorf("failed to drop metadata GIN index: %w", err)
				}
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding metadata GIN index: %s", err.Error())
	}
	return nil
}

// migrationAddMultiTeamBusinessUnitGINIndexes registers the GIN indexes backing
// multi-team / multi-BU log filtering. Like migrationAddMetadataGINIndex, the
// build itself is deferred to ensureMultiTeamBusinessUnitGINIndexes (post-startup,
// background, CONCURRENTLY); this migration exists only to provide a rollback that
// drops the indexes. Postgres-only.
func migrationAddMultiTeamBusinessUnitGINIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_multi_team_bu_gin_indexes_v1"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_team_ids_gin").Error; err != nil {
					return fmt.Errorf("failed to drop team_ids GIN index: %w", err)
				}
				if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_business_unit_ids_gin").Error; err != nil {
					return fmt.Errorf("failed to drop business_unit_ids GIN index: %w", err)
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while registering multi team/BU GIN indexes: %s", err.Error())
	}
	return nil
}

// ensureMetadataGINIndex checks whether idx_logs_metadata_gin exists and is valid.
// If the index is missing or was left in an INVALID state by a previously interrupted
// CREATE INDEX CONCURRENTLY, it drops the remnant and rebuilds the index synchronously.
//
// This is intentionally separate from the migrationAddMetadataGINIndex migration so that
// the long-running CREATE INDEX CONCURRENTLY does not block pod startup. Callers that
// want non-blocking behaviour should invoke this in a goroutine (see postgres.go).
func ensureMetadataGINIndex(ctx context.Context, conn *sql.Conn) error {
	// pg_index.indisvalid is false when a CONCURRENTLY build was interrupted;
	// a missing index reads as not valid.
	indexValid, err := pgIndexValid(ctx, conn, "logs", "idx_logs_metadata_gin")
	if err != nil {
		return err
	}

	if indexValid {
		if err := cleanupInvalidLogMetadata(ctx, conn); err != nil {
			return err
		}
		return nil
	}

	// Drop any INVALID remnant left by a prior interrupted CONCURRENTLY build.
	if err := pgDropIndexConcurrently(ctx, conn, "idx_logs_metadata_gin"); err != nil {
		return err
	}

	// Boost memory available for the sort phase so PostgreSQL needs fewer merge
	// passes. Non-fatal: a lower maintenance_work_mem just means a slower build.
	_, _ = conn.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")

	// Allow parallel workers for the index build (supported since PG 11).
	// Non-fatal: falls back to a single worker on older versions.
	_, _ = conn.ExecContext(ctx, "SET max_parallel_maintenance_workers = 4")

	// Defensively clean up invalid metadata values before building the index.
	// This runs in small autocommitted batches to avoid one massive row-lock/WAL event.
	if err := cleanupInvalidLogMetadata(ctx, conn); err != nil {
		return err
	}

	// CONCURRENTLY takes only a ShareUpdateExclusiveLock, which is compatible with
	// RowExclusiveLock (INSERT/UPDATE/DELETE), so concurrent writes from other pods
	// are not blocked during the build.
	//
	// jsonb_path_ops stores one hash per JSON path rather than indexing every key
	// and value separately, making the index ~3x smaller and faster to build.
	// It supports the @> containment operator used by all metadata filter queries.
	//
	// The partial predicate (WHERE metadata IS NOT NULL AND metadata IS JSON OBJECT) skips NULL and non-object rows,
	// further reducing build time and index size. Queries that filter on metadata
	// always include an IS NOT NULL guard (rdb.go) so the planner will use this index.
	if _, err := conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_metadata_gin ON logs USING gin ((metadata::jsonb) jsonb_path_ops) WHERE metadata IS NOT NULL AND metadata IS JSON OBJECT"); err != nil {
		return fmt.Errorf("failed to create metadata GIN index: %w", err)
	}
	return nil
}

// invalidMetadataCleanupJobID and cachedReadTokensBackfillJobID are the
// migrations-ledger ids that record the one-time background data jobs as done.
// They are not migration steps (the background goroutine runs the jobs after
// startup), so they never appear in logstoreMigrationSteps; the ledger is only
// where their completion is remembered across boots.
const (
	invalidMetadataCleanupJobID   = "logs_bg_invalid_metadata_cleanup_v1"
	cachedReadTokensBackfillJobID = "logs_bg_cached_read_tokens_backfill_v1"
)

// maintenanceWindow is the timestamp span one keyset maintenance statement
// covers. Each statement walks one hour of the timestamp index, so no single
// UPDATE touches more than an hour of traffic and no statement rescans rows an
// earlier one already passed.
const maintenanceWindow = time.Hour

// cleanupInvalidLogMetadata nulls metadata values that are not JSON objects so
// the metadata GIN index and the jsonb filters never see them. It runs once:
// completion is recorded in the migrations ledger and later boots skip the scan.
func cleanupInvalidLogMetadata(ctx context.Context, conn *sql.Conn) error {
	return runBackgroundJobOnce(ctx, conn, invalidMetadataCleanupJobID, func() error {
		return execWindowedMaintenanceUpdate(ctx, conn, "invalid metadata cleanup", `
			UPDATE logs
			SET metadata = NULL
			WHERE timestamp >= $1 AND timestamp < $2
			  AND metadata IS NOT NULL
			  AND metadata IS NOT JSON OBJECT
		`)
	})
}

// runBackgroundJobOnce runs job unless id is already recorded in the
// migrations ledger, and records id after job succeeds. A failed ledger read
// runs the job anyway (the jobs are idempotent), and a failed ledger write only
// means the next boot repeats the job, so neither blocks the index builds that
// follow.
func runBackgroundJobOnce(ctx context.Context, conn *sql.Conn, id string, job func() error) error {
	var recorded int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM migrations WHERE id = $1", id).Scan(&recorded); err == nil && recorded > 0 {
		return nil
	}
	if err := job(); err != nil {
		return err
	}
	recordBackgroundJob(ctx, conn, id)
	return nil
}

// recordBackgroundJob writes id to the migrations ledger with the same
// sequence/applied_at/status shape the migrator writes. A ledger created
// before those columns existed only has id, so that insert is the fallback.
func recordBackgroundJob(ctx context.Context, conn *sql.Conn, id string) {
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO migrations (id, sequence, applied_at, status)
		SELECT $1, COALESCE(MAX(sequence), 0) + 1, NOW(), 'success' FROM migrations
		ON CONFLICT (id) DO NOTHING
	`, id); err == nil {
		return
	}
	_, _ = conn.ExecContext(ctx, "INSERT INTO migrations (id) VALUES ($1) ON CONFLICT (id) DO NOTHING", id)
}

// execWindowedMaintenanceUpdate runs query once per maintenanceWindow from the
// oldest to the newest logs timestamp. query must take the window as $1
// (inclusive) and $2 (exclusive) on timestamp, so each statement is an index
// range scan. This replaces restart-from-the-start ctid batching, which
// rescanned every already-clean row on each batch.
func execWindowedMaintenanceUpdate(ctx context.Context, conn *sql.Conn, label string, query string) error {
	var minTS, maxTS sql.NullTime
	if err := conn.QueryRowContext(ctx, "SELECT MIN(timestamp), MAX(timestamp) FROM logs").Scan(&minTS, &maxTS); err != nil {
		return fmt.Errorf("failed to read %s range: %w", label, err)
	}
	if !minTS.Valid || !maxTS.Valid {
		return nil
	}
	for start := minTS.Time.Truncate(maintenanceWindow); !start.After(maxTS.Time); start = start.Add(maintenanceWindow) {
		if _, err := conn.ExecContext(ctx, query, start, start.Add(maintenanceWindow)); err != nil {
			return fmt.Errorf("failed to run %s window starting %s: %w", label, start.Format(time.RFC3339), err)
		}
	}
	return nil
}

// ensureArrayGINIndex builds a partial jsonb_path_ops GIN index on a JSON-array
// text column (e.g. team_ids) so `column::jsonb @> '[...]'` containment filters
// are indexed. Mirrors ensureMetadataGINIndex's lifecycle: tolerates an INVALID
// remnant from an interrupted build and builds CONCURRENTLY so writers are not
// blocked. No data cleanup is needed — the log writer only ever stores a valid
// JSON array or NULL in these columns. indexName/column are internal constants
// (not user input), so identifier interpolation is safe. Postgres-only.
func ensureArrayGINIndex(ctx context.Context, conn *sql.Conn, indexName, column string) error {
	indexValid, err := pgIndexValid(ctx, conn, "logs", indexName)
	if err != nil {
		return err
	}
	if indexValid {
		return nil
	}

	// Drop any INVALID remnant left by a prior interrupted CONCURRENTLY build.
	if err := pgDropIndexConcurrently(ctx, conn, indexName); err != nil {
		return err
	}

	// Non-fatal tuning to speed up the build.
	_, _ = conn.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")
	_, _ = conn.ExecContext(ctx, "SET max_parallel_maintenance_workers = 4")

	// jsonb_path_ops supports @> (containment) and is ~3x smaller than the default
	// opclass. The partial predicate matches the IS JSON ARRAY guard the filter
	// query adds (rdb.go), so the planner uses this index.
	stmt := fmt.Sprintf(
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON logs USING gin ((%s::jsonb) jsonb_path_ops) WHERE %s IS NOT NULL AND %s IS JSON ARRAY",
		indexName, column, column, column,
	)
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("failed to create GIN index %s: %w", indexName, err)
	}
	return nil
}

// ensureMultiTeamBusinessUnitGINIndexes builds the GIN indexes backing multi-team
// and multi-BU log filtering (team_ids / business_unit_ids).
func ensureMultiTeamBusinessUnitGINIndexes(ctx context.Context, conn *sql.Conn) error {
	if err := ensureArrayGINIndex(ctx, conn, "idx_logs_team_ids_gin", "team_ids"); err != nil {
		return err
	}
	if err := ensureArrayGINIndex(ctx, conn, "idx_logs_business_unit_ids_gin", "business_unit_ids"); err != nil {
		return err
	}
	return ensureArrayGINIndex(ctx, conn, "idx_logs_customer_ids_gin", "customer_ids")
}

// migrationAddDashboardEnhancements adds cached_read_tokens column to logs table.
// The expensive backfill, covering index rebuild, and MCP index creation are deferred
// to ensureDashboardEnhancements (called post-startup in a background goroutine) so
// they do not block pod startup on large tables.
func migrationAddDashboardEnhancements(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_dashboard_enhancements"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			if err := addColumnIfNotExists(tx, logger, &Log{}, "CachedReadTokens"); err != nil {
				return fmt.Errorf("failed to add cached_read_tokens column: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			if err := dropColumnIfExists(tx, logger, &Log{}, "cached_read_tokens"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running dashboard enhancements migration: %s", err.Error())
	}
	return nil
}

// ensureDashboardEnhancements performs the expensive dashboard migration work that was
// deferred from migrationAddDashboardEnhancements: backfilling cached_read_tokens from
// the token_usage JSON, rebuilding the histogram covering index to include the new column,
// and creating the MCP histogram covering index.
//
// This is intentionally separate so that the long-running UPDATE and index rebuild do not
// block pod startup. Callers that want non-blocking behaviour should invoke this in a
// goroutine (see postgres.go). All operations are idempotent and safe to re-run.
func ensureDashboardEnhancements(ctx context.Context, conn *sql.Conn) error {
	// Backfill cached_read_tokens from token_usage JSON.
	// The extra `AND cached_read_tokens = 0` plus `AND COALESCE(...) > 0` makes
	// re-runs cheap: rows already backfilled have non-zero values (skipped),
	// and rows with genuinely zero cached tokens are also skipped (correct as-is).
	if err := backfillCachedReadTokens(ctx, conn); err != nil {
		return err
	}

	// Rebuild histogram covering index with cached_read_tokens included,
	// but only if missing or invalid (skip if already healthy).
	logsIndexValid, err := pgIndexValid(ctx, conn, "logs", "idx_logs_histogram_cover")
	if err != nil {
		return err
	}
	if !logsIndexValid {
		if err := pgDropIndexConcurrently(ctx, conn, "idx_logs_histogram_cover"); err != nil {
			return err
		}
		createLogsIndexSQL := `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_histogram_cover ON logs(
			status, timestamp,
			selected_key_id, virtual_key_id, routing_rule_id, provider, object_type,
			model, cost, prompt_tokens, completion_tokens, total_tokens, cached_read_tokens
		)`
		if _, err := conn.ExecContext(ctx, createLogsIndexSQL); err != nil {
			return fmt.Errorf("failed to create updated covering index: %w", err)
		}
	}

	// Create MCP histogram covering index if missing or invalid.
	mcpIndexValid, err := pgIndexValid(ctx, conn, "mcp_tool_logs", "idx_mcp_logs_histogram_cover")
	if err != nil {
		return err
	}
	if !mcpIndexValid {
		if err := pgDropIndexConcurrently(ctx, conn, "idx_mcp_logs_histogram_cover"); err != nil {
			return err
		}
		createMCPIndexSQL := `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_histogram_cover ON mcp_tool_logs(
			status, timestamp, tool_name, server_label, virtual_key_id, cost
		)`
		if _, err := conn.ExecContext(ctx, createMCPIndexSQL); err != nil {
			return fmt.Errorf("failed to create MCP histogram covering index: %w", err)
		}
	}

	return nil
}

// backfillCachedReadTokens copies cached_read_tokens out of token_usage for rows
// written before the column existed. It runs once: completion is recorded in
// the migrations ledger and later boots skip the scan. New rows are written with
// the column set, so nothing needs it afterwards.
func backfillCachedReadTokens(ctx context.Context, conn *sql.Conn) error {
	return runBackgroundJobOnce(ctx, conn, cachedReadTokensBackfillJobID, func() error {
		return execWindowedMaintenanceUpdate(ctx, conn, "cached_read_tokens backfill", `
			UPDATE logs
			SET cached_read_tokens = (token_usage::jsonb->'prompt_tokens_details'->>'cached_read_tokens')::int
			WHERE timestamp >= $1 AND timestamp < $2
			  AND cached_read_tokens = 0
			  AND token_usage IS NOT NULL
			  AND token_usage != ''
			  AND token_usage != 'null'
			  AND token_usage ~ '^\s*\{.*\}\s*$'
			  AND COALESCE((token_usage::jsonb->'prompt_tokens_details'->>'cached_read_tokens')::int, 0) > 0
		`)
	})
}

// execBatchedGormMaintenanceUpdate repeats a LIMIT-$1 maintenance update inside a
// migration until a batch affects no rows.
func execBatchedGormMaintenanceUpdate(tx *gorm.DB, label string, query string) error {
	for {
		result := tx.Exec(query, maintenanceUpdateBatchSize)
		if result.Error != nil {
			return fmt.Errorf("failed to run %s batch: %w", label, result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
	}
}

// migrationAddLogsAndDashboardPerformanceIndexes records the migration version for the performance
// indexes. Actual index creation is deferred to ensurePerformanceIndexes (called
// post-startup in a background goroutine) because CREATE INDEX CONCURRENTLY cannot
// run inside a transaction.
func migrationAddLogsAndDashboardPerformanceIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_and_dashboard_performance_indexes"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			// No-op: actual index creation is handled by ensurePerformanceIndexes
			// to avoid blocking pod startup.
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			for _, indexName := range []string{
				"idx_logs_content_summary_fts",
				"idx_mcp_logs_arguments_fts",
				"idx_mcp_logs_result_fts",
				"idx_logs_routing_engines_arr",
				"idx_mcp_logs_timestamp",
			} {
				if err := tx.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + indexName).Error; err != nil {
					return fmt.Errorf("failed to drop performance index %s: %w", indexName, err)
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error recording performance gin indexes migration: %w", err)
	}
	return nil
}

// performanceIndexDef is the table name, index name, and CREATE INDEX SQL for one Postgres index.
type performanceIndexDef struct {
	table string
	name  string
	sql   string
}

// ftsInputCharLimit is the maximum number of characters fed to to_tsvector via left().
// It must be low enough that even worst-case multi-byte / high-lexeme content keeps
// the tsvector output under Postgres's 1,048,575-byte hard limit. The same constant
// must be used in both the index expression and the query predicate so the planner
// recognises the expression match and uses the GIN index.
const ftsInputCharLimit = 250000

// performanceIndexes is the set of full-text and GIN indexes built by ensurePerformanceIndexes.
// Each statement uses CREATE INDEX CONCURRENTLY to avoid blocking writes.
var performanceIndexes = []performanceIndexDef{
	{
		table: "logs",
		name:  "idx_logs_latency",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_latency ON logs(latency)",
	},
	{
		table: "logs",
		name:  "idx_logs_total_tokens",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_total_tokens ON logs(total_tokens)",
	},
	{
		table: "logs",
		name:  "idx_logs_timestamp",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_timestamp ON logs(timestamp)",
	},
	{
		table: "logs",
		name:  "idx_logs_status",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_status ON logs(status)",
	},
	{
		table: "logs",
		name:  "idx_logs_created_at",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_created_at ON logs(created_at)",
	},
	{
		table: "logs",
		name:  "idx_logs_provider",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_provider ON logs(provider)",
	},
	{
		table: "logs",
		name:  "idx_logs_model",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_model ON logs(model)",
	},
	{
		table: "logs",
		name:  "idx_logs_object_type",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_object_type ON logs(object_type)",
	},
	{
		table: "logs",
		name:  "idx_logs_cost",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_cost ON logs(cost)",
	},
	// The logs list sorts cost and latency DESC NULLS LAST so requests with no
	// value trail the ones that have it. A plain btree only yields ASC NULLS LAST
	// or DESC NULLS FIRST, so without these the DESC sort seq-scans every row
	// that survives the WHERE clause. ASC NULLS LAST is served by idx_logs_cost
	// and idx_logs_latency. id DESC covers the tiebreak in searchLogs' ORDER BY.
	// Not partial: the query keeps NULL rows, so a partial index is unusable.
	{
		table: "logs",
		name:  "idx_logs_cost_desc_nulls_last",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_cost_desc_nulls_last ON logs(cost DESC NULLS LAST, id DESC)",
	},
	{
		table: "logs",
		name:  "idx_logs_latency_desc_nulls_last",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_latency_desc_nulls_last ON logs(latency DESC NULLS LAST, id DESC)",
	},
	{
		table: "logs",
		name:  "idx_logs_status_timestamp",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_status_timestamp ON logs(status, timestamp)",
	},
	{
		table: "logs",
		name:  "idx_logs_status_created_at",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_status_created_at ON logs(status, created_at)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_llm_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_llm_request_id ON mcp_tool_logs(llm_request_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_tool_name",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_tool_name ON mcp_tool_logs(tool_name)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_server_label",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_server_label ON mcp_tool_logs(server_label)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_latency",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_latency ON mcp_tool_logs(latency)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_status",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_status ON mcp_tool_logs(status)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_cost",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_cost ON mcp_tool_logs(cost)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_request_id ON mcp_tool_logs(request_id)",
	},
	{
		table: "logs",
		name:  "idx_logs_content_summary_fts",
		// left() caps input characters to stay within to_tsvector's 1MB output limit.
		// Use ftsInputCharLimit: even worst-case UTF-8 / high-lexeme content stays
		// well under the 1,048,575-byte tsvector limit.
		sql: fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_content_summary_fts ON logs USING GIN (to_tsvector('simple', left(content_summary, %d))) WHERE content_summary IS NOT NULL", ftsInputCharLimit),
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_arguments_fts",
		sql:   fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_arguments_fts ON mcp_tool_logs USING GIN (to_tsvector('simple', left(arguments, %d))) WHERE arguments IS NOT NULL", ftsInputCharLimit),
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_result_fts",
		sql:   fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_result_fts ON mcp_tool_logs USING GIN (to_tsvector('simple', left(result, %d))) WHERE result IS NOT NULL", ftsInputCharLimit),
	},
	{
		table: "logs",
		name:  "idx_logs_routing_engines_arr",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_routing_engines_arr ON logs USING GIN (string_to_array(routing_engines_used, ',')) WHERE routing_engines_used IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_tool_call_names_arr",
		// Backs the tool_call_names filter's array-overlap predicate; partial so
		// the (dominant) rows that called no tools stay out of the index.
		sql: "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_tool_call_names_arr ON logs USING GIN (string_to_array(tool_call_names, ',')) WHERE tool_call_names IS NOT NULL",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_timestamp",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_timestamp ON mcp_tool_logs (timestamp)",
	},
	{
		table: "logs",
		name:  "idx_logs_ts_provider_status",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_ts_provider_status ON logs(timestamp, provider, status)",
	},
	{
		table: "logs",
		name:  "idx_logs_alias",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_alias ON logs(alias)",
	},
	{
		table: "logs",
		name:  "idx_logs_canonical_model_name",
		// Filtering by model matches either `model` or `canonical_model_name`
		// (see applyFilters). This single-column index lets Postgres BitmapOr it
		// with idx_logs_model instead of scanning the whole table for the OR branch.
		sql: "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_canonical_model_name ON logs(canonical_model_name) WHERE canonical_model_name IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_parent_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_parent_request_id ON logs(parent_request_id) WHERE parent_request_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_status_parent_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_status_parent_request_id ON logs(status, parent_request_id) WHERE parent_request_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_stop_reason",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_stop_reason ON logs(stop_reason)",
	},
	{
		table: "logs",
		name:  "idx_logs_complexity_tier",
		// Partial: only requests routed through a complexity_tier rule carry a tier,
		// so the index skips the (dominant) NULL rows.
		sql: "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_complexity_tier ON logs(complexity_tier) WHERE complexity_tier IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_complexity_mechanism",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_complexity_mechanism ON logs(complexity_mechanism) WHERE complexity_mechanism IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_session_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_session_id ON logs(session_id) WHERE session_id IS NOT NULL",
	},
	{
		table: "logs",
		// Session grouping keeps each session's earliest chain root, which probes
		// a session's peers in timestamp order.
		name: "idx_logs_session_id_timestamp",
		sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_session_id_timestamp ON logs(session_id, timestamp) WHERE session_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_agent_correlation_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_agent_correlation_id ON logs(agent_correlation_id) WHERE agent_correlation_id IS NOT NULL",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_session_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_session_id ON mcp_tool_logs(session_id) WHERE session_id IS NOT NULL",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_agent_correlation_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_agent_correlation_id ON mcp_tool_logs(agent_correlation_id) WHERE agent_correlation_id IS NOT NULL",
	},
	{
		table: "agent_logs",
		name:  "idx_agent_logs_caller_correlation_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_logs_caller_correlation_id ON agent_logs(caller_correlation_id) WHERE caller_correlation_id IS NOT NULL",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_round_trip_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_round_trip_id ON mcp_tool_logs(round_trip_id) WHERE round_trip_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_trace_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_trace_id ON logs(trace_id) WHERE trace_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_provider_response_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_provider_response_id ON logs(provider_response_id) WHERE provider_response_id IS NOT NULL",
	},
	{
		table: "trace_spans",
		name:  "idx_trace_spans_row_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_trace_spans_row_id ON trace_spans(row_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_trace_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_trace_id ON mcp_tool_logs(trace_id) WHERE trace_id IS NOT NULL",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_customer_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_customer_id ON mcp_tool_logs(customer_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_business_unit_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_business_unit_id ON mcp_tool_logs(business_unit_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_device_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_device_id ON mcp_tool_logs(device_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_source",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_source ON mcp_tool_logs(source)",
	},
	{
		table: "logs",
		name:  "idx_logs_user_agent",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_user_agent ON logs(user_agent)",
	},
	{
		table: "logs",
		name:  "idx_logs_app",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_app ON logs(app)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_user_agent",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_user_agent ON mcp_tool_logs(user_agent)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_app",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_app ON mcp_tool_logs(app)",
	},
	{
		table: "logs",
		name:  "idx_logs_cluster_node_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_cluster_node_id ON logs(cluster_node_id, timestamp) WHERE cluster_node_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_cluster_node_usage",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_cluster_node_usage ON logs(cluster_node_id, status, timestamp, id) WHERE cluster_node_id IS NOT NULL",
	},
	{
		table: "logs",
		name:  "idx_logs_cluster_node_inc_usage",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_cluster_node_inc_usage ON logs(cluster_node_id, status, inc_number) WHERE cluster_node_id IS NOT NULL AND inc_number IS NOT NULL",
	},
	// Webhook delivery history filtering (see WebhookDeliverySearchFilters).
	// The composite backs the default endpoint-scoped, newest-first page query;
	// the rest back the sidebar filters.
	{
		table: "webhook_deliveries",
		name:  "idx_webhook_deliveries_endpoint_created",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_webhook_deliveries_endpoint_created ON webhook_deliveries(endpoint_id, created_at DESC)",
	},
	{
		table: "webhook_deliveries",
		name:  "idx_webhook_deliveries_outcome",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_webhook_deliveries_outcome ON webhook_deliveries(outcome)",
	},
	{
		table: "webhook_deliveries",
		name:  "idx_webhook_deliveries_event",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_webhook_deliveries_event ON webhook_deliveries(event)",
	},
	{
		table: "webhook_deliveries",
		name:  "idx_webhook_deliveries_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_webhook_deliveries_request_id ON webhook_deliveries(request_id)",
	},
	{
		table: "mcp_tool_logs",
		name:  "idx_mcp_logs_project_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcp_logs_project_id ON mcp_tool_logs(project_id)",
	},
	{
		// relay_logs_add_session_id adds only the column on Postgres; see that migration.
		table: "relay_logs",
		name:  "idx_relay_logs_session_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_relay_logs_session_id ON relay_logs(session_id) WHERE session_id IS NOT NULL",
	},
	{
		// Content search on relay rows, as idx_mcp_logs_arguments_fts / idx_mcp_logs_result_fts.
		table: "relay_logs",
		name:  "idx_relay_logs_request_body_fts",
		sql:   fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_relay_logs_request_body_fts ON relay_logs USING GIN (to_tsvector('simple', left(request_body, %d))) WHERE request_body IS NOT NULL", ftsInputCharLimit),
	},
	{
		table: "relay_logs",
		name:  "idx_relay_logs_response_body_fts",
		sql:   fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_relay_logs_response_body_fts ON relay_logs USING GIN (to_tsvector('simple', left(response_body, %d))) WHERE response_body IS NOT NULL", ftsInputCharLimit),
	},
	{
		// relay_logs_add_correlation_columns adds only the columns on Postgres; see that migration.
		table: "relay_logs",
		name:  "idx_relay_logs_parent_request_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_relay_logs_parent_request_id ON relay_logs(parent_request_id) WHERE parent_request_id IS NOT NULL",
	},
	{
		table: "relay_logs",
		name:  "idx_relay_logs_agent_correlation_id",
		sql:   "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_relay_logs_agent_correlation_id ON relay_logs(agent_correlation_id) WHERE agent_correlation_id IS NOT NULL",
	},
}

// ensurePerformanceIndexes checks whether each performance GIN index exists and is
// valid. If an index is missing or was left in an INVALID state by a previously
// interrupted CREATE INDEX CONCURRENTLY, it drops the remnant and rebuilds.
//
// This is intentionally separate from migrationAddPerformanceGINIndexes so that the
// long-running CREATE INDEX CONCURRENTLY does not block pod startup. Callers that
// want non-blocking behaviour should invoke this in a goroutine (see postgres.go).
func ensurePerformanceIndexes(ctx context.Context, conn *sql.Conn, logger schemas.Logger) error {
	// Boost memory for sort phase during index builds.
	_, _ = conn.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")
	_, _ = conn.ExecContext(ctx, "SET max_parallel_maintenance_workers = 4")

	for _, idx := range performanceIndexes {
		// Check if the index exists and is valid.
		indexValid, err := pgIndexValid(ctx, conn, idx.table, idx.name)
		if err != nil {
			return err
		}
		if indexValid {
			continue
		}

		logger.Info("[logstore] building performance index %s on %s", idx.name, idx.table)

		// Drop any INVALID remnant left by a prior interrupted CONCURRENTLY build.
		if err := pgDropIndexConcurrently(ctx, conn, idx.name); err != nil {
			return err
		}

		// Create the index concurrently (does not block writes).
		if _, err := conn.ExecContext(ctx, idx.sql); err != nil {
			return fmt.Errorf("failed to create index %s: %w", idx.name, err)
		}
		logger.Info("[logstore] built performance index %s on %s", idx.name, idx.table)
	}

	return nil
}

// ownerTimestampIndexDef is one (owner, timestamp) composite index and the
// single-column owner index it replaces.
type ownerTimestampIndexDef struct {
	table    string
	name     string
	column   string
	replaces string
	// where, when set, makes the composite partial, as its struct tag does.
	where string
}

// createSQL returns the CONCURRENTLY build statement for the composite.
func (d ownerTimestampIndexDef) createSQL() string {
	stmt := fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s(%s, timestamp)", d.name, d.table, d.column)
	if d.where != "" {
		stmt += " WHERE " + d.where
	}
	return stmt
}

// ownerTimestampIndexes back the logs and MCP lists filtered by virtual key,
// user or team and ordered by timestamp DESC with a LIMIT. A composite leading
// on the owner column serves every equality lookup the single-column index
// served, so the single-column index is dropped once the composite is valid.
// The struct tags on Log and MCPToolLog define the same names, so fresh
// installs build them with the table.
var ownerTimestampIndexes = []ownerTimestampIndexDef{
	{table: "logs", name: "idx_logs_vk_ts", column: "virtual_key_id", replaces: "idx_logs_virtual_key_id"},
	{table: "logs", name: "idx_logs_user_ts", column: "user_id", replaces: "idx_logs_user_id"},
	{table: "logs", name: "idx_logs_team_ts", column: "team_id", replaces: "idx_logs_team_id"},
	{table: "mcp_tool_logs", name: "idx_mcp_logs_vk_ts", column: "virtual_key_id", replaces: "idx_mcp_logs_virtual_key_id"},
	{table: "mcp_tool_logs", name: "idx_mcp_logs_user_ts", column: "user_id", replaces: "idx_mcp_logs_user_id"},
	{table: "mcp_tool_logs", name: "idx_mcp_logs_team_ts", column: "team_id", replaces: "idx_mcp_logs_team_id"},
}

// rankingNameTimestampIndexes back the ranking name fallback: for each ranked id
// the view could not name, the latest logged name is one backward walk of the
// (id, timestamp) composite that stops at the first row carrying a name. Like
// ownerTimestampIndexes, each replaces the single-column index on its id.
var rankingNameTimestampIndexes = []ownerTimestampIndexDef{
	{table: "logs", name: "idx_logs_selected_key_ts", column: "selected_key_id", replaces: "idx_logs_selected_key_id"},
	{table: "logs", name: "idx_logs_routing_rule_ts", column: "routing_rule_id", replaces: "idx_logs_routing_rule_id"},
	{table: "logs", name: "idx_logs_customer_ts", column: "customer_id", replaces: "idx_logs_customer_id"},
	{table: "logs", name: "idx_logs_business_unit_ts", column: "business_unit_id", replaces: "idx_logs_business_unit_id"},
	{table: "logs", name: "idx_logs_project_ts", column: "project_id", replaces: "idx_logs_project_id"},
}

// modelRouterTimestampIndexes back the logs filtered and ranked by model router: a
// (model_router_id, timestamp) composite over the rows a router took, partial like the
// single-column index it replaces, since most requests are taken by no router. It came
// after logs_add_ranking_name_timestamp_indexes, which a database from before that step
// runs before model_router_id exists, so it is built by a step of its own.
var modelRouterTimestampIndexes = []ownerTimestampIndexDef{
	{table: "logs", name: "idx_logs_model_router_ts", column: "model_router_id", replaces: "idx_logs_model_router_id", where: "model_router_id IS NOT NULL"},
}

// pgIndexValid reports whether the named index on table exists and is valid in
// the connection's current schema. An interrupted CREATE INDEX CONCURRENTLY
// leaves the index present but invalid. A same-named table and index in another
// schema must not count, or the builder would skip the build and then drop this
// schema's replaced index with no replacement.
func pgIndexValid(ctx context.Context, conn *sql.Conn, table, name string) (bool, error) {
	var valid bool
	err := conn.QueryRowContext(ctx, `
		SELECT COALESCE(bool_and(pi.indisvalid), false)
		FROM pg_class pc
		JOIN pg_index pi ON pi.indrelid = pc.oid
		JOIN pg_class ic ON ic.oid = pi.indexrelid
		WHERE pc.relnamespace = to_regnamespace(current_schema())
		  AND pc.relname = $1
		  AND ic.relname = $2
	`, table, name).Scan(&valid)
	if err != nil {
		return false, fmt.Errorf("failed to check index %s validity: %w", name, err)
	}
	return valid, nil
}

// pgDropIndexConcurrently drops an INVALID remnant left by an interrupted
// CREATE INDEX CONCURRENTLY, so the build that follows starts clean. The name is
// qualified with the current schema, the one pgIndexValid checks: unqualified,
// a missing index here would resolve to a same-named index in a later
// search_path schema and drop that one instead.
//
// A build another backend is still running also reads as INVALID (see
// pgWaitForIndexBuild), so it waits for that build first and skips the drop
// when the build finished valid; every caller rebuilds with IF NOT EXISTS,
// which then keeps it.
func pgDropIndexConcurrently(ctx context.Context, conn *sql.Conn, name string) error {
	qualified, err := pgQualifiedIndex(ctx, conn, name)
	if err != nil {
		return err
	}
	waited, err := pgWaitForIndexBuild(ctx, conn, qualified)
	if err != nil {
		return err
	}
	if waited {
		var valid bool
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE((SELECT indisvalid FROM pg_index
			WHERE indexrelid = to_regclass($1)), false)`, qualified).Scan(&valid); err != nil {
			return fmt.Errorf("failed to check index %s validity: %w", qualified, err)
		}
		if valid {
			return nil
		}
	}
	if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+qualified); err != nil {
		return fmt.Errorf("failed to drop invalid index %s: %w", qualified, err)
	}
	return nil
}

// concurrentIndexBuildPollInterval is how often pgWaitForIndexBuild re-checks a
// concurrent build that another backend is still running.
const concurrentIndexBuildPollInterval = 2 * time.Second

// pgRowQuerier is the QueryRowContext of a *sql.Conn or a gorm ConnPool.
type pgRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// pgWaitForIndexBuild blocks while a backend is still running CREATE INDEX
// CONCURRENTLY (or REINDEX CONCURRENTLY) for index, and reports whether it waited.
//
// An index under a concurrent build reads indisvalid=false, the same as the
// leftover of an interrupted build, and that build can outlive the pod that
// started it: when a pod is killed, Postgres ends its idle advisory-lock session
// at once but keeps the busy build running until it next touches the socket. The
// next pod then holds the migration lock and sees what looks like a leftover.
// Dropping it blocks behind the live build and then fails one side with "tuple
// concurrently updated". Callers that drop an INVALID index call this first and
// re-check validity when it waited.
//
// Postgres hides index_relid in pg_stat_progress_create_index for backends of
// another role unless the caller has pg_read_all_stats. Bifrost nodes share one
// role; a hidden build reads as "not building" and keeps the drop-and-rebuild path.
func pgWaitForIndexBuild(ctx context.Context, q pgRowQuerier, index string) (bool, error) {
	for waited := false; ; waited = true {
		var building bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index
			WHERE index_relid = to_regclass($1))`, index).Scan(&building); err != nil {
			return waited, fmt.Errorf("failed to check concurrent build of %s: %w", index, err)
		}
		if !building {
			return waited, nil
		}
		select {
		case <-ctx.Done():
			return waited, fmt.Errorf("wait for concurrent build of %s: %w", index, ctx.Err())
		case <-time.After(concurrentIndexBuildPollInterval):
		}
	}
}

// pgQualifiedIndex returns name qualified with the connection's current schema,
// so DROP INDEX never resolves to a same-named index in another schema.
func pgQualifiedIndex(ctx context.Context, conn *sql.Conn, name string) (string, error) {
	var schema string
	if err := conn.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return "", fmt.Errorf("failed to read current schema: %w", err)
	}
	return pgx.Identifier{schema, name}.Sanitize(), nil
}

// ensureOwnerTimestampIndexes builds each (owner, timestamp) composite with
// CREATE INDEX CONCURRENTLY, dropping an INVALID leftover first, and then drops
// the single-column index it replaces with DROP INDEX CONCURRENTLY. The drop
// happens only after the composite is confirmed valid, so an owner lookup
// always has an index. Idempotent; Postgres only (see postgres.go).
func ensureOwnerTimestampIndexes(ctx context.Context, conn *sql.Conn, logger schemas.Logger) error {
	_, _ = conn.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")
	_, _ = conn.ExecContext(ctx, "SET max_parallel_maintenance_workers = 4")

	for _, idx := range slices.Concat(ownerTimestampIndexes, rankingNameTimestampIndexes, modelRouterTimestampIndexes) {
		valid, err := pgIndexValid(ctx, conn, idx.table, idx.name)
		if err != nil {
			return err
		}
		if !valid {
			logger.Info("[logstore] building index %s on %s", idx.name, idx.table)
			if err := pgDropIndexConcurrently(ctx, conn, idx.name); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, idx.createSQL()); err != nil {
				return fmt.Errorf("failed to create index %s: %w", idx.name, err)
			}
			if valid, err = pgIndexValid(ctx, conn, idx.table, idx.name); err != nil {
				return err
			}
			if !valid {
				return fmt.Errorf("index %s is still invalid after build", idx.name)
			}
			logger.Info("[logstore] built index %s on %s", idx.name, idx.table)
		}
		qualifiedReplaced, err := pgQualifiedIndex(ctx, conn, idx.replaces)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+qualifiedReplaced); err != nil {
			return fmt.Errorf("failed to drop index %s replaced by %s: %w", idx.replaces, idx.name, err)
		}
	}
	return nil
}

// migrationAddOwnerTimestampIndexes swaps the single-column virtual_key_id,
// user_id and team_id indexes on logs and mcp_tool_logs for (owner, timestamp)
// composites on SQLite and other non-Postgres databases. Postgres builds the
// same indexes CONCURRENTLY in the background (ensureOwnerTimestampIndexes),
// because a plain CREATE INDEX there would block writes on a large table.
func migrationAddOwnerTimestampIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return runTimestampIndexMigration(ctx, db, logger, "logs_add_owner_timestamp_indexes", ownerTimestampIndexes)
}

// migrationAddRankingNameTimestampIndexes swaps the single-column
// selected_key_id, routing_rule_id, customer_id, business_unit_id and project_id
// indexes on logs for (id, timestamp) composites on SQLite and other
// non-Postgres databases; Postgres builds them CONCURRENTLY in the background
// (ensureOwnerTimestampIndexes).
func migrationAddRankingNameTimestampIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return runTimestampIndexMigration(ctx, db, logger, "logs_add_ranking_name_timestamp_indexes", rankingNameTimestampIndexes)
}

// runTimestampIndexMigration records migrationName and, off Postgres, builds each
// composite in defs and drops the single-column index it replaces.
func runTimestampIndexMigration(ctx context.Context, db *gorm.DB, logger schemas.Logger, migrationName string, defs []ownerTimestampIndexDef) error {
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			for _, idx := range defs {
				model := ownerTimestampIndexModel(idx.table)
				if !mg.HasIndex(model, idx.name) {
					if err := mg.CreateIndex(model, idx.name); err != nil {
						return fmt.Errorf("failed to create index %s: %w", idx.name, err)
					}
				}
				if mg.HasIndex(model, idx.replaces) {
					if err := mg.DropIndex(model, idx.replaces); err != nil {
						return fmt.Errorf("failed to drop index %s: %w", idx.replaces, err)
					}
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// Postgres indexes belong to the background builder; rolling back this
			// ledger entry must not take a write-blocking lock on logs.
			if tx.Dialector.Name() == "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			for _, idx := range defs {
				model := ownerTimestampIndexModel(idx.table)
				if err := tx.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s(%s)", idx.replaces, idx.table, idx.column)).Error; err != nil {
					return fmt.Errorf("failed to restore index %s: %w", idx.replaces, err)
				}
				if mg.HasIndex(model, idx.name) {
					if err := mg.DropIndex(model, idx.name); err != nil {
						return fmt.Errorf("failed to drop index %s: %w", idx.name, err)
					}
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// ownerTimestampIndexModel returns the GORM model for an ownerTimestampIndexes table.
func ownerTimestampIndexModel(table string) any {
	if table == "mcp_tool_logs" {
		return &MCPToolLog{}
	}
	return &Log{}
}

// migrationAddImageEditInputColumn adds the image_edit_input column to the logs table.
func migrationAddImageEditInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_image_edit_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "image_edit_input"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "image_edit_input"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding image edit input column: %s", err.Error())
	}
	return nil
}

// migrationAddPluginLogsColumn adds the plugin_logs column to the logs table.
func migrationAddPluginLogsColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_plugin_logs_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "plugin_logs"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "plugin_logs"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding plugin logs column: %s", err.Error())
	}
	return nil
}

// migrationAddMCPPluginLogsColumn adds the plugin_logs column to MCP tool logs.
func migrationAddMCPPluginLogsColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_plugin_logs_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &MCPToolLog{}, "plugin_logs")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &MCPToolLog{}, "plugin_logs")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding MCP plugin logs column: %s", err.Error())
	}
	return nil
}

// migrationAddBatchDebugColumn adds the batch_debug column to the logs table.
// It carries provider request counts on batch rows and the per-model pricing
// breakdown on the aggregate cost row. Nullable and unindexed, so this is a
// metadata-only DDL change with no table rewrite and no backfill: rows written
// before it simply have no batch detail.
func migrationAddBatchDebugColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_batch_debug_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &Log{}, "batch_debug")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &Log{}, "batch_debug")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding batch_debug column: %s", err.Error())
	}
	return nil
}

// migrationAddAliasColumn adds the alias column to the logs table.
// The alias field stores the original model name the caller used when routing resolved it to a different model via alias mapping.
// Index creation is deferred to ensurePerformanceIndexes (called post-startup in a background goroutine)
// because CREATE INDEX CONCURRENTLY cannot run inside a transaction and a regular CREATE INDEX
// takes a SHARE lock that blocks writes on large tables during rolling deploys.
func migrationAddAliasColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_alias_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "alias"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "alias"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding alias column: %s", err.Error())
	}
	return nil
}

// migrationAddCanonicalModelColumns adds the canonical_model_name and
// alias_model_family columns to the logs table. Both are copied from the resolved
// alias config when the request's model was resolved via alias mapping and the
// alias defines them.
func migrationAddCanonicalModelColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_canonical_model_columns_v2"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range []string{"canonical_model_name", "alias_model_family"} {
				if err := addColumnIfNotExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range []string{"canonical_model_name", "alias_model_family"} {
				if err := dropColumnIfExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding canonical model columns: %s", err.Error())
	}
	return nil
}

// migrationAddCostBreakdownColumns adds the denormalized input/output/additional
// cost columns (input_cost, output_cost, additional_cost) to the logs table. The
// total cost already lives in the cost column; these split it so per-model quota
// usage can be summed by category in SQL (input + output + additional == total).
// New rows populate them on write from the TokenUsage cost breakdown; existing
// rows keep 0 (their total cost column is unaffected).
func migrationAddCostBreakdownColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_cost_breakdown_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range []string{"input_cost", "output_cost", "additional_cost"} {
				if err := addColumnIfNotExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range []string{"input_cost", "output_cost", "additional_cost"} {
				if err := dropColumnIfExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding cost breakdown columns: %s", err.Error())
	}
	return nil
}

// migrationAddHasObjectColumn adds the has_object boolean column to the logs table.
// Used by the hybrid log store to track whether a log's payload is stored in object storage.
func migrationAddHasObjectColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_has_object_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "has_object"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "has_object"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding has_object column: %s", err.Error())
	}
	return nil
}

// migrationAddHasObjectColumnToMCPToolLogs adds the has_object boolean column to the mcp_tool_logs table.
// Used by the hybrid log store to track whether an MCP tool log's payload is stored in object storage.
func migrationAddHasObjectColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_has_object_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "has_object"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, "has_object"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding has_object column to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddContentHiddenColumn adds the content_hidden boolean column to the logs table.
// Marks logs whose payload is retained in object storage but must never be served back
// through the API/UI.
func migrationAddContentHiddenColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_content_hidden_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "content_hidden"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "content_hidden"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding content_hidden column: %w", err)
	}
	return nil
}

// migrationAddImageVariationInputColumn adds the image_variation_input column to the logs table.
func migrationAddImageVariationInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_image_variation_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "image_variation_input"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "image_variation_input"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding image variation input column: %s", err.Error())
	}
	return nil
}

// migrationAddUserNameColumn adds the user_name column to the logs table.
// Adding a nullable column is instant in Postgres (metadata-only change, no table rewrite).
func migrationAddUserNameColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_user_name_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "user_name"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "user_name"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding user_name column: %s", err.Error())
	}
	return nil
}

// migrationAddGovernanceContextColumns adds user_id, team_id, team_name, customer_id, customer_name,
// business_unit_id, business_unit_name columns to the logs table.
func migrationAddGovernanceContextColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_governance_context_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"user_id", "team_id", "team_name", "customer_id", "customer_name", "business_unit_id", "business_unit_name"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding governance context columns: %s", err.Error())
	}
	return nil
}

// migrationAddMultiTeamBusinessUnitColumns adds the JSON-array columns capturing
// the full deduped set of teams / business units a request belongs to (enterprise
// user/AP path). The scalar team_id/business_unit_id remain the primary; these
// power display, multi-team filtering (jsonb @> + GIN), and fan-out aggregation.
// migrationAddProjectColumns adds the project dimension to the request log. A request records the
// project it was scoped to the way it records the team or business unit it was made under: as the
// resolved id and its display name, so a log row still reads correctly after the project is renamed
// or deleted.
//
// Indexed on the id alone, because that is what filtering and rollups ask about; the name is only
// ever read back off a row that has already been found. The index is built CONCURRENTLY by
// ensurePerformanceIndexes (an entry appended to performanceIndexes), since addColumnIfNotExists
// adds only the column and an in-migration build would block writes on a populated table.
func migrationAddProjectColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_project_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"project_id", "project_name"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding project columns: %s", err.Error())
	}
	return nil
}

// migrationAddProjectColumnsToMCPToolLogs is the same dimension on the tool log, so a tool call made
// inside a project is attributable to it exactly as a model call is. Its index is likewise built by
// ensurePerformanceIndexes rather than here.
func migrationAddProjectColumnsToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_project_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"project_id", "project_name"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding project columns to mcp tool logs: %s", err.Error())
	}
	return nil
}

// migrationAddMultiTeamBusinessUnitColumns adds the JSON-array team and business-unit
// id/name columns to logs.
func migrationAddMultiTeamBusinessUnitColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_multi_team_business_unit_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"team_ids", "team_names", "business_unit_ids", "business_unit_names"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding multi team/business-unit columns: %s", err.Error())
	}
	return nil
}

// migrationRecreateMatViewsWithGovernanceColumns drops and recreates materialized views
// so they include the new governance context columns (user_id, team_id, customer_id, business_unit_id).
// The actual rebuild is deferred to ensureMatViews, which runs after startup on
// a dedicated connection. Dropping materialized views inline in this migration
// can queue heavy locks during rolling deploys on large log tables.
func migrationRecreateMatViewsWithGovernanceColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_recreate_matviews_with_governance_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// No rollback needed — ensureMatViews will recreate on next startup
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while recreating matviews with governance columns: %s", err.Error())
	}
	return nil
}

// migrationAddUserAgentColumn adds the user_agent and app columns to the logs table.
// user_agent stores the raw HTTP User-Agent verbatim; app stores the backend-
// detected client app (Claude Code, Codex, Cursor, ...).
//
// Indexes on user_agent and app are built CONCURRENTLY by ensurePerformanceIndexes
// (entries appended to performanceIndexes) so adding them does not block writes on
// a populated table.
func migrationAddUserAgentColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "logs_add_user_agent_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			if !migrator.HasColumn(&Log{}, "user_agent") {
				if err := migrator.AddColumn(&Log{}, "user_agent"); err != nil {
					return err
				}
			}
			if !migrator.HasColumn(&Log{}, "app") {
				if err := migrator.AddColumn(&Log{}, "app"); err != nil {
					return err
				}
			}
			if !migrator.HasTable(&UserAgentMapping{}) {
				if err := migrator.CreateTable(&UserAgentMapping{}); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			migrator := tx.Migrator()
			if migrator.HasIndex(&Log{}, "idx_logs_app") {
				if err := migrator.DropIndex(&Log{}, "idx_logs_app"); err != nil {
					return err
				}
			}
			if migrator.HasIndex(&Log{}, "idx_logs_user_agent") {
				if err := migrator.DropIndex(&Log{}, "idx_logs_user_agent"); err != nil {
					return err
				}
			}
			if migrator.HasTable(&UserAgentMapping{}) {
				if err := migrator.DropTable(&UserAgentMapping{}); err != nil {
					return err
				}
			}
			if migrator.HasColumn(&Log{}, "app") {
				if err := migrator.DropColumn(&Log{}, "app"); err != nil {
					return err
				}
			}
			if migrator.HasColumn(&Log{}, "user_agent") {
				if err := migrator.DropColumn(&Log{}, "user_agent"); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding user_agent column: %s", err.Error())
	}
	return nil
}

// migrationAddUserAgentColumnToMCPToolLogs adds the user_agent and app columns to
// the mcp_tool_logs table, mirroring migrationAddUserAgentColumn for MCP tool calls.
//
// Indexes on user_agent and app are built CONCURRENTLY by ensurePerformanceIndexes
// (entries appended to performanceIndexes) so adding them does not block writes on
// a populated table.
func migrationAddUserAgentColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "mcp_tool_logs_add_user_agent_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			if !mg.HasColumn(&MCPToolLog{}, "user_agent") {
				if err := mg.AddColumn(&MCPToolLog{}, "user_agent"); err != nil {
					return err
				}
			}
			if !mg.HasColumn(&MCPToolLog{}, "app") {
				if err := mg.AddColumn(&MCPToolLog{}, "app"); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			if mg.HasIndex(&MCPToolLog{}, "idx_mcp_logs_app") {
				if err := mg.DropIndex(&MCPToolLog{}, "idx_mcp_logs_app"); err != nil {
					return err
				}
			}
			if mg.HasIndex(&MCPToolLog{}, "idx_mcp_logs_user_agent") {
				if err := mg.DropIndex(&MCPToolLog{}, "idx_mcp_logs_user_agent"); err != nil {
					return err
				}
			}
			if mg.HasColumn(&MCPToolLog{}, "app") {
				if err := mg.DropColumn(&MCPToolLog{}, "app"); err != nil {
					return err
				}
			}
			if mg.HasColumn(&MCPToolLog{}, "user_agent") {
				if err := mg.DropColumn(&MCPToolLog{}, "user_agent"); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding user_agent column to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationRecreateMatViewsWithUserAgentColumn is a marker migration: the actual
// rebuild of mv_logs_hourly (now grouped by app, not raw user_agent) and the
// creation of mv_filter_apps happen on the next PostgreSQL startup via
// ensureMatViews / repairMatViewShapes, which detect the required app column
// and drop+recreate the drifted view. The rebuild is intentionally deferred to
// startup (not done inline here) to avoid heavy AccessExclusiveLock churn during
// rolling deploys on large logs tables. The user_agent_mappings table guard
// also runs here for local DBs that already recorded the edited column migration
// before the table was added to it.
func migrationRecreateMatViewsWithUserAgentColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "logs_recreate_matviews_with_app_column",
		Migrate: func(tx *gorm.DB) error {
			migrator := tx.Migrator()
			if !migrator.HasTable(&UserAgentMapping{}) {
				if err := migrator.CreateTable(&UserAgentMapping{}); err != nil {
					return fmt.Errorf("failed to create user_agent_mappings table: %w", err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// No rollback needed — ensureMatViews recreates on next startup.
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while recreating matviews with app column: %s", err.Error())
	}
	return nil
}

// migrationRecreateMatViewsWithCostBreakdown is a marker migration: the actual
// rebuild of mv_logs_hourly (now carrying total_input_cost / total_output_cost /
// total_additional_cost alongside total_cost) happens on the next PostgreSQL
// startup via ensureMatViews / repairMatViewShapes, which detect the new required
// columns and drop+recreate the drifted view. The rebuild is deferred to startup
// (not done inline here) to avoid heavy AccessExclusiveLock churn during rolling
// deploys on large logs tables.
func migrationRecreateMatViewsWithCostBreakdown(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "logs_recreate_matviews_with_cost_breakdown",
		Migrate: func(tx *gorm.DB) error {
			// No-op: the drifted mv_logs_hourly is dropped and recreated on the
			// next startup by repairMatViewShapes once it sees the new columns.
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// No rollback needed — ensureMatViews recreates on next startup.
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while recreating matviews with cost breakdown columns: %s", err.Error())
	}
	return nil
}

// migrationSplitFilterDataMatView drops the legacy mv_logs_filterdata view so
// ensureMatViews recreates it as per-dimension matviews (mv_filter_models,
// mv_filter_selected_keys, ...). The old view DISTINCTed across 16 columns and
// could grow nearly as large as the source `logs` table on multi-tenant
// deployments, making REFRESH ... CONCURRENTLY memory-intensive. Splitting per
// dimension keeps each view bounded by a single column's cardinality.
//
// NOT CALLED YET. Multi-replica deployments do rolling restarts, so dropping
// mv_logs_filterdata in this release would make every filterdata request on
// not-yet-upgraded replicas return "relation does not exist" until they
// restart. The per-dimension views ship in this release and the legacy view
// is intentionally left in place. A follow-up release — after this one has
// fully rolled out everywhere — will wire this migration into RunMigrations
// (or add "mv_logs_filterdata" to legacyMatViewNames in matviews.go) to
// actually perform the drop.
func migrationSplitFilterDataMatView(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_split_filter_data_matview"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// Materialized views are PostgreSQL-only; skip on other dialects.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if db.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			if err := tx.Exec("DROP MATERIALIZED VIEW IF EXISTS mv_logs_filterdata CASCADE").Error; err != nil {
				return fmt.Errorf("failed to drop legacy mv_logs_filterdata: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// No rollback — ensureMatViews recreates the per-dim views on next startup.
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while splitting filter-data matview: %s", err.Error())
	}
	return nil
}

// migrationAddOCROutputColumn adds the ocr_output column to the Log table
func migrationAddOCROutputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_ocr_output_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "ocr_output"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "ocr_output"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding ocr output column: %s", err.Error())
	}
	return nil
}

// migrationAddAttemptTrailColumn adds the attempt_trail column to the Log table.
// This column stores a JSON-serialized []schemas.KeyAttemptRecord capturing the per-attempt
// key selection history for requests that use key-based providers.
func migrationAddAttemptTrailColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_attempt_trail_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "attempt_trail"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "attempt_trail"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding attempt trail column: %s", err.Error())
	}
	return nil
}

// migrationAddSelectedPromptColumns adds selected_prompt_name, selected_prompt_version, selected_prompt_id for logs UI.
func migrationAddSelectedPromptColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_selected_prompt_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"selected_prompt_name", "selected_prompt_version", "selected_prompt_id"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding selected prompt columns: %s", err.Error())
	}
	return nil
}

// migrationAddOCRInputColumn adds the ocr_input column to the logs table.
func migrationAddOCRInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_ocr_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "ocr_input"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "ocr_input"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding ocr_input column: %s", err.Error())
	}
	return nil
}

// migrationAddStopReasonColumn adds the stop_reason column to the logs table.
// This column stores the reason why the model stopped generating (e.g., "stop", "length", "content_filter", "tool_calls").
func migrationAddStopReasonColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_stop_reason_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "stop_reason"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "stop_reason"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding stop_reason column: %s", err.Error())
	}
	return nil
}

// migrationAddToolCallNamesColumn adds the tool_call_names column to the logs table.
// It holds the comma-separated distinct function names a response called, kept
// on the row (not offloaded as payload) so the logs filter works in hybrid mode.
func migrationAddToolCallNamesColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_tool_call_names_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "tool_call_names")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &Log{}, "tool_call_names")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding tool_call_names column: %s", err.Error())
	}
	return nil
}

// migrationAddComplexityRoutingColumns adds the complexity_tier, complexity_mechanism,
// and complexity_score columns to the logs table. They record how the governance
// complexity classifier routed each request; all three stay NULL for requests where
// no routing rule referenced complexity_tier.
func migrationAddComplexityRoutingColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_complexity_routing_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "complexity_tier"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "complexity_mechanism"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "complexity_score"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "complexity_score"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "complexity_mechanism"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "complexity_tier"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding complexity routing columns: %w", err)
	}
	return nil
}

// migrationAddModelRoutingColumns adds model_router_id and model_router_name
// to the logs table. They record the model router that took a request after
// the routing rules, and stay NULL for requests no router took.
func migrationAddModelRoutingColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_model_routing_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{modelRoutingColumnsMigration(ctx, logger)})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding model routing columns: %w", err)
	}
	return nil
}

// modelRoutingColumns are the logs columns that record the model router a
// request was routed by.
var modelRoutingColumns = []string{"model_router_id", "model_router_name"}

func modelRoutingColumnsMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	const migrationName = "logs_add_model_routing_columns"
	return &migrator.Migration{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, column := range modelRoutingColumns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			// The router a request was routed by cannot be recaptured, so a
			// rollback is refused while any log records one.
			if err := refuseRollbackWhileRecorded(tx, migrationName, []any{&Log{}}, modelRoutingColumns...); err != nil {
				return err
			}
			for _, column := range modelRoutingColumns {
				if err := dropColumnIfExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// modelRouterIDColumns hold a model router's id in the log store, with what has
// to go before the column can be widened: a partial index on it, which the
// widening would rebuild under the lock, and the materialized views that read
// it, which Postgres refuses to widen it under. The team, customer and business
// unit filter views select every column of logs (teamOrBUFanoutFrom), so they
// read this one when they were made after it was added.
var modelRouterIDColumns = []struct {
	model        any
	table        string
	column       string
	partialIndex string
	views        []string
}{
	{&Log{}, "logs", "model_router_id", "idx_logs_model_router_id", []string{"mv_filter_teams", "mv_filter_customers", "mv_filter_business_units"}},
	{&ComplexitySuggestion{}, "model_routing_suggestions", "router_id", "", nil},
	{&ComplexitySuggestionRun{}, "model_routing_suggestion_runs", "router_id", "", nil},
}

// migrationWidenModelRouterIDColumns widens the columns that hold a model
// router's id to 255 characters, the width of the id itself since a router can
// keep the id of the routing rule it is made from. A column already that wide
// is left as it is. Before widening a column the step drops its partial index,
// which the background index build replaces without blocking writes (until
// then a router-filtered log read scans logs), and the views that read it,
// which the view upkeep after the migrations makes again (until then their
// readers read logs). Raising a varchar's length then rewrites neither the
// table nor its other indexes, so the lock is held briefly, and its wait is
// bounded as for any other change to that table. SQLite does not enforce
// varchar(n), so nothing runs there. There is no rollback: narrowing would
// fail on an id written since.
func migrationWidenModelRouterIDColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_widen_model_router_id_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			mg := tx.Migrator()
			for _, c := range modelRouterIDColumns {
				if !mg.HasTable(c.model) || !mg.HasColumn(c.model, c.column) {
					continue
				}
				var width *int64
				if err := tx.Raw(`SELECT character_maximum_length FROM information_schema.columns
					WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`, c.table, c.column).Scan(&width).Error; err != nil {
					return fmt.Errorf("read the width of %s.%s: %w", c.table, c.column, err)
				}
				if width == nil || *width >= 255 {
					continue
				}
				for _, view := range c.views {
					if err := tx.Exec("DROP MATERIALIZED VIEW IF EXISTS " + view + " CASCADE").Error; err != nil {
						return fmt.Errorf("drop %s: %w", view, err)
					}
				}
				if c.partialIndex != "" {
					if err := tx.Exec("DROP INDEX IF EXISTS " + c.partialIndex).Error; err != nil {
						return fmt.Errorf("drop %s: %w", c.partialIndex, err)
					}
				}
				if err := tx.Exec("ALTER TABLE " + c.table + " ALTER COLUMN " + c.column + " TYPE varchar(255)").Error; err != nil {
					return fmt.Errorf("widen %s.%s: %w", c.table, c.column, err)
				}
			}
			return nil
		},
		// Non-rollbackable: narrowing the columns back fails once an id longer than the old
		// width is stored, and it reads the whole logs table under a lock that blocks log writes.
		Rollback: func(tx *gorm.DB) error {
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while widening model router id columns: %w", err)
	}
	return nil
}

// migrationAddModelRouterTimestampIndex builds modelRouterTimestampIndexes on SQLite and
// other non-Postgres databases, after logs_add_model_routing_columns has added
// model_router_id; Postgres builds them in the background with the other composites
// (ensureOwnerTimestampIndexes), once every migration has run.
func migrationAddModelRouterTimestampIndex(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return runTimestampIndexMigration(ctx, db, logger, "logs_add_model_router_timestamp_index", modelRouterTimestampIndexes)
}

// migrationAddSessionIDColumn adds the generic session identity resolved at
// ingress so callers can correlate all requests in a Bifrost session.
func migrationAddSessionIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_session_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "session_id"); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasIndex(&Log{}, "idx_logs_session_id") {
				if err := tx.Migrator().CreateIndex(&Log{}, "idx_logs_session_id"); err != nil {
					return fmt.Errorf("create session_id index: %w", err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" && tx.Migrator().HasIndex(&Log{}, "idx_logs_session_id") {
				if err := tx.Migrator().DropIndex(&Log{}, "idx_logs_session_id"); err != nil {
					return err
				}
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "session_id"); err != nil {
				return err
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding session ID column: %w", err)
	}
	return nil
}

// migrationAddRedactionMappingColumn adds the redaction_mapping column to the
// logs table. It stores the reversible redaction mapping (encrypted when an
// encryption key is configured) so that reveal data shares the log row's
// lifecycle: deleting the log deletes the mapping.
func migrationAddRedactionMappingColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_redaction_mapping_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "redaction_mapping"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// No-op rollback: dropping the column would permanently destroy
			// reveal data for already-redacted logs.
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding redaction_mapping column: %s", err.Error())
	}
	return nil
}

// migrationAddMCPRedactionMappingColumn adds the reversible redaction mapping
// column to MCP tool logs while keeping its lifecycle coupled to the log row.
func migrationAddMCPRedactionMappingColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_redaction_mapping_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &MCPToolLog{}, "redaction_mapping")
		},
		Rollback: func(*gorm.DB) error {
			// No-op rollback: dropping the column would permanently destroy
			// reveal data for already-redacted MCP logs.
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding MCP redaction_mapping column: %s", err.Error())
	}
	return nil
}

// migrationAddSafeJsonbFunction installs a PL/pgSQL helper that the
// /api/logs list query uses to extract the last element of input_history /
// responses_input_history without aborting the whole query on a single bad row.
//
// The previous inline guard (`left(btrim(x),1)='['`) only checked the first
// character before casting to jsonb. Any row that looked array-shaped but
// contained malformed JSON (unterminated structures, trailing commas, unpaired
// UTF-16 surrogates, etc.) would fail the cast with 22P02 / 22P05 and abort the
// entire list response. The helper wraps the cast in an EXCEPTION block and
// returns the raw TEXT on any parse failure.
//
// Postgres-only; SQLite is guarded inline in listSelectColumns via json_valid().
func migrationAddSafeJsonbFunction(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_safe_jsonb_function"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if db.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			const stmt = `
CREATE OR REPLACE FUNCTION bifrost_safe_jsonb(t text) RETURNS text
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
    j jsonb;
BEGIN
    IF t IS NULL OR t = '' OR t = '[]' THEN
        RETURN t;
    END IF;
    IF left(btrim(t), 1) <> '[' THEN
        RETURN t;
    END IF;
    BEGIN
        j := t::jsonb;
    EXCEPTION WHEN invalid_text_representation OR untranslatable_character THEN
        RETURN t;
    END;
    IF jsonb_typeof(j) <> 'array' OR jsonb_array_length(j) = 0 THEN
        RETURN t;
    END IF;
    RETURN jsonb_build_array(j->-1)::text;
END;
$$;`
			if err := tx.Exec(stmt).Error; err != nil {
				return fmt.Errorf("failed to create bifrost_safe_jsonb: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			return tx.Exec("DROP FUNCTION IF EXISTS bifrost_safe_jsonb(text)").Error
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding bifrost_safe_jsonb function: %s", err.Error())
	}
	return nil
}

// migrationAddDACColumnsToMCPToolLogs adds user_id, team_id, customer_id,
// and business_unit_id columns to mcp_tool_logs so DAC scope can apply the
// same ownership predicates it does on the logs table. The columns are
// nullable; pre-existing rows stay NULL and the DAC resolver fails closed
// for non-admin principals against them.
//
// Indexes are built CONCURRENTLY by ensurePerformanceIndexes (entries appended
// to performanceIndexes) so adding them does not block writes on a populated
// table.
func migrationAddDACColumnsToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_dac_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)

			for _, col := range []string{"user_id", "team_id", "customer_id", "business_unit_id"} {
				if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return fmt.Errorf("failed to add %s column to mcp_tool_logs: %w", col, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range []string{"business_unit_id", "customer_id", "team_id", "user_id"} {
				if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding DAC columns to mcp_tool_logs: %s", err.Error())
	}
	return nil
}

// migrationAddEndpointColumnsToMCPToolLogs adds the endpoint-agent context
// columns (device_id, app_key, decision, source) to the mcp_tool_logs table so
// tool calls observed on developer machines by the Bifrost Edge agent can be
// stored alongside gateway-proxied calls.
//
// Indexes on device_id and source are built CONCURRENTLY by
// ensurePerformanceIndexes (entries appended to performanceIndexes) so adding
// them does not block writes on a populated table.
func migrationAddEndpointColumnsToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_endpoint_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range []string{"device_id", "app_key", "decision", "source"} {
				if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return fmt.Errorf("failed to add %s column to mcp_tool_logs: %w", col, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range []string{"source", "decision", "app_key", "device_id"} {
				if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding endpoint columns to mcp_tool_logs: %w", err)
	}
	return nil
}

// migrationAddClusterGovernanceColumns adds cluster_node_id, budget_ids, and rate_limit_ids
// columns to the logs table for node usage recovery in clustered deployments.
func migrationAddClusterGovernanceColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_cluster_governance_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "cluster_node_id"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "budget_ids"); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &Log{}, "rate_limit_ids"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "cluster_node_id"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "budget_ids"); err != nil {
				return err
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "rate_limit_ids"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding cluster governance columns: %s", err.Error())
	}
	return nil
}

// migrationAddLogIncNumberColumn adds a database-assigned monotonic cursor to
// logs. Existing rows remain NULL; new rows receive values from a PostgreSQL
// sequence at insert time. Ghost reconciliation uses this column after its
// initial timestamp query to avoid missing rows flushed late by the async log
// writer.
func migrationAddLogIncNumberColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_inc_number_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "IncNumber"); err != nil {
				return err
			}

			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("CREATE SEQUENCE IF NOT EXISTS logs_inc_number_seq").Error; err != nil {
					return fmt.Errorf("failed to create logs_inc_number_seq: %w", err)
				}
				if err := tx.Exec("ALTER SEQUENCE logs_inc_number_seq OWNED BY logs.inc_number").Error; err != nil {
					return fmt.Errorf("failed to set logs_inc_number_seq ownership: %w", err)
				}
				if err := tx.Exec("ALTER TABLE logs ALTER COLUMN inc_number SET DEFAULT nextval('logs_inc_number_seq')").Error; err != nil {
					return fmt.Errorf("failed to set inc_number default: %w", err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("ALTER TABLE logs ALTER COLUMN inc_number DROP DEFAULT").Error; err != nil {
					return fmt.Errorf("failed to drop inc_number default: %w", err)
				}
				if err := tx.Exec("DROP SEQUENCE IF EXISTS logs_inc_number_seq").Error; err != nil {
					return fmt.Errorf("failed to drop logs_inc_number_seq: %w", err)
				}
			}
			if err := dropColumnIfExists(tx, logger, &Log{}, "IncNumber"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding log inc_number column: %s", err.Error())
	}
	return nil
}

// migrationRecreateFilterUsersMatView drops mv_filter_users so ensureMatViews
// recreates it with the corrected WHERE clause that excludes rows without a
// user_name, preventing duplicate entries where name falls back to user_id.
func migrationRecreateFilterUsersMatView(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_recreate_filter_users_matview"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if db.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			if err := tx.Exec("DROP MATERIALIZED VIEW IF EXISTS mv_filter_users CASCADE").Error; err != nil {
				return fmt.Errorf("failed to drop mv_filter_users: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while recreating filter users matview: %s", err.Error())
	}
	return nil
}

// migrationRecreateFilterTeamBUMatViews drops mv_filter_teams and
// mv_filter_business_units so ensureMatViews recreates them with the multi-value
// body (scalar column UNION the JSON-array column). Required because
// repairMatViewShapes only detects drift by column presence, and the column
// shape (id, name, user_id, team_id, virtual_key_id) is unchanged — only the
// SELECT body changed — so the views would otherwise keep their old scalar-only
// definition. Recreated views keep identical columns, so old replicas reading
// them during a rolling deploy are unaffected (no legacyMatViewNames dance).
func migrationRecreateFilterTeamBUMatViews(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_recreate_filter_team_bu_matviews_multivalue"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if db.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			for _, view := range []string{"mv_filter_teams", "mv_filter_business_units"} {
				if err := tx.Exec("DROP MATERIALIZED VIEW IF EXISTS " + view + " CASCADE").Error; err != nil {
					return fmt.Errorf("failed to drop %s: %w", view, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while recreating filter team/business-unit matviews: %s", err.Error())
	}
	return nil
}

// migrationAddCustomerArrayColumns adds the JSON-array columns capturing the full
// deduped set of customers a request belongs to (a team can belong to many
// customers via the enterprise team↔customer M2M). The scalar customer_id remains
// the primary; these power display, multi-customer filtering (jsonb @> + GIN), and
// fan-out aggregation, mirroring team_ids / business_unit_ids.
func migrationAddCustomerArrayColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_customer_array_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{"customer_ids", "customer_names"}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, col := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, col); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding customer array columns: %s", err.Error())
	}
	return nil
}

// migrationAddCustomerArrayGINIndexes registers the GIN index backing multi-customer
// log filtering. Like the team/BU GIN migration, the build itself is deferred to
// ensureMultiTeamBusinessUnitGINIndexes (post-startup, background, CONCURRENTLY);
// this migration exists only to provide a rollback that drops the index. Postgres-only.
func migrationAddCustomerArrayGINIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_customer_array_gin_indexes_v1"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("DROP INDEX IF EXISTS idx_logs_customer_ids_gin").Error; err != nil {
					return fmt.Errorf("failed to drop customer_ids GIN index: %w", err)
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while registering customer GIN indexes: %s", err.Error())
	}
	return nil
}

// migrationRecreateFilterCustomersMatView drops mv_filter_customers so ensureMatViews
// recreates it with the multi-value body (scalar customer_id UNION the JSON-array
// customer_ids), mirroring migrationRecreateFilterTeamBUMatViews. The column shape
// is unchanged so old replicas reading it during a rolling deploy are unaffected.
func migrationRecreateFilterCustomersMatView(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_recreate_filter_customers_matview_multivalue"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if db.Dialector.Name() != "postgres" {
				return nil
			}
			tx = tx.WithContext(ctx)
			if err := tx.Exec("DROP MATERIALIZED VIEW IF EXISTS mv_filter_customers CASCADE").Error; err != nil {
				return fmt.Errorf("failed to drop mv_filter_customers: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while recreating filter customers matview: %s", err.Error())
	}
	return nil
}

// migrationAddServerSideFallbackModelColumn adds the server_side_fallback_model
// column to the logs table. Records the model that actually produced the response
// when the provider swapped models inside a single call (Anthropic server-side
// fallback) — which routing never sees, so the log's model column still names what
// the caller asked for.
func migrationAddServerSideFallbackModelColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_server_side_fallback_model_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &Log{}, "server_side_fallback_model")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &Log{}, "server_side_fallback_model")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding server side fallback model column: %s", err.Error())
	}
	return nil
}

// migrationCreateAgentLogsTable is the single unshipped relational migration for
// Agent Gateway observability. It adds the agent correlation columns and
// indexes to the logs and mcp_tool_logs tables and creates the agent_logs table.
// AutoMigrate keeps table creation idempotent while the feature remains
// unshipped and ensures fresh SQLite/PostgreSQL stores receive the same columns
// and declared indexes. Postgres correlation indexes come from
// performanceIndexes instead.
func migrationCreateAgentLogsTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "agent_logs_init"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, column := range []struct {
				model any
				name  string
			}{
				{&Log{}, "agent_correlation_id"},
				{&MCPToolLog{}, "session_id"},
				{&MCPToolLog{}, "agent_correlation_id"},
			} {
				if err := addColumnIfNotExists(tx, logger, column.model, column.name); err != nil {
					return err
				}
			}
			if tx.Dialector.Name() != "postgres" {
				for _, index := range []struct {
					model any
					name  string
				}{
					{&Log{}, "idx_logs_agent_correlation_id"},
					{&MCPToolLog{}, "idx_mcp_logs_session_id"},
					{&MCPToolLog{}, "idx_mcp_logs_agent_correlation_id"},
				} {
					if !tx.Migrator().HasIndex(index.model, index.name) {
						if err := tx.Migrator().CreateIndex(index.model, index.name); err != nil {
							return fmt.Errorf("create %s index: %w", index.name, err)
						}
					}
				}
			}
			return tx.AutoMigrate(&AgentLog{})
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackAgentLogsMigration(tx.WithContext(ctx), logger)
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running Agent Gateway logstore migration: %w", err)
	}
	return nil
}

func rollbackAgentLogsMigration(tx *gorm.DB, logger schemas.Logger) error {
	if err := boundDDLLockWait(tx); err != nil {
		return err
	}
	migrator := tx.Migrator()
	if tx.Dialector.Name() == "postgres" {
		for _, table := range []string{"agent_logs", "logs", "mcp_tool_logs"} {
			if migrator.HasTable(table) {
				if err := tx.Exec("LOCK TABLE " + table + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
					return fmt.Errorf("could not lock %s before Agent log rollback: %w", table, err)
				}
			}
		}
	}

	if migrator.HasTable(&AgentLog{}) {
		var present []struct{ One int }
		if err := tx.Model(&AgentLog{}).Select("1 AS one").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check Agent log history before rollback: %w", err)
		}
		if len(present) > 0 {
			return fmt.Errorf("agent_logs_init is non-rollbackable: agent_logs holds recorded Agent history, and dropping it would delete that content rather than reverse a schema change; clear the history first if the rollback is genuinely intended")
		}
	}

	for _, correlation := range []struct {
		model  any
		table  string
		column string
	}{
		{&Log{}, "logs", "agent_correlation_id"},
		{&MCPToolLog{}, "mcp_tool_logs", "session_id"},
		{&MCPToolLog{}, "mcp_tool_logs", "agent_correlation_id"},
	} {
		if !migrator.HasTable(correlation.model) || !migrator.HasColumn(correlation.model, correlation.column) {
			continue
		}
		var present []struct{ One int }
		if err := tx.Table(correlation.table).Select("1 AS one").Where(correlation.column + " IS NOT NULL").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check %s.%s before Agent log rollback: %w", correlation.table, correlation.column, err)
		}
		if len(present) > 0 {
			return fmt.Errorf("agent_logs_init is non-rollbackable: %s.%s holds recorded correlation data, and dropping it would delete that content rather than reverse a schema change; clear the correlation data first if the rollback is genuinely intended", correlation.table, correlation.column)
		}
	}

	if migrator.HasTable(&AgentLog{}) {
		if err := migrator.DropTable(&AgentLog{}); err != nil {
			return err
		}
	}
	for _, column := range []struct {
		model any
		name  string
	}{
		{&MCPToolLog{}, "agent_correlation_id"},
		{&MCPToolLog{}, "session_id"},
		{&Log{}, "agent_correlation_id"},
	} {
		if err := dropColumnIfExists(tx, logger, column.model, column.name); err != nil {
			return err
		}
	}
	return nil
}

// migrationAddBillingFidelityColumns adds the served-tier columns cost recomputation
// needs in order to reprice a row at the rates it was actually served at:
// service_tier, speed, and inference_geo.
//
// These need real columns because no existing JSON column can carry them:
// BifrostLLMUsage tags Speed and InferenceGeo `json:"-"` so they never enter any
// serialized usage payload, and service_tier lives on the response envelope rather than
// on usage at all. Keeping them outside payloadFields also means they survive hybrid
// object-storage offload and content-hidden rows, both of which blank token_usage.
//
// There is deliberately no backfill and no denormalized cache-token column.
//
// The tier columns are not backfillable even in principle — the information was never
// captured, so pre-migration rows keep repricing at standard rates, which is the honest
// outcome. And the cache breakdown does not need a column at all: pricing reads it from
// token_usage (hydrated from object storage when offloaded), and a row whose payload
// cannot be recovered is flagged by IsUsageDegraded and skipped rather than priced from
// a lossy fallback. cached_read_tokens exists for an unrelated reason — the matviews and
// token histograms SUM it — and nothing aggregates cache writes, so a matching column
// would have had no consumer while requiring an effectively quadratic backfill to be
// useful on existing rows.
func migrationAddBillingFidelityColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_billing_fidelity_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	columns := []string{"service_tier", "speed", "inference_geo"}
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range columns {
				if err := addColumnIfNotExists(tx, logger, &Log{}, column); err != nil {
					return fmt.Errorf("failed to add %s column: %w", column, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, column := range columns {
				if err := dropColumnIfExists(tx, logger, &Log{}, column); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding billing fidelity columns: %s", err.Error())
	}
	return nil
}

// migrationAddVideoEditInputColumn adds the video_edit_input column to the logs table.
func migrationAddVideoEditInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_video_edit_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := addColumnIfNotExists(tx, logger, &Log{}, "video_edit_input"); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := dropColumnIfExists(tx, logger, &Log{}, "video_edit_input"); err != nil {
				return err
			}
			return nil
		},
	}})
	err := m.Migrate()
	if err != nil {
		return fmt.Errorf("error while adding video edit input column: %s", err.Error())
	}
	return nil
}

// migrationAddVideoDebugColumn adds the video_debug column to the logs table. It
// carries the video job id and lifecycle status on video rows, and on the aggregate
// cost row the pricing detail that tells it apart from the submission it settles —
// which is otherwise identical to it but for a cost. Nullable and unindexed, so this
// is a metadata-only DDL change with no table rewrite and no backfill: rows written
// before it simply have no video detail.
func migrationAddVideoDebugColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_video_debug_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &Log{}, "video_debug")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &Log{}, "video_debug")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding video_debug column: %s", err.Error())
	}
	return nil
}

// migrationAddServedModelColumn adds the served_model column to the logs table.
// Records the model the provider named on the response body when it differs from
// the one the caller addressed.
func migrationAddServedModelColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_served_model_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return addColumnIfNotExists(tx.WithContext(ctx), logger, &Log{}, "served_model")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &Log{}, "served_model")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding served model column: %s", err.Error())
	}
	return nil
}

// migrationAddMCPGovernanceSnapshots gives the tool log the attribution shape the logs table already
// has: a name recorded beside every governance id, and the multi-valued team / customer / business
// unit sets, so a row says who made the call without a second lookup at read time.
//
// Structure only. Rows written before this keep their bare ids, as they do for every other column
// added to this table; nothing here rewrites history. Indexes are left to ensurePerformanceIndexes,
// and names are not indexed on the logs table either.
func migrationAddMCPGovernanceSnapshots(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_governance_snapshots"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true

	columns := []string{
		"user_name", "team_name", "customer_name", "business_unit_name",
		"team_ids", "team_names", "customer_ids", "customer_names",
		"business_unit_ids", "business_unit_names", "budget_ids", "rate_limit_ids",
	}

	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			// Twelve ALTER TABLEs on a table that is being written to continuously.
			// Without a bounded wait each one can sit behind a long-running log
			// transaction holding ACCESS EXCLUSIVE, and startup stalls with it.
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, col := range columns {
				if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, col); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for i := len(columns) - 1; i >= 0; i-- {
				if err := dropColumnIfExists(tx, logger, &MCPToolLog{}, columns[i]); err != nil {
					return err
				}
			}
			return nil
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding governance snapshot columns to mcp tool logs: %s", err.Error())
	}
	return nil
}

// migrationAddWarpConversationTables creates Warp's saved-chat storage.
//
// These live in the log store rather than the config store: a transcript is
// user-generated content that grows with use and carries the same prompt text
// the logs do, not configuration an install is worthless without. See
// warpconversations.go.
func migrationAddWarpConversationTables(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_warp_conversation_tables"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// Transactional so a boot that dies between the two tables leaves neither,
	// rather than a conversations table whose messages have nowhere to go.
	//
	// No boundDDLLockWait, unlike the migrations that alter logs: this one only
	// creates tables that do not exist yet, so it takes no lock any running query
	// could be holding and has nothing to time out against.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&WarpConversation{}, &WarpMessage{})
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackWarpConversationTables(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// migrationAddWarpTopicTables creates the storage for Warp's topics: the
// topics, one assignment row per request, and the pool of requests that
// matched no topic. See warptopics.go.
func migrationAddWarpTopicTables(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_warp_topic_tables"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// Transactional so a boot that dies part-way leaves none of the three. No
	// boundDDLLockWait: this only creates tables that do not exist yet.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&WarpTopic{}, &WarpTopicAssignment{}, &WarpTopicUnmatched{})
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackWarpTopicTables(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// migrationAddWarpVectorDeletesTable creates the record of deleted logs whose
// Warp vector could not be removed, which topic upkeep retries. See
// WarpVectorDelete.
func migrationAddWarpVectorDeletesTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_warp_vector_deletes_table"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// No boundDDLLockWait: this only creates a table that does not exist yet.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&WarpVectorDelete{})
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackWarpVectorDeletesTable(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// rollbackWarpVectorDeletesTable drops warp_vector_deletes, but only while it
// is empty: each row is a deleted log whose vector is still in the vector
// store, and dropping it would leave that vector there for good.
func rollbackWarpVectorDeletesTable(tx *gorm.DB) error {
	if tx.Migrator().HasTable(&WarpVectorDelete{}) {
		var present []struct{ One int }
		if err := tx.Model(&WarpVectorDelete{}).Select("1 AS one").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check warp vector deletes before rollback: %w", err)
		}
		if len(present) > 0 {
			return fmt.Errorf("logs_add_warp_vector_deletes_table is non-rollbackable: warp_vector_deletes lists deleted logs whose vectors are still in the vector store; retry or clear them first if the rollback is genuinely intended")
		}
	}
	return tx.Migrator().DropTable(&WarpVectorDelete{})
}

// rollbackWarpTopicTables drops Warp's topic tables, but only while warp_topics
// is empty.
//
// Assignments and the unmatched pool are rebuilt from the logs, but topics are
// not: they outlive the requests they were built from, and each name came from
// a model call. Dropping a populated warp_topics deletes what cannot be rebuilt,
// so it is refused, the same way rollbackWarpConversationTables refuses saved
// chats. On PostgreSQL warp_topics is locked first, so no topic run can write
// between the probe and the drop.
func rollbackWarpTopicTables(tx *gorm.DB) error {
	if tx.Migrator().HasTable(&WarpTopic{}) {
		if tx.Dialector.Name() == "postgres" {
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := tx.Exec("LOCK TABLE warp_topics IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock warp topics before rollback: %w", err)
			}
		}
		var present []struct{ One int }
		if err := tx.Model(&WarpTopic{}).Select("1 AS one").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check warp topics before rollback: %w", err)
		}
		if len(present) > 0 {
			return fmt.Errorf("logs_add_warp_topic_tables is non-rollbackable: warp_topics holds topics that outlive the requests they were built from and cannot be rebuilt from the logs; clear them first if the rollback is genuinely intended")
		}
	}
	return tx.Migrator().DropTable(&WarpTopicUnmatched{}, &WarpTopicAssignment{}, &WarpTopic{})
}

// rollbackWarpConversationTables drops Warp's history tables, but only while
// they are empty.
//
// These hold user content, not schema: a saved conversation is something
// someone can reopen, so dropping a populated pair is deleting their data
// rather than reversing a migration. Empty is still reversible, which keeps a
// failed upgrade recoverable without putting saved chats at risk.
//
// The emptiness check is only worth anything if nothing can write between it
// and the DROP. Runtime chat writes take no migration lock - the advisory lock
// in triggerMigrations covers startup migrations only - so on PostgreSQL this
// takes ACCESS EXCLUSIVE on both tables first, under a bounded lock_timeout,
// and probes afterwards. Holding that lock, no insert can commit, so what the
// probe sees is what the DROP will destroy. SQLite serializes writers at the
// database level and needs no equivalent; the ClickHouse tables are a separate
// migration with no rollback.
//
// The probe is an existence check rather than a COUNT: counting a populated
// history table while holding ACCESS EXCLUSIVE would stall every reader and
// writer for the length of the scan, to answer a question that one row settles.
func rollbackWarpConversationTables(tx *gorm.DB) error {
	postgres := tx.Dialector.Name() == "postgres"
	if postgres {
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
	}
	// Names spelled out rather than derived: they are fixed by TableName(), and a
	// literal keeps this identifier out of any interpolation question.
	//
	// Lock order follows the writers: AppendWarpMessages locks the conversation
	// row first and then inserts messages, so the rollback acquires
	// warp_conversations before warp_messages. Taking them the other way round
	// is the textbook two-lock deadlock, with one side aborted by the server.
	// The drop below stays child-before-parent; only the locks follow the
	// writers, and lock order is independent of drop order.
	tables := []struct {
		model any
		name  string
	}{
		{&WarpConversation{}, "warp_conversations"},
		{&WarpMessage{}, "warp_messages"},
	}
	if postgres {
		for _, table := range tables {
			if !tx.Migrator().HasTable(table.model) {
				continue
			}
			if err := tx.Exec("LOCK TABLE " + table.name + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock warp history before rollback: %w", err)
			}
		}
	}
	for _, table := range tables {
		if !tx.Migrator().HasTable(table.model) {
			continue
		}
		var present []struct{ One int }
		if err := tx.Model(table.model).Select("1 AS one").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check warp history before rollback: %w", err)
		}
		if len(present) > 0 {
			return fmt.Errorf("logs_add_warp_conversation_tables is non-rollbackable: warp_conversations and warp_messages hold saved chats, and dropping them would delete that content rather than reverse a schema change; clear the history first if the rollback is genuinely intended")
		}
	}
	return tx.Migrator().DropTable(&WarpMessage{}, &WarpConversation{})
}

// warpMessageOutcomeColumns are the per-message outcome fields added after the
// conversation tables shipped: how the turn ended and what it cost.
var warpMessageOutcomeColumns = []struct{ column, field string }{
	{"finish_reason", "FinishReason"},
	{"total_tokens", "TotalTokens"},
	{"cost", "Cost"},
	// The structured question a turn ended with, kept alongside the other
	// outcome fields because it describes how the turn ended too.
	{"question_json", "QuestionJSON"},
}

// migrationAddWarpMessageOutcomeColumns adds finish_reason, total_tokens and
// cost to Warp's stored messages, so a partial answer stays marked partial when
// its thread is reopened and the history list can show what each thread cost.
//
// A separate step rather than a wider AutoMigrate in the migration that created
// the tables: applied ids are recorded and never re-run, so a database that
// already has warp_messages would keep the original column list forever and
// every insert naming one of these would fail.
func migrationAddWarpMessageOutcomeColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_warp_message_outcome_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			// Bounded, unlike logs_add_warp_conversation_tables: that one only
			// creates tables nothing can be holding a lock on, while ADD COLUMN
			// here waits behind any open read of warp_messages. An unbounded wait
			// blocks every later statement queued behind it, so a slow reader
			// stalls the boot instead of failing this migration and retrying.
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			mg := tx.Migrator()
			for _, column := range warpMessageOutcomeColumns {
				if mg.HasColumn(&WarpMessage{}, column.column) {
					continue
				}
				if err := mg.AddColumn(&WarpMessage{}, column.field); err != nil {
					return fmt.Errorf("add %s column: %w", column.column, err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackWarpMessageOutcomeColumns(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// rollbackWarpMessageOutcomeColumns drops the outcome columns, but only while
// nothing has been recorded in them.
//
// These annotate a transcript rather than holding it, so at first glance they
// look like pure schema. They are not: finish_reason is what marks an answer
// partial, and total_tokens/cost are the only record of what a saved chat cost.
// Dropping a populated set destroys that record - the chats stay readable, and
// every figure anyone might reconcile against is gone. Empty is still
// reversible, which keeps a failed upgrade recoverable.
func rollbackWarpMessageOutcomeColumns(tx *gorm.DB) error {
	mg := tx.Migrator()
	if mg.HasTable(&WarpMessage{}) {
		// Same shape as the table rollback: take the lock, then probe. The check
		// is only worth anything if nothing can commit between it and DropColumn,
		// and runtime chat writes take no migration lock - so a concurrent append
		// could land outcome data after a zero result and have it dropped.
		//
		// The probe is an existence check rather than a Count, because holding
		// ACCESS EXCLUSIVE through a scan of a populated warp_messages is an
		// outage to answer a question one row settles.
		if tx.Dialector.Name() == "postgres" {
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := tx.Exec("LOCK TABLE warp_messages IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock warp messages before rollback: %w", err)
			}
		}
		// Zero tokens and zero cost are what an unmigrated row reads as, so the
		// guard asks whether anything was actually written rather than whether
		// rows exist at all.
		var recorded []struct{ One int }
		if err := tx.Model(&WarpMessage{}).
			Select("1 AS one").
			Where("finish_reason <> '' OR total_tokens <> 0 OR cost <> 0 OR question_json <> ''").
			Limit(1).
			Find(&recorded).Error; err != nil {
			return fmt.Errorf("could not check recorded warp outcomes before rollback: %w", err)
		}
		if len(recorded) > 0 {
			return fmt.Errorf("logs_add_warp_message_outcome_columns is non-rollbackable: warp message(s) carry a recorded finish reason or usage, and dropping these columns would destroy that record rather than reverse a schema change; clear the history first if the rollback is genuinely intended")
		}
	}
	for _, column := range warpMessageOutcomeColumns {
		if !mg.HasColumn(&WarpMessage{}, column.column) {
			continue
		}
		if err := mg.DropColumn(&WarpMessage{}, column.field); err != nil {
			return fmt.Errorf("drop %s column: %w", column.column, err)
		}
	}
	return nil
}

// smallTableForPlainIndex decides when a logstore migration builds an index
// without CONCURRENTLY; see postgresconn.TableIsSmall. A variable only so tests
// can force the concurrent path.
var smallTableForPlainIndex = func(tx *gorm.DB, table string) (bool, error) {
	return postgresconn.TableIsSmall(tx, table, postgresconn.DefaultSmallTableMaxBytes, postgresconn.DefaultSmallTableMaxRows)
}

// migrationAddWarpConversationsUpdatedAtIndex adds the index the retention
// sweep needs.
//
// A migration of its own rather than a wider AutoMigrate in the step that
// created the tables: applied ids are recorded and never re-run, so an install
// that already has warp_conversations would never gain this index, and the
// hourly sweep would keep scanning the whole table there forever.
func migrationAddWarpConversationsUpdatedAtIndex(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_warp_conversations_updated_at_index"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	// No transaction: CREATE INDEX CONCURRENTLY cannot run inside one. The whole
	// point of this migration is that warp_conversations may already exist and be
	// large, and a plain CREATE INDEX holds its lock for the entire build - a
	// bounded lock_timeout caps the wait to acquire that lock, never the build,
	// so it does nothing for the outage it looks like it prevents.
	opts.UseTransaction = false
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			if tx.Dialector.Name() == "postgres" {
				// HasIndex reads pg_indexes, which lists an interrupted
				// CONCURRENTLY build by name even though pg_index.indisvalid is
				// false. Trusting it meant this migration recorded success while
				// leaving an index the planner will not use - and the retention
				// sweep's cross-owner `updated_at < cutoff` then scans the whole
				// table, which is the exact cost this index exists to avoid.
				//
				// An invalid remnant is dropped concurrently and rebuilt, matching
				// how ensureMetadataGINIndex recovers the same situation.
				indexValid := func() (bool, error) {
					var valid bool
					// Resolved through search_path, like every other statement here: a
					// bare relname match would find a same-named index in another schema
					// and skip the build for this one.
					if err := tx.Raw(`
						SELECT COALESCE(bool_and(pi.indisvalid), false)
						FROM pg_index pi
						WHERE pi.indexrelid = to_regclass('idx_warp_conversations_updated_at')
						  AND pi.indrelid = to_regclass('warp_conversations')
					`).Scan(&valid).Error; err != nil {
						return false, fmt.Errorf("check warp_conversations updated_at index validity: %w", err)
					}
					return valid, nil
				}
				valid, err := indexValid()
				if err != nil {
					return err
				}
				if !valid {
					// A build another node is still running reads as INVALID too;
					// wait for it rather than drop it (see pgWaitForIndexBuild).
					waited, err := pgWaitForIndexBuild(ctx, tx.Statement.ConnPool, "idx_warp_conversations_updated_at")
					if err != nil {
						return err
					}
					if waited {
						if valid, err = indexValid(); err != nil {
							return err
						}
					}
				}
				if valid {
					return nil
				}
				// A small table (always the case on an upgrade that just created it)
				// gets a plain build under a bounded lock wait. CONCURRENTLY waits for
				// every older transaction in the database, so on a rolling upgrade it
				// would wait out each old replica's long logs query and stall boot.
				small, err := smallTableForPlainIndex(tx, "warp_conversations")
				if err != nil {
					return fmt.Errorf("check size of warp_conversations: %w", err)
				}
				if small {
					return postgresconn.ExecWithBoundedLock(tx, "index idx_warp_conversations_updated_at",
						`DROP INDEX IF EXISTS idx_warp_conversations_updated_at`,
						`CREATE INDEX IF NOT EXISTS idx_warp_conversations_updated_at ON warp_conversations (updated_at DESC)`)
				}
				// Safe when it does not exist; necessary when it exists but is invalid.
				if err := tx.Exec(`DROP INDEX CONCURRENTLY IF EXISTS idx_warp_conversations_updated_at`).Error; err != nil {
					return fmt.Errorf("drop invalid warp_conversations updated_at index: %w", err)
				}
			} else if mg.HasIndex(&WarpConversation{}, "idx_warp_conversations_updated_at") {
				return nil
			}
			if tx.Dialector.Name() == "postgres" {
				// IF NOT EXISTS because CONCURRENTLY can fail partway and leave an
				// invalid index behind; a re-run then has something to find.
				if err := tx.Exec(`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_warp_conversations_updated_at ON warp_conversations (updated_at DESC)`).Error; err != nil {
					return fmt.Errorf("create warp_conversations updated_at index: %w", err)
				}
				return nil
			}
			// SQLite and the rest: no CONCURRENTLY, and no concurrent writers to
			// block either, so the migrator's own path is right.
			if err := mg.CreateIndex(&WarpConversation{}, "idx_warp_conversations_updated_at"); err != nil {
				return fmt.Errorf("create warp_conversations updated_at index: %w", err)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			// Purely an access path: dropping it costs performance, never content.
			tx = tx.WithContext(ctx)
			mg := tx.Migrator()
			if !mg.HasIndex(&WarpConversation{}, "idx_warp_conversations_updated_at") {
				return nil
			}
			if tx.Dialector.Name() == "postgres" {
				return tx.Exec(`DROP INDEX CONCURRENTLY IF EXISTS idx_warp_conversations_updated_at`).Error
			}
			return mg.DropIndex(&WarpConversation{}, "idx_warp_conversations_updated_at")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// migrationAddEmbeddingInputColumn adds the embedding_input column to the logs table.
func migrationAddEmbeddingInputColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_embedding_input_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "embedding_input")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &Log{}, "embedding_input")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding embedding_input column: %s", err.Error())
	}
	return nil
}

// migrationAddLiveSessionColumn adds the live_session column to the logs table: a GPT Live
// session's typed log payload (transcript, delegations, voice and backend cost).
func migrationAddLiveSessionColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_live_session_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "live_session")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &Log{}, "live_session")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding live session column: %s", err.Error())
	}
	return nil
}

// migrationAddAgentRawPayloadColumns adds lossless raw bodies separately from typed payloads.
func migrationAddAgentRawPayloadColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "agent_logs_add_raw_payload_columns",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, field := range []string{"RawRequest", "RawResponse"} {
				if err := addColumnIfNotExists(tx, logger, &AgentLog{}, field); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("agent_logs_add_raw_payload_columns is non-rollbackable: dropping raw payload columns would delete recorded transport bodies")
		},
	}})
	return m.Migrate()
}

// migrationAddMatViewRefreshStateTable creates matview_refresh_state, the
// cluster-wide record of when each materialized view last refreshed successfully
// (see matViewRefreshStateDDL). Materialized views exist only on Postgres, so on
// other dialects the migration records itself without creating anything. The
// table is new and touches no existing table, so it takes no lock on logs.
func migrationAddMatViewRefreshStateTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_matview_refresh_state_table"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			return tx.WithContext(ctx).Exec(matViewRefreshStateDDL).Error
		},
		Rollback: func(tx *gorm.DB) error {
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			return tx.WithContext(ctx).Exec("DROP TABLE IF EXISTS matview_refresh_state").Error
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while creating matview_refresh_state table: %w", err)
	}
	return nil
}

// migrationAddIsPassthroughColumn adds the is_passthrough column to the logs table. A passthrough
// call is stored under the request type its route was inferred as (chat_completion, responses, ...)
// and tagged with this flag; rows written before it keep object_type=passthrough. A constant
// default, so the ALTER does not rewrite the table on Postgres.
func migrationAddIsPassthroughColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_is_passthrough_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{isPassthroughColumnMigration(ctx, logger)})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while adding is_passthrough column: %s", err.Error())
	}
	return nil
}

// isPassthroughColumnMigration bounds its lock wait like every logs DDL (see boundDDLLockWait). Its
// rollback deliberately keeps the column: is_passthrough is the only marker of a passthrough row
// stored under its inferred type, dropping it would make those rows indistinguishable from typed
// requests, and older code ignores an extra column with a default.
func isPassthroughColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	return &migrator.Migration{
		ID: "logs_add_is_passthrough_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "is_passthrough")
		},
		Rollback: func(tx *gorm.DB) error {
			return nil
		},
	}
}

// migrationAddMethodColumnToMCPToolLogs adds the column naming a prompt or resource read; tool calls
// leave it null, so existing rows need no backfill.
func migrationAddMethodColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_method_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &MCPToolLog{}, "method")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumnIfExists(tx.WithContext(ctx), logger, &MCPToolLog{}, "method")
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// migrationAddRoundTripIDColumnToMCPToolLogs adds the column linking the rounds of an MCP gateway tool call
// that asked its caller for input; other rows leave it null, so there is no backfill. Postgres builds its index
// concurrently through performanceIndexes; other dialects create it here.
func migrationAddRoundTripIDColumnToMCPToolLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "mcp_tool_logs_add_round_trip_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{roundTripIDColumnMigration(ctx, logger)})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// roundTripIDColumnMigration refuses its rollback while round_trip_id holds a value: the links between a call's
// rounds cannot be recaptured once dropped.
func roundTripIDColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	return &migrator.Migration{
		ID: "mcp_tool_logs_add_round_trip_id_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &MCPToolLog{}, "round_trip_id"); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasIndex(&MCPToolLog{}, "idx_mcp_logs_round_trip_id") {
				if err := tx.Migrator().CreateIndex(&MCPToolLog{}, "idx_mcp_logs_round_trip_id"); err != nil {
					return fmt.Errorf("create idx_mcp_logs_round_trip_id index: %w", err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := refuseRollbackWhileRecorded(tx, "mcp_tool_logs_add_round_trip_id_column", []any{&MCPToolLog{}}, "round_trip_id"); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &MCPToolLog{}, "round_trip_id")
		},
	}
}

// migrationAddCallerCorrelationIDColumnToAgentLogs adds the column linking a subagent's operation to the A2A task of
// the agent that delegated it. Older rows leave it null, so there is no backfill. Postgres builds its index
// concurrently through performanceIndexes; other dialects create it here.
func migrationAddCallerCorrelationIDColumnToAgentLogs(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "agent_logs_add_caller_correlation_id_column"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{callerCorrelationIDColumnMigration(ctx, logger)})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// callerCorrelationIDColumnMigration refuses its rollback while caller_correlation_id holds a value: the link from
// a subagent's operation to its caller cannot be recaptured once dropped.
func callerCorrelationIDColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	return &migrator.Migration{
		ID: "agent_logs_add_caller_correlation_id_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &AgentLog{}, "caller_correlation_id"); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasIndex(&AgentLog{}, "idx_agent_logs_caller_correlation_id") {
				if err := tx.Migrator().CreateIndex(&AgentLog{}, "idx_agent_logs_caller_correlation_id"); err != nil {
					return fmt.Errorf("create idx_agent_logs_caller_correlation_id index: %w", err)
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := refuseRollbackWhileRecorded(tx, "agent_logs_add_caller_correlation_id_column", []any{&AgentLog{}}, "caller_correlation_id"); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &AgentLog{}, "caller_correlation_id")
		},
	}
}

// traceLinkColumns are the columns a pushed trace is matched on, per gateway table.
var traceLinkColumns = []struct {
	model   any
	columns []string
	indexes []string
}{
	{&Log{}, []string{"trace_id", "parent_span_id", "provider_response_id", "input_fingerprint"}, []string{"idx_logs_trace_id", "idx_logs_provider_response_id"}},
	{&MCPToolLog{}, []string{"trace_id", "parent_span_id"}, []string{"idx_mcp_logs_trace_id"}},
}

// migrationAddTraceLinkColumns adds the columns that attach a gateway LLM or MCP call to a trace an
// SDK pushed. Older rows leave them null, so there is no backfill. Each is a nullable column with no
// default, a catalog change on Postgres, taken under a bounded lock wait because ADD COLUMN queues
// behind open transactions on these busy tables. Postgres builds the indexes concurrently through
// performanceIndexes; other dialects create them here.
func migrationAddTraceLinkColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_trace_link_columns"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{traceLinkColumnsMigration(ctx, logger)})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// traceLinkColumnsMigration refuses its rollback while any link column holds a value: which trace a
// gateway call belonged to cannot be recaptured once dropped.
func traceLinkColumnsMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	const id = "logs_add_trace_link_columns"
	return &migrator.Migration{
		ID: id,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, table := range traceLinkColumns {
				for _, column := range table.columns {
					if err := addColumnIfNotExists(tx, logger, table.model, column); err != nil {
						return err
					}
				}
				if tx.Dialector.Name() == "postgres" {
					continue
				}
				for _, index := range table.indexes {
					if tx.Migrator().HasIndex(table.model, index) {
						continue
					}
					if err := tx.Migrator().CreateIndex(table.model, index); err != nil {
						return fmt.Errorf("create %s index: %w", index, err)
					}
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			for _, table := range traceLinkColumns {
				if err := refuseRollbackWhileRecorded(tx, id, []any{table.model}, table.columns...); err != nil {
					return err
				}
			}
			for _, table := range traceLinkColumns {
				for _, index := range table.indexes {
					if !tx.Migrator().HasIndex(table.model, index) {
						continue
					}
					if err := tx.Migrator().DropIndex(table.model, index); err != nil {
						return fmt.Errorf("drop %s index: %w", index, err)
					}
				}
				for _, column := range table.columns {
					if err := dropColumnIfExists(tx, logger, table.model, column); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
}

// rollbackTraceSpanRowIDIndex drops the row id index this migration made. On Postgres the migration
// made none (performanceIndexes builds it concurrently), and a plain DROP INDEX there would take an
// ACCESS EXCLUSIVE lock on a live trace table, so the index is left to its owner.
func rollbackTraceSpanRowIDIndex(tx *gorm.DB) error {
	const index = "idx_trace_spans_row_id"
	if tx.Dialector.Name() == "postgres" || !tx.Migrator().HasIndex(&TraceSpan{}, index) {
		return nil
	}
	return tx.Migrator().DropIndex(&TraceSpan{}, index)
}

// migrationAddTraceExperimentsTable creates trace_experiments, the experiments SDKs register. It is
// a new table, so no existing table is locked.
func migrationAddTraceExperimentsTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "add_trace_experiments_table"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&TraceExperiment{})
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("%s is non-rollbackable: dropping the table would delete the names of registered experiments", migrationName)
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// migrationAddTraceSpanRowIDIndex indexes trace_spans.row_id, the id Braintrust addresses a span by
// when it sends feedback or a comment. A database that created trace_spans before the column was
// indexed gets the index here. Postgres builds it concurrently through performanceIndexes, since
// the table may already hold spans.
func migrationAddTraceSpanRowIDIndex(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "trace_spans_add_row_id_index"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	const index = "idx_trace_spans_row_id"
	m := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() == "postgres" || tx.Migrator().HasIndex(&TraceSpan{}, index) {
				return nil
			}
			return tx.Migrator().CreateIndex(&TraceSpan{}, index)
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackTraceSpanRowIDIndex(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// migrationAddTraceUploadToken adds trace_uploads.token, the random token an upload URL must carry
// when the upload's id is derived from its content and so can be computed by others.
func migrationAddTraceUploadToken(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "trace_uploads_add_token"
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Migrator().HasColumn(&TraceUpload{}, "token") {
				return nil
			}
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return tx.Migrator().AddColumn(&TraceUpload{}, "Token")
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("%s is non-rollbackable: dropping the column would make pending upload URLs unusable", migrationName)
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// migrationAddTraceTables creates the tables behind SDK trace ingest: received parts, folded spans,
// links to gateway rows, the per-trace rollup, scores, comments and uploads. AutoMigrate creates
// each table with the indexes its struct tags declare and only what does not exist yet, so a rerun
// after a partial apply is a no-op. All are new tables, so no existing table is locked.
func migrationAddTraceTables(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "add_trace_tables"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return tx.AutoMigrate(traceModels()...)
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("%s is non-rollbackable: the trace tables hold ingested spans, scores and comments, and dropping them would delete that content rather than reverse a schema change", migrationName)
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// migrationCreateRelayLogsTable creates the Relay Logs table with the indexes its
// struct tags declare, as agent_logs_init does: AutoMigrate creates the table and
// only the indexes that do not exist yet, so a rerun after a partial apply is a
// no-op. A new table, so it takes no lock on any existing one.
func migrationCreateRelayLogsTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "add_relay_logs_table"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return tx.AutoMigrate(&RelayLog{})
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("%s is non-rollbackable: relay_logs holds recorded call history and charges, and dropping it would delete that content rather than reverse a schema change", migrationName)
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// migrationAddRelayLogSessionID adds the session_id column, so a relay call carries the same
// session identity LLM and MCP rows record for correlation.
//
// Only the column is added here on Postgres, as logs_add_session_id_column does: a nullable
// column with no default is a catalog change, while an in-migration CREATE INDEX would scan a
// populated relay_logs under a lock that blocks inserts, and boot waits on it. The index is built
// CONCURRENTLY by ensurePerformanceIndexes (an entry appended to performanceIndexes) after
// migrations. SQLite builds it here. A fresh database gets it from the model's index tag when the
// table is created.
func migrationAddRelayLogSessionID(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_add_session_id",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &RelayLog{}, "SessionID"); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasIndex(&RelayLog{}, "idx_relay_logs_session_id") {
				if err := tx.Migrator().CreateIndex(&RelayLog{}, "idx_relay_logs_session_id"); err != nil {
					return fmt.Errorf("create relay_logs session_id index: %w", err)
				}
			}
			return nil
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_add_session_id is non-rollbackable: dropping the column would lose the session identity recorded on existing rows")
		},
	}})
	return m.Migrate()
}

// migrationRelayLogJobColumns adds job_debug (how a job row's job was polled) and widens job_status
// to text (a job's status is any string the upstream reports; one past 64 characters failed the job
// row's insert, so the job was polled again forever). Both are metadata-only on Postgres: a nullable
// column with no default or index, and varchar to text with no rewrite. One migration, so
// relay_logs is locked once. SQLite does not enforce the length, so only the column is added there.
func migrationRelayLogJobColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_add_job_debug_widen_job_status",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := addColumnIfNotExists(tx, logger, &RelayLog{}, "JobDebug"); err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			return tx.Exec("ALTER TABLE relay_logs ALTER COLUMN job_status TYPE TEXT").Error
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_add_job_debug_widen_job_status is non-rollbackable: dropping job_debug or narrowing job_status would lose recorded job details")
		},
	}})
	return m.Migrate()
}

// migrationRelayLogWidenJobID makes relay_logs.job_id text, as batch_jobs keeps the id: an upstream
// job id has no length cap, and one past 255 bytes failed the start and job rows' inserts on
// Postgres, so the job never finished settling. varchar to text is metadata-only on Postgres (no
// rewrite, index kept); SQLite does not enforce the length.
func migrationRelayLogWidenJobID(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_widen_job_id",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return tx.Exec("ALTER TABLE relay_logs ALTER COLUMN job_id TYPE TEXT").Error
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_widen_job_id is non-rollbackable: narrowing job_id would cut recorded job ids")
		},
	}})
	return m.Migrate()
}

// migrationAddRelayLogCorrelationColumns adds parent_request_id and agent_correlation_id, so a
// relay call carries the same caller correlation an LLM row records: the baggage session-id that
// names its parent, and x-bf-agent-correlation-id. As relay_logs_add_session_id does, Postgres
// gets only the columns here and its indexes from ensurePerformanceIndexes; SQLite builds them here.
func migrationAddRelayLogCorrelationColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_add_correlation_columns",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, column := range []struct{ field, index string }{
				{"ParentRequestID", "idx_relay_logs_parent_request_id"},
				{"AgentCorrelationID", "idx_relay_logs_agent_correlation_id"},
			} {
				if err := addColumnIfNotExists(tx, logger, &RelayLog{}, column.field); err != nil {
					return err
				}
				if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasIndex(&RelayLog{}, column.index) {
					if err := tx.Migrator().CreateIndex(&RelayLog{}, column.index); err != nil {
						return fmt.Errorf("create relay_logs %s index: %w", column.index, err)
					}
				}
			}
			return nil
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_add_correlation_columns is non-rollbackable: dropping the columns would lose the correlation recorded on existing rows")
		},
	}})
	return m.Migrate()
}

// migrationAddRelayLogLargePayloadResponse adds is_large_payload_response, which marks a row whose
// reply was forwarded past the large-payload response threshold and is kept as a preview, as the
// column of that name marks an LLM row. A boolean with a constant default is a catalog change.
func migrationAddRelayLogLargePayloadResponse(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_add_large_payload_response",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &RelayLog{}, "IsLargePayloadResponse")
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_add_large_payload_response is non-rollbackable: dropping the column would lose which rows hold a preview")
		},
	}})
	return m.Migrate()
}

// migrationAddRelayLogObjectColumns adds the columns the hybrid store uses to keep a Relay
// Logs row's full bodies in object storage, as agent_logs_add_raw_payload_columns does for
// Agent logs: a separate step, so a database that already ran add_relay_logs_table gets them.
func migrationAddRelayLogObjectColumns(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "relay_logs_add_object_columns",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			for _, field := range []string{"PayloadReference", "HasObject"} {
				if err := addColumnIfNotExists(tx, logger, &RelayLog{}, field); err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("relay_logs_add_object_columns is non-rollbackable: dropping the object columns would orphan the bodies already offloaded")
		},
	}})
	return m.Migrate()
}

// clientIPColumnModels are the log tables that carry client_ip.
var clientIPColumnModels = []any{&Log{}, &MCPToolLog{}, &RelayLog{}}

// migrationAddClientIPColumn adds client_ip to logs, mcp_tool_logs and relay_logs.
func migrationAddClientIPColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	return migrator.New(db, &opts, []*migrator.Migration{clientIPColumnMigration(ctx, logger)}).Migrate()
}

func clientIPColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	eachTable := func(tx *gorm.DB, apply func(*gorm.DB, schemas.Logger, interface{}, string) error) error {
		tx = tx.WithContext(ctx)
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
		for _, model := range clientIPColumnModels {
			if err := apply(tx, logger, model, "ClientIP"); err != nil {
				return err
			}
		}
		return nil
	}
	return &migrator.Migration{
		ID:      "logs_add_client_ip_column",
		Migrate: func(tx *gorm.DB) error { return eachTable(tx, addColumnIfNotExists) },
		Rollback: func(tx *gorm.DB) error {
			if err := refuseRollbackWhileRecorded(tx.WithContext(ctx), "logs_add_client_ip_column", clientIPColumnModels, "client_ip"); err != nil {
				return err
			}
			return eachTable(tx, dropColumnIfExists)
		},
	}
}

// refuseRollbackWhileRecorded returns an error when any of columns holds a value on any of models. Caller identity
// cannot be recaptured after the fact, so dropping a populated column deletes data rather than reversing a schema change.
//
// On PostgreSQL it first takes the ACCESS EXCLUSIVE lock DROP COLUMN needs anyway, on every table at once and bounded by
// boundDDLLockWait, so a writer cannot commit a value between the check and the drop. The lock lasts until the
// migration's transaction ends. Without an index on the column, proving it empty reads the whole table while every
// reader and writer waits, so a statement timeout bounds the check too: a scan that runs over it fails the rollback
// before any column is dropped.
func refuseRollbackWhileRecorded(tx *gorm.DB, migrationID string, models []any, columns ...string) error {
	migrator := tx.Migrator()
	if tx.Dialector.Name() == "postgres" {
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL statement_timeout = '30s'").Error; err != nil {
			return fmt.Errorf("could not bound the recorded-value check for %s: %w", migrationID, err)
		}
		tables := make([]string, 0, len(models))
		for _, model := range models {
			if !migrator.HasTable(model) {
				continue
			}
			stmt := &gorm.Statement{DB: tx}
			if err := stmt.Parse(model); err != nil {
				return fmt.Errorf("could not resolve the table for %T before rolling back %s: %w", model, migrationID, err)
			}
			tables = append(tables, stmt.Quote(stmt.Schema.Table))
		}
		if len(tables) > 0 {
			if err := tx.Exec("LOCK TABLE " + strings.Join(tables, ", ") + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock the log tables before rolling back %s: %w", migrationID, err)
			}
		}
	}
	for _, model := range models {
		if !migrator.HasTable(model) {
			continue
		}
		for _, column := range columns {
			if !migrator.HasColumn(model, column) {
				continue
			}
			var present []struct{ One int }
			if err := tx.Model(model).Select("1 AS one").Where(column + " IS NOT NULL").Limit(1).Find(&present).Error; err != nil {
				return fmt.Errorf("could not check %T.%s before rolling back %s: %w", model, column, migrationID, err)
			}
			if len(present) > 0 {
				return fmt.Errorf("%s is non-rollbackable: %T.%s holds recorded values that cannot be recaptured, and dropping it would delete them; clear the column first if the rollback is genuinely intended", migrationID, model, column)
			}
		}
	}
	return nil
}

// userEmailColumnModels are the log tables that carry user_email.
var userEmailColumnModels = []any{&Log{}, &MCPToolLog{}, &RelayLog{}}

// migrationAddUserEmailColumn adds user_email to logs, mcp_tool_logs and relay_logs.
func migrationAddUserEmailColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	return migrator.New(db, &opts, []*migrator.Migration{userEmailColumnMigration(ctx, logger)}).Migrate()
}

func userEmailColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	eachTable := func(tx *gorm.DB, apply func(*gorm.DB, schemas.Logger, interface{}, string) error) error {
		tx = tx.WithContext(ctx)
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
		for _, model := range userEmailColumnModels {
			if err := apply(tx, logger, model, "UserEmail"); err != nil {
				return err
			}
		}
		return nil
	}
	return &migrator.Migration{
		ID:      "logs_add_user_email_column",
		Migrate: func(tx *gorm.DB) error { return eachTable(tx, addColumnIfNotExists) },
		Rollback: func(tx *gorm.DB) error {
			if err := refuseRollbackWhileRecorded(tx.WithContext(ctx), "logs_add_user_email_column", userEmailColumnModels, "user_email"); err != nil {
				return err
			}
			return eachTable(tx, dropColumnIfExists)
		},
	}
}

// migrationAddComplexitySuggestionTables creates the storage for the
// complexity router's phrase suggestions: the suggestions, the runs that wrote
// them, and the retry list of captured request vectors whose delete failed.
// See complexitysuggestions.go.
func migrationAddComplexitySuggestionTables(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "logs_add_model_routing_suggestion_tables"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	// Transactional so a boot that dies part-way leaves none of the three. No
	// boundDDLLockWait: this only creates tables that do not exist yet.
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&ComplexitySuggestion{}, &ComplexitySuggestionRun{}, &ComplexityVectorDelete{})
		},
		Rollback: func(tx *gorm.DB) error {
			return rollbackComplexitySuggestionTables(tx.WithContext(ctx))
		},
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error running %s migration: %s", migrationName, err.Error())
	}
	return nil
}

// rollbackComplexitySuggestionTables drops the suggestion tables, but only
// while model_routing_suggestions and model_routing_vector_deletes are empty. A
// suggestion row carries the user's accept and dismiss decisions, which no
// rerun can rebuild; a vector delete row is a deleted log whose vector is
// still in the vector store, and dropping it would leave the vector there for
// good. The runs table is history only and is not checked. On PostgreSQL both
// are locked first, so nothing can write between the check and the DROP.
func rollbackComplexitySuggestionTables(tx *gorm.DB) error {
	guarded := []struct {
		model  any
		table  string
		reason string
	}{
		{&ComplexitySuggestion{}, "model_routing_suggestions", "model_routing_suggestions holds accepted and dismissed suggestions that cannot be rebuilt from the logs"},
		{&ComplexityVectorDelete{}, "model_routing_vector_deletes", "model_routing_vector_deletes lists deleted logs whose vectors are still in the vector store"},
	}
	for _, g := range guarded {
		if !tx.Migrator().HasTable(g.model) {
			continue
		}
		if tx.Dialector.Name() == "postgres" {
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := tx.Exec("LOCK TABLE " + g.table + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock %s before rollback: %w", g.table, err)
			}
		}
		var present []struct{ One int }
		if err := tx.Model(g.model).Select("1 AS one").Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check %s before rollback: %w", g.table, err)
		}
		if len(present) > 0 {
			return fmt.Errorf("logs_add_model_routing_suggestion_tables is non-rollbackable: %s; clear it first if the rollback is genuinely intended", g.reason)
		}
	}
	return tx.Migrator().DropTable(&ComplexityVectorDelete{}, &ComplexitySuggestionRun{}, &ComplexitySuggestion{})
}

// retentionAutovacuumTables are the tables the retention cleaner deletes from on
// a schedule (the keys of retentionAdvisoryLockKeys), in a fixed order.
var retentionAutovacuumTables = []string{"logs", "mcp_tool_logs", "relay_logs", "warp_topic_assignments", "warp_topic_unmatched"}

// retentionAutovacuumOptions are the storage parameters set on each retention
// table, written as Postgres reports them in pg_class.reloptions.
var retentionAutovacuumOptions = []string{"autovacuum_vacuum_scale_factor=0.01", "autovacuum_vacuum_threshold=10000"}

// retentionAutovacuumOptionNames returns the parameter names of
// retentionAutovacuumOptions, so rollback resets exactly what migrate set.
func retentionAutovacuumOptionNames() []string {
	names := make([]string, 0, len(retentionAutovacuumOptions))
	for _, opt := range retentionAutovacuumOptions {
		name, _, _ := strings.Cut(opt, "=")
		names = append(names, name)
	}
	return names
}

// migrationTuneRetentionAutovacuum makes autovacuum keep up with retention on
// Postgres. Retention deletes expired rows every hour, and a DELETE only leaves
// dead tuples; autovacuum turns them into reusable space, but by default it
// waits for 20% of a table to be dead. On a 50M-row logs table that is 10M dead
// rows, so the table and its indexes keep growing between vacuums even though
// the live row count is steady. Vacuuming after 1% (plus 10000 rows, so small
// tables are not vacuumed constantly) bounds that bloat. This does not hand
// space back to the filesystem; only VACUUM FULL or pg_repack do, and VACUUM
// FULL locks the table for its whole rewrite, so it is never run automatically.
func migrationTuneRetentionAutovacuum(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	return migrator.New(db, &opts, []*migrator.Migration{retentionAutovacuumMigration(ctx, logger)}).Migrate()
}

// retentionAutovacuumMigration sets or resets the autovacuum parameters on every
// retention table that exists. ALTER TABLE ... SET/RESET takes SHARE UPDATE
// EXCLUSIVE, which does not block reads or writes; boundDDLLockWait caps the wait
// behind a running vacuum so the migration retries instead of queueing.
func retentionAutovacuumMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	eachTable := func(tx *gorm.DB, stmt func(table string) string) error {
		tx = tx.WithContext(ctx)
		if tx.Dialector.Name() != "postgres" {
			return nil
		}
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
		for _, table := range retentionAutovacuumTables {
			var exists bool
			if err := tx.Raw("SELECT to_regclass(?) IS NOT NULL", table).Scan(&exists).Error; err != nil {
				return err
			}
			if !exists {
				logger.Debug("[logstore] %s does not exist; skipping autovacuum settings", table)
				continue
			}
			if err := tx.Exec(stmt(table)).Error; err != nil {
				return fmt.Errorf("could not set autovacuum parameters on %s: %w", table, err)
			}
		}
		return nil
	}
	return &migrator.Migration{
		ID: "logs_tune_retention_autovacuum",
		Migrate: func(tx *gorm.DB) error {
			return eachTable(tx, func(table string) string {
				return "ALTER TABLE " + table + " SET (" + strings.Join(retentionAutovacuumOptions, ", ") + ")"
			})
		},
		Rollback: func(tx *gorm.DB) error {
			return eachTable(tx, func(table string) string {
				return "ALTER TABLE " + table + " RESET (" + strings.Join(retentionAutovacuumOptionNames(), ", ") + ")"
			})
		},
	}
}

// objectStoreIDColumnModels are the tables whose payloads can be offloaded to object storage.
var objectStoreIDColumnModels = []any{&Log{}, &MCPToolLog{}, &AgentLog{}, &RelayLog{}}

// migrationAddObjectStoreIDColumn adds object_store_id, naming the bucket a row's payload went to.
func migrationAddObjectStoreIDColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	return migrator.New(db, &opts, []*migrator.Migration{objectStoreIDColumnMigration(ctx, logger)}).Migrate()
}

func objectStoreIDColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	eachTable := func(tx *gorm.DB, apply func(*gorm.DB, schemas.Logger, interface{}, string) error) error {
		tx = tx.WithContext(ctx)
		if err := boundDDLLockWait(tx); err != nil {
			return err
		}
		for _, model := range objectStoreIDColumnModels {
			if err := apply(tx, logger, model, "ObjectStoreID"); err != nil {
				return err
			}
		}
		return nil
	}
	return &migrator.Migration{
		ID:      "logs_add_object_store_id_column",
		Migrate: func(tx *gorm.DB) error { return eachTable(tx, addColumnIfNotExists) },
		Rollback: func(tx *gorm.DB) error {
			// Dropping recorded ids would send every peer row's reads to the local bucket.
			if err := refuseRollbackWhileRecorded(tx.WithContext(ctx), "logs_add_object_store_id_column", objectStoreIDColumnModels, "object_store_id"); err != nil {
				return err
			}
			return eachTable(tx, dropColumnIfExists)
		},
	}
}

// migrationAddSafeguardsColumn adds the safeguards column to logs.
func migrationAddSafeguardsColumn(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	return migrator.New(db, &opts, []*migrator.Migration{safeguardsColumnMigration(ctx, logger)}).Migrate()
}

func safeguardsColumnMigration(ctx context.Context, logger schemas.Logger) *migrator.Migration {
	return &migrator.Migration{
		ID: "logs_add_safeguards_column",
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &Log{}, "safeguards")
		},
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			// Recorded verdicts cannot be regenerated, so the column is only dropped while empty.
			if err := refuseRollbackWhileRecorded(tx, "logs_add_safeguards_column", []any{&Log{}}, "safeguards"); err != nil {
				return err
			}
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return dropColumnIfExists(tx, logger, &Log{}, "safeguards")
		},
	}
}

// migrationAddTraceSpanTotalReported adds trace_spans.total_reported, which tells a token total an
// SDK sent from one derived from prompt plus completion, to a database that created trace_spans
// before the column existed. A new column with a default, so it takes no long lock.
func migrationAddTraceSpanTotalReported(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	migrationName := "trace_spans_add_total_reported"
	logger.Info("[logstore] starting migration %s", migrationName)
	defer logger.Info("[logstore] finished migration %s", migrationName)
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: migrationName,
		Migrate: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			return addColumnIfNotExists(tx, logger, &TraceSpan{}, "total_reported")
		},
		Rollback: func(tx *gorm.DB) error { return traceSpanTotalReportedRollback(ctx, tx, logger) },
	}})
	if err := m.Migrate(); err != nil {
		return fmt.Errorf("error while running db migration %s: %w", migrationName, err)
	}
	return nil
}

// traceSpanTotalReportedRollback drops trace_spans.total_reported unless a span records an explicit
// total. Once a span's parts have expired the flag is the only record that its total was sent, and
// a span read back without it would add its prompt and completion tokens to the total again.
func traceSpanTotalReportedRollback(ctx context.Context, tx *gorm.DB, logger schemas.Logger) error {
	tx = tx.WithContext(ctx)
	if tx.Migrator().HasColumn(&TraceSpan{}, "total_reported") {
		// The probe's own ACCESS SHARE lock lets a writer commit total_reported=true after it
		// returns empty, and the drop would then lose that flag. Take the lock first and hold it
		// through the drop; a populated trace_spans is an outage for the length of the probe, which
		// is an existence check for that reason.
		if tx.Dialector.Name() == "postgres" {
			if err := boundDDLLockWait(tx); err != nil {
				return err
			}
			if err := tx.Exec("LOCK TABLE trace_spans IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return fmt.Errorf("could not lock trace_spans before rolling back trace_spans_add_total_reported: %w", err)
			}
			// The lock wait is bounded above; this bounds the probe that runs under the lock, since
			// the column has no index and an empty answer reads the whole table.
			if err := tx.Exec("SET LOCAL statement_timeout = '30s'").Error; err != nil {
				return fmt.Errorf("could not bound the total_reported check before rolling back trace_spans_add_total_reported: %w", err)
			}
		}
		var present []struct{ One int }
		if err := tx.Model(&TraceSpan{}).Select("1 AS one").Where("total_reported = ?", true).Limit(1).Find(&present).Error; err != nil {
			return fmt.Errorf("could not check trace_spans.total_reported before rolling back trace_spans_add_total_reported: %w", err)
		}
		if len(present) > 0 {
			return fmt.Errorf("trace_spans_add_total_reported is non-rollbackable: trace_spans.total_reported records which spans carry an explicit total, and dropping it would lose that; clear the column first if the rollback is genuinely intended")
		}
	}
	if err := dropColumnIfExists(tx, logger, &TraceSpan{}, "total_reported"); err != nil {
		return err
	}
	return restoreTraceSpanIndexes(tx)
}

// restoreTraceSpanIndexes recreates any index the model declares that trace_spans lost. On
// SQLite, dropping a column rebuilds the table and leaves its standalone indexes behind, and a
// later upgrade does not recreate them because the migration that made them stays recorded.
// PostgreSQL and MySQL keep the indexes of the other columns, and a build there would run under
// the table lock of the rollback transaction, so only SQLite repairs here.
func restoreTraceSpanIndexes(tx *gorm.DB) error {
	if tx.Dialector.Name() != "sqlite" {
		return nil
	}
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(&TraceSpan{}); err != nil {
		return err
	}
	for _, index := range stmt.Schema.ParseIndexes() {
		if tx.Migrator().HasIndex(&TraceSpan{}, index.Name) {
			continue
		}
		if err := tx.Migrator().CreateIndex(&TraceSpan{}, index.Name); err != nil {
			return fmt.Errorf("could not recreate index %s on trace_spans: %w", index.Name, err)
		}
	}
	return nil
}
