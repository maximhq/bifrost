package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memRelayStore is a Store kept in memory. Like the config store, it fills in missing route IDs
// on write, so a test sees what a real save keeps.
type memRelayStore struct {
	mu     sync.Mutex
	relays map[string]*schemas.RelayConfig
}

// newMemRelayStore returns an empty in-memory store.
func newMemRelayStore() *memRelayStore {
	return &memRelayStore{relays: map[string]*schemas.RelayConfig{}}
}

// ListRelays returns a copy of every stored relay.
func (s *memRelayStore) ListRelays(context.Context) ([]*schemas.RelayConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*schemas.RelayConfig, 0, len(s.relays))
	for _, cfg := range s.relays {
		out = append(out, cfg.Clone())
	}
	return out, nil
}

// GetRelay returns a copy of one stored relay.
func (s *memRelayStore) GetRelay(_ context.Context, name string) (*schemas.RelayConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, ok := s.relays[name]
	if !ok {
		return nil, io.EOF
	}
	return cfg.Clone(), nil
}

// CreateRelay stores a new relay.
func (s *memRelayStore) CreateRelay(_ context.Context, cfg *schemas.RelayConfig, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	schemas.FillRelayRouteIDs(cfg.Routes)
	s.relays[cfg.Name] = cfg.Clone()
	return nil
}

// UpdateRelay replaces a stored relay, keeping route IDs the way the config store does.
func (s *memRelayStore) UpdateRelay(_ context.Context, cfg *schemas.RelayConfig, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.relays[cfg.Name]; ok {
		schemas.MatchRelayRouteIDs(prev.Routes, cfg.Routes)
	}
	s.relays[cfg.Name] = cfg.Clone()
	return nil
}

// DeleteRelay removes a stored relay.
func (s *memRelayStore) DeleteRelay(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.relays, name)
	return nil
}

// GetRelayGrantedVirtualKeyIDs reports no grants; this store keeps none.
func (s *memRelayStore) GetRelayGrantedVirtualKeyIDs(context.Context, string) ([]string, error) {
	return nil, nil
}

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

// TestUpdateKeepsRouteIDs checks an API edit keeps a route by its ID, matches a route sent without
// one to the stored route with the same method, path and headers (as config.json does), gives any
// other route a new ID, and refuses an ID the relay does not have.
func TestUpdateKeepsRouteIDs(t *testing.T) {
	store := newMemRelayStore()
	m := NewManager(store, nil)
	cfg := bearerConfig("tavily", "https://api.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}, {Method: "POST", Path: "/extract"}}
	created, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, created.Routes, 2)
	searchID, extractID := created.Routes[0].ID, created.Routes[1].ID
	require.NotEmpty(t, searchID)
	require.NotEqual(t, searchID, extractID)

	edit := bearerConfig("tavily", "https://api.example.com")
	edit.Routes = []schemas.RelayRouteConfig{{ID: extractID, Method: "POST", Path: "/extract/v2"}, {Method: "POST", Path: "/search"}, {Method: "GET", Path: "/usage"}}
	updated, err := m.Update(context.Background(), "tavily", edit)
	require.NoError(t, err)
	require.Len(t, updated.Routes, 3)
	idOf := func(path string) string {
		for _, route := range updated.Routes {
			if route.Path == path {
				return route.ID
			}
		}
		return ""
	}
	assert.Equal(t, extractID, idOf("/extract/v2"), "the route sent back keeps its ID")
	assert.Equal(t, searchID, idOf("/search"), "a route sent without an ID keeps the stored route's ID with the same method and path")
	assert.NotContains(t, []string{"", searchID, extractID}, idOf("/usage"), "a route that matches none is new")

	unknown := bearerConfig("tavily", "https://api.example.com")
	unknown.Routes = []schemas.RelayRouteConfig{{ID: "99999999-9999-4999-8999-999999999999", Method: "POST", Path: "/search"}}
	_, err = m.Update(context.Background(), "tavily", unknown)
	assert.ErrorIs(t, err, ErrInvalidConfig, "an ID the relay does not have is refused")

	live := m.get("tavily")
	require.NotNil(t, live)
	liveIDs := make([]string, len(live.cfg.Routes))
	for i, route := range live.cfg.Routes {
		liveIDs[i] = route.ID
	}
	assert.ElementsMatch(t, []string{searchID, extractID, idOf("/usage")}, liveIDs, "the live relay serves the stored IDs")
}

