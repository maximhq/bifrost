package logstore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type hybridTestLogger struct{}

func (hybridTestLogger) Debug(string, ...any)                   {}
func (hybridTestLogger) Info(string, ...any)                    {}
func (hybridTestLogger) Warn(string, ...any)                    {}
func (hybridTestLogger) Error(string, ...any)                   {}
func (hybridTestLogger) Fatal(string, ...any)                   {}
func (hybridTestLogger) SetLevel(schemas.LogLevel)              {}
func (hybridTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (hybridTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func agentLogsCreateError(_ []string, err error) error {
	return err
}

func newTestHybrid(t *testing.T) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
	t.Helper()
	ctx := context.Background()

	// Use a temp file instead of :memory: so async upload workers that use a
	// separate DB connection see the same schema.
	inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)

	objStore := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, nil, nil)
	return hybrid, inner, objStore
}

func waitForUploads(t *testing.T, done func() bool) {
	t.Helper()
	// Long enough for a batched has_object flip, sent once per markMutationInterval.
	deadline := time.Now().Add(3 * markMutationInterval)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for upload state")
}

// waitForOffload waits until the offload is fully complete for id: the payload is in
// object storage AND the row's has_object flag has been committed.
//
// processUpload does the Put first and only then updates has_object (with retries), so
// waiting on the object store alone returns while the DB flag is still false. Any test
// that reads has_object — or exercises a code path that branches on it, such as billing
// hydration — must wait for the flag, not just the object.
func waitForOffload(t *testing.T, inner LogStore, id string) {
	t.Helper()
	waitForUploads(t, func() bool {
		row, err := inner.FindByID(context.Background(), id)
		return err == nil && row.HasObject
	})
}

// waitForMCPOffload is waitForOffload for MCP tool logs: it waits for the row's
// has_object flag, which processUpload commits only after the object Put.
func waitForMCPOffload(t *testing.T, inner LogStore, id string) {
	t.Helper()
	waitForUploads(t, func() bool {
		row, err := inner.FindMCPToolLog(context.Background(), id)
		return err == nil && row.HasObject
	})
}

func TestHybridScopedDBDelegatesToInnerRDBStore(t *testing.T) {
	hybrid, _, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())

	scoped, ok := interface{}(hybrid).(scopedDBLogStore)
	require.True(t, ok, "hybrid logstore should preserve the RDB ScopedDB surface")

	called := false
	scope := queryscope.QueryScope(func(db *gorm.DB) *gorm.DB {
		called = true
		return db.Where("status = ?", "success")
	})
	ctx := queryscope.WithQueryScope(context.Background(), scope)

	got := scoped.ScopedDB(ctx)
	require.NotNil(t, got)
	stmt := got.Session(&gorm.Session{DryRun: true}).Table("logs").Find(&struct{}{}).Statement
	assert.True(t, called, "ScopedDB should invoke the scope from ctx")
	assert.Contains(t, stmt.SQL.String(), "status = ?")
}

func TestHybrid_CreateAndFindByID(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	inputContent := "Hello, how are you?"
	entry := &Log{
		ID:        "log-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3-sonnet",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &inputContent}},
		},
		OutputMessageParsed: &schemas.ChatMessage{
			Content: &schemas.ChatMessageContent{ContentStr: strPtr("I'm fine, thanks!")},
		},
	}

	// Serialize fields so TEXT columns are populated (simulating what GORM BeforeCreate does).
	require.NoError(t, entry.SerializeFields())

	err := hybrid.CreateIfNotExists(ctx, entry)
	require.NoError(t, err)

	waitForOffload(t, inner, "log-1")

	// Verify object was uploaded.
	assert.Equal(t, 1, objStore.Len(), "expected 1 object in store")

	// FindByID should return hydrated log with payload.
	found, err := hybrid.FindByID(ctx, "log-1")
	require.NoError(t, err)
	assert.Equal(t, "log-1", found.ID)
	assert.True(t, found.HasObject)
	assert.NotEmpty(t, found.InputHistory, "InputHistory should be hydrated from S3")
	assert.NotEmpty(t, found.OutputMessage, "OutputMessage should be hydrated from S3")

	// Content summary should contain input text but the output should be in the payload.
	assert.Contains(t, found.ContentSummary, "Hello, how are you?")
}

// error_type, error_code and status_code rankings and filters read the
// error_details column. Offloaded with the rest of the payload, it was blank
// on every row, so on a deployment with object storage on every error
// breakdown came back empty - 697 failed requests and no error types at all.
// It is small and is not request content, so it stays in the database.
func TestHybrid_ErrorDetailsStayQueryable(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	input := "hello"
	now := time.Now().UTC()
	entry := &Log{
		ID: "log-error", Timestamp: now, Provider: "openai", Model: "gpt-4o", Status: "error", Object: "chat.completion",
		InputHistoryParsed:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
		OutputMessageParsed: &schemas.ChatMessage{Content: &schemas.ChatMessageContent{ContentStr: strPtr("partial reply")}},
		ErrorDetailsParsed: &schemas.BifrostError{
			StatusCode: new(429),
			Error:      &schemas.ErrorField{Type: new("rate_limit_error"), Code: new("rate_limit_exceeded"), Message: "slow down"},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "log-error")

	row, err := inner.FindByID(ctx, "log-error")
	require.NoError(t, err)
	assert.Contains(t, row.ErrorDetails, "rate_limit_error", "error_details must stay in the database row")
	assert.Empty(t, row.OutputMessage, "content is still offloaded")

	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	rankings, err := hybrid.GetDimensionRankings(ctx, SearchFilters{StartTime: &start, EndTime: &end}, RankingDimensionErrorType)
	require.NoError(t, err)
	require.Len(t, rankings.Rankings, 1)
	assert.Equal(t, "rate_limit_error", rankings.Rankings[0].ID)

	found, err := hybrid.SearchLogs(ctx, SearchFilters{StartTime: &start, EndTime: &end, ErrorTypes: []string{"rate_limit_error"}}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, found.Logs, 1)
}

// With content logging and raw storage on, error_details carries the provider's
// raw request and response bodies. Keeping error_details in the database for
// the error breakdowns must not keep those bodies there too: the row keeps the
// queryable error fields, object storage keeps the bodies, and a read returns
// both. Listing error_details in object_storage_exclude_fields still keeps it
// whole in the database, as that setting promises.
func TestHybrid_ErrorDetailsRawBodiesGoToObjectStorage(t *testing.T) {
	newEntry := func(id string) *Log {
		input := "hello"
		entry := &Log{
			ID: id, Timestamp: time.Now().UTC(), Provider: "openai", Model: "gpt-4o", Status: "error", Object: "chat.completion",
			InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
			ErrorDetailsParsed: &schemas.BifrostError{
				StatusCode: new(429),
				Error:      &schemas.ErrorField{Type: new("rate_limit_error"), Message: "slow down"},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RawRequest:  "RAW-REQUEST-BODY",
					RawResponse: "RAW-RESPONSE-BODY",
				},
			},
		}
		require.NoError(t, entry.SerializeFields())
		return entry
	}

	t.Run("default keeps the bodies out of the row", func(t *testing.T) {
		hybrid, inner, objStore := newTestHybrid(t)
		defer hybrid.Close(context.Background())
		ctx := context.Background()

		entry := newEntry("log-error-raw")
		require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
		waitForOffload(t, inner, "log-error-raw")

		row, err := inner.FindByID(ctx, "log-error-raw")
		require.NoError(t, err)
		assert.Contains(t, row.ErrorDetails, "rate_limit_error", "the queryable error fields stay in the row")
		assert.NotContains(t, row.ErrorDetails, "RAW-REQUEST-BODY", "the raw request body must leave the row")
		assert.NotContains(t, row.ErrorDetails, "RAW-RESPONSE-BODY", "the raw response body must leave the row")

		object, err := objStore.Get(ctx, ObjectKey("test", entry.Timestamp, "log-error-raw"))
		require.NoError(t, err)
		assert.Contains(t, string(object), "RAW-REQUEST-BODY", "object storage keeps the raw request body")
		assert.Contains(t, string(object), "RAW-RESPONSE-BODY", "object storage keeps the raw response body")

		found, err := hybrid.FindByID(ctx, "log-error-raw")
		require.NoError(t, err)
		require.NotNil(t, found.ErrorDetailsParsed)
		assert.Equal(t, "RAW-REQUEST-BODY", found.ErrorDetailsParsed.ExtraFields.RawRequest)
		assert.Equal(t, "RAW-RESPONSE-BODY", found.ErrorDetailsParsed.ExtraFields.RawResponse)
		assert.Equal(t, "rate_limit_error", *found.ErrorDetailsParsed.Error.Type)
	})

	t.Run("excluding error_details keeps it whole in the row", func(t *testing.T) {
		hybrid, inner, _ := newTestHybridWithExclude(t, []string{"error_details"})
		defer hybrid.Close(context.Background())
		ctx := context.Background()

		require.NoError(t, hybrid.CreateIfNotExists(ctx, newEntry("log-error-raw-kept")))
		waitForOffload(t, inner, "log-error-raw-kept")

		row, err := inner.FindByID(ctx, "log-error-raw-kept")
		require.NoError(t, err)
		assert.Contains(t, row.ErrorDetails, "RAW-REQUEST-BODY")
		assert.Contains(t, row.ErrorDetails, "RAW-RESPONSE-BODY")
	})
}

// TestHybrid_EmbeddingInputOffloaded pins that embedding_input leaves the DB row and is hydrated from the object.
func TestHybrid_EmbeddingInputOffloaded(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	text := "embed me"
	entry := &Log{
		ID:        "emb-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "text-embedding-3-small",
		Status:    "success",
		Object:    "embedding",
		EmbeddingInputParsed: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "emb-1")

	dbRow, err := inner.FindByID(ctx, "emb-1")
	require.NoError(t, err)
	assert.Empty(t, dbRow.EmbeddingInput, "embedding_input must be offloaded, not kept in the DB row")

	found, err := hybrid.FindByID(ctx, "emb-1")
	require.NoError(t, err)
	require.Len(t, found.EmbeddingInputParsed, 1, "embedding_input should be hydrated from object storage")
	assert.Equal(t, text, *found.EmbeddingInputParsed[0].Content[0].Text)
}

func TestHybrid_EmptyPayloadSkipsUpload(t *testing.T) {
	hybrid, _, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &Log{
		ID:        "log-processing",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-4",
		Status:    "processing",
		Object:    "chat.completion",
	}

	err := hybrid.CreateIfNotExists(ctx, entry)
	require.NoError(t, err)

	waitForUploads(t, func() bool { return hybrid.queuedUploads() == 0 })

	// No upload when all payload fields are empty (e.g. initial "processing" entries).
	assert.Equal(t, 0, objStore.Len(), "empty-payload entries should not be uploaded")
}

func TestHybrid_BatchCreateIfNotExists(t *testing.T) {
	hybrid, _, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entries := make([]*Log, 3)
	for i := 0; i < 3; i++ {
		content := "input message"
		entries[i] = &Log{
			ID:        "batch-" + string(rune('a'+i)),
			Timestamp: time.Now().UTC(),
			Provider:  "anthropic",
			Model:     "claude-3",
			Status:    "success",
			Object:    "chat.completion",
			InputHistoryParsed: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}},
			},
		}
		require.NoError(t, entries[i].SerializeFields())
	}

	err := hybrid.BatchCreateIfNotExists(ctx, entries)
	require.NoError(t, err)

	waitForUploads(t, func() bool { return objStore.Len() == 3 })
	assert.Equal(t, 3, objStore.Len())
}

func TestHybrid_FindByID_NoObject(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	// Insert directly into inner store (simulating legacy data without object).
	entry := &Log{
		ID:           "legacy-1",
		Timestamp:    time.Now().UTC(),
		Provider:     "openai",
		Model:        "gpt-4",
		Status:       "success",
		Object:       "chat.completion",
		InputHistory: `[{"role":"user","content":"legacy input"}]`,
		HasObject:    false,
	}
	require.NoError(t, inner.CreateIfNotExists(ctx, entry))

	found, err := hybrid.FindByID(ctx, "legacy-1")
	require.NoError(t, err)
	assert.False(t, found.HasObject)
	// Legacy data: payload is in DB.
	assert.NotEmpty(t, found.InputHistory)
}

func TestHybrid_FindByID_GracefulDegradation(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	content := "test input"
	entry := &Log{
		ID:        "degrade-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "degrade-1")

	// Simulate S3 failure.
	objStore.GetErr = assert.AnError

	found, err := hybrid.FindByID(ctx, "degrade-1")
	require.NoError(t, err, "FindByID should succeed even when S3 fails")
	assert.True(t, found.HasObject)
	// When S3 fails, the DB data is returned. The DB retains the last message
	// in input_history for list views, so it won't be empty.
	assert.NotEmpty(t, found.InputHistory, "last message should be retained in DB")
	// But other payload fields (output_message, params, etc.) should be empty.
	assert.Empty(t, found.OutputMessage, "output should be empty when S3 fails")
}

func TestHybrid_CreateAndFindMCPToolLog(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	longInput := ""
	for i := 0; i < 260; i++ {
		longInput += "a"
	}
	entry := &MCPToolLog{
		ID:          "mcp-1",
		RequestID:   "req-1",
		Timestamp:   time.Now().UTC(),
		ToolName:    "echo",
		ServerLabel: "local",
		Status:      "success",
		ArgumentsParsed: map[string]any{
			"input": longInput,
		},
		ResultParsed: map[string]any{
			"ok": true,
		},
		RedactionMapping: `plain:{"input":{"EMAIL-1":"private@example.com"}}`,
	}

	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	dbOnly, err := inner.FindMCPToolLog(ctx, "mcp-1")
	require.NoError(t, err)
	assert.True(t, dbOnly.HasObject)
	assert.Empty(t, dbOnly.Result)
	assert.Nil(t, dbOnly.ResultParsed)
	assert.Equal(t, entry.RedactionMapping, dbOnly.RedactionMapping)
	preview, ok := dbOnly.ArgumentsParsed.(string)
	require.True(t, ok)
	assert.Len(t, []rune(preview), 200)

	found, err := hybrid.FindMCPToolLog(ctx, "mcp-1")
	require.NoError(t, err)
	assert.True(t, found.HasObject)
	assert.Equal(t, longInput, found.ArgumentsParsed.(map[string]interface{})["input"])
	assert.Equal(t, true, found.ResultParsed.(map[string]interface{})["ok"])
	assert.Equal(t, entry.RedactionMapping, found.RedactionMapping)
}

func TestHybrid_BatchCreateMCPToolLogsIfNotExists(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	longInput := ""
	for i := 0; i < 260; i++ {
		longInput += "b"
	}
	entries := []*MCPToolLog{
		{
			ID:          "mcp-batch-1",
			RequestID:   "req-batch-1",
			Timestamp:   time.Now().UTC(),
			ToolName:    "search",
			ServerLabel: "docs",
			Status:      "success",
			ArgumentsParsed: map[string]any{
				"query": longInput,
			},
			ResultParsed: map[string]any{
				"answer": "done",
			},
		},
		{
			ID:          "mcp-batch-2",
			RequestID:   "req-batch-2",
			Timestamp:   time.Now().UTC(),
			ToolName:    "echo",
			ServerLabel: "local",
			Status:      "error",
			ArgumentsParsed: map[string]any{
				"input": "short",
			},
			ErrorDetailsParsed: &schemas.BifrostError{
				IsBifrostError: true,
				Error: &schemas.ErrorField{
					Message: "failed",
				},
			},
		},
	}

	require.NoError(t, hybrid.BatchCreateMCPToolLogsIfNotExists(ctx, entries))
	waitForMCPOffload(t, inner, "mcp-batch-1")
	waitForMCPOffload(t, inner, "mcp-batch-2")

	dbOnly, err := inner.FindMCPToolLog(ctx, "mcp-batch-1")
	require.NoError(t, err)
	assert.True(t, dbOnly.HasObject)
	assert.Empty(t, dbOnly.Result)
	assert.Empty(t, dbOnly.ErrorDetails)
	preview, ok := dbOnly.ArgumentsParsed.(string)
	require.True(t, ok)
	assert.Len(t, []rune(preview), 200)

	found, err := hybrid.FindMCPToolLog(ctx, "mcp-batch-1")
	require.NoError(t, err)
	assert.Equal(t, longInput, found.ArgumentsParsed.(map[string]interface{})["query"])
	assert.Equal(t, "done", found.ResultParsed.(map[string]interface{})["answer"])

	foundError, err := hybrid.FindMCPToolLog(ctx, "mcp-batch-2")
	require.NoError(t, err)
	require.NotNil(t, foundError.ErrorDetailsParsed)
	assert.Equal(t, "failed", foundError.ErrorDetailsParsed.Error.Message)

	require.NoError(t, hybrid.BatchCreateMCPToolLogsIfNotExists(ctx, entries))
	var count int64
	require.NoError(t, inner.(*RDBLogStore).db.WithContext(ctx).Model(&MCPToolLog{}).Where("id IN ?", []string{"mcp-batch-1", "mcp-batch-2"}).Count(&count).Error)
	assert.Equal(t, int64(2), count)
}

func TestHybrid_UpdateMCPToolLogOffloadsFullLog(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &MCPToolLog{
		ID:          "mcp-update",
		RequestID:   "req-update",
		Timestamp:   time.Now().UTC(),
		ToolName:    "search",
		ServerLabel: "docs",
		Status:      "processing",
		ArgumentsParsed: map[string]any{
			"query": "find this",
		},
	}
	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, inner, entry.ID)

	require.NoError(t, hybrid.UpdateMCPToolLog(ctx, entry.ID, MCPToolLog{
		Status:           "success",
		RedactionMapping: `plain:{"output":{"EMAIL-2":"result@example.com"}}`,
		ResultParsed: map[string]any{
			"answer": "done",
		},
	}))

	waitForUploads(t, func() bool {
		found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
		if err != nil || found.ResultParsed == nil {
			return false
		}
		result, ok := found.ResultParsed.(map[string]interface{})
		return ok && result["answer"] == "done"
	})

	dbOnly, err := inner.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.True(t, dbOnly.HasObject)
	assert.Equal(t, "success", dbOnly.Status)
	assert.Empty(t, dbOnly.Result)
	assert.Nil(t, dbOnly.ResultParsed)
	assert.Contains(t, dbOnly.RedactionMapping, "result@example.com")

	found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, "find this", found.ArgumentsParsed.(map[string]interface{})["query"])
	assert.Equal(t, "done", found.ResultParsed.(map[string]interface{})["answer"])
	assert.Equal(t, dbOnly.RedactionMapping, found.RedactionMapping)
}

func TestHybrid_UpdateMCPToolLogRequiresObjectHydration(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &MCPToolLog{
		ID:          "mcp-hydration-fail",
		RequestID:   "req-hydration-fail",
		Timestamp:   time.Now().UTC(),
		ToolName:    "search",
		ServerLabel: "docs",
		Status:      "success",
		ArgumentsParsed: map[string]any{
			"query": "full input",
		},
		ResultParsed: map[string]any{
			"answer": "original",
		},
	}
	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, inner, entry.ID)

	objStore.GetErr = assert.AnError
	err := hybrid.UpdateMCPToolLog(ctx, entry.ID, MCPToolLog{
		Status: "success",
		ResultParsed: map[string]any{
			"answer": "updated",
		},
	})
	require.Error(t, err)
	objStore.GetErr = nil

	found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, "full input", found.ArgumentsParsed.(map[string]interface{})["query"])
	assert.Equal(t, "original", found.ResultParsed.(map[string]interface{})["answer"])

	dbOnly, err := inner.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, "success", dbOnly.Status)
}

func TestHybrid_UpdateMCPToolLogHydratesObjectBeforeHasObjectMarker(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	longInput := ""
	for i := 0; i < 260; i++ {
		longInput += "q"
	}
	entry := &MCPToolLog{
		ID:          "mcp-has-object-false",
		RequestID:   "req-has-object-false",
		Timestamp:   time.Now().UTC(),
		ToolName:    "search",
		ServerLabel: "docs",
		Status:      "processing",
		ArgumentsParsed: map[string]any{
			"query": longInput,
		},
	}
	payload, err := MarshalMCPToolLogPayload(entry)
	require.NoError(t, err)
	dbEntry := *entry
	PrepareMCPToolDBEntry(&dbEntry)
	require.NoError(t, inner.CreateMCPToolLog(ctx, &dbEntry))
	require.NoError(t, objStore.Put(ctx, MCPToolObjectKey(hybrid.prefix, entry.Timestamp, entry.ID), payload, BuildMCPToolTags(entry)))

	require.NoError(t, hybrid.UpdateMCPToolLog(ctx, entry.ID, MCPToolLog{
		Status: "success",
		ResultParsed: map[string]any{
			"answer": "done",
		},
	}))
	waitForUploads(t, func() bool {
		found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
		if err != nil || found.ResultParsed == nil {
			return false
		}
		result, ok := found.ResultParsed.(map[string]interface{})
		return ok && result["answer"] == "done"
	})

	found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, longInput, found.ArgumentsParsed.(map[string]interface{})["query"])
	assert.Equal(t, "done", found.ResultParsed.(map[string]interface{})["answer"])
}

func TestHybrid_A2ACorrelationReconciliationUsesInnerStore(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	now := time.Now().UTC()
	taskID, contextID := "task-hybrid", "context-hybrid"
	request := &AgentLog{ID: "hybrid-request", Timestamp: now, RecordKind: "request", Status: "success", AgentName: "fixture", RequestID: "hybrid-request-id"}
	event := &AgentLog{ID: "hybrid-event", Timestamp: now.Add(time.Second), RecordKind: "event", Status: "success", AgentName: "fixture", RequestID: "hybrid-request-id", TaskID: &taskID, ContextID: &contextID}

	_, err := hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{request})
	require.NoError(t, err)
	require.NoError(t, hybrid.ReconcileAgentCorrelation(ctx, []*AgentLog{request}))
	_, err = hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{event})
	require.NoError(t, err)
	require.NoError(t, hybrid.ReconcileAgentCorrelation(ctx, []*AgentLog{event}))

	found, err := inner.FindAgentLog(ctx, request.ID)
	require.NoError(t, err)
	require.Equal(t, taskID, *found.TaskID)
	require.Equal(t, contextID, *found.ContextID)
}

func TestHybrid_AgentLogPayloadRoundTrip(t *testing.T) {
	rawRequest, rawResponse := "cmVxdWVzdA==", "/wA="
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	requestBody := `{"jsonrpc":"2.0","method":"SendMessage"}`
	responseBody := `{"jsonrpc":"2.0","result":{"taskId":"task-1"}}`
	pluginLogs := `[{"plugin_name":"audit"}]`
	errorDetails := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream failed"}}
	entry := &AgentLog{
		ID: "a2a-1", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-a2a-1",
		RawRequest: &rawRequest, RawResponse: &rawResponse,
		RequestBody: &requestBody, ResponseBody: &responseBody, PluginLogs: pluginLogs, ErrorDetailsParsed: errorDetails,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, dbOnly.RequestBody)
	require.NotNil(t, dbOnly.ResponseBody)
	assert.Equal(t, requestBody, *dbOnly.RequestBody)
	assert.Equal(t, responseBody, *dbOnly.ResponseBody)
	require.NotNil(t, dbOnly.PayloadReference)
	assert.Equal(t, AgentLogObjectKey("test", ts, entry.ID), *dbOnly.PayloadReference)
	assert.Equal(t, "SendMessage", dbOnly.Operation)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, requestBody, *found.RequestBody)
	assert.Equal(t, responseBody, *found.ResponseBody)

	operation, err := hybrid.FindAgentLogOperation(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, pluginLogs, operation.PluginLogs)
	require.NotNil(t, operation.ErrorDetails)
	assert.Equal(t, "upstream failed", operation.ErrorDetails.Error.Message)
	require.Nil(t, dbOnly.RawRequest)
	require.Nil(t, dbOnly.RawResponse)
	require.Equal(t, rawRequest, *operation.RawRequest)
	require.Equal(t, rawResponse, *operation.RawResponse)
}

func TestHybrid_HiddenAgentLogRetainsObjectWithoutHydration(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	requestBody := `{"message":"secret"}`
	entry := &AgentLog{
		ID: "agent-hidden", Timestamp: time.Now().UTC(), RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-hidden",
		RequestBody: &requestBody, ContentHidden: true,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.True(t, dbOnly.ContentHidden)
	require.Nil(t, dbOnly.RequestBody)
	require.NotNil(t, dbOnly.PayloadReference)
	payload, err := objStore.Get(ctx, *dbOnly.PayloadReference)
	require.NoError(t, err)
	hydratedPayload := &AgentLog{}
	require.NoError(t, MergeAgentLogPayloadFromJSON(hydratedPayload, payload))
	require.NotNil(t, hydratedPayload.RequestBody)
	require.Equal(t, requestBody, *hydratedPayload.RequestBody)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.True(t, found.ContentHidden)
	require.Nil(t, found.RequestBody)
}

func TestHybrid_UpdateAgentLogOffloadsMergedPayload(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	requestBody := `{"request":"original"}`
	responseBody := `{"response":"original"}`
	updatedResponseBody := `{"response":"updated"}`
	entry := &AgentLog{
		ID: "agent-update", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-update",
		RequestBody: &requestBody, ResponseBody: &responseBody,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{
		"response_body": updatedResponseBody,
	}))
	waitForUploads(t, func() bool {
		found, err := hybrid.FindAgentLog(ctx, entry.ID)
		return err == nil && found.ResponseBody != nil && *found.ResponseBody == updatedResponseBody
	})

	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, dbOnly.RequestBody)
	require.NotNil(t, dbOnly.ResponseBody)
	assert.Equal(t, requestBody, *dbOnly.RequestBody)
	assert.Equal(t, updatedResponseBody, *dbOnly.ResponseBody)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, requestBody, *found.RequestBody)
	assert.Equal(t, updatedResponseBody, *found.ResponseBody)
}

func TestHybrid_UpdateAgentLogUploadFailureKeepsUpdatedDatabaseFallback(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	originalResponseBody := `{"response":"original"}`
	updatedResponseBody := `{"response":"updated"}`
	secondUpdatedResponseBody := `{"response":"updated again"}`
	entry := &AgentLog{
		ID: "agent-update-upload-failure", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-update-upload-failure",
		ResponseBody: &originalResponseBody,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	objStore.PutErr = assert.AnError
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{
		"response_body": updatedResponseBody,
	}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })

	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, dbOnly.HasObject)
	require.NotNil(t, dbOnly.ResponseBody)
	assert.Equal(t, updatedResponseBody, *dbOnly.ResponseBody)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, updatedResponseBody, *found.ResponseBody)

	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{
		"response_body": secondUpdatedResponseBody,
	}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 2 })

	dbOnly, err = inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, dbOnly.HasObject)
	require.NotNil(t, dbOnly.ResponseBody)
	assert.Equal(t, secondUpdatedResponseBody, *dbOnly.ResponseBody)
}

// TestHybrid_UpdateAgentLogKeepsBodiesWhileFlagPending: the object is written
// but its has_object flip has not landed (the ClickHouse batcher queues it).
// A response-only update must carry the full request body over from the
// object, not rebuild the object from the row's truncated preview.
func TestHybrid_UpdateAgentLogKeepsBodiesWhileFlagPending(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	requestBody := strings.Repeat("r", maxA2APayloadPreviewRunes+100)
	responseBody := `{"response":"original"}`
	updatedResponseBody := `{"response":"updated"}`
	entry := &AgentLog{
		ID: "agent-flag-pending", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-flag-pending",
		RequestBody: &requestBody, ResponseBody: &responseBody,
	}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})
	// Put done, flip still pending.
	require.NoError(t, inner.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"has_object": false}))

	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{
		"response_body": updatedResponseBody,
	}))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	row, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	stored, err := objStore.Get(ctx, *row.PayloadReference)
	require.NoError(t, err)
	fromObject := &AgentLog{}
	require.NoError(t, MergeAgentLogPayloadFromJSON(fromObject, stored))
	require.NotNil(t, fromObject.RequestBody)
	assert.Equal(t, requestBody, *fromObject.RequestBody, "the full request body must survive a response-only update")
	require.NotNil(t, fromObject.ResponseBody)
	assert.Equal(t, updatedResponseBody, *fromObject.ResponseBody)
}

// TestHybrid_UpdateAgentLogIgnoresStaleObjectAfterFailedUpload: when a newer
// update's upload failed, has_object is false and the stored object is older
// than the row. A later update must keep the row's newer bodies, not restore
// the stale ones from that object.
func TestHybrid_UpdateAgentLogIgnoresStaleObjectAfterFailedUpload(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	staleRequest := `{"request":"stale"}`
	newerRequest := `{"request":"newer"}`
	updatedResponseBody := `{"response":"updated"}`
	entry := &AgentLog{
		ID: "agent-stale-object", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-stale-object",
		RequestBody: &staleRequest,
	}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	objStore.PutErr = assert.AnError
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"request_body": newerRequest}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })
	objStore.PutErr = nil

	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"response_body": updatedResponseBody}))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})
	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, newerRequest, *found.RequestBody, "the stale object must not overwrite the newer request body")
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, updatedResponseBody, *found.ResponseBody)
}

// TestHybrid_UpdateAgentLogSamePreviewDoesNotRestoreOlderBody: two request
// bodies that share their first maxA2APayloadPreviewRunes runes get the same
// row preview. When the newer one's upload fails, a later response-only update
// must not take the older body back from storage just because the previews
// match.
func TestHybrid_UpdateAgentLogSamePreviewDoesNotRestoreOlderBody(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	shared := strings.Repeat("p", maxA2APayloadPreviewRunes)
	olderRequest := shared + "-older"
	newerRequest := shared + "-newer"
	updatedResponseBody := `{"response":"updated"}`
	entry := &AgentLog{
		ID: "agent-same-preview", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-same-preview",
		RequestBody: &olderRequest,
	}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	objStore.PutErr = assert.AnError
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"request_body": newerRequest}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })
	objStore.PutErr = nil
	row, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, row.RequestBody)
	olderPreview := truncateRunes(olderRequest, maxA2APayloadPreviewRunes)
	require.Equal(t, olderPreview, *row.RequestBody, "the fixture needs both bodies to share one preview")

	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"response_body": updatedResponseBody}))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})
	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.NotEqual(t, olderRequest, *found.RequestBody, "the older body must not come back from storage")
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, updatedResponseBody, *found.ResponseBody)
}

func TestHybrid_AgentLogDuplicateDoesNotOverwritePayload(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	originalBody := `{"message":"original"}`
	duplicateBody := `{"message":"duplicate"}`
	original := &AgentLog{
		ID: "agent-duplicate", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-duplicate",
		RequestBody: &originalBody,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{original})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, original.ID)
		return err == nil && row.HasObject
	})

	duplicate := *original
	duplicate.RequestBody = &duplicateBody
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{&duplicate})))

	found, err := hybrid.FindAgentLog(ctx, original.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, originalBody, *found.RequestBody)
}

func TestHybrid_AgentLogDuplicateInSameBatchDoesNotOverwritePayload(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	originalBody := `{"message":"original"}`
	duplicateBody := `{"message":"duplicate"}`
	original := &AgentLog{
		ID: "agent-same-batch-duplicate", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-same-batch-duplicate",
		RequestBody: &originalBody,
	}
	duplicate := *original
	duplicate.RequestBody = &duplicateBody

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{original, &duplicate})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, original.ID)
		return err == nil && row.HasObject
	})

	found, err := hybrid.FindAgentLog(ctx, original.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, originalBody, *found.RequestBody)
}

func TestHybrid_DeleteAgentLogsRemovesCorrelatedObjects(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	requestBody := `{"request":"body"}`
	eventBody := `{"event":"body"}`
	unrelatedBody := `{"unrelated":"body"}`
	entries := []*AgentLog{
		{ID: "delete-request", Timestamp: ts, RecordKind: "request", Operation: "SendStreamingMessage", Status: "success", AgentName: "fixture", RequestID: "delete-operation", RequestBody: &requestBody},
		{ID: "delete-event", Timestamp: ts.Add(time.Second), RecordKind: "event", Operation: "SendStreamingMessage", Status: "success", AgentName: "fixture", RequestID: "delete-operation", EventBody: &eventBody},
		{ID: "keep-request", Timestamp: ts.Add(2 * time.Second), RecordKind: "request", Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "keep-operation", RequestBody: &unrelatedBody},
	}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, entries)))
	for _, entry := range entries {
		entry := entry
		waitForUploads(t, func() bool {
			row, err := inner.FindAgentLog(ctx, entry.ID)
			return err == nil && row.HasObject
		})
	}

	require.NoError(t, hybrid.DeleteAgentLogs(ctx, []string{"delete-request"}))
	_, err := inner.FindAgentLog(ctx, "delete-request")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = inner.FindAgentLog(ctx, "delete-event")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = objStore.Get(ctx, AgentLogObjectKey("test", entries[0].Timestamp, entries[0].ID))
	require.Error(t, err)
	_, err = objStore.Get(ctx, AgentLogObjectKey("test", entries[1].Timestamp, entries[1].ID))
	require.Error(t, err)
	_, err = inner.FindAgentLog(ctx, "keep-request")
	require.NoError(t, err)
	_, err = objStore.Get(ctx, AgentLogObjectKey("test", entries[2].Timestamp, entries[2].ID))
	require.NoError(t, err)
}

func TestHybrid_A2AEventBodyRoundTripKeepsBoundedDatabasePreview(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	body := `{"message":"` + string(make([]byte, maxA2APayloadPreviewRunes+50)) + `"}`
	sequence := int64(1)
	entry := &AgentLog{
		ID: "a2a-event-1", Timestamp: time.Now().UTC(), RecordKind: "event",
		Operation: "SendStreamingMessage", Status: "success", AgentName: "fixture", RequestID: "operation-1",
		EventSequence: &sequence, EventBody: &body,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})
	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, dbOnly.EventBody)
	assert.LessOrEqual(t, len([]rune(*dbOnly.EventBody)), maxA2APayloadPreviewRunes)
	assert.Equal(t, int64(1), *dbOnly.EventSequence)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.EventBody)
	assert.Equal(t, body, *found.EventBody)
	assert.Equal(t, 1, objStore.Len())
}

