package logstore

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type asyncTestLogger struct{}

func (asyncTestLogger) Debug(string, ...any)                   {}
func (asyncTestLogger) Info(string, ...any)                    {}
func (asyncTestLogger) Warn(string, ...any)                    {}
func (asyncTestLogger) Error(string, ...any)                   {}
func (asyncTestLogger) Fatal(string, ...any)                   {}
func (asyncTestLogger) SetLevel(schemas.LogLevel)              {}
func (asyncTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (asyncTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// testGovernanceStore resolves key values to key IDs from a fixed table.
type testGovernanceStore struct {
	virtualKeyIDs map[string]string
}

// VirtualKeyID returns the ID the table holds for value.
func (t *testGovernanceStore) VirtualKeyID(_ context.Context, value string) (string, bool) {
	id, ok := t.virtualKeyIDs[value]
	return id, ok
}

func newTestAsyncExecutor(t *testing.T) *AsyncJobExecutor {
	t.Helper()
	ctx := context.Background()

	// File-backed store: some tests below poll the job row from the test
	// goroutine while executeJob writes from another, and a :memory: DSN
	// gives each pooled connection its own database.
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{
		Path: filepath.Join(t.TempDir(), "asyncjob.db"),
	}, asyncTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(ctx) })

	govStore := &testGovernanceStore{
		virtualKeyIDs: map[string]string{"sk-bf-test": "vk-123", "sk-bf-other": "vk-456"},
	}

	return NewAsyncJobExecutor(store, govStore, nil, nil, asyncTestLogger{})
}

// waitForJobCompletion polls until the operation callback has been invoked.
func waitForJobCompletion(t *testing.T, done *atomic.Bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if done.Load() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for async job execution")
}

// waitForJobStatus polls FindAsyncJobByID until the job reaches a terminal
// status (completed or failed), or times out. This avoids a fragile time.Sleep
// between the operation callback completing and the DB update finishing.
// Processing is intermediate and must not be treated as terminal.
func waitForJobStatus(t *testing.T, store LogStore, jobID string) *AsyncJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, err := store.FindAsyncJobByID(context.Background(), jobID)
		if err == nil && (job.Status == schemas.AsyncJobStatusCompleted || job.Status == schemas.AsyncJobStatusFailed) {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for async job to reach terminal status")
	return nil
}

func TestSubmitJob_PropagatesContextValues(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	capturedCtx := schemas.NewBifrostContext(context.Background(), time.Now().Add(1*time.Minute))
	capturedCtx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	capturedCtx.SetValue(schemas.BifrostContextKey("x-bf-eh-custom"), "custom-value")
	capturedCtx.SetValue(schemas.BifrostContextKey("x-bf-prom-env"), "production")
	var done atomic.Bool

	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		capturedCtx = bgCtx
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(capturedCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	assert.Equal(t, "sk-bf-test", capturedCtx.Value(schemas.BifrostContextKeyVirtualKey))
	assert.Equal(t, "production", capturedCtx.Value(schemas.BifrostContextKey("x-bf-prom-env")))
	assert.Equal(t, "custom-value", capturedCtx.Value(schemas.BifrostContextKey("x-bf-eh-custom")))
	assert.Equal(t, true, capturedCtx.Value(schemas.BifrostIsAsyncRequest))
}

// TestJobIsTiedToTheKeyThatSubmittedIt checks that a job records the ID of the key whose value
// submitted it, and that retrieving it needs a value of that same key: another key's value is a
// mismatch and a value no key has is not found.
func TestJobIsTiedToTheKeyThatSubmittedIt(t *testing.T) {
	executor := newTestAsyncExecutor(t)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(1*time.Minute))
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	var done atomic.Bool
	operation := func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(ctx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job.VirtualKeyID)
	assert.Equal(t, "vk-123", *job.VirtualKeyID, "the job records the submitting key's ID")
	waitForJobCompletion(t, &done)

	value := "sk-bf-test"
	got, err := executor.RetrieveJob(context.Background(), job.ID, &value, schemas.ChatCompletionRequest)
	require.NoError(t, err, "the submitting key retrieves its job")
	assert.Equal(t, job.ID, got.ID)
	other := "sk-bf-other"
	_, err = executor.RetrieveJob(context.Background(), job.ID, &other, schemas.ChatCompletionRequest)
	require.EqualError(t, err, "virtual key mismatch", "another key's value does not retrieve it")
	unknown := "sk-bf-unknown"
	_, err = executor.RetrieveJob(context.Background(), job.ID, &unknown, schemas.ChatCompletionRequest)
	require.EqualError(t, err, "virtual key not found")
}

