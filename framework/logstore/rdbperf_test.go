package logstore

import (
	"context"
	"fmt"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testLogger struct{}

func (testLogger) Debug(string, ...any)                   {}
func (testLogger) Info(string, ...any)                    {}
func (testLogger) Warn(string, ...any)                    {}
func (testLogger) Error(string, ...any)                   {}
func (testLogger) Fatal(string, ...any)                   {}
func (testLogger) SetLevel(schemas.LogLevel)              {}
func (testLogger) SetOutputType(schemas.LoggerOutputType) {}
func (testLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func newTestSQLiteStore(t *testing.T) *RDBLogStore {
	t.Helper()

	store, err := newSqliteLogStore(context.Background(), &SQLiteConfig{
		Path: filepath.Join(t.TempDir(), "logs.db"),
	}, testLogger{})
	if err != nil {
		t.Fatalf("newSqliteLogStore() error = %v", err)
	}
	return store
}

func TestCancelledStatusIncludedInLogAggregates(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	cost := 0.01
	successLatency := 100.0
	errorLatency := 200.0
	cancelledLatency := 300.0
	processingLatency := 400.0

	entries := []*Log{
		{
			ID:          "aggregate-success",
			Timestamp:   base,
			Object:      "chat.completion",
			Provider:    "openai",
			Model:       "gpt-4o-mini",
			Status:      "success",
			Latency:     &successLatency,
			TotalTokens: 10,
			Cost:        &cost,
		},
		{
			ID:          "aggregate-error",
			Timestamp:   base.Add(time.Minute),
			Object:      "chat.completion",
			Provider:    "openai",
			Model:       "gpt-4o-mini",
			Status:      "error",
			Latency:     &errorLatency,
			TotalTokens: 20,
			Cost:        &cost,
		},
		{
			ID:          "aggregate-cancelled",
			Timestamp:   base.Add(2 * time.Minute),
			Object:      "chat.completion",
			Provider:    "openai",
			Model:       "gpt-4o-mini",
			Status:      "cancelled",
			Latency:     &cancelledLatency,
			TotalTokens: 30,
			Cost:        &cost,
		},
		{
			ID:        "aggregate-processing",
			Timestamp: base.Add(3 * time.Minute),
			Object:    "chat.completion",
			Provider:  "openai",
			Model:     "gpt-4o-mini",
			Status:    "processing",
			Latency:   &processingLatency,
		},
	}

	for _, entry := range entries {
		if err := store.Create(ctx, entry); err != nil {
			t.Fatalf("Create(%s) error = %v", entry.ID, err)
		}
	}

	search, err := store.SearchLogs(ctx, SearchFilters{Status: []string{"cancelled"}}, PaginationOptions{Limit: 10})
	if err != nil {
		t.Fatalf("SearchLogs(cancelled) error = %v", err)
	}
	if search.Stats.TotalRequests != 1 {
		t.Fatalf("expected cancelled search total to be 1, got %d", search.Stats.TotalRequests)
	}

	allStats, err := store.GetStats(ctx, SearchFilters{})
	if err != nil {
		t.Fatalf("GetStats(all) error = %v", err)
	}
	if allStats.TotalRequests != 4 {
		t.Fatalf("expected total requests to include processing rows, got %d", allStats.TotalRequests)
	}
	if allStats.CacheHitRateTotalRequests == nil || *allStats.CacheHitRateTotalRequests != 3 {
		t.Fatalf("expected terminal request denominator to include cancelled rows, got %v", allStats.CacheHitRateTotalRequests)
	}

	cancelledStats, err := store.GetStats(ctx, SearchFilters{Status: []string{"cancelled"}})
	if err != nil {
		t.Fatalf("GetStats(cancelled) error = %v", err)
	}
	if cancelledStats.TotalRequests != 1 {
		t.Fatalf("expected cancelled stats total to be 1, got %d", cancelledStats.TotalRequests)
	}
	if cancelledStats.SuccessRate != 0 {
		t.Fatalf("expected cancelled success rate to be 0, got %f", cancelledStats.SuccessRate)
	}
	if cancelledStats.AverageLatency != 300 {
		t.Fatalf("expected cancelled average latency 300, got %f", cancelledStats.AverageLatency)
	}

	start := base.Add(-time.Minute)
	end := base.Add(5 * time.Minute)
	hist, err := store.GetHistogram(ctx, SearchFilters{
		Status:    []string{"cancelled"},
		StartTime: &start,
		EndTime:   &end,
	}, 3600)
	if err != nil {
		t.Fatalf("GetHistogram(cancelled) error = %v", err)
	}
	var cancelledBucket *HistogramBucket
	for i := range hist.Buckets {
		if hist.Buckets[i].Count > 0 {
			cancelledBucket = &hist.Buckets[i]
			break
		}
	}
	if cancelledBucket == nil {
		t.Fatal("expected a non-empty cancelled histogram bucket")
	}
	if cancelledBucket.Count != 1 || cancelledBucket.Success != 0 || cancelledBucket.Error != 0 || cancelledBucket.Cancelled != 1 {
		t.Fatalf("unexpected cancelled histogram bucket: %+v", *cancelledBucket)
	}
}

func TestLogCreateSerializesFields(t *testing.T) {
	store := newTestSQLiteStore(t)
	prompt := "hello"
	reply := "world"

	entry := &Log{
		ID:        "log-1",
		Timestamp: time.Now().UTC(),
		Object:    "chat_completion",
		Provider:  "openai",
		Model:     "gpt-4o-mini",
		Status:    "success",
		InputHistoryParsed: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{
				ContentStr: &prompt,
			},
		}},
		OutputMessageParsed: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{
				ContentStr: &reply,
			},
		},
	}

	if err := store.Create(context.Background(), entry); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), entry.ID)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if logEntry.InputHistory == "" {
		t.Fatalf("expected InputHistory to be serialized")
	}
	if logEntry.OutputMessage == "" {
		t.Fatalf("expected OutputMessage to be serialized")
	}
	if logEntry.ContentSummary == "" {
		t.Fatalf("expected ContentSummary to be populated")
	}
	if logEntry.CreatedAt.IsZero() {
		t.Fatalf("expected CreatedAt to be populated")
	}
	if logEntry.IncNumber != nil {
		t.Fatalf("expected SQLite Create to leave inc_number nil, got %v", logEntry.IncNumber)
	}
}

