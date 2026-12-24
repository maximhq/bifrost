package handlers

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// noVirtualKeys is a key lookup that knows no key.
type noVirtualKeys struct{}

// GetVirtualKey reports that no key has value.
func (noVirtualKeys) GetVirtualKey(context.Context, string) (*configtables.TableVirtualKey, bool) {
	return nil, false
}

// knownVirtualKeys is a key lookup over a fixed set of keys, by value.
type knownVirtualKeys map[string]*configtables.TableVirtualKey

// GetVirtualKey returns the key whose value is value.
func (k knownVirtualKeys) GetVirtualKey(_ context.Context, value string) (*configtables.TableVirtualKey, bool) {
	vk, ok := k[value]
	return vk, ok
}

// newAsyncTestHandler returns an async handler backed by a real SQLite log store and a
// gateway with no providers, so a submitted job runs and fails in the background without
// any network call, plus the store the handler writes jobs to.
func newAsyncTestHandler(t *testing.T, enforceAuth bool) (*AsyncHandler, logstore.LogStore) {
	t.Helper()
	return newAsyncTestHandlerWithKeys(t, enforceAuth, noVirtualKeys{})
}

// newAsyncTestHandlerWithKeys is newAsyncTestHandler with the given virtual key lookup.
func newAsyncTestHandlerWithKeys(t *testing.T, enforceAuth bool, keys logstore.GovernanceStore) (*AsyncHandler, logstore.LogStore) {
	t.Helper()
	SetLogger(&mockLogger{})
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	store, err := logstore.NewLogStore(context.Background(), &logstore.Config{
		Enabled: true,
		Type:    logstore.LogStoreTypeSQLite,
		Config:  &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "async.db")},
	}, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	runtime, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: wsSpanTestAccount{}, Logger: logger})
	require.NoError(t, err)
	t.Cleanup(runtime.Shutdown)

	config := &lib.Config{ClientConfig: &configstore.ClientConfig{EnforceAuthOnInference: enforceAuth, AsyncJobResultTTL: 3600}}
	// The server installs the admission check right after building the executor; do the same.
	executor := logstore.NewAsyncJobExecutor(store, keys, nil, nil, logger)
	executor.SetAdmission(AsyncJobAdmission(config))
	return &AsyncHandler{
		client:       runtime,
		executor:     executor,
		handlerStore: config,
		config:       config,
	}, store
}