// TestSubmitJob_PropagatesGrant covers the same gap realtime turn contexts already guard against
// (see newRealtimeTurnContext): the background context executeJob builds is new, so a grant
// settled on the submit call's context must be carried over explicitly, not assumed to survive
// GetUserValues — Grant lives on its own field, not the user-values map.
func TestSubmitJob_PropagatesGrant(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	submitCtx := schemas.NewBifrostContext(context.Background(), time.Now().Add(1*time.Minute))
	submitCtx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	g := grant.New()
	g.SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-test"), nil, nil, nil, nil, nil, nil))
	require.True(t, submitCtx.SetGrant(g))

	var gotGrant schemas.Grant
	var done atomic.Bool

	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		gotGrant = bgCtx.Grant()
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(submitCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	require.NotNil(t, gotGrant, "background context lost the grant settled on the submit call's context")
	assert.Same(t, g, gotGrant, "background context must carry the submit call's grant, not a copy")
	assert.Equal(t, "sk-bf-test", gotGrant.Identity().Credential().Value)
}

func TestSubmitJob_StoresRequestID(t *testing.T) {
	// File-backed store: the test polls the job row across goroutines, and a
	// :memory: DSN gives each pooled connection its own database.
	executor := newWebhookTestExecutor(t, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-123")

	job, err := executor.SubmitJob(ctx, 3600, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	}, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	assert.Equal(t, "req-123", job.RequestID, "the submit call's request id keys the job's LLM log entry")

	stored := waitForJobStatus(t, executor.logstore, job.ID)
	assert.Equal(t, "req-123", stored.RequestID)
}

func TestSubmitJob_NilContextValues(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	var capturedCtx *schemas.BifrostContext
	var done atomic.Bool

	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		capturedCtx = bgCtx
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(capturedCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	assert.NotNil(t, capturedCtx)
	assert.Equal(t, true, capturedCtx.Value(schemas.BifrostIsAsyncRequest))
}

func TestSubmitJob_EmptyContextValues(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	var capturedCtx *schemas.BifrostContext
	var done atomic.Bool

	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		capturedCtx = bgCtx
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(capturedCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	assert.NotNil(t, capturedCtx)
	assert.Equal(t, true, capturedCtx.Value(schemas.BifrostIsAsyncRequest))
}

func TestSubmitJob_AsyncFlagOverridesContextValues(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	inputCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	inputCtx.SetValue(schemas.BifrostIsAsyncRequest, false)

	var capturedCtx *schemas.BifrostContext
	var done atomic.Bool
	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		capturedCtx = bgCtx
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}

	job, err := executor.SubmitJob(inputCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	// BifrostIsAsyncRequest must be true — set AFTER restoring context values
	assert.Equal(t, true, capturedCtx.Value(schemas.BifrostIsAsyncRequest))
}

func TestSubmitJob_OperationFailure_PreservesContext(t *testing.T) {
	executor := newTestAsyncExecutor(t)

	inputCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	inputCtx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")

	var capturedCtx *schemas.BifrostContext
	var done atomic.Bool

	statusCode := fasthttp.StatusBadRequest
	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		capturedCtx = bgCtx
		done.Store(true)
		return nil, &schemas.BifrostError{
			StatusCode: &statusCode,
			Error:      &schemas.ErrorField{Message: "test error"},
		}
	}

	job, err := executor.SubmitJob(inputCtx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	waitForJobCompletion(t, &done)

	// Context values should still be available even when operation fails
	assert.Equal(t, "sk-bf-test", capturedCtx.Value(schemas.BifrostContextKeyVirtualKey))
	assert.Equal(t, true, capturedCtx.Value(schemas.BifrostIsAsyncRequest))

	// Verify job was marked as failed — poll until DB update completes
	retrievedJob := waitForJobStatus(t, executor.logstore, job.ID)
	assert.Equal(t, schemas.AsyncJobStatusFailed, retrievedJob.Status)
}

// recordingWebhookDispatcher captures every terminal-state notification.
type recordingWebhookDispatcher struct {
	mu   sync.Mutex
	jobs []AsyncJob
}

func (r *recordingWebhookDispatcher) EnqueueJobEvent(_ context.Context, job *AsyncJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, *job)
}

func (r *recordingWebhookDispatcher) enqueued() []AsyncJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AsyncJob(nil), r.jobs...)
}

// waitForWebhookEnqueue polls until the dispatcher has received n
// notifications; the enqueue happens right after the terminal DB update, so
// terminal job status alone does not guarantee it already fired.
func waitForWebhookEnqueue(t *testing.T, dispatcher *recordingWebhookDispatcher, n int) []AsyncJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if jobs := dispatcher.enqueued(); len(jobs) >= n {
			return jobs
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for webhook enqueue")
	return nil
}

// newWebhookTestExecutor builds an executor over a file-backed SQLite store:
// tests below poll job rows from the test goroutine while executeJob writes
// from another, and a :memory: DSN gives each pooled connection its own
// database.
func newWebhookTestExecutor(t *testing.T, dispatcher WebhookDispatcher) *AsyncJobExecutor {
	t.Helper()
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{
		Path: filepath.Join(t.TempDir(), "asyncwebhooks.db"),
	}, asyncTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(ctx) })
	return NewAsyncJobExecutor(store, &testGovernanceStore{}, dispatcher, testWebhookManager{}, asyncTestLogger{})
}