func TestSQLiteCreateLeavesIncNumberNull(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()

	entries := []*Log{
		{
			ID:        "inc-null-1",
			Timestamp: time.Now().UTC(),
			Object:    "chat_completion",
			Provider:  "openai",
			Model:     "gpt-4o-mini",
			Status:    "success",
		},
		{
			ID:        "inc-null-2",
			Timestamp: time.Now().UTC(),
			Object:    "chat_completion",
			Provider:  "openai",
			Model:     "gpt-4o-mini",
			Status:    "success",
		},
	}
	if err := store.BatchCreateIfNotExists(ctx, entries); err != nil {
		t.Fatalf("BatchCreateIfNotExists() error = %v", err)
	}

	first, err := store.FindByID(ctx, "inc-null-1")
	if err != nil {
		t.Fatalf("FindByID(inc-null-1) error = %v", err)
	}
	second, err := store.FindByID(ctx, "inc-null-2")
	if err != nil {
		t.Fatalf("FindByID(inc-null-2) error = %v", err)
	}
	if first.IncNumber != nil || second.IncNumber != nil {
		t.Fatalf("expected SQLite batch insert to leave inc_numbers nil, got first=%v second=%v", first.IncNumber, second.IncNumber)
	}
}

func TestGetNodeUsageSinceTracksMaxTimestampAndExclusiveCursor(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	nodeID := "node-ghost"
	otherNodeID := "node-other"
	budgetIDs := []string{"budget-1"}
	rateLimitIDs := []string{"rl-1"}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	cost1 := 1.25
	cost2 := 2.50
	otherCost := 99.0
	inc1 := int64(1)
	inc2 := int64(2)
	inc3 := int64(3)

	entries := []*Log{
		{
			ID:                 "usage-1",
			IncNumber:          &inc1,
			Timestamp:          base.Add(time.Second),
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &nodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &cost1,
			TotalTokens:        10,
		},
		{
			ID:                 "usage-2",
			IncNumber:          &inc2,
			Timestamp:          base.Add(2 * time.Second),
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &nodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &cost2,
			TotalTokens:        20,
		},
		{
			ID:                 "usage-other-node",
			Timestamp:          base.Add(3 * time.Second),
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &otherNodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &otherCost,
			TotalTokens:        100,
		},
	}
	for _, entry := range entries {
		picked := entry.IncNumber
		if err := store.Create(ctx, entry); err != nil {
			t.Fatalf("Create(%s) error = %v", entry.ID, err)
		}
		setTestIncNumber(t, store, entry.ID, picked)
	}

	usage, err := store.GetNodeUsageAfter(ctx, nodeID, NodeUsageCursor{Timestamp: base}, NodeUsageWindows{})
	if err != nil {
		t.Fatalf("GetNodeUsageSince() error = %v", err)
	}
	if usage.RowCount != 2 {
		t.Fatalf("expected 2 rows, got %d", usage.RowCount)
	}
	if got := usage.BudgetCosts["budget-1"]; got != cost1+cost2 {
		t.Fatalf("expected budget cost %.2f, got %.2f", cost1+cost2, got)
	}
	if got := usage.RateLimitRequests["rl-1"]; got != 2 {
		t.Fatalf("expected 2 rate-limit requests, got %d", got)
	}
	if got := usage.RateLimitTokens["rl-1"]; got != 30 {
		t.Fatalf("expected 30 rate-limit tokens, got %d", got)
	}
	if !usage.MaxTimestamp.Equal(base.Add(2 * time.Second)) {
		t.Fatalf("expected max timestamp %s, got %s", base.Add(2*time.Second), usage.MaxTimestamp)
	}
	if usage.MaxLogID != "usage-2" {
		t.Fatalf("expected max log ID usage-2, got %s", usage.MaxLogID)
	}
	if usage.NextCursor.Timestamp != usage.MaxTimestamp || usage.NextCursor.LogID != usage.MaxLogID || usage.NextCursor.IncNumber == nil || *usage.NextCursor.IncNumber != inc2 {
		t.Fatalf("expected next cursor to match max row and inc_number, got %+v", usage.NextCursor)
	}

	lateCost := 3.75
	lateEntry := &Log{
		ID:                 "usage-late",
		IncNumber:          &inc3,
		Timestamp:          base.Add(time.Second),
		Object:             "chat.completion",
		Provider:           "openai",
		Model:              "gpt-4o-mini",
		Status:             "success",
		ClusterNodeID:      &nodeID,
		BudgetIDsParsed:    budgetIDs,
		RateLimitIDsParsed: rateLimitIDs,
		Cost:               &lateCost,
		TotalTokens:        30,
	}
	if err := store.Create(ctx, lateEntry); err != nil {
		t.Fatalf("Create(%s) error = %v", lateEntry.ID, err)
	}
	setTestIncNumber(t, store, lateEntry.ID, &inc3)

	usage, err = store.GetNodeUsageAfter(ctx, nodeID, usage.NextCursor, NodeUsageWindows{})
	if err != nil {
		t.Fatalf("GetNodeUsageAfter(after inc cursor) error = %v", err)
	}
	if usage.RowCount != 1 {
		t.Fatalf("expected late row with higher inc_number, got rows=%d", usage.RowCount)
	}
	if got := usage.BudgetCosts["budget-1"]; got != lateCost {
		t.Fatalf("expected late budget cost %.2f, got %.2f", lateCost, got)
	}
	if usage.NextCursor.IncNumber == nil || *usage.NextCursor.IncNumber != inc3 {
		t.Fatalf("expected next cursor inc_number %d, got %+v", inc3, usage.NextCursor)
	}

	usage, err = store.GetNodeUsageAfter(ctx, nodeID, usage.NextCursor, NodeUsageWindows{})
	if err != nil {
		t.Fatalf("GetNodeUsageAfter(after max) error = %v", err)
	}
	if usage.RowCount != 0 {
		t.Fatalf("expected no rows after exclusive cursor, got rows=%d", usage.RowCount)
	}
	// When no rows are returned, NextCursor should preserve the incoming cursor (not rewind).
	if !usage.NextCursor.Timestamp.Equal(base.Add(2*time.Second)) || usage.NextCursor.LogID != "usage-2" || usage.NextCursor.IncNumber == nil || *usage.NextCursor.IncNumber != inc3 {
		t.Fatalf("expected cursor to be preserved when no rows returned, got %+v", usage.NextCursor)
	}
}

