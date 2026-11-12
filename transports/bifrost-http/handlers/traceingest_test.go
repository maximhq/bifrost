package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// traceTestConfig is an in-memory tracing config store for handler tests.
type traceTestConfig struct {
	mu        sync.Mutex
	projects  map[string]*tables.TableTraceProject
	keys      map[string]*tables.TableTracingKey
	lookupErr map[string]error // project names whose lookup fails, as a database error would
	// afterGetProject, when set, runs after each lookup of a project by id, outside the lock, so a
	// test can change the store between two lookups of one request.
	afterGetProject func(id string)
}

func (f *traceTestConfig) GetTraceProject(_ context.Context, id string) (*tables.TableTraceProject, error) {
	f.mu.Lock()
	project, ok := f.projects[id]
	hook := f.afterGetProject
	f.mu.Unlock()
	if hook != nil {
		defer hook(id)
	}
	if ok {
		return project, nil
	}
	return nil, configstore.ErrNotFound
}

func (f *traceTestConfig) GetTraceProjectByName(_ context.Context, name string) (*tables.TableTraceProject, error) {
	if err := f.lookupErr[name]; err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, project := range f.projects {
		if project.Name == name {
			return project, nil
		}
	}
	return nil, configstore.ErrNotFound
}

func (f *traceTestConfig) CreateTraceProject(_ context.Context, project *tables.TableTraceProject) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if project.ID == "" {
		project.ID = "proj-" + project.Name
	}
	f.projects[project.ID] = project
	return nil
}

func (f *traceTestConfig) GetTracingKey(_ context.Context, id string) (*tables.TableTracingKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range f.keys {
		if key.ID == id {
			return key, nil
		}
	}
	return nil, configstore.ErrNotFound
}

func (f *traceTestConfig) GetTracingKeyByHash(_ context.Context, hash string) (*tables.TableTracingKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key, ok := f.keys[hash]; ok {
		return key, nil
	}
	return nil, configstore.ErrNotFound
}

func (f *traceTestConfig) UpdateTracingKey(_ context.Context, key *tables.TableTracingKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[key.KeyHash] = key
	return nil
}

func (f *traceTestConfig) TouchTracingKey(context.Context, string, time.Time) error { return nil }

func (f *traceTestConfig) GrantTracingKeyProject(_ context.Context, keyID, projectID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range f.keys {
		if key.ID == keyID {
			if !key.AllowsProject(projectID) {
				key.ProjectIDs = append(key.ProjectIDs, projectID)
			}
			return nil
		}
	}
	return configstore.ErrNotFound
}

// traceTestKey is the tracing key every handler test authenticates with.
const traceTestKey = "bf-tr-handler-test"

type traceIngestTestEnv struct {
	handler *TraceIngestHandler
	router  *router.Router
	store   logstore.LogStore
	service *traceingest.Service
	config  *traceTestConfig
}

// newTraceIngestTestEnv builds the ingest handler over a real SQLite trace store, with one project
// "agent" (id p1) and one key bound to it that may also create projects.
func newTraceIngestTestEnv(t testing.TB) *traceIngestTestEnv {
	t.Helper()
	return newTraceIngestTestEnvWith(t, traceingest.Config{})
}

// newTraceIngestTestEnvWith is newTraceIngestTestEnv with the ingest service's settings.
func newTraceIngestTestEnvWith(t testing.TB, cfg traceingest.Config) *traceIngestTestEnv {
	t.Helper()
	return newTraceIngestTestEnvOver(t, cfg, nil)
}

// newTraceIngestTestEnvOver is newTraceIngestTestEnvWith with the service reading and writing
// through wrap(store) when wrap is not nil, so a test can make some store calls fail. env.store
// stays the store itself.
func newTraceIngestTestEnvOver(t testing.TB, cfg traceingest.Config, wrap func(logstore.LogStore) logstore.LogStore) *traceIngestTestEnv {
	t.Helper()
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, logger)
	require.NoError(t, err)
	config := &traceTestConfig{projects: map[string]*tables.TableTraceProject{"p1": {ID: "p1", Name: "agent"}}, keys: map[string]*tables.TableTracingKey{}}
	key := &tables.TableTracingKey{ID: "k1", Name: "test", ProjectIDs: []string{"p1"}, DefaultProjectID: "p1", LogContent: true, CanCreateProjects: true, Enabled: true}
	key.SetValue(traceTestKey)
	config.keys[key.KeyHash] = key
	serviceStore := logstore.LogStore(store)
	if wrap != nil {
		serviceStore = wrap(store)
	}
	service := traceingest.NewService(serviceStore, config, cfg, logger)
	t.Cleanup(func() {
		service.Close()
		_ = store.Close(ctx)
	})
	handler, err := NewTraceIngestHandler(service, nil, logger)
	require.NoError(t, err)
	rt := router.New()
	handler.RegisterRoutes(rt)
	return &traceIngestTestEnv{handler: handler, router: rt, store: store, service: service, config: config}
}