// TestStatusCheckCarriesJobRouteIDs checks a caller's status check names the route that starts the
// job, so a grant on that route covers checking on the job even though the call matches no route.
func TestStatusCheckCarriesJobRouteIDs(t *testing.T) {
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
	require.NotNil(t, pipeline.pre[0].JobRouteIDs)
	ids, err := pipeline.pre[0].JobRouteIDs()
	require.NoError(t, err)
	assert.Equal(t, []string{startID}, ids)
}

// TestStatusCheckResolvesJobRoutesLazily checks the start route of a status check is read only when
// asked for and then once, however many callers ask, and that a call that is no status check has none.
func TestStatusCheckResolvesJobRoutesLazily(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"RUNNING"}`)
	}))
	defer upstream.Close()
	const startID = "cccccccc-0000-4000-8000-0000000000c1"
	cfg := bearerConfig("jobs", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{
		ID: startID, Method: "POST", Path: "/start",
		Job: &schemas.RelayJobConfig{IDPath: "id", StatusPath: "status", Succeeded: []string{"DONE"}, Poll: schemas.RelayJobPoll{Method: "GET", Path: "/jobs/{{job.id}}"}},
	}}
	m, pipeline := newTestManager(t, cfg)
	var lookups atomic.Int32
	m.SetJobStartRouteLookup(func(context.Context, string, string, string) (string, error) {
		lookups.Add(1)
		return startID, nil
	})

	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	resolve := pipeline.pre[len(pipeline.pre)-1].JobRouteIDs
	require.NotNil(t, resolve)
	assert.Zero(t, lookups.Load(), "nothing is read until access asks")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, err := resolve()
			assert.NoError(t, err)
			assert.Equal(t, []string{startID}, ids)
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, lookups.Load(), "the lookup runs once")

	_, bErr = m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "POST", Path: "/start", Headers: map[string]string{}, Body: []byte(`{}`)})
	require.Nil(t, bErr)
	assert.Nil(t, pipeline.pre[len(pipeline.pre)-1].JobRouteIDs, "a call that is no status check has none")
}

// TestStatusCheckNamesTheRouteThatStartedTheJob checks a status check is attributed to the start
// route its job row recorded, not every route sharing the poll template, falls back to all of them
// only for a row that predates recording it, and returns a failed lookup rather than naming none.
func TestStatusCheckNamesTheRouteThatStartedTheJob(t *testing.T) {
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
	poll := func() []string {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
		require.Nil(t, bErr)
		ids, err := pipeline.pre[len(pipeline.pre)-1].JobRouteIDs()
		require.NoError(t, err)
		return ids
	}

	assert.ElementsMatch(t, []string{startA, startB}, poll(), "without a recorded start route, every route sharing the template")
	m.SetJobStartRouteLookup(func(context.Context, string, string, string) (string, error) { return startB, nil })
	assert.Equal(t, []string{startB}, poll(), "the recorded start route alone")
	m.SetJobStartRouteLookup(func(context.Context, string, string, string) (string, error) { return "", io.ErrUnexpectedEOF })
	_, bErr := m.Serve(testCtx(t), Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}})
	require.Nil(t, bErr)
	_, err := pipeline.pre[len(pipeline.pre)-1].JobRouteIDs()
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "a failed lookup is returned, so access is never judged without the start route")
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
	const broad, lower, upper = "dddddddd-0000-4000-8000-000000000051", "dddddddd-0000-4000-8000-000000000052", "dddddddd-0000-4000-8000-000000000053"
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

// TestShadowRoutesCoverRouteSpellings checks a route written with a trailing or doubled slash is
// named for the plain path, since an upstream serves /v1/admin and /v1/admin/ alike.
func TestShadowRoutesCoverRouteSpellings(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer upstream.Close()
	const broad, admin, keys = "dddddddd-0000-4000-8000-000000000041", "dddddddd-0000-4000-8000-000000000042", "dddddddd-0000-4000-8000-000000000043"
	cfg := bearerConfig("api", upstream.URL)
	cfg.Routes = []schemas.RelayRouteConfig{{ID: broad, Method: "POST", Path: "/v1/**"}, {ID: admin, Method: "POST", Path: "/v1/admin/"}, {ID: keys, Method: "POST", Path: "/v1//keys"}}
	m, pipeline := newTestManager(t, cfg)
	for path, want := range map[string]string{"/v1/admin": admin, "/v1/keys": keys} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "api", Method: "POST", Path: path, Headers: map[string]string{}})
		require.Nil(t, bErr, path)
		req := pipeline.pre[len(pipeline.pre)-1]
		assert.Equal(t, broad, req.RouteID, "%s routes through the broad route", path)
		assert.Equal(t, []string{want}, req.ShadowRouteIDs, "%s names the route written with extra slashes", path)
	}
	for _, path := range []string{"/v1/search", "/v1/Admin"} {
		_, bErr := m.Serve(testCtx(t), Request{Endpoint: "api", Method: "POST", Path: path, Headers: map[string]string{}})
		require.Nil(t, bErr, path)
		assert.Empty(t, pipeline.pre[len(pipeline.pre)-1].ShadowRouteIDs, "%s is no spelling of a route", path)
	}
}

// BenchmarkServeJobRelayCalls measures calls on a relay with an async job: one that is no status
// check, a status check its matched route already allows, and one whose access needs the start
// route. lookups/op counts the start-route reads, each a config store read in production.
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
		name      string
		req       Request
		needsJobs bool
	}{
		{name: "not_a_status_check", req: Request{Endpoint: "jobs", Method: "POST", Path: "/search", Headers: map[string]string{}, Body: []byte(`{}`)}},
		{name: "status_check", req: Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}}},
		{name: "status_check_needing_start_route", req: Request{Endpoint: "jobs", Method: "GET", Path: "/jobs/j-1", Headers: map[string]string{}}, needsJobs: true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			m, pipeline := newTestManager(b, cfg)
			var lookups atomic.Int64
			m.SetJobStartRouteLookup(func(context.Context, string, string, string) (string, error) {
				lookups.Add(1)
				return startID, nil
			})
			if bc.needsJobs {
				// As governance does when the matched route does not allow the call.
				pipeline.rewrite = func(req *schemas.BifrostRelayRequest) {
					if req.JobRouteIDs != nil {
						_, _ = req.JobRouteIDs()
					}
				}
			}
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
			b.ReportMetric(float64(lookups.Load())/float64(b.N), "lookups/op")
		})
	}
}

// TestShadowRoutesAllocateNothingForAPlainPath checks an ordinary path, which no variant changes,
// costs routed requests no allocation.
func TestShadowRoutesAllocateNothingForAPlainPath(t *testing.T) {
	cfg := &schemas.RelayConfig{Routes: []schemas.RelayRouteConfig{{ID: "broad", Method: "POST", Path: "/v1/**"}, {ID: "admin", Method: "POST", Path: "/v1/admin"}}}
	e := &endpoint{cfg: cfg, routes: compileRoutes(cfg)}
	matched := e.matchRoute("POST", "/v1/search", nil)
	require.NotNil(t, matched)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = e.shadowRouteIDs("POST", "/v1/search", nil, matched) }))
	assert.Equal(t, []string{"admin"}, e.shadowRouteIDs("POST", "/v1/admin/", nil, e.matchRoute("POST", "/v1/admin/", nil)), "a changed path still checks its variants")

	// Letter case is not a change: /v1/Admin is its own path, so it has no variants either.
	upper := e.matchRoute("POST", "/v1/Admin", nil)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = e.shadowRouteIDs("POST", "/v1/Admin", nil, upper) }))
	assert.Empty(t, e.shadowRouteIDs("POST", "/v1/Admin", nil, upper))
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