func TestGetNodeUsageAfterIncludesSameTimestampGreaterLogIDs(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	nodeID := "node-ghost"
	budgetIDs := []string{"budget-1"}
	rateLimitIDs := []string{"rl-1"}
	timestamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	cost1 := 1.0
	cost2 := 2.0
	cost3 := 4.0

	entries := []*Log{
		{
			ID:                 "usage-1",
			Timestamp:          timestamp,
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &nodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &cost1,
			TotalTokens:        10,
		},
		{
			ID:                 "usage-2",
			Timestamp:          timestamp,
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &nodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &cost2,
			TotalTokens:        20,
		},
		{
			ID:                 "usage-3",
			Timestamp:          timestamp,
			Object:             "chat.completion",
			Provider:           "openai",
			Model:              "gpt-4o-mini",
			Status:             "success",
			ClusterNodeID:      &nodeID,
			BudgetIDsParsed:    budgetIDs,
			RateLimitIDsParsed: rateLimitIDs,
			Cost:               &cost3,
			TotalTokens:        40,
		},
	}
	for _, entry := range entries {
		if err := store.Create(ctx, entry); err != nil {
			t.Fatalf("Create(%s) error = %v", entry.ID, err)
		}
	}

	// Cursor after usage-1: should get usage-2 and usage-3 (same timestamp, greater IDs)
	usage, err := store.GetNodeUsageAfter(ctx, nodeID, NodeUsageCursor{Timestamp: timestamp, LogID: "usage-1"}, NodeUsageWindows{})
	if err != nil {
		t.Fatalf("GetNodeUsageAfter() error = %v", err)
	}
	if usage.RowCount != 2 {
		t.Fatalf("expected 2 same-timestamp rows after usage-1, got %d", usage.RowCount)
	}
	if got := usage.BudgetCosts["budget-1"]; got != cost2+cost3 {
		t.Fatalf("expected budget cost %.2f, got %.2f", cost2+cost3, got)
	}
	if got := usage.RateLimitRequests["rl-1"]; got != 2 {
		t.Fatalf("expected 2 rate-limit requests, got %d", got)
	}
	if got := usage.RateLimitTokens["rl-1"]; got != 60 {
		t.Fatalf("expected 60 rate-limit tokens, got %d", got)
	}
	if !usage.MaxTimestamp.Equal(timestamp) || usage.MaxLogID != "usage-3" {
		t.Fatalf("expected cursor %s/usage-3, got %s/%s", timestamp, usage.MaxTimestamp, usage.MaxLogID)
	}
}

func TestMCPToolLogCreateSerializesFields(t *testing.T) {
	store := newTestSQLiteStore(t)

	entry := &MCPToolLog{
		ID:        "mcp-1",
		Timestamp: time.Now().UTC(),
		ToolName:  "echo",
		Status:    "success",
		ArgumentsParsed: map[string]any{
			"message": "hello",
		},
		ResultParsed: map[string]any{
			"ok": true,
		},
		RedactionMapping: `plain:{"input":{"EMAIL-1":"private@example.com"}}`,
	}

	if err := store.CreateMCPToolLog(context.Background(), entry); err != nil {
		t.Fatalf("CreateMCPToolLog() error = %v", err)
	}

	logEntry, err := store.FindMCPToolLog(context.Background(), entry.ID)
	if err != nil {
		t.Fatalf("FindMCPToolLog() error = %v", err)
	}
	if logEntry.Arguments == "" {
		t.Fatalf("expected Arguments to be serialized")
	}
	if logEntry.Result == "" {
		t.Fatalf("expected Result to be serialized")
	}
	if logEntry.RedactionMapping != entry.RedactionMapping {
		t.Fatalf("RedactionMapping = %q, want %q", logEntry.RedactionMapping, entry.RedactionMapping)
	}
}

