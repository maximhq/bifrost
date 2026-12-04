package logstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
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
	deadline := time.Now().Add(5 * time.Second)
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
	require.NotNil(t, us.markQueue, "the inner store takes the batched flip path")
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