func TestHybrid_AgentLogUploadFailureRetainsBoundedDatabaseFallback(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	objStore.PutErr = assert.AnError
	requestBody := `{"message":"` + string(make([]byte, maxA2APayloadPreviewRunes+50)) + `"}`
	responseBody := `{"result":"` + string(make([]byte, maxA2APayloadPreviewRunes+50)) + `"}`
	entry := &AgentLog{
		ID: "a2a-put-failure", Timestamp: time.Now().UTC(), RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-a2a-put-failure",
		RequestBody: &requestBody, ResponseBody: &responseBody,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(context.Background(), []*AgentLog{entry})))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })
	row, err := inner.FindAgentLog(context.Background(), entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	require.NotNil(t, row.RequestBody)
	require.NotNil(t, row.ResponseBody)
	assert.LessOrEqual(t, len([]rune(*row.RequestBody)), maxA2APayloadPreviewRunes)
	assert.LessOrEqual(t, len([]rune(*row.ResponseBody)), maxA2APayloadPreviewRunes)
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_AgentLogQueueRejectionRetainsBoundedDatabaseFallback(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	hybrid.pendingBytes.Store(defaultMaxUploadQueueBytes)
	requestBody := `{"id":"task-1"}`
	entry := &AgentLog{
		ID: "a2a-queue-drop", Timestamp: time.Now().UTC(), RecordKind: "request",
		Operation: "GetTask", Status: "success", AgentName: "fixture", RequestID: "req-a2a-queue-drop",
		RequestBody: &requestBody,
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(context.Background(), []*AgentLog{entry})))
	row, err := inner.FindAgentLog(context.Background(), entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	require.NotNil(t, row.RequestBody)
	assert.Equal(t, requestBody, *row.RequestBody)
	assert.Equal(t, int64(1), hybrid.DroppedUploads())
	assert.Equal(t, 0, objStore.Len())
	hybrid.pendingBytes.Store(0)
}

func TestHybrid_AgentLogWithoutPayloadStaysInDatabaseOnly(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	entry := &AgentLog{
		ID: "a2a-metadata", Timestamp: time.Now().UTC(), RecordKind: "request",
		Operation: "GetTask", Status: "success", AgentName: "fixture", RequestID: "req-a2a-metadata",
	}

	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	row, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	assert.Nil(t, row.PayloadReference)
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_ProcessMCPUploadSkipsMissingRowsWithEmptyStatus(t *testing.T) {
	hybrid, _, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())

	hybrid.processUpload(&uploadWork{
		logID:     "mcp-missing-row",
		timestamp: time.Now().UTC(),
		key:       MCPToolObjectKey(hybrid.prefix, time.Now().UTC(), "mcp-missing-row"),
		kind:      uploadKindMCP,
		payload:   []byte(`{"id":"mcp-missing-row"}`),
	})

	assert.Equal(t, 0, objStore.Len())
	assert.Equal(t, int64(1), hybrid.DroppedUploads())
}

func TestHybrid_DeleteMCPToolLogsDeletesObjects(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &MCPToolLog{
		ID:          "mcp-delete",
		RequestID:   "req-delete",
		Timestamp:   time.Now().UTC(),
		ToolName:    "echo",
		ServerLabel: "local",
		Status:      "success",
		ArgumentsParsed: map[string]any{
			"input": "delete me",
		},
	}
	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, inner, entry.ID)

	require.NoError(t, hybrid.DeleteMCPToolLogs(ctx, []string{entry.ID}))
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_PutFailureDropsUpload(t *testing.T) {
	hybrid, _, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	// Simulate S3 write failure.
	objStore.PutErr = assert.AnError

	content := "important input"
	entry := &Log{
		ID:        "put-fail-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })

	// Upload should have been dropped.
	assert.Equal(t, 0, objStore.Len(), "no object should be stored when Put fails")
	assert.Equal(t, int64(1), hybrid.DroppedUploads(), "dropped upload should be counted")

	// DB row exists but has_object remains false since the upload failed.
	found, err := hybrid.FindByID(ctx, "put-fail-1")
	require.NoError(t, err)
	assert.False(t, found.HasObject, "has_object should remain false when upload fails")
}

func TestHybrid_DeleteLog(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &Log{
		ID:           "del-1",
		Timestamp:    time.Now().UTC(),
		Provider:     "anthropic",
		Model:        "claude-3",
		Status:       "success",
		Object:       "chat.completion",
		InputHistory: `[{"role":"user","content":"delete me"}]`,
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)
	assert.Equal(t, 1, objStore.Len())

	err := hybrid.DeleteLog(ctx, "del-1")
	require.NoError(t, err)

	// Object should be deleted from S3.
	assert.Equal(t, 0, objStore.Len())

	// DB should also be empty.
	_, err = hybrid.FindByID(ctx, "del-1")
	assert.Error(t, err)
}

// noObjectFlagStore fails every update that sets has_object, as a flag
// update that never lands.
type noObjectFlagStore struct{ LogStore }

// Update refuses the has_object flip and passes every other update through.
func (s noObjectFlagStore) Update(ctx context.Context, id string, entry any) error {
	if m, ok := entry.(map[string]any); ok {
		if _, flip := m["has_object"]; flip {
			return errors.New("flag update failed")
		}
	}
	return s.LogStore.Update(ctx, id, entry)
}

// refusesFlip reports whether updates set has_object.
func refusesFlip(updates map[string]any) bool {
	_, flip := updates["has_object"]
	return flip
}

// UpdateMCPToolLog refuses the has_object flip.
func (s noObjectFlagStore) UpdateMCPToolLog(ctx context.Context, id string, updates any) error {
	if m, ok := updates.(map[string]any); ok && refusesFlip(m) {
		return errors.New("flag update failed")
	}
	return s.LogStore.UpdateMCPToolLog(ctx, id, updates)
}

// UpdateAgentLog refuses the has_object flip.
func (s noObjectFlagStore) UpdateAgentLog(ctx context.Context, id string, updates any) error {
	if m, ok := updates.(map[string]any); ok && refusesFlip(m) {
		return errors.New("flag update failed")
	}
	return s.LogStore.UpdateAgentLog(ctx, id, updates)
}

// UpdateRelayLog refuses the has_object flip.
func (s noObjectFlagStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	if refusesFlip(updates) {
		return errors.New("flag update failed")
	}
	return s.LogStore.UpdateRelayLog(ctx, id, updates)
}

// TestHybrid_DeleteBeforeTheMarkRemovesTheObject: a log deleted after its
// payload object is written but before its has_object flag is set (the mark
// goes out in a later batch, or its update failed) leaves no object behind,
// through DeleteLog and DeleteLogs alike.
func TestHybrid_DeleteBeforeTheMarkRemovesTheObject(t *testing.T) {
	for name, del := range map[string]func(*HybridLogStore, string) error{
		"DeleteLog":  func(h *HybridLogStore, id string) error { return h.DeleteLog(context.Background(), id) },
		"DeleteLogs": func(h *HybridLogStore, id string) error { return h.DeleteLogs(context.Background(), []string{id}) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
			require.NoError(t, err)
			objStore := objectstore.NewInMemoryObjectStore()
			hybrid := newHybridLogStore(noObjectFlagStore{inner}, objStore, "test", hybridTestLogger{}, nil, nil)
			defer hybrid.Close(ctx)
			entry := &Log{ID: "del-unmarked", Timestamp: time.Now().UTC(), Provider: "openai", Model: "gpt-4o", Status: "success",
				Object: "chat.completion", InputHistory: `[{"role":"user","content":"delete me"}]`}
			require.NoError(t, entry.SerializeFields())
			require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
			waitForUploads(t, func() bool { return objStore.Len() == 1 })
			row, err := inner.FindByID(ctx, entry.ID)
			require.NoError(t, err)
			require.False(t, row.HasObject)
			require.NoError(t, del(hybrid, entry.ID))
			assert.Equal(t, 0, objStore.Len(), "the deleted log's object is left in the bucket")
		})
	}
}

// TestHybrid_DeleteBeforeTheMarkRemovesOtherKindsObjects: an MCP, agent or
// relay log deleted after its payload object is written but before its
// has_object flag is set leaves no object behind, as an LLM log does.
func TestHybrid_DeleteBeforeTheMarkRemovesOtherKindsObjects(t *testing.T) {
	ts := time.Now().UTC()
	body := `{"query":"delete me"}`
	for name, kind := range map[string]struct {
		create func(*HybridLogStore) error
		del    func(*HybridLogStore) error
	}{
		"MCP": {
			create: func(h *HybridLogStore) error {
				return h.CreateMCPToolLog(context.Background(), &MCPToolLog{ID: "unmarked", RequestID: "r", Timestamp: ts, ToolName: "echo", ServerLabel: "local", Status: "success", ArgumentsParsed: map[string]any{"input": "x"}})
			},
			del: func(h *HybridLogStore) error { return h.DeleteMCPToolLogs(context.Background(), []string{"unmarked"}) },
		},
		"agent": {
			create: func(h *HybridLogStore) error {
				return agentLogsCreateError(h.BatchCreateAgentLogsIfNotExists(context.Background(), []*AgentLog{{ID: "unmarked", Timestamp: ts, RecordKind: "request", Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "op", RequestBody: &body}}))
			},
			del: func(h *HybridLogStore) error { return h.DeleteAgentLogs(context.Background(), []string{"unmarked"}) },
		},
		"relay": {
			create: func(h *HybridLogStore) error {
				_, err := h.BatchCreateRelayLogsIfNotExists(context.Background(), []*RelayLog{relayLogWithBodies("unmarked", ts, body, `{"ok":true}`)})
				return err
			},
			del: func(h *HybridLogStore) error { return h.DeleteRelayLogs(context.Background(), []string{"unmarked"}) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
			require.NoError(t, err)
			objStore := objectstore.NewInMemoryObjectStore()
			hybrid := newHybridLogStore(noObjectFlagStore{inner}, objStore, "test", hybridTestLogger{}, nil, nil)
			defer hybrid.Close(ctx)
			require.NoError(t, kind.create(hybrid))
			waitForUploads(t, func() bool { return objStore.Len() == 1 })
			require.NoError(t, kind.del(hybrid))
			assert.Equal(t, 0, objStore.Len(), "the deleted log's object is left in the bucket")
		})
	}
}

// partialDeleteStore deletes the logs and then reports the topic cleanup
// failure ClickHouse reports, which no SQLite store can be made to.
type partialDeleteStore struct{ LogStore }

func (s partialDeleteStore) DeleteLog(ctx context.Context, id string) error {
	if err := s.LogStore.DeleteLog(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("%w: cleanup failed", ErrPartialLogDelete)
}

func (s partialDeleteStore) DeleteLogs(ctx context.Context, ids []string) error {
	if err := s.LogStore.DeleteLogs(ctx, ids); err != nil {
		return err
	}
	return fmt.Errorf("%w: cleanup failed", ErrPartialLogDelete)
}

// A partial delete removed the rows, so their payloads leave object storage
// too, and the caller still gets the error.
func TestHybrid_PartialDeleteStillDeletesObjects(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	for _, id := range []string{"partial-1", "partial-2"} {
		entry := &Log{ID: id, Timestamp: time.Now().UTC(), Provider: "anthropic", Model: "claude-3", Status: "success", Object: "chat.completion", InputHistory: `[{"role":"user","content":"delete me"}]`}
		require.NoError(t, entry.SerializeFields())
		require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
		waitForOffload(t, inner, id)
	}
	require.Equal(t, 2, objStore.Len())
	hybrid.inner = partialDeleteStore{LogStore: inner}

	require.ErrorIs(t, hybrid.DeleteLog(ctx, "partial-1"), ErrPartialLogDelete)
	assert.Equal(t, 1, objStore.Len())
	require.ErrorIs(t, hybrid.DeleteLogs(ctx, []string{"partial-2"}), ErrPartialLogDelete)
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_Tags(t *testing.T) {
	hybrid, _, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	ts := time.Date(2026, 4, 3, 14, 30, 0, 0, time.UTC)
	vkID := "vk_test"
	entry := &Log{
		ID:           "tag-1",
		Timestamp:    ts,
		Provider:     "anthropic",
		Model:        "claude-3",
		Status:       "error",
		Object:       "chat.completion",
		VirtualKeyID: &vkID,
		Stream:       true,
		InputHistory: `[{"role":"user","content":"test"}]`,
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	key := ObjectKey("test", ts, "tag-1")
	tags := objStore.GetTags(key)
	assert.Equal(t, "anthropic", tags["provider"])
	assert.Equal(t, "error", tags["status"])
	assert.Equal(t, "true", tags["has_error"])
	assert.Equal(t, "true", tags["stream"])
	assert.Equal(t, "vk_test", tags["virtual_key_id"])
	assert.Equal(t, "2026-04-03", tags["date"])
}

func TestHybrid_MetadataIsRetainedInDBAndWrittenToObjectPayload(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	ts := time.Date(2026, 4, 3, 14, 30, 0, 0, time.UTC)
	inputContent := "Hello"
	entry := &Log{
		ID:        "metadata-1",
		Timestamp: ts,
		Provider:  "openai",
		Model:     "gpt-4",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &inputContent}},
		},
		MetadataParsed: map[string]interface{}{
			"cortex-user-id": "user-123",
			"team":           "payments",
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	dbLog, err := inner.FindByID(ctx, "metadata-1")
	require.NoError(t, err)
	require.NotNil(t, dbLog.Metadata)
	assert.Contains(t, *dbLog.Metadata, "cortex-user-id")

	// Metadata is DB-authoritative but a copy is written to the object store
	// snapshot so consumers reading objects directly see custom attributes.
	key := ObjectKey("test", ts, "metadata-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	var payload map[string]string
	require.NoError(t, sonic.Unmarshal(rawPayload, &payload))
	require.Contains(t, payload, "metadata", "metadata must be written to the object store snapshot")
	assert.Contains(t, payload["metadata"], "cortex-user-id")
	assert.Contains(t, payload["metadata"], "payments")

	// Hydration still returns metadata, sourced from the DB row.
	found, err := hybrid.FindByID(ctx, "metadata-1")
	require.NoError(t, err)
	assert.Equal(t, "user-123", found.MetadataParsed["cortex-user-id"])
	assert.Equal(t, "payments", found.MetadataParsed["team"])
}

func TestHybrid_ContentSummaryIsInputOnly(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	inputText := "What is the capital of France?"
	outputText := "The capital of France is Paris."
	entry := &Log{
		ID:        "summary-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &inputText}},
		},
		OutputMessageParsed: &schemas.ChatMessage{
			Content: &schemas.ChatMessageContent{ContentStr: &outputText},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))

	// Read from inner DB to check content_summary.
	dbLog, err := inner.FindByID(ctx, "summary-1")
	require.NoError(t, err)
	assert.Contains(t, dbLog.ContentSummary, "capital of France")
	assert.NotContains(t, dbLog.ContentSummary, "Paris", "content_summary should not contain output text")
}

// An agent-loop request whose history has no user text keeps the latest tool
// result as its list preview instead of an empty summary.
func TestHybrid_ContentSummaryFallsBackToToolResult(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	system := "You are an agent."
	toolResult := "25\nexit=0\ncurrent-context: my-own-context"
	callID := "toolu_1"
	entry := &Log{
		ID:        "summary-tool-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: &system}},
			{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: &toolResult}, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &callID}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))

	dbLog, err := inner.FindByID(ctx, "summary-tool-1")
	require.NoError(t, err)
	assert.Equal(t, toolResult, dbLog.ContentSummary)
}

func TestHybrid_ResponsesInputHistoryPreservesLastUserMessage(t *testing.T) {
	// Responses API requests carry their history in responses_input_history
	// rather than input_history. After offload, the DB row must retain the last
	// user message there so the log list can render a preview instead of "-"
	// (the full history lives in object storage). Mirrors the input_history
	// behaviour for chat completions.
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	system := "You are a helpful assistant."
	userMsg := "Can you reason about pythagoras theorem?"
	entry := &Log{
		ID:        "resp-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-5.5",
		Status:    "success",
		Object:    "responses",
		ResponsesInputHistoryParsed: []schemas.ResponsesMessage{
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentStr: &system}},
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: &userMsg}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "resp-1")

	// DB row keeps only the last user message as a preview — not the system message.
	dbLog, err := inner.FindByID(ctx, "resp-1")
	require.NoError(t, err)
	assert.Contains(t, dbLog.ResponsesInputHistory, "pythagoras theorem", "last user message should be preserved in DB for the list preview")
	assert.NotContains(t, dbLog.ResponsesInputHistory, "helpful assistant", "only the last user message should be kept, not the full history")
	assert.Contains(t, dbLog.ContentSummary, "pythagoras theorem", "content_summary should contain the user text")

	// The full responses history (including the system message) lives in S3.
	key := ObjectKey("test", entry.Timestamp, "resp-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.Contains(t, string(rawPayload), "helpful assistant", "full responses history should be offloaded to object storage")

	// FindByID hydrates the full history back from S3.
	found, err := hybrid.FindByID(ctx, "resp-1")
	require.NoError(t, err)
	require.Len(t, found.ResponsesInputHistoryParsed, 2, "full responses history should be hydrated from S3")
}

func TestHybrid_AttachmentsStrippedFromChatPreview(t *testing.T) {
	// The last-user-message preview kept in the input_history DB column must not
	// carry attachment payloads (base64 images/files/audio) — they are replaced
	// with a placeholder. The full message, base64 included, lives only in
	// object storage and is hydrated back on FindByID.
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	imageData := "data:image/png;base64,FAKEB64IMAGEDATA"
	pdfData := "FAKEB64PDFDATA"
	entry := &Log{
		ID:        "chat-attach-1",
		Timestamp: time.Now().UTC(),
		Provider:  "anthropic",
		Model:     "claude-3",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("summarize this pdf")},
				{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: imageData}},
				{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileData: schemas.Ptr(pdfData), Filename: schemas.Ptr("report.pdf")}},
			}}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "chat-attach-1")

	// DB preview keeps the text and block structure but not the payloads.
	dbLog, err := inner.FindByID(ctx, "chat-attach-1")
	require.NoError(t, err)
	assert.Contains(t, dbLog.InputHistory, "summarize this pdf")
	assert.Contains(t, dbLog.InputHistory, attachmentStrippedPlaceholder)
	assert.Contains(t, dbLog.InputHistory, "report.pdf", "filename should survive stripping")
	assert.NotContains(t, dbLog.InputHistory, "FAKEB64IMAGEDATA", "base64 image must not reach the DB row")
	assert.NotContains(t, dbLog.InputHistory, pdfData, "base64 file data must not reach the DB row")
	assert.Contains(t, dbLog.ContentSummary, "summarize this pdf")

	// Full payload, base64 included, is offloaded to object storage.
	key := ObjectKey("test", entry.Timestamp, "chat-attach-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.Contains(t, string(rawPayload), "FAKEB64IMAGEDATA")
	assert.Contains(t, string(rawPayload), pdfData)

	// Copy-on-write: the caller's parsed structs must be untouched.
	blocks := entry.InputHistoryParsed[0].Content.ContentBlocks
	assert.Equal(t, imageData, blocks[1].ImageURLStruct.URL)
	assert.Equal(t, pdfData, *blocks[2].File.FileData)

	// FindByID hydrates the full message back from object storage.
	found, err := hybrid.FindByID(ctx, "chat-attach-1")
	require.NoError(t, err)
	require.Len(t, found.InputHistoryParsed, 1)
	assert.Equal(t, imageData, found.InputHistoryParsed[0].Content.ContentBlocks[1].ImageURLStruct.URL)
}

func TestHybrid_AttachmentsStrippedFromResponsesPreview(t *testing.T) {
	// Mirrors TestHybrid_AttachmentsStrippedFromChatPreview for the Responses
	// API preview stored in responses_input_history.
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	imageData := "data:image/jpeg;base64,FAKEB64RESPIMAGE"
	pdfData := "FAKEB64RESPPDF"
	entry := &Log{
		ID:        "resp-attach-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-5.5",
		Status:    "success",
		Object:    "responses",
		ResponsesInputHistoryParsed: []schemas.ResponsesMessage{
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("what is in this file")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr(imageData)}},
				{Type: schemas.ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileData: schemas.Ptr(pdfData), Filename: schemas.Ptr("doc.pdf")}},
			}}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "resp-attach-1")

	dbLog, err := inner.FindByID(ctx, "resp-attach-1")
	require.NoError(t, err)
	assert.Contains(t, dbLog.ResponsesInputHistory, "what is in this file")
	assert.Contains(t, dbLog.ResponsesInputHistory, attachmentStrippedPlaceholder)
	assert.Contains(t, dbLog.ResponsesInputHistory, "doc.pdf", "filename should survive stripping")
	assert.NotContains(t, dbLog.ResponsesInputHistory, "FAKEB64RESPIMAGE", "base64 image must not reach the DB row")
	assert.NotContains(t, dbLog.ResponsesInputHistory, pdfData, "base64 file data must not reach the DB row")
	assert.Contains(t, dbLog.ContentSummary, "what is in this file")

	key := ObjectKey("test", entry.Timestamp, "resp-attach-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.Contains(t, string(rawPayload), "FAKEB64RESPIMAGE")
	assert.Contains(t, string(rawPayload), pdfData)

	// Copy-on-write: the caller's parsed structs must be untouched.
	blocks := entry.ResponsesInputHistoryParsed[0].Content.ContentBlocks
	assert.Equal(t, imageData, *blocks[1].ImageURL)
	assert.Equal(t, pdfData, *blocks[2].FileData)

	found, err := hybrid.FindByID(ctx, "resp-attach-1")
	require.NoError(t, err)
	require.Len(t, found.ResponsesInputHistoryParsed, 1)
	assert.Equal(t, imageData, *found.ResponsesInputHistoryParsed[0].Content.ContentBlocks[1].ImageURL)
}

func TestHybrid_TokenUsageSummaryForListPreview(t *testing.T) {
	// Pricing metadata stays in the DB even when content is offloaded. List queries
	// may still use their lightweight projection and rebuild a usage summary from
	// denormalized counters.
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &Log{
		ID:        "chat-tokens-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-4",
		Status:    "success",
		Object:    "chat.completion",
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens:     120,
			CompletionTokens: 45,
			TotalTokens:      165,
		},
		CacheDebugParsed: &schemas.BifrostCacheMetadata{CacheHit: true},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	dbLog, err := inner.FindByID(ctx, "chat-tokens-1")
	require.NoError(t, err)
	assert.NotEmpty(t, dbLog.TokenUsage, "pricing metadata must stay in log_store")
	assert.NotEmpty(t, dbLog.CacheDebug, "cache pricing metadata must stay in log_store")
	assert.Equal(t, 120, dbLog.PromptTokens)
	assert.Equal(t, 45, dbLog.CompletionTokens)
	assert.Equal(t, 165, dbLog.TotalTokens)

	result, err := hybrid.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Logs, 1)
	listLog := result.Logs[0]
	require.NotNil(t, listLog.TokenUsageParsed, "list query should rebuild token_usage from denormalized columns")
	assert.Equal(t, 120, listLog.TokenUsageParsed.PromptTokens)
	assert.Equal(t, 45, listLog.TokenUsageParsed.CompletionTokens)
	assert.Equal(t, 165, listLog.TokenUsageParsed.TotalTokens)

	found, err := hybrid.FindByID(ctx, "chat-tokens-1")
	require.NoError(t, err)
	require.NotNil(t, found.TokenUsageParsed, "detail view should retain full token_usage")
	assert.Equal(t, 165, found.TokenUsageParsed.TotalTokens)
}

func TestHybrid_SpeechInputSummaryForListPreview(t *testing.T) {
	// /audio/speech (TTS) requests carry their text in speech_input, which is
	// offloaded to object storage and cleared from the DB row. The DB must still
	// retain a content_summary so the log list renders the text instead of "-"
	// (the UI uses content_summary as its display fallback once payload fields
	// are offloaded). Same gap exists for responses/image/video inputs.
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	speechText := "The quick brown fox jumps over the lazy dog."
	entry := &Log{
		ID:                "speech-1",
		Timestamp:         time.Now().UTC(),
		Provider:          "openai",
		Model:             "tts-1",
		Status:            "success",
		Object:            "audio.speech",
		SpeechInputParsed: &schemas.SpeechInput{Input: speechText},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "speech-1")

	// speech_input is offloaded to S3 and cleared from the DB row, but the
	// content_summary fallback retains the text for the list preview.
	dbLog, err := inner.FindByID(ctx, "speech-1")
	require.NoError(t, err)
	assert.Empty(t, dbLog.SpeechInput, "speech_input should be offloaded to object storage")
	assert.Contains(t, dbLog.ContentSummary, "quick brown fox", "content_summary should retain the speech text for the list preview")

	// FindByID hydrates the full speech_input back from S3.
	found, err := hybrid.FindByID(ctx, "speech-1")
	require.NoError(t, err)
	require.NotNil(t, found.SpeechInputParsed)
	assert.Equal(t, speechText, found.SpeechInputParsed.Input, "speech_input should be hydrated from S3")
}

// newTestHybridWithExclude creates a HybridLogStore with specific excluded fields.
func newTestHybridWithExclude(t *testing.T, excludeFields []string) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
	t.Helper()
	ctx := context.Background()
	inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	objStore := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, excludeFields, nil)
	return hybrid, inner, objStore
}

func TestHybrid_ExcludeFields_RawRequestStaysInDB(t *testing.T) {
	hybrid, inner, objStore := newTestHybridWithExclude(t, []string{"raw_request", "raw_response"})
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	inputContent := "Hello"
	entry := &Log{
		ID:          "exc-1",
		Timestamp:   time.Now().UTC(),
		Provider:    "openai",
		Model:       "gpt-4",
		Status:      "success",
		Object:      "chat.completion",
		RawRequest:  `{"model":"gpt-4","messages":[]}`,
		RawResponse: `{"id":"chatcmpl-xxx"}`,
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &inputContent}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	// The DB row should still carry raw_request and raw_response (they were excluded from S3).
	dbLog, err := inner.FindByID(ctx, "exc-1")
	require.NoError(t, err)
	assert.NotEmpty(t, dbLog.RawRequest, "raw_request should remain in DB when excluded from S3")
	assert.NotEmpty(t, dbLog.RawResponse, "raw_response should remain in DB when excluded from S3")

	// The S3 payload must NOT contain raw_request or raw_response.
	key := ObjectKey("test", entry.Timestamp, "exc-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.NotContains(t, string(rawPayload), `"raw_request":"`, "raw_request must not appear in S3 payload")
	assert.NotContains(t, string(rawPayload), `"raw_response":"`, "raw_response must not appear in S3 payload")
}

func TestHybrid_ExcludeFields_InputHistoryStaysFullInDB(t *testing.T) {
	// Excluding input_history means the full conversation is stored in DB,
	// not just the last user message. An output_message is included so the
	// S3 upload is not skipped (the payload would otherwise be empty).
	hybrid, inner, objStore := newTestHybridWithExclude(t, []string{"input_history"})
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	system := "You are a helpful assistant."
	user1 := "What is 2+2?"
	assistant1 := "4"
	user2 := "And 3+3?"
	outputText := "6"
	entry := &Log{
		ID:        "exc-ih-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-4",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: &system}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &user1}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &assistant1}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &user2}},
		},
		OutputMessageParsed: &schemas.ChatMessage{
			Content: &schemas.ChatMessageContent{ContentStr: &outputText},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	// DB should contain the FULL input_history (all 4 messages), not just the last user message.
	dbLog, err := inner.FindByID(ctx, "exc-ih-1")
	require.NoError(t, err)
	assert.Contains(t, dbLog.InputHistory, "What is 2+2?", "full history should be in DB")
	assert.Contains(t, dbLog.InputHistory, "You are a helpful assistant.", "system message should be in DB")

	// S3 payload must NOT contain input_history.
	key := ObjectKey("test", entry.Timestamp, "exc-ih-1")
	rawPayload, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.NotContains(t, string(rawPayload), `"input_history":"`, "input_history must not appear in S3 payload when excluded")
	// output_message (not excluded) should be in the payload.
	assert.Contains(t, string(rawPayload), "output_message", "output_message should be in S3 payload")
}

func TestHybrid_ExcludeFields_UnknownFieldIgnored(t *testing.T) {
	// Unknown field names in excludeFields are silently ignored.
	hybrid, _, objStore := newTestHybridWithExclude(t, []string{"nonexistent_field_xyz"})
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	content := "test"
	entry := &Log{
		ID:        "exc-noop-1",
		Timestamp: time.Now().UTC(),
		Provider:  "openai",
		Model:     "gpt-4",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	// Standard behaviour: one object uploaded, input_history offloaded.
	assert.Equal(t, 1, objStore.Len(), "upload should succeed with unknown exclude field")
}

// gateOnlyStore is an inner store that carries a MaintenanceGate and nothing
// else the hybrid constructor or Close touches.
type gateOnlyStore struct {
	LogStore
	migrating bool
}

func (s *gateOnlyStore) MigrationInProgress(context.Context) bool { return s.migrating }
func (s *gateOnlyStore) Close(context.Context) error              { return nil }

// TestHybridMigrationInProgressForwardsToInner pins that the hybrid wrapper
// neither hides nor invents a migration: it reports whatever the inner store
// reports, and false for an inner store without a gate.
func TestHybridMigrationInProgressForwardsToInner(t *testing.T) {
	hybrid, _, _ := newTestHybrid(t)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	assert.False(t, hybrid.MigrationInProgress(context.Background()), "SQLite inner store has no migration lock")

	gated := newHybridLogStore(&gateOnlyStore{migrating: true}, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	t.Cleanup(func() { _ = gated.Close(context.Background()) })
	assert.True(t, gated.MigrationInProgress(context.Background()))

	var _ MaintenanceGate = hybrid
}

// TestHybrid_BatchUpdateKeepsDBRowContentFree covers a reconcile onto a row that
// has no stored object yet (its partial insert never offloaded anything): the
// scalar columns land on the DB row, the output is offloaded like an insert's
// would be, and the DB row never holds content, visible or hidden.
func TestHybrid_BatchUpdateKeepsDBRowContentFree(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	for _, id := range []string{"visible", "hidden"} {
		require.NoError(t, inner.CreateIfNotExists(ctx, &Log{
			ID: id, Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
			Status: "processing", ContentHidden: id == "hidden",
		}))
	}

	output := "reconciled output"
	msg := func() *schemas.ChatMessage {
		return &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}
	}
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "visible", Status: "success", TotalTokens: 7, OutputMessageParsed: msg()},
		{ID: "hidden", Status: "success", TotalTokens: 9, OutputMessageParsed: msg(), ContentHidden: true},
		{ID: "absent", Status: "success"}, // skipped, never inserted
	}))
	waitForOffload(t, inner, "visible")
	waitForOffload(t, inner, "hidden")

	visibleRow, err := inner.FindByID(ctx, "visible")
	require.NoError(t, err)
	assert.Equal(t, "success", visibleRow.Status)
	assert.Equal(t, 7, visibleRow.TotalTokens)
	assert.Empty(t, visibleRow.OutputMessage, "visible reconcile offloads its output instead of writing it to the DB row")
	visible, err := hybrid.FindByID(ctx, "visible")
	require.NoError(t, err)
	assert.Contains(t, visible.OutputMessage, output, "visible row hydrates the reconciled output")

	hiddenRow, err := inner.FindByID(ctx, "hidden")
	require.NoError(t, err)
	assert.Equal(t, "success", hiddenRow.Status)
	assert.Equal(t, 9, hiddenRow.TotalTokens)
	assert.Empty(t, hiddenRow.OutputMessage, "hidden reconcile must not write content into the DB row")
	assert.True(t, hiddenRow.ContentHidden)

	_, err = inner.FindByID(ctx, "absent")
	require.ErrorIs(t, err, ErrNotFound)
}

// TestHybrid_BatchUpdateMergesOutputIntoStoredObject covers the reconcile of a
// request that completed after its pending entry was evicted: the partial row's
// input is already in object storage, so the late output must be merged into
// that object (for hidden and visible rows alike) while the DB row stays
// content-free, exactly as an insert would have left it.
func TestHybrid_BatchUpdateMergesOutputIntoStoredObject(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "the question"
	for _, id := range []string{"merge-visible", "merge-hidden"} {
		entry := &Log{
			ID: id, Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
			Status: "processing", ContentHidden: id == "merge-hidden",
			InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
		}
		require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
		waitForOffload(t, inner, id)
	}

	output := "the answer"
	msg := func() *schemas.ChatMessage {
		return &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}
	}
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "merge-visible", Status: "success", TotalTokens: 7, OutputMessageParsed: msg()},
		{ID: "merge-hidden", Status: "success", TotalTokens: 9, OutputMessageParsed: msg(), ContentHidden: true},
	}))

	for _, id := range []string{"merge-visible", "merge-hidden"} {
		waitForUploads(t, func() bool {
			data, err := objStore.Get(ctx, ObjectKey("test", ts, id))
			return err == nil && strings.Contains(string(data), output)
		})
		data, err := objStore.Get(ctx, ObjectKey("test", ts, id))
		require.NoError(t, err)
		assert.Contains(t, string(data), input, "%s: stored object keeps the input", id)
		assert.Contains(t, string(data), output, "%s: stored object gains the late output", id)

		dbRow, err := inner.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "success", dbRow.Status)
		assert.Empty(t, dbRow.OutputMessage, "%s: DB row stays content-free", id)
	}

	visible, err := hybrid.FindByID(ctx, "merge-visible")
	require.NoError(t, err)
	assert.Equal(t, 7, visible.TotalTokens)
	assert.Contains(t, visible.InputHistory, input)
	assert.Contains(t, visible.OutputMessage, output, "visible row hydrates input and output")

	hidden, err := hybrid.FindByID(ctx, "merge-hidden")
	require.NoError(t, err)
	assert.Equal(t, 9, hidden.TotalTokens)
	assert.True(t, hidden.ContentHidden)
	assert.Empty(t, hidden.OutputMessage, "hidden row never hydrates content")
}

// slowInsertObjectStore delays Puts that carry no output (the insert path's
// payload) so a reconcile upload queued right after an insert can overtake it.
type slowInsertObjectStore struct {
	objectstore.ObjectStore
	delay time.Duration
}

func (s *slowInsertObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	if strings.Contains(string(data), `"output_message":""`) {
		time.Sleep(s.delay)
	}
	return s.ObjectStore.Put(ctx, key, data, tags)
}

func newTestHybridWithObjects(t *testing.T, objects objectstore.ObjectStore) (*HybridLogStore, LogStore) {
	t.Helper()
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	return newHybridLogStore(inner, objects, "test", hybridTestLogger{}, nil, nil), inner
}

// TestHybrid_BatchUpdateUploadOrderedAfterInsertUpload: a reconcile that runs
// before the partial's initial upload has finished must not race it on the
// object key; the stored object ends up with the full input and the output.
// The row is hidden, so the DB holds no copy of the input: an upload built
// from the row would lose it for good.
func TestHybrid_BatchUpdateUploadOrderedAfterInsertUpload(t *testing.T) {
	mem := objectstore.NewInMemoryObjectStore()
	hybrid, inner := newTestHybridWithObjects(t, &slowInsertObjectStore{ObjectStore: mem, delay: 150 * time.Millisecond})
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "the full question"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "ordered", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing", ContentHidden: true,
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}))
	// The insert upload is still in flight: has_object is not set yet.
	row, err := inner.FindByID(ctx, "ordered")
	require.NoError(t, err)
	require.False(t, row.HasObject)

	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "ordered", Status: "success", ContentHidden: true, OutputMessageParsed: &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))

	waitForOffload(t, inner, "ordered")
	waitForUploads(t, func() bool {
		data, err := mem.Get(ctx, ObjectKey("test", ts, "ordered"))
		return err == nil && strings.Contains(string(data), output)
	})
	data, err := mem.Get(ctx, ObjectKey("test", ts, "ordered"))
	require.NoError(t, err)
	assert.Contains(t, string(data), input, "the insert's full input survives the reconcile upload")
	assert.Contains(t, string(data), output, "the reconcile's output survives the insert upload")
}

// TestHybrid_BatchUpdateMergesRepeatedEntriesForOneID: several entries for one
// id in a batch contribute one merged upload, not competing ones.
func TestHybrid_BatchUpdateMergesRepeatedEntriesForOneID(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "question"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "repeated", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}))
	waitForOffload(t, inner, "repeated")

	output := "answer"
	toolCall := "lookup_weather"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "repeated", OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}},
		{ID: "repeated", Status: "success", ToolCallsParsed: []schemas.ChatAssistantMessageToolCall{{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolCall}}}},
	}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, ObjectKey("test", ts, "repeated"))
		return err == nil && strings.Contains(string(data), toolCall)
	})
	data, err := objStore.Get(ctx, ObjectKey("test", ts, "repeated"))
	require.NoError(t, err)
	assert.Contains(t, string(data), input)
	assert.Contains(t, string(data), output, "the first entry's payload is kept")
	assert.Contains(t, string(data), toolCall, "the second entry's payload is kept")
	row, err := inner.FindByID(ctx, "repeated")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
}

// TestHybrid_BatchUpdateLeavesObjectUntouchedWhenReadFails: when the stored
// object cannot be read, the reconcile must not replace it with a payload
// rebuilt from the content-free DB row; the DB scalars still apply.
func TestHybrid_BatchUpdateLeavesObjectUntouchedWhenReadFails(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "hidden question"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "readfail", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing", ContentHidden: true,
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}))
	waitForOffload(t, inner, "readfail")
	before, err := objStore.Get(ctx, ObjectKey("test", ts, "readfail"))
	require.NoError(t, err)
	require.Contains(t, string(before), input)

	objStore.GetErr = fmt.Errorf("simulated transient read failure")
	output := "late answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "readfail", Status: "success", TotalTokens: 5, ContentHidden: true,
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))
	waitForUploads(t, func() bool { return hybrid.droppedUploads.Load() == 1 })
	objStore.GetErr = nil

	after, err := objStore.Get(ctx, ObjectKey("test", ts, "readfail"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a failed read must never overwrite the stored object")
	row, err := inner.FindByID(ctx, "readfail")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, 5, row.TotalTokens)
	assert.Empty(t, row.OutputMessage)
}

// TestHybrid_BatchUpdateMergesOrphanedObjectWhenFlagUnset: has_object=false is
// not proof that no object exists (the Put can succeed while every has_object
// update fails). The merge must still look for the object and lay the output
// over it instead of replacing the saved input.
func TestHybrid_BatchUpdateMergesOrphanedObjectWhenFlagUnset(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	require.NoError(t, inner.CreateIfNotExists(ctx, &Log{
		ID: "orphan", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status: "processing", ContentHidden: true,
	}))
	orphaned, err := sonic.Marshal(map[string]string{"input_history": `[{"role":"user","content":"the orphaned question"}]`})
	require.NoError(t, err)
	require.NoError(t, objStore.Put(ctx, ObjectKey("test", ts, "orphan"), orphaned, nil))

	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "orphan", Status: "success", ContentHidden: true,
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, ObjectKey("test", ts, "orphan"))
		return err == nil && strings.Contains(string(data), output)
	})
	data, err := objStore.Get(ctx, ObjectKey("test", ts, "orphan"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "the orphaned question", "the orphaned object's input must survive the merge")
}

// TestHybrid_BatchUpdateDropsMergeWhenObjectReadIsAmbiguous: with has_object
// unset, a read error that is not "not found" leaves it unknown whether an
// object exists, so the merge upload is dropped rather than risk replacing one.
func TestHybrid_BatchUpdateDropsMergeWhenObjectReadIsAmbiguous(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	require.NoError(t, inner.CreateIfNotExists(ctx, &Log{
		ID: "ambiguous", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing",
	}))
	objStore.GetErr = fmt.Errorf("simulated transient read failure")

	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "ambiguous", Status: "success",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))
	waitForUploads(t, func() bool { return hybrid.droppedUploads.Load() == 1 })
	assert.Equal(t, 0, objStore.Len(), "nothing may be written while the object's existence is unknown")
	row, err := inner.FindByID(ctx, "ambiguous")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status, "the DB scalars still apply")
}

// TestHybrid_BatchUpdateKeepsStoredTimestamp: the reconcile's entry carries no
// timestamp, and the merge must not overwrite the stored object's request time
// with the zero value.
func TestHybrid_BatchUpdateKeepsStoredTimestamp(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC().Add(-90 * time.Minute)

	input := "question"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "keep-ts", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}))
	waitForOffload(t, inner, "keep-ts")

	output := "answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "keep-ts", Status: "success",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, ObjectKey("test", ts, "keep-ts"))
		return err == nil && strings.Contains(string(data), output)
	})

	data, err := objStore.Get(ctx, ObjectKey("test", ts, "keep-ts"))
	require.NoError(t, err)
	var stored map[string]string
	require.NoError(t, sonic.Unmarshal(data, &stored))
	got, err := time.Parse(time.RFC3339Nano, stored["timestamp"])
	require.NoError(t, err)
	assert.True(t, got.Equal(ts), "stored timestamp %s must stay the request time %s", stored["timestamp"], ts.Format(time.RFC3339Nano))
}