func TestBuildBulkUpdateCostPostgresSQL(t *testing.T) {
	updates := map[string]CostUpdate{
		"log-a": {Total: 1.25, Input: 1.0, Output: 0.2, Additional: 0.05},
		"log-b": {Total: 2.5, Input: 2.0, Output: 0.4, Additional: 0.1},
	}

	query, args := buildBulkUpdateCostPostgresSQL([]string{"log-a", "log-b"}, updates)
	wantQuery := "UPDATE logs SET cost = v.cost, input_cost = v.input_cost, output_cost = v.output_cost, additional_cost = v.additional_cost FROM (VALUES ($1::text,$2::float8,$3::float8,$4::float8,$5::float8),($6::text,$7::float8,$8::float8,$9::float8,$10::float8)) AS v(id, cost, input_cost, output_cost, additional_cost) WHERE logs.id = v.id"
	wantArgs := []interface{}{"log-a", 1.25, 1.0, 0.2, 0.05, "log-b", 2.5, 2.0, 0.4, 0.1}

	if query != wantQuery {
		t.Fatalf("query mismatch\n got: %s\nwant: %s", query, wantQuery)
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("args mismatch\n got: %#v\nwant: %#v", args, wantArgs)
	}
}

func TestUpdateSerializesStructEntry(t *testing.T) {
	store := newTestSQLiteStore(t)
	now := time.Now().UTC()
	entry := &Log{
		ID:        "log-update",
		Timestamp: now,
		Object:    "chat_completion",
		Provider:  "openai",
		Model:     "gpt-4o-mini",
		Status:    "processing",
	}

	if err := store.Create(context.Background(), entry); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	reply := "updated response"
	if err := store.Update(context.Background(), entry.ID, Log{
		Status: "success",
		OutputMessageParsed: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant,
			Content: &schemas.ChatMessageContent{
				ContentStr: &reply,
			},
		},
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens:     3,
			CompletionTokens: 7,
			TotalTokens:      10,
		},
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), entry.ID)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if logEntry.OutputMessage == "" {
		t.Fatalf("expected OutputMessage to be serialized on Update")
	}
	if logEntry.TokenUsage == "" {
		t.Fatalf("expected TokenUsage to be serialized on Update")
	}
	if logEntry.TotalTokens != 10 {
		t.Fatalf("expected TotalTokens to be updated, got %d", logEntry.TotalTokens)
	}
}

func TestUpdateMCPToolLogSerializesStructEntry(t *testing.T) {
	store := newTestSQLiteStore(t)
	now := time.Now().UTC()
	entry := &MCPToolLog{
		ID:        "mcp-update",
		Timestamp: now,
		ToolName:  "echo",
		Status:    "processing",
	}

	if err := store.CreateMCPToolLog(context.Background(), entry); err != nil {
		t.Fatalf("CreateMCPToolLog() error = %v", err)
	}

	if err := store.UpdateMCPToolLog(context.Background(), entry.ID, MCPToolLog{
		Status:           "success",
		RedactionMapping: `plain:{"output":{"EMAIL-2":"result@example.com"}}`,
		ResultParsed: map[string]any{
			"message": "done",
		},
	}); err != nil {
		t.Fatalf("UpdateMCPToolLog() error = %v", err)
	}

	logEntry, err := store.FindMCPToolLog(context.Background(), entry.ID)
	if err != nil {
		t.Fatalf("FindMCPToolLog() error = %v", err)
	}
	if logEntry.Result == "" {
		t.Fatalf("expected Result to be serialized on UpdateMCPToolLog")
	}
	if logEntry.RedactionMapping == "" {
		t.Fatal("expected RedactionMapping to be updated")
	}
}

func TestBulkUpdateCostSQLiteFallback(t *testing.T) {
	store := newTestSQLiteStore(t)
	now := time.Now().UTC()
	entries := []*Log{
		{
			ID:        "log-a",
			Timestamp: now,
			Object:    "chat_completion",
			Provider:  "openai",
			Model:     "gpt-4o-mini",
			Status:    "success",
		},
		{
			ID:        "log-b",
			Timestamp: now,
			Object:    "chat_completion",
			Provider:  "openai",
			Model:     "gpt-4o-mini",
			Status:    "success",
		},
	}
	for _, entry := range entries {
		if err := store.Create(context.Background(), entry); err != nil {
			t.Fatalf("Create(%s) error = %v", entry.ID, err)
		}
	}

	if err := store.BulkUpdateCost(context.Background(), map[string]CostUpdate{
		"log-a": {Total: 1.5, Input: 1.0, Output: 0.4, Additional: 0.1},
		"log-b": {Total: 2.5, Input: 2.0, Output: 0.5},
	}); err != nil {
		t.Fatalf("BulkUpdateCost() error = %v", err)
	}

	wantSplit := map[string]CostUpdate{
		"log-a": {Total: 1.5, Input: 1.0, Output: 0.4, Additional: 0.1},
		"log-b": {Total: 2.5, Input: 2.0, Output: 0.5},
	}
	for id, want := range wantSplit {
		logEntry, err := store.FindByID(context.Background(), id)
		if err != nil {
			t.Fatalf("FindByID(%s) error = %v", id, err)
		}
		if logEntry.Cost == nil || *logEntry.Cost != want.Total {
			t.Fatalf("cost mismatch for %s: got %v want %v", id, logEntry.Cost, want.Total)
		}
		if logEntry.InputCost != want.Input || logEntry.OutputCost != want.Output || logEntry.AdditionalCost != want.Additional {
			t.Fatalf("split mismatch for %s: got in=%v out=%v add=%v want in=%v out=%v add=%v",
				id, logEntry.InputCost, logEntry.OutputCost, logEntry.AdditionalCost, want.Input, want.Output, want.Additional)
		}
	}
}