// testWebhookManager resolves the single endpoint used by webhook tests.
type testWebhookManager struct{}

func (testWebhookManager) WebhookEndpointByName(name string) (*configstoreTables.TableWebhookEndpoint, bool) {
	switch name {
	case "receiver":
		return &configstoreTables.TableWebhookEndpoint{ID: "ep-1", Name: "receiver"}, true
	case "off":
		return &configstoreTables.TableWebhookEndpoint{ID: "ep-2", Name: "off", Disabled: true}, true
	default:
		return nil, false
	}
}

func submitWebhookTestJob(t *testing.T, executor *AsyncJobExecutor, operation AsyncOperation) *AsyncJob {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAsyncWebhookEndpoint, "receiver")
	job, err := executor.SubmitJob(ctx, 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

func TestSubmitJob_StampsWebhookEndpointID(t *testing.T) {
	// A non-nil dispatcher is required to reach endpoint-name resolution: the
	// submit path fails fast when delivery is unwired, before stamping.
	executor := newWebhookTestExecutor(t, &recordingWebhookDispatcher{})

	job := submitWebhookTestJob(t, executor, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	})
	require.NotNil(t, job.WebhookEndpointID)
	assert.Equal(t, "ep-1", *job.WebhookEndpointID)

	stored := waitForJobStatus(t, executor.logstore, job.ID)
	require.NotNil(t, stored.WebhookEndpointID, "the endpoint reference must be persisted on the job row")
	assert.Equal(t, "ep-1", *stored.WebhookEndpointID)
}

func TestSubmitJob_RejectsUnusableWebhookReference(t *testing.T) {
	// A non-nil dispatcher lets the submit path reach WebhookEndpointByName so
	// the unknown/disabled reference branches are exercised rather than short-
	// circuiting on the fail-fast "dispatcher not available" guard.
	executor := newWebhookTestExecutor(t, &recordingWebhookDispatcher{})

	operation := func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	}
	for name, reference := range map[string]string{"unknown": "no-such-endpoint", "disabled": "off"} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyAsyncWebhookEndpoint, reference)
			job, err := executor.SubmitJob(ctx, 3600, operation, schemas.ChatCompletionRequest)
			require.Error(t, err)
			assert.Nil(t, job)
		})
	}
}