// TestHybrid_BatchUpdateRefreshesObjectTags: the partial row saved at eviction
// has no selected key, virtual key or routing rule and stream=false; those are
// only known at completion. The merged object's tags must describe the row as
// the batch leaves it, accumulating every entry for the id in order.
func TestHybrid_BatchUpdateRefreshesObjectTags(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "question"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "tags", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}))
	waitForOffload(t, inner, "tags")
	key := ObjectKey("test", ts, "tags")
	require.Equal(t, "false", objStore.GetTags(key)["stream"])

	vk, rule, output := "vk-1", "rule-1", "answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "tags", SelectedKeyID: "key-1", VirtualKeyID: &vk, Stream: true},
		{ID: "tags", Status: "success", RoutingRuleID: &rule,
			OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}},
	}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, key)
		return err == nil && strings.Contains(string(data), output)
	})

	tags := objStore.GetTags(key)
	assert.Equal(t, "key-1", tags["selected_key_id"], "first entry's selected key")
	assert.Equal(t, "vk-1", tags["virtual_key_id"], "first entry's virtual key")
	assert.Equal(t, "true", tags["stream"], "first entry's stream flag")
	assert.Equal(t, "rule-1", tags["routing_rule_id"], "second entry's routing rule")
	assert.Equal(t, "success", tags["status"], "second entry's status")
	assert.Equal(t, "openai", tags["provider"], "fields the batch leaves zero keep the saved row's value")
}

// TestHybrid_BatchUpdateAppliesFinalVisibility: a row saved hidden whose final
// decision is visible ends visible, and its output is served on read.
func TestHybrid_BatchUpdateAppliesFinalVisibility(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	require.NoError(t, hybrid.CreateIfNotExists(ctx, &Log{
		ID: "unhide", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status: "processing", ContentHidden: true,
	}))
	output := "allowed answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "unhide", Status: "success", ContentHidden: false,
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}}}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, ObjectKey("test", ts, "unhide"))
		return err == nil && strings.Contains(string(data), output)
	})
	waitForOffload(t, inner, "unhide")

	row, err := inner.FindByID(ctx, "unhide")
	require.NoError(t, err)
	assert.False(t, row.ContentHidden, "the final visible decision wins over the saved hidden flag")
	found, err := hybrid.FindByID(ctx, "unhide")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, output, "a visible row serves its output")
}

// newParquetTestHybrid is newTestHybrid with format "parquet" selected, as
// NewLogStore does for object_storage.format = "parquet".
func newParquetTestHybrid(t *testing.T) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
	t.Helper()
	hybrid, inner, objStore := newTestHybrid(t)
	hybrid.setObjectFormat(objectstore.FormatParquet, objectstore.CompressionSnappy)
	return hybrid, inner, objStore
}

// requireParquetObject asserts key holds a parquet body written with the
// parquet content type, and returns it decoded to JSON.
func requireParquetObject(t *testing.T, objStore *objectstore.InMemoryObjectStore, key string) string {
	t.Helper()
	raw, err := objStore.Get(context.Background(), key)
	require.NoError(t, err, "object %s", key)
	require.True(t, objectstore.IsParquet(raw), "object %s is not parquet", key)
	assert.Equal(t, objectstore.ContentTypeParquet, objStore.ContentType(key))
	decoded, err := objectstore.DecodeParquetToJSONObject(raw)
	require.NoError(t, err)
	return string(decoded)
}

// TestPutEncodedPayload checks the shared encoder against a store and a
// compression the caller passes in, independent of any HybridLogStore: a json
// key is written as is, a parquet key is encoded with the given codec and the
// parquet content type, and a payload that cannot be encoded writes nothing.
func TestPutEncodedPayload(t *testing.T) {
	ctx := context.Background()
	payload := []byte(`{"input_history":"[{\"role\":\"user\"}]","status":"success"}`)
	tags := map[string]string{"provider": "openai"}

	t.Run("json key is written as is", func(t *testing.T) {
		store := objectstore.NewInMemoryObjectStore()
		require.NoError(t, putEncodedPayload(ctx, store, "p/logs/a"+jsonObjectExt, payload, objectstore.CompressionZstd, tags))
		raw, err := store.Get(ctx, "p/logs/a"+jsonObjectExt)
		require.NoError(t, err)
		assert.Equal(t, payload, raw)
		assert.Equal(t, tags, store.GetTags("p/logs/a"+jsonObjectExt))
	})

	t.Run("parquet key is encoded with the given compression", func(t *testing.T) {
		store := objectstore.NewInMemoryObjectStore()
		bodies := make(map[string][]byte)
		for _, codec := range []string{objectstore.CompressionNone, objectstore.CompressionGzip} {
			key := "p/logs/" + codec + parquetObjectExt
			require.NoError(t, putEncodedPayload(ctx, store, key, payload, codec, tags))
			assert.JSONEq(t, string(payload), requireParquetObject(t, store, key))
			assert.Equal(t, tags, store.GetTags(key))
			raw, err := store.Get(ctx, key)
			require.NoError(t, err)
			want, err := objectstore.EncodeJSONObjectToParquet(payload, codec)
			require.NoError(t, err)
			assert.Equal(t, want, raw, "the body is the parquet encoding for codec %s, with no outer compression", codec)
			bodies[codec] = raw
		}
		assert.NotEqual(t, bodies[objectstore.CompressionNone], bodies[objectstore.CompressionGzip], "the codec passed in is the one used")
	})

	t.Run("an encode error writes nothing", func(t *testing.T) {
		store := objectstore.NewInMemoryObjectStore()
		require.Error(t, putEncodedPayload(ctx, store, "p/logs/bad"+parquetObjectExt, []byte(`not json`), objectstore.CompressionSnappy, tags))
		require.Error(t, putEncodedPayload(ctx, store, "p/logs/codec"+parquetObjectExt, payload, "lz77", tags))
		assert.Zero(t, store.Len())
	})
}

func TestHybrid_ParquetFormat_LogRoundTrip(t *testing.T) {
	hybrid, inner, objStore := newParquetTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input := "Hello, parquet"
	entry := &Log{
		ID: "pq-log-1", Timestamp: ts, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}},
		},
		OutputMessageParsed: &schemas.ChatMessage{Content: &schemas.ChatMessageContent{ContentStr: strPtr("Hi from parquet")}},
	}
	require.NoError(t, entry.SerializeFields())
	wantInput, wantOutput := entry.InputHistory, entry.OutputMessage
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)

	key := objectKey("test", "logs", ts, entry.ID, parquetObjectExt)
	assert.Equal(t, []string{key}, objStore.Keys(), "only the parquet key is written")
	stored := requireParquetObject(t, objStore, key)
	assert.Contains(t, stored, "Hello, parquet")

	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, wantInput, found.InputHistory)
	assert.Equal(t, wantOutput, found.OutputMessage)

	require.NoError(t, hybrid.DeleteLog(ctx, entry.ID))
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_ParquetFormat_BatchUpdateMergesIntoStoredObject(t *testing.T) {
	hybrid, inner, objStore := newParquetTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Now().UTC()

	input, output := "the parquet question", "the parquet answer"
	entry := &Log{
		ID: "pq-merge", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status:             "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: entry.ID, Status: "success", OutputMessageParsed: &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output},
	}}}))

	key := objectKey("test", "logs", ts, entry.ID, parquetObjectExt)
	waitForUploads(t, func() bool {
		raw, err := objStore.Get(ctx, key)
		if err != nil || !objectstore.IsParquet(raw) {
			return false
		}
		decoded, err := objectstore.DecodeParquetToJSONObject(raw)
		return err == nil && strings.Contains(string(decoded), output)
	})
	stored := requireParquetObject(t, objStore, key)
	assert.Contains(t, stored, input, "merge keeps the stored input")

	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Contains(t, found.InputHistory, input)
	assert.Contains(t, found.OutputMessage, output)
}

func TestHybrid_ParquetFormat_MCPToolLogRoundTrip(t *testing.T) {
	hybrid, inner, objStore := newParquetTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := &MCPToolLog{
		ID: "pq-mcp-1", RequestID: "req-pq-mcp", Timestamp: time.Now().UTC(), ToolName: "echo", ServerLabel: "local", Status: "success",
		ArgumentsParsed: map[string]any{"input": strings.Repeat("a", 260)},
		ResultParsed:    map[string]any{"ok": true, "count": 3},
	}
	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, inner, entry.ID)

	key := objectKey("test", "mcp-logs", entry.Timestamp, entry.ID, parquetObjectExt)
	requireParquetObject(t, objStore, key)

	found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("a", 260), found.ArgumentsParsed.(map[string]interface{})["input"])
	assert.Equal(t, true, found.ResultParsed.(map[string]interface{})["ok"])
	assert.EqualValues(t, 3, found.ResultParsed.(map[string]interface{})["count"])

	require.NoError(t, hybrid.DeleteMCPToolLogs(ctx, []string{entry.ID}))
	assert.Equal(t, 0, objStore.Len())
}

func TestHybrid_ParquetFormat_AgentLogRoundTrip(t *testing.T) {
	hybrid, inner, objStore := newParquetTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 7, 20, 13, 14, 15, 0, time.UTC)
	requestBody := `{"jsonrpc":"2.0","method":"SendMessage"}`
	responseBody := `{"jsonrpc":"2.0","result":{"taskId":"task-1"}}`
	entry := &AgentLog{
		ID: "pq-a2a-1", Timestamp: ts, RecordKind: "request", Operation: "SendMessage", Status: "success",
		AgentName: "fixture", RequestID: "req-pq-a2a", RequestBody: &requestBody, ResponseBody: &responseBody,
	}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	key := objectKey("test", "agent-logs", ts, entry.ID, parquetObjectExt)
	dbOnly, err := inner.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, dbOnly.PayloadReference)
	assert.Equal(t, key, *dbOnly.PayloadReference, "the row references the parquet object")
	requireParquetObject(t, objStore, key)

	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, requestBody, *found.RequestBody)
	assert.Equal(t, responseBody, *found.ResponseBody)
}

// A deployment that switches object_storage.format from json to parquet keeps
// serving, merging and deleting the objects it wrote before the switch.
func TestHybrid_ParquetFormat_ReadsLegacyJSONObjects(t *testing.T) {
	jsonHybrid, inner, objStore := newTestHybrid(t)
	ctx := context.Background()
	// Both hybrids wrap the same inner store; closing either closes it, so the
	// json one is closed last.
	defer jsonHybrid.Close(ctx)
	ts := time.Now().UTC()

	input, output := "written as json", "answered after the switch"
	entry := &Log{
		ID: "legacy-1", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status:             "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}
	require.NoError(t, jsonHybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)
	legacy := ObjectKey("test", ts, entry.ID)
	require.Equal(t, []string{legacy}, objStore.Keys())
	assert.Equal(t, objectstore.ContentTypeJSON, objStore.ContentType(legacy))

	// Restart with format = parquet over the same database and bucket.
	hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, nil, nil)
	hybrid.setObjectFormat(objectstore.FormatParquet, objectstore.CompressionZstd)
	defer hybrid.Close(ctx)

	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Contains(t, found.InputHistory, input, "legacy json object is still served")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: entry.ID, Status: "success", OutputMessageParsed: &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output},
	}}}))
	key := objectKey("test", "logs", ts, entry.ID, parquetObjectExt)
	waitForUploads(t, func() bool { _, err := objStore.Get(ctx, key); return err == nil })
	stored := requireParquetObject(t, objStore, key)
	assert.Contains(t, stored, input, "merge reads the legacy object's input")
	assert.Contains(t, stored, output)

	found, err = hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, output, "the parquet object wins once written")
	waitForUploads(t, func() bool { return objStore.Len() == 1 })
	assert.Equal(t, []string{key}, objStore.Keys(), "the rewrite removes the legacy json object it replaced")

	require.NoError(t, hybrid.DeleteLogs(ctx, []string{entry.ID}))
	assert.Equal(t, 0, objStore.Len())
}

// Switching object_storage.format from parquet back to json keeps serving,
// merging and deleting the parquet objects, and a rewrite leaves one object.
func TestHybrid_JSONFormat_ReadsParquetObjectsAfterSwitchBack(t *testing.T) {
	parquetHybrid, inner, objStore := newParquetTestHybrid(t)
	ctx := context.Background()
	defer parquetHybrid.Close(ctx) // shares inner with the json hybrid; closed last
	ts := time.Now().UTC()

	input, output := "written as parquet", "answered after switching back"
	entry := &Log{
		ID: "switch-back-1", Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status:             "processing",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}
	require.NoError(t, parquetHybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)
	parquetKey := objectKey("test", "logs", ts, entry.ID, parquetObjectExt)
	require.Equal(t, []string{parquetKey}, objStore.Keys())

	mcp := &MCPToolLog{
		ID: "switch-back-mcp", RequestID: "req-switch-back", Timestamp: ts, ToolName: "search", ServerLabel: "docs", Status: "processing",
		ArgumentsParsed: map[string]any{"query": "from parquet"},
	}
	require.NoError(t, parquetHybrid.CreateMCPToolLog(ctx, mcp))
	waitForMCPOffload(t, inner, mcp.ID)

	hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, nil, nil)
	hybrid.setObjectFormat(objectstore.FormatJSON, objectstore.CompressionGzip)
	defer hybrid.Close(ctx)

	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Contains(t, found.InputHistory, input, "parquet object is still served after switching back to json")
	foundMCP, err := hybrid.FindMCPToolLog(ctx, mcp.ID)
	require.NoError(t, err)
	args, ok := foundMCP.ArgumentsParsed.(map[string]interface{})
	require.True(t, ok, "MCP arguments not hydrated from the parquet object, got %#v", foundMCP.ArgumentsParsed)
	assert.Equal(t, "from parquet", args["query"])

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: entry.ID, Status: "success", OutputMessageParsed: &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output},
	}}}))
	jsonKey := ObjectKey("test", ts, entry.ID)
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, jsonKey)
		return err == nil && strings.Contains(string(data), output)
	})
	data, err := objStore.Get(ctx, jsonKey)
	require.NoError(t, err)
	assert.Contains(t, string(data), input, "merge keeps the input stored in the parquet object")
	waitForUploads(t, func() bool { _, err := objStore.Get(ctx, parquetKey); return err != nil })

	require.NoError(t, hybrid.UpdateMCPToolLog(ctx, mcp.ID, MCPToolLog{Status: "success", ResultParsed: map[string]any{"answer": "done"}}))
	mcpJSONKey := MCPToolObjectKey("test", ts, mcp.ID)
	waitForUploads(t, func() bool { _, err := objStore.Get(ctx, mcpJSONKey); return err == nil })
	waitForUploads(t, func() bool {
		_, err := objStore.Get(ctx, objectKey("test", "mcp-logs", ts, mcp.ID, parquetObjectExt))
		return err != nil
	})
	foundMCP, err = hybrid.FindMCPToolLog(ctx, mcp.ID)
	require.NoError(t, err)
	args, ok = foundMCP.ArgumentsParsed.(map[string]interface{})
	require.True(t, ok, "MCP arguments not hydrated after update, got %#v", foundMCP.ArgumentsParsed)
	assert.Equal(t, "from parquet", args["query"], "update keeps the parquet-era arguments")

	assert.ElementsMatch(t, []string{jsonKey, mcpJSONKey}, objStore.Keys(), "each log keeps a single object")
	require.NoError(t, hybrid.DeleteLog(ctx, entry.ID))
	require.NoError(t, hybrid.DeleteMCPToolLogs(ctx, []string{mcp.ID}))
	assert.Equal(t, 0, objStore.Len())
}

// Deleting a json-format log also removes a parquet object left from a
// parquet period, so a format switch never orphans objects.
func TestHybrid_JSONFormat_DeleteRemovesParquetObject(t *testing.T) {
	parquetHybrid, inner, objStore := newParquetTestHybrid(t)
	ctx := context.Background()
	defer parquetHybrid.Close(ctx)
	entry := &Log{
		ID: "switch-back-del", Timestamp: time.Now().UTC(), Object: "chat.completion", Provider: "openai", Model: "gpt-4o",
		Status: "success", InputHistory: `[{"role":"user","content":"delete me"}]`,
	}
	require.NoError(t, parquetHybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, entry.ID)

	hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, nil, nil)
	hybrid.setObjectFormat(objectstore.FormatJSON, objectstore.CompressionNone)
	defer hybrid.Close(ctx)
	require.NoError(t, hybrid.DeleteLogs(ctx, []string{entry.ID}))
	assert.Equal(t, 0, objStore.Len())
}

func relayLogWithBodies(id string, ts time.Time, requestBody, responseBody string) *RelayLog {
	return &RelayLog{
		ID: id, RequestID: id, Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search",
		Status: RelayLogStatusSuccess, StatusCode: 200, RequestBody: &requestBody, ResponseBody: &responseBody,
	}
}

func waitForRelayOffload(t *testing.T, inner LogStore, id string) {
	t.Helper()
	waitForUploads(t, func() bool {
		row, err := inner.FindRelayLog(context.Background(), id)
		return err == nil && row.HasObject
	})
}

// TestHybrid_RelayLogBodiesOffloadAndHydrate pins the offload Relay Logs share with Agent logs: the
// row keeps a preview and the object key, the object keeps the full bodies, and the detail read
// returns them in full while the list keeps the preview.
func TestHybrid_RelayLogBodiesOffloadAndHydrate(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	entry := relayLogWithBodies("relay-1", ts, requestBody, responseBody)

	inserted, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	require.Equal(t, []string{"relay-1"}, inserted)
	waitForRelayOffload(t, inner, entry.ID)

	dbOnly, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, dbOnly.RequestBody)
	require.NotNil(t, dbOnly.ResponseBody)
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*dbOnly.RequestBody), "the row keeps a preview")
	assert.Equal(t, requestBody[:maxRelayBodyPreviewRunes], *dbOnly.RequestBody)
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*dbOnly.ResponseBody))
	require.NotNil(t, dbOnly.PayloadReference)
	assert.Equal(t, RelayLogObjectKey("test", ts, entry.ID), *dbOnly.PayloadReference)
	assert.Equal(t, requestBody, *entry.RequestBody, "the caller's entry is not cut")

	found, err := hybrid.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, requestBody, *found.RequestBody, "the detail read hydrates the full request body")
	assert.Equal(t, responseBody, *found.ResponseBody, "the detail read hydrates the full response body")

	page, err := hybrid.SearchRelayLogs(ctx, RelayLogFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Logs, 1)
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*page.Logs[0].RequestBody), "lists read the preview only")
}

func TestHybrid_RelayLogUpdateRefreshesObjectTags(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{tables.ObjectTagTableRelayLogs: {
		{Key: "team", Field: "team_id"}, {Key: "customer", Field: "customer_name"}, {Key: "project", Field: "project_id"},
		{Key: "vk", Field: "virtual_key_id"}, {Key: "status", Field: "status"},
	}}, nil))
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	entry := relayLogWithBodies("relay-tags", ts, requestBody, "")
	entry.Status = RelayLogStatusProcessing
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, entry.ID)
	key := RelayLogObjectKey("test", ts, entry.ID)
	require.Equal(t, map[string]string{"status": RelayLogStatusProcessing}, objStore.GetTags(key))

	team, customer, project, vk := "team-1", "Acme", "proj-1", "vk-1"
	responseBody := `{"results":"done"}`
	require.NoError(t, hybrid.UpdateRelayLog(ctx, entry.ID, map[string]any{
		"status": RelayLogStatusSuccess, "team_id": &team, "customer_name": &customer, "project_id": &project,
		"virtual_key_id": &vk, "response_body": &responseBody,
	}))
	waitForUploads(t, func() bool { return objStore.GetTags(key)["status"] == RelayLogStatusSuccess })

	assert.Equal(t, map[string]string{"status": RelayLogStatusSuccess, "team": team, "customer": customer, "project": project, "vk": vk},
		objStore.GetTags(key), "the object's tags match the columns the update wrote")
}

// An update that changes a tag-readable column refreshes the object's tags along with the row, for MCP
// and Agent logs as for relay logs, so a filter on the tag finds the updated log.
func TestHybrid_MCPToolLogUpdateRefreshesObjectTags(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{tables.ObjectTagTableMCPLogs: {
		{Key: "team", Field: "team_id"}, {Key: "app", Field: "app"}, {Key: "status", Field: "status"},
	}}, nil))
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	entry := &MCPToolLog{ID: "mcp-tags", RequestID: "req-tags", Timestamp: ts, ToolName: "search", ServerLabel: "docs", Status: "processing", ArgumentsParsed: map[string]any{"query": "find this"}}
	require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, inner, entry.ID)
	key := MCPToolObjectKey("test", ts, entry.ID)
	require.Equal(t, map[string]string{"status": "processing"}, objStore.GetTags(key))

	team := "team-1"
	require.NoError(t, hybrid.UpdateMCPToolLog(ctx, entry.ID, map[string]any{"status": "success", "team_id": &team, "app": "console", "result": `{"answer":"done"}`}))
	waitForUploads(t, func() bool { return objStore.GetTags(key)["status"] == "success" })
	assert.Equal(t, map[string]string{"status": "success", "team": team, "app": "console"}, objStore.GetTags(key), "a map update's columns reach the tags")

	other := "team-2"
	require.NoError(t, hybrid.UpdateMCPToolLog(ctx, entry.ID, MCPToolLog{TeamID: &other, ResultParsed: map[string]any{"answer": "again"}}))
	waitForUploads(t, func() bool { return objStore.GetTags(key)["team"] == other })
	assert.Equal(t, map[string]string{"status": "success", "team": other, "app": "console"}, objStore.GetTags(key), "a struct update's columns reach the tags")
}