// insertSpendLog inserts one finished request for a user at ts with the given cost.
// An empty userID leaves user_id NULL.
func insertSpendLog(t *testing.T, db *gorm.DB, id, userID string, ts time.Time, cost float64) {
	t.Helper()
	row := &Log{ID: id, Timestamp: ts, Status: "success", Provider: "openai", Model: "gpt-4o", Cost: &cost}
	if userID != "" {
		u := userID
		row.UserID = &u
	}
	require.NoError(t, db.Create(row).Error)
}

// sortedSpend orders entries by user id so tests compare them deterministically.
func sortedSpend(entries []UserSpendEntry) []UserSpendEntry {
	out := append([]UserSpendEntry(nil), entries...)
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out
}

// TestGetUserSpendRawSumsWindowInOneQuery checks the raw path sums each user's cost
// inside the window only, skips rows with no user, and runs exactly one query (no
// previous-period comparison).
func TestGetUserSpendRawSumsWindowInOneQuery(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Log{}))

	end := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	start := end.Add(-7 * 24 * time.Hour)
	insertSpendLog(t, db, "a1", "alice", end.Add(-time.Hour), 3)
	insertSpendLog(t, db, "a2", "alice", end.Add(-6*24*time.Hour), 2)
	insertSpendLog(t, db, "a3", "alice", start.Add(-time.Hour), 100) // before the window
	insertSpendLog(t, db, "b1", "bob", end.Add(-2*time.Hour), 7)
	insertSpendLog(t, db, "n1", "", end.Add(-time.Hour), 50) // no user

	var queries atomic.Int32
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("count_queries", func(*gorm.DB) { queries.Add(1) }))
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("count_raw", func(*gorm.DB) { queries.Add(1) }))

	store := &RDBLogStore{db: db, logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}
	got, err := store.GetUserSpend(context.Background(), SearchFilters{StartTime: &start, EndTime: &end})
	require.NoError(t, err)
	assert.Equal(t, []UserSpendEntry{{UserID: "alice", TotalCost: 5}, {UserID: "bob", TotalCost: 7}}, sortedSpend(got))
	assert.Equal(t, int32(1), queries.Load(), "one aggregate query, no previous-period read")
}

// A failed request has no cost and, when it never reached a provider, no
// latency. Sorted by either, those rows are "no value", not "the largest" or
// "the smallest": Postgres puts NULLs first under DESC, so "most expensive
// requests" led with zero-cost failures and Warp named a failed call as the
// week's most expensive; SQLite puts them first under ASC instead. Both
// directions, both backends: rows with the value come first.
func TestSearchLogsSortsMissingCostAndLatencyLast(t *testing.T) {
	stores := map[string]func(t *testing.T) *RDBLogStore{
		"sqlite":   newTestSQLiteStore,
		"postgres": func(t *testing.T) *RDBLogStore { store, _ := setupPerfTestDB(t); return store },
	}
	for name, newStore := range stores {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			base := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
			cheap, dear := 0.01, 2.10
			fast, slow := 100.0, 45000.0
			prefix := "sort-nulls-" + name + "-"
			entries := []*Log{
				{ID: prefix + "failed", Timestamp: base, Object: "chat_completion", Provider: "anthropic", Model: "m", Status: "error"},
				{ID: prefix + "cheap-fast", Timestamp: base.Add(time.Minute), Object: "chat_completion", Provider: "openai", Model: "m", Status: "success", Cost: &cheap, Latency: &fast},
				{ID: prefix + "dear-slow", Timestamp: base.Add(2 * time.Minute), Object: "chat_completion", Provider: "anthropic", Model: "m", Status: "success", Cost: &dear, Latency: &slow},
			}
			for _, entry := range entries {
				require.NoError(t, store.Create(ctx, entry))
			}
			filters := SearchFilters{Models: []string{"m"}, Providers: []string{"openai", "anthropic"}}
			order := func(sortBy, direction string) []string {
				result, err := store.SearchLogs(ctx, filters, PaginationOptions{Limit: 10, SortBy: sortBy, Order: direction})
				require.NoError(t, err)
				ids := []string{}
				for _, log := range result.Logs {
					if strings.HasPrefix(log.ID, prefix) {
						ids = append(ids, strings.TrimPrefix(log.ID, prefix))
					}
				}
				return ids
			}
			for _, sortBy := range []string{"cost", "latency"} {
				require.Equal(t, []string{"dear-slow", "cheap-fast", "failed"}, order(sortBy, "desc"), sortBy+" desc")
				require.Equal(t, []string{"cheap-fast", "dear-slow", "failed"}, order(sortBy, "asc"), sortBy+" asc")
			}
		})
	}
}