func TestSubmitJob_NoWebhookWithoutContextValue(t *testing.T) {
	dispatcher := &recordingWebhookDispatcher{}
	executor := newWebhookTestExecutor(t, dispatcher)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	job, err := executor.SubmitJob(ctx, 3600, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	}, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	assert.Nil(t, job.WebhookEndpointID)

	waitForJobStatus(t, executor.logstore, job.ID)
	assert.Empty(t, dispatcher.enqueued(), "jobs without a webhook reference must not notify")
}

func TestExecuteJob_WebhookEnqueuedOnSuccess(t *testing.T) {
	dispatcher := &recordingWebhookDispatcher{}
	executor := newWebhookTestExecutor(t, dispatcher)

	job := submitWebhookTestJob(t, executor, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	})

	enqueued := waitForWebhookEnqueue(t, dispatcher, 1)
	require.Len(t, enqueued, 1)
	assert.Equal(t, job.ID, enqueued[0].ID)
	assert.Equal(t, schemas.AsyncJobStatusCompleted, enqueued[0].Status)
	require.NotNil(t, enqueued[0].WebhookEndpointID)
	assert.Equal(t, "ep-1", *enqueued[0].WebhookEndpointID)
}

func TestExecuteJob_WebhookEnqueuedOnFailure(t *testing.T) {
	dispatcher := &recordingWebhookDispatcher{}
	executor := newWebhookTestExecutor(t, dispatcher)

	statusCode := fasthttp.StatusBadRequest
	job := submitWebhookTestJob(t, executor, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{StatusCode: &statusCode, Error: &schemas.ErrorField{Message: "test error"}}
	})

	enqueued := waitForWebhookEnqueue(t, dispatcher, 1)
	require.Len(t, enqueued, 1)
	assert.Equal(t, job.ID, enqueued[0].ID)
	assert.Equal(t, schemas.AsyncJobStatusFailed, enqueued[0].Status)
}

func TestExecuteJob_WebhookEnqueuedOnPanic(t *testing.T) {
	dispatcher := &recordingWebhookDispatcher{}
	executor := newWebhookTestExecutor(t, dispatcher)

	job := submitWebhookTestJob(t, executor, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		panic("boom")
	})

	enqueued := waitForWebhookEnqueue(t, dispatcher, 1)
	require.Len(t, enqueued, 1)
	assert.Equal(t, job.ID, enqueued[0].ID)
	assert.Equal(t, schemas.AsyncJobStatusFailed, enqueued[0].Status)

	stored := waitForJobStatus(t, executor.logstore, job.ID)
	assert.Equal(t, schemas.AsyncJobStatusFailed, stored.Status)
}

func TestExecuteJob_NilDispatcherIsSafe(t *testing.T) {
	// No webhook endpoint is set in context: SubmitJob fails fast when one is
	// requested without a dispatcher wired, so this only exercises executeJob's
	// terminal-state notifyWebhook path with a nil dispatcher.
	executor := newWebhookTestExecutor(t, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	job, err := executor.SubmitJob(ctx, 3600, func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		return map[string]string{"status": "ok"}, nil
	}, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)

	stored := waitForJobStatus(t, executor.logstore, job.ID)
	assert.Equal(t, schemas.AsyncJobStatusCompleted, stored.Status)
}

