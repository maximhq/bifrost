package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServeCarriesMatchedRouteID checks the hooks see the matched route's stable ID, which is what
// a grant names, and none for a call no route matched.
func TestServeCarriesMatchedRouteID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	const searchID = "aaaaaaaa-0000-4000-8000-000000000001"
	cfg := bearerConfig("tavily", upstream.URL)
	cfg.SkipRouteCheck = true
	cfg.Routes = []schemas.RelayRouteConfig{{ID: searchID, Method: "POST", Path: "/search"}}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "tavily", Method: "POST", Path: "/other", Headers: map[string]string{}})
	require.Nil(t, bErr)

	require.Len(t, pipeline.pre, 2)
	assert.Equal(t, searchID, pipeline.pre[0].RouteID)
	assert.Empty(t, pipeline.pre[1].RouteID, "an unmatched call under skip_route_check has no route")
}

// TestStatusCheckNamesItsJob checks a caller's status check carries the job it reads and the poll
// template it matched, with the start route as the fallback, so access can judge it by the route
// that started the job; a call that is no status check carries none, and core reads no start route.
func TestStatusCheckNamesItsJob(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	const startID = "cccccccc-0000-4000-8000-000000000001"
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{
		ID: startID, Method: "POST", Path: "/start",
		Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}},
	}}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	require.Len(t, pipeline.pre, 1)
	assert.Empty(t, pipeline.pre[0].RouteID, "the status check matches no route")
	job := pipeline.pre[0].StatusJob
	require.NotNil(t, job)
	assert.Equal(t, "j-1", job.JobID)
	require.Len(t, job.Templates, 1)
	assert.NotEmpty(t, job.Templates[0].RouteKey, "the key the job's row is stored under")
	assert.Equal(t, []string{startID}, job.Templates[0].FallbackRouteIDs)

	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "POST", Path: "/start", Headers: map[string]string{}, Body: []byte(`{}`)})
	require.Nil(t, bErr)
	assert.Nil(t, pipeline.pre[len(pipeline.pre)-1].StatusJob, "a call that is no status check names no job")
}

// TestStatusCheckFallsBackToEveryRouteSharingTheTemplate checks the fallback for a job row that
// predates recording its start route names every route that starts jobs with the same template.
func TestStatusCheckFallsBackToEveryRouteSharingTheTemplate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	const startA, startB = "cccccccc-0000-4000-8000-00000000000a", "cccccccc-0000-4000-8000-00000000000b"
	job := func() *schemas.RelayJobConfig {
		return &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}
	}
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{ID: startA, Method: "POST", Path: "/start/a", Job: job()},
		{ID: startB, Method: "POST", Path: "/start/b", Job: job()},
	}
	m, pipeline := newTestManager(t, cfg)

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	job0 := pipeline.pre[len(pipeline.pre)-1].StatusJob
	require.NotNil(t, job0)
	require.Len(t, job0.Templates, 1, "both routes share one poll template")
	assert.ElementsMatch(t, []string{startA, startB}, job0.Templates[0].FallbackRouteIDs)
}

// TestShadowRoutesCoverPathVariants checks a path variant an upstream may serve as the same
// resource names the narrower route it would match, so access can require it.
func TestShadowRoutesCoverPathVariants(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer upstream.Close()
	const broad, admin = "dddddddd-0000-4000-8000-000000000001", "dddddddd-0000-4000-8000-000000000002"
	cfg := bearerConfig("api", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{ID: broad, Method: "POST", Path: "/v1/**"}, {ID: admin, Method: "POST", Path: "/v1/admin"}}
	m, pipeline := newTestManager(t, cfg)
	for _, path := range []string{"/v1/admin/", "/v1//admin", "/v1/admin;x=1"} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "api", Method: "POST", Path: path, Headers: map[string]string{}})
		require.Nil(t, bErr, path)
		req := pipeline.pre[len(pipeline.pre)-1]
		assert.Equal(t, broad, req.RouteID, "%s routes through the broad route", path)
		assert.Equal(t, []string{admin}, req.ShadowRouteIDs, "%s names the admin route it could reach", path)
	}
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "api", Method: "POST", Path: "/v1/search", Headers: map[string]string{}})
	require.Nil(t, bErr)
	assert.Empty(t, pipeline.pre[len(pipeline.pre)-1].ShadowRouteIDs, "a plain path has no variants")
}

// TestShadowRoutesKeepPathCase checks a path in other letter case names no other route: URL paths
// are case-sensitive, so /v1/Admin is not a spelling of /v1/admin.
func TestShadowRoutesKeepPathCase(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer upstream.Close()
	const broad, lower, upper = "dddddddd-0000-4000-8000-000000000041", "dddddddd-0000-4000-8000-000000000042", "dddddddd-0000-4000-8000-000000000043"
	cfg := bearerConfig("api", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{ID: broad, Method: "POST", Path: "/v1/**"}, {ID: lower, Method: "POST", Path: "/v1/admin"}, {ID: upper, Method: "POST", Path: "/v1/Report"}}
	m, pipeline := newTestManager(t, cfg)
	for _, path := range []string{"/v1/Admin", "/v1/ADMIN/", "/v1/report", "/v1/REPORT;x=1"} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "api", Method: "POST", Path: path, Headers: map[string]string{}})
		require.Nil(t, bErr, path)
		req := pipeline.pre[len(pipeline.pre)-1]
		assert.Equal(t, broad, req.RouteID, "%s routes through the broad route", path)
		assert.Empty(t, req.ShadowRouteIDs, "%s is another resource, not a spelling of a narrower route", path)
	}
}

// BenchmarkServeJobRelayCalls measures calls on a relay with an async job: one that is no status
// check and a status check. Core reads no start route for either; access does, only when needed.
func BenchmarkServeJobRelayCalls(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	const startID, searchID = "cccccccc-0000-4000-8000-0000000000e1", "cccccccc-0000-4000-8000-0000000000e2"
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{
		{ID: startID, Method: "POST", Path: "/start", Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}}},
		{ID: searchID, Method: "POST", Path: "/search"},
	}
	for _, bc := range []struct {
		name string
		req  Request
	}{
		{name: "not_a_status_check", req: Request{Endpoint: "jobs", Method: "POST", Path: "/search", Headers: map[string]string{}, Body: []byte(`{}`)}},
		{name: "status_check", req: Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			m, pipeline := newTestManager(b, cfg)
			ctx := testCtx(b)
			b.ReportAllocs()
			for b.Loop() {
				if _, bErr := m.Serve(ctx, bc.req); bErr != nil {
					b.Fatal(bErr.Error.Message)
				}
				pipeline.mu.Lock()
				pipeline.pre, pipeline.post = pipeline.pre[:0], pipeline.post[:0]
				pipeline.mu.Unlock()
			}
		})
	}
}

// BenchmarkShadowRouteIDs measures the shadow-route check every routed request runs, for an
// ordinary path and for one whose variants differ.
func BenchmarkShadowRouteIDs(b *testing.B) {
	cfg := &schemas.RelayConfig{Routes: []schemas.RelayRouteConfig{{ID: "broad", Method: "POST", Path: "/v1/**"}, {ID: "admin", Method: "POST", Path: "/v1/admin"}}}
	e := &endpoint{cfg: cfg, routes: compileRoutes(cfg)}
	for _, path := range []string{"/v1/search", "/v1/admin/"} {
		matched := e.matchRoute("POST", path, nil)
		b.Run(path, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = e.shadowRouteIDs("POST", path, nil, matched)
			}
		})
	}
}