// submitAsyncChat posts an async chat completion with no credential and returns the
// response status and body.
func submitAsyncChat(h *AsyncHandler) (int, []byte) {
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetRequestURI("/v1/async/chat/completions")
	req.SetBodyString(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	h.asyncChatCompletion(ctx)
	return ctx.Response.StatusCode(), append([]byte(nil), ctx.Response.Body()...)
}

// unusableVirtualKeys returns a lookup with an inactive key (sk-bf-inactive) and an expired
// key (sk-bf-expired).
func unusableVirtualKeys() knownVirtualKeys {
	expired := time.Now().Add(-time.Minute)
	return knownVirtualKeys{
		"sk-bf-inactive": {ID: "vk-inactive", Value: *schemas.NewSecretVar("sk-bf-inactive"), IsActive: new(false)},
		"sk-bf-expired":  {ID: "vk-expired", Value: *schemas.NewSecretVar("sk-bf-expired"), IsActive: new(true), ExpiresAt: &expired},
	}
}

// A submit with an inactive or expired virtual key is a credential problem: it answers 401,
// never 500, and no job is created. A read of a job that key started answers 404, as any
// read the key cannot make does, never 500.
func TestAsyncJob_UnusableVirtualKeyIsRefusedAsACredential(t *testing.T) {
	for _, key := range []string{"sk-bf-inactive", "sk-bf-expired"} {
		t.Run(key, func(t *testing.T) {
			h, store := newAsyncTestHandlerWithKeys(t, false, unusableVirtualKeys())

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.Header.Set("x-bf-vk", key)
			req.SetRequestURI("/v1/async/chat/completions")
			req.SetBodyString(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
			submit := &fasthttp.RequestCtx{}
			submit.Init(&req, nil, nil)
			h.asyncChatCompletion(submit)
			assert.Equal(t, fasthttp.StatusUnauthorized, submit.Response.StatusCode(), string(submit.Response.Body()))
			assert.NotContains(t, string(submit.Response.Body()), `"status":"pending"`, "no job is returned")

			vkID := unusableVirtualKeys()[key].ID
			require.NoError(t, store.CreateAsyncJob(context.Background(), &logstore.AsyncJob{
				ID: "job-" + key, Status: schemas.AsyncJobStatusCompleted, RequestType: schemas.ChatCompletionRequest,
				VirtualKeyID: &vkID, CreatedAt: time.Now(),
			}))
			var get fasthttp.Request
			get.Header.SetMethod(fasthttp.MethodGet)
			get.Header.Set("x-bf-vk", key)
			get.SetRequestURI("/v1/async/chat/completions/job-" + key)
			read := &fasthttp.RequestCtx{}
			read.Init(&get, nil, nil)
			read.SetUserValue("job_id", "job-"+key)
			h.getJob(schemas.ChatCompletionRequest)(read)
			assert.Equal(t, fasthttp.StatusNotFound, read.Response.StatusCode(), string(read.Response.Body()))
		})
	}
}

// An async job answers 202 before the request pipeline has run, so when the
// deployment requires a credential on inference, the submit itself is refused
// with 401 and no job is created for a caller that presented none.
func TestAsyncChatCompletion_CredentialRequiredBeforeAnyJob(t *testing.T) {
	h, _ := newAsyncTestHandler(t, true)
	status, body := submitAsyncChat(h)
	assert.Equal(t, fasthttp.StatusUnauthorized, status, "a submit with no credential is refused before a job exists: %s", body)
	assert.NotContains(t, string(body), `"status":"pending"`, "no job is returned")
}

// With inference auth off, a submit with no credential is accepted as before: the
// answer is 202 and the job row exists.
func TestAsyncChatCompletion_OpenDeploymentStillAccepts(t *testing.T) {
	h, store := newAsyncTestHandler(t, false)
	status, body := submitAsyncChat(h)
	require.Equal(t, fasthttp.StatusAccepted, status, string(body))
	var job struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(body, &job), string(body))
	require.NotEmpty(t, job.ID)
	stored, err := store.FindAsyncJobByID(context.Background(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, job.ID, stored.ID)
}

// The result TTL a request asks for is bounded: above 30 days it is clamped to 30
// days, unless the deployment configured a longer default, which is then the bound.
// A value in range, an absent value and a malformed one behave as before.
func TestGetResultTTLFromHeaderWithDefault_IsBounded(t *testing.T) {
	const thirtyDays = 30 * 24 * 60 * 60
	const ninetyDays = 90 * 24 * 60 * 60
	for _, tc := range []struct {
		name       string
		header     string
		defaultTTL int
		want       int
	}{
		{name: "above the ceiling is clamped", header: "3153600000", defaultTTL: 3600, want: thirtyDays},
		{name: "a longer configured default is the ceiling", header: "3153600000", defaultTTL: ninetyDays, want: ninetyDays},
		{name: "at the ceiling is kept", header: "2592000", defaultTTL: 3600, want: thirtyDays},
		{name: "in range is kept", header: "600", defaultTTL: 3600, want: 600},
		{name: "absent uses the default", header: "", defaultTTL: 3600, want: 3600},
		{name: "malformed uses the default", header: "soon", defaultTTL: 3600, want: 3600},
		{name: "negative uses the default", header: "-5", defaultTTL: 3600, want: 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			if tc.header != "" {
				ctx.Request.Header.Set(schemas.AsyncHeaderResultTTL, tc.header)
			}
			assert.Equal(t, tc.want, getResultTTLFromHeaderWithDefault(&ctx, tc.defaultTTL))
		})
	}
}

// An async job answers 202 before the request pipeline has run, so the submit
// itself asks whether a credential was presented when the deployment requires one.
func TestAsyncJobAdmission(t *testing.T) {
	newCtx := func(t *testing.T) *schemas.BifrostContext {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		t.Cleanup(cancel)
		return ctx
	}
	withVirtualKey := func(t *testing.T) *schemas.BifrostContext {
		ctx := newCtx(t)
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
		lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-test"))
		return ctx
	}
	enforced := &lib.Config{ClientConfig: &configstore.ClientConfig{EnforceAuthOnInference: true}}
	open := &lib.Config{ClientConfig: &configstore.ClientConfig{EnforceAuthOnInference: false}}

	t.Run("no credential is refused when auth is enforced", func(t *testing.T) {
		require.Error(t, AsyncJobAdmission(enforced)(newCtx(t)))
	})
	t.Run("a virtual key is admitted when auth is enforced", func(t *testing.T) {
		require.NoError(t, AsyncJobAdmission(enforced)(withVirtualKey(t)))
	})
	t.Run("no credential is admitted when auth is not enforced", func(t *testing.T) {
		require.NoError(t, AsyncJobAdmission(open)(newCtx(t)))
	})
	t.Run("the setting is read per submit", func(t *testing.T) {
		config := &lib.Config{ClientConfig: &configstore.ClientConfig{}}
		admission := AsyncJobAdmission(config)
		require.NoError(t, admission(newCtx(t)))
		config.ClientConfig.EnforceAuthOnInference = true
		require.Error(t, admission(newCtx(t)))
	})
}

// A submit the admission check refused, and one whose virtual key is unknown, inactive or
// expired, answer 401: both are the caller's credential, not a server failure.
func TestSendSubmitJobError_NotAdmittedAnswers401(t *testing.T) {
	for _, err := range []error{logstore.ErrAsyncJobNotAdmitted, logstore.ErrAsyncJobVirtualKeyNotUsable} {
		var ctx fasthttp.RequestCtx
		sendSubmitJobError(&ctx, err)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), err.Error())
	}
}

// A config save replaces ClientConfig under config.Mu. The admission check reads the
// setting on every submit, so it takes the same lock. Run with -race.
func TestAsyncJobAdmission_ReadsTheSettingUnderTheConfigLock(t *testing.T) {
	config := &lib.Config{ClientConfig: &configstore.ClientConfig{EnforceAuthOnInference: true}}
	admission := AsyncJobAdmission(config)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			config.Mu.Lock()
			config.ClientConfig = &configstore.ClientConfig{EnforceAuthOnInference: i%2 == 0}
			config.Mu.Unlock()
		}
	}()
	for range 2000 {
		_ = admission(ctx)
	}
	<-done
}

// BenchmarkAsyncJobAdmission measures the admission check for a submit that carries a
// virtual key while inference auth is required.
func BenchmarkAsyncJobAdmission(b *testing.B) {
	config := &lib.Config{ClientConfig: &configstore.ClientConfig{EnforceAuthOnInference: true}}
	admission := AsyncJobAdmission(config)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-test"))
	b.ReportAllocs()
	for b.Loop() {
		if err := admission(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