func TestAsyncJobCleaner_ReapsExpiredWebhookDeliveries(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: ":memory:"}, asyncTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(ctx) })

	expiredAt := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, store.CreateWebhookDelivery(ctx, &WebhookDelivery{
		ID: "d-expired", WebhookID: "wh-1", EndpointID: "ep-1", AsyncJobID: "job-1",
		Event: configstoreTables.WebhookEventAsyncJobCompleted, AttemptNo: 1,
		Outcome: WebhookDeliveryOutcomeDelivered, CreatedAt: expiredAt.Add(-time.Hour), ExpiresAt: &expiredAt,
	}))
	require.NoError(t, store.CreateWebhookDelivery(ctx, &WebhookDelivery{
		ID: "d-live", WebhookID: "wh-2", EndpointID: "ep-1", AsyncJobID: "job-2",
		Event: configstoreTables.WebhookEventAsyncJobCompleted, AttemptNo: 1,
		Outcome: WebhookDeliveryOutcomeDelivered, CreatedAt: time.Now().UTC(),
	}))

	cleaner := NewAsyncJobCleaner(store, asyncTestLogger{})
	cleaner.cleanupExpiredJobs(ctx)

	_, err = store.FindWebhookDeliveryByID(ctx, "d-expired")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = store.FindWebhookDeliveryByID(ctx, "d-live")
	assert.NoError(t, err)
}

// TestAsyncPollResultKeepsGoType pins that ToResponse hands Go callers the plain
// response pointer even when usage reported a zero; zeros are restored on marshal.
func TestAsyncPollResultKeepsGoType(t *testing.T) {
	raw := `{"id":"usage-job","usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`
	chat := (&AsyncJob{RequestType: schemas.ChatCompletionRequest, Response: raw}).ToResponse()
	chatResult, ok := chat.Result.(*schemas.BifrostChatResponse)
	require.True(t, ok, "chat Result is %T", chat.Result)
	assert.True(t, chatResult.Usage.PromptTokensExplicitZero)
	text := (&AsyncJob{RequestType: schemas.TextCompletionRequest, Response: raw}).ToResponse()
	_, ok = text.Result.(*schemas.BifrostTextCompletionResponse)
	require.True(t, ok, "text Result is %T", text.Result)
	for _, resp := range []*schemas.AsyncJobResponse{chat, text} {
		wire, err := sonic.ConfigStd.Marshal(resp)
		require.NoError(t, err)
		var poll struct {
			Result struct{ Usage json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(wire, &poll))
		assert.JSONEq(t, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, string(poll.Result.Usage))
	}
}

// TestAsyncResultKeepsDefaultEncoding pins that persisted async results keep the
// pre-fix sonic.Marshal bytes; only Chat/Text with an explicit zero are wrapped.
func TestAsyncResultKeepsDefaultEncoding(t *testing.T) {
	const model = "fixture<b>&</b>"
	usage := &schemas.BifrostLLMUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}
	for _, tc := range []struct {
		name string
		resp any
	}{
		{"nonzero chat", &schemas.BifrostChatResponse{ID: "c", Model: model, Usage: usage}},
		{"nonzero text", &schemas.BifrostTextCompletionResponse{ID: "t", Model: model, Usage: usage}},
		{"responses", &schemas.BifrostResponsesResponse{Model: model}},
		{"embedding", &schemas.BifrostEmbeddingResponse{Model: model}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := sonic.Marshal(tc.resp)
			require.NoError(t, err)
			got, err := marshalAsyncResponse(tc.resp)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		})
	}
	t.Run("explicit zero chat", func(t *testing.T) {
		zero := &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}
		got, err := marshalAsyncResponse(&schemas.BifrostChatResponse{ID: "z", Model: model, Usage: zero})
		require.NoError(t, err)
		require.Contains(t, string(got), `"model":"`+model+`"`, "wrapper keeps default encoding")
		require.Contains(t, string(got), `"prompt_tokens":0`)
	})
}