func TestHybrid_AgentLogUpdateRefreshesObjectTags(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{tables.ObjectTagTableAgentLogs: {
		{Key: "team", Field: "team_id"}, {Key: "status", Field: "status"},
	}}, nil))
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"request":"original"}`
	entry := &AgentLog{ID: "agent-tags", Timestamp: ts, RecordKind: "request", Operation: "SendMessage", Status: "processing", AgentName: "fixture", RequestID: "req-agent-tags", RequestBody: &requestBody}
	require.NoError(t, agentLogsCreateError(hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		return err == nil && row.HasObject
	})

	team := "team-1"
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"status": "success", "team_id": &team, "response_body": `{"response":"done"}`}))
	var key string
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(ctx, entry.ID)
		if err != nil || !row.HasObject || row.PayloadReference == nil {
			return false
		}
		key = *row.PayloadReference
		return true
	})
	assert.Equal(t, map[string]string{"status": "success", "team": team}, objStore.GetTags(key), "the new revision's tags match the columns the update wrote")
}

func TestApplyAgentTagUpdatesMirrorsSavedRow(t *testing.T) {
	vk := "vk-1"
	row := &AgentLog{Status: "processing", AgentName: "fixture", RecordKind: "request", VirtualKeyID: &vk}
	empty := ""
	applyAgentTagUpdates(row, map[string]any{"status": "success", "agent_name": "", "operation": &empty, "virtual_key_id": nil, "team_id": "team-1", "record_kind": nil})
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, "", row.AgentName, "an empty string clears a required column, as the saved row has it")
	assert.Equal(t, "", row.Operation)
	assert.Nil(t, row.VirtualKeyID, "nil clears a nullable column")
	require.NotNil(t, row.TeamID)
	assert.Equal(t, "team-1", *row.TeamID)
	assert.Equal(t, "", row.RecordKind, "a nil required column reads as \"\", which is what ClickHouse stores for it")
}

// TestHybrid_RelayLogWithoutBodiesStaysInDatabaseOnly pins that a row with no body uploads nothing.
func TestHybrid_RelayLogWithoutBodiesStaysInDatabaseOnly(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	entry := &RelayLog{ID: "relay-empty", RequestID: "relay-empty", Timestamp: time.Now().UTC(), RelayName: "web-search", Method: "GET", Path: "/usage", Status: RelayLogStatusSuccess, StatusCode: 200}

	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 0, objStore.Len())
	row, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	assert.Nil(t, row.PayloadReference)
}

// TestHybrid_HiddenRelayLogRetainsObjectWithoutHydration pins retained hidden content: the object
// keeps the bodies, the row keeps none, and reads never reveal them.
func TestHybrid_HiddenRelayLogRetainsObjectWithoutHydration(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	entry := relayLogWithBodies("relay-hidden", ts, `{"query":"secret"}`, `{"answer":"secret"}`)
	entry.ContentHidden = true

	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, entry.ID)

	_, err = objStore.Get(ctx, RelayLogObjectKey("test", ts, entry.ID))
	require.NoError(t, err, "the bodies are retained in object storage")
	dbOnly, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Nil(t, dbOnly.RequestBody)
	assert.Nil(t, dbOnly.ResponseBody)
	found, err := hybrid.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Nil(t, found.RequestBody, "hidden content is never hydrated")
	assert.Nil(t, found.ResponseBody)
}

// TestHybrid_HiddenRelayLogRetainsQueryAndRawErrorInObject pins that hidden content with no body
// column (the query string, a raw error) reaches the object, while the database row keeps the
// stripped path and the error without raw payloads; a hidden row with no body still offloads.
func TestHybrid_HiddenRelayLogRetainsQueryAndRawErrorInObject(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 11, 0, 0, 0, time.UTC)
	status := 502
	entry := &RelayLog{
		ID: "relay-hidden-retained", RequestID: "relay-hidden-retained", Timestamp: ts, RelayName: "r", Kind: RelayLogKindCall,
		Status: RelayLogStatusError, Path: "/search", ContentHidden: true,
		ErrorDetailsParsed:   &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "upstream failed"}},
		RetainedPath:         schemas.Ptr("/search?q=private"),
		RetainedErrorDetails: &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "upstream failed"}, ExtraFields: schemas.BifrostErrorExtraFields{RawRequest: "raw-req"}},
	}
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, entry.ID)

	data, err := objStore.Get(ctx, RelayLogObjectKey("test", ts, entry.ID))
	require.NoError(t, err, "a hidden row with no body still offloads its retained content")
	assert.Contains(t, string(data), "/search?q=private")
	assert.Contains(t, string(data), "raw-req")
	dbOnly, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, "/search", dbOnly.Path)
	assert.Nil(t, dbOnly.ErrorDetailsParsed, "a hidden row keeps no error in the database, as an LLM row's ClearPayload leaves none")

	// A hidden row with only the sanitized error (nothing retained raw) keeps it in the object too.
	sanitizedOnly := &RelayLog{
		ID: "relay-hidden-sanitized", RequestID: "relay-hidden-sanitized", Timestamp: ts, RelayName: "r", Kind: RelayLogKindCall,
		Status: RelayLogStatusError, Path: "/search", ContentHidden: true,
		ErrorDetailsParsed: &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "sanitized failure"}},
	}
	_, err = hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{sanitizedOnly})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, sanitizedOnly.ID)
	data, err = objStore.Get(ctx, RelayLogObjectKey("test", ts, sanitizedOnly.ID))
	require.NoError(t, err)
	assert.Contains(t, string(data), "sanitized failure")
	dbOnly, err = inner.FindRelayLog(ctx, sanitizedOnly.ID)
	require.NoError(t, err)
	assert.Nil(t, dbOnly.ErrorDetailsParsed)
}

// TestHybrid_HiddenRelayReconcileKeepsRetainedContent pins the eviction path of hidden content: the
// partial row's object keeps the query, the reconcile adds the raw error, the merge keeps both, and
// the reserved keys never reach the row.
func TestHybrid_HiddenRelayReconcileKeepsRetainedContent(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 11, 30, 0, 0, time.UTC)
	partial := &RelayLog{
		ID: "relay-hidden-partial", RequestID: "relay-hidden-partial", Timestamp: ts, RelayName: "r", Kind: RelayLogKindCall,
		Status: RelayLogStatusProcessing, Path: "/search", ContentHidden: true, RetainedPath: schemas.Ptr("/search?q=private"),
	}
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, partial.ID)

	status := 502
	require.NoError(t, hybrid.UpdateRelayLog(ctx, partial.ID, map[string]any{
		"status": RelayLogStatusError, "content_hidden": true,
		RelayRetainedErrorDetailsUpdate: &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "upstream failed"}, ExtraFields: schemas.BifrostErrorExtraFields{RawRequest: "raw-req"}},
	}))
	key := RelayLogObjectKey("test", ts, partial.ID)
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, key)
		return err == nil && strings.Contains(string(data), "raw-req")
	})
	data, err := objStore.Get(ctx, key)
	require.NoError(t, err)
	assert.Contains(t, string(data), "/search?q=private", "the merge keeps the query the partial retained")
	row, err := inner.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.Equal(t, RelayLogStatusError, row.Status)
	assert.Equal(t, "/search", row.Path)

	// A hidden reconcile carrying a sanitized error moves it to the object and blanks the column.
	require.NoError(t, hybrid.UpdateRelayLog(ctx, partial.ID, map[string]any{
		"status": RelayLogStatusError, "content_hidden": true, "error_details": `{"error":{"message":"sanitized reconcile"}}`,
	}))
	waitForUploads(t, func() bool {
		data, err := objStore.Get(ctx, key)
		return err == nil && strings.Contains(string(data), "sanitized reconcile")
	})
	row, err = inner.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.Empty(t, row.ErrorDetails, "the database row keeps no error for a hidden row")

	// A store without objects strips the reserved keys instead of writing them as columns.
	require.NoError(t, inner.UpdateRelayLog(ctx, partial.ID, map[string]any{"status": RelayLogStatusSuccess, RelayRetainedPathUpdate: schemas.Ptr("/x?y=1")}))
}

// TestHybrid_RelayLogUploadFailureKeepsDatabasePreview pins the fallback when the upload fails: the
// row stays without an object and reads serve the preview.
func TestHybrid_RelayLogUploadFailureKeepsDatabasePreview(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	objStore.PutErr = fmt.Errorf("bucket unavailable")
	requestBody := strings.Repeat("a", 5_000)
	entry := relayLogWithBodies("relay-failed", time.Now().UTC(), requestBody, `{"ok":true}`)

	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	waitForUploads(t, func() bool { return hybrid.droppedUploads.Load() > 0 })

	row, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	found, err := hybrid.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, requestBody[:maxRelayBodyPreviewRunes], *found.RequestBody, "the preview is served")
	assert.Equal(t, `{"ok":true}`, *found.ResponseBody, "a body under the preview size is whole on the row")
}

// TestHybrid_RelayLogDuplicateDoesNotOverwritePayload pins that a duplicate insert uploads nothing,
// so the stored object keeps the first call's bodies.
func TestHybrid_RelayLogDuplicateDoesNotOverwritePayload(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 11, 0, 0, 0, time.UTC)
	first := relayLogWithBodies("relay-dup", ts, `{"query":"first"}`, `{"answer":"first"}`)
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{first})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, first.ID)

	inserted, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{relayLogWithBodies("relay-dup", ts, `{"query":"second"}`, `{"answer":"second"}`)})
	require.NoError(t, err)
	assert.Empty(t, inserted)
	time.Sleep(100 * time.Millisecond)
	found, err := hybrid.FindRelayLog(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, `{"query":"first"}`, *found.RequestBody)
}

// TestHybrid_DeleteRelayLogsRemovesObjects pins that deleting a row deletes its object, together with
// the object of the job row that settles it.
func TestHybrid_DeleteRelayLogsRemovesObjects(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	parent := relayLogWithBodies("relay-parent", ts, `{"query":"x"}`, `{"job":"j-1"}`)
	job := relayLogWithBodies("relay-job", ts, `{}`, `{"status":"done"}`)
	job.Kind, job.ParentLogID = RelayLogKindJob, schemas.Ptr("relay-parent")
	keep := relayLogWithBodies("relay-keep", ts, `{"query":"y"}`, `{"ok":true}`)
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{parent, job, keep})
	require.NoError(t, err)
	for _, id := range []string{"relay-parent", "relay-job", "relay-keep"} {
		waitForRelayOffload(t, inner, id)
	}

	require.NoError(t, hybrid.DeleteRelayLogs(ctx, []string{"relay-parent"}))
	_, err = objStore.Get(ctx, RelayLogObjectKey("test", ts, "relay-parent"))
	assert.Error(t, err, "the row's object is deleted")
	_, err = objStore.Get(ctx, RelayLogObjectKey("test", ts, "relay-job"))
	assert.Error(t, err, "the settling job row's object is deleted with it")
	_, err = objStore.Get(ctx, RelayLogObjectKey("test", ts, "relay-keep"))
	assert.NoError(t, err, "other rows keep their objects")
	_, err = inner.FindRelayLog(ctx, "relay-job")
	assert.ErrorIs(t, err, ErrNotFound)
}

// putHookObjectStore runs a hook before each Put, to delete a row while its upload is in flight.
type putHookObjectStore struct {
	*objectstore.InMemoryObjectStore
	beforePut func()
}

func (s *putHookObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	if s.beforePut != nil {
		s.beforePut()
	}
	return s.InMemoryObjectStore.Put(ctx, key, data, tags)
}

// TestHybrid_DeletedRelayLogLeavesNoObject pins that deleting a row whose upload has not finished
// leaves no object behind: an upload for a row already gone writes nothing, and an object written
// while its row was being deleted is removed once marking the row finds it missing.
func TestHybrid_DeletedRelayLogLeavesNoObject(t *testing.T) {
	ctx := context.Background()
	t.Run("deleted before the upload runs", func(t *testing.T) {
		hybrid, inner, objStore := newTestHybrid(t)
		defer hybrid.Close(ctx)
		ts := time.Date(2026, 10, 29, 13, 0, 0, 0, time.UTC)
		entry := relayLogWithBodies("relay-gone", ts, `{"query":"x"}`, `{"ok":true}`)
		_, err := inner.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
		require.NoError(t, err)
		require.NoError(t, inner.DeleteRelayLogs(ctx, []string{entry.ID}))
		payload, err := MarshalRelayLogPayload(entry)
		require.NoError(t, err)
		key := RelayLogObjectKey("test", ts, entry.ID)
		hybrid.pendingBytes.Add(int64(len(payload)))
		hybrid.processUpload(&uploadWork{logID: entry.ID, timestamp: ts, key: key, kind: uploadKindRelay, payload: payload})
		_, err = objStore.Get(ctx, key)
		assert.Error(t, err, "no object is written for a row that no longer exists")
	})
	t.Run("deleted while the upload is in flight", func(t *testing.T) {
		dir := t.TempDir()
		inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(dir, "hybrid.db")}, hybridTestLogger{})
		require.NoError(t, err)
		objStore := &putHookObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
		hybrid := newHybridLogStore(inner, objStore, "test", hybridTestLogger{}, nil, nil)
		defer hybrid.Close(ctx)
		ts := time.Date(2026, 10, 29, 14, 0, 0, 0, time.UTC)
		entry := relayLogWithBodies("relay-racing", ts, `{"query":"x"}`, `{"ok":true}`)
		objStore.beforePut = func() { _ = hybrid.DeleteRelayLogs(ctx, []string{entry.ID}) }

		_, err = hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
		require.NoError(t, err)
		key := RelayLogObjectKey("test", ts, entry.ID)
		waitForUploads(t, func() bool {
			_, findErr := inner.FindRelayLog(ctx, entry.ID)
			_, getErr := objStore.Get(ctx, key)
			return errors.Is(findErr, ErrNotFound) && getErr != nil
		})
	})
}

// TestHybrid_RelayLogExcludedRequestTypeStaysInDatabase pins that object_storage_exclude_request_types
// naming "relay" keeps relay rows whole in the database, as it does for an LLM object type.
func TestHybrid_RelayLogExcludedRequestTypeStaysInDatabase(t *testing.T) {
	hybrid, inner, objStore := newTestHybridWithExcludedRequestTypes(t, []string{RelayLogObjectType})
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	entry := relayLogWithBodies("relay-excluded", ts, requestBody, responseBody)

	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	row, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject, "nothing is offloaded for an excluded type")
	assert.Nil(t, row.PayloadReference)
	require.NotNil(t, row.ResponseBody)
	assert.Equal(t, responseBody, *row.ResponseBody, "the row keeps the whole body")
	assert.Equal(t, requestBody, *row.RequestBody)
	keys, err := objStore.ListByPrefix(ctx, "")
	require.NoError(t, err)
	assert.Empty(t, keys)
}

// TestHybrid_RelayLogExcludedFieldStaysResident pins object_storage_exclude_fields on a relay body:
// the named body stays in the row while the other is offloaded.
func TestHybrid_RelayLogExcludedFieldStaysResident(t *testing.T) {
	hybrid, inner, _ := newTestHybridWithExclude(t, []string{"request_body"})
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	entry := relayLogWithBodies("relay-resident", ts, requestBody, responseBody)
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, entry.ID)
	row, err := inner.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, requestBody, *row.RequestBody, "the excluded body stays whole in the row")
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*row.ResponseBody), "the other body is cut to a preview")
	found, err := hybrid.FindRelayLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.Equal(t, responseBody, *found.ResponseBody)
	assert.Equal(t, requestBody, *found.RequestBody)
}

// TestHybrid_RelayLogUpdateWithBodyOffloads pins the reconcile path: a row persisted as processing
// with its request body offloaded, then updated with its reply, keeps both bodies readable in full
// and the row at previews, as an LLM partial row reconciled through BatchUpdate does.
func TestHybrid_RelayLogUpdateWithBodyOffloads(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	partial := &RelayLog{ID: "relay-partial", RequestID: "relay-partial", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, partial.ID)

	require.NoError(t, hybrid.UpdateRelayLog(ctx, partial.ID, map[string]any{"status": RelayLogStatusSuccess, "status_code": 200, "response_body": &responseBody}))
	waitForUploads(t, func() bool {
		found, err := hybrid.FindRelayLog(ctx, partial.ID)
		return err == nil && found.ResponseBody != nil && *found.ResponseBody == responseBody
	})
	row, err := inner.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.Equal(t, RelayLogStatusSuccess, row.Status)
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*row.ResponseBody), "the row keeps a preview of the reply")
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*row.RequestBody), "the request preview is kept")
	found, err := hybrid.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.Equal(t, requestBody, *found.RequestBody, "the request body survives the reconcile")
	assert.Equal(t, responseBody, *found.ResponseBody, "the reply is read back in full")
}

// TestHybrid_RelayLogUpdateBeforeOffloadKeepsFullRequestBody pins the race the reconcile must
// survive: the reply lands before the insert's upload has run. The update must never read the
// row's preview back as the body; the merge runs at worker time, behind the insert's upload.
func TestHybrid_RelayLogUpdateBeforeOffloadKeepsFullRequestBody(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	partial := &RelayLog{ID: "relay-race", RequestID: "relay-race", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	// No wait for the offload: the update is queued right behind the insert's upload.
	require.NoError(t, hybrid.UpdateRelayLog(ctx, partial.ID, map[string]any{"status": RelayLogStatusSuccess, "response_body": &responseBody}))
	waitForUploads(t, func() bool {
		found, err := hybrid.FindRelayLog(ctx, partial.ID)
		return err == nil && found.ResponseBody != nil && *found.ResponseBody == responseBody
	})
	found, err := hybrid.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, len(requestBody), len(*found.RequestBody), "the full request body survives a reconcile that raced its offload")
	assert.Equal(t, responseBody, *found.ResponseBody)
	row, err := inner.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.True(t, row.HasObject)
	assert.Equal(t, maxRelayBodyPreviewRunes, len(*row.ResponseBody), "the row keeps a preview of the reply")
}

// TestHybrid_RelayLogUpdateClearsBody pins that a reconcile carrying a nil body clears it in the
// object and the row (the final policy forbade a body the partial stored).
func TestHybrid_RelayLogUpdateClearsBody(t *testing.T) {
	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	partial := &RelayLog{ID: "relay-clear", RequestID: "relay-clear", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayOffload(t, inner, partial.ID)
	require.NoError(t, hybrid.UpdateRelayLog(ctx, partial.ID, map[string]any{"status": RelayLogStatusSuccess, "request_body": nil, "response_body": nil}))
	waitForUploads(t, func() bool {
		found, err := hybrid.FindRelayLog(ctx, partial.ID)
		return err == nil && found.RequestBody == nil
	})
	row, err := inner.FindRelayLog(ctx, partial.ID)
	require.NoError(t, err)
	assert.Nil(t, row.RequestBody, "the row's preview is cleared")
}

// retentionIntervalStore reports a fixed retention interval; any other LogStore call panics.
type retentionIntervalStore struct {
	LogStore
	interval time.Duration
}

func (s *retentionIntervalStore) RetentionInterval() time.Duration { return s.interval }

// The cleaner reads the interval through the hybrid store, so a dropped forward would move a
// Postgres deployment's hourly retention back to whatever the hybrid store returned.
func TestHybridLogStoreForwardsRetentionInterval(t *testing.T) {
	want := 37 * time.Minute // matches neither the hourly nor the daily default
	hybrid := &HybridLogStore{inner: &retentionIntervalStore{interval: want}}
	assert.Equal(t, want, hybrid.RetentionInterval())
}

// sharedInner lets a second region's hybrid wrap the same logs DB without closing it.
type sharedInner struct{ LogStore }

func (sharedInner) Close(context.Context) error { return nil }

// flipFailingInner refuses every has_object flip, leaving uploads written but never recorded on the row.
type flipFailingInner struct{ LogStore }

func (f flipFailingInner) Update(ctx context.Context, id string, entry any) error {
	if m, ok := entry.(map[string]any); ok {
		if _, flip := m["has_object"]; flip {
			return errors.New("flip refused")
		}
	}
	return f.LogStore.Update(ctx, id, entry)
}

// flipFailingRelayInner refuses every relay has_object flip.
type flipFailingRelayInner struct{ LogStore }

func (f flipFailingRelayInner) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	if _, flip := updates["has_object"]; flip {
		return errors.New("flip refused")
	}
	return f.LogStore.UpdateRelayLog(ctx, id, updates)
}

// closeCountingStore counts Close calls on an object store.
type closeCountingStore struct {
	objectstore.ObjectStore
	closed int
}

func (c *closeCountingStore) Close() error {
	c.closed++
	return c.ObjectStore.Close()
}

// twoRegions is two nodes writing to one logs DB, each uploading to its own bucket under its own prefix. Node us
// has eu configured as a peer; node eu has no peers.
type twoRegions struct {
	inner    LogStore
	us, eu   *HybridLogStore
	usBucket *objectstore.InMemoryObjectStore
	euBucket *objectstore.InMemoryObjectStore
}

func newTwoRegions(t *testing.T) *twoRegions {
	t.Helper()
	ctx := context.Background()
	inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "shared.db")}, hybridTestLogger{})
	require.NoError(t, err)
	usBucket := objectstore.NewInMemoryObjectStore()
	euBucket := objectstore.NewInMemoryObjectStore()
	us := newTestRegion(inner, "us", usBucket)
	us.peers = map[string]*objectTarget{"eu": {id: "eu", objects: euBucket, prefix: "eu-logs", objectExt: jsonObjectExt}}
	eu := newTestRegion(sharedInner{inner}, "eu", euBucket)
	t.Cleanup(func() {
		_ = eu.Close(ctx)
		_ = us.Close(ctx)
	})
	return &twoRegions{inner: inner, us: us, eu: eu, usBucket: usBucket, euBucket: euBucket}
}

// newTestRegion is a node writing to bucket under "<id>-logs".
func newTestRegion(inner LogStore, id string, bucket objectstore.ObjectStore) *HybridLogStore {
	h := newHybridLogStore(inner, bucket, id+"-logs", hybridTestLogger{}, nil, nil)
	h.id = id
	return h
}

// newChatLog builds a log whose reply is only ever held in object storage; the DB keeps an input preview.
func newChatLog(id, reply string) *Log {
	ts := time.Now().UTC()
	input := "question"
	l := &Log{
		ID: id, Timestamp: ts, CreatedAt: ts, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "success",
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}
	if reply != "" {
		l.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &reply}}
	}
	return l
}

func rowStoreID(t *testing.T, inner LogStore, id string) string {
	t.Helper()
	row, err := inner.FindByID(context.Background(), id)
	require.NoError(t, err)
	if row.ObjectStoreID == nil {
		return ""
	}
	return *row.ObjectStoreID
}

func lateReply(text string) *schemas.ChatMessage {
	return &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
}

func TestHybridMultiStore_FlipRecordsLocalStoreID(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-log", "bonjour")))
	waitForOffload(t, r.inner, "eu-log")

	assert.Equal(t, "eu", rowStoreID(t, r.inner, "eu-log"))
	assert.Equal(t, 1, r.euBucket.Len())
	assert.Equal(t, 0, r.usBucket.Len())
}

func TestHybridMultiStore_NodeWithoutIDLeavesStoreIDUnset(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	r.us.id = ""

	require.NoError(t, r.us.CreateIfNotExists(ctx, newChatLog("no-id", "hi")))
	waitForOffload(t, r.inner, "no-id")
	assert.Equal(t, "", rowStoreID(t, r.inner, "no-id"))
}

func TestHybridMultiStore_ReadsPeerObjectWithPeerPrefix(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	euLog := newChatLog("eu-log", "bonjour")
	require.NoError(t, r.eu.CreateIfNotExists(ctx, euLog))
	waitForOffload(t, r.inner, "eu-log")
	require.NoError(t, r.us.CreateIfNotExists(ctx, newChatLog("us-log", "hello")))
	waitForOffload(t, r.inner, "us-log")
	_, err := r.euBucket.Get(ctx, ObjectKey("eu-logs", euLog.Timestamp, "eu-log"))
	require.NoError(t, err, "the eu object lives under the eu prefix")

	fromUS, err := r.us.FindByID(ctx, "eu-log")
	require.NoError(t, err)
	assert.Contains(t, fromUS.OutputMessage, "bonjour", "us reads the eu row from the eu bucket")

	local, err := r.us.FindByID(ctx, "us-log")
	require.NoError(t, err)
	assert.Contains(t, local.OutputMessage, "hello")

	// eu has no peer for us, so the us row comes back without its payload rather than failing.
	fromEU, err := r.eu.FindByID(ctx, "us-log")
	require.NoError(t, err)
	assert.Empty(t, fromEU.OutputMessage)
}

func TestHybridMultiStore_LegacyRowReadsLocalStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	r.us.id = ""

	require.NoError(t, r.us.CreateIfNotExists(ctx, newChatLog("legacy", "old row")))
	waitForOffload(t, r.inner, "legacy")
	require.Equal(t, "", rowStoreID(t, r.inner, "legacy"))

	r.us.id = "us"
	found, err := r.us.FindByID(ctx, "legacy")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, "old row", "a row with no store id is read from the local store")
}

func TestHybridMultiStore_UnknownStoreIDIsSkipped(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	require.NoError(t, r.us.CreateIfNotExists(ctx, newChatLog("ap-log", "konnichiwa")))
	waitForOffload(t, r.inner, "ap-log")
	require.NoError(t, r.inner.Update(ctx, "ap-log", map[string]any{"object_store_id": "ap"}))

	found, err := r.us.FindByID(ctx, "ap-log")
	require.NoError(t, err)
	assert.Empty(t, found.OutputMessage, "a store this node has no config for is not looked for locally")
	assert.Equal(t, "success", found.Status, "the row itself is still served")
}

func TestHybridMultiStore_PeerReadFailureKeepsRow(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-log", "bonjour")))
	waitForOffload(t, r.inner, "eu-log")
	r.euBucket.GetErr = errors.New("peer bucket unreachable")

	found, err := r.us.FindByID(ctx, "eu-log")
	require.NoError(t, err)
	assert.Empty(t, found.OutputMessage)
	assert.Equal(t, "eu-log", found.ID)
}

func TestHybridMultiStore_PeerFormatIsReadPerStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	r.eu.setObjectFormat(objectstore.FormatParquet, objectstore.CompressionSnappy)
	r.us.peers["eu"].setObjectFormat(objectstore.FormatParquet, objectstore.CompressionSnappy)

	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-parquet", "en parquet")))
	waitForOffload(t, r.inner, "eu-parquet")
	require.Len(t, r.euBucket.Keys(), 1)
	assert.True(t, strings.HasSuffix(r.euBucket.Keys()[0], parquetObjectExt))

	found, err := r.us.FindByID(ctx, "eu-parquet")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, "en parquet", "a parquet peer is read while the local store writes json")

	// A peer configured with the other format still finds the object through the other-format key.
	r.us.peers["eu"].setObjectFormat(objectstore.FormatJSON, "")
	found, err = r.us.FindByID(ctx, "eu-parquet")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, "en parquet")
}

func TestHybridMultiStore_DeleteRemovesFromOwningStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	usLog, apLog := newChatLog("us-log", "hello"), newChatLog("ap-log", "konnichiwa")
	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-log", "bonjour")))
	require.NoError(t, r.us.CreateIfNotExists(ctx, usLog))
	require.NoError(t, r.us.CreateIfNotExists(ctx, apLog))
	for _, id := range []string{"eu-log", "us-log", "ap-log"} {
		waitForOffload(t, r.inner, id)
	}
	require.NoError(t, r.inner.Update(ctx, "ap-log", map[string]any{"object_store_id": "ap"}))

	require.NoError(t, r.us.DeleteLogs(ctx, []string{"eu-log", "us-log", "ap-log"}))
	assert.Equal(t, 0, r.euBucket.Len(), "the eu object is deleted from the eu bucket")
	_, err := r.usBucket.Get(ctx, r.us.logKey(usLog.Timestamp, "us-log"))
	assert.ErrorIs(t, err, objectstore.ErrNotFound, "the us object is deleted")
	_, err = r.usBucket.Get(ctx, r.us.logKey(apLog.Timestamp, "ap-log"))
	assert.NoError(t, err, "the object of a row naming an unknown store is left alone")
	for _, id := range []string{"eu-log", "us-log", "ap-log"} {
		_, err := r.inner.FindByID(ctx, id)
		assert.ErrorIs(t, err, ErrNotFound, "%s row is deleted", id)
	}
}

func TestHybridMultiStore_DeleteLogUsesRowStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-log", "bonjour")))
	waitForOffload(t, r.inner, "eu-log")
	require.NoError(t, r.us.DeleteLog(ctx, "eu-log"))
	assert.Equal(t, 0, r.euBucket.Len())
}

func TestHybridMultiStore_MergeMovesPeerObjectToLocalStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")

	require.NoError(t, r.us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	waitForUploads(t, func() bool { return rowStoreID(t, r.inner, "eu-log") == "us" && r.euBucket.Len() == 1 })

	data, err := r.usBucket.Get(ctx, r.us.logKey(entry.Timestamp, "eu-log"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "question", "the merged object keeps the input read from the eu bucket")
	assert.Contains(t, string(data), "the answer")

	found, err := r.us.FindByID(ctx, "eu-log")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, "the answer")
	moved, err := r.eu.FindByID(ctx, "eu-log")
	require.NoError(t, err)
	assert.Empty(t, moved.OutputMessage, "eu has no peer for us, so it no longer finds the object")
}

// A move writes the local object in the configured format. A local copy in the other format, left from
// before an earlier move away and a format switch, must not outlive it: a reader or merge that falls back
// to the other-format key would otherwise find that older content.
func TestHybridMultiStore_MoveDropsLocalOtherFormatCopy(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")
	key := r.us.logKey(entry.Timestamp, "eu-log")
	stale := r.us.alternateKey(key)
	require.NotEmpty(t, stale)
	require.NoError(t, r.usBucket.Put(ctx, stale, []byte(`{"output_message":"old"}`), nil))

	require.NoError(t, r.us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	waitForUploads(t, func() bool { return rowStoreID(t, r.inner, "eu-log") == "us" && r.usBucket.Len() == 1 })

	_, err := r.usBucket.Get(ctx, stale)
	require.ErrorIs(t, err, objectstore.ErrNotFound, "the other-format copy is removed once the moved object is written")
	data, err := r.usBucket.Get(ctx, key)
	require.NoError(t, err)
	assert.Contains(t, string(data), "the answer")
	assert.Equal(t, 1, r.euBucket.Len(), "the peer copy is left to its own lifecycle rule")
}

// gatedPutObjectStore holds every Put until open is called, so uploads queue up behind the first one.
type gatedPutObjectStore struct {
	objectstore.ObjectStore
	release chan struct{}
	once    sync.Once
}

func (g *gatedPutObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	<-g.release
	return g.ObjectStore.Put(ctx, key, data, tags)
}

// open lets every held and later Put through. It is safe to call more than once, so a test can defer it
// ahead of Close and still open the gate explicitly once its uploads are queued.
func (g *gatedPutObjectStore) open() {
	g.once.Do(func() { close(g.release) })
}

func TestHybridMultiStore_QueuedMergesAfterMoveReadTheLocalObject(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	usBucket := objectstore.NewInMemoryObjectStore()
	gate := &gatedPutObjectStore{ObjectStore: usBucket, release: make(chan struct{})}
	us := newTestRegion(sharedInner{r.inner}, "us", gate)
	us.peers = r.us.peers
	defer us.Close(ctx)
	defer gate.open() // runs before Close, so a failed assertion never leaves the worker blocked

	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")

	// Both updates read the row while it still names eu, so both merges are queued with eu as their source.
	require.NoError(t, us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	require.NoError(t, us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", ParamsParsed: map[string]any{"late_param": "late value"}}}))
	gate.open()
	waitForUploads(t, func() bool {
		return us.queuedUploads() == 0 && rowStoreID(t, r.inner, "eu-log") == "us" && r.euBucket.Len() == 1
	})
	require.Eventually(t, func() bool { return us.pendingBytes.Load() == 0 }, 10*time.Second, 20*time.Millisecond)

	data, err := usBucket.Get(ctx, us.logKey(entry.Timestamp, "eu-log"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "question", "the input read from eu survives the second merge")
	assert.Contains(t, string(data), "the answer", "the first merge's field survives the second merge")
	assert.Contains(t, string(data), "late value", "the second merge's own field is written")
	assert.Equal(t, int64(0), us.droppedUploads.Load())
}

// recordingMarker is a batching inner store that records the rows each MarkHasObject call flips.
type recordingMarker struct {
	LogStore
	mu    sync.Mutex
	marks []string
}

func (f *recordingMarker) MarkHasObject(ctx context.Context, _ string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range marks {
		f.marks = append(f.marks, m.ID)
		if err := f.LogStore.Update(ctx, m.ID, map[string]any{"has_object": true, "object_store_id": m.StoreID}); err != nil {
			return HasObjectMarkResult{}, err
		}
	}
	return HasObjectMarkResult{}, nil
}

func TestHybridMultiStore_MoveFlipsDirectlyWhenInnerBatches(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	usBucket := objectstore.NewInMemoryObjectStore()
	marker := &recordingMarker{LogStore: sharedInner{r.inner}}
	us := newTestRegion(marker, "us", usBucket)
	defer us.Close(ctx) // before any assertion, so a failure never leaves the upload workers running
	require.NotNil(t, us.marker, "the inner store takes the batched flip path")
	us.peers = r.us.peers

	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")

	require.NoError(t, us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	waitForUploads(t, func() bool { return rowStoreID(t, r.inner, "eu-log") == "us" && us.queuedUploads() == 0 })

	marker.mu.Lock()
	defer marker.mu.Unlock()
	assert.Empty(t, marker.marks, "the upload worker flips a moved row itself, so it knows when the move landed")
	assert.Equal(t, 1, r.euBucket.Len(), "the eu copy is left to the eu bucket's lifecycle rule")
}

func TestHybridMultiStore_PeerCopyStaysUntilFlipLands(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	usBucket := objectstore.NewInMemoryObjectStore()
	us := newTestRegion(flipFailingInner{sharedInner{r.inner}}, "us", usBucket)
	us.peers = r.us.peers
	defer us.Close(ctx)

	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	// Two user turns: the row keeps only the last one as its preview, so finding the first proves the
	// object was read, not the row.
	earlier := "earlier question"
	entry.InputHistoryParsed = append([]schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &earlier}}}, entry.InputHistoryParsed...)
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")

	require.NoError(t, us.BatchUpdate(ctx, []*Log{{ID: "eu-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	deadline := time.Now().Add(10 * time.Second)
	for us.droppedUploads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	require.Equal(t, int64(1), us.droppedUploads.Load(), "every flip attempt failed")
	assert.Equal(t, 1, usBucket.Len(), "the merged object was written locally")
	assert.Equal(t, 1, r.euBucket.Len(), "the eu copy the row still points at is kept")
	assert.Equal(t, "eu", rowStoreID(t, r.inner, "eu-log"))
	found, err := us.FindByID(ctx, "eu-log")
	require.NoError(t, err)
	assert.Contains(t, found.InputHistory, "earlier question", "the row stays readable from the store it names, object included")
}

// resolveMergeSource decides at worker time which store a queued merge reads, from the row as it is then.
func TestHybridMultiStore_QueuedMergeFollowsTheRowsCurrentStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	entry := newChatLog("eu-log", "")
	entry.Status = "processing"
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-log")
	eu := r.us.peers["eu"]
	queued := func() *uploadWork {
		return &uploadWork{logID: "eu-log", timestamp: entry.Timestamp, kind: uploadKindLogMerge, key: r.us.logKey(entry.Timestamp, "eu-log"), source: eu, sourceKey: eu.logKey(entry.Timestamp, "eu-log")}
	}

	work := queued()
	require.True(t, r.us.resolveMergeSource(ctx, work))
	assert.Same(t, eu, work.source, "a row still held by the peer is merged from the peer")

	require.NoError(t, r.inner.Update(ctx, "eu-log", map[string]any{"object_store_id": "us"}))
	work = queued()
	require.True(t, r.us.resolveMergeSource(ctx, work))
	assert.Nil(t, work.source, "a row moved here since the merge was queued is merged from the local object")
	assert.Empty(t, work.sourceKey)

	require.NoError(t, r.inner.Update(ctx, "eu-log", map[string]any{"object_store_id": "us"}))
	local := &uploadWork{logID: "eu-log", timestamp: entry.Timestamp, kind: uploadKindLogMerge, key: work.key}
	require.NoError(t, r.inner.Update(ctx, "eu-log", map[string]any{"object_store_id": "eu"}))
	require.True(t, r.us.resolveMergeSource(ctx, local))
	assert.Same(t, eu, local.source, "a merge queued while the row was local follows the row to the peer that holds it now")
	assert.Equal(t, eu.logKey(entry.Timestamp, "eu-log"), local.sourceKey)

	require.NoError(t, r.inner.Update(ctx, "eu-log", map[string]any{"object_store_id": "ap"}))
	work = queued()
	assert.False(t, r.us.resolveMergeSource(ctx, work), "a row now held by a store this node lacks is not merged")
	assert.Equal(t, int64(1), r.us.droppedUploads.Load())

	plain := &uploadWork{logID: "eu-log", kind: uploadKindLog, key: work.key}
	require.True(t, r.us.resolveMergeSource(ctx, plain), "a plain upload is never redirected")

	healthy := r.us.inner
	r.us.inner = findFailingInner{healthy}
	work = queued()
	assert.False(t, r.us.resolveMergeSource(ctx, work), "a merge whose row cannot be read is not uploaded from the source it was queued with")
	assert.Same(t, eu, work.source, "the queued source is left as it was")
	relay := &uploadWork{logID: "relay-1", kind: uploadKindRelayMerge, key: "k", source: eu, sourceKey: "ek"}
	assert.False(t, r.us.resolveMergeSource(ctx, relay))
	assert.Equal(t, int64(3), r.us.droppedUploads.Load(), "both refused merges are counted")
	r.us.inner = healthy

	require.NoError(t, r.us.DeleteLogs(ctx, []string{"eu-log"}))
	work = queued()
	assert.False(t, r.us.resolveMergeSource(ctx, work), "a row deleted while its merge waited uploads nothing")
	assert.Equal(t, int64(3), r.us.droppedUploads.Load(), "a deleted row is not an upload failure")
}

// A merge from a peer that does not hold the row's object is not uploaded: writing the late fields alone would
// move the row here with its input gone, where leaving the row on the peer lets a corrected peer config restore it.
func TestHybridMultiStore_MergeFromAMissingPeerObjectIsNotUploaded(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	eu := r.us.peers["eu"]
	chat := &uploadWork{logID: "gone", timestamp: ts, kind: uploadKindLogMerge, key: r.us.logKey(ts, "gone"), source: eu, sourceKey: eu.logKey(ts, "gone"), payload: []byte(`{"output_message":"late"}`)}
	_, ok := r.us.mergeIntoStoredObject(ctx, chat)
	assert.False(t, ok, "a chat merge from a peer without the object is dropped")
	relay := &uploadWork{logID: "gone", timestamp: ts, kind: uploadKindRelayMerge, key: r.us.relayLogKey(ts, "gone"), source: eu, sourceKey: eu.relayLogKey(ts, "gone"), payload: []byte(`{}`)}
	_, ok = r.us.mergeIntoStoredRelayObject(ctx, relay)
	assert.False(t, ok, "a relay merge from a peer without the object is dropped")
	assert.Equal(t, int64(2), r.us.droppedUploads.Load())

	local := &uploadWork{logID: "fresh", timestamp: ts, kind: uploadKindLogMerge, key: r.us.logKey(ts, "fresh"), payload: []byte(`{"output_message":"late"}`)}
	merged, ok := r.us.mergeIntoStoredObject(ctx, local)
	require.True(t, ok, "a local row that has not offloaded a payload keeps the late-fields fallback")
	assert.JSONEq(t, `{"output_message":"late"}`, string(merged))
}

// A relay merge queued while the row was unmarked carries the row's payload_reference as its destination, which
// can be the peer's key. Once the worker finds the peer as owner, the merged object goes under a local key.
func TestHybridMultiStore_RelayMergeFollowingTheRowWritesUnderALocalKey(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	body := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{{ID: "relay-key", RequestID: "relay-key", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &body}})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-key", "eu")
	row, err := r.inner.FindRelayLog(ctx, "relay-key")
	require.NoError(t, err)
	require.NotNil(t, row.PayloadReference)
	eu := r.us.peers["eu"]

	work := &uploadWork{logID: "relay-key", timestamp: ts, kind: uploadKindRelayMerge, key: *row.PayloadReference}
	require.True(t, r.us.resolveMergeSource(ctx, work))
	assert.Same(t, eu, work.source)
	assert.Equal(t, *row.PayloadReference, work.sourceKey, "the peer's object is read from the key the row names")
	assert.Equal(t, r.us.relayLogKey(ts, "relay-key"), work.key, "the merged object is written under the local key, not the peer's")
	assert.NotEqual(t, work.sourceKey, work.key)

	// Once an earlier merge has moved the row here, a second merge still carrying the peer's key reads and
	// writes the key the row points at now, not the stale one it was queued with.
	moved := r.us.relayLogKey(ts, "relay-key")
	require.NoError(t, r.inner.UpdateRelayLog(ctx, "relay-key", map[string]any{"object_store_id": "us", "payload_reference": moved}))
	work = &uploadWork{logID: "relay-key", timestamp: ts, kind: uploadKindRelayMerge, key: *row.PayloadReference}
	require.True(t, r.us.resolveMergeSource(ctx, work))
	assert.Nil(t, work.source)
	assert.Equal(t, moved, work.key, "a locally owned row is read and written at its current key")
	assert.Equal(t, moved, sourceKeyOf(work))
}

// The worker's row read carries the row's timestamp, which bounds the ClickHouse lookup to its partition.
func TestHybridMultiStore_MergeOwnerLookupCarriesTheRowTimestamp(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)
	rec := &timestampRecordingInner{LogStore: r.us.inner}
	r.us.inner = rec
	r.us.resolveMergeSource(ctx, &uploadWork{logID: "x", timestamp: ts, kind: uploadKindLogMerge})
	r.us.resolveMergeSource(ctx, &uploadWork{logID: "y", timestamp: ts, kind: uploadKindRelayMerge})
	assert.Equal(t, []time.Time{ts, ts}, rec.seen, "both the chat and the relay lookup carry the hint")
}

type timestampRecordingInner struct {
	LogStore
	seen []time.Time
}

func (r *timestampRecordingInner) record(ctx context.Context) {
	ts, _ := ctx.Value(LogTimestampContextKey).(time.Time)
	r.seen = append(r.seen, ts)
}

func (r *timestampRecordingInner) FindByID(ctx context.Context, id string) (*Log, error) {
	r.record(ctx)
	return r.LogStore.FindByID(ctx, id)
}

func (r *timestampRecordingInner) FindRelayLog(ctx context.Context, id string) (*RelayLog, error) {
	r.record(ctx)
	return r.LogStore.FindRelayLog(ctx, id)
}

// findFailingInner is a log store whose row reads fail, like a database that is unreachable for a moment.
type findFailingInner struct{ LogStore }

func (findFailingInner) FindByID(context.Context, string) (*Log, error) {
	return nil, errors.New("database unreachable")
}

func (findFailingInner) FindRelayLog(context.Context, string) (*RelayLog, error) {
	return nil, errors.New("database unreachable")
}

func TestHybridMultiStore_MergeFromUnknownStoreIsDropped(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newChatLog("ap-log", "")
	entry.Status = "processing"
	require.NoError(t, r.us.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "ap-log")
	require.NoError(t, r.inner.Update(ctx, "ap-log", map[string]any{"object_store_id": "ap"}))
	before, err := r.usBucket.Get(ctx, r.us.logKey(entry.Timestamp, "ap-log"))
	require.NoError(t, err)

	require.NoError(t, r.us.BatchUpdate(ctx, []*Log{{ID: "ap-log", Status: "success", OutputMessageParsed: lateReply("the answer")}}))
	assert.Equal(t, int64(1), r.us.droppedUploads.Load(), "the late fields are not uploaded without the stored object")
	row, err := r.inner.FindByID(ctx, "ap-log")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status, "the DB update still applies")
	assert.Equal(t, "ap", rowStoreID(t, r.inner, "ap-log"))
	after, err := r.usBucket.Get(ctx, r.us.logKey(entry.Timestamp, "ap-log"))
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing is written over the local object")
}

func TestHybridMultiStore_BillingHydratesFromPeer(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := &Log{
		ID: "eu-billed", Timestamp: time.Now().UTC(), Provider: "anthropic",
		Model: "claude-sonnet-4-20250514", Status: "success", Object: "chat.completion",
		TokenUsageParsed: billingTestUsage(),
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, r.eu.CreateIfNotExists(ctx, entry))
	waitForOffload(t, r.inner, "eu-billed")
	require.NoError(t, r.inner.Update(ctx, "eu-billed", map[string]any{"token_usage": "", "cache_debug": ""}))

	page, err := r.us.SearchLogsForBilling(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Logs, 1)
	require.NotNil(t, page.Logs[0].ObjectStoreID, "the billing projection carries the store id")
	hydration, err := r.us.HydrateBillingChunk(ctx, []*Log{&page.Logs[0]})
	require.NoError(t, err)
	assert.Equal(t, []string{"eu-billed"}, hydration.Hydrated)
	assert.False(t, page.Logs[0].IsUsageDegraded(), "the pricing inputs came back from the eu bucket")

	require.NoError(t, r.inner.Update(ctx, "eu-billed", map[string]any{"object_store_id": "ap"}))
	page, err = r.us.SearchLogsForBilling(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	hydration, err = r.us.HydrateBillingChunk(ctx, []*Log{&page.Logs[0]})
	require.NoError(t, err)
	assert.Equal(t, []string{"eu-billed"}, hydration.Unpriceable, "a row in an unknown store cannot be priced")
}

func TestHybridMultiStore_ListProjectionCarriesStoreID(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	require.NoError(t, r.eu.CreateIfNotExists(ctx, newChatLog("eu-log", "bonjour")))
	waitForOffload(t, r.inner, "eu-log")
	page, err := r.us.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Logs, 1)
	require.NotNil(t, page.Logs[0].ObjectStoreID)
	assert.Equal(t, "eu", *page.Logs[0].ObjectStoreID)
	assert.Contains(t, ensureHydrationFields([]string{"id"}), "object_store_id")
}

func TestHybridMultiStore_MCPToolLogAcrossStores(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := &MCPToolLog{
		ID: "mcp-eu", RequestID: "req-1", Timestamp: time.Now().UTC(), ToolName: "echo", ServerLabel: "local", Status: "success",
		ArgumentsParsed: map[string]any{"input": strings.Repeat("a", 260)},
		ResultParsed:    map[string]any{"ok": true},
	}
	require.NoError(t, r.eu.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, r.inner, "mcp-eu")

	found, err := r.us.FindMCPToolLog(ctx, "mcp-eu")
	require.NoError(t, err)
	require.NotNil(t, found.ObjectStoreID)
	assert.Equal(t, "eu", *found.ObjectStoreID, "hydration keeps the row's store id")
	assert.Contains(t, found.Result, "ok")

	require.NoError(t, r.us.DeleteMCPToolLogs(ctx, []string{"mcp-eu"}))
	assert.Equal(t, 0, r.euBucket.Len())
}

func TestHybridMultiStore_MCPToolLogUpdateMovesToLocalStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := &MCPToolLog{
		ID: "mcp-move", RequestID: "req-move", Timestamp: time.Now().UTC(), ToolName: "search", ServerLabel: "docs", Status: "processing",
		ArgumentsParsed: map[string]any{"query": "find this"},
	}
	require.NoError(t, r.eu.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, r.inner, "mcp-move")

	require.NoError(t, r.us.UpdateMCPToolLog(ctx, "mcp-move", MCPToolLog{Status: "success", ResultParsed: map[string]any{"answer": "done"}}))
	waitForUploads(t, func() bool {
		row, err := r.inner.FindMCPToolLog(ctx, "mcp-move")
		return err == nil && row.ObjectStoreID != nil && *row.ObjectStoreID == "us" && r.euBucket.Len() == 1
	})
	found, err := r.us.FindMCPToolLog(ctx, "mcp-move")
	require.NoError(t, err)
	assert.Equal(t, "find this", found.ArgumentsParsed.(map[string]any)["query"], "the arguments read from eu are kept")
	assert.Equal(t, "done", found.ResultParsed.(map[string]any)["answer"])
	assert.Equal(t, 1, r.usBucket.Len())
}

func TestHybridMultiStore_MCPToolLogUpdateFromUnknownStoreFails(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := &MCPToolLog{
		ID: "mcp-ap", RequestID: "req-ap", Timestamp: time.Now().UTC(), ToolName: "search", ServerLabel: "docs", Status: "processing",
		ArgumentsParsed: map[string]any{"query": "find this"},
	}
	require.NoError(t, r.us.CreateMCPToolLog(ctx, entry))
	waitForMCPOffload(t, r.inner, "mcp-ap")
	require.NoError(t, r.inner.UpdateMCPToolLog(ctx, "mcp-ap", map[string]any{"object_store_id": "ap"}))

	err := r.us.UpdateMCPToolLog(ctx, "mcp-ap", MCPToolLog{Status: "success", ResultParsed: map[string]any{"answer": "done"}})
	require.Error(t, err, "an update cannot be merged without the stored arguments")
	assert.Contains(t, err.Error(), `"ap"`)
	found, err := r.us.FindMCPToolLog(ctx, "mcp-ap")
	require.NoError(t, err)
	assert.Equal(t, "processing", found.Status)
}

func newAgentRequest(id, rawRequest string) *AgentLog {
	body := `{"message":"` + strings.Repeat("m", maxA2APayloadPreviewRunes+100) + `"}`
	return &AgentLog{
		ID: id, Timestamp: time.Now().UTC(), RecordKind: "request", Operation: "SendMessage", Status: "success",
		AgentName: "fixture", RequestID: "req-" + id, RequestBody: &body, RawRequest: &rawRequest,
	}
}

func waitForAgentStore(t *testing.T, inner LogStore, id, store string) {
	t.Helper()
	waitForUploads(t, func() bool {
		row, err := inner.FindAgentLog(context.Background(), id)
		return err == nil && row.HasObject && row.ObjectStoreID != nil && *row.ObjectStoreID == store
	})
}

func TestHybridMultiStore_AgentLogAcrossStores(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newAgentRequest("agent-eu", "cmF3LWV1")
	require.NoError(t, agentLogsCreateError(r.eu.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForAgentStore(t, r.inner, "agent-eu", "eu")

	found, err := r.us.FindAgentLog(ctx, "agent-eu")
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, *entry.RequestBody, *found.RequestBody, "the full body is read from the eu bucket")

	operation, err := r.us.FindAgentLogOperation(ctx, "agent-eu")
	require.NoError(t, err)
	require.NotNil(t, operation.RawRequest)
	assert.Equal(t, "cmF3LWV1", *operation.RawRequest, "the detail view hydrates from the eu bucket too")

	lone, err := r.eu.FindAgentLog(ctx, "agent-eu")
	require.NoError(t, err)
	assert.Equal(t, *entry.RequestBody, *lone.RequestBody)
}

func TestHybridMultiStore_AgentLogUpdateMovesToLocalStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newAgentRequest("agent-move", "cmF3")
	require.NoError(t, agentLogsCreateError(r.eu.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForAgentStore(t, r.inner, "agent-move", "eu")

	reply := `{"response":"from us"}`
	require.NoError(t, r.us.UpdateAgentLog(ctx, "agent-move", map[string]any{"response_body": reply}))
	waitForAgentStore(t, r.inner, "agent-move", "us")
	assert.Equal(t, 0, r.euBucket.Len(), "the eu revision is deleted")
	assert.Equal(t, 1, r.usBucket.Len())

	found, err := r.us.FindAgentLog(ctx, "agent-move")
	require.NoError(t, err)
	assert.Equal(t, *entry.RequestBody, *found.RequestBody, "the request body read from eu is kept")
	assert.Equal(t, reply, *found.ResponseBody)
	row, err := r.inner.FindAgentLog(ctx, "agent-move")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(*row.PayloadReference, "us-logs/"), "the new revision is under the us prefix")
}

func TestHybridMultiStore_DeleteAgentLogsAcrossStores(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	euEntry := newAgentRequest("agent-eu", "ZXU=")
	usEntry := newAgentRequest("agent-us", "dXM=")
	require.NoError(t, agentLogsCreateError(r.eu.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{euEntry})))
	require.NoError(t, agentLogsCreateError(r.us.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{usEntry})))
	waitForAgentStore(t, r.inner, "agent-eu", "eu")
	waitForAgentStore(t, r.inner, "agent-us", "us")

	require.NoError(t, r.us.DeleteAgentLogs(ctx, []string{"agent-eu", "agent-us"}))
	assert.Equal(t, 0, r.euBucket.Len())
	assert.Equal(t, 0, r.usBucket.Len())
}

func TestHybridMultiStore_AgentLogUnknownStoreIsSkipped(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newAgentRequest("agent-ap", "YXA=")
	require.NoError(t, agentLogsCreateError(r.us.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForAgentStore(t, r.inner, "agent-ap", "us")
	require.NoError(t, r.inner.UpdateAgentLog(ctx, "agent-ap", map[string]any{"object_store_id": "ap"}))

	operation, err := r.us.FindAgentLogOperation(ctx, "agent-ap")
	require.NoError(t, err)
	assert.Nil(t, operation.RawRequest, "nothing is read for a store this node has no config for")
}

func TestHybridMultiStore_AgentLogBodyUpdateFromUnknownStoreFails(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()

	entry := newAgentRequest("agent-ap-update", "YXA=")
	require.NoError(t, agentLogsCreateError(r.us.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{entry})))
	waitForAgentStore(t, r.inner, "agent-ap-update", "us")
	require.NoError(t, r.inner.UpdateAgentLog(ctx, "agent-ap-update", map[string]any{"object_store_id": "ap"}))
	before, err := r.inner.FindAgentLog(ctx, "agent-ap-update")
	require.NoError(t, err)

	err = r.us.UpdateAgentLog(ctx, "agent-ap-update", map[string]any{"status": "error", "response_body": "cmVwbHk="})
	require.Error(t, err, "a body update cannot be written without the stored bodies")
	assert.Contains(t, err.Error(), `"ap"`)

	after, err := r.inner.FindAgentLog(ctx, "agent-ap-update")
	require.NoError(t, err)
	assert.Equal(t, before.Status, after.Status, "no column is written")
	assert.Equal(t, before.PayloadReference, after.PayloadReference)
	assert.Equal(t, "ap", *after.ObjectStoreID)
}

func waitForRelayStore(t *testing.T, inner LogStore, id, store string) {
	t.Helper()
	waitForUploads(t, func() bool {
		row, err := inner.FindRelayLog(context.Background(), id)
		return err == nil && row.HasObject && row.ObjectStoreID != nil && *row.ObjectStoreID == store
	})
}

func TestHybridMultiStore_RelayLogAcrossStores(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`

	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{relayLogWithBodies("relay-eu", ts, requestBody, responseBody)})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-eu", "eu")

	found, err := r.us.FindRelayLog(ctx, "relay-eu")
	require.NoError(t, err)
	assert.Equal(t, requestBody, *found.RequestBody, "the full request body is read from the eu bucket")
	assert.Equal(t, responseBody, *found.ResponseBody)
}