func TestLogListsPreserveStopReasons(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	sessionID := "stop-reason-session"
	reasons := []*string{schemas.Ptr("stop"), schemas.Ptr("length"), schemas.Ptr("content_filter"), schemas.Ptr("tool_calls"), schemas.Ptr("provider_specific"), schemas.Ptr(""), nil}
	want := make(map[string]*string, len(reasons))
	for i, reason := range reasons {
		id := "stop-reason-" + string(rune('a'+i))
		want[id] = reason
		require.NoError(t, store.Create(ctx, &Log{
			ID: id, Timestamp: time.Now().UTC(), Object: "chat_completion", Provider: "openai",
			Model: "gpt-4", Status: "success", ParentRequestID: &sessionID, StopReason: reason,
		}))
	}
	check := func(t *testing.T, logs []Log) {
		t.Helper()
		require.Len(t, logs, len(want))
		for _, log := range logs {
			require.Contains(t, want, log.ID)
			assert.Equal(t, want[log.ID], log.StopReason, "stop reason for %s", log.ID)
		}
	}
	t.Run("search", func(t *testing.T) {
		result, err := store.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		check(t, result.Logs)
	})
	t.Run("session", func(t *testing.T) {
		result, err := store.GetSessionLogs(ctx, sessionID, PaginationOptions{Limit: 50})
		require.NoError(t, err)
		check(t, result.Logs)
	})
}

func BenchmarkLogListSelectColumns(b *testing.B) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	store := &RDBLogStore{db: db}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		store.listSelectColumns()
	}
}

// TestNodeUsageWindowsFilterBeforeAggregation keeps dimensions and insertion cursors independent.
func TestNodeUsageWindowsFilterBeforeAggregation(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	node := "ghost"
	boundary := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	for i, stamp := range []time.Time{boundary.Add(-time.Minute), boundary.Add(time.Minute)} {
		cost := []float64{4, 7}[i]
		inc := int64(i + 1)
		require.NoError(t, store.Create(ctx, &Log{ID: []string{"before", "after"}[i], Timestamp: stamp, Object: "chat.completion", Provider: "openai", Model: "test", Status: "success", ClusterNodeID: &node, Cost: &cost, TotalTokens: (i + 1) * 10, BudgetIDsParsed: []string{"b", "b"}, RateLimitIDsParsed: []string{"r", "r"}}))
		setTestIncNumber(t, store, []string{"before", "after"}[i], &inc)
	}
	cursor := NodeUsageCursor{Timestamp: boundary.Add(-2 * time.Minute)}
	windows := NodeUsageWindows{Budgets: map[string]int64{"b": boundary.UnixNano()}, Tokens: map[string]int64{"r": boundary.UnixNano()}, Requests: map[string]int64{"r": boundary.Add(2 * time.Minute).UnixNano()}}
	usage, err := store.GetNodeUsageAfter(ctx, node, cursor, windows)
	require.NoError(t, err)
	require.Equal(t, 7.0, usage.BudgetCosts["b"])
	require.Equal(t, int64(20), usage.RateLimitTokens["r"])
	require.Zero(t, usage.RateLimitRequests["r"])
	require.Equal(t, 2, usage.RowCount)
	require.NotNil(t, usage.NextCursor.IncNumber)
	// A late-inserted old request is scanned, excluded, and acknowledged by the cursor.
	cost := 9.0
	inc := int64(3)
	require.NoError(t, store.Create(ctx, &Log{ID: "late-old", Timestamp: boundary.Add(-time.Second), Object: "chat.completion", Provider: "openai", Model: "test", Status: "success", ClusterNodeID: &node, Cost: &cost, TotalTokens: 99, BudgetIDsParsed: []string{"b"}, RateLimitIDsParsed: []string{"r"}}))
	setTestIncNumber(t, store, "late-old", &inc)
	late, err := store.GetNodeUsageAfter(ctx, node, usage.NextCursor, windows)
	require.NoError(t, err)
	require.Empty(t, late.BudgetCosts)
	require.Empty(t, late.RateLimitTokens)
	require.Empty(t, late.RateLimitRequests)
	require.Greater(t, *late.NextCursor.IncNumber, *usage.NextCursor.IncNumber)
	legacy, err := store.GetNodeUsageAfter(ctx, node, cursor, NodeUsageWindows{})
	require.NoError(t, err)
	require.Equal(t, 20.0, legacy.BudgetCosts["b"])
	// Hybrid storage must use the same row filtering rather than its legacy aggregate reader.
	hybrid := &HybridLogStore{inner: store}
	wrapped, err := hybrid.GetNodeUsageAfter(ctx, node, cursor, windows)
	require.NoError(t, err)
	require.Equal(t, 7.0, wrapped.BudgetCosts["b"])
}

// seedCachedReadNodeUsage writes a disconnected node's log rows charged to two rate limits, "net" and
// "gross": one row before net's token reset, one mostly read from the cache, one with no reads, and
// one whose read count exceeds its total. It returns the cursor that starts before all of them and
// windows holding net's token and request resets.
func seedCachedReadNodeUsage(t *testing.T, store *RDBLogStore, node string) (NodeUsageCursor, NodeUsageWindows) {
	t.Helper()
	ctx := context.Background()
	boundary := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	rows := []struct {
		id          string
		at          time.Time
		total, read int
	}{
		{"before-reset", boundary.Add(-time.Minute), 50, 10},
		{"mostly-cached", boundary.Add(time.Minute), 1000, 800},
		{"no-reads", boundary.Add(2 * time.Minute), 500, 0},
		{"reads-above-total", boundary.Add(3 * time.Minute), 100, 300},
	}
	for i, row := range rows {
		inc := int64(i + 1)
		require.NoError(t, store.Create(ctx, &Log{
			ID: row.id, Timestamp: row.at, Object: "chat.completion", Provider: "anthropic",
			Model: "test", Status: "success", ClusterNodeID: &node, TotalTokens: row.total, CachedReadTokens: row.read,
			RateLimitIDsParsed: []string{"net", "gross"},
		}))
		setTestIncNumber(t, store, row.id, &inc)
	}
	return NodeUsageCursor{Timestamp: boundary.Add(-2 * time.Minute)},
		NodeUsageWindows{Tokens: map[string]int64{"net": boundary.UnixNano()}, Requests: map[string]int64{"net": boundary.UnixNano()}}
}