// do sends one request through the router and returns the response context.
func (e *traceIngestTestEnv) do(method, uri string, headers map[string]string, body []byte) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	ctx.Request.Header.SetHost("bifrost.test")
	for name, value := range headers {
		ctx.Request.Header.Set(name, value)
	}
	ctx.Request.SetBody(body)
	e.router.Handler(ctx)
	return ctx
}

// TestTraceUploadURLWorksOnceWithinItsWindow pins uploads: the URL handed to an SDK accepts the
// file with no auth header, then closes, and an unknown or stale id is refused.
func TestTraceUploadURLWorksOnceWithinItsWindow(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Request.Header.SetHost("bifrost.test")
	reqCtx.Request.Header.Set("X-Forwarded-Proto", "https")
	upload, url, err := env.handler.newUpload(reqCtx, env.config.projects["p1"], logstore.TraceSourceBraintrust, "", "image/png", "shot.png")
	require.NoError(t, err)
	assert.Equal(t, "https://bifrost.test/tracing/uploads/"+upload.ID, url)

	resp := env.do(fasthttp.MethodPut, "/tracing/uploads/"+upload.ID, nil, []byte("png-bytes"))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	stored, data, err := env.store.ReadTraceUploadBytes(context.Background(), upload.ID)
	require.NoError(t, err)
	assert.Equal(t, []byte("png-bytes"), data)
	assert.Equal(t, logstore.TraceUploadStatusDone, stored.Status)

	again := env.do(fasthttp.MethodPut, "/tracing/uploads/"+upload.ID, nil, []byte("overwrite"))
	assert.Equal(t, fasthttp.StatusNotFound, again.Response.StatusCode(), "a settled upload cannot be rewritten")
	unknown := env.do(fasthttp.MethodPut, "/tracing/uploads/nope", nil, []byte("x"))
	assert.Equal(t, fasthttp.StatusNotFound, unknown.Response.StatusCode())

	stale := &logstore.TraceUpload{ID: "stale", ProjectID: "p1", Source: logstore.TraceSourceBraintrust, CreatedAt: time.Now().Add(-time.Hour)}
	require.NoError(t, env.store.CreateTraceUpload(context.Background(), stale))
	late := env.do(fasthttp.MethodPut, "/tracing/uploads/stale", nil, []byte("x"))
	assert.Equal(t, fasthttp.StatusNotFound, late.Response.StatusCode(), "the upload window has closed")
}

// TestBearerCredentialReadsEveryAuthForm pins the credential forms SDKs send.
func TestBearerCredentialReadsEveryAuthForm(t *testing.T) {
	assert.Equal(t, "bf-tr-1", bearerCredential("Bearer bf-tr-1"))
	assert.Equal(t, "bf-tr-1", bearerCredential("bearer  bf-tr-1"))
	assert.Equal(t, "bf-tr-1", bearerCredential("bf-tr-1"), "Arize sends the bare key")
	assert.Equal(t, "bf-tr-1", bearerCredential("Basic cGstbGYtYW55OmJmLXRyLTE="), "Langfuse sends public:secret, the secret is the key")
	assert.Empty(t, bearerCredential("Basic not-base64!"))
	assert.Empty(t, bearerCredential(""))
}

// TestNewTraceIngestHandlerRefusesAMissingService pins the constructor contract: the upload route
// and every adapter need the ingest service.
func TestNewTraceIngestHandlerRefusesAMissingService(t *testing.T) {
	_, err := NewTraceIngestHandler(nil, nil, logger)
	assert.ErrorIs(t, err, ErrMissingDependency)
}

// TestTraceUploadURLCarriesTheBasePath pins the upload URL behind a base path: an inferred URL keeps
// the prefix the gateway is mounted under.
func TestTraceUploadURLCarriesTheBasePath(t *testing.T) {
	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	env := newTraceIngestTestEnv(t)
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Request.Header.SetHost("bifrost.test")
	upload, url, err := env.handler.newUpload(reqCtx, env.config.projects["p1"], logstore.TraceSourceBraintrust, "", "image/png", "shot.png")
	require.NoError(t, err)
	assert.Equal(t, "http://bifrost.test/bifrost/tracing/uploads/"+upload.ID, url)
}