func TestHybridMultiStore_RelayLogUpdateMovesToLocalStore(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	partial := &RelayLog{ID: "relay-move", RequestID: "relay-move", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-move", "eu")

	responseBody := `{"results":"` + strings.Repeat("r", 20_000) + `"}`
	require.NoError(t, r.us.UpdateRelayLog(ctx, "relay-move", map[string]any{"status": RelayLogStatusSuccess, "status_code": 200, "response_body": &responseBody}))
	waitForUploads(t, func() bool {
		row, err := r.inner.FindRelayLog(ctx, "relay-move")
		return err == nil && row.ObjectStoreID != nil && *row.ObjectStoreID == "us" && r.euBucket.Len() == 1
	})

	row, err := r.inner.FindRelayLog(ctx, "relay-move")
	require.NoError(t, err)
	require.NotNil(t, row.PayloadReference)
	assert.Equal(t, RelayLogObjectKey("us-logs", ts, "relay-move"), *row.PayloadReference, "the merged object is under a us key")
	found, err := r.us.FindRelayLog(ctx, "relay-move")
	require.NoError(t, err)
	assert.Equal(t, requestBody, *found.RequestBody, "the request body read from eu is kept")
	assert.Equal(t, responseBody, *found.ResponseBody)
}

func TestHybridMultiStore_QueuedRelayMergesAfterMoveReadTheLocalObject(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	partial := &RelayLog{ID: "relay-twice", RequestID: "relay-twice", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-twice", "eu")

	usBucket := objectstore.NewInMemoryObjectStore()
	gate := &gatedPutObjectStore{ObjectStore: usBucket, release: make(chan struct{})}
	us := newTestRegion(sharedInner{r.inner}, "us", gate)
	us.peers = r.us.peers
	defer us.Close(ctx)
	defer gate.open() // runs before Close, so a failed assertion never leaves the worker blocked

	// Both updates read the row while it still names eu, so both merges are queued with eu as their source. Each
	// changes a different body: a second merge that read the eu object instead of the moved one would keep the
	// original request body and the test would notice.
	rewrittenRequest := `{"query":"` + strings.Repeat("Q", 10_000) + `"}`
	require.NoError(t, us.UpdateRelayLog(ctx, "relay-twice", map[string]any{"status": RelayLogStatusSuccess, "status_code": 200, "request_body": &rewrittenRequest}))
	laterBody := `{"results":"final"}`
	require.NoError(t, us.UpdateRelayLog(ctx, "relay-twice", map[string]any{"status_code": 200, "response_body": &laterBody}))
	gate.open()
	waitForUploads(t, func() bool {
		row, err := r.inner.FindRelayLog(ctx, "relay-twice")
		return err == nil && row.ObjectStoreID != nil && *row.ObjectStoreID == "us" && r.euBucket.Len() == 1 && us.queuedUploads() == 0
	})
	require.Eventually(t, func() bool { return us.pendingBytes.Load() == 0 }, 10*time.Second, 20*time.Millisecond)

	found, err := us.FindRelayLog(ctx, "relay-twice")
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, rewrittenRequest, *found.RequestBody, "the first merge's request body survives the second merge")
	require.NotNil(t, found.ResponseBody)
	assert.Equal(t, laterBody, *found.ResponseBody, "the second merge's response body is written")
	assert.Equal(t, int64(0), us.droppedUploads.Load())
}

func TestHybridMultiStore_RelayLogMoveKeepsReferenceUntilFlipLands(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	partial := &RelayLog{ID: "relay-stuck", RequestID: "relay-stuck", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-stuck", "eu")
	euKey := RelayLogObjectKey("eu-logs", ts, "relay-stuck")

	usBucket := objectstore.NewInMemoryObjectStore()
	us := newTestRegion(flipFailingRelayInner{sharedInner{r.inner}}, "us", usBucket)
	us.peers = r.us.peers
	defer us.Close(ctx)
	responseBody := `{"results":"done"}`
	require.NoError(t, us.UpdateRelayLog(ctx, "relay-stuck", map[string]any{"status": RelayLogStatusSuccess, "response_body": &responseBody}))
	deadline := time.Now().Add(10 * time.Second)
	for us.droppedUploads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	require.Equal(t, int64(1), us.droppedUploads.Load(), "every flip attempt failed")

	row, err := r.inner.FindRelayLog(ctx, "relay-stuck")
	require.NoError(t, err)
	assert.Equal(t, euKey, *row.PayloadReference, "the reference still names the eu object the row's store holds")
	assert.Equal(t, "eu", *row.ObjectStoreID)
	found, err := us.FindRelayLog(ctx, "relay-stuck")
	require.NoError(t, err)
	assert.Equal(t, requestBody, *found.RequestBody, "the row stays readable from eu")
}

func TestHybridMultiStore_RelayLogUpdateFromUnknownStoreKeepsDBUpdate(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	requestBody := `{"query":"` + strings.Repeat("q", 10_000) + `"}`
	partial := &RelayLog{ID: "relay-ap", RequestID: "relay-ap", Timestamp: ts, RelayName: "web-search", Method: "POST", Path: "/search", Status: RelayLogStatusProcessing, RequestBody: &requestBody}
	_, err := r.us.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{partial})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-ap", "us")
	require.NoError(t, r.inner.UpdateRelayLog(ctx, "relay-ap", map[string]any{"object_store_id": "ap"}))
	key := RelayLogObjectKey("us-logs", ts, "relay-ap")
	before, err := r.usBucket.Get(ctx, key)
	require.NoError(t, err)

	responseBody := `{"results":"done"}`
	require.NoError(t, r.us.UpdateRelayLog(ctx, "relay-ap", map[string]any{"status": RelayLogStatusSuccess, "response_body": &responseBody}))
	assert.Equal(t, int64(1), r.us.droppedUploads.Load())
	row, err := r.inner.FindRelayLog(ctx, "relay-ap")
	require.NoError(t, err)
	assert.Equal(t, RelayLogStatusSuccess, row.Status, "the column update still applies")
	after, err := r.usBucket.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing is written over the stored object")
}

func TestHybridMultiStore_DeleteRelayLogsAcrossStores(t *testing.T) {
	r := newTwoRegions(t)
	ctx := context.Background()
	ts := time.Now().UTC()
	body := `{"q":"` + strings.Repeat("q", 5_000) + `"}`

	_, err := r.eu.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{relayLogWithBodies("relay-eu", ts, body, body)})
	require.NoError(t, err)
	_, err = r.us.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{relayLogWithBodies("relay-us", ts, body, body)})
	require.NoError(t, err)
	waitForRelayStore(t, r.inner, "relay-eu", "eu")
	waitForRelayStore(t, r.inner, "relay-us", "us")

	require.NoError(t, r.us.DeleteRelayLogs(ctx, []string{"relay-eu", "relay-us"}))
	assert.Equal(t, 0, r.euBucket.Len())
	assert.Equal(t, 0, r.usBucket.Len())
}

func TestHybridMultiStore_CloseClosesPeerStores(t *testing.T) {
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "close.db")}, hybridTestLogger{})
	require.NoError(t, err)
	peer := &closeCountingStore{ObjectStore: objectstore.NewInMemoryObjectStore()}
	h := newTestRegion(inner, "us", objectstore.NewInMemoryObjectStore())
	h.peers = map[string]*objectTarget{"eu": {id: "eu", objects: peer, prefix: "eu-logs", objectExt: jsonObjectExt}}
	require.NoError(t, h.Close(context.Background()))
	assert.Equal(t, 1, peer.closed)
}

// TestApplyRelayTagUpdatesMirrorsSavedRow pins that the tag row tracks the saved row for every string shape an
// update carries: an empty string clears a required column the same way the database write does, nil clears a
// nullable one, and a nil for a required column reads as "", which is what ClickHouse stores for it.
func TestApplyRelayTagUpdatesMirrorsSavedRow(t *testing.T) {
	app := "console"
	row := &RelayLog{Status: "processing", Model: "gpt-4o", Method: "POST", Kind: "proxy", App: &app}
	empty := ""
	applyRelayTagUpdates(row, map[string]any{
		"status": "success",
		"model":  "",
		"method": &empty,
		"app":    nil,
		"kind":   nil,
	})
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, "", row.Model, "an empty string clears a required column, as the saved row has it")
	assert.Equal(t, "", row.Method)
	assert.Nil(t, row.App, "nil clears a nullable column")
	assert.Equal(t, "", row.Kind, "a nil required column is cleared, as the ClickHouse write stores it")
}

// newTestHybridWithRoutes builds a hybrid store whose mirror has one
// in-memory store per route, keyed by route name.
func newTestHybridWithRoutes(t *testing.T, excludeFields []string, routes map[string]ObjectStorageRouteMatch) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore, map[string]*objectstore.InMemoryObjectStore) {
	t.Helper()
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	primary := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(inner, primary, "test", hybridTestLogger{}, excludeFields, nil)
	stores := make(map[string]*objectstore.InMemoryObjectStore, len(routes))
	var mirrorRoutes []*mirrorRoute
	for name, match := range routes {
		stores[name] = objectstore.NewInMemoryObjectStore()
		mirrorRoutes = append(mirrorRoutes, testMirrorRoute(name, match, stores[name], ""))
	}
	hybrid.mirror = newObjectMirror(mirrorRoutes, hybridTestLogger{})
	// Tests close the store themselves to drain the mirror; Close is not idempotent.
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	return hybrid, inner, primary, stores
}

// routeCopy waits for the copy of id in a route's store that satisfies ready
// and returns it decoded.
func routeCopy(t *testing.T, store *objectstore.InMemoryObjectStore, route string, at time.Time, id string, ready func(map[string]string) bool) map[string]string {
	t.Helper()
	key := objectKey(route, "logs", at, id, jsonObjectExt)
	var payload map[string]string
	waitForUploads(t, func() bool {
		data, err := store.Get(context.Background(), key)
		if err != nil {
			return false
		}
		payload = nil
		return sonic.Unmarshal(data, &payload) == nil && ready(payload)
	})
	return payload
}

// chatEntry returns a chat log with one user message.
func chatEntry(id string, at time.Time, status, input string) *Log {
	return &Log{
		ID: id, Timestamp: at, CreatedAt: at, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: status,
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
	}
}

// inputBlock returns the error and guardrail metadata of an input-phase block.
func inputBlock(l *Log) *Log {
	l.ErrorDetailsParsed = &schemas.BifrostError{StatusCode: new(400), Error: &schemas.ErrorField{Type: new(guardrailInterventionErrorType), Message: "PII detected"}}
	l.GuardrailDebugParsed = &schemas.BifrostGuardrailMetadata{Interventions: []schemas.BifrostGuardrailIntervention{
		{Phase: "input", RuleName: "pii", GuardrailProvider: "bedrock", Reason: "PII detected"},
	}}
	return l
}

// TestHybridRoutes_MirrorsOnlyMatchingCreates checks that a blocked log is
// copied complete, DB-resident and excluded fields included, while a clean
// log reaches only the primary store.
func TestHybridRoutes_MirrorsOnlyMatchingCreates(t *testing.T) {
	hybrid, inner, primary, stores := newTestHybridWithRoutes(t, []string{"params"}, map[string]ObjectStorageRouteMatch{
		"flagged": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	blocked := inputBlock(chatEntry("blocked", at, "error", "my ssn is 123-45-6789"))
	blocked.ParamsParsed = map[string]any{"temperature": 0.2}
	blocked.StopReason = new("content_filter")
	blocked.NumberOfRetries, blocked.FallbackIndex, blocked.OverheadLatency = 2, 1, new(12.5)
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{blocked, chatEntry("clean", at, "success", "hello")}))
	waitForOffload(t, inner, "blocked")
	waitForOffload(t, inner, "clean")

	copied := routeCopy(t, stores["flagged"], "flagged", at, "blocked", func(map[string]string) bool { return true })
	assert.Equal(t, "blocked", copied["id"])
	assert.Equal(t, "chat.completion", copied["object_type"])
	assert.Contains(t, copied["input_history"], "123-45-6789")
	assert.Contains(t, copied["guardrail_debug"], `"rule_name":"pii"`, "DB-resident guardrail_debug is in the copy")
	assert.Contains(t, copied["error_details"], guardrailInterventionErrorType, "DB-resident error_details is in the copy")
	assert.Contains(t, copied["params"], "0.2", "a field excluded from offload is in the copy")
	assert.Equal(t, "content_filter", copied["stop_reason"], "the row's stop reason is in the copy")
	assert.Equal(t, "2", copied["number_of_retries"], "columns only the row holds are in the copy")
	assert.Equal(t, "1", copied["fallback_index"])
	assert.Equal(t, "12.5", copied["overhead_latency"])

	hybrid.Close(ctx)
	assert.Equal(t, 1, stores["flagged"].Len(), "the clean log is not copied")
	assert.Equal(t, 2, primary.Len(), "primary offload is unchanged")
}

// TestHybridRoutes_LateCompletionMirrorsMergedLog checks that a log which only
// matches once its completion arrives is copied with its input and output.
func TestHybridRoutes_LateCompletionMirrorsMergedLog(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"redacted": {GuardrailOutcomes: []string{GuardrailOutcomeRedacted}, GuardrailPhases: []string{"output"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.CreateIfNotExists(ctx, chatEntry("late", at, "processing", "the question")))
	waitForOffload(t, inner, "late")
	assert.Zero(t, stores["redacted"].Len(), "the partial row does not match yet")

	output := "the [REDACTED] answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "late", Status: "success", StopReason: new("stop"),
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
		GuardrailDebugParsed: &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{
			{Phase: "output", RuleName: "pii", GuardrailProvider: "presidio", Action: schemas.GuardrailDetectionActionRedact},
		}},
	}}))

	copied := routeCopy(t, stores["redacted"], "redacted", at, "late", func(p map[string]string) bool {
		return strings.Contains(p["output_message"], "REDACTED")
	})
	assert.Contains(t, copied["input_history"], "the question", "the stored input is in the copy")
	assert.Contains(t, copied["guardrail_debug"], "presidio")
	assert.Equal(t, "success", copied["status"])
	assert.Equal(t, "stop", copied["stop_reason"], "the stop reason the completion set is in the copy")
}

// TestHybridRoutes_BlockUpdateWithoutPayloadIsMirrored checks that a
// completion carrying only DB-resident fields, as an input block does, still
// copies the log with the input its object holds, though there is nothing
// new to offload.
func TestHybridRoutes_BlockUpdateWithoutPayloadIsMirrored(t *testing.T) {
	hybrid, inner, primary, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"flagged": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.CreateIfNotExists(ctx, chatEntry("block-update", at, "processing", "my ssn is 123-45-6789")))
	waitForOffload(t, inner, "block-update")
	stored, err := primary.Get(ctx, hybrid.logKey(at, "block-update"))
	require.NoError(t, err)

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{inputBlock(&Log{ID: "block-update", Status: "error"})}))
	hybrid.Close(ctx)

	require.Equal(t, 1, stores["flagged"].Len(), "the blocked log is copied though its update offloads nothing")
	copied := routeCopy(t, stores["flagged"], "flagged", at, "block-update", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "123-45-6789", "the input held only by the object is in the copy")
	assert.Contains(t, copied["guardrail_debug"], `"rule_name":"pii"`)
	assert.Equal(t, "error", copied["status"])
	after, err := primary.Get(ctx, hybrid.logKey(at, "block-update"))
	require.NoError(t, err)
	assert.Equal(t, stored, after, "the primary object is not rewritten")
}

// TestHybridRoutes_CreateWithoutPayloadIsMirrored checks that a matching log
// whose every field stays in the DB, so it has no upload, is still copied.
func TestHybridRoutes_CreateWithoutPayloadIsMirrored(t *testing.T) {
	hybrid, _, primary, stores := newTestHybridWithRoutes(t, []string{"input_history"}, map[string]ObjectStorageRouteMatch{
		"flagged": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	dbOnly := inputBlock(chatEntry("db-only", at, "error", "my ssn is 123-45-6789"))
	dbOnly.StopReason = new("content_filter")
	dbOnly.NumberOfRetries, dbOnly.FallbackIndex, dbOnly.OverheadLatency = 2, 1, new(12.5)
	require.NoError(t, hybrid.Create(ctx, dbOnly))
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{inputBlock(chatEntry("db-only-batch", at, "error", "card 4111"))}))
	hybrid.Close(ctx)

	assert.Zero(t, primary.Len(), "nothing was offloadable")
	require.Equal(t, 2, stores["flagged"].Len(), "both blocked logs are copied")
	copied := routeCopy(t, stores["flagged"], "flagged", at, "db-only", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "123-45-6789")
	assert.Contains(t, copied["guardrail_debug"], `"rule_name":"pii"`)
	assert.Equal(t, "content_filter", copied["stop_reason"], "a row copied without an upload carries its stop reason")
	assert.Equal(t, "2", copied["number_of_retries"], "and the other columns only the row holds")
	assert.Equal(t, "1", copied["fallback_index"])
	assert.Equal(t, "12.5", copied["overhead_latency"])
}

// TestHybridRoutes_UpdatedErrorReplacesStoredError checks that a later error
// without raw bodies, kept only in the DB, is what routes match and copy,
// not the earlier error the stored object still holds.
func TestHybridRoutes_UpdatedErrorReplacesStoredError(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat":       {RequestTypes: []string{"chat.completion"}},
		"rate-limit": {StatusCodes: []int{429}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	first := chatEntry("retried", at, "processing", "q")
	first.ErrorDetailsParsed = &schemas.BifrostError{
		StatusCode:  new(500),
		Error:       &schemas.ErrorField{Type: new("server_error"), Message: "upstream failed"},
		ExtraFields: schemas.BifrostErrorExtraFields{RawResponse: "RAW-RESPONSE-BODY"},
	}
	require.NoError(t, hybrid.Create(ctx, first))
	waitForOffload(t, inner, "retried")

	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "retried", Status: "error",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
		ErrorDetailsParsed:  &schemas.BifrostError{StatusCode: new(429), Error: &schemas.ErrorField{Type: new("rate_limit_error"), Message: "slow down"}},
	}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "retried", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "the answer")
	assert.Contains(t, copied["error_details"], "rate_limit_error", "the copy holds the current error")
	assert.NotContains(t, copied["error_details"], "server_error", "the stored object's earlier error is not copied")
	assert.Equal(t, 1, stores["rate-limit"].Len(), "routes match the current error")
}

// partialBatchInner commits the first entries of its first batch insert and
// then fails it, as a store that inserts a batch in chunks can.
type partialBatchInner struct {
	LogStore
	commit int
	failed atomic.Bool
	// failSingle is how many single-row inserts fail next, writing nothing.
	failSingle atomic.Int32
	// failFind is how many row lookups fail next.
	failFind atomic.Int32
}

func (p *partialBatchInner) FindAll(ctx context.Context, query any, fields ...string) ([]*Log, error) {
	if p.failFind.Add(-1) >= 0 {
		return nil, errors.New("lookup failed")
	}
	return p.LogStore.FindAll(ctx, query, fields...)
}

func (p *partialBatchInner) CreateIfNotExists(ctx context.Context, entry *Log) error {
	if p.failSingle.Add(-1) >= 0 {
		return errors.New("single insert failed")
	}
	return p.LogStore.CreateIfNotExists(ctx, entry)
}

func (p *partialBatchInner) BatchCreateIfNotExists(ctx context.Context, entries []*Log) error {
	if p.failed.CompareAndSwap(false, true) {
		if err := p.LogStore.BatchCreateIfNotExists(ctx, entries[:p.commit]); err != nil {
			return err
		}
		return errors.New("a later chunk failed")
	}
	return p.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestHybridRoutes_RetryAfterPartlyCommittedBatchIsCopied checks a batch
// insert that commits some rows and then fails. Nothing is copied on the
// failure, and the retry finds those rows already saved: they are still
// copied, since their only insert was the failed attempt. A log that existed
// before the batch keeps its copy.
func TestHybridRoutes_RetryAfterPartlyCommittedBatchIsCopied(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	inner := &partialBatchInner{LogStore: sqlite, commit: 2}
	hybrid := newHybridLogStore(inner, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	require.NoError(t, hybrid.Create(ctx, chatEntry("saved-earlier", at, "success", "saved question")))

	batch := func() []*Log {
		return []*Log{
			chatEntry("committed", at, "success", "committed question"),
			chatEntry("saved-earlier", at, "success", "stale retry"),
			chatEntry("not-committed", at, "success", "late question"),
		}
	}
	require.Error(t, hybrid.BatchCreateIfNotExists(ctx, batch()), "the batch fails after its first rows are saved")
	// The writer falls back to one insert per row.
	for _, entry := range batch() {
		require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	}
	// A second retry of a row is an ordinary ignored insert again.
	stale := chatEntry("committed", at, "success", "second retry")
	require.NoError(t, hybrid.CreateIfNotExists(ctx, stale))
	require.NoError(t, hybrid.Close(ctx))

	require.Equal(t, 3, chat.Len(), "every saved log has a copy")
	copied := func(id string) string {
		return routeCopy(t, chat, "chat", at, id, func(map[string]string) bool { return true })["input_history"]
	}
	assert.Contains(t, copied("committed"), "committed question", "the row the failed batch saved is copied on its retry")
	assert.Contains(t, copied("not-committed"), "late question")
	assert.Contains(t, copied("saved-earlier"), "saved question", "a log saved before the batch keeps its copy")
}

// TestHybridRoutes_ExcludedErrorDetailsKeepsRowBody checks a store that keeps
// error_details whole in the row. An object written before that setting can
// hold the same error with an older raw body: the copy takes the row's.
func TestHybridRoutes_ExcludedErrorDetailsKeepsRowBody(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()
	failure := func(raw string) *schemas.BifrostError {
		return &schemas.BifrostError{
			StatusCode:  new(500),
			Error:       &schemas.ErrorField{Type: new("server_error"), Message: "upstream failed"},
			ExtraFields: schemas.BifrostErrorExtraFields{RawResponse: raw},
		}
	}
	failed := chatEntry("kept-error", at, "error", "q")
	failed.ErrorDetailsParsed = failure("OLD-RAW-BODY")
	require.NoError(t, hybrid.Create(ctx, failed))
	waitForOffload(t, inner, "kept-error")
	// error_details is now excluded from offload: the row holds the whole error.
	hybrid.offloadErrorRawBodies = false

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "kept-error", Status: "error", ErrorDetailsParsed: failure("NEW-RAW-BODY")}}))
	row, err := inner.FindByID(ctx, "kept-error")
	require.NoError(t, err)
	require.Contains(t, row.ErrorDetails, "NEW-RAW-BODY", "the row keeps the whole error")
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "kept-error", func(map[string]string) bool { return true })
	assert.Contains(t, copied["error_details"], "NEW-RAW-BODY")
	assert.NotContains(t, copied["error_details"], "OLD-RAW-BODY", "the object's older body does not replace the row's")
}

// TestHybridRoutes_RetryAfterPartlyCommittedBatchCopiesSavedRow checks which
// values the recovered copy holds when the retry differs from the row the
// failed batch saved: the row's columns, since the database ignores the
// retry, and the retry's content, since the failed batch stored no object.
func TestHybridRoutes_RetryAfterPartlyCommittedBatchCopiesSavedRow(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	hybrid := newHybridLogStore(&partialBatchInner{LogStore: sqlite, commit: 1}, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	require.Error(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("committed", at, "processing", "committed question")}))

	retry := chatEntry("committed", at, "success", "retry question")
	retry.Model = "another-model"
	require.NoError(t, hybrid.CreateIfNotExists(ctx, retry))
	require.NoError(t, hybrid.Close(ctx))

	copied := routeCopy(t, chat, "chat", at, "committed", func(map[string]string) bool { return true })
	assert.Equal(t, "processing", copied["status"], "the saved row's status")
	assert.Equal(t, "gpt-4o", copied["model"], "the saved row's model")
	assert.Contains(t, copied["input_history"], "retry question", "the only stored object is the retry's")
}

// TestHybridRoutes_RetryAfterUpdateFillsStoredObject checks a row a failed
// batch saved whose completion arrives before its insert is retried. The
// completion stores an object without the input; the retry adds the input to
// it and replaces nothing, and the copy keeps the row's completed state.
func TestHybridRoutes_RetryAfterUpdateFillsStoredObject(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	primary := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(&partialBatchInner{LogStore: sqlite, commit: 1}, primary, "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	require.Error(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("late-insert", at, "processing", "the question")}))
	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "late-insert", Status: "success",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
	}}))
	waitForOffload(t, sqlite, "late-insert")

	require.NoError(t, hybrid.CreateIfNotExists(ctx, chatEntry("late-insert", at, "processing", "the question")))
	require.NoError(t, hybrid.Close(ctx))

	stored, err := primary.Get(ctx, objectKey("test", "logs", at, "late-insert", jsonObjectExt))
	require.NoError(t, err)
	assert.Contains(t, string(stored), "the answer", "the completion's content is kept")
	assert.Contains(t, string(stored), "the question", "the insert's content is added")
	copied := routeCopy(t, chat, "chat", at, "late-insert", func(map[string]string) bool { return true })
	assert.Equal(t, "success", copied["status"], "the saved row's status, not the retried insert's")
	assert.Contains(t, copied["output_message"], "the answer")
	assert.Contains(t, copied["input_history"], "the question")
}

// failingPutObjectStore refuses every write.
type failingPutObjectStore struct{ objectstore.ObjectStore }

func (failingPutObjectStore) Put(context.Context, string, []byte, map[string]string) error {
	return errors.New("put refused")
}

// TestHybridRoutes_DiscardedUploadCountsRouteDrop checks that an upload
// discarded before its copy reaches the routes is counted on each route the
// log matches, and on no other: the copy rides on the upload, so losing one
// loses the other.
func TestHybridRoutes_DiscardedUploadCountsRouteDrop(t *testing.T) {
	routes := map[string]ObjectStorageRouteMatch{
		"chat":       {RequestTypes: []string{"chat.completion"}},
		"flagged":    {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
		"rate-limit": {StatusCodes: []int{429}},
	}
	dropped := func(h *HybridLogStore) map[string]int64 {
		out := map[string]int64{}
		for _, s := range h.ObjectStorageRouteStats() {
			out[s.Name] = s.Dropped
		}
		return out
	}
	// A blocked chat log matches chat and flagged, not rate-limit.
	blocked := func(id string) *Log { return inputBlock(chatEntry(id, time.Now().UTC(), "error", "q")) }
	want := map[string]int64{"chat": 1, "flagged": 1, "rate-limit": 0}

	t.Run("byte budget reached", func(t *testing.T) {
		hybrid, _, _, _ := newTestHybridWithRoutes(t, nil, routes)
		hybrid.pendingBytes.Store(defaultMaxUploadQueueBytes)
		require.NoError(t, hybrid.Create(context.Background(), blocked("over-budget")))
		hybrid.pendingBytes.Store(0)
		assert.Equal(t, want, dropped(hybrid))
		assert.EqualValues(t, 1, hybrid.DroppedUploads())
	})
	t.Run("queue full", func(t *testing.T) {
		hybrid, inner, _, _ := newTestHybridWithRoutes(t, nil, routes)
		release := make(chan struct{})
		hybrid.objects = &gatedPutObjectStore{ObjectStore: hybrid.objects, release: release}
		shard := hybrid.uploadShard("same-shard")
		t.Cleanup(func() {
			// Empty the queue before the worker is let go, so shutdown has one upload to finish.
			for len(shard) > 0 {
				work := <-shard
				hybrid.pendingBytes.Add(-int64(len(work.payload)) - work.routeBytes)
			}
			close(release)
		})
		row := blocked("same-shard")
		require.NoError(t, inner.Create(context.Background(), row))
		// One upload is held in the worker and the shard's queue is filled behind it.
		queued := cap(shard) + 1
		for i := 0; i < queued+1; i++ {
			hybrid.submitUpload(&uploadWork{logID: "same-shard", timestamp: row.Timestamp, key: hybrid.logKey(row.Timestamp, "same-shard"), kind: uploadKindLog, payload: []byte(`{"input_history":"q"}`), routeRow: row})
			if i == 0 {
				require.Eventually(t, func() bool { return len(shard) == 0 }, 5*time.Second, time.Millisecond, "the worker takes the first upload")
			}
		}
		assert.Equal(t, want, dropped(hybrid))
		assert.EqualValues(t, 1, hybrid.DroppedUploads())
	})
	t.Run("store closed", func(t *testing.T) {
		hybrid, _, _, _ := newTestHybridWithRoutes(t, nil, routes)
		// Close can land between a row's insert and its upload being queued:
		// the row is saved, and the upload finds the store closed.
		hybrid.closed.Store(true)
		require.NoError(t, hybrid.Create(context.Background(), blocked("closed-mid-write")))
		hybrid.closed.Store(false)
		assert.Equal(t, want, dropped(hybrid))
	})
	t.Run("primary write fails", func(t *testing.T) {
		hybrid, _, _, _ := newTestHybridWithRoutes(t, nil, routes)
		ctx := context.Background()
		hybrid.objects = failingPutObjectStore{hybrid.objects}
		require.NoError(t, hybrid.Create(ctx, blocked("put-refused")))
		require.NoError(t, hybrid.Close(ctx))
		assert.Equal(t, want, dropped(hybrid))
		assert.EqualValues(t, 1, hybrid.DroppedUploads())
	})
	t.Run("a hidden log is matched on what its payload holds", func(t *testing.T) {
		hybrid, _, _, _ := newTestHybridWithRoutes(t, nil, routes)
		hybrid.pendingBytes.Store(defaultMaxUploadQueueBytes)
		hidden := blocked("hidden-over-budget")
		hidden.ContentHidden = true
		require.NoError(t, hybrid.Create(context.Background(), hidden))
		hybrid.pendingBytes.Store(0)
		assert.Equal(t, want, dropped(hybrid), "the row of a hidden log has no guardrail metadata; the payload does")
	})
	t.Run("a delivered copy is not counted when only the row's flag is lost", func(t *testing.T) {
		hybrid, _, _, stores := newTestHybridWithRoutes(t, nil, routes)
		ctx := context.Background()
		at := time.Now().UTC()
		hybrid.inner = flipFailingInner{hybrid.inner}
		hybrid.marker = nil
		require.NoError(t, hybrid.Create(ctx, inputBlock(chatEntry("flag-lost", at, "error", "q"))))
		routeCopy(t, stores["chat"], "chat", at, "flag-lost", func(map[string]string) bool { return true })
		require.Eventually(t, func() bool { return hybrid.DroppedUploads() == 1 }, 10*time.Second, 20*time.Millisecond, "the lost flag is counted as a dropped upload")
		assert.Equal(t, map[string]int64{"chat": 0, "flagged": 0, "rate-limit": 0}, dropped(hybrid))
	})
}

// TestEveryUploadDropGoesThroughTheRouteCount walks hybrid.go: a function
// that counts a dropped upload on its own, past the helpers that also count
// the routes, must be listed here with the reason no route copy is lost.
func TestEveryUploadDropGoesThroughTheRouteCount(t *testing.T) {
	allowed := map[string]string{
		"dropLogUpload":  "the helper: it counts the routes",
		"dropMarks":      "the object and its copy are written; only the row's has_object flag is lost",
		"UpdateRelayLog": "relay logs have no routes",
	}
	file, err := parser.ParseFile(token.NewFileSet(), "hybrid.go", nil, 0)
	require.NoError(t, err)
	found := map[string]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			add, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || add.Sel.Name != "Add" {
				return true
			}
			if counter, ok := add.X.(*ast.SelectorExpr); ok && counter.Sel.Name == "droppedUploads" {
				found[fn.Name.Name] = true
			}
			return true
		})
	}
	require.True(t, found["dropLogUpload"], "the helper counts dropped uploads")
	for name := range found {
		assert.Contains(t, allowed, name, "%s counts a dropped upload without counting its routes: call dropUpload or dropLogUpload, or list it here with the reason", name)
	}
	for name := range allowed {
		assert.True(t, found[name], "%s no longer counts a dropped upload: remove it from the list", name)
	}
}

// TestHybridRoutes_FailedLookupLeavesNoRecoveryState checks an insert whose
// existence lookup and write both fail: whether the log had a row is unknown,
// so its next retry is not taken for the first copy of a partly committed
// row, and a log copied earlier keeps that copy.
func TestHybridRoutes_FailedLookupLeavesNoRecoveryState(t *testing.T) {
	for name, create := range map[string]func(*HybridLogStore, *Log) error{
		"single": func(h *HybridLogStore, l *Log) error { return h.CreateIfNotExists(context.Background(), l) },
		"batch": func(h *HybridLogStore, l *Log) error {
			return h.BatchCreateIfNotExists(context.Background(), []*Log{l})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
			require.NoError(t, err)
			inner := &partialBatchInner{LogStore: sqlite}
			inner.failed.Store(true) // batch inserts go straight through
			hybrid := newHybridLogStore(inner, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
			chat := objectstore.NewInMemoryObjectStore()
			hybrid.mirror = newObjectMirror([]*mirrorRoute{
				testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
			}, hybridTestLogger{})
			t.Cleanup(func() {
				if !hybrid.closed.Load() {
					_ = hybrid.Close(context.Background())
				}
			})
			at := time.Now().UTC()
			require.NoError(t, hybrid.Create(ctx, chatEntry("saved", at, "success", "saved question")))
			routeCopy(t, chat, "chat", at, "saved", func(map[string]string) bool { return true })

			// A cancelled request context fails the lookup and the write alike.
			inner.failFind.Store(1)
			inner.failSingle.Store(1)
			inner.failed.Store(false)
			inner.commit = 0
			require.Error(t, create(hybrid, chatEntry("saved", at, "success", "stale retry")))
			require.NoError(t, create(hybrid, chatEntry("saved", at, "success", "stale retry")))
			require.NoError(t, hybrid.Close(ctx))

			copied := routeCopy(t, chat, "chat", at, "saved", func(map[string]string) bool { return true })
			assert.Contains(t, copied["input_history"], "saved question", "the stale retry did not replace the copy")
		})
	}
}

// TestHybridRoutes_FailedSingleRetryStillCopiesPartlyCommittedRow checks the
// retry of a row a failed batch saved, when that retry fails too: the row is
// copied by the retry that succeeds. A log saved before the batch is still
// not copied again, however many of its retries fail.
func TestHybridRoutes_FailedSingleRetryStillCopiesPartlyCommittedRow(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	inner := &partialBatchInner{LogStore: sqlite, commit: 2}
	hybrid := newHybridLogStore(inner, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	require.NoError(t, hybrid.Create(ctx, chatEntry("saved-earlier", at, "success", "saved question")))
	require.Error(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{
		chatEntry("committed", at, "success", "committed question"),
		chatEntry("saved-earlier", at, "success", "stale retry"),
	}), "the batch fails after its rows are saved")

	for _, id := range []string{"committed", "saved-earlier"} {
		inner.failSingle.Store(1)
		require.Error(t, hybrid.CreateIfNotExists(ctx, chatEntry(id, at, "success", "retry of "+id)), "the first retry fails")
		require.NoError(t, hybrid.CreateIfNotExists(ctx, chatEntry(id, at, "success", "retry of "+id)))
	}
	require.NoError(t, hybrid.Close(ctx))

	require.Equal(t, 2, chat.Len(), "the row the failed batch saved is copied once a retry succeeds")
	copied := func(id string) string {
		return routeCopy(t, chat, "chat", at, id, func(map[string]string) bool { return true })["input_history"]
	}
	assert.Contains(t, copied("committed"), "retry of committed")
	assert.Contains(t, copied("saved-earlier"), "saved question", "a log saved before the batch is not copied again")
}