// TestNodeUsageRecoveryCountsCachedReadsByDefault pins how a disconnected node's rows are counted by default:
// every rate limit on a row takes the row's total, cached reads included, within its own reset window.
func TestNodeUsageRecoveryCountsCachedReadsByDefault(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	cursor, windows := seedCachedReadNodeUsage(t, store, "disconnected")

	usage, err := store.GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
	require.NoError(t, err)
	require.Equal(t, int64(1600), usage.RateLimitTokens["net"], "rows after net's reset, cached reads included")
	require.Equal(t, int64(1650), usage.RateLimitTokens["gross"], "every row, cached reads included")
	require.Equal(t, int64(3), usage.RateLimitRequests["net"])
	require.Equal(t, int64(4), usage.RateLimitRequests["gross"])
}

// TestNodeUsageRecoveryLeavesCachedReadsOutForOptedInLimits: when the windows name a rate limit as one
// that leaves cached reads out, each of its rows contributes its total minus its cached reads, never
// below zero, while a limit on the same rows that is not named takes the totals. Requests, the reset
// windows and the cursor behave as for any limit, and the hybrid store reads the same way.
func TestNodeUsageRecoveryLeavesCachedReadsOutForOptedInLimits(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	cursor, windows := seedCachedReadNodeUsage(t, store, "disconnected")
	windows.ExcludeCachedReadTokens = map[string]bool{"net": true}
	queries := captureNodeUsageQueries(t, store)

	for name, read := range map[string]func() (*NodeUsageAggregate, error){
		"rdb": func() (*NodeUsageAggregate, error) {
			return store.GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
		},
		"hybrid": func() (*NodeUsageAggregate, error) {
			return (&HybridLogStore{inner: store}).GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
		},
	} {
		t.Run(name, func(t *testing.T) {
			usage, err := read()
			require.NoError(t, err)
			require.Equal(t, int64(700), usage.RateLimitTokens["net"], "200 + 500 + 0: reads left out, clamped at zero, the row before the reset skipped")
			require.True(t, queries.readCachedReads(t), "the scan reads the cached read column when a limit leaves reads out")
			require.Equal(t, int64(1650), usage.RateLimitTokens["gross"], "the limit not named takes every total")
			require.Equal(t, int64(3), usage.RateLimitRequests["net"])
			require.Equal(t, int64(4), usage.RateLimitRequests["gross"])
			require.Equal(t, 4, usage.RowCount)
			require.NotNil(t, usage.NextCursor.IncNumber)
			require.Equal(t, int64(4), *usage.NextCursor.IncNumber)
		})
	}
}

// BenchmarkGetNodeUsageAfterCachedReads measures one scan of a disconnected node's 500 rows, each
// charged to two rate limits, with no limit leaving cached reads out and with one that does.
func BenchmarkGetNodeUsageAfterCachedReads(b *testing.B) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(b.TempDir(), "logs.db")}, testLogger{})
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close(ctx) })
	node := "disconnected"
	start := time.Now().Add(-time.Hour).UTC()
	for i := range 500 {
		inc := int64(i + 1)
		require.NoError(b, store.Create(ctx, &Log{
			ID: fmt.Sprintf("row-%03d", i), Timestamp: start.Add(time.Duration(i) * time.Second),
			Object: "chat.completion", Provider: "anthropic", Model: "test", Status: "success", ClusterNodeID: &node,
			TotalTokens: 1000, CachedReadTokens: 800, RateLimitIDsParsed: []string{"net", "gross"},
		}))
		require.NoError(b, store.db.Exec("UPDATE logs SET inc_number = ? WHERE id = ?", inc, fmt.Sprintf("row-%03d", i)).Error)
	}
	cursor := NodeUsageCursor{Timestamp: start.Add(-time.Minute)}
	for _, bc := range []struct {
		name    string
		windows NodeUsageWindows
	}{
		{name: "no opted-in limits"},
		{name: "one opted-in limit", windows: NodeUsageWindows{ExcludeCachedReadTokens: map[string]bool{"net": true}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := store.GetNodeUsageAfter(ctx, node, cursor, bc.windows); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// nodeUsageQueries records the SQL of the node usage scans run on a store since it was set up.
type nodeUsageQueries struct {
	mu  sync.Mutex
	sql []string
}

// captureNodeUsageQueries records every query the store runs against the logs table that filters by
// cluster node, so a test can tell which columns a node usage scan selected.
func captureNodeUsageQueries(t *testing.T, store *RDBLogStore) *nodeUsageQueries {
	t.Helper()
	q := &nodeUsageQueries{}
	name := "test:capture_node_usage_" + strings.ReplaceAll(t.Name(), "/", "_")
	require.NoError(t, store.db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if strings.Contains(sql, "cluster_node_id") {
			q.mu.Lock()
			q.sql = append(q.sql, sql)
			q.mu.Unlock()
		}
	}))
	t.Cleanup(func() { _ = store.db.Callback().Query().Remove(name) })
	return q
}

// readCachedReads reports whether the last recorded scan selected the cached read column; it fails
// the test when no scan was recorded.
func (q *nodeUsageQueries) readCachedReads(t *testing.T) bool {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.sql) == 0 {
		t.Fatal("no node usage scan was recorded")
	}
	return strings.Contains(q.sql[len(q.sql)-1], "cached_read_tokens")
}