// TestTraceUploadTakesTheGlobalRetention pins upload expiry: an upload of a project with no
// retention of its own expires with the global retention, as the project's spans do.
func TestTraceUploadTakesTheGlobalRetention(t *testing.T) {
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, logger)
	require.NoError(t, err)
	service := traceingest.NewService(store, &traceTestConfig{projects: map[string]*tables.TableTraceProject{}, keys: map[string]*tables.TableTracingKey{}}, traceingest.Config{Live: livestoretest.WithClientSettings(t, configstore.ClientConfig{LogRetentionDays: 30})}, logger)
	t.Cleanup(func() {
		service.Close()
		_ = store.Close(ctx)
	})
	handler, err := NewTraceIngestHandler(service, nil, logger)
	require.NoError(t, err)
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Request.Header.SetHost("bifrost.test")
	upload, _, err := handler.newUpload(reqCtx, &tables.TableTraceProject{ID: "p1", Name: "agent"}, logstore.TraceSourceBraintrust, "", "", "")
	require.NoError(t, err)
	require.NotNil(t, upload.ExpiresAt, "the upload expires")
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 30), *upload.ExpiresAt, time.Minute)
}

// TestTraceIngestFailMapsAnOversizedBatch pins the answer to a batch the span cap can never admit:
// 413, not a 429 the SDK would retry forever.
func TestTraceIngestFailMapsAnOversizedBatch(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	ctx := &fasthttp.RequestCtx{}
	env.handler.fail(ctx, traceingest.ErrBatchOverRateLimit)
	assert.Equal(t, fasthttp.StatusRequestEntityTooLarge, ctx.Response.StatusCode())
}

// TestTraceIngestFailMapsAnInvalidSpan pins the answer to a span the store cannot hold: 400, which
// an SDK does not retry, not the 503 it would retry forever.
func TestTraceIngestFailMapsAnInvalidSpan(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	ctx := &fasthttp.RequestCtx{}
	env.handler.fail(ctx, fmt.Errorf("wrapped: %w", traceingest.ErrInvalidSpan))
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
}

// TestTraceIngestFailMapsAGoneProject pins the answer to a batch whose project was deleted before
// it was committed: 404, which the SDK does not retry as a store outage.
func TestTraceIngestFailMapsAGoneProject(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	ctx := &fasthttp.RequestCtx{}
	env.handler.fail(ctx, fmt.Errorf("wrapped: %w", traceingest.ErrProjectGone))
	assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
}

// BenchmarkTraceUploadReceive measures the upload route: one pending upload is found, its 64 KiB
// body is copied out of the request buffer and stored, and the row is completed. Run with -benchmem.
func BenchmarkTraceUploadReceive(b *testing.B) {
	env := newTraceIngestTestEnv(b)
	body := make([]byte, 64<<10)
	reqCtx := &fasthttp.RequestCtx{}
	project := env.config.projects["p1"]
	ids := make([]string, b.N)
	for i := range ids {
		upload, _, err := env.handler.newUpload(reqCtx, project, logstore.TraceSourceBraintrust, "", "image/png", "shot.png")
		require.NoError(b, err)
		ids[i] = upload.ID
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := env.do(fasthttp.MethodPut, "/tracing/uploads/"+ids[i], nil, body)
		if resp.Response.StatusCode() != fasthttp.StatusOK {
			b.Fatalf("upload refused: %d %s", resp.Response.StatusCode(), resp.Response.Body())
		}
	}
}

// A request whose spans were stored under several projects is replayed to no upstream: the body is
// one blob, so each upstream would receive the spans of the other projects too. A request stored
// under one project is replayed to its upstream.
func TestTraceForwardNeverReplaysOneRequestToSeveralProjects(t *testing.T) {
	var calls sync.Mutex
	received := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Lock()
		received++
		calls.Unlock()
	}))
	defer upstream.Close()
	env := newTraceIngestTestEnv(t)
	forwarder := traceingest.NewForwarder(nil, logger)
	defer forwarder.Close()
	env.handler.SetForwarder(forwarder)
	forwarding := &tables.TableTraceProject{ID: "p1", Name: "agent", Forward: &tables.TraceForwardTarget{Vendor: logstore.TraceSourceLangfuse, BaseURL: upstream.URL, Enabled: true}}
	other := &tables.TableTraceProject{ID: "p2", Name: "other"}
	replay := func(projects ...*tables.TableTraceProject) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBody([]byte("export"))
		env.handler.forward(ctx, logstore.TraceSourceLangfuse, "/api/public/ingestion", projects...)
	}
	count := func() int {
		calls.Lock()
		defer calls.Unlock()
		return received
	}

	replay(forwarding, other)
	replay(other, forwarding, forwarding)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, count(), "two projects share one body, so nothing is replayed")
	replay(forwarding, forwarding)
	require.Eventually(t, func() bool { return count() == 1 }, 3*time.Second, 10*time.Millisecond, "one project is replayed once")
}