// TestHybridRoutes_IgnoredCreateKeepsCopy checks that a retried insert the
// store ignores, because the log already exists, does not replace the copy
// of the saved log with the stale incoming one.
func TestHybridRoutes_IgnoredCreateKeepsCopy(t *testing.T) {
	for name, create := range map[string]func(*HybridLogStore, *Log) error{
		"single": func(h *HybridLogStore, l *Log) error { return h.CreateIfNotExists(context.Background(), l) },
		"batch": func(h *HybridLogStore, l *Log) error {
			return h.BatchCreateIfNotExists(context.Background(), []*Log{l})
		},
	} {
		t.Run(name, func(t *testing.T) {
			hybrid, inner, primary, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
				"chat": {RequestTypes: []string{"chat.completion"}},
			})
			ctx := context.Background()
			at := time.Now().UTC()

			require.NoError(t, create(hybrid, chatEntry("dup", at, "processing", "q")))
			waitForOffload(t, inner, "dup")
			output := "the answer"
			require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
				ID: "dup", Status: "success",
				OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
			}}))
			routeCopy(t, stores["chat"], "chat", at, "dup", func(p map[string]string) bool { return p["status"] == "success" })

			require.NoError(t, create(hybrid, chatEntry("dup", at, "processing", "q")))
			// The ignored retry must not become the row's object either: this
			// update copies whatever the primary store holds.
			require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "dup", Status: "success", Model: "gpt-4o-mini"}}))
			hybrid.Close(ctx)

			copied := routeCopy(t, stores["chat"], "chat", at, "dup", func(map[string]string) bool { return true })
			assert.Equal(t, "success", copied["status"], "the ignored retry did not replace the copy")
			assert.Equal(t, "gpt-4o-mini", copied["model"], "the last update is copied")
			assert.Contains(t, copied["output_message"], "the answer")
			stored, err := primary.Get(ctx, objectKey("test", "logs", at, "dup", jsonObjectExt))
			require.NoError(t, err)
			assert.Contains(t, string(stored), "the answer", "the ignored retry did not replace the stored object")
		})
	}
}

// TestHybridRoutes_CopyKeepsRowStatus checks that the copy carries the row's
// current status, not the one the stored object was last written with: a
// status-only update refreshes the copy without rewriting the object, so the
// object's status can lag the row.
func TestHybridRoutes_CopyKeepsRowStatus(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.Create(ctx, chatEntry("lagging", at, "processing", "q")))
	waitForOffload(t, inner, "lagging")
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "lagging", Status: "error"}}))
	routeCopy(t, stores["chat"], "chat", at, "lagging", func(p map[string]string) bool { return p["status"] == "error" })

	output := "the answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID:                  "lagging",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
	}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "lagging", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "the answer", "the object restores offloaded content")
	assert.Contains(t, copied["input_history"], `"q"`)
	assert.Equal(t, "error", copied["status"], "the row's status wins over the object's older one")
}

// TestHybridRoutes_RepeatedIDInBatchCopiesFirst checks that an id repeated in
// one batch, which the store inserts once, is copied once: the entry the
// store ignored does not replace the copy of the saved one.
func TestHybridRoutes_RepeatedIDInBatchCopiesFirst(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{
		chatEntry("twice", at, "processing", "saved question"),
		chatEntry("twice", at, "processing", "ignored question"),
	}))
	waitForOffload(t, inner, "twice")
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "twice", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "saved question")
	assert.NotContains(t, copied["input_history"], "ignored question", "the entry the store ignored is not copied")
}

// TestHybridRoutes_SerializedGuardrailUpdateIsMatched checks an update that
// sets only the serialized guardrail_debug column: routes match the new value,
// not the parsed one the saved row was read with.
func TestHybridRoutes_SerializedGuardrailUpdateIsMatched(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"blocked": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	detected := chatEntry("escalated", at, "success", "q")
	detected.GuardrailDebugParsed = &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{
		{Phase: "output", RuleName: "toxicity", GuardrailProvider: "azure", Action: schemas.GuardrailDetectionActionDetect},
	}}
	require.NoError(t, hybrid.Create(ctx, detected))
	waitForOffload(t, inner, "escalated")

	blocked, err := sonic.MarshalString(&schemas.BifrostGuardrailMetadata{Interventions: []schemas.BifrostGuardrailIntervention{
		{Phase: "output", RuleName: "toxicity", GuardrailProvider: "azure", Reason: "blocked on review"},
	}})
	require.NoError(t, err)
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "escalated", Status: "error", GuardrailDebug: blocked}}))
	hybrid.Close(ctx)

	require.Equal(t, 1, stores["blocked"].Len(), "the block the update saved reaches the blocked route")
	copied := routeCopy(t, stores["blocked"], "blocked", at, "escalated", func(map[string]string) bool { return true })
	assert.Contains(t, copied["guardrail_debug"], "blocked on review")
}

// TestHybridRoutes_ExcludedFieldKeepsRowValue checks a field excluded from
// offload: the row holds its current value, so an object written before the
// exclusion does not put its older value in the copy.
func TestHybridRoutes_ExcludedFieldKeepsRowValue(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	entry := chatEntry("retuned", at, "processing", "q")
	entry.ParamsParsed = map[string]any{"temperature": 0.2}
	require.NoError(t, hybrid.Create(ctx, entry))
	waitForOffload(t, inner, "retuned")

	// params becomes DB-resident; the stored object still holds 0.2.
	hybrid.excludedPayloadFields = map[string]struct{}{"params": {}}
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "retuned", Status: "success",
		ParamsParsed:        map[string]any{"temperature": 0.9},
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("the answer")}},
	}}))
	row, err := inner.FindByID(ctx, "retuned")
	require.NoError(t, err)
	require.Contains(t, row.Params, "0.9", "the row holds the current value")
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "retuned", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "the answer")
	assert.Contains(t, copied["params"], "0.9", "the row's value of an excluded field wins over the object's")
	assert.NotContains(t, copied["params"], "0.2")
}

// TestHybridRoutes_UpdateCopyFollowsDatabaseColumnRules checks the two
// columns a database update does not treat as "non-zero wins": content_hidden
// is always written, and content_summary is kept unless a realtime correction
// replaces it. The route copy of an updated log must say what the row says.
func TestHybridRoutes_UpdateCopyFollowsDatabaseColumnRules(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC()
	answer := func(text string) *schemas.ChatMessage {
		return &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}
	}
	setup := func(t *testing.T, requestType string) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
		hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
			"all": {RequestTypes: []string{requestType}},
		})
		return hybrid, inner, stores["all"]
	}

	t.Run("a hidden log made visible is copied as visible", func(t *testing.T) {
		hybrid, inner, route := setup(t, "chat.completion")
		saved := chatEntry("was-hidden", at, "processing", "hidden question")
		saved.ContentHidden = true
		require.NoError(t, hybrid.Create(ctx, saved))
		waitForOffload(t, inner, "was-hidden")

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "was-hidden", Status: "success", OutputMessageParsed: answer("the answer")}}))
		row, err := inner.FindByID(ctx, "was-hidden")
		require.NoError(t, err)
		require.False(t, row.ContentHidden, "the update cleared the hidden flag in the database")
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "was-hidden", func(map[string]string) bool { return true })
		assert.Equal(t, "success", copied["status"])
		assert.Equal(t, "false", copied["content_hidden"], "the copy states the visibility the database holds")
	})
	t.Run("a log updated while hidden stays hidden in the copy", func(t *testing.T) {
		hybrid, inner, route := setup(t, "chat.completion")
		saved := chatEntry("stays-hidden", at, "processing", "hidden question")
		saved.ContentHidden = true
		require.NoError(t, hybrid.Create(ctx, saved))
		waitForOffload(t, inner, "stays-hidden")

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "stays-hidden", Status: "success", ContentHidden: true, OutputMessageParsed: answer("the answer")}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "stays-hidden", func(map[string]string) bool { return true })
		assert.Equal(t, "success", copied["status"])
		assert.Equal(t, "true", copied["content_hidden"])
	})
	t.Run("an output-only update keeps the saved summary", func(t *testing.T) {
		hybrid, inner, route := setup(t, "chat.completion")
		require.NoError(t, hybrid.Create(ctx, chatEntry("summarised", at, "processing", "the question")))
		waitForOffload(t, inner, "summarised")

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "summarised", Status: "success", OutputMessageParsed: answer("the answer")}}))
		row, err := inner.FindByID(ctx, "summarised")
		require.NoError(t, err)
		require.Contains(t, row.ContentSummary, "the question", "the database keeps the input summary")
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "summarised", func(map[string]string) bool { return true })
		assert.Contains(t, copied["output_message"], "the answer")
		assert.Equal(t, row.ContentSummary, copied["content_summary"], "the copy's summary is the row's")
	})
	t.Run("a realtime correction's summary reaches the copy", func(t *testing.T) {
		hybrid, inner, route := setup(t, "realtime.turn")
		spoken := func(text string) schemas.ChatMessage {
			return schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}
		}
		require.NoError(t, hybrid.Create(ctx, &Log{
			ID: "audio", Timestamp: at, Object: "realtime.turn", Provider: "openai", Model: "gpt-realtime", Status: "success",
			InputHistoryParsed: []schemas.ChatMessage{spoken("missing")}, OutputMessageParsed: answer("the answer"),
		}))
		waitForOffload(t, inner, "audio")

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
			ID: "audio", InputHistoryParsed: []schemas.ChatMessage{spoken("corrected words")},
			RealtimeInputCorrection: &RealtimeInputCorrection{Index: 0, ItemID: "item", Transcript: "corrected words", Summary: "corrected words"},
		}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "audio", func(map[string]string) bool { return true })
		assert.Contains(t, copied["input_history"], "corrected words")
		assert.Contains(t, copied["content_summary"], "corrected words", "the corrected summary is in the copy")
		assert.NotContains(t, copied["content_summary"], "missing")
	})
}

// TestHybridRoutes_RouteRowCountsTowardUploadBudget checks that the row an
// upload keeps for its routes is charged to the in-flight byte budget while
// the upload is queued, and released with it.
func TestHybridRoutes_RouteRowCountsTowardUploadBudget(t *testing.T) {
	ctx := context.Background()
	inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	primary := &putHookObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
	// input_history stays in the DB row, so the route row carries it and the payload does not.
	hybrid := newHybridLogStore(inner, primary, "test", hybridTestLogger{}, []string{"input_history"}, nil)
	routeStore := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, routeStore, ""),
	}, hybridTestLogger{})
	// The test closes the store itself to check the charge is released; Close is not idempotent.
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	var inFlight atomic.Int64
	// submitUpload queues the work before it adds the charge, so the worker is
	// held until Create has returned.
	charged := make(chan struct{})
	primary.beforePut = func() {
		<-charged
		inFlight.Store(hybrid.pendingBytes.Load())
	}

	at := time.Now().UTC()
	input := strings.Repeat("x", 64<<10)
	entry := chatEntry("large", at, "success", input)
	entry.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("ok")}}
	err = hybrid.Create(ctx, entry)
	close(charged) // before the assert, so a failed Create cannot leave the worker blocked
	require.NoError(t, err)
	waitForOffload(t, inner, "large")
	require.NoError(t, hybrid.Close(ctx))

	assert.GreaterOrEqual(t, inFlight.Load(), int64(len(input)), "the queued upload is charged for the row it keeps for routes")
	assert.Zero(t, hybrid.pendingBytes.Load(), "the charge is released when the upload is processed")
	assert.Equal(t, 1, routeStore.Len())
}

// TestNewLogStoreRejectsRouteOverPrimaryStore checks that a route writing to
// the primary store's own bucket and prefix fails startup: both would use the
// same object keys, and a route copy could replace a newer primary object.
func TestNewLogStoreRejectsRouteOverPrimaryStore(t *testing.T) {
	s3 := func(bucket, prefix string) *objectstore.Config {
		return &objectstore.Config{Type: objectstore.StoreTypeS3, Bucket: *schemas.NewSecretVar(bucket), Prefix: prefix}
	}
	route := func(cfg *objectstore.Config) []ObjectStorageRoute {
		return []ObjectStorageRoute{{Name: "blocked", Match: ObjectStorageRouteMatch{GuardrailOutcomes: []string{GuardrailOutcomeBlocked}}, ObjectStorage: cfg}}
	}
	endpoint := func(cfg *objectstore.Config, url string) *objectstore.Config {
		cfg.Endpoint = schemas.NewSecretVar(url)
		return cfg
	}
	azure := func(container string) *objectstore.Config {
		return &objectstore.Config{Type: objectstore.StoreTypeAzure, Bucket: *schemas.NewSecretVar(container)}
	}
	gcs := func(bucket string) *objectstore.Config {
		return &objectstore.Config{Type: objectstore.StoreTypeGCS, Bucket: *schemas.NewSecretVar(bucket)}
	}
	// account builds an Azure config authenticated by a connection string, which is what names the account.
	account := func(cfg *objectstore.Config, name, key string) *objectstore.Config {
		cfg.ConnectionString = schemas.NewSecretVar("DefaultEndpointsProtocol=https;AccountName=" + name + ";AccountKey=" + base64.StdEncoding.EncodeToString([]byte(key)) + ";EndpointSuffix=core.windows.net")
		return cfg
	}

	t.Run("fails startup before any store is opened", func(t *testing.T) {
		cfg := &Config{
			Enabled:             true,
			Type:                LogStoreTypeSQLite,
			Config:              &SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
			ObjectStorage:       s3("logs", ""),
			ObjectStorageRoutes: route(s3("logs", "")),
		}
		_, err := NewLogStore(context.Background(), cfg, hybridTestLogger{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `object storage route "blocked"`)
		assert.Contains(t, err.Error(), "same bucket and prefix as object_storage")
	})

	t.Run("a route over a peer's store fails startup", func(t *testing.T) {
		withID := func(cfg *objectstore.Config, id string) *objectstore.Config {
			cfg.ID = id
			return cfg
		}
		peers := []*objectstore.Config{nil, withID(s3("logs-b", "node-b"), "b")}
		cfg := &Config{
			Enabled:             true,
			Type:                LogStoreTypeSQLite,
			Config:              &SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
			ObjectStorage:       withID(s3("logs-a", ""), "a"),
			ObjectStoragePeers:  peers[1:],
			ObjectStorageRoutes: route(s3("logs-b", "node-b")),
		}
		_, err := NewLogStore(context.Background(), cfg, hybridTestLogger{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `object storage route "blocked"`)
		assert.Contains(t, err.Error(), `same bucket and prefix as object_storage_peers store "b"`)

		// A missing peer entry is reported by peer validation, not here.
		require.Error(t, validateRouteDestinations(s3("logs-a", ""), peers, route(s3("logs-b", "node-b"))))
		assert.NoError(t, validateRouteDestinations(s3("logs-a", ""), peers, route(s3("logs-b", "copies"))), "a route with its own prefix in a peer's bucket is allowed")
		assert.NoError(t, validateRouteDestinations(s3("logs-a", ""), peers, route(s3("logs-c", "node-b"))))
	})

	cases := []struct {
		name     string
		primary  *objectstore.Config
		route    *objectstore.Config
		overlaps bool
	}{
		{"same bucket, both on the default prefix", s3("logs", ""), s3("logs", ""), true},
		{"default prefix spelled out", s3("logs", ""), s3("logs", "bifrost"), true},
		{"prefix with other slashes, so other keys", s3("logs", "audit"), s3("logs", "/audit/"), false},
		{"prefix with a trailing slash, so other keys", s3("logs", "audit"), s3("logs", "audit/"), false},
		{"s3, padded bucket name is another bucket", s3("logs", ""), s3(" logs ", ""), false},
		{"gcs, same bucket", gcs("logs"), gcs("logs"), true},
		{"gcs, an endpoint the store never reads", gcs("logs"), endpoint(gcs("logs"), "https://storage.googleapis.com"), true},
		{"gcs, two endpoints the store never reads", endpoint(gcs("logs"), "https://a.example"), endpoint(gcs("logs"), "https://b.example"), true},
		{"gcs, other bucket", gcs("logs"), endpoint(gcs("audit"), "https://storage.googleapis.com"), false},
		{"other format, same keys but for the extension", s3("logs", ""), &objectstore.Config{Type: objectstore.StoreTypeS3, Bucket: *schemas.NewSecretVar("logs"), Format: objectstore.FormatParquet}, true},
		{"same bucket, own prefix", s3("logs", ""), s3("logs", "blocked"), false},
		{"other bucket", s3("logs", ""), s3("audit", ""), false},
		{"other store type", s3("logs", ""), &objectstore.Config{Type: objectstore.StoreTypeGCS, Bucket: *schemas.NewSecretVar("logs")}, false},
		{"same bucket name on another endpoint", endpoint(s3("logs", ""), "https://a.example"), endpoint(s3("logs", ""), "https://b.example"), false},
		{"same endpoint in another spelling", endpoint(s3("logs", ""), "https://minio.example"), endpoint(s3("logs", ""), "HTTPS://MinIO.example:443/"), true},
		{"same host on another port", endpoint(s3("logs", ""), "https://minio.example"), endpoint(s3("logs", ""), "https://minio.example:9000"), false},
		{"azure, same container name in another account", account(azure("logs"), "primaryacct", "one"), account(azure("logs"), "auditacct", "two"), false},
		{"azure, same account with another key", account(azure("logs"), "primaryacct", "one"), account(azure("logs"), "primaryacct", "two"), true},
		{"azure, same account named by connection string and by endpoint", account(azure("logs"), "primaryacct", "one"), endpoint(azure("logs"), "https://primaryacct.blob.core.windows.net"), true},
		{"azure, another account named by endpoint", account(azure("logs"), "primaryacct", "one"), endpoint(azure("logs"), "https://auditacct.blob.core.windows.net"), false},
		{"s3, default endpoint omitted and spelled out", s3("logs", ""), endpoint(s3("logs", ""), "https://s3.amazonaws.com"), true},
		{"s3, default endpoint omitted and spelled out with a region", s3("logs", ""), endpoint(s3("logs", ""), "https://s3.us-east-1.amazonaws.com"), true},
		{"s3, two AWS regional endpoints, one bucket namespace", endpoint(s3("logs", ""), "https://s3.us-east-1.amazonaws.com"), endpoint(s3("logs", ""), "https://s3.dualstack.eu-west-1.amazonaws.com"), true},
		{"s3, AWS and a custom endpoint", s3("logs", ""), endpoint(s3("logs", ""), "https://minio.example"), false},
		{"s3, a custom host that only contains the AWS name", s3("logs", ""), endpoint(s3("logs", ""), "https://s3.amazonaws.com.minio.example"), false},
		{"s3, an S3-compatible service on an EC2 hostname", s3("logs", ""), endpoint(s3("logs", ""), "https://ec2-203-0-113-25.compute-1.amazonaws.com:9000"), false},
		{"s3, another AWS service's hostname", s3("logs", ""), endpoint(s3("logs", ""), "https://logs.us-east-1.amazonaws.com"), false},
		{"s3, AWS FIPS endpoint", s3("logs", ""), endpoint(s3("logs", ""), "https://s3-fips.us-gov-west-1.amazonaws.com"), true},
		{"s3, AWS VPC endpoint", s3("logs", ""), endpoint(s3("logs", ""), "https://bucket.vpce-0a1b2c3d-4e5f.s3.us-east-1.vpce.amazonaws.com"), true},
		{"s3, AWS China endpoint", s3("logs", ""), endpoint(s3("logs", ""), "https://s3.cn-north-1.amazonaws.com.cn"), true},
		{"azure, same container with a padded name", account(azure("logs"), "primaryacct", "one"), account(azure(" logs "), "primaryacct", "one"), true},
		{"azure, another container with a padded name", account(azure("logs"), "primaryacct", "one"), account(azure(" audit "), "primaryacct", "one"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRouteDestinations(tc.primary, nil, route(tc.route))
			if tc.overlaps {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestHybridRoutes_ExistingLookupCoversLargeBatches checks that the lookup of
// already saved logs is not cut off at the store's query limit: a saved log it
// missed would be copied again from the ignored insert.
func TestHybridRoutes_ExistingLookupCoversLargeBatches(t *testing.T) {
	hybrid, inner, _, _ := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	entries := make([]*Log, defaultMaxQueryLimit+25)
	for i := range entries {
		entries[i] = &Log{ID: fmt.Sprintf("bulk-%05d", i), Timestamp: at, CreatedAt: at, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "success"}
	}
	for start := 0; start < len(entries); start += 500 {
		require.NoError(t, inner.BatchCreateIfNotExists(ctx, entries[start:min(start+500, len(entries))]))
	}

	existing := hybrid.existingRouteMatches(ctx, entries)
	assert.Len(t, existing, len(entries), "every saved log is found, past the query limit")
}

// TestHybridRoutes_HiddenContentIsMirrored checks a content-hidden row: it
// matches on guardrail metadata that only the object holds, is copied with
// its content, and its DB row stays content-free.
func TestHybridRoutes_HiddenContentIsMirrored(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"flagged": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}, GuardrailPhases: []string{"input"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	entry := inputBlock(chatEntry("hidden", at, "error", "sensitive question"))
	entry.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, entry))
	waitForOffload(t, inner, "hidden")

	copied := routeCopy(t, stores["flagged"], "flagged", at, "hidden", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "sensitive question")
	assert.Contains(t, copied["guardrail_debug"], "bedrock")

	row, err := inner.FindByID(ctx, "hidden")
	require.NoError(t, err)
	assert.Empty(t, row.InputHistory)
	assert.Empty(t, row.GuardrailDebug)
}

// TestHybridRoutes_LogMatchingSeveralRoutes checks that every matching route
// receives its own copy.
func TestHybridRoutes_LogMatchingSeveralRoutes(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"flagged":     {GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
		"bad-request": {StatusCodes: []int{400}},
		"rate-limit":  {StatusCodes: []int{429}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.Create(ctx, inputBlock(chatEntry("multi", at, "error", "q"))))
	waitForOffload(t, inner, "multi")
	routeCopy(t, stores["flagged"], "flagged", at, "multi", func(map[string]string) bool { return true })
	routeCopy(t, stores["bad-request"], "bad-request", at, "multi", func(map[string]string) bool { return true })
	hybrid.Close(ctx)
	assert.Zero(t, stores["rate-limit"].Len())
	stats := map[string]ObjectStorageRouteStats{}
	for _, s := range hybrid.ObjectStorageRouteStats() {
		stats[s.Name] = s
	}
	require.Len(t, stats, 3, "every configured route is reported, idle ones included")
	require.Contains(t, stats, "rate-limit")
	assert.EqualValues(t, 1, stats["flagged"].Written)
	assert.EqualValues(t, 1, stats["bad-request"].Written)
	assert.Zero(t, stats["rate-limit"].Written)
}

// TestNewLogStoreRoutesRequireObjectStorage checks that routes without a
// primary object store are rejected rather than silently ignored.
func TestNewLogStoreRoutesRequireObjectStorage(t *testing.T) {
	cfg := &Config{
		Enabled: true,
		Type:    LogStoreTypeSQLite,
		Config:  &SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
		ObjectStorageRoutes: []ObjectStorageRoute{{
			Name:          "flagged",
			Match:         ObjectStorageRouteMatch{GuardrailOutcomes: []string{GuardrailOutcomeBlocked}},
			ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeS3, Bucket: *schemas.NewSecretVar("b")},
		}},
	}
	_, err := NewLogStore(context.Background(), cfg, hybridTestLogger{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "require object_storage")
}

// TestHybridRoutes_ExcludedRequestTypeIsMirrored checks that a request type
// kept whole in the DB is still copied to a matching route, both when it is
// created matching and when an update makes it match.
func TestHybridRoutes_ExcludedRequestTypeIsMirrored(t *testing.T) {
	hybrid, inner, primary, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"flagged": {GuardrailOutcomes: []string{GuardrailOutcomeBlocked, GuardrailOutcomeDetected}},
	})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.Create(ctx, inputBlock(chatEntry("excluded-blocked", at, "error", "blocked question"))))
	copied := routeCopy(t, stores["flagged"], "flagged", at, "excluded-blocked", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "blocked question")
	assert.Contains(t, copied["guardrail_debug"], "bedrock")

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("excluded-late", at, "processing", "late question")}))
	output := "flagged answer"
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "excluded-late", Status: "success",
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
		GuardrailDebugParsed: &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{
			{Phase: "output", RuleName: "toxicity", GuardrailProvider: "azure", Action: schemas.GuardrailDetectionActionDetect},
		}},
	}}))
	copied = routeCopy(t, stores["flagged"], "flagged", at, "excluded-late", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "late question", "the stored row's input is in the copy")
	assert.Contains(t, copied["output_message"], output)
	assert.Equal(t, "success", copied["status"])

	row, err := inner.FindByID(ctx, "excluded-late")
	require.NoError(t, err)
	assert.Contains(t, row.OutputMessage, output, "the excluded row stays whole in the DB")
	hybrid.Close(ctx)
	assert.Zero(t, primary.Len(), "excluded rows are still never offloaded")
}

// excludedChatRoutes builds a store that keeps chat logs whole in the DB and
// copies every chat log to the "chat" route.
func excludedChatRoutes(t *testing.T) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
	t.Helper()
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	return hybrid, inner, stores["chat"]
}

// assistantMessage returns an assistant message with the given text.
func assistantMessage(text string) *schemas.ChatMessage {
	return &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
}

// TestHybridRoutes_ExcludedRowSavedHiddenIsCopiedWhole checks an excluded row
// saved hidden, so its input was offloaded, that a later update makes visible:
// the copy still carries the input, read back from the stored object.
func TestHybridRoutes_ExcludedRowSavedHiddenIsCopiedWhole(t *testing.T) {
	hybrid, inner, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	saved := chatEntry("was-hidden", at, "processing", "hidden question")
	saved.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, saved))
	waitForOffload(t, inner, "was-hidden")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "was-hidden", Status: "success", OutputMessageParsed: assistantMessage("visible answer")}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "was-hidden", func(map[string]string) bool { return true })
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["output_message"], "visible answer")
	assert.Contains(t, copied["input_history"], "hidden question", "the offloaded input is in the copy")
}

// TestHybridRoutes_ExcludedUpdateLastSerializedValueWins checks two updates of
// one excluded row in a batch, the first with a parsed output and the second
// with only the serialized column: the copy holds the second, as the DB does.
func TestHybridRoutes_ExcludedUpdateLastSerializedValueWins(t *testing.T) {
	hybrid, inner, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("reparsed", at, "processing", "q")}))
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "reparsed", OutputMessageParsed: assistantMessage("first answer")},
		{ID: "reparsed", Status: "success", OutputMessage: `{"role":"assistant","content":"second answer"}`},
	}))
	row, err := inner.FindByID(ctx, "reparsed")
	require.NoError(t, err)
	require.Contains(t, row.OutputMessage, "second answer", "the DB applies the later value")
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "reparsed", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "second answer")
	assert.NotContains(t, copied["output_message"], "first answer", "the earlier parsed value is not serialized over the later one")
}

// TestHybridRoutes_ExcludedVisibleUpdateAfterHiddenInBatch checks a hidden
// update followed by a visible one for the same excluded row in one batch:
// the copy of the visible update lands last.
func TestHybridRoutes_ExcludedVisibleUpdateAfterHiddenInBatch(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("flipped", at, "processing", "q")}))
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "flipped", ContentHidden: true, OutputMessageParsed: assistantMessage("hidden answer")},
		{ID: "flipped", Status: "success", OutputMessageParsed: assistantMessage("visible answer")},
	}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "flipped", func(map[string]string) bool { return true })
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["output_message"], "visible answer", "the later visible update is the final copy")
	assert.Contains(t, copied["input_history"], `"q"`)
}

// TestHybridRoutes_ExcludedHiddenUpdateAfterVisibleInBatch checks an excluded
// row saved hidden that gets a visible update and then a hidden one in one
// batch: the copy holds the later answer, not the earlier one laid over it.
func TestHybridRoutes_ExcludedHiddenUpdateAfterVisibleInBatch(t *testing.T) {
	hybrid, inner, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	saved := chatEntry("ends-hidden", at, "processing", "hidden question")
	saved.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, saved))
	waitForOffload(t, inner, "ends-hidden")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "ends-hidden", Status: "success", OutputMessageParsed: assistantMessage("earlier answer")},
		{ID: "ends-hidden", ContentHidden: true, OutputMessageParsed: assistantMessage("final answer")},
	}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "ends-hidden", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "final answer", "the last update of the batch is the final copy")
	assert.NotContains(t, copied["output_message"], "earlier answer")
	assert.Contains(t, copied["input_history"], "hidden question")
	assert.Equal(t, "success", copied["status"])
}

// TestHybridRoutes_ExcludedVisibleHiddenVisibleInBatch checks a visible, a
// hidden and another visible update of one excluded row in one batch: the
// row gets one copy, written after the hidden upload, with the final state.
func TestHybridRoutes_ExcludedVisibleHiddenVisibleInBatch(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry("interleaved", at, "processing", "q")}))
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
		{ID: "interleaved", Model: "gpt-4o-mini", OutputMessageParsed: assistantMessage("first answer")},
		{ID: "interleaved", ContentHidden: true, OutputMessageParsed: assistantMessage("hidden answer")},
		{ID: "interleaved", Status: "success", OutputMessageParsed: assistantMessage("final answer")},
	}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "interleaved", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "final answer", "the last visible update is the final copy")
	assert.Equal(t, "success", copied["status"], "the last visible update's fields are in the copy")
	assert.Equal(t, "gpt-4o-mini", copied["model"], "the first visible update's fields are in the copy")
	assert.Contains(t, copied["input_history"], `"q"`)
}

// TestHybridRoutes_ExcludedMetadataOnlyUpdateIsCopied checks an update that
// sets only the serialized metadata column of an excluded row: the copy holds
// the new metadata, not the parsed map the saved row was read with.
func TestHybridRoutes_ExcludedMetadataOnlyUpdateIsCopied(t *testing.T) {
	hybrid, inner, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	entry := chatEntry("relabelled", at, "processing", "q")
	entry.MetadataParsed = map[string]any{"team": "alpha"}
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{entry}))
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "relabelled", Status: "success", Metadata: new(`{"team":"beta"}`)}}))
	row, err := inner.FindByID(ctx, "relabelled")
	require.NoError(t, err)
	require.NotNil(t, row.Metadata)
	require.Contains(t, *row.Metadata, "beta", "the DB holds the new metadata")
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "relabelled", func(map[string]string) bool { return true })
	assert.Contains(t, copied["metadata"], "beta")
	assert.NotContains(t, copied["metadata"], "alpha", "the saved row's parsed metadata is not serialized over the update")
	assert.Contains(t, copied["input_history"], `"q"`, "with no stored object, the row's own history is in the copy")
}

// gateCleanup returns a release for a worker gate that is safe to call twice.
// It registers a cleanup that opens the gate and closes the store, so a failed
// assertion does not leave a worker blocked on the gate.
func gateCleanup(t *testing.T, hybrid *HybridLogStore, gate chan struct{}) func() {
	t.Helper()
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(func() {
		open()
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	return open
}

// TestHybridRoutes_ExcludedCopyWaitsForQueuedUpload checks an excluded row
// saved hidden whose upload is still queued across two visible updates sent
// in separate calls. The first update clears the hidden flag in the DB, so
// the second sees a visible row with no object yet: its copy must still go
// after the queued work, and carry the offloaded input.
func TestHybridRoutes_ExcludedCopyWaitsForQueuedUpload(t *testing.T) {
	ctx := context.Background()
	inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	primary := &putHookObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
	hybrid := newHybridLogStore(inner, primary, "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	// The create's upload stays in flight until released.
	release := make(chan struct{})
	open := gateCleanup(t, hybrid, release)
	var held atomic.Bool
	primary.beforePut = func() {
		if held.CompareAndSwap(false, true) {
			<-release
		}
	}

	at := time.Now().UTC()
	saved := chatEntry("lagging", at, "processing", "hidden question")
	saved.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, saved))
	require.Eventually(t, held.Load, 5*time.Second, 5*time.Millisecond, "the create's upload is in flight")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "lagging", OutputMessageParsed: assistantMessage("first answer")}}))
	row, err := inner.FindByID(ctx, "lagging")
	require.NoError(t, err)
	require.False(t, row.ContentHidden, "the first update cleared the hidden flag")
	require.False(t, row.HasObject, "the create's upload has not landed")
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "lagging", Status: "success", OutputMessageParsed: assistantMessage("final answer")}}))

	open()
	require.NoError(t, hybrid.Close(ctx))

	copied := routeCopy(t, chat, "chat", at, "lagging", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "final answer", "the last update is the final copy")
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["input_history"], "hidden question", "the offloaded input is in the copy")
}

// lateMarkStore is an inner store that batches has_object flips and has not
// applied them yet, as ClickHouse does between an upload and its mark flush.
type lateMarkStore struct {
	LogStore
	release chan struct{}
}

func (s *lateMarkStore) MarkHasObject(ctx context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	<-s.release
	return HasObjectMarkResult{}, nil
}

// batchUpdateHookStore runs a hook inside the inner BatchUpdate, which the
// hybrid store calls after reading the rows and before queueing route copies.
type batchUpdateHookStore struct {
	LogStore
	before func()
}

func (s *batchUpdateHookStore) BatchUpdate(ctx context.Context, entries []*Log) error {
	if s.before != nil {
		s.before()
	}
	return s.LogStore.BatchUpdate(ctx, entries)
}

// excludedChatHybridOver builds a hybrid store over inner and primary with a
// chat route and chat.completion excluded from offload.
func excludedChatHybridOver(inner LogStore, primary objectstore.ObjectStore) (*HybridLogStore, *objectstore.InMemoryObjectStore) {
	hybrid := newHybridLogStore(inner, primary, "test", hybridTestLogger{}, nil, nil)
	chat := objectstore.NewInMemoryObjectStore()
	hybrid.mirror = newObjectMirror([]*mirrorRoute{
		testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
	}, hybridTestLogger{})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	return hybrid, chat
}

// TestHybridRoutes_ExcludedCopyBeforeMarkLands checks an excluded row saved
// hidden whose object is written but whose has_object flip has not reached
// the DB. After one visible update the row reads visible with no object; the
// next update's copy must still carry the offloaded input.
func TestHybridRoutes_ExcludedCopyBeforeMarkLands(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	inner := &lateMarkStore{LogStore: sqlite, release: make(chan struct{})}
	primary := objectstore.NewInMemoryObjectStore()
	hybrid, chat := excludedChatHybridOver(inner, primary)
	open := gateCleanup(t, hybrid, inner.release)

	at := time.Now().UTC()
	saved := chatEntry("unmarked", at, "processing", "hidden question")
	saved.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, saved))
	require.Eventually(t, func() bool { return primary.Len() == 1 && hybrid.pendingBytes.Load() == 0 }, 5*time.Second, 5*time.Millisecond, "the create's object is written")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "unmarked", OutputMessageParsed: assistantMessage("first answer")}}))
	routeCopy(t, chat, "chat", at, "unmarked", func(copied map[string]string) bool { return strings.Contains(copied["output_message"], "first answer") })
	row, err := sqlite.FindByID(ctx, "unmarked")
	require.NoError(t, err)
	require.False(t, row.ContentHidden || row.HasObject, "the row reads visible with no object: the flip has not landed")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "unmarked", Status: "success", OutputMessageParsed: assistantMessage("final answer")}}))
	open()
	require.NoError(t, hybrid.Close(ctx))

	copied := routeCopy(t, chat, "chat", at, "unmarked", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "final answer")
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["input_history"], "hidden question", "the offloaded input is in the copy")
}

// TestHybridRoutes_ExcludedCopyAfterUploadFinishesMidUpdate checks an update
// whose row was read while the hidden create's upload was still queued, and
// whose copy is queued after that upload has finished: the row it read is
// stale, and the copy must still carry the offloaded input.
func TestHybridRoutes_ExcludedCopyAfterUploadFinishesMidUpdate(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	inner := &batchUpdateHookStore{LogStore: sqlite}
	primary := &putHookObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
	hybrid, chat := excludedChatHybridOver(inner, primary)
	release := make(chan struct{})
	open := gateCleanup(t, hybrid, release)
	var held atomic.Bool
	primary.beforePut = func() {
		if held.CompareAndSwap(false, true) {
			<-release
		}
	}

	at := time.Now().UTC()
	saved := chatEntry("mid-update", at, "processing", "hidden question")
	saved.ContentHidden = true
	require.NoError(t, hybrid.Create(ctx, saved))
	require.Eventually(t, held.Load, 5*time.Second, 5*time.Millisecond, "the create's upload is in flight")
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "mid-update", OutputMessageParsed: assistantMessage("first answer")}}))

	// The second update has read its row. Everything queued for the log now
	// finishes before the update decides how to build its copy.
	var drained bool
	inner.before = func() {
		open()
		deadline := time.Now().Add(5 * time.Second)
		for hybrid.pendingBytes.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		drained = hybrid.pendingBytes.Load() == 0
	}
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "mid-update", Status: "success", OutputMessageParsed: assistantMessage("final answer")}}))
	require.True(t, drained, "earlier uploads finished inside the update")
	require.NoError(t, hybrid.Close(ctx))

	copied := routeCopy(t, chat, "chat", at, "mid-update", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "final answer")
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["input_history"], "hidden question", "the offloaded input is in the copy")
}