// Exercise the persisted job and polling response, not just the provider's wire wrapper.
func TestAsyncCompletionPreservesZeroUsage(t *testing.T) {
	executor := newTestAsyncExecutor(t)
	for _, text := range []bool{false, true} {
		for _, usage := range []string{
			`{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`,
			`{"prompt_tokens":12,"completion_tokens":0,"total_tokens":12}`,
			`{"prompt_tokens":0,"total_tokens":12}`, `{"total_tokens":12}`,
			`{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`,
		} {
			kind := schemas.ChatCompletionRequest
			if text {
				kind = schemas.TextCompletionRequest
			}
			t.Run(string(kind)+"/"+usage, func(t *testing.T) {
				raw := []byte(`{"id":"usage-job","usage":` + usage + `}`)
				chat := &schemas.BifrostChatResponse{}
				require.NoError(t, schemas.Unmarshal(raw, chat))
				chat.Usage.PreserveTokenCountZeros(raw, "usage.prompt_tokens", "usage.completion_tokens")
				var response any = chat
				if text {
					response = chat.ToTextCompletionResponse()
				}
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				job, err := executor.SubmitJob(ctx, 3600, func(*schemas.BifrostContext) (any, *schemas.BifrostError) { return response, nil }, kind)
				require.NoError(t, err)
				job = waitForJobStatus(t, executor.logstore, job.ID)
				require.Equal(t, schemas.AsyncJobStatusCompleted, job.Status)
				var stored struct{ Usage json.RawMessage }
				require.NoError(t, json.Unmarshal([]byte(job.Response), &stored))
				assert.JSONEq(t, usage, string(stored.Usage), "persisted usage")
				// Also seed an already-correct row: fixing only the executor must not hide the polling bug.
				for _, row := range []*AsyncJob{job, {RequestType: kind, Response: string(raw)}} {
					wire, err := schemas.MarshalSorted(row.ToResponse())
					require.NoError(t, err)
					var poll struct {
						Result struct {
							ID    string
							Usage json.RawMessage
						}
					}
					require.NoError(t, json.Unmarshal(wire, &poll))
					assert.Equal(t, "usage-job", poll.Result.ID)
					assert.JSONEq(t, usage, string(poll.Result.Usage), "polled usage")
				}
			})
		}
	}
}

// Run against the current implementation and the pre-fix serialization overlay.
func BenchmarkAsyncCompletionUsage(b *testing.B) {
	for _, tc := range []struct {
		name  string
		usage *schemas.BifrostLLMUsage
	}{
		{"nonzero", &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}},
		{"zero", &schemas.BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}},
		{"missing", &schemas.BifrostLLMUsage{TotalTokens: 12}},
	} {
		response := &schemas.BifrostChatResponse{ID: "bench", Model: "fixture", Usage: tc.usage}
		body, err := schemas.MarshalSorted(response.WithPreservedUsage())
		if err != nil {
			b.Fatal(err)
		}
		job := &AsyncJob{ID: "job-bench", RequestType: schemas.ChatCompletionRequest, Status: schemas.AsyncJobStatusCompleted, Response: string(body)}
		b.Run(tc.name+"/write", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := marshalAsyncResponse(response); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/poll", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := schemas.MarshalSorted(job.ToResponse()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A submit is admitted before anything is written. When the admission check
// refuses, no job row exists and no webhook endpoint is resolved, so a refused
// caller learns nothing about which endpoint names are configured.
func TestSubmitJob_AdmissionRunsBeforeAnyWork(t *testing.T) {
	dispatcher := &recordingWebhookDispatcher{}
	executor := newWebhookTestExecutor(t, dispatcher)
	refusal := errors.New("virtual key is required")
	executor.SetAdmission(func(*schemas.BifrostContext) error { return refusal })

	// The store is read directly: the returned error and nil job would look the same if the row
	// had been written before the check.
	store, ok := executor.logstore.(*RDBLogStore)
	require.True(t, ok, "the test executor writes to a real SQLite store")
	jobRows := func() int64 {
		var n int64
		require.NoError(t, store.db.Model(&AsyncJob{}).Count(&n).Error)
		return n
	}

	var ran atomic.Bool
	operation := func(*schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		ran.Store(true)
		return map[string]string{"status": "ok"}, nil
	}
	for name, reference := range map[string]string{"no webhook": "", "unknown webhook": "no-such-endpoint"} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if reference != "" {
				ctx.SetValue(schemas.BifrostContextKeyAsyncWebhookEndpoint, reference)
			}
			job, err := executor.SubmitJob(ctx, 3600, operation, schemas.ChatCompletionRequest)
			require.Error(t, err)
			assert.Nil(t, job)
			assert.ErrorIs(t, err, ErrAsyncJobNotAdmitted)
			assert.ErrorIs(t, err, refusal)
			assert.NotErrorIs(t, err, ErrInvalidWebhookReference)
			assert.Zero(t, jobRows(), "a refused submit must leave no job row")
		})
	}
	time.Sleep(50 * time.Millisecond)
	assert.False(t, ran.Load(), "a refused submit must not run the operation")
	assert.Zero(t, jobRows(), "a refused submit must leave no job row")

	executor.SetAdmission(func(*schemas.BifrostContext) error { return nil })
	job, err := executor.SubmitJob(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), 3600, operation, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.EqualValues(t, 1, jobRows(), "an admitted submit writes its job row")
}