// TestNodeUsageRecoveryCountsNoTokensForCacheHits: a row the gateway cache answered counts a request but no
// tokens and no cached reads for every rate limit on it, whether or not the limit leaves cached reads out, and
// a row whose cache_debug is not a hit keeps its tokens.
func TestNodeUsageRecoveryCountsNoTokensForCacheHits(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	cursor, windows := seedCachedReadNodeUsage(t, store, "disconnected")
	at := time.Now().Add(-30 * time.Minute).UTC()
	for i, row := range []struct{ id, cacheDebug string }{
		{"cache-hit", `{"cache_hit":true,"hit_type":"direct"}`},
		{"cache-miss", `{"cache_hit":false,"hit_type":"semantic"}`},
	} {
		inc := int64(10 + i)
		node := "disconnected"
		require.NoError(t, store.Create(ctx, &Log{
			ID: row.id, Timestamp: at.Add(time.Duration(i) * time.Second), Object: "chat.completion", Provider: "anthropic",
			Model: "test", Status: "success", ClusterNodeID: &node, TotalTokens: 900, CachedReadTokens: 400,
			RateLimitIDsParsed: []string{"net", "gross"},
		}))
		require.NoError(t, store.db.Exec("UPDATE logs SET cache_debug = ? WHERE id = ?", row.cacheDebug, row.id).Error)
		setTestIncNumber(t, store, row.id, &inc)
	}

	for name, excluded := range map[string]map[string]bool{"cached reads counted": nil, "cached reads left out": {"net": true}} {
		t.Run(name, func(t *testing.T) {
			windows := windows
			windows.ExcludeCachedReadTokens = excluded
			usage, err := store.GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
			require.NoError(t, err)
			wantNet, wantGross := int64(1600+900), int64(1650+900)
			if excluded != nil {
				wantNet = 700 + 500
			}
			require.Equal(t, wantNet, usage.RateLimitTokens["net"], "the hit adds no tokens, the miss adds its own")
			require.Equal(t, wantGross, usage.RateLimitTokens["gross"])
			require.Equal(t, int64(5), usage.RateLimitRequests["net"], "the hit and the miss each count a request")
			require.Equal(t, int64(6), usage.RateLimitRequests["gross"])
		})
	}
}

// TestNodeUsageRecoveryWithNoOptedInLimitsCountsCachedReads pins a scan of a disconnected node's rows
// where no rate limit on the rows leaves cached reads out: windows that name no limit, name an empty
// set, or name only a limit with no rows here all count every limit's totals, on the rdb and hybrid
// stores. Only the last selects the cached read column; the first two read the columns a scan read
// before the setting existed.
func TestNodeUsageRecoveryWithNoOptedInLimitsCountsCachedReads(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, store.Close(ctx)) })
	cursor, base := seedCachedReadNodeUsage(t, store, "disconnected")
	queries := captureNodeUsageQueries(t, store)

	for _, variant := range []struct {
		name      string
		optedIn   map[string]bool
		readsRead bool
	}{
		{name: "unset", optedIn: nil},
		{name: "empty", optedIn: map[string]bool{}},
		{name: "a limit with no rows here", optedIn: map[string]bool{"elsewhere": true}, readsRead: true},
	} {
		windows := base
		windows.ExcludeCachedReadTokens = variant.optedIn
		for name, read := range map[string]func() (*NodeUsageAggregate, error){
			"rdb": func() (*NodeUsageAggregate, error) {
				return store.GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
			},
			"hybrid": func() (*NodeUsageAggregate, error) {
				return (&HybridLogStore{inner: store}).GetNodeUsageAfter(ctx, "disconnected", cursor, windows)
			},
		} {
			t.Run(variant.name+"/"+name, func(t *testing.T) {
				usage, err := read()
				require.NoError(t, err)
				require.Equal(t, int64(1600), usage.RateLimitTokens["net"], "rows after net's reset, cached reads included")
				require.Equal(t, int64(1650), usage.RateLimitTokens["gross"])
				require.Equal(t, int64(3), usage.RateLimitRequests["net"])
				require.Equal(t, int64(4), usage.RateLimitRequests["gross"])
				require.Equal(t, 4, usage.RowCount)
				require.Equal(t, variant.readsRead, queries.readCachedReads(t), "whether the scan selects the cached read column")
			})
		}
	}
}

// setTestIncNumber writes the insert-order number a test picked for row id, when it picked one. The store never
// writes inc_number, which the database assigns, so a test that picks the numbers sets them with SQL after the
// insert.
func setTestIncNumber(t *testing.T, store *RDBLogStore, id string, incNumber *int64) {
	t.Helper()
	if incNumber == nil {
		return
	}
	if err := store.db.Exec("UPDATE logs SET inc_number = ? WHERE id = ?", *incNumber, id).Error; err != nil {
		t.Fatalf("setting inc_number of %s: %v", id, err)
	}
}