// TestHybridRoutes_ExcludedRowOffloadedEarlierKeepsFullHistory checks a row
// offloaded before its request type was excluded: the DB row holds only the
// last user message, so the copy takes the full history from the stored
// object, unless the update itself sets a new history.
func TestHybridRoutes_ExcludedRowOffloadedEarlierKeepsFullHistory(t *testing.T) {
	multiTurn := func(id string, at time.Time) *Log {
		entry := chatEntry(id, at, "processing", "second question")
		entry.InputHistoryParsed = []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("first question")}},
			*assistantMessage("first reply"),
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("second question")}},
		}
		return entry
	}
	setup := func(t *testing.T, id string, at time.Time) (*HybridLogStore, *objectstore.InMemoryObjectStore) {
		hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
			"chat": {RequestTypes: []string{"chat.completion"}},
		})
		require.NoError(t, hybrid.Create(context.Background(), multiTurn(id, at)))
		waitForOffload(t, inner, id)
		row, err := inner.FindByID(context.Background(), id)
		require.NoError(t, err)
		require.NotContains(t, row.InputHistory, "first question", "the DB row keeps only the last user message")
		// The request type becomes DB-resident; the row above was already offloaded.
		hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
		return hybrid, stores["chat"]
	}
	ctx := context.Background()
	at := time.Now().UTC()

	t.Run("an update without history keeps the object's", func(t *testing.T) {
		hybrid, chat := setup(t, "kept-history", at)
		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "kept-history", Status: "success", OutputMessageParsed: assistantMessage("the answer")}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, chat, "chat", at, "kept-history", func(map[string]string) bool { return true })
		assert.Contains(t, copied["output_message"], "the answer")
		assert.Equal(t, "success", copied["status"])
		assert.Contains(t, copied["input_history"], "first question", "earlier turns come from the stored object")
		assert.Contains(t, copied["input_history"], "second question")
	})
	t.Run("a history set by the update wins", func(t *testing.T) {
		hybrid, chat := setup(t, "new-history", at)
		update := chatEntry("new-history", at, "success", "replaced question")
		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "new-history", Status: "success", InputHistoryParsed: update.InputHistoryParsed}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, chat, "chat", at, "new-history", func(map[string]string) bool { return true })
		assert.Contains(t, copied["input_history"], "replaced question")
		assert.NotContains(t, copied["input_history"], "first question")
	})
	t.Run("a history set to the row's own preview still wins", func(t *testing.T) {
		hybrid, chat := setup(t, "preview-history", at)
		row, err := hybrid.inner.FindByID(ctx, "preview-history")
		require.NoError(t, err)
		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "preview-history", Status: "success", InputHistory: row.InputHistory}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, chat, "chat", at, "preview-history", func(map[string]string) bool { return true })
		assert.Equal(t, "success", copied["status"])
		assert.Contains(t, copied["input_history"], "second question")
		assert.NotContains(t, copied["input_history"], "first question", "the update replaced the history; the object's is not restored")
	})
	t.Run("an object the row does not admit to still supplies the history", func(t *testing.T) {
		inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
		require.NoError(t, err)
		primary := objectstore.NewInMemoryObjectStore()
		// The object is written, but every has_object flip fails: the row keeps
		// only the last user message and reads as having no object.
		writer := newHybridLogStore(flipFailingInner{sharedInner{inner}}, primary, "test", hybridTestLogger{}, nil, nil)
		require.NoError(t, writer.Create(ctx, multiTurn("unmarked", at)))
		writer.Close(ctx)
		require.Equal(t, 1, primary.Len(), "the object was written")
		row, err := inner.FindByID(ctx, "unmarked")
		require.NoError(t, err)
		require.False(t, row.HasObject, "the flip never landed")
		require.NotContains(t, row.InputHistory, "first question", "the DB row keeps only the last user message")

		hybrid, chat := excludedChatHybridOver(inner, primary)
		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "unmarked", Status: "success", OutputMessageParsed: assistantMessage("the answer")}}))
		hybrid.Close(ctx)

		copied := routeCopy(t, chat, "chat", at, "unmarked", func(map[string]string) bool { return true })
		assert.Contains(t, copied["output_message"], "the answer")
		assert.Contains(t, copied["input_history"], "first question", "earlier turns come from the stored object")
		assert.Contains(t, copied["input_history"], "second question")
	})
}

// TestHybridRoutes_ExcludedRowOffloadedEarlierKeepsErrorRawBodies checks a row
// offloaded before its request type was excluded, whose error lost its raw
// bodies to the object: an update that sets no error still copies them.
func TestHybridRoutes_ExcludedRowOffloadedEarlierKeepsErrorRawBodies(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()
	failed := chatEntry("raw-error", at, "error", "q")
	failed.ErrorDetailsParsed = &schemas.BifrostError{
		StatusCode:  new(500),
		Error:       &schemas.ErrorField{Type: new("server_error"), Message: "upstream failed"},
		ExtraFields: schemas.BifrostErrorExtraFields{RawResponse: "RAW-RESPONSE-BODY"},
	}
	require.NoError(t, hybrid.Create(ctx, failed))
	waitForOffload(t, inner, "raw-error")
	row, err := inner.FindByID(ctx, "raw-error")
	require.NoError(t, err)
	require.Contains(t, row.ErrorDetails, "server_error")
	require.NotContains(t, row.ErrorDetails, "RAW-RESPONSE-BODY", "the DB row's error has no raw bodies")
	// The request type becomes DB-resident; the row above was already offloaded.
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "raw-error", Latency: new(12.0)}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "raw-error", func(map[string]string) bool { return true })
	assert.Equal(t, "12", copied["latency"], "the copy is the update's")
	assert.Contains(t, copied["error_details"], "server_error")
	assert.Contains(t, copied["error_details"], "RAW-RESPONSE-BODY", "the raw bodies come from the stored object")
}

// TestHybridRoutes_ExcludedUpdateCopyKeepsDatabaseSummary checks the route
// copy of an updated excluded row. A database update leaves content_summary
// alone unless a realtime correction replaces it; the copy must do the same,
// not take the summary built from the update's own fields.
func TestHybridRoutes_ExcludedUpdateCopyKeepsDatabaseSummary(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC()
	setup := func(t *testing.T, requestType string) (*HybridLogStore, LogStore, *objectstore.InMemoryObjectStore) {
		hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
			"all": {RequestTypes: []string{requestType}},
		})
		hybrid.excludedRequestTypes = map[string]struct{}{requestType: {}}
		return hybrid, inner, stores["all"]
	}

	t.Run("an output-only update keeps the saved summary", func(t *testing.T) {
		hybrid, inner, route := setup(t, "chat.completion")
		require.NoError(t, hybrid.Create(ctx, chatEntry("summarised", at, "processing", "the question")))

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "summarised", Status: "success", OutputMessageParsed: assistantMessage("the answer")}}))
		row, err := inner.FindByID(ctx, "summarised")
		require.NoError(t, err)
		require.Contains(t, row.ContentSummary, "the question", "the database keeps the input summary")
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "summarised", func(map[string]string) bool { return true })
		assert.Contains(t, copied["output_message"], "the answer")
		assert.Equal(t, row.ContentSummary, copied["content_summary"], "the copy's summary is the row's")
	})
	t.Run("a hidden entry later in the batch does not replace it either", func(t *testing.T) {
		hybrid, inner, route := setup(t, "chat.completion")
		require.NoError(t, hybrid.Create(ctx, chatEntry("mixed-batch", at, "processing", "the question")))

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{
			{ID: "mixed-batch", Status: "success"},
			{ID: "mixed-batch", ContentHidden: true, OutputMessageParsed: assistantMessage("the answer")},
		}))
		row, err := inner.FindByID(ctx, "mixed-batch")
		require.NoError(t, err)
		require.Contains(t, row.ContentSummary, "the question")
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "mixed-batch", func(map[string]string) bool { return true })
		assert.Equal(t, "success", copied["status"])
		assert.Equal(t, row.ContentSummary, copied["content_summary"])
	})
	t.Run("a realtime correction's summary replaces it", func(t *testing.T) {
		hybrid, inner, route := setup(t, "realtime.turn")
		spoken := func(text string) schemas.ChatMessage {
			return schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}
		}
		require.NoError(t, hybrid.Create(ctx, &Log{
			ID: "audio", Timestamp: at, Object: "realtime.turn", Provider: "openai", Model: "gpt-realtime", Status: "success",
			InputHistoryParsed: []schemas.ChatMessage{spoken("missing")}, OutputMessageParsed: assistantMessage("the answer"),
		}))

		require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
			ID: "audio", InputHistoryParsed: []schemas.ChatMessage{spoken("corrected words")},
			RealtimeInputCorrection: &RealtimeInputCorrection{Index: 0, ItemID: "item", Transcript: "corrected words", Summary: "the corrected summary"},
		}}))
		row, err := inner.FindByID(ctx, "audio")
		require.NoError(t, err)
		require.Equal(t, "the corrected summary", row.ContentSummary, "the database takes the correction's summary")
		hybrid.Close(ctx)

		copied := routeCopy(t, route, "all", at, "audio", func(map[string]string) bool { return true })
		assert.Contains(t, copied["input_history"], "corrected words")
		assert.Equal(t, "the corrected summary", copied["content_summary"])
	})
}

// TestHybridRoutes_ExcludedRowOffloadedEarlierTakesUpdatedErrorBody checks the
// other side of TestHybridRoutes_ExcludedRowOffloadedEarlierKeepsErrorRawBodies:
// an update that sets the same error with a new raw body is copied with the
// new body, not the one the stored object holds.
func TestHybridRoutes_ExcludedRowOffloadedEarlierTakesUpdatedErrorBody(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	ctx := context.Background()
	at := time.Now().UTC()
	failure := func(raw string) *schemas.BifrostError {
		return &schemas.BifrostError{
			StatusCode:  new(500),
			Error:       &schemas.ErrorField{Type: new("server_error"), Message: "upstream failed"},
			ExtraFields: schemas.BifrostErrorExtraFields{RawResponse: raw},
		}
	}
	failed := chatEntry("retried-error", at, "error", "q")
	failed.ErrorDetailsParsed = failure("FIRST-RAW-BODY")
	require.NoError(t, hybrid.Create(ctx, failed))
	waitForOffload(t, inner, "retried-error")
	// The request type becomes DB-resident; the row above was already offloaded.
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "retried-error", Status: "error", ErrorDetailsParsed: failure("SECOND-RAW-BODY")}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "retried-error", func(map[string]string) bool { return true })
	assert.Contains(t, copied["error_details"], "SECOND-RAW-BODY", "the error body the update set is in the copy")
	assert.NotContains(t, copied["error_details"], "FIRST-RAW-BODY")
}

// TestHybridRoutes_ExcludedCopyViaObjectCountsSerializeFailure checks that a
// row whose copy cannot be serialized is counted as dropped, not lost silently.
func TestHybridRoutes_ExcludedCopyViaObjectCountsSerializeFailure(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	row := chatEntry("unserializable", at, "success", "q")
	row.ParamsParsed = map[string]any{"bad": make(chan int)}
	before := hybrid.droppedUploads.Load()
	hybrid.mirrorDBRowWithObject(row, suppliedHistory{})
	assert.Equal(t, before+1, hybrid.droppedUploads.Load(), "the lost copy is counted")
	hybrid.Close(ctx)
	assert.Zero(t, chat.Len(), "nothing is copied")
}

// TestHybridRoutes_ExcludedRepeatedIDInBatchCopiesFirst checks that an
// excluded id repeated in one batch, which the store inserts once, is copied
// once.
func TestHybridRoutes_ExcludedRepeatedIDInBatchCopiesFirst(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()

	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{
		chatEntry("twice", at, "processing", "saved question"),
		chatEntry("twice", at, "processing", "ignored question"),
	}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "twice", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "saved question")
	assert.NotContains(t, copied["input_history"], "ignored question", "the entry the store ignored is not copied")
}

// TestHybridRoutes_ExcludedThenHiddenRepeatedIDCopiesFirst checks an id sent
// twice in one batch, first visible and excluded, then hidden. The two entries
// take different paths, and the store keeps the first: that one is copied, and
// the ignored one is not uploaded as the row's object, where a later update
// would read it back into the copy.
func TestHybridRoutes_ExcludedThenHiddenRepeatedIDCopiesFirst(t *testing.T) {
	hybrid, _, primary, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat": {RequestTypes: []string{"chat.completion"}},
	})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	chat := stores["chat"]
	ctx := context.Background()
	at := time.Now().UTC()

	ignored := chatEntry("mixed", at, "processing", "ignored question")
	ignored.ContentHidden = true
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{
		chatEntry("mixed", at, "processing", "saved question"),
		ignored,
	}))
	routeCopy(t, chat, "chat", at, "mixed", func(copied map[string]string) bool {
		return strings.Contains(copied["input_history"], "saved question") && copied["content_hidden"] == "false"
	})
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "mixed", Status: "success"}}))
	hybrid.Close(ctx)

	assert.Zero(t, primary.Len(), "the ignored entry is not uploaded as the row's object")
	require.Equal(t, 1, chat.Len())
	copied := routeCopy(t, chat, "chat", at, "mixed", func(map[string]string) bool { return true })
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["input_history"], "saved question")
	assert.NotContains(t, copied["input_history"], "ignored question", "the entry the store ignored is not copied")
}

// TestHybridRoutes_ExcludedRetryAfterPartlyCommittedBatchIsCopied is
// TestHybridRoutes_RetryAfterPartlyCommittedBatchIsCopied for an excluded
// request type, whose copy is made from the row and not from an upload.
func TestHybridRoutes_ExcludedRetryAfterPartlyCommittedBatchIsCopied(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	inner := &partialBatchInner{LogStore: sqlite, commit: 1}
	hybrid, chat := excludedChatHybridOver(inner, objectstore.NewInMemoryObjectStore())
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	batch := func() []*Log {
		return []*Log{chatEntry("committed", at, "success", "committed question"), chatEntry("not-committed", at, "success", "late question")}
	}
	require.Error(t, hybrid.BatchCreateIfNotExists(ctx, batch()))
	// The first retry of each row fails as well; the one after it is copied.
	for _, entry := range batch() {
		inner.failSingle.Store(1)
		require.Error(t, hybrid.CreateIfNotExists(ctx, entry))
		require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	}
	require.NoError(t, hybrid.Close(ctx))

	require.Equal(t, 2, chat.Len(), "every saved log has a copy")
	copied := routeCopy(t, chat, "chat", at, "committed", func(map[string]string) bool { return true })
	assert.Contains(t, copied["input_history"], "committed question")
}

// TestHybridRoutes_ExcludedRetryAfterPartlyCommittedBatchCopiesSavedRow is
// TestHybridRoutes_RetryAfterPartlyCommittedBatchCopiesSavedRow for an
// excluded request type: the row is the whole log, so the copy is the saved
// row and nothing of the retry the database ignored.
func TestHybridRoutes_ExcludedRetryAfterPartlyCommittedBatchCopiesSavedRow(t *testing.T) {
	ctx := context.Background()
	sqlite, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	hybrid, chat := excludedChatHybridOver(&partialBatchInner{LogStore: sqlite, commit: 1}, objectstore.NewInMemoryObjectStore())
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	at := time.Now().UTC()
	for name, retry := range map[string]func(*Log) error{
		"single": func(l *Log) error { return hybrid.CreateIfNotExists(ctx, l) },
		"batch":  func(l *Log) error { return hybrid.BatchCreateIfNotExists(ctx, []*Log{l}) },
	} {
		inner := hybrid.inner.(*partialBatchInner)
		inner.failed.Store(false)
		require.Error(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{chatEntry(name, at, "processing", "saved question")}))
		require.NoError(t, retry(chatEntry(name, at, "success", "retry question")))
	}
	require.NoError(t, hybrid.Close(ctx))

	for _, id := range []string{"single", "batch"} {
		copied := routeCopy(t, chat, "chat", at, id, func(map[string]string) bool { return true })
		assert.Equal(t, "processing", copied["status"], "%s: the saved row's status", id)
		assert.Contains(t, copied["input_history"], "saved question", "%s: the saved row's content", id)
	}
}

// readWriteCountingStore counts the reads and writes that reach a store.
type readWriteCountingStore struct {
	objectstore.ObjectStore
	gets, puts atomic.Int32
}

func (s *readWriteCountingStore) Get(ctx context.Context, key string) ([]byte, error) {
	s.gets.Add(1)
	return s.ObjectStore.Get(ctx, key)
}

func (s *readWriteCountingStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	s.puts.Add(1)
	return s.ObjectStore.Put(ctx, key, data, tags)
}

// TestHybridRoutes_SameEntryTwiceInBatchCopiesOnce checks a batch that holds
// one entry twice, as the same pointer: the store inserts it once, and the
// route gets one copy.
func TestHybridRoutes_SameEntryTwiceInBatchCopiesOnce(t *testing.T) {
	for name, excluded := range map[string]bool{"offloaded": false, "excluded request type": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
			require.NoError(t, err)
			hybrid := newHybridLogStore(inner, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
			chat := &readWriteCountingStore{ObjectStore: objectstore.NewInMemoryObjectStore()}
			hybrid.mirror = newObjectMirror([]*mirrorRoute{
				testMirrorRoute("chat", ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, chat, ""),
			}, hybridTestLogger{})
			if excluded {
				hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
			}
			entry := chatEntry("twice", time.Now().UTC(), "success", "q")

			require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{entry, entry}))
			require.NoError(t, hybrid.Close(ctx))

			assert.EqualValues(t, 1, chat.puts.Load(), "the entry is copied once")
		})
	}
}

// TestHybridRoutes_ExcludedUpdateNoRouteCanMatchQueuesNothing checks an
// update of an excluded request type that no route selects: no job is queued
// for it, so the primary store is not read. A route with no request types,
// which can match any log, still gets its job.
func TestHybridRoutes_ExcludedUpdateNoRouteCanMatchQueuesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		match  ObjectStorageRouteMatch
		queued bool
	}{
		"route selects another request type": {ObjectStorageRouteMatch{RequestTypes: []string{"chat.completion"}}, false},
		"route selects any request type":     {ObjectStorageRouteMatch{StatusCodes: []int{500}}, true},
		"route selects passthrough calls":    {ObjectStorageRouteMatch{RequestTypes: []string{"passthrough"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			inner, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
			require.NoError(t, err)
			primary := &readWriteCountingStore{ObjectStore: objectstore.NewInMemoryObjectStore()}
			hybrid := newHybridLogStore(inner, primary, "test", hybridTestLogger{}, nil, nil)
			hybrid.mirror = newObjectMirror([]*mirrorRoute{
				testMirrorRoute("picked", tc.match, objectstore.NewInMemoryObjectStore(), ""),
			}, hybridTestLogger{})
			hybrid.excludedRequestTypes = map[string]struct{}{"embedding": {}}
			embedding := chatEntry("vector", time.Now().UTC(), "processing", "q")
			embedding.Object = "embedding"
			require.NoError(t, hybrid.Create(ctx, embedding))

			require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "vector", Status: "success"}}))
			require.NoError(t, hybrid.Close(ctx))

			assert.Equal(t, tc.queued, primary.gets.Load() > 0, "the job reads the primary store for the row's object")
			assert.Zero(t, primary.puts.Load())
		})
	}
}

// TestClearParsedForCopyClearsEveryParsedField checks that no parsed field
// survives on a row copy: SerializeFields writes each one over its column,
// which would undo an update that set only the column.
func TestClearParsedForCopyClearsEveryParsedField(t *testing.T) {
	l := &Log{}
	fields := reflect.ValueOf(l).Elem()
	var parsed []string
	for i := 0; i < fields.NumField(); i++ {
		name, f := fields.Type().Field(i).Name, fields.Field(i)
		if !strings.HasSuffix(name, "Parsed") || !f.CanSet() {
			continue
		}
		switch f.Kind() {
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Map:
			f.Set(reflect.MakeMap(f.Type()))
		case reflect.Interface:
			f.Set(reflect.ValueOf(map[string]any{}))
		default:
			t.Fatalf("parsed field %s has kind %s: teach this test to fill it", name, f.Kind())
		}
		parsed = append(parsed, name)
	}
	require.Greater(t, len(parsed), 40, "the walk found the parsed fields")

	clearParsedForCopy(l)

	for _, name := range parsed {
		assert.True(t, fields.FieldByName(name).IsZero(), "%s is still set", name)
	}
}

// TestHybridRoutes_ExcludedUpdateCopyKeepsEverySavedColumn checks that the
// copy made for an update of an excluded row holds every value the copy made
// at its insert held, bar what the update set. The row has every parsed field
// and every plain column filled, so a column the update's copy drops or
// rebuilds fails here by name.
func TestHybridRoutes_ExcludedUpdateCopyKeepsEverySavedColumn(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	saved := &Log{}
	fields := reflect.ValueOf(saved).Elem()
	for i := 0; i < fields.NumField(); i++ {
		name, f := fields.Type().Field(i).Name, fields.Field(i)
		if !f.CanSet() {
			continue
		}
		switch f.Interface().(type) {
		case string:
			if !strings.HasSuffix(name, "Parsed") {
				f.SetString("v")
			}
			continue
		case *string:
			f.Set(reflect.ValueOf(new("v")))
			continue
		case int:
			f.SetInt(7)
			continue
		case *float64:
			f.Set(reflect.ValueOf(new(1.5)))
			continue
		case []string:
			f.Set(reflect.ValueOf([]string{"v"}))
			continue
		}
		if !strings.HasSuffix(name, "Parsed") {
			continue
		}
		switch f.Kind() {
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Map:
			f.Set(reflect.MakeMapWithSize(f.Type(), 0))
		}
	}
	saved.ID, saved.Object, saved.Status = "every-column", "chat.completion", "processing"
	saved.Timestamp, saved.CreatedAt = at, at
	saved.HasObject, saved.ContentHidden, saved.ObjectStoreID = false, false, nil
	saved.MetadataParsed = map[string]any{"k": "v"}
	// An embedding with no vector does not serialize.
	saved.EmbeddingOutputParsed = nil
	require.NoError(t, hybrid.Create(ctx, saved))
	inserted := routeCopy(t, chat, "chat", at, "every-column", func(map[string]string) bool { return true })
	require.Greater(t, len(inserted), 60, "the insert's copy holds the row's columns")

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "every-column", Status: "success"}}))
	hybrid.Close(ctx)

	updated := routeCopy(t, chat, "chat", at, "every-column", func(p map[string]string) bool { return p["status"] == "success" })
	for column, value := range inserted {
		if column == "status" {
			continue
		}
		assert.Equal(t, value, updated[column], "column %s changed in the update's copy", column)
	}
}

// TestHybridRoutes_ExcludedSerializedOnlyUpdateReachesCopy checks an update
// that sets only the serialized form of a column the saved row also holds
// parsed: the copy takes the update's value.
func TestHybridRoutes_ExcludedSerializedOnlyUpdateReachesCopy(t *testing.T) {
	hybrid, _, chat := excludedChatRoutes(t)
	ctx := context.Background()
	at := time.Now().UTC()
	saved := chatEntry("moved-team", at, "processing", "q")
	saved.TeamIDsParsed = []string{"team-a"}
	require.NoError(t, hybrid.Create(ctx, saved))

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{ID: "moved-team", Status: "success", TeamIDs: new(`["team-b"]`)}}))
	hybrid.Close(ctx)

	copied := routeCopy(t, chat, "chat", at, "moved-team", func(map[string]string) bool { return true })
	assert.Equal(t, "success", copied["status"])
	assert.Contains(t, copied["team_ids"], "team-b")
	assert.NotContains(t, copied["team_ids"], "team-a", "the saved row's parsed ids are not serialized over the update")
}

// TestHybridRoutes_ExcludedIgnoredCreateKeepsCopy checks that a retried insert
// of an excluded request type, which the store ignores because the log
// already exists, does not replace the copy of the saved log.
func TestHybridRoutes_ExcludedIgnoredCreateKeepsCopy(t *testing.T) {
	for name, create := range map[string]func(*HybridLogStore, *Log) error{
		"single": func(h *HybridLogStore, l *Log) error { return h.CreateIfNotExists(context.Background(), l) },
		"batch": func(h *HybridLogStore, l *Log) error {
			return h.BatchCreateIfNotExists(context.Background(), []*Log{l})
		},
	} {
		t.Run(name, func(t *testing.T) {
			hybrid, _, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
				"chat": {RequestTypes: []string{"chat.completion"}},
			})
			hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
			ctx := context.Background()
			at := time.Now().UTC()

			require.NoError(t, create(hybrid, chatEntry("excluded-dup", at, "processing", "q")))
			output := "the answer"
			require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
				ID: "excluded-dup", Status: "success",
				OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}},
			}}))
			routeCopy(t, stores["chat"], "chat", at, "excluded-dup", func(p map[string]string) bool { return p["status"] == "success" })

			require.NoError(t, create(hybrid, chatEntry("excluded-dup", at, "processing", "q")))
			hybrid.Close(ctx)

			copied := routeCopy(t, stores["chat"], "chat", at, "excluded-dup", func(map[string]string) bool { return true })
			assert.Equal(t, "success", copied["status"], "the ignored retry did not replace the copy")
			assert.Contains(t, copied["output_message"], "the answer")
		})
	}
}

// TestHybridRoutes_ExcludedSerializedUpdateIsMirrored checks that an update
// of an excluded row given only serialized columns is what routes match and
// copy, not the parsed values the saved row was read with.
func TestHybridRoutes_ExcludedSerializedUpdateIsMirrored(t *testing.T) {
	hybrid, inner, _, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"chat":     {RequestTypes: []string{"chat.completion"}},
		"new-rule": {GuardrailRules: []string{"new-rule"}},
	})
	hybrid.excludedRequestTypes = map[string]struct{}{"chat.completion": {}}
	ctx := context.Background()
	at := time.Now().UTC()

	first := chatEntry("serialized", at, "success", "q")
	old := "old answer"
	first.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &old}}
	first.GuardrailDebugParsed = &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{
		{Phase: "output", RuleName: "old-rule", GuardrailProvider: "azure", Action: schemas.GuardrailDetectionActionDetect},
	}}
	require.NoError(t, hybrid.Create(ctx, first))

	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{{
		ID: "serialized", Status: "success",
		OutputMessage:  `{"role":"assistant","content":"new answer"}`,
		GuardrailDebug: `{"detections":[{"phase":"output","rule_name":"new-rule","guardrail_provider":"azure","action":"detect"}]}`,
	}}))
	row, err := inner.FindByID(ctx, "serialized")
	require.NoError(t, err)
	require.Contains(t, row.OutputMessage, "new answer", "the DB saves the serialized update")
	hybrid.Close(ctx)

	copied := routeCopy(t, stores["chat"], "chat", at, "serialized", func(map[string]string) bool { return true })
	assert.Contains(t, copied["output_message"], "new answer", "the copy holds the saved answer")
	assert.Contains(t, copied["guardrail_debug"], "new-rule")
	assert.Equal(t, 1, stores["new-rule"].Len(), "routes match the saved guardrail entry")
}

// --- has_object mark worker: single attempt, no deletes ---

// scriptedMarker is a batching inner store whose MarkHasObject records every
// call and answers from a script: an error for the whole statement, or every
// id reported as having no row. It never writes the flag.
type scriptedMarker struct {
	LogStore
	err     error // returned for every call when set
	missing bool  // report every id as Missing

	mu       sync.Mutex
	calls    []string       // table of each call, in order
	attempts map[string]int // id -> number of calls that carried it
}

// MarkHasObject records the call and returns the scripted answer.
func (m *scriptedMarker) MarkHasObject(_ context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.attempts == nil {
		m.attempts = map[string]int{}
	}
	m.calls = append(m.calls, table)
	for _, mk := range marks {
		m.attempts[mk.ID]++
	}
	if m.err != nil {
		return HasObjectMarkResult{}, m.err
	}
	var result HasObjectMarkResult
	if m.missing {
		for _, mk := range marks {
			result.Missing = append(result.Missing, mk.ID)
		}
	}
	return result, nil
}

// callCount returns how many MarkHasObject calls were made.
func (m *scriptedMarker) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// attemptsOf returns how many calls carried id.
func (m *scriptedMarker) attemptsOf(id string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts[id]
}

// countingLogger counts warnings and errors whose message mentions has_object,
// so a test can tell one log line per failed statement from one per mark.
type countingLogger struct {
	hybridTestLogger
	hasObjectLines atomic.Int32
}

// Warn counts has_object warnings.
func (l *countingLogger) Warn(msg string, _ ...any) {
	if strings.Contains(msg, "has_object") {
		l.hasObjectLines.Add(1)
	}
}

// Error counts has_object errors.
func (l *countingLogger) Error(msg string, _ ...any) {
	if strings.Contains(msg, "has_object") {
		l.hasObjectLines.Add(1)
	}
}

// deleteCountingObjectStore is an in-memory object store that counts deletes.
type deleteCountingObjectStore struct {
	*objectstore.InMemoryObjectStore
	deletes atomic.Int32
}

// Delete counts the call and deletes the object.
func (s *deleteCountingObjectStore) Delete(ctx context.Context, key string) error {
	s.deletes.Add(1)
	return s.InMemoryObjectStore.Delete(ctx, key)
}

// DeleteBatch counts the call and deletes the objects.
func (s *deleteCountingObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	s.deletes.Add(1)
	return s.InMemoryObjectStore.DeleteBatch(ctx, keys)
}

// closeHybridOnCleanup stops hybrid's upload and mark workers when the test
// ends, even when an assertion fails before the test's own Close; a hybrid the
// test already closed is left alone.
func closeHybridOnCleanup(t *testing.T, hybrid *HybridLogStore) {
	t.Helper()
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
}

// newScriptedMarkHybrid returns a hybrid store over a SQLite store wrapped by
// marker, writing objects to a delete-counting in-memory store and logging to
// a counting logger.
func newScriptedMarkHybrid(t *testing.T, marker *scriptedMarker) (*HybridLogStore, *deleteCountingObjectStore, *countingLogger) {
	t.Helper()
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	marker.LogStore = inner
	objects := &deleteCountingObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
	logger := &countingLogger{}
	hybrid := newHybridLogStore(marker, objects, "test", logger, nil, nil)
	closeHybridOnCleanup(t, hybrid)
	require.NotNil(t, hybrid.marker, "the scripted marker takes the batched has_object path")
	return hybrid, objects, logger
}

// waitForMarkCalls waits until marker has seen at least n calls.
func waitForMarkCalls(t *testing.T, marker *scriptedMarker, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return marker.callCount() >= n }, 20*time.Second, 10*time.Millisecond, "expected %d MarkHasObject call(s)", n)
}

// TestHybridFailedMarkIsAttemptedOnce pins the mark worker's handling of a
// failed has_object statement: the marks it carried are attempted once, never
// retried (a retry against a slow or lagging server only adds load), logged
// once per failed statement rather than once per mark, and counted as dropped
// uploads, one per mark.
func TestHybridFailedMarkIsAttemptedOnce(t *testing.T) {
	marker := &scriptedMarker{err: errors.New("mark statement timed out")}
	hybrid, _, logger := newScriptedMarkHybrid(t, marker)
	ctx := context.Background()

	const n = 5
	entries := make([]*Log, 0, n)
	for i := range n {
		entries = append(entries, newChatLog(fmt.Sprintf("mark-fail-%d", i), "answer"))
	}
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, entries))
	require.Eventually(t, func() bool {
		for _, e := range entries {
			if marker.attemptsOf(e.ID) == 0 {
				return false
			}
		}
		return true
	}, 20*time.Second, 10*time.Millisecond, "every mark reaches the marker")
	require.NoError(t, hybrid.Close(ctx))

	for _, e := range entries {
		assert.Equal(t, 1, marker.attemptsOf(e.ID), "mark %s must be attempted exactly once", e.ID)
	}
	assert.Equal(t, int32(marker.callCount()), logger.hasObjectLines.Load(), "one has_object log line per failed statement (%d statements)", marker.callCount())
	assert.Equal(t, int64(n), hybrid.DroppedUploads(), "each failed mark counts as one dropped upload")
}

// warnRecordingLogger records every warning, formatted.
type warnRecordingLogger struct {
	hybridTestLogger
	mu    sync.Mutex
	warns []string
}

// Warn records the formatted line.
func (l *warnRecordingLogger) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(msg, args...))
}

// lines returns the recorded warnings.
func (l *warnRecordingLogger) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
}

// timeoutMarker is a batching inner store whose MarkHasObject times out.
type timeoutMarker struct {
	LogStore
}

// MarkHasObject returns context.DeadlineExceeded.
func (m *timeoutMarker) MarkHasObject(context.Context, string, []HasObjectMark) (HasObjectMarkResult, error) {
	return HasObjectMarkResult{}, context.DeadlineExceeded
}

// TestHybridTimedOutMarkMayHaveBeenSubmitted pins the warning for a statement
// that timed out: the deadline can end it before anything is sent (waiting for
// a pooled connection) or after the server accepted it, so the line says it may
// have been submitted, and its marks are counted as dropped.
func TestHybridTimedOutMarkMayHaveBeenSubmitted(t *testing.T) {
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	logger := &warnRecordingLogger{}
	opts := defaultMarkWorkerOptions()
	opts.tick = make(chan time.Time)
	hybrid := newHybridLogStoreWithMarkOptions(&timeoutMarker{LogStore: inner}, objectstore.NewInMemoryObjectStore(), "test", logger, opts)
	closeHybridOnCleanup(t, hybrid)
	ts := time.Now().UTC()
	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindLog, logID: "timeout-1", timestamp: ts, key: "k"}))
	hybrid.markPass(context.Background())
	lines := logger.lines()
	require.Len(t, lines, 1, "one warning for the statement: %v", lines)
	assert.Contains(t, lines[0], "timed out; it may have been submitted and its outcome is unknown")
	assert.Equal(t, int64(1), hybrid.DroppedUploads())
}

// TestHybridMissingRowMarkNeverDeletesObject pins that the mark path never
// deletes an uploaded object when the marker reports a row as missing: not for
// an ordinary log after any number of attempts, not for a relay log, and not
// at shutdown. A missing answer can come from a lagging replica, so deleting
// would destroy the content of a row that exists; an orphaned object is left
// to the bucket's lifecycle rule.
func TestHybridMissingRowMarkNeverDeletesObject(t *testing.T) {
	ctx := context.Background()

	t.Run("OrdinaryLogAtShutdown", func(t *testing.T) {
		marker := &scriptedMarker{missing: true}
		inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
		require.NoError(t, err)
		marker.LogStore = inner
		objects := &deleteCountingObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
		opts := defaultMarkWorkerOptions()
		opts.tick = make(chan time.Time) // no automatic pass: the mark is still pending when Close runs
		hybrid := newHybridLogStoreWithMarkOptions(marker, objects, "test", hybridTestLogger{}, opts)
		closeHybridOnCleanup(t, hybrid)
		entry := newChatLog("missing-at-close", "answer")
		require.NoError(t, hybrid.Create(ctx, entry))
		require.Eventually(t, func() bool { return hybrid.pendingMarks() == 1 }, 10*time.Second, 5*time.Millisecond, "the upload hands its mark to the worker")
		require.Zero(t, marker.callCount(), "no pass has taken the mark yet")
		require.NoError(t, hybrid.Close(ctx))
		assert.Equal(t, 1, marker.attemptsOf(entry.ID), "the final pass at Close sends the pending mark")
		assert.Zero(t, objects.deletes.Load(), "the mark path must not delete objects")
		_, err = objects.Get(ctx, hybrid.logKey(entry.Timestamp, entry.ID))
		assert.NoError(t, err, "the uploaded object must stay")
	})

	t.Run("OrdinaryLogAfterRetries", func(t *testing.T) {
		marker := &scriptedMarker{missing: true}
		hybrid, objects, _ := newScriptedMarkHybrid(t, marker)
		entry := newChatLog("missing-after-retries", "answer")
		require.NoError(t, hybrid.Create(ctx, entry))
		waitForMarkCalls(t, marker, 1)
		key := hybrid.logKey(entry.Timestamp, entry.ID)
		assert.Never(t, func() bool {
			_, err := objects.Get(ctx, key)
			return err != nil
		}, time.Second, 10*time.Millisecond, "the uploaded object must stay (mark calls: %d)", marker.callCount())
		// Close joins the worker, so result handling of every mark it took has
		// ended before the object is checked again.
		require.NoError(t, hybrid.Close(ctx))
		_, err := objects.Get(ctx, key)
		assert.NoError(t, err, "the uploaded object must stay after the worker stopped")
		assert.Zero(t, objects.deletes.Load(), "the mark path must not delete objects (mark calls: %d)", marker.callCount())
	})

	t.Run("RelayLog", func(t *testing.T) {
		marker := &scriptedMarker{missing: true}
		hybrid, objects, _ := newScriptedMarkHybrid(t, marker)
		ts := time.Now().UTC().Truncate(time.Millisecond)
		entry := relayLogWithBodies("missing-relay", ts, `{"query":"`+strings.Repeat("q", 2000)+`"}`, `{"results":"ok"}`)
		_, err := hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{entry})
		require.NoError(t, err)
		waitForMarkCalls(t, marker, 1)
		require.NoError(t, hybrid.Close(ctx))
		assert.Zero(t, objects.deletes.Load(), "the mark path must not delete a relay log's object")
		_, err = objects.Get(ctx, hybrid.relayLogKey(ts, entry.ID))
		assert.NoError(t, err, "the uploaded relay object must stay")
	})
}

// TestHybridRowStoresKeepPerRowMarkPath guards that the SQL row stores
// (SQLite and Postgres share RDBLogStore) do not take the batched has_object
// path: each upload worker still flips its own row after the Put, and the row
// ends flagged and hydrates.
func TestHybridRowStoresKeepPerRowMarkPath(t *testing.T) {
	_, batches := any(&RDBLogStore{}).(hasObjectMarker)
	require.False(t, batches, "RDBLogStore must not implement the batched marker")

	hybrid, inner, _ := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	require.Nil(t, hybrid.marker, "a SQLite inner store keeps the per-row flip")
	ctx := context.Background()
	entry := newChatLog("per-row-flip", "answer")
	require.NoError(t, hybrid.Create(ctx, entry))
	waitForOffload(t, inner, entry.ID)
	row, err := inner.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.Empty(t, row.OutputMessage, "the database row holds no reply once offloaded")
	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.OutputMessageParsed, "the row hydrates from its object")
	require.NotNil(t, found.OutputMessageParsed.Content)
	assert.Equal(t, "answer", *found.OutputMessageParsed.Content.ContentStr, "the reply comes back from the object")
	assert.Zero(t, hybrid.DroppedUploads())
}