// TestResolveAsyncJobResultTTL pins how a requested result TTL is resolved: absent, malformed or
// negative values fall back to the default, values above 30 days are clamped to it, and a configured
// default longer than 30 days raises the ceiling to itself.
func TestResolveAsyncJobResultTTL(t *testing.T) {
	const day = 24 * 60 * 60
	tests := []struct {
		name       string
		requested  string
		defaultTTL int
		want       int
	}{
		{name: "absent uses the default", requested: "", defaultTTL: 3600, want: 3600},
		{name: "malformed uses the default", requested: "soon", defaultTTL: 3600, want: 3600},
		{name: "negative uses the default", requested: "-5", defaultTTL: 3600, want: 3600},
		{name: "in range is kept", requested: "7200", defaultTTL: 3600, want: 7200},
		{name: "at the ceiling is kept", requested: "2592000", defaultTTL: 3600, want: MaxAsyncJobResultTTL},
		{name: "above the ceiling is clamped", requested: "3153600000", defaultTTL: 3600, want: MaxAsyncJobResultTTL},
		{name: "overflow is clamped via the default path", requested: "99999999999999999999", defaultTTL: 3600, want: 3600},
		{name: "a larger configured default raises the ceiling", requested: "3153600000", defaultTTL: 90 * day, want: 90 * day},
		{name: "a larger configured default is itself honored", requested: "", defaultTTL: 90 * day, want: 90 * day},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveAsyncJobResultTTL(tt.requested, tt.defaultTTL))
		})
	}
}

// BenchmarkResolveAsyncJobResultTTL measures resolving the result TTL header on an async submit for an
// absent, an in-range and an over-long value; it runs once per submit and must not allocate.
func BenchmarkResolveAsyncJobResultTTL(b *testing.B) {
	for name, requested := range map[string]string{"absent": "", "in range": "7200", "above the ceiling": "3153600000"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = ResolveAsyncJobResultTTL(requested, 3600)
			}
		})
	}
}

// A submit or read whose virtual key the lookup does not accept (unknown, inactive or
// expired) fails with ErrAsyncJobVirtualKeyNotUsable, so the HTTP layer answers 401.
func TestAsyncJobExecutor_UnusableVirtualKeyIsNotUsableError(t *testing.T) {
	executor := newTestAsyncExecutor(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-gone")
	var ran atomic.Bool
	job, err := executor.SubmitJob(ctx, 3600, func(*schemas.BifrostContext) (any, *schemas.BifrostError) {
		ran.Store(true)
		return nil, nil
	}, schemas.ChatCompletionRequest)
	require.ErrorIs(t, err, ErrAsyncJobVirtualKeyNotUsable)
	assert.Nil(t, job)
	assert.False(t, ran.Load(), "no job runs for a key the lookup refuses")

	owner := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	owner.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	var done atomic.Bool
	stored, err := executor.SubmitJob(owner, 3600, func(*schemas.BifrostContext) (any, *schemas.BifrostError) {
		done.Store(true)
		return map[string]string{"status": "ok"}, nil
	}, schemas.ChatCompletionRequest)
	require.NoError(t, err)
	waitForJobCompletion(t, &done)
	got, err := executor.RetrieveJob(context.Background(), stored.ID, new("sk-bf-gone"), schemas.ChatCompletionRequest)
	require.ErrorIs(t, err, ErrAsyncJobVirtualKeyNotUsable)
	assert.Nil(t, got)
}