// --- has_object mark worker cadence, backoff, buffer and Close ---

// fakeMarkClock is a settable clock for the mark worker.
type fakeMarkClock struct {
	mu sync.Mutex
	t  time.Time
}

// now returns the clock's time.
func (c *fakeMarkClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// advance moves the clock forward by d.
func (c *fakeMarkClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// cadenceMarker is a batching inner store that records each MarkHasObject
// call's table and size, fails the tables listed in failing, and, when block
// is set, waits on it or on ctx before answering.
type cadenceMarker struct {
	LogStore
	mu      sync.Mutex
	calls   []cadenceCall
	failing map[string]bool
	block   chan struct{}
}

// cadenceCall is one recorded MarkHasObject call.
type cadenceCall struct {
	table string
	size  int
	keys  []string
}

// MarkHasObject records the call, waits when blocked, and fails listed tables.
func (m *cadenceMarker) MarkHasObject(ctx context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	keys := make([]string, 0, len(marks))
	for _, mk := range marks {
		keys = append(keys, mk.Key)
	}
	m.mu.Lock()
	m.calls = append(m.calls, cadenceCall{table: table, size: len(marks), keys: keys})
	block := m.block
	fail := m.failing[table]
	m.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return HasObjectMarkResult{}, ctx.Err()
		}
	}
	if fail {
		return HasObjectMarkResult{}, errors.New("mark statement failed")
	}
	return HasObjectMarkResult{}, nil
}

// setFailing makes calls for table fail or succeed.
func (m *cadenceMarker) setFailing(table string, fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing == nil {
		m.failing = map[string]bool{}
	}
	m.failing[table] = fail
}

// snapshot returns the calls recorded so far.
func (m *cadenceMarker) snapshot() []cadenceCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cadenceCall(nil), m.calls...)
}

// callsFor counts the recorded calls for table.
func (m *cadenceMarker) callsFor(table string) int {
	n := 0
	for _, c := range m.snapshot() {
		if c.table == table {
			n++
		}
	}
	return n
}

// newCadenceHybrid builds a hybrid store over a SQLite store wrapped by
// marker, with the mark worker's options adjusted by tune. The worker's tick
// channel never fires unless tune sets one, so a test drives passes itself.
func newCadenceHybrid(t *testing.T, marker *cadenceMarker, clock *fakeMarkClock, tune func(*markWorkerOptions)) *HybridLogStore {
	t.Helper()
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	marker.LogStore = inner
	opts := defaultMarkWorkerOptions()
	opts.now = clock.now
	opts.tick = make(chan time.Time)
	opts.interval = 5 * time.Second // the mechanics below are checked on a 5s cadence
	if tune != nil {
		tune(&opts)
	}
	hybrid := newHybridLogStoreWithMarkOptions(marker, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, opts)
	closeHybridOnCleanup(t, hybrid)
	return hybrid
}

// testMark returns a mark of kind for id with a fixed timestamp and a key.
func testMark(kind uploadKind, id string) hasObjectMark {
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return hasObjectMark{kind: kind, logID: id, timestamp: ts, key: "test/" + markTable(kind) + "/" + id + ".json.gz"}
}

// TestHybridMarkWorkerDefaults pins the mark worker's limits.
func TestHybridMarkWorkerDefaults(t *testing.T) {
	opts := defaultMarkWorkerOptions()
	assert.Equal(t, 15*time.Second, opts.interval, "at most one statement per table every 15s")
	assert.Equal(t, 50_000, opts.bufferCap, "pending plus in-flight marks")
	assert.Equal(t, 256<<10, opts.maxBytes, "rendered SQL per statement")
	assert.Equal(t, 10*time.Second, opts.backoffMin)
	assert.Equal(t, 5*time.Minute, opts.backoffMax)
	assert.Equal(t, 30*time.Second, opts.closeBudget)
	assert.Positive(t, opts.statementCap)
}

// TestHybridMarkPassSendsOneStatementPerTable pins that one pass sends at most
// one statement per nonempty table, each of at most statementCap marks, and
// that marks beyond one statement wait for later passes without a catch-up
// send.
func TestHybridMarkPassSendsOneStatementPerTable(t *testing.T) {
	marker := &cadenceMarker{}
	clock := &fakeMarkClock{t: time.Now()}
	hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.statementCap = 10 })

	for i := range 25 {
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("cad-log-%d", i))))
	}
	for i := range 3 {
		require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, fmt.Sprintf("cad-agent-%d", i))))
	}
	assert.Empty(t, marker.snapshot(), "nothing is sent before a pass: no size-triggered flush")
	assert.Equal(t, 28, hybrid.pendingMarks())

	ctx := context.Background()
	hybrid.markPass(ctx)
	calls := marker.snapshot()
	require.Len(t, calls, 2, "one statement per nonempty table")
	sizes := map[string]int{calls[0].table: calls[0].size, calls[1].table: calls[1].size}
	assert.Equal(t, map[string]int{"logs": 10, "agent_logs": 3}, sizes)
	assert.Equal(t, 15, hybrid.pendingMarks())
	// expectedKeys returns the keys of marks first..last-1 of kind, in enqueue order.
	expectedKeys := func(kind uploadKind, prefix string, first, last int) []string {
		keys := make([]string, 0, last-first)
		for i := first; i < last; i++ {
			keys = append(keys, testMark(kind, fmt.Sprintf("%s-%d", prefix, i)).key)
		}
		return keys
	}
	assert.Equal(t, cadenceCall{table: "logs", size: 10, keys: expectedKeys(uploadKindLog, "cad-log", 0, 10)}, calls[0], "the oldest marks go first")
	assert.Equal(t, cadenceCall{table: "agent_logs", size: 3, keys: expectedKeys(uploadKindAgent, "cad-agent", 0, 3)}, calls[1])

	clock.advance(5 * time.Second)
	hybrid.markPass(ctx)
	clock.advance(5 * time.Second)
	hybrid.markPass(ctx)
	clock.advance(5 * time.Second)
	hybrid.markPass(ctx)
	calls = marker.snapshot()
	require.Len(t, calls, 4, "two more logs statements, then nothing is pending")
	assert.Equal(t, cadenceCall{table: "logs", size: 10, keys: expectedKeys(uploadKindLog, "cad-log", 10, 20)}, calls[2], "each mark is sent once, in order")
	assert.Equal(t, cadenceCall{table: "logs", size: 5, keys: expectedKeys(uploadKindLog, "cad-log", 20, 25)}, calls[3])
	assert.Zero(t, hybrid.pendingMarks())
	assert.Zero(t, hybrid.DroppedUploads())
}

// TestHybridMarkWorkerSkipsTicksMissedDuringAPass pins that a tick which
// arrived while a slow statement ran is not answered with a catch-up pass:
// the next statement waits for the next tick.
func TestHybridMarkWorkerSkipsTicksMissedDuringAPass(t *testing.T) {
	marker := &cadenceMarker{block: make(chan struct{})}
	clock := &fakeMarkClock{t: time.Now()}
	tick := make(chan time.Time, 1) // what time.Ticker gives: one buffered tick, the rest dropped
	passes := make(chan int, 4)     // the ticks still buffered when each pass ended
	hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) {
		o.statementCap, o.tick = 1, tick
		o.afterPass = func() { passes <- len(tick) }
	})

	for i := range 3 {
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("tick-%d", i))))
	}
	tick <- clock.now()
	require.Eventually(t, func() bool { return len(marker.snapshot()) == 1 }, 5*time.Second, time.Millisecond, "the first tick sends one statement")
	select { // a tick arrives while the statement is still running
	case tick <- clock.now():
	default:
	}
	close(marker.block)
	select {
	case buffered := <-passes:
		assert.Zero(t, buffered, "the tick missed during the pass was discarded before the worker could select again")
	case <-time.After(5 * time.Second):
		t.Fatal("the first pass did not complete")
	}
	assert.Len(t, marker.snapshot(), 1, "a tick missed during a slow statement starts no catch-up pass")
	clock.advance(5 * time.Second) // a fresh tick comes one interval later
	tick <- clock.now()
	require.Eventually(t, func() bool { return len(marker.snapshot()) == 2 }, 5*time.Second, time.Millisecond,
		"the next fresh tick sends the next statement")
}

// TestHybridMarkCadenceIsPerTable pins the cadence of each table to the start
// of its own last statement: when the first table's statement takes 4.9s, the
// second table starts at 4.9s, and the pass at 5s may start the first table
// again but not the second, which waits until 9.9s. The final pass at Close
// ignores the cadence.
func TestHybridMarkCadenceIsPerTable(t *testing.T) {
	marker := &cadenceMarker{block: make(chan struct{})}
	clock := &fakeMarkClock{t: time.Now()}
	hybrid := newCadenceHybrid(t, marker, clock, nil)
	ctx := context.Background()
	require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "per-table-log-1")))
	require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "per-table-agent-1")))

	done := make(chan struct{})
	var release sync.Once
	// Registered after the hybrid's cleanup, so it runs first: a failed
	// assertion still releases and joins the manual pass before Close.
	t.Cleanup(func() { release.Do(func() { close(marker.block) }); <-done })
	go func() { defer close(done); hybrid.markPass(ctx) }()
	require.Eventually(t, func() bool { return marker.callsFor("logs") == 1 }, 5*time.Second, time.Millisecond, "the logs statement starts")
	clock.advance(4900 * time.Millisecond) // the logs statement runs 4.9s
	release.Do(func() { close(marker.block) })
	<-done
	require.Equal(t, 1, marker.callsFor("agent_logs"), "agent_logs starts after the slow logs statement, at 4.9s")

	clock.advance(100 * time.Millisecond) // 5s: the next tick
	require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "per-table-log-2")))
	require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "per-table-agent-2")))
	hybrid.markPass(ctx)
	assert.Equal(t, 2, marker.callsFor("logs"), "logs last started at 0s, so it may start at 5s")
	assert.Equal(t, 1, marker.callsFor("agent_logs"), "agent_logs last started at 4.9s, so it must not start again at 5s")

	clock.advance(4899 * time.Millisecond) // 9.899s
	hybrid.markPass(ctx)
	assert.Equal(t, 1, marker.callsFor("agent_logs"), "still within 5s of agent_logs' last start")
	clock.advance(time.Millisecond) // 9.9s
	hybrid.markPass(ctx)
	assert.Equal(t, 2, marker.callsFor("agent_logs"), "5s after its last start, agent_logs may start again")

	require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "per-table-agent-3")))
	require.NoError(t, hybrid.Close(ctx))
	assert.Equal(t, 3, marker.callsFor("agent_logs"), "the final pass at Close ignores the cadence")
	assert.Zero(t, hybrid.DroppedUploads())
}

// clockMarker is a batching inner store that records the fake-clock time at
// which each statement starts and advances the clock by the duration listed
// for that table's next statement, as if the statement took that long.
type clockMarker struct {
	LogStore
	clock     *fakeMarkClock
	mu        sync.Mutex
	durations map[string][]time.Duration
	starts    map[string][]time.Time
}

// MarkHasObject records the start and takes the table's next duration.
func (m *clockMarker) MarkHasObject(_ context.Context, table string, _ []HasObjectMark) (HasObjectMarkResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.starts[table] = append(m.starts[table], m.clock.now())
	if d := m.durations[table]; len(d) > 0 {
		m.clock.advance(d[0])
		m.durations[table] = d[1:]
	}
	return HasObjectMarkResult{}, nil
}

// startsOf returns the recorded starts of table.
func (m *clockMarker) startsOf(table string) []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]time.Time(nil), m.starts[table]...)
}

// TestHybridMarkWakePeriod pins how often the worker wakes: a tenth of the
// interval, between 100ms and 1s.
func TestHybridMarkWakePeriod(t *testing.T) {
	assert.Equal(t, time.Second, markWakePeriod(15*time.Second))
	assert.Equal(t, 500*time.Millisecond, markWakePeriod(5*time.Second))
	assert.Equal(t, 100*time.Millisecond, markWakePeriod(500*time.Millisecond))
}

// TestHybridMarkTableStartsOneIntervalAfterItsLastStart pins that a table
// starts again one interval after its own last start, not two, when the worker
// wakes at markWakePeriod: logs takes 7s in the first pass and 1s in the
// second, so agent_logs starts at 7s, is refused at the 15s pass, and starts
// again at the first wake at or after 22s. It never starts twice within an
// interval.
func TestHybridMarkTableStartsOneIntervalAfterItsLastStart(t *testing.T) {
	const interval = 15 * time.Second
	clock := &fakeMarkClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	marker := &clockMarker{LogStore: inner, clock: clock,
		durations: map[string][]time.Duration{"logs": {7 * time.Second, time.Second}},
		starts:    map[string][]time.Time{}}
	opts := defaultMarkWorkerOptions()
	opts.now, opts.tick, opts.interval = clock.now, make(chan time.Time), interval
	hybrid := newHybridLogStoreWithMarkOptions(marker, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, opts)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	start := clock.now()
	seq := 0
	enqueueBoth := func() {
		seq++
		hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("wake-log-%d", seq)))
		hybrid.enqueueMark(testMark(uploadKindAgent, fmt.Sprintf("wake-agent-%d", seq)))
	}

	// The worker's passes: one at each wake, from 0s to 40s, with marks waiting
	// for both tables at every pass.
	wake := markWakePeriod(interval)
	for next := start; !next.After(start.Add(40 * time.Second)); next = next.Add(wake) {
		if now := clock.now(); now.Before(next) {
			clock.advance(next.Sub(now))
		}
		enqueueBoth()
		hybrid.markPass(context.Background())
	}
	agent := marker.startsOf("agent_logs")
	require.GreaterOrEqual(t, len(agent), 2)
	assert.Equal(t, 7*time.Second, agent[0].Sub(start), "agent_logs starts after the slow logs statement")
	gap := agent[1].Sub(agent[0])
	assert.GreaterOrEqual(t, gap, interval, "never twice within an interval")
	assert.LessOrEqual(t, gap, interval+time.Second, "agent_logs starts again one interval after its last start (within one 1s wake), not two")
	for _, table := range []string{"logs", "agent_logs"} {
		starts := marker.startsOf(table)
		for i := 1; i < len(starts); i++ {
			assert.GreaterOrEqual(t, starts[i].Sub(starts[i-1]), interval, "%s started twice within an interval", table)
		}
	}
}

// TestHybridMarkTickerWakesAtTheWakePeriod pins the period the worker's
// ticker is built with: the wake period, not the interval.
func TestHybridMarkTickerWakesAtTheWakePeriod(t *testing.T) {
	var asked []time.Duration
	orig := newMarkTicker
	newMarkTicker = func(d time.Duration) *time.Ticker {
		asked = append(asked, d)
		return orig(d)
	}
	t.Cleanup(func() { newMarkTicker = orig })
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	opts := defaultMarkWorkerOptions()
	opts.interval = 5 * time.Second
	hybrid := newHybridLogStoreWithMarkOptions(&cadenceMarker{LogStore: inner}, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, opts)
	require.NoError(t, hybrid.Close(context.Background()))
	assert.Equal(t, []time.Duration{500 * time.Millisecond}, asked, "the worker wakes every tenth of the interval")
}

// TestHybridMarkSlowStatementPacesFromItsEnd pins the cadence after a
// statement slower than the interval: with a 5s interval, a 7s statement
// started at 0s is followed by the table's next statement at 12s, one interval
// after it finished, and a 1s statement started then is followed 5s after its
// start.
func TestHybridMarkSlowStatementPacesFromItsEnd(t *testing.T) {
	const interval = 5 * time.Second
	clock := &fakeMarkClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	marker := &clockMarker{LogStore: inner, clock: clock,
		durations: map[string][]time.Duration{"logs": {7 * time.Second, time.Second}},
		starts:    map[string][]time.Time{}}
	opts := defaultMarkWorkerOptions()
	opts.now, opts.tick, opts.interval = clock.now, make(chan time.Time), interval
	hybrid := newHybridLogStoreWithMarkOptions(marker, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, opts)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	start := clock.now()
	seq := 0
	wake := markWakePeriod(interval)
	for next := start; !next.After(start.Add(20 * time.Second)); next = next.Add(wake) {
		if now := clock.now(); now.Before(next) {
			clock.advance(next.Sub(now))
		}
		seq++
		hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("slow-end-%d", seq)))
		hybrid.markPass(context.Background())
	}
	starts := marker.startsOf("logs")
	require.GreaterOrEqual(t, len(starts), 3)
	assert.Equal(t, 12*time.Second, starts[1].Sub(start), "after a 7s statement the next starts one interval after it finished, not at 7.5s")
	assert.Equal(t, 17*time.Second, starts[2].Sub(start), "after a 1s statement the next starts one interval after its start")
}

// TestHybridMarkLogsRefusedMarksOncePerPass pins that marks refused at
// admission are reported by the next pass in one warning with their count,
// and that a pass with no refusals since the last one logs nothing.
func TestHybridMarkLogsRefusedMarksOncePerPass(t *testing.T) {
	marker := &cadenceMarker{}
	clock := &fakeMarkClock{t: time.Now()}
	logger := &refusalRecordingLogger{}
	inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
	require.NoError(t, err)
	marker.LogStore = inner
	opts := defaultMarkWorkerOptions()
	opts.now, opts.tick, opts.bufferCap, opts.interval = clock.now, make(chan time.Time), 1, 5*time.Second
	hybrid := newHybridLogStoreWithMarkOptions(marker, objectstore.NewInMemoryObjectStore(), "test", logger, opts)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })

	for i := range 3 {
		hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("refused-%d", i)))
	}
	assert.Empty(t, logger.lines(), "nothing is logged on the upload path")
	hybrid.markPass(context.Background())
	require.Len(t, logger.lines(), 1, "one warning for the pass")
	assert.Contains(t, logger.lines()[0], "2 marks were dropped")
	clock.advance(5 * time.Second)
	hybrid.markPass(context.Background())
	assert.Len(t, logger.lines(), 1, "no refusal since the last pass, no new warning")
}

// refusalRecordingLogger records the warnings about refused marks.
type refusalRecordingLogger struct {
	hybridTestLogger
	mu    sync.Mutex
	warns []string
}

// Warn records a warning about the full mark buffer.
func (l *refusalRecordingLogger) Warn(msg string, args ...any) {
	line := fmt.Sprintf(msg, args...)
	if !strings.Contains(line, "buffer was full") {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, line)
}

// lines returns the recorded warnings.
func (l *refusalRecordingLogger) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
}

// TestHybridMarkBackoffPerTable pins the per-table backoff after a failed
// statement: the table is skipped for 10s, then 20s, 40s and so on up to
// 5 minutes, reset by the first success, while other tables keep their normal
// cadence. Each failed statement's marks are dropped and counted, not retried.
func TestHybridMarkBackoffPerTable(t *testing.T) {
	marker := &cadenceMarker{}
	marker.setFailing("logs", true)
	clock := &fakeMarkClock{t: time.Now()}
	hybrid := newCadenceHybrid(t, marker, clock, nil)
	ctx := context.Background()
	seq := 0
	enqueueBoth := func() {
		seq++
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("bo-log-%d", seq))))
		require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, fmt.Sprintf("bo-agent-%d", seq))))
	}

	enqueueBoth()
	hybrid.markPass(ctx)
	require.Equal(t, 1, marker.callsFor("logs"))
	require.Equal(t, 1, marker.callsFor("agent_logs"))
	dropped := int64(1)
	require.Equal(t, dropped, hybrid.DroppedUploads(), "the failed statement's mark is dropped and counted")

	for _, wait := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute} {
		logsBefore, agentBefore := marker.callsFor("logs"), marker.callsFor("agent_logs")
		clock.advance(wait - time.Millisecond)
		enqueueBoth()
		hybrid.markPass(ctx)
		assert.Equal(t, logsBefore, marker.callsFor("logs"), "logs is still backing off %s after its failure", wait-time.Millisecond)
		assert.Equal(t, agentBefore+1, marker.callsFor("agent_logs"), "another table is not delayed by the backoff")
		clock.advance(time.Millisecond)
		hybrid.markPass(ctx)
		assert.Equal(t, logsBefore+1, marker.callsFor("logs"), "logs is tried again once %s has passed", wait)
		dropped++
		assert.Equal(t, dropped, hybrid.DroppedUploads())
	}

	// A success resets the backoff: the next failure backs off 10s again.
	marker.setFailing("logs", false)
	clock.advance(5 * time.Minute)
	enqueueBoth()
	hybrid.markPass(ctx)
	marker.setFailing("logs", true)
	clock.advance(5 * time.Second)
	enqueueBoth()
	before := marker.callsFor("logs")
	hybrid.markPass(ctx)
	require.Equal(t, before+1, marker.callsFor("logs"), "no backoff after a success")
	clock.advance(10*time.Second - time.Millisecond)
	enqueueBoth()
	hybrid.markPass(ctx)
	assert.Equal(t, before+1, marker.callsFor("logs"), "the backoff starts again at 10s")
	clock.advance(time.Millisecond)
	hybrid.markPass(ctx)
	assert.Equal(t, before+2, marker.callsFor("logs"))
}

// TestHybridMarkBufferCapDropsWithoutBlockingUploads pins admission: a mark
// arriving when the buffer (pending plus in-flight marks) is full is dropped
// and counted at once, so an upload worker never waits on the mark worker
// while it holds its payload.
func TestHybridMarkBufferCapDropsWithoutBlockingUploads(t *testing.T) {
	t.Run("AdmissionCountsPendingAndInFlight", func(t *testing.T) {
		marker := &cadenceMarker{block: make(chan struct{})}
		clock := &fakeMarkClock{t: time.Now()}
		// A cap of 6 lets one table hold 3.
		hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.bufferCap = 6; o.statementCap = 2 })
		admitted := 0
		for i := range 5 {
			if hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("cap-%d", i))) {
				admitted++
			}
		}
		assert.Equal(t, 3, admitted, "a table holds at most half of the buffer")
		assert.Equal(t, int64(2), hybrid.DroppedUploads(), "each refused mark is counted")

		done := make(chan struct{})
		var release sync.Once
		go func() { defer close(done); hybrid.markPass(context.Background()) }()
		// Registered after the hybrid's cleanup, so it runs first: the manual
		// pass is released and joined even when an assertion below fails.
		t.Cleanup(func() { release.Do(func() { close(marker.block) }); <-done })
		require.Eventually(t, func() bool { return len(marker.snapshot()) == 1 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, 3, hybrid.pendingMarks(), "marks in flight still count against the cap")
		assert.False(t, hybrid.enqueueMark(testMark(uploadKindLog, "cap-in-flight")), "the cap includes the statement in flight")
		release.Do(func() { close(marker.block) })
		<-done
		assert.Equal(t, 1, hybrid.pendingMarks())
		assert.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "cap-after")))
		for i := range 3 {
			require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, fmt.Sprintf("cap-agent-%d", i))))
		}
		assert.Equal(t, 5, hybrid.pendingMarks())
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "cap-log-last")))
		assert.False(t, hybrid.enqueueMark(testMark(uploadKindMCP, "cap-global")), "the global cap still holds")
	})

	t.Run("UploadWorkersFinishWhileMarksAreRefused", func(t *testing.T) {
		marker := &cadenceMarker{}
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.bufferCap = 1 })
		entries := []*Log{newChatLog("cap-up-1", "a"), newChatLog("cap-up-2", "b"), newChatLog("cap-up-3", "c")}
		require.NoError(t, hybrid.BatchCreateIfNotExists(context.Background(), entries))
		require.Eventually(t, func() bool {
			return hybrid.queuedUploads() == 0 && hybrid.pendingBytes.Load() == 0
		}, 10*time.Second, 5*time.Millisecond, "every upload finishes and releases its payload while the mark buffer is full")
		assert.Equal(t, int64(2), hybrid.DroppedUploads(), "the two marks that did not fit are counted")
		assert.Equal(t, 1, hybrid.pendingMarks())
	})
}

// TestHybridMarkHealthyTableAdmittedWhileAnotherBacksOff pins the per-table
// share of the mark buffer: a table in backoff fills at most half of it, so a
// fresh mark of another table is still admitted and sent on the next pass.
func TestHybridMarkHealthyTableAdmittedWhileAnotherBacksOff(t *testing.T) {
	marker := &cadenceMarker{}
	marker.setFailing("logs", true)
	clock := &fakeMarkClock{t: time.Now()}
	hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.bufferCap = 4 })
	ctx := context.Background()
	require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "share-log-0")))
	hybrid.markPass(ctx) // logs fails and backs off
	require.Equal(t, 1, marker.callsFor("logs"))
	for i := 1; i <= 4; i++ {
		hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("share-log-%d", i)))
	}
	assert.Equal(t, 2, hybrid.pendingMarks(), "logs holds at most half of the buffer while it backs off")
	require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "share-agent")), "a healthy table is still admitted")
	clock.advance(5 * time.Second)
	hybrid.markPass(ctx)
	assert.Equal(t, 1, marker.callsFor("agent_logs"), "and its mark is sent on the next pass")
	assert.Equal(t, 1, marker.callsFor("logs"), "logs is still backing off")
}

// TestHybridMarkStatementByteBound pins the rendered-size bound: a statement
// closes once the next mark would take its estimated SQL past maxBytes, and
// the remaining marks wait for the next pass. Two runs send the same ids under
// one fixed limit, with short and with long agent keys: the long keys must
// split the marks into smaller statements, and no statement may hold more key
// bytes than the limit.
func TestHybridMarkStatementByteBound(t *testing.T) {
	const maxBytes = 1000
	statements := func(keyLen int) []int {
		marker := &cadenceMarker{}
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) {
			o.statementCap = 1000
			o.maxBytes = maxBytes
		})
		for i := range 10 {
			m := testMark(uploadKindAgent, fmt.Sprintf("bytes-%d", i))
			m.key = "test/agent_logs/" + strings.Repeat("k", keyLen) + fmt.Sprintf("-%d.json.gz", i)
			require.True(t, hybrid.enqueueMark(m))
		}
		ctx := context.Background()
		for pass := 0; pass < 20 && hybrid.pendingMarks() > 0; pass++ {
			hybrid.markPass(ctx)
			clock.advance(5 * time.Second)
		}
		require.Zero(t, hybrid.pendingMarks(), "every mark is sent across the passes")
		var sizes []int
		total := 0
		for _, c := range marker.snapshot() {
			sizes = append(sizes, c.size)
			total += c.size
		}
		require.Equal(t, 10, total, "every mark is sent once")
		return sizes
	}
	short, long := statements(10), statements(300)
	for _, size := range long {
		assert.LessOrEqual(t, size*300, maxBytes, "a statement of long keys holds no more key bytes than the limit: %v", long)
	}
	assert.Greater(t, short[0], long[0], "longer keys close a statement earlier: short %v, long %v", short, long)
}

// TestHybridMarkCloseIsBounded pins shutdown: after the uploads finish, Close
// stops admission and makes one final pass of at most one statement per table
// under one budget (the earlier of the caller's deadline and closeBudget),
// skips a table in backoff, and counts and releases whatever is left.
func TestHybridMarkCloseIsBounded(t *testing.T) {
	t.Run("SlowStoreBoundedByBudget", func(t *testing.T) {
		marker := &cadenceMarker{block: make(chan struct{})} // never released: only the budget ends it
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.closeBudget = 200 * time.Millisecond; o.statementCap = 1 })
		for i := range 2 {
			require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, fmt.Sprintf("close-log-%d", i))))
			require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, fmt.Sprintf("close-agent-%d", i))))
		}
		start := time.Now()
		require.NoError(t, hybrid.Close(context.Background()))
		assert.Less(t, time.Since(start), 3*time.Second, "Close is bounded by the final-pass budget")
		assert.Equal(t, 1, marker.callsFor("logs"), "the final pass started the blocked logs statement, and only one")
		assert.LessOrEqual(t, marker.callsFor("agent_logs"), 1)
		assert.Equal(t, int64(4), hybrid.DroppedUploads(), "everything not applied is counted")
		assert.Zero(t, hybrid.pendingMarks(), "everything left is released")
		assert.False(t, hybrid.enqueueMark(testMark(uploadKindLog, "after-close")), "admission stops at Close")
	})

	t.Run("CallerDeadlineEarlierThanBudget", func(t *testing.T) {
		marker := &cadenceMarker{block: make(chan struct{})}
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, nil) // 30s budget
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "close-deadline")))
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_ = hybrid.Close(ctx)
		assert.Less(t, time.Since(start), 3*time.Second, "the caller's deadline bounds the final pass")
		assert.Equal(t, 1, marker.callsFor("logs"), "the final pass started the blocked statement before the deadline ended it")
		assert.Equal(t, int64(1), hybrid.DroppedUploads())
	})

	t.Run("CloseDuringARunningPass", func(t *testing.T) {
		marker := &cadenceMarker{block: make(chan struct{})} // never released: only cancellation ends it
		clock := &fakeMarkClock{t: time.Now()}
		tick := make(chan time.Time, 1)
		hybrid := newCadenceHybrid(t, marker, clock, func(o *markWorkerOptions) { o.closeBudget = 200 * time.Millisecond; o.tick = tick })
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "close-running-log")))
		require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "close-running-agent")))
		tick <- clock.now()
		require.Eventually(t, func() bool { return marker.callsFor("logs") == 1 }, 5*time.Second, time.Millisecond, "a regular pass is running a statement")
		start := time.Now()
		require.NoError(t, hybrid.Close(context.Background()))
		assert.Less(t, time.Since(start), 3*time.Second, "Close cancels the running statement once its budget ends")
		assert.Equal(t, 1, marker.callsFor("logs"), "the cancelled logs statement is not sent again")
		assert.Equal(t, int64(2), hybrid.DroppedUploads(), "the cancelled statement's mark and the one left behind are counted")
		assert.Zero(t, hybrid.pendingMarks())
	})

	t.Run("TableInBackoffIsSkipped", func(t *testing.T) {
		marker := &cadenceMarker{}
		marker.setFailing("logs", true)
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, nil)
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "bo-close-1")))
		hybrid.markPass(context.Background())
		require.Equal(t, 1, marker.callsFor("logs"))
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "bo-close-2")))
		require.True(t, hybrid.enqueueMark(testMark(uploadKindAgent, "bo-close-agent")))
		require.NoError(t, hybrid.Close(context.Background()))
		assert.Equal(t, 1, marker.callsFor("logs"), "a table in backoff gets no statement in the final pass")
		assert.Equal(t, 1, marker.callsFor("agent_logs"))
		assert.Equal(t, int64(2), hybrid.DroppedUploads(), "the failed mark and the one left behind are counted")
	})
}

// --- Close with nothing pending, and a Postgres inner store ---

// closeProbeMarker is an inner store that also batches has_object flips,
// counting the batches it is asked to apply and applying none.
type closeProbeMarker struct {
	LogStore
	calls atomic.Int32
}

// MarkHasObject counts the call and applies nothing.
func (m *closeProbeMarker) MarkHasObject(context.Context, string, []HasObjectMark) (HasObjectMarkResult, error) {
	m.calls.Add(1)
	return HasObjectMarkResult{}, nil
}

// errorCountingLogger is hybridTestLogger counting its Error lines.
type errorCountingLogger struct {
	hybridTestLogger
	errors atomic.Int32
}

// Error counts the line.
func (l *errorCountingLogger) Error(string, ...any) { l.errors.Add(1) }

// TestHybridCloseWithNothingPendingReturnsAtOnce: closing a hybrid store that
// has no upload or flip pending returns nil at once, sends no has_object
// batch and logs no error, both with a batching inner store and with the
// per-row flip.
func TestHybridCloseWithNothingPendingReturnsAtOnce(t *testing.T) {
	newInner := func(t *testing.T) LogStore {
		inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "close.db")}, hybridTestLogger{})
		require.NoError(t, err)
		return inner
	}

	t.Run("BatchingInnerStore", func(t *testing.T) {
		marker := &closeProbeMarker{LogStore: newInner(t)}
		logger := &errorCountingLogger{}
		hybrid := newHybridLogStore(marker, objectstore.NewInMemoryObjectStore(), "test", logger, nil, nil)
		closeHybridOnCleanup(t, hybrid)
		require.NotNil(t, hybrid.marker, "the inner store batches flips")
		start := time.Now()
		require.NoError(t, hybrid.Close(context.Background()))
		assert.Less(t, time.Since(start), time.Second, "nothing pending, so Close does not wait")
		assert.Zero(t, marker.calls.Load(), "no has_object batch is sent")
		assert.Zero(t, logger.errors.Load(), "no error is logged")
	})

	t.Run("PerRowFlip", func(t *testing.T) {
		logger := &errorCountingLogger{}
		hybrid := newHybridLogStore(newInner(t), objectstore.NewInMemoryObjectStore(), "test", logger, nil, nil)
		closeHybridOnCleanup(t, hybrid)
		require.Nil(t, hybrid.marker)
		start := time.Now()
		require.NoError(t, hybrid.Close(context.Background()))
		assert.Less(t, time.Since(start), time.Second, "nothing pending, so Close does not wait")
		assert.Zero(t, logger.errors.Load(), "no error is logged")
	})
}

// TestHybridOverPostgresOffloadsAndFlagsRows: over a Postgres inner store, the
// hybrid store keeps the per-row flip, offloads a log's payload, sets
// has_object on its row, reads the payload back, and closes cleanly.
func TestHybridOverPostgresOffloadsAndFlagsRows(t *testing.T) {
	inner, _ := setupRetentionPostgres(t, 0, 0)
	objects := objectstore.NewInMemoryObjectStore()
	// The fixture owns the pool and truncates logs through it at cleanup, so
	// the hybrid gets a wrapper whose Close leaves the pool open.
	hybrid := newHybridLogStore(sharedInner{inner}, objects, "test", hybridTestLogger{}, nil, nil)
	closeHybridOnCleanup(t, hybrid)
	require.Nil(t, hybrid.marker, "a Postgres inner store keeps the per-row flip")
	ctx := context.Background()

	entry := newChatLog("postgres-hybrid-flip", "answer from postgres")
	require.NoError(t, hybrid.Create(ctx, entry))
	waitForOffload(t, inner, entry.ID)
	row, err := inner.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.True(t, row.HasObject)
	assert.Empty(t, row.OutputMessage, "the database row holds no reply once offloaded")
	found, err := hybrid.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.OutputMessageParsed, "the row hydrates from its object")
	require.NotNil(t, found.OutputMessageParsed.Content)
	assert.Equal(t, "answer from postgres", *found.OutputMessageParsed.Content.ContentStr, "the reply comes back from the object")
	assert.Zero(t, hybrid.DroppedUploads())
	require.NoError(t, hybrid.Close(ctx))
}

// skippingMarker is a batching inner store that confirms every mark it gets
// but reports one of each call as skipped.
type skippingMarker struct {
	LogStore
}

// MarkHasObject reports one mark of the call as skipped.
func (m *skippingMarker) MarkHasObject(_ context.Context, _ string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	return HasObjectMarkResult{Skipped: min(1, len(marks))}, nil
}

// TestHybridMarkCountsSkippedAndOversizedMarks pins that a mark the store
// skips is counted as a dropped upload, and that a mark too large for one
// statement on its own is refused at admission and counted, never sent.
func TestHybridMarkCountsSkippedAndOversizedMarks(t *testing.T) {
	t.Run("SkippedByTheStore", func(t *testing.T) {
		inner, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "hybrid.db")}, hybridTestLogger{})
		require.NoError(t, err)
		opts := defaultMarkWorkerOptions()
		opts.tick = make(chan time.Time)
		hybrid := newHybridLogStoreWithMarkOptions(&skippingMarker{LogStore: inner}, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, opts)
		t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "skipped-1")))
		require.True(t, hybrid.enqueueMark(testMark(uploadKindLog, "skipped-2")))
		hybrid.markPass(context.Background())
		assert.Equal(t, int64(1), hybrid.DroppedUploads(), "only the mark the store skipped is counted, not the whole call")
	})

	t.Run("TooLargeForOneStatement", func(t *testing.T) {
		marker := &cadenceMarker{}
		clock := &fakeMarkClock{t: time.Now()}
		hybrid := newCadenceHybrid(t, marker, clock, nil)
		t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
		// Size the key so the statement header plus the mark's tuple lands
		// exactly on the limit, then one byte over it.
		header := hybrid.markHeaderBytes(markTableIndex(uploadKindAgent))
		sized := func(id string, over int) hasObjectMark {
			m := testMark(uploadKindAgent, id)
			m.key = ""
			m.key = strings.Repeat("k", hybrid.markOpts.maxBytes-header-markSQLBytes(m)+over)
			require.Equal(t, hybrid.markOpts.maxBytes+over, header+markSQLBytes(m))
			return m
		}
		assert.False(t, hybrid.enqueueMark(sized("huge", 1)), "a mark one byte past a statement, header included, is refused")
		assert.Equal(t, int64(1), hybrid.DroppedUploads())
		assert.True(t, hybrid.enqueueMark(sized("fits", 0)), "a mark that fills a statement exactly is admitted")
		hybrid.markPass(context.Background())
		calls := marker.snapshot()
		require.Len(t, calls, 1, "only the mark at the limit is sent")
		assert.Equal(t, 1, calls[0].size)
		assert.Equal(t, int64(1), hybrid.DroppedUploads())
	})
}
